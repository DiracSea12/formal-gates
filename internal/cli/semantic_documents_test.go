package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"formal-gates/internal/installation"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

func TestWorkflowStartUsesParsedPackageRootForAdmission(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	clearHostEnv(t)
	source := writeInstallSource(t, "Installed workflow admission")
	if err := os.Remove(filepath.Join(source, "prompts", "actions", "sample-action.md")); err != nil {
		t.Fatal(err)
	}
	for _, id := range prompts.RequiredActionIDs {
		mustWriteCLI(t, filepath.Join(source, "prompts", "actions", id+".md"), id+" instructions\n")
	}
	root := t.TempDir()
	testkit.ConfigureNativePaths(t, root, host.Claude, host.Codex)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(home, ".local", "bin", installTestBinaryName())
	previous := os.Args[0]
	os.Args[0] = launcher
	t.Cleanup(func() {
		os.Args[0] = previous
	})
	options := []installation.InstallOptions{
		{Source: source, Host: host.Claude, Scope: "global", BinaryTarget: launcher, Force: true},
		{Source: source, Host: "codex", Scope: "project", Project: root, BinaryTarget: launcher, Force: true},
	}
	var targets []string
	for _, option := range options {
		report, err := installation.Install(option)
		if err != nil {
			t.Fatal(err)
		}
		targets = append(targets, report.Targets[0].TargetPath)
	}
	bootstrap := options[1]
	bootstrap.Bootstrap = true
	if _, err := installation.Install(bootstrap); err != nil {
		t.Fatal(err)
	}
	explicit, err := installation.ResolveEngineAdmission(root, targets[0])
	if err != nil {
		t.Fatal(err)
	}
	automatic, err := installation.ResolveEngineAdmission(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if explicit.RecordID == automatic.RecordID {
		t.Fatal("explicit global and automatic project admissions are indistinguishable")
	}
	var gateOut, gateErr bytes.Buffer
	if code := Run("formal-gates", []string{"gate", "run", "--root", root}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &gateOut, Stderr: &gateErr}); code != 0 {
		t.Fatalf("gate run must resolve installed package: %s", gateErr.String())
	}
	writeWriterRequirement(t, root)
	saveReviewOnlyConfiguration(t, root)
	cliStartRepo(t, root)
	for _, test := range []struct {
		name  string
		flags []string
		want  installation.EngineAdmission
	}{
		{"explicit", []string{"--package-root", targets[0]}, explicit},
		{"last nonempty value", []string{"--package-root=", "--package-root", targets[0]}, explicit},
		{"single dash", []string{"-package-root", targets[0]}, explicit},
		{"last empty value", []string{"--package-root", targets[0], "--package-root="}, automatic},
		{"empty value", []string{"--package-root", ""}, automatic},
		{"omitted", nil, automatic},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := writerIntakeReceipt(t, root)
			candidatePath := filepath.Join(t.TempDir(), "intake.json")
			if err := saveWorkflowCandidate(candidatePath, candidate); err != nil {
				t.Fatal(err)
			}
			candidate.Confirmation = "conversation"
			var out, stderr bytes.Buffer
			runID := strings.ReplaceAll(test.name, " ", "-")
			args := []string{"workflow", "start", "--root", root, "--run-id", runID, "--configuration", "仅评审", "--intake-receipt", candidatePath, "--machine"}
			args = append(args, test.flags...)
			if code := runWithHostConfirmation(t, args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 || stderr.Len() != 0 {
				t.Fatalf("start: %d %s %s", code, &out, &stderr)
			}
			var run app.Run
			if err := json.Unmarshal(out.Bytes(), &run); err != nil || run.RunID != runID || run.FlowSelection == nil || run.Status != "ACTIVE" {
				t.Fatalf("start output: %+v %v", run, err)
			}
			data, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, runID, "request.json"))
			var request app.StartRequest
			if err != nil || json.Unmarshal(data, &request) != nil {
				t.Fatalf("start request: %s %v", data, err)
			}
			if request.AdmissionTarget != test.want.Target || request.InstalledTargetIdentity != test.want.RecordID || request.PackageDigest != test.want.PackageDigest || request.Provider != test.want.Provider || !reflect.DeepEqual(request.IntakeConfirmationReceipt, candidate) {
				t.Fatalf("parsed package root lost its admission or confirmed input: %+v", request)
			}
		})
	}
}

