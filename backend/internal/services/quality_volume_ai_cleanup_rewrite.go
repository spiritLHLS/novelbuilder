package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/novelbuilder/backend/internal/gateway"
)

func (s *QualityService) requestVolumeAICleanupActions(
	ctx context.Context,
	projectID, language, content string,
	spans []volumeAICleanupSpan,
	specs []aiFingerprintSpec,
	protectedTerms []string,
) (appliedVolumeAICleanup, int, int, error) {
	maxAttempts := volumeAICleanupAttemptLimit(ctx)
	return s.requestVolumeAICleanupActionsWithinAttemptWindow(
		ctx, projectID, language, content, spans, specs, protectedTerms,
		maxAttempts, 1, maxAttempts, nil,
	)
}

// requestVolumeAICleanupActionsWithinAttemptWindow keeps one candidate batch
// inside a caller-owned final-draft budget. The window is used by semantic
// convergence so contract recovery and a later replay repair cannot multiply
// the project setting into nested retry loops.
func (s *QualityService) requestVolumeAICleanupActionsWithinAttemptWindow(
	ctx context.Context,
	projectID, language, content string,
	spans []volumeAICleanupSpan,
	specs []aiFingerprintSpec,
	protectedTerms []string,
	windowAttempts, firstAttempt, totalAttempts int,
	previousFailure error,
) (appliedVolumeAICleanup, int, int, error) {
	if s.ai == nil {
		return appliedVolumeAICleanup{}, 0, 0, fmt.Errorf("volume cleanup model is not configured")
	}
	if windowAttempts < 1 || firstAttempt < 1 || totalAttempts < firstAttempt {
		return appliedVolumeAICleanup{}, 0, 0, fmt.Errorf("invalid volume cleanup attempt window")
	}
	spans = withVolumeAICleanupSpanProtectedTerms(spans, protectedTerms)
	allActions := make([]volumeAICleanupAction, 0, len(spans))
	totalInputTokens := 0
	totalOutputTokens := 0
	for start := 0; start < len(spans); start += volumeAICleanupBatchSize {
		end := min(len(spans), start+volumeAICleanupBatchSize)
		batch := spans[start:end]
		pending := append([]volumeAICleanupSpan(nil), batch...)
		accepted := make(map[int]volumeAICleanupAction, len(batch))
		var lastErr error
		for attempt := 1; attempt <= windowAttempts; attempt++ {
			payload, err := json.Marshal(map[string]interface{}{"sentences": pending})
			if err != nil {
				return appliedVolumeAICleanup{}, totalInputTokens, totalOutputTokens, err
			}
			prompt := volumeAICleanupPrompt(language)
			attemptNumber := firstAttempt + attempt - 1
			failureForPrompt := lastErr
			if attempt == 1 && previousFailure != nil {
				failureForPrompt = previousFailure
			}
			if attemptNumber > 1 && failureForPrompt != nil {
				prompt += volumeAICleanupRetryInstruction(language, attemptNumber, totalAttempts, failureForPrompt)
			}
			response, err := s.ai.Chat(gateway.WithoutSession(ctx), gateway.ChatRequest{
				ProjectID: projectID, AgentType: "auditor", Task: "volume_ai_cleanup",
				// The task policy, when explicitly set by the project, supplies a
				// transport budget and reasoning level. Leave the baseline request
				// provider-native so a relay that rejects either optional parameter
				// still supports the final sentence cleanup path.
				TaskType: "volume_ai_cleanup", Temperature: 0.2,
				Messages: []gateway.ChatMessage{
					{Role: "system", Content: prompt},
					{Role: "user", Content: string(payload)},
				},
			})
			if err == nil {
				totalInputTokens += response.InputTokens
				totalOutputTokens += response.OutputTokens
				var actions []volumeAICleanupAction
				actions, err = decodeVolumeAICleanupActionList(response.Content, pending)
				if err == nil {
					pending, err = retainInvalidVolumeAICleanupActions(
						actions, pending, accepted, specs, content, protectedTerms, attemptNumber == totalAttempts,
					)
				}
			}
			if err == nil && len(pending) == 0 {
				lastErr = nil
				break
			}
			if err == nil {
				err = fmt.Errorf("sentence actions remain pending validation")
			}
			lastErr = err
			if ctx.Err() != nil {
				return appliedVolumeAICleanup{}, totalInputTokens, totalOutputTokens, ctx.Err()
			}
		}
		if lastErr != nil {
			return appliedVolumeAICleanup{}, totalInputTokens, totalOutputTokens,
				fmt.Errorf("sentence batch %d exhausted attempt window %d-%d of %d: %w",
					start/volumeAICleanupBatchSize+1, firstAttempt, firstAttempt+windowAttempts-1, totalAttempts, lastErr)
		}
		batchActions := make([]volumeAICleanupAction, 0, len(batch))
		for _, span := range batch {
			action, ok := accepted[span.ID]
			if !ok {
				return appliedVolumeAICleanup{}, totalInputTokens, totalOutputTokens,
					fmt.Errorf("sentence batch %d omitted accepted action %d", start/volumeAICleanupBatchSize+1, span.ID)
			}
			batchActions = append(batchActions, action)
		}
		validated, err := json.Marshal(volumeAICleanupResponse{Actions: batchActions})
		if err != nil {
			return appliedVolumeAICleanup{}, totalInputTokens, totalOutputTokens, err
		}
		if _, err := decodeVolumeAICleanupActions(
			string(validated), batch, specs, content, protectedTerms,
		); err != nil {
			return appliedVolumeAICleanup{}, totalInputTokens, totalOutputTokens,
				fmt.Errorf("sentence batch %d combined validation: %w", start/volumeAICleanupBatchSize+1, err)
		}
		allActions = append(allActions, batchActions...)
	}
	raw, err := json.Marshal(volumeAICleanupResponse{Actions: allActions})
	if err != nil {
		return appliedVolumeAICleanup{}, totalInputTokens, totalOutputTokens, err
	}
	applied, err := decodeVolumeAICleanupActions(string(raw), spans, specs, content, protectedTerms)
	return applied, totalInputTokens, totalOutputTokens, err
}

