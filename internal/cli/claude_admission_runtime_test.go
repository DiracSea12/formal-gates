package cli

import (
	"context"
	"encoding/json"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/installation"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func init() {
	if os.Getenv("FORMAL_GATES_CLAUDE_ADMISSION_SERVICE") != "1" || len(os.Args) < 2 || strings.HasPrefix(os.Args[1], "-test") {
		return
	}
	input, output := io.Reader(os.Stdin), io.Writer(os.Stdout)
	if len(os.Args) > 2 && os.Args[1] == "workflow" && os.Args[2] == "serve" {
		base := os.Getenv("FORMAL_GATES_CLAUDE_ADMISSION_OUTPUT")
		incoming, err := os.OpenFile(filepath.Join(base, "mcp-input.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			panic(err)
		}
		outgoing, err := os.OpenFile(filepath.Join(base, "mcp-output.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			panic(err)
		}
		input, output = io.TeeReader(input, incoming), io.MultiWriter(output, outgoing)
	}
	os.Exit(Run("formal-gates", os.Args[1:], IO{Application: testDependencies(), Services: testExecutionServices(

	// The actual local SDK owns native identities and rows. This fixture supplies
	// only an isolated original run, fixed protocol replies and raw stream capture.
	), Stdin: input, Stdout: output, Stderr: os.Stderr}))
}

func TestClaudeNativeAdmission(t *testing.T) {
	base := os.Getenv("FORMAL_GATES_CLAUDE_ADMISSION_OUTPUT")
	if base == "" {
		t.Skip("requires an explicitly authorized isolated native instance")
	}
	inside := func(path string) {
		t.Helper()
		rel, err := filepath.Rel(base, path)
		if err != nil || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			t.Fatalf("fixture path escaped its authorized output: %s", path)
		}
	}
	for _, key := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "TEMP", "TMP", "PROGRAMDATA"} {
		inside(os.Getenv(key))
	}
	root := filepath.Join(base, "work")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	inside(resolved)
	if output, err := exec.Command("git", "-C", root, "init", "--quiet").CombinedOutput(); err != nil {
		t.Fatalf("isolated Git initialization: %v: %s", err, output)
	}
	inside(resolved)
	gitRoot, err := exec.Command("git", "-C", root, "rev-parse", "--show-toplevel").Output()
	if err != nil || filepath.Clean(strings.TrimSpace(string(gitRoot))) != filepath.Clean(root) {
		t.Fatalf("native fixture must own its actual Git root: %q: %v", gitRoot, err)
	}
	clearHostEnv(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(os.Getenv("LOCALAPPDATA"), "formal-gates", "bin", "formal-gates.exe")
	original := os.Args[0]
	os.Args[0] = launcher
	t.Cleanup(func() { os.Args[0] = original })
	report, err := installation.Install(installation.InstallOptions{Source: filepath.Join(base, "package"), Host: "claude", Scope: "project", Project: root, BinaryTarget: launcher, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	home, err = os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	inside(home)
	target := report.Targets[0].TargetPath
	admission, err := installation.ResolveEngineAdmission(root, target)
	if err != nil {
		t.Fatal(err)
	}
	inside(admission.RegistryPath)
	inside(target)
	write := func(path string, value any) {
		t.Helper()
		body, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		mustWriteCLI(t, path, string(body))
	}
	write(filepath.Join(base, "installation.json"), report)
	config := filepath.Join(base, "config")
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	write(filepath.Join(root, ".gates", "config.json"), map[string]any{"claudeExecutable": os.Getenv("FORMAL_GATES_CLAUDE_EXECUTABLE")})
	saveReviewOnlyConfiguration(t, root)
	if _, err := settings.EditConfiguration(root, home, "project", "仅评审", nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: "claude", Model: "opus", ReasoningEffort: "max"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	receipt := writerIntakeReceipt(t, root)
	write(filepath.Join(base, "setup.json"), map[string]any{"root": root, "home": home, "target": target, "config": config, "launcher": launcher})
	if os.Getenv("FORMAL_GATES_CLAUDE_ADMISSION_STABLE_ONLY") == "1" {
		_, _, err := testDependencies().Start(app.StartOptions{Root: testkit.WithVCSRunner(root, frozenGitRunner{}), ArtifactRoot: root, Owner: app.OwnerBinding{Session: "isolated-parent"}, Request: app.StartRequest{RunID: "native-admission", Provider: admission.Provider, BaseSnapshot: frozenSnapshot, IntakeConfirmationReceipt: receipt}, Admission: &app.Admission{LauncherPath: admission.LauncherPath, RegistryPath: admission.RegistryPath, Target: target, Root: root, Provider: admission.Provider, PackageDigest: admission.PackageDigest, InstalledTargetIdentity: admission.RecordID, Generation: admission.Generation, Lease: admission.Lease, Token: admission.Token}})
		if err != nil {
			t.Fatal(err)
		}
		var plugin struct {
			Servers map[string]struct {
				Command string
				Args    []string
			} `json:"mcpServers"`
		}
		body, err := os.ReadFile(filepath.Join(target, ".mcp.json"))
		if err != nil || json.Unmarshal(body, &plugin) != nil {
			t.Fatal("installed plugin control source unavailable", err)
		}
		server := plugin.Servers["formal-gates"]
		if filepath.Clean(server.Command) != filepath.Clean(launcher) {
			t.Fatal("plugin bypasses original stable launcher", server.Command, launcher)
		}
		for _, operation := range []string{"show", "diagnose"} {
			command := exec.Command(server.Command, "workflow", operation, "--root", root)
			command.Env = os.Environ()
			output, err := command.CombinedOutput()
			mustWriteCLI(t, filepath.Join(base, operation+".json"), string(output))
			if err != nil || strings.Contains(string(output), "UNREGISTERED_INSTALL") {
				t.Fatalf("stable %s admission failed: %v: %s", operation, err, output)
			}
		}
		command := exec.Command(filepath.Join(target, "bin", "formal-gates.exe"), "workflow", "show", "--root", root)
		command.Env = os.Environ()
		output, err := command.CombinedOutput()
		mustWriteCLI(t, filepath.Join(base, "candidate-show.txt"), string(output))
		if err == nil || !strings.Contains(string(output), "UNREGISTERED_INSTALL") {
			t.Fatalf("candidate copy escaped original launcher guard: %v: %s", err, output)
		}
		return
	}
	command := exec.Command("python", "-I", filepath.Join(base, "run_claude_admission.py"), "--runtime", base)
	command.Env = os.Environ()
	output, err := os.OpenFile(filepath.Join(base, "peer.log"), os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	command.Stdout, command.Stderr = output, output
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	var parent struct{ Session, Transcript string }
	for parent.Session == "" {
		if body, err := os.ReadFile(filepath.Join(base, "parent.json")); err == nil {
			if err := json.Unmarshal(body, &parent); err != nil {
				t.Fatal(err)
			}
			break
		}
		select {
		case err := <-done:
			t.Fatal("native process ended before original parent source", err)
		case <-ctx.Done():
			t.Fatal("native parent source unavailable", ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
	inside(parent.Transcript)
	f, _, err := testDependencies().Start(app.StartOptions{Root: testkit.WithVCSRunner(root, frozenGitRunner{}), ArtifactRoot: root, Owner: app.OwnerBinding{Session: parent.Session}, Request: app.StartRequest{RunID: "native-admission", Provider: admission.Provider, BaseSnapshot: frozenSnapshot, IntakeConfirmationReceipt: receipt}, Admission: &app.Admission{LauncherPath: admission.LauncherPath, RegistryPath: admission.RegistryPath, Target: target, Root: root, Provider: admission.Provider, PackageDigest: admission.PackageDigest, InstalledTargetIdentity: admission.RecordID, Generation: admission.Generation, Lease: admission.Lease, Token: admission.Token}})
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(base, "run-ready.json"), map[string]any{"runId": "native-admission", "owner": parent})
	select {
	case err := <-done:
		if err != nil {
			t.Fatal("actual SDK admission failed; original evidence retained", err)
		}
	case <-ctx.Done():
		t.Fatal("native fixture exceeded its outer guard", ctx.Err())
	}
	run, err := f.Show()
	if err != nil || len(run.ReviewVerifications) != 1 || run.Next.Operator == nil {
		t.Fatal("original review verification boundary missing", run.Next, err)
	}
	var evidence []any
	paths, err := filepath.Glob(filepath.Join(root, app.EngineNamespace, "native-admission", "jobs", "*", "*", "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		_ = filepath.WalkDir(filepath.Join(root, app.EngineNamespace, "native-admission"), func(path string, entry os.DirEntry, err error) error {
			if err == nil && !entry.IsDir() && entry.Name() == "native-request.json" {
				paths = append(paths, path)
			}
			return err
		})
	}
	for _, path := range paths {
		var request struct{ Host host.Invocation }
		body, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(body, &request) != nil {
			t.Fatal("original native request unavailable", err)
		}
		thread, turn, err := request.Host.Observe()
		if err != nil || thread.ParentThreadID != parent.Session || turn.State != "completed" || !host.ClaudeModelMatches("opus", turn.Model) || turn.Effort != "max" || turn.Usage.InputCacheMissTokens != 57 || turn.Usage.OutputTokens != 21 {
			t.Fatal("native source identity/selection/usage mismatch", thread, turn, err)
		}
		source, err := harness.HostWorkerResultSource(filepath.Dir(path), harness.ExecutionServices{})
		if err != nil {
			t.Fatal(err)
		}
		proof, err := harness.NativeWorkerResultEvidence("claude", filepath.Dir(path), source, harness.ExecutionServices{})
		if err != nil || proof.Identity != request.Host.Session {
			t.Fatal("original native result proof mismatch", proof, err)
		}
		evidence = append(evidence, map[string]any{"request": json.RawMessage(body), "thread": thread, "turn": turn, "source": source, "proof": proof})
	}
	if len(evidence) != 1 {
		t.Fatal("duplicate drive created another original execution", len(evidence))
	}
	write(filepath.Join(base, "admission-evidence.json"), map[string]any{"verifications": run.ReviewVerifications, "next": run.Next, "evidence": evidence})
}
