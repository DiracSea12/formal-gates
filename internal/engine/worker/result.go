package worker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/requirement"
)

const (
	BlockingMaterialContamination = "MATERIAL_CONTAMINATION"
	missingConfirmedDecision      = "MISSING_CONFIRMED_DECISION"
)

var qaReviewBlockingFacts = []string{BlockingMaterialContamination, missingConfirmedDecision, "MISSING_NATIVE_COMPARISON"}
var qaDesignBlockingFacts = []string{BlockingMaterialContamination, missingConfirmedDecision, workflow.BlockingHostPermissionDenied}
var qaCommandBlockingFacts = []string{BlockingMaterialContamination, missingConfirmedDecision, "TOOL_UNAVAILABLE", workflow.BlockingHostPermissionDenied}
var hostBlockingFacts = []string{workflow.BlockingHostPermissionDenied}

const hostPermissionDeniedDescription = "Set HOST_PERMISSION_DENIED only when the execution environment's permissions or sandbox refused an operation this duty requires. Quote the refused command or operation and its original error verbatim in interruptionReason. Do not retry the operation and do not request elevated permissions; the user decides how to continue."

var errIncompleteDesign = errors.New("QA 设计未完成。请在当前职责内提交可执行的用例或修订，明确取证方法和判据。黑盒和合并用例写明公开入口、前置与步骤，白盒用例给出测试引用或操作。设计阶段无需先实跑。仅当已签发材料受污染或无法读取、缺少已确认的决策、宿主拒绝本职责所需操作时，才报告对应的 blockingFact 和原始事实。")

func designingCases(role any) bool {
	_, design := role.(*Design)
	return design
}

func requiresQACommandEvidence(input workflow.WorkerInput) bool {
	return input.Handler == definition.HandlerQAExecution
}

// interruptionBlockingFacts is the closed set of structured causes a duty's
// interruption may report.
func interruptionBlockingFacts(input workflow.WorkerInput, role any) []string {
	if _, review := role.(*CaseReview); review {
		return qaReviewBlockingFacts
	}
	if designingCases(role) {
		return qaDesignBlockingFacts
	}
	if requiresQACommandEvidence(input) {
		return qaCommandBlockingFacts
	}
	return hostBlockingFacts
}

type DevelopmentContinuation struct {
	Commands      []string `json:"commands,omitempty"`
	Summary       string   `json:"summary"`
	RemainingWork string   `json:"remainingWork"`
}
type Repair struct {
	Completion        *Completion  `json:"completion,omitempty"`
	Summary           string       `json:"summary,omitempty"`
	AffectedCases     []int        `json:"affectedCases,omitempty"`
	GranularityReview *Granularity `json:"granularityReview,omitempty"`
	Requirements      []string     `json:"requirements,omitempty"`
}
type DevelopmentPlan struct {
	GranularityReview *Granularity `json:"granularityReview"`
}
type Design struct {
	DesignManifest
	Answers    []Answer `json:"answers,omitempty"`
	Checkpoint bool     `json:"checkpoint,omitempty"`
}

// Only the issued correction carries an editable case recipe. Its receipt
// identifies one reported operation, while replacement covers the whole call.
func commandRepairRecipe(input workflow.WorkerInput) []qa.Operation {
	v := input.Validation
	if input.Handler != definition.HandlerQADesign || v.Binding.QACommandIssue == "" || len(v.CommandCases) != 1 ||
		len(v.ExecutionFacts) != 1 || len(v.ExecutionFacts[0].Operations) != 1 {
		return nil
	}
	fact := v.ExecutionFacts[0].Operations[0]
	if fact.ActionID != v.Binding.QACommandIssue || !fact.IsCaseRecipe() || fact.Parameters.QA.CaseID != v.CommandCases[0] {
		return nil
	}
	return fact.Parameters.QA.Recipe
}

type CommandBindings struct {
	Commands []CallOperations `json:"commands"`
}

// CallOperations supplies one issued call under the approved number of its case
// or shared step.
type CallOperations struct {
	Case       int               `json:"case,omitempty"`
	SharedStep int               `json:"sharedStep,omitempty"`
	Operations []OperationChange `json:"operations"`
}

type ExecutionJudgments struct {
	Execution
	Findings           []Finding        `json:"findings,omitempty"`
	CommandIssues      []QACommandIssue `json:"commandIssues,omitempty"`
	InterruptionReason string           `json:"interruptionReason,omitempty"`
}
type QACommandIssue struct {
	Case      int    `json:"case"`
	Operation int    `json:"operation"`
	Reason    string `json:"reason"`
}
type Gate struct {
	Findings     []Finding             `json:"findings"`
	Requirements []RequirementDecision `json:"requirements,omitempty"`
}
type RequirementDecision struct {
	Status   string `json:"status"`
	Evidence string `json:"evidence"`
	Findings []int  `json:"findings,omitempty"`
}
type ConflictResolution struct {
	Summary string `json:"summary"`
}

// decodedResult is the role-selected assembly input, never a model wire format.
type decodedResult struct {
	BlockingFact         string
	Review               *Review
	Validation           *decodedValidation
	Granularity          *developmentplan.GranularityReview
	UnresolvedReferences *developmentplan.ProposalReferences
}
type Granularity struct {
	changes          *GranularityChange
	Reason           string    `json:"reason"`
	Batches          []Batch   `json:"batches"`
	VerificationTier string    `json:"verificationTier"`
	CheckpointGroups [][]int   `json:"checkpointGroups,omitempty"`
	CheckpointReason string    `json:"checkpointReason,omitempty"`
	Removed          []Removal `json:"removed,omitempty"`
}

// Removal explains a reused-plan batch absent from batches (reuse) or a route
// draft unit no batch carries (draft), such as a unit merged into another.
type Removal struct {
	Reuse  int    `json:"reuse,omitempty"`
	Draft  int    `json:"draft,omitempty"`
	Reason string `json:"reason"`
}
type Batch struct {
	ExecutionRequirements []string `json:"executionRequirements,omitempty"`
	Reuse                 int      `json:"reuse,omitempty"`
	Draft                 int      `json:"draft,omitempty"`
	Reason                string   `json:"reason,omitempty"`
	changes               *BatchChange
	Owner                 *int        `json:"owner,omitempty"`
	DependsOn             []int       `json:"dependsOn,omitempty"`
	Subtasks              []Subtask   `json:"subtasks"`
	Deliverable           string      `json:"deliverable"`
	PublicEntry           string      `json:"publicEntry"`
	Artifacts             []Location  `json:"artifacts,omitempty"`
	NewArtifacts          []string    `json:"newArtifacts,omitempty"`
	Interfaces            string      `json:"interfaces"`
	StateBoundary         string      `json:"stateBoundary"`
	Risk                  string      `json:"risk"`
	DoD                   []Criterion `json:"dod"`
	Requirements          []int       `json:"requirements,omitempty"`
	Checks                []Check     `json:"checks,omitempty"`
	Rollback              string      `json:"rollback"`
	Recovery              string      `json:"recovery"`
	Handoff               string      `json:"handoff"`
	ContextCost           string      `json:"contextCost"`
	Spike                 bool        `json:"spike,omitempty"`
}
type Subtask struct {
	Reuse       int    `json:"reuse,omitempty"`
	Description string `json:"description"`
}
type Criterion struct {
	Reuse       int    `json:"reuse,omitempty"`
	Description string `json:"description"`
}
type Check struct {
	Reuse   int    `json:"reuse,omitempty"`
	Purpose string `json:"purpose,omitempty"`
	Goal    string `json:"goal,omitempty"`
	Command string `json:"command,omitempty"`
}

