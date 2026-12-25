package acceptance_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	_ "formal-gates/internal/harness" // Register native adapters for trusted program Start recovery.
	"formal-gates/internal/settings"
	"formal-gates/internal/testservice"
)

// installedStartProject uses a complete package and a real Git repository.
// Hooks are skipped: controls and native effects cross the installed process
// boundary; simulated host observations use the typed app without a model.
type installedStartProject struct {
	binary, home, source, project, base string
	intakePosition                      int
	preview                             app.IntakePreview
	intake                              app.IntakeConfirmationReceipt
}

func newInstalledStartProject(t *testing.T) installedStartProject {
	t.Helper()
	repository, err := filepath.Abs(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	p := installedStartProject{home: t.TempDir(), project: t.TempDir()}
	testkit.ConfigureNativePaths(t, p.project, "claude", "codex", "zcode")
	p.binary = executablePath(filepath.Join(p.home, ".local", "bin", "formal-gates"))
	buildInstalledBinaryAt(t, repository, "./cmd/formal-gates", p.binary)
	p.source = isolatedInstallSource(t, repository, p.binary)
	quality, err := os.ReadFile(filepath.Join(p.source, "gates", "implementation-quality-gate.md"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.source, "gates", "quality.md"), quality, 0600); err != nil {
		t.Fatal(err)
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(p.project, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("requirements.md", "# Application\n\n## 需求点\n\n### REQ-001：Installed native workflow\n\n#### 要求\nReview the application through the installed native workflow.\n\n#### 验收条件\n- AC-001：Keep the admitted host and native base.\n\n#### 来源\nUser contract.\n")
	write("design.md", "# Design\nUse the admitted installation and the native Git provider.\n")
	write("app.go", "package main\nfunc main() {}\n")
	write(".gitignore", ".gates/\n.formal-gates-resources/\n.claude/\n.codex/\nAGENTS.md\n")
	for _, args := range [][]string{{"init", "-q"}, {"config", "user.name", "Installed workflow"}, {"config", "user.email", "workflow@example.invalid"}, {"config", "core.autocrlf", "false"}, {"add", "."}, {"commit", "-qm", "Application"}} {
		p.git(t, args...)
	}
	p.base = p.git(t, "rev-parse", "HEAD")
	p.call(t, nil, "settings", "set", "panelSelection", "false", "--root", p.project, "--scope", "project")
	p.prepareIntake(t, "requirements.md")
	return p
}

// prepareIntake prechecks the project materials. A base fixes the revision the
// run starts from; without one the run starts from the current revision.
func (p *installedStartProject) prepareIntake(t *testing.T, requirementPath string, base ...string) {
	t.Helper()
	// 夹具用户已完成需求澄清；预检记录该完成事实，启动才被接纳。
	args := []string{"workflow", "start", "--precheck", "--clarification-complete", "--root", p.project, "--requirement", requirementPath, "--solution", "design.md"}
	if len(base) != 0 {
		args = append(args, "--base-snapshot", base[0])
	}
	output := p.call(t, nil, args...)
	paths, err := app.OriginalPayloadPaths(filepath.Join(p.project, ".gates", "tmp", "intake"))
	if err != nil || len(paths) == 0 || !strings.HasPrefix(string(output), fmt.Sprintf("预检通过，已存为受理材料 %d（intake）。\n", len(paths))) {
		t.Fatalf("prepare original intake: %v %s", err, output)
	}
	p.intakePosition = len(paths)
	p.preview, err = app.PrepareIntake(p.project, requirementPath, "design.md", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	p.intake = app.IntakeConfirmationReceipt{}
	if err := json.Unmarshal(readInstalledFile(t, paths[len(paths)-1]), &p.intake); err != nil {
		t.Fatal(err)
	}
	p.preview.IntakeCandidate = p.intake
	effective, _, err := settings.LoadConfigurations(p.project, p.home)
	if err != nil {
		t.Fatal(err)
	}
	p.selectIntake(t, effective.ConfigurationName)
}

func (p installedStartProject) selectIntake(t *testing.T, configuration string) app.IntakeSelection {
	t.Helper()
	paths, err := app.OriginalPayloadPaths(filepath.Join(p.project, ".gates", "tmp", "intake"))
	if err != nil || p.intakePosition < 1 || p.intakePosition > len(paths) {
		t.Fatalf("locate original intake %d: %v %v", p.intakePosition, paths, err)
	}
	path := paths[p.intakePosition-1]
	var confirmed app.IntakeSelection
	// Supply the selection through its app callback so startup can consume
	// the same saved candidate and configuration a host selection would bind.
	selection, err := app.SelectIntake(t.Context(), p.project, path, configuration, func(choice app.IntakeSelection, effective settings.Effective, preview app.IntakePreview) error {
		if confirmed.IntakeID != "" || choice.Candidate != path || choice.IntakeID != p.intake.IntakeID ||
			choice.Configuration != configuration || choice.Digest == "" || effective.ConfigurationName != configuration ||
			!reflect.DeepEqual(preview.IntakeCandidate, p.intake) {
			return fmt.Errorf("selection callback did not receive the original intake and configuration: %+v", choice)
		}
		confirmed = choice
		return nil
	}, nil, p.home)
	if err != nil || confirmed.IntakeID == "" || selection != confirmed {
		t.Fatalf("save original intake selection: got %+v, confirmed %+v, %v", selection, confirmed, err)
	}
	var candidate app.IntakeConfirmationReceipt
	if err := json.Unmarshal(readInstalledFile(t, selection.Candidate), &candidate); err != nil || !reflect.DeepEqual(candidate, p.intake) {
		t.Fatalf("selection changed its original candidate: %+v %v", candidate, err)
	}
	return selection
}

func (p installedStartProject) independentIntake(t *testing.T) (installedStartProject, app.IntakeSelection) {
	t.Helper()
	if err := app.IdentifyIntake(&p.intake); err != nil {
		t.Fatal(err)
	}
	p.preview.IntakeCandidate = p.intake
	var err error
	_, p.intakePosition, err = app.SaveOriginalCandidate(filepath.Join(p.project, ".gates", "tmp", "intake"), p.intake)
	if err != nil {
		t.Fatal(err)
	}
	effective, _, err := settings.LoadConfigurations(p.project, p.home)
	if err != nil {
		t.Fatal(err)
	}
	selection := p.selectIntake(t, effective.ConfigurationName)
	return p, selection
}

func (p installedStartProject) git(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = p.project
	data, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, data)
	}
	return strings.TrimSpace(string(data))
}

func (p installedStartProject) command(input []byte, args ...string) *exec.Cmd {
	if len(args) > 1 && args[0] == "workflow" && (args[1] == "drive" || args[1] == "submit") && !slices.Contains(args, "--single-step=false") {
		args = append(args, "--single-step")
	}
	cmd := exec.Command(p.binary, args...)
	cmd.Dir = p.project
	cmd.Stdin = bytes.NewReader(input)
	cmd.Env = testkit.HostFilteredEnvironment(os.Environ(), "HOME="+p.home, "USERPROFILE="+p.home, "LOCALAPPDATA="+p.home, "APPDATA="+p.home, "XDG_CACHE_HOME="+p.home, "XDG_CONFIG_HOME="+p.home)
	return cmd
}

func (p installedStartProject) call(t *testing.T, input []byte, args ...string) []byte {
	t.Helper()
	// 机器可读结果只走 stdout；stderr 承载面向用户的提示行，
	// 合并两路会把提示混进 JSON。
	command := p.command(input, args...)
	stdout, stderr, err := installedOutput(command)
	if err != nil {
		t.Fatalf("installed %v: %v\n%s%s", args, err, stdout, stderr)
	}
	return stdout
}

func installedOutput(command *exec.Cmd) ([]byte, []byte, error) {
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err := command.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func (p installedStartProject) install(t *testing.T, provider, scope string) {
	t.Helper()
	args := []string{"install", "--source", p.source, "--host", provider, "--scope", scope, "--binary-target", p.binary, "--force", "--skip-hooks"}
	if scope == "project" {
		args = append(args, "--project", p.project)
	}
	p.call(t, nil, args...)
	p.call(t, nil, append(args, "--bootstrap")...)
	path := filepath.Join(p.home, ".formal-gates", "registry.json")
	data, err := os.ReadFile(path + ".bootstrap.json")
	if err != nil {
		t.Fatal(err)
	}
	var receipt installation.BootstrapReceipt
	if err := json.Unmarshal(data, &receipt); err != nil || !receipt.Accepted || receipt.StateCreated || len(receipt.Records) == 0 || receipt.PackageDigest == "" {
		t.Fatalf("actual bootstrap receipt: %+v err=%v", receipt, err)
	}
}

// confirmation simulates the host's native form reply over the installed MCP
// process. Its observations prove protocol identity, not a human UI interaction.
func (p installedStartProject) confirmation(t *testing.T, tool string, arguments any, check func(map[string]any), environment ...string) ([]byte, error) {
	t.Helper()
	cmd := p.command(nil, "workflow", "serve")
	cmd.Env = append(cmd.Env, environment...)
	cmd.Stdin = nil
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	service, input, output, err := testservice.StartPiped(t, cmd)
	if err != nil {
		return nil, err
	}
	body, exchangeErr := exchangeInstalledConfirmation(input, output, tool, arguments, check)
	_ = input.Close()
	waitErr := service.Join()
	if exchangeErr != nil {
		return body, fmt.Errorf("%w; service stderr=%s", exchangeErr, &stderr)
	}
	if waitErr != nil {
		return body, fmt.Errorf("%w; service stderr=%s", waitErr, &stderr)
	}
	return body, nil
}

func exchangeInstalledConfirmation(input io.Writer, output io.Reader, tool string, arguments any, check func(map[string]any)) ([]byte, error) {
	encoder, decoder := json.NewEncoder(input), json.NewDecoder(output)
	if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}}}); err != nil {
		return nil, err
	}
	var initialized struct {
		ID     int `json:"id"`
		Result struct {
			ServerInfo any `json:"serverInfo"`
		} `json:"result"`
	}
	if err := decoder.Decode(&initialized); err != nil {
		return nil, err
	}
	if initialized.ID != 1 || initialized.Result.ServerInfo == nil {
		return nil, fmt.Errorf("service initialization lost its original identity: %+v", initialized)
	}
	if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}); err != nil {
		return nil, err
	}
	if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": arguments, "_meta": map[string]any{"formal-gates/owner": app.OwnerBinding{Session: installedControllerThread}}}}); err != nil {
		return nil, err
	}
	for {
		var frame struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Mode    string `json:"mode"`
				Message string `json:"message"`
				Schema  struct {
					Confirmation bool     `json:"x-formal-gates-confirmation"`
					Type         string   `json:"type"`
					Required     []string `json:"required"`
					Properties   map[string]struct {
						Type    string   `json:"type"`
						Default any      `json:"default"`
						Enum    []string `json:"enum"`
					} `json:"properties"`
				} `json:"requestedSchema"`
			} `json:"params"`
			Error  any `json:"error"`
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := decoder.Decode(&frame); err != nil {
			return nil, err
		}
		if frame.Method != "" {
			if frame.Method != "elicitation/create" || len(frame.ID) == 0 || frame.Params.Mode != "form" {
				return nil, fmt.Errorf("service omitted the original explicit confirmation form: %+v", frame)
			}
			content := map[string]any{}
			if frame.Params.Schema.Confirmation {
				reason := frame.Params.Schema.Properties["reason"]
				if frame.Params.Schema.Type != "object" || len(frame.Params.Schema.Properties) != 1 || len(frame.Params.Schema.Required) != 0 || reason.Type != "string" || reason.Default != nil || len(reason.Enum) != 0 {
					return nil, fmt.Errorf("service changed the original optional-note confirmation schema: %+v", frame.Params.Schema)
				}
			} else {
				note := frame.Params.Schema.Properties["note"]
				if frame.Params.Schema.Type != "object" || len(frame.Params.Schema.Required) == 0 || len(frame.Params.Schema.Properties) != len(frame.Params.Schema.Required)+1 || note.Type != "string" || note.Default != nil || len(note.Enum) != 0 || slices.Contains(frame.Params.Schema.Required, "note") {
					return nil, fmt.Errorf("grouped plan decisions lost their single optional note: %+v", frame.Params.Schema)
				}
				for _, field := range frame.Params.Schema.Required {
					choice := frame.Params.Schema.Properties[field]
					if choice.Type != "string" || choice.Default != "CONFIRM" || !slices.Equal(choice.Enum, []string{"CONFIRM", "DISMISS"}) {
						return nil, fmt.Errorf("plan decision lost its explicit adoption choices: %+v", choice)
					}
					content[field] = "CONFIRM"
				}
			}
			if frame.Params.Message == "" || strings.ContainsAny(frame.Params.Message, "\r\n") || utf8.RuneCountInString(frame.Params.Message) > 800 {
				return nil, fmt.Errorf("confirmation must contain its one-line operation title: %q", frame.Params.Message)
			}
			if check != nil {
				check(map[string]any{"title": frame.Params.Message})
			}
			if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{"action": "accept", "content": content}}); err != nil {
				return nil, err
			}
			continue
		}
		if string(frame.ID) != "2" {
			return nil, fmt.Errorf("response lost original tool call identity: %s", frame.ID)
		}
		if frame.Error != nil {
			return nil, fmt.Errorf("%v", frame.Error)
		}
		var body []byte
		for _, content := range frame.Result.Content {
			if content.Type == "text" {
				body = append(body, content.Text...)
			}
		}
		if frame.Result.IsError {
			return body, fmt.Errorf("%s", body)
		}
		return body, nil
	}
}

