package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"formal-gates/internal/host"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func snapshotIntakePayloads(t *testing.T, root string) map[string]string {
	t.Helper()
	paths, err := app.OriginalPayloadPaths(workflowPayloadDirectory(root, "", "intake"))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, path := range paths {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		files[path] = string(body)
	}
	return files
}

func assertIntakePayloadWithoutRun(t *testing.T, root string, want app.IntakeConfirmationReceipt, output []byte, before map[string]string) {
	t.Helper()
	published, position := repliedIntake(t, root, string(output))
	path, _, err := selectOriginalPayload(workflowPayloadDirectory(root, "", "intake"), position, &bytes.Buffer{})
	if err != nil || want.IntakeID == "" || !reflect.DeepEqual(published.IntakeCandidate, want) {
		t.Fatal("original candidate content changed", published.IntakeCandidate, err)
	}
	after := snapshotIntakePayloads(t, root)
	if _, exists := before[path]; exists || len(after) != len(before)+1 {
		t.Fatal("precheck did not publish exactly its new intake", path, before, after)
	}
	for original, body := range before {
		if actual, exists := after[original]; !exists || actual != body {
			t.Fatal("precheck changed an existing original intake", original)
		}
	}
	for _, path := range []string{app.EngineNamespace, ".gates/registry.json"} {
		if _, err := os.Stat(filepath.Join(root, path)); !os.IsNotExist(err) {
			t.Fatal("preparation started a run or registry", path, err)
		}
	}
}

func TestIntakeSelectsOriginalDocumentsAndMaterialPositions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	request := cliStructuredRequirement("Select original materials.")
	mustWriteCLI(t, filepath.Join(root, "need.md"), request)
	mustWriteCLI(t, filepath.Join(root, "design.txt"), "Complete independent solution\r\n原文  ")
	mustWriteCLI(t, filepath.Join(root, "reference.txt"), "Original reference\n")
	commitWorkflowInputs(t, root)
	var out, stderr bytes.Buffer
	invoke := func(args ...string) {
		t.Helper()
		out.Reset()
		stderr.Reset()
		if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
			t.Fatal(args, stderr.String())
		}
	}
	invoke("workflow", "start", "--root", root, "--precheck", "--materials")
	materials := repliedMaterials(t, out.String())
	if len(materials) != 3 {
		t.Fatal("material positions", out.String())
	}
	selection := []string{"workflow", "start", "--root", root, "--precheck",
		"--document", strconv.Itoa(publishedPosition(t, materials, "need.md")),
		"--solution-document", strconv.Itoa(publishedPosition(t, materials, "design.txt")),
		"--artifact-document", strconv.Itoa(publishedPosition(t, materials, "reference.txt"))}
	invoke(selection...)
	preview, _ := repliedIntake(t, root, out.String())
	if preview.IntakeCandidate.RequirementSource != "need.md" || len(preview.Materials) != 3 || preview.IntakeCandidate.SolutionRevision != preview.Materials[0].Revision {
		t.Fatal("selected original materials were rebound", preview)
	}
	assertIntakePayloadWithoutRun(t, root, preview.IntakeCandidate, out.Bytes(), nil)
	original, err := os.ReadFile(filepath.Join(root, "design.txt"))
	if err != nil || string(original) != "Complete independent solution\r\n原文  " {
		t.Fatal("precheck changed original bytes", err)
	}
	before := snapshotIntakePayloads(t, root)
	invoke(selection...)
	repeated, _ := repliedIntake(t, root, out.String())
	if repeated.IntakeCandidate.IntakeID == preview.IntakeCandidate.IntakeID || !reflect.DeepEqual(repeated.Materials, preview.Materials) || repeated.IntakeCandidate.Digest != preview.IntakeCandidate.Digest {
		t.Fatal("repeated precheck lost material bindings or reused intake identity", repeated)
	}
	assertIntakePayloadWithoutRun(t, root, repeated.IntakeCandidate, out.Bytes(), before)
	t.Log("published positions preserved full original intake; repeated preparation published an independent identity and preserved existing payload bytes without run/registry")
}

