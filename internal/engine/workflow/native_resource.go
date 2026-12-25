package workflow

import (
	"cmp"
	"encoding/json"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/vcs"
)

// NativeResource is the finite registry for this run's native worktrees and refs.
// Projections may retire a role while its resource remains owed to cleanup.
const (
	resourceCleaned = "CLEANED"
	resourceReady   = "READY"
	resourcePlanned = "PLANNED"
)

type NativeResource struct {
	Borrowed     bool                `json:"borrowed,omitempty"`
	ID           string              `json:"id"`
	Handle       vcs.WorkspaceHandle `json:"handle,omitempty"`
	Owner        string              `json:"owner"`
	Role         string              `json:"role"`
	Path         string              `json:"path"`
	Ref          string              `json:"ref"`
	Source       string              `json:"source"`
	SourceDigest string              `json:"sourceDigest,omitempty"`
	Identity     string              `json:"identity,omitempty"`
	Status       string              `json:"status"`
}
type WorkspaceParameters struct {
	Task                *TaskKey       `json:"task,omitempty"`
	RequirementRevision string         `json:"requirementRevision"`
	Generation          uint64         `json:"generation"`
	RouteScope          string         `json:"routeScope"`
	Resource            NativeResource `json:"resource"`
	// Start is the accepted candidate a READY development workspace takes
	// before its next unit when that candidate was frozen in another workspace.
	Start string `json:"start,omitempty"`
	// Superseded names the superseded writer whose edits are kept at its
	// Location before the workspace takes Start.
	Superseded *SupersededEdits `json:"superseded,omitempty"`
}
type WorkspaceEvidence struct {
	InputOwnership   map[string]bool  `json:"inputOwnership,omitempty"`
	ParametersDigest string           `json:"parametersDigest"`
	Resource         NativeResource   `json:"resource"`
	Digest           string           `json:"digest"`
	SourceDigest     string           `json:"sourceDigest,omitempty"`
	Superseded       *SupersededEdits `json:"superseded,omitempty"`
}

// SupersededEdits are the edits a superseded writer left in the shared
// development workspace, kept for its replacement to consult. Location is a
// run-owned Git ref over a snapshot commit (Identity), or for other VCSs a
// run-owned directory holding the changed files and their change list.
type SupersededEdits struct {
	ActionID string       `json:"actionId"`
	Location string       `json:"location"`
	Identity string       `json:"identity,omitempty"`
	Base     string       `json:"base,omitempty"`
	Changes  []vcs.Change `json:"changes,omitempty"`
}
type CleanupParameters struct {
	Resources  []NativeResource   `json:"resources"`
	Checkpoint *CheckpointCleanup `json:"checkpoint,omitempty"`
	// Superseded are the kept edits of superseded writers, released with the run.
	Superseded []SupersededEdits `json:"superseded,omitempty"`
}

// CheckpointCleanup carries the delivered master authority in the child's
// original cleanup intent; the frozen slice receipt remains unchanged.
type CheckpointCleanup struct {
	MasterRunID   string                    `json:"masterRunId"`
	Promotion     CandidatePromotionReceipt `json:"promotion"`
	ReceiptDigest string                    `json:"receiptDigest"`
}
type WorkspaceCleanupReceipt struct {
	ParametersDigest string           `json:"parametersDigest"`
	Resources        []NativeResource `json:"resources"`
}

// ResourceObservation binds a withdrawal to the original native root,
// ref and actual prefix; it records no completion or cancellation receipt.
type ResourceObservation struct {
	Merge            *IntegrationEvidence  `json:"merge,omitempty"`
	ParametersDigest string                `json:"parametersDigest"`
	Resource         NativeResource        `json:"resource"`
	CheckUnclaimed   bool                  `json:"checkUnclaimed,omitempty"`
	WorktreeExists   bool                  `json:"worktreeExists"`
	RefIdentity      string                `json:"refIdentity"`
	Prefix           *PromotionObservation `json:"prefix,omitempty"`
}

func (s *State) validateResourceObservation(intent HostActionIntent, o ResourceObservation) error {
	if intent.Adapter == nil || o.ParametersDigest != intent.PayloadDigest || o.Resource.Owner != s.RunID {
		return validationError("withdrawal requires its original registered resource")
	}
	refPrefix := o.Resource.Source
	switch intent.Adapter.Operation {
	case "op.workspace":
		p, err := adapterParams[WorkspaceParameters](intent, "op.workspace")
		if err != nil || p.Resource != o.Resource || !SameWorkspaceInput(s.NativeResources[o.Resource.ID], p.Resource) {
			return validationError("workspace withdrawal differs from original inputs")
		}
	case "op.check":
		p, err := checkParameters(intent)
		if err != nil || p.WorkspaceID != o.Resource.ID || s.NativeResources[o.Resource.ID] != o.Resource {
			return validationError("check withdrawal differs from its original resource")
		}
	case "op.candidate":
		p, err := candidateParameters(intent)
		if err != nil || p.Promotion != nil || p.WorkspaceID != o.Resource.ID || s.NativeResources[o.Resource.ID] != o.Resource {
			return validationError("candidate withdrawal differs from original inputs")
		}
		if p.Integration != nil && o.WorktreeExists && (o.Merge == nil || o.Merge.Incoming != p.Integration.Incoming || o.Merge.Prefix != p.Base || o.Merge.MergeHead != "" && o.Merge.MergeHead != p.Integration.Incoming) {
			return validationError("integration withdrawal differs from the original native prefix")
		}

		if p.Integration != nil {
			refPrefix = p.Base
		}
	default:
		return validationError("resource withdrawal is not a workspace or candidate")
	}
	if o.WorktreeExists != (o.Prefix != nil) || o.Prefix != nil && (o.Prefix.Head == "" || o.Prefix.Tree == "" || o.Prefix.IndexTree == "" && o.Prefix.PendingFingerprint == "" && o.Merge == nil) {
		return validationError("resource withdrawal has no exact observed prefix")
	}
	if o.RefIdentity != "" && o.RefIdentity != o.Resource.Source && o.RefIdentity != refPrefix && (o.Prefix == nil || o.RefIdentity != o.Prefix.Head) {
		return validationError("resource ref conflicts with its original source or prefix")
	}
	return nil
}

func resourceID(role, source, scope string) string {
	return strings.TrimPrefix(digestOfCanonical(struct{ Role, Source, Scope string }{role, source, scope}), "sha256:")
}

func (s *State) resource(role, source, scope string) NativeResource {
	return s.resourceAt(resourceID(role, source, scope), role, source)
}

