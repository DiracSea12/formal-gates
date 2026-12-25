package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"formal-gates/internal/host"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/panel"
	"formal-gates/internal/settings"
)

// Startup fixtures carry a conversational user decision. Other user-control
// fixtures verify the displayed operation through the actual MCP transport.

// testWaitContext bounds a wait inside a test body. Go cancels t.Context() only
// when cleanup starts, so waiting on it alone would hold a regression until the
// package timeout. The bound ends before the test deadline, leaving room for the
// failing wait to report and for cleanup; without a deadline it is generous.
func testWaitContext(t *testing.T, parent context.Context) context.Context {
	t.Helper()
	limit := time.Now().Add(10 * time.Minute)
	if deadline, ok := t.Deadline(); ok {
		margin := min(30*time.Second, time.Until(deadline)/4)
		limit = deadline.Add(-margin)
	}
	ctx, cancel := context.WithDeadline(parent, limit)
	t.Cleanup(cancel)
	return ctx
}

// panelRecord is the machine-wide panel descriptor the CLI fixtures observe.
func panelRecord(t *testing.T) string {
	t.Helper()
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(cache, "formal-gates", "panel", "panel-instance.json")
}

func runWithHostConfirmation(t *testing.T, args []string, streams IO) int {
	t.Helper()
	if len(args) >= 2 && args[0] == "workflow" && args[1] == "start" {
		return Run("formal-gates", args, streams)
	}
	code := -1
	withHostConfirmation(t, args, func(confirm func(any) error) {
		streams.confirmation = confirm
		code = Run("formal-gates", args, streams)
	})
	return code
}

func submitCLIControlWithHost(t *testing.T, f *app.Application, candidate app.ControlCandidate) (workflow.Acceptance, app.Run, error) {
	t.Helper()
	protected, err := f.UserControlRequired(candidate)
	if err != nil {
		t.Fatal(err)
	}
	if protected {
		return f.SubmitUserControl(host.Call{}, candidate, func(value any) error {
			original, err := json.Marshal(candidate)
			if err != nil {
				return err
			}
			actual, err := json.Marshal(value)
			if err != nil {
				return err
			}
			if !bytes.Equal(original, actual) {
				return fmt.Errorf("fixture user confirmation changed its exact original candidate")
			}
			return nil
		})
	}
	if candidate.Event.Decide == nil {
		return f.SubmitControl(host.Call{}, candidate, nil)
	}
	var accepted workflow.Acceptance
	var run app.Run
	err = nil
	withHostConfirmation(t, candidate, func(confirm func(any) error) {
		accepted, run, err = f.SubmitControl(host.Call{}, candidate, confirm)
	})
	return accepted, run, err
}

func withHostConfirmation(t *testing.T, arguments any, execute func(func(any) error)) {
	t.Helper()
	expectedArguments, err := json.Marshal(arguments)
	if err != nil {
		t.Fatal(err)
	}
	in, client, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		client.Close()
	})
	host, out, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		out.Close()
	})
	var transportErrors bytes.Buffer
	var displayed []byte
	done := make(chan int, 1)
	go func() {
		served := harness.ServeToolsWithContext(context.Background(), in, out, &transportErrors, nil, func(_ context.Context, name string, raw json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
			if name != "invoke" || !bytes.Equal(raw, expectedArguments) {
				return nil, fmt.Errorf("confirmation fixture received a different command: %s %s", name, raw)
			}
			execute(func(value any) error {
				var err error
				displayed, err = json.Marshal(value)
				if err != nil {
					return err
				}
				// A native form is elicited as itself; the host action is recorded on it.
				if original, ok := value.(*harness.Form); ok {
					return confirm(original)
				}
				form := harness.ConfirmationForm("Confirm original candidate")
				if err := confirm(&form); err != nil {
					return err
				}
				after, err := json.Marshal(value)
				if err != nil {
					return err
				}
				if !bytes.Equal(displayed, after) {
					return fmt.Errorf("confirmation changed the complete original candidate")
				}
				return nil
			})
			return nil, nil
		}, nil, nil)
		out.Close()
		done <- served
	}()
	encoder, decoder := json.NewEncoder(client), json.NewDecoder(host)
	if err := encoder.Encode(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}}}); err != nil {
		t.Fatal(err)
	}
	var initialized any
	if err := decoder.Decode(&initialized); err != nil {
		t.Fatal(err)
	}
	if err := encoder.Encode(map[string]any{"id": 2, "method": "tools/call", "params": map[string]any{"name": "invoke", "arguments": arguments}}); err != nil {
		t.Fatal(err)
	}
	for {
		var frame map[string]any
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		if frame["method"] == nil {
			if frame["id"] != float64(2) {
				t.Fatal("fixture response belongs to another command", frame)
			}
			break
		}
		params := frame["params"].(map[string]any)
		schema := params["requestedSchema"].(map[string]any)
		message := params["message"].(string)
		if frame["method"] != "elicitation/create" || frame["id"] == nil || params["mode"] != "form" || utf8.RuneCountInString(message) > 800 || strings.Count(message, "\n")+1 > 12 {
			t.Fatal("fixture did not receive its actual original operation", frame)
		}
		assertStandardConfirmationSchema(t, schema)
		if !json.Valid(displayed) || message == "" {
			t.Fatal("confirmation did not retain its candidate in the window")
		}
		if err := encoder.Encode(map[string]any{"id": frame["id"], "result": map[string]any{"action": "accept", "content": map[string]any{}}}); err != nil {
			t.Fatal(err)
		}
	}
	client.Close()
	if served := <-done; served != 0 {
		t.Fatal(served, transportErrors.String())
	}
}

