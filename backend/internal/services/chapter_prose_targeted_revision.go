package services

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/novelbuilder/backend/internal/gateway"
)

const targetedFingerprintBatchSize = 8
const targetedFingerprintMaximumSpans = 32
const targetedSimileKeepCount = 6

const targetedDenseSimileLabel = "过密比喻标记"

type targetedFingerprintSpan struct {
	ID   int    `json:"id"`
	Text string `json:"text"`
}

type targetedFingerprintRevisionResponse struct {
	Revisions []targetedFingerprintSpan `json:"revisions"`
}

func (s *ChapterService) reviseCriticalFingerprintSpans(
	ctx context.Context,
	content string,
	wordsMin, wordsMax int,
	requiredAnchors []string,
	language string,
	llmConfig map[string]interface{},
) (string, int, int, bool, error) {
	if !isChineseQualityLanguage(language) {
		return content, 0, 0, false, nil
	}
	model := strings.ToLower(strings.TrimSpace(fmt.Sprint(llmConfig["model"])))
	if !gateway.IsLongReasoningModel(model) {
		return content, 0, 0, false, nil
	}
	specs := criticalFingerprintSpecs(content)
	if len(specs) == 0 {
		return content, 0, 0, false, nil
	}
	spans := collectTargetedFingerprintSpans(content, specs)
	if len(spans) == 0 {
		return content, 0, 0, false, fmt.Errorf("critical fingerprint patterns have no localizable sentences")
	}
	if len(spans) > targetedFingerprintMaximumSpans {
		return content, 0, 0, false, fmt.Errorf(
			"%d local fingerprint spans exceed the bounded limit %d",
			len(spans), targetedFingerprintMaximumSpans,
		)
	}

	working := content
	totalInputTokens := 0
	totalOutputTokens := 0
	searchFrom := 0
	for start := 0; start < len(spans); start += targetedFingerprintBatchSize {
		end := min(len(spans), start+targetedFingerprintBatchSize)
		batch := spans[start:end]
		payload, err := json.Marshal(map[string]interface{}{"sentences": batch})
		if err != nil {
			return content, totalInputTokens, totalOutputTokens, false, err
		}
		response, err := s.ai.ChatWithConfig(ctx, gateway.ChatRequest{
			Task:            "chapter_fingerprint_revision",
			MaxTokens:       4_096,
			Temperature:     0.2,
			ReasoningEffort: "low",
			Messages: []gateway.ChatMessage{
				{Role: "system", Content: targetedFingerprintRevisionPrompt(language)},
				{Role: "user", Content: string(payload)},
			},
		}, llmConfig)
		if err != nil {
			return content, totalInputTokens, totalOutputTokens, false,
				fmt.Errorf("repair sentence batch %d: %w", start/targetedFingerprintBatchSize+1, err)
		}
		totalInputTokens += response.InputTokens
		totalOutputTokens += response.OutputTokens
		revisions, err := decodeTargetedFingerprintRevisions(response.Content, batch, specs)
		if err != nil {
			return content, totalInputTokens, totalOutputTokens, false,
				fmt.Errorf("validate sentence batch %d: %w", start/targetedFingerprintBatchSize+1, err)
		}
		for _, source := range batch {
			replacement := revisions[source.ID]
			relative := strings.Index(working[searchFrom:], source.Text)
			if relative < 0 {
				return content, totalInputTokens, totalOutputTokens, false,
					fmt.Errorf("sentence %d is no longer replaceable", source.ID)
			}
			start := searchFrom + relative
			working = working[:start] + replacement + working[start+len(source.Text):]
			searchFrom = start + len(replacement)
		}
	}

	if accepted, reason := acceptTargetedFingerprintCandidateWithAnchors(
		content, working, wordsMin, wordsMax, requiredAnchors, language,
	); !accepted {
		return content, totalInputTokens, totalOutputTokens, false,
			fmt.Errorf("targeted candidate rejected: %s", reason)
	}
	return working, totalInputTokens, totalOutputTokens, true, nil
}