// Serial units and repairs share one editing workspace across requirement
// and plan revisions. Borrowed roots are never owned by resource cleanup.
// Dispatch bindings retain each unit's exact start.
func (s *State) developmentResource(source string) NativeResource {
	id := resourceID("development", "", "")
	if existing, ok := s.NativeResources[id]; ok && existing.Status != resourceCleaned && !s.ResourceCleanupPending(id) {
		return existing
	}
	r := s.resourceAt(id, "development", source)
	if s.SliceChild == nil && !s.mergeMaster() {
		r.Path, r.Ref, r.Handle, r.Borrowed = s.NativeRoot, "", vcs.WorkspaceHandle{}, true
	}
	return r
}

// isolationRoot holds run-owned native material outside the user's workspace.
// Slice children share the project's isolation directory with their master.
func (s *State) isolationRoot() string {
	if s.SliceChild != nil {
		for parent := s.NativeRoot; parent != filepath.Dir(parent); parent = filepath.Dir(parent) {
			if filepath.Base(parent) == "qa-isolation" && filepath.Base(filepath.Dir(parent)) == ".gates" {
				return parent
			}
		}
	}
	return filepath.Join(s.NativeRoot, ".gates", "qa-isolation")
}

func (s *State) resourceAt(id, role, source string) NativeResource {
	path := s.NativeResources[id].Path
	if s.NativeResources[id].Borrowed {
		path = ""
	}
	if path == "" {
		path = filepath.Join(s.isolationRoot(), definition.DirectoryName(s.RunID, id))
	}
	resource := NativeResource{ID: id, Owner: s.RunID, Role: role, Path: path, Ref: vcs.ResourceRef(s.RunID, id), Source: source, Status: resourcePlanned}
	if s.NativeVCS() != "git" {
		resource.Ref = ""
		resource.Handle = vcs.PlanWorkspace(s.NativeVCS(), source, s.RunID, id)
	}
	return resource
}
func (s *State) qaDesignResource(mode qa.ReviewKind) NativeResource {
	if s.Validation != nil {
		if set := s.Validation.Sets[mode]; set != nil {
			for _, binding := range s.DispatchBindings {
				if binding.Task == set.DesignTask && s.resourceUsable(binding.WorkspaceID) {
					return s.NativeResources[binding.WorkspaceID]
				}
			}
		}
	}
	return NativeResource{}
}

// issuedResource is the usable workspace a current or carried dispatch of the
// task is bound to.
func (s *State) issuedResource(key TaskKey, cd *definition.CompiledDefinition) (NativeResource, bool) {
	for _, b := range s.DispatchBindings {
		if b.Task == key && (b.Generation == s.Validation.Generation && b.RequirementRevision == s.Validation.RequirementRevision || s.prewaveCarryAuthorized(b.Task, cd)) && b.WorkspaceID != "" && s.resourceUsable(b.WorkspaceID) {
			return s.NativeResources[b.WorkspaceID], true
		}
	}
	return NativeResource{}, false
}

// openWhiteboxDesign is the whitebox design the run owes next: the issued
// design that still stands, else the one to issue.
func (s *State) openWhiteboxDesign(cd *definition.CompiledDefinition) TaskKey {
	return s.validationRequiredTask(pipelineTask(cd, definition.HandlerQADesign, s.nextDesignScope(qa.ReviewWhitebox, cd)), s.currentValidationWave(), cd)
}

// whiteboxAuthoringEstablished reports whether the open whitebox design has
// its authoring workspace: the design already runs in the workspace it was
// issued on, or one is prepared on the current development snapshot.
func (s *State) whiteboxAuthoringEstablished(cd *definition.CompiledDefinition) bool {
	if s.Validation == nil {
		return false
	}
	if _, issued := s.issuedResource(s.openWhiteboxDesign(cd), cd); issued {
		return true
	}
	snapshot := s.DevelopmentSnapshot()
	return slices.ContainsFunc(s.candidateHistory(candidateStageAuthoring), func(step acceptedCandidateReceipt) bool {
		p := step.parameters
		return p.Base == snapshot && (p.WorkspaceID == "" || s.resourceUsable(p.WorkspaceID))
	})
}

// authoringBase is the development source that whitebox freezes and reviews in
// an authoring workspace are based on. A run without native workspaces authors
// on the development snapshot itself.
func (s *State) authoringBase(workspace NativeResource) string {
	if s.NativeRoot == "" {
		return s.DevelopmentSnapshot()
	}
	return workspace.Source
}

func (s *State) taskResource(key TaskKey, cd *definition.CompiledDefinition) NativeResource {
	if s.NativeRoot == "" || s.Validation == nil {
		return NativeResource{}
	}
	if issued, ok := s.issuedResource(key, cd); ok {
		return issued
	}
	role := s.validationRole(key, cd)
	source := s.BaseSnapshot
	scope := s.Validation.RequirementRevision
	switch role {
	case definition.HandlerDevelopmentBatch:
		if s.mergeMaster() {
			return s.integrationResource()
		}
		source = s.developmentStart()
		if source == "" {
			return NativeResource{}
		}
		return s.developmentResource(source)
	case definition.HandlerMergeResolve:
		if intent, ok := s.HostIntent(key.Scope); ok {
			if p, err := candidateParameters(intent); err == nil {
				return s.NativeResources[p.WorkspaceID]
			}
		}
		return NativeResource{}
	case definition.HandlerRepairVerify:
		if context, ok := s.repairComparisonContext(key, cd); ok {
			return context.resource
		}
		return NativeResource{}
	case definition.HandlerRepair:
		role = "development"
		if work := s.repairMember(key); work != nil {
			source = s.repairStart(*work)
			// Members of a split repair are parallel lanes assembled afterwards.
			if plan.SerialRepairPlan(work.plan) && source != "" {
				return s.developmentResource(source)
			}
			scope = work.wave.ID + ":" + key.String()
		}
	case definition.HandlerQADesign:
		if s.validationMode(key) == qa.ReviewMerge {
			source = s.AcceptedNativeSnapshot()
		}
		if s.validationMode(key) == qa.ReviewWhitebox {
			role = "whitebox-authoring"
			source = s.DevelopmentSnapshot()
			if resource := s.qaDesignResource(qa.ReviewWhitebox); resource.Source == source && s.resourceUsable(resource.ID) {
				return resource
			}
			scope = key.Scope + ":" + strconv.FormatUint(s.Validation.Generation, 10)
		} else {
			scope += ":" + strconv.FormatUint(s.Validation.Generation, 10)
			role = strings.ToLower(string(s.validationMode(key))) + "-design"
		}
	case definition.HandlerQAReview:
		set := s.Validation.Sets[s.validationMode(key)]
		if set == nil {
			return NativeResource{}
		}
		// Trials run in a copy that neither authoring nor execution uses.
		design := s.taskResource(set.DesignTask, cd)
		if design.ID == "" {
			return NativeResource{}
		}
		source = cmp.Or(set.Candidate, design.Source)
		scope += ":" + strconv.FormatUint(s.Validation.Generation, 10)
		role = strings.ToLower(string(s.validationMode(key))) + "-review"
	case definition.HandlerValidationObservation:
		if input := s.validationObservationInput(); input != nil {
			ids := []string{}
			for id, r := range s.NativeResources {
				if r.Role == "candidate" && r.Identity == input.Candidate.Identity && r.Status == resourceReady && s.resourceUsable(id) {
					ids = append(ids, id)
				}
			}
			slices.Sort(ids)
			if len(ids) > 0 {
				return s.NativeResources[ids[0]]
			}
			source = input.Candidate.Identity
			scope = input.WaveID
			role = "candidate"
		} else {
			return NativeResource{}
		}
	case definition.HandlerQAExecution, definition.HandlerGate:
		if _, target := s.repairGateTarget(key); target != nil {
			if binding, ok := s.repairGateBinding(key, s.repairWork()); ok {
				source, scope, role = binding.Candidate, key.String(), "gate"
				break
			}
		}
		wave := s.currentValidationWave()
		if wave == nil {
			return NativeResource{}
		}
		source = wave.Candidate.Identity
		scope = wave.ID
		if role == definition.HandlerQAExecution {
			role = strings.ToLower(string(s.validationMode(key))) + "-execution"
		} else {
			role = "gate"
		}
	default:
		return NativeResource{}
	}
	if source == "" {
		return NativeResource{}
	}
	resource := s.resource(role, source, scope)
	if existing, ok := s.NativeResources[resource.ID]; ok && existing.Status != resourceCleaned && !s.ResourceCleanupPending(resource.ID) {
		return existing
	}
	return resource
}

