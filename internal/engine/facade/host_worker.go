package facade

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"

	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/host"
)

func nativeRequestOptions(request map[string]any) map[string]string {
	var options map[string]string
	body, err := json.Marshal(request["options"])
	if err == nil {
		_ = json.Unmarshal(body, &options)
	}
	return options
}

func hostInvocation(request map[string]any) (host.Invocation, error) {
	var ref host.Invocation
	body, err := json.Marshal(request["host"])
	if err != nil {
		return ref, err
	}
	err = json.Unmarshal(body, &ref)
	return ref, err
}

func hostWorkerRequestParent(request map[string]any, owner string) (string, error) {
	if request["controller"] == nil {
		return owner, nil
	}
	body, err := json.Marshal(request["controller"])
	if err != nil {
		return "", err
	}
	var controller host.Invocation
	if err := json.Unmarshal(body, &controller); err != nil {
		return "", err
	}
	if _, _, err := controller.Observe(); err != nil {
		return "", err
	}
	return controller.Session, nil
}

// HostWorkerDispatchError is an actual native call error with unknown effects.
// It cannot supply an execution identity, failure status or retry decision.
type HostWorkerDispatchError struct {
	Material       WorkerMaterial  `json:"material"`
	ResumeActionID string          `json:"resumeActionId,omitempty"`
	AfterTurn      string          `json:"afterTurn,omitempty"`
	Operation      string          `json:"operation"`
	Input          json.RawMessage `json:"input"`
	Error          string          `json:"error"`
}

type hostWorkerDispatchErrorEvidence struct {
	Report   HostWorkerDispatchError `json:"report"`
	Metadata json.RawMessage         `json:"metadata"`
}

// RecordHostWorkerDispatchError preserves the original parent call observation.
// native-error.json requires supervised terminal failure evidence; an unknown
// native tool effect cannot satisfy that completion contract.
func (f *Facade) RecordHostWorkerDispatchError(root string, report HostWorkerDispatchError, metadata json.RawMessage) error {
	release, err := f.acquireWriteWindow()
	if err != nil {
		return err
	}
	defer release()
	if !sameExecutionPath(root, f.root) {
		return fmt.Errorf("native dispatch error belongs to another project")
	}
	request, _, directory, original, err := f.workerExecutionRequest(report.Material, report.ResumeActionID)
	if err != nil {
		return err
	}
	ref, err := hostInvocation(request)
	if err != nil {
		return err
	}
	parent, err := host.ConversationSession(metadata)
	if err != nil {
		return err
	}
	turn, err := host.ConversationTurn(metadata)
	if err != nil {
		return err
	}
	var call struct{ ItemID, CallID string }
	if err := json.Unmarshal(metadata, &call); err != nil {
		return err
	}
	owner, err := f.hostWorkerOwningSession()
	if err != nil {
		return err
	}
	controller, err := hostWorkerRequestParent(request, owner)
	if err != nil {
		return err
	}
	// Only the Codex Code Mode driver reports dispatch errors; it is checked
	// against the calling item in the parent Codex thread.
	if ref.Platform() != host.Codex || ref.Parent != parent || controller != parent || parent == "" || turn == "" || call.ItemID == "" || call.CallID == "" || report.AfterTurn != ref.AfterTurn || report.Error == "" {
		return fmt.Errorf("native dispatch error differs from its original parent, call or continuation")
	}
	snap, err := f.engine.Load()
	if err != nil {
		return err
	}
	nativeHome := ""
	if snap.State.Settings != nil {
		nativeHome = snap.State.Settings.Values.Native["codexConfigRoot"]
	}
	thread, err := host.FindCodexThread(nativeHome, parent)
	if err != nil {
		return err
	}
	found := false
	for _, actual := range thread.Turns {
		if actual.ID == turn {
			for _, tool := range actual.Tools {
				found = found || tool.Type == "custom_tool_call" && tool.ItemID == call.ItemID
			}
		}
	}
	if !found {
		return fmt.Errorf("native dispatch error calling item is absent from its original parent turn")
	}
	prompt := HostWorkerDispatchPrompt(original, report.ResumeActionID)
	if ref.InputDigest != host.InputDigest(prompt) {
		return fmt.Errorf("native dispatch error original input digest differs")
	}
	operation := "spawn_agent"
	input := map[string]any{"task_name": HostWorkerTaskName(original), "message": prompt, "fork_turns": "none"}
	if model, _ := request["model"].(string); model != "" {
		input["model"] = model
	}
	if effort, _ := request["reasoning_effort"].(string); effort != "" {
		input["reasoning_effort"] = effort
	}
	if ref.AfterTurn != "" {
		operation = "followup_task"
		child, err := host.ReadCodexThread(ref.Transcript)
		if err != nil {
			return err
		}
		if err := child.ValidateIdentity(ref.Session, parent); err != nil {
			return err
		}
		input = map[string]any{"target": child.AgentPath, "message": prompt}
	}
	var actual any
	if err := json.Unmarshal(report.Input, &actual); err != nil {
		return err
	}
	if report.Operation != operation || !reflect.DeepEqual(actual, input) {
		return fmt.Errorf("native dispatch error tool or input differs from its original projection")
	}
	if err := f.bindHostWorker(request, directory, "", "", ""); err != nil && !errors.Is(err, host.ErrInvocationPending) {
		return err
	}
	path := filepath.Join(directory, "native-dispatch-error.json")
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	body, err := json.Marshal(hostWorkerDispatchErrorEvidence{Report: report, Metadata: metadata})
	if err != nil {
		return err
	}
	return f.admission.write(func() error { return writeFileAtomic(path, body, 0600) })
}

