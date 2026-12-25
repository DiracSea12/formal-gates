package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/installation"
	"os/exec"
	"strconv"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/harness"
)

func receiveRepairedWorkflow(ctx context.Context, streams IO, f *app.Application, binding *app.RepairBinding, result app.AdvanceResult) (bool, error) {
	if !streams.consumerResponse.receive() {
		return false, fmt.Errorf("WORKFLOW_CONTINUATION_REQUIRED: installed repair for original run %s awaits its next response receiver", binding.RunID)
	}
	original, err := workflowConsumptionWithReplies(streams, f, result)
	if err != nil {
		return true, err
	}
	resumed, err := resumeInstalledWorkflow(ctx, streams, installedWorkflow{
		root: binding.Root, runID: binding.RunID, record: binding.Admission.InstalledTargetIdentity, registry: binding.Admission.RegistryPath,
	})
	if resumed.Run.RunID == "" {
		if err == nil {
			err = fmt.Errorf("installed repair returned no original run continuation")
		}
		resumed = original
	} else {
		if resumed.Children == nil {
			resumed.Children = map[string]workflowConsumption{}
		}
		resumed.Children[original.Run.RunID] = original
	}
	err = workflowOperationError(&resumed, err)
	streams.consumerResponse.deliver(resumed, err)
	return true, err
}

type installedWorkflow struct {
	root, runID, binary string
	record, registry    string
	generation          uint64
	observeOnly         bool
}

const installedGenerationFlag = "--installation-generation"

func (run *installedWorkflow) resolveProgram() error {
	if run.binary != "" {
		return nil
	}
	program, err := installation.InstalledWorkflowProgram(run.root, run.record, run.registry)
	if err == nil {
		run.binary = program.LauncherPath
	}
	return err
}

func resumeInstalledWorkflow(ctx context.Context, streams IO, run installedWorkflow) (workflowConsumption, error) {
	if err := run.resolveProgram(); err != nil {
		return workflowConsumption{}, err
	}
	if streams.installedResume != nil {
		return streams.installedResume(ctx, run)
	}
	args := []string{"workflow", "drive", "--root", run.root, "--run-id", run.runID, "--machine"}
	if run.generation != 0 {
		args = append(args, installedGenerationFlag, strconv.FormatUint(run.generation, 10))
	}
	if run.observeOnly {
		args = append(args, "--single-step")
	}
	command := exec.CommandContext(ctx, run.binary, args...)
	command.Stderr = streams.Stderr
	body, err := command.Output()
	if ctx.Err() != nil {
		return workflowConsumption{}, ctx.Err()
	}
	if err != nil {
		err = fmt.Errorf("installed workflow continuation: %w", err)
	}
	var result workflowConsumption
	var decodeErr error
	if run.observeOnly {
		decodeErr = json.Unmarshal(body, &result.Run)
		result = workflowConsumptionFrom(app.AdvanceResult{Run: result.Run})
	} else {
		decodeErr = json.Unmarshal(body, &result)
	}
	return result, errors.Join(err, decodeErr)
}

// The repair command accepts source locations, never a rewritten task brief.
// Selection and startup consume the ordinary published intake.
func runWorkflowRepair(args []string, streams IO) (int, error) {
	flags := newFlagSet("workflow repair", streams)
	root, pkg := rootFlags(flags)
	original := flags.String("run-id", "", "original blocked run to repair and resume")
	previous := flags.String("previous", "", "original archived repair requirement being revised")
	var sources stringListFlag
	flags.Var(&sources, "source", "original source path#entry; entry 0 archives the entire document; repeatable")
	if code, err, done := parseFlagSet(flags, args, streams.Stdout); done {
		return code, err
	}
	if flags.NArg() != 0 {
		return 1, fmt.Errorf("repair does not accept positional arguments")
	}
	var selected []app.RepairSource
	for _, source := range sources {
		index := strings.LastIndex(source, "#")
		if index <= 0 {
			return 1, fmt.Errorf("repair source requires path#entry")
		}
		entry, err := strconv.Atoi(source[index+1:])
		if err != nil || entry < 0 {
			return 1, fmt.Errorf("repair source entry must be nonnegative")
		}
		selected = append(selected, app.RepairSource{Path: source[:index], Entry: entry})
	}
	preview, err := app.PrepareRepairRequirement(*root, *original, selected, *previous)
	if err != nil {
		return 1, err
	}
	path, position, reused, err := publishIntakePreview(*root, "", &preview)
	if err != nil {
		return 1, err
	}
	if reused {
		return printRepeatedIntakePreview(streams, *root, path, preview, position)
	}
	return printInitialIntakePreview(streams, *root, path, preview, position, true, *pkg)
}

func (call *toolCall) repairCommand(raw json.RawMessage, packageRoot string) (confirmationCommand, error) {
	var input struct {
		Root     string             `json:"root"`
		RunID    string             `json:"runId"`
		Sources  []app.RepairSource `json:"sources"`
		Previous string             `json:"previous"`
	}
	if err := harness.StrictDecode(raw, &input); err != nil {
		return confirmationCommand{}, err
	}
	root, err := call.root(input.Root)
	if err != nil {
		return confirmationCommand{}, err
	}
	args := []string{"--root", root, "--run-id", input.RunID}
	if packageRoot != "" {
		args = append(args, "--package-root", packageRoot)
	}
	if input.Previous != "" {
		args = append(args, "--previous", input.Previous)
	}
	for _, source := range input.Sources {
		args = append(args, "--source", fmt.Sprintf("%s#%d", source.Path, source.Entry))
	}
	return confirmationCommand{args, runWorkflowRepair}, nil
}