// developmentStart is the accepted delivery a plan batch starts from: the
// content of the delivered batches, else the admitted delivery.
func (s *State) developmentStart() string {
	if s.Validation.Candidate != nil {
		return s.Validation.Candidate.Identity
	}
	if snapshot := s.DevelopmentSnapshot(); snapshot != "" {
		return snapshot
	}
	return cmp.Or(s.deliveredCandidate().Identity, s.acceptedDeliverySnapshot())
}

// deliveredCandidate is the content the delivered batches stand at, with every
// completed repair: the frozen source of the latest accepted delivery batch that
// no accepted wave holds yet, else the latest accepted wave. A spike delivers
// nothing.
func (s *State) deliveredCandidate() qa.ValidationCandidate {
	var delivered qa.ValidationCandidate
	held := map[TaskKey]bool{}
	for _, wave := range s.acceptedWaves() {
		delivered = wave.Candidate
		for _, task := range wave.SourceTasks {
			held[task] = true
		}
	}
	latest := uint64(0)
	for action, r := range s.Results {
		issued := s.DispatchIssueRevisions[action]
		if issued <= latest || !s.editResultCurrent(r) || held[r.Validation.Binding.Task] {
			continue
		}
		if batch, planned := s.plannedBatchSource(r.Validation.Binding.Task); planned && !batch.Spike {
			if source, passed := s.developmentChecksPassed(r); passed {
				delivered, latest = qa.ValidationCandidate{Identity: source.Identity, Digest: source.Digest}, issued
			}
		}
	}
	return delivered
}

// acceptedWaves are the waves whose content stands: the work delivered last in
// it is not ordered again. A delivery that is carried keeps everything it was
// built on.
func (s *State) acceptedWaves() []*ValidationWave {
	issued := func(task TaskKey) uint64 { return s.DispatchIssueRevisions["act:"+task.String()] }
	var waves []*ValidationWave
	for i := range s.Validation.Waves {
		wave := &s.Validation.Waves[i]
		if len(wave.SourceTasks) != 0 {
			last := slices.MaxFunc(wave.SourceTasks, func(a, b TaskKey) int { return cmp.Compare(issued(a), issued(b)) })
			if s.deliveryReplaced(last) {
				continue
			}
		}
		waves = append(waves, wave)
	}
	return waves
}

// deliveryReplaced reports a delivery ordered again. The repair of a batch gate
// belongs to its batches and leaves with them.
func (s *State) deliveryReplaced(task TaskKey) bool {
	if task.Step == definition.DevelopmentRepairStep {
		binding, _ := s.repairIssue(task)
		if wave := s.validationWave(binding.WaveID); developmentGateWave(wave) && !slices.ContainsFunc(wave.CheckpointTasks, func(batch TaskKey) bool { return !s.workReplaced(batch) }) {
			return true
		}
	}
	return s.workReplaced(task)
}

func (s *State) repairStart(work repairWork) string {
	source := work.wave.Candidate.Identity
	if work.previous != nil {
		if _, prior, ok := s.repairSource(work.previous.Validation.Binding.Task); ok {
			source = prior.Identity
		}
	}
	if len(s.repairMembers(work.wave)) == 1 && s.requirementRevisionForTask(work.task) != "" {
		source = cmp.Or(s.DevelopmentSnapshot(), source)
	}
	if plan.SerialRepairPlan(work.plan) {
		resource := s.developmentResource("")
		for _, member := range s.repairMembers(work.wave) {
			if result := s.developmentResultRecord(member.task); result != nil && result.Validation.Binding.WorkspaceID == resource.ID {
				if _, _, frozen := s.repairSource(member.task); frozen {
					return resource.Identity
				}
			}
		}
	}
	return source
}

// unitStart is the start of a development unit not yet bound to a workspace.
func (s *State) unitStart(key TaskKey, cd *definition.CompiledDefinition) string {
	if issued, _ := s.issuedBinding(key); issued.WorkspaceID != "" {
		return ""
	}
	switch s.validationRole(key, cd) {
	case definition.HandlerDevelopmentBatch:
		if _, p, b, ok := s.developmentBatch(key, cd); ok {
			allowed, _ := s.planCheckpoint(cd, p)
			if !slices.Contains(allowed, key) || !s.developmentDependenciesReady(p, b, cd) {
				return ""
			}
		}
		return s.developmentStart()
	case definition.HandlerRepair:
		if work := s.repairMember(key); work != nil && plan.SerialRepairPlan(work.plan) && s.repairReady(work) {
			return s.repairStart(*work)
		}
	}
	return ""
}

// workspaceStart is the candidate a READY development workspace must take
// before its next unbound unit. The workspace's latest preparation must hold
// the unit's bound requirement and follow any superseded writer; a start
// also removes non-delivery spike edits.
func (s *State) workspaceStart(w NativeResource, start, requirementRevision string) string {
	if w.Role != "development" || w.Status != resourceReady || start == "" {
		return ""
	}
	if done := s.workspacePreparations(w.ID); len(done) != 0 {
		latest := done[len(done)-1]
		held := start == w.Identity || latest.parameters.Start == start && latest.evidence.Resource.Identity == w.Identity
		if held && latest.intent.Revision > s.DispatchIssueRevisions[s.abandonedWriter(w.ID)] && latest.parameters.RequirementRevision == requirementRevision {
			return ""
		}
	}
	return start
}

