package services

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/novelbuilder/backend/internal/gateway"
	"go.uber.org/zap"
)

var logicContractValidationIDPattern = regexp.MustCompile(`(?i)contract check\s+((?:E\d+\.\d+)|(?:H\d+))`)

var ErrQualityReviewIncomplete = errors.New("quality review did not produce a complete structured result")

var errQualityReviewSequenceUnavailable = errors.New("quality reviewer sequence has no currently available profile")

type qualityProviderSequenceExhaustedError struct {
	cause error
}

func (e qualityProviderSequenceExhaustedError) Error() string {
	return "bounded quality reviewer model sequence is unavailable: " + e.cause.Error()
}

func (e qualityProviderSequenceExhaustedError) Unwrap() error { return e.cause }
func (qualityProviderSequenceExhaustedError) PreserveTaskAttempt() bool {
	return false
}
func (qualityProviderSequenceExhaustedError) ProviderFailoverExhausted() bool {
	return true
}

func qualityReviewSequenceAttemptUnavailable(err error) bool {
	return gateway.IsProviderFailoverExhausted(err) ||
		gateway.IsProviderHealthCooldown(err)
}

func incompleteQualityReviewError(role string, cause error) error {
	if cause == nil {
		cause = errors.New("structured response contract exhausted")
	}
	return fmt.Errorf("%w: %s: %v", ErrQualityReviewIncomplete, role, cause)
}

