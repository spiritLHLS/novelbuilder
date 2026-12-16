package services

import (
	"strings"
	"unicode"
)

// The chapter outline is deliberately terse. These helpers recognise a small
// set of observable narrative outcomes which writers usually show through a
// character's pause, gaze, posture, or an object becoming visible, rather than
// spelling out a mechanical completion marker. They remain intentionally
// bounded to the local scene and reject plans, hypotheticals, catalog entries,
// and explicit denials.

func mimoVisibleEmotionStateClause(clause string) bool {
	return containsAny(clause,
		"表现出", "表现得", "显露", "流露", "透出", "显得", "带着", "心生", "心头", "心中",
		"犹豫", "迟疑", "踌躇", "迟滞", "欲言又止", "警惕", "警觉", "戒备", "防备", "提防", "顾忌",
	) && containsAny(clause,
		"犹豫", "迟疑", "踌躇", "迟滞", "欲言又止", "警惕", "警觉", "戒备", "防备", "提防", "顾忌",
	)
}

func mimoVisibleEmotionStateEvidence(clause, content string) (string, bool) {
	actorAliases := mimoClauseActorAliasesBefore(clause,
		"表现出", "表现得", "显露", "流露", "透出", "显得", "带着", "心生", "心头", "心中",
		"犹豫", "迟疑", "踌躇", "迟滞", "欲言又止", "警惕", "警觉", "戒备", "防备", "提防", "顾忌",
	)
	requireHesitation := containsAny(clause, "犹豫", "迟疑", "踌躇", "迟滞", "欲言又止")
	requireVigilance := containsAny(clause, "警惕", "警觉", "戒备", "防备", "提防", "顾忌")
	return mimoNaturalSceneEvidence(content, 3, func(window string) bool {
		if !mimoNarrativeActorPresent(window, actorAliases) ||
			mimoNaturalEmotionStateExplicitlyDenied(window) {
			return false
		}
		hesitation := containsAny(window,
			"犹豫", "迟疑", "踌躇", "迟滞", "欲言又止", "举棋不定", "拿不定主意",
			"停了停", "停在", "停住", "顿住", "一顿", "悬在半空", "手悬", "指尖悬",
		)
		vigilance := containsAny(window,
			"警惕", "警觉", "戒备", "防备", "提防", "顾忌", "戒心", "警戒",
		) || (containsAny(window, "目光", "视线", "眼神", "抬眼", "看向", "望向", "扫向", "掠过") &&
			containsAny(window, "门", "窗", "出口", "街口", "四周", "脚步", "雨帘", "廊下")) ||
			(containsAny(window, "手指", "指尖", "手腕", "肩", "脊背", "呼吸") &&
				containsAny(window, "攥紧", "收紧", "绷紧", "发白", "僵住", "放轻", "压低"))
		return (!requireHesitation || hesitation) && (!requireVigilance || vigilance) &&
			(requireHesitation || requireVigilance)
	})
}

func mimoArtifactSymbolDiscoveryClause(clause string) bool {
	return containsAny(clause,
		"发现", "察觉", "觉出", "注意到", "看见", "看到", "瞥见", "辨出", "认出", "找到",
	) && containsAny(clause,
		"书坊", "书店", "藏品", "藏书", "书架", "书匣", "卷册", "古卷", "书页", "残卷", "典籍", "文献",
	) && containsAny(clause,
		"符文", "符号", "符记", "记号", "印记", "纹路", "纹样", "刻痕", "铭文", "字迹", "文字",
	)
}

func mimoArtifactSymbolDiscoveryEvidence(clause, content string) (string, bool) {
	actorAliases := mimoClauseActorAliasesBefore(clause,
		"发现", "察觉", "觉出", "注意到", "看见", "看到", "瞥见", "辨出", "认出", "找到",
	)
	return mimoNaturalSceneEvidence(content, 3, func(window string) bool {
		if !mimoNarrativeActorPresent(window, actorAliases) ||
			mimoNaturalDiscoveryExplicitlyDenied(window) {
			return false
		}
		source := containsAny(window,
			"书坊", "书店", "藏品", "藏书", "书架", "藏品架", "书匣", "卷册", "古卷", "书页", "残卷", "典籍", "文献",
		)
		symbol := containsAny(window,
			"符文", "符号", "符记", "记号", "印记", "纹路", "纹样", "刻痕", "铭文", "字迹", "文字",
		)
		revealed := mimoAnySemanticResultCompleted(window,
			"发现", "察觉", "觉出", "注意到", "看见", "看到", "瞥见", "辨出", "认出", "找到",
			"露出", "显出", "浮现", "映出", "刻着", "刻有", "夹着", "压着", "藏着", "翻出", "抽出", "拨开", "拂去",
		)
		return source && symbol && revealed
	})
}

