package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/panel"
)

// The external panel transport checks the real singleton identity and exact
// review-window request. Its only substitute is launching a browser window;
// the original pending finding is read through the production backend.
func reviewWindowTransport(t *testing.T, root, runID string, unavailable bool) (*panelController, *atomic.Int32) {
	t.Helper()
	canonical, err := panel.CanonicalRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := coordination.AcquirePath(panel.InstanceLockPath(canonical), "isolated panel transport")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unlock)
	const token = "isolated-review-panel-token"
	opened := &atomic.Int32{}
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Formal-Gates-Token") != token {
			http.Error(w, "wrong panel identity token", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/instance":
			json.NewEncoder(w).Encode(map[string]any{"pid": os.Getpid()})
		case r.Method == "POST" && r.URL.Path == "/api/windows/open":
			if r.Header.Get("Origin") != "http://"+r.Host || r.Header.Get("Content-Type") != "application/json" {
				http.Error(w, "missing original guarded request headers", http.StatusForbidden)
				return
			}
			var request struct {
				Intake string              `json:"intake"`
				Review *panel.ReviewWindow `json:"review"`
			}
			decoder := json.NewDecoder(r.Body)
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&request); err != nil || request.Intake != "" || request.Review == nil || request.Review.RunID != runID {
				http.Error(w, "not the original review-only window request", http.StatusBadRequest)
				return
			}
			prompt, err := (panel.Backend{Root: root}).ReviewPrompt(*request.Review)
			if err != nil || prompt.RequestID == "" || prompt.Message != "Original terminal review conclusion" || prompt.Finding.Message != "Original terminal review suggestion" {
				http.Error(w, "request did not reach the original pending review", http.StatusConflict)
				return
			}
			opened.Add(1)
			if unavailable {
				w.WriteHeader(http.StatusServiceUnavailable)
				json.NewEncoder(w).Encode(map[string]string{"error": "isolated browser launcher unavailable"})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"window": "isolated-review-window", "url": "http://" + r.Host + "/?window=isolated-review-window", "reused": opened.Load() > 1})
		default:
			http.Error(w, "unexpected panel protocol operation", http.StatusNotFound)
		}
	}))
	t.Cleanup(service.Close)
	descriptor := panel.Instance{PID: os.Getpid(), Addr: strings.TrimPrefix(service.URL, "http://"), Token: token}
	data, err := json.Marshal(descriptor)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(canonical, ".gates", "panel-instance.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	controller, err := newPanelController()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(controller.Close)
	return controller, opened
}