// requestStructuredQualityReview retries only the failed reviewer. It never
// carries the malformed response into the next request, so one role cannot
// contaminate another role or force an otherwise unchanged chapter rewrite.
func (s *QualityService) requestStructuredQualityReview(
	ctx context.Context,
	projectID, role, systemPrompt, content string,
	validate qualityReviewValidator,
) (string, bool, error) {
	var lastRaw string
	var lastErr error
	baseConfig, err := s.ai.ResolveAgentConfig(ctx, "auditor", projectID)
	if err != nil {
		return "", false, fmt.Errorf("%s reviewer transport: %w", role, err)
	}
	rejectedProfiles := make(map[string]struct{})
	unavailableProfiles := make(map[string]struct{})
	maxAttempts := ProjectGenerationSettingsFromContext(ctx).Quality.ReviewerContractAttempts
	qualityRoutePolicy, qualityRouteActive := chapterQualityModelRoutePolicyFromConfig(baseConfig)
	if qualityRouteActive {
		maxAttempts = min(maxAttempts, qualityRoutePolicy.attemptBudget())
	}
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		prompt := systemPrompt
		if attempt > 1 {
			prompt += fmt.Sprintf(`

【结构完整性重试 %d/%d】
上次响应未满足JSON合同。请重新独立审查正文，不要引用、续写或修补上次输出；先在内部核对所有必填字段、数组闭合、计数一致性，再只返回一个完整JSON结果。`, attempt, maxAttempts)
			if guidance := qualityReviewRetryGuidance(lastErr); guidance != "" {
				prompt += "\n" + guidance
			}
		}
		attemptConfig, routeErr := qualityReviewConfigForContractAttempt(
			baseConfig, attempt, rejectedProfiles, unavailableProfiles,
		)
		if routeErr != nil {
			if qualityRouteActive && errors.Is(routeErr, errQualityReviewSequenceUnavailable) {
				lastErr = routeErr
				if s.logger != nil {
					s.logger.Warn("quality reviewer sequence slot unavailable; advancing bounded slot",
						zap.String("role", role),
						zap.Int("attempt", attempt),
						zap.Int("max_attempts", maxAttempts),
					)
				}
				if attempt < maxAttempts {
					continue
				}
				return "", false, fmt.Errorf(
					"%s reviewer transport: %w", role,
					qualityProviderSequenceExhaustedError{cause: routeErr},
				)
			}
			return lastRaw, false, fmt.Errorf("%s reviewer model route: %w", role, routeErr)
		}
		resp, err := s.ai.ChatWithConfig(ctx, gateway.ChatRequest{
			ProjectID: projectID,
			AgentType: "auditor",
			Messages: []gateway.ChatMessage{
				{Role: "system", Content: prompt},
				{Role: "user", Content: content},
			},
			TaskType:              "review_chain",
			MaxTokens:             qualityReviewMaxTokens,
			DSHReasoningMaxTokens: 16_384,
			Temperature:           0.3,
		}, attemptConfig)
		if err != nil {
			lastErr = err
			if qualityRouteActive && qualityReviewSequenceAttemptUnavailable(err) {
				rememberUnavailableQualityReviewProfiles(
					unavailableProfiles, attemptConfig, err,
				)
				if s.logger != nil {
					s.logger.Warn("quality reviewer model sequence attempt unavailable",
						zap.String("role", role),
						zap.Int("attempt", attempt),
						zap.Int("max_attempts", maxAttempts),
						zap.Bool("provider_cooldown", gateway.IsProviderHealthCooldown(err)),
						zap.Error(err))
				}
				if attempt < maxAttempts {
					continue
				}
				// A cooldown normally preserves the durable queue attempt. At the end
				// of this explicit quality budget that would make the same route free
				// to replay forever. Convert it to bounded provider exhaustion while
				// retaining the cause and retry delay for diagnostics.
				return "", false, fmt.Errorf(
					"%s reviewer transport: %w", role,
					qualityProviderSequenceExhaustedError{cause: err},
				)
			}
			// A provider/network failure is not a malformed review. Returning it
			// directly preserves RetryDelay metadata for the durable task queue.
			// A fully exhausted active sequence is the exception above: it consumes
			// one bounded model slot so repeated creative failures can reach the
			// advanced sequence without an unbounded queue-level restart loop.
			// Do not return a stale malformed response alongside a transport
			// failure. Role callers use an empty raw value to distinguish a
			// provider outage from an exhausted structured-contract retry; keeping
			// the previous response here would incorrectly wrap the outage as
			// ErrQualityReviewIncomplete and make the durable task non-retryable.
			return "", false, fmt.Errorf("%s reviewer transport: %w", role, err)
		}
		lastRaw = resp.Content
		err = validate(lastRaw)
		if err == nil {
			return lastRaw, true, nil
		}
		if profileID := strings.TrimSpace(resp.ResolvedProfileID); profileID != "" {
			rejectedProfiles[profileID] = struct{}{}
		}
		lastErr = err
		if ctxErr := ctx.Err(); ctxErr != nil {
			return lastRaw, false, ctxErr
		}
		if s.logger != nil {
			s.logger.Warn("quality reviewer response rejected",
				zap.String("role", role),
				zap.Int("attempt", attempt),
				zap.Int("max_attempts", maxAttempts),
				zap.Error(err))
		}
	}
	return lastRaw, false, incompleteQualityReviewError(role, lastErr)
}

