package services

import (
	"encoding/json"
	"fmt"
	"math/bits"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	// A model request handles at most this many candidates. Chapters with more
	// candidates continue in subsequent bounded requests rather than failing a
	// whole volume; each request retains the configured final-draft attempt cap.
	volumeAICleanupBatchSize        = 16
	volumeAICleanupSimilesPerVolume = 6
	volumeEnglishDenseSimileLabel   = "英文比喻标记过密"
	volumeJapaneseDenseSimileLabel  = "日文比喻标记过密"
	volumeGenerationContractLabel   = "生成合同元叙述泄漏"
	volumeAbstractSummaryLabel      = "抽象关系风险总结"
	volumeEmotionLabel              = "标签式情绪归纳"
	volumeDialogueChainLabel        = "问答解释链"
)

type volumeAICleanupChapter struct {
	ID          string
	ProjectID   string
	ChapterNum  int
	Title       string
	Content     string
	Version     int
	Status      string
	PostProcess string
	CleanupNote string
}

type volumeAICleanupSpan struct {
	ID             int                                    `json:"id"`
	Text           string                                 `json:"text"`
	Before         string                                 `json:"context_before,omitempty"`
	After          string                                 `json:"context_after,omitempty"`
	MatchedLabels  []string                               `json:"matched_labels"`
	Fingerprints   []volumeAICleanupFingerprintContract   `json:"fingerprint_contracts,omitempty"`
	StyleHints     []volumeAICleanupStyleHint             `json:"style_hints,omitempty"`
	SemanticReplay *volumeAICleanupSemanticReplayContract `json:"semantic_replay_contract,omitempty"`
	ProtectedTerms []string                               `json:"protected_terms,omitempty"`
	QuoteSignature string                                 `json:"quote_signature,omitempty"`
	start          int
	end            int
}

type volumeAICleanupFingerprintContract struct {
	Label            string   `json:"label"`
	MatchedFragments []string `json:"matched_fragments"`
	Suggestion       string   `json:"suggestion"`
}

// volumeAICleanupStyleHint is intentionally advisory rather than a new
// lexical fingerprint. It narrows the sentence editor to a documented
// readability failure without pretending that a general narrative choice can
// be proven wrong by a single regular expression.
type volumeAICleanupStyleHint struct {
	Label      string `json:"label"`
	Suggestion string `json:"suggestion"`
}

type volumeAICleanupSemanticReplayContract struct {
	SourceConceptCount int      `json:"source_concept_count"`
	SourceAnchorCount  int      `json:"source_anchor_count"`
	MaxRewriteConcepts int      `json:"max_rewrite_concept_count"`
	MaxRewriteAnchors  int      `json:"max_rewrite_anchor_count"`
	DetectedConcepts   []string `json:"detected_concepts"`
	DetectedAnchors    []string `json:"detected_anchors"`
	RequiredReduction  string   `json:"required_reduction"`
}

type volumeAICleanupAction struct {
	ID     int    `json:"id"`
	Action string `json:"action"`
	Text   string `json:"text"`
}

type volumeAICleanupResponse struct {
	Actions []volumeAICleanupAction `json:"actions"`
}

type appliedVolumeAICleanup struct {
	Content      string
	Candidate    int
	Rewritten    int
	Deleted      int
	DeletedRunes int
	Skipped      int
}

// volumeAICleanupSpanAllowsKeep reserves an explicit no-op for advisory
// terminal style hints. Lexical fingerprints, semantic replay, and generated
// manuscript-contract leaks remain mandatory edits: accepting an unchanged
// response for those would make their deterministic gate meaningless.
func volumeAICleanupSpanAllowsKeep(span volumeAICleanupSpan) bool {
	if len(span.StyleHints) == 0 || len(span.Fingerprints) > 0 || span.SemanticReplay != nil {
		return false
	}
	for _, label := range span.MatchedLabels {
		if label == volumeGenerationContractLabel || label == semanticReplayCleanupLabel {
			return false
		}
	}
	return true
}

// withVolumeAICleanupSpanProtectedTerms keeps the model payload compact and
// unambiguous: a sentence sees only the protected names or glossary entries it
// actually contains. Generic scene objects are deliberately not elevated to
// protected terms, so a semantic-replay rewrite can remove repeated handling.
func withVolumeAICleanupSpanProtectedTerms(
	spans []volumeAICleanupSpan,
	protectedTerms []string,
) []volumeAICleanupSpan {
	if len(spans) == 0 || len(protectedTerms) == 0 {
		return spans
	}
	result := append([]volumeAICleanupSpan(nil), spans...)
	for index := range result {
		seen := make(map[string]struct{})
		terms := make([]string, 0)
		for _, term := range protectedTerms {
			term = strings.TrimSpace(term)
			if utf8.RuneCountInString(term) < 2 || !strings.Contains(result[index].Text, term) {
				continue
			}
			if _, duplicate := seen[term]; duplicate {
				continue
			}
			seen[term] = struct{}{}
			terms = append(terms, term)
		}
		sort.Strings(terms)
		result[index].ProtectedTerms = terms
	}
	return result
}

