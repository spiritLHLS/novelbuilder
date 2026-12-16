package services

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/novelbuilder/backend/internal/models"
)

const (
	minimumStructureAnalysisRunes     = 1_800
	minimumReadableParagraphs         = 6
	maximumParagraphRunes             = 1200
	minimumFragmentedParagraphs       = 36
	maximumFragmentedAverage          = 72
	minimumShortParagraphRatio        = 0.72
	minimumDenseParagraphs            = 48
	maximumDenseAverage               = 90
	maximumParagraphRunesPerParagraph = 75
	minimumChronicleAnalysisRunes     = 1_800
	chronicleTransitionWarningCount   = 8
	chronicleTransitionCriticalCount  = 12
	minimumSimileAnalysisRunes        = 1_800
	simileDensityWarningCount         = 10
	simileDensityCriticalCount        = 16
	simileDensityWarningPerThousand   = 1.5
	simileDensityCriticalPerThousand  = 1.9
)

var (
	paragraphBreakPattern             = regexp.MustCompile(`\n+`)
	orphanedPunctuationPattern        = regexp.MustCompile(`^[，,。；;：:！？!?、]`)
	genericClosingPattern             = regexp.MustCompile(`^(?:他|她|他们|她们)?(?:总得|还得|只能)(?:继续)?(?:走|活|撑|熬)下去[。！!]?$|^(?:故事还在继续|一切归于平静|这一天终于结束了?)[。！!]?$`)
	genericTravelClosingPattern       = regexp.MustCompile(`^(?:他|她|他们|她们).{0,12}(?:继续|重新)(?:向前|往前|上路|前行|走).{0,60}(?:渐渐)?(?:消失|融入|没入|远去).{0,20}[。！!]?$`)
	genericDepartureImagePattern      = regexp.MustCompile(`(?:他|她|他们|她们).{0,24}(?:迈步|走|前行|上路).{0,48}身影.{0,24}(?:渐(?:渐)?(?:消失|融入|融|没入|远去)|(?:消失|融入|没入|远去)).{0,36}(?:夜色|黑暗|暮色|雾|雨|风雪|山林|人群)`)
	genericInitiationClosingPattern   = regexp.MustCompile(`(?:旅程|道路|命运|故事|冒险).{0,36}(?:真正)?(?:开始|启程)|(?:已经|从此).{0,36}(?:无法|不能|再也无法)回头`)
	dialogueSpanPattern               = regexp.MustCompile(`[“"「『]([^”"」』]+)[”"」』]`)
	clockQuotedSpanPattern            = regexp.MustCompile(`“[^”]*”|「[^」]*」|『[^』]*』|‘[^’]*’|"[^"]*"`)
	forwardDayPattern                 = regexp.MustCompile(`次日|第二天|翌日|又过了一夜|天亮以后|新的一天|^(?:到了)?第(?:[二三四五六七八九十]|[一二三四五六七八九十百零〇]{2,}|[2-9]|[1-9][0-9]+)[日天]`)
	retrospectPattern                 = regexp.MustCompile(`想起|记得|回忆|当时|那时|曾经|此前|昨夜|昨晚|昨日|昨天|前夜|前一晚|前一天|上回|从前|梦见|仿佛回到|脑海`)
	chronicleTransitionPattern        = regexp.MustCompile(`(?:^|[。！？；\n])\s*(?:随后|接着|之后|此后|再后来|紧接着|与此同时|几天里|几日里|接下来的几天|接下来的几日|到了(?:第二天|次日|翌日))`)
	preciseSimilePattern              = regexp.MustCompile(`像是|像一|像个|像被|像在|像从|像把|像要|仿佛|好似|犹如|如同`)
	traditionalChineseDriftRunes      = "萬與專業叢東絲兩嚴喪個豐臨為麗舉麼義烏樂喬習鄉書買亂爭於虧雲亞產畝親褻億僅從侖倉儀們價眾優會傘偉傳傷倫偽體餘傭傾僂僉俠侶僥偵側儈儉償儲兒兌黨蘭關興養獸內岡冊寫軍農馮沖決凍淨淒準涼減湊凜幾鳳憑凱擊鑿劃劇劉則剛創刪別剗劑劍勁動務勛勝勞勢勵勸勻匯區協單賣盧鹵衛卻廳歷厲壓厭廁廂廈廚廢廣莊慶廬庫應廟龐廠張彌強彈當錄彙彥徹徑從復徵憶懷態慣慘慚憂憤願懸驚懼懲戰戲戶拋挾捨掃掄掙掛採揀換揮損搶據擔擬擁擇攝攜擺搖敵斂數齋斬斷無舊時曆曉暫術機殺雜權條來楊極構標樣樹樓樂歐歡歲歸殘毀氣漢湯溝滅滾滿漁濕濟濤濫濱瀉灣灘為烏無煉煙煩燒燙爛牆獨獎獲環現產畫異當疊瘋瘓發盜盞監盤著矯礦碼禮禱禍離種積穩窮竄竅競筆築篩簽簡糧糾紀約紅紋納紐純紙級紛紡線練組細織終紹經綁結給絡絕統絲繼續綠維綱網綴緊緒線編緩縣縫縮總績繳纏纜缽罰罷羅職聽肅脅腦腳脫臉臨臺與舉舊艦藝節範茲薦藥蘇處號虛蟲補裝複見規覺覽觀觸計訂訓記講許設訪證評識訴診詞詩話詳語誤說課調談請論諷讀變讓豐貝負財責賢敗貨質販貪貫貴貸費賀賊賓賜贊趙趨跡踐車軌軟轉輪辦辭邊遼達遷過運還這進遠違連遲適選遺郵鄧鄭釋裡鑑針鈔鐘鋼錢錯錄鎖鏡長門閃閉問間闊隊陽陰陣階際陸陳險隨隱難雛靈靜韓頁頂項順須頑頓領頭頻題額風飛飯飲館馬馭駐騎驗驚驟魚鮮鳥鳴鴻麥黃點齊齒龍龜"
	traditionalChineseSupplementRunes = "沒後實聲"
	simplifiedChineseOverlapRunes     = "著"
	narrativeDayPhases                = []struct {
		pattern *regexp.Regexp
		phase   int
	}{
		{regexp.MustCompile(`凌晨|黎明|拂晓|天刚亮|晨光|清晨|早晨|天明`), 0},
		{regexp.MustCompile(`上午|早上`), 1},
		{regexp.MustCompile(`正午|中午|日上中天`), 2},
		{regexp.MustCompile(`午后|下午|日头偏西`), 3},
		{regexp.MustCompile(`黄昏|暮色|傍晚|夕阳|日落|天色渐暗`), 4},
		{regexp.MustCompile(`入夜|夜里|夜色|天黑|深夜|星光|月光|第一颗星`), 5},
	}
)

