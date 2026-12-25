package canary

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
	installregistry "formal-gates/internal/installation/registry"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
	"formal-gates/internal/validate/nativefixture"
)

type PortableCanaryOptions struct {
	Root        string
	Application app.Dependencies
}

const (
	canaryDeliveryContents  = "delivery\n"
	canaryBlackboxProcedure = "git show HEAD:delivery.txt"
	canaryBlackboxOracle    = `exit 0 and stdout equals "delivery\n"`
	canaryMissingProcedure  = "git show HEAD:absent-marker.txt"
	canaryMissingOracle     = "nonzero exit, empty stdout and stderr naming absent-marker.txt"
	canaryWhiteboxOracle    = "The exact approved Go test runs and passes"
	// maxCanaryCheckWait bounds one unchanged native check wait.
	maxCanaryCheckWait = 5 * time.Minute
)

type CanaryCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}
type PortableCanaryReport struct {
	SchemaVersion  int                     `json:"schemaVersion"`
	Root           string                  `json:"root"`
	VCSIdentity    string                  `json:"vcsIdentity,omitempty"`
	PackageDigest  string                  `json:"packageDigest,omitempty"`
	CanonicalPaths map[string]string       `json:"canonicalPaths,omitempty"`
	DigestBinding  map[string]string       `json:"digestBinding,omitempty"`
	Installed      []CanaryInstallIdentity `json:"installed,omitempty"`
	Checks         []CanaryCheck           `json:"checks"`
}

type CanaryInstallIdentity struct {
	Host             string            `json:"host"`
	Target           string            `json:"target"`
	ReleaseRoot      string            `json:"releaseRoot,omitempty"`
	VCSIdentity      string            `json:"vcsIdentity"`
	PackageDigest    string            `json:"packageDigest"`
	InstalledDigest  string            `json:"installedDigest"`
	CanonicalPaths   map[string]string `json:"canonicalPaths"`
	Disjoint         map[string]string `json:"disjoint"`
	Registry         string            `json:"registry,omitempty"`
	RegistryRecordID string            `json:"registryRecordId,omitempty"`
	RegistryEpoch    uint64            `json:"registryEpoch,omitempty"`
}

type InstallFaultMatrixOptions struct {
	Root    string
	Fixture string
}

type InstallFaultMatrixReport = PortableCanaryReport

// installFixtureHost returns the registry's first installable host. The canary
// fixtures drive the install transaction through one registry-owned target
// instead of naming a platform.
func installFixtureHost() (host.Descriptor, error) {
	for _, descriptor := range host.All() {
		if descriptor.Installable && descriptor.InstallName != "" {
			return descriptor, nil
		}
	}
	return host.Descriptor{}, fmt.Errorf("install fixture requires an installable host")
}

// InstallFaultMatrix is the public, deterministic fixture for the native
// install transaction. Each named boundary injects one failure through the
// same process-wide hook used by the real installer, then verifies that the
// target, release root, launcher and transaction journal have no partial
// committed state. The fixture is read-only with respect to the source root.
func InstallFaultMatrix(options InstallFaultMatrixOptions) (InstallFaultMatrixReport, installation.Result) {
	root := lifecycle.CleanRoot(options.Root)
	report := InstallFaultMatrixReport{SchemaVersion: 1, Root: filepath.ToSlash(absPath(root))}
	if receipt, receiptErr := installation.PackageReceipt(root); receiptErr == nil {
		report.PackageDigest = receipt.Digest
		report.VCSIdentity = installation.SourceVCSIdentity(root, receipt.Digest)
		report.CanonicalPaths = map[string]string{"root": vcs.CanonicalPath(root)}
		report.DigestBinding = map[string]string{"package": receipt.Digest}
	}
	var result installation.Result
	add := report.collectChecks(&result)
	phases := []string{"journal-boundary", "intent", "registry", "copy-component:runtime", "prepared", "switched", "post-switch-smoke", "pointer", "hook", "managed-rule", "registry-commit", "copy-component:prompts", "copy-component:gates", "verify-stage:installed-target", "verify-stage:manifest", "verify-stage:realpath", "verify-stage:digest"}
	if fixture := strings.TrimSpace(options.Fixture); fixture != "" {
		phases = []string{installation.CanonicalInstallFaultPhase(fixture)}
	}
	installHost, err := installFixtureHost()
	if err != nil {
		add("fault-matrix-install-host", err)
		return report, result
	}
	for _, phase := range phases {
		fixture, err := os.MkdirTemp("", "formal-gates-fault-matrix-")
		if err != nil {
			add("fault-"+phase, err)
			continue
		}
		project := filepath.Join(fixture, "project")
		release := filepath.Join(fixture, "release")
		launcher := filepath.Join(fixture, "stable", installation.NativeBinaryName())
		registry := filepath.Join(fixture, "registry.json")
		faultPrior, hadFault := os.LookupEnv("FORMAL_GATES_INSTALL_FAULT")
		_ = os.Setenv("FORMAL_GATES_INSTALL_FAULT", phase)
		_, installErr := installation.Install(installation.InstallOptions{Source: root, Host: installHost.InstallName, Scope: "project", Project: project, ReleaseRoot: release, BinaryTarget: launcher, RegistryPath: registry, Force: true})
		if hadFault {
			_ = os.Setenv("FORMAL_GATES_INSTALL_FAULT", faultPrior)
		} else {
			_ = os.Unsetenv("FORMAL_GATES_INSTALL_FAULT")
		}
		checkErr := installErr
		if checkErr == nil {
			checkErr = fmt.Errorf("fault %s unexpectedly succeeded", phase)
		} else if !strings.Contains(checkErr.Error(), "deterministic install fault injected") {
			// A fixture that fails before the requested boundary is still a
			// failure of the matrix: the named injection must be observable.
			checkErr = fmt.Errorf("fault %s did not reach its injection boundary: %w", phase, checkErr)
		} else {
			checkErr = nil
			target := filepath.Join(project, filepath.FromSlash(installHost.Paths.ProjectBase), "formal-gates")
			if exists(target) || exists(release) || exists(launcher) {
				checkErr = fmt.Errorf("fault %s left committed target/release/launcher state", phase)
			} else if matches, globErr := filepath.Glob(installregistry.TransactionPath(registry) + "*"); globErr != nil {
				checkErr = globErr
			} else if len(matches) == 0 {
				checkErr = fmt.Errorf("fault %s did not leave an independent recovery receipt", phase)
			} else if strings.HasPrefix(phase, "copy-component:") {
				data, readErr := os.ReadFile(installregistry.TransactionPath(registry) + ".failure.json")
				var receipt struct {
					Prepared bool   `json:"prepared"`
					Outcome  string `json:"outcome"`
				}
				if readErr != nil {
					checkErr = readErr
				} else if json.Unmarshal(data, &receipt) != nil {
					checkErr = fmt.Errorf("fault %s left an unreadable recovery receipt", phase)
				} else if !receipt.Prepared || receipt.Outcome != "ROLLED_BACK" {
					checkErr = fmt.Errorf("fault %s did not record prepared rollback evidence: %+v", phase, receipt)
				}
			}
		}
		add("fault-"+phase, checkErr)
		_ = os.RemoveAll(fixture)
	}
	return report, result
}

// withoutHostEnv clears the host identity and configuration environment keys
// declared by the host registry and returns a restore function.
func withoutHostEnv() func() {
	prior := map[string]string{}
	for _, key := range lifecycle.ProviderEnvironmentKeys() {
		prior[key] = os.Getenv(key)
		os.Setenv(key, "")
	}
	return func() {
		for key, value := range prior {
			os.Setenv(key, value)
		}
	}
}

