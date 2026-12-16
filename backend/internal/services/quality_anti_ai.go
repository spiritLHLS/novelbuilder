package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/novelbuilder/backend/internal/models"
	"go.uber.org/zap"
)

func (s *QualityService) reviewAsAntiAIExpert(
	ctx context.Context,
	content, projectID, contract string,
	_ float64,
	languages ...string,
) ([]models.QualityIssue, float64, error) {
	language := firstQualityLanguage(languages)
	systemPrompt := qualityReviewPreamble(language) + `你是一位反AI检测专家，精通各种AI生成文本的检测方法。专注目标语言连载小说的AI痕迹检测。

请从以下维度分析这段文本的AI特征：
1. **重复模板**：库存动作、过渡、环境空镜或修辞骨架是否跨段重复并压过人物与情节
2. **解释过满**：是否按"问题→分析→结论"把线索、动机和异常全部说明，缺少可验证痕迹、信息差和读者推断空间
3. **冗余句法**：具体动作或可感知异常之后是否又穷举它没有什么、不是什么，再用总结句解释同一信息；是否反复使用"没有X，也没有Y""不是X，也不是Y"等成对否定
4. **段落节奏**：是否把大量短句逐句单独成段，或跨场景机械复用同一种句长与停顿；不得用固定长短句比例衡量人味
5. **对话结构**：是否连续提问—回答—解释、说话者难辨、人物声线趋同，或用对白替代叙事和心理因果
6. **情绪可信度**：情绪是否只有标签、库存生理反应或成段自我分析，没有具体触发、人物偏见、内在阻力、自我辩解，以及由此产生的注意偏移、不合算选择或关系后果
7. **细节与修辞功能**：描写、形容、感官和生活细节是否改变判断、关系、风险或行动；是否用"像X，像Y"叠加同义比喻，或全章密集使用"像是/仿佛/犹如"后再用"这意味着/这说明/这很关键/他终于意识到"解释其意义；品牌、食物、单个比喻或负面情绪本身不是AI证据
8. **人物逻辑**：人物是否总能正确理解并完整表达一切，缺少符合性格和知情边界的误判、回避与矛盾行为
9. **目标语言词法指纹**：` + qualityLexicalFingerprintRule(language) + `
10. **章节结尾**：是否用总结、展望或预告式升华收尾，且相邻章节是否重复同一种问句、半句话或动作突断
11. **视角一致性**：按下方视角校准规则检查同一场景内的越界知情，不把正常场景切换误判为泄露
12. **证据定位**：只标出正文中可直接引用、会实际破坏阅读体验的段落
13. **情绪与语句完整性**：是否把人物体验写成"困惑37%、恐惧18%"式心理诊断，或出现语法残缺、词语搭配断裂、只能靠读者补字才能读通的句子；世界观中的必要仪器读数不能仅因量化而判错

评分校准：0-20表示整体自然，仅有零散可疑句；21-40表示少量局部模板；41-60表示多处重复但尚未主导阅读体验；61-80表示至少三类有直接引文、跨段重复且明显破坏沉浸的模式；81-100只用于几乎全章由模板和规整逻辑主导的文本。单个静态姿态、单段专业流程或人物冷静本身不能支撑60分以上。
主观风格问题不得标为critical；硬性拦截由最终AI分数、确定性指纹和一致性规则负责。不存在于正文、仅是假设或“虽未直接出现”的例子不得列入issues。不得建议把原句替换成另一组库存动作，不得为了“人味”强塞形容词、感官、极短句或负面情绪。修改建议优先删除、合并、留白或重写人物因果；禁止把简单俗套替换成更华丽、更长的比喻，因为建议会进入自动重写上下文。

返回格式（必须严格JSON）：
{
  "ai_score": 0-100的数字(越高越像AI),
  "issues": [{"type": "ai_detection", "severity": "critical|warning|info", "location": "第X段第Y句", "message": "具体AI特征描述", "suggestion": "具体改写为XXX"}]
}
issues最多返回8条最重要问题；没有问题时返回空数组。
	只返回JSON。` + "\n\n" + qualityPOVReviewCalibration + "\n\n【本章审查合同】\n" + contract
	respContent, complete, reviewErr := s.requestStructuredQualityReview(
		ctx, projectID, "anti_ai", systemPrompt, content, validateAntiAIReviewResponse,
	)
	if complete {
		result, err := parseAntiAIReview(respContent)
		if err != nil {
			return nil, 0, fmt.Errorf("parse complete anti-AI review: %w", err)
		}
		// AI-style findings are advisory during chapter generation and are
		// resolved sentence by sentence at the volume boundary. A second serial
		// adjudication here cannot change the hard gate, but can double review
		// latency for the chapters most likely to need volume cleanup.
		score := math.Max(0, math.Min(100, result.AIScore))
		return normalizeAntiAIIssues(result.Issues), score, nil
	}
	if respContent == "" && reviewErr != nil {
		return nil, 0, reviewErr
	}
	score, recovered := recoverJSONNumber(respContent, "ai_score")
	if !recovered {
		return nil, 0, fmt.Errorf("parse anti-AI review after role retries: %w", reviewErr)
	}
	issues := []models.QualityIssue{{
		Type:       "review_integrity",
		Severity:   "critical",
		Location:   "全章",
		Message:    "反AI审稿在角色内重试后仍被截断，已保守恢复AI评分",
		Suggestion: "必须重新审稿并复核最高风险段落后才能通过",
	}}
	if s.logger != nil {
		s.logger.Warn("AI detection: recovered score from truncated response",
			zap.Float64("ai_score", score), zap.Int("response_bytes", len(respContent)))
	}
	return issues, math.Max(0, math.Min(100, score)),
		incompleteQualityReviewError("anti-AI reviewer", reviewErr)
}

func normalizeAntiAIIssues(issues []models.QualityIssue) []models.QualityIssue {
	normalized := normalizeQualityIssues(issues, 8)
	for i := range normalized {
		if strings.EqualFold(normalized[i].Type, "review_integrity") {
			continue
		}
		if strings.EqualFold(normalized[i].Severity, "critical") {
			normalized[i].Severity = "warning"
		}
		description := normalized[i].Message + " " + normalized[i].Suggestion
		if strings.Contains(description, "未直接出现") || strings.Contains(description, "并未出现") {
			normalized[i].Severity = "info"
		}
	}
	return normalized
}

type antiAIReviewResult struct {
	AIScore float64
	Issues  []models.QualityIssue
}

func validateAntiAIReviewResponse(raw string) error {
	_, err := parseAntiAIReview(raw)
	return err
}

func parseAntiAIReview(raw string) (antiAIReviewResult, error) {
	var payload struct {
		AIScore *float64               `json:"ai_score"`
		Issues  *[]models.QualityIssue `json:"issues"`
	}
	candidate := extractJSON(raw)
	if err := json.Unmarshal([]byte(candidate), &payload); err != nil {
		return antiAIReviewResult{}, fmt.Errorf("parse anti-AI JSON: %w", err)
	}
	if payload.AIScore == nil || payload.Issues == nil {
		return antiAIReviewResult{}, errors.New("anti-AI review lacks ai_score or issues")
	}
	return antiAIReviewResult{AIScore: *payload.AIScore, Issues: *payload.Issues}, nil
}
