package services

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/novelbuilder/backend/internal/database"
	"go.uber.org/zap"
)

// ExportService builds plain-text and Markdown exports of an entire project.
type ExportService struct {
	db     *database.DB
	logger *zap.Logger
}

type NovelExportScope string

const (
	NovelExportScopeFinal   NovelExportScope = "final"
	NovelExportScopeWorking NovelExportScope = "working"
)

var ErrInvalidNovelExportScope = errors.New("invalid novel export scope")
var ErrNovelExportNeedsRecheck = errors.New("final export contains stale chapter review evidence")

func ParseNovelExportScope(raw string) (NovelExportScope, error) {
	scope := NovelExportScope(strings.ToLower(strings.TrimSpace(raw)))
	if scope == "" {
		return NovelExportScopeFinal, nil
	}
	switch scope {
	case NovelExportScopeFinal, NovelExportScopeWorking:
		return scope, nil
	default:
		return "", fmt.Errorf("%w: scope must be final or working", ErrInvalidNovelExportScope)
	}
}

func NewExportService(db *database.DB, logger *zap.Logger) *ExportService {
	return &ExportService{db: db, logger: logger}
}

// ExportTXT returns the full novel as a UTF-8 plain-text byte slice.
// Only approved chapters with completed canonical-state settlement are
// included, sorted by chapter_num.
func (s *ExportService) ExportTXT(ctx context.Context, projectID string) ([]byte, error) {
	return s.ExportTXTWithScope(ctx, projectID, NovelExportScopeFinal)
}

func (s *ExportService) ExportTXTWithScope(ctx context.Context, projectID string, scope NovelExportScope) ([]byte, error) {
	// Fetch project metadata
	var title, genre string
	if err := s.db.QueryRow(ctx,
		`SELECT title, genre FROM projects WHERE id = $1`, projectID).Scan(&title, &genre); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, ErrProjectNotFound
		}
		return nil, fmt.Errorf("load export project: %w", err)
	}

	chapters, err := s.loadChaptersForExport(ctx, projectID, scope)
	if err != nil {
		return nil, err
	}

	var sb strings.Builder
	sb.WriteString(title)
	sb.WriteString("\n")
	sb.WriteString(strings.Repeat("=", utf8.RuneCountInString(title)))
	sb.WriteString("\n")
	if genre != "" {
		sb.WriteString("类型：")
		sb.WriteString(genre)
		sb.WriteString("\n")
	}
	if scope == NovelExportScopeWorking {
		sb.WriteString(fmt.Sprintf("工作稿：共 %d 章（包含尚未审核或尚未完成结算的内容）\n\n", len(chapters)))
	} else {
		sb.WriteString(fmt.Sprintf("共 %d 章\n\n", len(chapters)))
	}

	for _, ch := range chapters {
		sb.WriteString(ch.displayTitle())
		sb.WriteString("\n")
		sb.WriteString(strings.Repeat("-", 40))
		sb.WriteString("\n")
		sb.WriteString(ch.content)
		sb.WriteString("\n\n")
	}

	return []byte(sb.String()), nil
}

// ExportMarkdown returns the full novel as a Markdown byte slice.
func (s *ExportService) ExportMarkdown(ctx context.Context, projectID string) ([]byte, error) {
	return s.ExportMarkdownWithScope(ctx, projectID, NovelExportScopeFinal)
}

func (s *ExportService) ExportMarkdownWithScope(ctx context.Context, projectID string, scope NovelExportScope) ([]byte, error) {
	var title, genre string
	if err := s.db.QueryRow(ctx,
		`SELECT title, genre FROM projects WHERE id = $1`, projectID).Scan(&title, &genre); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, ErrProjectNotFound
		}
		return nil, fmt.Errorf("load export project: %w", err)
	}

	chapters, err := s.loadChaptersForExport(ctx, projectID, scope)
	if err != nil {
		return nil, err
	}

	var sb strings.Builder
	sb.WriteString("# ")
	sb.WriteString(title)
	sb.WriteString("\n\n")
	if genre != "" {
		sb.WriteString("> 类型：")
		sb.WriteString(genre)
		sb.WriteString("\n\n")
	}
	if scope == NovelExportScopeWorking {
		sb.WriteString(fmt.Sprintf("> 工作稿：共 **%d** 章，包含尚未审核或尚未完成结算的内容。\n\n---\n\n", len(chapters)))
	} else {
		sb.WriteString(fmt.Sprintf("共 **%d** 章\n\n---\n\n", len(chapters)))
	}

	for _, ch := range chapters {
		sb.WriteString("## ")
		sb.WriteString(ch.displayTitle())
		sb.WriteString("\n\n")
		// Wrap paragraphs: each non-empty line becomes a paragraph
		for _, line := range strings.Split(ch.content, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" {
				sb.WriteString(trimmed)
				sb.WriteString("\n\n")
			}
		}
	}

	return []byte(sb.String()), nil
}