func volumeAICleanupAttemptLimit(ctx context.Context) int {
	configured := ProjectGenerationSettingsFromContext(ctx).Quality.VolumeCleanupAttempts
	return configuredGenerationAttempts(volumeAICleanupModelAttempts, configured)
}

func (s *QualityService) requestConvergedVolumeAICleanupActions(
	ctx context.Context,
	projectID, language, content string,
	spans []volumeAICleanupSpan,
	specs []aiFingerprintSpec,
	protectedTerms []string,
) (appliedVolumeAICleanup, int, int, error) {
	result := appliedVolumeAICleanup{Content: content}
	totalInputTokens := 0
	totalOutputTokens := 0
	originalRunes := utf8.RuneCountInString(content)
	currentContent := content
	currentSpans := spans
	currentSpecs := specs
	maxAttempts := volumeAICleanupAttemptLimit(ctx)
	initialAttempts := maxAttempts
	if maxAttempts > 1 {
		// Reserve a final request for semantic reconciliation. This keeps the
		// configured value as a real per-batch ceiling even when the first
		// valid cleanup leaves a distributed replay behind.
		initialAttempts--
	}

	applied, inputTokens, outputTokens, err := s.requestVolumeAICleanupActionsWithinAttemptWindow(
		ctx, projectID, language, currentContent, currentSpans, currentSpecs, protectedTerms,
		initialAttempts, 1, maxAttempts, nil,
	)
	totalInputTokens += inputTokens
	totalOutputTokens += outputTokens
	finalAttemptConsumed := false
	if err != nil && initialAttempts < maxAttempts {
		applied, inputTokens, outputTokens, err = s.requestVolumeAICleanupActionsWithinAttemptWindow(
			ctx, projectID, language, currentContent, currentSpans, currentSpecs, protectedTerms,
			1, maxAttempts, maxAttempts, err,
		)
		totalInputTokens += inputTokens
		totalOutputTokens += outputTokens
		finalAttemptConsumed = true
	}
	if err != nil {
		return appliedVolumeAICleanup{}, totalInputTokens, totalOutputTokens,
			fmt.Errorf("sentence cleanup exhausted %d total model attempts: %w", maxAttempts, err)
	}

	result.Candidate += applied.Candidate
	result.Rewritten += applied.Rewritten
	result.Deleted += applied.Deleted
	result.DeletedRunes += applied.DeletedRunes
	result.Skipped += applied.Skipped
	result.Content = applied.Content
	currentContent = applied.Content
	if result.DeletedRunes > originalRunes*15/100 {
		return appliedVolumeAICleanup{}, totalInputTokens, totalOutputTokens,
			fmt.Errorf("sentence cleanup passes removed more than 15 percent of the original chapter")
	}
	if issues := detectChapterManuscriptContractIssues(currentContent, nil); len(issues) > 0 {
		return appliedVolumeAICleanup{}, totalInputTokens, totalOutputTokens,
			fmt.Errorf("sentence cleanup retained publication contract damage: %s", issues[0].Message)
	}
	if issues := detectIntraChapterSemanticReplay(splitNarrativeParagraphs(currentContent)); len(issues) == 0 {
		return result, totalInputTokens, totalOutputTokens, nil
	}

	residualSpans := collectConvergentVolumeAICleanupSpans(currentContent)
	if len(residualSpans) == 0 {
		return appliedVolumeAICleanup{}, totalInputTokens, totalOutputTokens,
			fmt.Errorf("sentence cleanup retained semantic event replay without safe residual candidates")
	}
	if initialAttempts < maxAttempts && !finalAttemptConsumed {
		residualFailure := fmt.Errorf("semantic event replay remains after initial cleanup")
		converged, inputTokens, outputTokens, convergeErr := s.requestVolumeAICleanupActionsWithinAttemptWindow(
			ctx, projectID, language, currentContent, residualSpans, nil, protectedTerms,
			1, maxAttempts, maxAttempts, residualFailure,
		)
		totalInputTokens += inputTokens
		totalOutputTokens += outputTokens
		if convergeErr == nil {
			result.Candidate += converged.Candidate
			result.Rewritten += converged.Rewritten
			result.Deleted += converged.Deleted
			result.DeletedRunes += converged.DeletedRunes
			result.Skipped += converged.Skipped
			result.Content = converged.Content
			currentContent = converged.Content
		}
	}

	if issues := detectIntraChapterSemanticReplay(splitNarrativeParagraphs(currentContent)); len(issues) == 0 {
		return result, totalInputTokens, totalOutputTokens, nil
	}
	remainingDeleteRunes := max(0, originalRunes*15/100-result.DeletedRunes)
	fallback, fallbackErr := applySafeResidualSemanticDeletes(
		currentContent, collectConvergentVolumeAICleanupSpans(currentContent), protectedTerms, remainingDeleteRunes,
	)
	if fallbackErr == nil && fallback.Deleted > 0 {
		result.Candidate += fallback.Candidate
		result.Deleted += fallback.Deleted
		result.DeletedRunes += fallback.DeletedRunes
		result.Content = fallback.Content
		if result.DeletedRunes <= originalRunes*15/100 &&
			len(detectChapterManuscriptContractIssues(fallback.Content, nil)) == 0 &&
			len(detectIntraChapterSemanticReplay(splitNarrativeParagraphs(fallback.Content))) == 0 {
			return result, totalInputTokens, totalOutputTokens, nil
		}
	}
	return appliedVolumeAICleanup{}, totalInputTokens, totalOutputTokens,
		fmt.Errorf("sentence cleanup retained semantic event replay after %d total model attempts", maxAttempts)
}