var (
	volumeDeleteExplanationPattern    = regexp.MustCompile(`^(?:换句话说|也就是说|显然|毫无疑问|这(?:就)?(?:意味着|说明|证明)|那(?:就)?(?:意味着|说明|证明))`)
	volumeDeleteRiskPattern           = regexp.MustCompile(`(?:因为|所以|因此|于是|导致|结果|但是|然而|可是|却|随后|接着|之后|后来|次日|翌日|第二天|当时|此前|最终|终于|发现|决定|答应|拒绝|离开|到达|死亡|杀死|受伤|失踪|背叛|获得|失去|打开|关闭|交给|带走|返回|记起|忘记|知道|明白)`)
	volumeSemanticDeleteRiskPattern   = regexp.MustCompile(`(?:因为|所以|因此|于是|导致|结果|随后|接着|之后|后来|次日|翌日|第二天|最终|终于|决定|答应|拒绝|离开|到达|死亡|杀死|受伤|失踪|背叛|获得|失去|打开|关闭|交给|带走|返回|记起|忘记|知道|明白)`)
	volumeDeletePronounPattern        = regexp.MustCompile(`(?:他|她|它|我|你|您|他们|她们|它们|我们|你们|自己|对方|此人|那人)`)
	volumeDeletePairedNegationPattern = regexp.MustCompile(`(?:没有[^。！？\n]{0,20}[，,；;][^。！？\n]{0,8}(?:也|更)?没有|不是[^。！？\n]{1,18}[，,；;]\s*(?:也)?不是)`)
	volumeThreeNewlinesPattern        = regexp.MustCompile(`\n[\t ]*\n[\t ]*\n+`)
	volumeAbstractSummaryPattern      = regexp.MustCompile(`(?:关系|信任|局势|悬念|风险|代价|后果|压力|冲突|距离)[^。！？\n]{0,24}(?:更(?:为|加)|变得|收紧|紧绷|脆弱|未决|悬(?:于|在)|拉紧|无法(?:消解|回避)|压(?:住|低)|逼近)|(?:现场|屋内|三人(?:之间|间))[^。！？\n]{0,36}(?:紧张|警觉|距离|信任|关系|风险|后果|未决|脆弱)`)
	volumeEmotionSummaryPattern       = regexp.MustCompile(`(?:眼(?:中|神)|脸上|神情|语气|动作|呼吸|肩(?:背|头)|手指|指节|目光|视线)[^。！？\n]{0,16}(?:警觉|警惕|不安|犹豫|迟疑|紧张|坚定|执着|冷峻|恐惧|焦虑|担忧|戒备)[^。！？\n]{0,20}(?:交织|显(?:得|露)|未曾|仍(?:然|旧)|依旧|不再|收紧|无处可藏|更(?:为|加))`)
	volumeDialogueQuestionPattern     = regexp.MustCompile(`[“"「『][^”"」』]{0,160}[？?]`)
)

var volumeEnglishAIFingerprintSpecs = []aiFingerprintSpec{
	{
		Label:   "英文成对否定模板",
		Pattern: `(?i)(?:\bno\b[^.!?\n]{1,40}[,;]\s*(?:and\s+)?\bno\b|\bnot\b[^.!?\n]{1,48}[,;]\s*(?:(?:and|but|nor)\s+)?(?:it\s+was\s+|he\s+was\s+|she\s+was\s+|they\s+were\s+)?\bnot\b)`,
		Regex:   true, Threshold: 2, HardLimit: 4, Severity: "warning",
		Suggestion: "Keep one observable absence or contradiction instead of a balanced not-X/not-Y explanation.",
	},
	{
		Label:   "英文解释性结论",
		Pattern: `(?i)\b(?:in other words|obviously|clearly|(?:this|that|it) (?:meant|means|showed|shows|proved|proves))\b`,
		Regex:   true, Threshold: 4, HardLimit: 8, Severity: "warning",
		Suggestion: "Remove conclusions already implied by action or evidence; retain a character judgment only when it changes the next choice.",
	},
	{
		Label:   "英文库存反应",
		Pattern: `(?i)\b(?:heart skipped a beat|eyes widened|let out a breath (?:he|she|they) (?:did not|didn't) know (?:he|she|they) (?:was|were) holding)\b`,
		Regex:   true, Threshold: 2, HardLimit: 4, Severity: "warning",
		Suggestion: "Replace stock bodily reactions with the existing stimulus, biased attention, choice, or consequence.",
	},
	{
		Label:   "英文模板化收尾",
		Pattern: `(?i)\b(?:this was only the beginning|fate's wheels? (?:began|started) to turn|a new chapter (?:was|had) begun|the real journey (?:was|had) just begun)\b`,
		Regex:   true, Threshold: 1, HardLimit: 2, Severity: "critical",
		Suggestion: "End on the chapter's actual choice, consequence, relationship shift, or information change instead of a narrator teaser.",
	},
	{
		Label:   volumeEnglishDenseSimileLabel,
		Pattern: `(?i)\b(?:as if|as though|like (?:a|an|the|it|he|she|they|someone|something))\b`,
		Regex:   true, Threshold: simileDensityWarningCount, HardLimit: simileDensityCriticalCount, Severity: "warning",
		Suggestion: "Keep only images that change perception or pressure; remove decorative or repeated comparisons.",
	},
}

