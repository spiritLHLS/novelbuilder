package gateway

import "github.com/novelbuilder/backend/internal/models"

// IsLongReasoningModel identifies models whose relay transport needs bounded
// streaming, serialized requests, and reasoning-only recovery. The behavior is
// capability-based even though the older implementation used MiMo names.
func IsLongReasoningModel(model string) bool {
	return models.IsLongReasoningModel(model)
}
