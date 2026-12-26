//go:build windows

package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
	"formal-gates/internal/mcp"
)

func TestInstallUpgradeContinuesBothRunningWorkflows(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	first, session := workerCallbackApplication(t, host.Devin)
	root := first.Root()
	t.Setenv("WORKFLOW_HOST_BOUNDARY_PEER", "1")
	t.Setenv("WORKFLOW_HOST_BOUNDARY_CALLS", filepath.Join(root, ".gates", "supervisor-calls"))
	run, err := first.Show()
	if err != nil {
		t.Fatal(err)
	}
	registerWorkflowPeer(t, root, run.RunID)
	binding, err := app.UnfinishedRunAdmission(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := first.Dependencies().Start(app.StartOptions{
		Root: root, Admission: binding,
		Owner:   controllerBinding(root, session.Provider, session.Parent),
		Request: app.StartRequest{RunID: "another-run", VCS: "git", IntakeConfirmationReceipt: writerIntakeReceipt(t, root)},
	})
	if err != nil {
		t.Fatal(err)
	}
	workers := []workflow.ExecutionOperation{
		workflowBoundaryStart(t, first, host.Devin),
		workflowBoundaryStart(t, second, host.Devin),
	}
	report := installation.InstallReport{Registry: binding.RegistryPath}
	for _, op := range workers {
		workflowBoundarySingleLaunch(t, root, op)
		report.ReboundRuns = append(report.ReboundRuns, installation.InstallReboundRun{
			InstallationRun: app.InstallationRun{Root: root, RunID: op.Ref.RunID},
			RecordID:        binding.InstalledTargetIdentity,
			Generation:      binding.Generation,
		})
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	var consumers sync.WaitGroup
	defer func() {
		cancel()
		consumers.Wait()
	}()
	caller := runController(t, first)
	dependencies, services := nativePeerDependencies()
	streams := IO{
		Context: ctx, Application: dependencies, Services: services, nativeCall: &caller,
		consumerContext: ctx, consumerWaits: &consumers, consumerRuns: &sync.Map{},
	}
	continued, err := continueInstallUpgrade(streams, report, workflowExecutableInfo(os.Args[0]), "")
	if err != nil || len(continued) != 2 {
		t.Fatal("upgrade did not resume both runs while their workers were busy", err, len(continued))
	}
	for _, op := range workers {
		result := continued[root+"\x00"+op.Ref.RunID]
		if result.Run.RunID != op.Ref.RunID || !harness.NativeJobAlive(op.Directory) {
			t.Fatal("upgrade lost the running worker", op.Ref, result.Run.RunID)
		}
	}
	finish := func(f *app.Application, op workflow.ExecutionOperation) {
		t.Helper()
		mustWriteCLI(t, filepath.Join(op.Directory, "release"), "finish the original execution\n")
		workflowBoundaryWait(t, func() bool {
			current, err := f.Show()
			return err == nil && len(current.RecoveryRecords) == 1 && current.RecoveryRecords[0].AttemptID == op.Ref.AttemptID
		}, "recovery of "+op.Ref.RunID)
		workflowBoundarySingleLaunch(t, root, op)
	}
	finish(second, workers[1])
	finish(first, workers[0])
}

// upgradedServiceWire connects the test to a workflow service as its host.
// The last function installs a new program while the service keeps running.
func upgradedServiceWire(t *testing.T, root string) (func(any), func() map[string]any, func(string)) {
	t.Helper()
	t.Setenv("FORMAL_GATES_CONFIRMATION_SERVE_PEER", "1")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	image, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	launcher := filepath.Join(directory, "launcher.exe")
	if err := os.WriteFile(launcher, image, 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	command := exec.CommandContext(ctx, launcher, "workflow", "serve", "--root", root)
	feed, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var diagnostics bytes.Buffer
	command.Stderr = &diagnostics
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		defer cancel()
		_ = feed.Close()
		if err := command.Wait(); err != nil {
			t.Error(err, diagnostics.String())
		}
	})
	encoder, decoder := json.NewEncoder(feed), json.NewDecoder(output)
	send := func(frame any) {
		t.Helper()
		if err := encoder.Encode(frame); err != nil {
			t.Fatal(err)
		}
	}
	read := func() map[string]any {
		t.Helper()
		var frame map[string]any
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		return frame
	}
	publish := func(name string) {
		t.Helper()
		next := filepath.Join(directory, name+".exe")
		if err := os.Link(launcher, filepath.Join(directory, "retired-"+name+".exe")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(next, append(bytes.Clone(image), []byte(name)...), 0700); err != nil {
			t.Fatal(err)
		}
		if err := atomicfile.Replace(next, launcher); err != nil {
			t.Fatal(err)
		}
	}
	return send, read, publish
}

func TestDisplayReceiptReturnsToItsRetiredSuccessor(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	_, root, _ := workflowHostBoundaryFixture(t, true)
	t.Setenv("WORKFLOW_HOST_BOUNDARY_PEER", "")
	caller, _ := projectConfirmationFixture(t, root)
	config := filepath.Join(root, ".gates", "config.json")
	before, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	send, read, publish := upgradedServiceWire(t, root)
	send(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{
		"clientInfo": map[string]string{"name": "codex-mcp-client"}, "protocolVersion": "2025-11-25",
		"capabilities": map[string]any{
			"extensions":  map[string]any{"io.modelcontextprotocol/ui": map[string]any{"mimeTypes": []string{"text/html;profile=mcp-app"}}},
			"elicitation": map[string]any{"form": map[string]any{}},
		},
	}})
	read()
	call := func(id int, tool string, args, metadata map[string]any) {
		send(map[string]any{"id": id, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args, "_meta": metadata}})
	}
	preview := map[string]any{"configuration": "parallel", "flowNode": "qa", "enabled": false}
	original := map[string]any{"x-codex-turn-metadata": map[string]string{"thread_id": caller.Session, "turn_id": caller.Turn}}
	publish("successor")
	call(3, "configure_conversation", preview, original)
	frame := read()
	result := frame["result"].(map[string]any)
	meta, _ := result["_meta"].(map[string]any)
	display, _ := meta[workflowConfirmationMetadata].(map[string]any)
	body, _ := display["body"].(string)
	token, _ := display["receipt"].(string)
	delete(result, "_meta")
	if frame["method"] != nil || token == "" || !strings.Contains(body, "关闭后续节点") ||
		bytes.Contains(mustJSON(t, result), []byte(token)) {
		t.Fatal("the original host did not receive the successor's private display", frame)
	}
	publish("next")
	call(4, "configure_conversation", preview, original)
	if got := read(); got["id"] != float64(4) || got["result"].(map[string]any)["isError"] == true {
		t.Fatal("the next program did not accept ordinary calls", got)
	}
	receipt := map[string]any{"receipt": token}
	call(5, workflowConfirmationReceiptTool, receipt, map[string]any{"threadId": "another-conversation"})
	if rejected := read(); rejected["method"] != nil || rejected["result"].(map[string]any)["isError"] != true {
		t.Fatal("another conversation reached the original form", rejected)
	}
	desktop := map[string]any{"threadId": caller.Session}
	call(6, workflowConfirmationReceiptTool, receipt, desktop)
	window := read()
	if window["method"] != "elicitation/create" {
		t.Fatal("the retired successor did not open its original native form", window)
	}
	assertStandardConfirmationSchema(t, window["params"].(map[string]any)["requestedSchema"].(map[string]any))
	send(map[string]any{"id": window["id"], "result": map[string]any{"action": "cancel"}})
	if settled := read(); settled["id"] != float64(6) || settled["method"] != nil ||
		!strings.Contains(replyText(t, settled["result"].(map[string]any)), "用户没有同意这次修改") {
		t.Fatal("the original form cancellation was lost on the relay", settled)
	}
	call(7, workflowConfirmationReceiptTool, receipt, desktop)
	if replay := read(); replay["method"] != nil || !inactiveDisplayReply(replay) {
		t.Fatal("the original form opened again or reported a live failure after cancellation", replay)
	}
	if after, err := os.ReadFile(config); err != nil || !bytes.Equal(before, after) {
		t.Fatal("the cancelled confirmation changed the original configuration", err)
	}
	t.Run("existing connection without display relay", func(t *testing.T) {
		t.Setenv(connectedWorkflowProgram, strconv.Itoa(os.Getpid()))
		request, receive, _, finish := desktopConfirmationWire(t, root, "")
		defer finish()
		request(2, "tools/call", map[string]any{"name": "configure_conversation", "arguments": preview, "_meta": original})
		frame := receive()
		result := frame["result"].(map[string]any)
		if frame["method"] != nil || result["_meta"] != nil || result["isError"] != false ||
			!strings.Contains(quotedText(replyText(t, result)), "关闭后续节点") {
			t.Fatal("a peer without the display relay lost its original pending decision", frame)
		}
	})
}

