package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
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
		if code := Run("formal-gates", []string{"workflow", entry, "--root", root}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
			t.Fatal(entry, stderr.String())
		}
		if !strings.HasPrefix(out.String(), "流程：writer-exclusive\n") || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, "writer-exclusive")) {
			t.Fatal("read-only reentry changed authority or selected another run", entry, out.String())
		}
	}
	var out, stderr bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "drive", "--root", root, "--single-step"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
		t.Fatal("drive did not reenter its existing run", stderr.String())
	}
	var nextOut, nextErr bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "next", "--root", root, "--request", "ABORT"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &nextOut, Stderr: &nextErr}); code != 0 {
		t.Fatal("reentry preparation failed", nextErr.String())
	}
	out.Reset()
	// 中断是用户专属控制；--conversation 表示用户已在对话中作出该决定。
	if code := Run("formal-gates", []string{"workflow", "submit", "--root", root, "--confirmation-candidate", strconv.Itoa(preparedCandidate(t, nextOut.String())), "--conversation", "--single-step"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
		t.Fatal("active request required a copied run ID", stderr.String())
	}
	run, err := f.Show()
	if err != nil || len(run.PendingAsks) != 0 || run.Status != "ABORTING" && run.Status != "ABORTED" && run.Status != "FINALIZING_CLEANUP" {
		t.Fatalf("request reached another run or was not accepted: status=%s asks=%+v err=%v", run.Status, run.PendingAsks, err)
	}
}