func TestWorkflowStartBindsConfigurationAfterStructuredPrecheck(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	setIntakePanelPreference(t, root, false)
	startAdmittedEngineRun(t, root)
	for _, args := range [][]string{{"init"}, {"config", "user.name", "Fixture"}, {"config", "user.email", "fixture@example.invalid"}, {"add", "requirements.md"}, {"commit", "-m", "Confirmed input"}} {
		cliGit(t, root, args...)
	}
	before := snapshotEngineRunTree(t, root, "writer-exclusive")
	var out, stderr bytes.Buffer
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}
	candidatePath := filepath.Join(t.TempDir(), "intake.json")
	for _, test := range []struct{ configuration, runID string }{{"", "default-selection"}, {"仅评审", "named-selection"}} {
		out.Reset()
		stderr.Reset()
		if code := runWithHostConfirmation(t, []string{"workflow", "start", "--precheck", "--clarification-complete", "--root", root, "--requirement", "requirements.md", "--save-candidate", candidatePath}, streams); code != 0 {
			t.Fatal(code, stderr.String())
		}
		preview := readIntake(t, root, candidatePath)
		candidate := preview.IntakeCandidate
		if preview.RequirementDocument == nil || candidate.RequirementRevision != preview.RequirementDocument.ContentDigest {
			t.Fatalf("precheck lost structured binding: %+v", preview)
		}
		if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, "writer-exclusive")) {
			t.Fatal("precheck changed existing authority")
		}
		candidate.Confirmation = "conversation"
		expectSelection := test.configuration == "仅评审"
		if expectSelection {
			saveReviewOnlyConfiguration(t, root)
		}
		chooseCLIIntake(t, root, &candidate, test.configuration)
		out.Reset()
		stderr.Reset()
		args := []string{"workflow", "start", "--root", root, "--run-id", test.runID, "--intake-receipt", candidatePath, "--vcs", "git", "--machine"}
		if test.configuration != "" {
			args = append(args, "--configuration", test.configuration)
		}
		if code := runWithHostConfirmation(t, args, streams); code != 0 {
			t.Fatalf("explicit %s start: %d %s", test.configuration, code, &stderr)
		}
		var run app.Run
		if err := json.Unmarshal(out.Bytes(), &run); err != nil || (run.FlowSelection != nil) != expectSelection || run.Status != "ACTIVE" || !reflect.DeepEqual(run.IntakeConfirmationReceipt, &candidate) {
			t.Fatalf("explicit configuration or material changed: %+v %v", run, err)
		}
		body, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, run.RunID, "request.json"))
		var request app.StartRequest
		if err != nil || json.Unmarshal(body, &request) != nil || (request.FlowSelection != nil) != expectSelection || !reflect.DeepEqual(request.IntakeConfirmationReceipt, candidate) {
			t.Fatal("persisted configuration or confirmed binding changed", err)
		}
	}
}

func TestRequirementParsesFlagsBeforeSelectingExistingRuns(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	startAdmittedEngineRun(t, root)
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
	if _, _, err := testDependencies().Start(app.StartOptions{Root: testkit.WithVCSRunner(root, frozenGitRunner{}), ArtifactRoot: root, Request: request, Admission: a}); err != nil {
		t.Fatal(err)
	}
	before := map[string]map[string]string{}
	for _, id := range []string{"writer-exclusive", "another-target"} {
		before[id] = snapshotEngineRunTree(t, root, id)
	}
	var out, stderr bytes.Buffer
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}
	for _, command := range []string{"show", "append", "edit", "remove"} {
		for _, help := range []string{"--help", "-h"} {
			out.Reset()
			stderr.Reset()
			if code := Run("formal-gates", []string{"requirement", command, "--root", root, "--run", "not-a-number", help}, streams); code != 0 || !strings.Contains(out.String(), "Usage of requirement "+command) || strings.Contains(out.String(), "有多个流程") || stderr.Len() != 0 {
				t.Fatalf("help attempted run selection: %d %s %s", code, &out, &stderr)
			}
		}
	}
	for _, flags := range [][]string{{"--unknown"}, {"--run", "not-a-number"}, {"--run", "1", "--run-id", "writer-exclusive"}, {"--run", "3"}, {"--file", "new.md"}} {
		out.Reset()
		stderr.Reset()
		args := append([]string{"requirement", "show", "--root", root}, flags...)
		if code := Run("formal-gates", args, streams); code == 0 || out.Len() != 0 || stderr.Len() == 0 {
			t.Fatalf("invalid flags reached run choices: %d %s %s", code, &out, &stderr)
		}
	}
	commitWorkflowInputs(t, root)
	_, documents, err := intakeMaterials(root, "")
	if err != nil {
		t.Fatal(err)
	}
	var documentPosition int
	for _, document := range documents {
		if document.Path == request.IntakeConfirmationReceipt.RequirementSource {
			documentPosition = document.Position
		}
	}
	if documentPosition == 0 {
		t.Fatal("run requirement missing from published documents", documents)
	}
	for _, flags := range [][]string{{"--run", "1"}, {"--run-id", "writer-exclusive"}, {"--run", "2", "--document", strconv.Itoa(documentPosition)}} {
		out.Reset()
		stderr.Reset()
		args := append([]string{"requirement", "show", "--root", t.TempDir(), "--root", root}, flags...)
		if code := Run("formal-gates", args, streams); code != 0 {
			t.Fatalf("parsed selection failed: %d %s", code, &stderr)
		}
		if !strings.HasPrefix(out.String(), "需求："+request.IntakeConfirmationReceipt.RequirementSource+"\n") {
			t.Fatal("selected run lost its bound source", out.String())
		}
	}
	out.Reset()
	stderr.Reset()
	if code := Run("formal-gates", []string{"requirement", "show", "--root", root}, streams); code != 0 || !strings.Contains(out.String(), "有多个流程") {
		t.Fatalf("ambiguous source was guessed: %d %s %s", code, &out, &stderr)
	}
	out.Reset()
	stderr.Reset()
	if code := Run("formal-gates", []string{"requirement", "append", "--root", root, "--file", "new.md", "--title", "Output", "--requirement", "Return output", "--acceptance", "Output is returned", "--source", "User request", "--solution", "Use the existing owner"}, streams); code != 0 {
		t.Fatalf("new file required a run selection: %d %s", code, &stderr)
	}
	if _, err := os.Stat(filepath.Join(root, "new.md")); err != nil {
		t.Fatal("append did not create its selected new document", err)
	}
	for id, original := range before {
		if !reflect.DeepEqual(original, snapshotEngineRunTree(t, root, id)) {
			t.Fatal("requirement help, selection or append changed run authority", id)
		}
	}
}