func applySafeResidualSemanticDeletes(
	content string,
	spans []volumeAICleanupSpan,
	protectedTerms []string,
	maxDeleteRunes int,
) (appliedVolumeAICleanup, error) {
	safeSpans := make([]volumeAICleanupSpan, 0, len(spans))
	for _, span := range spans {
		if !canDeleteSemanticReplaySentence(content, span, protectedTerms) {
			continue
		}
		safeSpans = append(safeSpans, span)
	}
	if len(safeSpans) == 0 {
		return appliedVolumeAICleanup{}, fmt.Errorf("no safe residual semantic replay sentences")
	}
	result := appliedVolumeAICleanup{Content: content, Candidate: len(safeSpans)}
	working := content
	for index := len(safeSpans) - 1; index >= 0; index-- {
		span := safeSpans[index]
		spanRunes := utf8.RuneCountInString(span.Text)
		if result.DeletedRunes+spanRunes > maxDeleteRunes ||
			!canDeleteSemanticReplaySentence(working, span, protectedTerms) {
			continue
		}
		working = working[:span.start] + working[span.end:]
		result.Deleted++
		result.DeletedRunes += spanRunes
		if len(detectIntraChapterSemanticReplay(splitNarrativeParagraphs(working))) == 0 {
			result.Content = strings.TrimSpace(volumeThreeNewlinesPattern.ReplaceAllString(working, "\n\n"))
			return result, nil
		}
	}
	if result.DeletedRunes >= maxDeleteRunes {
		return appliedVolumeAICleanup{}, fmt.Errorf("residual semantic replay exceeds the remaining deletion budget")
	}
	return appliedVolumeAICleanup{}, fmt.Errorf("safe residual deletes did not resolve semantic event replay")
}

