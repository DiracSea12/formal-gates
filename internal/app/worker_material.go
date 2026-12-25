package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/prompts"
	"formal-gates/internal/requirement"
)

type nativeWorkerBinding struct {
	Root           string                   `json:"root"`
	RunID          string                   `json:"runId"`
	WorkerMaterial *workflow.WorkerMaterial `json:"workerMaterial"`
	ActionID       string                   `json:"actionId"`
	Execution      workflow.ExecutionRef    `json:"execution"`
}

type nativeRequest struct {
	body   []byte
	fields map[string]json.RawMessage
}

func readNativeRequest(directory string) (nativeRequest, error) {
	body, err := atomicfile.ReadFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return nativeRequest{}, err
	}
	return decodeNativeRequest(body)
}

func readBoundNativeRequest(directory string, strict bool) (nativeRequest, nativeWorkerBinding, error) {
	request, err := readNativeRequest(directory)
	if err != nil {
		return nativeRequest{}, nativeWorkerBinding{}, err
	}
	binding, err := request.binding(strict)
	return request, binding, err
}

func decodeNativeRequest(body []byte) (nativeRequest, error) {
	request := nativeRequest{body: body}
	err := json.Unmarshal(body, &request.fields)
	return request, err
}

func (request nativeRequest) field(name string, value any) error {
	if body := request.fields[name]; len(body) != 0 {
		return json.Unmarshal(body, value)
	}
	return nil
}

func (request nativeRequest) digest() string { return definition.Digest(request.body) }

func (request nativeRequest) binding(strict bool) (nativeWorkerBinding, error) {
	return decodeNativeWorkerBinding(request.fields["engine"], strict)
}

