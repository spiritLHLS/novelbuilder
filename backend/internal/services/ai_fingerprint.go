package services

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"

	"github.com/novelbuilder/backend/internal/models"
)

type aiFingerprintSpec struct {
	Label      string
	Pattern    string
	Regex      bool
	Threshold  int
	HardLimit  int
	Severity   string
	Suggestion string
}

var aiFingerprintSpecs = []aiFingerprintSpec{
	{
		Label:      "三件套情绪反应",
		Pattern:    `看了一眼|心跳漏了一拍|眼眶红了|眼眶一红`,
		Regex:      true,
		Threshold:  2,
		HardLimit:  4,
		Severity:   "warning",
		Suggestion: "回到触发事件、人物欲望和后续选择重写这一拍；不要用另一组库存生理反应逐词替换。",
	},
	{
		Label:     "不是……是……模板",
		Pattern:   `不是[………\.]{1,3}是|不是[^。！？]{0,12}而是|不是[^。！？，,]{0,12}[，,]是`,
		Regex:     true,
		Threshold: 2,
		// Four occurrences in one chapter are enough to make the contrastive
		// skeleton a visible rhythm. A single contrast remains acceptable.
		HardLimit:  4,
		Severity:   "warning",
		Suggestion: "用角色的判断变化、口误或具体行动转折替代排比式辨析。",
	},
	{
		Label:      "先否定后比拟模板",
		Pattern:    `不是[^。！？\n]{1,24}[，,；;]\s*(?:更|倒|反而)?像(?:是|在|有)?`,
		Regex:      true,
		Threshold:  2,
		HardLimit:  4,
		Severity:   "warning",
		Suggestion: "直接保留角色真正感知到的证据；删除先否定一种解释、再补比拟说明的整齐句法。",
	},
	{
		Label:      "否定并列模板",
		Pattern:    `没有[^。！？\n]{0,20}[，,；;][^。！？\n]{0,8}(?:也|更)?没有|不是[^。！？\n]{1,18}[，,；;]\s*(?:也)?不是[^。！？\n]{1,18}`,
		Regex:      true,
		Threshold:  2,
		HardLimit:  3,
		Severity:   "warning",
		Suggestion: "删去重复否定和刻意解释，保留一个可观察的缺口或异常，让读者自行判断。",
	},
	{
		Label:      "双重比喻叠加",
		Pattern:    `(?:像|仿佛|好似|犹如)[^。！？\n]{2,36}[，,；;](?:又?像|仿佛|好似|犹如)[^。！？\n]{2,36}`,
		Regex:      true,
		Threshold:  2,
		HardLimit:  4,
		Severity:   "warning",
		Suggestion: "每个感受只保留最准确且有情节作用的一个意象；删除同义比喻和比喻之后的解释。",
	},
	{
		Label:      "解释性结论尾句",
		Pattern:    `(?:这|那)(?:意味着|说明|证明)|换句话说|也就是说|显然|毫无疑问|(?:他|她)(?:这才|终于)?(?:意识到|明白了?|懂得)`,
		Regex:      true,
		Threshold:  4,
		HardLimit:  8,
		Severity:   "warning",
		Suggestion: "区分可观察事实与角色的有限判断；删掉替读者总结意义的尾句，只在该判断会改变角色下一步选择时保留。",
	},
	{
		Label:      "含混解释尾句",
		Pattern:    `(?:这|那)(?:似乎|仿佛|好像|大概|也许|或许)?(?:正)?(?:意味着|说明|证明)|(?:他|她)(?:似乎|仿佛|好像|大概|也许|或许)(?:这才|终于)?(?:意识到|明白了?|懂得)|(?:似乎|仿佛|好像)(?:在)?(?:提醒|告诉)(?:他|她)`,
		Regex:      true,
		Threshold:  2,
		HardLimit:  5,
		Severity:   "warning",
		Suggestion: "保留人物真正看见、听见或选择的证据；删去用似乎、仿佛或大概包装后仍替读者归纳意义的尾句。",
	},
	{
		Label:      "情绪诊断百分比",
		Pattern:    `(?:困惑|恐惧|愤怒|悲伤|焦虑|兴奋|喜悦|认知失调|不安|警惕|压抑|绝望|羞耻|内疚|敌意|信任|怀疑)(?:\s*[（(]?(?:占比)?\s*)[0-9０-９]{1,3}(?:\.[0-9]+)?[%％]`,
		Regex:      true,
		Threshold:  2,
		HardLimit:  2,
		Severity:   "warning",
		Suggestion: "删除把人物体验拆成百分比的诊断报告；若量化装置是剧情事实，只保留会改变选择的必要读数，其余用人物对读数的偏见、抗拒或行动后果承载。",
	},
	{
		Label:      "机械沉默停顿",
		Pattern:    `(?:沉默|安静)[了得]?[\d一二三四五六七八九十半两]*秒|愣了一下|顿了顿`,
		Regex:      true,
		Threshold:  3,
		HardLimit:  6,
		Severity:   "warning",
		Suggestion: "只保留会改变交流或行动的停顿，并按人物处境写出其具体后果；不要统一替换成另一种停顿套话。",
	},
	{
		Label:      "气味/嗡鸣套话",
		Pattern:    `空气中弥漫着.{0,16}(?:气味|味道|香气)|(?:空调|显示器|机械|冰箱|机器).{0,12}(?:嗡鸣|嗡嗡)`,
		Regex:      true,
		Threshold:  1,
		HardLimit:  3,
		Severity:   "warning",
		Suggestion: "环境细节必须改变人物判断或行动，不要用通用空镜头开场。",
	},
	{
		Label:      "涌上心头/眼中闪过",
		Pattern:    `一股.{0,12}(?:涌上|涌入)心头|心中暗道|眼中闪过一丝|嘴角.{0,4}勾起.{0,6}弧度`,
		Regex:      true,
		Threshold:  1,
		HardLimit:  3,
		Severity:   "warning",
		Suggestion: "用可观察的动作、短促念头或对话潜台词替代抽象情绪包装。",
	},
	{
		Label:      "抽象流程词堆叠",
		Pattern:    `个人档案|个人记录|个人底线|动作.{0,6}(?:收紧|收缩|收敛)|情绪.{0,6}(?:收紧|收缩|收敛|紧绷)|归录|归档|流程|端口|底色|斑印|斑圈|节点|链路|压缩|收束|结构|接口|闭环|防线|模板句|技术性回避`,
		Regex:      true,
		Threshold:  12,
		HardLimit:  18,
		Severity:   "warning",
		Suggestion: "删除把现场写成流程报告的抽象标签；同一事实只保留一次具体动作、物件变化或人物选择，后文不要换一组近义词继续复述。",
	},
	{
		Label:      "抽象悬念关系总结",
		Pattern:    `(?:悬念|答案|关系|信任|疑虑|疑团|线索)[^。！？\n]{0,24}(?:绷住|悬在|停在|未给|未解|未决|拉紧|收束|压制|落地|留作后续)|(?:关系|悬念)[^。！？\n]{0,16}(?:推进|拉紧|收束)`,
		Regex:      true,
		Threshold:  2,
		HardLimit:  4,
		Severity:   "warning",
		Suggestion: "删除替读者命名悬念、关系或未决状态的旁白；停在一句没答完的话、撤回的动作、物件状态或现场后果上。",
	},
	{
		Label:      "被动收束选择复述",
		Pattern:    `(?:只能|只得|所能选择的只是|选择(?:先|继续|将)?)[^。！？\n]{0,28}(?:按捺|守住|封存|收束|回避|留作后续|无可推进|藏匿)`,
		Regex:      true,
		Threshold:  3,
		HardLimit:  6,
		Severity:   "warning",
		Suggestion: "同一种克制选择只建立一次；后文改写为导致这次退让的具体刺激、动作变化或关系代价，不再用旁白复述人物只能按捺。",
	},
	{
		Label:      "暗夜环境空镜堆叠",
		Pattern:    `(?:夜色|暮色|夜风|风声|灯火|阴影)[^。！？\n]{0,18}(?:蔓延|卷过|卷动|吹过|拉长|渐浓|压低|压出|遮掩|映照)`,
		Regex:      true,
		Threshold:  5,
		HardLimit:  9,
		Severity:   "warning",
		Suggestion: "只保留会遮断声音、暴露位置或改变判断的一处环境细节；删除其余用夜色、风声和灯影重复制造紧张的空镜。",
	},
	{
		Label:      "AI式收尾预告",
		Pattern:    `这只是.{0,8}开始|更大的(?:风暴|挑战|危机|考验).{0,12}(?:即将|正在)|命运的齿轮|新的篇章|未来.{0,16}(?:不会平静|还在等待)`,
		Regex:      true,
		Threshold:  1,
		Severity:   "critical",
		Suggestion: "删除旁白预告，让结尾落在本章真实发生的选择、关系、信息或后果变化上。",
	},
	{
		Label:      "展望式远望收尾",
		Pattern:    `(?:目光|视线)[^。！？\n]{0,24}(?:转向|投向|落向|停在|越过|望向)[^。！？\n]{0,18}(?:远方|天际|地平线|尽头|方向)(?s:.{0,100})(?:今夜|今晚|决定|不可逆|未来|终将|即将|隐去|走去|前往)(?s:.{0,40})$`,
		Regex:      true,
		Threshold:  1,
		Severity:   "critical",
		Suggestion: "删除章末远望、方向或天际空镜；直接停在本章最后一个具体动作、命令、关系后果或已兑现的决定上。",
	},
}

