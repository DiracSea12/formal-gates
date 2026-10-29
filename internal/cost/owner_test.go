package cost

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

const ownerCodexStart = `{"timestamp":"start","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":10}}}}
`
const ownerCodexEnd = `{"timestamp":"end","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":160,"cached_input_tokens":25,"output_tokens":14}}}}
`

func TestOwnerIntervalUsesBothExistingParsers(t *testing.T) {
	for _, tc := range []struct{ provider, start, end string }{
		{"codex", ownerCodexStart, ownerCodexEnd},
		{"claude", `{"type":"assistant","uuid":"before","message":{"usage":{"input_tokens":80,"cache_read_input_tokens":20,"output_tokens":10}}}` + "\n",
			`{"type":"assistant","uuid":"after","message":{"usage":{"input_tokens":55,"cache_read_input_tokens":5,"output_tokens":4}}}` + "\n"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			path := writeFixture(t, tc.start)
			baseline, err := CaptureBaseline(tc.provider, path)
			if err != nil {
				t.Fatal(err)
			}
			// Simulate process restart: only the small JSON baseline survives.
			data, err := json.Marshal(baseline)
			if err != nil {
				t.Fatal(err)
			}
			var restored TranscriptSnapshot
			if err := json.Unmarshal(data, &restored); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tc.start+tc.end), 0o600); err != nil {
				t.Fatal(err)
			}
			usage, err := MeasureOwner(tc.provider, path, &restored)
			want := Usage{InputCacheHitTokens: 5, InputCacheMissTokens: 55, OutputTokens: 4}
			if err != nil || usage != want {
				t.Fatalf("delta=%+v err=%v, want %+v", usage, err, want)
			}
		})
	}
}