func decodeNativeWorkerBinding(engine any, strict bool) (nativeWorkerBinding, error) {
	var binding nativeWorkerBinding
	body, ok := engine.(json.RawMessage)
	if !ok {
		encoded, err := json.Marshal(engine)
		if err != nil {
			return binding, err
		}
		body = encoded
	}
	if len(body) == 0 {
		return binding, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	if strict {
		decoder.DisallowUnknownFields()
	}
	err := decoder.Decode(&binding)
	return binding, err
}

type nativeWorkerInvocation struct {
	handle   workflow.NativeHandle
	request  []byte
	state    *workflow.State
	binding  nativeWorkerBinding
	material worker.Material
	provider string
	digest   string
}

func (f *Application) readNativeWorkerInvocation(directory string) (nativeWorkerInvocation, error) {
	request, binding, err := readBoundNativeRequest(directory, true)
	if err != nil {
		return nativeWorkerInvocation{}, err
	}
	return f.verifyNativeWorkerInvocation(directory, request, binding, nil)
}

func (f *Application) verifyNativeWorkerInvocation(directory string, request nativeRequest, binding nativeWorkerBinding, state *workflow.State) (nativeWorkerInvocation, error) {
	if binding.WorkerMaterial == nil {
		return nativeWorkerInvocation{}, fmt.Errorf("native worker requires its original material reference")
	}
	if state == nil {
		snapshot, err := f.currentOrTerminalState()
		if err != nil {
			return nativeWorkerInvocation{}, err
		}
		state = snapshot.State
	}
	attempt, execution, err := state.Execution(binding.Execution)
	if err != nil {
		return nativeWorkerInvocation{}, err
	}
	if request.digest() != execution.RequestDigest {
		return nativeWorkerInvocation{}, fmt.Errorf("native worker invocation differs from its original execution request")
	}
	invocation, err := f.issuedWorkerInvocation(directory, request, binding, attempt, execution)
	invocation.state = state
	return invocation, err
}

func (f *Application) issuedWorkerInvocation(directory string, request nativeRequest, binding nativeWorkerBinding, attempt workflow.Attempt, execution workflow.Execution) (nativeWorkerInvocation, error) {
	invocation := nativeWorkerInvocation{binding: binding, digest: execution.RequestDigest, handle: execution.Reference, request: request.body}
	ref := binding.WorkerMaterial
	if !vcs.SamePath(binding.Root, f.root) || binding.RunID != f.runID || attempt.Material == nil || *attempt.Material != *ref || !vcs.SamePath(directory, execution.Directory) || !vcs.SamePath(directory, ExecutionDirectory(*ref, binding.Execution)) {
		return invocation, fmt.Errorf("native worker invocation differs from its original execution request")
	}
	if err := request.field("provider", &invocation.provider); err != nil {
		return invocation, err
	}
	var err error
	invocation.material, err = readWorkerMaterial(*ref)
	if err == nil && invocation.material.Input.RunID != f.runID {
		return invocation, fmt.Errorf("native worker invocation differs from its original execution request")
	}
	return invocation, err
}

// openNativeWorkerOwner locates the run before entering its write window.
func (dependencies Dependencies) openNativeWorkerOwner(directory string) (*Application, error) {
	_, binding, err := readBoundNativeRequest(directory, false)
	if err != nil {
		return nil, err
	}
	if binding.WorkerMaterial == nil || binding.WorkerMaterial.Path == "" {
		return nil, nil
	}
	f, err := dependencies.Open(binding.Root, binding.RunID)
	if err != nil {
		return nil, err
	}
	if !vcs.SamePath(directory, ExecutionDirectory(*binding.WorkerMaterial, binding.Execution)) {
		return nil, fmt.Errorf("MESSAGE_BINDING: original native job required")
	}
	return f, nil
}

// Verify the published request after synchronizing the run under its write lock.
func (dependencies Dependencies) lockWorkerInvocation(directory string) (*Application, nativeWorkerInvocation, func(), error) {
	f, err := dependencies.openNativeWorkerOwner(directory)
	if err != nil {
		return nil, nativeWorkerInvocation{}, nil, err
	}
	if f == nil {
		return nil, nativeWorkerInvocation{}, nil, fmt.Errorf("MESSAGE_BINDING: original worker material required")
	}
	release, err := f.acquireWriteWindow()
	if err != nil {
		return nil, nativeWorkerInvocation{}, nil, err
	}
	invocation, err := f.readNativeWorkerInvocation(directory)
	if err != nil {
		release()
		return nil, nativeWorkerInvocation{}, nil, err
	}
	return f, invocation, release, nil
}

// WorkerEvidenceWindow serializes evidence for an already issued invocation,
// including after its execution ends. It grants no further business execution.
func (dependencies Dependencies) WorkerEvidenceWindow(directory, requestDigest string, project bool) (worker.WorkspaceAccess, error) {
	f, invocation, release, err := dependencies.lockWorkerInvocation(directory)
	if err != nil {
		return worker.WorkspaceAccess{}, err
	}
	if strings.TrimPrefix(invocation.digest, "sha256:") != requestDigest {
		release()
		return worker.WorkspaceAccess{}, fmt.Errorf("worker evidence differs from its original job request")
	}
	return worker.WorkspaceAccess{Release: release, Context: func() (worker.Material, *workflow.WorkerInput, error) {
		if !project {
			return invocation.material, nil, nil
		}
		input, _, err := f.workerContextFrom(invocation.state, invocation)
		return invocation.material, &input, err
	}}, nil
}

// AdmitWorkspaceExecution binds workspace data to the same native window
// that qualifies the operation and its evidence.
func (dependencies Dependencies) AdmitWorkspaceExecution(directory string, request map[string]any) (worker.WorkspaceAccess, error) {
	ref, managed := request["engine"]
	if !managed {
		if executionInEngineWorkspace(directory, request) {
			return worker.WorkspaceAccess{}, fmt.Errorf("UNSUPPORTED_EXECUTION: engine work requires its original issued reference")
		}
		return worker.WorkspaceAccess{}, nil
	}
	binding, err := decodeNativeWorkerBinding(ref, true)
	if err != nil {
		return worker.WorkspaceAccess{}, err
	}
	if binding.Root == "" || binding.RunID == "" {
		return worker.WorkspaceAccess{}, fmt.Errorf("engine execution requires its root and run")
	}
	f, err := dependencies.Open(binding.Root, binding.RunID)
	if err != nil {
		return worker.WorkspaceAccess{}, err
	}
	release, err := f.acquireWriteWindow()
	if err != nil {
		return worker.WorkspaceAccess{}, err
	}
	access, err := f.admitExecution(directory, request, binding)
	if err != nil {
		release()
		return worker.WorkspaceAccess{}, err
	}
	access.Files, access.Release = f.runtimeFiles, release
	return access, nil
}

func (f *Application) workerSupervisorRequest(directory, workspace string, ref any) map[string]any {
	return map[string]any{"kind": "native", "argv": []string{f.admission.LauncherPath, "harness", "native", directory}, "cwd": workspace, "stdin": "", "environment": map[string]any{}, "engine": ref}
}

// RequestWorkflowChoice publishes a pending validation disposition, the
// revision owed to adopted findings, or a child plan.
func (f *Application) RequestWorkflowChoice() (bool, error) {
	snapshot, err := f.engine.Load()
	if err != nil {
		return false, err
	}
	if request := snapshot.State.PendingValidationDisposition(f.definition); request != nil {
		_, _, admitted, err := f.submit(snapshot.State.ValidationDispositionEvent(*request), "", false)
		return admitted, err
	}
	if snapshot.State.ReviewRevisionDue(f.definition) {
		return f.requestReviewRevision(snapshot)
	}
	if !snapshot.State.RouteConfirmationDue(f.definition) {
		return false, nil
	}
	release, err := prompts.ReadLockPackageGate(f.admission.Target)
	if err != nil {
		return false, err
	}
	event, err := f.engine.ChildPlanRequest(false)
	release()
	if err != nil || event == nil {
		return false, err
	}
	_, _, _, err = f.submit(*event, "", false)
	return err == nil, err
}

func workerActionDirectory(stateDir, actionID string) string {
	action := strings.TrimPrefix(definition.Digest([]byte(actionID)), "sha256:")
	return filepath.Join(stateDir, "native", action)
}

func jsonValuesEqual(a, b any) bool {
	aa, err := json.Marshal(a)
	if err != nil {
		return false
	}
	bb, err := json.Marshal(b)
	if err != nil {
		return false
	}
	var av, bv any
	if json.Unmarshal(aa, &av) != nil || json.Unmarshal(bb, &bv) != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}

func readWorkerMaterial(material workflow.WorkerMaterial) (worker.Material, error) {
	value, _, err := worker.ReadMaterialFile(material.Path, material.Digest)
	if err != nil {
		return value, err
	}
	if value.Input.Pending.ActionID != material.ActionID || value.Input.Pending.AttemptID != material.AttemptID || value.ReadOnly != material.ReadOnly {
		return value, fmt.Errorf("worker material identity differs from its issued reference")
	}
	return value, nil
}

// Missing references are classified only through original engine-owned paths.
// Plain project commands do not prove an engine task and remain independent.
func executionInEngineWorkspace(directory string, request map[string]any) bool {
	workspace, _ := request["workspace"].(string)
	if workspace == "" {
		workspace, _ = request["cwd"].(string)
	}
	for _, path := range []string{directory, workspace} {
		path, err := filepath.Abs(path)
		if err != nil {
			continue
		}
		for parent := path; parent != filepath.Dir(parent); parent = filepath.Dir(parent) {
			if filepath.Base(filepath.Dir(parent)) == "engine" && filepath.Base(filepath.Dir(filepath.Dir(parent))) == ".gates" {
				if _, err := os.Stat(filepath.Join(parent, "request.json")); err == nil {
					return true
				}
			}
			states, err := nativeRunStates(parent, "")
			if err != nil {
				continue
			}
			for _, state := range states {
				if state.Phase == workflow.PhaseTerminal {
					continue
				}
				for _, resource := range state.NativeResources {
					if resource.Status != "CLEANED" && (vcs.SamePath(workspace, resource.Path) || vcs.SamePath(directory, resource.Path)) {
						return true
					}
				}
			}
		}
	}
	return false
}

func (f *Application) admitCheckExecution(s *workflow.State, actionID, directory string, request map[string]any) error {
	intent, issued := s.PendingHostActions[actionID]
	if !issued || intent.Adapter == nil || intent.Adapter.Operation != "op.check" || !s.NativeActionWritable(intent, f.definition) {
		return fmt.Errorf("check execution has no current signed operation")
	}
	var p workflow.CheckParameters
	if err := decodeNativeParams(intent, &p); err != nil {
		return err
	}
	expected, err := f.checkRequest(s, intent, p)
	if err != nil {
		return err
	}
	if filepath.Clean(directory) != f.checkDirectory(actionID) || !jsonValuesEqual(request, expected) {
		return fmt.Errorf("check execution differs from its original approved operation")
	}
	return nil
}

// ReviewVerificationContext exposes original immutable semantic input. Native
// invocation ownership selects its material; typed inputs use the confirmed
// intake receipt in force when their dispatch was issued.
type ReviewVerificationContext struct {
	Material *workflow.WorkerMaterial `json:"material,omitempty"`
	Input    *workflow.WorkerInput    `json:"input,omitempty"`
	Intake   *IntakePreview           `json:"intake,omitempty"`
}

func (f *Application) reviewVerificationContexts(state *workflow.State, originals map[workflow.WorkerMaterial]worker.Material) (map[string]ReviewVerificationContext, error) {
	contexts := map[string]ReviewVerificationContext{}
	for _, result := range state.PendingReviewVerifications() {
		attempt, _, err := state.Execution(result.Execution)
		if err != nil {
			return nil, err
		}
		if attempt.Material == nil {
			return nil, fmt.Errorf("review execution has no original material")
		}
		material, known := originals[*attempt.Material]
		if !known {
			material, err = readWorkerMaterial(*attempt.Material)
			if err != nil {
				return nil, err
			}
			originals[*attempt.Material] = material
		}
		contexts[result.ActionID] = ReviewVerificationContext{Material: attempt.Material, Input: &material.Input}
	}
	return contexts, nil
}

func (f *Application) workerMaterials(s *workflow.State, write bool) (map[string]workflow.WorkerMaterial, map[workflow.WorkerMaterial]worker.Material, error) {
	inputs := s.WorkerInputs(f.definition)
	originals, err := f.workerMaterialOriginals(s, inputs)
	if err != nil {
		return nil, nil, err
	}
	refs, err := f.workerMaterialsFrom(s, inputs, write, originals)
	return refs, originals, err
}

func (f *Application) workerMaterialOriginals(s *workflow.State, inputs map[string]workflow.WorkerInput) (map[workflow.WorkerMaterial]worker.Material, error) {
	for _, input := range inputs {
		if attempt, exists := s.CurrentAttempt(input.Pending.Task); !exists || attempt.Material == nil {
			return f.originalWorkerMaterials()
		}
	}
	return map[workflow.WorkerMaterial]worker.Material{}, nil
}

func (f *Application) workerMaterialsFrom(s *workflow.State, inputs map[string]workflow.WorkerInput, write bool, materials map[workflow.WorkerMaterial]worker.Material) (map[string]workflow.WorkerMaterial, error) {
	refs := map[string]workflow.WorkerMaterial{}
	for id, input := range inputs {
		attempt, exists := s.CurrentAttempt(input.Pending.Task)
		if exists && attempt.Material != nil {
			if _, known := materials[*attempt.Material]; !known {
				material, err := readWorkerMaterial(*attempt.Material)
				if err != nil {
					return nil, err
				}
				materials[*attempt.Material] = material
			}
			refs[id] = *attempt.Material
		}
	}
	if len(refs) == len(inputs) {
		return refs, nil
	}
	readCatalog := workerCatalogSource(f.admission.Target, f.root, false)
	for ref, value := range materials {
		input, current := inputs[ref.ActionID]
		if !current {
			continue
		}
		if _, frozen := refs[ref.ActionID]; frozen {
			continue
		}
		if input.Handler == definition.HandlerGate {
			gate, err := selectWorkerGate(s, input, materials, func() (prompts.PromptCatalog, error) { return readCatalog(false) })
			var unavailable *workflow.ConfigurationUnavailable
			if errors.As(err, &unavailable) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if !value.MatchesGate(gate) {
				continue
			}
		}
		if !sameWorkerRequirement(input, value.Input) {
			continue
		}
		input.Materials = value.Input.Materials
		input = value.Context(input)
		if value.Input.PlanRedo != nil {
			input = withRedoMaterial(input, value.Input.PlanRedo.Material)
		}
		if jsonValuesEqual(input, value.Input) {
			if prior, exists := refs[ref.ActionID]; exists && prior != ref {
				return nil, fmt.Errorf("issued action has multiple different materials for identical input")
			}
			refs[ref.ActionID] = ref
		}
	}
	if !write || len(refs) == len(inputs) {
		return refs, nil
	}
	// All worker inputs from this snapshot share its confirmed material.
	var confirmed []workflow.IntakeMaterial
	for _, input := range inputs {
		var err error
		confirmed, err = f.confirmedWorkerMaterials(s, input)
		if err != nil {
			return nil, err
		}
		break
	}
	for id, input := range inputs {
		if _, exists := refs[id]; exists {
			continue
		}
		input.Materials = confirmed
		ref, err := f.renderWorkerMaterial(s, input, readCatalog, write, materials)
		var unavailable *workflow.ConfigurationUnavailable
		if errors.As(err, &unavailable) {
			continue
		}
		if err != nil {
			return nil, err
		}
		refs[id] = ref
	}
	return refs, nil
}

// withRedoMaterial projects the previous proposal's material difference.
func withRedoMaterial(input workflow.WorkerInput, material []workflow.MaterialChange) workflow.WorkerInput {
	if input.PlanRedo == nil {
		return input
	}
	redo := *input.PlanRedo
	redo.Material = material
	input.PlanRedo = &redo
	return input
}

// redoMaterial compares the previous proposal invocation's frozen materials
// with the current confirmed materials.
func redoMaterial(originals map[workflow.WorkerMaterial]worker.Material, previous string, current []workflow.IntakeMaterial) ([]workflow.MaterialChange, error) {
	var before []workflow.IntakeMaterial
	found := false
	for ref, material := range originals {
		if ref.ActionID == previous {
			before, found = material.Input.Materials, true
		}
	}
	if !found {
		return nil, fmt.Errorf("previous review round %s has no original material", previous)
	}
	var changes []workflow.MaterialChange
	for _, material := range current {
		original := ""
		if i := slices.IndexFunc(before, func(prior workflow.IntakeMaterial) bool {
			return prior.Path == material.Path
		}); i >= 0 {
			original = before[i].Content
		}
		if hunks := requirement.TextDelta(original, material.Content); len(hunks) > 0 {
			changes = append(changes, workflow.MaterialChange{Path: material.Path, Hunks: hunks})
		}
	}
	for _, material := range before {
		if !slices.ContainsFunc(current, func(value workflow.IntakeMaterial) bool {
			return value.Path == material.Path
		}) {
			if hunks := requirement.TextDelta(material.Content, ""); len(hunks) > 0 {
				changes = append(changes, workflow.MaterialChange{Path: material.Path, Hunks: hunks})
			}
		}
	}
	return changes, nil
}

func (f *Application) workerMaterial(state *workflow.State, input workflow.WorkerInput) (workflow.WorkerMaterial, map[workflow.WorkerMaterial]worker.Material, error) {
	originals, err := f.originalWorkerMaterials()
	if err != nil {
		return workflow.WorkerMaterial{}, nil, err
	}
	ref, err := f.workerMaterialFrom(state, input, true, originals)
	return ref, originals, err
}

func (f *Application) workerMaterialFrom(state *workflow.State, input workflow.WorkerInput, write bool, originals map[workflow.WorkerMaterial]worker.Material) (workflow.WorkerMaterial, error) {
	confirmed, err := f.confirmedWorkerMaterials(state, input)
	if err != nil {
		return workflow.WorkerMaterial{}, err
	}
	input.Materials = confirmed
	readCatalog := workerCatalogSource(f.admission.Target, f.root, true)
	return f.renderWorkerMaterial(state, input, readCatalog, write, originals)
}

func (f *Application) renderWorkerMaterial(state *workflow.State, input workflow.WorkerInput, readCatalog func(bool) (prompts.PromptCatalog, error), write bool, originals map[workflow.WorkerMaterial]worker.Material) (workflow.WorkerMaterial, error) {
	input, err := f.workerSourceContext(input, state)
	if err != nil {
		return workflow.WorkerMaterial{}, err
	}
	isGate := input.Handler == definition.HandlerGate
	frozen, err := worker.FrozenRoleContext(&input, originals)
	if err != nil {
		return workflow.WorkerMaterial{}, err
	}
	var gate *prompts.PromptDefinition
	if isGate {
		gate, err = selectWorkerGate(state, input, originals, func() (prompts.PromptCatalog, error) { return readCatalog(false) })
		if err != nil {
			return workflow.WorkerMaterial{}, err
		}
	}
	var catalog prompts.PromptCatalog
	if frozen != nil {
		catalog = *frozen
	} else {
		catalog, err = readCatalog(true)
		if err != nil {
			return workflow.WorkerMaterial{}, err
		}
		if worker.NeedsRouteCandidates(input) {
			current, err := readCatalog(false)
			if err != nil {
				return workflow.WorkerMaterial{}, err
			}
			catalog.Gates = current.Gates
		}
		state.BindQACandidate(&input)
	}

	if input.PlanRedo != nil {
		changes, err := redoMaterial(originals, input.PlanRedo.DispatchID, input.Materials)
		if err != nil {
			return workflow.WorkerMaterial{}, err
		}
		input = withRedoMaterial(input, changes)
	}
	input, err = PopulateWorkerFiles(input, f.vcs)
	if err != nil {
		return workflow.WorkerMaterial{}, err
	}
	material, err := worker.Render(input, catalog, gate)
	if err != nil {
		return workflow.WorkerMaterial{}, err
	}
	body, err := worker.MarshalMaterial(material)
	if err != nil {
		return workflow.WorkerMaterial{}, err
	}
	body = append(body, '\n')
	digest := strings.TrimPrefix(definition.Digest(body), "sha256:")
	// Content identity allows carried work to read current confirmed context
	// without overwriting the input bytes of an already executing invocation.
	path := filepath.Join(f.stateDir, "materials", digest+".json")
	ref := workflow.WorkerMaterial{ActionID: input.Pending.ActionID, AttemptID: input.Pending.AttemptID, Path: path, Digest: "sha256:" + digest, ReadOnly: material.ReadOnly}
	if _, known := originals[ref]; !write || known {
		return ref, nil
	}
	existing, err := atomicfile.ReadFile(path)
	if err == nil {
		if !bytes.Equal(existing, body) {
			return workflow.WorkerMaterial{}, fmt.Errorf("worker material bytes differ from their content identity")
		}
	} else if !os.IsNotExist(err) {
		return workflow.WorkerMaterial{}, err
	} else if err := f.admission.write(func() error {
		return writeFileAtomic(path, body, 0600)
	}); err != nil {
		return workflow.WorkerMaterial{}, err
	}
	originals[ref] = material
	return ref, nil
}

func sameWorkerRequirement(input, original workflow.WorkerInput) bool {
	current, issued := input.RequirementDocument, original.RequirementDocument
	if current.Path != issued.Path || current.ContentDigest != issued.ContentDigest ||
		current.ContentDigest == "" && current.Content != issued.Content {
		return false
	}
	if input.Intake == nil || original.Intake == nil {
		return input.Intake == original.Intake
	}
	return slices.Equal(input.Intake.Artifacts, original.Intake.Artifacts)
}

func (f *Application) confirmedWorkerMaterials(state *workflow.State, input workflow.WorkerInput) ([]workflow.IntakeMaterial, error) {
	if input.Intake == nil {
		return nil, nil
	}
	development := state.DevelopmentMaterialPaths(input.Intake)
	var original []workflow.IntakeMaterial
	if len(development) != 0 {
		preview, err := f.retainedIntake(state, input.Intake)
		if err != nil {
			return nil, err
		}
		original = preview.Materials
	}
	var materials []workflow.IntakeMaterial
	for i, artifact := range input.Intake.Artifacts {
		if development[artifact.Path] {
			materials = append(materials, original[i])
			continue
		}
		data, err := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(artifact.Path)))
		if err != nil {
			return nil, err
		}
		if current := RequirementContentRevision(data); current != artifact.Revision {
			return nil, changedMaterialError(input.RunID, artifact, current)
		}
		materials = append(materials, workflow.IntakeMaterial{Path: artifact.Path, Content: strings.ReplaceAll(string(data), "\r\n", "\n"), Revision: artifact.Revision})
	}
	return materials, nil
}

