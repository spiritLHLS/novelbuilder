package services

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/gateway"
	"go.uber.org/zap"
)

// RadarService uses LLM to analyze genre trends and produce recommendations.
type RadarService struct {
	db        *database.DB
	aiGateway *gateway.AIGateway
	logger    *zap.Logger
}

func NewRadarService(db *database.DB, aiGateway *gateway.AIGateway, logger *zap.Logger) *RadarService {
	return &RadarService{db: db, aiGateway: aiGateway, logger: logger}
}

type RadarScanRequest struct {
	Genre         string `json:"genre"`
	Platform      string `json:"platform"`       // general / qidian / tomato / jjwxc / wattpad
	Focus         string `json:"focus"`          // optional user instruction
	SourceContext string `json:"source_context"` // pasted ranking, platform, or reader evidence
}

type RadarScanResult struct {
	ID        string          `json:"id"`
	ProjectID *string         `json:"project_id"`
	Genre     string          `json:"genre"`
	Platform  string          `json:"platform"`
	Result    json.RawMessage `json:"result"`
	CreatedAt time.Time       `json:"created_at"`
}

// Trend is an individual hot trend item inside the result payload.
type Trend struct {
	Title       string   `json:"title"`
	Score       float64  `json:"score"` // 0-1 popularity estimate
	Keywords    []string `json:"keywords"`
	Description string   `json:"description"`
}

// RadarResult is the structured payload stored in radar_scan_results.result.
type RadarResult struct {
	EvidenceLevel    string   `json:"evidence_level"`
	EvidenceNote     string   `json:"evidence_note"`
	AnalysisFocus    string   `json:"analysis_focus,omitempty"`
	SourceSummary    string   `json:"source_summary,omitempty"`
	Trends           []Trend  `json:"trends"`
	ReaderPainPoints []string `json:"reader_pain_points"`
	StyleGuide       string   `json:"style_guide"`
	OpportunityNote  string   `json:"opportunity_note"`
	AvoidPatterns    []string `json:"avoid_patterns"`
	PromptDirections []string `json:"prompt_directions"`
}

