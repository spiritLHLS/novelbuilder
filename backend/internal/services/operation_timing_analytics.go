package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
)

var ErrInvalidOperationTimingQuery = errors.New("invalid operation timing query")

type OperationTimingQuery struct {
	GroupBy     string
	Operation   string
	Status      string
	Source      string
	FromChapter int
	ToChapter   int
	TargetWords int
}

type OperationTimingPoint struct {
	ID                string     `json:"id"`
	Label             string     `json:"label"`
	Operation         string     `json:"operation"`
	Status            string     `json:"status"`
	Source            string     `json:"source"`
	Attempt           int        `json:"attempt"`
	ChapterStart      int        `json:"chapter_start"`
	ChapterEnd        int        `json:"chapter_end"`
	ChapterCount      int        `json:"chapter_count"`
	VolumeID          string     `json:"volume_id,omitempty"`
	VolumeNum         int        `json:"volume_num,omitempty"`
	VolumeTitle       string     `json:"volume_title,omitempty"`
	DurationSeconds   float64    `json:"duration_seconds"`
	SecondsPerChapter float64    `json:"seconds_per_chapter"`
	WordCount         int        `json:"word_count"`
	StartedAt         time.Time  `json:"started_at"`
	CompletedAt       *time.Time `json:"completed_at,omitempty"`
}

type OperationTimingRegression struct {
	SampleCount    int          `json:"sample_count"`
	Slope          float64      `json:"slope_seconds_per_chapter"`
	Intercept      float64      `json:"intercept_seconds"`
	R2             float64      `json:"r_squared"`
	MeanSeconds    float64      `json:"mean_seconds"`
	ResidualStdDev float64      `json:"residual_stddev_seconds"`
	Confidence     string       `json:"confidence"`
	Line           [][2]float64 `json:"line"`
}

type OperationTimingETA struct {
	Key                   string     `json:"key"`
	Label                 string     `json:"label"`
	TargetChapter         int        `json:"target_chapter"`
	TargetWords           int        `json:"target_words,omitempty"`
	PlanAdjusted          bool       `json:"plan_adjusted,omitempty"`
	RemainingChapters     int        `json:"remaining_chapters"`
	PredictedSeconds      float64    `json:"predicted_seconds"`
	LowerSeconds          float64    `json:"lower_seconds"`
	UpperSeconds          float64    `json:"upper_seconds"`
	EstimatedCompletionAt *time.Time `json:"estimated_completion_at,omitempty"`
}

type OperationTimingAnalytics struct {
	GeneratedAt            time.Time                 `json:"generated_at"`
	GroupBy                string                    `json:"group_by"`
	Operation              string                    `json:"operation"`
	Status                 string                    `json:"status"`
	Source                 string                    `json:"source"`
	CurrentChapter         int                       `json:"current_chapter"`
	CurrentWords           int                       `json:"current_words"`
	ActiveChapter          int                       `json:"active_chapter,omitempty"`
	ActiveOperation        string                    `json:"active_operation,omitempty"`
	ActiveElapsedSecs      float64                   `json:"active_elapsed_seconds,omitempty"`
	QueueDelaySecs         float64                   `json:"queue_delay_seconds,omitempty"`
	ProjectSerialDelaySecs float64                   `json:"project_serial_delay_seconds,omitempty"`
	ProjectTargetWords     int                       `json:"project_target_words"`
	PlannedLastChapter     int                       `json:"planned_last_chapter"`
	GenerationComplete     bool                      `json:"generation_complete"`
	Points                 []OperationTimingPoint    `json:"points"`
	Regression             OperationTimingRegression `json:"regression"`
	PredictionModel        OperationTimingRegression `json:"prediction_model"`
	ETAs                   []OperationTimingETA      `json:"etas"`
}

type operationTimingSample struct {
	Operation    string
	Status       string
	Source       string
	Attempt      int
	ID           string
	TaskID       string
	ChapterStart int
	ChapterEnd   int
	VolumeID     string
	VolumeNum    int
	VolumeTitle  string
	Duration     float64
	WordCount    int
	StartedAt    time.Time
	CompletedAt  *time.Time
}

