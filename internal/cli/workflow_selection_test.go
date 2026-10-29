package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/validate"
)

func TestWorkflowReentrySelectsExistingRunWithoutCopyingIdentity(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	before := snapshotEngineRunTree(t, root, "writer-exclusive")
	for _, entry := range []string{"show", "status", "next"} {
		var out, stderr bytes.Buffer
		if code := Run("formal-gates", []string{"workflow", entry, "--root", root}, IO{Stdout: &out, Stderr: &stderr}); code != 0 {
			t.Fatal(entry, stderr.String())
		}
		var view map[string]any
		if json.Unmarshal(out.Bytes(), &view) != nil || view["runId"] != "writer-exclusive" || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, "writer-exclusive")) {
			t.Fatal("read-only reentry changed authority or selected another run", entry, out.String())
		}
	}
	var out, stderr bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "drive", "--root", root, "--single-step"}, IO{Stdout: &out, Stderr: &stderr}); code != 0 {
		t.Fatal("drive did not reenter its existing run", stderr.String())
	}
	var prepared struct {
		Position int `json:"confirmationCandidate"`
	}
	var nextOut, nextErr bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "next", "--root", root, "--request", "ABORT"}, IO{Stdout: &nextOut, Stderr: &nextErr}); code != 0 {
		t.Fatal("reentry preparation failed", nextErr.String())
	}
	if err := json.Unmarshal(nextOut.Bytes(), &prepared); err != nil || prepared.Position < 1 {
		t.Fatal("reentry preparation did not publish an input position", nextOut.String())
	}
	out.Reset()
	// 中断是用户专属控制；--conversation 表示用户已在对话中作出该决定。
	if code := Run("formal-gates", []string{"workflow", "submit", "--root", root, "--confirmation-candidate", strconv.Itoa(prepared.Position), "--conversation", "--single-step"}, IO{Stdout: &out, Stderr: &stderr}); code != 0 {
		t.Fatal("active request required a copied run ID", stderr.String())
	}
	run, err := f.Show()
	if err != nil || len(run.PendingAsks) != 1 || run.PendingAsks[0].Control != "ABORT" {
		t.Fatal("request reached another run or was not accepted", err)
	}
}