var volumeJapaneseAIFingerprintSpecs = []aiFingerprintSpec{
	{
		Label:   "日文成对否定模板",
		Pattern: `(?:ではなく|じゃなく|でもなく)[^。！？\n]{1,32}(?:ではなく|じゃなく|でもない|でもなかった)`,
		Regex:   true, Threshold: 2, HardLimit: 4, Severity: "warning",
		Suggestion: "対称的な否定の列挙を避け、人物が知覚できる一つの違和感や行動だけを残す。",
	},
	{
		Label:   "日文解释性结论",
		Pattern: `(?:つまり|言い換えれば|明らかに|これは[^。！？\n]{0,16}(?:意味していた|意味する|示していた|示す))`,
		Regex:   true, Threshold: 4, HardLimit: 8, Severity: "warning",
		Suggestion: "行動や証拠から読者が判断できる結論を削り、次の選択を変える認識だけを残す。",
	},
	{
		Label:   "日文库存反应",
		Pattern: `(?:息を呑んだ|心臓が一拍跳ねた|目を見開いた|口元に[^。！？\n]{0,12}笑み)`,
		Regex:   true, Threshold: 2, HardLimit: 4, Severity: "warning",
		Suggestion: "定型的な身体反応ではなく、既存の刺激、注意の偏り、選択と結果で感情を示す。",
	},
	{
		Label:   "日文模板化收尾",
		Pattern: `(?:これはまだ始まりに過ぎなかった|運命の歯車が回り始め|新たな物語が始ま|本当の旅はこれから)`,
		Regex:   true, Threshold: 1, HardLimit: 2, Severity: "critical",
		Suggestion: "語り手の予告ではなく、その章で実際に起きた選択、結果、関係や情報の変化で終える。",
	},
	{
		Label:   volumeJapaneseDenseSimileLabel,
		Pattern: `(?:まるで|かのよう(?:に|な|だ)|ように見えた|ようだった)`,
		Regex:   true, Threshold: simileDensityWarningCount, HardLimit: simileDensityCriticalCount, Severity: "warning",
		Suggestion: "判断や圧力を変える比喩だけを残し、装飾的または重複する比較を削る。",
	},
}

func volumeAIFingerprintSpecs(language string) []aiFingerprintSpec {
	var lexical []aiFingerprintSpec
	switch normalizeQualityLanguage(language) {
	case "en-US":
		lexical = volumeEnglishAIFingerprintSpecs
	case "ja-JP":
		lexical = volumeJapaneseAIFingerprintSpecs
	default:
		lexical = aiFingerprintSpecs
	}
	result := append([]aiFingerprintSpec(nil), lexical...)
	if isChineseQualityLanguage(language) {
		result = append(result, aiFingerprintSpec{
			Label: targetedDenseSimileLabel, Pattern: preciseSimilePattern.String(), Regex: true,
			Threshold: simileDensityWarningCount, HardLimit: simileDensityCriticalCount, Severity: "warning",
		})
	}
	return result
}

func isVolumeDenseSimileLabel(label string) bool {
	switch label {
	case targetedDenseSimileLabel, volumeEnglishDenseSimileLabel, volumeJapaneseDenseSimileLabel:
		return true
	default:
		return false
	}
}

func volumeDenseSimileActive(content string, spec aiFingerprintSpec) bool {
	runeCount := utf8.RuneCountInString(content)
	if runeCount < minimumSimileAnalysisRunes {
		return false
	}
	count := countFingerprintPattern(content, spec)
	return count >= spec.Threshold && float64(count)*1000/float64(runeCount) >= simileDensityWarningPerThousand
}

func selectVolumeAIFingerprintSpecs(chapters []volumeAICleanupChapter, language string) []aiFingerprintSpec {
	if len(chapters) == 0 {
		return nil
	}
	var combined strings.Builder
	for _, chapter := range chapters {
		combined.WriteString(chapter.Content)
		combined.WriteString("\n")
	}
	all := combined.String()
	available := volumeAIFingerprintSpecs(language)
	selected := make([]aiFingerprintSpec, 0, len(available))
	for _, spec := range available {
		total := countFingerprintPattern(all, spec)
		if total == 0 {
			continue
		}
		active := total >= max(1, spec.Threshold*2)
		if isVolumeDenseSimileLabel(spec.Label) {
			active = volumeDenseSimileActive(all, spec)
		}
		for _, chapter := range chapters {
			chapterActive := countFingerprintPattern(chapter.Content, spec) >= spec.Threshold
			if isVolumeDenseSimileLabel(spec.Label) {
				chapterActive = volumeDenseSimileActive(chapter.Content, spec)
			}
			if chapterActive {
				active = true
				break
			}
		}
		if active {
			selected = append(selected, spec)
		}
	}
	return selected
}