func TestRequirementCommandsCreateAndEditUsingPublishedPositions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	var out bytes.Buffer
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &bytes.Buffer{}, Stdin: strings.NewReader("")}
	code, err := runRequirement([]string{"append", "--root", root, "--file", "正式需求.md", "--title", "保存", "--requirement", "保存原内容。", "--acceptance", "读取一致。", "--source", "用户请求。", "--solution", "复用现有程序。"}, streams)
	if code != 0 || err != nil {
		t.Fatalf("create: %d %v", code, err)
	}
	if !strings.HasPrefix(out.String(), "需求：正式需求.md\n") || !strings.Contains(out.String(), "1. REQ-001 保存（AC-001）") {
		t.Fatal("the created requirement is not shown", out.String())
	}
	created, err := os.ReadFile(filepath.Join(root, "正式需求.md"))
	if err != nil {
		t.Fatal(err)
	}
	before := string(created)
	commitWorkflowInputs(t, root)
	out.Reset()
	if code, err = runRequirement([]string{"show", "--root", root}, streams); code != 0 || err != nil {
		t.Fatalf("listing: %d %v", code, err)
	}
	if !strings.HasPrefix(out.String(), "需求：正式需求.md\n") {
		t.Fatal("the only requirement document is not shown", out.String())
	}
	out.Reset()
	if code, err = runRequirement([]string{"edit", "--root", root, "--document", "1", "--item", "1", "--condition", "1", "--acceptance", "可重复读取。"}, streams); code != 0 || err != nil {
		t.Fatalf("position edit: %d %v", code, err)
	}
	data, err := os.ReadFile(filepath.Join(root, "正式需求.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != strings.Replace(before, "读取一致。", "可重复读取。", 1) {
		t.Fatalf("inherited material changed: %s", data)
	}
	out.Reset()
	if code, err = runRequirement([]string{"edit", "--root", root, "--item", "1", "--title", "保留"}, streams); code != 0 || err != nil {
		t.Fatalf("edit of the only document: %d %v", code, err)
	}
	data, err = os.ReadFile(filepath.Join(root, "正式需求.md"))
	if err != nil || string(data) != strings.Replace(strings.Replace(before, "读取一致。", "可重复读取。", 1), "保存", "保留", 1) {
		t.Fatalf("published title edit changed unrelated bytes: %q %v", data, err)
	}
}