func PortableCanary(options PortableCanaryOptions) (PortableCanaryReport, installation.Result) {
	restore := withoutHostEnv()
	defer restore()
	root := lifecycle.CleanRoot(options.Root)
	report := PortableCanaryReport{SchemaVersion: 1, Root: filepath.ToSlash(absPath(root))}
	if receipt, receiptErr := installation.PackageReceipt(root); receiptErr == nil {
		report.PackageDigest = receipt.Digest
		report.DigestBinding = map[string]string{"package": receipt.Digest}
	}
	report.VCSIdentity = installation.SourceVCSIdentity(root, report.PackageDigest)
	report.CanonicalPaths = map[string]string{"root": vcs.CanonicalPath(root)}
	var result installation.Result
	add := report.collectChecks(&result)
	packageResult := installation.Package(root)
	if packageResult.OK() {
		add("package-validate", nil)
	} else {
		add("package-validate", fmt.Errorf("%s", resultSummary(packageResult)))
	}
	_, err := prompts.LoadPromptCatalog(root)
	add("prompt-catalog", err)
	// An installed candidate invokes this command with a private marker.  It
	// must exercise the same regression path without recursively starting a
	// second install-canary from inside itself.
	if os.Getenv("FORMAL_GATES_INSTALLED_CANARY") == "1" {
		if err == nil {
			packageRoot := strings.TrimSpace(os.Getenv("FORMAL_GATES_CANARY_PACKAGE_ROOT"))
			workflowRoot := strings.TrimSpace(os.Getenv("FORMAL_GATES_CANARY_WORKFLOW_ROOT"))
			registry := strings.TrimSpace(os.Getenv("FORMAL_GATES_CANARY_REGISTRY"))
			recordID := strings.TrimSpace(os.Getenv("FORMAL_GATES_CANARY_RECORD"))
			if packageRoot == "" || workflowRoot == "" || registry == "" || recordID == "" {
				add("installed-binary-regression", fmt.Errorf("installed canary is missing its package/workflow/registry binding"))
			} else if installedCatalog, loadErr := prompts.LoadPromptCatalog(packageRoot); loadErr != nil {
				add("installed-binary-regression", loadErr)
			} else {
				add("installed-binary-regression", runQuickE2ECanaryAt(options.Application, packageRoot, installedCatalog, workflowRoot, registry, recordID))
			}
		}
		return report, result
	}
	tempRoot, err := os.MkdirTemp("", "formal-gates-install-canary-")
	if err != nil {
		add("install", err)
	} else {
		defer os.RemoveAll(tempRoot)
		identities := addInstallChecks(root, tempRoot, func(name string, ok bool, detail string) {
			if ok {
				add(name, nil)
			} else {
				add(name, fmt.Errorf("%s", detail))
			}
		})
		report.Installed = append(report.Installed, identities...)
	}
	// 写阻断 canary：在有活动正式 run 的仓库根上，验证主线程阻断、development-worker
	// 放行、审查类代理阻断、登记文档豁免、无 run 放行的判定矩阵。
	writeBlockRoot, err := os.MkdirTemp("", "formal-gates-writeblock-canary-")
	if err != nil {
		add("write-block-hook", err)
	} else {
		defer os.RemoveAll(writeBlockRoot)
		add("write-block-hook", runWriteBlockCanary(options.Application, writeBlockRoot))
	}
	return report, result
}