func mimoHistoricalTamperingHintClause(clause string) bool {
	return containsAny(clause, "暗示", "预示", "指向", "意味着", "显示", "证明") &&
		containsAny(clause, "历史", "城史", "史实", "编年", "年表", "史书", "记载", "年号") &&
		containsAny(clause, "篡改", "改写", "涂改", "重写", "替换", "删改", "被改", "被删", "对不上", "不合", "矛盾")
}

func mimoHistoricalTamperingHintEvidence(clause, content string) (string, bool) {
	return mimoNaturalSceneEvidence(content, 3, func(window string) bool {
		if mimoNaturalDiscoveryExplicitlyDenied(window) {
			return false
		}
		return containsAny(window, "符文", "符号", "符记", "刻痕", "铭文", "字迹", "文字") &&
			containsAny(window, "历史", "城史", "史实", "编年", "年表", "史书", "记载", "年号") &&
			containsAny(window, "篡改", "改写", "涂改", "重写", "替换", "删改", "被改", "被删", "划掉", "覆盖", "对不上", "不合", "矛盾")
	})
}

func mimoPersonalSafetyConcernClause(clause string) bool {
	return containsAny(clause,
		"担忧", "担心", "忧虑", "顾虑", "害怕", "恐惧", "惧怕", "不安", "安危", "安全", "性命", "活命", "保命",
	) && containsAny(clause,
		"自身", "自己", "个人", "安全", "安危", "性命", "命", "活命", "保命", "被抓", "被害", "出事",
	)
}

func mimoPersonalSafetyConcernEvidence(event, clause, content string) (string, bool) {
	actorAliases := mimoClauseActorAliasesBefore(event,
		"表示", "担忧", "担心", "忧虑", "顾虑", "害怕", "恐惧", "惧怕", "不安",
	)
	// Dialogue is split into short punctuation units by the generic evidence
	// scanner. Keep five adjacent units so an attributed warning plus its "I/we"
	// consequence remain one compact scene, without borrowing from a remote
	// paragraph.
	return mimoNaturalSceneEvidence(content, 5, func(window string) bool {
		if !mimoNarrativeActorPresent(window, actorAliases) ||
			mimoNaturalPersonalSafetyConcernExplicitlyDenied(window) {
			return false
		}
		personal := containsAny(window,
			"我", "自己", "自身", "性命", "这条命", "丢命", "活命", "保命", "活着", "我们", "两人", "任何一个",
		)
		risk := containsAny(window,
			"安全", "安危", "性命", "命", "活命", "保命", "活着", "被抓", "被害", "被盯上", "遭殃", "出事",
			"清算", "处置", "惩处", "报复", "连累", "拖下水", "不会放过", "杀", "送命",
		)
		concern := containsAny(window,
			"担忧", "担心", "忧虑", "顾虑", "害怕", "恐惧", "惧怕", "不安", "怕", "不敢", "不想", "心里发紧", "心头发紧",
			"脸色发白", "脸色变了", "声音发紧", "声音压低", "压得很低", "压低了声音", "压着声音", "手指发颤", "手指收紧",
		)
		expressed := hasMimoDirectSpeech(window) || containsAny(window,
			"说", "道", "开口", "低声", "压低声音", "劝", "劝告", "劝说", "摇头", "退开", "避开",
		)
		return personal && risk && concern && expressed
	})
}

func mimoPrivateInvitationGatheringClause(clause string) bool {
	return containsAny(clause,
		"邀请", "邀约", "约见", "约集", "约来", "请来", "叫来", "唤来", "召来", "召集",
	) && containsAny(clause,
		"友人", "朋友", "同伴", "熟人", "旧友", "数位", "几位", "数人", "众人",
	) && containsAny(clause,
		"秘密", "私下", "暗中", "隐秘", "悄悄", "集会", "聚会", "会面", "会谈", "会合",
	)
}