// currentWorkerMaterial binds the current progress to the original role
// and the same confirmed requirement and attachment versions.
func (f *Application) currentWorkerMaterial(state *workflow.State, input workflow.WorkerInput, original worker.Material) (workflow.WorkerInput, error) {
	if sameWorkerRequirement(input, original.Input) {
		input.Materials = original.Input.Materials
	} else if input.Intake != nil {
		preview, err := f.retainedIntake(state, input.Intake)
		if err != nil {
			return input, err
		}
		if current := input.RequirementDocument; current.Path != input.Intake.RequirementSource || current.ContentDigest != "" && current.ContentDigest != preview.Revision {
			return input, fmt.Errorf("current worker requirement differs from its confirmed material")
		}
		input.Materials = preview.Materials
	}
	return original.Context(input), nil
}

// changedMaterialError reports confirmed material that already differs from
// its frozen revision, which stops every later issuance of the run.
func changedMaterialError(runID string, artifact workflow.IntakeArtifact, current string) error {
	return fmt.Errorf("FROZEN_MATERIAL_CHANGED: 确认材料 %s 与 run %s 冻结的版本不一致（冻结 %.12s，当前 %.12s），后续派发因此停止；把该文件恢复为冻结版本即可继续：Git 里已提交该版本时用 git restore -- \"%s\"，否则请用户恢复；%s", artifact.Path, runID, artifact.Revision, current, artifact.Path, workflow.RequirementChangePath)
}

