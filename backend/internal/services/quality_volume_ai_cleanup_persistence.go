package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/gateway"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/workflow"
)

type volumeAICleanupSnapshotNote struct {
	CleanupID string `json:"cleanup_id"`
	Candidate int    `json:"candidate"`
	Rewritten int    `json:"rewritten"`
	Deleted   int    `json:"deleted"`
	Skipped   int    `json:"skipped"`
}

func encodeVolumeAICleanupSnapshotNote(cleanupID string, applied appliedVolumeAICleanup) (string, error) {
	raw, err := json.Marshal(volumeAICleanupSnapshotNote{
		CleanupID: cleanupID, Candidate: applied.Candidate, Rewritten: applied.Rewritten,
		Deleted: applied.Deleted, Skipped: applied.Skipped,
	})
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func decodeVolumeAICleanupSnapshotNote(raw, cleanupID string) (volumeAICleanupSnapshotNote, bool) {
	var note volumeAICleanupSnapshotNote
	if json.Unmarshal([]byte(raw), &note) != nil || strings.TrimSpace(note.CleanupID) != strings.TrimSpace(cleanupID) {
		return volumeAICleanupSnapshotNote{}, false
	}
	return note, true
}

func (s *ChapterService) applyVolumeAICleanupChapter(
	ctx context.Context,
	cleanupID, volumeID string,
	chapter volumeAICleanupChapter,
	applied appliedVolumeAICleanup,
	rollbackSuffix bool,
	suffixChapterNums []int,
	inputTokens, outputTokens int,
) (*models.Chapter, error) {
	if strings.TrimSpace(applied.Content) == "" || applied.Content == chapter.Content {
		return nil, fmt.Errorf("volume cleanup candidate must contain a changed non-empty chapter")
	}
	if err := s.CheckChapterMutable(ctx, chapter.ID); err != nil {
		return nil, err
	}
	summary := summarizeManualChapterContent(applied.Content)
	if s.ai != nil {
		generatedSummary, summaryErr := s.generateSummary(
			gateway.WithoutSession(ctx), chapter.ProjectID, applied.Content,
		)
		if summaryErr != nil {
			return nil, fmt.Errorf("generate cleaned chapter summary: %w", summaryErr)
		}
		summary = normalizeGeneratedChapterSummary(
			applied.Content,
			generatedSummary,
		)
	}
	note, err := encodeVolumeAICleanupSnapshotNote(cleanupID, applied)
	if err != nil {
		return nil, fmt.Errorf("encode volume cleanup snapshot note: %w", err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin volume cleanup chapter update: %w", err)
	}
	defer tx.Rollback(ctx)

	projectID := chapter.ProjectID
	standalone := strings.TrimSpace(volumeID) == ""
	if err := lockOperationTaskLease(ctx, tx, projectID); err != nil {
		return nil, err
	}
	if err := lockProjectForReviewMutation(ctx, tx, projectID); err != nil {
		return nil, err
	}
	if !standalone {
		var cleanupOwner *string
		var start, end int
		if err := tx.QueryRow(ctx,
			`SELECT ai_cleanup_task_id,COALESCE(chapter_start,0),COALESCE(chapter_end,0) FROM volumes
			 WHERE id=$1 AND project_id=$2 FOR UPDATE`, volumeID, projectID,
		).Scan(&cleanupOwner, &start, &end); err != nil {
			return nil, fmt.Errorf("lock volume cleanup ownership: %w", err)
		}
		if cleanupOwner == nil || strings.TrimSpace(*cleanupOwner) != strings.TrimSpace(cleanupID) ||
			start <= 0 || chapter.ChapterNum < start || chapter.ChapterNum > end {
			return nil, ErrVolumeAICleanupEvidenceChanged
		}
	}
	var currentProjectID string
	var currentVolumeID *string
	var currentVersion, currentNumber int
	if err := tx.QueryRow(ctx,
		`SELECT project_id,version,chapter_num,volume_id FROM chapters WHERE id=$1 FOR UPDATE`, chapter.ID,
	).Scan(&currentProjectID, &currentVersion, &currentNumber, &currentVolumeID); err != nil {
		return nil, err
	}
	if currentProjectID != projectID || currentVersion != chapter.Version || currentNumber != chapter.ChapterNum {
		return nil, workflow.ErrOptimisticLock
	}
	if !standalone && currentVolumeID != nil && *currentVolumeID != volumeID {
		return nil, ErrVolumeAICleanupEvidenceChanged
	}
	if rollbackSuffix {
		if len(suffixChapterNums) == 0 || suffixChapterNums[0] != chapter.ChapterNum {
			return nil, fmt.Errorf("volume cleanup suffix does not start at chapter %d", chapter.ChapterNum)
		}
		invalidateReviews := invalidateNarrativeAndQualityReviewsFromChapterPreservingVolumeCleanup
		if standalone {
			invalidateReviews = invalidateNarrativeAndQualityReviewsFromChapter
		}
		if err := invalidateReviews(ctx, tx, projectID, chapter.ChapterNum); err != nil {
			return nil, err
		}
		if _, err := rollbackChapterSettlementTx(ctx, tx, chapter.ID); err != nil {
			return nil, mapChapterMutationError(err)
		}
		if err := clearImportedChapterDerivedStateTx(
			ctx, tx, projectID, suffixChapterNums, true,
		); err != nil {
			return nil, err
		}
	}

	snapshotSource := "before_volume_ai_cleanup"
	if standalone {
		snapshotSource = "before_chapter_ai_cleanup"
	}
	snapshot, err := tx.Exec(ctx,
		`INSERT INTO chapter_snapshots
		    (id,chapter_id,version,title,content,word_count,summary,gen_params,quality_report,
		     originality_score,source,note,created_at)
		 SELECT $1,id,version,title,content,word_count,summary,gen_params,quality_report,
		        originality_score,$4,$5,NOW()
		 FROM chapters WHERE id=$2 AND version=$3
		 ON CONFLICT (chapter_id,version,source) DO NOTHING`,
		uuid.NewString(), chapter.ID, chapter.Version, snapshotSource, note,
	)
	if err != nil {
		return nil, fmt.Errorf("snapshot chapter before volume cleanup: %w", err)
	}
	if snapshot.RowsAffected() == 0 {
		return nil, workflow.ErrOptimisticLock
	}

	var updated models.Chapter
	err = tx.QueryRow(ctx,
		`UPDATE chapters
		 SET content=$1,word_count=$2,summary=$3,quality_report='{}',originality_score=0,
		     genre_compliance_score=1.0,genre_violations='[]',
		     status=CASE WHEN status='draft' THEN 'draft' ELSE 'needs_recheck' END,
		     post_process_status='pending',post_process_attempt_id=NULL,post_process_task_id=NULL,
		     post_process_started_at=NULL,post_processed_at=NULL,
		     input_tokens=input_tokens+$4,output_tokens=output_tokens+$5,
		     version=version+1,updated_at=NOW()
		 WHERE id=$6 AND version=$7
		 RETURNING id,project_id,volume_id,chapter_num,title,content,word_count,COALESCE(summary,''),
		           COALESCE(gen_params,'{}'),COALESCE(quality_report,'{}'),COALESCE(originality_score,0),
		           COALESCE(genre_compliance_score,1.0),COALESCE(genre_violations,'[]'),
		           status,version,COALESCE(review_comment,''),COALESCE(post_process_status,'pending'),
		           post_process_started_at,post_processed_at,created_at,updated_at`,
		applied.Content, utf8.RuneCountInString(applied.Content), summary,
		inputTokens, outputTokens, chapter.ID, chapter.Version,
	).Scan(
		&updated.ID, &updated.ProjectID, &updated.VolumeID, &updated.ChapterNum,
		&updated.Title, &updated.Content, &updated.WordCount, &updated.Summary,
		rawJSONScanner{dst: &updated.GenParams}, rawJSONScanner{dst: &updated.QualityReport},
		&updated.OriginalityScore, &updated.GenreComplianceScore,
		rawJSONScanner{dst: &updated.GenreViolations}, &updated.Status, &updated.Version,
		&updated.ReviewComment, &updated.PostProcessStatus, &updated.PostProcessStartedAt,
		&updated.PostProcessedAt, &updated.CreatedAt, &updated.UpdatedAt,
	)
	if errors.Is(err, database.ErrNoRows) {
		return nil, workflow.ErrOptimisticLock
	}
	if err != nil {
		return nil, err
	}
	if err := advanceProjectRAGSourceRevisionForDirectWrite(ctx, tx, projectID); err != nil {
		return nil, fmt.Errorf("advance RAG source revision after volume cleanup: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit volume cleanup chapter update: %w", err)
	}
	if rollbackSuffix {
		s.InvalidateProjectChapterCachesForReprocessing(ctx, projectID, suffixChapterNums)
	} else {
		s.invalidateChapterCachesForReprocessing(ctx, &updated)
	}
	return &updated, nil
}

func (s *QualityService) markVolumeAICleanupState(
	ctx context.Context,
	projectID, volumeID, taskID, state string,
	payload models.VolumeAICleanupTaskPayload,
) error {
	stats, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode volume cleanup stats: %w", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, projectID); err != nil {
		return err
	}
	var taskValue interface{}
	if strings.TrimSpace(taskID) != "" {
		taskValue = taskID
	}
	completed := state == volumeAICleanupPhaseDone
	result, err := tx.Exec(ctx,
		`UPDATE volumes
		 SET ai_cleanup_status=$1,ai_cleanup_task_id=$2,ai_cleanup_stats=$3,
		     ai_cleanup_completed_at=CASE WHEN $4 THEN NOW() ELSE NULL END,updated_at=NOW()
		 WHERE id=$5 AND project_id=$6 AND ai_cleanup_task_id=$7`,
		state, taskValue, stats, completed, volumeID, projectID, taskID,
	)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return ErrVolumeAICleanupEvidenceChanged
	}
	return tx.Commit(ctx)
}