func mimoPrivateInvitationGatheringEvidence(clause, content string) (string, bool) {
	actorAliases := mimoClauseActorAliasesBefore(clause,
		"邀请", "邀约", "约见", "约集", "约来", "请来", "叫来", "唤来", "召来", "召集",
	)
	return mimoNaturalSceneEvidence(content, 6, func(window string) bool {
		if !mimoNarrativeActorPresent(window, actorAliases) ||
			mimoNaturalInvitationExplicitlyDenied(window) {
			return false
		}
		invitation := containsAny(window,
			"邀请", "邀约", "约见", "约来", "约上", "约到", "约他们", "约几人", "请来", "叫来", "唤来", "召来", "召集",
			"传信", "递信", "送信", "便笺", "口信", "传话", "通知", "告知",
		)
		group := containsAny(window,
			"友人", "朋友", "同伴", "熟人", "旧友", "几人", "数人", "数位", "几位", "众人", "来客",
		)
		secrecy := containsAny(window,
			"秘密", "私下", "暗中", "隐秘", "悄悄", "不署名", "没有署名", "无署名", "避开", "背地", "不能让人知道",
		)
		meeting := containsAny(window,
			"集会", "聚会", "会面", "会谈", "会合", "见面", "聚在", "聚到", "聚一聚", "到场", "赴约",
		)
		return invitation && (group || meeting) && (secrecy || meeting)
	})
}

func mimoNaturalInvitationExplicitlyDenied(window string) bool {
	return containsAny(window,
		"没有邀请", "并未邀请", "未曾邀请", "没邀请",
		"没有送出", "并未送出", "未送出", "没送出",
		"没有递出", "并未递出", "未递出", "没递出",
		"没有约人", "并未约人", "未约人", "没约人",
		"取消集会", "取消聚会", "未能集会", "没有集会", "并未集会",
	)
}

// A planned change of allegiance is often shown through a character breaking
// an expected action, softening a reply, or withholding support. Requiring a
// local pivot keeps this from accepting an unrelated hesitation elsewhere in
// the chapter, while allowing prose to avoid the outline's abstract wording.
func mimoStanceShiftClause(clause string) bool {
	return containsAny(clause,
		"动摇立场", "立场动摇", "动摇", "摇摆", "改变立场", "改变态度",
		"转变立场", "转变态度", "不再支持", "不再反对", "改口", "倒向",
	)
}

func mimoStanceShiftEvidence(clause, content string) (string, bool) {
	actorAliases := mimoClauseActorAliasesBefore(clause,
		"动摇", "摇摆", "改变", "转变", "不再支持", "不再反对", "改口", "倒向",
	)
	return mimoNaturalSceneEvidence(content, 6, func(window string) bool {
		if !mimoNarrativeActorPresent(window, actorAliases) ||
			mimoNaturalStanceShiftExplicitlyDenied(window) {
			return false
		}
		stanceContext := containsAny(window,
			"立场", "支持", "反对", "反驳", "指责", "质疑", "声援", "站在", "站到",
			"同意", "赞成", "命令", "选择", "表态", "附和",
		)
		pivot := containsAny(window,
			"原本", "先前", "起先", "刚才", "原先", "本来", "此前", "一直",
			"却", "但是", "然而", "反而", "最后", "最终", "终于", "不再", "没有再", "改口",
		)
		withdrawal := containsAny(window,
			"收回", "放下", "垂下", "松开", "退开", "后退", "停住", "顿住", "迟迟",
			"没有动", "未动", "没有照做", "未照做", "不再反驳", "没有再反驳",
			"不再反对", "没有再反对", "没有出声", "没再出声", "语气软了", "话到嘴边",
			"没说出口", "没有说出口", "不敢看", "避开目光", "没有站出来", "没站出来", "不再附和", "没再附和",
		) && containsAny(window,
			"手", "指", "话", "声音", "目光", "脚", "命令", "反驳", "反对", "指责", "质疑",
			"发言", "附和",
		)
		dialogueShift := hasMimoDirectSpeech(window) && containsAny(window,
			"等等", "先别", "先等", "让我想想", "我不知道", "我不确定", "不能这样",
			"先听", "别急", "再等等", "住手",
		)
		explicitShift := containsAny(window,
			"立场动摇", "立场已经动摇", "开始动摇", "已经动摇", "动摇了", "摇摆起来",
			"改变立场", "改变态度", "转变立场", "转变态度", "改变主意", "不再支持", "不再反对", "改口", "倒向",
		)
		return stanceContext && (explicitShift || (withdrawal && pivot) || (dialogueShift && pivot))
	})
}

func mimoNaturalStanceShiftExplicitlyDenied(window string) bool {
	return containsAny(window,
		"没有动摇", "并未动摇", "未曾动摇", "毫不动摇", "丝毫不动摇",
		"立场未变", "立场没有变", "立场并未变", "没有改变主意", "并未改变主意",
		"始终反对", "仍然反对", "依旧反对", "始终支持", "仍然支持", "依旧支持",
		"不肯让步", "没有迟疑", "毫无迟疑", "没有改口", "并未改口",
	)
}

