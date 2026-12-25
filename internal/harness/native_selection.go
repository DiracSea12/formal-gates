package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"formal-gates/internal/host"
	"formal-gates/internal/processowner"
)

func (p *nativePlatform) SelectionOptionsContext(ctx context.Context, root, launcherPath, runtimeTarget string, native map[string]string, model string) (host.SelectionCatalogue, error) {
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
	request := map[string]any{"package_root": runtimeTarget, "provider": p.InstallName, "native": values, "workspace": root, "read_only": true, "probe": true, "selection_options": true, "selection_model": model}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		return host.SelectionCatalogue{}, err
	}
	cmd := exec.Command(launcherPath, "harness", "native", directory)
	cmd.Dir = root
	// The platform stays in the query's process group and ends with it.
	cmd.Env = append(os.Environ(), supervisedProcessGroupEnv+"=true")
	var stderr, stdout bytes.Buffer
	cmd.Stderr, cmd.Stdout = &stderr, &stdout
	proc, err := processowner.StartOwnedProcess(cmd)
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
		if excerpt := nativeHostLogExcerpt(directory); excerpt != "" {
			stderr.WriteByte('\n')
			stderr.WriteString(excerpt)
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
	if len(result.Catalogue.Models) == 0 {
		return host.SelectionCatalogue{}, fmt.Errorf("%s: no models reported: %s", p.InstallName, result.Catalogue.Source)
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

func nativeSelectionSource(catalogue host.SelectionCatalogue, outputs ...[]byte) string {
	source := catalogue.Source
	if len(catalogue.Models) == 0 {
		for _, output := range outputs {
			if len(output) > 0 {
				source += "\n" + string(output[:min(len(output), nativeLogExcerptBytes)])
			}
		}
	}
	return source
}

func nativeSelectionString(value any) string {
	text, _ := value.(string)
	return text
}

const nativeSettingsControl = "get_settings"

// Control messages inspect print-mode metadata without admitting a user turn.
func nativeControlRequest(client *nativeClient, subtype string, fields ...map[string]any) (any, error) {
	id := subtype
	if subtype != nativeSettingsControl {
		id = fmt.Sprintf("models-%d", client.nextCounter())
	}
	request := map[string]any{"subtype": subtype}
	for _, field := range fields {
		for key, value := range field {
			request[key] = value
		}
	}
	if err := client.send(map[string]any{"type": "control_request", "request_id": id, "request": request}); err != nil {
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

// Control evidence retains response identity and selection fields without
// account credentials or the session's settings configuration.
func nativeControlEvidence(message map[string]any) map[string]any {
	if message["type"] != "control_response" {
		return message
	}
	response := objectOrEmpty(message["response"])
	result := objectOrEmpty(response["response"])
	_, account := result["account"]
	switch {
	case response["request_id"] == nativeSettingsControl && response["subtype"] == "success":
		result = map[string]any{"applied": nativePickParams(objectOrEmpty(result["applied"]), "model", "effort")}
	case account:
		result = maps.Clone(result)
		delete(result, "account")
	default:
		return message
	}
	response = maps.Clone(response)
	response["response"] = result
	message = maps.Clone(message)
	message["response"] = response
	return message
}

func nativeSelectionControl(launch map[string]any, workspace, directory string, environment map[string]string, customizationArgs ...string) (*nativeClient, error) {
	args := []string{"--print", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", "--no-session-persistence", "--tools", "", "--strict-mcp-config"}
	return newNativeClientWithEnv(nativeHooks{transportPrefix: "NATIVE_SELECTION", evidence: nativeControlEvidence}, nativeArgv(launch, append(args, customizationArgs...)...), workspace, directory, environment)
}

func nativeStringValues(values any, key string) []string {
	if texts, ok := values.([]string); ok && key == "" {
		return texts
	}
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

// nativeSelectionSnapshot carries only values reported by the live session.
// A complete model report names its current selection and available choices.
type nativeSelectionSnapshot struct {
	current           string
	currentReported   bool
	available         []string
	availableReported bool
}

var errNativeSelectionUnavailable = errors.New("requested native selection is not advertised")

var errNativeModelUnavailable = &blockedError{message: "NATIVE_MODEL_UNAVAILABLE: native platform reported an empty model catalogue", host: true}

func nativeSelectionReady(snapshot nativeSelectionSnapshot, requested string) (bool, error) {
	if requested == "" {
		return snapshot.currentReported, nil
	}
	if !snapshot.availableReported || len(snapshot.available) == 0 {
		return false, nil
	}
	if !slices.Contains(snapshot.available, requested) {
		return false, errNativeSelectionUnavailable
	}
	return true, nil
}

// awaitNativeSession shares one startup budget across native model readbacks.
func awaitNativeSession(requested string, timeout time.Duration, snapshot func() nativeSelectionSnapshot, advance func(*time.Duration) (bool, error)) error {
	deadline := time.Now().Add(timeout)
	timeoutError := func(cause error) error {
		message := "NATIVE_MODEL_READINESS_TIMEOUT: native platform did not report model readiness; 请检查该平台的账号登录与套餐状态"
		if cause != nil {
			message = cause.Error() + "\n" + message
		}
		return &blockedError{message: message, host: true}
	}
	updated := true
	for {
		if updated {
			selection := snapshot()
			if selection.availableReported && len(selection.available) == 0 {
				return errNativeModelUnavailable
			}
			ready, err := nativeSelectionReady(selection, requested)
			if err != nil {
				return err
			}
			if ready && selection.currentReported && selection.availableReported && len(selection.available) > 0 {
				return nil
			}
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return timeoutError(nil)
		}
		var err error
		updated, err = advance(&remaining)
		if errors.Is(err, errNativeTimedOut) {
			return timeoutError(nil)
		}
		if !time.Now().Before(deadline) {
			var blocked *blockedError
			if errors.As(err, &blocked) && blocked.host {
				return timeoutError(err)
			}
		}
		if err != nil {
			return err
		}
	}
}

// awaitNativeSelection applies an optional configuration once the live catalogue permits it.
func awaitNativeSelection(requested string, snapshot func() nativeSelectionSnapshot, advance func(*time.Duration) (bool, error), apply func() error) error {
	updated := true
	for {
		if updated {
			ready, err := nativeSelectionReady(snapshot(), requested)
			if err != nil {
				return err
			}
			if ready {
				return apply()
			}
		}
		var err error
		updated, err = advance(nil)
		if err != nil {
			return err
		}
	}
}
