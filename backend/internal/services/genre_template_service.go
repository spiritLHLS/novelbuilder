package services

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

// GenreTemplateService manages the genre_templates table.
type GenreTemplateService struct {
	db     *database.DB
	logger *zap.Logger
}

const defaultHumanNarrativeRules = "通用叙事契约：关键变化要落在当场的欲望、压力、选择、反应或后果上，但每个场景只呈现真正需要的部分，不把这些栏目逐项写齐，也不把经历写成时间顺序事项清单；情绪由人物欲望、偏见、误判、自我辩解和代价推动，使用动作、判断与关系变化呈现，不要求每个场景套用同一公式；线索和动机保留可验证的异常、矛盾行为或未说完的话，不要立刻把所有逻辑替读者解释清楚；整段交流应服务人物关系、选择、信息差或现场节奏，单句可以回避、失误或只保留人物质感，避免连续提问—回答—解释，并保持说话者可辨；同一动作或视角中的短句自然合并，不要逐句单独成段；删掉已被具体动作证明的重复解释，尤其避免‘没有X，也没有Y’、‘不是X，也不是Y’的整齐否定。"

func NewGenreTemplateService(db *database.DB, logger *zap.Logger) *GenreTemplateService {
	return &GenreTemplateService{db: db, logger: logger}
}

func (s *GenreTemplateService) EnsureDefaults(ctx context.Context) error {
	defaults := []models.UpsertGenreTemplateRequest{
		{
			RulesContent:        "世界观、力量体系、代价与成长阶段必须自洽；战斗描写要体现规则而非单纯数值碾压。",
			LanguageConstraints: "用语宏大但保持可读；人名、地名、功法名保持同一体系。",
			RhythmRules:         "铺垫段落可舒展，冲突时句法随动作压力收紧但不固定使用短句；每章至少有清晰信息增量。",
		},
		{
			RulesContent:        "人物关系、职业、金钱和城市生活逻辑要贴近现实；爽点需要可验证的动机和代价。",
			LanguageConstraints: "对话贴近当代中文语境，生活细节多样，不默认咖啡、排骨、日料等模板物件。",
			RhythmRules:         "行动、心理和必要对白随场景目的变化，章节中段推进选择，结尾保留具体悬念。",
		},
		{
			RulesContent:        "技术设定、资源约束、组织结构和风险后果保持一致，不用万能科技解决冲突。",
			LanguageConstraints: "术语准确并少量重复巩固，避免把解释写成百科条目。",
			RhythmRules:         "概念解释后必须进入行动或冲突，避免连续静态说明。",
		},
		{
			RulesContent:        "官职、礼仪、地理、战争和制度要符合所设时代；架空改动要提前给出规则。",
			LanguageConstraints: "称谓和口吻统一，慎用明显现代词汇。",
			RhythmRules:         "政治/战争段落压缩信息密度，日常段落服务人物选择。",
		},
		{
			RulesContent:        "线索、误导、证据和揭示顺序必须可回溯，不能靠临时新增设定解谜。",
			LanguageConstraints: "描述克制，避免直接替读者下结论。",
			RhythmRules:         "每章至少推进一个线索状态：出现、反证、变形或回收。",
		},
		{
			RulesContent:        "亲密关系推进必须依赖具体互动和选择，不靠误会模板或情绪突变。",
			LanguageConstraints: "情绪表达要具体，少用泛化心跳、眼眶、沉默模板。",
			RhythmRules:         "关系推进必须改变人物下一步选择；结尾可落在行动、关系、后果或未说出口的信息上，避免连续重复同一形式。",
		},
		{
			RulesContent:        "修行体系、因果、门派秩序与长生代价保持一致；境界提升必须由资源、悟道或行动支撑。",
			LanguageConstraints: "保持古意但不堆砌生僻词，法宝、术法、道号和称谓使用同一命名体系。",
			RhythmRules:         "悟道与历练交替，静态修炼后必须进入选择、风险或关系变化。",
		},
		{
			RulesContent:        "种族、宗教、地理、魔法代价和政治势力必须自洽；文化差异要落实到行动与制度。",
			LanguageConstraints: "专名翻译和称谓保持一致，避免无意义的欧式长名与中文网络梗混用。",
			RhythmRules:         "探索、冲突和世界信息交错推进，每次设定揭示都要改变角色决策。",
		},
		{
			RulesContent:        "武学上限、门派传承、江湖规矩与朝廷关系保持稳定；胜负由能力、情报和选择共同决定。",
			LanguageConstraints: "动作清晰克制，招式名服务辨识度，不用连续形容词替代交手过程。",
			RhythmRules:         "交手前建立目的和风险，交手后必须留下伤势、声望、关系或局势后果。",
		},
		{
			RulesContent:        "先明确题材的核心因果、能力边界和读者承诺；任何新设定都必须与已确认事实兼容。",
			LanguageConstraints: "语言风格服从项目写作语言与人工风格要求，专名和叙述人称始终一致。",
			RhythmRules:         "每章提供可识别的信息、行动或关系增量，避免重复解释和无结果场景。",
		},
	}
	genres := []string{"玄幻", "都市", "科幻", "历史", "悬疑", "言情", "仙侠", "西幻", "武侠", "其他"}
	batch := &database.Batch{}
	for i, genre := range genres {
		req := defaults[i]
		req.RulesContent = req.RulesContent + "\n\n" + defaultHumanNarrativeRules
		batch.Queue(
			`INSERT INTO genre_templates (id, genre, rules_content, language_constraints, rhythm_rules, audit_dimensions_extra, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, $5, '{}'::jsonb, NOW(), NOW())
			 ON CONFLICT (genre) DO NOTHING`,
			uuid.New().String(), genre, req.RulesContent, req.LanguageConstraints, req.RhythmRules,
		)
	}
	br := s.db.SendBatch(ctx, batch)
	defer br.Close()
	for i := 0; i < batch.Len(); i++ {
		if _, err := br.Exec(); err != nil {
			return err
		}
	}
	return nil
}