// qualityReviewConfigForContractAttempt keeps the first review on the normal
// route. After a provider returns a structurally invalid contract, later
// attempts prioritize the configured advanced sequence and move every profile
// that already produced invalid evidence to the end. Profiles are retained as
// bounded last resorts so temporary outages elsewhere do not make a valid
// review impossible.
func qualityReviewConfigForContractAttempt(
	base map[string]interface{},
	attempt int,
	rejectedProfiles map[string]struct{},
	unavailableProfiles ...map[string]struct{},
) (map[string]interface{}, error) {
	unavailable := map[string]struct{}(nil)
	if len(unavailableProfiles) > 0 {
		unavailable = unavailableProfiles[0]
	}
	profiles := qualityReviewProfileConfigs(base)
	policy, active := chapterQualityModelRoutePolicyFromConfig(base)
	if !active {
		if len(profiles) < 2 || attempt <= 1 {
			return qualityReviewRebuildConfig(base, profiles), nil
		}
		return qualityReviewLegacyRetryConfig(base, profiles, attempt, rejectedProfiles), nil
	}
	if attempt < 1 || attempt > policy.attemptBudget() {
		return nil, fmt.Errorf(
			"%w: reviewer attempt %d exceeds the bounded quality model budget of %d",
			errChapterQualityModelRoute, attempt, policy.attemptBudget(),
		)
	}

	byID := make(map[string]map[string]interface{}, len(profiles))
	for _, profile := range profiles {
		if profileID := qualityReviewProfileID(profile); profileID != "" {
			byID[profileID] = profile
		}
	}
	sequence := "creative"
	sequenceAttempt := attempt
	sequenceIDs := policy.creativeProfileOrder
	if attempt > policy.escalationAfterFailures {
		sequence = "advanced"
		sequenceAttempt = attempt - policy.escalationAfterFailures
		sequenceIDs = policy.advancedProfileOrder
	}
	sequenceIDs = rotateQualityRouteProfileIDs(sequenceIDs, sequenceAttempt-1)

	ordered := make([]map[string]interface{}, 0, len(sequenceIDs))
	seen := make(map[string]struct{}, len(sequenceIDs))
	sequenceResolved := 0
	sequenceUnavailable := 0
	for _, profileID := range sequenceIDs {
		if _, exists := byID[profileID]; !exists {
			continue
		}
		sequenceResolved++
		if _, unavailable := unavailable[profileID]; unavailable {
			sequenceUnavailable++
		}
	}
	appendProfile := func(profile map[string]interface{}, allowRejected bool) {
		profileID := qualityReviewProfileID(profile)
		key := profileID
		if key == "" {
			key = fmt.Sprintf("%v|%v|%v", profile["provider"], profile["base_url"], profile["model"])
		}
		if _, exists := seen[key]; exists {
			return
		}
		if profileID != "" {
			if _, unavailable := unavailable[profileID]; unavailable {
				return
			}
		}
		rejected := false
		if profileID != "" {
			_, rejected = rejectedProfiles[profileID]
		}
		if rejected != allowRejected {
			return
		}
		seen[key] = struct{}{}
		ordered = append(ordered, profile)
	}
	for _, profileID := range sequenceIDs {
		if profile, exists := byID[profileID]; exists {
			appendProfile(profile, false)
		}
	}
	for _, profileID := range sequenceIDs {
		if profile, exists := byID[profileID]; exists {
			appendProfile(profile, true)
		}
	}
	if len(ordered) == 0 {
		if sequenceResolved > 0 && sequenceUnavailable == sequenceResolved {
			return nil, fmt.Errorf(
				"%w: %s reviewer sequence has no available profile for attempt %d",
				errQualityReviewSequenceUnavailable, sequence, attempt,
			)
		}
		return nil, fmt.Errorf(
			"%w: %s reviewer sequence has no resolved profile for attempt %d",
			errChapterQualityModelRoute, sequence, attempt,
		)
	}
	result := qualityReviewRebuildConfig(base, ordered)
	result["quality_route_sequence"] = sequence
	result["quality_route_attempt"] = attempt
	result["quality_route_attempt_scope"] = "review_contract"
	return result, nil
}

func rememberUnavailableQualityReviewProfiles(
	unavailable map[string]struct{},
	config map[string]interface{},
	err error,
) {
	if unavailable == nil {
		return
	}
	profileIDs := gateway.ProviderFailoverAttemptedProfileIDs(err)
	if len(profileIDs) == 0 {
		// A health-cooldown error means the gateway skipped the route before it
		// could issue a request. Mark the active primary so the next contract slot
		// does not immediately select the same known-unavailable candidate again.
		if profileID := qualityReviewProfileID(config); profileID != "" {
			unavailable[profileID] = struct{}{}
		}
		return
	}
	for _, profileID := range profileIDs {
		unavailable[profileID] = struct{}{}
	}
}

