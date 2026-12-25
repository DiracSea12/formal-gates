package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/panel"
	"formal-gates/internal/settings"
)

func TestRepeatedReadyIntakePreservesOriginalIdentity(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	setIntakePanelPreference(t, root, false)
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Preserve the current intake until its materials change."))
	commitWorkflowInputs(t, root)
	read := func(extra ...string) app.IntakePreview {
		t.Helper()
		var output bytes.Buffer
		args := append([]string{"--root", root, "--precheck", "--requirement", "requirements.md"}, extra...)
		if code, err := runWorkflowStart(args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output}); err != nil || code != 0 {
			t.Fatal(code, err)
		}
		if strings.Contains(output.String(), "不能沿用") {
			t.Fatal("precheck reported an invalid choice the user never made", output.String())
		}
		preview, _ := repliedIntake(t, root, output.String())
		return preview
	}
	first := read("--clarification-complete")
	before := snapshotIntakePayloads(t, root)
	for _, extra := range [][]string{{"--clarification-complete"}, nil} {
		repeated := read(extra...)
		if repeated.IntakeCandidate.IntakeID != first.IntakeCandidate.IntakeID {
			t.Fatal("unchanged ready intake received a new identity", first.IntakeCandidate.IntakeID, repeated.IntakeCandidate.IntakeID)
		}
		if !reflect.DeepEqual(repeated.IntakeCandidate, first.IntakeCandidate) || !reflect.DeepEqual(snapshotIntakePayloads(t, root), before) {
			t.Fatal("repeated precheck changed the current original intake")
		}
	}
}

func TestReadyIntakePublicationSharesOnlyCurrentMaterials(t *testing.T) {
	root := t.TempDir()
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Reuse unchanged material revisions."))
	mustWriteCLI(t, filepath.Join(root, "reference.txt"), "original reference")
	prepare := func() app.IntakePreview {
		t.Helper()
		preview, err := app.PrepareIntake(root, "requirements.md", "", []string{"reference.txt"}, true)
		if err == nil {
			err = app.CompleteIntakeClarification(&preview.IntakeCandidate)
		}
		if err != nil {
			t.Fatal(err)
		}
		return preview
	}
	const callers = 6
	var results [callers]app.IntakePreview
	var paths [callers]string
	var reused [callers]bool
	var group sync.WaitGroup
	for i := range results {
		results[i] = prepare()
		group.Add(1)
		go func(i int) {
			defer group.Done()
			var err error
			exact := ""
			if i%2 == 0 {
				exact = filepath.Join(root, fmt.Sprintf("candidate-%d.json", i))
			}
			paths[i], _, reused[i], err = publishIntakePreview(root, exact, &results[i])
			if err != nil {
				t.Error(err)
			}
		}(i)
	}
	group.Wait()
	newIntakes := 0
	for i := range results {
		if !reused[i] {
			newIntakes++
		}
		body, err := os.ReadFile(paths[i])
		var original app.IntakeConfirmationReceipt
		if err != nil || json.Unmarshal(body, &original) != nil || !reflect.DeepEqual(original, results[0].IntakeCandidate) {
			t.Fatal("concurrent exact and numbered prechecks did not share one original intake", i, err)
		}
	}
	if newIntakes != 1 {
		t.Fatal("concurrent prechecks published more than one current intake", newIntakes)
	}
	for _, content := range []string{"changed reference", "original reference"} {
		mustWriteCLI(t, filepath.Join(root, "reference.txt"), content)
		preview := prepare()
		_, _, reused, err := publishIntakePreview(root, "", &preview)
		if err != nil || reused || preview.IntakeCandidate.IntakeID == results[0].IntakeCandidate.IntakeID {
			t.Fatal("material change borrowed a historical intake", reused, err)
		}
	}
}