type timingChapter struct {
	id          string
	num         int
	volumeID    string
	volumeNum   int
	volumeTitle string
	volumeEnd   int
	wordCount   int
	createdAt   time.Time
	updatedAt   time.Time
}

type timingVolumePlan struct {
	mode         string
	id           string
	num          int
	title        string
	chapterStart int
	chapterEnd   int
}

func (s *OperationTimingService) Analytics(
	ctx context.Context,
	projectID string,
	query OperationTimingQuery,
) (*OperationTimingAnalytics, error) {
	if err := normalizeOperationTimingQuery(&query); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	chapters, targetWords, chapterWords, plannedLast, volumePlans, err := s.loadTimingChapters(ctx, projectID)
	if err != nil {
		return nil, err
	}
	// The scatter, prediction, and active-task panels all read the same timing
	// history. Load it once, then derive their views in memory. This keeps a
	// long-running book from scanning operation_timings three times per refresh.
	allExact, err := s.loadOperationTimingSamples(ctx, projectID, now, nil, false)
	if err != nil {
		return nil, err
	}
	exact := filterOperationTimingSamples(allExact, query)
	assignTimingSampleVolumes(exact, volumePlans)
	pipelineQuery := OperationTimingQuery{
		Operation: OperationChapterPipeline, Status: "all", Source: "all",
	}
	pipelineExact := filterOperationTimingSamples(allExact, pipelineQuery)
	assignTimingSampleVolumes(pipelineExact, volumePlans)
	activeExact := activeOperationTimingCohorts(allExact)
	assignTimingSampleVolumes(activeExact, volumePlans)
	exactCompleted := make(map[int]struct{})
	for _, sample := range pipelineExact {
		if sample.Operation == OperationChapterPipeline && sample.Status == "completed" && sample.ChapterEnd > 0 {
			exactCompleted[sample.ChapterEnd] = struct{}{}
		}
	}
	estimated := deriveHistoricalChapterTimings(chapters, exactCompleted)
	all := append(append([]operationTimingSample(nil), exact...), estimated...)
	if query.Operation == "all" {
		all = deduplicateNestedOperationTimingSamples(all)
	}

	filtered := make([]operationTimingSample, 0, len(all))
	for _, sample := range all {
		if operationTimingMatches(sample, query) {
			filtered = append(filtered, sample)
		}
	}
	// A volume-level operation can overlap a requested chapter interval. Trim it
	// before grouping so the chart reports only the cost attributable to the
	// selected range instead of attaching its whole duration to an endpoint.
	filtered = trimTimingSamplesToChapterRange(filtered, query.FromChapter, query.ToChapter)
	points := aggregateOperationTimingSamples(filtered, query.GroupBy)
	regressionSamples := filtered
	if query.Status == "all" {
		regressionSamples = make([]operationTimingSample, 0, len(filtered))
		for _, sample := range filtered {
			if sample.Status == "completed" {
				regressionSamples = append(regressionSamples, sample)
			}
		}
	}
	chartRegression := regressTimingPoints(robustPredictionTimingPoints(
		aggregateOperationTimingSamples(regressionSamples, query.GroupBy),
	))
	if query.Operation == "all" {
		chartRegression = regressTimingPoints(nil)
	}
	predictionSamples := chapterPredictionSamples(append(
		append([]operationTimingSample(nil), pipelineExact...), estimated...,
	))
	predictionPoints := robustPredictionTimingPoints(aggregateOperationTimingSamples(predictionSamples, "chapter"))
	predictionModel := regressTimingPoints(predictionPoints)

	currentChapter, currentWords, observedPlanEnd := timingProjectProgress(chapters)
	plannedLast = max(plannedLast, observedPlanEnd)
	requestedTarget := query.TargetWords
	if requestedTarget <= 0 {
		requestedTarget = targetWords
	}
	runningChapter, runningPipelineTaskID := latestRunningChapterTask(pipelineExact)
	runningElapsed := runningChapterInvestedSeconds(pipelineExact, runningChapter)
	activeChapter, activeOperation := latestRunningActivity(activeExact)
	activeElapsed := runningActivityInvestedSeconds(activeExact, activeOperation, activeChapter)
	queueDelay, err := s.estimateOperationQueueDelay(ctx, projectID, now, predictionModel.MeanSeconds)
	if err != nil {
		return nil, err
	}
	projectSerialDelay, err := s.estimateProjectSerialDelay(
		ctx, projectID, now, predictionModel.MeanSeconds, runningPipelineTaskID, activeExact,
	)
	if err != nil {
		return nil, err
	}
	etas := buildOperationTimingETAs(
		now, currentChapter, currentWords, plannedLast, requestedTarget,
		chapters, volumePlans, predictionModel, predictionPoints,
		queueDelay+projectSerialDelay, runningChapter, runningElapsed,
		chapterWords,
	)
	complete := timingGenerationComplete(currentChapter, currentWords, plannedLast, requestedTarget)
	if len(volumePlans) > 0 && volumePlans[0].mode != "" {
		complete = volumePlans[0].mode == models.PlanSerialFinal && currentChapter >= plannedLast
		bounded := etas[:0]
		for _, eta := range etas {
			if eta.TargetChapter > plannedLast || eta.PlanAdjusted {
				continue
			}
			if eta.Key == "planned_book" && volumePlans[0].mode == models.PlanSerial {
				eta.Label = "已规划章节完成"
			}
			bounded = append(bounded, eta)
		}
		etas = bounded
	}
	return &OperationTimingAnalytics{
		GeneratedAt: now, GroupBy: query.GroupBy, Operation: query.Operation,
		Status: query.Status, Source: query.Source, CurrentChapter: currentChapter,
		CurrentWords: currentWords, ActiveChapter: activeChapter,
		ActiveOperation: activeOperation, ActiveElapsedSecs: activeElapsed,
		QueueDelaySecs: queueDelay, ProjectSerialDelaySecs: projectSerialDelay,
		ProjectTargetWords: targetWords,
		PlannedLastChapter: plannedLast,
		GenerationComplete: complete,
		Points:             points, Regression: chartRegression,
		PredictionModel: predictionModel, ETAs: etas,
	}, nil
}