func TestWorkflowUpgradeSelectsUnfinishedRunsAndEditedInstallKeepsThemReadable(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	oldID := "writer-exclusive"
	body, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, oldID, "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	var request app.StartRequest
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatal(err)
	}
	installedTarget := request.AdmissionTarget
	var report installation.InstallReport
	if err := readJSONFileInto(request.AdmissionRegistryPath+".install.json", &report); err != nil {
		t.Fatal(err)
	}
	source := report.Targets[0].SourceRoot
	mustWriteCLI(t, filepath.Join(source, "README.md"), "Updated installed documentation.\n")
	activeBefore := snapshotEngineRunTree(t, root, oldID)
	registryBefore, err := os.ReadFile(request.AdmissionRegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	packageBefore, err := installation.PackageReceipt(installedTarget)
	if err != nil {
		t.Fatal(err)
	}
	var blockedOut, blockedError bytes.Buffer
	if code := Run("formal-gates", []string{"install", "--source", source, "--host", host.Claude, "--scope", "global", "--force"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &blockedOut, Stderr: &blockedError}); code == 0 || !strings.Contains(blockedError.String(), "INSTALL_ACTIVE_RUN") || !strings.Contains(blockedError.String(), oldID) {
		t.Fatal("active run did not protect its original installation", code, blockedError.String())
	}
	registryAfter, err := os.ReadFile(request.AdmissionRegistryPath)
	if err != nil || !bytes.Equal(registryBefore, registryAfter) || !reflect.DeepEqual(activeBefore, snapshotEngineRunTree(t, root, oldID)) {
		t.Fatal("rejected update changed the original run or registry", err)
	}
	packageAfter, err := installation.PackageReceipt(installedTarget)
	if err != nil || packageAfter.Digest != packageBefore.Digest || !reflect.DeepEqual(packageBefore.Entries, packageAfter.Entries) {
		t.Fatal("rejected update changed installed package bytes", err)
	}
	candidate, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	candidate.Event.Request.Adoption = nil
	if _, _, err := submitCLIControlWithHost(t, f, candidate); err != nil {
		t.Fatal(err)
	}
	candidate, err = f.PrepareControl(app.ControlInput{Ask: 1, Choice: "abort", Reason: "Stop the fixture before updating its installation"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := submitCLIControlWithHost(t, f, candidate); err != nil {
		t.Fatal(err)
	}
	if run, err := f.Drive(); err != nil || run.Status != "ABORTED" {
		t.Fatal("original run did not retire before update", run.Status, err)
	}
	var initial, initialError bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "drive", "--root", root, "--run-id", oldID, "--machine"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &initial, Stderr: &initialError}); code != 0 {
		t.Fatal(initialError.String())
	}
	oldBefore := snapshotEngineRunTree(t, root, oldID)
	for _, bootstrap := range []bool{false, true} {
		args := []string{"install", "--source", source, "--host", host.Claude, "--scope", "global", "--force"}
		if bootstrap {
			args = append(args, "--bootstrap")
		}
		var out, stderr bytes.Buffer
		if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
			t.Fatal("normal installation update failed", stderr.String())
		}
	}
	// Retired runs retain their original terminal authority after an update.
	for _, entry := range []string{"show", "status", "next", "drive"} {
		var out, stderr bytes.Buffer
		args := []string{"workflow", entry, "--root", root, "--run-id", oldID}
		if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 || !strings.Contains(out.String(), "流程已终止") {
			t.Fatalf("reinstalled %s lost original terminal run: %d %s %s", entry, code, out.String(), stderr.String())
		}
	}
	if !reflect.DeepEqual(oldBefore, snapshotEngineRunTree(t, root, oldID)) {
		t.Fatal("reinstall changed original terminal run evidence")
	}
	var out, stderr bytes.Buffer
	admission, err := installation.ResolveEngineAdmission(root, "")
	if err != nil {
		t.Fatal(err)
	}
	request = app.StartRequest{RunID: "current-run", BaseSnapshot: request.BaseSnapshot, Provider: admission.Provider, DefinitionSource: request.DefinitionSource, DefinitionDigest: request.DefinitionDigest, IntakeConfirmationReceipt: request.IntakeConfirmationReceipt}
	request.IntakeConfirmationReceipt = writerIntakeReceipt(t, root)
	a := &app.Admission{LauncherPath: admission.LauncherPath, RegistryPath: admission.RegistryPath, Target: admission.Target, Provider: admission.Provider, PackageDigest: admission.PackageDigest, InstalledTargetIdentity: admission.RecordID, Generation: admission.Generation, Lease: admission.Lease, Token: admission.Token}
	if _, _, err := testDependencies().Start(app.StartOptions{Root: testkit.WithVCSRunner(root, frozenGitRunner{}), ArtifactRoot: root, Request: request, Admission: a}); err != nil {
		t.Fatal(err)
	}
	currentBefore := snapshotEngineRunTree(t, root, request.RunID)
	// 已终结的 run 不参与识别：唯一未终结的 run 无需编号即被选中。
	for _, entry := range []string{"show", "status", "next"} {
		out.Reset()
		stderr.Reset()
		if code := Run("formal-gates", []string{"workflow", entry, "--root", root}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
			t.Fatal("finished run blocked the unfinished run", entry, stderr.String())
		}
		if text := out.String(); !strings.Contains(text, request.RunID) || strings.Contains(text, oldID) {
			t.Fatal("finished run took part in selection", entry, text)
		}
	}
	out.Reset()
	stderr.Reset()
	if code := Run("formal-gates", []string{"workflow", "submit", "--root", root, "--run-id", oldID, "--single-step"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: strings.NewReader(`{"request":"ABORT"}`), Stdout: &out, Stderr: &stderr}); code == 0 || !strings.Contains(stderr.String(), "STALE_FENCING_TOKEN") {
		t.Fatal("terminal read granted a new control writer", code, out.String(), stderr.String())
	}
	// 运行期间手改安装文件不影响已有 run 的选择和读取；启动新 run 时按内容拒绝。
	mustWriteCLI(t, filepath.Join(installedTarget, "README.md"), "damaged current installed payload\n")
	for _, selection := range [][]string{nil, {"--run-id", oldID}} {
		out.Reset()
		stderr.Reset()
		args := append([]string{"workflow", "show", "--root", root}, selection...)
		if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
			t.Fatal("editing an installed file interrupted an existing run", selection, code, out.String(), stderr.String())
		}
	}
	damaged, err := installation.ResolveEngineAdmission(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := damaged.VerifyPackage(); err == nil || !strings.Contains(err.Error(), "digest is stale") {
		t.Fatal("a new run accepted the damaged package", err)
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
	requestPath := filepath.Join(root, app.EngineNamespace, "writer-exclusive", "request.json")
	var request app.StartRequest
	if err := readJSONFileInto(requestPath, &request); err != nil {
		t.Fatal(err)
	}
	candidate, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	candidate.Event.Request.Adoption = nil
	if _, _, err := submitCLIControlWithHost(t, f, candidate); err != nil {
		t.Fatal(err)
	}
	candidate, err = f.PrepareControl(app.ControlInput{Ask: 1, Choice: "abort", Reason: "Stop this local fixture"})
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
	if code := Run("formal-gates", []string{"workflow", "drive", "--root", root, "--run-id", "writer-exclusive", "--machine"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &initial, Stderr: &initialError}); code != 0 {
		t.Fatal(initialError.String())
	}
	before := snapshotEngineRunTree(t, root, "writer-exclusive")
	var report installation.InstallReport
	if err := readJSONFileInto(request.AdmissionRegistryPath+".install.json", &report); err != nil {
		t.Fatal(err)
	}
	source := report.Targets[0].SourceRoot
	mustWriteCLI(t, filepath.Join(source, "README.md"), "Updated installed documentation.\n")
	for _, bootstrap := range []bool{false, true} {
		args := []string{"install", "--source", source, "--host", host.Claude, "--scope", "global", "--force"}
		if bootstrap {
			args = append(args, "--bootstrap")
		}
		var out, stderr bytes.Buffer
		if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
			t.Fatal(stderr.String())
		}
	}
	for _, entry := range []string{"show", "status", "next", "drive"} {
		var out, stderr bytes.Buffer
		args := []string{"workflow", entry, "--root", root, "--run-id", "writer-exclusive"}
		if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
			t.Fatal("retired run failed after normal update", entry, stderr.String())
		}
		if !strings.Contains(out.String(), "流程已终止") {
			t.Fatal("lost terminal projection", entry, out.String())
		}
		if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, "writer-exclusive")) {
			t.Fatal("replay changed terminal authority", entry)
		}
	}
	var controlOut, controlError bytes.Buffer
	// 升级后终态 run 仍可只读重放，但只接纳其账本里已记录的事件；
	// 新的控制写入不属于该终态账本，必须在写入前拒绝。
	if code := Run("formal-gates", []string{"workflow", "submit", "--root", root, "--run-id", "writer-exclusive", "--single-step"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: strings.NewReader(`{"request":"ABORT"}`), Stdout: &controlOut, Stderr: &controlError}); code == 0 || !strings.Contains(controlError.String(), "STALE_FENCING_TOKEN") {
		t.Fatal("retired read granted a new control writer", controlOut.String(), controlError.String())
	}
	if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, "writer-exclusive")) {
		t.Fatal("rejected control changed original terminal authority")
	}
	// 重装后不接管遗留写路径；终态证据与 intent 保持原样，只读回放仍可达。
	intent := filepath.Join(root, app.EngineNamespace, "writer-exclusive", "terminal-summary.intent.json")
	mustWriteCLI(t, intent, before["terminal-summary.json"])
	withIntent := snapshotEngineRunTree(t, root, "writer-exclusive")
	dependencies := testDependencies()
	dependencies.ResolveInstallation = installation.ResolveRunInstallation
	var out, stderr bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "drive", "--root", root, "--run-id", "writer-exclusive", "--machine"}, IO{Application: dependencies, Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code == 0 {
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

func twoWorkflowRuns(t *testing.T) (*app.Application, *app.Application) {
	t.Helper()
	root := t.TempDir()
	first := startAdmittedEngineRun(t, root)
	body, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, "writer-exclusive", "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	var request app.StartRequest
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatal(err)
	}
	request.RunID = "another-target"
	request.IntakeConfirmationReceipt = writerIntakeReceipt(t, root)
	a := &app.Admission{RegistryPath: request.AdmissionRegistryPath, Target: request.AdmissionTarget, Root: request.AdmissionRoot, Provider: request.Provider, PackageDigest: request.PackageDigest, InstalledTargetIdentity: request.InstalledTargetIdentity, Generation: request.AdmissionGeneration, Lease: request.AdmissionLease, Token: request.AdmissionToken}
	second, _, err := testDependencies().Start(app.StartOptions{Root: testkit.WithVCSRunner(root, frozenGitRunner{}), ArtifactRoot: root, Request: request, Admission: a})
	if err != nil {
		t.Fatal(err)
	}
	return first, second
}

func TestWorkflowMultipleRunsRequireProgramPositionBeforeAnyWrite(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	first, _ := twoWorkflowRuns(t)
	root := first.Root()
	before := map[string]map[string]string{}
	for _, id := range []string{"another-target", "writer-exclusive"} {
		before[id] = snapshotEngineRunTree(t, root, id)
	}
	for _, entry := range []string{"show", "status", "next", "drive", "submit"} {
		var out, stderr bytes.Buffer
		if code := Run("formal-gates", []string{"workflow", entry, "--root", root}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: strings.NewReader(`{"request":"ABORT"}`), Stdout: &out, Stderr: &stderr}); code != 0 {
			t.Fatal(entry, stderr.String())
		}
		if !slices.Equal(offeredRuns(out.String()), []string{"another-target", "writer-exclusive"}) {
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
		if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: strings.NewReader(`{"request":"ABORT"}`), Stdout: &out, Stderr: &stderr}); code == 0 {
			t.Fatal("invalid target selection accepted", selection)
		}
		for id, original := range before {
			if !reflect.DeepEqual(original, snapshotEngineRunTree(t, root, id)) {
				t.Fatal("rejected selection changed a run", id)
			}
		}
	}
	var nextOut, nextErr bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "next", "--root", root, "--run", "2", "--request", "ABORT"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &nextOut, Stderr: &nextErr}); code != 0 {
		t.Fatal("numbered preparation failed", nextErr.String())
	}
	var out, stderr bytes.Buffer
	// 中断是用户专属控制；--conversation 表示用户已在对话中作出该决定。
	if code := Run("formal-gates", []string{"workflow", "submit", "--root", root, "--run", "2", "--confirmation-candidate", strconv.Itoa(preparedCandidate(t, nextOut.String())), "--conversation", "--single-step"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
		t.Fatal("numbered request failed", stderr.String())
	}
	if !reflect.DeepEqual(before["another-target"], snapshotEngineRunTree(t, root, "another-target")) || reflect.DeepEqual(before["writer-exclusive"], snapshotEngineRunTree(t, root, "writer-exclusive")) {
		t.Fatal("numbered request did not preserve its exact selected target")
	}
}

