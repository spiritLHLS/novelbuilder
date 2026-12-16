package services

import (
	"fmt"
	"math"
	"sort"
	"time"
)

func operationTimingMatches(sample operationTimingSample, query OperationTimingQuery) bool {
	if query.Operation != "all" && sample.Operation != query.Operation {
		return false
	}
	if query.Status != "all" {
		if query.Status == "unsuccessful" {
			if sample.Status == "completed" || sample.Status == "running" {
				return false
			}
		} else if sample.Status != query.Status {
			return false
		}
	}
	if query.Source != "all" && sample.Source != query.Source {
		return false
	}
	if query.FromChapter > 0 && sample.ChapterEnd < query.FromChapter {
		return false
	}
	return query.ToChapter <= 0 || sample.ChapterStart <= query.ToChapter
}

func filterOperationTimingSamples(samples []operationTimingSample, query OperationTimingQuery) []operationTimingSample {
	filtered := make([]operationTimingSample, 0, len(samples))
	for _, sample := range samples {
		if operationTimingMatches(sample, query) {
			filtered = append(filtered, sample)
		}
	}
	return filtered
}

// activeOperationTimingCohorts mirrors the active-task query used before the
// analytics views were shared: retain every span belonging to a task that still
// has a running span, plus direct synchronous running spans. Failed or paused
// attempts remain visible because they contribute to the current task's cost.
func activeOperationTimingCohorts(samples []operationTimingSample) []operationTimingSample {
	activeTaskIDs := make(map[string]struct{})
	for _, sample := range samples {
		if sample.Status == "running" && sample.TaskID != "" {
			activeTaskIDs[sample.TaskID] = struct{}{}
		}
	}
	active := make([]operationTimingSample, 0, len(activeTaskIDs))
	for _, sample := range samples {
		if sample.Status == "running" {
			active = append(active, sample)
			continue
		}
		if sample.TaskID == "" {
			continue
		}
		if _, exists := activeTaskIDs[sample.TaskID]; exists {
			active = append(active, sample)
		}
	}
	return active
}

func aggregateOperationTimingSamples(
	samples []operationTimingSample,
	groupBy string,
) []OperationTimingPoint {
	if groupBy == "chapter" {
		samples = splitTimingSamplesAcrossChapters(samples)
		points := make([]OperationTimingPoint, 0, len(samples))
		for _, sample := range samples {
			count := max(1, sample.ChapterEnd-sample.ChapterStart+1)
			points = append(points, operationTimingPoint(sample, count))
		}
		sortTimingPoints(points)
		return points
	}
	if groupBy == "ten_chapters" {
		samples = splitTimingSamplesAcrossTenChapterGroups(samples)
	}
	type group struct {
		key     string
		samples []operationTimingSample
	}
	groups := make(map[string]*group)
	order := make([]string, 0)
	for _, sample := range samples {
		key := ""
		if groupBy == "ten_chapters" {
			start := ((max(1, sample.ChapterEnd)-1)/10)*10 + 1
			key = fmt.Sprintf("chapter:%09d", start)
		} else if sample.VolumeID != "" {
			key = "volume:" + sample.VolumeID
		} else {
			key = "global"
		}
		if groups[key] == nil {
			groups[key] = &group{key: key}
			order = append(order, key)
		}
		groups[key].samples = append(groups[key].samples, sample)
	}
	points := make([]OperationTimingPoint, 0, len(groups))
	for _, key := range order {
		items := groups[key].samples
		if len(items) == 0 {
			continue
		}
		base := items[0]
		chapterSet := make(map[int]struct{})
		start, end := base.ChapterStart, base.ChapterEnd
		totalDuration, totalWords := 0.0, 0
		status, source, operation := base.Status, base.Source, base.Operation
		hasRunning := base.Status == "running"
		started := base.StartedAt
		var completed *time.Time
		for _, item := range items {
			start = min(start, item.ChapterStart)
			end = max(end, item.ChapterEnd)
			for number := max(1, item.ChapterStart); number <= item.ChapterEnd; number++ {
				chapterSet[number] = struct{}{}
			}
			totalDuration += item.Duration
			totalWords += item.WordCount
			if item.Status != status {
				status = "mixed"
			}
			hasRunning = hasRunning || item.Status == "running"
			if item.Source != source {
				source = "mixed"
			}
			if item.Operation != operation {
				operation = "all"
			}
			if item.StartedAt.Before(started) {
				started = item.StartedAt
			}
			if item.CompletedAt != nil && (completed == nil || item.CompletedAt.After(*completed)) {
				value := *item.CompletedAt
				completed = &value
			}
		}
		if hasRunning {
			// Aggregated buckets still include completed and failed retry cost, but
			// their most actionable state is that work is currently in progress.
			status = "running"
		}
		count := max(1, len(chapterSet))
		point := OperationTimingPoint{
			ID: key, Operation: operation, Status: status, Source: source,
			Attempt: len(items), ChapterStart: start, ChapterEnd: end,
			ChapterCount: count, VolumeID: base.VolumeID, VolumeNum: base.VolumeNum,
			VolumeTitle: base.VolumeTitle, DurationSeconds: totalDuration,
			SecondsPerChapter: totalDuration / float64(count), WordCount: totalWords,
			StartedAt: started, CompletedAt: completed,
		}
		if groupBy == "ten_chapters" {
			point.ChapterStart = ((max(1, end)-1)/10)*10 + 1
			point.ChapterEnd = point.ChapterStart + 9
			point.Label = fmt.Sprintf("第%d-%d章", point.ChapterStart, point.ChapterEnd)
		} else if point.VolumeNum > 0 {
			point.Label = fmt.Sprintf("第%d卷 %s", point.VolumeNum, point.VolumeTitle)
		} else {
			point.Label = "全书范围"
		}
		points = append(points, point)
	}
	sortTimingPoints(points)
	return points
}