type workspacePreparation struct {
	intent     HostActionIntent
	parameters WorkspaceParameters
	evidence   WorkspaceEvidence
}

// workspacePreparations are the completed preparations of a workspace, oldest
// first.
func (s *State) workspacePreparations(workspace string) []workspacePreparation {
	var done []workspacePreparation
	for action, receipt := range s.HostActionReceipts {
		if receipt.AdapterOperation != "op.workspace" || receipt.Status != HostActionStatusExecuted {
			continue
		}
		intent, _ := s.HostIntent(action)
		if adapterParam[string](intent, "resource", "id") != workspace {
			continue
		}
		p, err := adapterParams[WorkspaceParameters](intent, "op.workspace")
		var v WorkspaceEvidence
		if err == nil && decodeAdapterValues(receipt, &v) == nil {
			done = append(done, workspacePreparation{intent, p, v})
		}
	}
	slices.SortFunc(done, func(a, b workspacePreparation) int { return cmp.Compare(a.intent.Revision, b.intent.Revision) })
	return done
}

// abandonedWriter is the workspace's latest writer when that execution was
// superseded; its edits are kept apart from the next unit start.
func (s *State) abandonedWriter(workspace string) string {
	latest := ""
	for action, b := range s.DispatchBindings {
		if b.WorkspaceID == workspace && (latest == "" || s.DispatchIssueRevisions[action] > s.DispatchIssueRevisions[latest]) {
			latest = action
		}
	}
	if _, abandoned := s.ObsoleteActions[latest]; !abandoned {
		return ""
	}
	return latest
}

// supersededLocation is where a superseded writer's edits are kept.
func (s *State) supersededLocation(action string) string {
	if s.NativeVCS() == "git" {
		return vcs.ResourceRef(s.RunID, "superseded-"+strings.TrimPrefix(digestOfCanonical(struct{ Owner, Action string }{s.RunID, action}), "sha256:"))
	}
	return filepath.Join(s.isolationRoot(), definition.DirectoryName(s.RunID, action))
}

// supersededEdits are the kept edits of the writer a replacement unit redoes.
func (s *State) supersededEdits(task TaskKey) *SupersededEdits {
	for _, o := range s.ObsoleteActions {
		if o.Superseded != nil && o.ReplacedBy == "act:"+task.String() {
			return o.Superseded
		}
	}
	return nil
}

// retainedDelivery lists the files of the latest replaced delivery of a batch
// that stays in the content. Deliveries stack in the order they were issued: a
// replaced one stays under a standing delivery issued after it and before it was
// ordered again, and leaves with the rest otherwise.
func (s *State) retainedDelivery(task TaskKey) []string {
	var paths []string
	for _, entry := range s.workAuthorizations() {
		for _, choice := range entry.WorkDecisions {
			replaced := choice.Work.Task
			if choice.Disposition != RequirementWorkRedo || s.sourceValidationTask(replaced) != s.sourceValidationTask(task) || !s.deliveredBetween(s.DispatchIssueRevisions["act:"+replaced.String()], entry.StateRevision) {
				continue
			}
			frozen := s.candidateHistory(candidateStageCheckSource)
			if latest := slices.IndexFunc(frozen, func(source acceptedCandidateReceipt) bool {
				return slices.Contains(source.parameters.SourceTasks, replaced)
			}); latest >= 0 {
				paths = slices.DeleteFunc(slices.Clone(frozen[latest].parameters.Paths), func(path string) bool { return path == s.RequirementArtifactPath() })
			}
		}
	}
	return paths
}

// deliveredBetween reports a standing batch or repair issued between two state
// revisions.
func (s *State) deliveredBetween(after, before uint64) bool {
	for action, r := range s.Results {
		issued := s.DispatchIssueRevisions[action]
		if issued <= after || issued >= before || !s.editResultCurrent(r) || s.deliveryReplaced(r.Validation.Binding.Task) {
			continue
		}
		task := r.Validation.Binding.Task
		if batch, planned := s.plannedBatchSource(task); planned && !batch.Spike || task.Step == definition.DevelopmentRepairStep {
			return true
		}
	}
	return false
}

// A shared development workspace admits one unit until its edits are frozen.
func (s *State) developmentWorkspaceOccupied(r NativeResource, key TaskKey, cd *definition.CompiledDefinition) bool {
	if r.Role != "development" {
		return false
	}
	waitGates := s.validationRole(key, cd) != definition.HandlerRepair
	for action, b := range s.DispatchBindings {
		if b.WorkspaceID == r.ID && b.Task != key {
			if s.developmentUnsettled(action, b, cd) {
				return true
			}
			if !waitGates || !s.editResultCurrent(s.Results[action]) {
				continue
			}
			if s.validationRole(b.Task, cd) == definition.HandlerRepair {
				if work := s.repairMember(b.Task); work != nil && !s.repairCompleted(work.wave, cd) {
					return true
				}
			} else if !s.developmentGatesComplete(b.Task) {
				return true
			}
		}
	}
	return false
}

// developmentUnsettled reports a unit whose edits are not yet frozen.
func (s *State) developmentUnsettled(action string, b WorkBinding, cd *definition.CompiledDefinition) bool {
	// A superseded writer still holds the workspace until its execution stops.
	if _, pending := s.PendingActions()[action]; pending {
		return true
	}
	if _, obsolete := s.ObsoleteActions[action]; obsolete {
		return false
	}
	if attempt, ok := s.EndedAttempts()[b.Task]; ok && attempt.AwaitingResult && attempt.ActionID == action {
		return true
	}
	r, ok := s.Results[action]
	if !ok || !s.editResultCurrent(r) {
		return false
	}
	if s.validationRole(b.Task, cd) == definition.HandlerRepair {
		_, _, frozen := s.repairSource(b.Task)
		return !frozen
	}
	_, frozen := s.editSourceProof(action)
	return !frozen && len(s.editChecks(r)) > 0
}

func (s *State) workspaceReady(key TaskKey, cd *definition.CompiledDefinition) bool {
	if s.NativeRoot == "" {
		return true
	}
	r := s.taskResource(key, cd)
	return s.workspaceEstablished(key, r, cd) && !s.developmentWorkspaceOccupied(r, key, cd)
}

