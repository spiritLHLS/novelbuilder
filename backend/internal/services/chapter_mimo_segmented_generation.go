package services

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/novelbuilder/backend/internal/gateway"
	"go.uber.org/zap"
)

// Long-reasoning relays can finish their visible completion budget on hidden
// reasoning before a 6k+ Chinese chapter begins. Segmenting only the prose contract
// keeps every call small enough to leave room for text. The completed segments
// stay in memory; the caller persists the chapter once, after all of them pass.
const mimoSegmentedChapterThreshold = 3_600
const mimoSegmentTargetMaxRunes = 1_800
const mimoMaxChapterSegments = 12
const mimoSegmentContextTailRunes = 4_000
const mimoSegmentAdjustmentAttempts = 3
const mimoSegmentContinuityAttempts = 3
const mimoSegmentDeadlineMaxPercent = 150
const mimoSegmentDeadlineTerminalMaxPercent = 125

// A provider can end a coherent scene just outside the adaptive soft target.
// Retaining at most this many extra runes is cheaper and safer than asking a
// second model call to rephrase a complete boundary solely for length.
const mimoSegmentNaturalBoundaryOverflowRunes = 64
const mimoSegmentReplayRunes = 72
const mimoSegmentReplayCoverage = 0.55
const mimoSegmentSemanticPriorTailRunes = 3_000
const mimoSegmentSemanticCandidateHeadRunes = 1_800
const mimoSegmentSemanticMinimumAnchorLength = 3
const mimoSegmentCompletionMinimumAnchors = 2
const mimoSegmentCompletionMinimumAnchorRunes = 10
const mimoSegmentCompletionMinimumResultRunes = 4
const mimoSegmentReplayMinimumAnchors = 2
const mimoSegmentReplayMinimumAnchorRunes = 8
const mimoSegmentEventBridgeContextRunes = 900
const mimoSegmentEventBridgeMaxRunes = 800
const mimoSemanticEvidenceWindowMaxUnits = 6
const mimoRejectedCandidateLogMaxRunes = 2_400

func mimoRejectedCandidateLogExcerpt(candidate string) string {
	enabled, err := strconv.ParseBool(strings.TrimSpace(os.Getenv("NOVELBUILDER_DEBUG_MIMO_CANDIDATE")))
	if err != nil || !enabled {
		return ""
	}
	return headMimoContinuityRunes(strings.TrimSpace(candidate), mimoRejectedCandidateLogMaxRunes)
}

