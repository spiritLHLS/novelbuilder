package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

func normalizeSessionID(sessionID string) string {
	trimmed := strings.TrimSpace(sessionID)
	if trimmed == "" || trimmed == "<nil>" {
		return ""
	}
	if len([]rune(trimmed)) > 256 || strings.IndexFunc(trimmed, unicode.IsControl) >= 0 {
		digest := sha256.Sum256([]byte(trimmed))
		return fmt.Sprintf("hashed:%x", digest[:16])
	}
	return trimmed
}

func scopeChatSessionID(projectID, agentType, sessionID string) string {
	sessionID = normalizeSessionID(sessionID)
	projectID = strings.TrimSpace(projectID)
	if sessionID == "" || projectID == "" {
		return sessionID
	}
	digest := sha256.Sum256([]byte(projectID + "\x00" + strings.TrimSpace(agentType) + "\x00" + sessionID))
	return fmt.Sprintf("scoped:%x", digest[:16])
}

func sessionIDFromConfig(cfg map[string]interface{}) string {
	if cfg == nil {
		return ""
	}
	return normalizeSessionID(fmt.Sprint(cfg["session_id"]))
}

func resolveChatSessionID(ctx context.Context, configured, requested string) string {
	if ctx != nil {
		if disabled, _ := ctx.Value(sessionDisabledKey).(bool); disabled {
			return ""
		}
	}
	if resolved := normalizeSessionID(configured); resolved != "" {
		return resolved
	}
	if resolved := normalizeSessionID(requested); resolved != "" {
		return resolved
	}
	return SessionIDFromContext(ctx)
}

func (gw *AIGateway) prepareSessionMessages(ctx context.Context, sessionID string, current []ChatMessage) []ChatMessage {
	if gw.sessions == nil || sessionID == "" {
		return current
	}

	state, err := gw.loadSessionState(ctx, sessionID)
	if err != nil {
		if gw.logger != nil {
			gw.logger.Debug("failed to load chat session state",
				zap.String("session_id", sessionID),
				zap.Error(err))
		}
		return current
	}
	if state == nil {
		return current
	}

	gw.compactSessionState(state)
	if len(state.Messages) == 0 && strings.TrimSpace(state.Summary) == "" {
		return current
	}

	var systemMessages []ChatMessage
	var otherMessages []ChatMessage
	for _, msg := range current {
		if msg.Role == "system" {
			systemMessages = append(systemMessages, msg)
			continue
		}
		otherMessages = append(otherMessages, msg)
	}

	prepared := append([]ChatMessage{}, systemMessages...)
	if summary := strings.TrimSpace(state.Summary); summary != "" {
		prepared = append(prepared, ChatMessage{
			Role:    "system",
			Content: "以下是当前同一任务 session 的压缩历史摘要，请保持连续性并避免重复展开已完成内容：\n" + summary,
		})
	}
	prepared = append(prepared, state.Messages...)
	prepared = append(prepared, otherMessages...)
	return prepared
}

func (gw *AIGateway) persistSessionMessages(sessionID string, current []ChatMessage, assistantReply string) {
	if gw.sessions == nil || sessionID == "" {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	key := gw.chatSessionKey(sessionID)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		err := gw.sessions.Watch(ctx, func(tx *redis.Tx) error {
			state := &chatSessionState{}
			raw, err := tx.Get(ctx, key).Result()
			switch {
			case errors.Is(err, redis.Nil):
				// no prior state
			case err != nil:
				return err
			default:
				if err := json.Unmarshal([]byte(raw), state); err != nil {
					return err
				}
			}

			for _, msg := range current {
				if msg.Role == "system" {
					continue
				}
				state.Messages = append(state.Messages, ChatMessage{Role: msg.Role, Content: msg.Content})
			}
			if reply := strings.TrimSpace(assistantReply); reply != "" {
				state.Messages = append(state.Messages, ChatMessage{Role: "assistant", Content: reply})
			}

			gw.compactSessionState(state)
			payload, err := json.Marshal(state)
			if err != nil {
				return err
			}

			_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				pipe.Set(ctx, key, payload, chatSessionTTL)
				return nil
			})
			return err
		}, key)
		if err == nil {
			return
		}
		lastErr = err
		if err != redis.TxFailedErr {
			break
		}
	}

	if gw.logger != nil {
		gw.logger.Debug("failed to save chat session state",
			zap.String("session_id", sessionID),
			zap.Error(lastErr))
	}
}

func (gw *AIGateway) loadSessionState(ctx context.Context, sessionID string) (*chatSessionState, error) {
	if gw.sessions == nil {
		return nil, nil
	}
	raw, err := gw.sessions.Get(ctx, gw.chatSessionKey(sessionID)).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var state chatSessionState
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return nil, err
	}
	return &state, nil
}

func (gw *AIGateway) saveSessionState(ctx context.Context, sessionID string, state *chatSessionState) error {
	if gw.sessions == nil {
		return nil
	}
	payload, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return gw.sessions.Set(ctx, gw.chatSessionKey(sessionID), payload, chatSessionTTL).Err()
}

