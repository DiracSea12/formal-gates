package cli

import (
	"context"
	"errors"
	"fmt"
	"formal-gates/internal/installation"
	"os"
	"os/exec"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

const workflowUserControlRequired = "USER_CONTROL_REQUIRED"

func saveInstallUpgrade(streams IO, candidate installation.InstallUpgradeCandidate) (int, error) {
	root := candidate.Options.Project
	if root == "" {
		var err error
		root, err = os.Getwd()
		if err != nil {
			return 1, err
		}
	}
	_, position, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, "", "installation"), candidate)
	if err != nil {
		return 1, err
	}
	return printPayloadValue(streams.Stdout, map[string]any{
		"root":          root,
		"boundary":      workflowUserControlRequired,
		"feedback":      workflowInstallUpgradeEffects(candidate),
		"packageDigest": candidate.PackageDigest,
		"targets":       candidate.Targets,
	}, "installationCandidate", position)
}

func workflowInstallUpgradeEffects(candidate installation.InstallUpgradeCandidate) string {
	var runs []string
	for _, run := range candidate.Runs {
		runs = append(runs, run.RunID+": "+run.Path)
	}
	return "兼容升级将替换 " + candidate.Options.Host + " 安装，并为以下未结束流程重新绑定安装凭据，保留任务和材料：\n" + strings.Join(runs, "\n")
}

func confirmInstallUpgrade(streams IO, root string, position int, conversation bool) (int, error) {
	path, selected, err := selectOriginalPayload(workflowPayloadDirectory(root, "", "installation"), position, streams.Stdout)
	if err != nil {
		return 1, err
	}
	if !selected {
		return 1, fmt.Errorf("select an original installation candidate")
	}
	var candidate installation.InstallUpgradeCandidate
	if err := readJSONFileInto(path, &candidate); err != nil {
		return 1, err
	}
	confirmation, err := confirmSavedFile(path, func(any) error {
		if conversation {
			return nil
		}
		if streams.nativeForm == nil {
			return fmt.Errorf("INSTALL_UPGRADE_CONFIRMATION_REQUIRED: 没有宿主原生确认通道；未更改安装或 run")
		}
		configured, err := app.StartConfiguration(root, "")
		if err != nil {
			return err
		}
		item := workflowConfirmationItem{
			source:  map[string]string{"root": root, "installation": path, "package": candidate.PackageDigest},
			problem: "当前安装需要兼容升级，仍有未结束的流程。",
			action:  "替换当前「" + candidate.Options.Host + "」安装并绑定原活动流程。",
			effects: workflowInstallUpgradeEffects(candidate),
		}
		if err := requireWorkflowConfirmation(streams, workflowInlineRun{}, configured.Values, []workflowConfirmationItem{item}); err != nil {
			return err
		}
		message, err := workflowConfirmationCard("确认兼容升级", fmt.Sprintf("替换插件安装，沿用 %d 个活动流程的任务和材料。", len(candidate.Runs)))
		if err != nil {
			return err
		}
		form := harness.ConfirmationForm(message)
		action, _, err := workflowConfirmationAnswer(&form, streams.nativeForm(&form))
		if err == nil && action != "accept" {
			err = errUserControlCancelled
		}
		return err
	})
	if err != nil {
		return 1, err
	}
	options := candidate.Options
	options.Context = streams.Context
	options.OriginalUpgrade = &candidate
	options.ConfirmUpgrade = func(current installation.InstallUpgradeCandidate) error {
		if err := candidate.Match(current); err != nil {
			return err
		}
		if err := confirmation(current); err != nil {
			return err
		}
		if streams.Context != nil {
			return streams.Context.Err()
		}
		return nil
	}
	if err := installation.RequireInstallLauncher(options); err != nil {
		return 1, err
	}
	report, err := installation.Install(options)
	if err != nil {
		return printValue(streams.Stdout, report, err)
	}
	return printInstallContinuation(streams, report, streams.servingExecutable)
}

