package gateway

import (
	"context"
	"strings"

	"github.com/novelbuilder/backend/internal/models"
)

type TaskRuntimePolicy struct {
	MaxTokens       int
	ReasoningEffort string
}

type taskRuntimePoliciesContextKey struct{}

const runtimeContextInputTokenReserve = 1_024

func WithTaskRuntimePolicies(ctx context.Context, policies map[string]TaskRuntimePolicy) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(policies) == 0 {
		return ctx
	}
	copyOfPolicies := make(map[string]TaskRuntimePolicy, len(policies))
	for task, policy := range policies {
		task = strings.ToLower(strings.TrimSpace(task))
		if task != "" {
			copyOfPolicies[task] = policy
		}
	}
	return context.WithValue(ctx, taskRuntimePoliciesContextKey{}, copyOfPolicies)
}

func applyTaskRuntimePolicy(ctx context.Context, resolved resolvedModel) resolvedModel {
	if ctx != nil {
		policies, _ := ctx.Value(taskRuntimePoliciesContextKey{}).(map[string]TaskRuntimePolicy)
		policy, ok := policies[strings.ToLower(strings.TrimSpace(resolved.Task))]
		if ok {
			if policy.MaxTokens > 0 {
				resolved.MaxTokens = policy.MaxTokens
				resolved.OmitMaxTokens = false
			} else {
				resolved.OmitMaxTokens = true
			}
			switch effort := strings.ToLower(strings.TrimSpace(policy.ReasoningEffort)); effort {
			case "", "inherit":
				// A task policy must not silently erase the profile's configured
				// reasoning level. This is the default for new projects.
			case "auto":
				resolved.ReasoningEffort = ""
				resolved.ReasoningDisabled = false
			case "none":
				resolved.ReasoningEffort = ""
				resolved.ReasoningDisabled = true
			case "low", "medium", "high", "xhigh", "max":
				resolved.ReasoningEffort = models.EffectiveReasoningEffort(resolved.ModelID, effort)
				resolved.ReasoningDisabled = false
			}
		}
	}
	if resolved.ContextWindow > runtimeContextInputTokenReserve {
		maxCompletionTokens := resolved.ContextWindow - runtimeContextInputTokenReserve
		if resolved.MaxTokens > maxCompletionTokens {
			resolved.MaxTokens = maxCompletionTokens
		}
	}
	return resolved
}