func TestWorkflowFinishedRunIsReadOnlyByExactIdentity(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	// 中断是用户专属控制，经面板/终端同款用户确认入口提交原始候选。
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	if _, _, err := submitCLIControlWithHost(t, f, request); err != nil {
		t.Fatal(err)
	}
	decision, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "abort"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := submitCLIControlWithHost(t, f, decision); err != nil {
		t.Fatal(err)
	}
	if run, err := f.Drive(); err != nil || run.Status != "ABORTED" {
		t.Fatal("original terminal path failed", err, run.Status)
	}
	if _, err := os.Stat(filepath.Join(root, app.EngineNamespace, "writer-exclusive", "state.json")); !os.IsNotExist(err) {
		t.Fatal("terminal state was not retired", err)
	}
	directory := filepath.Join(root, app.EngineNamespace, "writer-exclusive")
	summary := filepath.Join(directory, "terminal-summary.json")
	intent := filepath.Join(directory, "terminal-summary.intent.json")
	original, err := os.ReadFile(summary)
	if err != nil {
		t.Fatal(err)
	}
	// This is the committed cleanup intent after state retirement and before summary publication.
	if err := os.Rename(summary, intent); err != nil {
		t.Fatal(err)
	}
	readRun := func(entry, want string, options ...string) {
		t.Helper()
		var out, stderr bytes.Buffer
		args := append([]string{"workflow", entry, "--root", root}, options...)
		code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr})
		if code != 0 || !strings.Contains(out.String(), "writer-exclusive") || !strings.Contains(out.String(), want) {
			t.Fatal(entry, options, code, out.String(), stderr.String())
		}
	}
	pending := snapshotEngineRunTree(t, root, "writer-exclusive")
	readRun("show", `"status": "FINALIZING_CLEANUP"`, "--run-id", "writer-exclusive", "--machine")
	readRun("show", "流程：writer-exclusive")
	if !reflect.DeepEqual(pending, snapshotEngineRunTree(t, root, "writer-exclusive")) {
		t.Fatal("show changed the pending cleanup intent")
	}
	readRun("drive", "流程已终止")
	if after, err := os.ReadFile(summary); err != nil || !bytes.Equal(original, after) {
		t.Fatal("drive did not publish the original cleanup intent", err)
	}
	if _, err := os.Stat(intent); !os.IsNotExist(err) {
		t.Fatal("drive did not retire the cleanup intent", err)
	}
	before := snapshotEngineRunTree(t, root, "writer-exclusive")
	// 已终结的 run 不参与识别与选择，也不因无法续用而报版本错误；只读查看走精确 run-id。
	for _, entry := range []string{"show", "status", "next", "drive"} {
		var out, stderr bytes.Buffer
		if code := Run("formal-gates", []string{"workflow", entry, "--root", root}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code == 0 || !strings.Contains(stderr.String(), "no unfinished engine run") || strings.Contains(stderr.String(), "UNSUPPORTED_RUN_VERSION") {
			t.Fatal("finished run took part in selection", entry, code, out.String(), stderr.String())
		}
		out.Reset()
		stderr.Reset()
		args := []string{"workflow", entry, "--root", root, "--run-id", "writer-exclusive"}
		if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
			t.Fatal(entry, stderr.String())
		}
		after := snapshotEngineRunTree(t, root, "writer-exclusive")
		if !strings.Contains(out.String(), "流程已终止") || !reflect.DeepEqual(before, after) {
			t.Fatal("terminal read altered original authority", entry, out.String())
		}
	}
}