func TestWorkflowUpgradeKeepsRunsSelectableAndDamagedInstallKeepsBarriers(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	startAdmittedEngineRun(t, root)
	oldID := "writer-exclusive"
	body, err := os.ReadFile(filepath.Join(root, facade.EngineNamespace, oldID, "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	var request facade.StartRequest
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatal(err)
	}
	installedTarget := request.AdmissionTarget
	var installation validate.InstallReport
	if err := readJSONFileInto(request.AdmissionRegistryPath+".install.json", &installation); err != nil {
		t.Fatal(err)
	}
	source := installation.Targets[0].SourceRoot
	mustWriteCLI(t, filepath.Join(source, "README.md"), "Updated installed documentation.\n")
	for _, bootstrap := range []bool{false, true} {
		args := []string{"install", "--source", source, "--host", "zcode", "--scope", "global", "--force"}
		if bootstrap {
			args = append(args, "--bootstrap")
		}
		var out, stderr bytes.Buffer
		if code := Run("formal-gates", args, IO{Stdout: &out, Stderr: &stderr}); code != 0 {
			t.Fatal("normal installation update failed", stderr.String())
		}
	}
	// 重装后活动 run 不归当前安装接管；只读屏障与 run 证据保持不变。
	oldBefore := snapshotEngineRunTree(t, root, oldID)
	for _, entry := range []string{"show", "status", "next", "drive"} {
		var out, stderr bytes.Buffer
		args := []string{"workflow", entry, "--root", root, "--run-id", oldID}
		if entry == "drive" {
			args = append(args, "--single-step")
		}
		if code := Run("formal-gates", args, IO{Stdout: &out, Stderr: &stderr}); code == 0 || !strings.Contains(stderr.String(), "UNSUPPORTED_RUN_VERSION") {
			t.Fatalf("reinstalled %s accepted original active run: %d %s", entry, code, stderr.String())
		}
	}
	if !reflect.DeepEqual(oldBefore, snapshotEngineRunTree(t, root, oldID)) {
		t.Fatal("reinstall changed original active run evidence")
	}
	var out, stderr bytes.Buffer
	admission, err := validate.ResolveEngineAdmission(root, "")
	if err != nil {
		t.Fatal(err)
	}
	request = facade.StartRequest{RunID: "current-run", BaseSnapshot: request.BaseSnapshot, Provider: admission.Provider, DefinitionSource: request.DefinitionSource, DefinitionDigest: request.DefinitionDigest, IntakeConfirmationReceipt: request.IntakeConfirmationReceipt}
	a := &facade.Admission{RegistryPath: admission.RegistryPath, Target: admission.Target, Provider: admission.Provider, PackageDigest: admission.PackageDigest, InstalledTargetIdentity: admission.RecordID, Generation: admission.Generation, Lease: admission.Lease, Token: admission.Token}
	if _, _, err := facade.Start(facade.StartOptions{Root: root, ArtifactRoot: root, Request: request, Admission: a, VCSRunner: frozenGitRunner{}}); err != nil {
		t.Fatal(err)
	}
	currentBefore := snapshotEngineRunTree(t, root, request.RunID)
	out.Reset()
	stderr.Reset()
	if code := Run("formal-gates", []string{"workflow", "show", "--root", root}, IO{Stdout: &out, Stderr: &stderr}); code != 0 {
		t.Fatal("upgraded runs blocked the selection list", stderr.String())
	}
	var choices struct {
		Runs []map[string]any `json:"runs"`
	}
	if err := json.Unmarshal(out.Bytes(), &choices); err != nil || len(choices.Runs) != 2 || choices.Runs[0]["runId"] != request.RunID || choices.Runs[1]["runId"] != oldID {
		t.Fatal("upgraded run lost its position", err, out.String())
	}
	if _, present := choices.Runs[1]["diagnostic"]; present {
		t.Fatal("run selection exposed a full raw diagnostic")
	}
	if choices.Runs[1]["available"] != false || !strings.Contains(choices.Runs[1]["error"].(string), "UNSUPPORTED_RUN_VERSION") {
		t.Fatal("original active run lost its version barrier", choices.Runs[1])
	}
	if choices.Runs[0]["available"] == false {
		t.Fatal("current installation run was blocked before package damage", choices.Runs[0])
	}
	// 损坏当前安装包后，各 run 保留各自安装屏障，位置与只读选择不变。
	mustWriteCLI(t, filepath.Join(installedTarget, "README.md"), "damaged current installed payload\n")
	out.Reset()
	stderr.Reset()
	if code := Run("formal-gates", []string{"workflow", "show", "--root", root}, IO{Stdout: &out, Stderr: &stderr}); code != 0 {
		t.Fatal("damaged install blocked the selection list", stderr.String())
	}
	choices.Runs = nil
	if err := json.Unmarshal(out.Bytes(), &choices); err != nil || len(choices.Runs) != 2 || choices.Runs[0]["runId"] != request.RunID || choices.Runs[1]["runId"] != oldID {
		t.Fatal("unavailable run lost its position", err, out.String())
	}
	if choices.Runs[0]["available"] != false || !strings.Contains(choices.Runs[0]["error"].(string), "digest is stale") {
		t.Fatal("current run lost stale digest barrier", choices.Runs[0])
	}
	if choices.Runs[1]["available"] != false {
		t.Fatal("original active run became selectable after package damage", choices.Runs[1])
	}
	oldBarrier := choices.Runs[1]["error"].(string)
	if !strings.Contains(oldBarrier, "UNSUPPORTED_RUN_VERSION") && !strings.Contains(oldBarrier, "UNREGISTERED_INSTALL") {
		t.Fatal("original active run lost installation barrier after package damage", choices.Runs[1])
	}
	for _, tc := range []struct {
		position string
		want     string
	}{
		{"1", "digest is stale"},
		{"2", oldBarrier},
	} {
		out.Reset()
		stderr.Reset()
		if code := Run("formal-gates", []string{"workflow", "show", "--root", root, "--run", tc.position}, IO{Stdout: &out, Stderr: &stderr}); code == 0 || !strings.Contains(stderr.String(), strings.TrimSpace(tc.want)) {
			t.Fatal("selected run did not use its original admission", tc.position, code, out.String(), stderr.String())
		}
	}
	if !reflect.DeepEqual(oldBefore, snapshotEngineRunTree(t, root, oldID)) || !reflect.DeepEqual(currentBefore, snapshotEngineRunTree(t, root, request.RunID)) {
		t.Fatal("listing or selection changed a run")
	}
}

func TestWorkflowRetiredRunReplaysAfterInstallationUpdate(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	requestPath := filepath.Join(root, facade.EngineNamespace, "writer-exclusive", "request.json")
	var request facade.StartRequest
	if err := readJSONFileInto(requestPath, &request); err != nil {
		t.Fatal(err)
	}
	candidate, err := f.PrepareControl(facade.ControlInput{Request: protocol.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := submitCLIControlWithHost(t, f, candidate); err != nil {
		t.Fatal(err)
	}
	candidate, err = f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "abort", Reason: "Stop this local fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := submitCLIControlWithHost(t, f, candidate); err != nil {
		t.Fatal(err)
	}
	run, err := f.Drive()
	if err != nil || run.Status != "ABORTED" {
		t.Fatal(run.Status, err)
	}
	// The same public consumer owns its existing local lock before the update.
	var initial, initialError bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "drive", "--root", root, "--run", "1", "--machine"}, IO{Stdout: &initial, Stderr: &initialError}); code != 0 {
		t.Fatal(initialError.String())
	}
	before := snapshotEngineRunTree(t, root, "writer-exclusive")
	var installation validate.InstallReport
	if err := readJSONFileInto(request.AdmissionRegistryPath+".install.json", &installation); err != nil {
		t.Fatal(err)
	}
	source := installation.Targets[0].SourceRoot
	mustWriteCLI(t, filepath.Join(source, "README.md"), "Updated installed documentation.\n")
	for _, bootstrap := range []bool{false, true} {
		args := []string{"install", "--source", source, "--host", "zcode", "--scope", "global", "--force"}
		if bootstrap {
			args = append(args, "--bootstrap")
		}
		var out, stderr bytes.Buffer
		if code := Run("formal-gates", args, IO{Stdout: &out, Stderr: &stderr}); code != 0 {
			t.Fatal(stderr.String())
		}
	}
	for _, entry := range []string{"show", "status", "next", "drive"} {
		var out, stderr bytes.Buffer
		args := []string{"workflow", entry, "--root", root, "--run", "1"}
		if entry == "drive" {
			args = append(args, "--machine")
		}
		if code := Run("formal-gates", args, IO{Stdout: &out, Stderr: &stderr}); code != 0 {
			t.Fatal("retired run failed after normal update", entry, stderr.String())
		}
		if !strings.Contains(out.String(), "COMPLETE") && !strings.Contains(out.String(), "ABORTED") {
			t.Fatal("lost terminal projection", entry, out.String())
		}
		if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, "writer-exclusive")) {
			t.Fatal("replay changed terminal authority", entry)
		}
	}
	var controlOut, controlError bytes.Buffer
	// 升级后终态 run 仍可只读重放，但只接纳其账本里已记录的事件；
	// 新的控制写入不属于该终态账本，必须在写入前拒绝。
	if code := Run("formal-gates", []string{"workflow", "submit", "--root", root, "--run", "1", "--single-step"}, IO{Stdin: strings.NewReader(`{"request":"ABORT"}`), Stdout: &controlOut, Stderr: &controlError}); code == 0 || !strings.Contains(controlError.String(), "STALE_FENCING_TOKEN") {
		t.Fatal("retired read granted a new control writer", controlOut.String(), controlError.String())
	}
	if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, "writer-exclusive")) {
		t.Fatal("rejected control changed original terminal authority")
	}
	// 重装后不接管遗留写路径；终态证据与 intent 保持原样，只读回放仍可达。
	intent := filepath.Join(root, facade.EngineNamespace, "writer-exclusive", "terminal-summary.intent.json")
	mustWriteCLI(t, intent, before["terminal-summary.json"])
	withIntent := snapshotEngineRunTree(t, root, "writer-exclusive")
	var out, stderr bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "drive", "--root", root, "--run", "1", "--machine"}, IO{Stdout: &out, Stderr: &stderr}); code == 0 {
		t.Fatal("upgraded installation took over terminal cleanup", out.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "UNSUPPORTED_RUN_VERSION") {
		t.Fatal("cleanup rejection did not preserve run version barrier", stderr.String())
	}
	if _, err := os.Stat(intent); err != nil {
		t.Fatal("cleanup intent was removed without current installation ownership", err)
	}
	if !reflect.DeepEqual(withIntent, snapshotEngineRunTree(t, root, "writer-exclusive")) {
		t.Fatal("rejected cleanup changed terminal authority")
	}
}

