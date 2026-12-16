package services

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/novelbuilder/backend/internal/models"
)

func ValidateGenerateChapterRequest(req models.GenerateChapterRequest) error {
	if req.ChapterNum < 0 || req.ChapterNum > 10_000_000 {
		return fmt.Errorf("chapter_num must be between 0 and 10000000")
	}
	if req.ChapterWordsMin < 0 || req.ChapterWordsMin > 20_000 ||
		req.ChapterWordsMax < 0 || req.ChapterWordsMax > 20_000 {
		return fmt.Errorf("chapter word limits must be between 0 and 20000")
	}
	if req.ChapterWordsMin > 0 && req.ChapterWordsMax > 0 && req.ChapterWordsMin > req.ChapterWordsMax {
		return fmt.Errorf("chapter_words_min cannot exceed chapter_words_max")
	}
	if req.EndHookStrength < 0 || req.EndHookStrength > 10 {
		return fmt.Errorf("end_hook_strength must be between 0 and 10")
	}
	if math.IsNaN(req.TensionLevel) || math.IsInf(req.TensionLevel, 0) || req.TensionLevel < 0 || req.TensionLevel > 10 {
		return fmt.Errorf("tension_level must be between 0 and 10")
	}
	limits := []struct {
		name  string
		value string
		max   int
	}{
		{name: "narrative_order", value: req.NarrativeOrder, max: 100},
		{name: "pov_character", value: req.POVCharacter, max: 200},
		{name: "target_pace", value: req.TargetPace, max: 100},
		{name: "end_hook_type", value: req.EndHookType, max: 100},
		{name: "context_hint", value: req.ContextHint, max: 10_000},
	}
	for _, field := range limits {
		if utf8.RuneCountInString(field.value) > field.max {
			return fmt.Errorf("%s exceeds %d characters", field.name, field.max)
		}
	}
	if err := validateChapterManuscriptConstraints(req.ManuscriptConstraints); err != nil {
		return err
	}
	return nil
}

