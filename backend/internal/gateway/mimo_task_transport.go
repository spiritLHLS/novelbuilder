package gateway

import "strings"

func mimoTaskUsesStreaming(task string) bool {
	task = strings.ToLower(strings.TrimSpace(task))
	switch task {
	case "foreshadowing_extraction", "summarization":
		return false
	default:
		return true
	}
}

func mimoCreativeProseTask(task string) bool {
	switch strings.ToLower(strings.TrimSpace(task)) {
	case "chapter_generation", "chapter_regeneration", "chapter_segment_generation", "chapter_segment_final":
		return true
	default:
		return false
	}
}