func retainInvalidVolumeAICleanupActions(
	actions []volumeAICleanupAction,
	pending []volumeAICleanupSpan,
	accepted map[int]volumeAICleanupAction,
	specs []aiFingerprintSpec,
	content string,
	protectedTerms []string,
	allowFinalFallbacks bool,
) ([]volumeAICleanupSpan, error) {
	actionsByID := make(map[int]volumeAICleanupAction, len(actions))
	for _, action := range actions {
		actionsByID[action.ID] = action
	}
	failed := make([]volumeAICleanupSpan, 0, len(pending))
	failures := make([]error, 0, len(pending))
	for _, span := range pending {
		action, ok := actionsByID[span.ID]
		if !ok {
			failed = append(failed, span)
			failures = append(failures, fmt.Errorf("id %d: cleanup response omitted action", span.ID))
			continue
		}
		raw, err := json.Marshal(volumeAICleanupResponse{Actions: []volumeAICleanupAction{action}})
		if err == nil {
			_, err = decodeVolumeAICleanupActions(
				string(raw), []volumeAICleanupSpan{span}, specs, content, protectedTerms,
			)
		}
		if err != nil {
			if allowFinalFallbacks && volumeAICleanupSpanAllowsKeep(span) {
				// Advisory candidates must never make a chapter fail because a
				// provider proposed an unsafe rewording. Three model attempts have
				// already been spent at this point; retain the original sentence and
				// let the subsequent long review report any remaining style concern.
				fallback := volumeAICleanupAction{ID: span.ID, Action: "keep", Text: span.Text}
				fallbackRaw, marshalErr := json.Marshal(volumeAICleanupResponse{
					Actions: []volumeAICleanupAction{fallback},
				})
				if marshalErr == nil {
					_, marshalErr = decodeVolumeAICleanupActions(
						string(fallbackRaw), []volumeAICleanupSpan{span}, specs, content, protectedTerms,
					)
				}
				if marshalErr == nil {
					accepted[span.ID] = fallback
					continue
				}
			}
			if allowFinalFallbacks && canDeleteSemanticReplaySentence(content, span, protectedTerms) {
				fallback := action
				fallback.Action = "delete"
				fallbackRaw, marshalErr := json.Marshal(volumeAICleanupResponse{
					Actions: []volumeAICleanupAction{fallback},
				})
				if marshalErr == nil {
					_, marshalErr = decodeVolumeAICleanupActions(
						string(fallbackRaw), []volumeAICleanupSpan{span}, specs, content, protectedTerms,
					)
				}
				if marshalErr == nil {
					accepted[span.ID] = fallback
					continue
				}
			}
			failed = append(failed, span)
			failures = append(failures, err)
			continue
		}
		accepted[span.ID] = action
	}
	return failed, errors.Join(failures...)
}