func latestRunningChapter(samples []operationTimingSample) int {
	chapter, _ := latestRunningChapterTask(samples)
	return chapter
}

func latestRunningChapterTask(samples []operationTimingSample) (int, string) {
	chapter := 0
	taskID := ""
	var latest time.Time
	for _, sample := range samples {
		if sample.Operation != OperationChapterPipeline || sample.Status != "running" ||
			sample.ChapterEnd <= 0 || sample.Duration <= 0 {
			continue
		}
		if chapter == 0 || sample.StartedAt.After(latest) {
			chapter = sample.ChapterEnd
			taskID = sample.TaskID
			latest = sample.StartedAt
		}
	}
	return chapter, taskID
}

func latestRunningActivity(samples []operationTimingSample) (int, string) {
	chapter := 0
	operation := ""
	var latest time.Time
	for _, sample := range samples {
		if sample.Status != "running" || sample.ChapterEnd <= 0 || sample.StartedAt.IsZero() {
			continue
		}
		if operation == "" || sample.StartedAt.After(latest) {
			chapter = sample.ChapterEnd
			operation = sample.Operation
			latest = sample.StartedAt
		}
	}
	return chapter, operation
}

func runningChapterInvestedSeconds(samples []operationTimingSample, chapter int) float64 {
	return runningActivityInvestedSeconds(samples, OperationChapterPipeline, chapter)
}

