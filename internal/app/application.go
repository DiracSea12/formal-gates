// Package app exposes the authoritative engine workflow surface.
package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/installation/registry"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

const (
	EngineNamespace           = ".gates/engine"
	startIntentSuffix         = ".start.intent.json"
	terminalIntentName        = "terminal-summary.intent.json"
	DefaultDefinitionSource   = "definitions/workflow.json"
	RuntimeEngine             = "engine"
	DefaultProvider           = host.Default
	UnregisteredInstall       = "UNREGISTERED_INSTALL"
	InvalidIntakeConfirmation = "INVALID_INTAKE_CONFIRMATION"
)

// IntakeArtifact and IntakeConfirmationReceipt are aliases for the typed
// protocol contracts.  Aliases make the façade API convenient without
// creating a second representation of the binding.
type IntakeArtifact = workflow.IntakeArtifact
type IntakeAuthority = workflow.IntakeAuthority
type IntakeConfirmationReceipt = workflow.IntakeConfirmationReceipt
type IntakeTransport = workflow.IntakeTransport
type IntakeReceipt = workflow.IntakeReceipt

const (
	DefaultIntakeSource    = "stable-driver"
	DefaultIntakeAuthority = workflow.IntakeAuthorityStableDriver
	DefaultIntakeTransport = workflow.IntakeTransportStableLauncher
)

// StartRequest is the admitted bootstrap request. MasterRunID and SliceID bind
// controller-created children; public Start creates top-level runs.
type StartRequest struct {
	IntakeSelection           *IntakeSelection          `json:"intakeSelection,omitempty"`
	FlowSelection             *workflow.FlowSelection   `json:"flowSelection,omitempty"`
	VCS                       string                    `json:"vcs,omitempty"`
	NativeHandle              vcs.WorkspaceHandle       `json:"nativeHandle,omitempty"`
	BaseSnapshot              string                    `json:"baseSnapshot,omitempty"`
	RunID                     string                    `json:"runId"`
	Provider                  string                    `json:"provider,omitempty"`
	PackageDigest             string                    `json:"packageDigest"`
	AdmissionPackageDigest    string                    `json:"admissionPackageDigest,omitempty"`
	InstalledTargetIdentity   string                    `json:"installedTargetIdentity"`
	AdmissionRegistryPath     string                    `json:"admissionRegistryPath"`
	AdmissionTarget           string                    `json:"admissionTarget"`
	AdmissionRoot             string                    `json:"admissionRoot"`
	AdmissionGeneration       uint64                    `json:"admissionGeneration"`
	AdmissionLease            string                    `json:"admissionLease"`
	AdmissionToken            string                    `json:"admissionToken"`
	DefinitionSource          string                    `json:"definitionSource"`
	DefinitionDigest          string                    `json:"definitionDigest"`
	IntakeConfirmationReceipt IntakeConfirmationReceipt `json:"intakeConfirmationReceipt"`
	MasterRunID               string                    `json:"masterRunId,omitempty"`
	SliceID                   string                    `json:"sliceId,omitempty"`
}

// Envelope is the exact six-field identity projected by the candidate state.
// The persistence store additionally records writer/revision/content digest.
type Envelope = persistence.Envelope

// Run is the read-only façade projection returned by show/status/next.
type Run struct {
	// Blocked projects diagnostics for this application call and current execution.
	Blocked              map[string]string                    `json:"blocked,omitempty"`
	ExecutionOutages     []ExecutionOutage                    `json:"executionOutages,omitempty"`
	NodeStates           []workflow.ExecutionNodeState        `json:"nodeStates,omitempty"`
	FlowProgress         workflow.FlowProgress                `json:"flowProgress,omitempty"`
	Configuration        workflow.ConfigurationSelection      `json:"configuration"`
	FlowSelection        *workflow.FlowSelection              `json:"flowSelection,omitempty"`
	FlowNodes            []FlowNodeFace                       `json:"flowNodes,omitempty"`
	ExecutionNodes       []ExecutionNodeFace                  `json:"executionNodes,omitempty"`
	TaskMessages         map[string]workflow.TaskMessage      `json:"taskMessages,omitempty"`
	Settings             *settings.Effective                  `json:"settings,omitempty"`
	MasterRunID          string                               `json:"masterRunId,omitempty"`
	SliceID              string                               `json:"sliceId,omitempty"`
	ParentRequirement    *workflow.ParentRequirementAuthority `json:"parentRequirement,omitempty"`
	RequirementGuarantee *workflow.GuaranteeActivation        `json:"requirementGuarantee,omitempty"`
	RequirementChildren  []workflow.ChildRequirementDecision  `json:"requirementChildren,omitempty"`
	RecoveryRecords      []workflow.RecoveryRecord            `json:"recoveryRecords,omitempty"`
	lastEvent            *workflow.EventRecord
	Termination          *workflow.State                       `json:"termination,omitempty"`
	ValidationDecisions  map[string]workflow.RecordedDecision  `json:"validationDecisions,omitempty"`
	ValidationRequests   map[string]workflow.PendingAsk        `json:"validationRequests,omitempty"`
	NotGuaranteed        []string                              `json:"notGuaranteedReasons,omitempty"`
	DeferredProblems     []workflow.ProblemDisposition         `json:"deferredProblems,omitempty"`
	WaivedProblems       []workflow.ProblemDisposition         `json:"waivedProblems,omitempty"`
	ValidationInputs     map[string]workflow.ValidationInput   `json:"validationInputs,omitempty"`
	WorkerMaterials      map[string]workflow.WorkerMaterial    `json:"workerMaterials,omitempty"`
	Attempts             map[workflow.TaskKey]workflow.Attempt `json:"attempts,omitempty"`
	// DutyNames names each task in this projection for the user.
	DutyNames        map[workflow.TaskKey]string           `json:"dutyNames,omitempty"`
	PendingActions   map[string]workflow.PendingAction     `json:"pendingActions,omitempty"`
	RejectedResults  map[string]workflow.RejectedResult    `json:"rejectedResults,omitempty"`
	Validation       *workflow.Validation                  `json:"validation,omitempty"`
	DispatchBindings map[string]workflow.WorkBinding       `json:"dispatchBindings,omitempty"`
	AdapterIntents   map[string]workflow.HostActionIntent  `json:"adapterIntents,omitempty"`
	EndedAttempts    map[workflow.TaskKey]workflow.Attempt `json:"endedAttempts,omitempty"`
	RunID            string                                `json:"runId"`
	Runtime          string                                `json:"runtime"`
	Status           string                                `json:"status"`
	StartedAt        string                                `json:"startedAt,omitempty"`
	// Outcome is present after ReadOutcome read what the finished run leaves.
	Outcome  *Outcome `json:"outcome,omitempty"`
	Revision uint64   `json:"revision"`
	Envelope Envelope `json:"envelope"`
	// BaseSnapshot 是经 Git provider 校验过的不可变基线。
	BaseSnapshot string `json:"baseSnapshot,omitempty"`
	// PromotedSnapshot 是 validation 完成后由候选晋升收据绑定的交付快照。
	PromotedSnapshot string `json:"promotedSnapshot,omitempty"`
	// QAWorktree projects the current blackbox design resource; NativeResources
	// retains its cleanup ownership after this role is retired.
	QAWorktree                string                         `json:"qaWorktree,omitempty"`
	IntakeConfirmationReceipt *IntakeConfirmationReceipt     `json:"intakeConfirmationReceipt,omitempty"`
	IntakeReceipt             *IntakeReceipt                 `json:"intakeReceipt,omitempty"`
	Next                      workflow.NextResult            `json:"next"`
	AvailableActions          []string                       `json:"availableActions,omitempty"`
	BusinessNodes             []workflow.BusinessNode        `json:"businessNodes,omitempty"`
	NodeContinuation          *workflow.NodeContinuationView `json:"nodeContinuation,omitempty"`
	// Review 是开发前审查的只读投影面：分动作的轮次/容量/
	// effective 状态与拓扑、路线绑定。不改 Next 的六类边界形态。
	Review                     ReviewFace                           `json:"review"`
	ReviewVerifications        []workflow.WorkerResult              `json:"reviewVerifications,omitempty"`
	ReviewVerificationContexts map[string]ReviewVerificationContext `json:"reviewVerificationContexts,omitempty"`
	Adjudication               *workflow.AdjudicationInput          `json:"adjudication,omitempty"`
	ReviewCorrections          []ReviewCorrectionFace               `json:"reviewCorrections,omitempty"`
	// RevisionDisposition is the validation question whose answer asked for the
	// pending requirement revision. RevisionRequest is what the user wrote there
	// to be changed.
	RevisionDisposition *workflow.ValidationRequest `json:"revisionDisposition,omitempty"`
	RevisionRequest     string                      `json:"revisionRequest,omitempty"`
	RevisionNotes       *workflow.DecisionNotes     `json:"revisionNotes,omitempty"`
	// RequirementWork 是需求变更需逐项决定的当前工作身份，由协议层派生。
	RequirementWork []workflow.RequirementWork `json:"requirementWork"`
	// PendingRequirementAsk 是修订屏障在位时未决需求变化 Ask 的公开面：
	// 其存在即 run 的当前外部边界（Next 投影为 ask 边界，等待用户而非
	// 错误）。
	PendingRequirementAsk *PendingAskFace `json:"pendingRequirementAsk,omitempty"`
	// PendingAsks 是一切未决受限控制 Ask 的泛化公开面（requestID/control/
	// options/token；需求变化 Ask 另有携包特化面 PendingRequirementAsk）
	//——完成路径与可见性对称：grant/topology/route/finding-decision 同样
	// 可见。
	PendingAsks []PendingAskFace `json:"pendingAsks,omitempty"`
	// Cost 是本 run 的 cost 权威投影（dispatch 逐条＋run 合计）；owner 项缺源
	// 时缺席。engine run 的 cost 只来自引擎权威 State。
	Cost                *workflow.RunCost                `json:"cost,omitempty"`
	SliceReceipt        *workflow.SliceReceipt           `json:"sliceReceipt,omitempty"`
	SliceChildren       map[string]string                `json:"sliceChildren,omitempty"`
	SliceReceipts       map[string]workflow.SliceReceipt `json:"sliceReceipts,omitempty"`
	ReplacedChildRunIDs []string                         `json:"-"`
	// GuardBudget 是 dispatch 额度投影（额度数字、basis digest 与已用事实）；
	// 受理前（包络未就位）为 nil。
	GuardBudget *workflow.GuardBudget `json:"guardBudget,omitempty"`
	SummaryPath string                `json:"summaryPath,omitempty"`

	rulingsUntold          bool
	awaitingNativeCheck    bool
	checkExits             []string
	awaitingCommandReceipt bool
	// underway reports that the run or one of its children goes on by itself.
	underway bool
}

// Stops lists what the run lacks once nothing goes on by itself.
func (run Run) Stops() []workflow.Fact {
	if run.underway || run.Next.Operator == nil {
		return nil
	}
	return run.Next.Operator.Facts
}

// PendingAskFace 是任意未决受限控制 Ask 的公开面：请求身份、控制类型、
// 选项与投影时按当前 revision 即时求值的 freshness token。PendingAsk 为
// 唯一权威，本面只读投影。
type PendingAskFace struct {
	Targets      map[workflow.AskOptionID][]string    `json:"targets,omitempty"`
	Reset        *workflow.ResetPreview               `json:"reset,omitempty"`
	Package      *workflow.RequirementDecisionPackage `json:"package,omitempty"`
	BaseRevision string                               `json:"baseRevision,omitempty"`
	Continuation *workflow.NodeContinuationPreview    `json:"continuation,omitempty"`
	Validation   *workflow.ValidationRequest          `json:"validation,omitempty"`
	RoundGrant   *workflow.ReviewGrantRequest         `json:"roundGrant,omitempty"`
	RequestID    string                               `json:"requestId"`
	Control      workflow.ControlKind                 `json:"control"`
	Options      []workflow.AskOption                 `json:"options"`
	// RouteGates 是 SELECT_ROUTE Ask 钉住的候选门全集的只读投影（其余
	// 控制为空）：用户据此所见全集提交决定。
	RouteGates []string `json:"routeGates,omitempty"`
	Token      string   `json:"token"`
	// AbortedSlice is the slice whose abort raised this Ask; Execution and
	// Handoff are the stopped work a recovery Ask decides.
	AbortedSlice string                              `json:"abortedSlice,omitempty"`
	Execution    *workflow.ExecutionRef              `json:"execution,omitempty"`
	Handoff      *workflow.DevelopmentHandoffRequest `json:"handoff,omitempty"`

	ReviewResultDigest string `json:"reviewResultDigest,omitempty"`
}

// ReviewGrantFace 是一条额外语义轮授权的公开面：身份、理由与占用态（该授
// 权是否已被有效候选占用）——show/status/next 的授权来源。
type ReviewGrantFace struct {
	ID       string `json:"id"`
	Reason   string `json:"reason"`
	Occupied bool   `json:"occupied"`
}

// ReviewCandidateFace 是单条候选的裁决身份公开面（含整轮已排除者，以
// Excluded 标记）：仅凭本面即可构造精确绑定的 CorrectionInput——派发、
// 候选摘要、需求 revision、finding 与下游 CAS 代数全部在审查面内。
// Correctable 表示其中的 finding 还能改变处置。
type ReviewCandidateFace struct {
	Message              string                      `json:"message"`
	OperatorVerification review.OperatorVerification `json:"operatorVerification"`
	ResultDigest         string                      `json:"resultDigest"`
	DispatchID           string                      `json:"dispatchId"`
	RequirementRevision  string                      `json:"requirementRevision"`
	RawStatus            string                      `json:"rawStatus"`
	Excluded             bool                        `json:"excluded"`
	Correctable          bool                        `json:"correctable"`
	AdvisoryOnly         bool                        `json:"advisoryOnly,omitempty"`
	Findings             []ReviewFindingFace         `json:"findings"`
}

// ReviewFindingFace 是候选内一条 finding 的公开面：ID 与 digest 是绑定
// 裁决的稳定身份，severity 为有效严重度；EffectiveDecisionID 是后续纠正
// 必须 supersede 的当前决定身份，空值表示未裁决。
type ReviewFindingFace struct {
	Revised             bool           `json:"revised,omitempty"`
	Evidence            review.Finding `json:"evidence"`
	ID                  string         `json:"id"`
	Digest              string         `json:"digest"`
	Severity            string         `json:"severity"`
	Message             string         `json:"message"`
	EffectiveDecision   string         `json:"effectiveDecision,omitempty"`
	EffectiveDecisionID string         `json:"effectiveDecisionId,omitempty"`
	DecisionReason      string         `json:"decisionReason,omitempty"`
	// Verification is the operator's independent judgment of this finding,
	// recorded when its candidate was admitted.
	Verification *workflow.ReviewFindingVerification `json:"verification,omitempty"`
}