func volumeAICleanupPrompt(language string) string {
	preamble := qualityReviewPreamble(language)
	switch normalizeQualityLanguage(language) {
	case "en-US":
		return preamble + `You are the sentence-level final editor at the end of a fiction volume. The user provides programmatically located suspect sentences from one chapter. Each item has a unique id, the source sentence, adjacent context, and matched AI-pattern labels.

Choose rewrite or delete for every sentence. Remove over-explanation, balanced negation, stock reactions, stacked similes, and formulaic conclusions while preserving events, emotional causality, character voice, information gaps, implication, and paragraph continuity. Do not rewrite or expand the chapter. Do not add plot facts or replace plain prose with longer or more ornate language. Only an item with style_hints and without fingerprint_contracts or semantic_replay_contract may use keep when a safe change would alter facts or quote topology; keep.text must reproduce the source sentence exactly.
When fingerprint_contracts are present, remove the matched_fragments without substituting another term from the same pattern; follow the suggestion with a concrete action, object change, choice, or implication. Dialogue wording may change, but its speaker, tone, and intent must remain. Copy quote_signature exactly and in order; an opening quote without a closing quote means the dialogue continues in a later source sentence, so do not add the closing quote.

Hard constraints:
1. Return every id exactly once. action must be rewrite or delete, except an eligible advisory style_hints item may use keep.
2. For rewrite or delete, text must contain a conservative replacement that can directly replace the source. If deletion is unsafe, the program will use this text. For keep, text must exactly equal the source sentence.
3. A rewrite must preserve people, places, objects, numbers, dialogue status, acting subject, chronology, knowledge boundaries, and direct outcomes. It should normally be shorter and add no psychology, explanation, simile, or conclusion.
   Exception for a semantic_replay_contract: repeated objects and handling details already established by the first event may be omitted to satisfy required_reduction; protected names, numbers, and genuinely new direct outcomes must still remain.
4. Use delete only when the sentence is wholly redundant and its removal cannot affect people, events, reference, causality, time, foreshadowing, or adjacent transitions. Never delete dialogue or a sentence containing a number, protected name, pronoun, or event outcome.
5. Return no line breaks, Markdown, explanation, or source field. Return strict JSON only: {"actions":[{"id":1,"action":"rewrite","text":"conservative replacement"}]}.` + volumeAICleanupSemanticReplayPrecedence("en-US")
	case "ja-JP":
		return preamble + `あなたは小説の巻末で文単位の最終編集を行います。ユーザーは、同じ章からプログラムで検出された疑わしい文を提示します。各項目には一意のid、原文、前後の文脈、検出されたAI的パターンのラベルがあります。

各文に rewrite または delete を選んでください。説明過多、対称的な否定、定型反応、重複した比喩、定型的な結論を減らしつつ、出来事、感情の因果、人物の声、情報差、余白、段落の連続性を保持します。章全体を書き直したり膨らませたりせず、新しい出来事を追加せず、素朴な文を長く華美な文に置き換えないでください。style_hintsがありfingerprint_contractsとsemantic_replay_contractがない項目だけは、安全な変更が事実または引用符構造を壊す場合に keep を選べます。keep.textは原文と完全に一致させてください。
fingerprint_contractsがある場合はmatched_fragmentsを残さず、同じパターンの別語にも置き換えず、suggestionに従って具体的な動作、物の変化、選択または余白にします。台詞は語を変えても、話者、調子、意図を保持します。quote_signatureを同じ順序で正確に写し、開始引用符だけなら台詞は後続文まで続くため終了引用符を追加しません。

厳守事項:
1. 各idを一度だけ返し、actionは rewrite または delete に限定します。条件を満たすstyle_hints項目だけは keep を選べます。
2. rewriteまたはdeleteでは、textには原文を直接置換できる保守的な代替文を必ず入れます。削除が安全でない場合、プログラムはこのtextを使用します。keepではtextを原文と完全に一致させます。
3. rewriteでは人物、場所、道具、数字、会話か地の文か、動作主体、時系列、知識範囲、直接の結果を保持します。原則として原文より短くし、心理、説明、比喩、結論を追加しません。
   semantic_replay_contractがある場合は例外として、最初の出来事ですでに示された物や処置の重複をrequired_reductionのために省けます。ただし保護名、数字、新しい直接の結果は保持します。
4. deleteは完全に冗長で、削除しても人物、出来事、指示関係、因果、時間、伏線、前後の接続に影響しない文だけに使います。会話、数字、保護名、代名詞、出来事の結果を含む文は削除しません。
5. 改行、Markdown、説明、原文字段は出力しません。厳密なJSONのみを返します: {"actions":[{"id":1,"action":"rewrite","text":"保守的な代替文"}]}.` + volumeAICleanupSemanticReplayPrecedence("ja-JP")
	default:
		return preamble + `你是小说卷末句级终稿编辑。用户给出同一章内被程序定位的可疑句，每项包含唯一id、原句、相邻句和命中的AI模板标签。

		逐句决定 rewrite 或 delete。目标是删掉刻意解释、成对否定、库存反应、叠加比喻和总结式AI腔，同时保留事件、情绪因果、人物声线、信息差、留白和段落连贯。不要扩写整章，不要补充新剧情，不要把朴素句换成更华丽或更长的修辞。候选若附有fingerprint_contracts，改写不得保留其中matched_fragments，也不要换成同标签的另一流程词；按suggestion改成具体动作、物件变化、选择或留白。候选若附有style_hints，按每项suggestion只修复该句已存在的可读性问题：不要将其理解为要求补充心理独白、解释或新事件。只有同时具备style_hints、且没有fingerprint_contracts和semantic_replay_contract的候选，若任何安全改写都会破坏事实或引号拓扑，才可以选 keep；keep的text必须逐字复制原句。对白可以换词，但必须保持说话人、语气和原有意图。quote_signature必须逐字符按原顺序复制；只有开引号表示对白在后续原句继续，不得擅自补闭引号。除上述受限keep外，即使action选择delete，text也不得照抄原句；短对偶或重复命令要改成一个不含matched_fragments的具体说法，供程序拒绝删除时回退。
		命中“跨段事件处置复演”时，首次事件已在前文保留；本句只留下相较前文真正新增的压力、判断、选择或后果，删除再次发现、再次记录、再次隐藏和再次搁置同一线索的概括。此类候选附有semantic_replay_contract；rewrite必须同时满足其中的max_rewrite_concept_count和max_rewrite_anchor_count，这不是风格建议而是硬上限。先只选一个真正新增的后果或动作，再核对detected_concepts和detected_anchors：不得把原有的证物、异常、记录、藏匿和搁置换词后继续并列罗列，也不要保留超过上限的重复锚点。若这类句子没有数字、专名、对白或新增后果，且相邻句已经承接上下文，优先选择delete；程序仍会执行同段非空和整章最多删除15%的安全校验。命中“生成合同元叙述泄漏”时，删除“本章/本节/任务/推进/收束”等创作过程措辞，改为故事世界内当场可见的动作或压力，不得保留元叙述。

硬边界：
1. 每个id恰好返回一次，action只能是 rewrite 或 delete；仅符合上文条件的建议性style_hints候选可选 keep。
2. rewrite或delete的text都必须给出可直接替换原句的保守改写后备；delete未通过程序安全条件时会自动使用该text。keep的text必须与原句完全相同。
3. rewrite保留原句中的人物、地点、道具、数字、对白属性、动作主体、先后关系、知情边界和直接结果；通常比原句短，不新增心理、解释、比喻或结论。
   semantic_replay_contract是例外：为满足required_reduction，可以省略首次事件已经交代的重复物件和处置细节；受保护专名、数字和真正新增的直接后果仍须保留。
4. 只有完全冗余且删除后不影响人物、事件、指代、因果、时间、伏笔和相邻句衔接的句子才选delete。对白、含数字、专名、指代或事件结果的句子不得删除。
5. 不得输出换行、Markdown、说明或原句字段。只输出严格JSON：{"actions":[{"id":1,"action":"rewrite","text":"保守改写句"}]}。` + volumeAICleanupSemanticReplayPrecedence("zh-CN")
	}
}