func TestIntakePrecheckPreservesMaterialBytes(t *testing.T) {
	t.Parallel()
	for _, multiple := range []bool{false, true} {
		t.Run(strconv.FormatBool(multiple), func(t *testing.T) {
			root := t.TempDir()
			originals := map[string]string{"request.md": cliStructuredRequirement("Preserve the confirmed material bytes.\r\n")}
			if multiple {
				originals["design.md"] = cliStructuredRequirement("Independent solution.\r\n")
				originals["reference.txt"] = "原参考\n"
			}
			for path, content := range originals {
				mustWriteCLI(t, filepath.Join(root, path), content)
			}
			commitWorkflowInputs(t, root)
			var out, stderr bytes.Buffer
			invoke := func(flags ...string) int {
				t.Helper()
				out.Reset()
				stderr.Reset()
				args := append([]string{"workflow", "start", "--precheck", "--root", root}, flags...)
				return Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr})
			}
			if invoke("--materials") != 0 {
				t.Fatal(stderr.String())
			}
			materials := repliedMaterials(t, out.String())
			if len(materials) != len(originals) {
				t.Fatal("ordinary material positions", out.String())
			}
			positions := map[string]int{}
			for _, material := range materials {
				positions[material.Path] = material.Position
			}
			documentPositions := map[string]int{"request.md": 1}
			if multiple {
				if invoke() != 0 {
					t.Fatal(stderr.String())
				}
				choices := repliedMaterials(t, out.String())
				documentPositions = map[string]int{}
				for _, choice := range choices {
					documentPositions[choice.Path] = choice.Position
				}
				if want := map[string]int{"request.md": positions["request.md"], "design.md": positions["design.md"]}; !maps.Equal(documentPositions, want) {
					t.Fatal("ambiguous intake lost its original document positions", out.String())
				}
				if paths, err := app.OriginalPayloadPaths(workflowPayloadDirectory(root, "", "intake")); err != nil || len(paths) != 0 {
					t.Fatal("ambiguous selection saved a candidate", paths, err)
				}
			}
			flags := []string{"--document", strconv.Itoa(documentPositions["request.md"])}
			if multiple {
				flags = append(flags, "--solution-document", strconv.Itoa(positions["design.md"]), "--artifact-document", strconv.Itoa(positions["reference.txt"]))
			}
			for range 2 {
				before := snapshotIntakePayloads(t, root)
				if invoke(flags...) != 0 {
					t.Fatal(stderr.String())
				}
				preview, _ := repliedIntake(t, root, out.String())
				if preview.RequirementDocument == nil || preview.IntakeCandidate.RequirementSource != "request.md" || preview.IntakeCandidate.RequirementRevision != preview.RequirementDocument.ContentDigest || len(preview.Materials) != len(originals) {
					t.Fatal("precheck changed original confirmation material", preview)
				}
				for _, material := range preview.Materials {
					if material.Content != strings.ReplaceAll(originals[material.Path], "\r\n", "\n") {
						t.Fatal("selected material lost its original bytes", material)
					}
				}
				assertIntakePayloadWithoutRun(t, root, preview.IntakeCandidate, out.Bytes(), before)
			}
			ordinary := "# 普通需求与方案\r\n保留原文、空格  和引号 \"原样\"。\r\n"
			mustWriteCLI(t, filepath.Join(root, "ordinary.md"), ordinary)
			cliGit(t, root, "add", "ordinary.md")
			cliGit(t, root, "commit", "-qm", "Additional confirmed input")
			for attempt := 0; attempt < 2; attempt++ {
				flags := []string{"--requirement", "ordinary.md"}
				if attempt == 1 {
					if code := invoke("--materials"); code != 0 {
						t.Fatal(stderr.String())
					}
					choices := repliedMaterials(t, out.String())
					for _, choice := range choices {
						if choice.Path == "ordinary.md" {
							flags = []string{"--document", strconv.Itoa(choice.Position)}
						}
					}
					if flags[0] != "--document" {
						t.Fatal("ordinary material missing from choices", choices)
					}
				}
				before := snapshotIntakePayloads(t, root)
				if code := invoke(flags...); code != 0 {
					t.Fatal("ordinary material preparation failed", stderr.String())
				}
				preview, _ := repliedIntake(t, root, out.String())
				if preview.RequirementDocument != nil || preview.Content != strings.ReplaceAll(ordinary, "\r\n", "\n") {
					t.Fatal("ordinary material lost original content", preview)
				}
				assertIntakePayloadWithoutRun(t, root, preview.IntakeCandidate, out.Bytes(), before)
				if _, err := app.CheckIntakeCandidate(root, preview.IntakeCandidate, true); err == nil {
					t.Fatal("start confirmation accepted invalid requirement structure")
				}
				if _, err := os.Stat(filepath.Join(root, app.EngineNamespace)); !os.IsNotExist(err) {
					t.Fatal("ordinary precheck started run", err)
				}
			}
			originals["ordinary.md"] = ordinary
			for path, content := range originals {
				actual, err := os.ReadFile(filepath.Join(root, path))
				if err != nil || string(actual) != content {
					t.Fatal("intake changed source material", path, err)
				}
			}
		})
	}
}