func proseStructureParagraphs(content string) []string {
	paragraphs := splitNarrativeParagraphs(content)
	kept := paragraphs[:0]
	for _, paragraph := range paragraphs {
		paragraph = strings.TrimSpace(paragraph)
		if paragraph == "" || paragraph == "***" {
			continue
		}
		kept = append(kept, paragraph)
	}
	return kept
}

func detectProseStructureIssues(content string, languages ...string) []models.QualityIssue {
	language := firstQualityLanguage(languages)
	trimmed := strings.TrimSpace(strings.ReplaceAll(content, "\r\n", "\n"))
	paragraphs := proseStructureParagraphs(trimmed)
	if len(paragraphs) == 0 {
		return nil
	}

	issues := detectChapterManuscriptContractIssues(trimmed, nil)
	if isChineseQualityLanguage(language) {
		if drift := findTraditionalChineseDrift(trimmed, 8); drift != "" {
			issues = append(issues, models.QualityIssue{
				Reviewer: "deterministic", Type: "language_script", Severity: "critical", Location: "全文",
				Message:    fmt.Sprintf("简体中文正文混入繁体字：%s", drift),
				Suggestion: "只把这些字按当前语境改为简体，不扩写、不改事件、人物语气或段落结构。",
			})
		}
	}
	shortParagraphs := 0
	paragraphRunes := 0
	longest := 0
	for paragraphIndex, paragraph := range paragraphs {
		runes := utf8.RuneCountInString(paragraph)
		paragraphRunes += runes
		longest = max(longest, runes)
		if runes <= 60 {
			shortParagraphs++
		}
		if orphanedPunctuationPattern.MatchString(paragraph) {
			issues = append(issues, models.QualityIssue{
				Reviewer: "deterministic", Type: "paragraph_syntax_fragment", Severity: "critical",
				Location: fmt.Sprintf("第%d段", paragraphIndex+1),
				Message: fmt.Sprintf(
					"段落以孤立标点开头，疑似生成或后处理拼接造成语法残句：“%s”",
					truncatePromptRunes(paragraph, 72),
				),
				Suggestion: "依据相邻动作链恢复缺失的句首或删除残片；不得借修句新增事件、解释、比喻或人物状态。",
			})
		}
	}
	averageParagraphRunes := float64(paragraphRunes) / float64(len(paragraphs))
	shortParagraphRatio := float64(shortParagraphs) / float64(len(paragraphs))
	if utf8.RuneCountInString(trimmed) >= minimumStructureAnalysisRunes &&
		len(paragraphs) >= minimumFragmentedParagraphs &&
		averageParagraphRunes <= maximumFragmentedAverage &&
		shortParagraphRatio >= minimumShortParagraphRatio {
		issues = append(issues, models.QualityIssue{
			Reviewer: "deterministic", Type: "paragraph_fragmentation", Severity: "critical", Location: "全文",
			Message: fmt.Sprintf(
				"正文被切成 %d 个自然段，平均 %d 字，%.0f%% 的段落不超过60字，短句几乎逐句占行",
				len(paragraphs), int(averageParagraphRunes), shortParagraphRatio*100,
			),
			Suggestion: "合并同一动作、同一视角和同一信息单元中的短句；只在视角切换、对白换人、真正强调或断章处单独换段。",
		})
	}
	if isChineseQualityLanguage(language) && utf8.RuneCountInString(trimmed) >= minimumChronicleAnalysisRunes {
		transitionCount := len(chronicleTransitionPattern.FindAllStringIndex(trimmed, -1))
		if transitionCount >= chronicleTransitionWarningCount {
			severity := "warning"
			if transitionCount >= chronicleTransitionCriticalCount {
				severity = "critical"
			}
			issues = append(issues, models.QualityIssue{
				Reviewer: "deterministic", Type: "chronicle_summary", Severity: severity, Location: "全文",
				Message: fmt.Sprintf(
					"正文以随后、接着、之后等时间承接词推进了 %d 次，疑似把一段时间写成事项清单",
					transitionCount,
				),
				Suggestion: "压缩无关过场，把真正改变人物处境的关键一拍现场化；让刺激通过人物判断、回避、选择或关系后果显现，不要增加更多动作步骤或解释性独白。",
			})
		}
	}
	if isChineseQualityLanguage(language) && utf8.RuneCountInString(trimmed) >= minimumSimileAnalysisRunes {
		runeCount := utf8.RuneCountInString(trimmed)
		simileCount := countPreciseSimileMarkers(trimmed)
		density := float64(simileCount) * 1000 / float64(runeCount)
		if simileCount >= simileDensityWarningCount && density >= simileDensityWarningPerThousand {
			severity := "warning"
			if simileCount >= simileDensityCriticalCount && density >= simileDensityCriticalPerThousand {
				severity = "critical"
			}
			issues = append(issues, models.QualityIssue{
				Reviewer: "deterministic", Type: "simile_density", Severity: severity, Location: "全文",
				Message: fmt.Sprintf(
					"正文使用了 %d 处明确比喻标记，约每千字 %.1f 处，修辞密度已压过人物行动和留白",
					simileCount, density,
				),
				Suggestion: "逐处检查比喻是否真正改变人物判断或场景压力；优先删除同义、装饰性和随后又被解释的意象，一个感受通常只留一个准确意象。",
			})
		}
	}
	// Some model drafts stay just below the short-paragraph ratio while still
	// placing a new paragraph roughly every sentence. Density catches that
	// layout without prescribing a fixed paragraph length or line count.
	if utf8.RuneCountInString(trimmed) >= minimumStructureAnalysisRunes &&
		len(paragraphs) >= minimumDenseParagraphs &&
		averageParagraphRunes <= maximumDenseAverage &&
		float64(paragraphRunes)/float64(len(paragraphs)) <= maximumParagraphRunesPerParagraph {
		issues = append(issues, models.QualityIssue{
			Reviewer: "deterministic", Type: "paragraph_oversegmentation", Severity: "critical", Location: "全文",
			Message: fmt.Sprintf(
				"正文被切成 %d 个自然段，平均 %d 字，段落密度超过正常阅读节奏",
				len(paragraphs), int(averageParagraphRunes),
			),
			Suggestion: "合并同一动作链、同一视角判断和同一信息回合；只在叙事功能真正改变时换段，避免逐句占行。",
		})
	}
	if utf8.RuneCountInString(trimmed) >= minimumStructureAnalysisRunes &&
		(len(paragraphs) < minimumReadableParagraphs || longest > maximumParagraphRunes) {
		issues = append(issues, models.QualityIssue{
			Reviewer: "deterministic", Type: "paragraph_structure", Severity: "critical", Location: "全文",
			Message: fmt.Sprintf(
				"正文只有 %d 个自然段，最长单段 %d 字，存在大段文本墙", len(paragraphs), longest,
			),
			Suggestion: "按动作单元、对白换人、视角和信息转折拆段；长短由当前叙事功能决定，避免整页文本墙，也不要机械套用固定句数。",
		})
	}

	ending := paragraphs[len(paragraphs)-1]
	if isChineseQualityLanguage(language) &&
		(genericClosingPattern.MatchString(strings.TrimSpace(ending)) ||
			genericTravelClosingPattern.MatchString(strings.TrimSpace(ending)) ||
			genericDepartureImagePattern.MatchString(strings.TrimSpace(ending)) ||
			genericInitiationClosingPattern.MatchString(strings.TrimSpace(ending))) {
		issues = append(issues, models.QualityIssue{
			Reviewer: "deterministic", Type: "ending_summary", Severity: "critical", Location: "最后一段",
			Message:    "章节以概括性继续前行/归于平静句收尾，没有形成可验证的连载钩子",
			Suggestion: "让结尾落在当场发生的选择、关系、后果、动作或信息变化上；与相邻章节错开形式，不必强制停在问句或结果揭晓前。",
		})
	}
	if isChineseQualityLanguage(language) && hasTailTimeRegression(paragraphs) {
		issues = append(issues, models.QualityIssue{
			Reviewer: "deterministic", Type: "ending_time_regression", Severity: "critical", Location: "最后一段",
			Message:    "章末在没有次日转场或回忆标记的情况下退回较早时段，疑似把旧收束附在新结尾之后",
			Suggestion: "删除回退的旧尾段；全章只保留一个时间终点，让最后一段承接人物当前地点、动作阶段、知情范围与物品状态。",
		})
	}
	issues = append(issues, detectIntraChapterNarrativeRepetition(paragraphs)...)
	if isChineseQualityLanguage(language) {
		issues = append(issues, detectIntraChapterSemanticReplay(paragraphs)...)
	}
	issues = append(issues, detectDialogueStructureIssues(trimmed, paragraphs)...)
	return issues
}

