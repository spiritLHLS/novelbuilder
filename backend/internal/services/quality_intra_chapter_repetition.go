package services

import (
	"fmt"
	"math/bits"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/novelbuilder/backend/internal/models"
)

const (
	minimumIntraChapterRepeatRunes      = 18
	minimumIntraChapterFuzzyRepeatRunes = 28
	minimumIntraChapterParagraphGap     = 3
	maximumIntraChapterRepeatSentences  = 600
	minimumIntraChapterFuzzyOverlap     = 0.86
	minimumSemanticReplayParagraphRunes = 28
	minimumSemanticReplayConcepts       = 3
	minimumSemanticReplaySharedAnchors  = 2
	semanticReplayCleanupLabel          = "跨段事件处置复演"
)

const (
	semanticConceptArtifact uint64 = 1 << iota
	semanticConceptInspect
	semanticConceptAnomaly
	semanticConceptRecord
	semanticConceptWithhold
	semanticConceptCognition
	semanticConceptThreat
)

var intraChapterSemanticConceptPatterns = []struct {
	name    string
	bit     uint64
	pattern *regexp.Regexp
}{
	{"证物线索", semanticConceptArtifact, regexp.MustCompile(`线索|证据|痕迹|残片|残页|残卷|卷宗|案卷|书册|书页|纸页|符号|符标|印记|徽印|斑痕|断口|裂痕|底稿|批文|遗物`)},
	{"检查追查", semanticConceptInspect, regexp.MustCompile(`调查|追查|查阅|翻查|翻检|比对|辨认|检查|细查|复查|核对|整理|梳理`)},
	{"异常异象", semanticConceptAnomaly, regexp.MustCompile(`异常|异状|幻觉|幻影|残影|异象|错乱|古怪|诡异|失序|雨损|雨痕|断裂|残破`)},
	{"记录藏匿", semanticConceptRecord, regexp.MustCompile(`记录|记下|笔记|归档|归录|归置|标记|暗语|符文|藏|封存|遮蔽|隐匿|压入|收起|夹回|写下`)},
	{"搁置隐瞒", semanticConceptWithhold, regexp.MustCompile(`并未|未将|不再|不敢|不愿|无意|避免|只把|只将|只让|只用|没有立即|未有|不公开|外泄`)},
	{"判断疑虑", semanticConceptCognition, regexp.MustCompile(`怀疑|疑虑|不安|心底|记忆|判断|估算|抉择|希望|追问|求证`)},
	{"权力威胁", semanticConceptThreat, regexp.MustCompile(`神权|议会|审查|净化|清查|禁线|风险|举报|抹除|控制|主控`)},
}

var intraChapterSemanticAnchorPatterns = []struct {
	name    string
	pattern *regexp.Regexp
}{
	{"残片", regexp.MustCompile(`残片|碎片`)},
	{"残页", regexp.MustCompile(`残页|残卷|残史|残册`)},
	{"雨损", regexp.MustCompile(`雨损|雨痕|水渍`)},
	{"断口", regexp.MustCompile(`断口|断裂|裂痕|破口`)},
	{"符号", regexp.MustCompile(`符号|符标|符文|祭礼文字|古祭`)},
	{"印记", regexp.MustCompile(`徽印|印记|斑痕`)},
	{"书页", regexp.MustCompile(`书页|纸页|书册|编年史`)},
	{"案卷", regexp.MustCompile(`卷宗|案卷|档案|批文`)},
	{"线索", regexp.MustCompile(`线索|证据|底稿`)},
	{"异常", regexp.MustCompile(`异常|异状|幻觉|幻影|残影|异象`)},
	{"记录", regexp.MustCompile(`记录|记下|笔记|标记|写下`)},
	{"归档", regexp.MustCompile(`归档|归录|归置`)},
	{"隐藏", regexp.MustCompile(`暗语|藏|封存|遮蔽|隐匿|外泄`)},
	{"搁置", regexp.MustCompile(`未查|不再追|未追|不追问|并未复查|没有立即`)},
}

