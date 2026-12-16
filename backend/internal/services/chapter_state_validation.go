package services

import "strings"

type chapterCharacterState struct {
	Name          string `json:"name"`
	SubjectName   string `json:"subject_name"`
	CurrentState  string `json:"current_state"`
	EvidenceQuote string `json:"evidence_quote"`
}

func validatedChapterCharacterStates(
	states []chapterCharacterState,
	allowedNames []string,
	evidence string,
) []chapterCharacterState {
	allowed := make(map[string]string, len(allowedNames))
	for _, name := range allowedNames {
		name = strings.TrimSpace(name)
		if name != "" {
			allowed[strings.ToLower(name)] = name
		}
	}
	validated := make([]chapterCharacterState, 0, len(states))
	seen := make(map[string]struct{}, len(states))
	for _, state := range states {
		name := strings.TrimSpace(state.Name)
		subject := strings.TrimSpace(state.SubjectName)
		current := strings.TrimSpace(state.CurrentState)
		quote := strings.TrimSpace(state.EvidenceQuote)
		canonical, ok := allowed[strings.ToLower(name)]
		key := strings.ToLower(canonical)
		if !ok || subject == "" || !strings.EqualFold(subject, canonical) ||
			current == "" || !strings.HasPrefix(current, canonical) ||
			quote == "" || !strings.Contains(quote, canonical) ||
			!strings.Contains(evidence, quote) {
			continue
		}
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		state.Name = canonical
		state.SubjectName = canonical
		state.CurrentState = current
		state.EvidenceQuote = quote
		validated = append(validated, state)
	}
	return validated
}