func workflowExecutable() (string, os.FileInfo) {
	path, err := os.Executable()
	if err != nil {
		return "", nil
	}
	return path, workflowExecutableInfo(path)
}

func workflowExecutableInfo(path string) os.FileInfo {
	file, err := atomicfile.OpenRead(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	// File.Stat captures identity before the launcher path can be replaced.
	info, _ := file.Stat()
	return info
}

func sameWorkflowExecutable(executable os.FileInfo, launcher string) bool {
	if executable == nil {
		return false
	}
	current := workflowExecutableInfo(launcher)
	return current != nil && os.SameFile(executable, current)
}

func (streams IO) activateWorkflowInstallation(registryPath string) (string, error) {
	executable := streams.servingExecutable
	var launcher string
	if executable == nil {
		launcher, executable = workflowExecutable()
	} else {
		launcher, _ = os.Executable()
	}
	if err := installation.ActivateInstallation(registryPath); err != nil {
		return "", workflowInstallationError{err}
	}
	if launcher == "" || executable == nil || sameWorkflowExecutable(executable, launcher) {
		return "", nil
	}
	return launcher, nil
}

type workflowProgramHandoff struct{ launcher string }

func (*workflowProgramHandoff) Error() string {
	return "workflow command requires the installed successor"
}

func (streams IO) handoffWorkflowCommand(launcher, name string, args []string) (int, error) {
	if streams.servingExecutable != nil {
		return 1, &workflowProgramHandoff{launcher: launcher}
	}
	ctx := streams.Context
	if ctx == nil {
		ctx = context.Background()
	}
	command := exec.CommandContext(ctx, launcher, append([]string{"workflow", name}, args...)...)
	command.Stdin, command.Stdout, command.Stderr = streams.Stdin, streams.Stdout, streams.Stderr
	var exit *exec.ExitError
	if err := command.Run(); errors.As(err, &exit) {
		return exit.ExitCode(), nil
	} else if err != nil {
		return 1, err
	}
	return 0, nil
}

func printInstallContinuation(streams IO, report installation.InstallReport, executable os.FileInfo) (int, error) {
	byRun, err := continueInstallUpgrade(streams, report, executable, "")
	var continued []workflowConsumption
	var operations []workflow.ExecutionOperation
	var continuation *workflowNativeContinuation
	var continuationRoot string
	for _, run := range report.ReboundRuns {
		if value, ok := byRun[run.Root+"\x00"+run.RunID]; ok {
			continued = append(continued, value)
			operations = append(operations, value.Operations...)
			if value.NativeContinuation != nil {
				if continuationRoot == "" {
					continuationRoot = run.Root
				} else if continuationRoot != run.Root {
					continuation = &workflowNativeContinuation{ReturnToCaller: true}
				}
			}
		}
	}
	if continuation == nil && continuationRoot != "" {
		continuation = workflowNativeContinuationFor(streams, continuationRoot, operations, continued...)
	}
	if streams.hostFacts != nil {
		if err := errors.Join(err, printUpgradedRuns(streams, report, continued, operations, continuation)); err != nil {
			return 1, err
		}
		return 0, nil
	}
	code, printErr := printJSON(streams.Stdout, struct {
		installation.InstallReport
		Runs               map[string]workflowConsumption `json:"runs,omitempty"`
		Operations         []workflow.ExecutionOperation  `json:"operations,omitempty"`
		NativeContinuation *workflowNativeContinuation    `json:"nativeContinuation,omitempty"`
	}{report, byRun, operations, continuation})
	if err != nil {
		return 1, errors.Join(err, printErr)
	}
	return code, printErr
}

// printUpgradedRuns tells the conversation that confirmed an upgrade what was
// replaced and where each run that went on with it stands.
func printUpgradedRuns(streams IO, report installation.InstallReport, continued []workflowConsumption, operations []workflow.ExecutionOperation, continuation *workflowNativeContinuation) error {
	issued, err := workflowHostOperations(operations)
	if err != nil {
		return err
	}
	runs := map[string]workflowConsumption{}
	answered := map[string][]string{}
	for _, value := range continued {
		runs[value.Run.RunID], answered[value.Run.RunID] = value, value.childRuns()
	}
	told := workflowRunsConversation(runs)
	told.parts = append([]string{fmt.Sprintf("插件已升级，%d 个未结束的流程沿用原任务和材料。", len(report.ReboundRuns))}, told.parts...)
	*streams.hostFacts = workflowHostFacts{Runs: answered, Operations: issued, NativeContinuation: continuation, FeedbackDeliveries: told.deliveries, Answers: told.answers}
	fmt.Fprintln(streams.Stdout, told.text())
	return nil
}

// continueInstallUpgrade follows only the established runs named by the
// committed installation receipt and still bound to that exact generation.
func continueInstallUpgrade(streams IO, report installation.InstallReport, executable os.FileInfo, scope string) (map[string]workflowConsumption, error) {
	ctx := streams.Context
	if ctx == nil {
		ctx = context.Background()
	}
	continued := map[string]workflowConsumption{}
	var failures []error
	for _, run := range report.ReboundRuns {
		if scope != "" && !vcs.SamePath(run.Root, scope) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return continued, errors.Join(append(failures, err)...)
		}
		result, err := continueInstalledRun(ctx, streams, report.Registry, run, executable)
		if err != nil {
			failures = append(failures, fmt.Errorf("continue installed run %s in %s: %w", run.RunID, run.Root, err))
		}
		if result.Run.RunID != "" {
			continued[run.Root+"\x00"+run.RunID] = result
		}
	}
	return continued, errors.Join(failures...)
}

