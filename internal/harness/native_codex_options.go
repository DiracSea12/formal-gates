package harness

import (
	"fmt"
	"strconv"
)

// Codex accepts service tiers on the thread and context sizing in its config overlay.
// codexValidateOptions checks the request's options by applying them to an
// empty parameter set.
func codexValidateOptions(request any) error {
	return codexApplyOptions(request, map[string]any{"config": map[string]any{}})
}

func codexApplyOptions(request any, params map[string]any) error {
	for key, value := range objectOrEmpty(getOf(request, "options")) {
		text, ok := value.(string)
		if !ok || text == "" {
			return fmt.Errorf("CODEX_CONFIG: invalid option %s", key)
		}
		switch key {
		case "service_tier":
			params["serviceTier"] = text
		case "model_context_window":
			n, err := strconv.ParseInt(text, 10, 64)
			if err != nil {
				return fmt.Errorf("CODEX_CONFIG: invalid context window: %w", err)
			}
			params["config"].(map[string]any)[key] = n
		default:
			return fmt.Errorf("CODEX_CONFIG: unsupported option %s", key)
		}
	}
	return nil
}

func codexVerifyOptions(request, sent any) error {
	expected := map[string]any{"config": map[string]any{}}
	if err := codexApplyOptions(request, expected); err != nil {
		return err
	}
	if !valuesEqual(getOf(expected, "serviceTier"), getOf(sent, "serviceTier")) || !valuesEqual(getOf(getOf(expected, "config"), "model_context_window"), getOf(getOf(sent, "config"), "model_context_window")) {
		return &blockedError{message: "CODEX_BINDING: issued options differ from original thread request"}
	}
	return nil
}