func TestWorkflowMultipleRunsRequireProgramPositionBeforeAnyWrite(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	startAdmittedEngineRun(t, root)
	body, err := os.ReadFile(filepath.Join(root, facade.EngineNamespace, "writer-exclusive", "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	var request facade.StartRequest
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatal(err)
	}
	request.RunID = "another-target"
	a := &facade.Admission{RegistryPath: request.AdmissionRegistryPath, Target: request.AdmissionTarget, Root: request.AdmissionRoot, Provider: request.Provider, PackageDigest: request.PackageDigest, InstalledTargetIdentity: request.InstalledTargetIdentity, Generation: request.AdmissionGeneration, Lease: request.AdmissionLease, Token: request.AdmissionToken}
	if _, _, err := facade.Start(facade.StartOptions{Root: root, ArtifactRoot: root, Request: request, Admission: a, VCSRunner: frozenGitRunner{}}); err != nil {
		t.Fatal(err)
	}
	before := map[string]map[string]string{}
	for _, id := range []string{"another-target", "writer-exclusive"} {
		before[id] = snapshotEngineRunTree(t, root, id)
	}
	for _, entry := range []string{"show", "status", "next", "drive", "submit"} {
		var out, stderr bytes.Buffer
		if code := Run("formal-gates", []string{"workflow", entry, "--root", root}, IO{Stdin: strings.NewReader(`{"request":"ABORT"}`), Stdout: &out, Stderr: &stderr}); code != 0 {
			t.Fatal(entry, stderr.String())
		}
		var view struct {
			Runs []struct {
				Run   int    `json:"run"`
				RunID string `json:"runId"`
			} `json:"runs"`
		}
		if json.Unmarshal(out.Bytes(), &view) != nil || len(view.Runs) != 2 || view.Runs[0].Run != 1 || view.Runs[0].RunID != "another-target" || view.Runs[1].RunID != "writer-exclusive" {
			t.Fatal("ambiguous target was guessed or copied", entry, out.String())
		}
		for id, original := range before {
			if !reflect.DeepEqual(original, snapshotEngineRunTree(t, root, id)) {
				t.Fatal("enumeration changed a run", entry, id)
			}
		}
	}
	for _, selection := range [][]string{{"--run", "3"}, {"--run", "-1"}, {"--run", "1", "--run-id", "writer-exclusive"}} {
		var out, stderr bytes.Buffer
		args := append([]string{"workflow", "submit", "--root", root, "--single-step"}, selection...)
		if code := Run("formal-gates", args, IO{Stdin: strings.NewReader(`{"request":"ABORT"}`), Stdout: &out, Stderr: &stderr}); code == 0 {
			t.Fatal("invalid target selection accepted", selection)
		}
		for id, original := range before {
			if !reflect.DeepEqual(original, snapshotEngineRunTree(t, root, id)) {
				t.Fatal("rejected selection changed a run", id)
			}
		}
	}
	var prepared struct {
		Position int `json:"confirmationCandidate"`
	}
	var nextOut, nextErr bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "next", "--root", root, "--run", "2", "--request", "ABORT"}, IO{Stdout: &nextOut, Stderr: &nextErr}); code != 0 {
		t.Fatal("numbered preparation failed", nextErr.String())
	}
	if err := json.Unmarshal(nextOut.Bytes(), &prepared); err != nil || prepared.Position < 1 {
		t.Fatal("numbered preparation did not publish an input position", nextOut.String())
	}
	var out, stderr bytes.Buffer
	// 中断是用户专属控制；--conversation 表示用户已在对话中作出该决定。
	if code := Run("formal-gates", []string{"workflow", "submit", "--root", root, "--run", "2", "--confirmation-candidate", strconv.Itoa(prepared.Position), "--conversation", "--single-step"}, IO{Stdout: &out, Stderr: &stderr}); code != 0 {
		t.Fatal("numbered request failed", stderr.String())
	}
	if !reflect.DeepEqual(before["another-target"], snapshotEngineRunTree(t, root, "another-target")) || reflect.DeepEqual(before["writer-exclusive"], snapshotEngineRunTree(t, root, "writer-exclusive")) {
		t.Fatal("numbered request did not preserve its exact selected target")
	}
}

