package host

import (
	"fmt"
	"io"
)

// Usage is the exact metered token usage parsed from one host transcript,
// normalized to the categories shared by the supported hosts. Input that was
// not read from cache is a miss, including input written to the cache.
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

// Add accumulates exact usage in each category.
func (u *Usage) Add(value Usage) {
	u.InputCacheHitTokens += value.InputCacheHitTokens
	u.InputCacheMissTokens += value.InputCacheMissTokens
	u.OutputTokens += value.OutputTokens
}

// usageLedger accepts each native identity once across all input streams.
type usageLedger struct {
	total   Usage
	seen    map[string]Usage
	session string
}

func (ledger *usageLedger) record(session, id string, value Usage) error {
	if ledger.session != "" && ledger.session != session {
		return fmt.Errorf("transcript contains multiple sessions")
	}
	ledger.session = session
	if old, found := ledger.seen[id]; found {
		if old != value {
			return fmt.Errorf("native item has conflicting repeated usage")
		}
		return nil
	}
	if ledger.seen == nil {
		ledger.seen = map[string]Usage{}
	}
	ledger.seen[id] = value
	ledger.total.Add(value)
	return nil
}

// ReadTranscriptUsage reads normalized usage through the provider's registered parser.
func ReadTranscriptUsage(provider string, reader io.Reader) (Usage, error) {
	descriptor, err := Lookup(provider)
	if err != nil {
		return Usage{}, fmt.Errorf("unsupported transcript provider %q", provider)
	}
	parser := descriptor.ReadUsage
	if parser == nil {
		return Usage{}, fmt.Errorf("unsupported transcript provider %q", provider)
	}
	return parser(reader)
}
