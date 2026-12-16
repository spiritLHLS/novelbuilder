package services

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// ContextBatchPolicy is the shared contract for oversized prose inputs. It
// changes only how evidence is transported through the context window; task,
// model and reasoning effort remain identical for every map and reduce call.
type ContextBatchPolicy struct {
	ChunkRunes   int
	OverlapRunes int
	MaxFanIn     int
}

func normalizedContextBatchPolicy(policy ContextBatchPolicy) ContextBatchPolicy {
	if policy.ChunkRunes <= 0 {
		policy.ChunkRunes = 6_000
	}
	if policy.OverlapRunes < 0 {
		policy.OverlapRunes = 0
	}
	if policy.OverlapRunes >= policy.ChunkRunes/2 {
		policy.OverlapRunes = policy.ChunkRunes / 8
	}
	if policy.MaxFanIn < 2 {
		policy.MaxFanIn = 8
	}
	return policy
}

// splitContextBatches prefers paragraph/sentence boundaries and carries a
// small overlap into the next batch so a reveal or action crossing a boundary
// is not silently lost.
func splitContextBatches(text string, policy ContextBatchPolicy) []string {
	policy = normalizedContextBatchPolicy(policy)
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	runes := []rune(text)
	if len(runes) <= policy.ChunkRunes {
		return []string{text}
	}
	var batches []string
	for start := 0; start < len(runes); {
		end := min(len(runes), start+policy.ChunkRunes)
		if end < len(runes) {
			floor := start + policy.ChunkRunes*2/3
			for cut := end; cut > floor; cut-- {
				if strings.ContainsRune("\n。！？!?；;", runes[cut-1]) {
					end = cut
					break
				}
			}
		}
		batches = append(batches, strings.TrimSpace(string(runes[start:end])))
		if end == len(runes) {
			break
		}
		next := end - policy.OverlapRunes
		if next <= start {
			next = end
		}
		start = next
	}
	return batches
}

// groupContextSummaries creates bounded reduce inputs. Repeated application
// yields a hierarchy for book-sized evidence instead of one unbounded final
// merge request.
func groupContextSummaries(summaries []string, maxFanIn int) []string {
	if maxFanIn < 2 {
		maxFanIn = 8
	}
	groups := make([]string, 0, (len(summaries)+maxFanIn-1)/maxFanIn)
	for start := 0; start < len(summaries); start += maxFanIn {
		end := min(len(summaries), start+maxFanIn)
		var sb strings.Builder
		for i, summary := range summaries[start:end] {
			if strings.TrimSpace(summary) == "" {
				continue
			}
			fmt.Fprintf(&sb, "【分块%d】\n%s\n", start+i+1, strings.TrimSpace(summary))
		}
		if value := strings.TrimSpace(sb.String()); value != "" {
			groups = append(groups, value)
		}
	}
	return groups
}

func deterministicBatchDigest(text string, limit int) string {
	text = strings.TrimSpace(text)
	if limit <= 0 || utf8.RuneCountInString(text) <= limit {
		return text
	}
	runes := []rune(text)
	head := limit * 2 / 3
	tail := limit - head
	return strings.TrimSpace(string(runes[:head])) + "……【中段待模型归纳】……" + strings.TrimSpace(string(runes[len(runes)-tail:]))
}