func TestWorkflowReentryReadsTerminalAuthorityWithoutRunIdentity(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	// 中断是用户专属控制，经面板/终端同款用户确认入口提交原始候选。
	request, err := f.PrepareControl(facade.ControlInput{Request: protocol.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := submitCLIControlWithHost(t, f, request); err != nil {
		t.Fatal(err)
	}
	decision, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "abort"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := submitCLIControlWithHost(t, f, decision); err != nil {
		t.Fatal(err)
	}
	if run, err := f.Drive(); err != nil || run.Status != "ABORTED" {
		t.Fatal("original terminal path failed", err, run.Status)
	}
	if _, err := os.Stat(filepath.Join(root, facade.EngineNamespace, "writer-exclusive", "state.json")); !os.IsNotExist(err) {
		t.Fatal("terminal state was not retired", err)
	}
	before := snapshotEngineRunTree(t, root, "writer-exclusive")
	for _, entry := range []string{"show", "status", "next", "drive"} {
		var out, stderr bytes.Buffer
		if code := Run("formal-gates", []string{"workflow", entry, "--root", root}, IO{Stdout: &out, Stderr: &stderr}); code != 0 {
			t.Fatal(entry, stderr.String())
		}
		after := snapshotEngineRunTree(t, root, "writer-exclusive")
		if entry == "drive" {
			// The foreground consumer claims its existing executor lock; immutable
			// terminal authority and all other retained evidence stay unchanged.
			delete(after, "executor.lock")
		}
		if !strings.Contains(out.String(), "ABORTED") || !reflect.DeepEqual(before, after) {
			t.Fatal("terminal reentry altered original authority", entry, out.String())
		}
	}
}