func mimoAuthorityEmissaryWarningClause(clause string) bool {
	return containsAny(clause, "神殿", "神权", "圣堂", "议会", "官府", "王庭") &&
		containsAny(clause,
			"派遣", "派出", "派来", "遣来", "使徒", "密使", "祭司", "神官", "审查官", "执法者",
		) &&
		containsAny(clause, "警告", "告诫", "勒令", "命令", "禁止", "威胁")
}

func mimoAuthorityEmissaryWarningEvidence(clause, content string) (string, bool) {
	return mimoNaturalSceneEvidence(content, 6, func(window string) bool {
		if mimoAuthorityRestrictionExplicitlyDenied(window) ||
			containsAny(window, "没有派遣", "并未派遣", "未曾派遣", "没有使徒", "并无使徒") {
			return false
		}
		authority := containsAny(window, "神殿", "神权", "圣堂", "议会", "官府", "王庭")
		emissary := containsAny(window,
			"使徒", "密使", "祭司", "神官", "审查官", "执法者", "传令",
		)
		warning := containsAny(window,
			"警告", "告诫", "勒令", "命令", "禁止", "威胁", "别再", "不得", "不许", "不准", "不可", "住手",
		)
		delivered := hasMimoDirectSpeech(window) || containsAny(window,
			"警告", "告诫", "勒令", "命令", "传令", "开口", "说道", "说", "道", "冷声", "低声",
		)
		return authority && emissary && warning && delivered
	})
}

func mimoFearDrivenSecretAccusationClause(clause string) bool {
	return containsAny(clause, "恐惧", "害怕", "惧怕", "畏惧", "惊恐", "胆怯", "不安") &&
		containsAny(clause, "私下", "暗中", "秘密", "背地", "悄悄", "偷偷", "私自") &&
		containsAny(clause, "告发", "密告", "举报", "检举", "出卖", "供出", "上报", "通报", "揭发")
}

func mimoFearDrivenSecretAccusationEvidence(clause, content string) (string, bool) {
	actorAliases := mimoClauseActorAliasesBefore(clause,
		"告发", "密告", "举报", "检举", "出卖", "供出", "上报", "通报", "揭发",
	)
	return mimoNaturalSceneEvidence(content, 6, func(window string) bool {
		if !mimoNarrativeActorPresent(window, actorAliases) ||
			mimoNaturalSecretAccusationExplicitlyDenied(window) {
			return false
		}
		fear := containsAny(window,
			"恐惧", "害怕", "惧怕", "畏惧", "惊恐", "胆怯", "不安", "心慌", "心里发紧",
			"脸色发白", "声音发紧", "手指发抖", "手在发抖", "手一直发抖",
		)
		secrecy := containsAny(window,
			"私下", "暗中", "背地", "悄悄", "偷偷", "后巷", "无人处", "避开", "绕开", "不署名", "藏在",
		)
		accusation := containsAny(window,
			"告发", "密告", "举报", "检举", "出卖", "供出", "上报", "通报", "揭发",
			"递信", "送信", "传信", "递给", "交给", "传给", "带话", "报出", "说出",
		)
		authority := containsAny(window,
			"神殿", "神权", "使徒", "密使", "祭司", "神官", "审查官", "执法者",
		)
		target := containsAny(window, "主角", "当事人", "名字", "身份", "行踪", "底细", "来历")
		return fear && secrecy && accusation && (authority || target)
	})
}

func mimoNaturalSecretAccusationExplicitlyDenied(window string) bool {
	return containsAny(window,
		"没有告发", "并未告发", "未曾告发", "没告发", "不肯告发", "不敢告发",
		"没有密告", "并未密告", "未曾密告", "没有举报", "并未举报", "没有检举", "并未检举",
		"没有供出", "并未供出", "未曾供出", "没有上报", "并未上报",
		"没有递信", "并未递信", "未曾递信", "没有把名字交给", "并未把名字交给",
	)
}

func mimoIdentityExposureClause(clause string) bool {
	return containsAny(clause, "身份", "真名", "底细", "来历", "出身") &&
		containsAny(clause, "暴露", "曝光", "泄露", "揭穿", "识破", "认出", "认清", "显露")
}

