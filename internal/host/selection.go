package host

import "context"

type ModelSelection struct {
	Model   string            `json:"model,omitempty"`
	Effort  string            `json:"effort,omitempty"`
	Options map[string]string `json:"options,omitempty"`
}

type SelectionOptionValue struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

type SelectionOption struct {
	ID      string                 `json:"id"`
	Label   string                 `json:"label"`
	Kind    string                 `json:"kind"`
	Choices []SelectionOptionValue `json:"choices,omitempty"`
	Current string                 `json:"current,omitempty"`
}

type ModelOption struct {
	Value         string            `json:"value"`
	Label         string            `json:"label"`
	Family        string            `json:"family,omitempty"`
	FamilyLabel   string            `json:"familyLabel,omitempty"`
	ContextTokens int               `json:"contextTokens,omitempty"`
	OutputTokens  int               `json:"outputTokens,omitempty"`
	Options       []SelectionOption `json:"options,omitempty"`
	// nil means unreported; an empty non-nil slice means unsupported.
	Efforts       []string `json:"efforts"`
	DefaultEffort string   `json:"defaultEffort,omitempty"`
}

type SelectionCatalogue struct {
	Models  []ModelOption     `json:"models"`
	Current ModelSelection    `json:"current"`
	Default ModelSelection    `json:"default"`
	Source  string            `json:"source"`
	Options []SelectionOption `json:"options,omitempty"`
}

// SelectionAdapter queries native metadata in the admitted runtime that owns its
// assets. Model entries retain all metadata reported by that native answer;
// model-specific options belong to ModelOption.Options. Current, Default and
// catalogue-level Options retain the platform defaults independently of the
// requested model. Unreported fields remain unreported.
type SelectionAdapter interface {
	Adapter
	SelectionOptions(root, runtimeTarget string, native map[string]string, model string) (SelectionCatalogue, error)
}

// ContextSelectionAdapter reads native choices under the caller's context.
type ContextSelectionAdapter interface {
	SelectionOptionsContext(ctx context.Context, root, runtimeTarget string, native map[string]string, model string) (SelectionCatalogue, error)
}