var mimoSegmentDestructionCompletionPattern = regexp.MustCompile(`(?:撕碎|扯碎|绞碎|崩碎|破碎|碎裂|崩散|崩解|[裂散]成.{0,8}碎片)`)
var errMimoSegmentCandidateExhausted = errors.New("mimo chapter segment candidate attempts exhausted")
var numberedChapterOutlineEventPattern = regexp.MustCompile(`(?m)^\s*(\d{1,2})\.\s+(.+?)\s*$`)
var mimoWholeChapterChineseLengthPattern = regexp.MustCompile(`(?:正文|全章|整章|完整章节|字数)[^。！？\n]{0,36}\d[\d_,，\s]*(?:(?:至|到|-|—|~|～)\s*[\d_,，\s]*)?[^。！？\n]{0,12}(?:字|词)`)
var mimoWholeChapterEnglishLengthPattern = regexp.MustCompile(`(?i)(?:chapter|word\s+count)[^.!?\n]{0,36}\d[\d_,\s]*(?:(?:to|-|—|~)\s*[\d_,\s]*)?[^.!?\n]{0,12}words?`)
var mimoSegmentCompletionPattern = regexp.MustCompile(`(?i)(?:发现|察觉|觉察|感知|感到|感受到|捕捉到|触到|觉出|辨认出|认出|读出|读懂|看出|找到|意识到|判断出|推断出|确认|抵达|归位|恢复|失去|遗忘|要求|拒绝|破裂|获准|进驻|成功|完成|结束|终止|熄灭|消失|付出|支付|discover(?:s|ed|ing)?|detect(?:s|ed|ing)?|recogniz(?:e|es|ed|ing)|read|reads|found|finds?|realiz(?:e|es|ed|ing)|infer(?:s|red|ring)?|conclud(?:e|es|ed|ing)|confirm(?:s|ed|ing)?|arriv(?:e|es|ed|ing)|restore(?:s|d|ing)?|recover(?:s|ed|ing)?|los(?:e|es|t|ing)|forget(?:s|ting)?|forgot(?:ten)?|request(?:s|ed|ing)?|refus(?:e|es|ed|ing)|ruptur(?:e|es|ed|ing)|breaks?\s+(?:up|apart)|authori[sz](?:e|es|ed|ing)|approv(?:e|es|ed|ing)|grant(?:s|ed|ing)?|enter(?:s|ed|ing)?|station(?:s|ed|ing)?|succeed(?:s|ed|ing)?|complet(?:e|es|ed|ing)|finish(?:es|ed|ing)?|end(?:s|ed|ing)?|terminat(?:e|es|ed|ing)|発見|察知|感知|認識|読み取|見抜|確認|到達|復元|回復|失う|喪失|拒否|決裂|許可|承認|駐留|進駐|完了|終了|成功)`)
var mimoSegmentImplicitActionPattern = regexp.MustCompile(`(?:抄录|誊写|书写|写下|记下|记录|记载|锚定|藏入|藏起|隐藏|封存|现身|出现|提醒|叮嘱|嘱咐|叮咛|告诫|劝告|劝诫|警告|告知|通知|告诉|透露|揭示|揭露|揭穿|展示|提供|提交|交付|交给|递交|送出|归还|交换|带领|带到|进入|离开|前往|返回|来到|赶赴|撤退|逃离|遇见|会见|拜访|邀请|邀约|约见|约集|约来|请来|叫来|唤来|召来|传信|递信|送信|观察|注意到|看见|听见|听到|触碰|读取|阅读|查阅|读到|译出|辨别|核对|对照|整理|检索|调查|审问|询问|追问|回答|解释|承认|否认|同意|接受|决定|选择|建议|提出|提议|要求|命令|拒绝|阻止|制止|保护|释放|囚禁|抓住|救出|杀死|击败|攻击|反击|跟踪|追踪|截获|锁定|破解|打开|关闭|合上|锁上|解开|撕毁|销毁|烧毁|挖出|取出|拿出|放入|放下|贴合|按下|启动|停止|中断|发动|施展|召唤|唤醒|苏醒|闪过|浮现|忘却|记起|回忆|背诵|复述|诵读|吟唱|哭诉|呼唤|质疑|驳回|上报|传讯|宣告|宣布|替换|转移|安装|嵌入|清点|召集|达成|签署|建立|摧毁|修复|改变|成为|加入|退出|获得|夺取|偷走|使用|检验|测试|支付|付出|受伤|死亡)`)
var mimoSegmentImplicitActionSupplementPattern = regexp.MustCompile(`(?:旁听|转向|提及|堵住|指出|破译|吻合|发热|传出|通过|丧失|读完|收到|目睹|留下|得知|获知|拦住|面见|撬开|靠近|查到|开口|供出|指挥|讲述|发送|交谈|瞥见|低语|绘制|灌入|亮起|捕获|请求|夹入|夹带|注视|复现|遭受|服务|坦白|投射|组织|混入|接头|获悉|说出|制造|计算|爆发|冲入|派出|激活|感受|注入|组建|带入|产生|绘出|标注|测量|测得|回报|急报|推算|调动|念出|主张|反对|辐射|拉出|分析|引动|生成|形成|搬运|负责|报出|探测|检测|比对|触发|侵入|扩展|滑入|发光|回应|亮出|暗示|展开|涌入|切断|建模|退去|翻出|端详|藏好|画出|声称|报告|汇报|省略|闪烁|调整|暴露|执行|响应|绕过|喊出|停笔|出发|回望|转身|踏入|消耗|停顿|辨析|冒险|遭遇|穿越|吸收|筛选|证实|刻下|陷入|体验|突变|指向|封回|归档|递来|递出|截断|压缩|绘图|盘问|搬出|送交|接近|刻满|描述|崩溃|诵念|判断|困惑|滑开|呼喊|颤动|震动|共振|反应|排斥|搜索|失效|碎裂|蔓延|收窄|封锁|覆盖|改写|抵抗|呐喊|分裂|剥离|融合|坍缩|收缩|崩解|成型|灌注|承诺|撤回|调停|接收|侵蚀|渗入|重组|重排|连接|断开|失控|过载|支吾|掩饰|遮掩|搪塞|敷衍|回避|脱身|放行)`)
var mimoSegmentImplicitActionStatePattern = regexp.MustCompile(`(?:撤离|推断|刻有|埋下|坦承|陈述|反问|引至|矗立|证明|同步|权衡|阻拦|拼合|拼出|放弃|封印|绑定|分类|部署|指控|沦为|扩大|尝试|试图|评估|引发|被困|批注|突破|压制|击退|刻出|争取|显示|对质|传送|挣脱|移动|跟随|诵出|深入|传递|独坐|引向|泄出|推测|斡旋|表态|支持|梦游|直奔|探索|问出|出席|推演|列出|汇总|呈递|守护|维持|塞入|填满|理解|稳定|模糊|融入|消散|陈列|保存|管控|迫近|阵亡|增援|迷走|踏足|加剧|升级|关停|倒向|偏离|低于|高于|不足|超过|一致|相同|断裂|静止|扩大|缩短|恶化|加速)`)
var mimoSegmentIncompletePattern = regexp.MustCompile(`(?i)(?:尚未|还未|仍未|并未|未曾|没有|尚无|仍无|还没|没能|未能|准备|打算|计划|将要|将会|即将|正要|就要|试图|差点|险些|是否|能否|如果|若是|除非|可能|也许|或许|待(?:到|完成|确认)|not\s+yet|hasn['’]?t|haven['’]?t|didn['’]?t|doesn['’]?t|cannot|can['’]?t|failed\s+to|plans?\s+to|intends?\s+to|prepares?\s+to|about\s+to|will\s+|would\s+|might\s+|may\s+|if\s+|unless\s+|まだ|未だ|していない|できなかった|予定|つもり|しようと)`)
var mimoSegmentPronounCompletionPattern = regexp.MustCompile(`(?i)(?:它|这(?:一|股|种|道|份)?|那(?:一|股|种|道|份)?|其|上述|波动|痕迹|线索|结果|代价|记忆|\b(?:it|this|that|these|those)\b)`)
var mimoSegmentRestartPattern = regexp.MustCompile(`(?:起初|最初|重新|再次|再度|开始|尝试|下一步|按照.{0,24}(?:手札|指引|图示|步骤)|调整(?:着)?呼吸|集中.{0,24}(?:精神|意识|注意|心神)|将.{0,24}(?:精神力|意识|注意|心神).{0,24}(?:沉入|集中|引导|送出))`)
var mimoSemanticEventReplayNumberPattern = regexp.MustCompile(`completed outline event (\d+)`)
var mimoSingleSegmentEventPlanPattern = regexp.MustCompile(`计划第(\d+)-(\d+)段`)

type chapterProseResult struct {
	Content         string
	InputTokens     int
	OutputTokens    int
	ReasoningEffort string
	SegmentCount    int
}

type chapterProseSegment struct {
	Min int
	Max int
}

func usesMimoSegmentedChapterGeneration(llmConfig map[string]interface{}, wordsMax int) bool {
	if wordsMax < mimoSegmentedChapterThreshold || llmConfig == nil {
		return false
	}
	model, _ := llmConfig["model"].(string)
	return gateway.IsLongReasoningModel(model)
}

func planMimoChapterSegments(wordsMin, wordsMax int, minimumCounts ...int) []chapterProseSegment {
	if wordsMax <= 0 {
		return nil
	}
	minimumCount := 0
	for _, minimum := range minimumCounts {
		minimumCount = max(minimumCount, minimum)
	}
	if minimumCount > mimoMaxChapterSegments {
		return nil
	}

	count := (wordsMax + mimoSegmentTargetMaxRunes - 1) / mimoSegmentTargetMaxRunes
	if count < 2 {
		count = 2
	}
	if minimumCount > count {
		count = minimumCount
	}
	if count > mimoMaxChapterSegments {
		count = mimoMaxChapterSegments
	}

	segments := make([]chapterProseSegment, 0, count)
	for index := 0; index < count; index++ {
		minRunes := wordsMin / count
		if index < wordsMin%count {
			minRunes++
		}
		maxRunes := wordsMax / count
		if index < wordsMax%count {
			maxRunes++
		}
		segments = append(segments, chapterProseSegment{Min: minRunes, Max: maxRunes})
	}
	return segments
}

func mimoSegmentSoftMax(segment chapterProseSegment) int {
	if segment.Max <= segment.Min {
		return segment.Max
	}
	return segment.Min + (segment.Max-segment.Min+1)/2
}