// runQuickE2ECanaryAt drives synthetic worker and user evidence through the
// installed engine. Native resources, candidate creation and promotion remain
// owned by the engine; QA observations execute the committed fixture artifacts.
func runQuickE2ECanaryAt(dependencies app.Dependencies, packageRoot string, catalog prompts.PromptCatalog, root, registry, recordID string) error {
	if strings.TrimSpace(root) == "" || strings.TrimSpace(registry) == "" || strings.TrimSpace(recordID) == "" {
		return fmt.Errorf("portable workflow requires an installed root, registry and record")
	}
	admission, err := installation.ResolveEngineAdmissionByRecord(recordID, registry)
	if err != nil {
		return err
	}
	bound, err := installation.ResolveEngineAdmission(root, packageRoot, registry)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(admission, bound) {
		return fmt.Errorf("portable workflow installation does not match its root and package")
	}
	if err := bound.VerifyPackage(); err != nil {
		return err
	}
	document := "# Canary requirement\n\n## 需求点\n\n### REQ-001：Confirmed behavior\n\n#### 要求\n\nThe installed workflow must complete its verified route.\n\n#### 验收条件\n\n- AC-001：The installed workflow reaches Seal through the public runtime.\n\n#### 来源\n\nPortable canary contract.\n"
	if err := os.WriteFile(filepath.Join(root, "requirement.md"), []byte(document), 0600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module portablefixture\n\ngo 1.22\n"), 0600); err != nil {
		return err
	}
	if err := initializeCanaryGit(root, admission.RuntimeFiles); err != nil {
		return err
	}
	base, err := (vcs.ExecRunner{}).Run(root, "git", "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	gates := []string{}
	for _, gate := range catalog.Gates {
		if gate.ID != settings.MergeGateID {
			gates = append(gates, gate.ID)
		}
	}
	home, err := os.MkdirTemp("", "canary-home-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(home)
	name, err := settings.SaveConfiguration(root, home, "project", "canary", settings.DefaultConfigurationName, nil)
	if err != nil {
		return err
	}
	installed, err := host.Lookup(admission.Provider)
	if err != nil {
		return err
	}
	// Without children in its conversation, the platform's command permissions
	// reach no worker. Its route is the reviews, which need none.
	fullRoute := host.ControllerChild(installed.ID, installed.ID)
	if _, err := settings.EditConfiguration(root, home, "project", name, nil, func(configuration *settings.Configuration) error {
		configuration.Execution = map[string]settings.ExecutionChoice{}
		for _, node := range definition.ExecutionNodes() {
			configuration.Execution[node.ID] = settings.ExecutionChoice{Provider: installed.ID}
		}
		configuration.FlowSelection = nil
		configuration.QAModes = slices.Clone(settings.QAModes)
		configuration.Gates = &gates
		if !fullRoute {
			for _, node := range []string{"development", "qa", "gate", "repair"} {
				configuration.SetFlowNodeEnabled(node, false)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	configuration, err := settings.UseConfiguration(root, home, "project", name, nil)
	if err != nil {
		return err
	}
	// The installed CLI supplies a resolvable path for the synthetic worker.
	binary := filepath.Join(packageRoot, "bin", installation.NativeBinaryName())
	fixture := nativefixture.Options{Executable: binary, ScriptDir: filepath.Join(root, ".gates"), Home: home}
	native, err := nativefixture.Paths(installed.ID, fixture)
	if err != nil {
		return err
	}
	for field, value := range native {
		configuration.Values.Native[field] = value
		configuration.Sources[field] = "portable canary"
	}
	revision := fmt.Sprintf("%x", sha256.Sum256([]byte(document)))
	receipt := workflow.IntakeConfirmationReceipt{Source: app.DefaultIntakeSource, Authority: app.DefaultIntakeAuthority, Transport: app.DefaultIntakeTransport, RequirementSource: "requirement.md", RequirementRevision: revision, Artifacts: []workflow.IntakeArtifact{{Path: "requirement.md", Revision: revision}}, SolutionRevision: revision, SolutionDigest: "sha256:" + revision}
	if err := app.CompleteIntakeClarification(&receipt); err != nil {
		return err
	}
	if err := app.IdentifyIntake(&receipt); err != nil {
		return err
	}
	directory := filepath.Join(root, ".gates", "tmp", "intake")
	intakePath, _, err := app.SaveOriginalCandidate(directory, receipt)
	if err != nil {
		return err
	}
	if _, err := app.SelectIntake(context.Background(), root, intakePath, name, func(app.IntakeSelection, settings.Effective, app.IntakePreview) error { return nil }, nil, home); err != nil {
		return err
	}
	caller, err := nativefixture.Controller(admission.Provider, root, fixture)
	if err != nil {
		return err
	}
	dependencies.PerformExecution = nil
	// Bind the installed fixture that receives the operations. The path-only
	// executable is not a model CLI and provides no host capability evidence.
	dependencies.NativeExecutionBinding = func(provider string, values settings.Values) (map[string]any, error) {
		runner, err := host.Lookup(provider)
		if err != nil || runner.ID != installed.ID {
			return nil, fmt.Errorf("portable runner %q does not match the installed fixture", provider)
		}
		for field, path := range native {
			if !vcs.SamePath(values.Native[field], path) {
				return nil, fmt.Errorf("portable runner lost its fixture path for %s", field)
			}
		}
		return map[string]any{"provider": provider, "fixture": admission.RecordID, "controller": caller.Session}, nil
	}
	f, run, err := dependencies.Start(app.StartOptions{
		Owner:         app.OwnerBinding(caller.Owner),
		Configuration: name, Settings: &configuration, Root: root, ArtifactRoot: root, Capacity: 8,
		Request: app.StartRequest{RunID: "canary", VCS: "git", BaseSnapshot: strings.TrimSpace(base), Provider: admission.Provider,
			DefinitionSource: app.DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: receipt},
		Admission: &app.Admission{RegistryPath: admission.RegistryPath, LauncherPath: admission.LauncherPath, Target: admission.Target,
			Provider: admission.Provider, PackageDigest: admission.PackageDigest, InstalledTargetIdentity: admission.RecordID,
			Generation: admission.Generation, Lease: admission.Lease, Token: admission.Token},
	})
	if err != nil {
		return err
	}
	seq := 0
	eventID := func() workflow.EventID {
		seq++
		return workflow.EventID(fmt.Sprintf("canary-event-%d", seq))
	}
	submit := func(e workflow.Event) error {
		if e.ID == "" {
			e.ID = eventID()
		}
		accepted, next, err := f.Submit(e)
		if err != nil {
			return err
		}
		run = next
		if accepted.Status != "ACCEPTED" && accepted.Status != "STAGED" {
			return fmt.Errorf("portable evidence %s: %s (%+v; rejected=%+v)", e.Kind, accepted.Status, accepted, run.RejectedResults)
		}
		return nil
	}
	checked := map[string]bool{}
	// The isolated fixture takes ownership of signed operations and supplies their evidence below.
	session := app.Session{
		Provider: caller.Provider, Parent: caller.Session, Caller: caller,
		ReceiveOperations: func() bool { return true },
		NativeStart:       func() bool { return true },
	}
	var checkWait canaryCheckWait
	for turns := 0; turns < 100; turns++ {
		advanced, advanceErr := f.AdmitAndAdvance(context.Background(), session)
		run, err = advanced.Run, errors.Join(advanceErr, advanced.Failures[f.RunID()])
		if err != nil {
			return err
		}
		if _, err = f.Next(); err != nil {
			return err
		}
		if run.Status == "COMPLETE" {
			roles := []string{string(review.ProductReview), string(review.StartReadiness)}
			if fullRoute {
				roles = append(roles, definition.HandlerDevelopmentBatch, "design:BLACKBOX", "design:WHITEBOX", "review:BLACKBOX", "review:WHITEBOX", "execution:BLACKBOX", "execution:WHITEBOX")
				for _, gate := range gates {
					roles = append(roles, "gate:"+gate)
				}
			}
			for _, role := range roles {
				if !checked[role] {
					return fmt.Errorf("portable workflow omitted %s", role)
				}
			}
			return nil
		}
		if len(run.ReviewVerifications) != 0 {
			source := run.ReviewVerifications[0]
			original, err := os.ReadFile(filepath.Join(root, "requirement.md"))
			if err != nil {
				return err
			}
			if string(original) != document || source.Review.RequirementRevision != run.IntakeConfirmationReceipt.RequirementRevision || source.Review.Status != "PASS" || len(source.Review.Findings) != 0 {
				return fmt.Errorf("portable review differs from its complete original fixture and current binding")
			}
			if source.Review.Action == review.StartReadiness && fullRoute {
				if err := plan.ValidateGranularity(source.Review.GranularityReview); err != nil {
					return err
				}
			}
			evidence := []string{}
			for _, check := range review.RequiredVerificationChecks() {
				evidence = append(evidence, "Synthetic canary independently checked "+check+": original confirmed requirement bytes match, the exact result has no findings, and its native workflow contract remains complete")
			}
			candidate, err := f.PrepareControl(app.ControlInput{ReviewVerification: &app.ReviewVerificationInput{Digest: source.Digest, Verification: evidence, Findings: []workflow.ReviewFindingVerification{}}})
			if err != nil {
				return err
			}
			accepted, next, err := f.SubmitControl(host.Call{}, candidate, nil)
			if err != nil {
				return err
			}
			if accepted.Status != "ACCEPTED" {
				return fmt.Errorf("portable independent review verification: %s", accepted.Status)
			}
			run = next
			continue
		}
		if run.Review.PlanProposal != nil {
			if err := adoptCanaryPlan(f, run); err != nil {
				return err
			}
			continue
		}
		ids := make([]string, 0, len(run.WorkerMaterials))
		for id := range run.WorkerMaterials {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		if len(ids) == 0 {
			checking := false
			for _, intent := range run.AdapterIntents {
				checking = checking || intent.Adapter != nil && intent.Adapter.Operation == "op.check"
			}
			if checking && (run.Next.Kind == workflow.KindWait || run.Next.Kind == workflow.KindHostAction) {
				if checkWait.expired(run, time.Now()) {
					return fmt.Errorf("portable workflow waited for its native check without progress: next=%+v status=%s intents=%+v", run.Next, run.Status, run.AdapterIntents)
				}
				time.Sleep(50 * time.Millisecond)
				turns--
				continue
			}
			return fmt.Errorf("portable workflow stalled: next=%+v status=%s asks=%+v blocked=%v", run.Next, run.Status, run.PendingAsks, advanced.Blocked)
		}
		for _, id := range ids {
			readOnly := run.WorkerMaterials[id].ReadOnly
			var operation workflow.ExecutionOperation
			for _, issued := range advanced.Operations {
				if issued.Material.ActionID == id {
					operation = issued
					break
				}
			}
			if operation.Ref.ExecutionID == "" {
				return fmt.Errorf("canary worker %s has no signed execution: %v", id, advanced.Blocked[id])
			}
			handle, _ := json.Marshal(map[string]string{"fixture": id})
			fact := workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest,
				EventID: string(eventID()), Source: filepath.Join(operation.Directory, "native-request.json"), Kind: workflow.ExecutionStarted,
				Reference: workflow.NativeHandle{Provider: operation.Provider, Payload: handle}}
			e, err := workflow.NewExecutionObservationEvent(fact)
			if err != nil {
				return err
			}
			if err := submit(e); err != nil {
				return err
			}
			// Like a native worker, the fixture answers the current business
			// context, which includes receipts settled after issue.
			input, err := dependencies.ExecutionContext(operation.Directory)
			if err != nil {
				return err
			}
			var locationFacts []worker.LocationFact
			payload, err := portableWorkerResult(input, checked, &locationFacts)
			if err != nil {
				return err
			}
			raw, err := json.Marshal(payload)
			if err != nil {
				return err
			}
			var paths []string
			if !readOnly && input.Validation != nil && input.Validation.Workspace != nil {
				resource := input.Validation.Workspace
				paths, err = vcs.NewNative(root, input.VCS, nil).WithRuntimeFiles(lifecycle.VCSRuntimeFiles(admission.RuntimeFiles)).At(resource.Path, resource.Handle).ChangedPaths()
				if err != nil {
					return err
				}
				if paths == nil {
					paths = []string{}
				}
			}
			event, err := worker.DecodeResultWithFacts(input, eventID(), raw, definition.Digest(raw), paths, locationFacts)
			if err != nil {
				return err
			}
			event.Result.Execution = operation.Ref
			if err = submit(event); err != nil {
				return err
			}
			fact.EventID, fact.Kind, fact.Cause = string(eventID()), workflow.ExecutionEnded, workflow.ExecutionCompleted
			ended, err := workflow.NewExecutionObservationEvent(fact)
			if err != nil {
				return err
			}
			if err := submit(ended); err != nil {
				return err
			}
		}
	}
	return fmt.Errorf("portable workflow exceeded its bounded drive fixture")
}

type canaryCheckWait struct {
	checks   string
	revision uint64
	since    time.Time
}

func (w *canaryCheckWait) expired(run app.Run, now time.Time) bool {
	ids := make([]string, 0, len(run.AdapterIntents))
	for id, intent := range run.AdapterIntents {
		if intent.Adapter != nil && intent.Adapter.Operation == "op.check" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	checks := strings.Join(ids, "\x00")
	if w.since.IsZero() || w.checks != checks || w.revision != run.Revision {
		w.checks, w.revision, w.since = checks, run.Revision, now
	}
	return now.Sub(w.since) >= maxCanaryCheckWait
}

// The portable canary uses an isolated synthetic user and a fixed fixture.
// adoptCanaryPlan adopts the development plan the fixture review proposes.
func adoptCanaryPlan(f *app.Application, run app.Run) error {
	proposal := slices.IndexFunc(run.PendingAsks, func(ask app.PendingAskFace) bool {
		return ask.RequestID == run.Review.PlanProposal.Request
	})
	candidate, err := f.PrepareControlDecisions(run, []app.ControlInput{{Ask: proposal + 1, Choice: "CONFIRM"}})
	if err != nil {
		return err
	}
	accepted, _, err := f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil })
	if err != nil {
		return err
	}
	if accepted.Status != "ACCEPTED" {
		return fmt.Errorf("portable plan adoption: %s", accepted.Status)
	}
	return nil
}

func canaryFullTestCommand() string {
	if runtime.GOOS == "windows" {
		return fmt.Sprintf(`powershell -NoProfile -NonInteractive -Command "$ErrorActionPreference='Stop'; if ([Convert]::ToBase64String([IO.File]::ReadAllBytes('built-delivery.txt')) -cne '%s') { exit 1 }"`, base64.StdEncoding.EncodeToString([]byte(canaryDeliveryContents)))
	}
	return `sh -c "printf 'delivery\n' | cmp - built-delivery.txt"`
}

func portableDevelopmentPlan() *worker.Granularity {
	return &worker.Granularity{Reason: "One data-artifact fixture with exact byte build/test checks and no inferred language.", VerificationTier: "FINAL", Batches: []worker.Batch{{Subtasks: []worker.Subtask{{Description: "Write the delivery marker"}}, Deliverable: "Committed delivery marker", PublicEntry: canaryBlackboxProcedure, ExecutionRequirements: []string{"WORKSPACE"}, NewArtifacts: []string{"delivery.txt"}, Interfaces: "delivery.txt contains delivery", StateBoundary: "Native candidate owns committed files", Risk: "Missing or incorrect marker", DoD: []worker.Criterion{{Description: "Exact delivery marker content"}}, Rollback: "Discard the isolated workspace", Recovery: "Resume from the issued workspace", Handoff: "Recorded marker bytes", ContextCost: "One file and one acceptance condition"}}}
}

func portableWorkerResult(input workflow.WorkerInput, checked map[string]bool, facts *[]worker.LocationFact) (any, error) {
	var payload any
	if input.Review != nil {
		result := &worker.Review{Findings: []worker.Finding{}}
		checked[string(input.Review.Action)] = true
		if input.Review.Action == review.StartReadiness && !input.DevelopmentDisabled {
			result.GranularityReview = portableDevelopmentPlan()
			batch := &result.GranularityReview.Batches[0]
			for index := range input.RequirementPoints {
				batch.Requirements = append(batch.Requirements, index+1)
			}
			for index, check := range input.ApprovedChecks {
				if check.Purpose == plan.CheckFullBuild || check.Purpose == plan.CheckFullTests {
					batch.Checks = append(batch.Checks, worker.Check{Reuse: index + 1})
				}
			}
			if !slices.ContainsFunc(input.ApprovedChecks, func(c plan.DevelopmentCheck) bool { return c.Purpose == plan.CheckFullBuild }) {
				batch.Checks = append(batch.Checks, worker.Check{Purpose: plan.CheckFullBuild, Goal: "Create built-delivery.txt from the exact delivery marker"})
			}
			if !slices.ContainsFunc(input.ApprovedChecks, func(c plan.DevelopmentCheck) bool { return c.Purpose == plan.CheckFullTests }) {
				batch.Checks = append(batch.Checks, worker.Check{Purpose: plan.CheckFullTests, Goal: "Compare built-delivery.txt with delivery newline"})
			}
		}
		return result, nil
	}
	if input.Validation == nil {
		return payload, fmt.Errorf("portable worker lacks issued typed input")
	}
	in := input.Validation
	workspace := ""
	if in.Workspace != nil {
		workspace = in.Workspace.Path
	}
	switch in.Handler {
	case definition.HandlerDevelopmentBatch:
		for _, check := range in.Development.Checks {
			if check.ExitCode != 0 || check.Error != "" {
				return payload, fmt.Errorf("portable development check failed: invocation=%s exit=%d error=%q stdout=%q stderr=%q", check.Invocation, check.ExitCode, check.Error, check.StdoutText, check.StderrText)
			}
		}
		if err := os.WriteFile(filepath.Join(workspace, "delivery.txt"), []byte(canaryDeliveryContents), 0600); err != nil {
			return payload, err
		}
		actual, err := os.ReadFile(filepath.Join(workspace, "delivery.txt"))
		if err != nil || string(actual) != canaryDeliveryContents {
			return payload, fmt.Errorf("delivery fixture bytes differ: %q (%v)", actual, err)
		}
		requirements := []string{}
		for _, point := range input.RequirementPoints {
			requirements = append(requirements, point.ID+": "+point.Text+"; portable implementation fixture wrote and reread the exact delivery marker bytes")
		}
		commands := []string{}
		for index, check := range in.Development.Batch.Checks {
			if check.Command != "" || index < len(in.Development.Checks) && in.Development.Checks[index].ExitCode == 0 && in.Development.Checks[index].Error == "" {
				continue
			}
			switch check.Purpose {
			case plan.CheckFullBuild:
				command := "cp delivery.txt built-delivery.txt"
				if runtime.GOOS == "windows" {
					command = `powershell -NoProfile -NonInteractive -Command "$ErrorActionPreference='Stop'; [IO.File]::WriteAllBytes('built-delivery.txt', [IO.File]::ReadAllBytes('delivery.txt'))"`
				}
				commands = append(commands, command)
			case plan.CheckFullTests:
				commands = append(commands, canaryFullTestCommand())
			default:
				return payload, fmt.Errorf("unsupported portable verification purpose: %s", check.Purpose)
			}
		}
		payload = map[string]any{"completion": &worker.Completion{DoD: []string{"delivery.txt bytes equal delivery newline"}, Handoff: "delivery.txt is ready for engine candidate registration", Requirements: requirements}, "summary": "Wrote the exact portable delivery fixture"}
		if len(commands) > 0 {
			payload.(map[string]any)["commands"] = commands
		}
		checked[in.Handler] = true
	case definition.HandlerQADesign:
		mode := in.Manifest.Binding.ReviewKind
		c := worker.DesignedCase{Scenario: "SUCCESS", PublicEntry: canaryBlackboxProcedure, Preconditions: "Committed candidate", Steps: canaryBlackboxProcedure, Oracle: canaryBlackboxOracle, Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"git", "show", "HEAD:delivery.txt"}}}}
		missing := worker.DesignedCase{Scenario: "FAILURE", PublicEntry: canaryMissingProcedure, Preconditions: "Candidate has no absent-marker.txt", Steps: canaryMissingProcedure, Oracle: canaryMissingOracle, Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"git", "show", "HEAD:absent-marker.txt"}}}}
		if mode == qa.ReviewWhitebox {
			c.PublicEntry, c.Preconditions, c.Steps = "", "", ""
			c.Operations = nil
			c.Oracle = canaryWhiteboxOracle
			missing.PublicEntry, missing.Preconditions, missing.Steps = "", "", ""
			missing.Operations = nil
			missing.Oracle = canaryWhiteboxOracle
			if err := os.WriteFile(filepath.Join(workspace, "whitebox_delivered_test.go"), []byte(whiteboxDeliveredTestCode), 0600); err != nil {
				return payload, err
			}
			body, err := os.ReadFile(filepath.Join(workspace, "whitebox_delivered_test.go"))
			if err != nil {
				return payload, err
			}
			*facts = append(*facts, worker.LocationFact{Kind: "read", Paths: []string{"whitebox_delivered_test.go"}, Content: body})
			c.Test = &worker.TestSelection{Read: len(*facts), Symbol: 1}
			missing.Test = &worker.TestSelection{Read: len(*facts), Symbol: 2}
		}
		manifest := worker.DesignManifest{Cases: []worker.DesignedCase{c, missing}, Coverage: [][]int{}}
		for range in.Manifest.Points {
			manifest.Coverage = append(manifest.Coverage, []int{1, 2})
		}
		payload = &worker.Design{DesignManifest: manifest}
		checked["design:"+string(mode)] = true
	case definition.HandlerQAReview:
		m := in.Manifest
		r := worker.CaseReview{SourceDecisions: []worker.Decision{}, PointDecisions: []worker.Decision{}, CaseDecisions: []worker.Decision{}}
		carried := func(group qa.ReviewGroup, id string) bool {
			if in.CarriedReview == nil {
				return false
			}
			_, found := in.CarriedReview.Decision(group, id)
			return found
		}
		for index, id := range m.Sources {
			if carried(qa.ReviewSource, id) {
				continue
			}
			r.SourceDecisions = append(r.SourceDecisions, worker.Decision{Entry: index + 1, Status: qa.StatusPass, Reason: "Synthetic fixture covers the declared installed delivery source."})
		}
		for index, point := range m.Points {
			if carried(qa.ReviewPoint, point.PointID) {
				continue
			}
			r.PointDecisions = append(r.PointDecisions, worker.Decision{Entry: index + 1, Status: qa.StatusPass, Reason: "Synthetic fixture relates committed/missing-artifact oracles to this condition."})
		}
		for index, item := range m.Cases {
			if carried(qa.ReviewCase, item.CaseID) {
				continue
			}
			if err := portableTrial(m, index+1, workspace, facts); err != nil {
				return nil, err
			}
			decision := worker.Decision{Entry: index + 1, Status: qa.StatusPass}
			if err := reviewPortableMethod(m.Binding.ReviewKind, item, &decision); err != nil {
				return nil, err
			}
			r.CaseDecisions = append(r.CaseDecisions, decision)
		}
		payload = &r
		checked["review:"+string(m.Binding.ReviewKind)] = true
	case definition.HandlerQAExecution:
		result := &worker.ExecutionJudgments{Execution: worker.Execution{Records: []worker.Observation{}}}
		payload = result
		seen := []string{}
		for _, fact := range in.ExecutionFacts {
			if !slices.Contains(in.RequiredCases, fact.CaseID) || !slices.Contains(in.PendingCases, fact.CaseID) || slices.Contains(seen, fact.CaseID) {
				continue
			}
			seen = append(seen, fact.CaseID)
			index := slices.IndexFunc(in.Manifest.Cases, func(c qa.AcceptanceCase) bool { return c.CaseID == fact.CaseID })
			if index < 0 {
				return payload, fmt.Errorf("portable execution lacks its approved case: %s", fact.CaseID)
			}
			observation, err := portableComparison(in.Manifest.Binding.ReviewKind, in.Manifest.Cases[index], fact)
			if err != nil {
				return payload, err
			}
			observation.Case = index + 1
			result.Records = append(result.Records, observation)
		}

		checked["execution:"+string(in.Manifest.Binding.ReviewKind)] = true
	case definition.HandlerGate:
		result := &worker.Gate{Findings: []worker.Finding{}, Requirements: []worker.RequirementDecision{}}
		for _, point := range input.RequirementPoints {
			result.Requirements = append(result.Requirements, worker.RequirementDecision{Status: "PASS", Evidence: point.ID + ": synthetic gate fixture independently compares " + point.Text + " with its committed delivery-marker contract; no model semantic validation is claimed"})
		}
		payload = result
		if in.Gate == nil {
			return payload, fmt.Errorf("portable gate lacks issued input")
		}
		checked["gate:"+in.Gate.Gate] = true
	default:
		return payload, fmt.Errorf("unsupported portable fixture worker %s", in.Handler)
	}
	return payload, nil
}