func assertStandardConfirmationSchema(t *testing.T, schema map[string]any) {
	t.Helper()
	properties := schema["properties"].(map[string]any)
	if len(properties) != 1 || properties["reason"] == nil || !reflect.DeepEqual(schema["required"], []any{}) || properties["reason"].(map[string]any)["default"] != nil {
		t.Fatal("confirmation must use host actions with only an optional note", schema)
	}
}

func clearHostEnv(t *testing.T) {
	t.Helper()
	for _, key := range lifecycle.ProviderEnvironmentKeys() {
		t.Setenv(key, "")
	}
}

func isHostEnvKey(key string) bool {
	for _, candidate := range lifecycle.ProviderEnvironmentKeys() {
		if key == candidate {
			return true
		}
	}
	return false
}

// hostFilteredEnv strips host lifecycle keys from the inherited environment so
// a subprocess under test observes the lenient default provider.
func hostFilteredEnv(environment []string) []string {
	filtered := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		if key := strings.SplitN(kv, "=", 2)[0]; !isHostEnvKey(key) {
			filtered = append(filtered, kv)
		}
	}
	return append(filtered, environment...)
}

// Install CLI fixtures supply the documented transaction launcher's invocation
// identity. The production launcher checker and registry owner remain active.
func runInstalledFixture(t *testing.T, args []string, streams IO) int {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(home, ".local", "bin", installTestBinaryName())
	for i, arg := range args {
		if arg == "--binary-target" && i+1 < len(args) {
			launcher = args[i+1]
		}
	}
	original := os.Args[0]
	os.Args[0] = launcher
	defer func() {
		os.Args[0] = original
	}()
	return Run("formal-gates", args, streams)
}

func writeLiveNativePendingCLI(t *testing.T, provider, path, text string) {
	t.Helper()
	process := filepath.Join(filepath.Dir(path), "process.json")
	if _, err := os.Stat(process); os.IsNotExist(err) {
		created, ok := proofcodec.ProcessCreationTime(os.Getpid())
		if !ok {
			t.Fatal("cannot observe fixture process")
		}
		body, err := json.Marshal(map[string]any{"pid": os.Getpid(), "started_at": created.Unix()})
		if err != nil {
			t.Fatal(err)
		}
		mustWriteCLI(t, process, string(body))
	}
	mustWriteCLI(t, filepath.Join(filepath.Dir(path), "native-request.json"), string(mustJSON(t, map[string]string{"provider": provider})))
	mustWriteCLI(t, path, text)
}

func closePanelTestWindow(ctx context.Context, instance panel.Instance, id string) error {
	body, err := json.Marshal(map[string]string{"window": id})
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, "POST", "http://"+instance.Addr+"/api/window/close", bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "http://"+instance.Addr)
	request.Header.Set("X-Formal-Gates-Token", instance.Token)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		return fmt.Errorf("close original window: %d %s", response.StatusCode, body)
	}
	return nil
}

// waitsForIntakePanel reports a selection call waiting on its intake's open panel.
func waitsForIntakePanel(request *http.Request) bool {
	query := request.URL.Query()
	return request.URL.Path == "/api/window" && query.Get("intake") != "" && query.Get("wait") == "true"
}

// selectPanelTestWindow submits the page's choice for an intake window.
func selectPanelTestWindow(ctx context.Context, instance panel.Instance, root, home, id, configuration string) error {
	revisions, err := settings.Revisions(root, home)
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{"window": id, "configuration": configuration, "expected": revisions})
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, "POST", "http://"+instance.Addr+"/api/window/select", bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "http://"+instance.Addr)
	request.Header.Set("X-Formal-Gates-Token", instance.Token)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("panel click: %d", response.StatusCode)
	}
	return nil
}

func panelTestWindowStatus(ctx context.Context, instance panel.Instance, id string) (bool, *panel.Result, error) {
	request, err := http.NewRequestWithContext(ctx, "GET", "http://"+instance.Addr+"/api/window?window="+id, nil)
	if err != nil {
		return false, nil, err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return false, nil, err
	}
	defer response.Body.Close()
	var view struct {
		Open   bool          `json:"open"`
		Result *panel.Result `json:"result"`
		Error  string        `json:"error"`
	}
	if err := json.NewDecoder(response.Body).Decode(&view); err != nil {
		return false, nil, err
	}
	if response.StatusCode != http.StatusOK {
		return false, nil, fmt.Errorf("original window status: %s", view.Error)
	}
	return view.Open, view.Result, nil
}
