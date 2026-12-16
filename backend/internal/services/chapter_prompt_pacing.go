package services

import "fmt"

func chapterScenePlanningGuidance() string {
	return "2. 再按本章实际需要整理1～3个场景：每个场景先确定最主要的欲望、压力或信息差，再从障碍、人物误判、关系变化、承接证据和断章风险中择要记录；同时在内部标出关键刺激前后，视角人物最想维护什么、故意避开什么，以及这些偏向怎样改变判断、说话或下一步动作。人物嘴上给出的理由可以与真正利害错位，未说完的念头可以留在后续选择里，不要让人物或旁白当场把两层都解释清楚。不得为了完整而让每张场景卡机械凑齐所有栏目，也不得把内部卡片写成可见的心理解释。\n"
}

func chapterAttitudeShiftGuidance() string {
	return "- 角色态度变化必须有当前事件和既有性格支撑；日常章节允许细小位移或拒绝改变，高潮中的重大转变可以在证据、压力与代价充分时发生。禁止的是无因反转，不是章内变化本身。\n"
}

func chapterVolumePacingGuidance(progress float64, position, total int) string {
	switch {
	case progress <= 0.2:
		return fmt.Sprintf(
			"当前处于本卷开头（第%d/%d章）：不必提前透支卷级高潮，但必须尽快让人物的具体欲望遇到可见阻力，并让信息、关系、风险或选择至少发生一次局面变化；设定和环境只随行动露出，不能用平静铺垫代替故事启动。\n",
			position, total,
		)
	case progress <= 0.7:
		return fmt.Sprintf("当前处于本卷中段（第%d/%d章）：推进主线并加深人物选择的代价，让冲突和情绪后果持续累积。\n", position, total)
	case progress <= 0.9:
		return fmt.Sprintf("当前处于本卷高潮段（第%d/%d章）：让既有因果和人物选择集中碰撞，兑现已铺垫的冲突与信息，不靠临时设定抬高强度。\n", position, total)
	default:
		return fmt.Sprintf("当前处于本卷收尾（第%d/%d章）：完成本卷承诺及其情绪和关系后果，让读者从人物所处的新状态感受到结果，不强加下卷悬念。\n", position, total)
	}
}
