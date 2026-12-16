package services

import (
	"regexp"
	"strconv"
	"strings"
)

var numericChapterTitlePrefixPattern = regexp.MustCompile(
	`(?i)^\s*(?:第\s*(?:([0-9]{1,8})|([零〇一二两三四五六七八九十百千万]{1,16}))\s*(?:章节|章|話)|chapter\s+([0-9]{1,8}))(?:\s*[:：\-—]\s*|\s+|$)`,
)

var numericVolumeTitlePrefixPattern = regexp.MustCompile(
	`(?i)^\s*(?:第\s*(?:([0-9]{1,8})|([零〇一二两三四五六七八九十百千万]{1,16}))\s*卷|volume\s+([0-9]{1,8}))(?:\s*[:：\-—]\s*|\s+|$)`,
)

func canonicalVolumeTitle(title string, number int) string {
	name := stripNumberedTitle(title, number, numericVolumeTitlePrefixPattern)
	if name == "" {
		return strings.TrimSpace(title)
	}
	return name
}

// CanonicalChapterTitle removes a redundant numeric chapter prefix only when
// it names the same chapter. It does not strip Chinese-number words such as
// "第七日" or mismatched numbers that may be story-significant.
func CanonicalChapterTitle(title string, chapterNum int) string {
	return stripNumberedTitle(title, chapterNum, numericChapterTitlePrefixPattern)
}

func stripNumberedTitle(title string, chapterNum int, pattern *regexp.Regexp) string {
	title = strings.TrimSpace(title)
	if title == "" || chapterNum <= 0 {
		return title
	}
	match := pattern.FindStringSubmatch(title)
	if len(match) != 4 {
		return title
	}
	numberText := match[1]
	if numberText == "" {
		numberText = match[3]
	}
	number, err := strconv.Atoi(numberText)
	if numberText == "" {
		number, err = parseChineseChapterNumber(match[2])
	}
	if err != nil || number != chapterNum {
		return title
	}
	return strings.TrimSpace(strings.TrimPrefix(title, match[0]))
}

func parseChineseChapterNumber(value string) (int, error) {
	digits := map[rune]int{
		'零': 0, '〇': 0, '一': 1, '二': 2, '两': 2, '三': 3,
		'四': 4, '五': 5, '六': 6, '七': 7, '八': 8, '九': 9,
	}
	units := map[rune]int{'十': 10, '百': 100, '千': 1000, '万': 10000}
	total, section, number := 0, 0, 0
	for _, char := range strings.TrimSpace(value) {
		if digit, ok := digits[char]; ok {
			number = digit
			continue
		}
		unit, ok := units[char]
		if !ok {
			return 0, strconv.ErrSyntax
		}
		if unit == 10000 {
			section += number
			if section == 0 {
				section = 1
			}
			total += section * unit
			section, number = 0, 0
			continue
		}
		if number == 0 {
			number = 1
		}
		section += number * unit
		number = 0
	}
	result := total + section + number
	if result <= 0 {
		return 0, strconv.ErrSyntax
	}
	return result, nil
}

func CanonicalChapterOutlineTitle(title string, chapterNum int) string {
	return CanonicalChapterTitle(title, chapterNum)
}

func untitledChapterTitle(language string) string {
	switch normalizeQualityLanguage(language) {
	case "en-US":
		return "Untitled"
	case "ja-JP":
		return "無題"
	default:
		return "未命名"
	}
}