type chapterExportRow struct {
	num     int
	title   string
	content string
}

var existingChapterHeadingRE = regexp.MustCompile(`(?i)^(第[0-9零〇一二两三四五六七八九十百千万]+[章节回]|chapter\s+[0-9]+\b)`)

func (ch chapterExportRow) displayTitle() string {
	title := strings.TrimSpace(ch.title)
	if title == "" {
		return fmt.Sprintf("第%d章", ch.num)
	}
	if existingChapterHeadingRE.MatchString(title) {
		return title
	}
	return fmt.Sprintf("第%d章　%s", ch.num, title)
}

func (s *ExportService) loadApprovedChapters(ctx context.Context, projectID string) ([]chapterExportRow, error) {
	return s.loadChaptersForExport(ctx, projectID, NovelExportScopeFinal)
}

func (s *ExportService) loadChaptersForExport(ctx context.Context, projectID string, scope NovelExportScope) ([]chapterExportRow, error) {
	if scope != NovelExportScopeFinal && scope != NovelExportScopeWorking {
		return nil, fmt.Errorf("%w: scope must be final or working", ErrInvalidNovelExportScope)
	}
	where := "chapter.status = 'approved' AND chapter.post_process_status = 'completed'"
	if scope == NovelExportScopeWorking {
		where = "chapter.content IS NOT NULL AND TRIM(chapter.content) <> ''"
	}
	rows, err := s.db.Query(ctx,
		`SELECT chapter.chapter_num, chapter.title, chapter.content, chapter.version,
		        COALESCE(chapter.quality_report, '{}'), `+shortReviewEvidenceMinimumRevisionSQL("chapter")+`
		 FROM chapters chapter
		 WHERE chapter.project_id = $1 AND `+where+`
		 ORDER BY chapter.chapter_num`,
		projectID)
	if err != nil {
		return nil, fmt.Errorf("load chapters: %w", err)
	}
	defer rows.Close()

	var chapters []chapterExportRow
	for rows.Next() {
		var ch chapterExportRow
		var version int
		var revision int64
		var raw json.RawMessage
		if err := rows.Scan(&ch.num, &ch.title, &ch.content, &version, rawJSONScanner{dst: &raw}, &revision); err != nil {
			return nil, err
		}
		if scope == NovelExportScopeFinal {
			if !chapterReviewAllowsPublication(raw, version, revision) {
				return nil, fmt.Errorf("%w: chapter %d must be reviewed again; a working export remains available", ErrNovelExportNeedsRecheck, ch.num)
			}
		}
		chapters = append(chapters, ch)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("load chapters rows: %w", err)
	}
	if len(chapters) == 0 {
		s.logger.Warn("no chapters found for export", zap.String("project_id", projectID), zap.String("scope", string(scope)))
	}
	return chapters, nil
}

// ExportEPUB returns the full novel as a valid EPUB 3 byte slice.
// Each approved chapter becomes a separate XHTML document inside the archive.
func (s *ExportService) ExportEPUB(ctx context.Context, projectID string) ([]byte, error) {
	return s.ExportEPUBWithScope(ctx, projectID, NovelExportScopeFinal)
}