func volumeAIFingerprintSpecsByLabels(labels []string) ([]aiFingerprintSpec, error) {
	if len(labels) == 0 {
		return nil, nil
	}
	known := make(map[string]aiFingerprintSpec)
	for _, language := range []string{"zh-CN", "en-US", "ja-JP"} {
		for _, spec := range volumeAIFingerprintSpecs(language) {
			known[spec.Label] = spec
		}
	}
	result := make([]aiFingerprintSpec, 0, len(labels))
	seen := make(map[string]struct{}, len(labels))
	for _, label := range labels {
		label = strings.TrimSpace(label)
		if _, duplicate := seen[label]; duplicate {
			continue
		}
		spec, exists := known[label]
		if !exists {
			return nil, fmt.Errorf("unknown volume AI fingerprint label %q", label)
		}
		seen[label] = struct{}{}
		result = append(result, spec)
	}
	return result, nil
}

func collectVolumeAICleanupSpans(
	content string,
	specs []aiFingerprintSpec,
	similesSeen *int,
) []volumeAICleanupSpan {
	return collectVolumeAICleanupSpansForLanguage(content, specs, similesSeen, "")
}

// collectVolumeAICleanupSpansForLanguage keeps the normal fingerprint scan
// stable for chapter-level cleanup. The volume terminal pass adds a small set
// of Chinese readability hints only when the project language is known.
func collectVolumeAICleanupSpansForLanguage(
	content string,
	specs []aiFingerprintSpec,
	similesSeen *int,
	language string,
) []volumeAICleanupSpan {
	located := splitLocatedVolumeSentences(content)
	paragraphRanges := locatedNarrativeParagraphRanges(content)
	semanticReplayParagraphs := intraChapterSemanticReplayParagraphs(splitNarrativeParagraphs(content))
	dialogueChain := volumeDialogueChainCandidates(located, language)
	result := make([]volumeAICleanupSpan, 0)
	for index, sentence := range located {
		labels := make([]string, 0, 2)
		fingerprints := make([]volumeAICleanupFingerprintContract, 0, 2)
		styleHints := volumeAICleanupStyleHints(sentence.Text, index, len(located), language, dialogueChain)
		semanticReplay := false
		for _, spec := range specs {
			if isVolumeDenseSimileLabel(spec.Label) {
				count := countFingerprintPattern(sentence.Text, spec)
				if count == 0 {
					continue
				}
				if similesSeen != nil {
					*similesSeen += count
					if *similesSeen <= volumeAICleanupSimilesPerVolume {
						continue
					}
				}
			} else if !fingerprintSpecMatches(sentence.Text, spec) {
				continue
			}
			labels = append(labels, spec.Label)
			fingerprints = append(fingerprints, volumeAICleanupFingerprintContract{
				Label: spec.Label, MatchedFragments: volumeAICleanupMatchedFragments(sentence.Text, spec),
				Suggestion: spec.Suggestion,
			})
		}
		if manuscriptContractLeakPattern.MatchString(sentence.Text) {
			labels = append(labels, volumeGenerationContractLabel)
		}
		for _, hint := range styleHints {
			labels = append(labels, hint.Label)
		}
		if paragraphIndex, ok := narrativeParagraphIndexForOffset(paragraphRanges, sentence.start); ok {
			if _, replayed := semanticReplayParagraphs[paragraphIndex]; replayed &&
				semanticReplaySentenceCandidate(sentence.Text) {
				labels = append(labels, semanticReplayCleanupLabel)
				semanticReplay = true
			}
		}
		if len(labels) == 0 {
			continue
		}
		sort.Strings(labels)
		sentence.ID = len(result) + 1
		sentence.MatchedLabels = labels
		sentence.Fingerprints = fingerprints
		sentence.StyleHints = styleHints
		sentence.QuoteSignature = proseQuoteSignature(sentence.Text)
		if semanticReplay {
			sentence.SemanticReplay = buildVolumeAICleanupSemanticReplayContract(sentence.Text)
		}
		if index > 0 {
			sentence.Before = located[index-1].Text
		}
		if index+1 < len(located) {
			sentence.After = located[index+1].Text
		}
		result = append(result, sentence)
	}
	return result
}

func volumeDialogueChainCandidates(located []volumeAICleanupSpan, language string) map[int]struct{} {
	if strings.TrimSpace(language) == "" || !isChineseQualityLanguage(language) {
		return nil
	}
	questionIndexes := make([]int, 0)
	for index, sentence := range located {
		if volumeDialogueQuestionPattern.MatchString(sentence.Text) {
			questionIndexes = append(questionIndexes, index)
		}
	}
	// A handful of questions can be an intentional confrontation. Once the
	// chapter crosses this threshold, preserve the first beats and send only the
	// later questions to the final editor so it can break the repeated
	// question-answer-explanation rhythm without flattening the scene.
	if len(questionIndexes) < 6 {
		return nil
	}
	result := make(map[int]struct{}, len(questionIndexes)-3)
	for _, index := range questionIndexes[3:] {
		result[index] = struct{}{}
	}
	return result
}

