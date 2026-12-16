package services

import "strings"

func explicitMimoAffirmativeTerms(event string) []string {
	matches := mimoSegmentCompletionPattern.FindAllStringIndex(event, -1)
	matches = append(matches, mimoSegmentDestructionCompletionPattern.FindAllStringIndex(event, -1)...)
	terms := make([]string, 0, len(matches))
	for _, match := range matches {
		term := event[match[0]:match[1]]
		prefix := event[:match[0]]
		if term == "察觉" &&
			(strings.HasSuffix(prefix, "不易") || strings.HasSuffix(prefix, "难以") ||
				strings.HasSuffix(prefix, "未被") || strings.HasSuffix(prefix, "没有被")) {
			continue
		}
		terms = append(terms, term)
	}
	return uniqueMimoStrings(terms)
}

func hasMimoAffirmativeCompletion(content string) bool {
	return mimoSegmentCompletionPattern.MatchString(content) ||
		mimoSegmentDestructionCompletionPattern.MatchString(content)
}

func semanticMimoClauseParaphraseEvidence(clause, event, content string) (int, string, bool) {
	if mimoVisibleEmotionStateClause(clause) {
		if evidence, completed := mimoVisibleEmotionStateEvidence(clause, content); completed {
			return 8, evidence, true
		}
	}
	if mimoAuthorityRestrictionWarningClause(clause) {
		if evidence, completed := mimoAuthorityRestrictionWarningEvidence(clause, content); completed {
			return 10, evidence, true
		}
	}
	if mimoAuthorityPressureEscalationClause(clause) {
		if evidence, completed := mimoAuthorityPressureEscalationEvidence(event, content); completed {
			return 8, evidence, true
		}
	}
	if mimoPrivateInvitationGatheringClause(clause) {
		if evidence, completed := mimoPrivateInvitationGatheringEvidence(clause, content); completed {
			return 10, evidence, true
		}
	}
	if mimoStanceShiftClause(clause) {
		if evidence, completed := mimoStanceShiftEvidence(clause, content); completed {
			return 8, evidence, true
		}
	}
	if mimoAuthorityEmissaryWarningClause(clause) {
		if evidence, completed := mimoAuthorityEmissaryWarningEvidence(clause, content); completed {
			return 8, evidence, true
		}
	}
	if mimoFearDrivenSecretAccusationClause(clause) {
		if evidence, completed := mimoFearDrivenSecretAccusationEvidence(clause, content); completed {
			return 10, evidence, true
		}
	}
	if mimoIdentityExposureClause(clause) {
		if evidence, completed := mimoIdentityExposureEvidence(clause, content); completed {
			return 8, evidence, true
		}
	}
	if mimoArtifactSymbolDiscoveryClause(clause) {
		if evidence, completed := mimoArtifactSymbolDiscoveryEvidence(clause, content); completed {
			return 10, evidence, true
		}
	}
	if mimoHistoricalTamperingHintClause(clause) {
		if evidence, completed := mimoHistoricalTamperingHintEvidence(clause, content); completed {
			return 8, evidence, true
		}
	}
	if mimoPersonalSafetyConcernClause(clause) {
		if evidence, completed := mimoPersonalSafetyConcernEvidence(event, clause, content); completed {
			return 8, evidence, true
		}
	}
	gazeClause := containsAny(clause, "眼神", "目光", "视线", "眸") &&
		containsAny(clause, "徽章", "徽记", "纹章")
	restoredComposureClause := containsAny(clause, "恢复漠然", "恢复冷漠", "恢复冷淡") ||
		(containsAny(clause, "恢复", "旋即") && containsAny(clause, "漠然", "冷漠", "冷淡", "平静"))
	selfAttentionAttributionClause := containsAny(clause, "皱眉", "蹙眉") &&
		containsAny(clause, "归因", "归咎") &&
		containsAny(clause, "专注力", "注意力", "走神", "分心")
	lightShattersVisionClause := containsAny(clause, "光影", "光芒", "亮光", "白光", "火光") &&
		mimoSegmentDestructionCompletionPattern.MatchString(clause)
	memoryObscuredClause := containsAny(clause, "记忆", "回忆", "过往", "往事") &&
		containsAny(clause, "雾", "笼罩", "模糊", "朦胧", "看不清", "想不起", "记不清", "旧墙")
	involuntaryAbilityClause := containsAny(clause, "无意", "意外", "不经意", "下意识", "本能") &&
		containsAny(clause, "触发", "激活", "发动", "引动", "唤醒", "启动") &&
		containsAny(clause, "能力", "力量", "天赋", "权能", "异能", "术式", "印记")
	hiddenInspectionConcernClause := containsAny(clause, "隐含", "暗含", "流露", "透着", "透出", "显露") &&
		containsAny(clause, "关注", "在意", "留意", "警惕", "顾忌", "忌惮", "关切", "防备")
	groupUnawareAnomalyClause := containsAny(clause,
		"众人", "族人", "亲族", "亲属", "在场人", "旁人", "其他人", "无人", "没人",
	) && containsAny(clause,
		"未觉", "未察觉", "没察觉", "没有察觉", "未发现", "没发现", "没有发现",
		"未注意", "没注意", "没有注意", "无人察觉", "无人发现", "无人注意", "不以为意",
	) && containsAny(clause, "异常", "异样", "不对", "遗漏", "漏名", "缺漏")
	familyVisibleFearClause := containsAny(clause,
		"家人", "家里人", "亲族", "亲属", "父亲", "母亲", "长辈", "众人",
	) && containsAny(clause,
		"惶恐", "惊恐", "恐惧", "畏惧", "害怕", "慌乱", "不安", "惧色", "发白", "发抖", "颤抖",
	)
	withheldSuspicionClause := containsAny(clause,
		"疑心", "怀疑", "起疑", "生疑", "疑虑", "狐疑",
	) && containsAny(clause,
		"未敢张扬", "没敢张扬", "不敢张扬", "未敢声张", "没敢声张", "不敢声张",
		"未声张", "没声张", "没有声张", "压下", "压住", "藏住", "掩住", "未说", "没说", "不作声",
	)
	groupIgnoredAppealClause := containsAny(clause,
		"无人", "没人", "没有人", "众人", "旁人", "行人", "人群",
	) && containsAny(clause,
		"理会", "回应", "回答", "搭理", "停步", "停下", "注意", "看他", "看她",
	)
	mutualProbeClause := containsAny(clause, "试探", "探问", "套话", "旁敲侧击") &&
		containsAny(clause, "彼此", "互相", "双方", "两人", "二人")
	conversationEndingClause := containsAny(clause,
		"结束对话", "结束谈话", "结束交谈", "中断对话", "中断谈话", "中断交谈",
		"停止对话", "停止谈话", "停止交谈",
	)
	epistemicStateClause := containsAny(clause,
		"疑为", "怀疑", "疑心", "起疑", "生疑", "疑虑", "狐疑", "猜想", "认为", "认定", "推断", "判断",
	)
	if epistemicStateClause {
		if evidence, completed := mimoCompletedEpistemicStateEvidence(clause, content); completed {
			return 8, evidence, true
		}
	}
	if !gazeClause && !restoredComposureClause && !selfAttentionAttributionClause &&
		!lightShattersVisionClause && !memoryObscuredClause && !involuntaryAbilityClause &&
		!hiddenInspectionConcernClause && !groupUnawareAnomalyClause && !familyVisibleFearClause &&
		!withheldSuspicionClause && !groupIgnoredAppealClause && !mutualProbeClause && !conversationEndingClause {
		return 0, "", false
	}

	units, catalogAttributed := mimoClauseEvidenceUnits(content)
	for start := range units {
		for width := 1; width <= mimoSemanticEvidenceWindowMaxUnits && start+width <= len(units); width++ {
			attributed := false
			for _, value := range catalogAttributed[start : start+width] {
				if value {
					attributed = true
					break
				}
			}
			window := strings.TrimSpace(strings.Join(units[start:start+width], "；"))
			if window == "" || attributed || containsAny(window,
				"目录列", "写着", "记载着", "描述了", "提到了",
			) || mimoCatalogAttributionPattern.MatchString(window) {
				continue
			}
			incomplete := mimoSegmentIncompletePattern.MatchString(window)
			if hiddenInspectionConcernClause &&
				containsAny(window, "言辞", "话里", "话中", "问话", "口风", "语气", "措辞", "盘问", "追问", "问起", "提到", "提及", "咬住", "绕着") &&
				containsAny(window, "神权", "巡查", "审查", "祭司", "神殿", "神官") &&
				mimoAnySemanticResultCompleted(window,
					"关注", "在意", "留意", "警惕", "顾忌", "忌惮", "关切", "防备", "提防", "重视",
					"反复", "一再", "再三", "几次", "始终", "紧扣", "咬住", "绕着", "不离", "追问", "问起", "提到", "提及",
				) {
				return 8, window, true
			}
			if groupUnawareAnomalyClause && mimoCompletedGroupUnawarenessEvidence(window) {
				return 8, window, true
			}
			if familyVisibleFearClause && mimoCompletedFamilyVisibleFear(window) {
				return 8, window, true
			}
			if withheldSuspicionClause && mimoCompletedWithheldSuspicion(window) {
				return 8, window, true
			}
			if groupIgnoredAppealClause && mimoCompletedGroupIgnoringAppealEvidence(window) {
				return 8, window, true
			}
			if mutualProbeClause && mimoCompletedMutualProbeEvidence(window) {
				return 8, window, true
			}
			if conversationEndingClause && mimoCompletedConversationEndingEvidence(window) {
				return 8, window, true
			}
			if gazeClause && !incomplete &&
				containsAny(window, "眼神", "目光", "视线", "眼睛", "眸", "眼角") &&
				containsAny(window, "徽章", "徽记", "纹章", "金属牌") &&
				containsAny(window, "动摇", "迟疑", "犹豫", "一滞", "停顿", "顿了", "顿住", "闪了一下", "颤", "晃", "僵", "凝住", "凝滞") &&
				containsAny(window, "回避", "避开", "移开", "挪开", "错开", "侧开", "躲开", "垂下", "不再看", "掠开") {
				return 8, window, true
			}
			if restoredComposureClause && !incomplete &&
				containsAny(window, "旋即", "随即", "很快", "转瞬", "顷刻", "片刻后", "下一刻", "马上", "立刻", "继而", "又", "重新") &&
				containsAny(window, "漠然", "冷漠", "冷淡", "平静", "木然", "无波", "若无其事", "不动声色", "冷下", "冷了下", "冷回", "沉下", "沉了下", "收敛", "恢复如常") {
				return 6, window, true
			}
			if selfAttentionAttributionClause && !incomplete &&
				containsAny(window, "皱眉", "皱起眉", "眉头", "眉心", "蹙眉", "蹙起") &&
				containsAny(window, "归因", "归咎", "以为", "认为", "当成", "只当", "怪自己") &&
				containsAny(window, "自己", "自身", "走神", "分心", "专注", "注意力", "心神", "精神不济") {
				return 8, window, true
			}
			if lightShattersVisionClause && !incomplete &&
				containsAny(window, "幻象", "幻影", "幻景", "画面", "影像", "人影", "身影", "面孔", "脸", "记忆") &&
				containsAny(window, "光影", "光芒", "亮光", "白光", "火光", "光斑", "光线", "强光") &&
				mimoSegmentDestructionCompletionPattern.MatchString(window) {
				return 10, window, true
			}
			if memoryObscuredClause &&
				containsAny(window, "记忆", "回忆", "往事", "过去", "脑海", "曾经") &&
				containsAny(window,
					"被雾", "隔着雾", "罩着雾", "蒙着雾", "雾里", "雾后", "雾墙",
					"模糊", "朦胧", "看不清", "想不起", "记不清", "空白", "断片",
					"混沌", "封住", "遮住", "堵住", "碰壁", "旧墙", "墙后",
				) &&
				!containsAny(window,
					"不再模糊", "不再朦胧", "并不模糊", "没有模糊", "毫不模糊",
					"重新清晰", "恢复清晰", "回忆清晰完整", "记忆清晰完整",
				) &&
				mimoSemanticResultCompleted(window,
					"被雾", "隔着雾", "罩着雾", "蒙着雾", "雾里", "雾后", "雾墙",
					"模糊", "朦胧", "看不清", "想不起", "记不清", "空白", "断片",
					"混沌", "封住", "遮住", "堵住", "碰壁", "旧墙", "墙后",
				) {
				return 10, window, true
			}
			if involuntaryAbilityClause &&
				containsAny(window,
					"无意", "意外", "不经意", "下意识", "本能", "自行", "自己",
					"猝不及防", "毫无准备", "没来得及", "未曾主动",
				) &&
				containsAny(window, "能力", "力量", "天赋", "权能", "异能", "术式", "印记", "徽章") &&
				containsAny(window,
					"触发", "激活", "发动", "引动", "唤醒", "启动", "运转", "苏醒",
					"亮起", "生效", "涌出", "拖入", "卷入",
				) &&
				mimoSemanticResultCompleted(window,
					"触发", "激活", "发动", "引动", "唤醒", "启动", "运转", "苏醒",
					"亮起", "生效", "涌出", "拖入", "卷入",
				) {
				return 10, window, true
			}
		}
	}
	return 0, "", false
}