func (s *State) workspaceEstablished(key TaskKey, r NativeResource, cd *definition.CompiledDefinition) bool {
	return s.resourceUsable(r.ID) && r.Status == resourceReady && s.workspaceStart(r, s.unitStart(key, cd), s.validationBinding(key, cd).RequirementRevision) == ""
}
func (s *State) candidateResource(p CandidateParameters, cd *definition.CompiledDefinition) NativeResource {
	if p.Stage == "CHECK_SOURCE" {
		return s.NativeResources[p.WorkspaceID]
	}
	switch p.Stage {
	case "MERGE_START", "MERGE_FINISH":
		if p.Integration.RepairTask != nil {
			if p.Integration.TargetTask != nil {
				return s.taskResource(*p.Integration.TargetTask, cd)
			}
			if member := s.repairMember(*p.Integration.RepairTask); member != nil {
				return s.repairAssemblyResource(member.wave)
			}
		}
		return s.integrationResource()
	case "DEVELOPMENT":
		if !s.FlowNodeEnabled("development") && len(p.SourceTasks) == 0 {
			return s.resource("candidate", p.Base, candidateCorrelation(p)+":"+strconv.FormatUint(s.Validation.Generation, 10))
		}
		if p.RepairTask != nil {
			return s.taskResource(*p.RepairTask, cd)
		}
		if s.mergeMaster() {
			return s.integrationResource()
		}
		for _, work := range s.repairWork() {
			if slices.Contains(p.SourceTasks, work.task) {
				if len(s.repairMembers(work.wave)) == 1 {
					return s.taskResource(work.task, cd)
				}
				return s.repairAssemblyResource(work.wave)
			}
		}
		var chosen NativeResource
		var latest uint64
		for _, task := range p.SourceTasks {
			if result := s.developmentResultRecord(task); result != nil {
				issued := s.DispatchIssueRevisions[result.ActionID]
				if issued >= latest {
					latest = issued
					chosen = s.NativeResources[result.Validation.Binding.WorkspaceID]
				}
			}
		}
		return chosen
	case "AUTHORING":
		return s.taskResource(s.openWhiteboxDesign(cd), cd)
	case "QA_ARTIFACT":
		return s.taskResource(p.DesignTasks[qa.ReviewWhitebox], cd)
	case "REVIEW_READY":
		for _, intent := range s.PendingHostActions {
			original, err := candidateParameters(intent)
			if err == nil && candidateCorrelation(original) == candidateCorrelation(p) && s.candidateContextCurrent(original) && s.resourceUsable(original.WorkspaceID) {
				return s.NativeResources[original.WorkspaceID]
			}
		}
		return s.resource("candidate", p.Base, candidateCorrelation(p)+":"+strconv.FormatUint(s.Validation.Generation, 10))
	}
	return NativeResource{}
}
func (e *Engine) ensureWorkspace(s *State, r NativeResource, nextRevision uint64, tasks ...TaskKey) (bool, error) {
	if r.ID == "" || s.NativeResources[r.ID].Status == resourceCleaned && r.Role != "development" || s.ResourceCleanupPending(r.ID) {
		return false, nil
	}
	params := WorkspaceParameters{Resource: r, RequirementRevision: s.Validation.RequirementRevision, Generation: s.Validation.Generation, RouteScope: s.validationRouteDigest(s.RouteConfirmed)}
	if len(tasks) != 0 {
		task := tasks[0]
		params.Task = &task
		binding := s.validationBinding(task, e.cfg.Definition)
		params.RequirementRevision, params.Generation = binding.RequirementRevision, binding.Generation
		params.Start = s.workspaceStart(r, s.unitStart(task, e.cfg.Definition), binding.RequirementRevision)
		if action := s.abandonedWriter(r.ID); params.Start != "" && action != "" {
			params.Superseded = &SupersededEdits{ActionID: action, Location: s.supersededLocation(action)}
		}
	}
	if existing, ok := s.NativeResources[r.ID]; ok && existing.Status == resourceReady && params.Start == "" {
		return false, nil
	}
	for _, intent := range s.PendingHostActions {
		if intent.Adapter != nil && intent.Adapter.Operation == "op.workspace" && s.candidateInputsCurrent(intent, e.cfg.Definition, nil) {
			original, err := adapterParams[WorkspaceParameters](intent, "op.workspace")
			if err != nil {
				return false, err
			}
			if original.Resource.ID == r.ID {
				return false, nil
			}
		}
	}
	if s.NativeResources == nil {
		s.NativeResources = map[string]NativeResource{}
	}
	s.NativeResources[r.ID] = r
	intent, err := e.prepareAdapterIntent(s, nextRevision, "op.workspace", params, "")
	if err != nil {
		return false, err
	}
	s.PendingHostActions[intent.ActionID] = intent
	return true, nil
}
func (e *Engine) advanceWorkspaces(s *State, nextRevision uint64) (bool, error) {
	if s.NativeRoot == "" || s.abortRequested() || s.requirementChangePending() {
		return false, nil
	}
	view := s.decisionView(e.cfg.Definition)
	var keys []TaskKey
	for _, tasks := range view.RequiredTasks {
		for _, task := range tasks {
			keys = append(keys, task.Task)
		}
	}
	slices.SortFunc(keys, func(a, b TaskKey) int { return strings.Compare(a.String(), b.String()) })
	for _, key := range keys {
		if s.TaskStatusOf(key) == TaskTerminal {
			continue
		}
		r := s.taskResource(key, e.cfg.Definition)
		if r.ID != "" && !s.developmentWorkspaceOccupied(r, key, e.cfg.Definition) && !s.workspaceEstablished(key, r, e.cfg.Definition) {
			return e.ensureWorkspace(s, r, nextRevision, key)
		}
	}
	return false, nil
}
func decodeAdapterValues(receipt HostActionReceipt, out any) error {
	if receipt.AdapterEvidence == nil {
		return validationError("native operation requires typed evidence")
	}
	data, err := json.Marshal(receipt.AdapterEvidence.Values)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}