// portableTrial runs the commands of a case in the review's own copy. Before
// development their failure is expected and only the record is needed.
func portableTrial(manifest qa.AcceptanceManifest, number int, workspace string, facts *[]worker.LocationFact) error {
	steps, err := worker.TrialRequest{Case: number}.Steps(manifest)
	if err != nil {
		return err
	}
	trial := worker.Trial{Case: manifest.Cases[number-1].CaseID}
	for _, step := range steps {
		command := exec.Command(step.Argv[0], step.Argv[1:]...)
		command.Dir = filepath.Join(workspace, step.Directory)
		var stdout, stderr bytes.Buffer
		command.Stdout, command.Stderr = &stdout, &stderr
		var exit *exec.ExitError
		if err := command.Run(); err != nil && !errors.As(err, &exit) {
			return err
		}
		trial.Operations = append(trial.Operations, worker.TrialOperation{JobResult: worker.JobResult{ExitCode: command.ProcessState.ExitCode(), Stdout: stdout.String(), Stderr: stderr.String()}})
	}
	body, err := json.Marshal(trial)
	if err != nil {
		return err
	}
	*facts = append(*facts, worker.LocationFact{Kind: worker.TrialFact, Content: body})
	return nil
}

func reviewPortableMethod(kind qa.ReviewKind, item qa.AcceptanceCase, decision *worker.Decision) error {
	if kind == qa.ReviewWhitebox {
		if len(item.Operations) != 0 || item.Oracle != canaryWhiteboxOracle {
			return fmt.Errorf("portable review requires its exact Go test and oracle for %s", item.CaseID)
		}
		switch {
		case item.Scenario == "SUCCESS" && item.TestRef == "whitebox_delivered_test.go::TestWhiteboxDirectBehavior":
			decision.Reason = "One direct read suffices to check the delivery marker byte for byte."
		case item.Scenario == "FAILURE" && item.TestRef == "whitebox_delivered_test.go::TestWhiteboxMissingArtifact":
			decision.Reason = "A direct file status check distinguishes a missing marker from an unreadable one."
		default:
			return fmt.Errorf("portable review does not recognize the issued Go test for %s", item.CaseID)
		}
		return nil
	}
	expected, err := qa.CommandOperation(item.PublicEntry)
	if err != nil || item.Steps != item.PublicEntry || len(item.Operations) != 1 || !reflect.DeepEqual(item.Operations[0], expected) {
		return fmt.Errorf("portable review operation differs from the issued Git entry for %s", item.CaseID)
	}
	switch {
	case item.Scenario == "SUCCESS" && item.PublicEntry == canaryBlackboxProcedure && item.Oracle == canaryBlackboxOracle:
		decision.Reason = "Reading the committed marker directly avoids relying on a working copy."
	case item.Scenario == "FAILURE" && item.PublicEntry == canaryMissingProcedure && item.Oracle == canaryMissingOracle:
		decision.Reason = "Querying the absent path in the same commit checks rejection without creating another fixture."
	default:
		return fmt.Errorf("portable review does not recognize the issued Git check for %s", item.CaseID)
	}
	return nil
}