func acceptTargetedFingerprintCandidateWithAnchors(
	source, candidate string,
	wordsMin, wordsMax int,
	requiredAnchors []string,
	language string,
) (bool, string) {
	if remaining := criticalFingerprintSpecs(candidate); len(remaining) > 0 {
		labels := make([]string, 0, len(remaining))
		for _, spec := range remaining {
			labels = append(labels, spec.Label)
		}
		return false, "candidate retains critical fingerprints: " + strings.Join(labels, ", ")
	}
	return acceptProseRevisionCandidateWithAnchors(
		source, candidate, wordsMin, wordsMax, requiredAnchors, false, 0, language,
	)
}

func targetedFingerprintRevisionPrompt(language string) string {
	return qualityReviewPreamble(language) + `你是中文小说的句级终稿编辑。用户会给出JSON对象，sentences数组中的每项都有id和一条从同一章逐字截取的句子。

只改这些句子的句法，清除高频“不是X，而是Y”“不是X，是Y”“不是X，更像Y”“没有X，也没有Y”、叠加比喻、解释性结论或其他已命中的固定AI模板。优先直接陈述真正成立的事实，删掉已经能从现场推断的反面解释；需要保留对比时，用人物动作、有限判断、口误或现场证据自然承载，不得换成另一组成对辨析。
若句子因全章“像是/仿佛/犹如”等比喻标记过密而进入本批，优先删掉意象并保留其承载的具体事实、动作或有限感知；不得只换一个比喻词，也不得补写更华丽的无标记暗喻。

硬边界：
1. 每个id必须恰好返回一次；不得合并、拆分、遗漏或新增id。
2. 保留原句中的人物、地点、道具、数字、动作主体、先后关系、知情边界和直接结果；不新增事件、心理、比喻、对白或解释。
3. 对话仍是对话，叙述仍是叙述；保留必要引号和句末标点，不输出换行。
4. replacement通常应更短；不得包含“不是……是……”“不是X，而是Y”“不是X，更像Y”“没有X，也没有Y”或同义排比模板。
5. 只输出严格JSON：{"revisions":[{"id":1,"text":"修订句"}]}。不得输出Markdown、说明或原句字段。`
}

func criticalFingerprintSpecs(content string) []aiFingerprintSpec {
	specs := make([]aiFingerprintSpec, 0, len(aiFingerprintSpecs)+1)
	for _, spec := range aiFingerprintSpecs {
		count := countFingerprintPattern(content, spec)
		if count < spec.Threshold {
			continue
		}
		critical := strings.EqualFold(strings.TrimSpace(spec.Severity), "critical")
		if spec.HardLimit > 0 && count >= spec.HardLimit {
			critical = true
		}
		if critical {
			specs = append(specs, spec)
		}
	}
	for _, issue := range detectProseStructureIssues(content, "zh-CN") {
		if issue.Type == "simile_density" && strings.EqualFold(issue.Severity, "critical") {
			specs = append(specs, aiFingerprintSpec{
				Label:      targetedDenseSimileLabel,
				Pattern:    preciseSimilePattern.String(),
				Regex:      true,
				Threshold:  1,
				Severity:   "critical",
				Suggestion: "保留少量真正承担人物判断或场景压力的意象，其余改为直接可观察事实。",
			})
			break
		}
	}
	return specs
}