func TestUpgradedServicesRecordTheOriginalHost(t *testing.T) {
	for upgrades := 1; upgrades <= 2; upgrades++ {
		t.Run(fmt.Sprintf("upgrades=%d", upgrades), func(t *testing.T) {
			f, root, streams := claudeConsumer(t)
			view, err := consumeWorkflow(streams, f, root, "native-consumer")
			if err != nil {
				t.Fatal(err)
			}
			op := nativeConsumerOperation(t, view)
			writeClaudeSession(t, op.Parent, root)
			send, read, publish := upgradedServiceWire(t, root)
			send(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{}}})
			read()
			record := func(id int, evidence harness.NativeEvidenceRecord) {
				t.Helper()
				send(map[string]any{"id": id, "method": "tools/call", "params": claudeRecordCall(root, op, evidence)})
				if result, _ := read()["result"].(map[string]any); result == nil || result["isError"] == true {
					t.Fatal("the upgraded service refused the worker call", result)
				}
			}
			for upgrade := range upgrades {
				publish(fmt.Sprintf("upgrade-%d", upgrade))
				record(2+upgrade, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Read: "events"})
			}
			record(2+upgrades, harness.NativeEvidenceRecord{RequestDigest: op.RequestDigest, Event: claudeTurnStart(t), Offset: new(int64)})
			if recorded := recordedHostProcess(t, op); recorded != os.Getpid() {
				t.Fatalf("the upgraded service recorded %d as the host instead of %d", recorded, os.Getpid())
			}
		})
	}
}