func portableComparison(kind qa.ReviewKind, c qa.AcceptanceCase, fact workflow.ExecutionFact) (worker.Observation, error) {
	if len(fact.Operations) != 1 {
		return worker.Observation{}, fmt.Errorf("portable case requires its one approved operation: %s", c.CaseID)
	}
	evidence := fact.Operations[0].Evidence
	passed := false
	comparison := ""
	if kind == qa.ReviewWhitebox {
		_, testName, _ := strings.Cut(c.TestRef, "::")
		passed = evidence.ExitCode == 0 && evidence.GoTestName == testName && evidence.GoResult == "pass"
		comparison = fmt.Sprintf("expected exact Go test %s to pass; actual test=%s result=%s exit=%d", testName, evidence.GoTestName, evidence.GoResult, evidence.ExitCode)
	} else if strings.Contains(c.Steps, "absent-marker.txt") {
		passed = evidence.ExitCode != 0 && evidence.StdoutText == "" && strings.Contains(evidence.StderrText, "absent-marker.txt")
		comparison = fmt.Sprintf("expected Git to reject absent-marker.txt with no stdout; actual exit=%d stdout=%q stderr=%q", evidence.ExitCode, evidence.StdoutText, evidence.StderrText)
	} else {
		passed = evidence.ExitCode == 0 && evidence.StdoutText == canaryDeliveryContents
		comparison = fmt.Sprintf("expected stdout=%q and exit=0; actual stdout=%q exit=%d; equal=%t", canaryDeliveryContents, evidence.StdoutText, evidence.ExitCode, passed)
	}
	result := qa.ExecutedFail
	if passed {
		result = qa.ExecutedPass
	}
	return worker.Observation{Result: result, Comparison: comparison}, nil
}