func collectTargetedFingerprintSpans(content string, specs []aiFingerprintSpec) []targetedFingerprintSpan {
	if strings.TrimSpace(content) == "" || len(specs) == 0 {
		return nil
	}
	spans := make([]targetedFingerprintSpan, 0)
	denseSimileSeen := 0
	for _, sentence := range splitTargetedFingerprintSentences(content) {
		matched := false
		for _, spec := range specs {
			if spec.Label == targetedDenseSimileLabel {
				count := countPreciseSimileMarkers(sentence)
				if count == 0 {
					continue
				}
				denseSimileSeen += count
				if denseSimileSeen > targetedSimileKeepCount {
					matched = true
					break
				}
				continue
			}
			if fingerprintSpecMatches(sentence, spec) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		spans = append(spans, targetedFingerprintSpan{ID: len(spans) + 1, Text: sentence})
	}
	return spans
}

func splitTargetedFingerprintSentences(content string) []string {
	spans := make([]string, 0)
	start := 0
	for index, r := range content {
		if !strings.ContainsRune("。！？!?\n", r) {
			continue
		}
		end := index + utf8.RuneLen(r)
		if sentence := strings.TrimSpace(content[start:end]); sentence != "" {
			spans = append(spans, sentence)
		}
		start = end
	}
	if start < len(content) {
		if sentence := strings.TrimSpace(content[start:]); sentence != "" {
			spans = append(spans, sentence)
		}
	}
	return spans
}

func fingerprintSpecMatches(content string, spec aiFingerprintSpec) bool {
	if !spec.Regex {
		return spec.Pattern != "" && strings.Contains(content, spec.Pattern)
	}
	re, err := regexp.Compile(spec.Pattern)
	return err == nil && re.MatchString(content)
}

func decodeTargetedFingerprintRevisions(
	content string,
	requested []targetedFingerprintSpan,
	specs []aiFingerprintSpec,
) (map[int]string, error) {
	var response targetedFingerprintRevisionResponse
	if err := json.Unmarshal([]byte(extractJSON(content)), &response); err != nil {
		return nil, fmt.Errorf("parse revision JSON: %w", err)
	}
	requestedByID := make(map[int]string, len(requested))
	for _, span := range requested {
		requestedByID[span.ID] = span.Text
	}
	revisions := make(map[int]string, len(response.Revisions))
	for _, revision := range response.Revisions {
		source, exists := requestedByID[revision.ID]
		if !exists {
			return nil, fmt.Errorf("response contains unknown id %d", revision.ID)
		}
		if _, duplicate := revisions[revision.ID]; duplicate {
			return nil, fmt.Errorf("response repeats id %d", revision.ID)
		}
		replacement := strings.TrimSpace(revision.Text)
		if err := validateTargetedFingerprintReplacement(source, replacement, specs); err != nil {
			return nil, fmt.Errorf("id %d: %w", revision.ID, err)
		}
		revisions[revision.ID] = replacement
	}
	if len(revisions) != len(requestedByID) {
		missing := make([]int, 0)
		for id := range requestedByID {
			if _, exists := revisions[id]; !exists {
				missing = append(missing, id)
			}
		}
		sort.Ints(missing)
		return nil, fmt.Errorf("response omitted ids %v", missing)
	}
	return revisions, nil
}

func validateTargetedFingerprintReplacement(source, replacement string, specs []aiFingerprintSpec) error {
	if replacement == "" || replacement == strings.TrimSpace(source) {
		return fmt.Errorf("replacement is empty or unchanged")
	}
	if strings.ContainsAny(replacement, "\r\n") || hasProseRevisionWrapper(replacement) {
		return fmt.Errorf("replacement contains a wrapper or line break")
	}
	sourceRunes := utf8.RuneCountInString(source)
	replacementRunes := utf8.RuneCountInString(replacement)
	if replacementRunes < max(4, sourceRunes/4) || replacementRunes > sourceRunes*3/2+24 {
		return fmt.Errorf("replacement length %d is unsafe for source length %d", replacementRunes, sourceRunes)
	}
	for _, spec := range specs {
		if fingerprintSpecMatches(replacement, spec) {
			return fmt.Errorf("replacement retains %s", spec.Label)
		}
	}
	for _, anchor := range stableProseNumberAnchors(source) {
		if !strings.Contains(replacement, anchor) {
			return fmt.Errorf("replacement removed numeric anchor %q", anchor)
		}
	}
	if terminal := lastTargetedTerminal(source); terminal != 0 && lastTargetedTerminal(replacement) == 0 {
		return fmt.Errorf("replacement removed sentence-ending punctuation")
	}
	return nil
}

func lastTargetedTerminal(content string) rune {
	runes := []rune(strings.TrimSpace(content))
	if len(runes) == 0 {
		return 0
	}
	last := runes[len(runes)-1]
	if unicode.IsPunct(last) || strings.ContainsRune("。！？!?", last) {
		return last
	}
	return 0
}