func TestRepeatedIntakeDoesNotReopenSelectionPanel(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	run := startUnresolvedPrecheck(t)
	first, _ := repliedIntake(t, run.root, run.stdout.String())
	// read repeats the precheck. The user's choice stands or is asked for again.
	const ask = "用 workflow select 请用户选择配置"
	read := func(want string, extra ...string) {
		t.Helper()
		var output bytes.Buffer
		args := append([]string{"--root", run.root, "--precheck", "--requirement", "requirements.md"}, extra...)
		if code, err := runWorkflowStart(args, IO{Application: testDependencies(), Services: testExecutionServices(), Context: run.ctx, Stdout: &output}); err != nil || code != 0 {
			t.Fatal(code, err)
		}
		if current, _ := savedIntake(t, run.root); !reflect.DeepEqual(current.IntakeCandidate, first.IntakeCandidate) || run.peer.opens.Load() != 1 {
			t.Fatal("repeated precheck replaced or reopened the current intake", run.peer.opens.Load())
		}
		if text := output.String(); !strings.Contains(text, want) || want != ask && strings.Contains(text, ask) {
			t.Fatal("repeated precheck told another selection state", want, text)
		}
	}
	read(ask, "--clarification-complete")
	exact := filepath.Join(t.TempDir(), "current-candidate.json")
	read(ask, "--save-candidate", exact, "--clarification-complete")
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	const chosen = "本次配置"
	configuration := settings.DefaultConfiguration()
	if _, err := settings.WriteConfiguration(run.root, home, "project", chosen, configuration, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := selectPanelTestWindow(run.ctx, run.service.Instance, run.root, home, run.peer.window.ID, chosen); err != nil {
		t.Fatal("original selection", err)
	}
	run.wait(t)
	read("用户已选择配置「" + chosen + "」")
	configuration.RoundLimits = map[string]int{"product-review": 7}
	if _, err := settings.WriteConfiguration(run.root, home, "project", chosen, configuration, true, nil); err != nil {
		t.Fatal(err)
	}
	read(ask, "--clarification-complete")
}

func TestChangedIntakeOpensNewSelectionPanel(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	run := startUnresolvedPrecheck(t)
	firstWindow := run.peer.window
	first, _ := repliedIntake(t, run.root, run.stdout.String())
	mustWriteCLI(t, filepath.Join(run.root, "requirements.md"), cliStructuredRequirement("Display the changed requirement as a new intake."))
	commitWorkflowInputs(t, run.root)
	var output lockedTestBuffer
	finished := make(chan error, 1)
	go func() {
		code, err := runWorkflowStart([]string{"--root", run.root, "--precheck", "--clarification-complete", "--requirement", "requirements.md"}, IO{Application: testDependencies(), Services: testExecutionServices(), Context: run.ctx, Stdout: &output})
		if err == nil && code != 0 {
			err = fmt.Errorf("precheck returned %d", code)
		}
		finished <- err
	}()
	waitSelectionOutput(t, &output, "预检通过")
	current, _ := repliedIntake(t, run.root, output.String())
	if run.peer.opens.Load() != 2 || current.IntakeCandidate.IntakeID == first.IntakeCandidate.IntakeID || current.Revision == first.Revision {
		t.Fatal("changed materials did not open their first selection panel", run.peer.opens.Load())
	}
	if err := closePanelTestWindow(run.ctx, run.service.Instance, run.peer.window.ID); err != nil {
		t.Fatal(err)
	}
	if err := closePanelTestWindow(run.ctx, run.service.Instance, firstWindow.ID); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	run.wait(t)
}

func TestAbortedIntakeOpensNewSelectionPanelForSameMaterials(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", home)
	t.Setenv("XDG_CACHE_HOME", home)
	f := startAdmittedEngineRun(t, root)
	first, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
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
		t.Fatal("failed to cancel original run", run.Status, err)
	}
	setIntakePanelPreference(t, root, true)
	commitWorkflowInputs(t, root)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	service, err := panel.PrepareService(ctx, home, testDependencies())
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() {
		served <- service.Serve(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-served
		service.Release()
	})
	var output lockedTestBuffer
	base := http.DefaultClient.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	peer := &intakePanelTransport{base: base, server: service.Server, output: &output}
	http.DefaultClient.Transport = peer
	defer func() {
		http.DefaultClient.Transport = base
	}()
	finished := make(chan error, 1)
	go func() {
		_, err := runWorkflowStart([]string{"--root", root, "--precheck", "--clarification-complete", "--requirement", "requirements.md"}, IO{Application: testDependencies(), Services: testExecutionServices(), Context: ctx, Stdout: &output})
		finished <- err
	}()
	waitSelectionOutput(t, &output, "预检通过")
	current, _ := repliedIntake(t, root, output.String())
	if peer.opens.Load() != 1 || current.IntakeCandidate.IntakeID == first.IntakeConfirmationReceipt.IntakeID || current.IntakeCandidate.RequirementRevision != first.IntakeConfirmationReceipt.RequirementRevision {
		t.Fatal("same materials after abort did not open a new intake panel", peer.opens.Load(), current.IntakeCandidate)
	}
	paths, err := app.OriginalPayloadPaths(workflowPayloadDirectory(root, "", "intake"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.CheckIntakeSelection(root, paths[len(paths)-1], "", ""); err == nil {
		t.Fatal("new intake borrowed the historical selection")
	}
	if err := closePanelTestWindow(ctx, service.Instance, peer.window.ID); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}
