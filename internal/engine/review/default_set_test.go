package review

import "formal-gates/internal/settings"

// NewSet builds both series at the configured default round limit.
func NewSet() Set {
	return NewSetWithLimits(settings.DefaultRoundLimit, settings.DefaultRoundLimit, 0)
}