func qualityReviewLegacyRetryConfig(
	base map[string]interface{},
	profiles []map[string]interface{},
	attempt int,
	rejectedProfiles map[string]struct{},
) map[string]interface{} {
	byID := make(map[string]map[string]interface{}, len(profiles))
	for _, profile := range profiles {
		if profileID := qualityReviewProfileID(profile); profileID != "" {
			byID[profileID] = profile
		}
	}
	var advancedIDs []string
	if policy, ok := base["failover_policy"].(map[string]interface{}); ok {
		advancedIDs = qualityRouteStringList(policy["advanced_profile_order"])
	}
	advancedIDs = rotateQualityRouteProfileIDs(advancedIDs, attempt-2)

	ordered := make([]map[string]interface{}, 0, len(profiles))
	seen := make(map[string]struct{}, len(profiles))
	appendProfile := func(profile map[string]interface{}, allowRejected bool) {
		profileID := qualityReviewProfileID(profile)
		key := profileID
		if key == "" {
			key = fmt.Sprintf("%v|%v|%v", profile["provider"], profile["base_url"], profile["model"])
		}
		if _, exists := seen[key]; exists {
			return
		}
		rejected := false
		if profileID != "" {
			_, rejected = rejectedProfiles[profileID]
		}
		if rejected != allowRejected {
			return
		}
		seen[key] = struct{}{}
		ordered = append(ordered, profile)
	}
	for _, profileID := range advancedIDs {
		if profile, exists := byID[profileID]; exists {
			appendProfile(profile, false)
		}
	}
	for _, profile := range profiles {
		appendProfile(profile, false)
	}
	for _, profile := range profiles {
		appendProfile(profile, true)
	}
	if len(ordered) == 0 {
		ordered = profiles
	}
	return qualityReviewRebuildConfig(base, ordered)
}

func qualityReviewProfileConfigs(base map[string]interface{}) []map[string]interface{} {
	if len(base) == 0 {
		return nil
	}
	profiles := make([]map[string]interface{}, 0, 1+len(qualityRouteConfigList(base["fallback_configs"])))
	primary := cloneQualityRouteCandidate(base)
	profiles = append(profiles, primary)
	for _, fallback := range qualityRouteConfigList(base["fallback_configs"]) {
		copy := cloneQualityRouteCandidate(fallback)
		profiles = append(profiles, copy)
	}
	return profiles
}

func qualityReviewRebuildConfig(
	base map[string]interface{},
	profiles []map[string]interface{},
) map[string]interface{} {
	if len(profiles) == 0 {
		return cloneLLMConfig(base)
	}
	primary := cloneLLMConfig(profiles[0])
	delete(primary, "fallback_configs")
	for _, key := range []string{
		"failover_policy", "session_id", "generation_task_policies",
		"generation_settings_revision", "structured_timeout_seconds",
	} {
		if value, exists := base[key]; exists {
			primary[key] = value
		}
	}
	if len(profiles) > 1 {
		fallbacks := make([]map[string]interface{}, 0, len(profiles)-1)
		for _, profile := range profiles[1:] {
			copy := cloneLLMConfig(profile)
			delete(copy, "fallback_configs")
			fallbacks = append(fallbacks, copy)
		}
		primary["fallback_configs"] = fallbacks
	}
	return primary
}

func qualityReviewProfileID(config map[string]interface{}) string {
	profileID, _ := config["profile_id"].(string)
	return strings.TrimSpace(profileID)
}

