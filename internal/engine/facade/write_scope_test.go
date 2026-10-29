package facade

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"sync"
	"testing"

	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/vcs"
	"os/exec"
)

var publicHookRuntime struct {
	once   sync.Once
	binary []byte
	err    error
}

// publicHookBinary installs the complete product command, whose public
// "hook decide" entry is what host write hooks invoke.
func publicHookBinary(t *testing.T) string {
	t.Helper()
	name := "formal-gates"
	if goruntime.GOOS == "windows" {
		name += ".exe"
	}
	publicHookRuntime.once.Do(func() {
		source, err := filepath.Abs("../../..")
		if err != nil {
			publicHookRuntime.err = err
			return
		}
		directory, err := os.MkdirTemp("", "formal-gates-hook-")
		if err != nil {
			publicHookRuntime.err = err
			return
		}
		defer os.RemoveAll(directory)
		binary := filepath.Join(directory, name)
		command := exec.Command("go", "build", "-o", binary, "./cmd/formal-gates")
		command.Dir = source
		if output, err := command.CombinedOutput(); err != nil {
			publicHookRuntime.err = fmt.Errorf("build public command: %w: %s", err, output)
			return
		}
		publicHookRuntime.binary, publicHookRuntime.err = os.ReadFile(binary)
	})
	if publicHookRuntime.err != nil {
		t.Fatal(publicHookRuntime.err)
	}
	binary := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(binary, publicHookRuntime.binary, 0700); err != nil {
		t.Fatal(err)
	}
	return binary
}

