package workflow

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/vcs"
)

// Integration parameters bind one fixed-order child and its original prefix.
// Completed native receipts, rather than an extra cursor, own that prefix.
type IntegrationParameters struct {
	RepairTask         *TaskKey `json:"repairTask,omitempty"`
	SourceAction       string   `json:"sourceAction,omitempty"`
	TargetTask         *TaskKey `json:"targetTask,omitempty"`
	SliceID            string   `json:"sliceId"`
	ChildRunID         string   `json:"childRunId"`
	ChildReceiptDigest string   `json:"childReceiptDigest"`
	TopologyDigest     string   `json:"topologyDigest"`
	MapDigest          string   `json:"mapDigest"`
	Incoming           string   `json:"incoming"`
	IncomingTree       string   `json:"incomingTree"`
	StartAction        string   `json:"startAction,omitempty"`
}

type MergeConflict struct {
	Path    string           `json:"path"`
	Entries []vcs.IndexEntry `json:"entries"`
	Content []byte           `json:"content,omitempty"`
	Mode    uint32           `json:"mode,omitempty"`
	Text    bool             `json:"text"`
}
type IntegrationEvidence struct {
	Incoming      string           `json:"incoming"`
	Prefix        string           `json:"prefix"`
	NativeLineage string           `json:"nativeLineage,omitempty"`
	NativeStarted bool             `json:"nativeStarted,omitempty"`
	MergeHead     string           `json:"mergeHead,omitempty"`
	Index         []vcs.IndexEntry `json:"index"`
	Conflicts     []MergeConflict  `json:"conflicts,omitempty"`
}
type ConflictResolution struct {
	Paths   []string `json:"paths"`
	Summary string   `json:"summary"`
}
type ConflictInput struct {
	StartAction string                `json:"startAction"`
	Parameters  IntegrationParameters `json:"parameters"`
	Evidence    IntegrationEvidence   `json:"evidence"`
}

// ChildValidationView is produced by the native candidate adapter. Unknown
// equality is represented by false only for the obligation whose input is absent.
type ChildValidationView struct {
	BaseSnapshot  string                   `json:"baseSnapshot"`
	ReceiptDigest string                   `json:"receiptDigest"`
	Gates         map[string]ChildGateView `json:"gates"`
}

type ChildGateView struct {
	SourceCandidate string `json:"sourceCandidate"`
	SourceAction    string `json:"sourceAction"`
	SourceDigest    string `json:"sourceDigest"`
	CandidateDigest string `json:"candidateDigest"`
	Equal           bool   `json:"equal"`
}

func (s *State) mergeMaster() bool {
	return s.SliceChild == nil && s.Topology != nil && s.Topology.Decision == plan.TopologySplit
}

// sliceMerges lists the merges of the current split that a content holds,
// newest first. Each receipt names the base it was written on. A workspace may
// hold its start under an identity of its own, so a step on that identity
// continues the content that the workspace was last prepared with.
func (s *State) sliceMerges(identity string) []acceptedCandidateReceipt {
	if !s.mergeMaster() {
		return nil
	}
	var merges []acceptedCandidateReceipt
	for _, step := range s.candidateHistory() {
		if step.evidence.Identity != identity || step.parameters.Promotion != nil {
			continue
		}
		if step.parameters.Stage == candidateStageMergeFinish && s.currentSplit(step.parameters.Integration) {
			merges = append(merges, step)
		}
		identity = step.parameters.Base
		for _, prepared := range s.workspacePreparations(step.parameters.WorkspaceID) {
			if prepared.intent.Revision < step.intent.Revision && prepared.evidence.Resource.Identity == step.parameters.Base {
				identity = cmp.Or(prepared.parameters.Start, prepared.parameters.Resource.Source)
			}
		}
	}
	return merges
}

// mergedDeliveries are the slice receipts whose deliveries a content holds.
func (s *State) mergedDeliveries(identity string) map[string]string {
	merged := map[string]string{}
	for _, merge := range s.sliceMerges(identity) {
		if i := merge.parameters.Integration; merged[i.SliceID] == "" {
			merged[i.SliceID] = i.ChildReceiptDigest
		}
	}
	return merged
}

func (s *State) sameDeliveries(a, b string) bool {
	return maps.Equal(s.mergedDeliveries(a), s.mergedDeliveries(b))
}

