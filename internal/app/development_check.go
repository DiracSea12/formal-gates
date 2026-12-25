package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
)

func readCheckDocument(path string, value any) error {
	body, err := atomicfile.ReadFile(path)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	return decoder.Decode(value)
}

// ownedCheck is the original execution of a check. Its exit receipt and output
// are present once the execution ended and match the approved request.
type ownedCheck struct {
	intent         workflow.HostActionIntent
	parameters     workflow.CheckParameters
	workspace      workflow.NativeResource
	request        *checkExecutionRequest
	directory      string
	digest         string
	requested      bool
	claimed        bool
	exit           *proofcodec.SupervisorExit
	staged         string
	stdout, stderr proofcodec.VerifiedStream
}

// checkSource is the source and workspace that ended checks leave behind.
type checkSource struct {
	digest  string
	changed string
}

// endedCheckReceipts builds the receipts of the pending checks that ended.
// Checks of one workspace and source share one observation of it, made after
// all of them ended. A check without a usable receipt is left to the
// completion of its own intent, which reports why.
func (f *Application) endedCheckReceipts(s *workflow.State, ids []string) []workflow.Event {
	var ended []ownedCheck
	for _, id := range ids {
		intent := s.PendingHostActions[id]
		if intent.Adapter == nil || intent.Adapter.Operation != "op.check" || s.HostActionReceipts[id].Status == workflow.HostActionStatusExecuted {
			continue
		}
		if check, err := f.readCheck(s, intent); err == nil && check.exit != nil {
			ended = append(ended, check)
		}
	}
	type sourceKey struct{ workspace, identity string }
	sources := map[sourceKey]checkSource{}
	var receipts []workflow.Event
	for _, check := range ended {
		key := sourceKey{check.workspace.ID, check.parameters.SourceIdentity}
		source, observed := sources[key]
		if !observed {
			var err error
			if source, err = f.observeCheckSource(check); err != nil {
				continue
			}
			sources[key] = source
		}
		evidence, err := f.endedCheckEvidence(check, source)
		if err != nil {
			continue
		}
		if receipt, err := (nativeResult{Check: evidence}).receipt(s, check.intent); err == nil {
			receipts = append(receipts, receipt)
		}
	}
	return receipts
}

// readCheck reads the original owned job. An owner without a verified live
// process or receipt is an unknown effect.
func (f *Application) readCheck(s *workflow.State, intent workflow.HostActionIntent) (check ownedCheck, err error) {
	check.intent = intent
	p := &check.parameters
	if err := decodeNativeParams(intent, p); err != nil {
		return check, err
	}
	check.directory = f.checkDirectory(intent.ActionID)
	check.workspace = s.NativeResources[p.WorkspaceID]
	if check.request, err = f.checkRequest(s, intent, *p); err != nil {
		return check, err
	}
	var recorded map[string]any
	requestErr := readCheckDocument(filepath.Join(check.directory, "request.json"), &recorded)
	check.requested = requestErr == nil
	if check.requested && p.QA != nil && p.QA.Preparation != nil {
		check.request.QAPreparationInput, _ = recorded["qaPreparationInput"].(string)
	}
	document, err := check.request.document()
	if err != nil {
		return check, err
	}
	if check.digest, err = proofcodec.CanonicalDigest(document); err != nil {
		return check, err
	}
	if check.requested {
		actual, err := proofcodec.CanonicalDigest(recorded)
		if err != nil || actual != check.digest {
			return check, fmt.Errorf("check request differs from its approved inputs")
		}
	} else if !os.IsNotExist(requestErr) {
		return check, requestErr
	}
	exit, err := proofcodec.ReadSupervisorExit(f.checkExitPath(intent.ActionID))
	if os.IsNotExist(err) {
		if check.claimed, err = proofcodec.JobClaimed(check.directory); err != nil || !check.claimed {
			return check, err
		}
		_, aborted := s.AbortDecision()
		cancel := aborted || s.ResetPending()
		observe := func() (err error) {
			exit, check.staged, err = proofcodec.ObserveCheckExit(check.directory, check.digest, cancel)
			return err
		}
		if cancel {
			err = f.admission.write(observe)
		} else {
			err = observe()
		}
	}
	if err != nil || exit == nil {
		return check, err
	}
	if !check.requested {
		return check, requestErr
	}
	streams, refusal := exit.ReadStreams(check.directory, check.digest)
	if refusal != "" {
		return check, errors.New(refusal)
	}
	check.exit, check.stdout, check.stderr = exit, streams[0], streams[1]
	return check, nil
}