func TestOwnerBaselineAndEndMustBeVerifiable(t *testing.T) {
	for _, tc := range []struct{ name, provider, content string }{
		{"missing provider", "", ownerCodexStart},
		{"unsupported provider", "cursor", ownerCodexStart},
		{"missing usage", "codex", "{}\n"},
		{"unparseable", "codex", "not json\n"},
		{"partial tail", "codex", ownerCodexStart + `{"type":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := CaptureBaseline(tc.provider, writeFixture(t, tc.content)); err == nil {
				t.Fatal("unverifiable baseline was accepted")
			}
		})
	}
	for _, name := range []string{"missing baseline", "missing source", "truncated", "rewritten", "longer rewrite", "rewritten partial tail", "partial tail", "terminated partial tail", "malformed tail", "unparseable end"} {
		t.Run(name, func(t *testing.T) {
			path := writeFixture(t, ownerCodexStart)
			baseline, err := CaptureBaseline("codex", path)
			if err != nil {
				t.Fatal(err)
			}
			content := ownerCodexStart + ownerCodexEnd
			switch name {
			case "missing baseline":
				baseline = nil
			case "missing source":
				path += ".missing"
			case "truncated":
				content = "{}\n"
			case "rewritten":
				content = strings.ReplaceAll(ownerCodexStart, "100", "200")
			case "longer rewrite":
				content = strings.ReplaceAll(content, "100", "200") + "{}\n"
			case "rewritten partial tail":
				content = strings.ReplaceAll(ownerCodexStart, "100", "200") + `{"type":`
			case "partial tail":
				content += `{"type":`
			case "terminated partial tail":
				content += "{\"type\":\n"
			case "malformed tail":
				content += "not json"
			case "unparseable end":
				content = ownerCodexStart + "not json\n"
			}
			if name != "missing source" {
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			usage, err := MeasureOwner("codex", path, baseline)
			if err == nil || usage != (Usage{}) {
				t.Fatalf("unverifiable interval produced usage=%+v err=%v", usage, err)
			}
			wantReadFailure := name == "missing source" || name == "partial tail"
			if OwnerTranscriptReadFailed(err) != wantReadFailure {
				t.Fatalf("source read classification = %v, error = %v", OwnerTranscriptReadFailed(err), err)
			}
		})
	}
}

func TestOwnerUnchangedTranscriptHasExactZeroUsage(t *testing.T) {
	path := writeFixture(t, ownerCodexStart)
	baseline, err := CaptureBaseline("codex", path)
	if err != nil {
		t.Fatal(err)
	}
	usage, err := MeasureOwner("codex", path, baseline)
	if err != nil || usage != (Usage{}) {
		t.Fatalf("unchanged source usage=%+v err=%v", usage, err)
	}
}

func TestOwnerAndDispatchTotalsAreIndependentAndIdempotent(t *testing.T) {
	var run, child RunCost
	owner := OwnerCost{Source: SourceTranscript, TotalInputTokens: 60, InputCacheHitTokens: 5, InputCacheMissTokens: 55, OutputTokens: 4}
	dispatch := DispatchCost{Source: SourceTranscript, TotalInputTokens: 100, InputCacheHitTokens: 20, InputCacheMissTokens: 80, OutputTokens: 10}
	Record(&run, "dispatch", dispatch)
	RecordOwner(&run, owner)
	RecordOwner(&run, OwnerCost{Source: SourceUnavailable})
	Record(&run, "dispatch", dispatch)
	RecordOwner(&child, OwnerCost{Source: SourceTranscript, TotalInputTokens: 900, InputCacheMissTokens: 900})
	Record(&child, "dispatch", dispatch)
	Merge(&run, "child", &child)
	Merge(&run, "child", &child)
	if *run.Owner != owner || run.TotalInputTokens != 260 || run.InputCacheHitTokens != 45 || run.InputCacheMissTokens != 215 || run.OutputTokens != 24 || len(run.Dispatches) != 2 {
		t.Fatalf("cost projection double counted or merged child owner: %+v", run)
	}
	data, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	var restored RunCost
	if err := json.Unmarshal(data, &restored); err != nil || !reflect.DeepEqual(run, restored) {
		t.Fatalf("projection did not round-trip: %+v, %v", restored, err)
	}
	RecordOwner(&restored, owner)
	if !reflect.DeepEqual(run, restored) {
		t.Fatal("restored projection re-added owner cost")
	}
}

func TestOwnerCumulativeKeepsMeasuredAmountsAndIncompleteSources(t *testing.T) {
	var run RunCost
	initial := OwnerCost{Source: SourceTranscript, TotalInputTokens: 17, InputCacheHitTokens: 2, InputCacheMissTokens: 15, OutputTokens: 8}
	RecordOwner(&run, initial)
	Record(&run, "dispatch", DispatchCost{Source: SourceTranscript, TotalInputTokens: 10, InputCacheHitTokens: 1, InputCacheMissTokens: 9, OutputTokens: 2})
	current := OwnerCost{Source: SourceTranscript, TotalInputTokens: 34, InputCacheHitTokens: 3, InputCacheMissTokens: 31, OutputTokens: 14}
	RecordOwnerCumulative(&run, current)
	RecordOwnerCumulative(&run, current)
	if *run.Owner != current || run.TotalInputTokens != 44 || run.InputCacheHitTokens != 4 || run.InputCacheMissTokens != 40 || run.OutputTokens != 16 {
		t.Fatalf("cumulative owner was not updated exactly once: %+v", run)
	}
	RecordOwnerCumulative(&run, OwnerCost{Source: SourceUnavailable, Reason: "another controller has no measured interval", UnmeteredSession: "other-session"})
	if run.Owner.Source != SourceUnavailable || run.Owner.Reason != "another controller has no measured interval" || run.Owner.UnmeteredSession != "other-session" || run.Owner.TotalInputTokens != 34 || run.Owner.OutputTokens != 14 || run.TotalInputTokens != 44 || run.OutputTokens != 16 {
		t.Fatalf("unavailable source lost the measured owner prefix: %+v", run)
	}
	RecordOwnerCumulative(&run, OwnerCost{Source: SourceUnavailable, Reason: "another source", UnmeteredSession: "later-session"})
	if run.Owner.UnmeteredSession != "other-session" {
		t.Fatalf("a later unavailable source replaced the original evidence: %+v", run)
	}
	current = OwnerCost{Source: SourceTranscript, TotalInputTokens: 40, InputCacheHitTokens: 4, InputCacheMissTokens: 36, OutputTokens: 18}
	RecordOwnerCumulative(&run, current)
	RecordOwnerCumulative(&run, current)
	if run.Owner.Source != SourceUnavailable || run.Owner.Reason != "another controller has no measured interval" || run.Owner.TotalInputTokens != 40 || run.Owner.OutputTokens != 18 || run.TotalInputTokens != 50 || run.OutputTokens != 20 {
		t.Fatalf("a later transcript hid the unavailable source or repeated usage: %+v", run)
	}
	RecordOwnerCumulative(&run, OwnerCost{Source: SourceTranscript, TotalInputTokens: 30, InputCacheHitTokens: 3, InputCacheMissTokens: 27, OutputTokens: 10})
	if run.Owner.Source != SourceUnavailable || run.Owner.TotalInputTokens != 40 || run.Owner.OutputTokens != 18 || run.TotalInputTokens != 50 || run.OutputTokens != 20 {
		t.Fatalf("a regressed source replaced known owner usage: %+v", run)
	}
	var fresh RunCost
	RecordOwnerCumulative(&fresh, current)
	RecordOwnerCumulative(&fresh, initial)
	if fresh.Owner.Source != SourceUnavailable || fresh.Owner.Reason == "" || fresh.Owner.TotalInputTokens != 40 || fresh.OutputTokens != 18 {
		t.Fatalf("a regressed complete transcript remained complete: %+v", fresh)
	}
}

func TestOwnerCumulativeRecoversFromTransientTranscriptFailure(t *testing.T) {
	var run RunCost
	RecordOwnerCumulative(&run, OwnerCost{Source: SourceUnavailable, Reason: "partial transcript record", RecheckTranscript: true})
	exact := OwnerCost{Source: SourceTranscript, TotalInputTokens: 34, InputCacheHitTokens: 3, InputCacheMissTokens: 31, OutputTokens: 14}
	RecordOwnerCumulative(&run, exact)
	RecordOwnerCumulative(&run, exact)
	if *run.Owner != exact || run.TotalInputTokens != 34 || run.InputCacheHitTokens != 3 || run.InputCacheMissTokens != 31 || run.OutputTokens != 14 {
		t.Fatalf("verified transcript did not recover exact cumulative usage: %+v", run)
	}
	var measured RunCost
	RecordOwner(&measured, OwnerCost{Source: SourceTranscript, TotalInputTokens: 17, InputCacheHitTokens: 2, InputCacheMissTokens: 15, OutputTokens: 8})
	RecordOwnerCumulative(&measured, OwnerCost{Source: SourceUnavailable, Reason: "partial transcript record", RecheckTranscript: true})
	if measured.Owner.Source != SourceUnavailable || !measured.Owner.RecheckTranscript || measured.Owner.TotalInputTokens != 17 || measured.OutputTokens != 8 {
		t.Fatalf("temporary read failure lost measured usage: %+v", measured)
	}
	RecordOwnerCumulative(&measured, exact)
	if *measured.Owner != exact || measured.TotalInputTokens != 34 || measured.OutputTokens != 14 {
		t.Fatalf("recovered transcript repeated previously measured usage: %+v", measured)
	}
}

func TestOwnerCumulativePreservesLegacyUnavailableSource(t *testing.T) {
	for _, reason := range []string{"additional controlling conversation has no bound usage interval", "owner usage interval overlaps another run", "owner baseline is unavailable", "owner source unavailable"} {
		var run RunCost
		old := OwnerCost{Source: SourceUnavailable, Reason: reason}
		RecordOwner(&run, old)
		wire, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		var restored RunCost
		if err := json.Unmarshal(wire, &restored); err != nil {
			t.Fatal(err)
		}
		run = restored
		RecordOwnerCumulative(&run, OwnerCost{Source: SourceTranscript, TotalInputTokens: 5, InputCacheMissTokens: 5, OutputTokens: 2})
		if run.Owner.Source != SourceUnavailable || run.Owner.Reason != reason || run.Owner.UnmeteredSession != "" || run.Owner.RecheckTranscript || run.Owner.TotalInputTokens != 5 || run.OutputTokens != 2 {
			t.Fatalf("legacy unavailable source was attributed to a fabricated or complete source: %+v", run)
		}
	}
}

func TestOwnerTranscriptDistinguishesNativeUsageErrors(t *testing.T) {
	path := writeFixture(t, dshMessageUsage)
	baseline, err := CaptureBaseline("deepseek-harness", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, provider, continuation, reason string }{
		{"interrupted attempt", "deepseek-harness", `{"sessionId":"session","event":{"seq":16,"type":"assistant/attempt","data":{}}}` + "\n", "DSH interrupted model attempt has no committed usage"},
		{"missing committed usage", "deepseek-harness", `{"sessionId":"session","event":{"seq":16,"type":"assistant/message","data":{}}}` + "\n", "DSH committed model event identity or usage is unavailable"},
		{"unsupported provider", "unsupported", "", `unsupported transcript provider "unsupported"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(dshMessageUsage+tc.continuation), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := MeasureOwner(tc.provider, path, baseline)
			if err == nil || err.Error() != tc.reason || OwnerTranscriptReadFailed(err) {
				t.Fatalf("native semantic error was classified as a transient read: %v", err)
			}
		})
	}
}

func TestOwnerTranscriptRejectsRegressedNativeUsage(t *testing.T) {
	start := `{"type":"assistant","uuid":"before","message":{"usage":{"input_tokens":100,"cache_read_input_tokens":20,"output_tokens":10}}}` + "\n"
	end := `{"type":"turn.complete","event":{"usage":{"input_tokens":50,"cache_read_input_tokens":10,"output_tokens":5}}}` + "\n"
	path := writeFixture(t, start)
	baseline, err := CaptureBaseline("claude", path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(start+end), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = MeasureOwner("claude", path, baseline)
	if err == nil || err.Error() != "owner usage interval is inconsistent" || OwnerTranscriptReadFailed(err) {
		t.Fatalf("regressed cumulative usage was classified as a transient read: %v", err)
	}
}

func TestOwnerTranscriptRecoversIncompleteNativeRecord(t *testing.T) {
	path := writeFixture(t, dshMessageUsage)
	baseline, err := CaptureBaseline("deepseek-harness", path)
	if err != nil {
		t.Fatal(err)
	}
	partial := dshCachedMessageUsage[:len(dshCachedMessageUsage)/2]
	if err := os.WriteFile(path, []byte(dshMessageUsage+partial), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = MeasureOwner("deepseek-harness", path, baseline)
	if err == nil || err.Error() != "owner transcript has no complete trailing record" || !OwnerTranscriptReadFailed(err) {
		t.Fatalf("incomplete native record was not classified as retryable: %v", err)
	}
	var run RunCost
	RecordOwnerCumulative(&run, OwnerCost{Source: SourceUnavailable, Reason: err.Error(), RecheckTranscript: true})
	wire, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	var restored RunCost
	if err := json.Unmarshal(wire, &restored); err != nil {
		t.Fatal(err)
	}
	run = restored
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(dshCachedMessageUsage[len(partial):]); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	usage, err := MeasureOwner("deepseek-harness", path, baseline)
	if err != nil {
		t.Fatal(err)
	}
	entry := OwnerCost{Source: SourceTranscript, InputCacheHitTokens: usage.InputCacheHitTokens, InputCacheMissTokens: usage.InputCacheMissTokens, TotalInputTokens: usage.InputCacheHitTokens + usage.InputCacheMissTokens, OutputTokens: usage.OutputTokens}
	RecordOwnerCumulative(&run, entry)
	RecordOwnerCumulative(&run, entry)
	if *run.Owner != entry || run.TotalInputTokens != 12560 || run.OutputTokens != 100 || entry.InputCacheHitTokens != 8832 || entry.InputCacheMissTokens != 3728 {
		t.Fatalf("completed native record did not restore exact usage once: %+v", run)
	}
}

func TestChildOwnerContributesWithoutReplacingThisRunsOwner(t *testing.T) {
	var run RunCost
	owner := OwnerCost{Source: SourceTranscript, TotalInputTokens: 60, InputCacheHitTokens: 5, InputCacheMissTokens: 55, OutputTokens: 4}
	child := OwnerCost{Source: SourceTranscript, TotalInputTokens: 17, InputCacheHitTokens: 2, InputCacheMissTokens: 15, OutputTokens: 8}
	RecordOwner(&run, owner)
	AddChildOwner(&run, &child)
	AddChildOwner(&run, &OwnerCost{Source: SourceUnavailable})
	AddChildOwner(&run, nil)
	if *run.Owner != owner || run.TotalInputTokens != 77 || run.InputCacheHitTokens != 7 || run.InputCacheMissTokens != 70 || run.OutputTokens != 12 || run.Dispatches != nil {
		t.Fatalf("child owner replaced this run's owner or dispatches: %+v", run)
	}
}
