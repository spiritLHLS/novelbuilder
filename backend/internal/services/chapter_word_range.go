package services

import "github.com/novelbuilder/backend/internal/models"

const (
	minChapterWords = 500
	maxChapterWords = 20_000
)

// ResolveProjectChapterWordRange fills omitted generation bounds around the
// project's per-chapter target while preserving every explicitly supplied bound.
func ResolveProjectChapterWordRange(projectTarget, requestedMin, requestedMax int) (int, int) {
	if projectTarget <= 0 {
		projectTarget = models.DefaultProjectChapterWords
	}
	if projectTarget < minChapterWords {
		projectTarget = minChapterWords
	}
	if projectTarget > maxChapterWords {
		projectTarget = maxChapterWords
	}

	defaultMin := projectTarget * 2 / 3
	defaultMax := projectTarget*2 - defaultMin
	if defaultMin < minChapterWords {
		defaultMin = minChapterWords
		defaultMax = projectTarget*2 - defaultMin
	}
	if defaultMax > maxChapterWords {
		defaultMax = maxChapterWords
		defaultMin = projectTarget*2 - defaultMax
	}

	wordsMin := requestedMin
	wordsMax := requestedMax
	if wordsMin <= 0 {
		wordsMin = defaultMin
	}
	if wordsMax <= 0 {
		wordsMax = defaultMax
	}

	// A single explicit bound remains authoritative even when it sits outside
	// the project's usual range.
	if requestedMin > 0 && requestedMax <= 0 && wordsMax < requestedMin {
		wordsMax = requestedMin
	}
	if requestedMax > 0 && requestedMin <= 0 && wordsMin > requestedMax {
		wordsMin = requestedMax
	}
	return wordsMin, wordsMax
}