func TestControlPayloadSelectionConfirmsOriginalAskWithoutRewriting(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	f := startAdmittedEngineRun(t, root)
	var out, stderr bytes.Buffer
	call := func(args ...string) {
		t.Helper()
		out.Reset()
		stderr.Reset()
		args = append([]string{"workflow"}, args...)
		args = append(args, "--root", root)
		if code := runWithHostConfirmation(t, args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
			t.Fatal(args, stderr.String())
		}
	}
	before := snapshotEngineRunTree(t, root, "writer-exclusive")
	for _, command := range []string{"show", "status", "next"} {
		call(command)
	}
	if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, "writer-exclusive")) {
		t.Fatal("pure projections saved payloads or state")
	}
	call("next", "--request", "ABORT")
	if preparedCandidate(t, out.String()) != 1 {
		t.Fatal(out.String())
	}
	if run, err := f.Show(); err != nil || len(run.PendingAsks) != 0 {
		t.Fatal("preparation applied request before confirmation", run, err)
	}
	paths, _ := app.OriginalPayloadPaths(workflowPayloadDirectory(root, "writer-exclusive", "control"))
	original, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	// Cancelling the run is the user's chat decision; confirm_conversation
	// submits each selected original candidate.
	var pending app.ControlCandidate
	if err := json.Unmarshal(original, &pending); err != nil {
		t.Fatal(err)
	}
	pending.Event.Request.Adoption = nil
	if _, _, err := f.SubmitConversationControl(host.Call{}, pending); err != nil {
		t.Fatal(err)
	}
	run, err := f.Show()
	if err != nil || len(run.PendingAsks) != 1 {
		t.Fatal(run, err)
	}
	request := run.PendingAsks[0]
	reason := "真实用户原文 \"拒绝\"\r\n尾随空格  "
	call("next", "--ask", "1", "--choice", "decline", "--reason", reason)
	if preparedCandidate(t, out.String()) != 2 {
		t.Fatal("payload ordinal shifted", out.String())
	}
	if got, err := os.ReadFile(paths[0]); err != nil || !bytes.Equal(got, original) {
		t.Fatal("preparing another candidate replaced original", err)
	}
	call("submit", "--confirmation-candidate", "2", "--conversation", "--single-step")
	run, err = f.Show()
	if err != nil || len(run.PendingAsks) != 0 || run.Status != "ACTIVE" {
		t.Fatal(run, err)
	}
	paths, _ = app.OriginalPayloadPaths(workflowPayloadDirectory(root, "writer-exclusive", "control"))
	var candidate app.ControlCandidate
	if err := readJSONFileInto(paths[1], &candidate); err != nil || candidate.Event.Decide.Request != workflow.RequestID(request.RequestID) || candidate.Input.Reason != reason {
		t.Fatal("original request/token/content lost", candidate, err)
	}
	accepted := snapshotEngineRunTree(t, root, "writer-exclusive")
	call("submit", "--confirmation-candidate", "2", "--conversation", "--single-step")
	if !reflect.DeepEqual(accepted, snapshotEngineRunTree(t, root, "writer-exclusive")) {
		t.Fatal("replay modified original accepted state")
	}
	t.Log("program payload positions 1/2 selected original request and Ask decision; preparation had no effect; exact text and replay preserved")
}

