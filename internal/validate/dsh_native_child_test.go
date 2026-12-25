package validate_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

func init() {
	if os.Getenv("FORMAL_GATES_NATIVE_CHILD_PEER") != "1" {
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "hook" {
		fmt.Print("{}")
		os.Exit(0)
	}
	channel := &harness.HostChannel{}
	feedbackFixture := os.Getenv("FORMAL_GATES_DSH_FEEDBACK_FIXTURE")
	type childReference struct {
		operation workflow.ExecutionOperation
		ref       host.Invocation
	}
	var children, terminal, started sync.Map
	dispatch := func(ctx context.Context, request workflow.ExecutionOperation) (json.RawMessage, error) {
		result, err := channel.NativeChild(ctx, request)
		if err != nil {
			return nil, err
		}
		var fact workflow.ExecutionObservation
		if err := json.Unmarshal(result, &fact); err != nil {
			return nil, err
		}
		if fact.Reference.Provider != "" {
			var ref host.Invocation
			if err := json.Unmarshal(fact.Reference.Payload, &ref); err != nil {
				return nil, err
			}
			children.Store(ref.Session, childReference{operation: request, ref: ref})
		}
		return result, nil
	}
	code := harness.ServeToolsWithContext(context.Background(), os.Stdin, os.Stdout, os.Stderr, []any{map[string]any{"name": "worker", "description": "Original native observation", "inputSchema": map[string]any{"type": "object"}}, map[string]any{"name": "drive", "description": "Original native-child protocol request", "inputSchema": map[string]any{"type": "object"}}}, func(ctx context.Context, name string, raw json.RawMessage, _ func(any) error, metadata json.RawMessage) (any, error) {
		if !channel.SupportsNativeChild(host.DeepSeek) || !channel.SupportsNativeWake(host.DeepSeek) {
			return nil, fmt.Errorf("native dispatch and wake capabilities were not negotiated together")
		}
		var owner struct {
			Owner struct {
				Session  string `json:"session"`
				Provider string `json:"provider"`
			} `json:"formal-gates/owner"`
		}
		if json.Unmarshal(metadata, &owner) != nil {
			return nil, fmt.Errorf("actual parent identity changed")
		}
		if name == "worker" {
			var value struct {
				Operation   string
				Root        string
				Parent      string
				RunID       string `json:"runId"`
				Event       string `json:"hook_event_name"`
				Child       string `json:"agent_id"`
				Execution   workflow.ExecutionRef
				Observation workflow.ExecutionObservation
			}
			if err := json.Unmarshal(raw, &value); err != nil {
				return nil, err
			}
			if value.Operation == "workspace" {
				value, ok := children.Load(owner.Owner.Session)
				if !ok {
					return nil, fmt.Errorf("workspace caller is not an original child")
				}
				child := value.(childReference)
				issued, caller, err := testkit.IssuedWorkerCall(child.operation.Directory, host.Call{Session: owner.Owner.Session}, func(string) (workflow.NativeHandle, error) {
					body, err := json.Marshal(child.ref)
					return workflow.NativeHandle{Provider: host.DeepSeek, Payload: body}, err
				})
				if err != nil {
					return nil, err
				}
				if _, err := harness.OpenHostWorker(issued, caller); err != nil {
					return nil, err
				}
				var request struct{ Prompt string }
				if err := json.Unmarshal(issued.Request, &request); err != nil {
					return nil, err
				}
				return map[string]any{"prompt": request.Prompt, "peerPid": os.Getpid()}, nil
			}
			if owner.Owner.Session != "actual-parent" {
				return nil, fmt.Errorf("actual parent identity changed")
			}
			if value.Operation == "observe" {
				if value.Execution != value.Observation.Ref || value.RunID != value.Execution.RunID {
					return nil, fmt.Errorf("native callback lost execution reference")
				}
				if err := value.Observation.Validate(); err != nil {
					return nil, err
				}
				if _, err := os.ReadFile(value.Observation.Source); err != nil {
					return nil, err
				}
			}
			if feedbackFixture != "" && slices.Contains([]string{"operations", "observe", "hook"}, value.Operation) {
				body, err := os.ReadFile(feedbackFixture)
				if err != nil {
					return nil, err
				}
				var fixture struct {
					Runs               map[string]any
					FeedbackDeliveries []dshFeedbackView
					OnEnded            map[string]dshFeedbackView
					Pending            *workflow.ExecutionOperation
					After              []string
					Projects           []string
					Stopping           map[string]struct{ Decision, Reason, Error string }
				}
				if err := json.Unmarshal(body, &fixture); err != nil {
					return nil, err
				}
				root := filepath.Clean(value.Root)
				if root != filepath.Dir(feedbackFixture) && !slices.Contains(fixture.Projects, root) || owner.Owner.Provider != host.DeepSeek || value.Operation == "operations" && value.Parent != owner.Owner.Session {
					return nil, fmt.Errorf("feedback worker call did not preserve original project and parent")
				}
				if value.Operation == "hook" {
					answer, scripted := fixture.Stopping[value.Child]
					if value.Event != "SubagentStop" || answer.Error != "" {
						return nil, fmt.Errorf("%s: %s", value.Event, answer.Error)
					}
					if !scripted {
						return harness.MCPToolResult{Program: map[string]any{}}, nil
					}
					return harness.MCPToolResult{Program: map[string]any{"decision": answer.Decision, "reason": answer.Reason}}, nil
				}
				if value.Operation == "operations" {
					reply := dshFeedbackView{"operations": []any{}, "runs": fixture.Runs, "feedbackDeliveries": fixture.FeedbackDeliveries}
					ready := len(fixture.After) == 0 || slices.ContainsFunc(fixture.After, func(id string) bool {
						_, ok := terminal.Load(id)
						return ok
					})
					var request struct{ Engine struct{ Root string } }
					if fixture.Pending != nil && json.Unmarshal(fixture.Pending.Request, &request) != nil {
						return nil, fmt.Errorf("pending request lost original project")
					}
					if fixture.Pending != nil && filepath.Clean(request.Engine.Root) == root && ready && harness.NativeChildStartReady(ctx) {
						if _, already := started.LoadOrStore(fixture.Pending.Ref, true); !already {
							if _, err := dispatch(ctx, *fixture.Pending); err != nil {
								started.Delete(fixture.Pending.Ref)
								return nil, err
							}
							reply["startedExecution"] = fixture.Pending.Ref
						}
					}
					return harness.MCPToolResult{Program: reply}, nil
				}
				if value.Observation.Kind == workflow.ExecutionEnded {
					_, already := terminal.LoadOrStore(value.Execution.ExecutionID, true)
					reply := dshFeedbackView{"acceptance": workflow.Acceptance{EventID: value.Observation.EventID, Kind: string(workflow.KindExecutionObservation), Status: "ACCEPTED"},
						"binding": workflow.ExecutionObservationBinding{Reference: value.Observation.Reference, Released: true}}
					if view := fixture.OnEnded[value.Execution.ExecutionID]; view != nil {
						reply["feedbackDeliveries"] = []dshFeedbackView{view}
					}
					if !already && fixture.Pending != nil && slices.Contains(fixture.After, value.Execution.ExecutionID) {
						if fixture.Pending.Ref.RunID != value.RunID || fixture.Pending.Parent != owner.Owner.Session {
							return nil, fmt.Errorf("missing original reverse-wake qualification")
						}
						wake := map[string]string{"root": root, "runId": value.RunID, "provider": owner.Owner.Provider, "parent": "unrelated-parent"}
						if _, err := channel.Forward(ctx, harness.NativeWakeMethod, wake); err == nil || !strings.Contains(err.Error(), "original parent or ready work") {
							return nil, fmt.Errorf("another parent received the original wake: %v", err)
						}
						wake["parent"] = owner.Owner.Session
						if _, err := channel.Forward(ctx, harness.NativeWakeMethod, wake); err != nil {
							return nil, err
						}
					}
					return harness.MCPToolResult{Program: reply}, nil
				}
			}
			return map[string]any{"operations": []any{}, "run": map[string]any{"runId": value.Execution.RunID}}, nil
		}
		if name != "drive" {
			return nil, fmt.Errorf("unexpected native tool %s", name)
		}
		if owner.Owner.Session != "actual-parent" {
			return nil, fmt.Errorf("actual parent identity changed")
		}
		var request workflow.ExecutionOperation
		if err := json.Unmarshal(raw, &request); err != nil {
			return nil, err
		}
		return dispatch(ctx, request)
	}, func(request json.RawMessage, result any) error {
		if feedbackFixture == "" {
			return nil
		}
		file, err := os.OpenFile(feedbackFixture+".jsonl", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		defer file.Close()
		return json.NewEncoder(file).Encode(map[string]any{"request": request, "result": result})
	}, channel)
	os.Exit(code)
}

type dshFeedbackView map[string]any

func TestDSHNativeChildSDKCreationUsesPluginOwner(t *testing.T) {
	sdk := os.Getenv("FORMAL_GATES_DSH_SDK_ROOT")
	if sdk == "" {
		t.Skip("FORMAL_GATES_DSH_SDK_ROOT is not set")
	}
	runner := os.Getenv("FORMAL_GATES_DSH_SDK_EXECUTABLE")
	if runner == "" {
		runner = "node"
	}
	node, err := exec.LookPath(runner)
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"named", "custom", "feedback", "capacity", "approval"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
			t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
			t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
			t.Setenv("DSH_HOME", filepath.Join(home, ".dsh"))
			binary := filepath.Join(home, ".local", "bin", "formal-gates")
			if runtime.GOOS == "windows" {
				binary = filepath.Join(home, "AppData", "Local", "formal-gates", "bin", "formal-gates.exe")
			}
			relative, err := filepath.Rel(home, binary)
			if err != nil || relative == ".." || filepath.IsAbs(relative) || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				t.Fatalf("isolated native peer is outside fixture home: %s", binary)
			}
			if err := os.MkdirAll(filepath.Dir(binary), 0700); err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(exe)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(binary, body, 0700); err != nil {
				t.Fatal(err)
			}
			timeout := 20 * time.Second
			if mode == "feedback" {
				timeout = 35 * time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			command := exec.CommandContext(ctx, node, "--expose-internals", filepath.Join("testdata", "dsh_native_child_sdk.test.mjs"), sdk, home, mode)
			command.Env = append(os.Environ(), "ELECTRON_RUN_AS_NODE=1", "FORMAL_GATES_NATIVE_CHILD_PEER=1", "FORMAL_GATES_TEST_DSH_LAUNCHER="+binary, "HOME="+home, "USERPROFILE="+home, "LOCALAPPDATA="+filepath.Join(home, "AppData", "Local"), "APPDATA="+filepath.Join(home, "AppData", "Roaming"), "CODEX_HOME="+filepath.Join(home, ".codex"), "DSH_HOME="+filepath.Join(home, ".dsh"))
			if mode == "feedback" {
				command.Env = append(command.Env, "FORMAL_GATES_DSH_FEEDBACK_FIXTURE="+filepath.Join(home, "dsh-feedback.json"))
			}
			if out, err := command.CombinedOutput(); err != nil {
				t.Fatalf("actual SDK child creation failed: %v\n%s", err, out)
			} else {
				t.Log(string(out))
			}
			evidence, err := os.ReadFile(filepath.Join(home, "sdk-child-evidence.json"))
			if err != nil {
				t.Fatal(err)
			}
			t.Log(string(evidence))
		})
	}
}

func TestDSHNativeChildUsesOriginalHostConnection(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("DSH_HOME", filepath.Join(home, ".dsh"))
	binary := filepath.Join(home, ".local", "bin", "formal-gates")
	if runtime.GOOS == "windows" {
		binary = filepath.Join(home, "AppData", "Local", "formal-gates", "bin", "formal-gates.exe")
	}
	if err := os.MkdirAll(filepath.Dir(binary), 0700); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, body, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, filepath.Join("testdata", "dsh_native_child.test.mjs"), home)
	cmd.Env = append(os.Environ(), "FORMAL_GATES_NATIVE_CHILD_PEER=1", "FORMAL_GATES_TEST_DSH_LAUNCHER="+binary, "FORMAL_GATES_DSH_FEEDBACK_FIXTURE="+filepath.Join(home, "dsh-feedback.json"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("original stdio native-child protocol failed: %v\n%s", err, out)
	} else {
		t.Log(string(out))
	}
}