func buildMimoChapterSegmentPrompt(
	chapterContract, priorContent string,
	index, total int, segment chapterProseSegment,
	outlineEvents ...string,
) string {
	outlineContract := ""
	if len(outlineEvents) > 0 {
		outlineContract = outlineEvents[0]
	}
	return buildMimoChapterSegmentPromptWithProgress(
		chapterContract, priorContent, index, total, segment, outlineContract,
		mimoCompletedOutlineEventCount(priorContent, outlineContract),
	)
}

func buildMimoChapterSegmentPromptWithProgress(
	chapterContract, priorContent string,
	index, total int, segment chapterProseSegment,
	outlineContract string,
	confirmedEvents int,
) string {
	position := "中段"
	if index == 0 {
		position = "开端"
	} else if index == total-1 {
		position = "末段"
	}

	var prompt strings.Builder
	fmt.Fprintf(&prompt, `【连续分段正文任务】
系统会按顺序合并 %d 段，构成同一章完整正文。你只输出第 %d 段（%s），约 %d-%d 字的连续小说正文。

这不是独立短文，不要写标题、段号、场景卡、摘要、分隔线、修改说明或对前段的复述。延续已有动作、语气、知情边界和未解决的压力；同一动作链可以自然跨段。除最后一段外，不得为本段强造收束、预告或断章。最后一段才依照整章合同落在真正改变判断、选择、关系或后果的位置。

【整章剧情与文风合同】
%s`, total, index+1, position, segment.Min, segment.Max, strings.TrimSpace(chapterContract))
	if outlineContract != "" {
		if milestone := buildMimoSegmentEventMilestoneWithProgress(
			outlineContract, index, total, priorContent, confirmedEvents,
		); milestone != "" {
			prompt.WriteString("\n\n")
			prompt.WriteString(milestone)
		}
	}

	if previous := strings.TrimSpace(priorContent); previous != "" {
		prompt.WriteString("\n\n【已完成正文的最近承接】\n")
		prompt.WriteString(tailPromptRunes(previous, mimoSegmentContextTailRunes))
	}
	if index == total-1 {
		prompt.WriteString("\n\n【末段连续性硬约束】整章只能有一个最终时间与状态。末段必须从已完成承接继续到真正结尾；若已经推进到更晚时段、更新地点、完成动作或新的知情状态，不得再附一段回到较早时段/地点的旧收束，也不得用‘继续向前、身影远去’概括替代刚发生的具体选择或后果。")
	}
	prompt.WriteString(`

【本段阅读感受硬约束】
- 不要把章纲写成时间清单。压缩无关过场，把当前事件中真正改变处境、选择或关系的一拍留在现场。
- 使用人物会说、会想、会观察到的具体中文，不用项目式抽象名称、项目管理、数据处理或技术架构行话命名普通心理、动作与线索；设定中确有同名实物或制度时也不得拿它泛化代替人物体验。同一事实只写一次，写清后立即推进。
- 关键刺激必须经过视角人物的利害、偏见、自辩或误判，并在注意偏移、答非所问、不合算的动作、选择或关系后果中留下可追踪变化。人物可以拒绝改变，但代价必须看得见；不贴情绪标签，不补库存生理反应或长段自我分析，也不把每个场景套成同一情绪公式。
- 描写到足以改变人物判断或压力即止。减少形容和装饰性比喻；禁止在已成立的异常后穷举“没有什么、也没有什么”或“不是什么、更像什么”，不再追加意义说明。分开现场事实、人物猜测和真相，给读者公平线索而不提供标准答案。
- 同一动作链、视角判断或信息回合自然合段，不要两句话就反复单独占行。对话换人时让指代可辨，但不给每句强塞动作标签；避免连续“提问—回答—解释”和双方轮流复述共同已知信息。`)
	prompt.WriteString("\n\n只输出这一段连续正文。")
	prompt.WriteString("\n\n本段必须在完整句末边界结束；不得输出 Markdown 强调、列表、标题、编辑说明、服务端合同词，也不得逐字粘贴章纲叙述。")
	return prompt.String()
}

func buildMimoSharedChapterContract(chapterContract, outlineContract string) string {
	contract := strings.TrimSpace(chapterContract)
	if contract == "" {
		return ""
	}
	contract = sanitizeMimoSharedChapterInstructions(contract)
	if outline := strings.TrimSpace(outlineContract); outline != "" {
		contract = strings.Replace(contract, outline, "（具体章纲事件由服务端按分段逐项下发）", 1)
	}

	// Regeneration feedback frequently mixes future-event restatements with
	// continuity and prose constraints. Exposing the whole block to every
	// segment makes the relay finish the outline in its first completion, while
	// dropping it also loses facts such as an absent parent being missing rather
	// than dead. Keep the non-event contract and let the server milestone expose
	// each outline event only when its segment is scheduled.
	const directionMarker = "\n\n本章特别方向："
	const closingMarker = "\n\n请直接输出章节正文"
	if start := strings.Index(contract, directionMarker); start >= 0 {
		searchFrom := start + len(directionMarker)
		end := len(contract)
		if relativeEnd := strings.Index(contract[searchFrom:], closingMarker); relativeEnd >= 0 {
			end = searchFrom + relativeEnd
		}
		sharedDirection := buildMimoSharedDirectionContract(
			contract[searchFrom:end], outlineContract,
		)
		var replacement strings.Builder
		if sharedDirection != "" {
			replacement.WriteString("\n\n【本章特别方向中的共享硬约束】\n")
			replacement.WriteString(sharedDirection)
		}
		replacement.WriteString("\n\n【重写反馈执行方式】章纲事件复述不进入共享合同；当前分段只执行服务端里程碑明确下发的事件，合并后由同一质量门禁逐项核对。")
		contract = contract[:start] + replacement.String() + contract[end:]
	}
	return strings.TrimSpace(contract)
}

func sanitizeMimoSharedChapterInstructions(contract string) string {
	const lengthBoundary = "（整章字数由服务端分段预算与最终合并统一验收）"
	contract = mimoWholeChapterChineseLengthPattern.ReplaceAllString(contract, lengthBoundary)
	contract = mimoWholeChapterEnglishLengthPattern.ReplaceAllString(contract, lengthBoundary)
	for _, instruction := range []string{
		"请生成一个完整章节", "请生成完整章节", "生成一个完整章节", "生成完整章节",
	} {
		contract = strings.ReplaceAll(contract, instruction, "按服务端当前分段推进正文")
	}
	return contract
}