func findTraditionalChineseDrift(content string, limit int) string {
	if limit <= 0 {
		return ""
	}
	seen := make(map[rune]struct{}, limit)
	found := make([]rune, 0, limit)
	for _, value := range content {
		if strings.ContainsRune(simplifiedChineseOverlapRunes, value) ||
			(!strings.ContainsRune(traditionalChineseDriftRunes, value) &&
				!strings.ContainsRune(traditionalChineseSupplementRunes, value)) {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		found = append(found, value)
		if len(found) == limit {
			break
		}
	}
	return string(found)
}

func countPreciseSimileMarkers(content string) int {
	matches := preciseSimilePattern.FindAllStringIndex(content, -1)
	count := 0
	for _, match := range matches {
		if match[0] > 0 && strings.HasPrefix(content[match[0]:], "像") {
			prefix, _ := utf8.DecodeLastRuneInString(content[:match[0]])
			// These form ordinary image/imaging nouns or clauses such as
			// "图像一致" and "影像在屏幕上", not figurative markers.
			if strings.ContainsRune("图影画肖摄成", prefix) {
				continue
			}
		}
		count++
	}
	return count
}

// Dialogue can describe an appointment, a memory or a habitual time. Only
// narration establishes the scene clock. Keep the action between two quotes
// and separate its surrounding words so they cannot form a new time marker.
func narrativeClockProse(paragraph string) string {
	if strings.ContainsAny(paragraph, "“「『‘\"") {
		paragraph = clockQuotedSpanPattern.ReplaceAllString(paragraph, " ")
	}
	return strings.TrimSpace(paragraph)
}

func hasTailTimeRegression(paragraphs []string) bool {
	if len(paragraphs) < 3 {
		return false
	}
	ending := narrativeClockProse(paragraphs[len(paragraphs)-1])
	if ending == "" || forwardDayPattern.MatchString(ending) || retrospectPattern.MatchString(ending) {
		return false
	}
	endingPhase := narrativeDayPhase(ending)
	if endingPhase < 0 {
		return false
	}

	previousPhase := -1
	start := max(0, len(paragraphs)-16)
	for _, paragraph := range paragraphs[start : len(paragraphs)-1] {
		paragraph = narrativeClockProse(paragraph)
		if paragraph == "" {
			continue
		}
		if forwardDayPattern.MatchString(paragraph) {
			previousPhase = -1
		}
		if retrospectPattern.MatchString(paragraph) {
			continue
		}
		previousPhase = max(previousPhase, narrativeDayPhase(paragraph))
	}
	// A gap of two phases is deliberately conservative: it catches an afternoon
	// appendix after nightfall while avoiding ambiguous adjacent dusk markers.
	return previousPhase-endingPhase >= 2
}

func narrativeDayPhase(paragraph string) int {
	phase := -1
	for _, marker := range narrativeDayPhases {
		if marker.pattern.MatchString(paragraph) {
			phase = max(phase, marker.phase)
		}
	}
	return phase
}

func splitNarrativeParagraphs(content string) []string {
	// OpenAI-compatible relays are inconsistent about preserving blank lines and
	// can mix single and double separators in one response. Every explicit line
	// boundary is therefore a paragraph candidate; empty entries are discarded
	// by the caller before density and fragmentation checks run.
	return paragraphBreakPattern.Split(content, -1)
}

func detectDialogueStructureIssues(content string, paragraphs []string) []models.QualityIssue {
	if utf8.RuneCountInString(content) < 1500 {
		return nil
	}
	matches := dialogueSpanPattern.FindAllStringSubmatch(content, -1)
	if len(matches) < 8 {
		return nil
	}

	visibleRunes := utf8.RuneCountInString(strings.Join(strings.Fields(content), ""))
	dialogueRunes := 0
	questionCount := 0
	for _, match := range matches {
		if len(match) < 2 {
			continue
		}
		dialogueRunes += utf8.RuneCountInString(strings.Join(strings.Fields(match[1]), ""))
		if strings.ContainsAny(match[1], "？?") {
			questionCount++
		}
	}

	issues := make([]models.QualityIssue, 0, 3)
	dialogueRatio := float64(dialogueRunes) / float64(max(1, visibleRunes))
	longestDialogueOnlyRun := 0
	currentRun := 0
	for _, paragraph := range paragraphs {
		outside := dialogueSpanPattern.ReplaceAllString(paragraph, "")
		outside = strings.TrimFunc(outside, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsPunct(r)
		})
		if dialogueSpanPattern.MatchString(paragraph) && outside == "" {
			currentRun++
			longestDialogueOnlyRun = max(longestDialogueOnlyRun, currentRun)
			continue
		}
		currentRun = 0
	}
	questionRatio := float64(questionCount) / float64(max(1, len(matches)))
	if len(matches) >= 12 && dialogueRatio >= 0.65 {
		severity := "warning"
		if questionCount >= 6 && questionRatio >= 0.45 && longestDialogueOnlyRun >= 6 {
			severity = "critical"
		}
		issues = append(issues, models.QualityIssue{
			Reviewer: "deterministic", Type: "dialogue_overuse", Severity: severity, Location: "全文",
			Message:    fmt.Sprintf("对白占正文约 %.0f%%，存在用对话代替叙事、心理因果和关系反应的风险", dialogueRatio*100),
			Suggestion: "保留真正改变信息、关系或选择的对白；删去复述式问答，用原场景已有的判断、回避、动作后果或必要叙述承载余下信息。",
		})
	}
	if len(matches) >= 10 && questionCount >= 6 &&
		questionRatio >= 0.45 {
		severity := "warning"
		if questionCount >= 8 && questionRatio >= 0.60 && longestDialogueOnlyRun >= 6 {
			severity = "critical"
		}
		issues = append(issues, models.QualityIssue{
			Reviewer: "deterministic", Type: "dialogue_interrogation_chain", Severity: severity, Location: "全文",
			Message:    fmt.Sprintf("%d 轮对白中有 %d 轮提问，疑似连续提问—回答—解释", len(matches), questionCount),
			Suggestion: "检查人物是否只为交代设定而互相问答；用回避、行动、误解和信息差承载真正的交流目的。",
		})
	}

	if longestDialogueOnlyRun >= 6 {
		severity := "warning"
		if longestDialogueOnlyRun >= 8 {
			severity = "critical"
		}
		issues = append(issues, models.QualityIssue{
			Reviewer: "deterministic", Type: "dialogue_speaker_clarity", Severity: severity, Location: "全文",
			Message:    fmt.Sprintf("连续 %d 个纯对白段缺少动作、称谓或视角锚点，说话者可能难辨", longestDialogueOnlyRun),
			Suggestion: "在真正需要辨识说话者或呈现关系变化的位置补充称谓、动作、视线或人物特有语气。",
		})
	}
	return issues
}
