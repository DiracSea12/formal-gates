package harness

import (
	"strconv"

	"formal-gates/internal/jsondoc"
)

// Codex accepts service tiers on the thread and context sizing in its config overlay.
func codexApplyOptions(request any, params map[string]any) {
	if tier := requestOption(request, "service_tier"); tier != "" {
		params["serviceTier"] = tier
	}
	if window, err := strconv.ParseInt(requestOption(request, "model_context_window"), 10, 64); err == nil {
		params["config"].(map[string]any)["model_context_window"] = window
	}
}

func codexVerifyOptions(request, sent any) error {
	expected := map[string]any{"config": map[string]any{}}
	codexApplyOptions(request, expected)
	if !jsondoc.ValuesEqual(jsondoc.Get(expected, "serviceTier"), jsondoc.Get(sent, "serviceTier")) || !jsondoc.ValuesEqual(jsondoc.Get(jsondoc.Get(expected, "config"), "model_context_window"), jsondoc.Get(jsondoc.Get(sent, "config"), "model_context_window")) {
		return &blockedError{message: "CODEX_BINDING: issued options differ from original thread request"}
	}
	return nil
}