func TestRequirementAndMaterialSelectionsSharePublishedPositions(t *testing.T) {
	root := t.TempDir()
	ordinary := "Ordinary confirmation material.\r\n"
	mustWriteCLI(t, filepath.Join(root, "aaa.txt"), ordinary)
	mustWriteCLI(t, filepath.Join(root, "need.md"), cliStructuredRequirement("Keep the selected requirement."))
	mustWriteCLI(t, filepath.Join(root, "zzz.txt"), "Original reference.\n")
	commitWorkflowInputs(t, root)
	var out, stderr bytes.Buffer
	invoke := func(args ...string) {
		t.Helper()
		out.Reset()
		stderr.Reset()
		if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
			t.Fatalf("%v: %s", args, &stderr)
		}
	}
	invoke("workflow", "start", "--precheck", "--root", root, "--materials")
	materials := repliedMaterials(t, out.String())
	if !slices.Equal(materials, []requirementDocumentChoice{{1, "need.md"}, {2, "aaa.txt"}, {3, "zzz.txt"}}) {
		t.Fatal("the requirement document must come first in the material list", out.String())
	}
	const document = "1"
	for attempt := 0; attempt < 2; attempt++ {
		before := snapshotIntakePayloads(t, root)
		invoke("workflow", "start", "--precheck", "--root", root, "--document", document,
			"--solution-document", strconv.Itoa(materials[1].Position), "--artifact-document", strconv.Itoa(materials[2].Position))
		preview, _ := repliedIntake(t, root, out.String())
		if preview.RequirementDocument == nil || preview.IntakeCandidate.RequirementSource != "need.md" || preview.IntakeCandidate.SolutionSource != "aaa.txt" || len(preview.Materials) != 3 {
			t.Errorf("published requirement position selected another material: %+v", preview)
		}
		assertIntakePayloadWithoutRun(t, root, preview.IntakeCandidate, out.Bytes(), before)
	}
	invoke("requirement", "show", "--root", root, "--document", document)
	if !strings.HasPrefix(out.String(), "需求：need.md\n") {
		t.Fatal("published position did not show requirement", out.String())
	}
	invoke("requirement", "edit", "--root", root, "--document", document, "--item", "1", "--title", "Selected requirement")
	data, err := os.ReadFile(filepath.Join(root, "need.md"))
	if err != nil || !strings.Contains(string(data), "Selected requirement") {
		t.Fatal("published position did not edit requirement", string(data), err)
	}
	invoke("requirement", "append", "--root", root, "--document", document, "--title", "Additional requirement",
		"--requirement", "Keep the document binding.", "--acceptance", "The same file is selected.", "--source", "User request")
	data, err = os.ReadFile(filepath.Join(root, "need.md"))
	if err != nil || !strings.Contains(string(data), "Additional requirement") {
		t.Fatal("published position did not append requirement", string(data), err)
	}
	invoke("requirement", "remove", "--root", root, "--document", document, "--item", "2")
	data, err = os.ReadFile(filepath.Join(root, "need.md"))
	if err != nil || strings.Contains(string(data), "Additional requirement") || !strings.Contains(string(data), "Selected requirement") {
		t.Fatal("published position did not remove selected requirement", string(data), err)
	}
	cliGit(t, root, "add", "need.md")
	cliGit(t, root, "commit", "-qm", "Revised confirmed requirement")
	invoke("workflow", "start", "--precheck", "--root", root, "--document", document)
	updated, _ := repliedIntake(t, root, out.String())
	if _, err := app.CheckIntakeCandidate(root, updated.IntakeCandidate, true); err != nil {
		t.Fatal("strict confirmation rejected selected structured material", err)
	}
	invoke("workflow", "start", "--precheck", "--root", root, "--document", strconv.Itoa(materials[1].Position))
	ordinaryPreview, _ := repliedIntake(t, root, out.String())
	if ordinaryPreview.RequirementDocument != nil || ordinaryPreview.IntakeCandidate.RequirementSource != "aaa.txt" || ordinaryPreview.Content != strings.ReplaceAll(ordinary, "\r\n", "\n") {
		t.Fatal("ordinary material position lost its binding", out.String(), err)
	}
	if _, err := app.CheckIntakeCandidate(root, ordinaryPreview.IntakeCandidate, true); err == nil {
		t.Fatal("strict confirmation accepted ordinary material")
	}
	data, err = os.ReadFile(filepath.Join(root, "aaa.txt"))
	if err != nil || string(data) != ordinary {
		t.Fatal("requirement editing changed ordinary material", string(data), err)
	}
}