func (s *QualityService) claimVolumeAICleanupState(
	ctx context.Context,
	projectID, volumeID, taskID string,
	payload models.VolumeAICleanupTaskPayload,
) error {
	stats, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode initial volume cleanup stats: %w", err)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := lockOperationTaskLease(ctx, tx, projectID); err != nil {
		return err
	}
	completed := payload.Phase == volumeAICleanupPhaseDone
	result, err := tx.Exec(ctx,
		`UPDATE volumes
		 SET ai_cleanup_status=$1,ai_cleanup_task_id=$2,ai_cleanup_stats=$3,
		     ai_cleanup_completed_at=CASE WHEN $4 THEN NOW() ELSE NULL END,updated_at=NOW()
		 WHERE id=$5 AND project_id=$6
		   AND (ai_cleanup_task_id IS NULL OR ai_cleanup_task_id=$2
		        OR (ai_cleanup_status='done'
		            AND COALESCE(CAST(ai_cleanup_task_id AS TEXT),'')=$7
		            AND $7<>''))`,
		payload.Phase, taskID, stats, completed, volumeID, projectID,
		strings.TrimSpace(payload.SupersedesCleanupTaskID),
	)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return fmt.Errorf("%w: volume is owned by another cleanup task", ErrVolumeAICleanupEvidenceChanged)
	}
	return tx.Commit(ctx)
}