func (s *RadarService) Scan(ctx context.Context, projectID *string, req RadarScanRequest) (*RadarScanResult, error) {
	if projectID != nil && strings.TrimSpace(*projectID) != "" {
		var err error
		ctx, _, err = EnsureProjectGenerationSettings(ctx, s.db, *projectID)
		if err != nil {
			return nil, fmt.Errorf("load project generation settings: %w", err)
		}
	}
	req.Genre = strings.TrimSpace(req.Genre)
	req.Platform = strings.TrimSpace(req.Platform)
	req.Focus = strings.TrimSpace(req.Focus)
	req.SourceContext = strings.TrimSpace(req.SourceContext)
	if len([]rune(req.Genre)) > 50 || len([]rune(req.Platform)) > 100 || len([]rune(req.Focus)) > 1000 {
		return nil, fmt.Errorf("genre, platform, or focus exceeds its length limit")
	}
	if len([]rune(req.SourceContext)) > 50000 {
		return nil, fmt.Errorf("source_context exceeds 50000 characters")
	}
	chatProjectID := ""
	if projectID != nil {
		chatProjectID = *projectID
	}
	platform := req.Platform
	if platform == "" {
		platform = "general"
	}
	genre := req.Genre
	if projectID != nil && genre == "" {
		if err := s.db.QueryRow(ctx,
			`SELECT COALESCE(genre, '') FROM projects WHERE id=$1`, *projectID,
		).Scan(&genre); err != nil {
			return nil, fmt.Errorf("load radar project genre: %w", err)
		}
	}
	if genre == "" {
		genre = "未指定"
	}

	evidenceInstruction := `用户没有提供实时榜单或平台证据。只能根据通用类型知识提出待验证假设，禁止使用“当前榜单显示”“近期数据表明”等措辞，不得虚构排名、书名、数值或平台政策。`
	evidenceBlock := "（无外部证据）"
	evidenceLevel := "model_hypothesis"
	evidenceNote := "未提供榜单或平台证据；以下内容是模型假设，使用前需人工核验。"
	if req.SourceContext != "" {
		evidenceInstruction = `用户提供了榜单、平台或读者材料。结论必须能回溯到材料；材料未覆盖的内容标记为推断，不得补造排名、书名、数值或平台政策。`
		evidenceBlock = req.SourceContext
		evidenceLevel = "provided_source"
		evidenceNote = "分析基于本次提交的榜单或平台材料；材料之外的结论仍需人工核验。"
	}

	prompt := fmt.Sprintf(`分析 %s 类型在 %s 平台的创作方向。

证据规则：%s

用户提供的证据：
%s

分析重点：%s

输出严格 JSON，不要输出 Markdown 代码块，格式如下：

{
	"source_summary":"用一句话概括证据范围；无证据时说明为模型假设",
  "trends": [
    {"title":"...","score":0.9,"keywords":["..."],"description":"..."}
  ],
  "reader_pain_points": ["..."],
  "style_guide": "...",
  "opportunity_note": "...",
	"avoid_patterns": ["..."],
	"prompt_directions": ["可直接转写为项目提示词、但不包含虚构事实的方向"]
}

要求：
- trends 输出 3 至 10 条，score 为 0 到 1 的相对优先级并按降序排列
- 每条结论要具体、可执行，不引用不存在的作品或数据
- reader_pain_points 与 avoid_patterns 各不超过 10 条
- prompt_directions 输出 3 至 8 条，不得把市场假设写成项目既定事实`,
		genre, platform, evidenceInstruction, evidenceBlock, req.Focus)

	raw, err := s.aiGateway.Chat(ctx, gateway.ChatRequest{
		Task:      "radar_scan",
		ProjectID: chatProjectID,
		AgentType: "radar",
		Messages: []gateway.ChatMessage{
			{Role: "system", Content: "你是小说市场研究助手。严格区分用户证据、合理推断和未知信息，只输出符合请求结构的 JSON。"},
			{Role: "user", Content: prompt},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("radar llm: %w", err)
	}
	var rr RadarResult
	rawJSON := extractJSON(raw.Content)
	if err := json.Unmarshal([]byte(rawJSON), &rr); err != nil {
		s.logger.Warn("radar scan returned invalid JSON", zap.Error(err))
		return nil, fmt.Errorf("radar model returned invalid structured data: %w", err)
	}
	rr.EvidenceLevel = evidenceLevel
	rr.EvidenceNote = evidenceNote
	rr.AnalysisFocus = req.Focus
	normalizeRadarResult(&rr)
	if len(rr.Trends) == 0 && rr.OpportunityNote == "" && len(rr.PromptDirections) == 0 {
		return nil, fmt.Errorf("radar model returned an empty analysis")
	}
	resultJSON, err := json.Marshal(rr)
	if err != nil {
		return nil, fmt.Errorf("encode radar result: %w", err)
	}

	id := uuid.New().String()
	var row RadarScanResult
	err = s.db.QueryRow(ctx,
		`INSERT INTO radar_scan_results (id, project_id, genre, platform, result, created_at)
		 VALUES ($1,$2,$3,$4,$5,NOW())
		 RETURNING id, project_id, genre, platform, result, created_at`,
		id, projectID, genre, platform, resultJSON).
		Scan(&row.ID, &row.ProjectID, &row.Genre, &row.Platform, &row.Result, &row.CreatedAt)
	if err != nil {
		return nil, fmt.Errorf("save radar result: %w", err)
	}
	return &row, nil
}

func normalizeRadarResult(result *RadarResult) {
	if len(result.Trends) > 10 {
		result.Trends = result.Trends[:10]
	}
	cleanTrends := result.Trends[:0]
	for _, trend := range result.Trends {
		trend.Title = strings.TrimSpace(trend.Title)
		trend.Description = strings.TrimSpace(trend.Description)
		if trend.Title == "" {
			continue
		}
		if math.IsNaN(trend.Score) || math.IsInf(trend.Score, 0) {
			trend.Score = 0
		}
		if trend.Score < 0 {
			trend.Score = 0
		}
		if trend.Score > 1 {
			trend.Score = 1
		}
		if len(trend.Keywords) > 10 {
			trend.Keywords = trend.Keywords[:10]
		}
		cleanTrends = append(cleanTrends, trend)
	}
	result.Trends = cleanTrends
	result.ReaderPainPoints = cleanRadarList(result.ReaderPainPoints, 10)
	result.AvoidPatterns = cleanRadarList(result.AvoidPatterns, 10)
	result.PromptDirections = cleanRadarList(result.PromptDirections, 8)
	result.StyleGuide = strings.TrimSpace(result.StyleGuide)
	result.OpportunityNote = strings.TrimSpace(result.OpportunityNote)
	result.SourceSummary = strings.TrimSpace(result.SourceSummary)
}

func cleanRadarList(items []string, limit int) []string {
	if len(items) > limit {
		items = items[:limit]
	}
	cleaned := make([]string, 0, len(items))
	seen := map[string]bool{}
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item != "" && !seen[item] {
			seen[item] = true
			cleaned = append(cleaned, item)
		}
	}
	return cleaned
}

// ListRecent returns the last N scan results for a project.
func (s *RadarService) ListRecent(ctx context.Context, projectID *string, limit int) ([]RadarScanResult, error) {
	if limit <= 0 {
		limit = 10
	}
	var (
		queryStr string
		args     []any
	)
	if projectID != nil {
		queryStr = `SELECT id, project_id, genre, platform, result, created_at
		            FROM radar_scan_results
		            WHERE project_id = $1
		            ORDER BY created_at DESC LIMIT $2`
		args = []any{*projectID, limit}
	} else {
		queryStr = `SELECT id, project_id, genre, platform, result, created_at
		            FROM radar_scan_results
		            ORDER BY created_at DESC LIMIT $1`
		args = []any{limit}
	}
	rows, err := s.db.Query(ctx, queryStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RadarScanResult
	for rows.Next() {
		var r RadarScanResult
		if err := rows.Scan(&r.ID, &r.ProjectID, &r.Genre, &r.Platform, &r.Result, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