type Completion struct {
	DoD          []string `json:"dod"`
	Handoff      string   `json:"handoff"`
	Requirements []string `json:"requirements,omitempty"`
}
type Review struct {
	GranularityReview *Granularity `json:"granularityReview,omitempty"`
	Message           string       `json:"message,omitempty"`
	Findings          []Finding    `json:"findings"`
}
type Finding struct {
	Title             string                     `json:"title"`
	Severity          string                     `json:"severity"`
	SeverityRationale string                     `json:"severityRationale,omitempty"`
	Category          string                     `json:"category,omitempty"`
	Requirement       string                     `json:"requirement,omitempty"`
	NormalPath        string                     `json:"normalPath,omitempty"`
	ActualError       string                     `json:"actualError"`
	DeferralImpact    string                     `json:"deferralImpact"`
	SuggestedChange   string                     `json:"suggestedChange"`
	Verification      review.FindingVerification `json:"verification,omitempty"`
	Message           string                     `json:"message"`
	Locations         []Location                 `json:"locations,omitempty"`
}
type Development struct {
	Commands      []string    `json:"commands,omitempty"`
	RemainingWork string      `json:"-"`
	Completion    *Completion `json:"completion,omitempty"`
	Summary       string      `json:"summary"`
}

type decodedValidation struct {
	Observations        *ObservationJudgments
	RepairVerification  *Execution
	Status              string
	GranularityReview   *Granularity
	Resolution          *workflow.ConflictResolution
	Development         *Development
	RepairAffectedCases []int
	QACommands          []workflow.QACaseOperations
	QACommandIssues     []QACommandIssue
	Manifest            *designDelta
	Review              *CaseReview
	Execution           *Execution
	Checkpoint          bool
	Findings            []Finding
	Requirements        []RequirementDecision
	RequirementEvidence []string
}
type DesignManifest struct {
	Replace           bool                 `json:"replace,omitempty"`
	RemoveCases       []int                `json:"removeCases,omitempty"`
	RemoveSharedSteps []int                `json:"removeSharedSteps,omitempty"`
	SharedSteps       []DesignedSharedStep `json:"sharedSteps,omitempty"`
	Cases             []DesignedCase       `json:"cases"`
	Coverage          [][]int              `json:"coverage"`
}
type DesignedSharedStep struct {
	changes     *SharedStepChange
	Artifacts   []string       `json:"artifacts,omitempty"`
	Independent bool           `json:"independent,omitempty"`
	Step        int            `json:"step,omitempty"`
	Procedure   string         `json:"procedure"`
	Operations  []qa.Operation `json:"operations,omitempty"`
	Files       *[]Location    `json:"files,omitempty"`
}
type TestSelection struct {
	Read   int `json:"read"`
	Symbol int `json:"symbol"`
}
type DesignedCase struct {
	changes       *CaseChange
	Case          int            `json:"case,omitempty"`
	Files         *[]Location    `json:"files,omitempty"`
	Operations    []qa.Operation `json:"operations,omitempty"`
	Scenario      string         `json:"scenario"`
	SharedSteps   []int          `json:"sharedSteps,omitempty"`
	PublicEntry   string         `json:"publicEntry,omitempty"`
	Preconditions string         `json:"preconditions,omitempty"`
	Steps         string         `json:"steps,omitempty"`
	Oracle        string         `json:"oracle"`
	Test          *TestSelection `json:"test,omitempty"`
}

// Answer responds to one finding of the review by its kind and number.
type Answer struct {
	Kind   qa.ReviewGroup `json:"kind"`
	Entry  int            `json:"entry"`
	Accept bool           `json:"accept"`
	Reason string         `json:"reason"`
}
type designDelta struct {
	qa.AcceptanceManifest
	qa.QADesignChange
	Coverage map[string][]string
	Answers  []qa.CaseAnswer
}
type Decision struct {
	Basis           string            `json:"basis,omitempty"`
	Status          qa.DecisionStatus `json:"status"`
	Reason          string            `json:"reason"`
	Entry           int               `json:"entry"`
	Evidence        string            `json:"evidence,omitempty"`
	DeferralImpact  string            `json:"deferralImpact,omitempty"`
	SuggestedChange string            `json:"suggestedChange,omitempty"`
	Trial           int               `json:"trial,omitempty"`
	run             string
}
type CaseReview struct {
	SourceDecisions     []Decision `json:"sourceDecisions"`
	PointDecisions      []Decision `json:"pointDecisions"`
	CaseDecisions       []Decision `json:"caseDecisions"`
	SharedStepDecisions []Decision `json:"sharedStepDecisions,omitempty"`
}
type Execution struct {
	Records []Observation `json:"records"`
}
type Observation struct {
	Case       int                `json:"case"`
	Comparison string             `json:"comparison"`
	Result     qa.ExecutionStatus `json:"result"`
}

// InvalidResult binds program rejection to the original issued input and output.
func InvalidResult(input workflow.WorkerInput, eventID workflow.EventID, digest, reason string) (workflow.Event, error) {
	event, err := workflow.NewInvalidWorkerResultEvent(eventID, input.Pending.ActionID, input.Provider, digest, reason)
	if err != nil {
		return workflow.Event{}, err
	}
	event.Result.SourceResult = SubmissionSource(input)
	return event, event.Validate()
}

// reviewEvidence binds parsed business facts to their original review input.
func reviewEvidence(input workflow.WorkerInput, value *Review, plan *developmentplan.GranularityReview, facts []LocationFact) (*workflow.ReviewResultEvidence, error) {
	items, err := NormalizeFindings(value.Findings, facts, input)
	if err != nil {
		return nil, err
	}
	return &workflow.ReviewResultEvidence{Action: input.Review.Action, DispatchID: input.Pending.ActionID, RequirementRevision: input.Review.RequirementRevision, AuthorizationID: input.Review.AuthorizationID, GranularityReview: plan, Status: FindingStatus(value.Findings), Message: value.Message, Findings: items}, nil
}