func initializeCanaryGit(root string, runtimeFiles vcs.RuntimeFiles) error {
	runtimeFiles = lifecycle.VCSRuntimeFiles(runtimeFiles)
	runner := vcs.ExecRunner{}
	for _, args := range [][]string{{"init"}, {"config", "user.email", "formal-gates@example.invalid"}, {"config", "user.name", "Formal Gates Canary"}, {"config", "core.autocrlf", "false"}} {
		if _, err := runner.Run(root, "git", args...); err != nil {
			return err
		}
	}
	// Runtime evidence is excluded from the committed delivery candidate.
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".gates/\n"), 0o600); err != nil {
		return err
	}
	untracked, err := runner.RunRaw(root, "git", nil, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return err
	}
	var paths []string
	for _, path := range strings.Split(string(untracked), "\x00") {
		if path != "" && !runtimeFiles.ContainsFile(filepath.Join(root, filepath.FromSlash(path))) {
			paths = append(paths, path)
		}
	}
	p := vcs.New(root, runner)
	if err := p.Track(paths); err != nil {
		return err
	}
	return p.Commit("base", "HEAD")
}

// installedCanaryLimit bounds the installed-target canary so a stuck child
// cannot hang the whole portable canary.
const installedCanaryLimit = 10 * time.Minute

func waitInstalledCanary(command *exec.Cmd, limit time.Duration) error {
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(limit):
		_ = command.Process.Kill()
		<-done
		return fmt.Errorf("installed canary did not finish within %s", limit)
	}
}

