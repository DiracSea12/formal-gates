package workflow

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/requirement"
	"formal-gates/internal/settings"
)

// Validation owns the run's QA artifacts and post-development obligations.
// Scheduling, attempts and user authorization remain in their protocol owners.
type Validation struct {
	Document            requirement.FrozenRequirementProjection `json:"document"`
	RequirementRevision string                                  `json:"requirementRevision"`
	Generation          uint64                                  `json:"generation"`
	Candidate           *qa.ValidationCandidate                 `json:"candidate,omitempty"`
	Sets                map[qa.ReviewKind]*CaseSet              `json:"sets"`
	Waves               []ValidationWave                        `json:"waves"`
	Findings            map[string]*ValidationFinding           `json:"findings"`
	Problems            map[string]*ValidationProblem           `json:"problems"`
}

// Validation work uses the inventory observed for the latest local confirmation.
// Equal document bytes can belong to a different confirmation occurrence, so a
// reset's temporary projection cannot authorize work before its document sync.
func (s *State) validationRequirementCurrent() bool {
	return s.Validation != nil && s.Validation.RequirementRevision == s.RequirementRevision() && s.Validation.Generation == s.requirementGeneration()
}

// DesignTask refers to the accepted design result supplying the artifact inputs.
type CaseSet struct {
	LimitHistory  []review.LimitInterval  `json:"limitHistory"`
	DesignTask    TaskKey                 `json:"designTask"`
	AffectedCases []string                `json:"affectedCases,omitempty"`
	Paths         []string                `json:"paths,omitempty"`
	Manifest      qa.AcceptanceManifest   `json:"manifest"`
	Review        *qa.ReviewResult        `json:"review,omitempty"`
	Version       string                  `json:"version"`
	Candidate     string                  `json:"candidate,omitempty"`
	Status        string                  `json:"status"`
	ReviewHistory []qa.CaseReviewEvidence `json:"reviewHistory,omitempty"`
}

// withoutLimits leaves out the automatic round limits, which are not facts
// about the cases.
func (set *CaseSet) withoutLimits() *CaseSet {
	if set == nil {
		return nil
	}
	facts := *set
	facts.LimitHistory = nil
	return &facts
}

type RepairCaseEvidence struct {
	Mode        qa.ReviewKind      `json:"mode"`
	CaseID      string             `json:"caseId"`
	Procedure   string             `json:"procedure"`
	Observation string             `json:"observation"`
	Comparison  string             `json:"comparison"`
	Result      qa.ExecutionStatus `json:"result"`
}
type DevelopmentEvidence struct {
	RequirementResults []requirement.PointResult   `json:"requirementResults,omitempty"`
	Commands           []string                    `json:"commands,omitempty"`
	RemainingWork      string                      `json:"remainingWork,omitempty"`
	Completion         *plan.DevelopmentCompletion `json:"completion,omitempty"`
	CaseRuns           []RepairCaseEvidence        `json:"caseRuns,omitempty"`
	Paths              []string                    `json:"paths"`
	Summary            string                      `json:"summary"`
	AffectedCases      []string                    `json:"affectedCases,omitempty"`
}

// ValidationResult is attached to WORKER_RESULT. Outcome describes the worker
// transport; Status and per-item results describe the business verdict.
type ValidationResult struct {
	RequirementResults []RequirementDecision        `json:"requirementResults,omitempty"`
	QACommands         []QACaseOperations           `json:"qaCommands,omitempty"`
	QACommandIssues    []QACommandIssue             `json:"qaCommandIssues,omitempty"`
	DesignChange       *qa.QADesignChange           `json:"designChange,omitempty"`
	Observations       []OperatorObservationPayload `json:"observations,omitempty"`
	GranularityReview  *plan.GranularityReview      `json:"granularityReview,omitempty"`
	Resolution         *ConflictResolution          `json:"resolution,omitempty"`
	Binding            WorkBinding                  `json:"binding"`
	Status             string                       `json:"status"`
	Development        *DevelopmentEvidence         `json:"development,omitempty"`
	Manifest           *qa.AcceptanceManifest       `json:"manifest,omitempty"`
	Review             *qa.ReviewResult             `json:"review,omitempty"`
	Answers            []qa.CaseAnswer              `json:"answers,omitempty"`
	Execution          *qa.ExecutionReport          `json:"execution,omitempty"`
	Tool               string                       `json:"tool,omitempty"`
	Environment        string                       `json:"environment,omitempty"`
	Checkpoint         bool                         `json:"checkpoint,omitempty"`
	Findings           []review.Finding             `json:"findings,omitempty"`
}

