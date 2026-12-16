package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/gateway"
	"go.uber.org/zap"
)

func (s *ChapterService) buildBookRulesPromptBlock(ctx context.Context, projectID string) (string, error) {
	return projectBookRulesPromptBlock(ctx, s.db, projectID)
}

func projectBookRulesPromptBlock(ctx context.Context, db *database.DB, projectID string) (string, error) {
	var rulesContent, styleGuide string
	var antiAIJSON, bannedJSON json.RawMessage
	if err := db.QueryRow(ctx,
		`SELECT rules_content, style_guide, anti_ai_wordlist, banned_patterns
		 FROM book_rules WHERE project_id = $1`,
		projectID).Scan(&rulesContent, &styleGuide,
		rawJSONScanner{dst: &antiAIJSON}, rawJSONScanner{dst: &bannedJSON}); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("load project book rules: %w", err)
	}

	var sb strings.Builder
	sb.WriteString("=== 项目级创作规则 ===\n")
	if strings.TrimSpace(rulesContent) != "" {
		sb.WriteString("【故事规则】\n")
		sb.WriteString(strings.TrimSpace(rulesContent))
		sb.WriteString("\n")
	}
	if strings.TrimSpace(styleGuide) != "" {
		sb.WriteString("【风格指南】\n")
		sb.WriteString(strings.TrimSpace(styleGuide))
		sb.WriteString("\n")
	}
	words, err := decodeStringList(antiAIJSON)
	if err != nil {
		return "", fmt.Errorf("decode project anti-AI word list: %w", err)
	}
	if len(words) > 0 {
		sb.WriteString("【项目禁用/慎用AI词】")
		sb.WriteString(strings.Join(words, "、"))
		sb.WriteString("\n")
	}
	patterns, err := decodeStringList(bannedJSON)
	if err != nil {
		return "", fmt.Errorf("decode project banned patterns: %w", err)
	}
	if len(patterns) > 0 {
		sb.WriteString("【项目禁用句式/模式】")
		sb.WriteString(strings.Join(patterns, "；"))
		sb.WriteString("\n")
	}
	sb.WriteString("以上项目规则优先级高于通用风格样本，正文必须遵守。\n\n")
	return sb.String(), nil
}

func decodeStringList(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var items []string
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item != "" {
			out = append(out, item)
		}
	}
	return out, nil
}

// humanizeContent calls the Python sidecar /humanize endpoint for
// semantics-preserving prose diagnostics and high-confidence layout repair.
// intensity is retained by the sidecar API for compatibility.
func (s *ChapterService) humanizeContent(ctx context.Context, text string, intensity float64) (string, error) {
	if s.sidecarURL == "" {
		return text, nil // no sidecar configured
	}

	body, err := json.Marshal(map[string]interface{}{
		"text":      text,
		"intensity": intensity,
	})
	if err != nil {
		return text, fmt.Errorf("encode humanizer request: %w", err)
	}
	raw, err := doRetriableJSONRequest(ctx, s.httpClient, s.logger, "POST /humanize", func(ctx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.sidecarURL+"/humanize", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		return text, fmt.Errorf("humanizer unreachable: %w", err)
	}

	var result struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return text, fmt.Errorf("decode humanizer response: %w", err)
	}
	if result.Text == "" {
		return text, nil
	}
	return result.Text, nil
}

func (s *ChapterService) generateSummary(ctx context.Context, projectID, content string, languages ...string) (string, error) {
	return s.generateSummaryWithOutline(ctx, projectID, content, "", languages...)
}

// The outline can flag unreliable perception, but is never evidence of what
// happened. Do not feed planned events or future answers to the summarizer.
func chapterPerceptionGuard(outline string) string {
	rule := "\n区分可观察事实与人物判断。限知叙事中的猜测、转述、谎言或误认只能记成“某人以为/听说/自称……”。即使人物深信不疑，没有独立证据也不能记成已经证实的客观结果。章末状态、物件称呼和未决事项同样保留这个区别；不得让角色提前知道真相。"
	if containsAny(outline, "误判", "误以为", "错认", "误认", "误读", "误会", "误把", "看错", "听错", "误解") {
		rule += "\n本章章纲包含误判。请核对判断的主体和依据，分开记录当时看见或听见的细节、人物的解释和采取的行动。只能据正文记录，不得补全未写出的真相。"
	}
	return rule
}

