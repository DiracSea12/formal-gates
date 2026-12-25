package cli

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
	"formal-gates/internal/panel"
)

// projectFiles reads every file of a project, so a test can require that a
// command changed none of them.
func projectFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		body, err := os.ReadFile(path)
		files[path] = string(body)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return files
}

// diagnosis runs workflow diagnose as a shell does and requires it to leave
// the project alone.
func diagnosis(t *testing.T, root string, args ...string) string {
	t.Helper()
	before := projectFiles(t, root)
	var stdout, stderr bytes.Buffer
	streams := testIO()
	streams.Stdout, streams.Stderr = &stdout, &stderr
	if code := Run("formal-gates", append([]string{"workflow", "diagnose", "--root", root}, args...), streams); code != 0 || stderr.Len() != 0 {
		t.Fatal("diagnosis failed", code, stderr.String())
	}
	if !maps.Equal(before, projectFiles(t, root)) {
		t.Fatal("diagnosis changed the project")
	}
	return strings.TrimSpace(stdout.String())
}

func TestWorkflowDiagnoseTellsWhetherTheRunCanGoOn(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root := t.TempDir()
	f := startAdmittedEngineRunForOwner(t, root, host.Claude, app.OwnerBinding{Session: "owner-session"}, []string{host.Claude})
	statePath := filepath.Join(root, app.EngineNamespace, f.RunID(), "state.json")
	original, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	identity := []string{"流程：" + f.RunID(), "状态文件：" + statePath}
	for name, test := range map[string]struct {
		change       func(string) string
		want, absent []string
	}{
		"usable": {
			change: func(state string) string { return state },
			want:   []string{"归属会话：owner-session", "流程进行中。", "当前程序可以读写。"},
			absent: []string{"Version", "Digest", "不能读写"},
		},
		"other version": {
			change: func(state string) string {
				return strings.Replace(state, `"stateSchemaVersion": "`, `"stateSchemaVersion": "0`, 1)
			},
			want:   []string{"归属会话：owner-session", "流程还没有结束。", "当前程序不能读写它", "stateSchemaVersion", "换回原来那个安装后可以继续"},
			absent: []string{"definitionDigest", "已损坏", "升级"},
		},
		"other installation": {
			change: func(state string) string { return state },
			want:   []string{"归属会话：owner-session", "流程还没有结束。", "当前程序不能读写它", "no active registry record", "换回原来那个安装后可以继续"},
			absent: []string{"已损坏", "升级"},
		},
		"damaged": {
			change: func(state string) string { return state[:len(state)/2] },
			want:   []string{"当前程序不能读写它", "已损坏", "unexpected end of JSON input", "由用户决定"},
			absent: []string{"换回", "升级", "归属会话"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			state := test.change(string(original))
			if (state != string(original)) != (name == "other version" || name == "damaged") {
				t.Fatal("the fixture did not change the state as intended")
			}
			mustWriteCLI(t, statePath, state)
			if name == "other installation" {
				registry := filepath.Join(os.Getenv("HOME"), ".formal-gates", "registry.json")
				saved := readNativeConsumerFile(t, registry)
				var document map[string]any
				if err := json.Unmarshal(saved, &document); err != nil {
					t.Fatal(err)
				}
				document["records"] = []any{}
				mustWriteCLI(t, registry, string(mustJSON(t, document)))
				defer mustWriteCLI(t, registry, string(saved))
			}
			text := diagnosis(t, root)
			for _, want := range append(test.want, identity...) {
				if strings.Count(text, want) != 1 {
					t.Errorf("missing or repeated %q in\n%s", want, text)
				}
			}
			for _, absent := range test.absent {
				if strings.Contains(text, absent) {
					t.Errorf("unexpected %q in\n%s", absent, text)
				}
			}
			for _, args := range [][]string{{"--run-id", f.RunID()}, {"--path", statePath}} {
				if same := diagnosis(t, root, args...); same != text {
					t.Errorf("%v describes the same run differently:\n%s\ninstead of\n%s", args, same, text)
				}
			}
		})
	}
}