func TestPrecheckWithoutADocumentUsesTheOnlyRequirementDocument(t *testing.T) {
	root := t.TempDir()
	mustWriteCLI(t, filepath.Join(root, "README.md"), "# Project notes\n")
	mustWriteCLI(t, filepath.Join(root, "main.txt"), "Project file.\n")
	commitWorkflowInputs(t, root)
	precheck := func(flags ...string) string {
		t.Helper()
		out, err := runPrecheckCLI(t, root, flags...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := precheck(); !strings.HasPrefix(out, "项目里没有需求文档。") {
		t.Fatal("a project without a requirement document must say so", out)
	}

	mustWriteCLI(t, filepath.Join(root, "need.md"), cliStructuredRequirement("Use the only requirement document."))
	preview, _ := repliedIntake(t, root, precheck())
	if preview.RequirementDocument == nil || preview.IntakeCandidate.RequirementSource != "need.md" {
		t.Fatalf("the only requirement document was not used: %+v", preview.IntakeCandidate)
	}

	mustWriteCLI(t, filepath.Join(root, "other.md"), cliStructuredRequirement("Offer both requirement documents."))
	listed := precheck()
	var paths []string
	for _, document := range repliedMaterials(t, listed) {
		paths = append(paths, document.Path)
	}
	if !slices.Equal(paths, []string{"need.md", "other.md"}) {
		t.Fatal("the choice must list the requirement documents only", listed)
	}
	var shown bytes.Buffer
	if code, err := runRequirement([]string{"show", "--root", root}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &shown, Stderr: io.Discard}); code != 0 || err != nil || shown.String() != listed {
		t.Fatal("precheck and requirement show list different documents", code, err, shown.String(), listed)
	}
	if materials := repliedMaterials(t, precheck("--materials")); !slices.ContainsFunc(materials, func(material requirementDocumentChoice) bool { return material.Path == "main.txt" }) {
		t.Fatal("the material list must keep every project file", materials)
	}
}

func TestRequirementDocumentLackingAFieldIsStillARequirementDocument(t *testing.T) {
	root := t.TempDir()
	mustWriteCLI(t, filepath.Join(root, "README.md"), "# Project notes\n")
	commitWorkflowInputs(t, root)
	mustWriteCLI(t, filepath.Join(root, "new.md"), strings.Replace(cliStructuredRequirement("Name what is missing."), "#### 来源\n\nTest fixture.\n", "", 1))
	if out, err := runPrecheckCLI(t, root, "--clarification-complete"); err == nil || !strings.Contains(err.Error(), "new.md") || !strings.Contains(err.Error(), "来源") {
		t.Fatal("the precheck must use the only requirement document and name what it lacks", out, err)
	}

	mustWriteCLI(t, filepath.Join(root, "old.md"), cliStructuredRequirement("Leave the choice to the user."))
	out, err := runPrecheckCLI(t, root, "--clarification-complete")
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, document := range repliedMaterials(t, out) {
		paths = append(paths, document.Path)
	}
	if !slices.Equal(paths, []string{"new.md", "old.md"}) {
		t.Fatal("a complete document must not be used in place of an incomplete one", out)
	}
}

func TestSettingsCommandsEditPublishedFieldFromPlainInput(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	var out bytes.Buffer
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &bytes.Buffer{}, Stdin: strings.NewReader("5\n")}
	effective, err := settings.Load(root, home)
	if err != nil {
		t.Fatal(err)
	}
	fields, err := settings.EditableFields(effective)
	if err != nil {
		t.Fatal(err)
	}
	position := ""
	for _, field := range fields {
		if field.Name == "capacity" {
			position = strconv.Itoa(field.Position)
		}
	}
	if code, err := runSettings([]string{"set", "--root", root, "--home", home, "--field", position}, streams); code != 0 || err != nil {
		t.Fatalf("settings set: %d %v", code, err)
	}
	effective, err = settings.Load(root, home)
	if err != nil || effective.Values.Capacity != 5 {
		t.Fatalf("settings plain input: %+v %v", effective, err)
	}
	input := strings.NewReader("9\n")
	streams.Stdin = input
	if code, err := runSettings([]string{"set", "--root", root, "--home", home, "--field", position, "--value", "6"}, streams); code != 0 || err != nil || input.Len() != len("9\n") {
		t.Fatalf("provided value consumed stdin: %d %v", code, err)
	}
	effective, err = settings.Load(root, home)
	if err != nil || effective.Values.Capacity != 6 {
		t.Fatalf("settings provided value: %+v %v", effective, err)
	}
	path := filepath.Join(root, ".gates", "config.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if code, err := runSettings([]string{"set", "--root", root, "--home", home, "--field", position, "--value", ""}, streams); code == 0 || err == nil || input.Len() != len("9\n") {
		t.Fatalf("empty provided value fell back to stdin: %d %v", code, err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("rejected empty value changed configuration: %q %v", after, err)
	}
}

func TestSettingsHelpDoesNotReadOrWriteConfiguration(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", "")
	paths := []string{filepath.Join(root, ".gates", "config.json"), filepath.Join(home, ".config", "formal-gates", "config.json")}
	for _, path := range paths {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("unparsed configuration"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, command := range []string{"show", "set", "remove"} {
		for _, help := range []string{"--help", "-h"} {
			var out, stderr bytes.Buffer
			input := strings.NewReader("unused value")
			streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr, Stdin: input}
			for _, homeFlags := range [][]string{nil, {"--home", home}} {
				out.Reset()
				stderr.Reset()
				args := append([]string{"settings", command, "--root", root, "--field", "not-a-number", help}, homeFlags...)
				if code := Run("formal-gates", args, streams); code != 0 || !strings.Contains(out.String(), "Usage of settings "+command) || strings.Contains(out.String(), `"effective"`) || stderr.Len() != 0 || input.Len() != len("unused value") {
					t.Fatalf("settings help used configuration or input: %v %d %s %s", args, code, &out, &stderr)
				}
			}
		}
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil || string(data) != "unparsed configuration" {
			t.Fatalf("help changed configuration: %s %q %v", path, data, err)
		}
	}
}

func TestRequirementCommandsReviseExistingSectionsWithoutSelectingARequirement(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	var out, errout bytes.Buffer
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &errout}
	create := []string{"requirement", "append", "--root", root, "--file", "requirement.md", "--title", "Public output", "--requirement", "Return requested output", "--acceptance", "Requested output is returned", "--source", "User request", "--context", "Confirmed context", "--solution", "Existing solution"}
	if code := Run("formal-gates", create, streams); code != 0 {
		t.Fatalf("create: %d %s", code, errout.String())
	}
	path := filepath.Join(root, "requirement.md")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const shown = "需求：requirement.md\n\n需求和验收条件：\n1. REQ-001 Public output（AC-001）"
	if strings.TrimSpace(out.String()) != shown {
		t.Fatal("the created requirement is not shown", out.String())
	}
	correctedSolution := strings.Replace(string(original), "Existing solution", "Corrected solution", 1)
	correctedContext := strings.Replace(correctedSolution, "Confirmed context", "Corrected context", 1)
	finalSolution := strings.Replace(correctedContext, "Corrected solution", "Final solution", 1)
	finalSections := strings.Replace(strings.Replace(finalSolution, "Corrected context", "Final context", 1), "Final solution", "Completed solution", 1)
	commitWorkflowInputs(t, root)
	if code := Run("formal-gates", []string{"requirement", "show", "--root", root}, streams); code != 0 {
		t.Fatalf("list documents: %d %s", code, errout.String())
	}
	for _, test := range []struct {
		flags []string
		want  string
	}{
		{[]string{"--item", "1", "--solution", "Corrected solution"}, correctedSolution},
		{[]string{"--context", "Corrected context"}, correctedContext},
		{[]string{"--solution", "Final solution"}, finalSolution},
		{[]string{"--context", "Final context", "--solution", "Completed solution"}, finalSections},
	} {
		out.Reset()
		errout.Reset()
		args := append([]string{"requirement", "edit", "--root", root, "--document", "1"}, test.flags...)
		if code := Run("formal-gates", args, streams); code != 0 {
			t.Fatalf("section edit: %d %s", code, errout.String())
		}
		want := test.want
		current, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(current) != want {
			t.Fatalf("section edit changed unrelated bytes\nwant=%q\ngot=%q", want, current)
		}
		if strings.TrimSpace(out.String()) != shown {
			t.Fatal("the edited document no longer shows the same requirement", out.String())
		}
	}
}

func TestRequirementCommandsAddContextToAnExistingEmptySection(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	var out, errout bytes.Buffer
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &errout}
	create := []string{"requirement", "append", "--root", root, "--file", "requirement.md", "--title", "Output", "--requirement", "Return output", "--acceptance", "Output is returned", "--source", "User", "--solution", "Existing solution"}
	if code := Run("formal-gates", create, streams); code != 0 {
		t.Fatalf("create: %d %s", code, errout.String())
	}
	commitWorkflowInputs(t, root)
	if code := Run("formal-gates", []string{"requirement", "show", "--root", root}, streams); code != 0 {
		t.Fatalf("list documents: %d %s", code, errout.String())
	}
	out.Reset()
	errout.Reset()
	if code := Run("formal-gates", []string{"requirement", "edit", "--root", root, "--document", "1", "--context", "New context"}, streams); code != 0 {
		t.Fatalf("empty context edit: %d %s", code, errout.String())
	}
	data, err := os.ReadFile(filepath.Join(root, "requirement.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "New context\n## 需求点") || !strings.Contains(string(data), "Existing solution") {
		t.Fatalf("context section boundary: %s", data)
	}
}

func TestGateDirectoryDocumentsRetainPublishedRequirementAndMaterialPositions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	var out, errors bytes.Buffer
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &errors, Stdin: strings.NewReader("")}
	invoke := func(args ...string) {
		t.Helper()
		out.Reset()
		errors.Reset()
		if code := Run("formal-gates", args, streams); code != 0 {
			t.Fatalf("%v: %d %s", args, code, &errors)
		}
	}
	invoke("requirement", "append", "--root", root, "--file", ".gates/requirements.md", "--title", "Output", "--requirement", "Return original input", "--acceptance", "Original bytes are retained", "--source", "User request", "--solution", "Use the existing owner")
	document, err := os.ReadFile(filepath.Join(root, ".gates", "requirements.md"))
	if err != nil {
		t.Fatal(err)
	}
	created := string(document)
	originals := map[string]string{".gates/requirements.md": created, ".gates/方案.txt": "原方案\r\n", ".gates/材料.bin": "原工件\x00\r\n", ".gates/engine/other/retained.md": created, ".gates/results/other.md": created}
	for path, content := range originals {
		target := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	commitWorkflowInputs(t, root)
	invoke("requirement", "show", "--root", root)
	if !strings.HasPrefix(out.String(), "需求："+filepath.FromSlash(".gates/requirements.md")+"\n") {
		t.Fatalf("original documents: %s", &out)
	}
	materials, _, err := intakeMaterials(root, "")
	if err != nil {
		t.Fatal(err)
	}
	positions := map[string]int{}
	for _, material := range materials {
		positions[material.Path] = material.Position
	}
	if len(positions) != 3 {
		t.Fatalf("runtime materials published: %+v", materials)
	}
	for i := 0; i < 2; i++ {
		invoke("workflow", "start", "--precheck", "--root", root, "--document", "1", "--solution-document", strconv.Itoa(positions[".gates/方案.txt"]), "--artifact-document", strconv.Itoa(positions[".gates/材料.bin"]))
		preview, _ := repliedIntake(t, root, out.String())
		if preview.Content != created || preview.IntakeCandidate.RequirementSource != ".gates/requirements.md" || len(preview.Materials) != 3 || len(preview.IntakeCandidate.Artifacts) != 3 || preview.IntakeCandidate.SolutionRevision != fmt.Sprintf("%x", sha256.Sum256([]byte("原方案\n"))) {
			t.Fatalf("selected sources changed: %+v", preview)
		}
		for _, material := range preview.Materials {
			if positions[material.Path] == 0 || strings.ReplaceAll(originals[material.Path], "\r\n", "\n") != material.Content || material.Revision != fmt.Sprintf("%x", sha256.Sum256([]byte(strings.ReplaceAll(originals[material.Path], "\r\n", "\n")))) {
				t.Fatalf("bound material bytes changed: %+v", material)
			}
		}
	}
	invoke("requirement", "edit", "--root", root, "--document", "1", "--item", "1", "--requirement", "Return valid original input")
	expected := strings.Replace(created, "Return original input", "Return valid original input", 1)
	data, err := os.ReadFile(filepath.Join(root, ".gates/requirements.md"))
	if err != nil || string(data) != expected {
		t.Fatalf("position edit changed unrelated bytes: %q %v", data, err)
	}
	for path, content := range originals {
		if path == ".gates/requirements.md" {
			continue
		}
		actual, err := os.ReadFile(filepath.Join(root, path))
		if err != nil || string(actual) != content {
			t.Fatalf("unselected material changed: %q %v", actual, err)
		}
	}
}