func (s *GenreTemplateService) List(ctx context.Context) ([]models.GenreTemplate, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id, genre, rules_content, language_constraints, rhythm_rules, audit_dimensions_extra, created_at, updated_at
		 FROM genre_templates ORDER BY genre`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []models.GenreTemplate
	for rows.Next() {
		var t models.GenreTemplate
		var extraJSON json.RawMessage
		if err := rows.Scan(&t.ID, &t.Genre, &t.RulesContent, &t.LanguageConstraints, &t.RhythmRules,
			rawJSONScanner{dst: &extraJSON}, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		t.AuditDimensionsExtra = extraJSON
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *GenreTemplateService) Get(ctx context.Context, genre string) (*models.GenreTemplate, error) {
	var t models.GenreTemplate
	var extraJSON json.RawMessage
	err := s.db.QueryRow(ctx,
		`SELECT id, genre, rules_content, language_constraints, rhythm_rules, audit_dimensions_extra, created_at, updated_at
		 FROM genre_templates WHERE genre = $1`, genre).
		Scan(&t.ID, &t.Genre, &t.RulesContent, &t.LanguageConstraints, &t.RhythmRules,
			rawJSONScanner{dst: &extraJSON}, &t.CreatedAt, &t.UpdatedAt)
	if err == database.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t.AuditDimensionsExtra = extraJSON
	return &t, nil
}

func (s *GenreTemplateService) Upsert(ctx context.Context, genre string, req models.UpsertGenreTemplateRequest) (*models.GenreTemplate, error) {
	extraJSON := req.AuditDimensionsExtra
	if extraJSON == nil {
		extraJSON = json.RawMessage(`{}`)
	}

	var t models.GenreTemplate
	var rawExtra json.RawMessage
	now := time.Now()
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin genre template upsert: %w", err)
	}
	defer tx.Rollback(ctx)
	err = tx.QueryRow(ctx,
		`INSERT INTO genre_templates (id, genre, rules_content, language_constraints, rhythm_rules, audit_dimensions_extra, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $7)
		 ON CONFLICT (genre) DO UPDATE
		    SET rules_content        = EXCLUDED.rules_content,
		        language_constraints = EXCLUDED.language_constraints,
		        rhythm_rules         = EXCLUDED.rhythm_rules,
		        audit_dimensions_extra = EXCLUDED.audit_dimensions_extra,
		        updated_at           = EXCLUDED.updated_at
		 RETURNING id, genre, rules_content, language_constraints, rhythm_rules, audit_dimensions_extra, created_at, updated_at`,
		uuid.New().String(), genre, req.RulesContent, req.LanguageConstraints, req.RhythmRules, extraJSON, now).
		Scan(&t.ID, &t.Genre, &t.RulesContent, &t.LanguageConstraints, &t.RhythmRules,
			rawJSONScanner{dst: &rawExtra}, &t.CreatedAt, &t.UpdatedAt)
	if err != nil {
		return nil, err
	}
	if err := invalidateGenreNarrativeReviews(ctx, tx, genre); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit genre template upsert: %w", err)
	}
	t.AuditDimensionsExtra = rawExtra
	return &t, nil
}

func (s *GenreTemplateService) Delete(ctx context.Context, genre string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin genre template delete: %w", err)
	}
	defer tx.Rollback(ctx)
	deleted, err := tx.Exec(ctx, `DELETE FROM genre_templates WHERE genre = $1`, genre)
	if err != nil {
		return err
	}
	if deleted.RowsAffected() > 0 {
		if err := invalidateGenreNarrativeReviews(ctx, tx, genre); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit genre template delete: %w", err)
	}
	return nil
}