func TestReviewConfirmationDriveUsesOriginalWindowAndReadOnlyViewsDoNot(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, run := terminalReviewFixture(t)
	controller, opened := reviewWindowTransport(t, root, run.RunID, false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var output, stderr bytes.Buffer
	streams := IO{Stdin: strings.NewReader(""), Stdout: &output, Stderr: &stderr, Context: ctx, panelCtl: controller}
	for _, command := range []string{"show", "status", "next"} {
		if code := Run("formal-gates", []string{"workflow", command, "--root", root, "--run-id", run.RunID}, streams); code != 0 {
			t.Fatal(command, code, stderr.String())
		}
	}
	if opened.Load() != 0 {
		t.Fatal("passive inspection opened a review window")
	}
	// The consumer uses this kernel lease at workflow_consumption.go. Acquire
	// and release it before taking the complete no-change evidence snapshot.
	release, err := coordination.AcquirePath(filepath.Join(root, facade.EngineNamespace, run.RunID, "executor.lock"), "workflow consumer")
	if err != nil {
		t.Fatal(err)
	}
	release()
	before := snapshotEngineRunTree(t, root, run.RunID)
	for _, options := range [][]string{{}, {"--single-step"}, {"--single-step", "--machine"}} {
		output.Reset()
		stderr.Reset()
		count := opened.Load()
		args := append([]string{"--root", root, "--run-id", run.RunID}, options...)
		code, err := runWorkflowDrive(args, streams)
		if err != nil || code != 0 || opened.Load() != count+1 {
			t.Fatalf("drive did not deliver its original review window: options=%q code=%d opens=%d err=%v stderr=%s", options, code, opened.Load(), err, stderr.String())
		}
		if !strings.Contains(output.String(), "Original terminal review conclusion") || !strings.Contains(output.String(), "The consequence remains in the original report") {
			t.Fatal("drive lost the original host feedback", output.String())
		}
		after := snapshotEngineRunTree(t, root, run.RunID)
		if !reflect.DeepEqual(before, after) {
			t.Fatal("showing feedback decided or changed the original pending review")
		}
	}
	current, err := f.Show()
	if err != nil || !reflect.DeepEqual(current.PendingAsks, run.PendingAsks) || current.Review.Actions[0].Candidates[0].Findings[0].EffectiveDecision != "" {
		t.Fatal("presentation substituted for the original user choice", err)
	}
}

func TestReviewConfirmationMCPFactSubmissionAndModelChoiceKeepUserDecision(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, run, verification := terminalReviewSourceFixture(t)
	controller, opened := reviewWindowTransport(t, root, run.RunID, false)
	_, position, err := facade.SaveOriginalPayload(workflowPayloadDirectory(root, run.RunID, "control"), mustJSON(t, verification))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	called := false
	call := func(position int) any {
		t.Helper()
		arguments := mustJSON(t, map[string]any{"root": root, "run": 1, "candidate": position})
		value, err := callConfirmationTool("confirm_control", arguments, IO{Context: ctx, panelCtl: controller}, func(any) error { called = true; return nil }, root, "")
		if err != nil {
			t.Fatal("MCP confirmation invocation did not deliver its original review", err)
		}
		feedback := fmt.Sprint(workflowToolPresentation(value))
		if !strings.Contains(feedback, "Original terminal review conclusion") || !strings.Contains(feedback, "The consequence remains in the original report") {
			t.Fatal("MCP text feedback lost the original report", feedback)
		}
		return value
	}
	call(position)
	current, err := f.Show()
	if err != nil || called || opened.Load() != 1 || len(current.ReviewVerifications) != 0 || len(current.PendingAsks) != 1 || current.Review.Actions[0].Candidates[0].Findings[0].EffectiveDecision != "" {
		t.Fatal("factual submission bypassed or lost direct user disposition", called, opened.Load(), err)
	}
	choice, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: "CONFIRM", Reason: "Model-supplied choice is not a user decision"})
	if err != nil {
		t.Fatal(err)
	}
	_, position, err = facade.SaveOriginalPayload(workflowPayloadDirectory(root, run.RunID, "control"), mustJSON(t, choice))
	if err != nil {
		t.Fatal(err)
	}
	before := snapshotEngineRunTree(t, root, run.RunID)
	call(position)
	if called || opened.Load() != 2 || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("model-supplied protected choice executed instead of presenting original choices")
	}
}

func TestReviewConfirmationEmptyPassDoesNotAskAndLauncherFailureKeepsFeedback(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	t.Run("empty-pass", func(t *testing.T) {
		root, f, run, verification := terminalReviewSourceFixture(t, true)
		controller, opened := reviewWindowTransport(t, root, run.RunID, false)
		_, position, err := facade.SaveOriginalPayload(workflowPayloadDirectory(root, run.RunID, "control"), mustJSON(t, verification))
		if err != nil {
			t.Fatal(err)
		}
		arguments := mustJSON(t, map[string]any{"root": root, "run": 1, "candidate": position})
		value, err := callConfirmationTool("confirm_control", arguments, IO{panelCtl: controller}, func(any) error { return fmt.Errorf("empty PASS must not request approval") }, root, "")
		if err != nil || opened.Load() != 0 || !strings.Contains(fmt.Sprint(workflowToolPresentation(value)), "Original terminal review conclusion") {
			t.Fatal("empty PASS asked or lost its original feedback", opened.Load(), err)
		}
		current, err := f.Show()
		if err != nil || len(current.PendingAsks) != 0 || current.Review.Actions[0].EffectiveStatus != "PASS" {
			t.Fatal("empty PASS did not continue without a read receipt", err)
		}
	})
	t.Run("launcher-failure", func(t *testing.T) {
		root, f, run := terminalReviewFixture(t)
		controller, opened := reviewWindowTransport(t, root, run.RunID, true)
		var output bytes.Buffer
		before := snapshotEngineRunTree(t, root, run.RunID)
		code, err := runWorkflowDrive([]string{"--root", root, "--run-id", run.RunID, "--single-step"}, IO{Stdin: strings.NewReader(""), Stdout: &output, Stderr: io.Discard, panelCtl: controller})
		if code == 0 || err == nil || opened.Load() != 1 || !strings.Contains(err.Error(), "USER_CONTROL_REQUIRED") || !strings.Contains(err.Error(), "isolated browser launcher unavailable") || !strings.Contains(err.Error(), "Original terminal review conclusion") || !strings.Contains(err.Error(), "The consequence remains in the original report") {
			t.Fatal("failed GUI launch lost the feedback or proceeded", code, opened.Load(), err)
		}
		if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
			t.Fatal("failed GUI launch changed its original pending review")
		}
		current, err := f.Show()
		if err != nil || !reflect.DeepEqual(current.PendingAsks, run.PendingAsks) {
			t.Fatal("failed GUI launch removed its original Ask", err)
		}
	})
}