func volumeAICleanupStyleHints(
	text string,
	index, total int,
	language string,
	dialogueChain map[int]struct{},
) []volumeAICleanupStyleHint {
	if strings.TrimSpace(language) == "" || !isChineseQualityLanguage(language) {
		return nil
	}
	hints := make([]volumeAICleanupStyleHint, 0, 3)
	if volumeAbstractSummaryPattern.MatchString(text) {
		hints = append(hints, volumeAICleanupStyleHint{
			Label:      volumeAbstractSummaryLabel,
			Suggestion: "不要替读者命名关系、风险、局势或悬念；保留当前可见的动作、物件状态或未完成的选择，让压力留在现场。",
		})
	}
	if volumeEmotionSummaryPattern.MatchString(text) {
		hints = append(hints, volumeAICleanupStyleHint{
			Label:      volumeEmotionLabel,
			Suggestion: "不要把警觉、犹豫或紧张作为总结性标签罗列；保留原有刺激和人物既有动作，用注意偏移、回避或选择后果呈现这一拍。",
		})
	}
	if _, found := dialogueChain[index]; found {
		hints = append(hints, volumeAICleanupStyleHint{
			Label:      volumeDialogueChainLabel,
			Suggestion: "保留说话人意图与信息边界，但打断纯粹的提问-回答-解释节奏；优先留下回避、试探、未说完或带偏见的说法，不新增事实。",
		})
	}
	// The last one or two sentences are deliberately not made candidates merely
	// for being terminal. A closing sentence needs a concrete documented style
	// hint before it is rewritten.
	_ = total
	return hints
}

// collectConvergentVolumeAICleanupSpans is used only after an initial cleanup
// pass. Paragraph-level replay can be distributed across adjacent sentences,
// so a hard paragraph gate must also expose those contributing sentences to
// the bounded sentence editor. The initial scan remains deliberately strict.
func collectConvergentVolumeAICleanupSpans(content string) []volumeAICleanupSpan {
	result := collectVolumeAICleanupSpans(content, nil, nil)
	paragraphRanges := locatedNarrativeParagraphRanges(content)
	replayedParagraphs := intraChapterSemanticReplayParagraphs(splitNarrativeParagraphs(content))
	if len(replayedParagraphs) == 0 {
		return result
	}

	located := splitLocatedVolumeSentences(content)
	existing := make(map[[2]int]struct{}, len(result))
	for _, span := range result {
		existing[[2]int{span.start, span.end}] = struct{}{}
	}
	for index, sentence := range located {
		paragraphIndex, ok := narrativeParagraphIndexForOffset(paragraphRanges, sentence.start)
		if !ok {
			continue
		}
		if _, replayed := replayedParagraphs[paragraphIndex]; !replayed ||
			!semanticReplayConvergenceCandidate(sentence.Text) {
			continue
		}
		key := [2]int{sentence.start, sentence.end}
		if _, duplicate := existing[key]; duplicate {
			continue
		}
		sentence.MatchedLabels = []string{semanticReplayCleanupLabel}
		sentence.SemanticReplay = buildVolumeAICleanupSemanticReplayContract(sentence.Text)
		sentence.QuoteSignature = proseQuoteSignature(sentence.Text)
		if index > 0 {
			sentence.Before = located[index-1].Text
		}
		if index+1 < len(located) {
			sentence.After = located[index+1].Text
		}
		result = append(result, sentence)
		existing[key] = struct{}{}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].start < result[j].start })
	for index := range result {
		result[index].ID = index + 1
	}
	return result
}

func volumeAICleanupMatchedFragments(text string, spec aiFingerprintSpec) []string {
	if text == "" || spec.Pattern == "" {
		return nil
	}
	if !spec.Regex {
		if strings.Contains(text, spec.Pattern) {
			return []string{spec.Pattern}
		}
		return nil
	}
	compiled, err := regexp.Compile(spec.Pattern)
	if err != nil {
		return nil
	}
	matches := compiled.FindAllString(text, 8)
	result := make([]string, 0, len(matches))
	seen := make(map[string]struct{}, len(matches))
	for _, match := range matches {
		match = strings.TrimSpace(match)
		if match == "" {
			continue
		}
		if _, duplicate := seen[match]; duplicate {
			continue
		}
		seen[match] = struct{}{}
		result = append(result, match)
	}
	return result
}

func buildVolumeAICleanupSemanticReplayContract(text string) *volumeAICleanupSemanticReplayContract {
	anchors := intraChapterSemanticAnchors(text)
	anchorNames := make([]string, 0, len(anchors))
	for anchor := range anchors {
		anchorNames = append(anchorNames, anchor)
	}
	sort.Strings(anchorNames)
	concepts := intraChapterSemanticConceptNames(text)
	return &volumeAICleanupSemanticReplayContract{
		SourceConceptCount: len(concepts),
		SourceAnchorCount:  len(anchorNames),
		MaxRewriteConcepts: max(0, len(concepts)-1),
		MaxRewriteAnchors:  max(0, len(anchorNames)-1),
		DetectedConcepts:   concepts,
		DetectedAnchors:    anchorNames,
		RequiredReduction:  "rewrite_concept_count < source_concept_count AND rewrite_anchor_count < source_anchor_count",
	}
}