func addInstallChecks(root, tempRoot string, addCheck func(string, bool, string)) []CanaryInstallIdentity {
	var identities []CanaryInstallIdentity
	installHost, err := installFixtureHost()
	if err != nil {
		addCheck("install-fixture-host", false, err.Error())
		return nil
	}
	hosts := host.InstallableNames()
	canaries := make([]struct {
		host    string
		report  installation.InstallReport
		command *exec.Cmd
		output  bytes.Buffer
		checks  []CanaryCheck
	}, len(hosts))
	for index, hostName := range hosts {
		canary := &canaries[index]
		canary.host = hostName
		addCheck := func(name string, ok bool, detail string) {
			status := "PASS"
			if !ok {
				status = "FAIL"
			}
			canary.checks = append(canary.checks, CanaryCheck{Name: name, Status: status, Detail: detail})
		}
		canaryHome := filepath.Join(tempRoot, "stable-home", hostName)
		canaryLocalAppData := filepath.Join(tempRoot, "stable-localappdata", hostName)
		registry := filepath.Join(canaryHome, ".formal-gates", "registry.json")
		launcher := filepath.Join(canaryHome, ".local", "bin", installation.NativeBinaryName())
		if runtime.GOOS == "windows" {
			launcher = filepath.Join(canaryLocalAppData, "formal-gates", "bin", installation.NativeBinaryName())
		}
		stableEnv := canaryEnvironment(canaryHome, canaryLocalAppData)
		tc := struct{ name, host string }{name: "install-" + hostName + "-native-runtime", host: hostName}
		project := filepath.Join(tempRoot, tc.name)
		if err := os.MkdirAll(project, 0o700); err != nil {
			addCheck(tc.name, false, err.Error())
			continue
		}
		releaseRoot := filepath.Join(tempRoot, "stable-release", hostName)
		report, err := installation.Install(installation.InstallOptions{Source: root, Host: tc.host, Scope: "project", Project: project, ReleaseRoot: releaseRoot, BinaryTarget: launcher, RegistryPath: registry, Force: true})
		if err != nil {
			addCheck(tc.name, false, err.Error())
			continue
		}
		canary.report = report
		for _, target := range report.Targets {
			identities = append(identities, CanaryInstallIdentity{Host: target.Host, Target: target.TargetPath, ReleaseRoot: target.ReleaseRoot, VCSIdentity: target.VCSIdentity, PackageDigest: target.PackageDigest, InstalledDigest: target.InstalledDigest, CanonicalPaths: target.CanonicalPaths, Disjoint: target.Disjoint, Registry: report.Registry, RegistryRecordID: target.RegistryRecordID, RegistryEpoch: report.RegistryEpoch})
			installedBinary := filepath.Join(target.TargetPath, "bin", installation.NativeBinaryName())
			if output, smokeErr := exec.Command(installedBinary, "--version").CombinedOutput(); smokeErr != nil {
				addCheck(tc.name+"-installed-binary-smoke", false, fmt.Sprintf("%s: %v (%s)", installedBinary, smokeErr, strings.TrimSpace(string(output))))
				continue
			}
		}
		// The source checkout is only the install input.  Re-run the package
		// regression and portable canary through the executable copied to the
		// stable launcher path so a passing in-process source test cannot stand
		// in for candidate evidence.
		installedTarget := filepath.FromSlash(report.Targets[0].TargetPath)
		regressionCommand := exec.Command(launcher, "package", "validate", "--root", installedTarget)
		regressionCommand.Env = stableEnv
		if output, regressionErr := regressionCommand.CombinedOutput(); regressionErr != nil {
			addCheck(tc.name+"-installed-binary-regression", false, fmt.Sprintf("%v (%s)", regressionErr, strings.TrimSpace(string(output))))
			continue
		}
		addCheck(tc.name+"-installed-binary-regression", true, "stable launcher validated the installed target package")
		// The install transaction commits the bootstrap receipt admission
		// requires. Bootstrap the same registry from the same source to exercise
		// the documented maintenance entry before the installed-binary canary
		// starts its run.
		if _, bootstrapErr := installation.Install(installation.InstallOptions{Source: root, Host: tc.host, Scope: "project", Project: project, ReleaseRoot: releaseRoot, BinaryTarget: launcher, RegistryPath: registry, Bootstrap: true, Force: true}); bootstrapErr != nil {
			addCheck(tc.name+"-bootstrap", false, bootstrapErr.Error())
			continue
		}
		if !isFile(registry + ".bootstrap.json") {
			addCheck(tc.name+"-bootstrap", false, "bootstrap did not persist the registry bootstrap receipt")
			continue
		}
		addCheck(tc.name+"-bootstrap", true, "registry bootstrap receipt committed for the installed target")
		registryDoc, registryErr := installation.LoadRegistry(registry)
		if registryErr != nil {
			addCheck(tc.name+"-installed-binary-canary", false, registryErr.Error())
			continue
		}
		canaryRecord := ""
		for _, record := range registryDoc.Records {
			if vcs.CanonicalPath(record.Target) == vcs.CanonicalPath(report.Targets[0].TargetPath) {
				canaryRecord = record.ID
				break
			}
		}
		if canaryRecord == "" {
			addCheck(tc.name+"-installed-binary-canary", false, "installed target has no exact registry record")
			continue
		}
		canaryCommand := exec.Command(launcher, "canary", "portable", "--root", installedTarget, "--format", "json")
		canaryCommand.Env = append(stableEnv, "FORMAL_GATES_INSTALLED_CANARY=1", "FORMAL_GATES_CANARY_PACKAGE_ROOT="+report.Targets[0].TargetPath, "FORMAL_GATES_CANARY_WORKFLOW_ROOT="+project, "FORMAL_GATES_CANARY_REGISTRY="+registry, "FORMAL_GATES_CANARY_RECORD="+canaryRecord)
		canaryCommand.Stdout = &canary.output
		canaryCommand.Stderr = &canary.output
		// Descendants holding the output pipes must not keep Wait from returning
		// after the canary is killed.
		canaryCommand.WaitDelay = time.Second
		if canaryErr := canaryCommand.Start(); canaryErr != nil {
			addCheck(tc.name+"-installed-binary-canary", false, fmt.Sprintf("%v (%s)", canaryErr, strings.TrimSpace(canary.output.String())))
			continue
		}
		canary.command = canaryCommand
	}
	for index := range canaries {
		canary := &canaries[index]
		for _, check := range canary.checks {
			addCheck(check.Name, check.Status == "PASS", check.Detail)
		}
		if canary.command == nil {
			continue
		}
		tc := struct{ name, host string }{name: "install-" + canary.host + "-native-runtime", host: canary.host}
		project := filepath.Join(tempRoot, tc.name)
		releaseRoot := filepath.Join(tempRoot, "stable-release", canary.host)
		canaryHome := filepath.Join(tempRoot, "stable-home", canary.host)
		canaryLocalAppData := filepath.Join(tempRoot, "stable-localappdata", canary.host)
		launcher := filepath.Join(canaryHome, ".local", "bin", installation.NativeBinaryName())
		if runtime.GOOS == "windows" {
			launcher = filepath.Join(canaryLocalAppData, "formal-gates", "bin", installation.NativeBinaryName())
		}
		stableEnv := canaryEnvironment(canaryHome, canaryLocalAppData)
		report := canary.report
		if canaryErr := waitInstalledCanary(canary.command, installedCanaryLimit); canaryErr != nil {
			addCheck(tc.name+"-installed-binary-canary", false, fmt.Sprintf("%v (%s)", canaryErr, strings.TrimSpace(canary.output.String())))
			continue
		}
		addCheck(tc.name+"-installed-binary-canary", true, "stable launcher completed the installed target canary")
		candidateExecutable, executableErr := os.Executable()
		candidateBase := filepath.Base(filepath.Clean(candidateExecutable))
		if executableErr == nil && candidateBase == installation.NativeBinaryName() && vcs.CanonicalPath(candidateExecutable) != vcs.CanonicalPath(launcher) {
			candidateProject := filepath.Join(project, "candidate-must-not-install")
			candidateInstall := exec.Command(candidateExecutable, "install", "--source", releaseRoot, "--host", installHost.InstallName, "--scope", "project", "--project", candidateProject, "--binary-target", candidateExecutable, "--force")
			candidateInstall.Env = stableEnv
			if output, candidateErr := candidateInstall.CombinedOutput(); candidateErr == nil {
				addCheck(tc.name+"-candidate-install-fenced", false, "candidate binary unexpectedly installed runtime")
				continue
			} else if exists(filepath.Join(candidateProject, filepath.FromSlash(installHost.Paths.ProjectBase), "formal-gates")) {
				addCheck(tc.name+"-candidate-install-fenced", false, fmt.Sprintf("candidate rejection left a target: %s", strings.TrimSpace(string(output))))
				continue
			}
			addCheck(tc.name+"-candidate-install-fenced", true, "candidate binary could not claim the stable launcher")

			candidateRunID := "candidate-must-not-start"
			requestBytes, readErr := os.ReadFile(filepath.Join(project, app.EngineNamespace, "canary", "request.json"))
			var request app.StartRequest
			if readErr != nil {
				addCheck(tc.name+"-candidate-workflow-fenced", false, readErr.Error())
				continue
			}
			if readErr = json.Unmarshal(requestBytes, &request); readErr != nil {
				addCheck(tc.name+"-candidate-workflow-fenced", false, readErr.Error())
				continue
			}
			confirmation, marshalErr := json.Marshal(request.IntakeConfirmationReceipt)
			if marshalErr != nil {
				addCheck(tc.name+"-candidate-workflow-fenced", false, marshalErr.Error())
				continue
			}
			confirmationPath := filepath.Join(tempRoot, tc.name+".intake.json")
			if writeErr := os.WriteFile(confirmationPath, confirmation, 0600); writeErr != nil {
				addCheck(tc.name+"-candidate-workflow-fenced", false, writeErr.Error())
				continue
			}
			candidateStart := exec.Command(candidateExecutable, "workflow", "start", "--root", project, "--package-root", report.Targets[0].TargetPath, "--run-id", candidateRunID, "--intake-receipt", confirmationPath)
			candidateStart.Env = stableEnv
			if output, candidateErr := candidateStart.CombinedOutput(); candidateErr == nil {
				addCheck(tc.name+"-candidate-workflow-fenced", false, "candidate binary unexpectedly created workflow state")
				continue
			} else if !strings.Contains(string(output), app.UnregisteredInstall) {
				addCheck(tc.name+"-candidate-workflow-fenced", false, fmt.Sprintf("candidate failed outside installation admission: %s", strings.TrimSpace(string(output))))
				continue
			} else if exists(filepath.Join(project, app.EngineNamespace, candidateRunID)) {
				addCheck(tc.name+"-candidate-workflow-fenced", false, fmt.Sprintf("candidate rejection left a run directory: %s", strings.TrimSpace(string(output))))
				continue
			}
			addCheck(tc.name+"-candidate-workflow-fenced", true, "candidate binary could not drive the registered target")
		}
		faultProject := filepath.Join(project, "fault-recovery")
		faultCommand := exec.Command(launcher, "install", "--source", releaseRoot, "--host", installHost.InstallName, "--scope", "project", "--project", faultProject, "--binary-target", launcher, "--force")
		faultCommand.Env = append(stableEnv, "FORMAL_GATES_INSTALL_FAULT=post-switch-smoke")
		if output, faultErr := faultCommand.CombinedOutput(); faultErr == nil {
			addCheck(tc.name+"-installed-binary-fault-recovery", false, "post-switch smoke fault unexpectedly succeeded")
			continue
		} else if exists(filepath.Join(faultProject, filepath.FromSlash(installHost.Paths.ProjectBase), "formal-gates")) {
			addCheck(tc.name+"-installed-binary-fault-recovery", false, fmt.Sprintf("fault left a candidate target: %s", strings.TrimSpace(string(output))))
			continue
		}
		addCheck(tc.name+"-installed-binary-fault-recovery", true, "installed binary recovered the stable namespace")
		if report.Registry == "" || !isFile(filepath.FromSlash(report.Registry)) {
			addCheck(tc.name+"-registry-admission", false, "install did not persist a registry admission bridge receipt")
			continue
		}
		if detail := installation.InstalledRuntimeIssue(report); detail != "" {
			addCheck(tc.name, false, detail)
			continue
		}
		addCheck(tc.name, true, "installed runtime uses native commands")
		rule, err := installation.LoadManagedRule(root)
		if err != nil {
			addCheck(tc.name+"-host-instructions", false, err.Error())
			continue
		}
		if detail := installation.InstalledManagedRuleIssue(report, rule); detail != "" {
			addCheck(tc.name+"-host-instructions", false, detail)
			continue
		}
		uninstallCommand := exec.Command(launcher, "uninstall", "--host", tc.host, "--scope", "project", "--project", project)
		uninstallCommand.Env = stableEnv
		if output, uninstallErr := uninstallCommand.CombinedOutput(); uninstallErr != nil {
			addCheck(tc.name+"-uninstall", false, fmt.Sprintf("%v (%s)", uninstallErr, strings.TrimSpace(string(output))))
			continue
		}
		if detail := installation.UninstalledRuntimeIssue(installation.UninstallReport{Targets: report.Targets}); detail != "" {
			addCheck(tc.name+"-uninstall", false, detail)
			continue
		}
		addCheck(tc.name+"-uninstall", true, "runtime, hooks, and host instruction blocks cleaned")
	}
	return identities
}