func selectWorkerGate(state *workflow.State, input workflow.WorkerInput, materials map[workflow.WorkerMaterial]worker.Material, readCatalog func() (prompts.PromptCatalog, error)) (*prompts.PromptDefinition, error) {
	return worker.SelectGate(input, materials, func(ref workflow.WorkerMaterial) bool {
		attempt, exists := state.Attempts[ref.AttemptID]
		return exists && attempt.Material != nil && *attempt.Material == ref
	}, readCatalog)
}

// registerIntakeRequirement uses the same typed requirement admission as
// externally observed confirmations. It never confirms different file bytes.
func (f *Application) registerIntakeRequirement() error {
	snapshot, err := f.engine.Load()
	if err != nil {
		return err
	}
	s := snapshot.State
	if s.RequirementGuarantee == nil || s.Validation != nil || s.IntakeConfirmationReceipt == nil || s.RequirementBarrierActive() || s.ResetPending() {
		return nil
	}
	if _, aborted := s.AbortDecision(); aborted || s.Phase == workflow.PhaseTerminal || s.Phase == workflow.PhasePreparing {
		return nil
	}
	receipt := s.CurrentIntakeConfirmation()
	revision := s.RequirementRevision()
	return f.submitRequirementObservation(workflow.EventID("intake.requirement:"+revision), revision, receipt.RequirementSource)
}