func continueInstalledRun(ctx context.Context, streams IO, registryPath string, run installation.InstallReboundRun, executable os.FileInfo) (workflowConsumption, error) {
	binding, err := app.UnfinishedRunAdmission(run.Root, run.RunID)
	if err != nil || binding == nil {
		return workflowConsumption{}, err
	}
	if !vcs.SamePath(binding.RegistryPath, registryPath) || binding.InstalledTargetIdentity != run.RecordID || binding.Generation != run.Generation {
		return workflowConsumption{}, nil
	}
	program, err := installation.InstalledWorkflowProgram(run.Root, binding.InstalledTargetIdentity, binding.RegistryPath)
	if err != nil {
		return workflowConsumption{}, err
	}
	if program.Generation != run.Generation {
		return workflowConsumption{}, nil
	}
	if !sameWorkflowExecutable(executable, program.LauncherPath) {
		if err := streams.retireOlderWorkflowConsumer(ctx, run.Root+"\x00"+run.RunID, run.Generation); err != nil {
			return workflowConsumption{}, err
		}
		return resumeInstalledWorkflow(ctx, streams, installedWorkflow{
			root: run.Root, runID: run.RunID, binary: program.LauncherPath,
			generation: run.Generation, observeOnly: streams.consumerObserveOnly,
		})
	}
	f, err := streams.Application.Open(run.Root, run.RunID)
	if err != nil {
		return workflowConsumption{}, err
	}
	return consumeInstalledRun(streams, f, run.Root, run.RunID)
}

func consumeInstalledRun(streams IO, f *app.Application, root, runID string) (workflowConsumption, error) {
	caller, _ := workflowCaller(streams)
	if streams.consumerObserveOnly || !f.OriginalController(caller) {
		ctx := streams.Context
		if ctx == nil {
			ctx = context.Background()
		}
		if err := streams.retireOlderWorkflowConsumer(ctx, f.Root()+"\x00"+runID, f.InstallationGeneration()); err != nil {
			return workflowConsumption{}, err
		}
		result, err := f.AdmitAndAdvance(ctx, app.Session{ObserveOnly: true, Caller: caller})
		return workflowReply(streams, f, result, err)
	}
	streams.consumerClaimOnly = true
	return consumeWorkflow(streams, f, root, runID)
}