func TestProjectDocumentsExcludeRepositoryMetadataAndPreserveUserFiles(t *testing.T) {
	t.Parallel()
	const document = "# Requirement and solution\n\n## 需求点\n\n### REQ-001：Output\n\n#### 要求\n\nReturn original input.\n\n#### 验收条件\n\n- AC-001：Original bytes are retained.\n\n#### 来源\n\nUser request.\n\n## 方案\n\nUse the existing owner.\n"
	for _, gitDirectory := range []bool{true, false} {
		name := "linked worktree"
		if gitDirectory {
			name = "git directory"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			originals := map[string]string{
				".codex/user-notes.md":   "用户笔记\r\n",
				".gates/requirements.md": document,
				"gates/user-material.md": "用户材料\x00\r\n",
				"ordinary.txt":           "ordinary\r\n",
				"requirements.md":        document,
				".svn/entries":           "12\n",
				".svn/wc.db":             "SQLite format 3\x00",
				".svn/requirements.md":   document,
			}
			if gitDirectory {
				cliGit(t, root, "init", "-q")
				originals[".git/requirements.md"] = document
			} else {
				repository := t.TempDir()
				commitWorkflowInputs(t, repository)
				cliGit(t, repository, "worktree", "add", "--detach", root, "HEAD")
			}
			for path, content := range originals {
				target := filepath.Join(root, path)
				if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(target, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			commitWorkflowInputs(t, root)
			metadata := ".git"
			if gitDirectory {
				metadata = ".git/HEAD"
			}
			content, err := os.ReadFile(filepath.Join(root, metadata))
			if err != nil {
				t.Fatal(err)
			}
			originals[metadata] = string(content)
			var out, errout bytes.Buffer
			streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &errout}
			for i := 0; i < 2; i++ {
				for _, listing := range []struct {
					args []string
					want []requirementDocumentChoice
				}{
					{
						[]string{"workflow", "start", "--root", root, "--vcs", "git", "--precheck", "--materials"},
						[]requirementDocumentChoice{{1, ".gates/requirements.md"}, {2, "requirements.md"}, {3, ".codex/user-notes.md"}, {4, "gates/user-material.md"}, {5, "ordinary.txt"}},
					},
					{
						[]string{"requirement", "show", "--root", root, "--vcs", "git"},
						[]requirementDocumentChoice{{1, ".gates/requirements.md"}, {2, "requirements.md"}},
					},
				} {
					out.Reset()
					errout.Reset()
					if code := Run("formal-gates", listing.args, streams); code != 0 {
						t.Fatalf("%v: %d %s", listing.args, code, &errout)
					}
					choices := repliedMaterials(t, out.String())
					if !reflect.DeepEqual(choices, listing.want) {
						t.Fatalf("%v: want %+v, got %+v", listing.args, listing.want, choices)
					}
				}
			}
			for path, content := range originals {
				actual, err := os.ReadFile(filepath.Join(root, path))
				if err != nil || string(actual) != content {
					t.Fatalf("source %s changed: %q %v", path, actual, err)
				}
			}
		})
	}
}

