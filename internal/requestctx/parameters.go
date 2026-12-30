package requestctx

import (
	"context"
	"encoding/json"

	"aistudioapi/internal/jsonfields"
	"aistudioapi/internal/logging"
)

var requestedScalarKeys = []string{
	"temperature", "top_p", "topP", "top_k", "topK", "max_tokens", "max_completion_tokens",
	"max_output_tokens", "maxOutputTokens", "reasoning_effort", "reasoningEffort",
	"thinkingLevel", "thinking_level", "thinkingBudget", "thinking_budget", "enable_thinking",
}

var requestedThinkingKeys = []string{
	"type", "effort", "enabled", "exclude", "budget", "budget_tokens", "max_budget_tokens",
	"thinkingBudget", "thinking_budget", "thinkingLevel", "thinking_level",
	"level", "mode", "includeThoughts", "include_thoughts",
}

// RecordRequestedParameters captures a bounded allowlist, without retaining request bodies.
func RecordRequestedParameters(ctx context.Context, raw map[string]any) {
	t := GetTracker(ctx)
	if t == nil {
		return
	}
	out := map[string]any{}
	capture := func(object map[string]any) {
		for _, key := range requestedScalarKeys {
			if value := parameterScalar(object[key]); value != nil {
				out[key] = value
			}
		}
		for _, key := range []string{"thinkingConfig", "thinking_config", "thinking", "reasoning", "output_config"} {
			switch value := object[key].(type) {
			case map[string]any:
				fields := map[string]any{}
				for _, field := range requestedThinkingKeys {
					if scalar := parameterScalar(value[field]); scalar != nil {
						fields[field] = scalar
					}
				}
				if len(fields) > 0 {
					out[key] = fields
				}
			case []any:
				prefix := make([]any, min(4, len(value)))
				for i := range prefix {
					prefix[i] = parameterScalar(value[i])
				}
				out[key] = prefix
			default:
				if scalar := parameterScalar(value); scalar != nil {
					out[key] = scalar
				}
			}
		}
	}
	capture(raw)
	for _, key := range []string{"generationConfig", "generation_config"} {
		if object, ok := raw[key].(map[string]any); ok {
			capture(object)
			break
		}
	}
	// The history panel reads the shared thinking aliases across protocols.
	if out["thinkingConfig"] == nil && out["thinking_config"] != nil {
		out["thinkingConfig"] = out["thinking_config"]
	}
	if out["reasoning_effort"] == nil && out["reasoningEffort"] == nil {
		for _, key := range []string{"output_config", "reasoning"} {
			if options, ok := out[key].(map[string]any); ok && options["effort"] != nil {
				out["reasoning_effort"] = options["effort"]
				break
			}
		}
	}
	t.mu.Lock()
	t.requestParameters = out
	t.mu.Unlock()
}

func parameterScalar(value any) any {
	switch v := value.(type) {
	case bool, int, int64, float64:
		return v
	case json.Number:
		if len(v) <= 64 {
			return v
		}
	case string:
		if len(v) <= 256 {
			safe := logging.RedactText(v)
			return logging.TextPrefix(safe, 64)
		}
	}
	return nil
}

// SetEffectiveParameters records the allowlisted fields taken from the final wire configuration.
func SetEffectiveParameters(ctx context.Context, parameters map[string]any) {
	if t := GetTracker(ctx); t != nil {
		owned := jsonfields.CloneMap(parameters)
		t.mu.Lock()
		t.effectiveParameters = owned
		t.mu.Unlock()
	}
}