// ReviewActionFace 是单个审查动作的账本公开面：completed/base/extra(授
// 权数)/effective(有效上限)/remaining、逐条授权来源（id/reason/占用态）、
// raw/adjudication/correction 计数与 effective 状态及来源、下一轮准入形
// 态、逐条候选的裁决身份面与投影代数。
type ReviewSourceFace struct {
	ResultDigest        string           `json:"resultDigest"`
	DispatchID          string           `json:"dispatchId"`
	RequirementRevision string           `json:"requirementRevision"`
	Status              string           `json:"status"`
	Message             string           `json:"message"`
	Findings            []review.Finding `json:"findings"`
	Admission           string           `json:"admission"`
	Reason              string           `json:"reason,omitempty"`
	ActualError         string           `json:"actualError,omitempty"`
	DeferralImpact      string           `json:"deferralImpact,omitempty"`
	SuggestedChange     string           `json:"suggestedChange,omitempty"`
}

type ReviewActionFace struct {
	Unadmitted           []ReviewSourceFace    `json:"unadmitted,omitempty"`
	Action               string                `json:"action"`
	Completed            int                   `json:"completed"`
	BaseLimit            int                   `json:"baseLimit"`
	ExtraAuthorized      int                   `json:"extraAuthorized"`
	EffectiveLimit       int                   `json:"effectiveLimit"`
	Remaining            int                   `json:"remaining"`
	NextRoundRequirement string                `json:"nextRoundRequirement"`
	Grants               []ReviewGrantFace     `json:"grants"`
	RawResults           int                   `json:"rawResults"`
	Adjudications        int                   `json:"adjudications"`
	Corrections          int                   `json:"corrections"`
	EffectiveStatus      string                `json:"effectiveStatus"`
	EffectiveSource      string                `json:"effectiveSource"`
	Candidates           []ReviewCandidateFace `json:"candidates"`
	EffectiveRevision    int                   `json:"effectiveRevision"`
}

// RequirementChangeFace 是最近一次修订确认的公开面：确认后的 revision、
// 用户声明的含义分类与来源、勾选的重走范围。只读投影，内容与授权事实
// 以 state 的确认账本为唯一权威。
type RequirementChangeFace struct {
	Revision       string                             `json:"revision"`
	Classification string                             `json:"classification"`
	Scope          []string                           `json:"scope"`
	Source         string                             `json:"source"`
	WorkDecisions  []workflow.RequirementWorkDecision `json:"workDecisions"`
}

// ReviewFace 是 run 的审查投影：两条 series 与拓扑/路线绑定，以及当前
// 权威需求 revision 与最近一次修订确认。
type ReviewFace struct {
	ReadinessProposal *plan.GranularityReview   `json:"readinessProposal,omitempty"`
	Actions           []ReviewActionFace        `json:"actions"`
	Topology          *workflow.TopologyBinding `json:"topology,omitempty"`
	RouteConfirmed    bool                      `json:"routeConfirmed,omitempty"`
	SelectedGates     []string                  `json:"selectedGates,omitempty"`
	// RequirementRevision 是当前权威需求 revision（确认账本末条）。
	RequirementRevision string `json:"requirementRevision"`
	// LastRequirementChange 是最近一次修订确认；从未修订时为空。
	LastRequirementChange *RequirementChangeFace `json:"lastRequirementChange,omitempty"`
	// PlanProposal is the proposed development plan awaiting the user's decision
	// together with the review findings.
	PlanProposal *workflow.PlanProposal `json:"planProposal,omitempty"`
	// PlanRevision is the decided plan the owed revision may still change.
	PlanRevision *workflow.PlanRevision `json:"planRevision,omitempty"`
	// PlanNotice is a plan in use that the user was not asked about.
	PlanNotice *workflow.PlanNotice `json:"planNotice,omitempty"`
	// RuledCases are the main agent's judgments that the user is told about, oldest
	// first: of case reviews and failed cases, of development and repairs handed
	// back unfinished again, and of complete checks that failed before the delivery.
	RuledCases []workflow.RuledCase `json:"ruledCases,omitempty"`
	// UntoldRulings are the oldest judgments the conversation has not shown.
	UntoldRulings []workflow.RuledCase `json:"untoldRulings,omitempty"`
}

// reviewFace 从权威 state 派生只读审查投影（纯函数）。
func reviewFace(state *workflow.State) ReviewFace {
	return ReviewFace{
		ReadinessProposal: state.ReadinessProposal(),
		Actions: []ReviewActionFace{
			reviewActionFace(state, state.ReviewSeries.ProductReview),
			reviewActionFace(state, state.ReviewSeries.StartReadiness),
		},
		Topology:              state.Topology,
		RouteConfirmed:        state.RouteConfirmed,
		SelectedGates:         state.SelectedGates,
		RequirementRevision:   state.RequirementRevision(),
		LastRequirementChange: requirementChangeFace(state),
	}
}

// requirementChangeFace 投影账本中最近一条非初始的确认事实；只有受理
// 初始账目（或账本为空）时返回 nil。
func requirementChangeFace(state *workflow.State) *RequirementChangeFace {
	for index := len(state.RequirementRevisions) - 1; index >= 0; index-- {
		entry := state.RequirementRevisions[index]
		if entry.Classification == workflow.RequirementClassificationIntake {
			return nil
		}
		scope := append([]string{}, entry.DecidedScope...)
		return &RequirementChangeFace{
			Revision:       entry.Revision,
			Classification: entry.Classification,
			Scope:          scope,
			Source:         entry.Source,
			WorkDecisions:  append([]workflow.RequirementWorkDecision{}, entry.WorkDecisions...),
		}
	}
	return nil
}

func reviewActionFace(state *workflow.State, series review.Series) ReviewActionFace {
	occupied := review.OccupiedAuthorizationIDs(series)
	grants := make([]ReviewGrantFace, 0, len(series.Authorizations))
	for _, authorization := range series.Authorizations {
		grants = append(grants, ReviewGrantFace{
			ID:       authorization.ID,
			Reason:   authorization.Reason,
			Occupied: occupied[authorization.ID],
		})
	}
	candidates := make([]ReviewCandidateFace, 0, len(series.RawCandidates))
	for _, candidate := range series.RawCandidates {
		var verifications []workflow.ReviewFindingVerification
		for _, observation := range state.OperatorObservations {
			if observation.Review != nil && observation.Subject == candidate.DispatchID {
				verifications = observation.Review.Findings
			}
		}
		findings := make([]ReviewFindingFace, 0, len(candidate.Findings))
		for index, finding := range candidate.Findings {
			decision, severity, decisionID := review.EffectiveFindingDecision(series, candidate.ResultDigest, finding)
			reason := ""
			for _, item := range series.Adjudications {
				if item.ID == decisionID {
					reason = cmp.Or(item.Reason, item.SeverityRationale)
				}
			}
			for _, item := range series.Corrections {
				if item.ID == decisionID {
					reason = cmp.Or(item.Reason, item.SeverityRationale)
				}
			}
			findings = append(findings, ReviewFindingFace{
				DecisionReason:      reason,
				Evidence:            finding,
				Revised:             state.ReviewFindingRevised(finding),
				ID:                  finding.ID,
				Digest:              finding.Digest,
				Severity:            severity,
				Message:             finding.Message,
				EffectiveDecision:   decision,
				EffectiveDecisionID: decisionID,
			})
			if verifications != nil {
				findings[index].Verification = &verifications[index]
			}
		}
		candidates = append(candidates, ReviewCandidateFace{
			AdvisoryOnly:         len(candidate.Findings) != 0 && !series.ReportRequiresDisposition(candidate),
			Message:              candidate.Message,
			OperatorVerification: candidate.OperatorVerification,
			ResultDigest:         candidate.ResultDigest,
			DispatchID:           candidate.DispatchID,
			RequirementRevision:  candidate.RequirementRevision,
			RawStatus:            candidate.RawStatus,
			Excluded:             review.ResultExcluded(series, candidate.ResultDigest),
			Correctable:          review.ValidateCorrectionTarget(series, candidate, series.Effective.RequirementRevision) == nil,
			Findings:             findings,
		})
	}
	unadmitted := []ReviewSourceFace{}
	var latest uint64
	for _, candidate := range series.RawCandidates {
		latest = max(latest, state.DispatchIssueRevisions[candidate.DispatchID])
	}
	for id, result := range state.Results {
		if result.Review == nil || result.Review.Action != series.Action || slices.ContainsFunc(series.RawCandidates, func(candidate review.RawCandidate) bool { return candidate.DispatchID == id }) {
			continue
		}
		item := ReviewSourceFace{ResultDigest: result.Digest, DispatchID: id, RequirementRevision: result.Review.RequirementRevision, Status: result.Review.Status, Message: result.Review.Message, Findings: result.Review.Findings, Admission: "PENDING"}
		if rejected, exists := state.RejectedResults[id]; exists {
			item.Admission, item.Reason = rejected.Status, rejected.Reason
			item.ActualError, item.DeferralImpact, item.SuggestedChange = rejected.Reason, "这份审查结果不能作为继续流程的依据。", "由原审查任务核对并修正上述问题，再重新提交完整结果。"
			if rejected.ActualError != "" {
				item.ActualError, item.DeferralImpact, item.SuggestedChange = rejected.ActualError, rejected.DeferralImpact, rejected.SuggestedChange
			}
		}
		latest = max(latest, state.DispatchIssueRevisions[id])
		unadmitted = append(unadmitted, item)
	}
	for id, result := range state.StagedResults {
		if result.Review == nil || result.Review.Action != series.Action || slices.ContainsFunc(unadmitted, func(item ReviewSourceFace) bool { return item.DispatchID == id }) {
			continue
		}
		latest = max(latest, state.DispatchIssueRevisions[result.ActionID])
		unadmitted = append(unadmitted, ReviewSourceFace{ResultDigest: result.Digest, DispatchID: id, RequirementRevision: result.Review.RequirementRevision, Status: result.Review.Status, Message: result.Review.Message, Findings: result.Review.Findings, Admission: "PENDING"})
	}
	// A later dispatch's result replaces an unadmitted report as this review's
	// current one; the state keeps the original.
	unadmitted = slices.DeleteFunc(unadmitted, func(item ReviewSourceFace) bool {
		issued, exists := state.DispatchIssueRevisions[item.DispatchID]
		return exists && issued < latest
	})
	slices.SortFunc(unadmitted, func(a, b ReviewSourceFace) int { return strings.Compare(a.DispatchID, b.DispatchID) })
	return ReviewActionFace{
		Unadmitted:           unadmitted,
		Action:               string(series.Action),
		Completed:            series.Completed(),
		BaseLimit:            series.AutomaticLimit,
		ExtraAuthorized:      series.ExtraAuthorized(),
		EffectiveLimit:       series.CurrentLimit(),
		Remaining:            series.RemainingCapacity(),
		NextRoundRequirement: series.NextRoundRequirement(),
		Grants:               grants,
		RawResults:           len(series.RawCandidates),
		Adjudications:        len(series.Adjudications),
		Corrections:          len(series.Corrections),
		EffectiveStatus:      series.Effective.Status,
		EffectiveSource:      series.Effective.Source,
		Candidates:           candidates,
		EffectiveRevision:    series.Effective.Revision,
	}
}

// TerminalSummary is immutable and supports terminal replay without reopening
// the active writer. An aborted run retains its original State here after cleanup.
type TerminalMaterial struct {
	Path   string `json:"path"`
	Digest string `json:"digest"`
}
type TerminalSummary struct {
	Settings            *settings.Effective                  `json:"settings,omitempty"`
	SliceGuarantee      *TerminalMaterial                    `json:"sliceGuarantee,omitempty"`
	LastEvent           *workflow.EventRecord                `json:"lastEvent,omitempty"`
	Termination         *workflow.State                      `json:"termination,omitempty"`
	ValidationDecisions map[string]workflow.RecordedDecision `json:"validationDecisions,omitempty"`
	ValidationRequests  map[string]workflow.PendingAsk       `json:"validationRequests,omitempty"`
	NotGuaranteed       []string                             `json:"notGuaranteedReasons,omitempty"`
	DeferredProblems    []workflow.ProblemDisposition        `json:"deferredProblems,omitempty"`
	WaivedProblems      []workflow.ProblemDisposition        `json:"waivedProblems,omitempty"`
	RunID               string                               `json:"runId"`
	Runtime             string                               `json:"runtime"`
	Status              string                               `json:"status"`
	Revision            uint64                               `json:"revision"`
	Envelope            Envelope                             `json:"envelope"`
	IntakeReceipt       *IntakeReceipt                       `json:"intakeReceipt,omitempty"`
	Next                workflow.NextResult                  `json:"next"`
	Cost                *workflow.RunCost                    `json:"cost,omitempty"`
	GuardBudget         *workflow.GuardBudget                `json:"guardBudget,omitempty"`
	CompletedAt         string                               `json:"completedAt"`
	// Owner 区间端点随终态摘要留存，供 engine run 判定区间相交。
	// endedAt 在终态 owner 协调锁段内与量取同时点盖下。
	OwnerTranscript string `json:"ownerTranscript,omitempty"`
	OwnerStartedAt  string `json:"ownerStartedAt,omitempty"`
	OwnerEndedAt    string `json:"ownerEndedAt,omitempty"`
}

type startIntent struct {
	RunID             string    `json:"runId"`
	Admission         Admission `json:"admission"`
	DefinitionSource  string    `json:"definitionSource"`
	DefinitionDigest  string    `json:"definitionDigest"`
	DefinitionVersion string    `json:"definitionVersion,omitempty"`
}

type StartOptions struct {
	Configuration string
	Settings      *settings.Effective
	Root          string
	Request       StartRequest
	// ArtifactRoot is the candidate test-project root containing injected
	// requirement/solution artifacts. When set, receipt bindings are
	// recomputed before the first state write.
	ArtifactRoot string
	Admission    *Admission
	Definition   *definition.CompiledDefinition
	Capacity     int
	// Owner 是主代理（owner）计量来源声明（transcript＋provider，两者同
	// 时非空才承诺 owner 计量）。
	Owner OwnerBinding
	// Caller is the conversation's live tool call that starts the run. A shell
	// process holds none of the permissions a tool call carries.
	Caller host.Call
}

// Admission is a launcher-derived runtime binding.  It is intentionally
// separate from StartRequest so user input cannot select a package digest or
// installed identity.
type Admission struct {
	LauncherPath            string `json:"launcherPath,omitempty"`
	RegistryPath            string `json:"registryPath"`
	Target                  string `json:"target"`
	Root                    string `json:"root"`
	Provider                string `json:"provider"`
	PackageDigest           string `json:"packageDigest"`
	InstalledTargetIdentity string `json:"installedTargetIdentity"`
	Generation              uint64 `json:"generation"`
	Lease                   string `json:"lease"`
	Token                   string `json:"token"`
}

type Application struct {
	dependencies      Dependencies
	admission         Admission
	root              string
	runID             string
	masterRunID       string
	stateDir          string
	metadata          string
	store             *persistence.Store
	engine            *runstate.Control
	envelope          Envelope
	definition        *definition.CompiledDefinition
	vcs               *vcs.Provider
	runtimeFiles      vcs.RuntimeFiles
	definitionPayload []byte
}

// Start creates an engine candidate run after validating the complete typed
// intake receipt.  Validation happens before the first state directory write.
func (dependencies Dependencies) Start(options StartOptions) (*Application, Run, error) {
	if options.Request.MasterRunID != "" || options.Request.SliceID != "" {
		return nil, Run{}, fmt.Errorf("engine start: children are created by the master controller")
	}
	if strings.HasPrefix(options.Request.IntakeConfirmationReceipt.RequirementSource, ".gates/tmp/repair-requirements/") {
		return dependencies.startRepairRun(options)
	}
	return dependencies.startRun(options, nil, "")
}