func antiAIFingerprintPromptBlock(language string) string {
	var sb strings.Builder
	sb.WriteString("=== AI指纹规避清单（写作前置约束）===\n")
	if !isChineseQualityLanguage(language) {
		sb.WriteString("下列中文短语只用于说明结构性风险，不得把它们当作目标语言词法规则，也不得把中文表达写入正文。\n")
	}
	sb.WriteString("本项目采用“先规避、再生成、后审计”的链路。写正文时不要依赖后处理去修补AI味，必须在第一稿中主动避开下列指纹：\n")
	sb.WriteString("- 情绪反应不要套用【看了一眼 / 心跳漏了一拍 / 眼眶红了】三件套，也不要逐词换成另一批库存动作；从触发事件、人物欲望和后续选择重写整拍因果。\n")
	sb.WriteString("- 避免高频【不是……是……】【不是X，而是Y】【不是X，更像Y】辨析句；需要转折或比拟时，直接留下有效的现场证据、有限判断或人物反应，删掉先否定再解释的整齐句架。\n")
	sb.WriteString("- 少写【沉默了X秒】【安静了X秒】【愣了一下】；停顿若不改变交流或行动就删掉，若有作用则写它造成的具体后果，不给所有人物套同一种反应。\n")
	sb.WriteString("- 禁止通用环境套话：【空气中弥漫着XX气味】【只剩空调/显示器/机器嗡鸣】。环境细节应来自视角人物当下会注意的现场，通常要承载行动、信息差或压力；少量生活质感可以存在，但不要随后解释它的意义。\n")
	sb.WriteString("- 生活细节必须能从人物地域、阶层、年龄、习惯和场景目的推出；不要从通用物件清单随机抽取所谓人间烟火。\n")
	sb.WriteString("- 代词和句首变化必须以指代清楚为前提；不要连续使用【他/她+动词+了】，也不要为了变化强行倒装或省略主语。\n")
	sb.WriteString("- 句长和停顿服从人物注意力、动作压力和思考节奏；不按固定比例交替长短句，也不为提高统计突发度制造极短句。\n")
	sb.WriteString("- 段落要按动作、视角、信息或情绪转折自然换行，不要把每个短句单独占一段；短段只用于真正的强调、打断或断章。连续对白也要穿插动作和反应，让读者始终知道是谁在说话。\n")
	sb.WriteString("- 对话不是问答填空：避免连续的提问—回答—解释，允许答非所问、回避、抢话、口误和没说完。整段交流应服务人物关系、选择、信息差或现场节奏，但不要求每一句都显式完成一次剧情任务。\n")
	sb.WriteString("- 情绪不能长期平直：关键刺激要经过人物欲望、偏见、自我辩解或误判，在注意偏移、不合算的选择、关系或行动后果中留下可见位移；不要求每场重复固定三段式，也不要只贴情绪标签、增加成段自我分析，或让所有人平静地把事情交代完。\n")
	sb.WriteString("- 不把人物感受写成【困惑37%、恐惧18%】式情绪成分表。即使世界观存在监测装置，也只保留会改变判断和行动的必要读数，人物体验仍须落在抗拒、误判、选择和后果上。\n")
	sb.WriteString("- 心理深度不等于独白长度。选择性注意、刻意避开的念头、答非所问、错误反应、压住冲动和后续选择都能承载心路；不要写成【他很生气/她很害怕】之后立刻恢复无事发生。\n")
	sb.WriteString("- 给读者留下判断空间：线索可以只给一半，动机可以通过矛盾行为暴露；不要把每个异常、伏笔和人物心思立刻解释成标准答案。\n")
	sb.WriteString("- 不把经过时间写成工作日志。连续使用【随后/接着/之后/几天里/与此同时】串事件时，删除无关过场，把真正改变处境的关键一拍写成现场；不要靠增加更多动作步骤伪装成场景。\n")
	sb.WriteString("- 前文章节和摘要只提供事实，不提供文风。摘要中的模板化措辞已由服务端过滤；不得根据缺口补造写法，也不得用项目管理、数据处理或技术架构行话串联人物体验。用一次具体动作、物件变化或人物选择写清真正发生的事。\n")
	sb.WriteString("- 避免【没有X，也没有Y】【不是X，也不是Y】这类成对否定的整齐句式。描写停在角色可感知的异常上，不随后穷举它缺少什么或不是什么；一个准确的缺口通常比两个同义否定更有力，删掉已经被前一句证明的解释。\n")
	sb.WriteString("- 一个感受通常只保留一个准确意象；避免【像X，像Y】连续比喻、同义形容和比喻后的意义说明。先删掉第二个意象，再判断第一个是否真的改变人物判断。\n")
	sb.WriteString("- 单个比喻不一定有问题，但一章到处用【像是/仿佛/犹如】会让修辞压过事件。密集出现时优先做减法，不要只把标记词换成另一种比喻。\n")
	sb.WriteString("- 事实、人物猜测和真相必须分层。少用【这意味着/这说明/他终于意识到】替读者作结论；人物可以猜错、想岔或只注意到与自身利害有关的一半。\n")
	sb.WriteString("- 规避俗套时先删、先合并、先找人物因果，不要把普通句机械换成更华丽、更长的比喻；修辞变复杂不等于更像人写。\n")
	sb.WriteString("- 不要强行积极，也不要为显得真实机械塞入负面情绪；情绪色彩由具体处境、人物偏见和代价决定。\n")
	sb.WriteString("- 中文句法、虚词、语气和口语残缺应从叙述视角与人物声线自然长出，不按词类或口头禅配额拼装。\n")
	sb.WriteString("- 反AI不是刻意怪句，也不是把所有逻辑解释清楚。规则只用于约束底线；正文可以保留无结论的观察、人物误判和简短生活纹理，不把每项约束写成可见模板。\n\n")
	sb.WriteString("- 章末不要让人物把目光或视线投向远方、天际、尽头或某个方向，再接决定、预告或环境空镜；直接停在本章最后一个具体动作、命令、关系后果或已兑现的决定上。\n\n")
	return sb.String()
}

