package services

import (
	"fmt"
	"math"
	"sort"
	"time"
)

func formatTimingWordTarget(target int) string {
	if target%10_000 == 0 {
		return fmt.Sprintf("达到%d万字", target/10_000)
	}
	return fmt.Sprintf("达到%d字", target)
}

func timingPredictionCeiling(points []OperationTimingPoint, mean float64) float64 {
	values := make([]float64, 0, len(points))
	for _, point := range points {
		if point.SecondsPerChapter > 0 {
			values = append(values, point.SecondsPerChapter)
		}
	}
	if len(values) == 0 {
		return max(60, mean*4)
	}
	sort.Float64s(values)
	p90 := values[min(len(values)-1, int(math.Floor(float64(len(values)-1)*0.9)))]
	return max(60, max(mean*4, p90*2))
}

func timingProjectProgress(chapters []timingChapter) (currentChapter, currentWords, plannedLast int) {
	for _, chapter := range chapters {
		currentChapter = max(currentChapter, chapter.num)
		currentWords += chapter.wordCount
		plannedLast = max(plannedLast, chapter.volumeEnd)
	}
	return
}

func timingGenerationComplete(currentChapter, currentWords, plannedLast, targetWords int) bool {
	if plannedLast <= 0 || currentChapter < plannedLast {
		return false
	}
	return targetWords <= 0 || currentWords >= targetWords
}

func clampedTimingPrediction(chapter int, intercept, slope, floor, ceiling float64) float64 {
	return math.Max(floor, math.Min(ceiling, intercept+slope*float64(chapter)))
}

func linearTimingPredictionSum(start, end int, intercept, slope float64) float64 {
	if end < start {
		return 0
	}
	count := float64(end - start + 1)
	first := intercept + slope*float64(start)
	last := intercept + slope*float64(end)
	return count * (first + last) / 2
}

// sumClampedTimingPredictions sums a bounded affine chapter prediction without
// iterating through every future chapter. Equality may be assigned to either
// constant segment because it has the same value as the linear segment.
func sumClampedTimingPredictions(
	start, end int,
	intercept, slope, floor, ceiling float64,
) (sum, first float64) {
	if end < start {
		return 0, 0
	}
	if ceiling <= floor {
		count := float64(end - start + 1)
		return count * floor, floor
	}
	first = clampedTimingPrediction(start, intercept, slope, floor, ceiling)
	if slope == 0 || math.IsNaN(slope) || math.IsInf(slope, 0) {
		return float64(end-start+1) * first, first
	}

	lastAtOrBelow := func(threshold float64) int {
		if threshold < float64(start) {
			return start - 1
		}
		if threshold >= float64(end) {
			return end
		}
		return int(math.Floor(threshold))
	}
	firstAtOrAbove := func(threshold float64) int {
		if threshold <= float64(start) {
			return start
		}
		if threshold > float64(end) {
			return end + 1
		}
		return int(math.Ceil(threshold))
	}
	addConstant := func(segmentStart, segmentEnd int, value float64) {
		if segmentEnd >= segmentStart {
			sum += float64(segmentEnd-segmentStart+1) * value
		}
	}
	addLinear := func(segmentStart, segmentEnd int) {
		sum += linearTimingPredictionSum(segmentStart, segmentEnd, intercept, slope)
	}

	if slope > 0 {
		lowerEnd := lastAtOrBelow((floor - intercept) / slope)
		upperStart := firstAtOrAbove((ceiling - intercept) / slope)
		addConstant(start, min(end, lowerEnd), floor)
		addLinear(max(start, lowerEnd+1), min(end, upperStart-1))
		addConstant(max(start, upperStart), end, ceiling)
	} else {
		upperEnd := lastAtOrBelow((ceiling - intercept) / slope)
		lowerStart := firstAtOrAbove((floor - intercept) / slope)
		addConstant(start, min(end, upperEnd), ceiling)
		addLinear(max(start, upperEnd+1), min(end, lowerStart-1))
		addConstant(max(start, lowerStart), end, floor)
	}
	return max(0, sum), first
}

const maxTimingCompletionWholeSeconds int64 = math.MaxInt64 / int64(time.Second)

func timingEstimatedCompletion(now time.Time, seconds float64) *time.Time {
	if math.IsNaN(seconds) || seconds < 0 {
		return nil
	}
	duration := time.Duration(maxTimingCompletionWholeSeconds) * time.Second
	if !math.IsInf(seconds, 1) && seconds < float64(maxTimingCompletionWholeSeconds) {
		duration = time.Duration(seconds * float64(time.Second))
	}
	completion := now.Add(duration)
	return &completion
}