// submitWorkerResult binds the source-verified native answer to its original
// execution before the common event transaction.
func (f *Application) submitWorkerResult(eventID workflow.EventID, material workflow.WorkerMaterial, directory string, source map[string]any, verifyNative func(string, string, map[string]any) (worker.ResultSource, error), observations ...workflow.ExecutionObservation) (workflow.Acceptance, Run, bool, error) {
	invocation, err := f.readNativeWorkerInvocation(directory)
	if err != nil {
		return workflow.Acceptance{}, Run{}, false, err
	}
	if *invocation.binding.WorkerMaterial != material {
		return workflow.Acceptance{}, Run{}, false, fmt.Errorf("native result differs from its original material reference")
	}
	evidence, err := verifyNative(invocation.provider, directory, source)
	if err != nil {
		return workflow.Acceptance{}, Run{}, false, err
	}
	if evidence.Identity == "" {
		return workflow.Acceptance{}, Run{}, false, fmt.Errorf("native result session proof is missing")
	}
	// Native source verification runs outside the business transaction, so take
	// the projection snapshot after it finishes.
	snapshot, err := f.currentOrTerminalState()
	if err != nil {
		return workflow.Acceptance{}, Run{}, false, err
	}
	if original, found := snapshot.State.WorkerSubmission(invocation.binding.Execution, evidence.Digest, evidence.SourceResult); found {
		event := workflow.Event{ID: eventID, Kind: workflow.KindWorkerResult, Result: &original.WorkerResultPayload}
		return f.submit(event, "", false, observations...)
	}
	input, current, err := f.workerContextFrom(snapshot.State, invocation)
	if err != nil {
		return workflow.Acceptance{}, Run{}, false, err
	}
	if current && worker.SubmissionSource(input) != evidence.SourceResult {
		return workflow.Acceptance{}, Run{}, false, fmt.Errorf("native submission does not follow the current accepted result")
	}
	readOnly, err := worker.ReadOnly(input)
	if err != nil {
		return workflow.Acceptance{}, Run{}, false, err
	}
	var paths []string
	if !readOnly {
		facts, err := json.Marshal(source["effects"])
		if err != nil {
			return workflow.Acceptance{}, Run{}, false, err
		}
		var captured struct {
			Paths []string `json:"paths"`
		}
		if err := json.Unmarshal(facts, &captured); err != nil {
			return workflow.Acceptance{}, Run{}, false, err
		}
		paths = captured.Paths
	}
	event, err := worker.DecodeResultWithFacts(input, eventID, evidence.Answer, evidence.Digest, paths, evidence.LocationFacts)
	if err != nil && (event.Result == nil || event.Result.InvalidReason == "") {
		event, err = worker.InvalidResult(input, eventID, evidence.Digest, err.Error())
		if err != nil {
			return workflow.Acceptance{}, Run{}, false, err
		}
	}
	// The verified original material retains the run/action/attempt binding.
	// Submit alone owns current, terminal, duplicate and obsolete-result admission.
	// The native session proof identifies this exact physical execution.
	event.Result.Execution = invocation.binding.Execution
	event.Result.SourceResult = evidence.SourceResult
	event.Result.TurnID = evidence.TurnID
	return f.submit(event, "", false, observations...)
}

