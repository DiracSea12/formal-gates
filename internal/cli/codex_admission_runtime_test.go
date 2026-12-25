package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"formal-gates/internal/installation"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

func init() {
	dependencies := testDependencies()
	if os.Getenv("FORMAL_GATES_CODEX_ADMISSION_SERVICE") != "1" || len(os.Args) < 2 || strings.HasPrefix(os.Args[1], "-test") {
		return
	}
	base := os.Getenv("FORMAL_GATES_CODEX_ADMISSION_OUTPUT")

	dependencies.NativeExecutionBinding = func(provider string, values settings.Values) (map[string]any, error) {
		return harness.NativeBinding(provider, values)
	}
	dependencies.NativeStartVerifier = harness.VerifyNativeStart
	dependencies.NativeJobAlive = harness.NativeJobAlive
	incoming, err := os.OpenFile(filepath.Join(base, "mcp-input.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		panic(err)
	}
	outgoing, err := os.OpenFile(filepath.Join(base, "mcp-output.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		panic(err)
	}
	input, output := io.TeeReader(os.Stdin, incoming), io.MultiWriter(os.Stdout, outgoing)
	if os.Args[1] == "harness" {
		os.Exit(harness.RunCommand(os.Args[2:], input, output, os.Stderr, harness.ExecutionServices{AdmitWorkspace: testDependencies().AdmitWorkspaceExecution, ClaimMessage: testDependencies().PendingNativeMessage, ReceiptMessage: testDependencies().RecordNativeMessage}))
	}
	os.Exit(Run("formal-gates", os.Args[1:], IO{Application: dependencies, Services: testExecutionServices(), Stdin: input, Stdout: output, Stderr: os.Stderr}))
}

// The stock host owns child identities, MCP metadata and native turn records.
// This optional fixture supplies an isolated run and fixed local responses.
func TestCodexNativeAdmission(t *testing.T) {
	base, peer := os.Getenv("FORMAL_GATES_CODEX_ADMISSION_OUTPUT"), os.Getenv("FORMAL_GATES_CODEX_ADMISSION_PEER")
	prepare := os.Getenv("FORMAL_GATES_CODEX_ADMISSION_PREPARE")
	if base == "" || peer == "" {
		t.Skip("requires an explicitly authorized isolated stock host and fixed local peer")
	}
	root := filepath.Join(base, "work")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	testkit.ConfigureNativePaths(t, root, "codex")
	var config map[string]any
	configPath := filepath.Join(root, ".gates", "config.json")
	if err := readJSONFileInto(configPath, &config); err != nil {
		t.Fatal(err)
	}
	config["codexHome"] = home
	configBody, _ := json.Marshal(config)
	if err := os.WriteFile(configPath, configBody, 0600); err != nil {
		t.Fatal(err)
	}
	saveReviewOnlyConfiguration(t, root)
	if _, err := settings.EditConfiguration(root, home, "project", "仅评审", nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: "codex", Model: "gpt-6.1-sol", ReasoningEffort: "high"}}
		if prepare != "" {
			c.FlowSelection.Disabled = []string{"qa", "gate", "repair"}
			c.Execution["start-readiness"] = settings.ExecutionChoice{Provider: "codex", Model: "gpt-6.1-sol", ReasoningEffort: "high"}
			c.Execution["development"] = settings.ExecutionChoice{Provider: "codex", Model: "gpt-6.1-sol", ReasoningEffort: "high"}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	receipt := writerIntakeReceipt(t, root)
	baseSnapshot := frozenSnapshot
	var runner vcs.Runner = frozenGitRunner{}
	if prepare != "" {
		mustWriteCLI(t, filepath.Join(root, "app.go"), "package main\nfunc main() {}\n")
		mustWriteCLI(t, filepath.Join(root, "go.mod"), "module native_fixture\n\ngo 1.24.2\n")
		mustWriteCLI(t, filepath.Join(root, ".gitignore"), ".gates/\n.formal-gates-resources/\n")
		for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "Native fixture source"}} {
			command := exec.Command("git", args...)
			command.Dir = root
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("native fixture git: %v %s", err, output)
			}
		}
		command := exec.Command("git", "rev-parse", "HEAD")
		command.Dir = root
		output, err := command.Output()
		if err != nil {
			t.Fatal(err)
		}
		baseSnapshot, runner = strings.TrimSpace(string(output)), vcs.ExecRunner{}
	}
	registry, target, generation, lease, token := testkit.Installation(t, root, "native-codex-worker", "sha256:fixture", "codex")
	catalog, err := prompts.LoadPromptCatalog(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, filepath.Join(target, "prompts", "reviewer-base.md"), catalog.Base)
	for _, action := range catalog.Actions {
		mustWriteCLI(t, filepath.Join(target, "prompts", "actions", action.ID+".md"), action.Content)
	}
	for _, gate := range catalog.Gates {
		mustWriteCLI(t, filepath.Join(target, "gates", gate.ID+".md"), gate.Content)
	}
	binaryBody, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, filepath.Join(target, "bin", "formal-gates.exe"), string(binaryBody))
	mustWriteCLI(t, filepath.Join(target, "formal-gates.manifest.json"), `{"name":"formal-gates","package_parts":["formal-gates.manifest.json","bin/","prompts/","gates/"]}`)
	installed, err := installation.PackageReceipt(target)
	if err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", ".bootstrap.json"} {
		body, err := os.ReadFile(registry + suffix)
		if err != nil {
			t.Fatal(err)
		}
		var document map[string]any
		if err := json.Unmarshal(body, &document); err != nil {
			t.Fatal(err)
		}
		for _, value := range document["records"].([]any) {
			record := value.(map[string]any)
			record["launcherPath"], record["installedDigest"] = os.Args[0], installed.Digest
			record["canonicalPaths"].(map[string]any)["launcher"] = filepath.Clean(os.Args[0])
		}
		body, _ = json.Marshal(document)
		if err := os.WriteFile(registry+suffix, body, 0600); err != nil {
			t.Fatal(err)
		}
		mustWriteCLI(t, filepath.Join(home, ".formal-gates", "registry.json"+suffix), string(body))
	}
	fixture, _ := json.Marshal(map[string]any{"root": root, "target": target, "binary": os.Args[0], "base": base, "nativeHome": filepath.Join(home, ".codex"), "continuation": prepare != ""})
	fixturePath := filepath.Join(base, "fixture.json")
	if err := os.WriteFile(fixturePath, fixture, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(context.Background(), 90*time.Second)
	defer stop()
	command := exec.CommandContext(ctx, "python", peer, fixturePath)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- command.Wait()
	}()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	var metadata struct {
		Thread string `json:"thread_id"`
	}
	for metadata.Thread == "" {
		body, err := os.ReadFile(filepath.Join(base, "parent-metadata.json"))
		if err == nil {
			if err := json.Unmarshal(body, &metadata); err != nil {
				t.Fatal(err)
			}
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if metadata.Thread != "" {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("stock probe ended before owner bootstrap: %v\n%s\n%s", err, stdout.String(), stderr.String())
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
	f, _, err := testDependencies().Start(app.StartOptions{Root: testkit.WithVCSRunner(root, runner), ArtifactRoot: root, Owner: app.OwnerBinding{Session: metadata.Thread}, Request: app.StartRequest{RunID: "native-codex", Provider: "codex", BaseSnapshot: baseSnapshot, IntakeConfirmationReceipt: receipt}, Admission: &app.Admission{RegistryPath: registry, Target: target, Root: root, Provider: "codex", PackageDigest: "sha256:fixture", InstalledTargetIdentity: "native-codex-worker", Generation: generation, Lease: lease, Token: token}})
	if err != nil {
		t.Fatal(err)
	}
	if prepare != "" {
		command := exec.CommandContext(ctx, prepare, "-test.run", "^TestCodexPrepareContinuationFixture$", "-test.v")
		output, err := command.CombinedOutput()
		mustWriteCLI(t, filepath.Join(base, "prepare-fixture.log"), string(output))
		if err != nil {
			t.Fatalf("original continuation setup: %v %s", err, output)
		}
	}
	if err := os.WriteFile(filepath.Join(base, "fixture-ready"), []byte("original-owner-bound"), 0600); err != nil {
		t.Fatal(err)
	}
	err = <-done
	for name, body := range map[string][]byte{"peer.stdout": stdout.Bytes(), "peer.stderr": stderr.Bytes()} {
		if writeErr := os.WriteFile(filepath.Join(base, name), body, 0600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	if err != nil {
		t.Fatalf("stock probe: %v\n%s\n%s", err, stdout.String(), stderr.String())
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	view, _ := json.Marshal(run)
	if err := os.WriteFile(filepath.Join(base, "final-run.json"), view, 0600); err != nil {
		t.Fatal(err)
	}
	if prepare != "" {
		var original struct{ Content workflow.State }
		body, err := os.ReadFile(filepath.Join(root, app.EngineNamespace, "native-codex", "state.json"))
		if err != nil || json.Unmarshal(body, &original) != nil {
			t.Fatal("original state is unavailable", err)
		}
		continued := false
		for _, attempt := range original.Content.Attempts {
			result := original.Content.Results[attempt.ActionID]
			if result.Validation == nil || result.Validation.Development == nil || result.SourceResult == "" {
				continue
			}
			if len(attempt.Executions) != 1 {
				t.Fatal("live continuation replaced its original execution", attempt.Executions)
			}
			operation, err := f.ExecutionOperation(result.Execution)
			if err != nil || operation.Reference.Provider != host.Codex || operation.Ref.AttemptID != attempt.ID || operation.Material.AttemptID != attempt.ID {
				t.Fatal("continuation lost its original action, attempt or native handle", err)
			}
			sources, err := filepath.Glob(filepath.Join(operation.Directory, "source-*.json"))
			if err != nil {
				t.Fatal(err)
			}
			accepted := map[string]bool{}
			for _, path := range sources {
				body, err := os.ReadFile(path)
				var source map[string]any
				if err != nil || json.Unmarshal(body, &source) != nil {
					t.Fatal("original submission source is unreadable", err)
				}
				proof, err := harness.NativeWorkerResultEvidence(operation.Provider, operation.Directory, source, testExecutionServices())
				if err != nil {
					t.Fatal(err)
				}
				if _, ok := original.Content.WorkerSubmission(operation.Ref, proof.Digest, proof.SourceResult); !ok {
					t.Fatal("original continuation submission was not accepted", proof.Digest)
				}
				accepted[proof.Digest] = true
			}
			if len(accepted) != 2 {
				t.Fatal("continuation did not retain both original submissions", accepted)
			}
			continued = true
		}
		if !continued {
			t.Fatal("original live continuation was not accepted")
		}
	} else if len(run.ReviewVerifications) != 1 || run.ReviewVerifications[0].Outcome != "PASS" || run.ReviewVerifications[0].Review == nil || len(run.ReviewVerifications[0].Review.Findings) != 0 {
		t.Fatalf("actual native claim/submit did not reach the common result boundary: %s", view)
	}
}