type narrativeParagraphByteRange struct {
	index      int
	start, end int
}

func locatedNarrativeParagraphRanges(content string) []narrativeParagraphByteRange {
	ranges := make([]narrativeParagraphByteRange, 0)
	start := 0
	appendRange := func(end int) {
		raw := content[start:end]
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" {
			offset := strings.Index(raw, trimmed)
			ranges = append(ranges, narrativeParagraphByteRange{
				index: len(ranges), start: start + offset, end: start + offset + len(trimmed),
			})
		}
		start = end
	}
	for _, boundary := range paragraphBreakPattern.FindAllStringIndex(content, -1) {
		appendRange(boundary[0])
		start = boundary[1]
	}
	appendRange(len(content))
	return ranges
}

func narrativeParagraphIndexForOffset(ranges []narrativeParagraphByteRange, offset int) (int, bool) {
	for _, paragraph := range ranges {
		if offset >= paragraph.start && offset < paragraph.end {
			return paragraph.index, true
		}
	}
	return 0, false
}

func semanticReplaySentenceCandidate(text string) bool {
	concepts := intraChapterSemanticConceptMask(text)
	return !containsDialogueQuote(text) && bits.OnesCount64(concepts) >= 2 &&
		concepts&semanticConceptArtifact != 0 && concepts&semanticConceptRecord != 0 &&
		len(intraChapterSemanticAnchors(text)) >= minimumSemanticReplaySharedAnchors
}

func semanticReplayConvergenceCandidate(text string) bool {
	concepts := intraChapterSemanticConceptMask(text)
	return !containsDialogueQuote(text) &&
		concepts&(semanticConceptArtifact|semanticConceptRecord) != 0 &&
		len(intraChapterSemanticAnchors(text)) > 0
}

func splitLocatedVolumeSentences(content string) []volumeAICleanupSpan {
	result := make([]volumeAICleanupSpan, 0)
	segmentStart := 0
	appendSegment := func(end int) {
		if end <= segmentStart {
			segmentStart = end
			return
		}
		raw := content[segmentStart:end]
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" {
			offset := strings.Index(raw, trimmed)
			result = append(result, volumeAICleanupSpan{
				Text: trimmed, start: segmentStart + offset, end: segmentStart + offset + len(trimmed),
			})
		}
		segmentStart = end
	}
	pendingEnd := 0
	for index, r := range content {
		if pendingEnd > 0 {
			if strings.ContainsRune("\"'”’」』）》】", r) {
				pendingEnd = index + utf8.RuneLen(r)
				continue
			}
			appendSegment(pendingEnd)
			pendingEnd = 0
		}
		if !strings.ContainsRune("。！？!?\n", r) {
			continue
		}
		end := index + utf8.RuneLen(r)
		if r == '\n' {
			appendSegment(end)
			continue
		}
		pendingEnd = end
	}
	if pendingEnd > 0 {
		appendSegment(pendingEnd)
	}
	appendSegment(len(content))
	return result
}

func decodeVolumeAICleanupActions(
	raw string,
	requested []volumeAICleanupSpan,
	specs []aiFingerprintSpec,
	content string,
	protectedTerms []string,
) (appliedVolumeAICleanup, error) {
	actionList, err := decodeVolumeAICleanupActionList(raw, requested)
	if err != nil {
		return appliedVolumeAICleanup{}, err
	}
	requestedByID := make(map[int]volumeAICleanupSpan, len(requested))
	for _, span := range requested {
		requestedByID[span.ID] = span
	}
	actions := make(map[int]volumeAICleanupAction, len(actionList))
	for _, action := range actionList {
		actions[action.ID] = action
	}

	working := content
	result := appliedVolumeAICleanup{Content: content, Candidate: len(requested)}
	for index := len(requested) - 1; index >= 0; index-- {
		span := requested[index]
		action := actions[span.ID]
		replacement := strings.TrimSpace(action.Text)
		if action.Action == "keep" {
			if !volumeAICleanupSpanAllowsKeep(span) || replacement != span.Text {
				return appliedVolumeAICleanup{}, fmt.Errorf("id %d has an invalid advisory keep action", span.ID)
			}
			result.Skipped++
		} else {
			deleteSafe := action.Action == "delete" && canDeleteVolumeAISentence(content, span, protectedTerms)
			if deleteSafe {
				replacement = ""
				result.Deleted++
				result.DeletedRunes += utf8.RuneCountInString(span.Text)
			} else {
				if err := validateVolumeAISentenceRewrite(span, replacement, specs, protectedTerms); err != nil {
					return appliedVolumeAICleanup{}, fmt.Errorf("id %d: %w", span.ID, err)
				}
				result.Rewritten++
				if action.Action == "delete" {
					result.Skipped++
				}
			}
		}
		if span.start < 0 || span.end > len(working) || span.start >= span.end || working[span.start:span.end] != span.Text {
			return appliedVolumeAICleanup{}, fmt.Errorf("id %d no longer matches its source location", span.ID)
		}
		working = working[:span.start] + replacement + working[span.end:]
	}
	working = strings.TrimSpace(volumeThreeNewlinesPattern.ReplaceAllString(working, "\n\n"))
	if result.DeletedRunes > utf8.RuneCountInString(content)*15/100 {
		return appliedVolumeAICleanup{}, fmt.Errorf("cleanup removed more than 15 percent of the chapter")
	}
	result.Content = working
	return result, nil
}