func DecodeResultWithFacts(input workflow.WorkerInput, eventID workflow.EventID, raw []byte, originalDigest string, paths []string, locationFacts []LocationFact) (workflow.Event, error) {
	value, interruption, err := decodeRoleBody(input, raw, locationFacts)
	if errors.Is(err, errIncompleteDesign) {
		return InvalidResult(input, eventID, originalDigest, err.Error())
	}
	if err != nil {
		return workflow.Event{}, err
	}
	if originalDigest == "" {
		return workflow.Event{}, fmt.Errorf("verified native original output digest is required")
	}
	if input.Handler == definition.HandlerQAReview && interruption != "" && value.BlockingFact == "" {
		return InvalidResult(input, eventID, originalDigest, "QA 用例审查未给出逐项结论："+interruption+"。当前职责需要完整判断，或报告材料污染、缺少已确认决策等阻止判断的结构化事实。请在原职责内重新提交。")
	}
	value.Granularity, value.UnresolvedReferences, err = proposedPlan(input, value, paths, locationFacts)
	if err != nil {
		if value.Granularity != nil {
			invalid, invalidErr := InvalidResult(input, eventID, originalDigest, err.Error())
			if invalidErr != nil {
				return workflow.Event{}, invalidErr
			}
			if value.Review != nil {
				body, bodyErr := reviewEvidence(input, value.Review, value.Granularity, locationFacts)
				if bodyErr != nil {
					return workflow.Event{}, bodyErr
				}
				invalid.Result.Review = body
			} else if value.Validation != nil {
				invalid.Result.Validation = &workflow.ValidationResult{Binding: input.Validation.Binding, Status: workflow.OutcomePass, GranularityReview: value.Granularity}
			}
			invalid.Result.UnresolvedReferences = value.UnresolvedReferences
			return invalid, err
		}
		return workflow.Event{}, err
	}
	payload := workflow.WorkerResultPayload{ActionID: input.Pending.ActionID, Provider: input.Provider, PayloadDigest: originalDigest, Outcome: workflow.OutcomePass}
	if interruption != "" {
		payload.Outcome = workflow.OutcomeRuntimeError
		payload.FailureClass = definition.FailureAgentRecoverable
		if value.BlockingFact == workflow.BlockingHostPermissionDenied {
			payload.FailureClass = definition.FailureUserActionRequired
		}
		payload.InterruptionReason, payload.BlockingFact = interruption, value.BlockingFact
	}
	payload.SourceResult = SubmissionSource(input)
	if value.Review != nil {
		if input.Review == nil || value.Validation != nil {
			return workflow.Event{}, fmt.Errorf("worker review result has wrong role")
		}
		body, err := reviewEvidence(input, value.Review, value.Granularity, locationFacts)
		if err != nil {
			return workflow.Event{}, err
		}
		payload.Review = body
	}
	if value.Validation != nil {
		if input.Validation == nil || value.Review != nil {
			return workflow.Event{}, fmt.Errorf("worker validation result has wrong role")
		}
		issued := input.Validation
		v := value.Validation
		if v.Development != nil {
			if paths == nil && (input.Handler != definition.HandlerDevelopmentBatch || !missingEditCalls(input)) {
				return workflow.Event{}, fmt.Errorf("development requires original native terminal path facts")
			}
		}
		items, err := NormalizeFindings(v.Findings, locationFacts, input)
		if err != nil {
			return workflow.Event{}, err
		}
		body := workflow.ValidationResult{Status: v.Status, GranularityReview: value.Granularity, Resolution: v.Resolution, Checkpoint: v.Checkpoint, Findings: items}
		body.Binding = issued.Binding
		body.QACommands = v.QACommands
		if input.Handler == definition.HandlerGate {
			body.RequirementResults, err = assembleRequirementDecisions(input.RequirementPoints, v.Requirements, len(items))
			if err != nil {
				return workflow.Event{}, err
			}
		}
		body.Development, _, err = assembleDevelopment(input, v, value.Granularity)
		if err != nil {
			return workflow.Event{}, err
		}
		if body.Development != nil {
			body.Development.Paths = slices.Clone(paths)
		}
		if v.Observations != nil {
			observations, err := assembleObservations(issued.Observation, v.Observations)
			if err != nil {
				return workflow.Event{}, err
			}
			body.Observations = observations
		}
		if source := developmentSource(input); source != nil && body.Development != nil {
			prior := source.Validation.Development
			body.Development.Paths = append(body.Development.Paths, prior.Paths...)
			slices.Sort(body.Development.Paths)
			body.Development.Paths = slices.Compact(body.Development.Paths)
		}
		if v.Manifest != nil && issued.Manifest.Binding.ReviewKind == qa.ReviewWhitebox {
			if paths == nil {
				return workflow.Event{}, fmt.Errorf("whitebox design requires original native terminal path facts")
			}
			body.Development = &workflow.DevelopmentEvidence{Paths: slices.Clone(paths)}
		}
		if err := decodeQAResult(input, v, &body); err != nil {
			return workflow.Event{}, err
		}
		payload.Validation = &body
	}
	if payload.Outcome == workflow.OutcomePass && (input.Review != nil && payload.Review == nil || input.Validation != nil && payload.Validation == nil) {
		return workflow.Event{}, fmt.Errorf("worker result lacks issued role evidence")
	}
	event := workflow.Event{ID: eventID, Kind: workflow.KindWorkerResult, Result: &payload}
	return event, event.Validate()
}

func decodeQAResult(input workflow.WorkerInput, v *decodedValidation, body *workflow.ValidationResult) error {
	switch {
	case v.Manifest != nil:
		return decodeManifestResult(input, v, body)
	case v.Review != nil:
		return decodeCaseReviewResult(input, v, body)
	case v.Execution != nil:
		return decodeExecutionResult(input, v, body)
	case v.RepairVerification != nil:
		return decodeRepairVerificationResult(input, v, body)
	default:
		return nil
	}
}

// decodeExecutionResult converts a QA execution into its whitelisted evidence.
func decodeExecutionResult(input workflow.WorkerInput, v *decodedValidation, body *workflow.ValidationResult) error {
	issued := input.Validation
	if issued.Execution == nil || issued.Whitelist == nil {
		return fmt.Errorf("execution lacks issued whitelist and binding")
	}
	manifests, ids := []qa.AcceptanceManifest{executionManifest(issued)}, issued.ExecutionCaseIDs()
	records, err := observations(v.Execution.Records, manifests, ids)
	if err != nil {
		return err
	}
	if len(records) == 0 && len(v.QACommandIssues) == 0 {
		return fmt.Errorf("records 没有任何对照结果。请先对照已有的执行事实，调用本身有问题的用例填 commandIssues")
	}
	seenIssues := map[string]bool{}
	for position, issue := range v.QACommandIssues {
		place := entryPath("commandIssues", position, issue.Case)
		caseID, err := factCase(issue.Case, manifests, ids)
		if err != nil {
			return fmt.Errorf("%s：%w", place, err)
		}
		index := slices.IndexFunc(issued.ExecutionFacts, func(fact workflow.ExecutionFact) bool { return fact.CaseID == caseID })
		operation, err := selectEntry(issue.Operation, issued.ExecutionFacts[index].Operations)
		if err != nil {
			return fmt.Errorf("%s.operation：%w", place, err)
		}
		if _, compared := records[caseID]; compared || seenIssues[caseID] || !operation.IsCaseRecipe() {
			return fmt.Errorf("%s：只能报告 canRepairInvocation 为 true 的操作，每条用例一项，且这条用例不写 records", place)
		}
		seenIssues[caseID] = true
		body.QACommandIssues = append(body.QACommandIssues, workflow.QACommandIssue{CaseID: caseID, ActionID: operation.ActionID, Reason: issue.Reason})
	}
	report := qa.ExecutionReport{Binding: *issued.Execution}
	report.Binding.ActualCaseIDs = nil
	for _, caseID := range sortedKeys(records) {
		index := slices.IndexFunc(issued.ExecutionFacts, func(fact workflow.ExecutionFact) bool { return fact.CaseID == caseID })
		fact, observation := issued.ExecutionFacts[index], records[caseID]
		if !fact.Comparable() {
			return fmt.Errorf("records：用例 %d 的 canCompare 为 false，不能对照", observation.Case)
		}
		procedure, actual, err := executionComparison(fact, observation, "a preparation or Go test did not actually pass")
		if err != nil {
			return err
		}
		for _, edge := range issued.Whitelist.Entries {
			complete := slices.ContainsFunc(issued.Completed, func(row qa.ExecutionRecord) bool { return row.Matches(edge) })
			if edge.CaseID == caseID && !complete {
				report.Records = append(report.Records, qa.ExecutionRecord{ReviewKind: edge.ReviewKind, SourceID: edge.SourceID, PointID: edge.PointID, CaseID: caseID, Procedure: procedure, Observation: actual, Comparison: observation.Comparison, Result: observation.Result, Provenance: qa.ProvenanceExecuted})
			}
		}
	}
	for _, inherited := range issued.Inherited {
		if !slices.ContainsFunc(issued.Completed, func(row qa.ExecutionRecord) bool { return sameEdge(row, inherited) }) {
			report.Records = append(report.Records, inherited)
		}
	}
	for _, row := range report.Records {
		if !slices.Contains(report.Binding.ActualCaseIDs, row.CaseID) {
			report.Binding.ActualCaseIDs = append(report.Binding.ActualCaseIDs, row.CaseID)
		}
	}
	slices.Sort(report.Binding.ActualCaseIDs)
	for _, edge := range issued.Whitelist.Entries {
		present := func(rows []qa.ExecutionRecord) bool {
			return slices.ContainsFunc(rows, func(row qa.ExecutionRecord) bool { return row.Matches(edge) })
		}
		if !present(report.Records) && !present(issued.Completed) {
			report.NotExecuted = append(report.NotExecuted, qa.CoverageEdge{ReviewKind: edge.ReviewKind, SourceID: edge.SourceID, PointID: edge.PointID, CaseID: edge.CaseID})
		}
	}
	body.Tool, body.Environment = workflow.ExecutionIdentities(issued.ExecutionFacts)
	body.Execution = &report
	body.Checkpoint = len(report.NotExecuted) > 0
	body.Status = string(qa.ExecutionVerdict(append(slices.Clone(issued.Completed), report.Records...)))
	if body.Checkpoint && body.Status == workflow.OutcomePass {
		body.Status = ""
	}
	return nil
}