func volumeAICleanupSemanticReplayPrecedence(language string) string {
	switch normalizeQualityLanguage(language) {
	case "en-US":
		return `

Semantic-replay precedence: If semantic_replay_contract is present, it overrides the general instruction to preserve objects and handling details. protected_terms is the complete, sentence-local list of names or glossary terms that must remain; retain those terms, numbers, and a genuinely new direct outcome only. Do not keep a generic artifact, its damage, location, inspection, recording, hiding, or shelving merely because it appeared in the source. Choose one new pressure, judgment, action, or outcome at most, then satisfy both max_rewrite_concept_count and max_rewrite_anchor_count. These are hard validation limits, not stylistic advice.`
	case "ja-JP":
		return `

意味反復の優先規則: semantic_replay_contractがある場合、物や処置の詳細を保存する一般則よりこの契約を優先します。protected_termsは、この文に実際に含まれ、残さなければならない固有名・用語の完全な一覧です。残すのはそれら、数字、本当に新しい直接の結果だけです。原文にあったからという理由だけで、一般的な証物、損傷、場所、確認、記録、隠匿、保留を残してはいけません。新しい圧力、判断、行動、結果は多くても一つにし、max_rewrite_concept_countとmax_rewrite_anchor_countの両方を守ってください。これは文体上の提案ではなく、厳格な検証上限です。`
	default:
		return `

语义复演优先规则：出现semantic_replay_contract时，它优先于“保留物件和处置细节”的通用要求。protected_terms是该句实际包含且必须保留的专名或术语完整清单；只保留这些术语、数字和真正新增的直接后果。不得因为原句出现过，就保留普通证物、损坏、位置、检查、记录、藏匿或搁置等重复细节。新增压力、判断、动作或后果至多留一个，并同时满足max_rewrite_concept_count和max_rewrite_anchor_count；这不是文风建议，而是严格校验上限。`
	}
}