func (dependencies Dependencies) startRun(options StartOptions, sliceStart *workflow.SliceRunStart, nativeRoot string) (*Application, Run, error) {
	if strings.TrimSpace(options.Root) == "" {
		return nil, Run{}, fmt.Errorf("engine start: root is required")
	}
	root, err := filepath.Abs(strings.TrimSpace(options.Root))
	if err != nil {
		return nil, Run{}, err
	}
	req := options.Request
	if strings.TrimSpace(req.RunID) == "" {
		return nil, Run{}, fmt.Errorf("engine start: run id is required")
	}
	if !validRunID(req.RunID) {
		return nil, Run{}, fmt.Errorf("engine start: run id %q is invalid", req.RunID)
	}
	if strings.TrimSpace(options.Owner.Transcript) == "" && strings.TrimSpace(options.Owner.Provider) != "" ||
		strings.TrimSpace(options.Owner.Transcript) != "" && strings.TrimSpace(options.Owner.Provider) == "" {
		return nil, Run{}, fmt.Errorf("engine start: owner binding requires both transcript and provider")
	}
	effective := options.Settings
	if effective == nil {
		if sliceStart != nil {
			return nil, Run{}, fmt.Errorf("child requires inherited settings")
		}
		loaded, err := StartConfiguration(root, options.Configuration)
		if err != nil {
			return nil, Run{}, err
		}
		effective = &loaded
	}
	if sliceStart == nil {
		if req.FlowSelection != nil {
			return nil, Run{}, fmt.Errorf("start node overrides are not supported; edit the selected configuration")
		}
		if err := ValidateStartConfiguration(effective.Configuration); err != nil {
			return nil, Run{}, err
		}
	}

	if effective.ConfigurationName == "" {
		return nil, Run{}, fmt.Errorf("engine start: configuration binding name is required")
	}
	req.IntakeConfirmationReceipt = canonicalizeIntakeReceipt(req.IntakeConfirmationReceipt)
	if err := validateConfirmation(req.IntakeConfirmationReceipt); err != nil {
		return nil, Run{}, err
	}
	intake := intakeFiles{}
	artifactRoot := options.ArtifactRoot
	if strings.TrimSpace(artifactRoot) != "" {
		if vcs.SamePath(artifactRoot, root) {
			artifactRoot = root
		}
		if err := intake.validateBindings(artifactRoot, req.IntakeConfirmationReceipt); err != nil {
			return nil, Run{}, err
		}
	}
	digest, err := IntakeDigest(req.IntakeConfirmationReceipt)
	if err != nil {
		return nil, Run{}, err
	}
	req.IntakeConfirmationReceipt.Digest = digest
	if strings.TrimSpace(options.Request.IntakeConfirmationReceipt.Digest) != "" && options.Request.IntakeConfirmationReceipt.Digest != digest {
		return nil, Run{}, fmt.Errorf("%s: intake confirmation digest mismatch", InvalidIntakeConfirmation)
	}
	if sliceStart == nil {
		if err := validateIntakeClarification(req.IntakeConfirmationReceipt); err != nil {
			return nil, Run{}, err
		}
	}
	var initialMaterials *IntakePreview
	if strings.TrimSpace(artifactRoot) != "" && sliceStart == nil {
		preview, err := intake.capture(artifactRoot, &req.IntakeConfirmationReceipt)
		if err != nil {
			return nil, Run{}, err
		}
		initialMaterials = &preview
	}

	confirmation := req.IntakeConfirmationReceipt
	if sliceStart != nil {
		confirmation = *sliceStart.Binding.InheritedIntake
	}
	activation, err := intake.initialGuarantee(root, confirmation)
	if err != nil {
		return nil, Run{}, err
	}
	// The selection is checked before any startup work and again under the
	// configuration lock at commit.
	if sliceStart == nil {
		if err := checkIntakeSelection(root, req.IntakeConfirmationReceipt, effective.ConfigurationName, intake); err != nil {
			return nil, Run{}, err
		}
	}

	if sliceStart == nil && options.Admission != nil && options.Caller.Provider != "" && !options.Caller.Shell {
		if err := dependencies.checkStartPermissions(root, options.Admission.Provider, *effective, options.Caller); err != nil {
			return nil, Run{}, err
		}
	}

	acquireRun := coordination.AcquireRun
	if sliceStart != nil {
		acquireRun = coordination.AcquireRunWaiting
	}
	runUnlock, err := acquireRun(root, req.RunID)
	if err != nil {
		return nil, Run{}, err
	}
	defer runUnlock()
	recoveredDefinition, err := dependencies.recoverStartIntent(root, req.RunID, req.IntakeConfirmationReceipt)
	if err != nil {
		return nil, Run{}, err
	}
	if recoveredDefinition != nil {
		options.Definition = recoveredDefinition.Definition
		req.DefinitionDigest = definition.Digest(recoveredDefinition.Payload)
		req.DefinitionSource = DefaultDefinitionSource
	}
	// Reject IDs occupied by retained run files before creating engine files.
	retainedDir := filepath.Join(root, ".gates", "tmp", req.RunID)
	if _, statErr := os.Stat(retainedDir); statErr == nil {
		return nil, Run{}, fmt.Errorf("run %q already exists with retained workflow state", req.RunID)
	} else if !os.IsNotExist(statErr) {
		return nil, Run{}, statErr
	}
	if _, statErr := os.Stat(filepath.Join(root, filepath.FromSlash(settings.ProjectResultsDirectory), req.RunID+".json")); statErr == nil {
		return nil, Run{}, fmt.Errorf("run %q already has a retained workflow result", req.RunID)
	} else if !os.IsNotExist(statErr) {
		return nil, Run{}, statErr
	}
	if options.Admission == nil {
		return nil, Run{}, fmt.Errorf("UNREGISTERED_INSTALL: candidate start requires launcher admission")
	}
	admission := *options.Admission
	admission.Root = root
	if strings.TrimSpace(req.Provider) == "" {
		req.Provider = admission.Provider
	}
	if req.Provider != admission.Provider {
		return nil, Run{}, fmt.Errorf("UNREGISTERED_INSTALL: provider does not match admitted target")
	}
	_, runtimeFiles, err := dependencies.currentInstallation(admission)
	if err != nil {
		return nil, Run{}, err
	}
	var vcsProvider *vcs.Provider
	var initialSnapshot string
	if nativeRoot == "" {
		nativeRoot = root
	}
	if sliceStart == nil {
		intake := req.IntakeConfirmationReceipt
		if req.VCS == "" {
			req.VCS = intake.VCS
		} else if intake.VCS != "" && !strings.EqualFold(req.VCS, intake.VCS) {
			return nil, Run{}, fmt.Errorf("the selected intake uses %s, not %s; precheck again with the other version control and select its configuration", intake.VCS, req.VCS)
		}
		if req.VCS, err = vcs.Select(nativeRoot, req.VCS, dependencies.vcsRunner(root)); err != nil {
			return nil, Run{}, err
		}
		vcsProvider = dependencies.projectVCSProvider(root, nativeRoot, req, runtimeFiles)
		current, err := vcsProvider.Resolve()
		if err != nil {
			return nil, Run{}, err
		}
		if strings.TrimSpace(req.BaseSnapshot) == "" {
			req.BaseSnapshot = cmp.Or(intake.BaseSnapshot, current)
		}
		boundBase, err := vcsProvider.BindIdentity(req.BaseSnapshot)
		if err != nil {
			return nil, Run{}, err
		}
		if intake.BaseSnapshot != "" && boundBase != intake.BaseSnapshot {
			return nil, Run{}, fmt.Errorf("the selected intake starts from %s, not %s; precheck again with the other baseline and select its configuration", intake.BaseSnapshot, boundBase)
		}
		req.BaseSnapshot = boundBase
		if err := vcsProvider.IsAncestorOrEqual(req.BaseSnapshot, current); err != nil {
			return nil, Run{}, fmt.Errorf("base snapshot %s: %w", req.BaseSnapshot, err)
		}
		initialSnapshot = current
	}
	if strings.TrimSpace(req.PackageDigest) != "" && admissionFromRequest(req).PackageDigest != options.Admission.PackageDigest {
		return nil, Run{}, fmt.Errorf("UNREGISTERED_INSTALL: package digest does not match admitted target")
	}
	if strings.TrimSpace(req.InstalledTargetIdentity) != "" && req.InstalledTargetIdentity != options.Admission.InstalledTargetIdentity {
		return nil, Run{}, fmt.Errorf("UNREGISTERED_INSTALL: installed target identity does not match admitted target")
	}
	req.AdmissionRegistryPath = admission.RegistryPath
	req.AdmissionTarget = admission.Target
	req.AdmissionRoot = admission.Root
	if req.MasterRunID == "" || req.PackageDigest == "" {
		req.PackageDigest = admission.PackageDigest
	}
	req.AdmissionPackageDigest = admission.PackageDigest
	req.InstalledTargetIdentity = options.Admission.InstalledTargetIdentity
	req.AdmissionGeneration = options.Admission.Generation
	req.AdmissionLease = options.Admission.Lease
	req.AdmissionToken = options.Admission.Token
	if strings.TrimSpace(req.PackageDigest) == "" {
		return nil, Run{}, fmt.Errorf("UNREGISTERED_INSTALL: package digest is required")
	}
	if strings.TrimSpace(req.InstalledTargetIdentity) == "" {
		return nil, Run{}, fmt.Errorf("UNREGISTERED_INSTALL: installed target identity is required")
	}
	if strings.TrimSpace(req.DefinitionSource) == "" {
		req.DefinitionSource = DefaultDefinitionSource
	}
	if strings.TrimSpace(req.DefinitionDigest) == "" {
		req.DefinitionDigest = definition.WorkflowDefinitionDigest
	}
	if options.Capacity < 0 {
		return nil, Run{}, fmt.Errorf("engine start: capacity must be non-negative")
	}
	if options.Capacity != 0 {
		copy := *effective
		copy.Values.Capacity = options.Capacity
		copy.Sources = maps.Clone(effective.Sources)
		copy.Sources["capacity"] = "start option"
		effective = &copy
	}
	// A child carries the master's flow selection in its start binding.
	if req.FlowSelection == nil && sliceStart == nil {
		req.FlowSelection = effective.Configuration.FlowSelection
	}
	options.Capacity = effective.Values.Capacity
	tokenCap := effective.Values.TokenCap
	frozen := *effective
	frozen.Values.TokenCap = nil
	cd := options.Definition
	reg := definition.WorkflowRegistry()
	if cd == nil {
		cd, err = definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
		if err != nil {
			return nil, Run{}, err
		}
	}
	if err := worker.ValidateDefinition(cd); err != nil {
		return nil, Run{}, err
	}
	definitionPayload, err := definition.Encode(cd)
	if err != nil {
		return nil, Run{}, err
	}
	if req.DefinitionDigest != definition.Digest(definitionPayload) {
		return nil, Run{}, unsupported("definitionDigest", definition.Digest(definitionPayload), req.DefinitionDigest)
	}
	if req.DefinitionSource != DefaultDefinitionSource {
		return nil, Run{}, unsupported("definitionSource", DefaultDefinitionSource, req.DefinitionSource)
	}
	stateDir := filepath.Join(root, filepath.FromSlash(EngineNamespace), req.RunID)
	// already-exists 与恢复共用同一成立判据：活动 state 或终态证据任一在
	// 即拒——已完成 run 不可重启，终态证据不动。
	established, statErr := runDirectoryEstablished(stateDir)
	if statErr != nil {
		return nil, Run{}, statErr
	}
	if established {
		return nil, Run{}, fmt.Errorf("engine start: run %q already exists", req.RunID)
	}
	if sliceStart != nil {
		activation.RequirementRevision = sliceStart.Binding.RequirementRevision
	} else if host.ControllerChild(req.Provider, req.Provider) {
		// The controller's children share its program. Every session of its own
		// resolves its program at dispatch.
		frozen, err = settings.Freeze(req.Provider, frozen)
		if err != nil {
			return nil, Run{}, err
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, Run{}, err
	}
	releaseConfigurations, err := settings.LockConfigurations(root, home)
	if err != nil {
		return nil, Run{}, err
	}
	defer releaseConfigurations()
	// Confirmation carries the selected name, not a library lease.
	// Keep the exact name resolvable through the binding's durable commit.
	currentConfiguration, err := configurationLibrary(root)(frozen.ConfigurationName)
	if err != nil {
		return nil, Run{}, fmt.Errorf("engine start: %w", err)
	}
	if sliceStart == nil {
		unlock, err := lockIntakeSelection(root, req.IntakeConfirmationReceipt.IntakeID)
		if err != nil {
			return nil, Run{}, err
		}
		defer unlock()
		current := frozen
		current.Configuration = currentConfiguration
		selection, err := validateIntakeSelection(root, req.IntakeConfirmationReceipt, current, intakeFiles{})
		if err != nil {
			return nil, Run{}, err
		}
		if err := checkUnusedIntake(root, selection.IntakeID); err != nil {
			return nil, Run{}, err
		}
		req.IntakeSelection = &selection
		// The library value is re-read and re-validated at commit so a stale
		// confirmation cannot start a run the current selection cannot support.
		if err := ValidateStartConfiguration(currentConfiguration); err != nil {
			return nil, Run{}, err
		}
		req.FlowSelection = currentConfiguration.FlowSelection
		// Revalidate the chosen configuration before checking the source tree;
		// neither a stale choice nor unsubmitted inputs may create startup state.
		if err := vcsProvider.VerifyReady(); err != nil {
			return nil, Run{}, fmt.Errorf("engine start: %w", err)
		}
	}
	if initialMaterials != nil {
		if err := validateRepairConfiguration(initialMaterials.Content, currentConfiguration); err != nil {
			return nil, Run{}, err
		}
	}
	frozen.Configuration = currentConfiguration
	releaseGateSources, err := prompts.ReadLockGateFiles(admission.Target, root, home)
	if err != nil {
		return nil, Run{}, err
	}
	defer releaseGateSources()
	if sliceStart != nil {
		parent, err := dependencies.Open(root, req.MasterRunID)
		if err != nil {
			return nil, Run{}, err
		}
		releaseParent, err := parent.acquireNativeWindow()
		if err != nil {
			return nil, Run{}, err
		}
		defer releaseParent()
		snapshot, err := parent.engine.Load()
		if err != nil {
			return nil, Run{}, err
		}
		expected, err := snapshot.State.ChildStartup(req.RunID)
		if err != nil {
			return nil, Run{}, err
		}
		if !reflect.DeepEqual(expected.Binding, sliceStart.Binding) || !reflect.DeepEqual(expected.Topology, sliceStart.Topology) {
			return nil, Run{}, fmt.Errorf("child startup differs from the parent's original plan")
		}
	}
	intentPath := startIntentPath(root, req.RunID)
	// The admitted prefix is one bounded local write window. The intent carries
	// its own binding so recovery and failed-start cleanup cannot adopt a caller.
	prefixErr := admission.write(func() error {
		userGates, _ := settings.GateDirs(root, home)
		if err := lifecycle.RegisterProjectLocation(lifecycle.ProjectLocations(userGates), root); err != nil {
			return err
		}
		if err := writeJSONAtomic(intentPath, startIntent{RunID: req.RunID, Admission: admission, DefinitionSource: req.DefinitionSource, DefinitionDigest: req.DefinitionDigest, DefinitionVersion: string(cd.Version)}); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(stateDir), 0o700); err != nil {
			return err
		}
		if err := os.Mkdir(stateDir, 0o700); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return fmt.Errorf("engine start: run %q already exists", req.RunID)
			}
			return err
		}
		lock, err := os.OpenFile(filepath.Join(stateDir, "promotion.lock"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err != nil {
			return err
		}
		if err := lock.Close(); err != nil {
			return err
		}
		if err := writeJSONAtomic(filepath.Join(stateDir, "request.json"), req); err != nil {
			return err
		}
		return writeFileAtomic(filepath.Join(stateDir, "workflow.json"), definitionPayload, 0600)
	})
	if prefixErr != nil {
		return nil, Run{}, prefixErr
	}
	// Any failure after the prefix retains its evidence if installation moved.
	// Established state and side effects stay available for normal reconciliation.
	cleanupFailedStart := func(cause error) error {
		if sliceStart != nil {
			return cause
		}
		if err := admission.write(func() error {
			if err := os.RemoveAll(filepath.Join(root, ".gates", "tmp", req.RunID)); err != nil {
				return err
			}
			if err := os.RemoveAll(stateDir); err != nil {
				return err
			}
			return os.Remove(intentPath)
		}); err != nil {
			return errors.Join(cause, err)
		}
		return cause
	}
	env := Envelope{
		Writer: persistence.Writer, StateSchemaVersion: definition.StateSchemaVersion,
		WorkflowDefinitionVersion: string(cd.Version),
		DefinitionSource:          req.DefinitionSource, DefinitionDigest: req.DefinitionDigest,
		PackageDigest: req.PackageDigest, InstalledTargetIdentity: req.InstalledTargetIdentity,
	}
	store, err := persistence.NewStore(stateDir, runPersistenceConfig(persistence.Config{Envelope: &env, AcquireAdmission: admission.acquire}))
	if err != nil {
		return nil, Run{}, cleanupFailedStart(err)
	}
	cfg := workflow.Config{}
	cfg.FlowSelection = req.FlowSelection
	cfg.Settings = &frozen
	cfg.VCSName = req.VCS
	cfg.NativeHandle = req.NativeHandle
	cfg.RequirementGuarantee = activation
	cfg.NativeRoot = nativeRoot
	cfg.Definition = cd
	cfg.Registry = reg
	cfg.Capacity = options.Capacity
	eng, err := runstate.New(store, cfg, dependencies.runSources(root, admission, runtimeFiles))
	if err != nil {
		return nil, Run{}, cleanupFailedStart(err)
	}
	if sliceStart != nil {
		bootstrap := &Application{dependencies: dependencies, admission: admission, stateDir: stateDir}
		unlock, err := bootstrap.acquireNativeWindow()
		if err != nil {
			return nil, Run{}, err
		}
		err = dependencies.initializeRun(eng, root, req, initialSnapshot, sliceStart, options.Owner, tokenCap, admission, cd, initialMaterials)
		unlock()
		if err != nil {
			return nil, Run{}, err
		}
		vcsProvider = dependencies.projectVCSProvider(root, nativeRoot, req, runtimeFiles)
	} else if err := dependencies.initializeRun(eng, root, req, initialSnapshot, nil, options.Owner, tokenCap, admission, cd, initialMaterials); err != nil {
		return nil, Run{}, cleanupFailedStart(err)
	}
	f := &Application{dependencies: dependencies, admission: admission, root: root, runID: req.RunID, masterRunID: req.MasterRunID, stateDir: stateDir, metadata: filepath.Join(stateDir, "request.json"), store: store, engine: eng, envelope: env, definition: cd, definitionPayload: definitionPayload, vcs: vcsProvider, runtimeFiles: runtimeFiles}
	run, err := f.project(nil)
	if err != nil {
		return nil, Run{}, cleanupFailedStart(err)
	}
	if err := admission.write(func() error { return os.Remove(intentPath) }); err != nil {
		return nil, Run{}, err
	}
	return f, run, nil
}