func validateResourceReceipt(intent HostActionIntent, receipt HostActionReceipt) error {
	if intent.Adapter == nil {
		return nil
	}
	switch intent.Adapter.Operation {
	case "op.workspace":
		p, err := adapterParams[WorkspaceParameters](intent, "op.workspace")
		var v WorkspaceEvidence
		if err != nil {
			return err
		}
		if err := decodeAdapterValues(receipt, &v); err != nil {
			return err
		}
		expected := p.Resource
		expected.Identity = expected.Source
		if p.Resource.Handle.Source != "" || p.Start != "" {
			expected.Identity = v.Resource.Identity
			if expected.Identity == "" || v.SourceDigest == "" || v.SourceDigest != v.Digest {
				return validationError("native workspace must preserve its source values")
			}
		}
		expected.Status = resourceReady
		if v.ParametersDigest != intent.PayloadDigest || v.Resource != expected || v.Digest == "" {
			return validationError("workspace receipt does not prove its exact registered root and source")
		}
		if v.Superseded != nil && (p.Superseded == nil || v.Superseded.ActionID != p.Superseded.ActionID || v.Superseded.Location != p.Superseded.Location) {
			return validationError("workspace receipt keeps edits other than its superseded writer's")
		}
	case "op.cleanup":
		p, err := adapterParams[CleanupParameters](intent, "op.cleanup")
		var v WorkspaceCleanupReceipt
		if err != nil {
			return err
		}
		if err := decodeAdapterValues(receipt, &v); err != nil {
			return err
		}
		if v.ParametersDigest != intent.PayloadDigest || len(v.Resources) != len(p.Resources) {
			return validationError("cleanup receipt does not account for every resource")
		}
		for i, r := range p.Resources {
			r.Status = resourceCleaned
			if r != v.Resources[i] {
				return validationError("cleanup receipt resource differs from its intent")
			}
		}
	}
	return nil
}
func (e *Engine) applyResourceReceipt(s *State, intent HostActionIntent, receipt HostActionReceipt) error {
	if err := validateResourceReceipt(intent, receipt); err != nil {
		return err
	}
	switch intent.Adapter.Operation {
	case "op.workspace":
		var v WorkspaceEvidence
		_ = decodeAdapterValues(receipt, &v)
		if v.Resource.Role == "child-target" {
			_, currentChild := s.CreationChild(v.Resource.ID)
			if !currentChild && !s.ReplacedChildTarget(v.Resource.ID) || v.Digest != s.NativeResources[v.Resource.ID].SourceDigest {
				return validationError("child workspace receipt content differs from the creation source")
			}
		}
		p, _ := adapterParams[WorkspaceParameters](intent, "op.workspace")
		applicable := s.nativeEffectApplicable(intent, e.cfg.Definition)
		project := applicable && !s.abortRequested() && v.Resource.Role == "blackbox-design" && s.candidateInputsCurrent(intent, e.cfg.Definition, nil)
		if applicable {
			registered := s.NativeResources[v.Resource.ID]
			resource := v.Resource
			if registered.Identity != "" && p.Start == "" {
				resource.Identity = registered.Identity
			}
			s.NativeResources[v.Resource.ID] = resource
			if v.Superseded != nil {
				obsolete := s.ObsoleteActions[v.Superseded.ActionID]
				obsolete.Superseded = v.Superseded
				s.ObsoleteActions[v.Superseded.ActionID] = obsolete
			}
		}
		if project {
			s.QAWorktree = v.Resource.Path
		}
	case "op.cleanup":
		var v WorkspaceCleanupReceipt
		_ = decodeAdapterValues(receipt, &v)
		for _, r := range v.Resources {
			if old, ok := s.NativeResources[r.ID]; ok && old.Owner == r.Owner && old.Path == r.Path && old.Ref == r.Ref {
				s.NativeResources[r.ID] = r
			}
		}
	}
	return nil
}
func (s *State) ResourcesCleaned() bool {
	for _, r := range s.NativeResources {
		if r.Status != resourceCleaned {
			return false
		}
	}
	return true
}

// cleanupStarted retains the authority checked when the original cleanup intent
// was issued. Current controls own permission to execute, not that durable fact.
// checkpointOnly binds child eligibility to its current checkpoint receipt.
func (s *State) cleanupStarted(checkpointOnly bool) bool {
	valid := func(intent HostActionIntent, cleaned bool) bool {
		if intent.Adapter == nil || intent.Adapter.Operation != "op.cleanup" {
			return false
		}
		p, err := adapterParams[CleanupParameters](intent, "op.cleanup")
		if err != nil || len(p.Resources) == 0 || checkpointOnly && !s.checkpointCleanupCurrent(p.Checkpoint) {
			return false
		}
		for _, r := range p.Resources {
			if cleaned {
				r.Status = resourceCleaned
			}
			if r.Owner != s.RunID || s.NativeResources[r.ID] != r {
				return false
			}
		}
		return true
	}
	for _, intent := range s.PendingHostActions {
		if valid(intent, false) {
			return true
		}
	}
	for _, receipt := range s.HostActionReceipts {
		if receipt.AdapterOperation != "op.cleanup" || receipt.Status != HostActionStatusExecuted {
			continue
		}
		intent, exists := s.HostIntent(receipt.ActionID)
		if exists && validateResourceReceipt(intent, receipt) == nil && valid(intent, true) {
			return true
		}
	}
	return false
}

func (s *State) checkpointCleanupCurrent(p *CheckpointCleanup) bool {
	if p == nil || s.SliceChild == nil || s.Phase != PhaseSliceReady || s.SliceReceipt == nil || s.abortRequested() {
		return false
	}
	promotion := p.Promotion
	return p.MasterRunID == s.SliceChild.MasterRunID && p.ReceiptDigest == s.SliceReceipt.Digest && p.ReceiptDigest == s.SliceReceipt.Receipt.CanonicalDigest() && promotion.OperationID != "" && promotion.Provider == s.NativeVCS() && promotion.Final != "" && promotion.FinalDigest == promotion.SourceDigest
}

func (s *State) cleanupAuthorized(p CleanupParameters, cd *definition.CompiledDefinition, parents []*State) bool {
	if p.Checkpoint == nil {
		return s.CleanupEligible(cd)
	}
	if !s.cleanupQuiescent(cd) || !s.checkpointCleanupCurrent(p.Checkpoint) {
		return false
	}
	if _, original, pending := s.pendingCleanup(); pending {
		return digestOfCanonical(original) == digestOfCanonical(p)
	}
	if len(parents) != 1 || parents[0] == nil {
		return false
	}
	parent := parents[0]
	if parent.RunID != p.Checkpoint.MasterRunID || !parent.DeliveryComplete(cd) || parent.CandidatePromotion == nil || digestOfCanonical(parent.CandidatePromotion) != digestOfCanonical(p.Checkpoint.Promotion) {
		return false
	}
	original, exists := parent.HostIntent(parent.CandidatePromotion.OperationID)
	params, err := candidateParameters(original)
	receipt, accepted := parent.SliceReceipts[s.RunID]
	return exists && err == nil && parent.promotionAuthorized(params) && accepted && receipt.Digest == p.Checkpoint.ReceiptDigest && parent.SliceChildren[s.SliceChild.SliceID] == s.RunID
}

func (s *State) resourceUsable(id string) bool {
	r, exists := s.NativeResources[id]
	return exists && r.Status != resourceCleaned && !s.ResourceCleanupPending(id)
}