func (f *Application) observeCheckSource(check ownedCheck) (checkSource, error) {
	digest, err := f.vcs.TreeDigest(check.parameters.SourceIdentity)
	if err != nil {
		return checkSource{}, err
	}
	native := f.vcs.At(check.workspace.Path, check.workspace.Handle)
	changed, err := native.ChangedSources(check.workspace.Identity)
	if err != nil {
		return checkSource{}, err
	}
	if len(changed) != 0 {
		return checkSource{digest: digest, changed: changed[0]}, nil
	}
	return checkSource{digest: digest}, nil
}

// endedCheckEvidence binds the output of an ended check to its observed source.
func (f *Application) endedCheckEvidence(check ownedCheck, source checkSource) (*workflow.CheckEvidence, error) {
	p, exit := check.parameters, check.exit
	if source.digest != p.SourceDigest {
		return nil, fmt.Errorf("check immutable source differs from its issued digest")
	}
	errorText := *exit.ErrorText
	if source.changed != "" {
		errorText = "check changed an immutable source input: " + source.changed
	}
	evidence := &workflow.CheckEvidence{ParametersDigest: check.intent.PayloadDigest, SourceActionID: p.SourceActionID, SourceIdentity: p.SourceIdentity, SourceDigest: p.SourceDigest, WorkspaceID: check.workspace.ID, RequestDigest: check.digest, Directory: check.directory, ExitCode: *exit.ExitCode, Error: errorText, Stdout: workflow.CheckStreamProof(check.stdout.Proof), Stderr: workflow.CheckStreamProof(check.stderr.Proof)}
	if exit.ToolIdentity != nil {
		evidence.Tool = *exit.ToolIdentity
	}
	if exit.EnvironmentIdentity != nil {
		evidence.Environment = *exit.EnvironmentIdentity
	}
	invocation, err := json.Marshal(check.request.Argv)
	if err != nil {
		return nil, err
	}
	evidence.Invocation, evidence.WorkingDirectory = string(invocation), check.request.Cwd
	evidence.StdoutText, evidence.StderrText = string(check.stdout.Body), string(check.stderr.Body)
	if p.QA != nil && p.QA.GoTestRef != "" {
		resolved, err := qa.GoTestOperation(p.QA.GoTestRef)
		if err != nil {
			return nil, err
		}
		evidence.GoTestName = resolved.GoTestName
		evidence.GoResult = qa.GoTestExecutionResult(check.stdout.Body, resolved.GoTestName)
	}
	if p.QA != nil && p.QA.Preparation != nil {
		evidence.PreparationInput = check.request.QAPreparationInput
		if evidence.Succeeded() {
			evidence.PreparationArtifacts, err = preparationArtifacts(p.QA)
			if err != nil {
				evidence.Error = err.Error()
			}
		}
	}
	if check.staged != "" {
		if err := f.admission.write(func() error {
			return atomicfile.PublishStaged(check.staged, f.checkExitPath(check.intent.ActionID))
		}); err != nil {
			return nil, err
		}
	}
	return evidence, nil
}