func (s *State) deliveryInForce(slice, digest string) bool {
	receipt := s.SliceReceipts[s.SliceChildren[slice]]
	return digest != "" && digest == receipt.Digest && s.SliceReceiptQualified(receipt)
}

// currentDeliveries are the slices whose delivery in force a content holds.
func (s *State) currentDeliveries(identity string) []string {
	merged := s.mergedDeliveries(identity)
	return slices.DeleteFunc(slices.Clone(s.Topology.Slices), func(slice string) bool { return !s.deliveryInForce(slice, merged[slice]) })
}

// waveDeliveriesCurrent reports whether every slice delivery that the wave
// validates is still in force.
func (s *State) waveDeliveriesCurrent(w *ValidationWave) bool {
	if !s.mergeMaster() {
		return true
	}
	expected := len(w.IntegratedSlices)
	if expected == 0 {
		expected = len(s.Topology.Slices)
	}
	return len(s.currentDeliveries(w.Candidate.Identity)) == expected
}

// mainlineTip is the newest slice merge, main line edit or repair of the
// current split. The assembly that validation starts from adds no content.
func (s *State) mainlineTip() acceptedCandidateReceipt {
	for _, step := range s.candidateHistory(candidateStageCheckSource, candidateStageMergeFinish, candidateStageDevelopment) {
		p := step.parameters
		content := p.Stage == candidateStageCheckSource || p.Stage == candidateStageMergeFinish && p.Integration.TargetTask == nil || p.Stage == candidateStageDevelopment && p.RepairTask != nil
		if content && len(s.sliceMerges(step.evidence.Identity)) > 0 {
			return step
		}
	}
	return acceptedCandidateReceipt{}
}

// mainlineHeld reports that the main line already has a writer: a repair to
// finish, or a wave that validates its content. A repair ordered again starts
// only from the content assembled after that order.
func (s *State) mainlineHeld() bool {
	w := s.currentValidationWave()
	if !s.validationRepairPending(w) {
		return w != nil && w.Status != validationComplete && w.Status != validationInvalidated && w.Status != validationRepaired
	}
	next := s.nextRepairWork()
	if next == nil || !s.repairAwaitsAssembly(*next) {
		return true
	}
	_, issued := s.issuedBinding(next.task)
	return issued != 0
}

func (s *State) currentSplit(i *IntegrationParameters) bool {
	return i.TopologyDigest == digestOfCanonical(s.Topology) && i.MapDigest == s.integrationMapDigest()
}

// integrationResource is the workspace for the next main line step. A repair's
// own development workspace may start over, so merges continue its content in
// a workspace of their own.
func (s *State) integrationResource() NativeResource {
	if !s.mergeMaster() || s.ChildCreation == nil || s.Validation == nil {
		return NativeResource{}
	}
	r := s.mergeResource(s.ChildCreation.Source, false)
	if tip := s.mainlineTip(); tip.intent.ActionID != "" {
		if held := s.NativeResources[tip.parameters.WorkspaceID]; held.Role != "development" && held.Identity == tip.evidence.Identity {
			return held
		}
		r = s.mergeResource(tip.evidence.Identity, true)
	}
	if existing, ok := s.NativeResources[r.ID]; ok {
		return existing
	}
	return r
}

// A confirmed child CARRY preserves the original native merge effect. Its
// workspace and prefix are facts of the original candidate intent and receipt.
func (s *State) integrationCarryAuthorized(p CandidateParameters) bool {
	route := s.validationRouteDigest(true)
	if p.Integration != nil && p.Integration.RepairTask != nil {
		return p.RouteScope == route && s.validationWorkCarryAuthorized("", *p.Integration.RepairTask) && (p.Integration.TargetTask == nil || s.validationWorkCarryAuthorized("", *p.Integration.TargetTask)) && s.repairIntegrationCurrent(p)
	}
	if p.Integration == nil || !s.mergeMaster() || p.RouteScope != route || !s.currentSplit(p.Integration) {
		return false
	}
	child, ok := s.SliceReceipts[p.Integration.ChildRunID]
	return ok && child.Digest == p.Integration.ChildReceiptDigest && child.Receipt.Snapshot == p.Integration.Incoming && child.Receipt.Tree == p.Integration.IncomingTree && s.childReceiptCarried(child)
}