func (s *State) workspaceParametersCurrent(p WorkspaceParameters, cd *definition.CompiledDefinition, validationTasks map[definition.StepID][]RequiredTask) bool {
	if p.Resource.Role == "merge" {
		r := s.integrationResource()
		return s.Validation != nil && p.RequirementRevision == s.Validation.RequirementRevision && p.Generation == s.Validation.Generation && p.Resource == r && s.resourceUsable(r.ID)
	}
	if p.Resource.Role == "child-target" {
		return s.creationWorkspaceCurrent(p)
	}
	registered := s.NativeResources[p.Resource.ID]
	resourceMatches := registered == p.Resource
	if p.Task != nil {
		resourceMatches = (registered.Status == resourcePlanned || registered.Status == resourceReady) && SameWorkspaceInput(registered, p.Resource)
	}
	if s.Validation == nil || s.abortRequested() || !s.resourceUsable(p.Resource.ID) || !resourceMatches {
		return false
	}
	current := p.RequirementRevision == s.Validation.RequirementRevision && p.Generation == s.Validation.Generation
	carried := p.Task != nil && s.prewaveCarryAuthorized(*p.Task, cd)
	if !current && !carried {
		return false
	}
	if p.Task != nil && (s.requirementChangePending() || s.resetPending()) {
		return false
	}
	if p.Resource.Role == "repair-verification" {
		for _, context := range s.repairComparisonContexts(cd) {
			if context.resource.ID == p.Resource.ID && p.Task != nil && *p.Task == context.binding.Task {
				return true
			}
		}
		return false
	}
	if p.Resource.Role == "check" {
		if target, workspace, _ := s.projectCheckPlans(); target != nil && workspace.ID == p.Resource.ID {
			return true
		}
		for _, result := range s.Results {
			if !s.editResultCurrent(result) {
				continue
			}
			if proof, ok := s.editSourceProof(result.ActionID); ok && s.editCheckResource(result, proof).ID == p.Resource.ID {
				return true
			}
		}
		return s.startWorkspaceOwed(p.Resource.ID)
	}
	var required map[definition.StepID][]RequiredTask
	if validationTasks != nil {
		required = validationTasks
	} else {
		view := PlanningState{RequiredTasks: map[definition.StepID][]RequiredTask{}}
		s.projectValidationTasks(&view, cd)
		required = view.RequiredTasks
	}
	for _, tasks := range required {
		for _, task := range tasks {
			r := s.taskResource(task.Task, cd)
			// Each unit prepares the shared development workspace itself. Any
			// other workspace serves whichever required task uses it.
			if SameWorkspaceInput(r, p.Resource) && (p.Task == nil && current || p.Task != nil && (task.Task == *p.Task || r.Role != "development") && p.Start == s.workspaceStart(r, s.unitStart(task.Task, cd), s.validationBinding(task.Task, cd).RequirementRevision)) {
				return true
			}
		}
	}
	if p.Task != nil || !current {
		return false
	}
	candidate, ready, _ := s.currentCandidateParameters(cd)
	if ready {
		if s.candidateResource(candidate, cd).ID == p.Resource.ID {
			return true
		}
		if candidate.Stage == "QA_ARTIFACT" {
			return s.resource("candidate", candidate.Base, "ownership:"+candidateCorrelation(candidate)+":"+strconv.FormatUint(s.Validation.Generation, 10)).ID == p.Resource.ID
		}
	}
	return false
}

// SameWorkspaceInput excludes creation facts owned by resource receipts.
func SameWorkspaceInput(actual, issued NativeResource) bool {
	actual.Status, actual.Identity = issued.Status, issued.Identity
	return actual == issued
}

func (s *State) cleanupParametersCurrent(p CleanupParameters) bool {
	var expected []NativeResource
	if _, original, pending := s.pendingCleanup(); pending {
		return digestOfCanonical(p) == digestOfCanonical(original)
	}
	if s.resetPending() {
		d, _ := s.resetDecision()
		preview := s.PendingAsks[d.RequestID].Reset
		if preview == nil {
			return false
		}
		for _, r := range preview.Resources {
			if current := s.NativeResources[r.ID]; current.Status != resourceCleaned {
				expected = append(expected, current)
			}
		}
	} else if s.RebuildingChildren() {
		expected = s.replacedTargetResources()
	} else {
		for _, r := range s.NativeResources {
			if r.Status != resourceCleaned {
				expected = append(expected, r)
			}
		}
	}
	actual := slices.Clone(p.Resources)
	order := func(a, b NativeResource) int { return strings.Compare(a.ID, b.ID) }
	slices.SortFunc(expected, order)
	slices.SortFunc(actual, order)
	return len(expected) != 0 && slices.Equal(actual, expected)
}

// cleanupResourcesQuiescent checks the existing execution bindings for the
// resources being retired. Work on carried resources can continue independently.
func (s *State) cleanupResourcesQuiescent(resources []NativeResource) bool {
	uses := func(id, path string) bool {
		return slices.ContainsFunc(resources, func(r NativeResource) bool { return r.ID == id || path != "" && r.Path == path })
	}
	for id := range s.PendingActions() {
		if uses(s.DispatchBindings[id].WorkspaceID, "") {
			return false
		}
	}
	for _, attempt := range s.EndedAttempts() {
		if attempt.AwaitingResult && attempt.Work != nil && uses(attempt.Work.WorkspaceID, "") {
			return false
		}
	}
	for _, intent := range s.PendingHostActions {
		if intent.Adapter == nil {
			continue
		}
		switch intent.Adapter.Operation {
		case "op.workspace":
			p, err := adapterParams[WorkspaceParameters](intent, "op.workspace")
			if err != nil || uses(p.Resource.ID, p.Resource.Path) {
				return false
			}
		case "op.check":
			p, err := checkParameters(intent)
			if err != nil || uses(p.WorkspaceID, "") {
				return false
			}
		case "op.candidate":
			p, err := candidateParameters(intent)
			if err != nil || uses(p.WorkspaceID, "") || p.Promotion != nil && uses(p.Promotion.SourceWorkspace, p.Promotion.TargetRoot) {
				return false
			}
		}
	}
	return true
}

func (s *State) cleanupQuiescent(cd *definition.CompiledDefinition) bool {
	for _, intent := range s.PendingHostActions {
		if intent.Adapter != nil && intent.Adapter.Operation == "op.check" {
			return false
		}
	}
	if s.RebuildingChildren() {
		return s.cleanupResourcesQuiescent(s.replacedTargetResources())
	}
	if !s.abortRequested() && !s.resetPending() && s.ChildCreation != nil && len(s.SliceChildren) == 0 && !s.ChildCreationPublished() {
		return false
	}
	if s.resetPending() {
		return len(s.PendingActions()) == 0
	}
	if s.pendingControl(cd) || s.nonCleanupNativeDebt() || len(s.PendingActions()) != 0 {
		return false
	}
	for _, attempt := range s.EndedAttempts() {
		if attempt.AwaitingResult {
			return false
		}
	}
	for _, intent := range s.PendingHostActions {
		if intent.Adapter == nil || intent.Adapter.Operation != "op.cleanup" {
			return false
		}
	}
	return true
}