func buildMimoSharedDirectionContract(direction, outlineContract string) string {
	direction = strings.TrimSpace(direction)
	events := parseMimoChapterOutlineEvents(outlineContract)
	if direction == "" || len(events) == 0 {
		return direction
	}

	clauses := splitMimoDirectionClauses(direction)
	shared := make([]string, 0, len(clauses))
	for _, clause := range clauses {
		clause = strings.TrimSpace(clause)
		if clause == "" || mimoDirectionClauseRestatesEvent(clause, events) {
			continue
		}
		shared = append(shared, clause)
	}
	return strings.Join(shared, "\n")
}

func splitMimoDirectionClauses(direction string) []string {
	clauses := make([]string, 0, 12)
	start := 0
	for index, r := range direction {
		if !strings.ContainsRune("。！？!?；;\n", r) {
			continue
		}
		end := index + utf8.RuneLen(r)
		if clause := strings.TrimSpace(direction[start:end]); clause != "" {
			clauses = append(clauses, clause)
		}
		start = end
	}
	if start < len(direction) {
		if clause := strings.TrimSpace(direction[start:]); clause != "" {
			clauses = append(clauses, clause)
		}
	}
	return clauses
}

func mimoDirectionClauseRestatesEvent(clause string, events []string) bool {
	compactClause := string(compactMimoSemanticRunes(clause))
	if compactClause == "" {
		return false
	}
	// These describe cross-segment invariants even when they mention an entity
	// that also appears in an event. They must remain visible to every segment.
	for _, marker := range []string{
		"连续性", "沿用", "早逝", "职业", "身份", "亲属关系", "来源",
		"不同物件", "同一物件", "可见转场", "场景转场", "跳场", "时间倒回",
		"POV", "视角", "文风", "段落", "对白", "说话者", "心理", "留白",
		"结尾", "断章", "字数", "成对否定", "比喻", "形容", "流水账",
		"提问", "解释性", "共同已知", "合并重复", "删除",
	} {
		if strings.Contains(clause, marker) {
			return false
		}
	}

	for eventIndex, event := range events {
		compactEvent := string(compactMimoSemanticRunes(event))
		if compactEvent == "" {
			continue
		}
		if strings.Contains(compactClause, compactEvent) ||
			(utf8.RuneCountInString(compactClause) >= 8 && strings.Contains(compactEvent, compactClause)) {
			return true
		}
		anchors := distinctiveMimoEventAnchors(events, eventIndex, compactClause)
		anchorRunes := 0
		for _, anchor := range anchors {
			anchorRunes += utf8.RuneCountInString(anchor)
		}
		if len(anchors) >= 2 && anchorRunes >= 8 {
			return true
		}
		sharedBigrams, coverage := mimoDirectionEventBigramOverlap(compactClause, compactEvent)
		if sharedBigrams >= 3 && coverage >= 0.25 {
			return true
		}
	}
	return false
}

func mimoDirectionEventBigramOverlap(clause, event string) (int, float64) {
	clauseSet := mimoRuneNgramSet(clause, 2)
	eventSet := mimoRuneNgramSet(event, 2)
	if len(clauseSet) == 0 || len(eventSet) == 0 {
		return 0, 0
	}
	shared := 0
	for gram := range clauseSet {
		if _, ok := eventSet[gram]; ok {
			shared++
		}
	}
	return shared, float64(shared) / float64(min(len(clauseSet), len(eventSet)))
}

func mimoRuneNgramSet(content string, size int) map[string]struct{} {
	runes := []rune(content)
	if size <= 0 || len(runes) < size {
		return nil
	}
	grams := make(map[string]struct{}, len(runes)-size+1)
	for index := 0; index+size <= len(runes); index++ {
		grams[string(runes[index:index+size])] = struct{}{}
	}
	return grams
}

func buildMimoSharedSystemContract(systemPrompt, outlineContract string) string {
	shared := strings.TrimSpace(systemPrompt)
	for _, heading := range []string{
		"=== 当前章节大纲 ===",
		"=== 下一章概要（仅供过渡铺垫参考，不可提前展开）===",
	} {
		shared = removeMimoPromptEvidenceSection(shared, heading)
	}
	for _, event := range parseMimoChapterOutlineEvents(outlineContract) {
		if event = strings.TrimSpace(event); event != "" {
			shared = strings.ReplaceAll(shared, event, "（事件内容由服务端当前分段里程碑下发）")
		}
	}
	return strings.TrimSpace(shared)
}

func removeMimoPromptEvidenceSection(prompt, heading string) string {
	start := strings.Index(prompt, heading)
	if start < 0 {
		return prompt
	}
	searchFrom := start + len(heading)
	if relativeEnd := strings.Index(prompt[searchFrom:], "\n\n=== "); relativeEnd >= 0 {
		end := searchFrom + relativeEnd
		return strings.TrimSpace(prompt[:start] + prompt[end:])
	}
	return strings.TrimSpace(prompt[:start])
}

func parseMimoChapterOutlineEvents(outlineEvents string) []string {
	matches := numberedChapterOutlineEventPattern.FindAllStringSubmatch(strings.TrimSpace(outlineEvents), -1)
	if len(matches) == 0 {
		return nil
	}
	events := make([]string, 0, min(3, len(matches)))
	expected := 1
	for _, match := range matches {
		if len(match) < 3 || len(events) == 3 {
			break
		}
		number, err := strconv.Atoi(match[1])
		if err != nil || number != expected {
			break
		}
		event := strings.Trim(strings.TrimSpace(match[2]), "*_`~ ")
		event = strings.NewReplacer("**", "", "__", "", "~~", "", "`", "").Replace(event)
		if event == "" {
			break
		}
		events = append(events, event)
		expected++
	}
	return events
}

func mimoSegmentEventAllocation(eventCount, segmentCount int) []int {
	if eventCount <= 0 || segmentCount <= 0 || eventCount > segmentCount {
		return nil
	}
	allocation := make([]int, eventCount)
	for index := range allocation {
		allocation[index] = segmentCount / eventCount
	}
	remaining := segmentCount % eventCount
	// Openings commonly need one call to establish actionable evidence and a
	// second to complete the first event, while compound interiors carry action
	// plus observable cost. Give slack to the opening, then interiors, and leave
	// the final call focused on the terminal choice and consequence.
	order := make([]int, 0, eventCount)
	order = append(order, 0)
	for index := 1; index < eventCount-1; index++ {
		order = append(order, index)
	}
	if eventCount > 1 {
		order = append(order, eventCount-1)
	}
	for index := 0; index < remaining; index++ {
		allocation[order[index%len(order)]]++
	}
	return allocation
}