func runningActivityInvestedSeconds(samples []operationTimingSample, operation string, chapter int) float64 {
	if operation == "" || chapter <= 0 {
		return 0
	}
	activeTasks := make(map[string]struct{})
	for _, sample := range samples {
		if sample.Operation != operation || sample.ChapterEnd != chapter ||
			sample.Status != "running" || sample.Duration <= 0 {
			continue
		}
		if sample.TaskID == "" {
			// A direct synchronous request has no durable retry identity. Its own
			// running span is still useful, but must not absorb unrelated failures.
			activeTasks["timing:"+sample.ID] = struct{}{}
			continue
		}
		activeTasks["task:"+sample.TaskID] = struct{}{}
	}
	if len(activeTasks) == 0 {
		return 0
	}
	totals := make(map[string]float64, len(activeTasks))
	for _, sample := range samples {
		if sample.Operation != operation || sample.ChapterEnd != chapter || sample.Duration <= 0 {
			continue
		}
		cohort := ""
		if sample.TaskID != "" {
			cohort = "task:" + sample.TaskID
		} else if sample.Status == "running" {
			cohort = "timing:" + sample.ID
		}
		if _, active := activeTasks[cohort]; !active {
			continue
		}
		switch sample.Status {
		case "running", "failed", "interrupted", "cancelled", "paused":
			totals[cohort] += sample.Duration
		}
	}
	invested := 0.0
	for _, total := range totals {
		invested = max(invested, total)
	}
	return invested
}

func chapterPredictionSamples(samples []operationTimingSample) []operationTimingSample {
	type chapterCostKey struct {
		chapter int
		cohort  string
	}
	type chapterCost struct {
		sample    operationTimingSample
		completed bool
	}
	byChapter := make(map[chapterCostKey]*chapterCost)
	for _, sample := range samples {
		if sample.Operation != OperationChapterPipeline || sample.ChapterEnd <= 0 || sample.Duration <= 0 {
			continue
		}
		switch sample.Status {
		case "completed", "failed", "interrupted", "cancelled", "paused":
		default:
			// Deferred spans record provider-capacity or quota outages. They remain
			// visible in analytics, while queue delay models the external wait; adding
			// them to a later successful chapter would distort generation throughput.
			continue
		}
		cohort := ""
		switch {
		case sample.Source == "estimated":
			cohort = "estimated"
		case sample.TaskID != "":
			cohort = "task:" + sample.TaskID
		case sample.Status == "completed":
			// Without a task ID, unsuccessful calls cannot be safely attributed to
			// a later manual request. Keep each successful request independent.
			cohort = "timing:" + sample.ID
		default:
			continue
		}
		key := chapterCostKey{chapter: sample.ChapterEnd, cohort: cohort}
		cost := byChapter[key]
		if cost == nil {
			cost = &chapterCost{sample: sample}
			cost.sample.Status = "completed"
			cost.sample.Duration = 0
			byChapter[key] = cost
		}
		cost.sample.Duration += sample.Duration
		if sample.StartedAt.Before(cost.sample.StartedAt) {
			cost.sample.StartedAt = sample.StartedAt
		}
		if sample.CompletedAt != nil &&
			(cost.sample.CompletedAt == nil || sample.CompletedAt.After(*cost.sample.CompletedAt)) {
			completedAt := *sample.CompletedAt
			cost.sample.CompletedAt = &completedAt
		}
		if sample.Status == "completed" {
			cost.completed = true
			cost.sample.WordCount = sample.WordCount
			cost.sample.VolumeID = sample.VolumeID
			cost.sample.VolumeNum = sample.VolumeNum
			cost.sample.VolumeTitle = sample.VolumeTitle
			cost.sample.Source = sample.Source
		}
	}

	result := make([]operationTimingSample, 0, len(byChapter))
	for _, cost := range byChapter {
		if cost.completed {
			result = append(result, cost.sample)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].ChapterEnd < result[j].ChapterEnd
	})
	return result
}

func deduplicateNestedOperationTimingSamples(samples []operationTimingSample) []operationTimingSample {
	type taskChapter struct {
		taskID string
		start  int
		end    int
	}
	pipelines := make(map[taskChapter]struct{})
	for _, sample := range samples {
		if sample.Operation == OperationChapterPipeline && sample.TaskID != "" {
			pipelines[taskChapter{sample.TaskID, sample.ChapterStart, sample.ChapterEnd}] = struct{}{}
		}
	}
	result := make([]operationTimingSample, 0, len(samples))
	for _, sample := range samples {
		key := taskChapter{sample.TaskID, sample.ChapterStart, sample.ChapterEnd}
		if sample.Operation != OperationChapterPipeline && sample.TaskID != "" {
			if _, nested := pipelines[key]; nested {
				continue
			}
		}
		result = append(result, sample)
	}
	return result
}