func volumeAICleanupRetryInstruction(language string, attempt int, configured int, failure error) string {
	maxAttempts := configuredGenerationAttempts(volumeAICleanupModelAttempts, configured)
	failureReason := "unknown sentence-contract failure"
	if failure != nil {
		failureReason = strings.TrimSpace(strings.ReplaceAll(failure.Error(), "\n", " "))
		failureReason = truncatePromptRunes(failureReason, 240)
	}
	semanticReplayFailure := strings.Contains(failureReason, "semantic categories and anchors") ||
		strings.Contains(failureReason, "语义类别和锚点")
	switch normalizeQualityLanguage(language) {
	case "en-US":
		instruction := "Correct that exact failure, process this batch independently from the source, and do not continue the prior answer."
		if semanticReplayFailure {
			instruction += " This is a hard semantic-replay limit: semantic_replay_contract overrides generic object preservation. Retain protected_terms, numbers, and at most one genuinely new consequence or action, then stay at or below both max_rewrite_* counts. A partial reduction is still invalid."
		}
		return fmt.Sprintf("\n\nThe prior output failed validation: %s (final attempt %d/%d). %s", failureReason, attempt, maxAttempts, instruction)
	case "ja-JP":
		instruction := "この失敗を修正し、前回の出力を続けず、原文から本バッチを独立して処理してください。"
		if semanticReplayFailure {
			instruction += " これは厳格な意味反復の上限です。semantic_replay_contractは物の保存より優先します。protected_terms、数字、新しい結果または行動を一つだけ残し、semantic_replay_contractの両方のmax_rewrite_*以下にしてください。片方だけ減らしても無効です。"
		}
		return fmt.Sprintf("\n\n前回の出力は検証に失敗しました: %s（最終稿の試行 %d/%d）。%s", failureReason, attempt, maxAttempts, instruction)
	default:
		instruction := "针对该失败修正，重新独立处理本批，不要续写上次输出。"
		if semanticReplayFailure {
			instruction += "这是严格的语义复演上限：semantic_replay_contract优先于普通物件保留，只保留protected_terms、数字和一个真正新增的后果或动作，并同时不超过semantic_replay_contract里的两个max_rewrite_*数量；只减少其中一项仍会失败。"
		}
		return fmt.Sprintf("\n\n上次输出未通过校验：%s（第%d/%d次终稿尝试）。%s", failureReason, attempt, maxAttempts, instruction)
	}
}