// decodeRepairVerificationResult converts a repair verification into its comparison evidence.
func decodeRepairVerificationResult(input workflow.WorkerInput, v *decodedValidation, body *workflow.ValidationResult) error {
	issued := input.Validation
	if input.Handler != definition.HandlerRepairVerify || issued.Repair == nil || issued.Repair.FinalCandidate == nil {
		return fmt.Errorf("repair comparison lacks its issued native responsibility")
	}
	repairRecords, err := observations(v.RepairVerification.Records, issued.Contract.Manifests, issued.Repair.VerificationCases)
	if err != nil {
		return err
	}
	d := workflow.DevelopmentEvidence{Paths: slices.Clone(issued.Repair.VerificationPaths), AffectedCases: slices.Clone(issued.Repair.VerificationCases), Summary: "Compared the approved affected cases against native execution evidence"}
	body.Status = workflow.OutcomePass
	for _, caseID := range issued.Repair.VerificationCases {
		index := slices.IndexFunc(issued.ExecutionFacts, func(fact workflow.ExecutionFact) bool { return fact.CaseID == caseID })
		if index < 0 {
			return fmt.Errorf("repair case has no complete issued native facts: %s", caseID)
		}
		comparison, present := repairRecords[caseID]
		if !present {
			return fmt.Errorf("records 还缺用例 %s", numberList(manifestCasePositions(issued.Contract.Manifests, caseID)))
		}
		procedure, observation, err := executionComparison(issued.ExecutionFacts[index], comparison, "a preparation or Go test of the repair did not actually pass")
		if err != nil {
			return err
		}
		var mode qa.ReviewKind
		for _, manifest := range issued.Contract.Manifests {
			if slices.ContainsFunc(manifest.Cases, func(item qa.AcceptanceCase) bool { return item.CaseID == caseID }) {
				mode = manifest.Binding.ReviewKind
			}
		}
		d.CaseRuns = append(d.CaseRuns, workflow.RepairCaseEvidence{Mode: mode, CaseID: caseID, Procedure: procedure, Observation: observation, Comparison: comparison.Comparison, Result: comparison.Result})
		if comparison.Result != qa.ExecutedPass {
			body.Status = workflow.OutcomeFail
		}
	}
	body.Development = &d
	return nil
}

// decisions is the submitted list that judges a group of places, with its field name.
func (r CaseReview) decisions(group qa.ReviewGroup) (string, []Decision) {
	switch group {
	case qa.ReviewSource:
		return "sourceDecisions", r.SourceDecisions
	case qa.ReviewPoint:
		return "pointDecisions", r.PointDecisions
	case qa.ReviewCase:
		return "caseDecisions", r.CaseDecisions
	}
	return "sharedStepDecisions", r.SharedStepDecisions
}

// decodeCaseReviewResult converts a QA case review into its decisions over the issued manifest.
func decodeCaseReviewResult(input workflow.WorkerInput, v *decodedValidation, body *workflow.ValidationResult) error {
	issued := input.Validation
	if issued.ReviewScope == "" {
		return fmt.Errorf("case review lacks issued scope")
	}
	result := qa.ReviewResult{Binding: issued.Manifest.Binding, Scope: issued.ReviewScope}
	var defects []string
	for _, group := range qa.ReviewGroups() {
		rows, found := decisions(group, *v.Review, input)
		*result.Decisions(group), defects = rows, append(defects, found...)
	}
	if err := rejection(defects); err != nil {
		return err
	}
	result.SetStatus = result.Verdict()
	body.Status = string(result.SetStatus)
	body.Review = &result
	return nil
}

// decodeManifestResult converts a QA design result into its acceptance manifest.
func decodeManifestResult(input workflow.WorkerInput, v *decodedValidation, body *workflow.ValidationResult) error {
	issued := input.Validation
	manifest := v.Manifest.AcceptanceManifest
	change := v.Manifest.QADesignChange
	manifest.Binding, manifest.Sources, manifest.Points = issued.Manifest.Binding, slices.Clone(issued.Manifest.Sources), slices.Clone(issued.Manifest.Points)
	// Coverage selects relations; existing relations retain their original
	// representation and order so unchanged approval evidence stays exact.
	for _, edge := range issued.Manifest.Edges {
		selected, replaced := v.Manifest.Coverage[edge.PointID]
		if slices.Contains(change.RemoveCases, edge.CaseID) || replaced && !slices.Contains(selected, edge.CaseID) {
			continue
		}
		if change.Replace && !slices.ContainsFunc(manifest.Cases, func(item qa.AcceptanceCase) bool { return item.CaseID == edge.CaseID }) {
			continue
		}
		manifest.Edges = append(manifest.Edges, edge)
	}
	change.CoveragePoints = sortedKeys(v.Manifest.Coverage)
	for _, point := range change.CoveragePoints {
		sources := pointSourceIndices(manifest.Sources, issued.SourcePoints, point)
		for _, caseID := range v.Manifest.Coverage[point] {
			for _, index := range sources {
				source := manifest.Sources[index]
				if slices.ContainsFunc(manifest.Edges, func(edge qa.CoverageEdge) bool {
					return edge.SourceID == source && edge.PointID == point && edge.CaseID == caseID
				}) {
					continue
				}
				manifest.Edges = append(manifest.Edges, qa.CoverageEdge{ReviewKind: manifest.Binding.ReviewKind, SourceID: source, PointID: point, CaseID: caseID})
			}
		}
	}
	body.Answers = v.Manifest.Answers
	manifest, err := qa.MergeQADesign(issued.Manifest, manifest, change, body.DesignBaseline(issued.Manifest, issued.ReviewedDesignDigest))
	if err != nil {
		return err
	}
	body.Manifest, body.DesignChange = &manifest, &change
	return issued.RevisionInstruction.ValidateDesignRevision(issued.Manifest, manifest, issued.AffectedCases, body)
}