func (s *ChapterService) generateSummaryWithOutline(ctx context.Context, projectID, content, outline string, languages ...string) (string, error) {
	// Manual edits do not run in a queue worker. Resolve the same task
	// settings here, before any model call or write transaction. Workers
	// reuse their frozen project snapshot.
	if s.db != nil {
		resolved, _, err := EnsureProjectGenerationSettings(ctx, s.db, projectID)
		if err != nil {
			return "", fmt.Errorf("load chapter summary settings: %w", err)
		}
		ctx = resolved
	}
	language := firstQualityLanguage(languages)
	if len(languages) == 0 {
		loaded, err := loadProjectWritingLanguage(ctx, s.db, projectID)
		if err != nil {
			s.logger.Warn("load summary language failed", zap.Error(err))
		} else {
			language = loaded
		}
	}
	systemPrompt := chapterSummarySystemPrompt(language) + chapterPerceptionGuard(outline)

	policy := normalizedContextBatchPolicy(ContextBatchPolicy{ChunkRunes: 6_000, OverlapRunes: 240, MaxFanIn: 8})
	batches := splitContextBatches(content, policy)
	if len(batches) == 0 {
		return "", nil
	}
	summaries := make([]string, 0, len(batches))
	for i, batch := range batches {
		prompt := systemPrompt
		if len(batches) > 1 {
			prompt += fmt.Sprintf("\n\n当前是第%d/%d块。仍按四项合同输出，只记录本块能证明的事实，控制在180字内；不要评价写法。", i+1, len(batches))
		}
		req := gateway.ChatRequest{
			Task:                  "summarization",
			ProjectID:             projectID,
			AgentType:             "writer",
			MaxTokens:             800,
			DSHReasoningMaxTokens: 4_096,
			Messages:              []gateway.ChatMessage{{Role: "system", Content: prompt}, {Role: "user", Content: batch}},
		}
		resp, err := s.ai.Chat(gateway.WithoutSession(ctx), req)
		// A deadline ("by tomorrow") can be paraphrased as a day jump.
		// Re-extract once from the original text, never from the suspect
		// summary. Do not multiply provider failures or long-chapter fanout.
		if err == nil && len(batches) == 1 && ctx.Err() == nil &&
			summaryHasUnsupportedTemporalClaim(content, resp.Content) {
			req.Messages[0].Content += "\n上次摘要出现正文没有的跨日时间词。重新提取四项事实，保留已完成的选择、钱物去向和截止时间。时间词照录正文，未发生的事只作为预计或期限。"
			resp, err = s.ai.Chat(gateway.WithoutSession(ctx), req)
		}
		if err != nil {
			var identityErr *gateway.ProviderModelIdentityError
			if errors.As(err, &identityErr) {
				return "", err
			}
			s.logger.Warn("summary batch generation failed", zap.Int("batch", i+1), zap.Int("total", len(batches)), zap.Error(err))
			summaries = append(summaries, deterministicBatchDigest(batch, 240))
			continue
		}
		summaries = append(summaries, strings.TrimSpace(resp.Content))
	}

	// Reduce repeatedly with the same task and therefore the same configured
	// reasoning policy. Input volume changes; reasoning depth never does.
	for len(summaries) > 1 {
		groups := groupContextSummaries(summaries, policy.MaxFanIn)
		next := make([]string, 0, len(groups))
		for _, group := range groups {
			resp, err := s.ai.Chat(gateway.WithoutSession(ctx), gateway.ChatRequest{
				Task: "summarization", ProjectID: projectID, AgentType: "writer", MaxTokens: 800,
				DSHReasoningMaxTokens: 4_096,
				Messages: []gateway.ChatMessage{
					{Role: "system", Content: systemPrompt + "\n\n请合并下列分块事实，去除重叠，只保留最终有效的四项状态；不得复制分块的文风评价或抽象措辞。"},
					{Role: "user", Content: group},
				},
			})
			if err != nil {
				var identityErr *gateway.ProviderModelIdentityError
				if errors.As(err, &identityErr) {
					return "", err
				}
				s.logger.Warn("summary hierarchy merge failed", zap.Error(err))
				next = append(next, deterministicBatchDigest(group, 600))
			} else {
				next = append(next, strings.TrimSpace(resp.Content))
			}
		}
		summaries = next
	}
	return normalizeGeneratedChapterSummary(content, summaries[0]), nil
}

