package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/workflow"
)

var (
	ErrChapterBranchConflict = errors.New("chapter branch conflicts with the current main version")
	ErrChapterBranchClosed   = errors.New("chapter branch is no longer editable")
	ErrInvalidChapterBranch  = errors.New("invalid chapter branch request")
)

func invalidChapterBranch(format string, args ...interface{}) error {
	return fmt.Errorf("%w: %s", ErrInvalidChapterBranch, fmt.Sprintf(format, args...))
}

type ChapterBranchService struct {
	db       *database.DB
	chapters *ChapterService
}

func NewChapterBranchService(db *database.DB, chapters *ChapterService) *ChapterBranchService {
	return &ChapterBranchService{db: db, chapters: chapters}
}

type ChapterBranch struct {
	ID               string     `json:"id"`
	ChapterID        string     `json:"chapter_id"`
	Name             string     `json:"name"`
	Description      string     `json:"description"`
	BaseVersion      int        `json:"base_version"`
	BaseTitle        string     `json:"base_title"`
	BaseContent      string     `json:"base_content,omitempty"`
	Title            string     `json:"title"`
	Content          string     `json:"content,omitempty"`
	WordCount        int        `json:"word_count"`
	Version          int        `json:"version"`
	Status           string     `json:"status"`
	MergedAt         *time.Time `json:"merged_at,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
	MainVersion      int        `json:"main_version,omitempty"`
	MainTitle        string     `json:"main_title,omitempty"`
	MainContent      string     `json:"main_content,omitempty"`
	MainChanged      bool       `json:"main_changed"`
	BranchChanged    bool       `json:"branch_changed"`
	HasMergeConflict bool       `json:"has_merge_conflict"`
}

type ChapterBranchCommit struct {
	ID             string    `json:"id"`
	BranchID       string    `json:"branch_id"`
	ParentCommitID *string   `json:"parent_commit_id,omitempty"`
	Version        int       `json:"version"`
	Title          string    `json:"title"`
	Content        string    `json:"content"`
	WordCount      int       `json:"word_count"`
	Message        string    `json:"message"`
	Source         string    `json:"source"`
	CreatedAt      time.Time `json:"created_at"`
}

type CreateChapterBranchRequest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type UpdateChapterBranchRequest struct {
	Title   string `json:"title"`
	Content string `json:"content"`
	Message string `json:"message"`
	Version int    `json:"version"`
}

type RestoreChapterBranchRequest struct {
	CommitID string `json:"commit_id"`
	Version  int    `json:"version"`
}

type MergeChapterBranchRequest struct {
	BranchVersion int    `json:"branch_version"`
	MainVersion   int    `json:"main_version"`
	Strategy      string `json:"strategy"`
}

func (s *ChapterBranchService) List(ctx context.Context, chapterID string) ([]ChapterBranch, error) {
	rows, err := s.db.Query(ctx,
		`SELECT b.id, b.chapter_id, b.name, b.description, b.base_version, b.base_title,
		        b.title, b.word_count, b.version, b.status, b.merged_at, b.created_at, b.updated_at,
		        c.version,
		        (c.version <> b.base_version OR c.title <> b.base_title OR c.content <> b.base_content) AS main_changed,
		        (b.title <> b.base_title OR b.content <> b.base_content) AS branch_changed,
		        ((c.version <> b.base_version OR c.title <> b.base_title OR c.content <> b.base_content)
		          AND (b.title <> b.base_title OR b.content <> b.base_content)
		          AND (c.title <> b.title OR c.content <> b.content)) AS has_merge_conflict
		 FROM chapter_branches b
		 JOIN chapters c ON c.id = b.chapter_id
		 WHERE b.chapter_id = $1
		 ORDER BY CASE b.status WHEN 'open' THEN 0 WHEN 'merging' THEN 1 ELSE 2 END, b.updated_at DESC`,
		chapterID)
	if err != nil {
		return nil, fmt.Errorf("list chapter branches: %w", err)
	}
	defer rows.Close()
	branches := make([]ChapterBranch, 0)
	for rows.Next() {
		var branch ChapterBranch
		if err := rows.Scan(
			&branch.ID, &branch.ChapterID, &branch.Name, &branch.Description,
			&branch.BaseVersion, &branch.BaseTitle, &branch.Title, &branch.WordCount,
			&branch.Version, &branch.Status, &branch.MergedAt, &branch.CreatedAt, &branch.UpdatedAt,
			&branch.MainVersion, &branch.MainChanged, &branch.BranchChanged, &branch.HasMergeConflict,
		); err != nil {
			return nil, err
		}
		branches = append(branches, branch)
	}
	return branches, rows.Err()
}

func (s *ChapterBranchService) Get(ctx context.Context, id string) (*ChapterBranch, error) {
	var branch ChapterBranch
	err := s.db.QueryRow(ctx,
		`SELECT b.id, b.chapter_id, b.name, b.description, b.base_version, b.base_title,
		        b.base_content, b.title, b.content, b.word_count, b.version, b.status,
		        b.merged_at, b.created_at, b.updated_at, c.version, c.title, c.content,
		        (c.version <> b.base_version OR c.title <> b.base_title OR c.content <> b.base_content),
		        (b.title <> b.base_title OR b.content <> b.base_content),
		        ((c.version <> b.base_version OR c.title <> b.base_title OR c.content <> b.base_content)
		          AND (b.title <> b.base_title OR b.content <> b.base_content)
		          AND (c.title <> b.title OR c.content <> b.content))
		 FROM chapter_branches b
		 JOIN chapters c ON c.id = b.chapter_id
		 WHERE b.id = $1`, id).Scan(
		&branch.ID, &branch.ChapterID, &branch.Name, &branch.Description,
		&branch.BaseVersion, &branch.BaseTitle, &branch.BaseContent, &branch.Title,
		&branch.Content, &branch.WordCount, &branch.Version, &branch.Status,
		&branch.MergedAt, &branch.CreatedAt, &branch.UpdatedAt, &branch.MainVersion,
		&branch.MainTitle, &branch.MainContent,
		&branch.MainChanged, &branch.BranchChanged, &branch.HasMergeConflict,
	)
	if errors.Is(err, database.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get chapter branch: %w", err)
	}
	return &branch, nil
}

func (s *ChapterBranchService) Create(
	ctx context.Context,
	chapterID string,
	req CreateChapterBranchRequest,
) (*ChapterBranch, error) {
	name := strings.TrimSpace(req.Name)
	description := strings.TrimSpace(req.Description)
	if name == "" || utf8.RuneCountInString(name) > 100 {
		return nil, invalidChapterBranch("branch name is required and must not exceed 100 characters")
	}
	if utf8.RuneCountInString(description) > 1000 {
		return nil, invalidChapterBranch("branch description must not exceed 1000 characters")
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var title, content string
	var version int
	if err := tx.QueryRow(ctx,
		`SELECT title, content, version FROM chapters WHERE id=$1 FOR UPDATE`, chapterID).
		Scan(&title, &content, &version); err != nil {
		return nil, fmt.Errorf("load chapter for branch: %w", err)
	}
	branchID := uuid.New().String()
	commitID := uuid.New().String()
	wordCount := utf8.RuneCountInString(content)
	var branch ChapterBranch
	if err := tx.QueryRow(ctx,
		`INSERT INTO chapter_branches
		    (id, chapter_id, name, description, base_version, base_title, base_content,
		     title, content, word_count, version, status, created_at, updated_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$6,$7,$8,1,'open',NOW(),NOW())
		 RETURNING id, chapter_id, name, description, base_version, base_title, base_content,
		           title, content, word_count, version, status, merged_at, created_at, updated_at`,
		branchID, chapterID, name, description, version, title, content, wordCount).Scan(
		&branch.ID, &branch.ChapterID, &branch.Name, &branch.Description,
		&branch.BaseVersion, &branch.BaseTitle, &branch.BaseContent, &branch.Title,
		&branch.Content, &branch.WordCount, &branch.Version, &branch.Status,
		&branch.MergedAt, &branch.CreatedAt, &branch.UpdatedAt,
	); err != nil {
		return nil, fmt.Errorf("create chapter branch: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO chapter_branch_commits
		    (id, branch_id, parent_commit_id, version, title, content, word_count, message, source, created_at)
		 VALUES ($1,$2,NULL,1,$3,$4,$5,'create branch','create',NOW())`,
		commitID, branchID, title, content, wordCount); err != nil {
		return nil, fmt.Errorf("create initial branch commit: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	branch.MainVersion = version
	return &branch, nil
}

func (s *ChapterBranchService) Update(
	ctx context.Context,
	id string,
	req UpdateChapterBranchRequest,
) (*ChapterBranch, error) {
	title := strings.TrimSpace(req.Title)
	content := strings.TrimSpace(req.Content)
	message := strings.TrimSpace(req.Message)
	if req.Version <= 0 {
		return nil, workflow.ErrOptimisticLock
	}
	if title == "" || utf8.RuneCountInString(title) > 200 {
		return nil, invalidChapterBranch("branch title is required and must not exceed 200 characters")
	}
	if content == "" || utf8.RuneCountInString(content) > 5_000_000 {
		return nil, invalidChapterBranch("branch content is required and must not exceed 5000000 characters")
	}
	if utf8.RuneCountInString(message) > 500 {
		return nil, invalidChapterBranch("commit message must not exceed 500 characters")
	}
	if message == "" {
		message = "update branch draft"
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	wordCount := utf8.RuneCountInString(content)
	var branch ChapterBranch
	err = tx.QueryRow(ctx,
		`UPDATE chapter_branches
		 SET title=$2, content=$3, word_count=$4, version=version+1, updated_at=NOW()
		 WHERE id=$1 AND version=$5 AND status='open'
		 RETURNING id, chapter_id, name, description, base_version, base_title, base_content,
		           title, content, word_count, version, status, merged_at, created_at, updated_at`,
		id, title, content, wordCount, req.Version).Scan(
		&branch.ID, &branch.ChapterID, &branch.Name, &branch.Description,
		&branch.BaseVersion, &branch.BaseTitle, &branch.BaseContent, &branch.Title,
		&branch.Content, &branch.WordCount, &branch.Version, &branch.Status,
		&branch.MergedAt, &branch.CreatedAt, &branch.UpdatedAt,
	)
	if errors.Is(err, database.ErrNoRows) {
		return nil, branchWriteConflict(ctx, tx, id, req.Version)
	}
	if err != nil {
		return nil, err
	}
	if err := s.insertCommit(ctx, tx, branch, message, "edit"); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &branch, nil
}

func (s *ChapterBranchService) ListCommits(ctx context.Context, branchID string) ([]ChapterBranchCommit, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, branch_id, parent_commit_id, version, title, content, word_count, message, source, created_at
		 FROM chapter_branch_commits WHERE branch_id=$1 ORDER BY version DESC, created_at DESC`, branchID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	commits := make([]ChapterBranchCommit, 0)
	for rows.Next() {
		var commit ChapterBranchCommit
		if err := rows.Scan(&commit.ID, &commit.BranchID, &commit.ParentCommitID, &commit.Version,
			&commit.Title, &commit.Content, &commit.WordCount, &commit.Message, &commit.Source,
			&commit.CreatedAt); err != nil {
			return nil, err
		}
		commits = append(commits, commit)
	}
	return commits, rows.Err()
}

func (s *ChapterBranchService) Restore(
	ctx context.Context,
	id string,
	req RestoreChapterBranchRequest,
) (*ChapterBranch, error) {
	if req.CommitID == "" || req.Version <= 0 {
		return nil, invalidChapterBranch("commit_id and a positive branch version are required")
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var title, content string
	if err := tx.QueryRow(ctx,
		`SELECT title, content FROM chapter_branch_commits WHERE id=$1 AND branch_id=$2`,
		req.CommitID, id).Scan(&title, &content); err != nil {
		return nil, fmt.Errorf("load branch commit: %w", err)
	}
	var branch ChapterBranch
	err = tx.QueryRow(ctx,
		`UPDATE chapter_branches
		 SET title=$2, content=$3, word_count=$4, version=version+1, updated_at=NOW()
		 WHERE id=$1 AND version=$5 AND status='open'
		 RETURNING id, chapter_id, name, description, base_version, base_title, base_content,
		           title, content, word_count, version, status, merged_at, created_at, updated_at`,
		id, title, content, utf8.RuneCountInString(content), req.Version).Scan(
		&branch.ID, &branch.ChapterID, &branch.Name, &branch.Description,
		&branch.BaseVersion, &branch.BaseTitle, &branch.BaseContent, &branch.Title,
		&branch.Content, &branch.WordCount, &branch.Version, &branch.Status,
		&branch.MergedAt, &branch.CreatedAt, &branch.UpdatedAt,
	)
	if errors.Is(err, database.ErrNoRows) {
		return nil, branchWriteConflict(ctx, tx, id, req.Version)
	}
	if err != nil {
		return nil, err
	}
	if err := s.insertCommit(ctx, tx, branch, "restore branch commit "+req.CommitID, "restore"); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &branch, nil
}

func (s *ChapterBranchService) Merge(
	ctx context.Context,
	id string,
	req MergeChapterBranchRequest,
) (*models.Chapter, error) {
	if req.BranchVersion <= 0 || req.MainVersion <= 0 {
		return nil, invalidChapterBranch("branch_version and main_version must be positive")
	}
	strategy := strings.ToLower(strings.TrimSpace(req.Strategy))
	if strategy == "" {
		strategy = "auto"
	}
	if strategy != "auto" && strategy != "branch" {
		return nil, invalidChapterBranch("strategy must be auto or branch")
	}
	var chapterID, baseTitle, baseContent, branchTitle, branchContent, mainTitle, mainContent string
	var baseVersion, branchVersion, mainVersion int
	var branchStatus string
	if err := s.db.QueryRow(ctx,
		`SELECT b.chapter_id, b.base_version, b.base_title, b.base_content, b.title, b.content,
		        b.version, b.status, c.version, c.title, c.content
		 FROM chapter_branches b JOIN chapters c ON c.id=b.chapter_id
		 WHERE b.id=$1`, id).Scan(
		&chapterID, &baseVersion, &baseTitle, &baseContent, &branchTitle, &branchContent,
		&branchVersion, &branchStatus, &mainVersion, &mainTitle, &mainContent); err != nil {
		return nil, err
	}
	if branchStatus != "open" {
		return nil, ErrChapterBranchClosed
	}
	if branchVersion != req.BranchVersion {
		return nil, workflow.ErrOptimisticLock
	}
	if mainVersion != req.MainVersion {
		return nil, workflow.ErrOptimisticLock
	}
	mainChanged := mainVersion != baseVersion || mainTitle != baseTitle || mainContent != baseContent
	branchChanged := branchTitle != baseTitle || branchContent != baseContent
	if strategy == "auto" && mainChanged && branchChanged && (mainTitle != branchTitle || mainContent != branchContent) {
		return nil, ErrChapterBranchConflict
	}
	// A branch with no delta must never roll the main chapter back to its base.
	// Completing the branch and checking the exact main snapshot in one statement
	// also prevents a concurrent main edit from being mislabeled as merged.
	if !branchChanged || (mainTitle == branchTitle && mainContent == branchContent) {
		completed, err := s.db.Exec(ctx,
			`UPDATE chapter_branches SET status='merged', merged_at=NOW(), updated_at=NOW()
			 WHERE id=$1 AND version=$2 AND status='open'
			   AND EXISTS (
			     SELECT 1 FROM chapters
			     WHERE id=chapter_branches.chapter_id AND version=$3 AND title=$4 AND content=$5
			   )`, id, req.BranchVersion, req.MainVersion, mainTitle, mainContent)
		if err != nil {
			return nil, err
		}
		if completed.RowsAffected() != 1 {
			return nil, classifyChapterBranchMergeConflict(ctx, s.db, id, req.BranchVersion, chapterID, req.MainVersion)
		}
		chapter, err := s.chapters.Get(ctx, chapterID)
		if err != nil {
			return nil, err
		}
		return chapter, nil
	}

	chapter, updateErr := s.chapters.updateManualContentWithFinalizer(
		ctx, chapterID, branchTitle, branchContent, mainVersion,
		func(ctx context.Context, tx *database.Tx, _ *models.Chapter) error {
			completed, err := tx.Exec(ctx,
				`UPDATE chapter_branches SET status='merged', merged_at=NOW(), updated_at=NOW()
				 WHERE id=$1 AND version=$2 AND status='open'`, id, req.BranchVersion)
			if err != nil {
				return err
			}
			if completed.RowsAffected() != 1 {
				return branchWriteConflict(ctx, tx, id, req.BranchVersion)
			}
			return nil
		},
	)
	if updateErr != nil {
		return nil, updateErr
	}
	return chapter, nil
}

func classifyChapterBranchMergeConflict(
	ctx context.Context,
	queryer chapterBranchRowQuerier,
	branchID string,
	expectedBranchVersion int,
	chapterID string,
	expectedMainVersion int,
) error {
	var status string
	var branchVersion int
	if err := queryer.QueryRow(ctx,
		`SELECT status, version FROM chapter_branches WHERE id=$1`, branchID,
	).Scan(&status, &branchVersion); err != nil {
		return err
	}
	if status != "open" {
		return ErrChapterBranchClosed
	}
	if branchVersion != expectedBranchVersion {
		return workflow.ErrOptimisticLock
	}
	var mainVersion int
	if err := queryer.QueryRow(ctx,
		`SELECT version FROM chapters WHERE id=$1`, chapterID,
	).Scan(&mainVersion); err != nil {
		return err
	}
	if mainVersion != expectedMainVersion {
		return workflow.ErrOptimisticLock
	}
	return workflow.ErrOptimisticLock
}

func (s *ChapterBranchService) Archive(ctx context.Context, id string) error {
	tag, err := s.db.Exec(ctx,
		`UPDATE chapter_branches SET status='archived', updated_at=NOW()
			 WHERE id=$1 AND status='open'`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		var status string
		if err := s.db.QueryRow(ctx,
			`SELECT status FROM chapter_branches WHERE id=$1`, id,
		).Scan(&status); err != nil {
			if errors.Is(err, database.ErrNoRows) {
				return database.ErrNoRows
			}
			return err
		}
		return ErrChapterBranchClosed
	}
	return nil
}

func (s *ChapterBranchService) insertCommit(
	ctx context.Context,
	tx *database.Tx,
	branch ChapterBranch,
	message string,
	source string,
) error {
	_, err := tx.Exec(ctx,
		`INSERT INTO chapter_branch_commits
		    (id, branch_id, parent_commit_id, version, title, content, word_count, message, source, created_at)
		 SELECT $1,$2,
		        (SELECT id FROM chapter_branch_commits WHERE branch_id=$2 ORDER BY version DESC, created_at DESC LIMIT 1),
		        $3,$4,$5,$6,$7,$8,NOW()`,
		uuid.New().String(), branch.ID, branch.Version, branch.Title, branch.Content,
		branch.WordCount, message, source)
	if err != nil {
		return fmt.Errorf("create branch commit: %w", err)
	}
	return nil
}

type chapterBranchRowQuerier interface {
	QueryRow(context.Context, string, ...interface{}) *database.Row
}

func branchWriteConflict(ctx context.Context, queryer chapterBranchRowQuerier, id string, expectedVersion int) error {
	var status string
	var version int
	err := queryer.QueryRow(ctx, `SELECT status, version FROM chapter_branches WHERE id=$1`, id).Scan(&status, &version)
	if errors.Is(err, database.ErrNoRows) {
		return database.ErrNoRows
	}
	if err != nil {
		return err
	}
	if status != "open" {
		return ErrChapterBranchClosed
	}
	if version != expectedVersion {
		return workflow.ErrOptimisticLock
	}
	return ErrChapterBranchClosed
}