func qualityReviewRetryGuidance(err error) string {
	if err == nil {
		return ""
	}
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "reader paragraph evidence"):
		return "上次读者观察与实际分段不符。请依据每行【第X段】重新核对引文与段号。单段观察须引用对应段落；多个段落请列出涉及的段号。只有整段除标点外仅有该引句时，才可称它单独成段。保留有证据的阅读问题，纠正定位或删除没有依据的观察。"
	case strings.Contains(message, "editor contradictory emotion finding"):
		return "上次将肯定情绪因果的正面评价标为严重问题。请重读刺激和后续行动，独立判断是否存在缺陷。若刺激确实推动选择且建议原样保留，请删除这条肯定评语；若确有严重问题，须逐字引用两段原文，说明为何后续行动未受影响并给出相符的修改建议。"
	case strings.Contains(message, "critical emotion evidence"):
		return "上次失败在情绪关键问题的证据：只有主要刺激已经现场发生、且人物在后续场景没有任何可追踪反应或后果时才能标为 emotion critical。location 必须同时填写两个正文行首段号，格式为“第X段（刺激）→第Y段（后续）”，X 必须小于 Y。不得引用超出全文范围的段号。message 中用中文引号各摘录一处对应段落内的连续原文（各4～80字），两处不得相同。通读后续选择和代价，避免漏读或将人物已做出的反应作为缺失项。证据不足时删除该 critical 问题或降为非阻断观察。"
	case strings.Contains(message, "editor issue paragraph reference"):
		return "上次失败在编辑问题的段号证据：issues 中出现的每个自然段号都必须真实存在且不超出全文范围；无法定位到正文的观察应删除，或将 location 改为“全文”并只保留可由全文直接支持的判断。"
	case strings.Contains(message, "reward evidence"),
		strings.Contains(message, "reward_event_count"),
		strings.Contains(message, "reward_events"):
		return "上次失败在回报事件合同：reward_event_count 必须等于去重后的 reward_events 条数；每项 location、event、result、cost、evidence 均须非空，evidence 只能逐字复制正文连续原句。无法引用真实证据的事件必须删除。"
	case strings.Contains(message, "exact chapter quote"),
		strings.Contains(message, "not an exact chapter quote"),
		strings.Contains(message, "evidence_id"),
		strings.Contains(message, "cites text absent"),
		strings.Contains(message, "absent from chapter"):
		prefix := "上次失败在证据字段"
		if contractID := logicContractValidationID(err.Error()); contractID != "" {
			prefix = fmt.Sprintf("上次失败在章纲原子 %s 的 evidence 字段", contractID)
			return prefix + "：evidence_id 只填一个真实 Q 编号，直接指向核心动作或结果。支持同一事件的其他原句可在 support_ids 中分别填至多四个不同的 Q 编号，不得重复主证据。系统按每个编号分别逐字复制正文的连续原文，evidence 留空，不得拼接或自造引文。未落实时判为 missing。"
		}
		return prefix + "：若提示中提供受控正文证据目录，只能填写其中一个真实 Q 编号到 evidence_id，由系统映射为逐字复制正文的连续原文，evidence 留空；不得自造编号、改写、补字或拼接多个条目。找不到单个条目直接证明完整结果时，将该项判为 missing，并把 evidence_id 与 evidence 都留空。"
	case strings.Contains(message, "contract check"),
		strings.Contains(message, "contract_checks"):
		return "上次失败在章纲原子核对：contract_checks 必须对每个给定 ID 恰好返回一次。核心动作或结果须有原句证明，相关上下文可分别引用 support_ids。不得用准备或推测替代已完成的结果。"
	case strings.Contains(message, "json"),
		strings.Contains(message, "truncated"),
		strings.Contains(message, "decode"),
		strings.Contains(message, "lacks required"):
		return "上次失败在 JSON 结构：只输出一个完整 JSON 值，闭合所有对象、数组和字符串；不得输出 Markdown、前言、尾注或截断后的解释。"
	default:
		return ""
	}
}

func logicContractValidationID(message string) string {
	match := logicContractValidationIDPattern.FindStringSubmatch(message)
	if len(match) != 2 {
		return ""
	}
	return strings.ToUpper(match[1])
}