func buildOperationTimingETAs(
	now time.Time,
	currentChapter, currentWords, plannedLast, requestedTargetWords int,
	chapters []timingChapter,
	volumePlans []timingVolumePlan,
	model OperationTimingRegression,
	points []OperationTimingPoint,
	queueDelay float64,
	runningChapter int,
	runningElapsed float64,
	fallbackAverageWords ...int,
) []OperationTimingETA {
	if timingGenerationComplete(currentChapter, currentWords, plannedLast, requestedTargetWords) {
		return []OperationTimingETA{}
	}
	if model.SampleCount == 0 {
		return []OperationTimingETA{}
	}
	averageWords := 0.0
	if len(chapters) > 0 {
		averageWords = float64(currentWords) / float64(len(chapters))
	}
	if averageWords <= 0 && len(fallbackAverageWords) > 0 && fallbackAverageWords[0] > 0 {
		averageWords = float64(fallbackAverageWords[0])
	}
	wordTargetChapter := currentChapter
	if requestedTargetWords > currentWords && averageWords > 0 {
		wordTargetChapter += int(math.Ceil(float64(requestedTargetWords-currentWords) / averageWords))
	}
	if plannedLast <= 0 {
		plannedLast = wordTargetChapter
	}
	nextVolumeEnd := 0
	for _, plan := range volumePlans {
		if plan.chapterEnd > currentChapter {
			nextVolumeEnd = plan.chapterEnd
			break
		}
	}
	if nextVolumeEnd == 0 && plannedLast > currentChapter {
		nextVolumeEnd = plannedLast
	}
	targets := []OperationTimingETA{
		{Key: "next_chapter", Label: "下一章", TargetChapter: currentChapter + 1},
		{Key: "next_ten", Label: "再完成10章", TargetChapter: currentChapter + 10},
	}
	if nextVolumeEnd > currentChapter {
		targets = append(targets, OperationTimingETA{Key: "next_volume", Label: "当前卷完成", TargetChapter: nextVolumeEnd})
	}
	if plannedLast > currentChapter {
		targets = append(targets, OperationTimingETA{Key: "planned_book", Label: "全书章节计划完成", TargetChapter: plannedLast})
	}
	wordTargets := []int{500_000, 1_000_000, 5_000_000}
	if requestedTargetWords > 0 {
		wordTargets = append(wordTargets, requestedTargetWords)
	}
	sort.Ints(wordTargets)
	seenWords := make(map[int]struct{})
	for _, wordTarget := range wordTargets {
		if wordTarget <= currentWords || averageWords <= 0 {
			continue
		}
		if _, exists := seenWords[wordTarget]; exists {
			continue
		}
		seenWords[wordTarget] = struct{}{}
		chapterTarget := currentChapter + int(math.Ceil(float64(wordTarget-currentWords)/averageWords))
		planAdjusted := false
		if plannedLast > currentChapter && chapterTarget > plannedLast {
			// Target-word generation uses the complete remaining blueprint range
			// and raises later chapter floors as needed. Historical averages may
			// therefore predict chapters which do not exist even though the target
			// still fits within the hard per-chapter capacity.
			remainingCapacity := int64(currentWords) + int64(plannedLast-currentChapter)*20_000
			if int64(wordTarget) <= remainingCapacity {
				chapterTarget = plannedLast
				planAdjusted = true
			}
		}
		targets = append(targets, OperationTimingETA{
			Key: fmt.Sprintf("target_words_%d", wordTarget), Label: formatTimingWordTarget(wordTarget),
			TargetChapter: max(currentChapter, chapterTarget), TargetWords: wordTarget,
			PlanAdjusted: planAdjusted,
		})
	}
	sort.SliceStable(targets, func(i, j int) bool {
		if targets[i].TargetChapter == targets[j].TargetChapter {
			return targets[i].TargetWords < targets[j].TargetWords
		}
		return targets[i].TargetChapter < targets[j].TargetChapter
	})
	observedCeiling := timingPredictionCeiling(points, model.MeanSeconds)
	predictionFloor := max(60, model.MeanSeconds*0.35)
	runningResidual := 0.0
	if runningChapter > 0 {
		runningPrediction := model.Intercept + model.Slope*float64(runningChapter)
		runningPrediction = math.Max(predictionFloor, math.Min(observedCeiling, runningPrediction))
		runningResidual = max(60, runningPrediction-runningElapsed)
	}
	for index := range targets {
		target := &targets[index]
		target.RemainingChapters = max(0, target.TargetChapter-currentChapter)
		target.PredictedSeconds = max(0, queueDelay)
		predicted, firstChapterSeconds := sumClampedTimingPredictions(
			currentChapter+1, target.TargetChapter,
			model.Intercept, model.Slope, predictionFloor, observedCeiling,
		)
		target.PredictedSeconds += predicted
		if target.RemainingChapters > 0 && runningChapter == currentChapter+1 && firstChapterSeconds > 0 {
			// A running chapter may already exceed its historical estimate. Do not
			// subtract that overrun from chapters which have not started yet.
			target.PredictedSeconds += runningResidual - firstChapterSeconds
		} else if target.RemainingChapters > 0 && runningChapter > 0 {
			// Regenerating an already approved chapter blocks later project work but
			// does not reduce the number of planned future chapters.
			target.PredictedSeconds += runningResidual
		}
		uncertainty := 1.96 * model.ResidualStdDev * math.Sqrt(float64(target.RemainingChapters))
		if model.SampleCount < 3 {
			uncertainty = max(uncertainty, target.PredictedSeconds*0.5)
		} else if model.Confidence == "low" {
			uncertainty = max(uncertainty, target.PredictedSeconds*0.35)
		}
		minimumLower := max(0, queueDelay) + 60*float64(target.RemainingChapters)
		if runningChapter > 0 && runningChapter != currentChapter+1 && target.RemainingChapters > 0 {
			minimumLower += 60
		}
		target.LowerSeconds = max(minimumLower, target.PredictedSeconds-uncertainty)
		target.UpperSeconds = target.PredictedSeconds + uncertainty
		target.EstimatedCompletionAt = timingEstimatedCompletion(now, target.PredictedSeconds)
	}
	return targets
}