func validateChapterManuscriptConstraints(constraints *models.ChapterManuscriptConstraints) error {
	if constraints == nil {
		return nil
	}
	if constraints.ParagraphsMin < 0 || constraints.ParagraphsMin > 500 ||
		constraints.ParagraphsMax < 0 || constraints.ParagraphsMax > 500 {
		return fmt.Errorf("manuscript paragraph limits must be between 0 and 500")
	}
	if constraints.ParagraphsMin > 0 && constraints.ParagraphsMax > 0 &&
		constraints.ParagraphsMin > constraints.ParagraphsMax {
		return fmt.Errorf("manuscript paragraphs_min cannot exceed paragraphs_max")
	}
	if utf8.RuneCountInString(constraints.RequiredFinalParagraph) > 1_000 {
		return fmt.Errorf("manuscript required_final_paragraph exceeds 1000 characters")
	}
	if len(constraints.RequiredTerms) > 64 || len(constraints.ForbiddenTerms) > 64 ||
		len(constraints.RequiredFirstParagraphTerms) > 64 || len(constraints.ForbiddenDialogueSpeakers) > 64 ||
		len(constraints.RequiredPenultimateTerms) > 64 || len(constraints.ForbiddenPenultimateTerms) > 64 {
		return fmt.Errorf("each manuscript term constraint supports at most 64 entries")
	}

	required := make(map[string]struct{}, len(constraints.RequiredTerms))
	for _, term := range constraints.RequiredTerms {
		term = strings.TrimSpace(term)
		if term == "" || utf8.RuneCountInString(term) > 100 {
			return fmt.Errorf("each manuscript required term must contain 1 to 100 characters")
		}
		required[term] = struct{}{}
	}
	for _, term := range constraints.ForbiddenTerms {
		term = strings.TrimSpace(term)
		if term == "" || utf8.RuneCountInString(term) > 100 {
			return fmt.Errorf("each manuscript forbidden term must contain 1 to 100 characters")
		}
		if _, conflicts := required[term]; conflicts {
			return fmt.Errorf("manuscript term %q cannot be both required and forbidden", term)
		}
		if final := strings.TrimSpace(constraints.RequiredFinalParagraph); final != "" &&
			strings.Contains(final, term) {
			return fmt.Errorf("required final paragraph contains forbidden manuscript term %q", term)
		}
	}
	for _, term := range constraints.RequiredFirstParagraphTerms {
		term = strings.TrimSpace(term)
		if term == "" || utf8.RuneCountInString(term) > 100 {
			return fmt.Errorf("each manuscript first-paragraph required term must contain 1 to 100 characters")
		}
		for _, forbidden := range constraints.ForbiddenTerms {
			if term == strings.TrimSpace(forbidden) {
				return fmt.Errorf("manuscript first-paragraph term %q cannot be globally forbidden", term)
			}
		}
	}
	for _, speaker := range constraints.ForbiddenDialogueSpeakers {
		speaker = strings.TrimSpace(speaker)
		if speaker == "" || utf8.RuneCountInString(speaker) > 100 {
			return fmt.Errorf("each manuscript forbidden dialogue speaker must contain 1 to 100 characters")
		}
	}
	penultimateRequired := make(map[string]struct{}, len(constraints.RequiredPenultimateTerms))
	for _, term := range constraints.RequiredPenultimateTerms {
		term = strings.TrimSpace(term)
		if term == "" || utf8.RuneCountInString(term) > 100 {
			return fmt.Errorf("each manuscript penultimate required term must contain 1 to 100 characters")
		}
		for _, forbidden := range constraints.ForbiddenTerms {
			if term == strings.TrimSpace(forbidden) {
				return fmt.Errorf("manuscript penultimate term %q cannot be globally forbidden", term)
			}
		}
		penultimateRequired[term] = struct{}{}
	}
	for _, term := range constraints.ForbiddenPenultimateTerms {
		term = strings.TrimSpace(term)
		if term == "" || utf8.RuneCountInString(term) > 100 {
			return fmt.Errorf("each manuscript penultimate forbidden term must contain 1 to 100 characters")
		}
		if _, conflicts := penultimateRequired[term]; conflicts {
			return fmt.Errorf("manuscript penultimate term %q cannot be both required and forbidden", term)
		}
	}
	if constraints.ParagraphsMax == 1 &&
		(len(constraints.RequiredPenultimateTerms) > 0 || len(constraints.ForbiddenPenultimateTerms) > 0) {
		return fmt.Errorf("manuscript penultimate constraints require at least two paragraphs")
	}
	return nil
}

func chapterQualityRetryRequest(base models.GenerateChapterRequest, report *models.QualityReport) models.GenerateChapterRequest {
	if report == nil || len(report.Issues) == 0 {
		return base
	}
	var feedback strings.Builder
	feedback.WriteString(qualityRetryContextPrefix + "重写时必须逐项修复以下问题，不要解释修复过程：\n")
	if contract := formatChapterManuscriptConstraints(base.ManuscriptConstraints); contract != "" {
		feedback.WriteString("【机器硬合同：先满足以下逐项校验，再处理主观审稿意见】\n")
		feedback.WriteString(contract)
		feedback.WriteString("\n")
	}
	feedback.WriteString("审稿建议只表示问题方向，不是必须照抄的改写句。优先做减法、合并重复信息或重写人物因果；不得把简单俗套机械替换成更华丽的比喻、更多形容词、库存生理反应或额外心理解释。\n")
	added := 0
	for _, issue := range prioritizedQualityIssues(report.Issues) {
		if added >= 10 || feedback.Len() >= 6000 {
			break
		}
		if !qualityIssueRequiresProseRewrite(issue) {
			continue
		}
		message := strings.TrimSpace(issue.Message)
		suggestion := qualityRewriteSuggestion(issue)
		if message == "" && suggestion == "" {
			continue
		}
		added++
		fmt.Fprintf(&feedback, "%d. %s", added, message)
		if suggestion != "" {
			feedback.WriteString("；建议：")
			feedback.WriteString(suggestion)
		}
		feedback.WriteString("\n")
	}
	if added == 0 {
		return base
	}
	original := strings.TrimSpace(base.ContextHint)
	if original != "" {
		base.ContextHint = feedback.String() + "\n" + qualityRetryOriginalContextMarker + "\n" + original
	} else {
		base.ContextHint = feedback.String()
	}
	if runes := []rune(base.ContextHint); len(runes) > 10_000 {
		base.ContextHint = string(runes[:10_000])
	}
	return base
}

