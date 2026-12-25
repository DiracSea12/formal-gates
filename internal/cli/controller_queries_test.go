package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
	"formal-gates/internal/settings"
)

func TestMCPSettingsReadsTheServingInstallation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	clearHostEnv(t)
	root := t.TempDir()
	startAdmittedEngineRun(t, root)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	admission, err := installation.ResolveEngineAdmission(root, "")
	if err != nil {
		t.Fatal(err)
	}
	platform := &settingsSelectionPlatform{descriptor: host.Descriptor{ID: "controller-options"}, root: root, target: admission.Target}
	if err := host.Register(platform); err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, settings.UserPath(home), `{"codexExecutable":"configured-cli"}`)
	mustWriteCLI(t, settings.ProjectPath(root), `{"capacity":19}`)
	settingsCommand(t, root, home, "save", "--name", "Selected")
	if _, err := settings.EditConfiguration(root, home, "project", "Selected", nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{}
		for _, node := range definition.ExecutionNodes() {
			c.Execution[node.ID] = settings.ExecutionChoice{Provider: platform.descriptor.ID, Model: "careful"}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := snapshotEngineRunTree(t, root, "writer-exclusive")
	call, close := serveToolConnection(t, []string{"--root", root, "--package-root", admission.Target}, false, nil)
	defer close()
	for _, tc := range []struct {
		input map[string]any
		args  []string
	}{
		{map[string]any{}, []string{"show"}},
		{map[string]any{"operation": "show", "gates": true}, []string{"show", "--gates"}},
		{map[string]any{"operation": "execution-options"}, []string{"execution-options"}},
		{map[string]any{"operation": "execution-options", "executionNode": "qa-blackbox", "platform": platform.descriptor.ID, "model": "Fast"}, []string{"execution-options", "--execution-node", "qa-blackbox", "--platform", platform.descriptor.ID, "--model", "Fast"}},
	} {
		tc.input["configuration"] = "Selected"
		result := call("settings", tc.input)
		got, expected := replyText(t, result), strings.TrimSpace(string(settingsCommand(t, root, home, append(tc.args, "--configuration", "Selected")...)))
		// The command line also lists the fields its editing commands select.
		expected, _, _ = strings.Cut(expected, "\n\n其他设置（field）：")
		if result["isError"] != false || got != expected || result["structuredContent"] != nil {
			t.Fatalf("MCP settings %v differed from CLI:\n%v\n%v", tc.input, result, expected)
		}
	}
	if !slices.Equal(platform.models, []string{""}) {
		t.Fatalf("expected one unscoped native catalogue read, got %q", platform.models)
	}
	if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, "writer-exclusive")) {
		t.Fatal("queries changed the run")
	}
}