// initializeRun owns the initial workflow, cost envelope and lifecycle binding.
// The configured engine carries the native root and definition; initial cost
// and lifecycle facts are bound before any workflow dispatch.
func (dependencies Dependencies) initializeRun(eng *runstate.Control, root string, req StartRequest, initialSnapshot string, sliceStart *workflow.SliceRunStart, owner OwnerBinding, tokenCap *int64, admission Admission, cd *definition.CompiledDefinition, initialMaterials *IntakePreview) error {
	// A child stays PREPARING until the master accepts every native proof.
	phase := workflow.PhaseIntakeRegistered
	if sliceStart != nil {
		phase = workflow.PhasePreparing
	}
	view, err := workflow.NewPlanningState(cd.Version, phase)
	if err != nil {
		return err
	}
	if initialMaterials != nil {
		if err := admission.write(func() error { return saveIntake(filepath.Join(root, EngineNamespace, req.RunID), *initialMaterials) }); err != nil {
			return err
		}
	}
	if err := eng.InitWithMetadata(view, req.Provider, runstate.Observation{}, req.RunID, &req.IntakeConfirmationReceipt, req.BaseSnapshot, initialSnapshot, sliceStart); err != nil {
		return err
	}
	// owner 区间扫描、标记与 token cap 绑定在 lockOwnerCost 内执行，
	// 使后到者的扫描可见先到者的 owner 来源。无 owner 来源时不取锁。
	bindOwnerCost := func() error {
		if strings.TrimSpace(owner.Transcript) == "" || strings.TrimSpace(owner.Provider) == "" {
			return eng.BindCostSources(captureOwnerBinding(root, req.RunID, owner), tokenCap, runstate.Observation{})
		}
		release, err := lockOwnerCost(root)
		if err != nil {
			return err
		}
		defer release()
		binding := captureOwnerBinding(root, req.RunID, owner)
		if err := eng.BindCostSources(binding, tokenCap, runstate.Observation{}); err != nil {
			return err
		}
		// 区间重叠事实双边持久：把重叠补写进每个共享 owner transcript 的活动
		// engine peer。被安装 fence 的 peer 不再写；自身相交事实照常保守
		// 报告 unavailable，其他写失败上抛。
		return dependencies.markOverlappingEnginePeers(root, req.RunID, binding.Transcript)
	}
	return bindOwnerCost()
}

// Open loads an existing engine run and validates its complete identity
// before exposing a writer.
func (dependencies Dependencies) Open(root, runID string) (*Application, error) {
	f, _, err := dependencies.open(root, runID, dependencies.ResolveInstallation)
	return f, err
}

// openRelated opens a run that belongs with this one on the installation this
// one was opened with; the loader rejects a run bound to another.
func (f *Application) openRelated(runID string) (*Application, workflow.Snapshot, error) {
	return f.dependencies.open(f.root, runID, func(Admission) (Admission, vcs.RuntimeFiles, error) { return f.admission, f.runtimeFiles, nil })
}

func (dependencies Dependencies) open(root, runID string, resolve func(Admission) (Admission, vcs.RuntimeFiles, error)) (*Application, workflow.Snapshot, error) {
	original, err := loadOriginalRun(root, runID)
	if err != nil {
		return nil, workflow.Snapshot{}, err
	}
	root, stateDir, req := original.root, original.dir, original.request
	env, resolved := original.envelope, original.rules
	originalAdmission := admissionFromRequest(req)
	admission, runtimeFiles, installationErr := resolveCurrentInstallation(originalAdmission, resolve)
	if installationErr != nil {
		if path, err := unfinishedRunPath(stateDir); err != nil || path != "" {
			return nil, workflow.Snapshot{}, installationErr
		}
		admission = originalAdmission
	}
	if err := admission.validate(); err != nil {
		return nil, workflow.Snapshot{}, err
	}
	if !admission.matchesRoot(root) {
		return nil, workflow.Snapshot{}, fmt.Errorf("UNREGISTERED_INSTALL: run root does not match its admitted root")
	}
	cfg := workflow.Config{}
	cfg.VCSName, cfg.NativeHandle = req.VCS, req.NativeHandle
	loaded, err := original.loadState(cfg, admission.acquire, dependencies.runSources(root, admission, runtimeFiles))
	if err != nil {
		return nil, workflow.Snapshot{}, err
	}
	f := &Application{dependencies: dependencies, admission: admission, root: root, runID: runID, masterRunID: req.MasterRunID, stateDir: stateDir, metadata: filepath.Join(stateDir, "request.json"), store: loaded.store, engine: loaded.engine, envelope: env, definition: resolved.Definition, definitionPayload: resolved.Payload, vcs: dependencies.projectVCSProvider(root, loaded.nativeRoot, req, runtimeFiles), runtimeFiles: runtimeFiles}
	if installationErr != nil {
		_, retired, err := f.RetiredTerminal()
		if err != nil {
			return nil, workflow.Snapshot{}, err
		}
		if !retired {
			return nil, workflow.Snapshot{}, installationErr
		}
	}
	return f, loaded.snapshot, nil
}

// RetiredTerminal reads a fully retired run under the native publication window.
// Incomplete cleanup retains its original admitted writer.
func (f *Application) RetiredTerminal() (Run, bool, error) {
	if f == nil || f.engine == nil {
		return Run{}, false, fmt.Errorf("engine terminal read: nil façade")
	}
	if _, err := f.engine.Load(); !isMissingEngineState(err) {
		return Run{}, false, nil
	}
	unlock, err := coordination.AcquireExistingPathWaiting(f.promotionLockPath(), promotionLockDescription)
	if err != nil {
		return Run{}, false, err
	}
	// Only a fully retired run is a pure read. Recheck its current authority
	// under the window; unfinished cleanup must enter the admitted writer.
	defer unlock()
	return f.retiredTerminalInWindow()
}

func (f *Application) retiredTerminalInWindow() (Run, bool, error) {
	if _, err := f.engine.Load(); !isMissingEngineState(err) {
		return Run{}, false, nil
	}
	summary, err := f.readSummary()
	path, pendingErr := unfinishedRunPath(f.stateDir)
	if pendingErr != nil {
		return Run{}, false, nil
	}
	if err == nil && f.terminalEvidenceComplete(summary) && path == "" {
		return f.runFromSummary(summary), true, nil
	}
	return Run{}, false, nil
}

// Drive performs Observe → Decide → SelectIssued.  A run whose enabled nodes
// leave no issued work settles deterministic steps and retains an immutable
// Complete summary.
func (f *Application) Drive() (Run, error) {
	return f.DriveAs(host.Call{})
}

// DriveAs is Drive for a known caller, which may be a confined shell.
func (f *Application) DriveAs(caller host.Call) (Run, error) {
	result, err := f.AdmitAndAdvance(context.Background(), Session{ObserveOnly: true, Caller: caller})
	return result.Run, errors.Join(err, result.Failures[f.runID], result.childControlError)
}

func (f *Application) advanceLocal(enqueueChild func(*Application, uint64)) (Run, error) {
	window := &heldWindow{}
	unlock, err := f.acquireWriteWindow()
	if err != nil {
		return Run{}, err
	}
	window.unlock = unlock
	run, err := func() (Run, error) {
		defer window.release()
		return f.driveInWindow(window, enqueueChild)
	}()
	if err == nil && run.SliceReceipt != nil {
		err = f.handoffSliceReceipt(*run.SliceReceipt)
	}
	if err == nil && !run.driveSettled() {
		var requested bool
		requested, err = f.RequestWorkflowChoice()
		if err == nil && requested {
			run, err = f.Show()
		}
	}
	return run, err
}

// recordIntakeReceipt persists this run's original confirmation through the
// first-drive handler. Parent controls may arrive before the child's first drive.
func (f *Application) recordIntakeReceipt(s *workflow.State) error {
	if s.IntakeReceipt != nil {
		return nil
	}
	confirmation := s.IntakeConfirmationReceipt
	if confirmation == nil {
		return fmt.Errorf("%s: start confirmation is missing", InvalidIntakeConfirmation)
	}
	digest, err := IntakeDigest(*confirmation)
	if err != nil {
		return err
	}
	_, err = f.engine.RecordIntakeReceipt(workflow.IntakeReceipt{Confirmation: *confirmation, IntakeDigest: digest}, runstate.Observation{})
	return err
}