func (gw *AIGateway) chatSessionKey(sessionID string) string {
	return "ai_gateway_session:" + sessionID
}

func (gw *AIGateway) compactSessionState(state *chatSessionState) {
	for len(state.Messages) > chatSessionMaxMessages || totalMessageRunes(state.Messages)+len([]rune(state.Summary)) > chatSessionMaxRunes {
		if len(state.Messages) <= chatSessionKeepRecent {
			break
		}
		archiveCount := len(state.Messages) - chatSessionKeepRecent
		archived := append([]ChatMessage(nil), state.Messages[:archiveCount]...)
		state.Messages = append([]ChatMessage(nil), state.Messages[archiveCount:]...)
		state.Summary = extendSessionSummary(state.Summary, archived)
	}
	if len([]rune(state.Summary)) > chatSessionSummaryRunes {
		state.Summary = compactStructuredSessionSummary(state.Summary, chatSessionSummaryRunes)
	}
}

// compactStructuredSessionSummary keeps durable constraints from the whole
// history and combines them with the newest execution context. A simple tail
// crop silently loses early canon, decisions and unresolved threads, which is
// especially damaging for long-running novel generation sessions.
func compactStructuredSessionSummary(summary string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len([]rune(summary)) <= limit {
		return strings.TrimSpace(summary)
	}

	keywords := []string{
		"必须", "禁止", "不可", "不得", "约束", "规则", "设定", "事实",
		"决定", "确定", "目标", "角色", "世界", "伏笔", "线索", "未决",
		"承诺", "冲突", "状态", "时间线", "资源", "身份", "关系",
	}
	seen := make(map[string]struct{})
	var durable strings.Builder
	for _, line := range strings.Split(summary, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		matched := false
		for _, keyword := range keywords {
			if strings.Contains(line, keyword) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		if _, exists := seen[line]; exists {
			continue
		}
		seen[line] = struct{}{}
		if durable.Len() > 0 {
			durable.WriteByte('\n')
		}
		durable.WriteString(line)
	}

	const durableHeader = "【长期约束与未决事项】\n"
	const recentHeader = "\n【近期执行上下文】\n"
	headerRunes := len([]rune(durableHeader + recentHeader))
	contentLimit := limit - headerRunes
	if contentLimit <= 0 {
		return truncateSessionRunes(summary, limit, true)
	}
	// Reserve at most 45% for durable facts so recent state always remains.
	durableLimit := contentLimit * 45 / 100
	durableText := truncateSessionRunes(durable.String(), durableLimit, false)
	recentLimit := contentLimit - len([]rune(durableText))
	recentText := truncateSessionRunes(summary, recentLimit, true)
	if durableText == "" {
		return recentText
	}
	if recentText == "" {
		return durableText
	}
	return strings.TrimSpace(durableHeader + durableText + recentHeader + recentText)
}

func truncateSessionRunes(value string, limit int, keepTail bool) string {
	value = strings.TrimSpace(value)
	if limit <= 0 || value == "" {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	if keepTail {
		return strings.TrimSpace(string(runes[len(runes)-limit:]))
	}
	return strings.TrimSpace(string(runes[:limit]))
}

func extendSessionSummary(existing string, archived []ChatMessage) string {
	var builder strings.Builder
	if summary := strings.TrimSpace(existing); summary != "" {
		builder.WriteString(summary)
		builder.WriteString("\n")
	}
	for _, msg := range archived {
		builder.WriteString(msg.Role)
		builder.WriteString(": ")
		builder.WriteString(compactMessageContent(msg.Content))
		builder.WriteString("\n")
	}
	return strings.TrimSpace(builder.String())
}

func compactMessageContent(content string) string {
	compact := strings.Join(strings.Fields(content), " ")
	runes := []rune(compact)
	if len(runes) > chatSessionExcerptRunes {
		return string(runes[:chatSessionExcerptRunes]) + "..."
	}
	return compact
}

func estimatedTextTokens(value string) int {
	cjk, other := 0, 0
	for _, r := range value {
		if unicode.IsSpace(r) {
			continue
		}
		switch {
		case r >= 0x4E00 && r <= 0x9FFF,
			r >= 0x3400 && r <= 0x4DBF,
			r >= 0x3040 && r <= 0x30FF,
			r >= 0xAC00 && r <= 0xD7AF:
			cjk++
		default:
			other++
		}
	}
	return cjk + (other+3)/4
}

func totalMessageRunes(messages []ChatMessage) int {
	total := 0
	for _, msg := range messages {
		total += len([]rune(msg.Content))
	}
	return total
}

func estimatedTokenCharge(r resolvedModel, messages []ChatMessage) int {
	inputEstimate := 0
	for _, msg := range messages {
		inputEstimate += estimatedTextTokens(msg.Content)
	}
	outputReserve := r.MaxTokens
	if outputReserve <= 0 || r.OmitMaxTokens {
		outputReserve = 4096
	}
	if inputEstimate <= 0 {
		inputEstimate = 1
	}
	return inputEstimate + outputReserve
}