func TestWorkflowDriveVerifiesOriginalReview(t *testing.T) {
	clearHostEnv(t)
	f, session := workerCallbackApplication(t, host.Codex, true)
	var expected app.ControlCandidate
	if err := readJSONFileInto(reviewVerificationCandidate(t, f, session), &expected); err != nil {
		t.Fatal(err)
	}
	serveArgs := []string{"--root", f.Root()}
	call, close := serveToolConnection(t, serveArgs, false, nil)
	work := replyWork(replyText(t, call("drive", map[string]any{})))
	if len(work) != 1 || work[0].kind != "VERIFY" {
		t.Fatal("missing original independent verification", work)
	}
	item := work[0].item
	for _, check := range review.RequiredVerificationChecks() {
		if !strings.Contains(work[0].message, check) {
			t.Fatal("the verification does not name each check it needs", check, work[0].message)
		}
	}
	statePath := filepath.Join(f.Root(), app.EngineNamespace, f.RunID(), "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	reply := map[string]any{"item": item, "verification": expected.Input.ReviewVerification.Verification}
	for _, invalid := range []map[string]any{{"item": item, "verification": []string{"only one check"}}, {"item": item, "verification": reply["verification"], "findings": []map[string]any{{"valid": true, "reason": "not in the report"}}}} {
		rejected := replyText(t, call("drive", map[string]any{"reply": invalid}))
		if !reflect.DeepEqual(replyWork(rejected), work) || !strings.Contains(rejected, "程序检查原文：答复未提交，") {
			t.Fatal("invalid reply lost its work or problem", rejected)
		}
		if after, err := os.ReadFile(statePath); err != nil || !bytes.Equal(before, after) {
			t.Fatal("an invalid reply changed the original run", err)
		}
	}
	close()
	// The first drive can advance accounting while leaving the same original review pending.
	current, err := f.PrepareControl(expected.Input)
	if err != nil || !reflect.DeepEqual(current.Event.Observation, expected.Event.Observation) {
		t.Fatal("drive changed the original evidence", err)
	}
	var output, diagnostics bytes.Buffer
	streams := testIO()
	streams.Stdout, streams.Stderr = &output, &diagnostics
	args := []string{"workflow", "drive", "--root", f.Root(), "--reply", string(mustJSON(t, reply))}
	if Run("formal-gates", args, streams) != 0 {
		t.Fatal("CLI could not resume verification", diagnostics.String())
	}
	if accepted, ok, err := f.RecordedControl(current); err != nil || !ok || accepted.Status != "ACCEPTED" {
		t.Fatal("reconnected reply lost the original evidence", accepted, err, current.Run.Revision, current.Event.ID, diagnostics.String())
	}
}

func TestDriveKeepsVerificationWithoutConfirmationWindow(t *testing.T) {
	clearHostEnv(t)
	f, session := workerCallbackApplication(t, host.Codex, true)
	var expected app.ControlCandidate
	if err := readJSONFileInto(reviewVerificationCandidate(t, f, session), &expected); err != nil {
		t.Fatal(err)
	}
	drive := func(reply map[string]any) string {
		t.Helper()
		args := []string{"workflow", "drive", "--root", f.Root()}
		if reply != nil {
			args = append(args, "--reply", string(mustJSON(t, reply)))
		}
		var out, diagnostics bytes.Buffer
		streams := testIO()
		streams.Stdout, streams.Stderr = &out, &diagnostics
		if code := Run("formal-gates", args, streams); code != 0 {
			t.Fatal("noninteractive drive failed", code, diagnostics.String())
		}
		return out.String()
	}
	task := replyWork(drive(nil))[0]
	reply := map[string]any{"item": task.item, "invalidReason": "原报告遗漏证据，请重审。"}
	requested := drive(reply)
	call, close := serveToolConnection(t, []string{"--root", f.Root()}, false, nil)
	resumed := replyText(t, call("drive", map[string]any{}))
	close()
	for _, result := range []string{requested, resumed} {
		work := replyWork(result)
		if len(work) != 1 {
			t.Fatal("missing original verification", result)
		}
		current := work[0]
		if current.kind != "VERIFY" || current.item != task.item || current.text != task.text ||
			!strings.Contains(current.message, "用户") || !strings.Contains(current.message, "专用窗口") || !strings.Contains(current.message, "正常核实") {
			t.Fatal("missing confirmation requirement or verification alternative", current)
		}
	}
	// The drives can advance accounting while the same review stays pending.
	current, err := f.PrepareControl(expected.Input)
	if err != nil {
		t.Fatal(err)
	}
	verified := drive(map[string]any{"item": task.item, "verification": expected.Input.ReviewVerification.Verification})
	accepted, settled, recordErr := f.RecordedControl(current)
	after, err := f.Show()
	if err != nil || recordErr != nil || !settled || accepted.Status != "ACCEPTED" || len(after.ReviewVerifications) != 0 || len(after.Review.Actions[0].Unadmitted) != 0 {
		t.Fatal("normal verification did not replace the unconfirmed invalidation", verified, err)
	}
}

func TestMCPQueriesRejectLocalFilesAndMutations(t *testing.T) {
	nativeReviewHome(t)
	root := t.TempDir()
	call, close := serveToolConnection(t, []string{"--root", root}, false, nil)
	defer close()
	for _, input := range []map[string]any{
		{"operation": "save"}, {"home": root}, {"operation": "execution-options", "platform": "codex"}, {"executionNode": "qa-blackbox"},
	} {
		if result := call("settings", input); result["isError"] != true {
			t.Fatal("non-query settings input accepted", result)
		}
	}
	for _, name := range []string{"run-id", "decision", "machine", "save-candidate", "root", "review-finding-reason"} {
		field := map[string]string{"name": name, "value": "--decision=-"}
		result := call("workflow_next", map[string]any{"fields": []any{field}})
		if result["isError"] != true || !strings.Contains(string(mustJSON(t, result)), name) {
			t.Fatal("unsafe or out-of-order field reached the run", name, result)
		}
	}
	for _, input := range []map[string]any{
		{"runId": "local"}, {"args": []string{"--machine"}}, {"run": 0}, {"fields": []any{map[string]any{"name": "choice"}}},
	} {
		if result := call("workflow_next", input); result["isError"] != true || strings.Contains(string(mustJSON(t, result)), "no unfinished engine run") {
			t.Fatal("invalid arguments reached the run", input, result)
		}
	}
	if _, err := os.Stat(settings.ProjectPath(root)); !os.IsNotExist(err) {
		t.Fatal("an invalid settings request wrote a configuration", err)
	}
}

func TestShellAccessErrorRoutesOnlyDeniedHostData(t *testing.T) {
	clearHostEnv(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	permission := &os.PathError{Op: "open", Path: filepath.Dir(settings.UserPath(home)), Err: os.ErrPermission}
	denied := fmt.Errorf("read user gates: %w", permission)
	if shellAccessError([]string{"settings", "show"}, IO{}, denied) != denied {
		t.Fatal("terminal was redirected to a host")
	}
	t.Setenv("CODEX_THREAD_ID", callbackOwnerSession)
	for _, tc := range []struct {
		args  []string
		entry string
	}{
		{[]string{"settings", "show", "--gates"}, `settings with operation="show"`},
		{[]string{"settings", "execution-options"}, `settings with operation="execution-options"`},
		{[]string{"config"}, "configure"},
		{[]string{"workflow", "start", "--precheck"}, "precheck_intake"},
		{[]string{"workflow", "select"}, "select_intake"},
		{[]string{"workflow", "start"}, "select_intake"},
		{[]string{"workflow", "next", "--request", "ABORT"}, "workflow_next"},
		{[]string{"workflow", "submit"}, "confirm_control"},
		{[]string{"workflow", "drive"}, "MCP tool drive"},
	} {
		got := shellAccessError(tc.args, IO{}, denied)
		if !errors.Is(got, permission) || !strings.Contains(got.Error(), "MCP tool") || !strings.Contains(got.Error(), tc.entry) {
			t.Fatal("missing original permission error or corresponding host entry", tc.args, got)
		}
	}
	for _, other := range []error{installation.ErrUnregisteredInstall, &os.PathError{Op: "open", Path: settings.ProjectPath(t.TempDir()), Err: os.ErrPermission}} {
		if shellAccessError([]string{"workflow", "next"}, IO{}, other) != other {
			t.Fatal("unrelated failure was relabeled", other)
		}
	}
	registry := &os.PathError{Op: "open", Path: filepath.Join(home, ".formal-gates", "registry.json"), Err: os.ErrPermission}
	for _, cause := range []error{workflowInstallationError{registry}, fmt.Errorf("%w: %w", installation.ErrUnregisteredInstall, registry)} {
		got := shellAccessError([]string{"workflow", "drive"}, IO{}, cause)
		if !errors.Is(got, registry) || !strings.Contains(got.Error(), "MCP tool drive") {
			t.Fatal("registry denial lost its cause or the original driver", got)
		}
	}
	for _, args := range [][]string{{"settings", "set"}, {"settings", "show", "--home", t.TempDir()}, {"workflow", "submit", "--worker-material", "1"}} {
		if shellAccessError(args, IO{}, denied) != denied {
			t.Fatal("unrelated operation redirected to a host query", args)
		}
	}
}