type locatedNarrativeSentence struct {
	text      string
	norm      string
	paragraph int
}

type intraChapterRepeat struct {
	first   locatedNarrativeSentence
	second  locatedNarrativeSentence
	overlap float64
}

type intraChapterSemanticBeat struct {
	paragraph int
	text      string
	concepts  uint64
	anchors   map[string]struct{}
}

type intraChapterSemanticReplayCluster struct {
	beats []intraChapterSemanticBeat
}

// detectIntraChapterNarrativeRepetition catches a model restating an earlier
// narrative sentence after the scene has moved on. Nearby rhetorical echoes,
// dialogue, and short common phrases are deliberately outside this hard gate.
func detectIntraChapterNarrativeRepetition(paragraphs []string) []models.QualityIssue {
	sentences := make([]locatedNarrativeSentence, 0, min(len(paragraphs)*2, maximumIntraChapterRepeatSentences))
	for paragraphIndex, paragraph := range paragraphs {
		for _, sentence := range narrativeSentencesForReuse(paragraph) {
			if utf8.RuneCountInString(sentence.norm) < minimumIntraChapterRepeatRunes {
				continue
			}
			sentences = append(sentences, locatedNarrativeSentence{
				text: sentence.text, norm: sentence.norm, paragraph: paragraphIndex,
			})
			if len(sentences) == maximumIntraChapterRepeatSentences {
				break
			}
		}
		if len(sentences) == maximumIntraChapterRepeatSentences {
			break
		}
	}

	repeats := make([]intraChapterRepeat, 0)
	seenPairs := make(map[string]struct{})
	for later := 1; later < len(sentences); later++ {
		for earlier := 0; earlier < later; earlier++ {
			first, second := sentences[earlier], sentences[later]
			if second.paragraph-first.paragraph < minimumIntraChapterParagraphGap {
				continue
			}
			overlap, repeated := intraChapterNarrativeSentenceMatch(first.norm, second.norm)
			if !repeated {
				continue
			}
			key := fmt.Sprintf("%d:%d:%s", first.paragraph, second.paragraph, shorterNormalizedSentence(first.norm, second.norm))
			if _, exists := seenPairs[key]; exists {
				continue
			}
			seenPairs[key] = struct{}{}
			repeats = append(repeats, intraChapterRepeat{first: first, second: second, overlap: overlap})
		}
	}
	sort.Slice(repeats, func(i, j int) bool {
		if repeats[i].overlap == repeats[j].overlap {
			return repeats[i].second.paragraph < repeats[j].second.paragraph
		}
		return repeats[i].overlap > repeats[j].overlap
	})

	issues := make([]models.QualityIssue, 0, min(3, len(repeats)))
	for _, repeated := range repeats {
		issues = append(issues, models.QualityIssue{
			Reviewer: "deterministic", Type: "intra_chapter_repetition", Severity: "critical",
			Location: fmt.Sprintf("第%d段与第%d段", repeated.first.paragraph+1, repeated.second.paragraph+1),
			Message: fmt.Sprintf(
				"相隔较远的叙述句高度重复：“%s” / “%s”",
				truncatePromptRunes(repeated.first.text, 72), truncatePromptRunes(repeated.second.text, 72),
			),
			Suggestion: "保留第一次出现；若后文承担新的情节作用，只留下新增的动作、判断或后果，删除重放的观察和措辞。",
		})
		if len(issues) == 3 {
			break
		}
	}
	return issues
}