// SliceEnteredMainline reports an actual accepted merge intent/receipt, even
// while a later control is deciding its continued qualification.
func (s *State) SliceEnteredMainline(childID string) bool {
	return slices.ContainsFunc(s.acceptedCandidateReceipts(), func(step acceptedCandidateReceipt) bool {
		return step.parameters.Stage == candidateStageMergeFinish && step.parameters.Integration.ChildRunID == childID
	})
}

// SliceIntegrationClaims identifies the exact signed child input still owned
// by a native integration responsibility, including UNKNOWN completion.
func (s *State) SliceIntegrationClaims(childID string) []string {
	var claims []string
	for id, intent := range s.PendingHostActions {
		parameters, err := candidateParameters(intent)
		if err == nil && parameters.Integration != nil && parameters.Integration.ChildRunID == childID {
			claims = append(claims, id)
		}
	}
	slices.Sort(claims)
	return claims
}

func (s *State) integrationParameters(cd *definition.CompiledDefinition) (CandidateParameters, bool) {
	if !s.mergeMaster() || s.Validation == nil || s.ChildCreation == nil || s.abortRequested() || s.mainlineHeld() {
		return CandidateParameters{}, false
	}
	var owned HostActionIntent
	for _, intent := range s.PendingHostActions {
		p, err := candidateParameters(intent)
		if err == nil && p.Integration != nil && p.Integration.RepairTask == nil && s.candidateContextCurrent(p) && (owned.ActionID == "" || intent.Revision < owned.Revision) {
			owned = intent
		}
	}
	if owned.ActionID != "" {
		p, _ := candidateParameters(owned)
		return p, true
	}
	merged := s.integratedSlices()
	for _, start := range s.candidateHistory(candidateStageMergeStart) {
		p := start.parameters
		if s.currentSplit(p.Integration) && s.candidateContextCurrent(p) && s.deliveryInForce(p.Integration.SliceID, p.Integration.ChildReceiptDigest) && !slices.Contains(merged, p.Integration.SliceID) {
			p.Stage, p.Integration.StartAction = "MERGE_FINISH", start.intent.ActionID
			return p, true
		}
	}
	ready, expected := s.sliceReceiptProgress()
	if (!s.SegmentedWorkspaces() && ready != expected) || expected == 0 {
		return CandidateParameters{}, false
	}
	prefix := s.integrationPrefix().Identity
	r := s.integrationResource()
	if r.Source == prefix && r.Status == "READY" {
		prefix = s.ResourceStartIdentity(r)
	}
	for _, sliceID := range s.Topology.Slices {
		if slices.Contains(merged, sliceID) {
			continue
		}
		receipt := s.SliceReceipts[s.SliceChildren[sliceID]]
		if s.SegmentedWorkspaces() && (receipt.Receipt.Status != PhaseSliceReady || !s.SliceReceiptQualified(receipt) || !s.workspaceDependenciesMerged(s.workspaceDependencies()[sliceID])) {
			continue
		}
		integration := &IntegrationParameters{SliceID: sliceID, ChildRunID: receipt.Receipt.ChildRunID, ChildReceiptDigest: receipt.Digest, TopologyDigest: digestOfCanonical(s.Topology), MapDigest: s.integrationMapDigest(), Incoming: receipt.Receipt.Snapshot, IncomingTree: receipt.Receipt.Tree}
		return CandidateParameters{Stage: "MERGE_START", Base: prefix, WorkspaceID: r.ID, Integration: integration, RequirementRevision: s.Validation.RequirementRevision, Generation: s.Validation.Generation, RouteScope: s.validationRouteDigest(s.RouteConfirmed)}, true
	}
	return CandidateParameters{}, false
}

func (s *State) integrationResolution(action string) *ConflictResolution {
	for _, result := range s.Results {
		if result.Validation != nil && result.Validation.Binding.Task.Scope == action && result.Validation.Resolution != nil && result.Validation.Status == "PASS" && result.Outcome == OutcomePass {
			return result.Validation.Resolution
		}
	}
	return nil
}
func (s *State) conflictInput(action string) *ConflictInput {
	intent, exists := s.HostIntent(action)
	p, err := candidateParameters(intent)
	receipt, accepted := s.HostActionReceipts[action]
	proof, proofErr := decodeCandidateEvidence(receipt)
	if !exists || err != nil || p.Integration == nil || !accepted || proofErr != nil || proof.Integration == nil {
		return nil
	}
	return &ConflictInput{StartAction: action, Parameters: *p.Integration, Evidence: *proof.Integration}
}

