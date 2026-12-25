package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

func digestOf(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func TestExecutionCostWaitsForTerminationAndIgnoresUnclaimedWork(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	var action string
	for id := range run.PendingActions {
		action = id
	}
	if _, _, err := f.engine.ReserveExecution(action, session.Parent, runstate.Observation{}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	f.dependencies.NativeUsageSource = func(string, string, workflow.NativeHandle, []byte) (string, error) {
		calls++
		return "", errors.New("no original usage yet")
	}
	samples, err := f.executionSamples(nil)
	if err != nil || len(samples.Costs) != 0 || calls != 0 {
		t.Fatal("unclaimed work became metered", samples.Costs, calls, err)
	}
	op := onlyExecution(t, executionAdvance(t, f, session))
	samples, err = f.executionSamples(nil)
	if err != nil || len(samples.Costs) != 1 || calls != 0 {
		t.Fatal("live execution read a final usage source", samples.Costs, calls, err)
	}
	for ref, value := range samples.Costs {
		if ref.Execution != op.Ref || value.State != workflow.CostSourcePending {
			t.Fatal("pending cost lost its exact claimed execution", ref, value)
		}
	}
}

func TestExecutionCostReadsOriginalProviderUsage(t *testing.T) {
	for _, scenario := range []struct {
		provider, content string
		want              workflow.TokenUsage
	}{
		{host.DeepSeek, `{"sessionId":"session","event":{"seq":22,"type":"assistant/message","data":{"usage":{"inputTokens":3728,"cacheReadTokens":8832,"outputTokens":100}}}}`, workflow.TokenUsage{InputCacheMissTokens: 3728, InputCacheHitTokens: 8832, OutputTokens: 100}},
		{"zcode", `{"sessionId":"session","turnId":"turn","type":"turn.completed","payload":{"usage":{"source":"provider","modelRequestCount":8,"inputTokens":304400,"cacheReadTokens":270848,"outputTokens":23243}}}`, workflow.TokenUsage{InputCacheMissTokens: 33552, InputCacheHitTokens: 270848, OutputTokens: 23243}},
	} {
		t.Run(scenario.provider, func(t *testing.T) {
			f, session := executionApplication(t, scenario.provider)
			op := onlyExecution(t, executionAdvance(t, f, session))
			ended := executionStarted(t, op)
			executionAdvance(t, f, session, executionEvent(t, ended))
			path := filepath.Join(op.Directory, "original-usage.jsonl")
			if err := os.WriteFile(path, []byte(scenario.content+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			f.dependencies.NativeUsageSource = func(provider, directory string, _ workflow.NativeHandle, _ []byte) (string, error) {
				if provider != installProvider(scenario.provider) || directory != op.Directory {
					return "", errors.New("different original usage identity")
				}
				return path, nil
			}
			ended.Kind, ended.Cause, ended.EventID = workflow.ExecutionEnded, workflow.ExecutionInterrupted, "usage-ended"
			if _, err := f.AdmitAndAdvance(context.Background(), Session{ObserveOnly: true}, executionEvent(t, ended)); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				samples, err := f.executionSamples([]workflow.ExecutionObservation{ended})
				if err != nil {
					t.Fatal(err)
				}
				if len(samples.Costs) != 1 {
					t.Fatal("missing original claimed cost", samples.Costs)
				}
				for ref, value := range samples.Costs {
					if ref.Execution != op.Ref || value.State != workflow.CostSourceReady || value.Usage != scenario.want || value.Reason != "" {
						t.Fatalf("original usage=%+v want=%+v", value, scenario.want)
					}
				}
			}
		})
	}
}

func TestExecutionCostRetainsOriginalUnavailableReason(t *testing.T) {
	for _, scenario := range []struct {
		name, provider, content, reason string
		source                          bool
	}{
		{"source unavailable", host.Codex, "", "original native source unavailable", false},
		{"file missing", host.Codex, "", "", true},
		{"invalid usage", host.Codex, `{"type":"token_usage_record","payload":{"response_id":"r","usage":{"input_tokens":"unknown"}}}`, "", true},
		{"terminal usage missing", "zcode", `{"sessionId":"session","turnId":"turn","type":"turn.completed","payload":{}}`, "ZCode terminal provider usage is unavailable (including no-backend zero fallback)", true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f, session := executionApplication(t, scenario.provider)
			op := onlyExecution(t, executionAdvance(t, f, session))
			ended := executionStarted(t, op)
			executionAdvance(t, f, session, executionEvent(t, ended))
			path := filepath.Join(op.Directory, "original-usage.jsonl")
			if scenario.content != "" {
				if err := os.WriteFile(path, []byte(scenario.content+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			f.dependencies.NativeUsageSource = func(provider, directory string, _ workflow.NativeHandle, _ []byte) (string, error) {
				if provider != op.Provider || directory != op.Directory {
					return "", errors.New("different execution")
				}
				if !scenario.source {
					return "", errors.New(scenario.reason)
				}
				return path, nil
			}
			ended.Kind, ended.Cause, ended.EventID = workflow.ExecutionEnded, workflow.ExecutionInterrupted, "usage-ended"
			if _, err := f.AdmitAndAdvance(context.Background(), Session{ObserveOnly: true}, executionEvent(t, ended)); err != nil {
				t.Fatal(err)
			}
			samples, err := f.executionSamples(nil)
			if err != nil {
				t.Fatal(err)
			}
			for ref, value := range samples.Costs {
				if ref.Execution != op.Ref || value.State != workflow.CostSourceUnavailable || value.Reason == "" || !strings.Contains(value.Reason, scenario.reason) || value.Usage != (workflow.TokenUsage{}) {
					t.Fatal("source error was lost or fabricated usage", ref, value)
				}
			}
		})
	}
}

func TestExecutionCostUsesSignedRunnerRequestAfterReopen(t *testing.T) {
	f, session := executionApplication(t, "zcode")
	op := onlyExecution(t, executionAdvance(t, f, session))
	started := executionStarted(t, op)
	started.Reference.Payload = []byte(`{"pid":123,"started_at":1}`)
	executionAdvance(t, f, session, executionEvent(t, started))
	identity := map[string]any{
		"identity": "original-session", "workspace": op.Workspace,
		"acknowledgement": map[string]any{"session": map[string]any{"sessionId": "original-session"}, "protocol": map[string]any{"name": "ZCode Protocol", "version": 1}},
	}
	if err := writeJSONAtomic(filepath.Join(op.Directory, "identity.json"), identity); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(op.Directory, "native-events.jsonl")
	var issued struct{ Prompt string }
	if err := json.Unmarshal(op.Request, &issued); err != nil || issued.Prompt == "" {
		t.Fatal("signed request has no prompt", err)
	}
	input := "formal-gates-" + filepath.Base(op.Directory)
	ack := map[string]any{"sessionId": "original-session", "accepted": true, "stateRevision": 1}
	if err := writeJSONAtomic(filepath.Join(op.Directory, "native-source.json"), map[string]any{
		"sessionId": "original-session", "inputId": input, "sendAcknowledgement": ack,
	}); err != nil {
		t.Fatal(err)
	}
	writeJournal := func(prompt string) {
		t.Helper()
		var journal bytes.Buffer
		frames := []any{
			map[string]any{"request": map[string]any{"method": "session/send", "id": "send", "params": map[string]any{
				"sessionId": "original-session", "inputId": input, "content": prompt,
			}}},
			map[string]any{"id": "send", "result": ack},
			map[string]any{"method": "session/event", "params": map[string]any{
				"sessionId": "original-session", "turnId": "original-turn", "seq": 1,
				"type": "turn.started", "payload": map[string]any{"inputId": input},
			}},
			map[string]any{"method": "session/event", "params": map[string]any{
				"sessionId": "original-session", "turnId": "original-turn", "seq": 2,
				"type": "turn.failed", "payload": map[string]any{"inputId": input, "usage": map[string]any{
					"source": "provider", "modelRequestCount": 1, "inputTokens": 80, "cacheReadTokens": 20, "outputTokens": 5,
				}},
			}},
		}
		encoder := json.NewEncoder(&journal)
		for _, frame := range frames {
			if err := encoder.Encode(frame); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(transcript, journal.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeJournal(issued.Prompt)
	usagePath := filepath.Join(op.Directory, "native-usage.jsonl")
	if _, err := os.Stat(usagePath); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	deps := f.Dependencies()
	resolve := deps.ResolveInstallation
	var installations, sources int
	deps.ResolveInstallation = func(a Admission) (Admission, vcs.RuntimeFiles, error) {
		installations++
		return resolve(a)
	}
	deps.NativeUsageSource = func(provider, directory string, handle workflow.NativeHandle, request []byte) (string, error) {
		sources++
		if provider != "zcode" || directory != op.Directory || handle.Provider != started.Reference.Provider || !bytes.Equal(handle.Payload, started.Reference.Payload) || !bytes.Equal(request, op.Request) {
			t.Fatal("usage lookup differs from the original signed runner", provider, directory, handle)
		}
		return harness.NativeUsageSource(provider, directory, handle, request)
	}
	var err error
	f, err = deps.Open(f.Root(), op.Ref.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if installations != 1 {
		t.Fatal("open did not verify the original installation", installations)
	}
	ended := started
	ended.Kind, ended.Cause, ended.EventID = workflow.ExecutionEnded, workflow.ExecutionFailed, "runner-usage-ended"
	endedEvent := executionEvent(t, ended)
	executionAdvance(t, f, Session{ObserveOnly: true}, endedEvent)
	state, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if state.State.Cost == nil || state.State.Cost.TotalInputTokens != 80 || state.State.Cost.InputCacheHitTokens != 20 || state.State.Cost.OutputTokens != 5 || installations != 1 || sources == 0 {
		t.Fatal("reopened runner lost metering or reloaded its installation", state.State.Cost, installations, sources)
	}
	key := workflow.CostSourceRef{Execution: op.Ref, RunID: op.Ref.RunID, ActionID: op.Material.ActionID, Provider: op.Provider, Correlation: op.Ref.ExecutionID}
	executionAdvance(t, f, Session{ObserveOnly: true}, endedEvent)
	replayed, err := f.engine.Load()
	if err != nil || len(state.State.Cost.Dispatches) != 1 || !reflect.DeepEqual(replayed.State.Cost, state.State.Cost) {
		t.Fatal("replayed native completion changed its original dispatch cost", err)
	}
	writeJournal("other issued prompt")
	wrong, err := f.executionSamples([]workflow.ExecutionObservation{ended})
	if sampled := wrong.Costs[key]; err != nil || sampled.State != workflow.CostSourceUnavailable || !strings.Contains(sampled.Reason, "original input") {
		t.Fatalf("usage was accepted from a different native input: %+v %v", sampled, err)
	}
	writeJournal(issued.Prompt)
	samples, err := f.executionSamples([]workflow.ExecutionObservation{ended})
	if err != nil || samples.Costs[key].State != workflow.CostSourceReady {
		t.Fatal("replayed sampling lost its original source", samples.Costs, err)
	}
	usage, err := os.ReadFile(usagePath)
	if err != nil {
		t.Fatal(err)
	}
	requestPath := filepath.Join(op.Directory, "native-request.json")
	changedRequest := append(bytes.Clone(op.Request), '\n')
	if err := os.WriteFile(requestPath, changedRequest, 0600); err != nil {
		t.Fatal(err)
	}
	checked, err := samples.Read()
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		path, original, reread string
	}{
		{requestPath, op.RequestDigest, definition.Digest(changedRequest)},
		{usagePath, definition.Digest(usage), definition.Digest(usage)},
	} {
		original, reread := "", ""
		for _, fact := range samples.Facts.Facts {
			if fact.Key == check.path {
				original = fact.Value
			}
		}
		for _, fact := range checked.Facts {
			if fact.Key == check.path {
				reread = fact.Value
			}
		}
		if original != check.original || reread != check.reread {
			t.Fatal("transaction reread differs from original and current bytes", check.path, original, reread)
		}
	}
	priorCalls := sources
	samples, err = f.executionSamples([]workflow.ExecutionObservation{ended})
	if got := samples.Costs[key]; err != nil || got.State != workflow.CostSourceUnavailable || !strings.Contains(got.Reason, "differs from original") || sources != priorCalls {
		t.Fatal("changed request reached native usage lookup", got, sources, err)
	}
	otherDirectory := t.TempDir()
	if err := os.WriteFile(filepath.Join(otherDirectory, "native-request.json"), op.Request, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := deps.ExecutionReference(otherDirectory); err == nil || !strings.Contains(err.Error(), "differs from original") {
		t.Fatal("ordinary reference lookup accepted the signed request in a different directory", err)
	}
}

func TestExecutionSubscriptionDoesNotResampleSettledUsage(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	original := onlyExecution(t, executionAdvance(t, f, session))
	started := executionStarted(t, original)
	executionAdvance(t, f, session, executionEvent(t, started))
	transcript := filepath.Join(original.Directory, "usage.jsonl")
	writeTranscript(t, transcript, []string{
		`{"type":"token_usage_record","payload":{"response_id":"original","usage":{"input_tokens":110,"cached_input_tokens":30,"output_tokens":12}}}`,
	})
	var reads atomic.Int32
	f.dependencies.NativeUsageSource = func(provider, directory string, handle workflow.NativeHandle, request []byte) (string, error) {
		if provider != original.Provider || directory != original.Directory || !bytes.Equal(handle.Payload, started.Reference.Payload) || !bytes.Equal(request, original.Request) {
			return "", errors.New("usage lookup differs from the original execution")
		}
		reads.Add(1)
		return transcript, nil
	}
	ended := started
	ended.Kind, ended.Cause, ended.EventID = workflow.ExecutionEnded, workflow.ExecutionInterrupted, "original-ended"
	replacement := onlyExecution(t, executionAdvance(t, f, session, executionEvent(t, ended)))
	running := executionStarted(t, replacement)
	running.Kind, running.EventID = workflow.ExecutionRunning, "replacement-running"
	executionAdvance(t, f, session, executionEvent(t, running))
	before, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	metered := before.State.Cost.Dispatches[original.Ref.ExecutionID]
	if metered.Source != workflow.CostTranscript || metered.TotalInputTokens != 110 || metered.OutputTokens != 12 || reads.Load() == 0 {
		t.Fatal("original usage was not settled", metered)
	}
	priorReads := reads.Load()
	pulses := make(chan struct{}, 4)
	session.Subscribe = true
	session.Perform = func(_ context.Context, operation workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		if operation.Kind != workflow.ExecutionObserve || operation.Ref != replacement.Ref || operation.RequestDigest != replacement.RequestDigest {
			return workflow.ExecutionObservation{}, fmt.Errorf("unexpected idle operation: %s %s", operation.Kind, operation.Ref.ExecutionID)
		}
		select {
		case pulses <- struct{}{}:
		default:
		}
		return running, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = f.AdmitAndAdvance(ctx, session)
	}()
	defer func() { cancel(); <-done }()
	for range 4 {
		select {
		case <-pulses:
		case <-ctx.Done():
			t.Fatal("subscription did not continue observing the live replacement", ctx.Err())
		}
	}
	cancel()
	<-done
	after, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if difference := reads.Load() - priorReads; difference != 0 || after.Revision != before.Revision || after.State.Cost.Dispatches[original.Ref.ExecutionID] != metered {
		t.Fatalf("idle observation changed settled usage: reads=%d, revision=%d to %d, entry=%+v", difference, before.Revision, after.Revision, after.State.Cost.Dispatches[original.Ref.ExecutionID])
	}

	replacementTranscript := filepath.Join(replacement.Directory, "usage.jsonl")
	writeTranscript(t, replacementTranscript, []string{
		`{"type":"token_usage_record","payload":{"response_id":"replacement","usage":{"input_tokens":50,"cached_input_tokens":15,"output_tokens":4}}}`,
	})
	f.dependencies.NativeUsageSource = func(provider, directory string, handle workflow.NativeHandle, request []byte) (string, error) {
		if provider != replacement.Provider || directory != replacement.Directory || !bytes.Equal(handle.Payload, running.Reference.Payload) || !bytes.Equal(request, replacement.Request) {
			return "", errors.New("usage lookup differs from the replacement execution")
		}
		return replacementTranscript, nil
	}
	replacementEnd := running
	replacementEnd.Kind, replacementEnd.Cause, replacementEnd.EventID = workflow.ExecutionEnded, workflow.ExecutionFailed, "replacement-ended"
	replacementEvent := executionEvent(t, replacementEnd)
	for range 2 {
		executionAdvance(t, f, Session{ObserveOnly: true}, replacementEvent)
		snapshot, err := f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		ledger := snapshot.State.Cost
		entry := ledger.Dispatches[replacement.Ref.ExecutionID]
		if len(ledger.Dispatches) != 2 || ledger.Dispatches[original.Ref.ExecutionID] != metered || entry.Source != workflow.CostTranscript ||
			entry.TotalInputTokens != 50 || entry.InputCacheHitTokens != 15 || entry.OutputTokens != 4 ||
			ledger.TotalInputTokens != 160 || ledger.InputCacheHitTokens != 45 || ledger.OutputTokens != 16 {
			t.Fatalf("replacement or replay changed the original execution costs: %+v", ledger)
		}
	}
}

func TestExecutionCostCompletesPartialUsageAndAcceptsNewOriginalEndEvidence(t *testing.T) {
	f, session := executionApplication(t, host.Codex)
	original := onlyExecution(t, executionAdvance(t, f, session))
	started := executionStarted(t, original)
	executionAdvance(t, f, session, executionEvent(t, started))
	transcript := filepath.Join(original.Directory, "usage.jsonl")
	f.dependencies.NativeUsageSource = func(provider, directory string, handle workflow.NativeHandle, request []byte) (string, error) {
		if provider != original.Provider || directory != original.Directory || !bytes.Equal(handle.Payload, started.Reference.Payload) || !bytes.Equal(request, original.Request) {
			return "", errors.New("usage lookup differs from the original execution")
		}
		return transcript, nil
	}
	first := `{"type":"token_usage_record","payload":{"response_id":"first","usage":{"input_tokens":5,"cached_input_tokens":1,"output_tokens":2}}}`
	second := `{"type":"token_usage_record","payload":{"response_id":"second","usage":{"input_tokens":8,"cached_input_tokens":2,"output_tokens":3}}}`
	third := `{"type":"token_usage_record","payload":{"response_id":"third","usage":{"input_tokens":10,"cached_input_tokens":3,"output_tokens":4}}}`
	incomplete := second[:len(second)-1]
	if err := os.WriteFile(transcript, []byte(first+"\n"+incomplete), 0600); err != nil {
		t.Fatal(err)
	}
	appendUsage := func(tail string) {
		t.Helper()
		file, err := os.OpenFile(transcript, os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, writeErr := file.WriteString(tail)
		if err := errors.Join(writeErr, file.Close()); err != nil {
			t.Fatal(err)
		}
	}
	ended := started
	ended.Kind, ended.Cause, ended.EventID = workflow.ExecutionEnded, workflow.ExecutionInterrupted, "original-ended"
	replacement := onlyExecution(t, executionAdvance(t, f, session, executionEvent(t, ended)))
	assertUsage := func(source string, input, output int64) {
		t.Helper()
		snapshot, err := f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		entry := snapshot.State.Cost.Dispatches[original.Ref.ExecutionID]
		if entry.Source != source || entry.TotalInputTokens != input || entry.OutputTokens != output ||
			(source == workflow.CostUnavailable) != (entry.Reason != "") ||
			snapshot.State.Cost.TotalInputTokens != input || snapshot.State.Cost.OutputTokens != output {
			t.Fatal("original usage was not recorded exactly once", entry, snapshot.State.Cost)
		}
		if _, charged := snapshot.State.Cost.Dispatches[replacement.Ref.ExecutionID]; charged {
			t.Fatal("the live replacement inherited original usage")
		}
	}
	assertUsage(workflow.CostUnavailable, 5, 2)
	appendUsage(second[len(incomplete):] + "\n")
	executionAdvance(t, f, session)
	assertUsage(workflow.CostTranscript, 13, 5)

	appendUsage(third + "\n")
	ended.EventID = "original-ended-with-additional-evidence"
	executionAdvance(t, f, session, executionEvent(t, ended))
	assertUsage(workflow.CostTranscript, 23, 9)
	executionAdvance(t, f, session, executionEvent(t, ended))
	assertUsage(workflow.CostTranscript, 23, 9)
}