func TestProgressPayloadSelectionReadsOriginalCursor(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	startAdmittedEngineRun(t, root)
	var out, stderr bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "progress", "--root", root, "--save-progress"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
		t.Fatal(stderr.String())
	}
	paths, _ := app.OriginalPayloadPaths(workflowPayloadDirectory(root, "writer-exclusive", "progress"))
	if len(paths) != 1 {
		t.Fatal(paths)
	}
	original, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	var cursor app.Progress
	if err := json.Unmarshal(original, &cursor); err != nil {
		t.Fatal(err)
	}
	before := snapshotEngineRunTree(t, root, "writer-exclusive")
	out.Reset()
	if code := Run("formal-gates", []string{"workflow", "progress", "--root", root, "--after", "1", "--machine"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
		t.Fatal(stderr.String())
	}
	var next app.Progress
	if json.Unmarshal(out.Bytes(), &next) != nil || next.AfterRevision != cursor.Revision || next.Root != root || next.RunID != cursor.RunID || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, "writer-exclusive")) {
		t.Fatal("cursor selection changed owner/revision/state", out.String())
	}
	t.Logf("saved progress position 1 consumed original revision %d without writing state or cursor", cursor.Revision)
}

func prepareNativePermission(t *testing.T, root, request string, selection ...string) string {
	t.Helper()
	var out, stderr bytes.Buffer
	args := append([]string{"native", "respond", "--root", root, "--choice", "1"}, selection...)
	if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code != 0 {
		t.Fatal(code, stderr.String())
	}
	var preview struct {
		Material  string
		Question  map[string]any
		Selection map[string]any
	}
	if err := json.Unmarshal(out.Bytes(), &preview); err != nil || preview.Material == "" || preview.Question["request_id"] != request || preview.Selection["choice"] != float64(1) {
		t.Fatal("native preparation lost its original request or selection", preview, err)
	}
	return preview.Material
}

func TestNativePermissionDecisionBindsOriginalRequest(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	startAdmittedEngineRun(t, root)
	job := filepath.Join(root, app.EngineNamespace, "writer-exclusive", "jobs", "original")
	path := filepath.Join(job, "interaction-pending.json")
	const first = `{"connection":1,"method":"session/request_permission","options":[{"optionId":"allow-once","name":"Allow once","kind":"allow_once"}],"request_id":"41","status":"pending"}`
	const second = `{"connection":1,"method":"session/request_permission","options":[{"optionId":"reject-once","name":"Reject","kind":"reject_once"}],"request_id":"42","status":"pending"}`
	const both = "[" + first + "," + second + "]"
	writeLiveNativePendingCLI(t, "dsh", path, both)
	allow := prepareNativePermission(t, root, "41", "--question", "1")
	reject := prepareNativePermission(t, root, "42", "--question", "2")
	for _, material := range []string{allow, reject} {
		decisions, err := app.OriginalPayloadPaths(filepath.Dir(material))
		if err != nil || len(decisions) != 1 || decisions[0] != material {
			t.Fatal("expected the first decision for each request", decisions, material, err)
		}
	}
	var out, stderr bytes.Buffer
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}
	if code := Run("formal-gates", []string{"native", "show", "--root", root, "--decision-file", allow}, streams); code == 0 {
		t.Fatal("native show accepted an answer file")
	}
	answerPath := filepath.Join(job, "interaction-answer.json")
	if _, err := os.Stat(answerPath); !os.IsNotExist(err) {
		t.Fatal("preparation answered before confirmation")
	}
	confirm := func(material string) int {
		stderr.Reset()
		return runWithHostConfirmation(t, []string{"native", "respond", "--decision-file", material}, streams)
	}
	writeLiveNativePendingCLI(t, "dsh", path, strings.Replace(both, `"connection":1`, `"connection":2`, 1))
	if code := confirm(allow); code == 0 || !strings.Contains(stderr.String(), "native question changed") {
		t.Fatal("reconnected request consumed another connection's decision", code, stderr.String())
	}

	writeLiveNativePendingCLI(t, "dsh", path, "["+second+"]")
	if code := confirm(allow); code == 0 || !strings.Contains(stderr.String(), "native question changed") {
		t.Fatal("CLI applied the withdrawn request's decision", code, stderr.String())
	}
	call, close := serveToolConnection(t, nil, true, func(id any, params map[string]any) (any, map[string]any) {
		t.Fatal("withdrawn request prompted for another decision", params)
		return nil, nil
	})
	defer close()
	if result := call("confirm_native", map[string]any{"root": root, "question": 1, "decision": 1}); result["isError"] != true {
		t.Fatal("question and decision numbers authorized a different request", result)
	}
	result := call("confirm_native", map[string]any{"root": root, "material": allow})
	if result["isError"] != true || !strings.Contains(fmt.Sprint(result["content"]), "does not belong") {
		t.Fatal("MCP did not reject the withdrawn request", result)
	}
	if _, err := os.Stat(answerPath); !os.IsNotExist(err) {
		t.Fatal("withdrawn request delivered a decision to the remaining question", err)
	}
	if code := confirm(reject); code != 0 {
		t.Fatal(stderr.String())
	}
	var answer map[string]any
	if err := readJSONFileInto(answerPath, &answer); err != nil || answer["connection"] != float64(1) || answer["request_id"] != "42" || answer["option"] != "reject-once" {
		t.Fatal("original native answer binding lost", answer, err)
	}
}