func mimoSegmentMilestoneRequiresEventCompletion(contract string) bool {
	if strings.Contains(contract, "最迟完成段") {
		return true
	}
	match := mimoSingleSegmentEventPlanPattern.FindStringSubmatch(contract)
	if len(match) != 3 {
		return false
	}
	first, firstErr := strconv.Atoi(match[1])
	last, lastErr := strconv.Atoi(match[2])
	return firstErr == nil && lastErr == nil && first == last
}

func buildMimoSegmentEventMilestone(
	outlineEvents string,
	segmentIndex, segmentCount int,
	acceptedPrior ...string,
) string {
	priorContent := ""
	if len(acceptedPrior) > 0 {
		priorContent = acceptedPrior[0]
	}
	return buildMimoSegmentEventMilestoneWithProgress(
		outlineEvents, segmentIndex, segmentCount, priorContent,
		mimoCompletedOutlineEventCount(priorContent, outlineEvents),
	)
}

func buildMimoSegmentEventMilestoneWithProgress(
	outlineEvents string,
	segmentIndex, segmentCount int,
	acceptedPrior string,
	confirmedEvents int,
) string {
	events := parseMimoChapterOutlineEvents(outlineEvents)
	if len(events) == 0 || segmentIndex < 0 || segmentIndex >= segmentCount {
		return ""
	}
	allocation := mimoSegmentEventAllocation(len(events), segmentCount)
	if len(allocation) != len(events) {
		return ""
	}
	activeEvent, firstSegment, lastSegment := 0, 0, allocation[0]-1
	for activeEvent < len(allocation)-1 && segmentIndex > lastSegment {
		firstSegment = lastSegment + 1
		activeEvent++
		lastSegment += allocation[activeEvent]
	}
	completedEvents := min(max(0, confirmedEvents), len(events))
	if strings.TrimSpace(acceptedPrior) != "" {
		completedEvents = mimoCompletedOutlineEventCountWithFloor(
			acceptedPrior, outlineEvents, completedEvents,
		)
		// The same completion detector also guards the final merged chapter, so
		// static scheduling must never skip an event that detector still considers
		// incomplete. A delayed compound event retains control until its action,
		// observable result and cost all have direct evidence. Strong evidence may
		// still advance early by increasing completedEvents.
		activeEvent = completedEvents
		if activeEvent < len(events) {
			firstSegment = 0
			for eventIndex := 0; eventIndex < activeEvent; eventIndex++ {
				firstSegment += allocation[eventIndex]
			}
			lastSegment = firstSegment + allocation[activeEvent] - 1
			// A delayed event keeps control of the current call. Future event text
			// remains hidden until accepted prose proves this event complete.
			firstSegment = min(firstSegment, segmentIndex)
			lastSegment = max(lastSegment, segmentIndex)
		}
	}

	var milestone strings.Builder
	milestone.WriteString("【服务端事件推进里程碑】\n")
	milestone.WriteString("这是跨调用共享的章纲进度。单次调用只暴露当前事件，后续事件内容由服务端保管，避免提前写完或反复重演。\n")
	if completedEvents > 0 {
		fmt.Fprintf(&milestone,
			"事件1-%d已由服务端从接纳正文确认完成；它们的事实只存在于承接正文，禁止复述、回忆式复演或重新准备。\n",
			completedEvents)
	}
	if activeEvent >= len(events) {
		fmt.Fprintf(&milestone,
			"全部%d项章纲事件已在接纳正文中完成。本段只能从最新状态继续写可见后果、关系余震与本章断章，不得重新进入任何事件的准备、施行或解释阶段，也不得新增章纲外主要事件。",
			len(events))
	} else if segmentIndex == lastSegment {
		fmt.Fprintf(&milestone, "当前唯一可执行事件%d（计划第%d-%d段）：%s\n",
			activeEvent+1, firstSegment+1, lastSegment+1, events[activeEvent])
		clauses := splitMimoEventClauses(events[activeEvent])
		if len(clauses) > 1 {
			milestone.WriteString("服务端将当前事件拆成以下原子验收项；每项都须在本段或承接正文中有独立、肯定、已经发生的现场证据：")
			for index, clause := range clauses {
				fmt.Fprintf(&milestone, " %d.%s；", index+1, clause)
			}
			milestone.WriteString("不得只用准备、猜测、摘要或氛围暗示代替，也不得为了补一项删掉另一项。\n")
		}
		fmt.Fprintf(&milestone,
			"本段是事件%d的最迟完成段：必须让该事件的关键动作、直接结果和通向下一事件的因果成立；不得只铺气氛、重复证据或停在开始前。", activeEvent+1)
	} else {
		fmt.Fprintf(&milestone, "当前唯一可执行事件%d（计划第%d-%d段）：%s\n",
			activeEvent+1, firstSegment+1, lastSegment+1, events[activeEvent])
		fmt.Fprintf(&milestone,
			"本段推进事件%d的必要动作和人物反应。若承接已经提前完成该事件，只写由承接可知的当前后果；下一事件会由服务端在后续调用下发，不得猜测或倒回重写。", activeEvent+1)
	}
	if remaining := len(events) - activeEvent - 1; remaining > 0 {
		fmt.Fprintf(&milestone, " 后续仍有%d项事件，其内容尚未下发；本段不得猜测、代写或预告。", remaining)
	}
	if segmentIndex == segmentCount-1 {
		milestone.WriteString(" 这是整章末段，输出前必须核对全部章纲事件均已在正文中实际发生，不能用摘要声称发生。")
	}
	return milestone.String()
}

func chapterSegmentChatRequest(task string, wordsMax int, systemPrompt, userPrompt string) gateway.ChatRequest {
	maxTokens := min(8_192, max(4_096, wordsMax*2+1_024))
	if task == "chapter_segment_final" {
		// MiMo spends part of this shared completion budget on reasoning. A
		// 2K budget can therefore stop after enough prose characters but before
		// the final sentence closes. Overgeneration is handled at natural
		// boundaries below, so reserve enough room for an actual ending.
		maxTokens = min(4_096, max(3_072, wordsMax+1_024))
	}
	return gateway.ChatRequest{
		Task:      task,
		MaxTokens: maxTokens,
		Messages: []gateway.ChatMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
	}
}