// checkSubmission applies the rules that later admit this result to its live
// submission. It runs inside the write window and changes no run state.
func (f *Application) checkSubmission(state *workflow.State, execution workflow.ExecutionRef, input workflow.WorkerInput, body []byte, facts []worker.LocationFact) ([]string, error) {
	readOnly, err := worker.ReadOnly(input)
	if err != nil {
		return nil, err
	}
	var paths []string
	if !readOnly {
		changed, err := f.changedWorkerPaths(state, input)
		if err != nil {
			return nil, err
		}
		paths = append([]string{}, changed...)
	}
	result, err := worker.DecodeSubmission(input, body, paths, facts)
	if err != nil {
		return nil, worker.SubmissionRejection{Reason: err.Error()}
	}
	result.Execution = execution
	err = f.engine.CheckResult(result)
	var rejected *workflow.RejectedError
	if errors.As(err, &rejected) && (rejected.Code == workflow.CodeReviewEvidenceRejected || rejected.Code == workflow.CodeValidationEvidenceRejected) {
		return nil, worker.SubmissionRejection{Reason: rejected.Detail}
	}
	return paths, err
}

func (f *Application) originalWorkerMaterials() (map[workflow.WorkerMaterial]worker.Material, error) {
	materials := map[workflow.WorkerMaterial]worker.Material{}
	if err := f.visitOriginalWorkerMaterials(func(ref workflow.WorkerMaterial, value worker.Material, _ []byte) error {
		materials[ref] = value
		return nil
	}); err != nil {
		return nil, err
	}
	return materials, nil
}