var startedRunText = regexp.MustCompile(`流程：(\S+)`)

// startedRun is the run a start tells its caller about.
func startedRun(text []byte) string {
	if named := startedRunText.FindSubmatch(text); named != nil {
		return string(named[1])
	}
	return ""
}

func (p installedStartProject) start(t *testing.T) string {
	t.Helper()
	body, err := p.confirmation(t, "select_intake", map[string]any{"root": p.project, "intake": p.intakePosition}, func(map[string]any) {
		t.Fatal("conversational startup requested an extra host confirmation")
	})
	if err != nil {
		t.Fatal(err)
	}
	runID := startedRun(body)
	if runID == "" {
		t.Fatalf("start response omitted its run identity: %s", body)
	}
	directory := filepath.Join(p.project, app.EngineNamespace, runID)
	var request app.StartRequest
	if err := json.Unmarshal(readInstalledFile(t, filepath.Join(directory, "request.json")), &request); err != nil || request.RunID != runID || request.BaseSnapshot != p.base || request.IntakeConfirmationReceipt.Confirmation != "conversation" {
		t.Fatalf("startup lost its original run, base or conversation source: %+v %v", request, err)
	}
	_, state := p.bindings(t, runID, request.Provider)
	if state.IntakeConfirmationReceipt.Confirmation != "conversation" {
		t.Fatal("state lost the conversation source")
	}
	paths, err := app.OriginalPayloadPaths(filepath.Join(directory, "payloads", "intake"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("startup omitted its original material: %v %v", paths, err)
	}
	var materials app.IntakePreview
	data := readInstalledFile(t, paths[0])
	expectedCandidate := p.preview.IntakeCandidate
	expectedCandidate.Confirmation = "conversation"
	if err := json.Unmarshal(data, &materials); err != nil || materials.Content != p.preview.Content || materials.Revision != p.preview.Revision || !reflect.DeepEqual(materials.Materials, p.preview.Materials) || !reflect.DeepEqual(materials.IntakeCandidate, expectedCandidate) || !reflect.DeepEqual(request.IntakeConfirmationReceipt, expectedCandidate) {
		t.Fatalf("persisted intake changed its original content, revision or bindings: %v %s", err, data)
	}
	return runID
}

func (p installedStartProject) run(t *testing.T, command, runID string) app.Run {
	t.Helper()
	output := p.call(t, nil, "workflow", command, "--machine", "--root", p.project, "--run-id", runID)
	var run app.Run
	if err := json.Unmarshal(output, &run); err != nil {
		t.Fatalf("decode %s: %v\n%s", command, err, output)
	}
	return run
}

func (p installedStartProject) bindings(t *testing.T, runID, provider string) (app.StartRequest, workflow.State) {
	t.Helper()
	dir := filepath.Join(p.project, app.EngineNamespace, runID)
	data, err := os.ReadFile(filepath.Join(dir, "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	var request app.StartRequest
	if err := json.Unmarshal(data, &request); err != nil {
		t.Fatal(err)
	}
	document, err := installation.LoadRegistry(filepath.Join(p.home, ".formal-gates", "registry.json"))
	if err != nil {
		t.Fatal(err)
	}
	var record installation.RegistryRecord
	for _, candidate := range document.Records {
		if candidate.ID == request.InstalledTargetIdentity {
			record = candidate
		}
	}
	descriptor, err := host.Lookup(provider)
	if err != nil {
		t.Fatal(err)
	}
	if request.Provider != provider || record.Host != descriptor.InstallName || request.PackageDigest != record.PackageDigest || request.AdmissionGeneration != record.Generation || request.AdmissionLease != record.Lease || request.AdmissionToken != record.Token {
		t.Fatalf("request lost exact admitted identity: request=%+v record=%+v", request, record)
	}
	store, err := persistence.NewStore(dir, persistence.Config{PackageDigest: record.PackageDigest, InstalledTargetIdentity: record.ID, DefinitionSource: request.DefinitionSource})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.Load()
	var state workflow.State
	if errors.Is(err, os.ErrNotExist) {
		f, err := applicationDependencies().Open(p.project, runID)
		if err != nil {
			t.Fatal(err)
		}
		run, retired, err := f.RetiredTerminal()
		if err != nil || !retired || run.Termination == nil {
			t.Fatalf("missing active state has no complete terminal authority: %v", err)
		}
		state = *run.Termination
	} else if err != nil {
		t.Fatal(err)
	} else if err := json.Unmarshal(snapshot.Content, &state); err != nil {
		t.Fatal(err)
	}
	if state.RunProvider != provider || state.BaseSnapshot != request.BaseSnapshot || !reflect.DeepEqual(state.IntakeConfirmationReceipt, &request.IntakeConfirmationReceipt) {
		t.Fatalf("protocol lost request bindings: provider=%s base=%s intake=%+v", state.RunProvider, state.BaseSnapshot, state.IntakeConfirmationReceipt)
	}
	if digest, err := app.IntakeDigest(*state.IntakeConfirmationReceipt); err != nil || digest != state.IntakeConfirmationReceipt.Digest {
		t.Fatalf("intake content digest=%s err=%v", digest, err)
	}
	return request, state
}

func (p installedStartProject) abort(t *testing.T, runID, provider string) {
	t.Helper()
	d := &candidateDriver{p: p, t: t, runID: runID, run: p.run(t, "show", runID)}
	d.abort(provider)
	d.drive()
	if d.run.Status != "ABORTED" || d.run.Termination == nil || !d.run.Termination.ResourcesCleaned() {
		t.Fatalf("installation maintenance preceded terminal cleanup: status=%s next=%+v pending=%v", d.run.Status, d.run.Next, d.run.PendingActions)
	}
}

func (p installedStartProject) assertMaintenanceRejected(t *testing.T, runID string, args ...string) {
	t.Helper()
	dir := filepath.Join(p.project, app.EngineNamespace, runID)
	var request app.StartRequest
	if err := json.Unmarshal(readInstalledFile(t, filepath.Join(dir, "request.json")), &request); err != nil {
		t.Fatal(err)
	}
	files := func() map[string]string {
		return installedFiles(t, dir, filepath.Join(p.project, ".gates", "tmp", runID), request.AdmissionTarget, request.AdmissionRegistryPath, p.binary)
	}
	before := files()
	out, err := p.command(nil, args...).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "INSTALL_ACTIVE_RUN") || !strings.Contains(string(out), runID) {
		t.Fatalf("active installation maintenance: %v %s", err, out)
	}
	if !reflect.DeepEqual(before, files()) {
		t.Fatal("rejected maintenance changed run, package, launcher or registry bytes")
	}
}

func installedFiles(t *testing.T, roots ...string) map[string]string {
	t.Helper()
	result := map[string]string{}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if !entry.IsDir() {
				result[path] = string(readInstalledFile(t, path))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return result
}

func writeInstalledJSON(t *testing.T, path string, value any) {
	t.Helper()
	if err := os.WriteFile(path, installedJSON(t, value), 0o600); err != nil {
		t.Fatal(err)
	}
}

func installedJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func readInstalledFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestInstalledStartCarriesHostThroughPublicOperations(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	p := newInstalledStartProject(t)
	p.install(t, "claude", "global")
	runID := p.start(t)
	request, _ := p.bindings(t, runID, host.Claude)
	if request.BaseSnapshot != p.base {
		t.Fatalf("native request=%+v", request)
	}
	statePath := filepath.Join(p.project, app.EngineNamespace, runID, "state.json")
	before := readInstalledFile(t, statePath)
	for _, command := range []string{"show", "status", "next", "diagnose"} {
		p.call(t, nil, "workflow", command, "--root", p.project, "--run-id", runID)
	}
	repository, err := filepath.Abs(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	p.call(t, nil, "workflow", "guard-preview", "--input", filepath.Join(repository, "references", "guard-preview-basis.json"))
	after := readInstalledFile(t, statePath)
	if !bytes.Equal(before, after) {
		t.Fatal("public queries changed the authoritative state")
	}
	driven := p.run(t, "drive", runID)
	if driven.Next.Kind != workflow.KindWait || driven.Next.Wait.Reason != workflow.WaitTasksInFlight || len(driven.PendingActions) == 0 || driven.IntakeReceipt == nil || driven.IntakeReceipt.IntakeDigest != request.IntakeConfirmationReceipt.Digest {
		t.Fatalf("drive did not reach the external worker boundary: %+v", driven)
	}
	actions := make([]string, 0, len(driven.PendingActions))
	for action := range driven.PendingActions {
		actions = append(actions, action)
	}
	sort.Strings(actions)
	d := &candidateDriver{p: p, t: t, runID: runID, run: driven}
	operation := d.execution(actions[0])
	event := installedExecutionEvent(t, operation, "spawn-observation", workflow.ExecutionStarted, "")
	wrong := event
	wrongFact := *event.Execution
	wrongFact.Reference.Provider = "codex"
	wrong.Execution = &wrongFact
	opened, err := applicationDependencies().Open(p.project, runID)
	if err != nil {
		t.Fatal(err)
	}
	before = readInstalledFile(t, statePath)
	_, _, err = opened.Submit(wrong)
	if err == nil || !strings.Contains(err.Error(), string(workflow.CodeProviderMismatch)) {
		t.Fatalf("wrong host receipt accepted: %v", err)
	}
	after = readInstalledFile(t, statePath)
	if !bytes.Equal(before, after) {
		t.Fatal("wrong host receipt changed state")
	}
	if _, _, err = opened.Submit(event); err != nil {
		t.Fatal(err)
	}
	_, state := p.bindings(t, runID, host.Claude)
	_, execution, err := state.Execution(operation.Ref)
	if err != nil || execution.Reference.Provider != host.Claude || !reflect.DeepEqual(execution.Reference, event.Execution.Reference) || execution.Observed.Kind != workflow.ExecutionStarted {
		t.Fatalf("submitted registration lost its identity: %+v %v", execution, err)
	}

	// An independent target can reuse the same launcher bytes without
	// changing the original run or its installation authority.
	requestPath := filepath.Join(filepath.Dir(statePath), "request.json")
	originalFiles := map[string][]byte{
		statePath:   readInstalledFile(t, statePath),
		requestPath: readInstalledFile(t, requestPath),
		p.binary:    readInstalledFile(t, p.binary),
	}
	otherRoot := t.TempDir()
	p.call(t, nil, "install", "--source", p.source, "--host", "codex", "--scope", "project", "--project", otherRoot, "--binary-target", p.binary, "--force", "--skip-hooks")
	document, err := installation.LoadRegistry(request.AdmissionRegistryPath)
	if err != nil || !slices.ContainsFunc(document.Records, func(record installation.RegistryRecord) bool {
		return record.Host == "codex" && record.Scope == "project" && record.Status == "active" &&
			vcs.SamePath(record.ProjectRoot, otherRoot) && vcs.SamePath(record.LauncherPath, p.binary)
	}) {
		t.Fatal("independent target was not registered on the shared launcher", err)
	}
	for path, original := range originalFiles {
		if !bytes.Equal(readInstalledFile(t, path), original) {
			t.Fatalf("independent target installation changed %s", path)
		}
	}
	p.bindings(t, runID, host.Claude)
	project := p
	project.home = t.TempDir()
	project.binary = executablePath(filepath.Join(project.home, ".local", "bin", "formal-gates"))
	if err := os.MkdirAll(filepath.Dir(project.binary), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(project.binary, readInstalledFile(t, p.binary), 0700); err != nil {
		t.Fatal(err)
	}
	project.install(t, "codex", "project")
	project, _ = project.independentIntake(t)
	projectRunID := project.start(t)
	projectRequest, _ := project.bindings(t, projectRunID, "codex")
	if projectRequest.InstalledTargetIdentity == request.InstalledTargetIdentity {
		t.Fatal("global and project installations shared a record identity")
	}
	for _, item := range []struct {
		project       installedStartProject
		run, provider string
	}{{p, runID, host.Claude}, {project, projectRunID, "codex"}} {
		item.project.run(t, "show", item.run)
		item.project.run(t, "drive", item.run)
		item.project.bindings(t, item.run, item.provider)
	}
	if head := p.git(t, "rev-parse", "HEAD"); head != p.base {
		t.Fatalf("start/queries/drive/submit changed native history: %s != %s", head, p.base)
	}
	p.assertMaintenanceRejected(t, runID, "install", "--source", p.source, "--host", "claude", "--scope", "global", "--binary-target", p.binary, "--force", "--skip-hooks")
	p.abort(t, runID, host.Claude)
	terminal := p.run(t, "show", runID)
	before = readInstalledFile(t, terminal.SummaryPath)
	p.install(t, "claude", "global")
	if _, err := opened.QueueWorkerMessage(1, "Continue the original worker"); err == nil || !strings.Contains(err.Error(), "STALE_FENCING_TOKEN") {
		t.Fatalf("old installed writer fence: %v", err)
	}
	if _, replay, err := opened.Submit(event); err != nil || replay.Status != "ABORTED" {
		t.Fatalf("original accepted observation replay: %v %s", err, replay.Status)
	}
	for _, command := range []string{"show", "drive"} {
		p.run(t, command, runID)
	}
	if after = readInstalledFile(t, terminal.SummaryPath); !bytes.Equal(before, after) {
		t.Fatal("old installation fence or terminal reads changed evidence")
	}
}

func TestInstalledStartRejectsInvalidInputsBeforeState(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	p := newInstalledStartProject(t)
	namespaces := func() map[string][]string {
		t.Helper()
		names := map[string][]string{}
		for _, namespace := range []string{app.EngineNamespace, ".gates/tmp"} {
			entries, err := os.ReadDir(filepath.Join(p.project, namespace))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			for _, entry := range entries {
				names[namespace] = append(names[namespace], entry.Name())
			}
		}
		return names
	}
	assertRejected := func(name string, args map[string]any, want string) {
		t.Helper()
		before := namespaces()
		output, err := p.confirmation(t, "select_intake", args, func(original map[string]any) { t.Fatal("invalid start reached host confirmation", original) })
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: err=%v output=%s, want %s", name, err, output, want)
		}
		if !reflect.DeepEqual(before, namespaces()) {
			t.Fatalf("%s created a run or state namespace", name)
		}
	}
	arguments := func() map[string]any {
		return map[string]any{"root": p.project, "intake": p.intakePosition}
	}
	assertRejected("uninstalled", arguments(), "UNREGISTERED_INSTALL")
	p.install(t, host.Claude, "global")
	runID := p.start(t)
	request, _ := p.bindings(t, runID, host.Claude)
	if request.BaseSnapshot != p.base {
		t.Fatalf("program resolved base=%q want native HEAD %q", request.BaseSnapshot, p.base)
	}
	t.Logf("isolated home=%s project=%s resolved original native HEAD=%s", p.home, p.project, request.BaseSnapshot)
	p.prepareIntake(t, p.intake.RequirementSource)
	output, err := p.command(nil, "workflow", "start", "--precheck", "--clarification-complete", "--root", p.project, "--requirement", p.intake.RequirementSource, "--solution", "design.md", "--base-snapshot", strings.Repeat("f", 40)).CombinedOutput()
	if err == nil || !strings.Contains(string(output), "snapshot") {
		t.Fatalf("precheck accepted an unknown base: %v %s", err, output)
	}
	for _, field := range []string{"baseSnapshot", "vcs", "split", "master", "retainedOverall", "fromSealedRun", "runId", "route"} {
		args := arguments()
		args[field] = "agent-authored"
		assertRejected(field, args, "unknown field")
	}
	const conversationRunID = "conversation-start"
	output, err = p.command(nil, "workflow", "start", "--root", p.project, "--run-id", conversationRunID, "--intake", fmt.Sprint(p.intakePosition)).CombinedOutput()
	if err != nil || startedRun(output) != conversationRunID {
		t.Fatalf("conversational CLI startup lost its run identity: %v %s", err, output)
	}
	cliRequest, cliState := p.bindings(t, conversationRunID, host.Claude)
	expectedIntake := p.intake
	expectedIntake.Confirmation = "conversation"
	if cliRequest.RunID != conversationRunID || cliRequest.BaseSnapshot != p.base || !reflect.DeepEqual(cliRequest.IntakeConfirmationReceipt, expectedIntake) || !reflect.DeepEqual(cliState.IntakeConfirmationReceipt, &expectedIntake) {
		t.Fatalf("conversational CLI startup lost its original intake, source or base: %+v", cliRequest)
	}
	p.prepareIntake(t, p.intake.RequirementSource)
	if err := os.WriteFile(filepath.Join(p.project, "design.md"), []byte("# Revised solution\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertRejected("stale-intake", arguments(), app.InvalidIntakeConfirmation)
	if head := p.git(t, "rev-parse", "HEAD"); head != p.base {
		t.Fatalf("rejected starts changed native history: %s", head)
	}
}

func TestInstalledStartRecovery(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	p := newInstalledStartProject(t)
	p.install(t, host.Claude, "global")
	// A start without a native repository is rejected; nothing reaches state.
	if err := os.RemoveAll(filepath.Join(p.project, ".git")); err != nil {
		t.Fatal(err)
	}
	if _, err := p.confirmation(t, "select_intake", map[string]any{"root": p.project, "intake": p.intakePosition}, func(original map[string]any) { t.Fatal("no-repository start reached host confirmation", original) }); err == nil || !strings.Contains(err.Error(), "git working copy") {
		t.Fatalf("no-repository start err=%v", err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"config", "user.name", "Installed workflow"}, {"config", "user.email", "workflow@example.invalid"}, {"add", "."}, {"commit", "-qm", "Application"}} {
		p.git(t, args...)
	}
	p.base = p.git(t, "rev-parse", "HEAD")
	referenceID := p.start(t)
	referenceRequest, referenceState := p.bindings(t, referenceID, host.Claude)
	fresh, selection := p.independentIntake(t)
	// Construct the durable prefix of Start's request-before-state window.
	// Recovery uses the trusted program Start API for that exact issued identity.
	runID := "native-recovered"
	dir := filepath.Join(p.project, app.EngineNamespace, runID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	partial := referenceRequest
	partial.RunID = runID
	partial.IntakeSelection = &selection
	partial.IntakeConfirmationReceipt = fresh.intake
	partial.IntakeConfirmationReceipt.Confirmation = referenceRequest.IntakeConfirmationReceipt.Confirmation
	writeInstalledJSON(t, filepath.Join(dir, "request.json"), partial)
	writeInstalledJSON(t, dir+".start.intent.json", map[string]any{"runId": runID, "admission": app.Admission{
		RegistryPath: partial.AdmissionRegistryPath, Target: partial.AdmissionTarget, Root: partial.AdmissionRoot, Provider: partial.Provider,
		PackageDigest: partial.PackageDigest, InstalledTargetIdentity: partial.InstalledTargetIdentity,
		Generation: partial.AdmissionGeneration, Lease: partial.AdmissionLease, Token: partial.AdmissionToken,
	}, "definitionSource": partial.DefinitionSource, "definitionDigest": partial.DefinitionDigest, "definitionVersion": string(referenceState.DefinitionVersion)})
	admission := app.Admission{
		RegistryPath: partial.AdmissionRegistryPath, Target: partial.AdmissionTarget, Root: partial.AdmissionRoot, Provider: partial.Provider,
		PackageDigest: partial.PackageDigest, InstalledTargetIdentity: partial.InstalledTargetIdentity,
		Generation: partial.AdmissionGeneration, Lease: partial.AdmissionLease, Token: partial.AdmissionToken,
	}
	effective, err := settings.Load(p.project, p.home)
	if err != nil {
		t.Fatal(err)
	}
	effective.Values = referenceState.Settings.Values
	effective.Values.Native = maps.Clone(referenceState.Settings.Values.Native)
	effective.Sources = maps.Clone(referenceState.Settings.Sources)
	dependencies := applicationDependencies()
	options := app.StartOptions{Owner: app.OwnerBinding{Session: referenceState.OwnerSession}, Root: p.project, ArtifactRoot: p.project, Request: partial, Admission: &admission, Settings: &effective}
	if _, _, err := dependencies.Start(options); err != nil {
		t.Fatal(err)
	}
	recoveredRequest, recoveredState := p.bindings(t, runID, host.Claude)
	if _, err := os.Stat(dir + ".start.intent.json"); !os.IsNotExist(err) {
		t.Fatalf("recovery left start intent: %v", err)
	}
	referenceTime, err := time.Parse(time.RFC3339Nano, referenceState.StartedAt)
	if err != nil {
		t.Fatal("normal start lacks its actual start time", err)
	}
	recoveredTime, err := time.Parse(time.RFC3339Nano, recoveredState.StartedAt)
	if err != nil || recoveredTime.Before(referenceTime) {
		t.Fatal("recovered initialization lacks its actual start time", recoveredState.StartedAt, err)
	}
	p.run(t, "show", runID)
	_, reopenedState := p.bindings(t, runID, host.Claude)
	if reopenedState.StartedAt != recoveredState.StartedAt {
		t.Fatal("reopen changed the original recovered start time")
	}
	// Independent initializations have separate clocks; all binding values match.
	referenceState.StartedAt = recoveredState.StartedAt
	referenceRequest.RunID = runID
	referenceRequest.IntakeSelection = partial.IntakeSelection
	referenceRequest.IntakeConfirmationReceipt = partial.IntakeConfirmationReceipt
	referenceState.RunID = runID
	referenceState.IntakeConfirmationReceipt = &partial.IntakeConfirmationReceipt
	if !reflect.DeepEqual(referenceRequest, recoveredRequest) || !reflect.DeepEqual(referenceState, recoveredState) {
		t.Fatal("normal and recovered starts produced different request/protocol bindings")
	}
	// Program callers can retry an issued identity; serialization preserves it.
	concurrent, concurrentSelection := p.independentIntake(t)
	options.Request.RunID = "native-concurrent"
	options.Request.IntakeConfirmationReceipt = concurrent.intake
	options.Request.IntakeConfirmationReceipt.Confirmation = partial.IntakeConfirmationReceipt.Confirmation
	options.Request.IntakeSelection = &concurrentSelection
	var results [2]error
	var workers sync.WaitGroup
	for i := range results {
		workers.Add(1)
		go func(i int) { defer workers.Done(); _, _, results[i] = applicationDependencies().Start(options) }(i)
	}
	workers.Wait()
	successes := 0
	for _, err := range results {
		if err == nil {
			successes++
		} else if !strings.Contains(err.Error(), "already exists") && !strings.Contains(err.Error(), "LOCK_HELD") {
			t.Fatal("concurrent program start", err)
		}
	}
	if successes != 1 {
		t.Fatalf("concurrent program start successes=%d", successes)
	}
	p.bindings(t, options.Request.RunID, host.Claude)
	statePath := filepath.Join(p.project, app.EngineNamespace, options.Request.RunID, "state.json")
	before := readInstalledFile(t, statePath)
	if _, _, err := applicationDependencies().Start(options); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatal("repeated program start", err)
	}
	if after := readInstalledFile(t, statePath); !bytes.Equal(before, after) {
		t.Fatal("repeated program start changed established state")
	}
	shared, _ := p.independentIntake(t)
	var sharedErrors [2]error
	var sharedIDs [2]string
	for i := range sharedErrors {
		workers.Add(1)
		go func(i int) {
			defer workers.Done()
			body, err := shared.confirmation(t, "select_intake", map[string]any{"root": shared.project, "intake": shared.intakePosition}, func(map[string]any) { t.Error("startup requested another native decision") })
			sharedErrors[i] = err
			if err == nil {
				sharedIDs[i] = startedRun(body)
			}
		}(i)
	}
	workers.Wait()
	successes = 0
	for i, err := range sharedErrors {
		if err == nil && sharedIDs[i] != "" {
			successes++
		} else if err == nil || !strings.Contains(err.Error(), app.IntakeSelectionRequired) {
			t.Fatalf("concurrent public intake result: %v %s", err, sharedIDs[i])
		}
	}
	if successes != 1 {
		t.Fatalf("one original public intake created %d runs", successes)
	}
	// Independent public starts consume distinct native selections.
	first, _ := p.independentIntake(t)
	second, _ := p.independentIntake(t)
	independent := [2]installedStartProject{first, second}
	var publicIDs [2]string
	for i := range publicIDs {
		workers.Add(1)
		go func(i int) { defer workers.Done(); publicIDs[i] = independent[i].start(t) }(i)
	}
	workers.Wait()
	if publicIDs[0] == "" || publicIDs[1] == "" || publicIDs[0] == publicIDs[1] {
		t.Fatalf("public start identities=%v", publicIDs)
	}
	for _, id := range publicIDs {
		p.bindings(t, id, host.Claude)
	}
}

// Submit reads its typed event only after the installed CLI has opened the run.
// Filling that input pipe with JSON whitespace proves the process crossed that
// boundary while leaving the business event pending until normal reinstall.
func TestInstalledSubmitRejectsTokenChangedAfterOpen(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	p := newInstalledStartProject(t)
	p.install(t, host.Claude, "global")
	runID := p.start(t)
	p.run(t, "drive", runID)
	request, _ := p.bindings(t, runID, host.Claude)
	files := func() map[string]string {
		return installedFiles(t, filepath.Join(p.project, app.EngineNamespace, runID), filepath.Join(p.project, ".gates", "tmp", runID))
	}
	before := files()
	cmd := p.command(nil, "workflow", "submit", "--root", p.project, "--run-id", runID)
	cmd.Stdin = nil
	inputRead, input, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdin = inputRead
	t.Cleanup(func() { _ = inputRead.Close(); _ = input.Close() })
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	service, err := testservice.Start(cmd)
	_ = inputRead.Close()
	if err != nil {
		t.Fatal(err)
	}
	completed := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = service.Join()
		close(completed)
	}()
	t.Cleanup(func() {
		_ = input.Close()
		_ = service.Stop()
		<-completed
	})
	type inputWriteResult struct {
		written int
		err     error
	}
	readPending := make(chan inputWriteResult, 1)
	go func() {
		written, err := input.Write(bytes.Repeat([]byte(" "), 2*1024*1024))
		readPending <- inputWriteResult{written: written, err: err}
	}()
	select {
	case result := <-readPending:
		if result.err != nil {
			_ = cmd.Process.Kill()
			<-completed
			t.Fatalf("CLI did not reach event input after Open: written=%d write=%v exit=%v output=%s", result.written, result.err, waitErr, &output)
		}
	case <-completed:
		result := <-readPending
		t.Fatalf("CLI exited before consuming event input after Open: written=%d write=%v exit=%v output=%s", result.written, result.err, waitErr, &output)
	}
	p.assertMaintenanceRejected(t, runID, "install", "--source", p.source, "--host", host.Claude, "--scope", "global", "--binary-target", p.binary, "--force", "--skip-hooks")
	if !reflect.DeepEqual(before, files()) {
		t.Fatal("active reinstall changed original run bytes")
	}
	p.abort(t, runID, host.Claude)
	terminal := p.run(t, "show", runID)
	terminalBefore := readInstalledFile(t, terminal.SummaryPath)
	before = files()
	p.install(t, host.Claude, "global")
	document, err := installation.LoadRegistry(request.AdmissionRegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	fenced := false
	for _, record := range document.Records {
		if record.ID == request.InstalledTargetIdentity {
			fenced = record.Generation != request.AdmissionGeneration && record.Token != request.AdmissionToken
		}
	}
	if !fenced {
		t.Fatal("normal reinstall did not advance the owning token")
	}
	if err := json.NewEncoder(input).Encode(app.ControlInput{Request: workflow.ControlAbort}); err != nil {
		t.Fatal(err)
	}
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	<-completed
	if err := waitErr; err == nil || !strings.Contains(output.String(), "STALE_FENCING_TOKEN") {
		t.Fatalf("retained CLI token: err=%v output=%s", err, &output)
	}
	if !reflect.DeepEqual(before, files()) {
		t.Fatal("stale CLI changed owning state, intent, receipt or sidecar bytes")
	}
	if !bytes.Equal(terminalBefore, readInstalledFile(t, terminal.SummaryPath)) {
		t.Fatal("stale CLI changed terminal evidence")
	}
	p, _ = p.independentIntake(t)
	currentID := p.start(t)
	p.bindings(t, currentID, host.Claude)
}
