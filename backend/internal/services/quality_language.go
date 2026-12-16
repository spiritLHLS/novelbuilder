package services

import (
	"context"
	"fmt"
	"strings"

	"github.com/novelbuilder/backend/internal/database"
)

func loadProjectWritingLanguage(ctx context.Context, db *database.DB, projectID string) (string, error) {
	var language string
	if err := db.QueryRow(ctx,
		"SELECT COALESCE(language,'zh-CN') FROM projects WHERE id=$1", projectID,
	).Scan(&language); err != nil {
		return "", fmt.Errorf("load project language: %w", err)
	}
	return normalizeQualityLanguage(language), nil
}

func normalizeQualityLanguage(language string) string {
	switch strings.ToLower(strings.TrimSpace(language)) {
	case "en", "en-us", "en_us", "english":
		return "en-US"
	case "ja", "ja-jp", "ja_jp", "japanese", "日本語", "日语":
		return "ja-JP"
	default:
		return "zh-CN"
	}
}

func qualityLanguageName(language string) string {
	switch normalizeQualityLanguage(language) {
	case "en-US":
		return "英语"
	case "ja-JP":
		return "日语"
	default:
		return "简体中文"
	}
}

func isChineseQualityLanguage(language string) bool {
	return normalizeQualityLanguage(language) == "zh-CN"
}

func qualityLanguageContract(language string) string {
	return writingLanguageInstruction(normalizeQualityLanguage(language)) +
		" 审稿标准必须服从该语言的自然句法、段落习惯、对白标点与连载小说语境；" +
		"不得把另一种语言的词法习惯或固定短语当作本项目的缺陷证据。"
}

func qualityReviewPreamble(language string) string {
	return fmt.Sprintf("审查对象是%s小说。%s\n\n",
		qualityLanguageName(language), qualityLanguageContract(language))
}

func qualityLexicalFingerprintRule(language string) string {
	if isChineseQualityLanguage(language) {
		return "检查中文网文词法指纹：\"看了一眼/心跳漏了一拍/眼眶红了\"、\"一股XXX涌上心头\"、\"嘴角勾起一抹弧度\"等是否形成跨段重复模板；单次出现不能直接定性。"
	}
	return "不要套用中文词法指纹或中文固定短语；只审查目标语言中有正文引文支撑、跨段重复并实际破坏阅读体验的模板。"
}

func (s *QualityService) loadQualityProjectLanguage(ctx context.Context, projectID string) (string, error) {
	var language string
	if err := s.db.QueryRow(ctx,
		"SELECT COALESCE(language,'zh-CN') FROM projects WHERE id=$1", projectID,
	).Scan(&language); err != nil {
		return "", fmt.Errorf("load project language for quality review: %w", err)
	}
	return normalizeQualityLanguage(language), nil
}

func firstQualityLanguage(languages []string) string {
	if len(languages) == 0 {
		return "zh-CN"
	}
	return normalizeQualityLanguage(languages[0])
}