// driveInWindow consumes the caller's existing window without reentry.
// When window is the parent write window, an unestablished child start
// releases it before startRun and acquires it again before the parent writes.
func (f *Application) driveInWindow(window *heldWindow, enqueueChild func(*Application, uint64)) (Run, error) {
	if run, retired, err := f.retiredTerminalInWindow(); err != nil {
		return Run{}, err
	} else if retired {
		return run, nil
	}
	if err := f.ensureDefinitionPayload(); err != nil {
		return Run{}, err
	}
	if err := f.syncResetRequirement(); err != nil {
		return Run{}, err
	}
	// Recovery is a write-side reconciliation step: it may create/remove the
	// protocol lock and orphan temp files.  Keep it out of Open/Show/Status/Next
	// so those read-only paths cannot mutate directory metadata.
	if err := f.recoverTerminalIntent(); err != nil {
		return Run{}, err
	}
	if statErr := persistence.ObserveState(f.stateDir, func(path string) error {
		_, err := os.Stat(path)
		return err
	}); statErr == nil {
		if _, recoverErr := f.store.Recover(); recoverErr != nil {
			return Run{}, recoverErr
		}
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		return Run{}, statErr
	}
	snap, err := f.engine.Load()
	if err != nil {
		if !isMissingEngineState(err) {
			return Run{}, err
		}
		if summary, sumErr := f.readSummary(); sumErr == nil {
			return f.runFromSummary(summary), nil
		}
		return Run{}, err
	}
	if _, aborted := snap.State.AbortDecision(); snap.State.Phase == workflow.PhaseSliceReady && !aborted && !snap.State.ResetPending() && len(snap.State.PendingHostActions) == 0 {
		if err := f.publishSliceReceipt(snap.State.SliceReceipt); err != nil {
			return Run{}, err
		}
		return f.project(&snap)
	}
	terminalReady := snap.State.Phase == workflow.PhaseTerminal || snap.State.DeliveryComplete(f.definition) && snap.State.ResourcesCleaned()
	if !terminalReady {
		if err := f.discoverSliceReceipts(snap.State); err != nil {
			return Run{}, err
		}
	}
	if err := f.recordIntakeReceipt(snap.State); err != nil {
		return Run{}, err
	}
	if err := f.registerIntakeRequirement(); err != nil {
		return Run{}, err
	}
	var plan *workflow.Plan
	var currentSnapshot *workflow.Snapshot
	if terminalReady {
		plan, _, err = f.engine.Plan(runstate.Observation{})
		if err != nil {
			return Run{}, err
		}
	} else {
		for {
			if err := f.syncReleasedChildren(nil, enqueueChild); err != nil {
				return Run{}, err
			}
			if err := f.driveChildren(window, enqueueChild); err != nil {
				return Run{}, err
			}
			window.release()
			input, sampleErr := f.executionSamples(nil)
			if sampleErr == nil {
				sampleErr = window.acquire(f)
			}
			if sampleErr != nil {
				return Run{}, sampleErr
			}
			if run, retired, err := f.retiredTerminalInWindow(); err != nil {
				return Run{}, err
			} else if retired {
				return run, nil
			}
			plan, _, err = f.engine.Drive(input)
			if err != nil {
				break
			}
			progress, nativeErr := f.driveNative(window)
			if nativeErr != nil {
				return Run{}, nativeErr
			}
			if progress {
				continue
			}
			current, loadErr := f.engine.Load()
			if loadErr != nil {
				return Run{}, loadErr
			}
			if current.State.NativeRoot != "" && !current.State.DeliveryComplete(f.definition) && current.State.FinalValidationComplete(f.definition) {
				if _, promoteErr := f.prepareCandidate(); promoteErr != nil {
					return Run{}, promoteErr
				}
				continue
			}
			if current.State.ChildCreation == nil && !current.State.ResetPending() && !current.State.ResourcesCleaned() && current.State.CleanupEligible(f.definition) {
				if err := f.engine.BeginCleanup(runstate.Observation{}); err != nil {
					return Run{}, err
				}
				continue
			}
			currentSnapshot = &current
			break
		}
	}
	if err != nil {
		// 修订屏障冻结推进，沿原 Ask 等待用户决定。
		var rejected *workflow.RejectedError
		if !errors.As(err, &rejected) || rejected.Code != workflow.CodeChangeBarrierActive {
			return Run{}, err
		}
	}
	// Native delivery has one verifier. A child freezes a recoverable checkpoint;
	// an ordinary run seals. An abort consumes its existing decision.
	if plan != nil && plan.Next.Kind == workflow.KindComplete {
		currentSnapshot = nil
		current, loadErr := f.engine.Load()
		if loadErr != nil {
			return Run{}, loadErr
		}
		if _, aborted := current.State.AbortDecision(); !aborted {
			var deliveryErr error
			if current.State.SliceChild != nil {
				deliveryErr = f.checkpointDeliveredInWindow()
			} else {
				deliveryErr = f.sealDelivered()
			}
			if deliveryErr != nil {
				return Run{}, deliveryErr
			}
		}
	}
	if currentSnapshot == nil {
		current, loadErr := f.engine.Load()
		if loadErr != nil {
			return Run{}, loadErr
		}
		currentSnapshot = &current
	}
	materials, originals, err := f.workerMaterials(currentSnapshot.State, true)
	if err != nil {
		return Run{}, err
	}
	run, err := f.projectWithWorkerMaterials(currentSnapshot, materials, originals)
	if err != nil {
		return Run{}, err
	}
	if run.terminal() {
		// 终态发布前在 owner 协调锁内重扫区间并量取 owner 终态差值（幂等；
		// 只作报告），区间端点随终态摘要留存。摘要不可变：重入的 Drive 不改写
		// 已落盘字节。
		interval, err := f.finishOwnerCost()
		if err != nil {
			return Run{}, err
		}
		if run.Status == "ABORTED" {
			if err := f.engine.FreezeAbortedSlice(interval.endedAt, runstate.Observation{}); err != nil {
				return Run{}, err
			}
		}
		if run, err = f.project(nil); err != nil {
			return Run{}, err
		}
		if run.Status == "ABORTED" || run.Status == "COMPLETE" && run.Termination.NativeRoot != "" {
			if err := f.finalizeTerminal(run, interval); err != nil {
				return Run{}, err
			}
		} else if err := f.writeSummaryValue(summaryForRun(run, interval)); err != nil {
			return Run{}, err
		}
	}
	return run, nil
}

// sealDelivered sends the shared native delivery proof to ordinary run sealing.
func (f *Application) sealDelivered() error {
	identity, _, err := f.verifyDelivered()
	if err != nil {
		return err
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		return err
	}
	if snapshot.State.Phase == workflow.PhaseTerminal {
		return nil
	}
	summary, err := f.readTerminalIntent()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err != nil || !f.terminalEvidenceComplete(summary) || summary.Revision != snapshot.Revision+1 {
		interval, err := f.finishOwnerCost()
		if err != nil {
			return err
		}
		snapshot, err = f.engine.Load()
		if err != nil {
			return err
		}
		run, err := f.project(nil)
		if err != nil {
			return err
		}
		data, err := json.Marshal(snapshot.State)
		if err != nil {
			return err
		}
		var terminal workflow.State
		if err := json.Unmarshal(data, &terminal); err != nil {
			return err
		}
		terminal.Phase = workflow.PhaseTerminal
		run.Termination = &terminal
		run.Status = "COMPLETE"
		run.Revision++
		run.Next = workflow.NextResult{Kind: workflow.KindComplete}
		summary = summaryForRun(run, interval)
		summary.SliceGuarantee, err = f.materializeSliceGuarantee(snapshot.State)
		if err != nil {
			return err
		}
		if !f.terminalEvidenceComplete(summary) {
			return fmt.Errorf("terminal material requires concluded delivery and cleanup")
		}
		if err := f.admission.write(func() error { return writeJSONAtomic(terminalIntentPath(f.stateDir), summary) }); err != nil {
			return err
		}
	}
	// The complete intent precedes terminal publication and child retirement.
	// Finalization consumes that same material after native identity is verified.
	if _, _, err := f.verifyDelivered(); err != nil {
		return err
	}
	if _, err := f.terminalSummaryPublished(summary); err != nil {
		return err
	}
	return f.engine.SealTerminal(identity, runstate.Observation{})
}

// verifyDelivered observes the promoted native snapshot and tree, the clean
// worktree and its baseline ancestry. Both seal and child checkpoint use it.
func (f *Application) verifyDelivered() (string, string, error) {
	if f.vcs == nil {
		return "", "", fmt.Errorf("engine delivery: run %q has no native VCS provider for delivery verification", f.runID)
	}
	snap, err := f.engine.Load()
	if err != nil {
		return "", "", err
	}
	if !snap.State.DeliveryComplete(f.definition) {
		return "", "", fmt.Errorf("engine delivery: current final validation and exact promotion mapping are incomplete")
	}
	head, err := f.vcs.Resolve()
	if err != nil {
		return "", "", err
	}
	if head != snap.State.PromotedSnapshot {
		return "", "", fmt.Errorf("engine delivery: native VCS identity %s does not match the promoted snapshot %s", head, snap.State.PromotedSnapshot)
	}
	native, err := f.deliveryWorkspace(snap.State)
	if err != nil {
		return "", "", err
	}
	if err := native.VerifyReady(); err != nil {
		return "", "", err
	}
	if err := f.vcs.IsAncestorOrEqual(snap.State.BaseSnapshot, head); err != nil {
		return "", "", err
	}
	if snap.State.SliceChild == nil {
		if err := f.vcs.VerifyDeliveryHistory(snap.State.BaseSnapshot, head); err != nil {
			return "", "", err
		}
	}

	tree, err := f.vcs.TreeDigest(head)
	if err != nil {
		return "", "", err
	}
	if tree != snap.State.PromotedDigest {
		return "", "", fmt.Errorf("engine delivery: native tree %s does not match the verified promoted tree %s", tree, snap.State.PromotedDigest)
	}
	return head, tree, nil
}

// checkpointDeliveredInWindow freezes owner measurement before publishing a
// slice receipt. The caller holds the write window. A committed receipt can be
// published again without measuring the owner again.
func (f *Application) checkpointDeliveredInWindow() error {
	snap, err := f.engine.Load()
	if err != nil {
		return err
	}
	if snap.State.SliceReceipt == nil {
		if err := func() error {
			release, err := lockOwnerCost(f.root)
			if err != nil {
				return err
			}
			defer release()
			head, tree, err := f.verifyDelivered()
			if err != nil {
				return err
			}
			interval, owner, err := f.observeOwnerCost()
			if err != nil {
				return err
			}
			return f.engine.CheckpointSlice(head, tree, owner, interval.endedAt, runstate.Observation{})
		}(); err != nil {
			return err
		}
		if snap, err = f.engine.Load(); err != nil {
			return err
		}
	}
	return f.publishSliceReceipt(snap.State.SliceReceipt)
}

// publishSliceReceipt materializes evidence from the state-owned frozen value.
// Recovery verifies the immutable object, so later legitimate HEAD movement does
// not redefine a completed checkpoint or its owner interval.
func (f *Application) publishSliceReceipt(receipt *workflow.SliceReceipt) error {
	if receipt == nil || receipt.Digest != receipt.Receipt.CanonicalDigest() {
		return fmt.Errorf("engine slice checkpoint: frozen receipt is unavailable or inconsistent")
	}
	if f.vcs == nil {
		return fmt.Errorf("engine slice checkpoint: Git provider is required")
	}
	if err := f.vcs.Verify(receipt.Receipt.Snapshot); err != nil {
		return err
	}
	tree, err := f.vcs.TreeDigest(receipt.Receipt.Snapshot)
	if err != nil {
		return err
	}
	if tree != receipt.Receipt.Tree {
		return fmt.Errorf("engine slice checkpoint: frozen snapshot tree differs from its receipt")
	}
	path := filepath.Join(f.stateDir, "slice-receipt.json")
	data, err := atomicfile.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var published workflow.SliceReceipt
	if err != nil || json.Unmarshal(data, &published) != nil || published.Digest != receipt.Digest || published.Receipt.CanonicalDigest() != receipt.Digest {
		if err := f.admission.write(func() error { return writeJSONAtomic(path, receipt) }); err != nil {
			return err
		}
	}
	return nil
}

// Submit serializes new typed events with native execution. Exact accepted
// replay stays read-only; waiting callers consult the current ledger again.
func (f *Application) Submit(event workflow.Event) (workflow.Acceptance, Run, error) {
	return f.submitAs(host.Call{}, event)
}

// submitAs is Submit for a known caller, which may be a confined shell.
func (f *Application) submitAs(caller host.Call, event workflow.Event) (workflow.Acceptance, Run, error) {
	result, err := f.AdmitAndAdvance(context.Background(), Session{ObserveOnly: true, Caller: caller}, event)
	if result.Acceptance == nil {
		return workflow.Acceptance{}, result.Run, err
	}
	return *result.Acceptance, result.Run, err
}

// submit 落账展示事件；confirmationSource 是本次决定事件经宿主确认的通道
// （空值=交互表单或未确认），只随确认链进入 DECIDE 的接纳回执。
func (f *Application) submit(event workflow.Event, confirmationSource string, userConfirmed bool, executions ...workflow.ExecutionObservation) (workflow.Acceptance, Run, bool, error) {
	return f.submitBound(event, confirmationSource, userConfirmed, nil, nil, executions...)
}

func (f *Application) submitBound(event workflow.Event, confirmationSource string, userConfirmed bool, bind func() (workflow.Event, error), control *ControlCandidate, executions ...workflow.ExecutionObservation) (workflow.Acceptance, Run, bool, error) {
	if f == nil || f.engine == nil {
		return workflow.Acceptance{}, Run{}, false, fmt.Errorf("engine submit: nil façade")
	}
	accepted, recorded, err := f.recordedEvent(event)
	if err != nil {
		return workflow.Acceptance{}, Run{}, false, err
	}
	if recorded {
		run, err := f.Show()
		return accepted, run, false, err
	}
	controlState, err := f.engine.Load()
	if err != nil {
		return workflow.Acceptance{}, Run{}, false, err
	}
	if controlState.State.UserControlRequired(event) && !userConfirmed {
		return workflow.Acceptance{}, Run{}, false, errors.New(userControlRequired)
	}
	var sources []string
	for _, fact := range executions {
		if size, _ := fact.SourcePrefix(); fact.Source != "" && size == 0 {
			sources = append(sources, fact.Source)
		}
		if fact.SourceResult != "" {
			sources = append(sources, fact.SourceResult)
		}
	}
	observed := slices.Clone(executions)
	if event.Execution != nil {
		if size, _ := event.Execution.SourcePrefix(); event.Execution.Source != "" && size == 0 {
			sources = append(sources, event.Execution.Source)
		}
		observed = append(observed, *event.Execution)
	}
	observation, sampleErr := f.executionSamples(observed, sources...)
	observation.Executions = executions
	if sampleErr != nil {
		return workflow.Acceptance{}, Run{}, false, sampleErr
	}
	unlock, err := f.acquireWriteWindow()
	if err != nil {
		return workflow.Acceptance{}, Run{}, false, err
	}
	defer unlock()
	if err := f.ensureDefinitionPayload(); err != nil {
		return workflow.Acceptance{}, Run{}, false, err
	}
	accepted, recorded, err = f.recordedEvent(event)
	if err != nil {
		return workflow.Acceptance{}, Run{}, false, err
	}
	if recorded {
		run, err := f.projectOrSummary(nil)
		return accepted, run, false, err
	}
	if bind != nil {
		event, err = bind()
		if err != nil {
			return workflow.Acceptance{}, Run{}, false, err
		}
	}
	if event.Request != nil && event.Request.Control == workflow.ControlReset {
		snap, err := f.engine.Load()
		if err != nil {
			return workflow.Acceptance{}, Run{}, false, err
		}
		preview, intake, err := f.currentResetPreview(snap)
		if err != nil {
			return workflow.Acceptance{}, Run{}, false, err
		}
		observation = mergeObservation(observation, f.materialObservation(snap.State, intake))
		event = event.WithResetPreview(preview)
	}
	var requestedMaterials, confirmedMaterials *IntakeConfirmationReceipt
	if event.Request != nil && event.Request.Package != nil {
		if err := validateChildDispositions(*event.Request.Package); err != nil {
			return workflow.Acceptance{}, Run{}, false, err
		}
		requestedMaterials = event.Request.Package.Intake
		if event.Request.Control == workflow.ControlRequestRequirementChange && event.Request.Adoption != nil {
			confirmedMaterials = requestedMaterials
		}
	}
	decisions := event.ControlDecisions()
	for index := range decisions {
		decision := &decisions[index]
		if decision.Reset != nil {
			snap, err := f.engine.Load()
			if err != nil {
				return workflow.Acceptance{}, Run{}, false, err
			}
			if preview := snap.State.PendingAsks[string(decision.Request)].Reset; preview != nil && preview.Intake != nil {
				confirmedMaterials = preview.Intake
			}
		}
		if decision.Requirement != nil && decision.Requirement.Intake != nil {
			confirmedMaterials = decision.Requirement.Intake
		}
	}
	var captured, confirmed *IntakePreview
	var files intakeFiles
	var state *workflow.State
	receipts := slices.Compact([]*IntakeConfirmationReceipt{requestedMaterials, confirmedMaterials})
	for _, receipt := range receipts {
		if receipt == nil {
			continue
		}
		if files == nil {
			snap, err := f.engine.Load()
			if err != nil {
				return workflow.Acceptance{}, Run{}, false, err
			}
			state = snap.State
			if files, err = f.runIntakeFiles(state); err != nil {
				return workflow.Acceptance{}, Run{}, false, err
			}
		}
		if err := files.validateBindings(f.root, *receipt); err != nil {
			return workflow.Acceptance{}, Run{}, false, err
		}
		preview, err := files.capture(f.root, receipt)
		if err != nil {
			return workflow.Acceptance{}, Run{}, false, err
		}
		observation = mergeObservation(observation, f.materialObservation(state, preview))
		if control != nil && control.Intake != nil && receipt.Digest == control.Intake.IntakeCandidate.Digest {
			captured = &preview
		}
		if receipt == confirmedMaterials {
			confirmed = &preview
		}
	}
	if control != nil {
		if control.Intake != nil && captured == nil {
			return workflow.Acceptance{}, Run{}, false, fmt.Errorf("requirement confirmation differs from its complete material package")
		}
		control.Event = event
		if err := f.verifyRequirementControl(control, false, captured); err != nil {
			return workflow.Acceptance{}, Run{}, false, err
		}
		event = control.Event
	}
	if confirmed != nil {
		if err := f.admission.write(func() error { return saveIntake(f.stateDir, *confirmed) }); err != nil {
			return workflow.Acceptance{}, Run{}, false, err
		}
	}
	observation.Confirmation = confirmationSource
	observation.UserConfirmed = userConfirmed
	acceptance, admitted, err := f.engine.Admit(event, observation)
	if err != nil {
		return workflow.Acceptance{}, Run{}, false, err
	}
	if !admitted {
		run, err := f.projectOrSummary(nil)
		return acceptance, run, false, err
	}
	current, err := f.engine.Load()
	if err != nil {
		return acceptance, Run{}, true, err
	}
	if err := f.recordChildControl(current.State); err != nil {
		return acceptance, Run{}, true, err
	}
	run, err := f.projectOrSummary(&current)
	return acceptance, run, true, err
}