// checkEvidence observes the original owned job before allowing one launch.
func (f *Application) checkEvidence(s *workflow.State, intent workflow.HostActionIntent, mayWrite bool, invoked *bool) (nativeResult, bool, error) {
	check, err := f.readCheck(s, intent)
	if err != nil {
		return nativeResult{observedEffect: check.claimed}, false, err
	}
	if check.exit != nil {
		source, err := f.observeCheckSource(check)
		if err != nil {
			return nativeResult{}, false, err
		}
		evidence, err := f.endedCheckEvidence(check, source)
		return nativeResult{Check: evidence}, err == nil, err
	}
	if check.claimed {
		return nativeResult{observedEffect: true}, false, nil
	}
	p, workspace, request, directory := check.parameters, check.workspace, check.request, check.directory
	if !mayWrite {
		return nativeResult{}, false, nil
	}
	if p.QA != nil && p.QA.Preparation != nil && !p.QA.Preparation.Independent {
		input := request.QAPreparationInput
		unlock, err := coordination.AcquirePath(filepath.Join(f.stateDir, "checks", "preparation-"+strings.TrimPrefix(input, "sha256:")+".lock"), "QA preparation")
		if err != nil {
			var held *coordination.LockHeldError
			if errors.As(err, &held) {
				return nativeResult{}, false, nil
			}
			return nativeResult{}, false, err
		}
		defer unlock()
		if result, done, found, err := f.reusePreparation(s, intent, p, input); err != nil || found {
			return result, done, err
		}
	}
	if p.QA != nil && p.QA.GoTestRef != "" {
		if err := validateGoTestSource(workspace.Path, p.QA.GoTestRef); err != nil {
			*invoked = true
			return nativeResult{}, false, err
		}
	}
	err = f.admission.write(func() error {
		*invoked = true
		if p.QA != nil {
			if err := qa.CreateCaseDirectories(request.Environment); err != nil {
				return err
			}
		}
		if err := os.MkdirAll(directory, 0755); err != nil {
			return err
		}
		if !check.requested {
			body, err := json.Marshal(request)
			if err != nil {
				return err
			}
			if err := writeFileAtomic(filepath.Join(directory, "request.json"), body, 0600); err != nil {
				return err
			}
		}
		release, err := proofcodec.AcquireSupervisorLaunch(directory)
		var starting *coordination.LockHeldError
		if errors.As(err, &starting) {
			return nil
		}
		if err != nil || release == nil {
			return err
		}
		cmd := exec.Command(f.admission.LauncherPath, "harness", "supervise", directory)
		cmd.SysProcAttr = checkSupervisorAttributes()
		if err := cmd.Start(); err != nil {
			release()
			return err
		}
		proofcodec.AwaitSupervisorClaim(directory, cmd, release)
		return nil
	})
	return nativeResult{}, false, err
}

// checkRequest owns the exact approved invocation for execution and admission.
func (f *Application) checkRequest(s *workflow.State, intent workflow.HostActionIntent, p workflow.CheckParameters) (*checkExecutionRequest, error) {
	workspace := s.NativeResources[p.WorkspaceID]
	if workspace.Status != "READY" || workspace.Owner != s.RunID || p.QA != nil && p.QA.WorkspaceRoot != workspace.Path {
		return nil, fmt.Errorf("check has no registered ready workspace")
	}
	var argv []string
	var err error
	cwd, stdin, kind := workspace.Path, "", "approved-development-check"
	if p.QA != nil {
		kind = "approved-qa-check"
		operation := p.QA.Operation
		if p.QA.GoTestRef != "" {
			resolved, err := qa.GoTestOperation(p.QA.GoTestRef)
			if err != nil {
				return nil, err
			}
			operation, cwd = resolved.Operation, filepath.Join(workspace.Path, resolved.Directory)
		} else {
			cwd = filepath.Join(workspace.Path, p.QA.Directory)
		}
		stdin = operation.Stdin
		argv, err = operation.Invocation()
	} else {
		argv, err = qa.CommandInvocation(p.Check.Command)
	}
	if err != nil {
		return nil, err
	}
	environment := map[string]string{"FORMAL_GATES_WORKSPACE": workspace.Path}
	if privateQACase(p.QA) {
		environment = qa.CaseEnvironment(workspace.Path, qa.CaseDirectory(f.stateDir, p.WorkspaceID, p.QA.CaseID))
	}
	confinement, err := checkConfinement(s, intent.Revision)
	if err != nil {
		return nil, err
	}
	request := &checkExecutionRequest{Kind: kind, Argv: argv, Cwd: cwd, Stdin: stdin, Environment: environment, Confinement: confinement, ParametersDigest: intent.PayloadDigest, Engine: checkEngine{Root: f.root, RunID: f.runID, ActionID: intent.ActionID}}
	if p.QA != nil && p.QA.Preparation != nil {
		document, err := request.document()
		if err != nil {
			return nil, err
		}
		input, err := f.qaPreparationInput(s, p, document)
		if err != nil {
			return nil, err
		}
		request.QAPreparationInput = input
	}
	return request, nil
}

