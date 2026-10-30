package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/host"
)

func workflowHostRequest(directory, operation string) (map[string]any, error) {
	var original struct {
		Host      host.Invocation `json:"host"`
		Workspace string          `json:"workspace"`
		Model     string          `json:"model"`
		Effort    string          `json:"reasoning_effort"`
		Engine    struct {
			Material facade.WorkerMaterial `json:"workerMaterial"`
			Resume   string                `json:"resumeActionId"`
		} `json:"engine"`
	}
	body, err := os.ReadFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(body, &original); err != nil {
		return nil, err
	}
	request := map[string]any{"operation": operation, "reference": original.Host, "directory": directory, "workspace": original.Workspace, "prompt": facade.HostWorkerDispatchPrompt(original.Engine.Material, original.Engine.Resume), "model": original.Model, "reasoningEffort": original.Effort, "label": original.Engine.Material.ActionID, "taskName": facade.HostWorkerTaskName(original.Engine.Material), "material": original.Engine.Material}
	if original.Host.Platform() == host.Codex && original.Host.Session != "" {
		thread, err := host.ReadCodexThread(original.Host.Transcript)
		if err != nil {
			return nil, err
		}
		if err := thread.ValidateIdentity(original.Host.Session, original.Host.Parent); err != nil {
			return nil, err
		}
		request["target"] = thread.AgentPath
	}
	return request, nil
}

func (streams IO) supportsNativeChild(provider string) bool {
	descriptor, err := host.Lookup(provider)
	return err == nil && streams.nativeChild != nil && streams.nativeChildAvailable != nil && streams.nativeChildAvailable(descriptor.ID)
}

func executeWorkflowHostWorker(ctx, executionContext context.Context, streams IO, f *facade.Facade, issued workflowHostWorker) error {
	request, err := workflowHostRequest(issued.directory, "start")
	if err != nil {
		return err
	}
	if _, err = streams.nativeChild(executionContext, request); err != nil {
		return err
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		projection, err := f.ProjectHostWorker(issued.Material, issued.ResumeActionID)
		if err != nil {
			return err
		}
		if projection.State == "completed" || projection.State == "failed" {
			return acceptWorkflowHostWorker(f, projection.Material, projection.Directory)
		}
		if projection.State != "running" && projection.State != "pending" {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		request["operation"] = "observe"
		if _, err := streams.nativeChild(ctx, request); err != nil {
			return err
		}
	}
}

// Observation selects the original signed termination wait; only the original
// terminal observer can discharge that responsibility.
type workflowInterruptionObservation struct {
	ActionID      string          `json:"actionId"`
	PayloadDigest string          `json:"payloadDigest"`
	Reference     host.Invocation `json:"reference"`
}

func interruptWorkflowHostWorker(ctx context.Context, streams IO, f *facade.Facade, intent protocol.HostActionIntent) error {
	_, directories, release, err := f.AgentExecution(intent)
	if err != nil {
		return err
	}
	release()
	if len(directories) == 0 {
		return fmt.Errorf("native interruption has no original host child")
	}
	var program []map[string]any
	for _, directory := range directories {
		request, err := workflowHostRequest(directory, "interrupt")
		if err != nil {
			return err
		}
		body, _ := json.Marshal(request["reference"])
		var ref host.Invocation
		if err := json.Unmarshal(body, &ref); err != nil {
			return err
		}
		if ref.Session != intent.Terminate.Identity {
			return fmt.Errorf("native interruption differs from its signed child identity")
		}
		if !streams.supportsNativeChild(ref.Platform()) {
			if ref.Platform() == host.Codex && workflowCodeModeConfirmation(streams) && streams.nativeSource.Session == ref.Parent {
				_, turn, err := ref.Observe()
				if err != nil {
					return err
				}
				observation := workflowInterruptionObservation{ActionID: intent.ActionID, PayloadDigest: intent.PayloadDigest, Reference: ref}
				if turn.State == "running" && !slices.Contains(streams.nativeSource.ObserveInterruptions, observation) {
					program = append(program, request)
				}
				continue
			}
			if ref.Platform() == host.Claude && streams.nativeSource != nil && streams.nativeSource.Agent == "" && streams.nativeSource.Session == ref.Parent {
				_, turn, err := ref.Observe()
				if err != nil {
					return err
				}
				if turn.State != "running" {
					continue
				}
				called, err := host.ClaudeStopObserved(ref, intent.ActionID, intent.PayloadDigest)
				if err != nil {
					return err
				}
				if !called {
					program = append(program, request)
				}
				continue
			}
			return &hostWorkerInterrupt{intent: intent}
		}
		if _, err := streams.nativeChild(ctx, request); err != nil {
			return err
		}
	}
	if len(program) != 0 {
		return &hostWorkerInterrupt{intent: intent, native: program}
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		_, stopped, err := f.HostWorkerTermination(intent)
		if err != nil {
			return err
		}
		if stopped {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		for _, directory := range directories {
			request, err := workflowHostRequest(directory, "observe")
			if err != nil {
				return err
			}
			if !streams.supportsNativeChild(request["reference"].(host.Invocation).Platform()) {
				continue
			}
			if _, err := streams.nativeChild(ctx, request); err != nil {
				return err
			}
		}
	}
}