// TestUnreadableRunKeepsItsReasonAcrossEntries: the panel, the run choice and
// the diagnosis list the same unfinished run and give the same reason when it
// cannot be opened. Such a run no longer holds its configuration.
func TestUnreadableRunKeepsItsReasonAcrossEntries(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	nativeReviewHome(t)
	root := t.TempDir()
	f := startAdmittedEngineRunForOwner(t, root, host.Claude, app.OwnerBinding{Session: "owner-session"}, []string{host.Claude})
	home := os.Getenv("HOME")
	registry := filepath.Join(home, ".formal-gates", "registry.json")
	var installations map[string]any
	if err := json.Unmarshal(readNativeConsumerFile(t, registry), &installations); err != nil {
		t.Fatal(err)
	}
	installations["records"] = []any{}
	request := filepath.Join(root, app.EngineNamespace, f.RunID(), "request.json")
	streams := testIO()
	streams.Application.ResolveInstallation = installation.ResolveRunInstallation
	for name, test := range map[string]struct{ path, body, reason string }{
		"readable":           {request, string(readNativeConsumerFile(t, request)), ""},
		"other installation": {registry, string(mustJSON(t, installations)), "no active registry record"},
		"damaged request":    {request, `{"runId":`, "request JSON is invalid"},
	} {
		t.Run(name, func(t *testing.T) {
			saved := string(readNativeConsumerFile(t, test.path))
			mustWriteCLI(t, test.path, test.body)
			defer mustWriteCLI(t, test.path, saved)

			state, err := panel.Backend{Application: streams.Application, Root: root, Home: home}.State()
			if err != nil || len(state.Runs) != 1 || state.Runs[0].RunID != f.RunID() {
				t.Fatal("the panel lost the run", state.Runs, err)
			}
			choices, err := streams.workflowRunChoices(root, "")
			if err != nil || len(choices) != 1 || choices[0].id != f.RunID() {
				t.Fatal("the run choice lost the run", choices, err)
			}
			listed, text := choices[0].text(1), diagnosis(t, root)
			if test.reason == "" {
				if state.Runs[0].Error != "" || choices[0].openErr != nil || !strings.Contains(text, "当前程序可以读写。") || len(state.Bindings) != 1 {
					t.Fatal("a readable run is reported unreadable", state.Runs[0].Error, listed, text, state.Bindings)
				}
				return
			}
			if len(state.Bindings) != 0 {
				t.Error("an unreadable run holds its configuration", state.Bindings)
			}
			if name == "damaged request" && strings.Contains(text, "换回原来那个安装") {
				t.Error("the diagnosis blames the installation for a damaged file", text)
			}
			for entry, shown := range map[string]string{"panel": state.Runs[0].Error, "choice": listed, "diagnosis": text} {
				if !strings.Contains(shown, test.reason) {
					t.Errorf("%s hides the reason %q: %s", entry, test.reason, shown)
				}
			}
		})
	}
}

func TestWorkflowDiagnoseSizeDoesNotFollowTheState(t *testing.T) {
	texts := map[int]string{}
	for _, size := range []int{0, 1 << 20} {
		root := filepath.Join(t.TempDir(), "workspace")
		path := filepath.Join(root, ".gates", "tmp", "previous", "state.json")
		mustWriteCLI(t, path, string(mustJSON(t, map[string]any{"runId": "previous", "ownerSession": "old-owner", "status": "ACTIVE", "actions": strings.Repeat("x", size)})))
		texts[size] = strings.ReplaceAll(diagnosis(t, root), root, "")
	}
	if texts[0] != texts[1<<20] {
		t.Fatal("the diagnosis follows the size of the state", len(texts[0]), len(texts[1<<20]))
	}
}