func TestReviewConfirmationOutputRefreshesOriginalDisposition(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, choice := range []string{"CONFIRM", "DISMISS", "DEFER"} {
		t.Run(choice, func(t *testing.T) {
			root, f, original := terminalReviewFixture(t)
			stale := workflowConsumption{Run: original, Boundary: "ASK"}
			stale.Progress.Decisions = 1
			check := func(current facade.Run, expectedBoundary string) {
				t.Helper()
				before := snapshotEngineRunTree(t, root, current.RunID)
				for _, machine := range []bool{false, true} {
					var stdout bytes.Buffer
					code, err := printCurrentWorkflowConsumption(IO{Stdout: &stdout, Stderr: io.Discard}, f, stale, machine, nil)
					if err != nil || code != 0 {
						t.Fatal("current consumption output failed", machine, code, err)
					}
					var view struct {
						Boundary string          `json:"boundary"`
						Run      json.RawMessage `json:"run"`
						Progress struct {
							Decisions int `json:"decisions"`
						} `json:"progress"`
					}
					if err := json.Unmarshal(stdout.Bytes(), &view); err != nil {
						t.Fatal(err)
					}
					if view.Boundary != expectedBoundary || view.Progress.Decisions != len(current.PendingAsks) {
						t.Fatalf("stale confirmation boundary survived: machine=%t boundary=%s expected=%s decisions=%d current=%d", machine, view.Boundary, expectedBoundary, view.Progress.Decisions, len(current.PendingAsks))
					}
					if machine {
						var shown facade.Run
						if err := json.Unmarshal(view.Run, &shown); err != nil || !reflect.DeepEqual(shown.Next, current.Next) || !reflect.DeepEqual(shown.PendingAsks, current.PendingAsks) || !bytes.Equal(mustJSON(t, shown.Review), mustJSON(t, current.Review)) {
							t.Fatal("machine output did not retain the complete current original review protocol and obligations", err)
						}
					} else {
						var shown struct {
							Next struct {
								Kind string `json:"kind"`
							} `json:"next"`
							Questions []json.RawMessage `json:"questions"`
							Feedback  string            `json:"reviewFeedback"`
						}
						if err := json.Unmarshal(view.Run, &shown); err != nil || shown.Next.Kind != string(current.Next.Kind) || len(shown.Questions) != len(current.PendingAsks) || shown.Feedback != workflowReviewFeedback(current.Review) {
							t.Fatal("normal output concealed original feedback or retained a disposed question", err)
						}
					}
				}
				if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, current.RunID)) {
					t.Fatal("refreshing confirmation output changed the engine")
				}
			}
			check(original, "ASK")
			candidate, err := f.PrepareControl(facade.ControlInput{Ask: 1, Choice: choice, Reason: "Direct user disposition must appear in the returned consumption"})
			if err != nil {
				t.Fatal(err)
			}
			_, current, err := f.SubmitUserControl(candidate, func(any) error { return nil })
			if err != nil || len(current.PendingAsks) != 0 || string(current.Next.Kind) == "ASK" {
				t.Fatal("original disposition did not clear its finding Ask", err)
			}
			check(current, string(current.Next.Kind))
			beforeFinding := original.Review.Actions[0].Candidates[0].Findings[0]
			finding := current.Review.Actions[0].Candidates[0].Findings[0]
			if finding.EffectiveDecision != choice || finding.Revised || finding.Digest != beforeFinding.Digest || !reflect.DeepEqual(finding.Evidence, beforeFinding.Evidence) {
				t.Fatal("output verification changed the original finding or claimed a revision", finding)
			}
		})
	}
}
