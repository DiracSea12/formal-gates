package host

// Usage is the exact metered token usage parsed from one host transcript,
// normalized to the pricing categories shared by the supported hosts.
type Usage struct {
	InputCacheHitTokens  int64
	InputCacheMissTokens int64
	OutputTokens         int64
}

// nonNegative returns the pointer value, or zero for a missing or negative
// field. A corrupted negative count is treated as absent rather than
// subtracted.
func nonNegative(value *int64) int64 {
	if value == nil || *value < 0 {
		return 0
	}
	return *value
}