func detectAIFingerprintIssues(content string, limit int) ([]models.QualityIssue, float64) {
	issues := make([]models.QualityIssue, 0)
	penalty := 0.0

	for _, spec := range aiFingerprintSpecs {
		count := countFingerprintPattern(content, spec)
		if count < spec.Threshold {
			continue
		}
		severity := spec.Severity
		if spec.HardLimit > 0 && count >= spec.HardLimit {
			severity = "critical"
		}
		issues = append(issues, models.QualityIssue{
			Type:       "ai_fingerprint",
			Severity:   severity,
			Location:   "全文",
			Message:    fmt.Sprintf("%s出现 %d 次，疑似AI文本固定指纹", spec.Label, count),
			Suggestion: spec.Suggestion,
		})
		switch severity {
		case "critical":
			penalty += 1.2
		case "warning":
			penalty += 0.55
		default:
			penalty += 0.2
		}
	}

	structuralIssues, structuralPenalty := detectStructuralFingerprints(content)
	issues = append(issues, structuralIssues...)
	penalty += structuralPenalty
	// Collect and score every fingerprint before applying the presentation
	// limit. Otherwise a chapter can hide a later critical pattern, such as an
	// AI-style ending, behind several earlier warnings.
	sort.SliceStable(issues, func(i, j int) bool {
		return qualitySeverityRank(issues[i].Severity) < qualitySeverityRank(issues[j].Severity)
	})
	if limit > 0 && len(issues) > limit {
		issues = issues[:limit]
	}
	return issues, penalty
}