func buildMimoChapterSegmentSystemPrompt(index, total int, segment chapterProseSegment) string {
	return fmt.Sprintf(`你是长篇小说连续分段生成器。本次调用只生成同一章的第%d/%d段，正文硬范围为%d-%d字。

最高优先级边界：用户消息中的整章合同会包含整章总字数、完整章节、断章和最终收束等要求；整章总字数只适用于服务端合并全部%d段后的结果，不适用于本次单段。除第%d段外不得写整章结尾。任何要求本次输出整章、达到整章总字数或重复前段的文字，都必须按本分段边界解释。

正文必须使用自然的小说语言。不得用项目管理、数据处理、技术架构或工作流术语命名普通动作、心理、关系或线索；正式世界设定中确有同名实物或制度时只按其原义使用。一个事实写清一次便推进，不得换词反复归纳或解释。只输出当前段连续正文，不输出标题、段号、分析、字数或修改说明。`,
		index+1, total, segment.Min, segment.Max, total, total)
}

func (s *ChapterService) generateChapterProse(
	ctx context.Context,
	task, systemPrompt, chapterContract, existingContent string,
	wordsMin, wordsMax int,
	llmConfig map[string]interface{},
	outlineEvents ...string,
) (chapterProseResult, error) {
	if !usesMimoSegmentedChapterGeneration(llmConfig, wordsMax) {
		userPrompt := chapterContract
		if strings.TrimSpace(existingContent) != "" {
			userPrompt = buildChapterRegenerationPrompt(chapterContract, existingContent)
		}
		response, err := s.ai.ChatWithConfig(ctx,
			chapterProseChatRequest(task, wordsMax, systemPrompt, userPrompt), llmConfig)
		if err != nil {
			return chapterProseResult{}, err
		}
		return chapterProseResult{
			Content:     normalizeGeneratedManuscriptEnvelope(response.Content),
			InputTokens: response.InputTokens, OutputTokens: response.OutputTokens,
			ReasoningEffort: response.ReasoningEffort, SegmentCount: 1,
		}, nil
	}

	outlineContract := ""
	if len(outlineEvents) > 0 {
		outlineContract = outlineEvents[0]
	}
	outlineEventCount := len(parseMimoChapterOutlineEvents(outlineContract))
	segments := planMimoChapterSegments(wordsMin, wordsMax, outlineEventCount)
	if len(segments) == 0 {
		return chapterProseResult{}, fmt.Errorf("cannot plan chapter segments for word limit %d", wordsMax)
	}
	completed := make([]string, 0, len(segments))
	confirmedOutlineEvents := 0
	result := chapterProseResult{SegmentCount: len(segments)}
	continuityAttempts := ProjectGenerationSettingsFromContext(ctx).Recovery.SegmentContinuityAttempts
	sharedSystemContract := buildMimoSharedSystemContract(systemPrompt, outlineContract)
	sharedChapterContract := buildMimoSharedChapterContract(chapterContract, outlineContract)
	combinedContract := "【整章系统证据与规则】\n" + sharedSystemContract +
		"\n\n【本章共享生成要求】\n" + sharedChapterContract
	if strings.TrimSpace(existingContent) != "" {
		combinedContract += "\n\n【重生成隔离规则】本次按正式证据和当前质量反馈干净重写整章。被驳回旧正文不会进入任何分段调用，也不是承接前文；不得凭空补回旧稿中的角色、职业、地点、道具、动作、事件或结尾。"
	}
	for index, segment := range segments {
		hardMax := mimoSegmentHardMax(wordsMax, completed, segments, index)
		target := segment
		target.Min = mimoAdaptiveSegmentMinimum(wordsMin, completed, segments, index)
		// The project setting is the center of the default tolerance range. Relay
		// models tend to fill every advertised upper bound, so expose the midpoint
		// as the normal segment ceiling while retaining wordsMax as the hard repair
		// budget. Explicit fixed ranges remain unchanged.
		target.Max = max(target.Min, mimoSegmentSoftMax(segment))
		if target.Max > hardMax {
			target.Max = hardMax
		}
		if index == len(segments)-1 && outlineEventCount > 0 {
			target = mimoCompletedEventsFinalSegmentRange(
				target, wordsMin, hardMax, completed,
				confirmedOutlineEvents >= outlineEventCount,
			)
		}
		if target.Max < target.Min {
			return chapterProseResult{}, fmt.Errorf(
				"chapter segment %d/%d has no remaining word budget: hard max %d is below adaptive minimum %d",
				index+1, len(segments), hardMax, target.Min,
			)
		}
		segmentTask := "chapter_segment_generation"
		if index == len(segments)-1 {
			segmentTask = "chapter_segment_final"
		}
		priorContent := strings.Join(completed, "\n\n")
		eventRepairHardMax := mimoSegmentEventRepairHardMax(
			wordsMax, completed, segments, index,
		)
		if eventRepairHardMax < target.Min {
			return chapterProseResult{}, fmt.Errorf(
				"chapter segment %d/%d has no event-repair budget: repair max %d is below adaptive minimum %d",
				index+1, len(segments), eventRepairHardMax, target.Min,
			)
		}
		content := ""
		acceptedReasoningEffort := ""
		continuityFeedback := ""
		repairState := mimoSegmentContinuityRepairState{}
		lastContinuityFailure := ""
		for attempt := 1; attempt <= continuityAttempts; attempt++ {
			segmentPrompt := buildMimoChapterSegmentPromptWithProgress(
				combinedContract, priorContent,
				index, len(segments), target, outlineContract, confirmedOutlineEvents,
			)
			attemptTask := segmentTask
			systemPrompt := buildMimoChapterSegmentSystemPrompt(index, len(segments), target)
			eventBridge := false
			eventBridgeBase := ""
			eventBridgeMergedMax := 0
			if repairState.candidate != "" {
				eventBridgeHardMax := mimoEventBridgeHardMax(
					eventRepairHardMax, hardMax, attempt, continuityAttempts,
				)
				deadlineMax := mimoSegmentDeadlineMax(target.Max, eventBridgeHardMax)
				eventBridgeMergedMax = mimoSegmentDeadlineTerminalMax(
					deadlineMax, eventBridgeHardMax,
				)
				retained, retainErr := prepareMimoSegmentContinuityBridgeBase(
					repairState.candidate, eventBridgeMergedMax,
				)
				if retainErr != nil {
					// A bridge can only be attached to a whole retained scene. If its
					// sentence boundary cannot fit the remaining chapter budget, using
					// that scene again would either truncate prose or waste every later
					// retry on the same impossible merge. Keep the accumulated event
					// feedback, discard this retained candidate, and spend this call on a
					// clean current-segment rewrite instead.
					continuityFeedback = "服务端无法在整章长度预算内保留上一候选的完整句末，不能把缺失事件附在截断文本后；本次丢弃该候选，从已完成正文的最后动作完整重写当前段。 " + continuityFeedback
					repairState.candidate = ""
				} else {
					eventBridgeBase = retained
					segmentPrompt = buildMimoSegmentContinuityBridgePrompt(
						eventBridgeBase, continuityFeedback,
					)
					attemptTask = "chapter_segment_revision"
					systemPrompt = buildMimoSegmentContinuityBridgeSystemPrompt()
					eventBridge = true
				}
			}
			if !eventBridge && continuityFeedback != "" {
				segmentPrompt += "\n\n【服务端驳回上一候选】" + continuityFeedback +
					" 本次必须从已完成承接继续，只写当前事件阶段；不得复述、改写复演或回到较早时间/地点。"
			}
			request := chapterSegmentChatRequest(attemptTask, target.Max,
				systemPrompt, segmentPrompt)
			response, callErr := s.ai.ChatWithConfig(ctx, request, llmConfig)
			if callErr != nil {
				return chapterProseResult{}, fmt.Errorf("generate chapter segment %d/%d: %w", index+1, len(segments), callErr)
			}
			result.InputTokens += response.InputTokens
			result.OutputTokens += response.OutputTokens
			candidate, trimmedIncompleteTail := normalizeMimoGeneratedSegmentCandidate(response.Content)
			if candidate == "" {
				return chapterProseResult{}, fmt.Errorf("generate chapter segment %d/%d: empty content", index+1, len(segments))
			}
			if trimmedIncompleteTail && s.logger != nil {
				s.logger.Info("chapter segment incomplete tail discarded",
					zap.Int("segment", index+1), zap.Int("segments", len(segments)),
					zap.Int("retained_word_count", utf8.RuneCountInString(candidate)))
			}
			if eventBridge {
				bridgeRunes := utf8.RuneCountInString(candidate)
				retainedRunes := utf8.RuneCountInString(eventBridgeBase)
				uncompressedMergedRunes := retainedRunes + 2 + bridgeRunes
				candidate, callErr = appendMimoSegmentContinuityBridge(
					eventBridgeBase, candidate, eventBridgeMergedMax,
				)
				if callErr != nil {
					continuityFeedback = "服务端未能把上一响应识别为可用的短接续桥段：" + callErr.Error() +
						" 本次只输出承接候选末尾的新增现场段落，不得复述完整候选。 " + continuityFeedback
					if attempt < continuityAttempts {
						continue
					}
					return chapterProseResult{}, fmt.Errorf(
						"%w: merge chapter segment %d/%d event bridge: %w",
						errMimoSegmentCandidateExhausted, index+1, len(segments), callErr,
					)
				}
				if s.logger != nil {
					s.logger.Info("chapter event bridge appended",
						zap.Int("segment", index+1), zap.Int("segments", len(segments)),
						zap.Int("source_word_count", utf8.RuneCountInString(repairState.candidate)),
						zap.Int("retained_word_count", retainedRunes),
						zap.Int("bridge_word_count", bridgeRunes),
						zap.Int("uncompressed_merged_word_count", uncompressedMergedRunes),
						zap.Int("merged_word_count", utf8.RuneCountInString(candidate)),
						zap.Int("merged_max", eventBridgeMergedMax))
				}
			}
			// Once the server exposes only one outline event, an overlong response is
			// still the current scene and its tail commonly contains the required
			// result. Let the bounded editor compress that whole scene. Without a
			// structured outline, retain the conservative prefix-only behavior because
			// the overflow may already contain an unscheduled continuation or ending.
			if index < len(segments)-1 && strings.TrimSpace(outlineContract) == "" {
				if prefix, overflow, split := splitMimoSegmentOverflow(candidate, target); split {
					candidate = prefix
					if s.logger != nil {
						s.logger.Info("chapter segment overflow discarded",
							zap.Int("segment", index+1), zap.Int("segments", len(segments)),
							zap.Int("accepted_word_count", utf8.RuneCountInString(prefix)),
							zap.Int("overflow_word_count", utf8.RuneCountInString(overflow)))
					}
				}
			}
			manuscriptErr := validateMimoSegmentManuscriptContract(candidate, outlineContract)
			if manuscriptErr != nil {
				continuityFeedback = "上一候选违反纯正文终稿合同：" + manuscriptErr.Error() +
					" 本次从同一承接重新输出完整当前段，只保留故事内现场，不得输出格式标记、章纲句、元叙述或残句。"
				retry, signature := shouldRetryMimoSegmentContinuity(
					manuscriptErr, lastContinuityFailure, attempt, continuityAttempts,
				)
				lastContinuityFailure = signature
				if retry {
					continue
				}
				return chapterProseResult{}, fmt.Errorf(
					"%w: validate chapter segment %d/%d manuscript contract: %w",
					errMimoSegmentCandidateExhausted, index+1, len(segments), manuscriptErr,
				)
			}
			// Validate the scheduled story event before spending bounded editor
			// calls on length normalization. An overlong draft that never reached
			// its current milestone needs a targeted event repair, not three rounds
			// of prose compression that may make the omission harder to recover.
			continuityErr := validateMimoSegmentCandidateContinuityWithProgress(
				priorContent, candidate, outlineContract, index, len(segments), confirmedOutlineEvents,
			)
			if continuityErr != nil && index == len(segments)-1 {
				finalRange := chapterProseSegment{
					Min: max(target.Min, mimoFinalSegmentMinimum(wordsMin, completed)),
					Max: target.Max,
				}
				if recovered, ok := fitMimoValidatedFinalSegmentSuffix(
					candidate, finalRange,
					func(suffix string) bool {
						if validateMimoSegmentManuscriptContract(suffix, outlineContract) != nil {
							return false
						}
						if eventNumber, _, _ := mimoConfirmedOutlineEventReplay(
							priorContent, suffix, outlineContract, confirmedOutlineEvents,
						); eventNumber > 0 {
							return false
						}
						return validateMimoSegmentCandidateContinuityWithProgress(
							priorContent, suffix, outlineContract, index, len(segments), confirmedOutlineEvents,
						) == nil
					},
				); ok && recovered != candidate {
					if s.logger != nil {
						s.logger.Warn("final chapter segment replay prefix discarded after full continuity validation",
							zap.Int("segment", index+1), zap.Int("segments", len(segments)),
							zap.Int("source_word_count", utf8.RuneCountInString(candidate)),
							zap.Int("recovered_word_count", utf8.RuneCountInString(recovered)),
							zap.Error(continuityErr))
					}
					candidate = recovered
					continuityErr = nil
				}
			}
			if continuityErr != nil {
				continuityFeedback = repairState.record(candidate, continuityErr, target)
				retry, signature := shouldRetryMimoSegmentContinuity(
					continuityErr, lastContinuityFailure, attempt, continuityAttempts,
				)
				lastContinuityFailure = signature
				if s.logger != nil {
					fields := []zap.Field{
						zap.Int("segment", index+1), zap.Int("segments", len(segments)),
						zap.Int("attempt", attempt),
						zap.Int("candidate_word_count", utf8.RuneCountInString(candidate)),
						zap.Error(continuityErr),
					}
					if excerpt := mimoRejectedCandidateLogExcerpt(candidate); excerpt != "" {
						fields = append(fields, zap.String("candidate_excerpt", excerpt))
					}
					s.logger.Warn("chapter segment continuity candidate rejected before length normalization", fields...)
				}
				if retry {
					continue
				}
				return chapterProseResult{}, fmt.Errorf(
					"%w: validate chapter segment %d/%d continuity: %w",
					errMimoSegmentCandidateExhausted, index+1, len(segments), continuityErr,
				)
			}
			normalizeHardMax := eventRepairHardMax
			if eventBridge {
				normalizeHardMax = mimoEventBridgeHardMax(
					eventRepairHardMax, hardMax, attempt, continuityAttempts,
				)
			}
			candidate, adjustIn, adjustOut, normalizeErr := s.adjustMimoChapterSegmentLength(
				ctx, candidate, target, normalizeHardMax, llmConfig,
				buildMimoSegmentEventMilestoneWithProgress(
					outlineContract, index, len(segments), priorContent, confirmedOutlineEvents,
				),
			)
			candidate, _ = normalizeMimoGeneratedSegmentCandidate(candidate)
			result.InputTokens += adjustIn
			result.OutputTokens += adjustOut
			if index == len(segments)-1 {
				finalRange := chapterProseSegment{
					Min: mimoFinalSegmentMinimum(wordsMin, completed),
					Max: target.Max,
				}
				if ending, fitted := fitMimoFinalSegmentSuffix(candidate, finalRange); fitted {
					trimmed := strings.TrimSpace(candidate) != ending
					candidate = ending
					normalizeErr = nil
					if trimmed && s.logger != nil {
						s.logger.Warn("final chapter segment used natural-boundary ending fallback",
							zap.Int("segment", index+1), zap.Int("segments", len(segments)),
							zap.Int("word_count", utf8.RuneCountInString(candidate)))
					}
				} else if normalizeErr == nil {
					normalizeErr = errors.New("final segment has no complete narrative ending within the remaining chapter word budget")
				}
			}
			if normalizeErr != nil {
				return chapterProseResult{}, fmt.Errorf("normalize chapter segment %d/%d: %w", index+1, len(segments), normalizeErr)
			}
			manuscriptErr = validateMimoSegmentManuscriptContract(candidate, outlineContract)
			if manuscriptErr != nil {
				continuityFeedback = "长度修订稿违反纯正文终稿合同：" + manuscriptErr.Error() +
					" 请重做当前段并在完整句末结束，不输出格式标记、章纲句、元叙述或残句。"
				retry, signature := shouldRetryMimoSegmentContinuity(
					manuscriptErr, lastContinuityFailure, attempt, continuityAttempts,
				)
				lastContinuityFailure = signature
				if retry {
					continue
				}
				return chapterProseResult{}, fmt.Errorf(
					"%w: validate normalized chapter segment %d/%d manuscript contract: %w",
					errMimoSegmentCandidateExhausted, index+1, len(segments), manuscriptErr,
				)
			}
			continuityErr = validateMimoSegmentCandidateContinuityWithProgress(
				priorContent, candidate, outlineContract, index, len(segments), confirmedOutlineEvents,
			)
			if continuityErr != nil {
				continuityFeedback = repairState.record(candidate, continuityErr, target)
				retry, signature := shouldRetryMimoSegmentContinuity(
					continuityErr, lastContinuityFailure, attempt, continuityAttempts,
				)
				lastContinuityFailure = signature
				if retry {
					if s.logger != nil {
						s.logger.Warn("chapter segment continuity candidate rejected",
							zap.Int("segment", index+1), zap.Int("segments", len(segments)),
							zap.Int("attempt", attempt),
							zap.Int("candidate_word_count", utf8.RuneCountInString(candidate)),
							zap.Error(continuityErr))
					}
					continue
				}
				return chapterProseResult{}, fmt.Errorf(
					"%w: validate chapter segment %d/%d continuity: %w",
					errMimoSegmentCandidateExhausted, index+1, len(segments), continuityErr,
				)
			}
			content = candidate
			acceptedReasoningEffort = response.ReasoningEffort
			break
		}
		if strings.TrimSpace(content) == "" {
			return chapterProseResult{}, fmt.Errorf(
				"%w: generate chapter segment %d/%d exhausted %d continuity attempts",
				errMimoSegmentCandidateExhausted, index+1, len(segments), continuityAttempts,
			)
		}
		completed = append(completed, content)
		confirmedOutlineEvents = mimoCompletedOutlineEventCountWithFloor(
			strings.Join(completed, "\n\n"), outlineContract, confirmedOutlineEvents,
		)
		result.ReasoningEffort = acceptedReasoningEffort
		if s.logger != nil {
			s.logger.Info("chapter segment completed",
				zap.Int("segment", index+1), zap.Int("segments", len(segments)),
				zap.Int("word_count", utf8.RuneCountInString(content)),
				zap.Int("completed_outline_events", confirmedOutlineEvents),
				zap.Int("target_min", target.Min), zap.Int("target_max", target.Max),
				zap.Int("hard_max", hardMax))
		}
	}
	result.Content = strings.Join(completed, "\n\n")
	if err := validateMimoSegmentManuscriptContract(result.Content, outlineContract); err != nil {
		return chapterProseResult{}, fmt.Errorf(
			"%w: validate combined chapter manuscript contract: %w",
			errMimoSegmentCandidateExhausted, err,
		)
	}
	if length := utf8.RuneCountInString(result.Content); length < wordsMin || length > wordsMax {
		return chapterProseResult{}, fmt.Errorf(
			"%w: segmented chapter length %d is outside %d-%d",
			errMimoSegmentCandidateExhausted, length, wordsMin, wordsMax,
		)
	}
	return result, nil
}