func (s *State) integratedSources() ([]TaskKey, []string, string, bool) {
	if !s.mergeMaster() || s.ChildCreation == nil || len(s.integratedSlices()) != len(s.Topology.Slices) {
		return nil, nil, "", false
	}
	var paths []string
	prefix := s.integrationPrefix().Identity
	for _, merge := range s.sliceMerges(prefix) {
		for _, change := range merge.evidence.Changes {
			paths = append(paths, change.Path)
		}
	}
	var tasks []TaskKey
	for _, work := range s.repairWork() {
		if s.repairAwaitsAssembly(work) {
			continue
		}
		if work.result == nil || !s.repairGatesComplete(work) {
			return nil, nil, "", false
		}
		if _, _, frozen := s.repairFinalSource(work); s.NativeRoot != "" && !frozen {
			return nil, nil, "", false
		}
		tasks = append(tasks, work.task)
		paths = append(paths, work.result.Validation.Development.Paths...)
	}
	slices.Sort(paths)
	slices.SortFunc(tasks, func(a, b TaskKey) int { return strings.Compare(a.String(), b.String()) })
	return tasks, slices.Compact(paths), prefix, true
}

func validateIntegrationReceipt(p CandidateParameters, v CandidateEvidence) error {
	if p.Integration == nil || v.Integration == nil || v.Integration.Incoming != p.Integration.Incoming || v.Integration.Prefix != p.Base {
		return validationError("integration receipt differs from its signed child and prefix")
	}
	if p.Stage == "MERGE_START" && (v.Identity != p.Base || v.Integration.MergeHead != "" && v.Integration.MergeHead != p.Integration.Incoming) {
		return validationError("merge start has a different native prefix")
	}
	if p.Stage == "MERGE_FINISH" && (v.Integration.MergeHead != "" || len(v.Integration.Conflicts) != 0 || slices.ContainsFunc(v.Integration.Index, func(e vcs.IndexEntry) bool { return e.Stage != 0 })) {
		return validationError("merge finish has unresolved native conflicts")
	}
	return nil
}

func (s *State) candidateChildViews() map[string]ChildValidationView {
	if s.Validation == nil || s.Validation.Candidate == nil {
		return nil
	}
	var latest HostActionIntent
	var views map[string]ChildValidationView
	for action, receipt := range s.HostActionReceipts {
		intent, exists := s.HostIntent(action)
		p, err := candidateParameters(intent)
		if !exists || err != nil || p.Stage != "REVIEW_READY" || !s.candidateContextCurrent(p) || receipt.Status != HostActionStatusExecuted {
			continue
		}
		v, err := decodeCandidateEvidence(receipt)
		if err == nil && v.Identity == s.Validation.Candidate.Identity && v.Digest == s.Validation.Candidate.Digest && v.ChildViews != nil && intent.Revision > latest.Revision {
			latest, views = intent, v.ChildViews
		}
	}
	return views
}

func (e *Engine) advanceIntegration(s *State, revision uint64) (bool, error) {
	p, ready, err := s.currentCandidateParameters(e.cfg.Definition)
	if err != nil || !ready {
		return false, err
	}
	for _, intent := range s.PendingHostActions {
		if intent.Adapter != nil && intent.Adapter.Operation == "op.candidate" && intent.Correlation == candidateCorrelation(p) {
			return false, nil
		}
	}
	r := s.candidateResource(p, e.cfg.Definition)
	if !s.resourceUsable(r.ID) || r.Status != "READY" {
		return e.ensureWorkspace(s, r, revision)
	}
	intent, err := e.prepareAdapterIntent(s, revision, "op.candidate", p, "")
	if err != nil {
		return false, err
	}
	s.PendingHostActions[intent.ActionID] = intent
	return true, nil
}

func (s *State) nextIntegrationParameters(cd *definition.CompiledDefinition) (CandidateParameters, bool) {
	if p, ready := s.repairCandidateParameters(cd); ready && p.Integration != nil {
		return p, true
	}
	return s.integrationParameters(cd)
}

func (s *State) mergeResource(source string, prefix bool) NativeResource {
	scope := digestOfCanonical(s.Topology) + ":" + strconv.FormatUint(s.Validation.Generation, 10)
	if prefix {
		scope += ":" + source
	}
	return s.resource("merge", source, scope)
}
