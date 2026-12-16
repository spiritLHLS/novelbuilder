package services

func foreshadowingTimingPlanReady(generatedCount, plannedStart, plannedEnd int) bool {
	if plannedStart <= 0 || plannedEnd < plannedStart {
		return generatedCount > 0
	}
	return generatedCount >= plannedEnd-plannedStart+1
}

func foreshadowingTimingPlanCoversRange(
	generatedCount, generatedStart, generatedEnd, plannedStart, plannedEnd int,
) bool {
	if !foreshadowingTimingPlanReady(generatedCount, plannedStart, plannedEnd) {
		return false
	}
	if plannedStart <= 0 || plannedEnd < plannedStart {
		return generatedCount > 0 && generatedStart > 0 && generatedEnd >= generatedStart
	}
	return generatedStart == plannedStart && generatedEnd == plannedEnd
}

func fallbackForeshadowingTiming(index, total, lastChapter int) (int, int) {
	latestEmbed := max(1, lastChapter-5)
	denominator := max(1, total-1)
	embed := 1 + index*max(0, latestEmbed-1)/denominator
	resolve := embed + max(5, (lastChapter-embed)/2)
	if resolve > lastChapter {
		resolve = lastChapter
	}
	return embed, resolve
}