func (f *Application) recordedEvent(event workflow.Event) (workflow.Acceptance, bool, error) {
	accepted, recorded, err := f.engine.RecordedEvent(event)
	if isMissingEngineState(err) {
		accepted, err = f.replayTerminalEvent(event)
		recorded = err == nil
	}
	return accepted, recorded, err
}

// replayTerminalEvent reads accepted receipts from the retained terminal State
// event ledger while cleanup is pending or complete. Only Drive may finish the
// terminal intent.
func (f *Application) replayTerminalEvent(event workflow.Event) (workflow.Acceptance, error) {
	summary, err := f.readTerminalIntent()
	if errors.Is(err, fs.ErrNotExist) {
		summary, err = f.readSummary()
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return workflow.Acceptance{}, &workflow.RejectedError{Code: workflow.CodeNotInitialized, Detail: "engine state and terminal receipt do not exist"}
		}
		return workflow.Acceptance{}, err
	}
	record, ok := summary.Termination.Events[string(event.ID)]
	if !ok {
		return workflow.Acceptance{}, &workflow.RejectedError{Code: workflow.CodeNotInitialized, Detail: "event is not recorded in the terminal run"}
	}
	return record.Replay(event)
}

func (f *Application) Next() (workflow.NextResult, error) {
	run, err := f.Show()
	if err != nil {
		return workflow.NextResult{}, err
	}
	return run.Next, nil
}

func (f *Application) Show() (Run, error) {
	if f.admission.Target == "" {
		return f.projectOrSummary(nil)
	}
	release, err := prompts.ReadLockPackageGate(f.admission.Target)
	if err != nil {
		return Run{}, err
	}
	defer release()
	return f.projectOrSummary(nil)
}

func (dependencies Dependencies) runSources(root string, admission Admission, files vcs.RuntimeFiles) runstate.Sources {
	installed := &Application{dependencies: dependencies, root: root, admission: admission, runtimeFiles: files}
	return runstate.Sources{Configuration: configurationLibrary(root), RouteGates: configurationGates(admission.Target, root), WorkerInput: func(ref workflow.WorkerMaterial) (workflow.WorkerInput, error) {
		material, err := readWorkerMaterial(ref)
		return material.Input, err
	}, Parent: func(id string) (workflow.Snapshot, error) {
		parent, snapshot, err := installed.openRelated(id)
		if err != nil || snapshot.State != nil {
			return snapshot, err
		}
		return parent.engine.Load()
	}}
}

func (f *Application) currentOrTerminalState() (workflow.Snapshot, error) {
	snapshot, _, err := f.loadStateOrSummary()
	return snapshot, err
}

func (f *Application) loadStateOrSummary() (workflow.Snapshot, *TerminalSummary, error) {
	snapshot, err := f.engine.Load()
	if !isMissingEngineState(err) {
		return snapshot, nil, err
	}
	summary, err := f.readSummary()
	if err != nil {
		return workflow.Snapshot{}, nil, err
	}
	return workflow.Snapshot{State: summary.Termination, Revision: summary.Revision}, &summary, nil
}

func (f *Application) projectOrSummary(snapshot *workflow.Snapshot) (Run, error) {
	return f.withTerminalSummary(f.project(snapshot))
}

func (f *Application) withTerminalSummary(run Run, err error) (Run, error) {
	if err == nil && !run.terminal() {
		return run, nil
	}
	if err != nil && !isMissingEngineState(err) {
		return Run{}, err
	}
	var summary TerminalSummary
	var published bool
	if err == nil {
		summary, err = f.readSummary()
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return Run{}, err
		}
		published = err == nil
	} else {
		summary, published, err = f.readTerminalProjection()
		if err != nil {
			return Run{}, err
		}
	}
	if err == nil {
		run = f.runFromSummary(summary)
	}
	if published {
		run.SummaryPath = terminalSummaryPath(f.stateDir)
		return run, nil
	}
	run.Status = "FINALIZING_CLEANUP"
	run.Next = workflow.NextResult{Kind: workflow.KindWait, Wait: &workflow.WaitPayload{Reason: workflow.WaitEngineInternal}}
	return run, nil
}

func isMissingEngineState(err error) bool {
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	var rejected *workflow.RejectedError
	return errors.As(err, &rejected) && rejected.Code == workflow.CodeNotInitialized
}

func (f *Application) project(snapshot *workflow.Snapshot) (Run, error) {
	return f.projectWithWorkerMaterials(snapshot, nil, nil)
}

func (f *Application) projectWithWorkerMaterials(snapshot *workflow.Snapshot, materials map[string]workflow.WorkerMaterial, originals map[workflow.WorkerMaterial]worker.Material) (Run, error) {
	var projection workflow.Projection
	var err error
	if snapshot == nil {
		projection, err = f.engine.Project(runstate.Observation{})
	} else {
		projection, err = f.engine.ProjectSnapshot(*snapshot, runstate.Observation{})
	}
	if err != nil {
		return Run{}, err
	}
	snap, plan, work := projection.Snapshot, projection.Plan, projection.RequirementWork
	// COMPLETE 的单一权威是引擎 phase TERMINAL：decide 的 COMPLETE 边界在
	// SealTerminal 相变前保持 ACTIVE（交付核验失败可恢复）。
	status := "ACTIVE"
	if snap.State.Phase == workflow.PhaseFinalizingCleanup && snap.State.CleanupEligible(f.definition) {
		status = "FINALIZING_CLEANUP"
	}
	if snap.State.Phase == workflow.PhaseSliceReady {
		status = "SLICE_READY"
	}
	if snap.State.Phase == workflow.PhaseTerminal {
		status = "COMPLETE"
	}
	if _, aborted := snap.State.AbortDecision(); aborted {
		status = "ABORTING"
		if snap.State.Phase == workflow.PhaseTerminal {
			status = "ABORTED"
		}
	}

	if materials == nil {
		materials, originals, err = f.workerMaterials(snap.State, false)
		if err != nil {
			return Run{}, err
		}
	}
	verificationContexts, err := f.reviewVerificationContexts(snap.State, originals)
	if err != nil {
		return Run{}, err
	}
	run := Run{
		NodeStates:                 projection.ExecutionNodes,
		FlowProgress:               projection.FlowProgress,
		FlowSelection:              snap.State.FlowSelection,
		FlowNodes:                  flowNodeFaces(snap.State),
		ExecutionNodes:             executionNodeFaces(snap.State),
		ReviewVerificationContexts: verificationContexts,
		TaskMessages:               snap.State.TaskMessages,
		Settings:                   stateSettings(snap.State),
		Configuration:              snap.State.EffectiveConfiguration(),
		WorkerMaterials:            materials,
		ValidationInputs:           snap.State.ValidationInputs(f.definition),
		Attempts:                   snap.State.ActiveAttempts(),
		DutyNames:                  snap.State.DutyNames(f.definition),
		PendingActions:             snap.State.PendingActions(),
		RejectedResults:            snap.State.RejectedResults,
		RecoveryRecords:            snap.State.RecoveryRecords,
		Validation:                 snap.State.Validation,
		DispatchBindings:           snap.State.DispatchBindings,
		AdapterIntents:             snap.State.ExecutableHostActions(f.definition),
		EndedAttempts:              snap.State.EndedAttempts(),
		RunID:                      f.runID,
		Runtime:                    RuntimeEngine,
		Status:                     status,
		StartedAt:                  snap.State.StartedAt,
		Revision:                   snap.Revision,
		Envelope:                   f.envelope,
		BaseSnapshot:               snap.State.BaseSnapshot,
		PromotedSnapshot:           snap.State.PromotedSnapshot,
		QAWorktree:                 snap.State.QAWorktree,
		Next:                       plan.Next,
		Review:                     reviewFace(snap.State),
		ReviewVerifications:        snap.State.PendingReviewVerifications(),
		Adjudication:               snap.State.PendingAdjudication(f.definition),
		Cost:                       snap.State.Cost,
		SliceReceipt:               snap.State.SliceReceipt,
		SliceChildren:              snap.State.SliceChildren,
		SliceReceipts:              snap.State.SliceReceipts,
		ReplacedChildRunIDs:        snap.State.ReplacedChildRunIDs(),
		GuardBudget:                snap.State.Guard,
	}
	for id, intent := range snap.State.PendingHostActions {
		if intent.Adapter != nil && intent.Adapter.Operation == "op.check" && len(snap.State.HostActionFailures[id]) == 0 {
			run.awaitingNativeCheck = true
			run.checkExits = append(run.checkExits, f.checkExitPath(id))
		}
		run.awaitingCommandReceipt = run.awaitingCommandReceipt || intent.NativeCommand != nil && intent.Delivery != nil
	}
	run.Review.PlanProposal, run.Review.PlanRevision, run.Review.PlanNotice = projection.PlanProposal, projection.PlanRevision, projection.PlanNotice
	run.Review.RuledCases = snap.State.RuledCases()
	run.Review.UntoldRulings = f.untoldRulings(run.Review.RuledCases)
	run.ExecutionOutages = f.executionOutages(snap.State, run.Attempts)
	if len(run.ExecutionOutages) != 0 {
		run.Blocked = make(map[string]string, len(run.ExecutionOutages))
		for _, outage := range run.ExecutionOutages {
			run.Blocked[outage.Execution.ExecutionID] = outage.Reason
		}
	}
	if status == "SLICE_READY" {
		run.SummaryPath = ""
	}

	for _, event := range snap.State.Events {
		switch workflow.EventKind(event.Acceptance.Kind) {
		case workflow.KindHostActionReceipt, workflow.KindExecutionObservation:
			continue
		}
		if run.lastEvent == nil || event.Acceptance.Revision > run.lastEvent.Acceptance.Revision {
			record := event
			run.lastEvent = &record
		}
	}
	if record, aborted := snap.State.AbortEvent(); aborted {
		run.lastEvent = &record
		run.Termination = snap.State
	} else if snap.State.Phase == workflow.PhaseTerminal {
		run.Termination = snap.State
	}
	run.ValidationDecisions = map[string]workflow.RecordedDecision{}
	run.ValidationRequests = map[string]workflow.PendingAsk{}
	for id, d := range snap.State.Decisions {
		if d.Control == workflow.ControlValidation {
			run.ValidationDecisions[id] = d
			run.ValidationRequests[id] = snap.State.PendingAsks[id]
		}
	}
	exceptions := snap.State.ValidationExceptions()
	run.NotGuaranteed, run.DeferredProblems, run.WaivedProblems = exceptions.NotGuaranteed, exceptions.Deferred, exceptions.Waived
	run.RequirementGuarantee = snap.State.RequirementGuarantee
	parentSnapshot := projection.Parent
	if snap.State.SliceChild != nil {
		run.MasterRunID = snap.State.SliceChild.MasterRunID
		run.SliceID = snap.State.SliceChild.SliceID
		run.ParentRequirement = snap.State.SliceChild.ParentChange
		current := parentSnapshot
		if current.State == nil {
			return Run{}, fmt.Errorf("slice %q projection has no bound parent %q", f.runID, run.MasterRunID)
		}
		// A slice replaced by a rebuilt topology has no current plan while its
		// child is being cancelled.
		owned := current.State.Topology != nil && slices.Contains(current.State.Topology.Slices, run.SliceID)
		if !run.FlowProgress.PlanConfirmed && owned && current.State.ChildCreationCurrent() && current.State.SliceChildren[run.SliceID] == f.runID {
			proposal, err := current.State.SliceDevelopmentPlan(run.SliceID)
			if err != nil {
				return Run{}, err
			}
			run.FlowProgress = workflow.DevelopmentPlanFlow(proposal, "proposal")
			for i := range run.FlowProgress.DevelopmentBatches {
				run.FlowProgress.DevelopmentBatches[i].Required = true
			}
		}
		for id, ask := range current.State.PendingAsks {
			if ask.Control == workflow.ControlRequestRequirementChange && current.State.PendingAskCurrent(ask, f.definition) {
				run.Next = workflow.NextResult{Kind: workflow.KindAsk, Ask: &workflow.AskPayload{Requests: []string{"master:" + run.MasterRunID + ":" + id}}}
				break
			}
		}
	}
	run.RequirementWork = work
	if snap.State.Phase != workflow.PhaseTerminal {
		run.RequirementChildren, err = f.requirementChildren(snap.State, nil, nil, run.DutyNames)
		if err != nil {
			return Run{}, err
		}
	}
	run.IntakeConfirmationReceipt = snap.State.CurrentIntakeConfirmation()
	run.IntakeReceipt = snap.State.IntakeReceipt
	run.ReviewCorrections = run.correctionsOwed(snap.State)
	if err := f.supplySuggestions(&run, snap.State); err != nil {
		return Run{}, err
	}
	// The protocol plan owns the boundary; the app adds the bound package
	// and freshness token for the pending requirement confirmation.
	run.PendingAsks = f.pendingAskFaces(snap, projection.PlanProposal)
	run.PendingRequirementAsk = pendingRequirementAskFace(run.PendingAsks)
	if ask := run.PendingRequirementAsk; ask != nil {
		run.RevisionDisposition, run.RevisionRequest = snap.State.RequirementRevisionDecision(ask.RequestID)
		if run.RevisionDisposition == nil {
			run.RevisionNotes = snap.State.RevisionNotes()
		}
	}
	if plan.Next.Kind == workflow.KindAsk {
		run.AvailableActions = []string{"submit"}
	}
	run.BusinessNodes = snap.State.BusinessNodes(f.definition, parentSnapshot)
	run.NodeContinuation = snap.State.NodeContinuation(f.definition)
	if len(run.BusinessNodes) != 0 {
		run.AvailableActions = append(run.AvailableActions, "CONTINUE_NODE")
	}
	return run, nil
}