func TestOriginalPayloadPositionsRemainStableUnderConcurrentPreparation(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	var group sync.WaitGroup
	for i := 0; i < 8; i++ {
		group.Add(1)
		go func(i int) {
			defer group.Done()
			if _, _, err := app.SaveOriginalPayload(directory, []byte(strconv.Itoa(i))); err != nil {
				t.Error(err)
			}
		}(i)
	}
	group.Wait()
	paths, err := app.OriginalPayloadPaths(directory)
	if err != nil || len(paths) != 8 {
		t.Fatal(paths, err)
	}
	originals := map[string]string{}
	for _, path := range paths {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		originals[path] = string(body)
	}
	_, position, err := app.SaveOriginalPayload(directory, []byte("additional"))
	if err != nil || position != 9 {
		t.Fatal(position, err)
	}
	after, _ := app.OriginalPayloadPaths(directory)
	for i, path := range paths {
		body, err := os.ReadFile(after[i])
		if err != nil || after[i] != path || string(body) != originals[path] {
			t.Fatal("original payload position or bytes changed", i, err)
		}
	}
}

func TestPayloadSaveFailurePreservesCompleteOriginalFile(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "candidate.json")
	original := []byte("complete original candidate\r\n  ")
	if err := app.WriteOriginalPayload(path, original, false); err != nil {
		t.Fatal(err)
	}
	if err := app.WriteOriginalPayload(path, []byte("replacement"), true); !os.IsExist(err) {
		t.Fatal("exclusive save replaced original", err)
	}
	body, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(body, original) {
		t.Fatal("failed publication changed original bytes", err)
	}
	if err := app.WriteOriginalPayload(directory, []byte("replacement"), false); err == nil {
		t.Fatal("file save replaced a directory")
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 1 || entries[0].Name() != "candidate.json" {
		t.Fatal("failed payload save left temporary or partial publication", entries, err)
	}
	if err := saveWorkflowCandidate(path, map[string]any{"revision": uint64(9007199254740993), "text": "原文  "}); err != nil {
		t.Fatal(err)
	}
	body, err = os.ReadFile(path)
	if err != nil || !bytes.Contains(body, []byte("9007199254740993")) || !bytes.Contains(body, []byte("原文  ")) {
		t.Fatal("shared exact candidate writer lost original values", err)
	}
	var out bytes.Buffer
	if _, err := printPayloadValue(&out, map[string]any{"revision": uint64(9007199254740993), "text": "原文  "}, "confirmationCandidate", 1); err != nil || !strings.Contains(out.String(), "9007199254740993") {
		t.Fatal("payload display changed original integer", out.String(), err)
	}
	t.Log("failed exclusive/replace publication retained complete original bytes without partial payloads; exact candidate and display preserved original integer and text")
}