func normalizeOperationTimingQuery(query *OperationTimingQuery) error {
	query.GroupBy = strings.ToLower(strings.TrimSpace(query.GroupBy))
	if query.GroupBy == "" {
		query.GroupBy = "chapter"
	}
	if query.GroupBy != "chapter" && query.GroupBy != "ten_chapters" && query.GroupBy != "volume" {
		return fmt.Errorf("%w: group_by must be chapter, ten_chapters, or volume", ErrInvalidOperationTimingQuery)
	}
	query.Operation = strings.ToLower(strings.TrimSpace(query.Operation))
	if query.Operation == "" {
		query.Operation = OperationChapterPipeline
	}
	if query.Operation != "all" && query.Operation != OperationChapterPipeline &&
		query.Operation != OperationShortReview && query.Operation != OperationLongReview &&
		query.Operation != OperationVolumeCleanup {
		return fmt.Errorf("%w: operation must be chapter_pipeline, short_review, long_review, volume_cleanup, or all", ErrInvalidOperationTimingQuery)
	}
	query.Status = strings.ToLower(strings.TrimSpace(query.Status))
	if query.Status == "" {
		query.Status = "completed"
	}
	if query.Status != "all" && query.Status != "completed" && query.Status != "running" &&
		query.Status != "failed" && query.Status != "interrupted" && query.Status != "paused" &&
		query.Status != "cancelled" && query.Status != "deferred" && query.Status != "unsuccessful" {
		return fmt.Errorf("%w: invalid timing status", ErrInvalidOperationTimingQuery)
	}
	query.Source = strings.ToLower(strings.TrimSpace(query.Source))
	if query.Source == "" {
		query.Source = "all"
	}
	if query.Source != "all" && query.Source != "exact" && query.Source != "estimated" {
		return fmt.Errorf("%w: source must be all, exact, or estimated", ErrInvalidOperationTimingQuery)
	}
	if query.FromChapter < 0 || query.ToChapter < 0 ||
		(query.ToChapter > 0 && query.FromChapter > query.ToChapter) {
		return fmt.Errorf("%w: invalid chapter range", ErrInvalidOperationTimingQuery)
	}
	if query.TargetWords < 0 || query.TargetWords > 100_000_000 {
		return fmt.Errorf("%w: target_words must be between 0 and 100000000", ErrInvalidOperationTimingQuery)
	}
	return nil
}