func TestWorkflowProgramReplacementDrainsTheOriginalConsumer(t *testing.T) {
	t.Setenv("FORMAL_GATES_REPAIR_PROGRAM_PEER", "1")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	root := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	image, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(root, installTestBinaryName())
	if err := os.WriteFile(launcher, image, 0o700); err != nil {
		t.Fatal(err)
	}
	programs := workflowPrograms{ctx: ctx, channel: &mcp.HostChannel{}, root: root, diagnostics: io.Discard,
		current: map[string]*workflowProgram{}, live: map[*workflowProgram]bool{}}
	t.Cleanup(func() { cancel(); programs.close() })
	program, err := programs.latest(ctx, launcher)
	if err != nil {
		t.Fatal(err)
	}
	originalScope := root + "\x00original-run"
	scope := workflowProgramScope(originalScope)
	lease := workflowProgramOwner{Scope: scope, Generation: 16}
	var originalConsumers sync.Map
	originalConsumers.Store(originalScope, &workflowConsumer{generation: lease.Generation})
	if !workflowConsumerOwnsScope(&originalConsumers, scope, lease.Generation) {
		t.Fatal("the host connection did not identify the original project scope")
	}
	leaseBody, _ := json.Marshal(lease)
	if _, err := program.callPinned(ctx, workflowProgramCall{Tool: "fixture_program_owner", Arguments: leaseBody}); err != nil {
		t.Fatal(err)
	}
	completed := filepath.Join(root, "replacement.exe")
	if err := os.WriteFile(completed, append(image, []byte("replacement image")...), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(launcher, filepath.Join(root, "retired.exe")); err != nil {
		t.Fatal(err)
	}
	if err := atomicfile.Replace(completed, launcher); err != nil {
		t.Fatal(err)
	}
	handoff := workflowProgramCall{Launcher: launcher, Tool: "worker", Arguments: json.RawMessage(`{"material":"original all the way through"}`)}
	handoffBody, _ := json.Marshal(handoff)
	oldOwner := programs.owner(scope, lease.Generation, "")
	if oldOwner != program {
		t.Fatal("unaffected work lost the original program before replacement")
	}
	result, err := oldOwner.callPinned(ctx, workflowProgramCall{Tool: "fixture_program_call", Arguments: handoffBody})
	resumed, err := workflowProgramReply(result, err)
	if err != nil || !strings.Contains(resumed.Text, "original all the way through") {
		t.Fatalf("the pipe did not execute the installed successor: %s, %v", result, err)
	}
	handoff.Tool = "fixture_private_result"
	handoffBody, _ = json.Marshal(handoff)
	oldOwner = programs.owner(scope, lease.Generation, "")
	if oldOwner == nil {
		t.Fatal("the original consumer lost its replacement route")
	}
	result, err = oldOwner.callPinned(ctx, workflowProgramCall{Tool: "fixture_program_call", Arguments: handoffBody})
	privateResult, err := workflowProgramReply(result, err)
	if err != nil || privateResult.Metadata["display"] != "private candidate" || strings.Contains(privateResult.Text, "private candidate") {
		t.Fatalf("the replacement lost or exposed the private result: %s, %v", result, err)
	}
	latest, err := programs.latest(ctx, launcher)
	if err != nil {
		t.Fatal(err)
	}
	latest.release()
	if latest == program || !program.running() || programs.owner(scope, lease.Generation+1, "") != nil {
		t.Fatal("replacement lost the unaffected work or could receive another generation's request")
	}
	lease.Release = true
	leaseBody, _ = json.Marshal(lease)
	oldOwner = programs.owner(scope, lease.Generation, "")
	if oldOwner != program {
		t.Fatal("the original consumer was detached before its release")
	}
	if _, err := oldOwner.callPinned(ctx, workflowProgramCall{Tool: "fixture_program_owner", Arguments: leaseBody}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-program.done:
	case <-ctx.Done():
		t.Fatal("the replaced image stayed active after its original consumer finished")
	}
	if !latest.running() {
		t.Fatal("retiring original work closed the current program")
	}
}

func TestWorkflowExecutableKeepsMappedImageIdentity(t *testing.T) {
	const childMarker = "FORMAL_GATES_TEST_MAPPED_LAUNCHER"
	if os.Getenv(childMarker) == "1" {
		path, snapshot := workflowExecutable()
		if path == "" || snapshot == nil {
			t.Fatal("running image identity is unavailable")
		}
		fmt.Fprintln(os.Stdout, "original image running")
		_, _ = io.Copy(io.Discard, os.Stdin)
		if sameWorkflowExecutable(snapshot, path) {
			t.Fatal("mapped original image was identified as the replacement")
		}
		return
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	launcher := filepath.Join(root, "launcher.exe")
	replacement := filepath.Join(root, "prepared.exe")
	if err := os.WriteFile(launcher, body, 0700); err != nil {
		t.Fatal(err)
	}
	next := append(bytes.Clone(body), []byte("replacement executable image")...)
	if err := os.WriteFile(replacement, next, 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, launcher, "-test.run=^TestWorkflowExecutableKeepsMappedImageIdentity$")
	child.Env = append(os.Environ(), childMarker+"=1")
	input, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			cancel()
			_ = child.Wait()
		}
	}()
	stdout := bufio.NewReader(output)
	if line, err := stdout.ReadString('\n'); err != nil || line != "original image running\n" {
		t.Fatalf("original launcher did not become ready: %q %v", line, err)
	}
	if err := os.Link(launcher, filepath.Join(root, "retired.exe")); err != nil {
		t.Fatal(err)
	}
	if err := atomicfile.Replace(replacement, launcher); err != nil {
		t.Fatal(err)
	}
	current, err := os.ReadFile(launcher)
	originalHash, replacementHash := sha256.Sum256(body), sha256.Sum256(next)
	if err != nil || sha256.Sum256(current) != replacementHash || originalHash == replacementHash {
		t.Fatal("stable launcher did not publish the distinct replacement image", err)
	}
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	reply, err := io.ReadAll(stdout)
	if err != nil {
		t.Fatal(err)
	}
	waitErr := child.Wait()
	waited = true
	if waitErr != nil {
		t.Fatalf("original launcher could not distinguish the replacement: %v\n%s", waitErr, reply)
	}
	t.Logf("mapped original %x differs from the published launcher %x", originalHash, replacementHash)
}