const OutputCodec definition.CodecID = "codec.any.out"

// ValidateDefinition binds agent I/O references to the existing worker union.
func ValidateDefinition(cd *definition.CompiledDefinition) error {
	if err := workflow.ValidateDefinitionConditions(cd); err != nil {
		return err
	}
	for _, step := range cd.Steps {
		payload, agent := step.Payload.(definition.CompiledAgentStep)
		if !agent {
			continue
		}
		if _, _, _, err := workerAction(string(payload.Handler)); err != nil {
			return err
		}
		if step.IO.InputCodec != workflow.WorkerInputCodec || step.IO.OutputCodec != OutputCodec {
			return fmt.Errorf("worker step %s has unsupported codecs %s/%s", step.Header.ID, step.IO.InputCodec, step.IO.OutputCodec)
		}
	}
	return nil
}

// semanticRole selects the original typed semantic body for schema and decoding.
func semanticRole(input workflow.WorkerInput) (any, error) {
	if input.InputCodec != workflow.WorkerInputCodec || input.OutputCodec != OutputCodec {
		return nil, fmt.Errorf("worker result has unsupported codecs %s/%s", input.InputCodec, input.OutputCodec)
	}
	if input.Review != nil {
		return &Review{}, nil
	}
	if input.Validation == nil {
		return nil, fmt.Errorf("worker result schema lacks typed role")
	}
	switch input.Handler {
	case definition.HandlerDevelopmentPlan:
		return &DevelopmentPlan{}, nil
	case definition.HandlerDevelopmentBatch:
		if missingEditCalls(input) {
			return &DevelopmentContinuation{}, nil
		}
		return &Development{}, nil
	case definition.HandlerRepair:
		return &Repair{}, nil
	case definition.HandlerMergeResolve:
		return &ConflictResolution{}, nil
	case definition.HandlerQADesign:
		if len(input.Validation.CommandCases) != 0 {
			return &CommandBindings{}, nil
		}
		return &Design{}, nil
	case definition.HandlerQAReview:
		return &CaseReview{}, nil
	case definition.HandlerQAExecution:
		if len(input.Validation.CommandCases) > 0 {
			return &CommandBindings{}, nil
		}
		return &ExecutionJudgments{}, nil
	case definition.HandlerValidationObservation:
		return &ObservationJudgments{}, nil
	case definition.HandlerRepairVerify:
		return &Execution{}, nil
	case definition.HandlerGate:
		return &Gate{}, nil
	default:
		return nil, fmt.Errorf("worker result schema has no role %s", input.Handler)
	}
}

// decodeRoleBody checks a submission against the format published to its worker
// before any of its content is interpreted.
func decodeRoleBody(input workflow.WorkerInput, raw []byte, facts []LocationFact) (decodedResult, string, error) {
	var result decodedResult
	target, err := semanticRole(input)
	if err != nil {
		return result, "", err
	}
	format, err := ResultSchema(input)
	if err != nil {
		return result, "", err
	}
	var submitted map[string]any
	if err := decodeObject(raw, &submitted); err != nil {
		return result, "", err
	}
	required, optional := submissionFields(input, target, submitted)
	if err := CheckFormat(format, submitted, required, optional); err != nil {
		return result, "", err
	}
	if !Blank(submitted["remainingWork"]) {
		var partial DevelopmentContinuation
		if err := decodeObject(raw, &partial); err != nil {
			return result, "", err
		}
		result.Validation = &decodedValidation{Status: "CONTINUE", Development: &Development{Commands: partial.Commands, Summary: partial.Summary, RemainingWork: partial.RemainingWork}}
		return result, "", nil
	}
	_, comparison := target.(*ExecutionJudgments)
	if reason, _ := submitted["interruptionReason"].(string); !Blank(reason) && !comparison {
		result.BlockingFact, _ = submitted["blockingFact"].(string)
		if designingCases(target) && result.BlockingFact == "" {
			return result, "", fmt.Errorf("%w 原说明：%s", errIncompleteDesign, reason)
		}
		return result, reason, nil
	}
	if err := decodeObject(raw, target); err != nil {
		return result, "", err
	}
	if body, ok := target.(*Review); ok {
		result.Review = body
		defects := []string{}
		for index, finding := range body.Findings {
			if err := review.ValidateFindingClassification(input.Review.Action, finding.Category, finding.Severity); err != nil {
				defects = append(defects, entryPath("findings", index, 0)+"："+err.Error())
			}
		}
		return result, "", rejection(defects)
	}
	v := &decodedValidation{Status: workflow.OutcomePass}
	result.Validation = v
	switch body := target.(type) {
	case *DevelopmentPlan:
		v.GranularityReview = body.GranularityReview
	case *Development:
		v.Development = body
	case *Repair:
		v.RequirementEvidence = body.Requirements
		v.GranularityReview = body.GranularityReview
		v.RepairAffectedCases = body.AffectedCases
		if body.Summary != "" {
			v.Development = &Development{Summary: body.Summary, Completion: body.Completion}
		}
	case *ConflictResolution:
		if input.Validation.Conflict == nil || len(input.Validation.Conflict.Evidence.Conflicts) == 0 {
			return result, "", fmt.Errorf("resolution requires issued native conflicts")
		}
		v.Resolution = &workflow.ConflictResolution{Summary: body.Summary}
		for _, conflict := range input.Validation.Conflict.Evidence.Conflicts {
			v.Resolution.Paths = append(v.Resolution.Paths, conflict.Path)
		}
	case *Design:
		v.Checkpoint = body.Checkpoint
		v.Manifest, err = assembleDesign(input, body, facts)
	case *CaseReview:
		v.Review = body
		err = body.bindTrials(input, facts)
	case *ObservationJudgments:
		v.Observations = body
	case *CommandBindings:
		v.Checkpoint = input.Handler == definition.HandlerQAExecution
		v.QACommands, err = assembleCommands(input, body.Commands, facts)
	case *ExecutionJudgments:
		v.Execution, v.Findings = &body.Execution, body.Findings
		v.QACommandIssues = body.CommandIssues
	case *Execution:
		v.RepairVerification = body
	case *Gate:
		v.Status, v.Findings = FindingStatus(body.Findings), body.Findings
		v.Requirements = body.Requirements
	}
	return result, "", err
}