func qualityRewriteSuggestion(issue models.QualityIssue) string {
	switch strings.ToLower(strings.TrimSpace(issue.Type)) {
	case "description", "dialogue", "emotion", "exposition", "paragraph", "narrative_summary", "pacing",
		"ai_smell", "ai_detection":
		// Subjective reviewers often include a polished replacement sentence or
		// prescribe sighs, pauses, similes, and short lines. Those examples are
		// useful to a human editor but become fresh templates when fed back to the
		// generator. The issue evidence plus the shared subtraction-first contract
		// is sufficient for automatic revision.
		return ""
	default:
		return strings.TrimSpace(issue.Suggestion)
	}
}

func qualityIssueRequiresProseRewrite(issue models.QualityIssue) bool {
	if qualityIssueDeferredToVolumeCleanup(issue) {
		return false
	}
	issueType := strings.ToLower(strings.TrimSpace(issue.Type))
	switch issueType {
	case "reward", "reward_density", "reward_evidence", "review_integrity":
		return false
	}
	description := strings.ToLower(strings.TrimSpace(issue.Message + " " + issue.Suggestion))
	return !isDerivedStateSyncIssue(description)
}

func qualityIssueDeferredToVolumeCleanup(issue models.QualityIssue) bool {
	issueType := strings.ToLower(strings.TrimSpace(issue.Type))
	if issueType == "ai_fingerprint" && strings.EqualFold(strings.TrimSpace(issue.Severity), "critical") {
		// Ordinary sentence-level fingerprints are cleaned once at volume end.
		// Severe whole-chapter saturation is different: carrying it forward primes
		// summaries, reviews and auto-extracted clues before volume cleanup can run.
		return false
	}
	switch issueType {
	case "ai_fingerprint", "ai_threshold", "ai_smell", "ai_detection", "simile_density",
		"intra_chapter_semantic_replay":
		return true
	}
	if strings.EqualFold(strings.TrimSpace(issue.Severity), "critical") {
		return false
	}
	switch issueType {
	case "description", "dialogue", "dialogue_overuse", "dialogue_interrogation_chain",
		"dialogue_speaker_clarity", "exposition", "paragraph", "narrative_summary",
		"chronicle_summary", "pacing", "ending_summary":
		return true
	default:
		return false
	}
}

func prioritizedQualityIssues(issues []models.QualityIssue) []models.QualityIssue {
	ordered := append([]models.QualityIssue(nil), issues...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return qualityIssuePriority(ordered[i]) < qualityIssuePriority(ordered[j])
	})
	return ordered
}

func qualityIssuePriority(issue models.QualityIssue) int {
	priority := 200
	switch strings.ToLower(strings.TrimSpace(issue.Severity)) {
	case "critical":
		priority = 0
	case "warning":
		priority = 100
	}
	issueType := strings.ToLower(strings.TrimSpace(issue.Type))
	if strings.HasPrefix(issueType, "manuscript_") {
		// Exact paragraph, term, and ending contracts are machine-verifiable.
		// They must never be crowded out by subjective prose observations in the
		// bounded retry context.
		priority -= 80
	}
	switch issueType {
	case "ai_threshold", "originality_threshold":
		priority -= 30
	case "hook_strength":
		priority -= 20
	case "logic", "character", "timeline", "continuity", "outline_deviation", "foreshadowing", "resource":
		// Story-contract and state failures must survive the bounded retry
		// context even when a model calibrated them as info. Style cleanup cannot
		// compensate for a missing event result or an impossible character state.
		if priority > 50 {
			priority = 50
		}
	}
	switch issueType {
	case "description", "dialogue", "emotion", "exposition", "paragraph", "narrative_summary", "pacing":
		// These dimensions describe the actual reading experience. Reserve room
		// for them in the bounded rewrite context even when a reviewer calibrated
		// the finding as info; critical findings still retain priority zero.
		if priority > 90 {
			priority = 90
		}
	}
	return priority
}