func TestWorkflowDriveRoutesReplyAndRejectsReplacedQuestion(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	first, second := twoWorkflowRuns(t)
	pending := func(f *app.Application) app.Run {
		t.Helper()
		request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
		if err != nil {
			t.Fatal(err)
		}
		request.Event.Request.Adoption = nil
		_, run, err := submitCLIControlWithHost(t, f, request)
		if err != nil || len(run.PendingAsks) != 1 {
			t.Fatal("missing original question", run.PendingAsks, err)
		}
		return run
	}
	firstQuestion := pending(first)
	drive := func(args ...string) string {
		t.Helper()
		var out, stderr bytes.Buffer
		args = append([]string{"workflow", "drive", "--root", first.Root()}, args...)
		streams := testIO()
		streams.Stdout, streams.Stderr = &out, &stderr
		if Run("formal-gates", args, streams) != 0 {
			t.Fatal("drive lost the question", stderr.String(), out.String())
		}
		return out.String()
	}
	initial := drive()
	runs := []string{second.RunID(), first.RunID()}
	if tasks := replyWork(initial); !slices.Equal(offeredRuns(initial), runs) || len(tasks) != 1 || tasks[0].item != firstQuestion.WorkItems()[0].Item {
		t.Fatal("a question must leave both runs selectable", initial)
	}
	other := pending(second)
	selected := drive("--run", "1")
	if work := replyWork(selected); repliedRun(t, selected) != second.RunID() || len(work) != 1 || work[0].item != other.WorkItems()[0].Item {
		t.Fatal("numbered drive did not select the other run", selected)
	}
	both := drive()
	tasks := replyWork(both)
	if len(tasks) != 2 || !slices.Equal(offeredRuns(both), runs) {
		t.Fatal("two questions changed the run selection", both)
	}
	items := map[string]string{}
	for _, entry := range tasks {
		item := entry.item
		id, kind, err := app.WorkIdentity(item)
		if err != nil || kind != "DECISION" {
			t.Fatal(item, kind, err)
		}
		items[id] = item
	}
	if items[first.RunID()] != firstQuestion.WorkItems()[0].Item || items[second.RunID()] != other.WorkItems()[0].Item {
		t.Fatal("one question displaced another", items)
	}
	keep, err := first.PrepareControl(app.ControlInput{Ask: 1, Choice: "decline"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := submitCLIControlWithHost(t, first, keep); err != nil {
		t.Fatal(err)
	}
	replacement := pending(first)
	late := drive("--reply", string(mustJSON(t, map[string]any{"item": items[first.RunID()], "choice": "abort"})))
	if work := replyWork(late); len(work) != 1 || work[0].item != replacement.WorkItems()[0].Item || !strings.Contains(late, "这项工作已处理或依据已变化，答复未提交") {
		t.Fatal("late answer did not return the new original", late)
	}
	for _, before := range []app.Run{replacement, other} {
		current, err := first.Dependencies().Open(first.Root(), before.RunID)
		if err != nil {
			t.Fatal(err)
		}
		after, err := current.Show()
		if err != nil || before.Revision != after.Revision || !reflect.DeepEqual(before.PendingAsks, after.PendingAsks) {
			t.Fatal("stale answer changed a current question", before.RunID, err)
		}
	}
	replied := drive("--reply", string(mustJSON(t, map[string]any{"item": items[second.RunID()], "choice": "abort", "reason": "stop this run"})))
	if stopped, err := second.Show(); err != nil || stopped.Status != "ABORTED" || repliedRun(t, replied) != second.RunID() {
		t.Fatal("reply failed to stop the selected run", stopped.Status, err, replied)
	}
	after, err := first.Show()
	if err != nil || after.Revision != replacement.Revision {
		t.Fatal("reply changed another run", err)
	}
}