func qualitySeverityRank(severity string) int {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case "critical":
		return 0
	case "warning":
		return 1
	default:
		return 2
	}
}

func countFingerprintPattern(content string, spec aiFingerprintSpec) int {
	if content == "" || spec.Pattern == "" {
		return 0
	}
	if !spec.Regex {
		return strings.Count(content, spec.Pattern)
	}
	re, err := regexp.Compile(spec.Pattern)
	if err != nil {
		return 0
	}
	return len(re.FindAllStringIndex(content, -1))
}

func detectStructuralFingerprints(content string) ([]models.QualityIssue, float64) {
	sentences := splitChineseSentences(content)
	if len(sentences) < 8 {
		return nil, 0
	}

	issues := make([]models.QualityIssue, 0, 3)
	penalty := 0.0

	pronounStarts := map[rune]int{}
	for _, sentence := range sentences {
		runes := []rune(strings.TrimSpace(sentence))
		if len(runes) == 0 {
			continue
		}
		switch runes[0] {
		case '他', '她', '我', '你':
			pronounStarts[runes[0]]++
		}
	}
	maxPronoun := 0
	var maxPronounRune rune
	for r, count := range pronounStarts {
		if count > maxPronoun {
			maxPronoun = count
			maxPronounRune = r
		}
	}
	if maxPronoun >= 6 && float64(maxPronoun)/float64(len(sentences)) > 0.45 {
		issues = append(issues, models.QualityIssue{
			Type:       "ai_fingerprint",
			Severity:   "warning",
			Location:   "全文",
			Message:    fmt.Sprintf("句首代词“%c”占比过高（%d/%d），句式显得单调", maxPronounRune, maxPronoun, len(sentences)),
			Suggestion: "在指代清楚处合并连续动作或自然省略主语；其余句子按人物注意力重组，不要为了变化机械轮换倒装、对白或环境起句。",
		})
		penalty += 0.45
	}

	return issues, penalty
}

func splitChineseSentences(content string) []string {
	fields := strings.FieldsFunc(content, func(r rune) bool {
		switch r {
		case '。', '！', '？', '；', '!', '?', ';', '\n':
			return true
		default:
			return false
		}
	})
	out := make([]string, 0, len(fields))
	for _, field := range fields {
		field = strings.TrimSpace(field)
		if len([]rune(field)) >= 4 {
			out = append(out, field)
		}
	}
	return out
}

func sentenceLengthBurstiness(sentences []string) float64 {
	if len(sentences) < 2 {
		return 0
	}
	lengths := make([]float64, 0, len(sentences))
	for _, sentence := range sentences {
		lengths = append(lengths, float64(len([]rune(sentence))))
	}
	mean := 0.0
	for _, length := range lengths {
		mean += length
	}
	mean /= float64(len(lengths))
	if mean == 0 {
		return 0
	}
	variance := 0.0
	for _, length := range lengths {
		delta := length - mean
		variance += delta * delta
	}
	variance /= float64(len(lengths))
	return math.Sqrt(variance) / mean
}