// assembleCommands binds each submitted call to the issued one that its number names.
func assembleCommands(input workflow.WorkerInput, calls []CallOperations, facts []LocationFact) ([]workflow.QACaseOperations, error) {
	v := input.Validation
	sources, original := callSources(v), commandRepairRecipe(input)
	commands, defects := make([]workflow.QACaseOperations, len(sources)), []string{}
	for position, call := range calls {
		place := entryPath("commands", position, call.Case)
		index := slices.Index(sources, call.source(v.Manifest))
		if index < 0 || commands[index].Operations != nil {
			defects = append(defects, place+"：须填 calls 中的一个用例或共享步骤编号，每个编号一项")
			continue
		}
		operations, err := reviseOperations(place, original, call.Operations, facts)
		if err != nil {
			defects = append(defects, err.Error())
			continue
		}
		commands[index] = workflow.QACaseOperations{CaseID: v.CommandCases[index], Operations: operations}
		if call.SharedStep != 0 {
			commands[index].Source = sources[index]
		}
	}
	commands = slices.DeleteFunc(commands, func(command workflow.QACaseOperations) bool { return command.Operations == nil })
	return commands, rejection(defects)
}

// source identifies the case or shared step that the call numbers.
func (call CallOperations) source(m qa.AcceptanceManifest) string {
	switch {
	case call.SharedStep == 0 && call.Case <= len(m.Cases):
		return qa.ReviewPlace(qa.ReviewCase, m.Cases[call.Case-1].CaseID)
	case call.Case == 0 && call.SharedStep <= len(m.SharedSteps):
		return qa.ReviewPlace(qa.ReviewSharedStep, m.SharedSteps[call.SharedStep-1].ID)
	}
	return ""
}

// decodeObject reads one JSON object. CheckFormat reports fields that say
// something outside the published format.
func decodeObject(raw []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return fmt.Errorf("worker result must contain one JSON object")
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return fmt.Errorf("worker result must be an object")
	}
	return nil
}

func sortedKeys[T any](values map[string]T) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
func sameEdge(left, right qa.ExecutionRecord) bool {
	return left.ReviewKind == right.ReviewKind && left.SourceID == right.SourceID && left.PointID == right.PointID && left.CaseID == right.CaseID
}

// checkFailure returns the original text that a failed entry quotes.
func (d Decision) checkFailure(input workflow.WorkerInput, group qa.ReviewGroup, index int) (string, error) {
	originals := basisOriginals(input, group, index)
	quoted := quotedOriginal(originals, d.Basis)
	if quoted == "" {
		return "", fmt.Errorf("basis 须原样摘取本项原文中说明相关行为的一段。本项的原文有：“%s”", strings.Join(originals, "”“"))
	}
	evidence := strings.TrimSpace(d.Evidence)
	repeated := slices.ContainsFunc([]string{d.Reason, d.Basis, quoted, d.DeferralImpact, d.SuggestedChange}, func(other string) bool {
		return evidence == strings.TrimSpace(other)
	})
	if !strings.ContainsFunc(evidence, reviewWordRune) || repeated {
		return "", errors.New("evidence 须给出正常使用下的具体反例或可直接核对的原文矛盾，不能留空或照抄其他字段")
	}
	if strings.TrimSpace(d.DeferralImpact) == "" {
		return "", errors.New("deferralImpact 须说明这个问题为什么影响验收")
	}
	if strings.TrimSpace(d.SuggestedChange) == "" {
		return "", errors.New("suggestedChange 须指出应补的验证或应纠正的要求")
	}
	return quoted, nil
}

func reviewWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r)
}

// basisOriginals lists the texts that a failed entry may quote: its acceptance
// points and the requirements that they come from. A source has all its
// confirmed points, even when the design omitted a mapping.
func basisOriginals(input workflow.WorkerInput, group qa.ReviewGroup, index int) []string {
	m := input.Validation.Manifest
	id := m.ReviewIDs(group)[index]
	if group == qa.ReviewSharedStep && len(m.CasesOf(group, id)) == 0 {
		return []string{m.SharedSteps[index].Procedure}
	}
	points, sources := m.PointsOf(group, id), []string{}
	if group == qa.ReviewSource {
		sources = append(sources, id)
	}
	for _, link := range input.Validation.SourcePoints {
		if group == qa.ReviewSource && link.SourceID == id {
			points = append(points, link.PointID)
		} else if group != qa.ReviewSource && slices.Contains(points, link.PointID) {
			sources = append(sources, link.SourceID)
		}
	}
	originals := []string{}
	for _, source := range input.RequirementDocument.Requirements {
		if slices.Contains(sources, source.ID) {
			originals = append(originals, source.Requirement)
		}
	}
	for _, point := range m.Points {
		if !slices.Contains(points, point.PointID) {
			continue
		}
		originals = append(originals, point.ObservableBehavior)
		if point.Oracle != point.ObservableBehavior {
			originals = append(originals, point.Oracle)
		}
	}
	return originals
}

var enclosingQuotes = regexp.MustCompile(`(?s)^[“"](.*)[”"]$`)

// quotedOriginal finds the excerpt of the originals that a basis quotes, or
// nothing. The basis can name the origin before a colon and enclose the excerpt
// in quotes. An excerpt has words or is a whole original made of symbols.
func quotedOriginal(originals []string, basis string) string {
	whole, cited := strings.TrimSpace(basis), ""
	if colon := strings.IndexAny(whole, "：:"); colon >= 0 {
		cited = strings.TrimSpace(strings.TrimLeft(whole[colon:], "：:"))
	}
	for _, text := range []string{whole, enclosingQuotes.ReplaceAllString(whole, "$1"), cited, enclosingQuotes.ReplaceAllString(cited, "$1")} {
		if text != "" && slices.ContainsFunc(originals, func(original string) bool {
			return strings.Contains(original, text) && (strings.ContainsFunc(text, reviewWordRune) || text == strings.TrimSpace(original))
		}) {
			return text
		}
	}
	return ""
}

// conclusion checks one submitted decision and records its rationale. A failure
// keeps its problem, basis, impact and change apart, whichever place it rejects.
// An approval of a case or a shared step can carry a suggested change.
func (d Decision) conclusion(group qa.ReviewGroup, index int, input workflow.WorkerInput) (qa.ReviewDecision, error) {
	result := qa.ReviewDecision{Status: d.Status, Reason: d.Reason}
	if d.Status == qa.StatusFail {
		quoted, err := d.checkFailure(input, group, index)
		if err != nil {
			return result, err
		}
		result.Trial = d.run
		result.Basis, result.Impact, result.SuggestedChange = "“"+quoted+"”\n"+d.Evidence, d.DeferralImpact, d.SuggestedChange
		return result, nil
	}
	whole := group == qa.ReviewSource || group == qa.ReviewPoint
	if d.Basis != "" || d.DeferralImpact != "" || whole && d.SuggestedChange != "" {
		return result, errors.New("判 PASS 却写了只用于 FAIL 的字段，两者矛盾。有问题就判 FAIL，没有就去掉 basis 和 deferralImpact。来源和验收点也不写 suggestedChange")
	}
	result.SuggestedChange = d.SuggestedChange
	return result, nil
}

// carriedDecisions are the earlier conclusions that an issued review keeps for a group.
func carriedDecisions(v *workflow.ValidationInput, group qa.ReviewGroup) []qa.ReviewDecision {
	if v.CarriedReview == nil {
		return nil
	}
	return *v.CarriedReview.Decisions(group)
}

// owedDecisions lists the positions whose earlier decision does not carry over.
func owedDecisions(v *workflow.ValidationInput, group qa.ReviewGroup) []int {
	owed, carried := []int{}, carriedDecisions(v, group)
	for index, id := range v.Manifest.ReviewIDs(group) {
		if !slices.ContainsFunc(carried, func(item qa.ReviewDecision) bool { return item.ID == id }) {
			owed = append(owed, index)
		}
	}
	return owed
}