func intraChapterNarrativeSentenceMatch(first, second string) (float64, bool) {
	if first == second {
		return 1, true
	}
	firstRunes := utf8.RuneCountInString(first)
	secondRunes := utf8.RuneCountInString(second)
	shorterRunes := min(firstRunes, secondRunes)
	longerRunes := max(firstRunes, secondRunes)
	if shorterRunes < minimumIntraChapterFuzzyRepeatRunes {
		return 0, false
	}
	shorter, longer := first, second
	if firstRunes > secondRunes {
		shorter, longer = second, first
	}
	if strings.Contains(longer, shorter) && float64(shorterRunes)/float64(longerRunes) >= 0.78 {
		return float64(shorterRunes) / float64(longerRunes), true
	}
	overlap := proseNgramOverlap(first, second, 4)
	return overlap, overlap >= minimumIntraChapterFuzzyOverlap
}

func shorterNormalizedSentence(first, second string) string {
	if utf8.RuneCountInString(first) <= utf8.RuneCountInString(second) {
		return first
	}
	return second
}

// detectIntraChapterSemanticReplay catches a whole investigation/handling beat
// being replayed with different wording. A recurring object or motif alone is
// valid; the warning requires at least three distant paragraphs to repeat the
// same object/anomaly/handling concepts and concrete anchors.
func detectIntraChapterSemanticReplay(paragraphs []string) []models.QualityIssue {
	clusters := intraChapterSemanticReplayClusters(paragraphs)
	issues := make([]models.QualityIssue, 0, min(2, len(clusters)))
	for _, cluster := range clusters {
		bands := intraChapterSemanticReplayBeatBands(cluster.beats)
		locations := make([]string, 0, min(6, len(bands)))
		for _, band := range bands {
			locations = append(locations, fmt.Sprintf("第%d段", band[0].paragraph+1))
			if len(locations) == 6 {
				break
			}
		}
		first := bands[0][0]
		lastBand := bands[len(bands)-1]
		last := lastBand[len(lastBand)-1]
		issues = append(issues, models.QualityIssue{
			Reviewer: "deterministic", Type: "intra_chapter_semantic_replay", Severity: "warning",
			Location: strings.Join(locations, "、"),
			Message: fmt.Sprintf(
				"相隔较远的段落重复了同一异常证物处置骨架：\"%s\" / \"%s\"",
				truncatePromptRunes(first.text, 64), truncatePromptRunes(last.text, 64),
			),
			Suggestion: "保留第一次完整发生的事件；后文只留下新压力、新判断、新选择或新后果，删除再次发现、记录、隐藏和搁置同一线索的复演。",
		})
		if len(issues) == 2 {
			break
		}
	}
	return issues
}