func (s *ExportService) ExportEPUBWithScope(ctx context.Context, projectID string, scope NovelExportScope) ([]byte, error) {
	var title, genre, language string
	if err := s.db.QueryRow(ctx,
		`SELECT title, COALESCE(genre,''), COALESCE(language,'zh-CN') FROM projects WHERE id = $1`, projectID).Scan(&title, &genre, &language); err != nil {
		if errors.Is(err, database.ErrNoRows) {
			return nil, ErrProjectNotFound
		}
		return nil, fmt.Errorf("load export project: %w", err)
	}
	epubLanguage := "zh"
	normalizedLanguage := strings.ToLower(language)
	if strings.HasPrefix(normalizedLanguage, "en") {
		epubLanguage = "en"
	} else if strings.HasPrefix(normalizedLanguage, "ja") {
		epubLanguage = "ja"
	}

	chapters, err := s.loadChaptersForExport(ctx, projectID, scope)
	if err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	// 1. mimetype (must be first, uncompressed)
	mw, err := zw.CreateHeader(&zip.FileHeader{Name: "mimetype", Method: zip.Store})
	if err != nil {
		return nil, err
	}
	if _, err := mw.Write([]byte("application/epub+zip")); err != nil {
		return nil, fmt.Errorf("write EPUB mimetype: %w", err)
	}

	// 2. META-INF/container.xml
	cw, err := zw.Create("META-INF/container.xml")
	if err != nil {
		return nil, fmt.Errorf("create EPUB container: %w", err)
	}
	if _, err := cw.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>`)); err != nil {
		return nil, fmt.Errorf("write EPUB container: %w", err)
	}

	// 3. OEBPS/content.opf
	var manifestItems, spineItems strings.Builder
	manifestItems.WriteString(`    <item id="nav" href="nav.xhtml" media-type="application/xhtml+xml" properties="nav"/>` + "\n")
	for _, ch := range chapters {
		id := fmt.Sprintf("ch%d", ch.num)
		href := fmt.Sprintf("chapter_%d.xhtml", ch.num)
		manifestItems.WriteString(fmt.Sprintf(`    <item id=%q href=%q media-type="application/xhtml+xml"/>`, id, href) + "\n")
		spineItems.WriteString(fmt.Sprintf(`    <itemref idref=%q/>`, id) + "\n")
	}

	epubTitle := title
	if scope == NovelExportScopeWorking {
		epubTitle += "（工作稿）"
	}
	opf := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<package version="3.0" xmlns="http://www.idpf.org/2007/opf" unique-identifier="uid">
  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
    <dc:title>%s</dc:title>
    <dc:language>%s</dc:language>
    <dc:identifier id="uid">urn:uuid:%s</dc:identifier>
    <meta property="dcterms:modified">%s</meta>
    %s
  </metadata>
  <manifest>
%s  </manifest>
  <spine>
    <itemref idref="nav"/>
%s  </spine>
</package>`,
		html.EscapeString(epubTitle),
		epubLanguage,
		projectID,
		time.Now().UTC().Format("2006-01-02T15:04:05Z"),
		func() string {
			if genre != "" {
				return fmt.Sprintf(`<dc:subject>%s</dc:subject>`, html.EscapeString(genre))
			}
			return ""
		}(),
		manifestItems.String(),
		spineItems.String(),
	)
	ow, err := zw.Create("OEBPS/content.opf")
	if err != nil {
		return nil, fmt.Errorf("create EPUB package: %w", err)
	}
	if _, err := ow.Write([]byte(opf)); err != nil {
		return nil, fmt.Errorf("write EPUB package: %w", err)
	}

	// 4. OEBPS/nav.xhtml (navigation document)
	var navItems strings.Builder
	for _, ch := range chapters {
		navItems.WriteString(fmt.Sprintf(
			`      <li><a href="chapter_%d.xhtml">%s</a></li>`+"\n",
			ch.num, html.EscapeString(ch.displayTitle())))
	}
	nav := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE html>
<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops">
<head><meta charset="UTF-8"/><title>目录</title></head>
<body>
  <nav epub:type="toc" id="toc">
    <h1>目录</h1>
    <ol>
%s    </ol>
  </nav>
</body>
</html>`, navItems.String())
	nw, err := zw.Create("OEBPS/nav.xhtml")
	if err != nil {
		return nil, fmt.Errorf("create EPUB navigation: %w", err)
	}
	if _, err := nw.Write([]byte(nav)); err != nil {
		return nil, fmt.Errorf("write EPUB navigation: %w", err)
	}

	// 5. One XHTML per chapter
	for _, ch := range chapters {
		chapterTitle := ch.displayTitle()
		var paras strings.Builder
		for _, line := range strings.Split(ch.content, "\n") {
			t := strings.TrimSpace(line)
			if t != "" {
				paras.WriteString(fmt.Sprintf("  <p>%s</p>\n", html.EscapeString(t)))
			}
		}
		chXHTML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE html>
<html xmlns="http://www.w3.org/1999/xhtml">
<head><meta charset="UTF-8"/><title>%s</title></head>
<body>
<h1>%s</h1>
%s</body>
</html>`,
			html.EscapeString(chapterTitle),
			html.EscapeString(chapterTitle),
			paras.String(),
		)
		xw, err := zw.Create(fmt.Sprintf("OEBPS/chapter_%d.xhtml", ch.num))
		if err != nil {
			return nil, fmt.Errorf("create EPUB chapter %d: %w", ch.num, err)
		}
		if _, err := xw.Write([]byte(chXHTML)); err != nil {
			return nil, fmt.Errorf("write EPUB chapter %d: %w", ch.num, err)
		}
	}

	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("zip close: %w", err)
	}
	return buf.Bytes(), nil
}
