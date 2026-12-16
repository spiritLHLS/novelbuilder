package models

import "time"

type NarrativeReviewIssue struct {
	TrackingID       string `json:"tracking_id"`
	Lifecycle        string `json:"lifecycle"`
	FirstSeenChapter int    `json:"first_seen_chapter"`
	LastSeenChapter  int    `json:"last_seen_chapter"`
	OccurrenceCount  int    `json:"occurrence_count"`
	Type             string `json:"type"`
	Severity         string `json:"severity"`
	ChapterStart     int    `json:"chapter_start,omitempty"`
	ChapterEnd       int    `json:"chapter_end,omitempty"`
	Evidence         string `json:"evidence,omitempty"`
	Message          string `json:"message"`
	Suggestion       string `json:"suggestion"`
	CanFixForward    bool   `json:"can_fix_forward"`
}

type NarrativeReviewResolution struct {
	TrackingID        string `json:"tracking_id"`
	ResolvedAtChapter int    `json:"resolved_at_chapter"`
	Evidence          string `json:"evidence"`
}

type NarrativeReviewReport struct {
	ID                  string                      `json:"id"`
	ProjectID           string                      `json:"project_id"`
	Scope               string                      `json:"scope"`
	ScopeKey            string                      `json:"scope_key"`
	VolumeID            *string                     `json:"volume_id,omitempty"`
	ChapterStart        int                         `json:"chapter_start"`
	ChapterEnd          int                         `json:"chapter_end"`
	Trigger             string                      `json:"trigger"`
	OverallScore        float64                     `json:"overall_score"`
	Passed              bool                        `json:"passed"`
	Dimensions          map[string]float64          `json:"dimensions"`
	Issues              []NarrativeReviewIssue      `json:"issues"`
	ResolvedIssues      []NarrativeReviewResolution `json:"resolved_issues"`
	ResolvedTrackingIDs []string                    `json:"resolved_tracking_ids"`
	CarryForward        []string                    `json:"carry_forward"`
	Summary             string                      `json:"summary"`
	EvidenceDigest      string                      `json:"evidence_digest"`
	EvidenceRevision    int64                       `json:"evidence_revision"`
	CreatedAt           time.Time                   `json:"created_at"`
	UpdatedAt           time.Time                   `json:"updated_at"`
}

type RunNarrativeReviewRequest struct {
	Scope      string `json:"scope"`
	VolumeID   string `json:"volume_id,omitempty"`
	ChapterEnd int    `json:"chapter_end,omitempty"`
	Trigger    string `json:"trigger,omitempty"`
	Force      bool   `json:"force,omitempty"`
}

type NarrativeReviewTaskPayload struct {
	ChapterID          string                     `json:"chapter_id,omitempty"`
	Request            RunNarrativeReviewRequest  `json:"request,omitempty"`
	GenerationSettings *ProjectGenerationSettings `json:"generation_settings,omitempty"`
}

// VolumeAICleanupTaskPayload is the durable checkpoint for one volume-end
// sentence cleanup. It stores only identities, versions, counters, and phase
// boundaries; chapter bodies and model credentials never enter the queue row.
type VolumeAICleanupTaskPayload struct {
	VolumeID                string                      `json:"volume_id"`
	Force                   bool                        `json:"force,omitempty"`
	SupersedesCleanupTaskID string                      `json:"supersedes_cleanup_task_id,omitempty"`
	Phase                   string                      `json:"phase"`
	ChapterStart            int                         `json:"chapter_start"`
	ChapterEnd              int                         `json:"chapter_end"`
	PlannedBookEndChapter   int                         `json:"planned_book_end_chapter"`
	NextChapter             int                         `json:"next_chapter"`
	RebuildEndChapter       int                         `json:"rebuild_end_chapter"`
	NextRebuildChapter      int                         `json:"next_rebuild_chapter"`
	TotalChapters           int                         `json:"total_chapters"`
	ScannedChapters         int                         `json:"scanned_chapters"`
	CandidateSentences      int                         `json:"candidate_sentences"`
	ChangedChapters         int                         `json:"changed_chapters"`
	RewrittenSentences      int                         `json:"rewritten_sentences"`
	DeletedSentences        int                         `json:"deleted_sentences"`
	SkippedSentences        int                         `json:"skipped_sentences"`
	EarliestChangedChapter  int                         `json:"earliest_changed_chapter"`
	SourceVersions          map[string]int              `json:"source_versions,omitempty"`
	ActiveFingerprintLabels []string                    `json:"active_fingerprint_labels,omitempty"`
	LongReviewRequests      []RunNarrativeReviewRequest `json:"long_review_requests,omitempty"`
	NextLongReview          int                         `json:"next_long_review"`
	LongReviewReportIDs     []string                    `json:"long_review_report_ids,omitempty"`
	LongReviewReportID      string                      `json:"long_review_report_id,omitempty"`
	LongReviewPassed        *bool                       `json:"long_review_passed,omitempty"`
	PauseReason             string                      `json:"pause_reason,omitempty"`
	ResumedFromPause        bool                        `json:"resumed_from_pause,omitempty"`
	GenerationSettings      *ProjectGenerationSettings  `json:"generation_settings,omitempty"`
}

// QualityRecheckTaskPayload is the durable checkpoint for a whole-project
// short-review pass followed by every due volume/global long-review checkpoint.
// Chapter lists are intentionally represented by numeric bounds so a task
// payload stays small even for a multi-million-character novel.
type QualityRecheckTaskPayload struct {
	Phase              string `json:"phase"`
	EndChapter         int    `json:"end_chapter"`
	NextChapter        int    `json:"next_chapter"`
	TotalChapters      int    `json:"total_chapters"`
	ProcessedChapters  int    `json:"processed_chapters"`
	FailedChapters     []int  `json:"failed_chapters,omitempty"`
	FailedChapterCount int    `json:"failed_chapter_count"`
	ErrorChapters      []int  `json:"error_chapters,omitempty"`
	ErrorChapterCount  int    `json:"error_chapter_count"`
	// ProviderCooldownDeferrals counts consecutive full-provider cooldowns at
	// the current durable boundary. It is reset after any successful review.
	ProviderCooldownDeferrals int                         `json:"provider_cooldown_deferrals,omitempty"`
	LongReviewRequests        []RunNarrativeReviewRequest `json:"long_review_requests,omitempty"`
	LongReviewIndex           int                         `json:"long_review_index"`
	FailedLongReviews         []string                    `json:"failed_long_reviews,omitempty"`
	FailedLongReviewCount     int                         `json:"failed_long_review_count"`
	LongTermRefreshed         bool                        `json:"long_term_refreshed"`
	LongTermSkippedReason     string                      `json:"long_term_skipped_reason,omitempty"`
	GenerationSettings        *ProjectGenerationSettings  `json:"generation_settings,omitempty"`
}
