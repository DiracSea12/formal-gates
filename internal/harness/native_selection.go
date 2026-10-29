package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"

	"formal-gates/internal/host"
)

func (p *nativePlatform) SelectionOptions(root, runtimeTarget string, native map[string]string, model string) (host.SelectionCatalogue, error) {
	return p.SelectionOptionsContext(context.Background(), root, runtimeTarget, native, model)
}

func (p *nativePlatform) SelectionOptionsContext(ctx context.Context, root, runtimeTarget string, native map[string]string, model string) (host.SelectionCatalogue, error) {
	if err := ctx.Err(); err != nil {
		return host.SelectionCatalogue{}, err
	}
	values := maps.Clone(native)
	if values == nil {
		values = map[string]string{}
	}
	directory, err := os.MkdirTemp("", "formal-gates-selection-")
	if err != nil {
		return host.SelectionCatalogue{}, err
	}
	defer os.RemoveAll(directory)
	request := map[string]any{"provider": p.InstallName, "native": values, "workspace": root, "read_only": true, "probe": true, "selection_options": true, "selection_model": model}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		return host.SelectionCatalogue{}, err
	}
	cmd := exec.Command(filepath.Join(runtimeTarget, "bin", "formal-gates"), "harness", "native", directory)
	cmd.Dir = root
	var stderr, stdout bytes.Buffer
	cmd.Stderr, cmd.Stdout = &stderr, &stdout
	proc, err := StartOwnedProcess(cmd)
	if err != nil {
		return host.SelectionCatalogue{}, err
	}
	select {
	case <-ctx.Done():
		_ = proc.Stop()
		return host.SelectionCatalogue{}, ctx.Err()
	case <-proc.Done():
		err = proc.Join()
	}
	if ctx.Err() != nil {
		return host.SelectionCatalogue{}, ctx.Err()
	}
	out := stdout.Bytes()
	if err != nil {
		if nativeStderr, openErr := os.Open(filepath.Join(directory, "host.stderr")); openErr == nil {
			stderr.WriteByte('\n')
			_, _ = io.Copy(&stderr, io.LimitReader(nativeStderr, 8*1024))
			nativeStderr.Close()
		}
		return host.SelectionCatalogue{}, fmt.Errorf("%s native model options: %w: %s", p.InstallName, err, stderr.String())
	}
	var result struct {
		Catalogue *host.SelectionCatalogue `json:"selection_options"`
		Native    map[string]string        `json:"selection_native"`
	}
	if err := json.Unmarshal(out, &result); err != nil {
		return host.SelectionCatalogue{}, err
	}
	if !maps.Equal(result.Native, values) || result.Native == nil {
		return host.SelectionCatalogue{}, fmt.Errorf("native selection runtime did not acknowledge the candidate settings")
	}
	if result.Catalogue == nil {
		return host.SelectionCatalogue{}, fmt.Errorf("%s: native model options are unavailable", p.InstallName)
	}
	return *result.Catalogue, nil
}

func nativeModelSelection(value any) host.ModelSelection {
	selection := host.ModelSelection{Model: nativeSelectionString(getOf(value, "model")), Effort: nativeSelectionString(getOf(value, "reasoning_effort"))}
	body, err := json.Marshal(getOf(value, "options"))
	if err == nil {
		_ = json.Unmarshal(body, &selection.Options)
	}
	return selection
}

func nativeSelectionString(value any) string { text, _ := value.(string); return text }

// Control messages inspect print-mode metadata without admitting a user turn.
func nativeControlRequest(client *nativeClient, subtype string) (any, error) {
	id := fmt.Sprintf("models-%d", client.nextCounter())
	if err := client.send(map[string]any{"type": "control_request", "request_id": id, "request": map[string]any{"subtype": subtype}}); err != nil {
		return nil, err
	}
	for {
		message, err := client.receive(nil)
		if err != nil {
			return nil, err
		}
		response := getOf(message, "response")
		if getOf(message, "type") != "control_response" || getOf(response, "request_id") != id {
			continue
		}
		if getOf(response, "subtype") != "success" {
			return nil, fmt.Errorf("%s: %s", subtype, textOf(getOf(response, "error")))
		}
		return getOf(response, "response"), nil
	}
}

func nativeSelectionControl(launch map[string]any, workspace, directory string, environment map[string]string, customizationArgs ...string) (*nativeClient, error) {
	args := []string{"--print", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--no-session-persistence", "--tools", "", "--strict-mcp-config"}
	return newNativeClientWithEnv(nativeHooks{transportPrefix: "NATIVE_SELECTION"}, nativeArgv(launch, append(args, customizationArgs...)...), workspace, directory, environment)
}

func nativeStringValues(values any, key string) []string {
	if values == nil {
		return nil
	}
	out := []string{}
	for _, value := range listOf(values) {
		if key != "" {
			value = getOf(value, key)
		}
		if text, ok := value.(string); ok {
			out = append(out, text)
		}
	}
	return out
}