func mimoIdentityExposureEvidence(clause, content string) (string, bool) {
	actorAliases := mimoClauseActorAliasesBefore(clause,
		"暴露", "曝光", "泄露", "揭穿", "识破", "认出", "认清", "显露",
	)
	requireNamedActor := len(actorAliases) > 0 && !containsAny(clause, "主角", "身份", "真名")
	return mimoNaturalSceneEvidence(content, 6, func(window string) bool {
		if (requireNamedActor && !mimoNarrativeActorPresent(window, actorAliases)) ||
			mimoNaturalIdentityExposureExplicitlyDenied(window) {
			return false
		}
		identity := containsAny(window, "身份", "真名", "底细", "来历", "出身", "名字")
		exposure := containsAny(window,
			"暴露", "曝光", "泄露", "揭穿", "识破", "认出", "认清", "看清", "说破", "喊出", "叫出", "点出", "看穿", "知道", "确认",
		)
		observer := containsAny(window,
			"神殿", "使徒", "密使", "祭司", "神官", "审查官", "众人", "旁人", "主角", "当事人",
		)
		return identity && exposure && observer
	})
}

func mimoNaturalIdentityExposureExplicitlyDenied(window string) bool {
	return containsAny(window,
		"身份没有暴露", "身份并未暴露", "身份未曾暴露", "身份未被识破", "身份没有被识破",
		"没有认出", "并未认出", "未曾认出", "没有揭穿", "并未揭穿", "真名没有泄露", "真名并未泄露",
	)
}

func mimoNaturalSceneEvidence(content string, maxUnits int, completed func(string) bool) (string, bool) {
	units, catalogAttributed := mimoClauseEvidenceUnits(content)
	for start := range units {
		for width := 1; width <= maxUnits && start+width <= len(units); width++ {
			attributed := false
			for _, value := range catalogAttributed[start : start+width] {
				if value {
					attributed = true
					break
				}
			}
			window := strings.TrimSpace(strings.Join(units[start:start+width], "；"))
			if window == "" || attributed || mimoCatalogAttributionPattern.MatchString(window) ||
				mimoNaturalSceneIsOnlyPlannedOrSpeculative(window) {
				continue
			}
			if completed(window) {
				return window, true
			}
		}
	}
	return "", false
}

func mimoNaturalSceneIsOnlyPlannedOrSpeculative(window string) bool {
	return containsAny(window,
		"准备", "打算", "计划", "将要", "将会", "即将", "正要", "以后再", "稍后再",
		"也许", "或许", "可能", "如果", "若是", "设想", "想象", "只是猜测", "仅是猜测",
		"心想", "想着", "盘算", "打算", "准备去",
	)
}

func mimoNaturalEmotionStateExplicitlyDenied(window string) bool {
	return containsAny(window,
		"没有表现", "并未表现", "未曾表现", "没有显露", "并未显露", "未曾显露",
		"没有流露", "并未流露", "毫无犹豫", "并不犹豫", "没有犹豫", "未见犹豫",
		"毫无警惕", "并不警惕", "没有警惕", "未见警惕", "解除戒备", "不再戒备", "放下戒备",
	)
}

func mimoNaturalDiscoveryExplicitlyDenied(window string) bool {
	return containsAny(window,
		"没有发现", "并未发现", "未曾发现", "没发现", "未发现", "没有看见", "并未看见", "未见符文",
		"没有符文", "并无符文", "符文并不存在", "没有异常", "并无异常", "只是想象", "仅是猜测",
	)
}

func mimoNaturalPersonalSafetyConcernExplicitlyDenied(window string) bool {
	return containsAny(window,
		"并不担心", "不担心", "没有担心", "未曾担心", "毫不担心", "并不害怕", "不害怕", "没有害怕",
		"毫无顾虑", "没有顾虑", "毫不在意", "无需担心", "不必担心", "不怕死", "不惧", "无惧",
	)
}

func mimoNarrativeActorPresent(window string, aliases []string) bool {
	return len(aliases) == 0 || containsAny(window, aliases...)
}

func mimoClauseActorAliasesBefore(clause string, actionMarkers ...string) []string {
	first := -1
	for _, marker := range actionMarkers {
		if index := strings.Index(clause, marker); index >= 0 && (first < 0 || index < first) {
			first = index
		}
	}
	if first <= 0 {
		return nil
	}
	return mimoChineseNameLikeAliases(clause[:first])
}

func mimoChineseNameLikeAliases(prefix string) []string {
	aliases := make([]string, 0, 6)
	current := make([]rune, 0, 6)
	flush := func() {
		if len(current) < 2 {
			current = current[:0]
			return
		}
		value := string(current)
		aliases = append(aliases, value)
		if len(current) > 2 {
			aliases = append(aliases, string(current[:2]), string(current[len(current)-2:]))
		}
		current = current[:0]
	}
	for _, r := range []rune(prefix) {
		if unicode.Is(unicode.Han, r) && !strings.ContainsRune("与和及跟同在于从向对把将被让令使为", r) {
			current = append(current, r)
			continue
		}
		flush()
	}
	flush()
	return uniqueMimoStrings(aliases)
}