// checkConfinement returns the controller sandbox of the runner grant signed
// last before the check was issued, so a check runs under the authority its
// run held when the check began and its request stays the same afterwards.
func checkConfinement(s *workflow.State, issued uint64) (*host.Confinement, error) {
	var latest workflow.Execution
	for _, attempt := range s.Attempts {
		for _, execution := range attempt.Executions {
			if execution.ClaimRevision != 0 && execution.ClaimRevision <= issued && execution.ClaimRevision > latest.ClaimRevision {
				latest = execution
			}
		}
	}
	var grant *host.ExecutionGrant
	if latest.ClaimRevision != 0 {
		request, err := readNativeRequest(latest.Directory)
		if err != nil {
			return nil, err
		}
		if request.digest() != latest.RequestDigest {
			return nil, fmt.Errorf("check authority source differs from its signed runner request")
		}
		grant, err = readExecutionGrant(request)
		if err != nil {
			return nil, err
		}
	}
	if grant == nil {
		if source, _ := host.Lookup(s.RunProvider); requiresSandboxGrant(source) {
			return nil, errCheckSandboxUnavailable
		}
		return nil, nil
	}
	if grant.Confinement.MissingLauncher() || grant.Confinement == nil && !grant.Controller.Unconfined() {
		return nil, errCheckSandboxUnavailable
	}
	return grant.Confinement, nil
}

func validateGoTestSource(workspace, ref string) error {
	if strings.TrimSpace(workspace) == "" {
		return fmt.Errorf("QA operation workspace is required")
	}
	root, err := filepath.Abs(workspace)
	if err != nil {
		return err
	}
	if _, err := qa.GoTestOperation(ref); err != nil {
		return err
	}
	file, _, _ := strings.Cut(ref, "::")
	filename := filepath.Join(root, file)
	data, err := os.ReadFile(filename)
	if err != nil {
		return fmt.Errorf("read Go test reference %s: %w", ref, err)
	}
	return qa.ValidateGoTestSource(filename, ref, data)
}

func privateQACase(qa *workflow.QACheckParameters) bool {
	return qa != nil && (qa.Preparation == nil || qa.Preparation.Independent)
}

// FullTestChecks lists pending complete-project test invocations.
func FullTestChecks(run Run) []workflow.HostActionIntent {
	var checks []workflow.HostActionIntent
	for _, intent := range run.AdapterIntents {
		if intent.Adapter == nil || intent.Adapter.Operation != "op.check" {
			continue
		}
		var parameters workflow.CheckParameters
		if decodeNativeParams(intent, &parameters) == nil && parameters.Check.Purpose == plan.CheckFullTests {
			checks = append(checks, intent)
		}
	}
	slices.SortFunc(checks, func(a, b workflow.HostActionIntent) int {
		return strings.Compare(a.ActionID, b.ActionID)
	})
	return checks
}

// checkDirectory is the execution directory of a check action.
func (f *Application) checkDirectory(actionID string) string {
	return filepath.Join(f.stateDir, "checks", strings.ReplaceAll(actionID, ":", "-"))
}

// checkExitPath is where the supervisor of a check publishes its exit receipt.
func (f *Application) checkExitPath(actionID string) string {
	return filepath.Join(f.checkDirectory(actionID), "exit.json")
}

type checkEngine struct {
	Root     string `json:"root"`
	RunID    string `json:"runId"`
	ActionID string `json:"actionId"`
}
type checkExecutionRequest struct {
	Kind               string            `json:"kind"`
	Argv               []string          `json:"argv"`
	Cwd                string            `json:"cwd"`
	Stdin              string            `json:"stdin"`
	Environment        map[string]string `json:"environment"`
	Confinement        *host.Confinement `json:"confinement,omitempty"`
	ParametersDigest   string            `json:"parameters_digest"`
	Engine             checkEngine       `json:"engine"`
	QAPreparationInput string            `json:"qaPreparationInput,omitempty"`
}

func (r *checkExecutionRequest) document() (map[string]any, error) {
	body, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	var document map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(&document); err != nil {
		return nil, err
	}
	return document, nil
}