// WorkBinding accompanies every issued business task and its result.
// RequirementRevision identifies confirmed content; Generation distinguishes
// its occurrence. Optional round fields retain the logical admission.
type WorkBinding struct {
	review.RoundExecution
	PureP2              bool    `json:"pureP2,omitempty"`
	VerificationSource  string  `json:"verificationSource,omitempty"`
	QACommandIssue      string  `json:"qaCommandIssue,omitempty"`
	WorkspaceID         string  `json:"workspaceId,omitempty"`
	PlanRequest         string  `json:"planRequest,omitempty"`
	BatchID             string  `json:"batchId,omitempty"`
	RouteScope          string  `json:"routeScope,omitempty"`
	RequirementRevision string  `json:"requirementRevision"`
	Generation          uint64  `json:"generation"`
	Candidate           string  `json:"candidate,omitempty"`
	CaseVersion         string  `json:"caseVersion,omitempty"`
	WaveID              string  `json:"waveId,omitempty"`
	Task                TaskKey `json:"task"`
}

type ValidationWave struct {
	IntegratedSlices     []string                     `json:"integratedSlices,omitempty"`
	LimitHistory         []review.LimitInterval       `json:"limitHistory"`
	CheckpointTasks      []TaskKey                    `json:"checkpointTasks,omitempty"`
	AuthorizationRequest string                       `json:"authorizationRequest,omitempty"`
	Coverage             qa.CoverageContract          `json:"coverage"`
	Reviews              []qa.ReviewResult            `json:"reviews"`
	ID                   string                       `json:"id"`
	Candidate            qa.ValidationCandidate       `json:"candidate"`
	RequirementRevision  string                       `json:"requirementRevision"`
	Generation           uint64                       `json:"generation"`
	RouteDigest          string                       `json:"routeDigest"`
	Versions             map[qa.ReviewKind]string     `json:"versions"`
	ExpectedDigest       string                       `json:"expectedDigest"`
	Targets              map[string]*ValidationTarget `json:"targets"`
	Status               string                       `json:"status"`
	SourceTasks          []TaskKey                    `json:"sourceTasks"`
	Counted              bool                         `json:"counted"`
	Scope                qa.ScopeMode                 `json:"scope"`
	Repair               *ValidationRepair            `json:"repair,omitempty"`
	ExtraAuthorized      bool                         `json:"extraAuthorized,omitempty"`
}