func hostWorkerDispatchError(directory string, ref host.Invocation) error {
	body, err := os.ReadFile(filepath.Join(directory, "native-dispatch-error.json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var evidence hostWorkerDispatchErrorEvidence
	if err := json.Unmarshal(body, &evidence); err != nil {
		return err
	}
	if evidence.Report.AfterTurn != ref.AfterTurn {
		return fmt.Errorf("native dispatch error differs from the original observation boundary")
	}
	return fmt.Errorf("HOST_DISPATCH_OUTCOME_UNKNOWN: %s: %s; retain the original reservation and observe its actual native child/turn; no retry was authorized", evidence.Report.Operation, evidence.Report.Error)
}

// OpenWorkerMaterial derives the scope from a published immutable reference.
// Display positions are not execution identities and may change in parallel.
func OpenWorkerMaterial(path string) (*Facade, WorkerMaterial, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, WorkerMaterial{}, err
	}
	materialDirectory := filepath.Dir(abs)
	stateDirectory := filepath.Dir(materialDirectory)
	root := filepath.Dir(filepath.Dir(filepath.Dir(stateDirectory)))
	if filepath.Base(materialDirectory) != "materials" || filepath.Clean(filepath.Join(root, EngineNamespace, filepath.Base(stateDirectory), "materials")) != filepath.Clean(materialDirectory) {
		return nil, WorkerMaterial{}, fmt.Errorf("select an original published worker material path")
	}
	f, err := Open(root, filepath.Base(stateDirectory))
	if err != nil {
		return nil, WorkerMaterial{}, err
	}
	materials, err := f.originalWorkerMaterials()
	if err != nil {
		return nil, WorkerMaterial{}, err
	}
	for ref := range materials {
		if sameExecutionPath(ref.Path, abs) {
			return f, ref, nil
		}
	}
	return nil, WorkerMaterial{}, fmt.Errorf("worker material is not an original signed reference")
}

func (f *Facade) verifyHostWorker(request map[string]any, material worker.Material) (host.Invocation, host.InvocationTurn, error) {
	ref, err := hostInvocation(request)
	if err != nil {
		return ref, host.InvocationTurn{}, err
	}
	descriptor, lookupErr := host.Lookup(fmt.Sprint(request["provider"]))
	if lookupErr != nil || descriptor.Children == nil || ref.Platform() != descriptor.ID {
		return ref, host.InvocationTurn{}, fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: native host worker facts are unavailable for %v", request["provider"])
	}
	children := descriptor.Children
	var issued struct {
		Material WorkerMaterial `json:"workerMaterial"`
		Resume   string         `json:"resumeActionId"`
	}
	body, err := json.Marshal(request["engine"])
	if err != nil {
		return ref, host.InvocationTurn{}, err
	}
	if err := json.Unmarshal(body, &issued); err != nil {
		return ref, host.InvocationTurn{}, err
	}
	directory := WorkerExecutionDirectory(issued.Material, issued.Resume)
	prompt := HostWorkerDispatchPrompt(issued.Material, issued.Resume)
	delivered := slices.ContainsFunc(children.DeliveredInputs(prompt), func(input string) bool { return ref.InputDigest == host.InputDigest(input) })
	if !delivered || children.ProgramSession() && !sameExecutionPath(ref.Transcript, filepath.Join(directory, "native-session.jsonl")) || !children.UsageInHostRecord && !sameExecutionPath(ref.UsageTranscript, filepath.Join(directory, "native-events.jsonl")) {
		return ref, host.InvocationTurn{}, fmt.Errorf("native original input/evidence reservation differs from its issued material")
	}
	snap, err := f.engine.Load()
	if err != nil {
		return ref, host.InvocationTurn{}, err
	}
	parent := snap.State.OwnerSession
	if parent == "" {
		parent, err = f.hostWorkerOwningSession()
		if err != nil {
			return ref, host.InvocationTurn{}, err
		}
	}
	parent, err = hostWorkerRequestParent(request, parent)
	if err != nil {
		return ref, host.InvocationTurn{}, err
	}
	if parent == "" || ref.Parent != parent {
		return ref, host.InvocationTurn{}, fmt.Errorf("host worker parent differs from the actual prepared controller; run workflow drive from the native host first")
	}
	thread, turn, err := ref.Observe()
	if err != nil {
		return ref, turn, err
	}
	if children.ReportsWorkspace && !sameExecutionPath(thread.Workspace, fmt.Sprint(request["workspace"])) {
		return ref, turn, fmt.Errorf("native child workspace differs from its original request")
	}
	choice := material.Input.Execution
	if len(choice.Options) != 0 {
		return ref, turn, fmt.Errorf("HOST_OPTIONS_UNAVAILABLE: native host child API cannot transmit the selected model options")
	}
	if turn.Model == "" || children.ReportsEffort && turn.Effort == "" || !children.SameModel(choice.Model, turn.Model) || choice.ReasoningEffort != "" && choice.ReasoningEffort != turn.Effort {
		return ref, turn, fmt.Errorf("host worker native model/effort differs or is unavailable: observed %s/%s, issued %s/%s", turn.Model, turn.Effort, choice.Model, choice.ReasoningEffort)
	}
	return ref, turn, nil
}

// requireHostWorkerExecution preserves original bound child observations while
// child creation and continuation require a program-callable host transport.
func requireHostWorkerExecution(request map[string]any) error {
	if len(nativeRequestOptions(request)) != 0 {
		return fmt.Errorf("HOST_OPTIONS_UNAVAILABLE: %v native host child API cannot transmit the selected model options", request["provider"])
	}
	if request["host"] == nil {
		return fmt.Errorf("HOST_SUBAGENT_UNAVAILABLE: no program-callable native child dispatch API is available; original bound child execution remains recoverable")
	}
	return nil
}

// ClaimHostWorker observes an original binding from its actual calling child.
// The native rollout supplies parent, turn and model facts.
func (f *Facade) ClaimHostWorker(material WorkerMaterial, resumeActionID, session, nativeHome, callerTurn string) (string, error) {
	release, err := f.acquireWriteWindow()
	if err != nil {
		return "", err
	}
	defer release()
	request, _, directory, original, err := f.workerExecutionRequest(material, resumeActionID)
	if err != nil {
		return "", err
	}
	if original != material {
		return "", fmt.Errorf("host worker material changed; read the current issued material")
	}
	if err := requireHostWorkerExecution(request); err != nil {
		return "", err
	}
	claimed, err := f.HasNativeWorkerExecution(material)
	if err != nil {
		return "", err
	}
	if claimed {
		return "", fmt.Errorf("worker already has an independent native invocation; observe that original source")
	}
	bound, err := hostInvocation(request)
	if err != nil {
		return "", err
	}
	if err := f.bindHostWorker(request, directory, session, nativeHome, callerTurn); err != nil {
		return "", err
	}
	bound, err = hostInvocation(request)
	if err != nil {
		return "", err
	}
	thread, observed, err := bound.Observe()
	if err != nil {
		return "", err
	}
	// A Codex child transcript is its thread file, so it must be the one the
	// session resolves to.
	if bound.Platform() == host.Codex {
		native, err := host.FindCodexThread(nativeHome, session)
		if err != nil {
			return "", err
		}
		if native.ID != thread.ID || !sameExecutionPath(native.Path, bound.Transcript) {
			return "", fmt.Errorf("host worker native source differs")
		}
	}
	if !thread.SourceSubagent || len(thread.Turns) == 0 || bound.Session != session || observed.ID != thread.Turns[len(thread.Turns)-1].ID {
		return "", fmt.Errorf("worker is already bound to another native child")
	}
	if children := childWorkers(bound); children != nil && children.Caller != nil && callerTurn != "" && observed.ID != callerTurn {
		return "", fmt.Errorf("host worker calling turn differs from its original native invocation")
	}
	value, err := readWorkerMaterial(material)
	if err != nil {
		return "", err
	}
	if _, _, err := f.verifyHostWorker(request, value); err != nil {
		return "", err
	}
	snap, err := f.engine.Load()
	if err != nil {
		return "", err
	}
	if receipt, found := snap.State.SpawnReceipts[material.ActionID]; found && receipt.Correlation != bound.Session && !(receipt.Status == protocol.SpawnStatusUnknown && sameExecutionPath(receipt.Correlation, directory)) {
		return "", fmt.Errorf("worker already belongs to another original execution")
	}
	input, _, err := snap.State.WorkerExecutionIdentity(material.ActionID, material.AttemptID, resumeActionID, f.definition)
	if err != nil {
		return "", err
	}
	if !reflect.DeepEqual(input.Pending, value.Input.Pending) {
		return "", fmt.Errorf("host worker action/attempt changed before receipt")
	}
	if err := f.observeWorkerExecution(material, directory, f.HostWorkerStartEvidence); err != nil {
		return "", err
	}
	return directory, nil
}

// bindHostWorker joins the reservation to original native facts. Claim and
// recovery share this write; neither caller creates an execution identity.
func (f *Facade) bindHostWorker(request map[string]any, directory, session, nativeHome, callerTurn string) error {
	bound, err := hostInvocation(request)
	if err != nil || bound.Turn != "" {
		return err
	}
	children := childWorkers(bound)
	if children == nil || children.ProgramSession() {
		return nil
	}
	if nativeHome == "" {
		snap, err := f.engine.Load()
		if err != nil {
			return err
		}
		if snap.State.Settings != nil {
			nativeHome = snap.State.Settings.Values.Native[children.ConfigRootKey]
		}
	}
	if nativeHome == "" {
		return fmt.Errorf("HOST_CONFIG: frozen native config root is unavailable for %s", bound.Platform())
	}
	invocation, err := readNativeWorkerInvocation(f.root, f.runID, directory)
	if err != nil {
		return err
	}
	actual, err := children.FindInvocation(nativeHome, bound, HostWorkerTaskName(*invocation.binding.WorkerMaterial))
	if err != nil {
		return err
	}
	if session != "" && actual.Session != session {
		return fmt.Errorf("worker is already bound to another native child")
	}
	if children.Caller != nil && callerTurn != "" && actual.Turn != callerTurn {
		return fmt.Errorf("host worker calling turn differs from its original native invocation")
	}
	candidate := make(map[string]any, len(request))
	for key, value := range request {
		candidate[key] = value
	}
	candidate["host"] = actual
	if _, _, err := f.verifyHostWorker(candidate, invocation.material); err != nil {
		return err
	}
	snap, err := f.engine.Load()
	if err != nil {
		return err
	}
	material := *invocation.binding.WorkerMaterial
	if receipt, found := snap.State.SpawnReceipts[material.ActionID]; found && receipt.Correlation != actual.Session && !(receipt.Status == protocol.SpawnStatusUnknown && sameExecutionPath(receipt.Correlation, directory)) {
		return fmt.Errorf("worker already belongs to another original execution")
	}
	body, err := json.Marshal(candidate)
	if err != nil {
		return err
	}
	if err := f.admission.write(func() error { return writeFileAtomic(filepath.Join(directory, "native-request.json"), body, 0600) }); err != nil {
		return err
	}
	request["host"] = actual
	return nil
}

func (f *Facade) hostWorkerReferencePath(session string) (string, error) {
	var registry struct {
		Records []struct {
			ID        string `json:"id"`
			StateRoot string `json:"stateRoot"`
		} `json:"records"`
	}
	body, err := os.ReadFile(f.admission.RegistryPath)
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(body, &registry); err != nil {
		return "", err
	}
	for _, record := range registry.Records {
		if record.ID != f.admission.InstalledTargetIdentity {
			continue
		}
		if record.StateRoot == "" {
			return "", fmt.Errorf("owning installation has no hook state root")
		}
		return filepath.Join(record.StateRoot, "host-workers", session+".json"), nil
	}
	return "", fmt.Errorf("owning installation record is unavailable")
}

func (f *Facade) hostWorkerContinuationInput(state *protocol.State, material WorkerMaterial) (protocol.WorkerInput, error) {
	input, _, err := state.WorkerExecutionIdentity(material.ActionID, material.AttemptID, "", f.definition)
	if err != nil {
		return protocol.WorkerInput{}, err
	}
	value, err := readWorkerMaterial(material)
	if err != nil {
		return protocol.WorkerInput{}, err
	}
	if !jsonValuesEqual(input.Pending, value.Input.Pending) || !jsonValuesEqual(input.Execution, value.Input.Execution) || !jsonValuesEqual(input.Validation, value.Input.Validation) {
		return protocol.WorkerInput{}, fmt.Errorf("host continuation input changed")
	}
	return input, nil
}

func (f *Facade) hostWorkerContinuation(state *protocol.State, material WorkerMaterial) (*nativeWorkerInvocation, error) {
	input, err := f.hostWorkerContinuationInput(state, material)
	if err != nil {
		return nil, err
	}
	var result *protocol.WorkerResult
	if input.Validation != nil {
		if input.Validation.Development != nil {
			result = input.Validation.Development.Result
		}
		if input.Validation.Repair != nil {
			result = input.Validation.Repair.Result
		}
	}
	if result == nil {
		return nil, nil
	}
	if !reflect.DeepEqual(*result, state.Results[material.ActionID]) {
		return nil, fmt.Errorf("host continuation differs from its accepted result")
	}
	receipt, exists := state.SpawnReceipts[material.ActionID]
	if !exists {
		return nil, nil
	}
	path, err := f.hostWorkerReferencePath(receipt.Correlation)
	if err != nil {
		return nil, err
	}
	var pointer struct {
		Job string `json:"job"`
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(data, &pointer); err != nil {
		return nil, err
	}
	previous, err := readNativeWorkerInvocation(f.root, f.runID, pointer.Job)
	if err != nil {
		return nil, err
	}
	old := *previous.binding.WorkerMaterial
	if old == material || old.ActionID != material.ActionID || old.AttemptID != material.AttemptID {
		return nil, fmt.Errorf("host continuation has no original previous invocation")
	}
	acceptance := state.Events[string(WorkerResultEventID(old, previous.binding.ResumeActionID))].Acceptance
	if acceptance.Status != "ACCEPTED" || acceptance.ActionID != material.ActionID {
		return nil, fmt.Errorf("host continuation requires its accepted original result")
	}
	ref, turn, err := f.verifyHostWorker(previous.request, previous.material)
	if err != nil {
		return nil, err
	}
	if ref.Session != receipt.Correlation || turn.State != "completed" {
		return nil, fmt.Errorf("host continuation requires the original completed child")
	}
	return &previous, nil
}

// HostWorkerContinuation projects the original child for the current issued call.
func (f *Facade) HostWorkerContinuation(material WorkerMaterial) (string, error) {
	release, err := f.acquireWriteWindow()
	if err != nil {
		return "", err
	}
	defer release()
	snap, err := f.engine.Load()
	if err != nil {
		return "", err
	}
	invocations, err := claimedWorkerInvocations(f.root, f.runID, material.ActionID, material.AttemptID)
	if err != nil {
		return "", err
	}
	for _, invocation := range invocations {
		if *invocation.binding.WorkerMaterial == material && invocation.request["host"] != nil {
			if _, err := f.hostWorkerContinuationInput(snap.State, material); err != nil {
				return "", err
			}
			ref, _, err := f.verifyHostWorker(invocation.request, invocation.material)
			return ref.Session, err
		}
	}
	previous, err := f.hostWorkerContinuation(snap.State, material)
	if err != nil || previous == nil {
		return "", err
	}
	ref, err := hostInvocation(previous.request)
	return ref.Session, err
}

func (f *Facade) publishHostWorkerReference(session, directory, resumeActionID string) error {
	return f.admission.write(func() error {
		path, err := f.hostWorkerReferencePath(session)
		if err != nil {
			return err
		}
		var previous struct {
			Job string `json:"job"`
		}
		if body, err := os.ReadFile(path); err == nil {
			if err := json.Unmarshal(body, &previous); err != nil {
				return err
			}
			if sameExecutionPath(previous.Job, directory) {
				return nil
			}
			old, err := readNativeWorkerInvocation(f.root, f.runID, previous.Job)
			if err != nil {
				return err
			}
			current, err := readNativeWorkerInvocation(f.root, f.runID, directory)
			if err != nil {
				return err
			}
			if old.binding.WorkerMaterial.ActionID != current.binding.WorkerMaterial.ActionID || old.binding.WorkerMaterial.AttemptID != current.binding.WorkerMaterial.AttemptID {
				return fmt.Errorf("native child already references another issued worker")
			}
			prior, err := hostInvocation(old.request)
			if err != nil {
				return err
			}
			candidate, err := hostInvocation(current.request)
			if err != nil {
				return err
			}
			if prior.Session != session || candidate.Session != session {
				return fmt.Errorf("host reference child identity differs")
			}
			thread, candidateTurn, err := candidate.Observe()
			pending := errors.Is(err, host.ErrInvocationPending) && programSession(candidate)
			if err != nil && !pending {
				return err
			}
			if pending {
				if resumeActionID == "" {
					snap, err := f.engine.Load()
					if err != nil {
						return err
					}
					continuation, err := f.hostWorkerContinuation(snap.State, *current.binding.WorkerMaterial)
					if err != nil {
						return err
					}
					if continuation == nil || !sameExecutionPath(continuation.directory, old.directory) {
						return fmt.Errorf("host reservation replacement has no accepted original continuation")
					}
				}
			} else {
				priorIndex, candidateIndex := -1, -1
				priorThread, priorTurn, err := prior.Observe()
				if err != nil {
					return err
				}
				for _, turn := range priorThread.Turns {
					if turn.ID == priorTurn.ID {
						break
					}
					if turn.ID == candidateTurn.ID {
						return nil
					}
				}
				for index, turn := range thread.Turns {
					if turn.ID == priorTurn.ID {
						priorIndex = index
					}
					if turn.ID == candidateTurn.ID {
						candidateIndex = index
					}
				}
				if priorIndex >= candidateIndex && candidateIndex >= 0 {
					return nil
				}
				if resumeActionID == "" {
					snap, err := f.engine.Load()
					if err != nil {
						return err
					}
					continuation, err := f.hostWorkerContinuation(snap.State, *current.binding.WorkerMaterial)
					if err != nil {
						return err
					}
					if continuation == nil || !sameExecutionPath(continuation.directory, old.directory) {
						return fmt.Errorf("host reference replacement has no accepted original continuation")
					}
				}
				if priorIndex < 0 || candidateIndex < 0 {
					return fmt.Errorf("host reference replacement has no ordered original turns")
				}
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		body, err := json.Marshal(map[string]string{"job": directory})
		if err != nil {
			return err
		}
		return writeFileAtomic(path, body, 0600)
	})
}

func (f *Facade) HostWorkerStartEvidence(provider, directory string) (string, error) {
	invocation, err := readNativeWorkerInvocation(f.root, f.runID, directory)
	if err != nil {
		return "", err
	}
	if invocation.request["provider"] != provider {
		return "", fmt.Errorf("host worker provider differs")
	}
	ref, _, err := f.verifyHostWorker(invocation.request, invocation.material)
	return ref.Session, err
}

// HostWorkerExecution locates an original claimed child using real caller
// scope. Observers may supply its original material; tools require its identity.
func (f *Facade) HostWorkerExecution(material WorkerMaterial, session string, observer bool) (string, host.InvocationTurn, error) {
	invocations, err := claimedWorkerInvocations(f.root, f.runID, material.ActionID, material.AttemptID)
	if err != nil {
		return "", host.InvocationTurn{}, err
	}
	snap, err := f.engine.Load()
	if err != nil {
		return "", host.InvocationTurn{}, err
	}
	var selected *nativeWorkerInvocation
	for i := range invocations {
		invocation := &invocations[i]
		if invocation.request["host"] == nil {
			continue
		}
		if workerInvocationDelivered(snap.State, *invocation) {
			if *invocation.binding.WorkerMaterial != material {
				continue
			}
			result := snap.State.Events[string(WorkerResultEventID(*invocation.binding.WorkerMaterial, invocation.binding.ResumeActionID))].Acceptance
			if result.ActionID != material.ActionID {
				continue
			}
		}
		if selected != nil {
			return "", host.InvocationTurn{}, fmt.Errorf("worker has more than one current original host invocation")
		}
		selected = invocation
	}
	if selected != nil {
		invocation := selected
		ref, turn, err := f.verifyHostWorker(invocation.request, invocation.material)
		if err != nil {
			return "", turn, err
		}
		if !observer && ref.Session != session {
			return "", turn, fmt.Errorf("worker tools belong to another native child")
		}
		return invocation.directory, turn, nil
	}
	return "", host.InvocationTurn{}, fmt.Errorf("host worker has no original claimed child")
}

func (f *Facade) HostWorkerMaterial(session string) (WorkerMaterial, error) {
	path, err := f.hostWorkerReferencePath(session)
	if err != nil {
		return WorkerMaterial{}, err
	}
	var pointer struct {
		Job string `json:"job"`
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return WorkerMaterial{}, err
	}
	if err := json.Unmarshal(body, &pointer); err != nil {
		return WorkerMaterial{}, err
	}
	invocation, err := readNativeWorkerInvocation(f.root, f.runID, pointer.Job)
	if err != nil {
		return WorkerMaterial{}, err
	}
	ref, _, err := f.verifyHostWorker(invocation.request, invocation.material)
	if err != nil {
		return WorkerMaterial{}, err
	}
	if ref.Session != session {
		return WorkerMaterial{}, fmt.Errorf("calling native child has no issued worker binding")
	}
	return *invocation.binding.WorkerMaterial, nil
}

// HostWorkerTermination observes the signed effect. The controlling host owns
// interrupting its actual child; terminal native turns supply the stop fact.
func (f *Facade) HostWorkerTermination(intent protocol.HostActionIntent) (handled, stopped bool, err error) {
	release, err := f.acquireWriteWindow()
	if err != nil {
		return false, false, err
	}
	defer release()
	snap, err := f.engine.Load()
	if err != nil {
		return false, false, err
	}
	if current, known := snap.State.ExecutableHostActions(f.definition)[intent.ActionID]; !known || !reflect.DeepEqual(current, intent) {
		return false, false, fmt.Errorf("host termination has no current signed intent")
	}
	return f.observeHostWorkerTermination(intent)
}

func (f *Facade) observeHostWorkerTermination(intent protocol.HostActionIntent) (handled, stopped bool, err error) {
	if intent.Terminate == nil {
		return false, false, nil
	}
	target := intent.Terminate
	invocations, err := claimedWorkerInvocations(f.root, f.runID, target.WorkerActionID, target.AttemptID)
	if err != nil {
		return false, false, err
	}
	if len(invocations) == 0 {
		return false, false, nil
	}
	for _, invocation := range invocations {
		if invocation.request["host"] == nil {
			return false, false, nil
		}
	}
	for _, invocation := range invocations {
		ref, turn, err := f.verifyHostWorker(invocation.request, invocation.material)
		if errors.Is(err, host.ErrInvocationPending) {
			return true, false, nil
		}
		if err != nil {
			return true, false, err
		}
		if ref.Session != target.Identity {
			return true, false, fmt.Errorf("host termination identity differs from its original child")
		}
		if turn.State == "running" {
			return true, false, nil
		}
	}
	for _, invocation := range invocations {
		if err := f.observeWorkerExecution(*invocation.binding.WorkerMaterial, invocation.directory, f.HostWorkerStartEvidence); err != nil {
			if errors.Is(err, host.ErrInvocationPending) {
				return true, false, nil
			}
			return true, false, err
		}
	}
	provider := invocations[0].material.Input.Provider
	correlation := intent.Correlation
	if correlation == "" {
		correlation = intent.ActionID
	}
	event, err := protocol.NewAgentHostActionReceiptEvent(protocol.EventID("native-termination:"+intent.ActionID), intent.ActionID, protocol.HostActionTerminateAgent, provider, correlation, intent.PayloadDigest, protocol.HostActionStatusExecuted, "", protocol.LifecycleEvidence{Identity: target.Identity, Event: protocol.LifecycleStop})
	if err != nil {
		return true, false, err
	}
	_, err = f.engine.Submit(event, protocol.Observation{})
	return true, err == nil, err
}

// childWorkers returns how the invocation's host runs native children; nil
// when formal-gates cannot dispatch children to that host.
func childWorkers(invocation host.Invocation) *host.ChildWorkers {
	descriptor, err := host.Lookup(invocation.Platform())
	if err != nil {
		return nil
	}
	return descriptor.Children
}

// programSession reports whether formal-gates names and records the child
// session of the invocation itself.
func programSession(invocation host.Invocation) bool {
	children := childWorkers(invocation)
	return children != nil && children.ProgramSession()
}

// usageInExecution reports whether the invocation's usage is recorded in its
// execution directory rather than the host's own conversation record.
func usageInExecution(invocation host.Invocation) bool {
	children := childWorkers(invocation)
	return children != nil && !children.UsageInHostRecord
}