// decisions records each submitted decision at the place it numbers. Repeating
// the conclusion of a carried place changes nothing.
func decisions(group qa.ReviewGroup, submitted CaseReview, input workflow.WorkerInput) ([]qa.ReviewDecision, []string) {
	field, values := submitted.decisions(group)
	ids := input.Validation.Manifest.ReviewIDs(group)
	result := make([]qa.ReviewDecision, len(ids))
	for _, item := range carriedDecisions(input.Validation, group) {
		if index := slices.Index(ids, item.ID); index >= 0 {
			result[index] = item
		}
	}
	owed := owedDecisions(input.Validation, group)
	missing := slices.Clone(owed)
	var defects []string
	for position, value := range values {
		index := value.Entry - 1
		if !slices.Contains(missing, index) {
			defect := "不在待判断的编号里"
			if slices.Contains(owed, index) {
				defect = "给出了不止一次"
			} else if index >= 0 && index < len(ids) {
				if value.Status == result[index].Status {
					continue
				}
				defect = fmt.Sprintf("已沿用上次结论 %s，本次不判断，去掉这一项", result[index].Status)
			}
			defects = append(defects, fmt.Sprintf("%s：编号 %d %s。", entryPath(field, position, 0), value.Entry, defect))
			continue
		}
		missing = slices.DeleteFunc(missing, func(owed int) bool { return owed == index })
		decision, err := value.conclusion(group, index, input)
		if err != nil {
			defects = append(defects, fmt.Sprintf("%s：%v", entryPath(field, position, value.Entry), err))
			continue
		}
		decision.ID = ids[index]
		result[index] = decision
	}
	for _, index := range missing {
		defects = append(defects, fmt.Sprintf("%s：还缺编号 %d 的判断。", field, index+1))
	}
	return result, defects
}

// followsIssued checks a list that answers issued items by their order.
func followsIssued(field string, submitted int, issued []string) error {
	if submitted == len(issued) {
		return nil
	}
	return fmt.Errorf("%s 须按签发顺序逐项给出，应有 %d 项，现有 %d 项。依次为：%s", field, len(issued), submitted, strings.Join(issued, "、"))
}

// NormalizeFindings validates reviewer findings and resolves their original source locations.
func NormalizeFindings(values []Finding, facts []LocationFact, input workflow.WorkerInput) ([]review.Finding, error) {
	if values == nil {
		return nil, nil
	}
	// Frozen material reads supply finding locations without granting physical file access.
	document := input.RequirementDocument
	locationFacts := slices.Clone(facts)
	sourceLines := map[int][]int{}
	for index, fact := range locationFacts {
		path, content := "", ""
		if fact.Kind == "requirement" && document.Path != "" {
			path, content = document.Path, document.Content
		}
		if fact.Kind == "material" && len(fact.Paths) == 1 {
			for _, material := range input.Materials {
				if fact.Paths[0] == material.Path {
					path, content = material.Path, material.Content
					break
				}
			}
		}
		if path == "" {
			continue
		}
		business, lines, err := MaterialSourceProjection(input, path, content)
		if err != nil {
			return nil, err
		}
		if string(fact.Content) == business {
			locationFacts[index] = LocationFact{Kind: "read", Paths: []string{path}, Content: []byte(content)}
			if lines != nil {
				sourceLines[index+1] = lines
			}
		}
	}
	result, defects := make([]review.Finding, 0, len(values)), []string{}
	for index, item := range values {
		locations, err := findingLocations(item, sourceLines, locationFacts, document)
		if err != nil {
			defects = append(defects, entryPath("findings", index, 0)+"."+err.Error())
			continue
		}
		result = append(result, review.Finding{Title: item.Title, Severity: item.Severity, SeverityRationale: item.SeverityRationale, Category: item.Category, Requirement: item.Requirement, NormalPath: item.NormalPath, ActualError: item.ActualError, DeferralImpact: item.DeferralImpact, SuggestedChange: item.SuggestedChange, Verification: item.Verification, Message: item.Message, Locations: locations})
	}
	return result, rejection(defects)
}

func findingLocations(item Finding, sourceLines map[int][]int, facts []LocationFact, document requirement.FrozenRequirementProjection) ([]string, error) {
	if err := review.ValidateFindingTitle(item.Title); err != nil {
		return nil, fmt.Errorf("title：%w", err)
	}
	selected := slices.Clone(item.Locations)
	for index, location := range selected {
		if lines, ok := sourceLines[location.Read]; ok && location.Line != 0 {
			line, err := selectEntry(location.Line, lines)
			if err != nil {
				return nil, fmt.Errorf("%s.line：%w", entryPath("locations", index, 0), err)
			}
			selected[index].Line = line
		}
	}
	return LocationPaths("locations", selected, facts, document)
}

// SubmissionSource identifies the accepted predecessor of the current result.
func SubmissionSource(input workflow.WorkerInput) string {
	if source := developmentSource(input); source != nil {
		return source.Digest
	}
	if input.Validation != nil {
		return input.Validation.SourceResult
	}
	return ""
}

func developmentSource(input workflow.WorkerInput) *workflow.WorkerResult {
	if input.Validation == nil {
		return nil
	}
	if input.Handler == definition.HandlerDevelopmentBatch && input.Validation.Development != nil {
		return input.Validation.Development.Result
	}
	if input.Handler == definition.HandlerRepair && input.Validation.Repair != nil {
		return input.Validation.Repair.Result
	}
	return nil
}

func applyTestFiles(files *[]string, locations *[]Location, facts []LocationFact) error {
	if locations == nil {
		return nil
	}
	var err error
	*files, err = LocationPaths("files", *locations, facts, requirement.FrozenRequirementProjection{})
	return err
}

// CheckFindings holds the findings of a review that runs outside a workflow to
// the format that every reviewing duty publishes.
func CheckFindings(values []Finding) error {
	raw, err := json.Marshal(map[string]any{"findings": values})
	if err != nil {
		return err
	}
	var submitted map[string]any
	if err := decodeObject(raw, &submitted); err != nil {
		return err
	}
	format := object(nil, fields{"findings": list(findingFormat(workflow.WorkerInput{}), "")})
	return CheckFormat(format, submitted, []string{"findings"}, nil)
}

// FindingTitleLimit keeps a decision's number and title within the 48 columns
// of one form line. Only a submission is held to it; stored results are not.
const FindingTitleLimit = 20

// CheckSubmittedTitles bounds the titles of findings at their submission.
func CheckSubmittedTitles(values []review.Finding) error {
	defects := []string{}
	for index, value := range values {
		if length := utf8.RuneCountInString(value.Title); length > FindingTitleLimit {
			defects = append(defects, fmt.Sprintf("%s.title：现有 %d 字，最多 %d 字。", entryPath("findings", index, 0), length, FindingTitleLimit))
		}
	}
	return rejection(defects)
}