func TestWriteScopeUsesIssuedEngineWorkAndOwnerSession(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	sum := sha256.Sum256([]byte(validationDocument))
	receipt := testReceipt()
	receipt.RequirementRevision = hex.EncodeToString(sum[:])
	receipt.Artifacts[0].Revision = receipt.RequirementRevision
	f, run, err := semanticValidationFacade(t, StartOptions{Root: root, Capacity: 16, Owner: OwnerBinding{Session: "owner-session"}, Admission: testAdmission(t, root, "scope-owner", "sha256:scope-package", DefaultProvider), Request: StartRequest{RunID: "scope", Provider: DefaultProvider, BaseSnapshot: base, IntakeConfirmationReceipt: receipt}})
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{t: t, f: f, run: run, revision: receipt.RequirementRevision, provider: DefaultProvider, git: vcs.New(root, nil), mockNative: true}
	binary := publicHookBinary(t)
	decision := func(session, role, path string) struct {
		Decision   string `json:"decision"`
		Permission string `json:"permission"`
	} {
		t.Helper()
		payload, err := json.Marshal(map[string]any{"tool_name": "Write", "tool_input": map[string]any{"file_path": filepath.Join(root, path)}, "cwd": root, "session_id": session, "agent_type": role})
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(binary, "hook", "decide")
		cmd.Stdin = bytes.NewReader(payload)
		output, runErr := cmd.CombinedOutput()
		var exit *exec.ExitError
		if runErr != nil && !errors.As(runErr, &exit) {
			t.Fatalf("public hook: %v %s", runErr, output)
		}
		actualExit := 0
		if exit != nil {
			actualExit = exit.ExitCode()
		}
		if actualExit != 0 && actualExit != 2 {
			t.Fatalf("generic hook process exit=%d response=%s", actualExit, output)
		}
		var result struct {
			Decision   string `json:"decision"`
			Permission string `json:"permission"`
		}
		if err := json.Unmarshal(output, &result); err != nil {
			t.Fatalf("hook response: %v %s", err, output)
		}
		wantExit := 0
		if result.Permission == "deny" {
			wantExit = 2
		}
		if actualExit != wantExit {
			t.Fatalf("generic hook protocol exit=%d want=%d response=%s", actualExit, wantExit, output)
		}
		return result
	}
	predev, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	gotPredev := decision("owner-session", "", "app.go")
	t.Logf("pre-development hook=%+v phase=%s issuedBindings=%+v", gotPredev, predev.State.Phase, predev.State.DispatchBindings)
	if gotPredev.Decision != "approve" {
		t.Fatal("pre-development owner scope blocked ordinary work")
	}
	d.drive()
	d.submit(protocol.Event{Kind: protocol.KindOperatorObservation, Observation: &protocol.OperatorObservationPayload{Subject: d.revision, Validation: &protocol.ValidationObservation{Kind: "REQUIREMENT", RequirementRevision: d.revision, Document: validationDocument}}})
	passPreDevelopmentReviews(t, d, commandPlan())
	d.control(protocol.ControlConfirmTopology, "no-split", protocol.ReviewDecisionPayload{Topology: &protocol.TopologyDecision{Decision: "no-split", Note: "one command"}})
	d.confirmRoute(routeDecisionForGates([]string{"blackbox"}))
	d.drive()
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.State.OwnerSession != "owner-session" || !snapshot.State.DevelopmentStarted() {
		t.Fatal("bootstrap scope or issued development fact is missing")
	}
	if _, _, _, _, _, metered := f.engine.OwnerCostFacts(); metered {
		t.Fatal("session-only scope invented a metering source")
	}
	if got := decision("owner-session", "", "app.go"); got.Decision != "block" {
		t.Fatal("owner bypassed the current engine development wall")
	}
	if got := decision("another-session", "", "app.go"); got.Decision != "approve" {
		t.Fatal("another conversation was incorrectly owner-scoped")
	}
	if got := decision("owner-session", "", "requirements.md"); got.Decision != "approve" {
		t.Fatal("confirmed document path exemption was lost")
	}
	if got := decision("owner-session", "product-review", "app.go"); got.Decision != "block" {
		t.Fatal("reviewer bypassed the current engine wall")
	}
	if got := decision("owner-session", "development-worker", "app.go"); got.Decision != "approve" {
		t.Fatal("issued development role was blocked")
	}
	before, err := os.ReadFile(filepath.Join(f.stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Show(); err != nil {
		t.Fatal(err)
	}
	if got := decision("owner-session", "", "app.go"); got.Decision != "block" {
		t.Fatal("reopen lost owner write scope")
	}
	after, err := os.ReadFile(filepath.Join(f.stateDir, "state.json"))
	if err != nil || string(before) != string(after) {
		t.Fatal("auxiliary scope observation wrote authority")
	}
}

func TestCarriedDevelopmentKeepsPublicWriteScope(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "quality")
	binary := publicHookBinary(t)
	observe := func(role, want string) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"tool_name": "Write", "tool_input": map[string]any{"file_path": filepath.Join(d.f.root, "app.go")}, "cwd": d.f.root, "agent_type": role})
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(binary, "hook", "decide")
		cmd.Stdin = bytes.NewReader(body)
		output, runErr := cmd.CombinedOutput()
		var exit *exec.ExitError
		if runErr != nil && !errors.As(runErr, &exit) {
			t.Fatal(runErr)
		}
		var response struct {
			Decision string `json:"decision"`
		}
		if err := json.Unmarshal(output, &response); err != nil {
			t.Fatalf("hook response: %v %s", err, output)
		}
		wantExit := 0
		if want == "block" {
			wantExit = 2
		}
		code := 0
		if exit != nil {
			code = exit.ExitCode()
		}
		if response.Decision != want || code != wantExit {
			t.Fatalf("role %q decision=%s exit=%d want=%s/%d", role, response.Decision, code, want, wantExit)
		}
	}
	before := driverState(t, d)
	if !before.DevelopmentStarted() {
		t.Fatal("initial issued development scope missing")
	}
	for _, role := range []string{"", "product-review"} {
		observe(role, "block")
	}
	confirmValidationWork(d, "")
	after := driverState(t, d)
	if before.RequirementRevision() == after.RequirementRevision() || !after.DevelopmentStarted() {
		t.Fatal("confirmed CARRY lost development scope")
	}
	if !reflect.DeepEqual(before.DispatchBindings, after.DispatchBindings) {
		t.Fatal("CARRY rewrote original issued bindings")
	}
	statePath := filepath.Join(d.f.stateDir, "state.json")
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	d.reopen()
	for _, role := range []string{"", "product-review"} {
		observe(role, "block")
	}
	got, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(raw, got) {
		t.Fatal("scope/reopen query changed authority", err)
	}
	action, _ := planBatchAction(d, "command")
	confirmValidationDocument(d, action, nil, validationDocument+"\n\n")
	replaced := driverState(t, d)
	if replaced.DevelopmentStarted() {
		t.Fatal("REDO retained obsolete development scope before replacement issue")
	}
	for _, role := range []string{"", "product-review"} {
		observe(role, "approve")
	}
}