func decodeVolumeAICleanupActionList(raw string, requested []volumeAICleanupSpan) ([]volumeAICleanupAction, error) {
	var response volumeAICleanupResponse
	if err := json.Unmarshal([]byte(extractJSON(raw)), &response); err != nil {
		return nil, fmt.Errorf("decode cleanup JSON: %w", err)
	}
	requestedByID := make(map[int]volumeAICleanupSpan, len(requested))
	for _, span := range requested {
		requestedByID[span.ID] = span
	}
	seen := make(map[int]struct{}, len(response.Actions))
	for index := range response.Actions {
		action := &response.Actions[index]
		span, exists := requestedByID[action.ID]
		if !exists {
			return nil, fmt.Errorf("cleanup response contains unknown id %d", action.ID)
		}
		if _, duplicate := seen[action.ID]; duplicate {
			return nil, fmt.Errorf("cleanup response repeats id %d", action.ID)
		}
		seen[action.ID] = struct{}{}
		action.Action = strings.ToLower(strings.TrimSpace(action.Action))
		if action.Action != "rewrite" && action.Action != "delete" && action.Action != "keep" {
			return nil, fmt.Errorf("id %d has unsupported action %q", action.ID, action.Action)
		}
		action.Text = strings.TrimSpace(action.Text)
		if action.Text == "" {
			return nil, fmt.Errorf("id %d must include a rewrite fallback", action.ID)
		}
		// Some compatible providers answer an unsafe deletion with the source
		// text. For a style-only hint that is precisely an explicit keep, not a
		// malformed attempt to evade a mandatory fingerprint repair.
		if (action.Action == "rewrite" || action.Action == "delete") &&
			action.Text == span.Text && volumeAICleanupSpanAllowsKeep(span) {
			action.Action = "keep"
		}
		if action.Action == "keep" {
			if !volumeAICleanupSpanAllowsKeep(span) {
				return nil, fmt.Errorf("id %d may keep only an advisory style-hint sentence", action.ID)
			}
			if action.Text != span.Text {
				return nil, fmt.Errorf("id %d keep action must reproduce the source sentence", action.ID)
			}
		}
	}
	if len(response.Actions) != len(requestedByID) {
		return nil, fmt.Errorf("cleanup response returned %d of %d sentence actions", len(response.Actions), len(requestedByID))
	}
	return response.Actions, nil
}

func validateVolumeAISentenceRewrite(
	span volumeAICleanupSpan,
	replacement string,
	specs []aiFingerprintSpec,
	protectedTerms []string,
) error {
	if replacement == "" {
		return fmt.Errorf("rewrite fallback is empty")
	}
	if replacement == span.Text {
		fragments := make([]string, 0, len(span.Fingerprints))
		for _, contract := range span.Fingerprints {
			fragments = append(fragments, contract.MatchedFragments...)
		}
		if len(fragments) > 0 {
			return fmt.Errorf("rewrite fallback is unchanged; replace matched fragments %q even when action is delete",
				strings.Join(fragments, "、"))
		}
		return fmt.Errorf("rewrite fallback is unchanged even when action is delete")
	}
	if strings.ContainsAny(replacement, "\r\n") || hasProseRevisionWrapper(replacement) {
		return fmt.Errorf("rewrite contains a wrapper or line break")
	}
	for _, label := range span.MatchedLabels {
		if label == volumeGenerationContractLabel && manuscriptContractLeakPattern.MatchString(replacement) {
			return fmt.Errorf("rewrite retains generation contract meta-narration")
		}
		if label == semanticReplayCleanupLabel {
			sourceConcepts := bits.OnesCount64(intraChapterSemanticConceptMask(span.Text))
			replacementConcepts := bits.OnesCount64(intraChapterSemanticConceptMask(replacement))
			sourceAnchorSet := intraChapterSemanticAnchors(span.Text)
			replacementAnchorSet := intraChapterSemanticAnchors(replacement)
			sourceAnchors := len(sourceAnchorSet)
			replacementAnchors := len(replacementAnchorSet)
			if replacementConcepts >= sourceConcepts || replacementAnchors >= sourceAnchors {
				sourceAnchorNames := sortedSemanticAnchorNames(sourceAnchorSet)
				replacementAnchorNames := sortedSemanticAnchorNames(replacementAnchorSet)
				return fmt.Errorf(
					"rewrite must reduce both semantic categories and anchors; source categories %q anchors %q, rewrite categories %q anchors %q",
					strings.Join(intraChapterSemanticConceptNames(span.Text), "、"), strings.Join(sourceAnchorNames, "、"),
					strings.Join(intraChapterSemanticConceptNames(replacement), "、"), strings.Join(replacementAnchorNames, "、"),
				)
			}
		}
	}
	sourceRunes := utf8.RuneCountInString(span.Text)
	replacementRunes := utf8.RuneCountInString(replacement)
	if replacementRunes < max(4, sourceRunes/6) || replacementRunes > sourceRunes*5/4+16 {
		return fmt.Errorf("rewrite length %d is unsafe for source length %d", replacementRunes, sourceRunes)
	}
	matched := make(map[string]struct{}, len(span.MatchedLabels))
	for _, label := range span.MatchedLabels {
		matched[label] = struct{}{}
	}
	for _, spec := range specs {
		if _, relevant := matched[spec.Label]; relevant && fingerprintSpecMatches(replacement, spec) {
			fragments := volumeAICleanupMatchedFragments(replacement, spec)
			return fmt.Errorf("rewrite retains %s via %q", spec.Label, strings.Join(fragments, "、"))
		}
	}
	for _, anchor := range stableProseNumberAnchors(span.Text) {
		if !strings.Contains(replacement, anchor) {
			return fmt.Errorf("rewrite removed numeric anchor %q", anchor)
		}
	}
	for _, term := range protectedTerms {
		if strings.Contains(span.Text, term) && !strings.Contains(replacement, term) {
			return fmt.Errorf("rewrite removed protected term %q", term)
		}
	}
	if sourceQuotes, rewriteQuotes := proseQuoteSignature(span.Text), proseQuoteSignature(replacement); sourceQuotes != rewriteQuotes {
		return fmt.Errorf("rewrite changed quote topology from %q to %q", sourceQuotes, rewriteQuotes)
	}
	if terminal := lastTargetedTerminal(span.Text); terminal != 0 && lastTargetedTerminal(replacement) == 0 {
		return fmt.Errorf("rewrite removed sentence-ending punctuation")
	}
	return nil
}