func (s *State) CleanupEligible(cd *definition.CompiledDefinition) bool {
	return s.cleanupQuiescent(cd) && (s.resetPending() || s.RebuildingChildren() || s.abortRequested() || s.SliceChild == nil && s.DeliveryComplete(cd) || s.SliceChild != nil && s.cleanupStarted(true))
}

func (s *State) ResourceCleanupPending(id string) bool {
	if _, p, pending := s.pendingCleanup(); pending {
		return slices.ContainsFunc(p.Resources, func(r NativeResource) bool { return r.ID == id })
	}
	return false
}

// BeginCleanup carries related run states inside the parent's native window:
// a child receives its delivered master; a master receives its cleaned children.
func (e *Evaluation) BeginCleanup(related ...*State) error {
	revision, s := e.before.Revision, e.before.State
	if s == nil {
		return validationError("cleanup requires a run")
	}
	if s.ResourcesCleaned() {
		return nil
	}
	if _, _, pending := s.pendingCleanup(); pending {
		return nil
	}
	if s.resetPending() {
		return validationError("reset cleanup is issued from its accepted preview")
	}
	p := CleanupParameters{}
	if s.SliceChild != nil && !s.abortRequested() {
		if len(related) != 1 || related[0] == nil || related[0].CandidatePromotion == nil || s.SliceReceipt == nil {
			return validationError("checkpoint cleanup requires its delivered master")
		}
		p.Checkpoint = &CheckpointCleanup{MasterRunID: related[0].RunID, Promotion: *related[0].CandidatePromotion, ReceiptDigest: s.SliceReceipt.Digest}
	} else if !s.childTargetsCleanable(related) {
		return validationError("cleanup requires released children with cleaned resources")
	}
	for _, r := range s.NativeResources {
		if r.Status != resourceCleaned {
			p.Resources = append(p.Resources, r)
		}
	}
	slices.SortFunc(p.Resources, func(a, b NativeResource) int { return strings.Compare(a.ID, b.ID) })
	for _, o := range s.ObsoleteActions {
		if o.Superseded != nil {
			p.Superseded = append(p.Superseded, *o.Superseded)
		}
	}
	slices.SortFunc(p.Superseded, func(a, b SupersededEdits) int { return strings.Compare(a.ActionID, b.ActionID) })
	intent, err := e.prepareAdapterIntent(s, revision+1, "op.cleanup", p, "", related...)
	if err != nil {
		return err
	}
	if p.Checkpoint == nil && s.Phase != PhaseFinalizingCleanup {
		if err := s.TransitionPhase(PhaseFinalizingCleanup); err != nil {
			return err
		}
	}
	s.PendingHostActions[intent.ActionID] = intent
	_, err = e.commit(s, revision)
	return err
}

func (s *State) projectResourceBoundary(view *PlanningState, cd *definition.CompiledDefinition, validationTasks map[definition.StepID][]RequiredTask, executable map[string]HostActionIntent) {
	for _, step := range cd.Steps {
		p, ok := step.Payload.(definition.CompiledHostActionStep)
		if !ok || (p.Operation != "op.workspace" && p.Operation != "op.cleanup" && p.Operation != "op.check") {
			continue
		}
		view.RequiredTasks[step.Header.ID] = nil
		projected := &projectedInputs{validationTasks, map[WorkBinding][]CheckParameters{}}
		for _, intent := range executable {
			if intent.Adapter != nil && intent.Adapter.Operation == p.Operation && intent.Step == step.Header.ID && s.nativeActionCurrent(intent, cd, projected) {
				view.RequiredTasks[step.Header.ID] = append(view.RequiredTasks[step.Header.ID], RequiredTask{Task: TaskKey{Node: step.Header.NodeID, Step: step.Header.ID, Scope: intent.ActionID}})
			}
		}
	}
}

func (e *Engine) applyNativeReceipt(s *State, intent HostActionIntent, receipt HostActionReceipt) error {
	if intent.Adapter == nil {
		return nil
	}
	if intent.Adapter.Operation == "op.check" {
		p, err := checkParameters(intent)
		if err != nil {
			return err
		}
		_, err = s.validateNativeCheckReceipt(intent, p, receipt)
		return err
	}
	if intent.Adapter.Operation == "op.workspace" || intent.Adapter.Operation == "op.cleanup" {
		return e.applyResourceReceipt(s, intent, receipt)
	}
	return e.applyCandidateReceipt(s, intent, receipt)
}

func (s *State) RequirementBarrierActive() bool { return s.requirementChangePending() }

// The original workspace receipt owns the created native baseline. The
// resource's current Identity advances with accepted candidate receipts.
func (s *State) ResourceStartIdentity(resource NativeResource) string {
	if s.NativeVCS() == "git" {
		return resource.Source
	}
	if done := s.workspacePreparations(resource.ID); len(done) != 0 {
		return done[0].evidence.Resource.Identity
	}
	return resource.Source
}

// adapterParams decodes only the parameters belonging to the requested operation.
func adapterParams[T any](intent HostActionIntent, operation definition.OperationID) (T, error) {
	var p T
	if intent.Adapter == nil || intent.Adapter.Operation != operation {
		return p, validationError("adapter operation differs from requested parameters")
	}
	return signedValue[T](intent.Adapter.Params)
}

// adapterParam reads the one signed parameter at path, so that a search of the
// history can select an intent before it decodes all its parameters.
func adapterParam[T any](intent HostActionIntent, path ...string) T {
	var value any
	if intent.Adapter != nil {
		value = intent.Adapter.Params
	}
	for _, name := range path {
		object, _ := signedValue[map[string]any](value)
		value = object[name]
	}
	param, _ := signedValue[T](value)
	return param
}

// signedValue reads signed content as T. Content left out at signing reads as
// T's zero value.
func signedValue[T any](content any) (T, error) {
	value, read := content.(T)
	if read || content == nil {
		return value, nil
	}
	raw, err := json.Marshal(content)
	if err == nil {
		err = json.Unmarshal(raw, &value)
	}
	return value, err
}

func (s *State) pendingCleanup() (HostActionIntent, CleanupParameters, bool) {
	for _, intent := range s.PendingHostActions {
		if intent.Adapter != nil && intent.Adapter.Operation == "op.cleanup" {
			p, err := adapterParams[CleanupParameters](intent, "op.cleanup")
			if err == nil {
				return intent, p, true
			}
		}
	}
	return HostActionIntent{}, CleanupParameters{}, false
}
