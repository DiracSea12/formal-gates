package harness

import (
	"strconv"

	proofcodec "formal-gates/internal/harness/proof"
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
	if !proofcodec.ValuesEqual(getOf(expected, "serviceTier"), getOf(sent, "serviceTier")) || !proofcodec.ValuesEqual(getOf(getOf(expected, "config"), "model_context_window"), getOf(getOf(sent, "config"), "model_context_window")) {
		return &blockedError{message: "CODEX_BINDING: issued options differ from original thread request"}
	}
	return nil
}