func (s *OperationTimingService) loadTimingChapters(
	ctx context.Context,
	projectID string,
) ([]timingChapter, int, int, int, []timingVolumePlan, error) {
	var targetWords, chapterWords, plannedLast int
	if err := s.db.QueryRow(ctx,
		`SELECT project.target_words, project.chapter_words, COALESCE(MAX(volume.chapter_end),0)
		 FROM projects project
		 LEFT JOIN volumes volume ON volume.project_id=project.id
		 WHERE project.id=$1
		 GROUP BY project.id, project.target_words, project.chapter_words`, projectID,
	).Scan(&targetWords, &chapterWords, &plannedLast); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, 0, 0, 0, nil, ErrProjectNotFound
		}
		return nil, 0, 0, 0, nil, fmt.Errorf("load timing project: %w", err)
	}
	volumeRows, err := s.db.Query(ctx,
		`SELECT id, volume_num, title, chapter_start, chapter_end,
		        COALESCE((SELECT plan_mode FROM book_blueprints WHERE project_id=$1),'') FROM volumes
		 WHERE project_id=$1 AND chapter_end > 0
		 ORDER BY chapter_end`, projectID)
	if err != nil {
		return nil, 0, 0, 0, nil, fmt.Errorf("load timing volume plan: %w", err)
	}
	volumePlans := make([]timingVolumePlan, 0)
	for volumeRows.Next() {
		var plan timingVolumePlan
		if err := volumeRows.Scan(
			&plan.id, &plan.num, &plan.title, &plan.chapterStart, &plan.chapterEnd, &plan.mode,
		); err != nil {
			volumeRows.Close()
			return nil, 0, 0, 0, nil, fmt.Errorf("scan timing volume plan: %w", err)
		}
		volumePlans = append(volumePlans, plan)
	}
	if err := volumeRows.Err(); err != nil {
		volumeRows.Close()
		return nil, 0, 0, 0, nil, fmt.Errorf("iterate timing volume plan: %w", err)
	}
	volumeRows.Close()
	rows, err := s.db.Query(ctx,
		`SELECT chapter.id, chapter.chapter_num, COALESCE(chapter.volume_id::text,''),
		        COALESCE(volume.volume_num,0), COALESCE(volume.title,''),
		        COALESCE(volume.chapter_end,0), chapter.word_count,
		        chapter.created_at, chapter.updated_at, chapter.version,
		        COALESCE(chapter.quality_report,'{}'), `+shortReviewEvidenceMinimumRevisionSQL("chapter")+`
		 FROM chapters chapter
		 LEFT JOIN volumes volume ON volume.id=chapter.volume_id AND volume.project_id=chapter.project_id
		 WHERE chapter.project_id=$1
		   AND chapter.status='approved' AND chapter.post_process_status='completed'
		 ORDER BY chapter.chapter_num`, projectID)
	if err != nil {
		return nil, 0, 0, 0, nil, fmt.Errorf("load timing chapters: %w", err)
	}
	defer rows.Close()
	chapters := make([]timingChapter, 0)
	for rows.Next() {
		var chapter timingChapter
		var version int
		var revision int64
		var report json.RawMessage
		if err := rows.Scan(
			&chapter.id, &chapter.num, &chapter.volumeID, &chapter.volumeNum,
			&chapter.volumeTitle, &chapter.volumeEnd, &chapter.wordCount,
			&chapter.createdAt, &chapter.updatedAt, &version, rawJSONScanner{dst: &report}, &revision,
		); err != nil {
			return nil, 0, 0, 0, nil, fmt.Errorf("scan timing chapter: %w", err)
		}
		if !chapterReviewAllowsPublication(report, version, revision) {
			continue
		}
		chapters = append(chapters, chapter)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, 0, 0, nil, fmt.Errorf("iterate timing chapters: %w", err)
	}
	return chapters, targetWords, chapterWords, plannedLast, volumePlans, nil
}

func assignTimingSampleVolumes(samples []operationTimingSample, plans []timingVolumePlan) {
	for index := range samples {
		sample := &samples[index]
		if sample.VolumeID != "" {
			continue
		}
		start := sample.ChapterStart
		end := sample.ChapterEnd
		if start <= 0 {
			start = end
		}
		if start <= 0 || end < start {
			continue
		}
		for _, plan := range plans {
			// A project-wide review can span several volumes. Attributing it to the
			// volume containing only its final chapter makes the per-volume chart
			// look as though that final volume consumed the entire book-level cost.
			if start < plan.chapterStart || end > plan.chapterEnd {
				continue
			}
			sample.VolumeID = plan.id
			sample.VolumeNum = plan.num
			sample.VolumeTitle = plan.title
			break
		}
	}
}

func deriveHistoricalChapterTimings(
	chapters []timingChapter,
	exactCompleted map[int]struct{},
) []operationTimingSample {
	estimated := make([]operationTimingSample, 0, len(chapters))
	var priorCompletion time.Time
	for _, chapter := range chapters {
		started := chapter.createdAt
		if priorCompletion.After(started) && priorCompletion.Before(chapter.updatedAt) {
			started = priorCompletion
		}
		duration := chapter.updatedAt.Sub(started).Seconds()
		priorCompletion = chapter.updatedAt
		if _, exact := exactCompleted[chapter.num]; exact || duration <= 0 {
			continue
		}
		completed := chapter.updatedAt
		estimated = append(estimated, operationTimingSample{
			ID:        fmt.Sprintf("estimated-chapter-%d", chapter.num),
			Operation: OperationChapterPipeline, Status: "completed", Source: "estimated",
			Attempt: 1, ChapterStart: chapter.num, ChapterEnd: chapter.num,
			VolumeID: chapter.volumeID, VolumeNum: chapter.volumeNum, VolumeTitle: chapter.volumeTitle,
			Duration: duration, WordCount: chapter.wordCount, StartedAt: started, CompletedAt: &completed,
		})
	}
	return estimated
}
