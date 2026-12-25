package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

type ownerTranscriptReadError struct{ error }

func (e *ownerTranscriptReadError) Unwrap() error { return e.error }

// ownerTranscriptReadFailed distinguishes a source read from an invalid interval.
func ownerTranscriptReadFailed(err error) bool {
	var readError *ownerTranscriptReadError
	return errors.As(err, &readError)
}

// captureOwnerBaseline reads a single snapshot of the owner transcript. A missing
// usage event or incomplete trailing record cannot establish an exact baseline.
func captureOwnerBaseline(provider, path string) (*workflow.OwnerUsageBaseline, error) {
	snapshot, err := readOwnerTranscript(provider, path, 0)
	if err != nil {
		return nil, err
	}
	usage, err := snapshot.total()
	if err != nil {
		return nil, err
	}
	size, digest := snapshot.meter.Prefix()
	return &workflow.OwnerUsageBaseline{Usage: workflow.TokenUsage(usage), Size: size, Digest: hex.EncodeToString(digest[:])}, nil
}

// measureOwner subtracts the persisted start baseline from the same source at
// completion. It never falls back to whole-file usage when the interval is lost.
func measureOwner(provider, path string, baseline *workflow.OwnerUsageBaseline) (host.Usage, error) {
	if baseline == nil {
		return host.Usage{}, fmt.Errorf("owner baseline is unavailable")
	}
	rewritten := fmt.Errorf("owner transcript was truncated or rewritten")
	if baseline.Size < 0 {
		return host.Usage{}, rewritten
	}
	snapshot, err := readOwnerTranscript(provider, path, baseline.Size)
	if err != nil {
		return host.Usage{}, err
	}
	if snapshot.meter.Size() < baseline.Size || hex.EncodeToString(snapshot.head[:]) != baseline.Digest {
		return host.Usage{}, rewritten
	}
	end, err := snapshot.total()
	if err != nil {
		return host.Usage{}, err
	}
	delta := host.Usage{
		InputCacheHitTokens:  end.InputCacheHitTokens - baseline.Usage.InputCacheHitTokens,
		InputCacheMissTokens: end.InputCacheMissTokens - baseline.Usage.InputCacheMissTokens,
		OutputTokens:         end.OutputTokens - baseline.Usage.OutputTokens,
	}
	if delta.InputCacheHitTokens < 0 || delta.InputCacheMissTokens < 0 || delta.OutputTokens < 0 {
		return host.Usage{}, fmt.Errorf("owner usage interval is inconsistent")
	}
	return delta, nil
}

// ownerSnapshot is one read of the owner transcript: its measured bytes, the
// digest of its first baseline bytes, whether its final record is valid JSON
// and the usage its records sum to.
type ownerSnapshot struct {
	meter *host.TranscriptMeter
	head  [sha256.Size]byte
	valid bool
	usage host.Usage
	err   error
}

// readOwnerTranscript streams the owner transcript once. Only a failure to
// read the file is returned; the snapshot keeps the usage outcome.
func readOwnerTranscript(provider, path string, headSize int64) (ownerSnapshot, error) {
	file, err := os.Open(path)
	if err != nil {
		return ownerSnapshot{}, &ownerTranscriptReadError{err}
	}
	defer file.Close()
	source := &ownerSource{Reader: file}
	snapshot := ownerSnapshot{meter: host.NewTranscriptMeter()}
	head := sha256.New()
	reader := io.TeeReader(io.MultiReader(io.TeeReader(io.LimitReader(source, headSize), head), source), snapshot.meter)
	snapshot.usage, snapshot.err = host.ReadTranscriptUsage(provider, reader)
	// The meter still covers the whole file when usage parsing stops early;
	// source records any failure of this read.
	io.Copy(io.Discard, reader)
	if source.err != nil {
		return ownerSnapshot{}, &ownerTranscriptReadError{source.err}
	}
	snapshot.meter.Close()
	head.Sum(snapshot.head[:0])
	offset, size := snapshot.meter.Last()
	last := make([]byte, size)
	if _, err := file.ReadAt(last, offset); err != nil {
		return ownerSnapshot{}, &ownerTranscriptReadError{err}
	}
	snapshot.valid = json.Valid(last)
	return snapshot, nil
}

// total reports the snapshot's usage. A host may be writing its final JSONL
// record while start/Seal is called; such an interval stays unavailable
// instead of accepting a partial total.
func (snapshot ownerSnapshot) total() (host.Usage, error) {
	err := fmt.Errorf("owner transcript has no complete trailing record")
	if size, _ := snapshot.meter.Prefix(); size < snapshot.meter.Size() {
		return host.Usage{}, &ownerTranscriptReadError{err}
	}
	if !snapshot.valid {
		return host.Usage{}, err
	}
	return snapshot.usage, snapshot.err
}

// ownerSource keeps a failure to read the file apart from usage failures.
type ownerSource struct {
	io.Reader
	err error
}

func (source *ownerSource) Read(data []byte) (int, error) {
	read, err := source.Reader.Read(data)
	if err != nil && err != io.EOF && source.err == nil {
		source.err = err
	}
	return read, err
}
