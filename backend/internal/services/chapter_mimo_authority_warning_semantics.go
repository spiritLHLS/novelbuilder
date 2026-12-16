package services

// These outline clauses describe a concrete restriction and its narrative
// consequence. A natural scene normally shows the messenger, the prohibition,
// and the recipient's response; it should not have to repeat an abstract
// sentence such as "the pressure intensified" merely to satisfy an event gate.
// Keep the recognition local and require an authority figure plus an actually
// delivered restriction, so plans, catalog entries, and commentary do not
// advance the outline.

func mimoAuthorityRestrictionWarningClause(clause string) bool {
	return containsAny(clause,
		"警告", "告诫", "勒令", "命令", "禁止", "不得", "不许", "不准", "不可",
	) && containsAny(clause,
		"传播", "传开", "流传", "散布", "传给", "公开", "谈论", "议论", "讲述", "宣扬",
	) && containsAny(clause,
		"历史", "史实", "史书", "旧史", "异说", "异端", "旧说", "说法", "传闻", "旧事",
	)
}

func mimoAuthorityPressureEscalationClause(clause string) bool {
	return containsAny(clause,
		"加剧", "加重", "升级", "加深", "增强", "强化", "扩大", "恶化", "愈发",
	) && containsAny(clause,
		"神权", "神殿", "审查", "统治", "官府", "权威",
	) && containsAny(clause,
		"压力", "压迫", "威胁", "管束", "控制", "戒备", "紧张", "恐慌", "风险",
	)
}

func mimoAuthorityRestrictionWarningEvidence(clause, content string) (string, bool) {
	recipientAliases := mimoClauseActorAliasesBefore(clause,
		"不得", "不许", "不准", "不可", "不能", "禁止", "警告", "告诫", "勒令", "命令",
	)
	return mimoNaturalSceneEvidence(content, 6, func(window string) bool {
		if mimoAuthorityRestrictionExplicitlyDenied(window) {
			return false
		}
		authority := containsAny(window,
			"神殿", "神权", "密使", "祭司", "神官", "审查官", "执法", "巡查", "官吏", "官方",
		)
		recipient := mimoNarrativeActorPresent(window, recipientAliases)
		restriction := containsAny(window,
			"不得", "不许", "不准", "不可", "不能", "不要", "别再", "别把", "别让", "莫要",
			"严禁", "禁止", "封口", "收声", "闭嘴",
		)
		dissemination := containsAny(window,
			"民间", "街坊", "市井", "城中", "众人", "外头", "公开", "传播", "传开", "流传",
			"散布", "传给", "传出去", "说出去", "讲出去",
		)
		history := containsAny(window,
			"历史", "史实", "史书", "旧史", "异说", "异端", "旧说", "说法", "传闻", "旧事",
		)
		delivered := hasMimoDirectSpeech(window) || containsAny(window,
			"警告", "告诫", "勒令", "命令", "禁止", "说", "道", "开口", "传话", "传令", "宣读",
			"冷声", "低声",
		)
		return authority && recipient && restriction && dissemination && history && delivered
	})
}

func mimoAuthorityPressureEscalationEvidence(event, content string) (string, bool) {
	for _, clause := range splitMimoEventClauses(event) {
		if !mimoAuthorityRestrictionWarningClause(clause) {
			continue
		}
		if evidence, completed := mimoAuthorityRestrictionWarningEvidence(clause, content); completed {
			return evidence, true
		}
	}
	return mimoNaturalSceneEvidence(content, 6, func(window string) bool {
		if mimoAuthorityRestrictionExplicitlyDenied(window) {
			return false
		}
		authority := containsAny(window,
			"神殿", "神权", "密使", "祭司", "神官", "审查官", "执法", "巡查", "官吏", "官方",
		)
		restriction := containsAny(window,
			"不得", "不许", "不准", "不可", "不能", "不要", "别再", "别把", "别让", "莫要",
			"严禁", "禁止", "封口", "收声", "闭嘴", "警告", "告诫", "勒令", "命令",
		)
		delivered := hasMimoDirectSpeech(window) || containsAny(window,
			"警告", "告诫", "勒令", "命令", "禁止", "说", "道", "开口", "传话", "传令", "宣读",
			"冷声", "低声",
		)
		return authority && restriction && delivered
	})
}

func mimoAuthorityRestrictionExplicitlyDenied(window string) bool {
	return containsAny(window,
		"没有警告", "并未警告", "未曾警告", "没有告诫", "并未告诫", "未曾告诫",
		"没有禁止", "并未禁止", "未曾禁止", "允许传播", "准许传播", "鼓励传播",
	)
}