func sortedSemanticAnchorNames(anchors map[string]struct{}) []string {
	result := make([]string, 0, len(anchors))
	for anchor := range anchors {
		result = append(result, anchor)
	}
	sort.Strings(result)
	return result
}

func canDeleteVolumeAISentence(content string, span volumeAICleanupSpan, protectedTerms []string) bool {
	if span.start < 0 || span.end > len(content) || span.start >= span.end || content[span.start:span.end] != span.Text {
		return false
	}
	if canDeleteSemanticReplaySentence(content, span, protectedTerms) {
		return true
	}
	if utf8.RuneCountInString(span.Text) > 80 || containsDialogueQuote(span.Text) ||
		containsStableProseNumberAnchor(span.Text) || volumeDeleteRiskPattern.MatchString(span.Text) ||
		volumeDeletePronounPattern.MatchString(span.Text) {
		return false
	}
	for _, term := range protectedTerms {
		if strings.Contains(span.Text, term) {
			return false
		}
	}
	if !volumeDeleteExplanationPattern.MatchString(span.Text) && !volumeDeletePairedNegationPattern.MatchString(span.Text) {
		return false
	}
	lineStart := strings.LastIndex(content[:span.start], "\n") + 1
	lineEnd := len(content)
	if relative := strings.Index(content[span.end:], "\n"); relative >= 0 {
		lineEnd = span.end + relative
	}
	return strings.TrimSpace(content[lineStart:lineEnd]) == span.Text
}

func canDeleteSemanticReplaySentence(content string, span volumeAICleanupSpan, protectedTerms []string) bool {
	if span.SemanticReplay == nil || !slices.Contains(span.MatchedLabels, semanticReplayCleanupLabel) ||
		utf8.RuneCountInString(span.Text) > 100 || containsDialogueQuote(span.Text) ||
		containsStableProseNumberAnchor(span.Text) || volumeSemanticDeleteRiskPattern.MatchString(span.Text) {
		return false
	}
	if span.start < 0 || span.end > len(content) || span.start >= span.end || content[span.start:span.end] != span.Text {
		return false
	}
	for _, term := range protectedTerms {
		if strings.Contains(span.Text, term) &&
			!strings.Contains(content[:span.start], term) && !strings.Contains(content[span.end:], term) {
			return false
		}
	}
	paragraphStart := 0
	if boundary := strings.LastIndex(content[:span.start], "\n\n"); boundary >= 0 {
		paragraphStart = boundary + 2
	}
	paragraphEnd := len(content)
	if relative := strings.Index(content[span.end:], "\n\n"); relative >= 0 {
		paragraphEnd = span.end + relative
	}
	remaining := strings.TrimSpace(content[paragraphStart:span.start] + content[span.end:paragraphEnd])
	return utf8.RuneCountInString(remaining) >= 8
}

func containsDialogueQuote(text string) bool {
	return strings.ContainsAny(text, "\"“”「」『』")
}

func proseQuoteSignature(text string) string {
	var signature strings.Builder
	for _, r := range text {
		if strings.ContainsRune("\"“”「」『』", r) {
			signature.WriteRune(r)
		}
	}
	return signature.String()
}
