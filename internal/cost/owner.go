package cost

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// OwnerCost belongs only to this run. SourceUnavailable marks an incomplete
// interval; measured lower bounds remain and absent measurements serialize as null.
// UnmeteredSession retains a verified extra source; RecheckTranscript permits
// remeasurement only against the original bound transcript and baseline.
type OwnerCost struct {
	InputCacheHitTokens  int64  `json:"inputCacheHitTokens"`
	InputCacheMissTokens int64  `json:"inputCacheMissTokens"`
	OutputTokens         int64  `json:"outputTokens"`
	TotalInputTokens     int64  `json:"totalInputTokens"`
	Source               string `json:"source"`
	Reason               string `json:"reason,omitempty"`
	UnmeteredSession     string `json:"unmeteredSession,omitempty"`
	RecheckTranscript    bool   `json:"recheckTranscript,omitempty"`
}

// Unmeasured reports an owner cost that records only why no usage could be
// measured: it carries a reason and no token counts.
func (c OwnerCost) Unmeasured() bool {
	return c.Source == SourceUnavailable && c.TotalInputTokens == 0 && c.InputCacheHitTokens == 0 && c.InputCacheMissTokens == 0 && c.OutputTokens == 0 && strings.TrimSpace(c.Reason) != ""
}

// TranscriptSnapshot fixes the parsed start baseline and the bytes it covers.
// Checking this prefix at completion distinguishes appends from truncation or
// rewriting, even when a replacement file is longer and reports larger totals.
// The owning RunState stores this small record, never transcript contents.
type TranscriptSnapshot struct {
	Usage  Usage  `json:"usage"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"`
}

type ownerTranscriptReadError struct{ error }

func (e *ownerTranscriptReadError) Unwrap() error { return e.error }

// OwnerTranscriptReadFailed distinguishes a source read from an invalid interval.
func OwnerTranscriptReadFailed(err error) bool {
	var readError *ownerTranscriptReadError
	return errors.As(err, &readError)
}

// CaptureBaseline reads a single snapshot of the owner transcript. A missing
// usage event or incomplete trailing record cannot establish an exact baseline.
func CaptureBaseline(provider, path string) (*TranscriptSnapshot, error) {
	data, usage, err := readOwnerTranscript(provider, path)
	if err != nil {
		return nil, err
	}
	return &TranscriptSnapshot{Usage: usage, Size: int64(len(data)), Digest: transcriptDigest(data)}, nil
}

// MeasureOwner subtracts the persisted start baseline from the same source at
// completion. It never falls back to whole-file usage when the interval is lost.
func MeasureOwner(provider, path string, baseline *TranscriptSnapshot) (Usage, error) {
	if baseline == nil {
		return Usage{}, fmt.Errorf("owner baseline is unavailable")
	}
	data, end, err := readOwnerTranscript(provider, path)
	if baseline.Size < 0 || data != nil && (int64(len(data)) < baseline.Size || transcriptDigest(data[:baseline.Size]) != baseline.Digest) {
		return Usage{}, fmt.Errorf("owner transcript was truncated or rewritten")
	}
	if err != nil {
		return Usage{}, err
	}
	delta := Usage{
		InputCacheHitTokens:  end.InputCacheHitTokens - baseline.Usage.InputCacheHitTokens,
		InputCacheMissTokens: end.InputCacheMissTokens - baseline.Usage.InputCacheMissTokens,
		OutputTokens:         end.OutputTokens - baseline.Usage.OutputTokens,
	}
	if delta.InputCacheHitTokens < 0 || delta.InputCacheMissTokens < 0 || delta.OutputTokens < 0 {
		return Usage{}, fmt.Errorf("owner usage interval is inconsistent")
	}
	return delta, nil
}

func readOwnerTranscript(provider, path string) ([]byte, Usage, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, Usage{}, &ownerTranscriptReadError{err}
	}
	// A host may be writing its final JSONL record while start/Seal is called.
	// Keep such an interval unavailable instead of accepting a partial total.
	tail := bytes.TrimSpace(data)
	if i := bytes.LastIndexByte(tail, '\n'); i >= 0 {
		tail = tail[i+1:]
	}
	if !json.Valid(tail) {
		err := fmt.Errorf("owner transcript has no complete trailing record")
		var value any
		decodeErr := json.NewDecoder(bytes.NewReader(tail)).Decode(&value)
		if !bytes.HasSuffix(bytes.TrimRight(data, " \t\r"), []byte("\n")) && errors.Is(decodeErr, io.ErrUnexpectedEOF) {
			return data, Usage{}, &ownerTranscriptReadError{err}
		}
		return data, Usage{}, err
	}
	usage, err := parseTranscript(provider, bytes.NewReader(data))
	return data, usage, err
}

func transcriptDigest(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

// RecordOwner records this run's owner measurement or unavailable source once.
func RecordOwner(run *RunCost, entry OwnerCost) {
	if run == nil || run.Owner != nil {
		return
	}
	run.Owner = &entry
	run.addTokens(entry.TotalInputTokens, entry.InputCacheHitTokens, entry.InputCacheMissTokens, entry.OutputTokens)
}

// RecordOwnerCumulative preserves measured lower bounds when an owner interval
// is remeasured or an additional source makes the full cost unavailable.
func RecordOwnerCumulative(run *RunCost, entry OwnerCost) {
	if run == nil {
		return
	}
	if run.Owner == nil {
		RecordOwner(run, entry)
		return
	}
	previous := *run.Owner
	if previous.UnmeteredSession != "" {
		entry.UnmeteredSession = previous.UnmeteredSession
	}
	if previous.Source == SourceUnavailable && !previous.RecheckTranscript {
		entry.Source, entry.Reason, entry.RecheckTranscript = SourceUnavailable, previous.Reason, false
	}
	if entry.UnmeteredSession != "" {
		entry.Source, entry.RecheckTranscript = SourceUnavailable, false
	}
	if entry.TotalInputTokens < previous.TotalInputTokens || entry.InputCacheHitTokens < previous.InputCacheHitTokens || entry.InputCacheMissTokens < previous.InputCacheMissTokens || entry.OutputTokens < previous.OutputTokens {
		reason, session, recheck := entry.Reason, entry.UnmeteredSession, entry.RecheckTranscript
		entry = previous
		entry.Source = SourceUnavailable
		entry.UnmeteredSession, entry.RecheckTranscript = session, recheck
		if reason != "" {
			entry.Reason = reason
		} else if entry.Reason == "" {
			entry.Reason = "owner cumulative usage is below a prior measurement"
		}
	}
	run.Owner = &entry
	run.addTokens(entry.TotalInputTokens-previous.TotalInputTokens, entry.InputCacheHitTokens-previous.InputCacheHitTokens, entry.InputCacheMissTokens-previous.InputCacheMissTokens, entry.OutputTokens-previous.OutputTokens)
}

// AddChildOwner adds a frozen child interval without assigning this run's Owner.
// The receipt owner must admit that child exactly once in the same transaction.
func AddChildOwner(run *RunCost, owner *OwnerCost) {
	if run == nil || owner == nil {
		return
	}
	run.addTokens(owner.TotalInputTokens, owner.InputCacheHitTokens, owner.InputCacheMissTokens, owner.OutputTokens)
}
