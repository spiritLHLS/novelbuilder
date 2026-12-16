package services

import (
	"fmt"
	"strings"
)

func chapterOutlineBatchProgressContract(
	volumeStart, volumeEnd, batchStart, batchEnd int,
) string {
	total := volumeEnd - volumeStart + 1
	if total <= 0 || batchStart < volumeStart || batchEnd < batchStart || batchEnd > volumeEnd {
		return ""
	}
	startPercent := float64(batchStart-volumeStart) * 100 / float64(total)
	endPercent := float64(batchEnd-volumeStart+1) * 100 / float64(total)

	var contract strings.Builder
	contract.WriteString("\n---\n## 【本批卷内进度合同 — 不得拖延】\n")
	contract.WriteString(fmt.Sprintf(
		"- 本批覆盖全卷 %.1f%%～%.1f%%（第%d～%d章）；章节总量不是反复调查、重复误会或延后主线的理由。\n",
		startPercent, endPercent, batchStart, batchEnd,
	))
	contract.WriteString("- 本批结束时，人物关系、风险、资源、权限、位置、计划或已知事实中至少一项要有可追踪的变化。百分比只用于估计剩余篇幅；转折时机以已确认的卷纲和因果进度为准。\n")
	contract.WriteString("- 不得用新的匿名暗影、残片、未完低语或相同调查回路替代总纲中的公开冲突、代价、高潮与状态变化。\n")

	switch {
	case total <= 3:
		contract.WriteString("- 这是短卷，分析本批开始前已落实的部分，只写仍缺的选择和结果。抵达卷尾时必须同时兑现本卷承诺、关键后果和人物所处状态，不另开谜团。\n")
	case endPercent <= 15:
		contract.WriteString("- 当前属于卷首建立阶段：尽快落实卷首状态、直接目标和首个实际阻力，不得只连续陈列异常线索。\n")
	case endPercent <= 60:
		contract.WriteString("- 当前属于因果推进阶段：已发现的线索必须转化为行动、对抗、结盟、损失或明确选择，并持续兑现本卷承诺。\n")
	case endPercent <= 80:
		contract.WriteString("- 当前属于升级阶段：主线冲突必须表面化，关键选择产生可见代价；优先回收既有悬念，禁止继续扩张同类谜团。\n")
	case endPercent < 100:
		contract.WriteString("- 当前属于高潮阶段：必须直接推进总纲所写卷内高潮及其不可逆后果，不得退回日常调查或仅以新悬念收尾。\n")
	default:
		contract.WriteString("- 本批抵达卷尾：必须在本批正文计划中明确完成总纲的卷内高潮、卷末状态和交接状态；若高潮此前已完成，则写清余波确认与交接。\n")
		contract.WriteString("- 最后两章禁止新增未在本卷回收的核心谜团，禁止以‘敌人逼近/真相未明/故事才开始’代替本卷结局。\n")
	}
	return contract.String()
}