func intraChapterSemanticReplayClusters(paragraphs []string) []intraChapterSemanticReplayCluster {
	beats := make([]intraChapterSemanticBeat, 0, len(paragraphs))
	for paragraphIndex, paragraph := range paragraphs {
		paragraph = strings.TrimSpace(paragraph)
		if utf8.RuneCountInString(paragraph) < minimumSemanticReplayParagraphRunes ||
			strings.HasPrefix(paragraph, "“") || strings.HasPrefix(paragraph, "「") ||
			strings.HasPrefix(paragraph, "『") || strings.HasPrefix(paragraph, `"`) ||
			containsDialogueQuote(paragraph) {
			continue
		}
		concepts := intraChapterSemanticConceptMask(paragraph)
		anchors := intraChapterSemanticAnchors(paragraph)
		if concepts&semanticConceptArtifact == 0 || concepts&semanticConceptRecord == 0 ||
			bits.OnesCount64(concepts) < minimumSemanticReplayConcepts || len(anchors) < minimumSemanticReplaySharedAnchors {
			continue
		}
		beats = append(beats, intraChapterSemanticBeat{
			paragraph: paragraphIndex, text: paragraph, concepts: concepts, anchors: anchors,
		})
	}
	if len(beats) < 3 {
		return nil
	}

	parent := make([]int, len(beats))
	for index := range parent {
		parent[index] = index
	}
	var find func(int) int
	find = func(index int) int {
		if parent[index] != index {
			parent[index] = find(parent[index])
		}
		return parent[index]
	}
	union := func(left, right int) {
		leftRoot, rightRoot := find(left), find(right)
		if leftRoot != rightRoot {
			parent[rightRoot] = leftRoot
		}
	}
	for later := 1; later < len(beats); later++ {
		for earlier := 0; earlier < later; earlier++ {
			if beats[later].paragraph-beats[earlier].paragraph < minimumIntraChapterParagraphGap {
				continue
			}
			sharedConcepts := bits.OnesCount64(beats[later].concepts & beats[earlier].concepts)
			if sharedConcepts < minimumSemanticReplayConcepts ||
				intraChapterSharedSemanticAnchors(beats[later].anchors, beats[earlier].anchors) < minimumSemanticReplaySharedAnchors {
				continue
			}
			union(earlier, later)
		}
	}

	grouped := make(map[int][]intraChapterSemanticBeat)
	for index, beat := range beats {
		root := find(index)
		grouped[root] = append(grouped[root], beat)
	}
	clusters := make([]intraChapterSemanticReplayCluster, 0, len(grouped))
	for _, groupedBeats := range grouped {
		bands := intraChapterSemanticReplayBeatBands(groupedBeats)
		if len(bands) < 3 || groupedBeats[len(groupedBeats)-1].paragraph-groupedBeats[0].paragraph < 4 {
			continue
		}
		clusters = append(clusters, intraChapterSemanticReplayCluster{beats: groupedBeats})
	}
	sort.Slice(clusters, func(i, j int) bool {
		if len(clusters[i].beats) == len(clusters[j].beats) {
			return clusters[i].beats[0].paragraph < clusters[j].beats[0].paragraph
		}
		return len(clusters[i].beats) > len(clusters[j].beats)
	})
	return clusters
}

func intraChapterSemanticReplayBeatBands(beats []intraChapterSemanticBeat) [][]intraChapterSemanticBeat {
	if len(beats) == 0 {
		return nil
	}
	bands := make([][]intraChapterSemanticBeat, 0, len(beats))
	for _, beat := range beats {
		if len(bands) == 0 {
			bands = append(bands, []intraChapterSemanticBeat{beat})
			continue
		}
		lastBand := bands[len(bands)-1]
		if beat.paragraph == lastBand[len(lastBand)-1].paragraph+1 {
			bands[len(bands)-1] = append(lastBand, beat)
			continue
		}
		bands = append(bands, []intraChapterSemanticBeat{beat})
	}
	return bands
}

func intraChapterSemanticConceptMask(text string) uint64 {
	var mask uint64
	for _, concept := range intraChapterSemanticConceptPatterns {
		if concept.pattern.MatchString(text) {
			mask |= concept.bit
		}
	}
	return mask
}

func intraChapterSemanticConceptNames(text string) []string {
	result := make([]string, 0, len(intraChapterSemanticConceptPatterns))
	for _, concept := range intraChapterSemanticConceptPatterns {
		if concept.pattern.MatchString(text) {
			result = append(result, concept.name)
		}
	}
	return result
}

func intraChapterSemanticAnchors(text string) map[string]struct{} {
	anchors := make(map[string]struct{})
	for _, anchor := range intraChapterSemanticAnchorPatterns {
		if anchor.pattern.MatchString(text) {
			anchors[anchor.name] = struct{}{}
		}
	}
	return anchors
}

func intraChapterSharedSemanticAnchors(left, right map[string]struct{}) int {
	count := 0
	for anchor := range left {
		if _, exists := right[anchor]; exists {
			count++
		}
	}
	return count
}

func intraChapterSemanticReplayParagraphs(paragraphs []string) map[int]struct{} {
	result := make(map[int]struct{})
	for _, cluster := range intraChapterSemanticReplayClusters(paragraphs) {
		bands := intraChapterSemanticReplayBeatBands(cluster.beats)
		for _, band := range bands[1:] {
			for _, beat := range band {
				result[beat.paragraph] = struct{}{}
			}
		}
	}
	return result
}