// trimTimingSamplesToChapterRange apportions a multi-chapter operation to an
// overlapping chart filter. It leaves unknown chapter spans untouched because
// no defensible proportional allocation exists for them.
func trimTimingSamplesToChapterRange(
	samples []operationTimingSample,
	fromChapter, toChapter int,
) []operationTimingSample {
	if fromChapter <= 0 && toChapter <= 0 {
		return samples
	}
	trimmed := make([]operationTimingSample, 0, len(samples))
	for _, sample := range samples {
		start, end := sample.ChapterStart, sample.ChapterEnd
		if start <= 0 {
			start = end
		}
		if start <= 0 || end < start {
			trimmed = append(trimmed, sample)
			continue
		}
		overlapStart, overlapEnd := start, end
		if fromChapter > 0 {
			overlapStart = max(overlapStart, fromChapter)
		}
		if toChapter > 0 {
			overlapEnd = min(overlapEnd, toChapter)
		}
		if overlapEnd < overlapStart {
			continue
		}
		if overlapStart == start && overlapEnd == end && sample.ChapterStart == start {
			trimmed = append(trimmed, sample)
			continue
		}
		trimmed = append(trimmed, apportionTimingSample(sample, start, end, overlapStart, overlapEnd))
	}
	return trimmed
}

// splitTimingSamplesAcrossChapters turns an operation spanning several
// chapters into one proportional scatter point per chapter. This is distinct
// from its persisted timing row: the raw row remains the source of record.
func splitTimingSamplesAcrossChapters(samples []operationTimingSample) []operationTimingSample {
	return splitTimingSamplesAcrossChapterBuckets(samples, 1)
}

// splitTimingSamplesAcrossTenChapterGroups prevents a single volume-level
// cleanup from appearing as the final ten-chapter bucket with the cost of the
// entire volume. Duration and word counts are apportioned by the actual number
// of covered chapters.
func splitTimingSamplesAcrossTenChapterGroups(samples []operationTimingSample) []operationTimingSample {
	return splitTimingSamplesAcrossChapterBuckets(samples, 10)
}