func TestWorkflowDiagnoseEnumeratesOriginalStates(t *testing.T) {
	root := filepath.Join(t.TempDir(), "workspace[active]")
	current := filepath.Join(root, ".gates", "engine", "current", "state.json")
	child := filepath.Join(root, ".gates", "engine", "current-child", "state.json")
	history := filepath.Join(root, ".gates", "tmp", "residual", "state.json")
	mustWriteCLI(t, current, `{"stateSchemaVersion":"0","content":{"runId":"current","ownerSession":"current-owner"}}`)
	mustWriteCLI(t, child, `{"stateSchemaVersion":"0","content":{"runId":"current-child","sliceChild":{"masterRunId":"current"}}}`)
	mustWriteCLI(t, history, `{"runId":"residual","ownerSession":"residual-owner","status":"UNVERIFIED"}`)
	text := diagnosis(t, root)
	at := 0
	for _, want := range []string{
		"流程：current\n状态文件：" + current + "\n归属会话：current-owner\n流程还没有结束。\n当前程序不能读写它",
		"流程：current-child\n状态文件：" + child + "\n上级流程：current\n流程还没有结束。\n当前程序不能读写它",
		"流程：residual\n状态文件：" + history + "\n归属会话：residual-owner\n记录的状态：UNVERIFIED\n",
	} {
		next := strings.Index(text[at:], want)
		if next < 0 {
			t.Fatalf("missing or misplaced %q in\n%s", want, text)
		}
		at += next + len(want)
	}
	if strings.Count(text, "历史记录，当前程序不读写它") != 1 || !strings.Contains(text[at:], "历史记录") {
		t.Fatal("the historical directory was not told apart", text)
	}
}

func TestWorkflowDiagnoseEmptyProjectIsReadOnly(t *testing.T) {
	root := t.TempDir()
	if text := diagnosis(t, root); text != "没有发现流程状态或残留资源。" {
		t.Fatal("empty project", text)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("diagnose wrote to an empty project: %v %v", entries, err)
	}
}

func TestWorkflowDiagnoseUsesCurrentRunEvidence(t *testing.T) {
	for _, test := range []struct {
		name     string
		files    []string
		explicit bool
		damaged  bool
	}{
		{name: "active", files: []string{"state.json", "terminal-summary.intent.json"}},
		{name: "summary", files: []string{"terminal-summary.json", "terminal-summary.intent.json"}},
		{name: "terminal-intent", files: []string{"terminal-summary.intent.json"}},
		{name: "unreadable-current", files: []string{"state.json"}, damaged: true},
		{name: "historical"},
		{name: "explicit-historical", files: []string{"state.json"}, explicit: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			const runID = "same-run"
			legacy := filepath.Join(root, ".gates", "tmp", runID, "state.json")
			mustWriteCLI(t, legacy, `{"runId":"same-run","status":"HISTORICAL"}`)
			current := filepath.Join(root, app.EngineNamespace, runID)
			want := legacy
			if len(test.files) > 0 && !test.explicit {
				want = filepath.Join(current, test.files[0])
			}
			for _, name := range test.files {
				path := filepath.Join(current, name)
				if test.damaged {
					if err := os.MkdirAll(path, 0o700); err != nil {
						t.Fatal(err)
					}
					continue
				}
				mustWriteCLI(t, path, `{"runId":"same-run","status":"ORIGINAL"}`)
			}
			args := []string{"--run-id", runID}
			if test.explicit {
				args = append(args, "--path", legacy)
			}
			text := diagnosis(t, root, args...)
			if strings.Count(text, "状态文件：") != 1 || !strings.Contains(text, "状态文件："+want+"\n") {
				t.Fatalf("diagnosed another file than %s:\n%s", want, text)
			}
			if test.damaged != strings.Contains(text, "已损坏") {
				t.Fatal("wrong judgement of the file", text)
			}
		})
	}
}

func TestWorkflowDiagnoseReportsAMissingRun(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run("formal-gates", []string{"workflow", "diagnose", "--root", t.TempDir(), "--run-id", "absent-run"}, IO{Stdout: &stdout, Stderr: &stderr})
	if code == 0 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "absent-run") {
		t.Fatal("a missing run was diagnosed", code, stdout.String(), stderr.String())
	}
}

func TestWorkflowDiagnoseListsResidualResources(t *testing.T) {
	root := t.TempDir()
	commitWorkflowInputs(t, root)
	cliGit(t, root, "update-ref", "refs/formal-gates/finished-run/candidate", "HEAD")
	text := diagnosis(t, root)
	for _, want := range []string{"残留资源", "refs/formal-gates/finished-run/candidate", "--cleanup-resources"} {
		if strings.Count(text, want) != 1 {
			t.Fatalf("missing or repeated %q in\n%s", want, text)
		}
	}
	if json.Valid([]byte(text)) {
		t.Fatal("residual resources are not explained", text)
	}
}