func (f *Application) visitOriginalWorkerMaterials(visit func(workflow.WorkerMaterial, worker.Material, []byte) error) error {
	entries, err := os.ReadDir(filepath.Join(f.stateDir, "materials"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		path := filepath.Join(f.stateDir, "materials", entry.Name())
		digest := "sha256:" + strings.TrimSuffix(entry.Name(), ".json")
		value, body, err := worker.ReadMaterialFile(path, digest)
		if err != nil {
			return err
		}
		ref := workflow.WorkerMaterial{ActionID: value.Input.Pending.ActionID, AttemptID: value.Input.Pending.AttemptID, Path: path, Digest: digest, ReadOnly: value.ReadOnly}
		if err := visit(ref, value, body); err != nil {
			return err
		}
	}
	return nil
}

// PopulateWorkerFiles reads native immutable change facts at the material I/O
// boundary. Render consumes the same payload during normal work and replay.
func PopulateWorkerFiles(input workflow.WorkerInput, native *vcs.Provider) (workflow.WorkerInput, error) {
	if input.Validation == nil || input.ImplementationBase == "" {
		return input, nil
	}
	v := input.Validation
	allowed := input.Handler == definition.HandlerDevelopmentBatch || input.Handler == definition.HandlerRepair || input.Handler == definition.HandlerMergeResolve || input.Handler == definition.HandlerGate || (input.Handler == definition.HandlerQADesign || input.Handler == definition.HandlerQAReview) && v.Manifest.Binding.ReviewKind == qa.ReviewWhitebox
	if !allowed {
		return input, nil
	}
	base, head := input.ImplementationBase, v.Binding.Candidate
	if v.Workspace != nil && v.Workspace.Source != "" {
		head = v.Workspace.Source
		if (input.Handler == definition.HandlerDevelopmentBatch || input.Handler == definition.HandlerRepair) && v.Workspace.Identity != "" {
			head = v.Workspace.Identity
		}
	}
	if input.Handler == definition.HandlerQAReview && v.ReviewArtifact != nil {
		head = v.ReviewArtifact.Identity
	}
	if input.Handler == definition.HandlerGate && v.Gate != nil {
		base, head = v.Gate.BaseSnapshot, v.Gate.Candidate.Identity
	}
	if head == "" {
		return input, nil
	}
	changes, err := native.Changes(base, head)
	if err != nil {
		return input, err
	}
	input.ImplementationChanges = changes
	return input, nil
}

func installProvider(provider string) string {
	if descriptor, err := host.Lookup(provider); err == nil {
		return descriptor.InstallName
	}
	return provider
}

func materialWorkspace(root string, input workflow.WorkerInput) string {
	if input.Validation != nil && input.Validation.Workspace != nil {
		return input.Validation.Workspace.Path
	}
	return root
}

func (f *Application) SubmitWorkerResult(eventID workflow.EventID, material workflow.WorkerMaterial, directory string, source map[string]any, verifyNative func(string, string, map[string]any) (worker.ResultSource, error)) (workflow.Acceptance, Run, error) {
	accepted, run, changed, err := f.submitWorkerResult(eventID, material, directory, source, verifyNative)
	if err != nil || !changed {
		return accepted, run, err
	}
	result, err := f.AdmitAndAdvance(context.Background(), Session{ObserveOnly: true})
	return accepted, result.Run, err
}