// GateImpact binds the host's impact judgment to the original frozen passing
// gate boundary. The source wave owns its candidate, result and responsibility.
type GateImpact struct {
	SourceWave string `json:"sourceWave"`
	Decision   string `json:"decision,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

type ValidationTarget struct {
	BatchID    string           `json:"batchId,omitempty"`
	SliceID    string           `json:"sliceId,omitempty"`
	Reuse      *ValidationReuse `json:"reuse,omitempty"`
	GateImpact *GateImpact      `json:"gateImpact,omitempty"`
	// RequiredCases and ScopeReason are the host's immutable AFFECTED execution decision.
	RequiredCases     []string            `json:"requiredCases,omitempty"`
	ScopeReason       string              `json:"scopeReason,omitempty"`
	Task              TaskKey             `json:"task"`
	Kind              string              `json:"kind"`
	Mode              qa.ReviewKind       `json:"mode,omitempty"`
	Gate              string              `json:"gate,omitempty"`
	Status            string              `json:"status"`
	ResultAction      string              `json:"resultAction,omitempty"`
	Execution         *qa.ExecutionReport `json:"execution,omitempty"`
	Tool              string              `json:"tool,omitempty"`
	Environment       string              `json:"environment,omitempty"`
	DispositionReason string              `json:"dispositionReason,omitempty"`
}
type ValidationRepair struct {
	Targets  map[string]*ValidationTarget `json:"targets,omitempty"`
	Task     TaskKey                      `json:"task"`
	Problems []string                     `json:"problems"`
	PureP2   bool                         `json:"pureP2"`
}

// Target lookup includes repair gates without adding them to the frozen wave
// expected set. The maps retain the original and replacement responsibilities.
func (w *ValidationWave) target(id string) *ValidationTarget {
	if w == nil {
		return nil
	}
	if target := w.Targets[id]; target != nil {
		return target
	}
	if w.Repair != nil {
		return w.Repair.Targets[id]
	}
	return nil
}

func (w *ValidationWave) controlTargets() []*ValidationTarget {
	if w == nil {
		return nil
	}
	var targets []*ValidationTarget
	for _, target := range w.Targets {
		targets = append(targets, target)
	}
	if w.Repair != nil {
		for _, target := range w.Repair.Targets {
			targets = append(targets, target)
		}
	}
	return targets
}

// A finding owns exactly one original evidence domain and one adjudication history.
// ExecutionFailure references the completed target's cumulative report, including
// records accepted through checkpoints; it never assigns a severity to case FAIL.
type ValidationFinding struct {
	ID               string              `json:"id"`
	WaveID           string              `json:"waveId"`
	Target           string              `json:"target"`
	Raw              *review.Finding     `json:"raw,omitempty"`
	ExecutionFailure *ExecutionFailure   `json:"executionFailure,omitempty"`
	History          []FindingResolution `json:"history"`
}
type ExecutionFailure struct {
	ResultAction string   `json:"resultAction"`
	Cases        []string `json:"cases"`
	// Place is the case or shared step whose operation failed. A failed complete
	// check has none until a judgment names the case that broke it.
	Place string `json:"place,omitempty"`
}
type FindingResolution struct {
	// AcceptedRevision is assigned by the engine when this historical fact is accepted.
	AcceptedRevision uint64 `json:"acceptedRevision"`
	FindingID        string `json:"findingId"`
	Decision         string `json:"decision"`
	ProblemID        string `json:"problemId,omitempty"`
	RootCause        string `json:"rootCause,omitempty"`
	Severity         string `json:"severity,omitempty"`
	Reason           string `json:"reason"`
	// Case is the whitebox case whose test file made a complete check fail.
	Case       string `json:"case,omitempty"`
	Supersedes int    `json:"supersedes"`
	// Inherited is frozen when a SAME_AS finding is accepted: the disposition of
	// the referenced problem it takes over (deferred, waived, notOwed, resolved).
	Inherited string `json:"inherited,omitempty"`
}

// returnedPlace is the place of the case set that a judgment of a failed
// execution or complete check returns to its designer.
func (f *ValidationFinding) returnedPlace(a FindingResolution) string {
	if f.ExecutionFailure == nil || a.Decision != FindingDismissed {
		return ""
	}
	if f.ExecutionFailure.Place != "" {
		return f.ExecutionFailure.Place
	}
	return qa.ReviewPlace(qa.ReviewCase, a.Case)
}

// caseKind is the kind of cases that a failure of the target can be returned to.
// Whitebox cases bring the test files that a complete check runs.
func (target *ValidationTarget) caseKind() qa.ReviewKind {
	if target.Kind == validationTargetCheck {
		return qa.ReviewWhitebox
	}
	return target.Mode
}

// noRepairDuty is the repair duty frozen into the record at acceptance.
func (a FindingResolution) noRepairDuty() bool {
	return a.Decision == FindingDismissed || a.Decision == FindingDeferred || a.Inherited != ""
}

type ValidationProblem struct {
	ResolvedWave string   `json:"resolvedWave,omitempty"`
	ID           string   `json:"id"`
	FindingIDs   []string `json:"findingIds"`
}

// ValidationObservation carries semantic facts. It cannot authorize a retry,
// extra review or repair, a THAW, or an error disposition on the user's behalf.
type ValidationObservation struct {
	Gate                string              `json:"gate,omitempty"`
	Kind                string              `json:"kind"`
	RequirementRevision string              `json:"requirementRevision,omitempty"`
	Document            string              `json:"document,omitempty"`
	Mode                qa.ReviewKind       `json:"mode,omitempty"`
	Decision            string              `json:"decision,omitempty"`
	Reason              string              `json:"reason,omitempty"`
	AffectedCases       []string            `json:"affectedCases,omitempty"`
	Findings            []FindingResolution `json:"findings,omitempty"`
	Rulings             []FindingJudgment   `json:"rulings,omitempty"`
	InputDigest         string              `json:"inputDigest,omitempty"`
}

// CandidateArtifact applies only its declared test paths from the immutable
// source tree. A declared path absent from that tree is a deletion. Production
// paths come from CandidateParameters.Base, never from the artifact source.
type CandidateArtifact struct {
	Identity string   `json:"identity"`
	Paths    []string `json:"paths"`
}
type CandidateParameters struct {
	TestFiles           []string                            `json:"testFiles,omitempty"`
	RepairTask          *TaskKey                            `json:"repairTask,omitempty"`
	Integration         *IntegrationParameters              `json:"integration,omitempty"`
	Promotion           *PromotionParameters                `json:"promotion,omitempty"`
	WorkspaceID         string                              `json:"workspaceId,omitempty"`
	ReviewBase          string                              `json:"reviewBase,omitempty"`
	ReviewCases         map[string]string                   `json:"reviewCases,omitempty"`
	SourceTasks         []TaskKey                           `json:"sourceTasks,omitempty"`
	SourceResults       map[string]string                   `json:"sourceResults,omitempty"`
	DesignTasks         map[qa.ReviewKind]TaskKey           `json:"designTasks,omitempty"`
	RouteScope          string                              `json:"routeScope,omitempty"`
	QAArtifacts         map[qa.ReviewKind]CandidateArtifact `json:"qaArtifacts,omitempty"`
	Stage               string                              `json:"stage"`
	RequirementRevision string                              `json:"requirementRevision"`
	Generation          uint64                              `json:"generation"`
	Base                string                              `json:"base,omitempty"`
	Paths               []string                            `json:"paths"`
	CaseVersions        map[qa.ReviewKind]string            `json:"caseVersions,omitempty"`
	Finalize            bool                                `json:"finalize"`
}

// GateReviewView is the trusted adapter's ownership evidence for the entire
// issued ReviewBase-to-candidate range. Test ownership uses available native
// facts and accepted independent review bound to the exact QA artifact.
// Unjudged ownership remains visible. A nil view means evidence is unavailable,
// while an empty list confirms that the complete range has no exclusions.
type GateReviewView struct {
	TestOwnedPaths []string `json:"testOwnedPaths"`
}

type CandidateEvidence struct {
	InputOwnership   map[string]bool                `json:"inputOwnership,omitempty"`
	Integration      *IntegrationEvidence           `json:"integration,omitempty"`
	ChildViews       map[string]ChildValidationView `json:"childViews,omitempty"`
	Promotion        *CandidatePromotionReceipt     `json:"promotion,omitempty"`
	Changes          []vcs.Change                   `json:"changes,omitempty"`
	WorkspaceID      string                         `json:"workspaceId,omitempty"`
	GateView         *GateReviewView                `json:"gateView,omitempty"`
	ParametersDigest string                         `json:"parametersDigest"`
	Identity         string                         `json:"identity"`
	Digest           string                         `json:"digest"`
	Paths            []string                       `json:"paths"`
	// These flags cover the assembled QA artifacts, using their accepted
	// independent judgment and exact native entries, not the development range.
	TestOnly            bool `json:"testOnly"`
	ProductionViewEqual bool `json:"productionViewEqual"`
}

type ValidationRequest struct {
	Binding       WorkBinding     `json:"binding"`
	Obligations   []string        `json:"obligations,omitempty"`
	Remedies      []string        `json:"remedies,omitempty"`
	Kind          string          `json:"kind"`
	Target        string          `json:"target"`
	Mode          qa.ReviewKind   `json:"mode,omitempty"`
	Category      string          `json:"category,omitempty"`
	AffectedCases []string        `json:"affectedCases,omitempty"`
	Digest        string          `json:"digest"`
	StateRevision uint64          `json:"stateRevision"`
	Summary       json.RawMessage `json:"summary,omitempty"`
}
type ValidationDecision struct {
	Obligations   []string `json:"obligations,omitempty"`
	Remedy        string   `json:"remedy,omitempty"`
	Reason        string   `json:"reason"`
	Digest        string   `json:"digest"`
	StateRevision uint64   `json:"stateRevision"`
}

func (request *ValidationRequest) IsQAArtifactRepair() bool {
	return request != nil && request.Kind == validationRequestQAArtifactRepair
}

func validationHandler(step definition.CompiledStep) string {
	p, ok := step.Payload.(definition.CompiledAgentStep)
	if !ok {
		return ""
	}
	switch p.Handler {
	case definition.HandlerDevelopmentPlan, definition.HandlerDevelopmentBatch, definition.HandlerMergeResolve, definition.HandlerQADesign, definition.HandlerQAReview, definition.HandlerQAExecution, definition.HandlerValidationObservation, definition.HandlerGate, definition.HandlerRepair, definition.HandlerRepairVerify:
		return string(p.Handler)
	}
	return ""
}
func pipelineStep(cd *definition.CompiledDefinition, handler string) (definition.CompiledStep, bool) {
	for _, step := range cd.Steps {
		if validationHandler(step) == handler {
			return step, true
		}
	}
	return definition.CompiledStep{}, false
}
func pipelineEnabled(cd *definition.CompiledDefinition) bool {
	_, ok := pipelineStep(cd, definition.HandlerDevelopmentBatch)
	return ok
}
func pipelineTask(cd *definition.CompiledDefinition, handler, scope string) TaskKey {
	step, _ := pipelineStep(cd, handler)
	return TaskKey{Node: step.Header.NodeID, Step: step.Header.ID, Scope: scope}
}
func (s *State) currentValidationWave() *ValidationWave {
	if s.Validation == nil || len(s.Validation.Waves) == 0 {
		return nil
	}
	return &s.Validation.Waves[len(s.Validation.Waves)-1]
}
func (s *State) validationKinds() []qa.ReviewKind {
	if !s.FlowNodeEnabled("qa") {
		return nil
	}
	var kinds []qa.ReviewKind
	for _, g := range s.SelectedGates {
		if kind := gateReviewKind(g); kind != "" {
			kinds = append(kinds, kind)
		}
	}
	slices.Sort(kinds)
	return kinds
}

// routeHasNoQAModes reports that the selected flow and route have no active QA.
func (s *State) routeHasNoQAModes() bool {
	return len(s.validationKinds()) == 0
}

// qaRole reports a QA role, which takes one of the run's QA capacity slots.
func qaRole(handler string) bool {
	return handler == definition.HandlerQADesign || handler == definition.HandlerQAReview || handler == definition.HandlerQAExecution
}

func (s *State) validationRole(key TaskKey, cd *definition.CompiledDefinition) string {
	for _, step := range cd.Steps {
		if step.Header.ID == key.Step {
			return validationHandler(step)
		}
	}
	return ""
}
func (s *State) validationMode(key TaskKey) qa.ReviewKind {
	key = s.sourceValidationTask(key)
	parts := strings.Split(key.Scope, ":")
	if len(parts) < 2 {
		return ""
	}
	mode := qa.ReviewKind(parts[1])
	if slices.Contains(s.validationKinds(), mode) {
		return mode
	}
	return ""
}

// reopensCaseDesign reports a decision that reopened the design of a case set
// and that no review has answered yet.
func reopensCaseDesign(r *ValidationRequest, d RecordedDecision, mode qa.ReviewKind, reviews int) bool {
	if !qaArtifactReopenApproved(r, d.Choice) || r.Mode != mode {
		return false
	}
	original := requestCaseSet(r)
	return original != nil && len(original.ReviewHistory) == reviews
}

func (s *State) validationBinding(key TaskKey, cd *definition.CompiledDefinition) WorkBinding {
	v := s.Validation
	if v == nil {
		return WorkBinding{Task: key}
	}
	b := WorkBinding{RequirementRevision: v.RequirementRevision, Generation: v.Generation, RouteScope: s.validationRouteDigest(s.RouteConfirmed), Task: key}
	if _, target := s.repairGateTarget(key); target != nil {
		if gate, ok := s.repairGateBinding(key, s.repairWork()); ok {
			if r := s.taskResource(key, cd); r.Status == resourceReady {
				gate.WorkspaceID = r.ID
			}
			return gate
		}
	}
	role := s.validationRole(key, cd)
	if role == definition.HandlerQADesign {
		if repair, ok := s.qaCommandRepair(key, cd); ok {
			return repair.binding
		}
	}
	if role == definition.HandlerDevelopmentPlan {
		b.RouteScope = ""
		return b
	}
	if role == definition.HandlerValidationObservation {
		if input := s.validationObservationInput(); input != nil && s.sourceValidationTask(key) == observationTask(cd, input) {
			b.WaveID, b.Candidate = input.WaveID, input.Candidate.Identity
		}
		if r := s.taskResource(key, cd); r.Status == resourceReady {
			b.WorkspaceID = r.ID
		}
		return b
	}
	if role == definition.HandlerRepairVerify {
		if context, ok := s.repairComparisonContext(key, cd); ok {
			return context.binding
		}
	}
	if role == definition.HandlerMergeResolve {
		if params, ready := s.nextIntegrationParameters(cd); ready && params.Integration != nil {
			b.Candidate, b.CaseVersion = params.Base, params.Integration.StartAction
		}
	}
	if role == definition.HandlerDevelopmentBatch {
		if request, _, batch, ok := s.developmentBatch(key, cd); ok {
			b.PlanRequest, b.BatchID = request, batch.ID
			if issued, revision := s.issuedBinding(key); revision != 0 {
				b.RequirementRevision = issued.RequirementRevision
			}
		}
	}
	mode := s.validationMode(key)
	if set := v.Sets[mode]; set != nil {
		b.CaseVersion = set.Version
	}
	if role != definition.HandlerDevelopmentBatch && role != definition.HandlerMergeResolve && !(role == definition.HandlerQADesign && (mode == qa.ReviewBlackbox || mode == qa.ReviewMerge)) {
		b.Candidate = s.DevelopmentSnapshot()
		if v.Candidate != nil {
			b.Candidate = v.Candidate.Identity
		}
	}
	if role == definition.HandlerQAReview {
		if set := v.Sets[mode]; set != nil {
			if source, carried := s.carriedReviewSource(mode); carried && key == s.reviewTask(mode, b.Generation, set.Version, cd) {
				b.Generation = source.Generation
			}
			if set.Candidate != "" {
				b.Candidate = set.Candidate
			}
		}
	}
	if role == definition.HandlerRepair {
		for _, work := range s.repairWork() {
			if work.task == key {
				b.PureP2 = work.wave.Repair.PureP2 || work.pureP2
				b.WaveID, b.Candidate = work.wave.ID, work.wave.Candidate.Identity
				if work.previous != nil {
					_, prior, ok := s.repairSource(work.previous.Validation.Binding.Task)
					if ok {
						b.Candidate = prior.Identity
					}
				}
				if len(s.repairMembers(work.wave)) == 1 && s.requirementRevisionForTask(work.task) != "" {
					b.Candidate = s.DevelopmentSnapshot()
				}
				b.PlanRequest = work.planAction
				if work.batch != nil {
					b.BatchID = work.batch.ID
				}
			}
		}
	}
	if wave := s.currentValidationWave(); wave != nil && (role == definition.HandlerQAExecution || role == definition.HandlerGate) {
		b.WaveID = wave.ID
		b.Candidate = wave.Candidate.Identity
		if target := wave.Targets[key.String()]; target != nil && target.BatchID != "" {
			if batch, known := s.developmentGateBinding(wave, target); known {
				b = batch
			}
		}
	}
	if r := s.taskResource(key, cd); r.Status == resourceReady {
		b.WorkspaceID = r.ID
	}
	return b
}

// issuedBinding is the binding and revision of the task's latest dispatch.
func (s *State) issuedBinding(key TaskKey) (binding WorkBinding, issued uint64) {
	for action, b := range s.DispatchBindings {
		if revision := s.DispatchIssueRevisions[action]; b.Task == key && revision > issued {
			binding, issued = b, revision
		}
	}
	return binding, issued
}

// A design obligation advances only after an accepted design result. Manifest
// content, review rounds and failed execution attempts do not identify it.
func (s *State) nextDesignScope(mode qa.ReviewKind, cd *definition.CompiledDefinition) string {
	completed := 0
	for _, result := range s.Results {
		if result.Outcome != OutcomePass || result.Validation == nil || result.Validation.Status != OutcomePass || result.Validation.Manifest == nil {
			continue
		}
		key := result.Validation.Binding.Task
		if s.validationRole(key, cd) == definition.HandlerQADesign && s.validationMode(key) == mode {
			completed++
		}
	}
	return fmt.Sprintf("%d:%s:%d:%s", s.Validation.Generation, mode, completed+1, s.prewaveScope(mode))
}

func (s *State) validationExecutionReady() bool {
	return s.validationRequirementCurrent() && s.Topology != nil && s.RouteConfirmed
}

func (s *State) projectValidationTasks(view *PlanningState, cd *definition.CompiledDefinition) {
	if !pipelineEnabled(cd) {
		return
	}
	for _, step := range cd.Steps {
		if validationHandler(step) != "" {
			view.RequiredTasks[step.Header.ID] = nil
		}
	}
	s.projectDevelopmentPlanTasks(view, cd)
	if !s.validationExecutionReady() {
		return
	}
	v := s.Validation
	add := func(handler, scope string, blocked bool) {
		key := s.validationRequiredTask(pipelineTask(cd, handler, scope), s.currentValidationWave(), cd)
		blocked = blocked || !s.workspaceReady(key, cd)
		reason := WaitReason("")
		if blocked {
			reason = WaitDependencies
		}
		if retry, ok := s.EndedAttempts()[key]; ok && s.stoppedWork(retry) != nil {
			reason = WaitCapacity
		}
		view.RequiredTasks[key.Step] = append(view.RequiredTasks[key.Step], RequiredTask{Task: key, BlockedBy: reason})
	}
	if input := s.validationObservationInput(); input != nil {
		if _, registered := pipelineStep(cd, definition.HandlerValidationObservation); registered {
			add(definition.HandlerValidationObservation, observationTask(cd, input).Scope, false)
		}
	}
	s.projectDevelopmentTasks(view, cd)
	s.projectRepairGates(view, cd)
	s.projectRepairComparisons(view, cd)
	if p, ready := s.nextIntegrationParameters(cd); ready && p.Integration.StartAction != "" && len(s.conflictInput(p.Integration.StartAction).Evidence.Conflicts) > 0 && s.integrationResolution(p.Integration.StartAction) == nil {
		add(definition.HandlerMergeResolve, p.Integration.StartAction, false)
	}
	for _, mode := range s.validationKinds() {
		set := v.Sets[mode]
		if s.caseSetWaiver(mode) != "" {
			continue
		}
		if set == nil {
			if mode == qa.ReviewBlackbox || mode == qa.ReviewMerge || s.whiteboxAuthoringEstablished(cd) {
				add(definition.HandlerQADesign, s.nextDesignScope(mode, cd), false)
			}
			continue
		}
		switch set.Status {
		case validationDraft, validationThawed:
			// A repair of the same wave comes first: it works against the cases of
			// that wave, and the returned cases are then revised on repaired content.
			wave := s.currentValidationWave()
			awaitsRepair := set.lastReview().Executed && wave != nil && wave.Status == validationRepair
			awaitsImplementation := mode == qa.ReviewWhitebox && !s.whiteboxAuthoringEstablished(cd)
			blocked := awaitsRepair || awaitsImplementation || s.caseSetAwaitsDecision(mode)
			add(definition.HandlerQADesign, s.nextDesignScope(mode, cd), blocked)
		case validationReview:
			if mode == qa.ReviewWhitebox && set.Candidate == "" || s.ApprovedCaseReview(mode) == nil {
				add(definition.HandlerQAReview, s.reviewTask(mode, v.Generation, set.Version, cd).Scope, mode == qa.ReviewWhitebox && set.Candidate == "")
			}
		}
	}
	wave := s.currentValidationWave()
	if wave == nil {
		return
	}
	if wave.Status == validationCollecting && (developmentGateWave(wave) || len(wave.IntegratedSlices) > 0 || s.validateCoverageRelations() == nil) {
		for _, target := range wave.Targets {
			if target.Kind == validationTargetCheck {
				continue
			}
			if executionPending(target.Status) {
				handler := definition.HandlerGate
				if target.Kind == validationTargetQA {
					handler = definition.HandlerQAExecution
					failed, _ := s.unrunnableCases(target, cd)
					for _, task := range s.qaCommandRepairTasks(target, cd) {
						add(definition.HandlerQADesign, task.Scope, len(failed) != 0)
					}
				}
				add(handler, target.Task.Scope, (target.Kind == validationTargetQA && !s.qaComparisonReady(target, cd)) || (target.Kind == validationTargetQA && wave.Scope == qa.ScopeAffected && len(target.RequiredCases) == 0) || target.GateImpact != nil && target.GateImpact.Decision == "")
			}
		}
	}
	for _, member := range s.repairWork() {
		if member.result != nil {
			continue
		}
		work := &member
		blocked := !s.workspaceReady(work.task, cd) || !s.repairReady(work) || s.validationDispositionBlocked(work.wave) || s.repairRoundBlocked(work)
		reason := WaitReason("")
		if blocked {
			reason = WaitDependencies
		}
		view.RequiredTasks[work.task.Step] = append(view.RequiredTasks[work.task.Step], RequiredTask{Task: work.task, BlockedBy: reason})
	}
}

func (s *State) coverageBinding() qa.SourceBinding {
	revision := s.Validation.RequirementRevision
	b := qa.SourceBinding{RunID: s.RunID, RequirementRevision: revision, SolutionRevision: revision}
	if receipt := s.CurrentIntakeConfirmation(); receipt != nil {
		b.SolutionRevision = receipt.SolutionRevision
	}
	return b
}

func (s *State) coverageContract(candidate *qa.ValidationCandidate) qa.CoverageContract {
	return s.coverageContractFor(s.coverageBinding(), candidate)
}

func (s *State) coverageContractFor(b qa.SourceBinding, candidate *qa.ValidationCandidate) qa.CoverageContract {
	c := qa.CoverageContract{RequiredSources: qa.RequiredSources{Binding: b}, SelectedKinds: s.validationKinds(), Candidate: candidate}
	for _, req := range s.Validation.Document.Requirements {
		c.RequiredSources.Sources = append(c.RequiredSources.Sources, qa.RequiredSource{SourceID: req.ID, Category: qa.ProductRequirement, Applicability: qa.QAApplicability})
	}
	if inventory := s.confirmedCoverage(); inventory != nil {
		c.RequiredSources.Sources = append(c.RequiredSources.Sources, inventory.Sources...)
		c.AlternativeVerifications = inventory.Alternatives
	}
	c.Manifests = s.coverageManifests(c.SelectedKinds)
	return c
}

func (s *State) coverageManifests(kinds []qa.ReviewKind) []qa.AcceptanceManifest {
	var manifests []qa.AcceptanceManifest
	for _, mode := range kinds {
		if set := s.Validation.Sets[mode]; set != nil {
			manifests = append(manifests, set.Manifest)
		}
	}
	return manifests
}

func (s *State) validationRouteDigest(confirmed bool) string {
	gates := slices.Clone(s.SelectedGates)
	slices.Sort(gates)
	disabled := []string{}
	if s.FlowSelection != nil {
		disabled = append(disabled, s.FlowSelection.Disabled...)
	}
	slices.Sort(disabled)
	return digestOfCanonical(struct {
		Confirmed bool
		Gates     []string
		Topology  *TopologyBinding
		Disabled  []string
	}{confirmed, gates, s.Topology, disabled})
}

func (s *State) completedValidationWaves() int {
	n := 0
	if s.Validation != nil {
		for _, wave := range s.Validation.Waves {
			if wave.Counted {
				n++
			}
			n += s.repairBusinessRounds(&wave, "")
		}
	}
	return n
}
func sortedTargetKeys(w *ValidationWave) []string {
	return slices.Sorted(maps.Keys(w.Targets))
}

func (s *State) validationWave(id string) *ValidationWave {
	return s.Validation.wave(id)
}

func (v *Validation) wave(id string) *ValidationWave {
	if v == nil {
		return nil
	}
	for i := range v.Waves {
		if v.Waves[i].ID == id {
			return &v.Waves[i]
		}
	}
	return nil
}

func (s *State) validationWaveForTask(key TaskKey) *ValidationWave {
	if s.Validation == nil {
		return nil
	}
	for i := range s.Validation.Waves {
		if s.Validation.Waves[i].target(key.String()) != nil {
			return &s.Validation.Waves[i]
		}
	}
	return nil
}

func qaArtifactReopenApproved(request *ValidationRequest, choice AskOptionID) bool {
	return request != nil && choice == "approve" && (request.Kind == validationRequestThaw || request.Kind == validationRequestQAArtifactRepair)
}

func validationTargetSettled(status string) bool {
	return status == OutcomePass || status == OutcomeFail || status == validationDisposed || status == validationAuthorizedSkip
}

func (s *State) manifestBinding(mode qa.ReviewKind, sources qa.SourceBinding) qa.ManifestBinding {
	return qa.ManifestBinding{SourceBinding: sources, ReviewKind: mode, RouteScope: s.validationRouteDigest(s.RouteConfirmed), TopologyScope: digestOfCanonical(s.Topology)}
}

func gateReviewKind(gate string) qa.ReviewKind {
	switch gate {
	case settings.BlackboxQAID:
		return qa.ReviewBlackbox
	case settings.WhiteboxQAID:
		return qa.ReviewWhitebox
	case settings.MergeQAID:
		return qa.ReviewMerge
	}
	return ""
}

// Validation and candidate vocabulary is shared by planning and receipt admission.
const (
	validationContinue                           = "CONTINUE"
	sliceStatusAborted                           = "ABORTED"
	validationPending                            = "PENDING"
	validationDisposed                           = "DISPOSED"
	validationAuthorizedSkip                     = "AUTHORIZED_SKIP"
	validationComplete                           = "COMPLETE"
	validationInvalidated                        = "INVALIDATED"
	validationRepaired                           = "REPAIRED"
	validationCollecting                         = "COLLECTING"
	validationAdjudicating                       = "ADJUDICATING"
	validationRepair                             = "REPAIR"
	validationDraft                              = "DRAFT"
	validationReview                             = "REVIEW"
	validationFrozen                             = "FROZEN"
	validationThawed                             = "THAWED"
	candidateStagePromotion                      = "PROMOTION"
	candidateStageMergeStart                     = "MERGE_START"
	candidateStageMergeFinish                    = "MERGE_FINISH"
	candidateStageDevelopment                    = "DEVELOPMENT"
	candidateStageAuthoring                      = "AUTHORING"
	candidateStageCheckSource                    = "CHECK_SOURCE"
	candidateStageQAArtifact                     = "QA_ARTIFACT"
	candidateStageReviewReady                    = "REVIEW_READY"
	validationRequestRetry                       = "RETRY"
	validationRequestThaw                        = "THAW"
	validationRequestQAArtifactRepair            = "QA_ARTIFACT_REPAIR"
	validationRequestValidationDetailDisposition = "VALIDATION_DETAIL_DISPOSITION"
	validationRequestQARetry                     = "QA_RETRY"
	validationRequestDispose                     = "DISPOSE"
	validationRequestRequestRequirementChange    = "REQUEST_REQUIREMENT_CHANGE"
	validationTargetQA                           = "QA"
	validationTargetGate                         = "GATE"
	validationTargetCheck                        = "CHECK"
)