func canaryEnvironment(home, localAppData string) []string {
	keys := map[string]bool{"HOME": true, "USERPROFILE": true, "LOCALAPPDATA": true}
	environment := make([]string, 0, len(os.Environ())+3)
	for _, item := range os.Environ() {
		name := item
		if index := strings.IndexByte(item, '='); index >= 0 {
			name = item[:index]
		}
		if !keys[name] {
			environment = append(environment, item)
		}
	}
	environment = append(environment, "HOME="+home, "USERPROFILE="+home, "LOCALAPPDATA="+localAppData)
	return environment
}

func resultSummary(result installation.Result) string {
	messages := make([]string, 0, len(result.Failures))
	for _, failure := range result.Failures {
		messages = append(messages, failure.Path+": "+failure.Message)
	}
	return strings.Join(messages, "; ")
}

// runWriteBlockCanary exercises the host Hook using a current typed engine
// development fixture: owner/reviewer code writes are blocked, development/QA
// authors are allowed, confirmed documents change only under a requirement
// change, and unrelated roots are allowed.
func runWriteBlockCanary(dependencies app.Dependencies, root string) error {
	// This isolated fixture represents an observed current engine development
	// dispatch. Persistence writes the complete envelope and content digest.
	runDir := filepath.Join(root, ".gates", "engine", "write-block-canary")
	view, err := workflow.NewPlanningState(definition.DefinitionVersion(definition.WorkflowDefinitionVersion), workflow.PhaseDevelopmentParallel)
	if err != nil {
		return err
	}
	state := workflow.NewState(*view)
	state.RunID = "write-block-canary"
	state.IntakeConfirmationReceipt = &workflow.IntakeConfirmationReceipt{RequirementRevision: "r1", Artifacts: []workflow.IntakeArtifact{{Path: "requirements.md", Revision: "r1"}, {Path: "design.md", Revision: "r2"}}}
	state.DispatchBindings["development"] = workflow.WorkBinding{RequirementRevision: "r1", PlanRequest: "confirmed-plan", BatchID: "delivery"}
	state.RequirementRevisions = []workflow.ConfirmedRevision{{Revision: "r1"}}
	store, err := persistence.NewStore(runDir, persistence.Config{PackageDigest: "sha256:portable-fixture", DefinitionSource: app.DefaultDefinitionSource, InstalledTargetIdentity: "portable-fixture"})
	if err != nil {
		return err
	}
	saved, err := store.Save(persistence.Transaction{ExpectedFingerprint: "fixture", CollectFingerprint: func() (string, error) { return "fixture", nil }, Content: state})
	if err != nil {
		return err
	}
	cwdPayload := fmt.Sprintf(`{"cwd":%q,"tool_name":"Write","tool_input":{"file_path":%q}}`, root, filepath.Join(root, "internal", "code.go"))
	// 1. 主线程（无 agent 身份）写代码 → 阻断。
	if decision, err := app.Hook(dependencies, []byte(cwdPayload)); err != nil || decision.PermissionDecision != "deny" {
		return fmt.Errorf("main-thread code write was not blocked: %#v %v", decision, err)
	}
	// 2. development-worker 写代码 → 放行。
	devPayload := `{"cwd":` + string(mustJSONString(root)) + `,"tool_name":"Write","tool_input":{"file_path":"` + filepath.ToSlash(filepath.Join(root, "internal", "code.go")) + `"},"agent_type":"development-worker"}`
	if decision, err := app.Hook(dependencies, []byte(devPayload)); err != nil || decision.PermissionDecision != "allow" {
		return fmt.Errorf("development-worker write was not allowed: %#v %v", decision, err)
	}
	// 3. qa-design 写测试代码 → 放行。
	qaDesignPayload := `{"cwd":` + string(mustJSONString(root)) + `,"tool_name":"Write","tool_input":{"file_path":"` + filepath.ToSlash(filepath.Join(root, "internal", "code_test.go")) + `"},"agent_type":"qa-design"}`
	if decision, err := app.Hook(dependencies, []byte(qaDesignPayload)); err != nil || decision.PermissionDecision != "allow" {
		return fmt.Errorf("qa-design write was not allowed: %#v %v", decision, err)
	}
	// 4. 审查类代理（product-review）写代码 → 阻断。
	reviewerPayload := `{"cwd":` + string(mustJSONString(root)) + `,"tool_name":"Write","tool_input":{"file_path":"` + filepath.ToSlash(filepath.Join(root, "internal", "code.go")) + `"},"agent_type":"product-review"}`
	if decision, err := app.Hook(dependencies, []byte(reviewerPayload)); err != nil || decision.PermissionDecision != "deny" {
		return fmt.Errorf("reviewer-class write was not blocked: %#v %v", decision, err)
	}
	// 5. 主线程编辑冻结的已登记需求文档：没有需求修订待办时阻断，待办建立后放行。
	docPayload := `{"cwd":` + string(mustJSONString(root)) + `,"tool_name":"Write","tool_input":{"file_path":"` + filepath.ToSlash(filepath.Join(root, "requirements.md")) + `"}}`
	if decision, err := app.Hook(dependencies, []byte(docPayload)); err != nil || decision.PermissionDecision != "deny" {
		return fmt.Errorf("main-agent frozen registered-doc edit was not blocked: %#v %v", decision, err)
	}
	state.PendingAsks["requirement-change"] = workflow.PendingAsk{RequestID: "requirement-change", Control: workflow.ControlRequestRequirementChange}
	if _, err = store.Save(persistence.Transaction{ExpectedRevision: saved.Revision, ExpectedFingerprint: "fixture", CollectFingerprint: func() (string, error) { return "fixture", nil }, Content: state}); err != nil {
		return err
	}
	if decision, err := app.Hook(dependencies, []byte(docPayload)); err != nil || decision.PermissionDecision != "allow" {
		return fmt.Errorf("main-agent registered-doc edit under a requirement change was not allowed: %#v %v", decision, err)
	}
	// 6. 无活动 run 的普通仓库：主线程写代码 → 放行（不干扰普通项目）。普通仓库必须放在
	// 活动 run 仓库根之外，否则向上查找会命中 root 下的活动 run。
	plainRoot, err := os.MkdirTemp("", "formal-gates-plain-repo-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(plainRoot)
	plainPayload := `{"cwd":` + string(mustJSONString(plainRoot)) + `,"tool_name":"Write","tool_input":{"file_path":"` + filepath.ToSlash(filepath.Join(plainRoot, "main.go")) + `"}}`
	if decision, err := app.Hook(dependencies, []byte(plainPayload)); err != nil || decision.PermissionDecision != "allow" {
		return fmt.Errorf("write without an active run was blocked: %#v %v", decision, err)
	}
	// 7. cwd 仍在活动 run 仓库内，但目标明确位于仓库外：当前 run 的写墙不得扩张成
	// 全局文件锁，另一个目录/窗口的写入应放行。
	outsidePath := filepath.Join(plainRoot, "outside.go")
	outsidePayload := `{"cwd":` + string(mustJSONString(root)) + `,"tool_name":"Write","tool_input":{"file_path":` + string(mustJSONString(outsidePath)) + `}}`
	if decision, err := app.Hook(dependencies, []byte(outsidePayload)); err != nil || decision.PermissionDecision != "allow" {
		return fmt.Errorf("write outside the active run root was blocked: %#v %v", decision, err)
	}
	return nil
}

func mustJSONString(value string) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return data
}

func (report *PortableCanaryReport) collectChecks(result *installation.Result) func(string, error) {
	return func(name string, err error) {
		check := CanaryCheck{Name: name, Status: "PASS"}
		if err != nil {
			check.Status, check.Detail = "FAIL", err.Error()
			addFailure(result, name, check.Detail)
		}
		report.Checks = append(report.Checks, check)
	}
}