func splitTimingSamplesAcrossChapterBuckets(
	samples []operationTimingSample,
	bucketSize int,
) []operationTimingSample {
	if bucketSize <= 0 {
		return samples
	}
	result := make([]operationTimingSample, 0, len(samples))
	for _, sample := range samples {
		start, end := sample.ChapterStart, sample.ChapterEnd
		if start <= 0 {
			start = end
		}
		if start <= 0 || end < start {
			result = append(result, sample)
			continue
		}
		firstBucketStart := ((start-1)/bucketSize)*bucketSize + 1
		lastBucketStart := ((end-1)/bucketSize)*bucketSize + 1
		if firstBucketStart == lastBucketStart {
			result = append(result, sample)
			continue
		}
		for bucketStart := firstBucketStart; bucketStart <= end; bucketStart += bucketSize {
			bucketEnd := bucketStart + bucketSize - 1
			overlapStart := max(start, bucketStart)
			overlapEnd := min(end, bucketEnd)
			result = append(result, apportionTimingSample(sample, start, end, overlapStart, overlapEnd))
		}
	}
	return result
}

func apportionTimingSample(
	sample operationTimingSample,
	fullStart, fullEnd, partStart, partEnd int,
) operationTimingSample {
	totalChapters := max(1, fullEnd-fullStart+1)
	partChapters := max(1, partEnd-partStart+1)
	part := sample
	part.ID = fmt.Sprintf("%s@%d-%d", sample.ID, partStart, partEnd)
	part.ChapterStart = partStart
	part.ChapterEnd = partEnd
	part.Duration = sample.Duration * float64(partChapters) / float64(totalChapters)
	// Allocate by cumulative boundaries. Independent integer division for each
	// bucket loses runes when a span is split three or more ways; subtracting two
	// cumulative floors preserves the exact recorded total across every split.
	totalWords := max(0, sample.WordCount)
	wordsBefore := totalWords * (partStart - fullStart) / totalChapters
	wordsThroughPart := totalWords * (partEnd - fullStart + 1) / totalChapters
	part.WordCount = wordsThroughPart - wordsBefore
	return part
}

func operationTimingPoint(sample operationTimingSample, count int) OperationTimingPoint {
	label := fmt.Sprintf("第%d章", sample.ChapterEnd)
	if sample.ChapterStart != sample.ChapterEnd {
		label = fmt.Sprintf("第%d-%d章", sample.ChapterStart, sample.ChapterEnd)
	}
	return OperationTimingPoint{
		ID: sample.ID, Label: label, Operation: sample.Operation, Status: sample.Status,
		Source: sample.Source, Attempt: sample.Attempt, ChapterStart: sample.ChapterStart,
		ChapterEnd: sample.ChapterEnd, ChapterCount: count, VolumeID: sample.VolumeID,
		VolumeNum: sample.VolumeNum, VolumeTitle: sample.VolumeTitle,
		DurationSeconds: sample.Duration, SecondsPerChapter: sample.Duration / float64(count),
		WordCount: sample.WordCount, StartedAt: sample.StartedAt, CompletedAt: sample.CompletedAt,
	}
}

func sortTimingPoints(points []OperationTimingPoint) {
	sort.SliceStable(points, func(i, j int) bool {
		if points[i].ChapterEnd == points[j].ChapterEnd {
			return points[i].StartedAt.Before(points[j].StartedAt)
		}
		return points[i].ChapterEnd < points[j].ChapterEnd
	})
}