// precheckDocumentPosition runs a position-selecting precheck and returns stdout, stderr and the exit code.
func precheckDocumentPosition(root string, position int) (string, string, int) {
	var out, stderr bytes.Buffer
	code := Run("formal-gates", []string{"workflow", "start", "--precheck", "--root", root, "--document", strconv.Itoa(position)}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr})
	return out.String(), stderr.String(), code
}

func listPublishedMaterials(t *testing.T, root string) []requirementDocumentChoice {
	t.Helper()
	var out bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "start", "--precheck", "--root", root, "--materials"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: io.Discard}); code != 0 {
		t.Fatal("material listing failed", code)
	}
	materials := repliedMaterials(t, out.String())
	return materials
}

func publishedPosition(t *testing.T, materials []requirementDocumentChoice, path string) int {
	t.Helper()
	for _, material := range materials {
		if material.Path == path {
			return material.Position
		}
	}
	t.Fatal("material was not published", path)
	return 0
}

func TestDocumentPositionKeepsPublishedMaterialWhenProjectFilesAreAdded(t *testing.T) {
	root := t.TempDir()
	mustWriteCLI(t, filepath.Join(root, "mmm.md"), cliStructuredRequirement("Bind the listed document."))
	mustWriteCLI(t, filepath.Join(root, "zzz.md"), cliStructuredRequirement("Another change's document."))
	commitWorkflowInputs(t, root)
	position := publishedPosition(t, listPublishedMaterials(t, root), "mmm.md")
	mustWriteCLI(t, filepath.Join(root, "aaa.txt"), "Added after listing, sorts first.\n")
	mustWriteCLI(t, filepath.Join(root, "bbb.txt"), "Also added after listing.\n")
	commitWorkflowInputs(t, root)
	out, stderr, code := precheckDocumentPosition(root, position)
	if code != 0 {
		t.Fatal("precheck with a published position failed", stderr)
	}
	preview, _ := repliedIntake(t, root, out)
	if preview.IntakeCandidate.RequirementSource != "mmm.md" || preview.RequirementDocument == nil || preview.RequirementDocument.Path != "mmm.md" {
		t.Fatalf("position drifted to another document: %+v", preview.IntakeCandidate)
	}
	if !strings.Contains(out, "需求：mmm.md") {
		t.Fatal("precheck did not tell the bound requirement document", out)
	}
}

