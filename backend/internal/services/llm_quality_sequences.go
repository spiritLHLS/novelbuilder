package services

import (
	"sort"
	"strings"

	"github.com/novelbuilder/backend/internal/models"
)

// ResolveLLMQualitySequences fills only missing quality sequences. Explicit
// policy order is user-owned and is never silently reordered. The derived
// policy is kept in memory for the request, which lets newly added profiles
// enter an automatic sequence without rewriting the user's saved policy.
func ResolveLLMQualitySequences(
	policy models.LLMFailoverPolicy,
	profiles []models.LLMProfile,
) models.LLMFailoverPolicy {
	if len(profiles) == 0 || (len(policy.CreativeProfileOrder) > 0 && len(policy.AdvancedProfileOrder) > 0) {
		return policy
	}

	eligible := make([]models.LLMProfile, 0, len(profiles))
	excluded := profileIDSet(policy.ExcludedProfileIDs)
	for _, profile := range profiles {
		id := strings.TrimSpace(profile.ID)
		if id == "" || !profile.FailoverEnabled {
			continue
		}
		if _, blocked := excluded[id]; blocked {
			continue
		}
		eligible = append(eligible, profile)
	}
	if len(eligible) == 0 {
		return policy
	}

	byID := make(map[string]models.LLMProfile, len(eligible))
	for _, profile := range eligible {
		byID[profile.ID] = profile
	}
	creative := normalizeAvailableQualitySequence(policy.CreativeProfileOrder, byID)
	advanced := normalizeAvailableQualitySequence(policy.AdvancedProfileOrder, byID)
	creativeSet := profileIDSet(creative)
	advancedSet := profileIDSet(advanced)

	if len(advanced) == 0 {
		advanced = deriveAdvancedQualitySequence(eligible, creativeSet, policy)
		advancedSet = profileIDSet(advanced)
	}
	if len(creative) == 0 {
		creative = deriveCreativeQualitySequence(eligible, advancedSet, policy)
		creativeSet = profileIDSet(creative)
	}

	// A single profile cannot be both the preferred and the escalation route:
	// reusing it would make a capability switch look successful while sending
	// the same request to the same model. If no distinct creative candidate is
	// available, leave the sequences empty so the ordinary bounded provider
	// failover remains the truthful behavior.
	if len(creative) == 0 || len(advanced) == 0 {
		if len(policy.CreativeProfileOrder) == 0 {
			policy.CreativeProfileOrder = nil
		}
		if len(policy.AdvancedProfileOrder) == 0 {
			policy.AdvancedProfileOrder = nil
		}
		return policy
	}

	if len(policy.CreativeProfileOrder) == 0 {
		policy.CreativeProfileOrder = creative
	}
	if len(policy.AdvancedProfileOrder) == 0 {
		policy.AdvancedProfileOrder = advanced
	}
	return policy
}

func normalizeAvailableQualitySequence(
	ids []string,
	profiles map[string]models.LLMProfile,
) []string {
	result := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, rawID := range ids {
		id := strings.TrimSpace(rawID)
		if id == "" {
			continue
		}
		if _, exists := profiles[id]; !exists {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		result = append(result, id)
	}
	return result
}

func deriveAdvancedQualitySequence(
	profiles []models.LLMProfile,
	creativeSet map[string]struct{},
	policy models.LLMFailoverPolicy,
) []string {
	advanced := make([]models.LLMProfile, 0, len(profiles))
	for _, profile := range profiles {
		if _, alreadyCreative := creativeSet[profile.ID]; alreadyCreative {
			continue
		}
		if models.IsAdvancedReasoningModel(profile.ModelName) {
			advanced = append(advanced, profile)
		}
	}
	sortQualityProfiles(advanced, policy, false)
	return profileIDs(advanced)
}

func deriveCreativeQualitySequence(
	profiles []models.LLMProfile,
	advancedSet map[string]struct{},
	policy models.LLMFailoverPolicy,
) []string {
	creative := make([]models.LLMProfile, 0, len(profiles))
	for _, profile := range profiles {
		if _, alreadyAdvanced := advancedSet[profile.ID]; alreadyAdvanced {
			continue
		}
		creative = append(creative, profile)
	}
	sortQualityProfiles(creative, policy, true)
	return profileIDs(creative)
}

func sortQualityProfiles(profiles []models.LLMProfile, policy models.LLMFailoverPolicy, writingRankFirst bool) {
	generalOrder := make(map[string]int, len(policy.ProfileOrder))
	for index, id := range policy.ProfileOrder {
		generalOrder[strings.TrimSpace(id)] = index
	}
	sort.SliceStable(profiles, func(i, j int) bool {
		leftOrder, leftOrdered := generalOrder[profiles[i].ID]
		rightOrder, rightOrdered := generalOrder[profiles[j].ID]
		if !writingRankFirst {
			if leftOrdered != rightOrdered {
				return leftOrdered
			}
			if leftOrdered && leftOrder != rightOrder {
				return leftOrder < rightOrder
			}
			leftPriority, rightPriority := profiles[i].FailoverPriority, profiles[j].FailoverPriority
			if leftPriority != rightPriority {
				if leftPriority == 0 {
					return false
				}
				if rightPriority == 0 {
					return true
				}
				return leftPriority < rightPriority
			}
		}
		leftRank, leftKnown := models.CreativeWritingRankingForModel(profiles[i].ModelName)
		rightRank, rightKnown := models.CreativeWritingRankingForModel(profiles[j].ModelName)
		if leftKnown != rightKnown {
			return leftKnown
		}
		if leftKnown {
			leftScore, rightScore := leftRank.NovelStoryScore, rightRank.NovelStoryScore
			if policy.RankingMetric == models.CreativeWritingMetricOverall {
				leftScore, rightScore = leftRank.OverallScore, rightRank.OverallScore
			}
			if leftScore != rightScore {
				return leftScore > rightScore
			}
		}
		if leftOrdered && leftOrder != rightOrder {
			return leftOrder < rightOrder
		}
		leftPriority, rightPriority := profiles[i].FailoverPriority, profiles[j].FailoverPriority
		if leftPriority != rightPriority {
			if leftPriority == 0 {
				return false
			}
			if rightPriority == 0 {
				return true
			}
			return leftPriority < rightPriority
		}
		return profiles[i].CreatedAt.Before(profiles[j].CreatedAt)
	})
}

func profileIDs(profiles []models.LLMProfile) []string {
	result := make([]string, 0, len(profiles))
	for _, profile := range profiles {
		if id := strings.TrimSpace(profile.ID); id != "" {
			result = append(result, id)
		}
	}
	return result
}

func profileIDSet(ids []string) map[string]struct{} {
	result := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			result[id] = struct{}{}
		}
	}
	return result
}