// pendingRequirementAskFace 投影未决的需求变化 Ask；不存在（屏障不在位）
// 时返回 nil。
func pendingRequirementAskFace(faces []PendingAskFace) *PendingAskFace {
	for _, ask := range faces {
		if ask.Control == workflow.ControlRequestRequirementChange {
			return &ask
		}
	}

	return nil
}

// pendingAskFaces lists the pending decisions by request, followed by rejected
// places of the case sets as the user reads them and the proposed development plan.
func (f *Application) pendingAskFaces(snap workflow.Snapshot, proposal *workflow.PlanProposal) []PendingAskFace {
	bindings := map[string]review.CorrectionInput{}
	ids := make([]string, 0, len(snap.State.PendingAsks))
	for id, ask := range snap.State.PendingAsks {
		if !snap.State.PendingAskCurrent(ask, f.definition) {
			continue
		}
		if binding, current := snap.State.ReviewFindingBinding(id); current {
			bindings[id] = binding
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var reading []string
	if proposal != nil {
		reading = append(reading, proposal.Request)
	}
	slices.SortStableFunc(ids, func(a, b string) int { return slices.Index(reading, a) - slices.Index(reading, b) })
	if len(ids) == 0 {
		return nil
	}
	faces := make([]PendingAskFace, 0, len(ids))
	for _, id := range ids {
		ask := snap.State.PendingAsks[id]
		token, err := snap.Freshness(workflow.RequestID(id))
		if err != nil {
			token = ""
		}
		options := ask.DecisionOptions()
		faces = append(faces, PendingAskFace{
			Targets: snap.State.ValidationTargets(ask.Validation, options),
			Reset:   ask.Reset,
			Package: ask.Package, BaseRevision: ask.BaseRevision,
			Continuation: ask.Continuation,
			Validation:   ask.Validation,
			RequestID:    id,
			RoundGrant:   ask.RoundGrant,
			Control:      ask.Control,
			Options:      options,
			RouteGates:   ask.RouteGates,
			Token:        token,
			AbortedSlice: snap.State.AbortedSlice(id),
			Execution:    ask.Execution,
			Handoff:      ask.Handoff,

			ReviewResultDigest: bindings[id].ResultDigest,
		})
	}
	return faces
}

// Freshness 返回未决 Ask 的当前 freshness token：token 随每次提交失效，
// stale 后经本入口重取再提交决定。
func (f *Application) Freshness(requestID string) (string, error) {
	if f == nil || f.engine == nil {
		return "", fmt.Errorf("app freshness: nil façade")
	}
	return f.engine.Freshness(workflow.RequestID(requestID))
}

func terminalSummaryPath(stateDir string) string {
	return filepath.Join(stateDir, "terminal-summary.json")
}

func terminalIntentPath(stateDir string) string {
	return filepath.Join(stateDir, terminalIntentName)
}

func summaryForRun(run Run, interval ownerInterval) TerminalSummary {
	return TerminalSummary{Settings: run.Settings, LastEvent: run.lastEvent, RunID: run.RunID, Runtime: run.Runtime, Status: run.Status, Termination: run.Termination, ValidationDecisions: run.ValidationDecisions, ValidationRequests: run.ValidationRequests, NotGuaranteed: run.NotGuaranteed, DeferredProblems: run.DeferredProblems, WaivedProblems: run.WaivedProblems, Revision: run.Revision, Envelope: run.Envelope, IntakeReceipt: run.IntakeReceipt, Next: run.Next, Cost: run.Cost, GuardBudget: run.GuardBudget, CompletedAt: time.Now().UTC().Format(time.RFC3339Nano), OwnerTranscript: interval.transcript, OwnerStartedAt: interval.startedAt, OwnerEndedAt: interval.endedAt}
}

func (f *Application) writeSummaryValue(summary TerminalSummary) error {
	if published, err := f.terminalSummaryPublished(summary); err != nil || published {
		return err
	}
	path := terminalSummaryPath(f.stateDir)
	return f.admission.write(func() error { return writeJSONAtomic(path, summary) })
}

func (f *Application) terminalSummaryPublished(summary TerminalSummary) (bool, error) {
	data, err := atomicfile.ReadFile(terminalSummaryPath(f.stateDir))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var existing TerminalSummary
	if err := json.Unmarshal(data, &existing); err != nil {
		return false, fmt.Errorf("engine terminal summary is invalid: %w", err)
	}
	if existing.RunID != summary.RunID || existing.Status != summary.Status || existing.Revision != summary.Revision || existing.Envelope != summary.Envelope {
		return false, fmt.Errorf("engine terminal summary conflicts with completed run")
	}
	return true, nil
}

func (f *Application) readTerminalIntent() (TerminalSummary, error) {
	data, err := atomicfile.ReadFile(terminalIntentPath(f.stateDir))
	if err != nil {
		return TerminalSummary{}, err
	}
	return f.decodeTerminalSummary(data, true)
}

func (f *Application) decodeTerminalSummary(data []byte, intent bool) (TerminalSummary, error) {
	var summary TerminalSummary
	if err := json.Unmarshal(data, &summary); err != nil {
		return TerminalSummary{}, err
	}
	if intent && ((summary.Status != "COMPLETE" && summary.Status != "ABORTED") || summary.RunID != f.runID) {
		return TerminalSummary{}, fmt.Errorf("engine terminal intent is not a complete summary")
	}
	if err := persistence.ValidateEnvelopeAgainst(summary.Envelope, f.envelope); err != nil {
		return TerminalSummary{}, err
	}
	return summary, nil
}

func (f *Application) readTerminalProjection() (TerminalSummary, bool, error) {
	path, data, err := readRunEvidence(f.stateDir, false)
	if err != nil {
		return TerminalSummary{}, false, err
	}
	published := path == terminalSummaryPath(f.stateDir)
	summary, err := f.decodeTerminalSummary(data, !published)
	if err == nil && !published && !f.terminalEvidenceComplete(summary) {
		return TerminalSummary{}, false, fmt.Errorf("engine state is missing with unfinished terminal evidence")
	}
	return summary, published, err
}

func (f *Application) terminalEvidenceComplete(summary TerminalSummary) bool {
	s := summary.Termination
	if s == nil || !s.ResourcesCleaned() || len(s.PendingActions()) != 0 || len(s.PendingHostActions) != 0 {
		return false
	}
	for _, ask := range s.PendingAsks {
		if s.PendingAskCurrent(ask, f.definition) {
			return false
		}
	}
	for _, attempt := range s.EndedAttempts() {
		if attempt.AwaitingResult {
			return false
		}
	}
	if s.Phase == workflow.PhaseSliceReady {
		return summary.Status == "SLICE_READY" && s.SliceChild != nil && s.SliceReceipt != nil && s.SliceReceipt.Receipt.Status == "SLICE_READY"
	}
	if s.Phase != workflow.PhaseTerminal {
		return false
	}
	if _, abort := s.AbortDecision(); abort {
		record, ok := s.AbortEvent()
		return ok && summary.Status == "ABORTED" && summary.LastEvent != nil && record.Digest == summary.LastEvent.Digest && reflect.DeepEqual(record.Acceptance, summary.LastEvent.Acceptance)
	}
	return summary.Status == "COMPLETE" && s.DeliveryComplete(f.definition)
}

// recoverTerminalIntent finishes terminal cleanup from its durable intent.
// It is called only by Drive, keeping Show/Status/Next read-only.
func (f *Application) recoverTerminalIntent() error {
	summary, err := f.readTerminalIntent()
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := f.engine.Load(); err == nil {
		return nil
	} else if !isMissingEngineState(err) {
		return err
	}
	if !f.terminalEvidenceComplete(summary) {
		return fmt.Errorf("engine state is missing with unfinished terminal evidence")
	}
	return f.commitTerminalCleanup(summary)
}

func (f *Application) commitTerminalCleanup(summary TerminalSummary) error {
	if err := f.verifyResourceCleanup(summary.Termination); err != nil {
		return err
	}
	if err := f.cleanupCheckpoints(summary); err != nil {
		return err
	}
	if err := f.store.CleanupTerminal(); err != nil {
		return err
	}
	snapshotGuard, err := f.terminalSnapshotGuard(f.runFromSummary(summary))
	if err != nil {
		return err
	}
	if err := f.writeSummaryValue(summary); err != nil {
		return err
	}
	if err := snapshotGuard(); err != nil {
		return err
	}
	return f.admission.write(func() error {
		if err := os.Remove(terminalIntentPath(f.stateDir)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	})
}

// cleanupCheckpoints archives each accepted checkpoint through the terminal
// summary before retiring its active writer under the master's authority.
func (f *Application) cleanupCheckpoints(summary TerminalSummary) error {
	s := summary.Termination
	if summary.Status != "COMPLETE" || s == nil || s.ChildCreation == nil {
		return nil
	}
	for _, plan := range s.ChildCreation.Children {
		window := Application{admission: f.admission, stateDir: filepath.Join(f.root, EngineNamespace, plan.RunID)}
		unlock, err := window.acquireNativeWindow()
		if err != nil {
			return err
		}
		err = func() error {
			defer unlock()
			child, snapshot, err := f.openRelated(plan.RunID)
			if err != nil {
				return err
			}
			if checkpoint := snapshot.State; checkpoint != nil {
				accepted, exists := s.SliceReceipts[plan.RunID]
				if !exists || checkpoint.SliceReceipt == nil || checkpoint.SliceReceipt.Digest != accepted.Digest {
					return fmt.Errorf("terminal checkpoint differs from the master's accepted child receipt")
				}
				run, err := child.project(&snapshot)
				if err != nil {
					return err
				}
				run.Termination = checkpoint
				retained := summaryForRun(run, ownerInterval{})
				if !child.terminalEvidenceComplete(retained) {
					return fmt.Errorf("terminal publication requires the actual cleaned slice checkpoint")
				}
				if err := child.writeSummaryValue(retained); err != nil {
					return err
				}
			}
			return child.store.CleanupTerminal()
		}()
		if err != nil {
			return err
		}
	}
	return nil
}

// freezeCleanupSummary preserves the intended terminal evidence before native
// resource deletion. The State registry remains authoritative; typed cleanup
// evidence is attached when that intent is finalized.
func (f *Application) freezeCleanupSummary(s *workflow.State) error {
	if _, err := f.readTerminalIntent(); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	interval, err := f.finishOwnerCost()
	if err != nil {
		return err
	}
	run, err := f.project(nil)
	if err != nil {
		return err
	}
	run.Termination = s
	run.Status = "COMPLETE"
	if _, aborted := s.AbortDecision(); aborted {
		run.Status = "ABORTED"
	}
	run.Next = workflow.NextResult{Kind: workflow.KindComplete}
	summary := summaryForRun(run, interval)
	if !s.RequirementBarrierActive() && !s.ResetPending() {
		summary.SliceGuarantee, err = f.materializeSliceGuarantee(s)
		if err != nil {
			return err
		}
	}
	return f.admission.write(func() error { return writeJSONAtomic(terminalIntentPath(f.stateDir), summary) })
}

func (f *Application) finalizeTerminal(run Run, interval ownerInterval) error {
	summary := summaryForRun(run, interval)
	existing, err := f.readTerminalIntent()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err == nil && f.terminalEvidenceComplete(existing) {
		summary = existing
	} else {
		if err == nil {
			summary.SliceGuarantee = existing.SliceGuarantee
		}
		if !f.terminalEvidenceComplete(summary) {
			return fmt.Errorf("terminal publication requires the actual completed State and authority")
		}
		if err := f.admission.write(func() error { return writeJSONAtomic(terminalIntentPath(f.stateDir), summary) }); err != nil {
			return err
		}
	}
	return f.commitTerminalCleanup(summary)
}

func (f *Application) readSummary() (TerminalSummary, error) {
	data, err := atomicfile.ReadFile(terminalSummaryPath(f.stateDir))
	if err != nil {
		return TerminalSummary{}, err
	}
	return f.decodeTerminalSummary(data, false)
}

func (f *Application) runFromSummary(summary TerminalSummary) Run {
	run := Run{Settings: summary.Settings, lastEvent: summary.LastEvent, Termination: summary.Termination, ValidationDecisions: summary.ValidationDecisions, ValidationRequests: summary.ValidationRequests, NotGuaranteed: summary.NotGuaranteed, DeferredProblems: summary.DeferredProblems, WaivedProblems: summary.WaivedProblems, RunID: summary.RunID, Runtime: summary.Runtime, Status: summary.Status, Revision: summary.Revision, Envelope: summary.Envelope, IntakeReceipt: summary.IntakeReceipt, Next: summary.Next, Cost: summary.Cost, GuardBudget: summary.GuardBudget, SummaryPath: ""}
	if s := summary.Termination; s != nil {
		if s.SliceChild != nil {
			run.MasterRunID = s.SliceChild.MasterRunID
			run.SliceID = s.SliceChild.SliceID
		}
		run.SliceChildren = s.SliceChildren
		run.ReplacedChildRunIDs = s.ReplacedChildRunIDs()
		run.StartedAt = s.StartedAt
		run.IntakeConfirmationReceipt = s.CurrentIntakeConfirmation()
		run.Configuration = s.EffectiveConfiguration()
		run.FlowSelection = s.FlowSelection
		run.FlowNodes = flowNodeFaces(s)
		run.ExecutionNodes = executionNodeFaces(s)
		run.Review = reviewFace(s)
		run.ReviewVerifications = s.PendingReviewVerifications()
		run.Adjudication = s.PendingAdjudication(f.definition)
		run.TaskMessages = s.TaskMessages
		run.SliceReceipt = s.SliceReceipt
		run.BaseSnapshot = s.BaseSnapshot
		run.PromotedSnapshot = s.PromotedSnapshot
		run.Validation = s.Validation
		run.DispatchBindings = s.DispatchBindings
		run.RecoveryRecords = s.RecoveryRecords
	}
	return run
}

func IntakeDigest(receipt IntakeConfirmationReceipt) (string, error) {
	receipt = canonicalizeIntakeReceipt(receipt)
	// The digest binds the canonical confirmed material and transport identity.
	// The receipt's Digest field is excluded from its own calculation.
	canonical := struct {
		Coverage            *workflow.CoverageInventory `json:"coverage,omitempty"`
		Source              string                      `json:"source"`
		Authority           IntakeAuthority             `json:"authority"`
		Transport           IntakeTransport             `json:"transport"`
		RequirementSource   string                      `json:"requirementSource"`
		RequirementRevision string                      `json:"requirementRevision"`
		Artifacts           []IntakeArtifact            `json:"artifacts"`
		SolutionSource      string                      `json:"solutionSource,omitempty"`
		SolutionRevision    string                      `json:"solutionRevision"`
		SolutionDigest      string                      `json:"solutionDigest"`
		VCS                 string                      `json:"vcs,omitempty"`
		BaseSnapshot        string                      `json:"baseSnapshot,omitempty"`
	}{receipt.Coverage, receipt.Source, receipt.Authority, receipt.Transport, receipt.RequirementSource, receipt.RequirementRevision, receipt.Artifacts, receipt.SolutionSource, receipt.SolutionRevision, receipt.SolutionDigest, receipt.VCS, receipt.BaseSnapshot}
	data, err := json.Marshal(canonical)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

func validateConfirmation(receipt IntakeConfirmationReceipt) error {
	if receipt.Source != DefaultIntakeSource || receipt.Authority != DefaultIntakeAuthority || receipt.Transport != DefaultIntakeTransport {
		return fmt.Errorf("%s: source, authority or transport is not the fixed stable launcher binding", InvalidIntakeConfirmation)
	}
	if receipt.Confirmation != "" && receipt.Confirmation != string(host.ConfirmationHostPermission) && receipt.Confirmation != string(host.ConfirmationConversation) {
		return fmt.Errorf("%s: confirmation source %q is unsupported", InvalidIntakeConfirmation, receipt.Confirmation)
	}
	if strings.TrimSpace(receipt.RequirementSource) == "" || strings.TrimSpace(receipt.RequirementRevision) == "" || strings.TrimSpace(receipt.SolutionRevision) == "" || strings.TrimSpace(receipt.SolutionDigest) == "" {
		return fmt.Errorf("%s: requirement and solution bindings are required", InvalidIntakeConfirmation)
	}
	seen := map[string]bool{}
	if len(receipt.Artifacts) == 0 {
		return fmt.Errorf("%s: complete artifact set is required", InvalidIntakeConfirmation)
	}
	for _, artifact := range receipt.Artifacts {
		if strings.TrimSpace(artifact.Path) == "" || strings.TrimSpace(artifact.Revision) == "" {
			return fmt.Errorf("%s: artifact path and revision are required", InvalidIntakeConfirmation)
		}
		cleanPath := filepath.ToSlash(filepath.Clean(artifact.Path))
		if filepath.IsAbs(filepath.FromSlash(cleanPath)) || cleanPath == "." || cleanPath == ".." || strings.HasPrefix(cleanPath, "../") {
			return fmt.Errorf("%s: artifact path %q must be relative to the candidate project", InvalidIntakeConfirmation, artifact.Path)
		}
		if seen[cleanPath] {
			return fmt.Errorf("%s: duplicate artifact path %q", InvalidIntakeConfirmation, artifact.Path)
		}
		seen[cleanPath] = true
	}
	// Receipt freshness is bound to the canonical requirement/solution fields
	// and their digest.  No wall-clock expiry is imposed because the confirmed
	// revision itself is the stable acceptance boundary.
	return nil
}

// validateBindings recomputes the injected artifact revisions using
// the same deterministic content hash used by the stable intake writer. It is
// intentionally scoped to normal repository files beneath ArtifactRoot;
// callers that run the protocol entirely in memory may omit ArtifactRoot.
func (files intakeFiles) validateBindings(root string, receipt IntakeConfirmationReceipt) error {
	rootAbs, err := filepath.Abs(strings.TrimSpace(root))
	if err != nil {
		return fmt.Errorf("%s: resolve artifact root: %w", InvalidIntakeConfirmation, err)
	}
	solutionDigest := ""
	solutionPath := receipt.SolutionSource
	if solutionPath == "" {
		solutionPath = receipt.RequirementSource
	}
	for _, artifact := range receipt.Artifacts {
		path := filepath.FromSlash(artifact.Path)
		if !filepath.IsAbs(path) {
			path = filepath.Join(rootAbs, path)
		}
		path = filepath.Clean(path)
		rel, relErr := filepath.Rel(rootAbs, path)
		if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("%s: artifact path %q escapes candidate root", InvalidIntakeConfirmation, artifact.Path)
		}
		file, readErr := files.read(path)
		if readErr != nil {
			return fmt.Errorf("%s: artifact %s is unavailable: %w", InvalidIntakeConfirmation, artifact.Path, readErr)
		}
		observed := file.revision
		if observed != artifact.Revision {
			return fmt.Errorf("%s: artifact %s revision mismatch (receipt %s, current %s)", InvalidIntakeConfirmation, artifact.Path, artifact.Revision, observed)
		}
		if artifact.Path == solutionPath {
			if artifact.Revision != receipt.SolutionRevision {
				return fmt.Errorf("%s: solution revision does not match selected artifact %s", InvalidIntakeConfirmation, artifact.Path)
			}
			solutionDigest = "sha256:" + observed
		}
	}
	requirementPath := filepath.Clean(receipt.RequirementSource)
	if filepath.IsAbs(requirementPath) {
		if rel, relErr := filepath.Rel(rootAbs, requirementPath); relErr == nil {
			requirementPath = rel
		}
	}
	requirementPath = filepath.ToSlash(requirementPath)
	matched := false
	solutionMatched := false
	for _, artifact := range receipt.Artifacts {
		if filepath.ToSlash(filepath.Clean(artifact.Path)) == requirementPath {
			matched = true
			if artifact.Revision != receipt.RequirementRevision {
				return fmt.Errorf("%s: requirement revision does not match artifact %s", InvalidIntakeConfirmation, artifact.Path)
			}
		}
		if artifact.Path == solutionPath {
			solutionMatched = true
		}
	}
	if !matched {
		return fmt.Errorf("%s: requirement source %q is not in the complete artifact set", InvalidIntakeConfirmation, receipt.RequirementSource)
	}
	if !solutionMatched {
		return fmt.Errorf("%s: solution revision is not in the complete artifact set", InvalidIntakeConfirmation)
	}
	if solutionDigest == "" || solutionDigest != receipt.SolutionDigest {
		return fmt.Errorf("%s: solution digest does not match the normalized solution artifact", InvalidIntakeConfirmation)
	}
	return nil
}

// canonicalizeIntakeReceipt returns the exact persisted representation for a
// receipt. Relative paths use slash separators and clean components, and the
// complete artifact set is sorted by canonical path then revision. Keeping the
// same value in StartRequest, state, intake receipt, digest and terminal
// summary prevents input order from becoming observable state.
func canonicalizeIntakeReceipt(receipt IntakeConfirmationReceipt) IntakeConfirmationReceipt {
	receipt.RequirementSource = filepath.ToSlash(filepath.Clean(strings.TrimSpace(receipt.RequirementSource)))
	if receipt.SolutionSource != "" {
		receipt.SolutionSource = filepath.ToSlash(filepath.Clean(strings.TrimSpace(receipt.SolutionSource)))
		if receipt.SolutionSource == receipt.RequirementSource {
			receipt.SolutionSource = ""
		}
	}
	receipt.Artifacts = append([]IntakeArtifact(nil), receipt.Artifacts...)
	for i := range receipt.Artifacts {
		receipt.Artifacts[i].Path = filepath.ToSlash(filepath.Clean(strings.TrimSpace(receipt.Artifacts[i].Path)))
	}
	sort.Slice(receipt.Artifacts, func(i, j int) bool {
		if receipt.Artifacts[i].Path != receipt.Artifacts[j].Path {
			return receipt.Artifacts[i].Path < receipt.Artifacts[j].Path
		}
		return receipt.Artifacts[i].Revision < receipt.Artifacts[j].Revision
	})
	return receipt
}

func validRunID(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		if !(r == '-' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

func startIntentPath(root, runID string) string {
	return filepath.Join(root, filepath.FromSlash(EngineNamespace), runID+startIntentSuffix)
}

// recoverStartIntent 清理未完成启动的残留：run 已成立（活动 state 或终态
// 证据）时只清过期 intent，目录不动；三者皆无而 intent 在＝真半启动残留
// （request.json 只是 StartRequest 的纯投影——无 state 即无 run，「request
// 先于 state」的不变量不受影响），stateDir 内容与 intent 一并清除，让同
// 一 bootstrap 路径重建。
func (dependencies Dependencies) recoverStartIntent(root, runID string, confirmation IntakeConfirmationReceipt) (*ruleDefinition, error) {
	path := startIntentPath(root, runID)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var intent startIntent
	if err := json.Unmarshal(data, &intent); err != nil {
		return nil, fmt.Errorf("engine start intent is invalid: %w", err)
	}
	if intent.RunID != runID {
		return nil, fmt.Errorf("engine start intent run id mismatch")
	}
	stateDir := filepath.Join(root, filepath.FromSlash(EngineNamespace), runID)
	established, err := runDirectoryEstablished(stateDir)
	if err != nil {
		return nil, err
	}
	if !intent.Admission.matchesRoot(root) {
		return nil, fmt.Errorf("UNREGISTERED_INSTALL: start intent root does not match its admitted root")
	}
	var recovered *ruleDefinition
	version := intent.DefinitionVersion
	if established {
		env, err := originalEnvelope(stateDir)
		if err != nil {
			return nil, err
		}
		version = env.WorkflowDefinitionVersion
	}
	if intent.DefinitionSource != DefaultDefinitionSource {
		return nil, unsupported("definitionSource", DefaultDefinitionSource, intent.DefinitionSource)
	}
	resolved, err := resolveDefinitionPayload(stateDir, Envelope{Writer: persistence.Writer, WorkflowDefinitionVersion: version, DefinitionDigest: intent.DefinitionDigest})
	if err != nil {
		return nil, err
	}
	if !established {
		if data, err := os.ReadFile(filepath.Join(stateDir, "request.json")); err == nil {
			var original StartRequest
			if err := json.Unmarshal(data, &original); err != nil {
				return nil, err
			}
			if !reflect.DeepEqual(original.IntakeConfirmationReceipt, confirmation) {
				return nil, fmt.Errorf("engine start retry differs from the original confirmed intake")
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		recovered = &resolved
	}
	admission, _, err := dependencies.currentInstallation(intent.Admission)
	if err != nil {
		return nil, err
	}
	err = admission.write(func() error {
		if !established {
			if err := os.RemoveAll(stateDir); err != nil {
				return err
			}
		}
		return os.Remove(path)
	})
	return recovered, err
}

var errStaleFencingToken = registry.ErrStaleFencingToken

func admissionFromRequest(req StartRequest) Admission {
	digest := req.AdmissionPackageDigest
	if digest == "" {
		digest = req.PackageDigest
	}
	return Admission{RegistryPath: req.AdmissionRegistryPath, Target: req.AdmissionTarget, Root: req.AdmissionRoot,
		Provider: req.Provider, PackageDigest: digest, InstalledTargetIdentity: req.InstalledTargetIdentity,
		Generation: req.AdmissionGeneration, Lease: req.AdmissionLease, Token: req.AdmissionToken}
}

func (admission Admission) validate() error {
	if !filepath.IsAbs(admission.RegistryPath) || !filepath.IsAbs(admission.Target) || !filepath.IsAbs(admission.Root) ||
		strings.TrimSpace(admission.Provider) == "" || strings.TrimSpace(admission.PackageDigest) == "" ||
		strings.TrimSpace(admission.InstalledTargetIdentity) == "" || admission.Generation == 0 ||
		strings.TrimSpace(admission.Lease) == "" || strings.TrimSpace(admission.Token) == "" {
		return fmt.Errorf("UNREGISTERED_INSTALL: candidate writer requires a complete immutable installation binding")
	}
	return nil
}

func (admission Admission) matchesRoot(root string) bool {
	return vcs.SamePath(admission.Root, root)
}

// acquire owns each bounded installation write window. Business coordination
// locks are acquired before it; Store process/state locks are acquired after it.
// Callers release it before invoking another Store or app writer, acquiring
// a business lock, or waiting for host work. The Open snapshot carries its
// namespace/token; registry records alone determine whether that token can write.
func (admission Admission) acquire() (func(), error) {
	release, err := coordination.AcquireExistingPathWaiting(registry.LockPath(admission.RegistryPath), "admission")
	if err != nil {
		return nil, err
	}
	// The held lock already excludes a live installer.
	if err := admission.verify(registry.InstallationJournalState); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func (admission Admission) write(write func() error) error {
	release, err := admission.acquire()
	if err != nil {
		return err
	}
	defer release()
	return write()
}

// verifyAdmissionSnapshot checks the owning binding outside a write window,
// after any installation being published.
func verifyAdmissionSnapshot(admission Admission) error {
	return admission.verify(registry.SettledJournalState)
}

// verify checks the exact owning binding without resolving a replacement token
// or hashing the installed tree. Public launcher resolution owns the package
// verification; the per-operation check owns registry fencing.
func (admission Admission) verify(journalState func(string) (registry.JournalState, error)) error {
	if err := admission.validate(); err != nil {
		return err
	}
	journal, err := journalState(admission.RegistryPath)
	if err != nil {
		return fmt.Errorf("installation publication status cannot be read: %w", err)
	}
	if journal.Pending {
		return registry.ErrPublicationPending
	}
	data, err := os.ReadFile(admission.RegistryPath)
	if err != nil {
		return fmt.Errorf("UNREGISTERED_INSTALL: admission registry cannot be read: %w", err)
	}
	var doc struct {
		Records []registry.RegistryRecord `json:"records"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("UNREGISTERED_INSTALL: admission registry is invalid: %w", err)
	}
	for _, record := range doc.Records {
		if record.ID != admission.InstalledTargetIdentity {
			continue
		}
		if record.Generation != admission.Generation || record.Lease != admission.Lease || record.Token != admission.Token || !strings.EqualFold(record.Status, "active") {
			return registry.ErrInactiveInstallation
		}
		packageDigest := record.PackageDigest
		if packageDigest == "" {
			packageDigest = record.InstalledDigest
		}
		if packageDigest != admission.PackageDigest || filepath.Clean(record.Target) != filepath.Clean(admission.Target) || !admissionProviderMatches(record.Host, admission.Provider) ||
			(record.Scope != "project" && record.Scope != "global") {
			return fmt.Errorf("UNREGISTERED_INSTALL: owning installation binding does not match registry record")
		}
		if record.Scope == "project" {
			root, rootErr := filepath.EvalSymlinks(admission.Root)
			project, projectErr := filepath.EvalSymlinks(record.ProjectRoot)
			if rootErr != nil || projectErr != nil {
				return fmt.Errorf("UNREGISTERED_INSTALL: project binding cannot be resolved: %w", errors.Join(rootErr, projectErr))
			}
			if root != project {
				return fmt.Errorf("UNREGISTERED_INSTALL: registry project root does not match owning run")
			}
		}
		return nil
	}
	return fmt.Errorf("UNREGISTERED_INSTALL: candidate admission record %q is missing", admission.InstalledTargetIdentity)
}

func admissionProviderMatches(registered, provider string) bool {
	if registered == provider {
		return true
	}
	descriptor, err := host.Lookup(registered)
	return err == nil && descriptor.ID == provider
}

func unsupported(field, want, got string) error {
	return &persistence.UnsupportedRunVersionError{Field: field, Expected: want, Observed: got}
}

func writeJSONAtomic(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeFileAtomic(path, data, 0o600)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return atomicfile.Publish(path, data, mode, false)
}

func (dependencies Dependencies) projectVCSProvider(configRoot, root string, req StartRequest, files vcs.RuntimeFiles) *vcs.Provider {
	return dependencies.nativeVCSProvider(configRoot, req.VCS).WithRuntimeFiles(lifecycle.VCSRuntimeFiles(files)).At(root, req.NativeHandle)
}

// stateSettings adds the existing cost owner's cap only to disposable settings
// views. Frozen Values do not carry a second token-cap control value.
func stateSettings(state *workflow.State) *settings.Effective {
	if state.Settings == nil {
		return nil
	}
	effective := *state.Settings
	effective.Values.TokenCap = state.TokenCapMaxTokens
	return &effective
}