func TestTheOnlyRequirementDocumentNeedsNoListing(t *testing.T) {
	root := t.TempDir()
	mustWriteCLI(t, filepath.Join(root, "aaa.txt"), "Sorts before the requirement document.\n")
	mustWriteCLI(t, filepath.Join(root, "README.md"), "# Project notes\n")
	commitWorkflowInputs(t, root)
	requirementCommand := func(args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		_, err := runRequirement(append(args, "--root", root), IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: io.Discard})
		return out.String(), err
	}
	if out, err := requirementCommand("show"); err != nil || !strings.HasPrefix(out, "项目里没有需求文档。") {
		t.Fatal("a project without a requirement document must say so", out, err)
	}
	mustWriteCLI(t, filepath.Join(root, "need.md"), cliStructuredRequirement("Needs no listing."))
	out, stderr, code := precheckDocumentPosition(root, 1)
	if code != 0 || !strings.Contains(out, "需求：need.md") {
		t.Fatal("document 1 did not select the only requirement document", code, out, stderr)
	}
	if out, err := requirementCommand("edit", "--item", "1", "--title", "Edited title"); err != nil || !strings.Contains(out, "Edited title") {
		t.Fatal("the only requirement document could not be edited without a position", out, err)
	}
}

func TestDocumentPositionWithoutAListingOffersSeveralDocuments(t *testing.T) {
	root := t.TempDir()
	mustWriteCLI(t, filepath.Join(root, "need.md"), cliStructuredRequirement("First change."))
	mustWriteCLI(t, filepath.Join(root, "other.md"), cliStructuredRequirement("Second change."))
	commitWorkflowInputs(t, root)
	out, stderr, code := precheckDocumentPosition(root, 1)
	if offered := repliedMaterials(t, out); code != 0 || !slices.Equal(offered, []requirementDocumentChoice{{1, "need.md"}, {2, "other.md"}}) {
		t.Fatal("a position nobody was shown must list the documents instead of picking one", code, out, stderr)
	}
	if out, stderr, code := precheckDocumentPosition(root, 2); code != 0 || !strings.Contains(out, "需求：other.md") {
		t.Fatal("the listed position was not used", code, out, stderr)
	}
}

func TestDocumentPositionRejectsPublishedMaterialRemovedSinceListing(t *testing.T) {
	root := t.TempDir()
	mustWriteCLI(t, filepath.Join(root, "need.md"), cliStructuredRequirement("Removed after listing."))
	mustWriteCLI(t, filepath.Join(root, "other.txt"), "Other.\n")
	commitWorkflowInputs(t, root)
	position := publishedPosition(t, listPublishedMaterials(t, root), "need.md")
	if err := os.Remove(filepath.Join(root, "need.md")); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := precheckDocumentPosition(root, position)
	if code == 0 || !strings.Contains(stderr, "need.md") || !strings.Contains(stderr, "--materials") {
		t.Fatal("removed published material was not reported", code, stderr)
	}
}

func TestRequirementDraftsArePublishedForPrecheck(t *testing.T) {
	root := t.TempDir()
	mustWriteCLI(t, filepath.Join(root, "draft.md"), cliStructuredRequirement("Edit the original draft before committing."))
	for _, repository := range []bool{false, true} {
		if repository {
			cliGit(t, root, "init", "-q")
			mustWriteCLI(t, filepath.Join(root, ".gitignore"), "ignored.md\n")
			mustWriteCLI(t, filepath.Join(root, "ignored.md"), cliStructuredRequirement("An ignored draft is outside native discovery."))
		}
		var out, errors bytes.Buffer
		if code := Run("formal-gates", []string{"requirement", "show", "--root", root}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &errors}); code != 0 {
			t.Fatal("ordinary draft discovery failed", repository, errors.String())
		}
		if !strings.HasPrefix(out.String(), "需求：draft.md\n") {
			t.Fatal("draft discovery lost original or included ignored material", out.String())
		}
		if repository {
			out.Reset()
			if code := Run("formal-gates", []string{"workflow", "start", "--precheck", "--materials", "--root", root}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &errors}); code != 0 {
				t.Fatal("precheck material listing failed", errors.String())
			}
			materials := repliedMaterials(t, out.String())
			if !slices.ContainsFunc(materials, func(material requirementDocumentChoice) bool { return material.Path == "draft.md" }) || slices.ContainsFunc(materials, func(material requirementDocumentChoice) bool { return material.Path == "ignored.md" }) {
				t.Fatal("precheck materials lost the uncommitted draft or included ignored material", materials)
			}
		}
	}
	if _, _, err := intakeMaterials(t.TempDir(), "git"); err == nil {
		t.Fatal("explicit VCS failure silently used filesystem discovery")
	}
	broken := t.TempDir()
	mustWriteCLI(t, filepath.Join(broken, ".git"), "gitdir: missing-native-directory\n")
	mustWriteCLI(t, filepath.Join(broken, "draft.md"), cliStructuredRequirement("Broken repositories report their error."))
	if _, _, err := intakeMaterials(broken, "git"); err == nil {
		t.Fatal("damaged repository silently used filesystem discovery")
	}
}