func regressTimingPoints(points []OperationTimingPoint) OperationTimingRegression {
	model := OperationTimingRegression{Confidence: "insufficient", Line: make([][2]float64, 0)}
	valid := make([]OperationTimingPoint, 0, len(points))
	for _, point := range points {
		if point.Status == "completed" && point.SecondsPerChapter > 0 && point.ChapterEnd > 0 {
			valid = append(valid, point)
		}
	}
	model.SampleCount = len(valid)
	if len(valid) == 0 {
		return model
	}
	var sumX, sumY float64
	for _, point := range valid {
		sumX += float64(point.ChapterEnd)
		sumY += point.SecondsPerChapter
	}
	meanX, meanY := sumX/float64(len(valid)), sumY/float64(len(valid))
	model.MeanSeconds = meanY
	var covariance, varianceX float64
	for _, point := range valid {
		dx := float64(point.ChapterEnd) - meanX
		covariance += dx * (point.SecondsPerChapter - meanY)
		varianceX += dx * dx
	}
	if len(valid) >= 2 && varianceX > 0 {
		model.Slope = covariance / varianceX
	}
	model.Intercept = meanY - model.Slope*meanX
	var residualSS, totalSS float64
	for _, point := range valid {
		predicted := model.Intercept + model.Slope*float64(point.ChapterEnd)
		residual := point.SecondsPerChapter - predicted
		residualSS += residual * residual
		delta := point.SecondsPerChapter - meanY
		totalSS += delta * delta
	}
	if totalSS > 0 {
		model.R2 = math.Max(0, math.Min(1, 1-residualSS/totalSS))
	} else if len(valid) > 1 {
		model.R2 = 1
	}
	if len(valid) > 2 {
		model.ResidualStdDev = math.Sqrt(residualSS / float64(len(valid)-2))
	}
	relativeResidual := math.Inf(1)
	if model.MeanSeconds > 0 {
		relativeResidual = model.ResidualStdDev / model.MeanSeconds
	}
	switch {
	case len(valid) < 3:
		model.Confidence = "low"
	case len(valid) >= 10 && (model.R2 >= 0.45 || relativeResidual <= 0.25):
		model.Confidence = "high"
	case len(valid) >= 5 && (model.R2 >= 0.15 || relativeResidual <= 0.5):
		model.Confidence = "medium"
	default:
		model.Confidence = "low"
	}
	firstX := float64(valid[0].ChapterEnd)
	lastX := float64(valid[len(valid)-1].ChapterEnd)
	model.Line = append(model.Line,
		[2]float64{firstX, max(0, model.Intercept+model.Slope*firstX)},
		[2]float64{lastX, max(0, model.Intercept+model.Slope*lastX)},
	)
	return model
}

// Historical chapter timestamps can include time spent paused, waiting for a
// provider, or recovering an older process. Keep those observations visible in
// the chart, but avoid letting isolated extremes dominate future ETAs.
func robustPredictionTimingPoints(points []OperationTimingPoint) []OperationTimingPoint {
	valid := make([]OperationTimingPoint, 0, len(points))
	exact := make([]OperationTimingPoint, 0, len(points))
	for _, point := range points {
		if point.Status != "completed" || point.SecondsPerChapter <= 0 {
			continue
		}
		valid = append(valid, point)
		if point.Source == "exact" {
			exact = append(exact, point)
		}
	}
	if len(exact) >= 5 {
		return winsorizeTimingPoints(exact)
	}
	values := make([]float64, 0, len(valid))
	for _, point := range valid {
		if point.Source != "exact" {
			values = append(values, point.SecondsPerChapter)
		}
	}
	if len(values) < 5 {
		return valid
	}
	sort.Float64s(values)
	q1 := values[(len(values)-1)/4]
	q3 := values[3*(len(values)-1)/4]
	lower := 0.0
	upper := max(q3*4, q3+60)
	if q3 > q1 {
		upper = q3 + 1.5*(q3-q1)
		lower = max(0, q1-1.5*(q3-q1))
	}
	filtered := make([]OperationTimingPoint, 0, len(valid))
	for _, point := range valid {
		if point.Source != "exact" && (point.SecondsPerChapter < lower || point.SecondsPerChapter > upper) {
			continue
		}
		filtered = append(filtered, point)
	}
	if len(filtered) < 3 {
		return valid
	}
	return filtered
}

func winsorizeTimingPoints(points []OperationTimingPoint) []OperationTimingPoint {
	if len(points) < 5 {
		return points
	}
	values := make([]float64, 0, len(points))
	for _, point := range points {
		values = append(values, point.SecondsPerChapter)
	}
	sort.Float64s(values)
	q1 := values[(len(values)-1)/4]
	q3 := values[3*(len(values)-1)/4]
	lower := max(0, q1-1.5*(q3-q1))
	upper := max(q3+60, q3+1.5*(q3-q1))
	result := make([]OperationTimingPoint, len(points))
	copy(result, points)
	for index := range result {
		result[index].SecondsPerChapter = math.Max(lower, math.Min(upper, result[index].SecondsPerChapter))
		result[index].DurationSeconds = result[index].SecondsPerChapter * float64(max(1, result[index].ChapterCount))
	}
	return result
}