// DecodeSubmission decodes a live submission, which its worker can still
// correct. Each content defect is an error, including the ones that a finished
// result keeps as its invalid reason.
func DecodeSubmission(input workflow.WorkerInput, raw []byte, paths []string, locations []LocationFact) (*workflow.WorkerResultPayload, error) {
	digest := definition.Digest(raw)
	event, err := DecodeResultWithFacts(input, workflow.EventID(digest), raw, digest, paths, locations)
	if err != nil {
		return nil, err
	}
	result := event.Result
	if result.InvalidReason != "" {
		return nil, errors.New(result.InvalidReason)
	}
	if result.InterruptionReason != "" && result.BlockingFact == "" && requiresQACommandEvidence(input) {
		return nil, fmt.Errorf("QA 调用准备未完成。请在当前职责按 context 的 calls 顺序提交 commands，至少准备一个批准调用的真实操作，未准备的位置填 []。命令由程序执行。仅当材料不可用、缺少已确认决策、必要工具不可用或宿主拒绝所需操作时，才报告对应的 blockingFact 和原始事实。原说明：%s", result.InterruptionReason)
	}
	if result.Review != nil {
		return result, CheckSubmittedTitles(result.Review.Findings)
	}
	if result.Validation != nil {
		return result, CheckSubmittedTitles(result.Validation.Findings)
	}
	return result, nil
}

func assembleDevelopment(input workflow.WorkerInput, value *decodedValidation, plan *developmentplan.GranularityReview) (*workflow.DevelopmentEvidence, *developmentplan.DevelopmentBatch, error) {
	if value.Development == nil {
		if input.Handler == definition.HandlerRepair && plan == nil {
			return nil, nil, fmt.Errorf("repair requires actual completion or a plan")
		}
		return nil, nil, nil
	}
	body := &workflow.DevelopmentEvidence{Summary: value.Development.Summary, RemainingWork: value.Development.RemainingWork}
	batch := completionBatch(input)
	if batch == nil && plan != nil && len(plan.Batches) == 1 {
		batch = &plan.Batches[0]
	}
	if value.Development.Completion != nil && batch == nil {
		return nil, nil, fmt.Errorf("completion requires the issued or proposed single development batch")
	}
	var err error
	if input.Handler == definition.HandlerRepair && batch == nil && plan == nil && value.Status != "CONTINUE" {
		body.RequirementResults, err = assemblePointEvidence("requirements", requirement.PointIDs(standaloneRepairPoints(input)), value.RequirementEvidence)
		if err != nil {
			return nil, nil, err
		}
	} else if len(value.RequirementEvidence) > 0 {
		return nil, nil, fmt.Errorf("batch repair evidence belongs to its completion")
	}
	body.Commands, err = preparedDevelopmentCommands(input, value)
	if err != nil {
		return nil, nil, err
	}
	body.Completion, err = assembleCompletion(value.Development.Completion, batch)
	if err != nil {
		return nil, nil, err
	}
	body.AffectedCases, err = selectIDs("affectedCases", value.RepairAffectedCases, repairCaseIDs(input.Validation))
	if err != nil {
		return nil, nil, err
	}
	if value.Status == "CONTINUE" {
		err = workflow.ValidateDevelopmentContinuation(body)
	} else {
		err = workflow.ValidateDevelopmentCompletion(batch, body)
	}
	if err != nil {
		return nil, nil, err
	}
	return body, batch, nil
}

func preparedDevelopmentCommands(input workflow.WorkerInput, value *decodedValidation) ([]string, error) {
	source := developmentSource(input)
	if value.Status != "CONTINUE" || len(value.Development.Commands) != 0 || source != nil && len(source.Validation.Development.Commands) > 0 {
		return assembleDevelopmentCommands(input, value.Development.Commands)
	}
	return nil, nil
}

func completedRepair(input workflow.WorkerInput, value decodedResult) bool {
	return input.Handler == definition.HandlerRepair && value.Validation != nil && value.Validation.Development != nil && value.Validation.Development.Completion != nil
}

// proposedPlan assembles the role's plan proposal. Its references must form a
// complete graph in the proposal's own order before the result is accepted.
func proposedPlan(input workflow.WorkerInput, value decodedResult, paths []string, facts []LocationFact) (*developmentplan.GranularityReview, *developmentplan.ProposalReferences, error) {
	var proposed *Granularity
	if value.Review != nil {
		proposed = value.Review.GranularityReview
	} else if value.Validation != nil {
		proposed = value.Validation.GranularityReview
	}
	unresolved := &developmentplan.ProposalReferences{}
	plan, err := decodeGranularity(input, proposed, paths, facts, completedRepair(input, value), unresolved)
	if len(unresolved.Batches) == 0 && len(unresolved.Drafts) == 0 && !unresolved.CheckpointGroups {
		unresolved = nil
	}
	if err != nil || plan == nil {
		return plan, unresolved, err
	}
	var previous *developmentplan.GranularityReview
	if proposesVerificationGoals(input) {
		previous = input.ApprovedPlan
	}
	var previousReferences *developmentplan.ProposalReferences
	if input.PlanRedo != nil {
		previousReferences = input.PlanRedo.UnresolvedReferences
	}
	err = developmentplan.ValidatePlanProposal(previous, input.RouteDraft, plan, input.PlanRedo != nil, previousReferences, unresolved)
	return plan, unresolved, workflow.RejectPlanValidation(err)
}

func pendingDevelopmentCommands(input workflow.WorkerInput) ([]developmentplan.DevelopmentCheck, []int, []string) {
	batch := completionBatch(input)
	if batch == nil {
		return nil, nil, nil
	}
	source := developmentSource(input)
	commands := []string{}
	if source != nil && source.Validation.Development != nil {
		commands = slices.Clone(source.Validation.Development.Commands)
	}
	duties, positions := []developmentplan.DevelopmentCheck{}, []int{}
	ordinal := 0
	for index, check := range batch.Checks {
		if check.Command != "" {
			continue
		}
		if ordinal == len(commands) {
			commands = append(commands, "")
		}
		passed := false
		if input.Validation.Development != nil && index < len(input.Validation.Development.Checks) {
			evidence := input.Validation.Development.Checks[index]
			passed = evidence != nil && evidence.ExitCode == 0 && evidence.Error == ""
		}
		if !passed {
			duties, positions = append(duties, check), append(positions, ordinal)
		}
		ordinal++
	}
	return duties, positions, commands
}

func missingEditCalls(input workflow.WorkerInput) bool {
	duties, positions, commands := pendingDevelopmentCommands(input)
	for i, check := range duties {
		if check.Purpose == developmentplan.CheckEdit && commands[positions[i]] == "" {
			return true
		}
	}
	return false
}

func assembleDevelopmentCommands(input workflow.WorkerInput, values []string) ([]string, error) {
	duties, positions, commands := pendingDevelopmentCommands(input)
	if len(values) == 0 && developmentSource(input) != nil {
		if slices.Contains(commands, "") {
			return nil, fmt.Errorf("unfinished verification goals require their prepared calls")
		}
		return commands, nil
	}
	if len(values) != len(duties) {
		return nil, fmt.Errorf("commands 须按 context 的 calls 顺序逐项给出，应有 %d 项，现有 %d 项", len(duties), len(values))
	}
	for i, command := range values {
		commands[positions[i]] = command
	}
	return commands, nil
}

// executionComparison binds a semantic judgment to complete native execution facts.
func executionComparison(fact workflow.ExecutionFact, comparison Observation, failed string) (string, string, error) {
	procedure, actual, err := fact.Render()
	if err != nil {
		return "", "", err
	}
	if !fact.AllowsResult(comparison.Result) {
		return "", "", fmt.Errorf("%s: %s", failed, fact.CaseID)
	}
	return procedure, actual, nil
}