func chapterSummarySystemPrompt(language string) string {
	return writingLanguageInstruction(language) + `
你是长篇小说的事实记忆编辑。摘要只服务于后续章节的状态承接，不是文风样本。严格输出以下四项：
【事件】本章真正完成的1-3个动作、选择及直接结果。
【角色状态】发生变化的关系、位置、持有物、知情范围、决定或处境；没有变化的不写。
【未决线索】只记录正文明确留下、尚待后续验证或完成的物品、行动或信息。不得把正文已经解释的代价、人物关系、身份变化或已完成事件重新改写成“为何”“是否”“过去是否”类新疑问；没有正文证据支持的未决线索时写“无”。
【章末状态】最后时刻的时间、地点、在场人物、物品归属和正在进行的动作。

按正文顺序分清回忆、提议、假设和已完成的行为。沿用原文的时间词，明天、明早等期限不能改写成次日、次晨已经发生的场景。被拒绝、尚未接受、被打断的动作必须保留否定和未完成状态，不得写成已发生。姓名以正文称呼为准，不能把前面的动词当成姓氏。角色状态只记最后一刻的事实，逐项与章末状态核对位置、持有物、数量和知情范围；部分和整体不可重复计数。无法确认的事实不要补写。

总计260-420字。使用人物原名和具体动词，只记录正文能证明的事实；不得写语言承接、段落节奏、氛围风格、阅读评价、主题升华或下一章写法，不得把正文中反复出现的抽象术语继续归纳成叙事框架。不要复述同一事实，不要补写正文没有发生的因果。`
}

func (s *ChapterService) generateTitle(ctx context.Context, projectID, content string, chapterNum int, outlineTitle string, languages ...string) (string, error) {
	if outlineTitle != "" {
		return outlineTitle, nil
	}
	language := firstQualityLanguage(languages)
	if len(languages) == 0 {
		loaded, err := loadProjectWritingLanguage(ctx, s.db, projectID)
		if err == nil {
			language = loaded
		}
	}
	truncated := content
	if utf8.RuneCountInString(truncated) > 1000 {
		runes := []rune(truncated)
		truncated = string(runes[:1000])
	}

	resp, err := s.ai.Chat(ctx, gateway.ChatRequest{
		Task:      "summarization",
		ProjectID: projectID,
		AgentType: "writer",
		Messages: []gateway.ChatMessage{
			{Role: "system", Content: writingLanguageInstruction(language) + "\n请根据以下章节内容生成一个简洁有力的章节标题。只输出标题，不要其他内容。"},
			{Role: "user", Content: truncated},
		},
		MaxTokens:             50,
		DSHReasoningMaxTokens: 2_048,
	})
	if err != nil {
		var identityErr *gateway.ProviderModelIdentityError
		if errors.As(err, &identityErr) {
			return "", err
		}
		return defaultChapterTitle(language, chapterNum), nil
	}
	title := strings.TrimSpace(resp.Content)
	title = CanonicalChapterTitle(title, chapterNum)
	if title == "" {
		return defaultChapterTitle(language, chapterNum), nil
	}
	return title, nil
}

func defaultChapterTitle(language string, chapterNum int) string {
	return untitledChapterTitle(language)
}
