package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/settings"
)

// finishRepair uses the frozen requirement and the installation transaction.
// The response owner supplies continuation through the installed program.
func (f *Application) finishRepair(ctx context.Context, run Run, checkShell func() error, resume func(*RepairBinding) error) error {
	if run.MasterRunID != "" {
		return nil
	}
	binding, err := RepairForRun(f.root, run)
	if err != nil || binding == nil {
		return err
	}
	if err := checkShell(); err != nil {
		return err
	}
	if run.Status == "ABORTED" {
		return RetireRepairWorkspace(f.root, run.RunID)
	}
	if f.dependencies.InstallCompletedRepair == nil {
		return fmt.Errorf("program repair installation is unavailable; original run %s remains pending", binding.RunID)
	}
	binding, err = f.dependencies.InstallCompletedRepair(ctx, f.root, run)
	if err != nil {
		return err
	}
	if binding == nil {
		return fmt.Errorf("program repair installation returned no original run binding")
	}
	if resume == nil {
		return fmt.Errorf("WORKFLOW_CONTINUATION_REQUIRED: installed program repair must resume original run %s through its receiver", binding.RunID)
	}
	return resume(binding)
}

func (dependencies Dependencies) startRepairRun(options StartOptions) (*Application, Run, error) {
	if strings.TrimSpace(options.Root) == "" {
		return nil, Run{}, fmt.Errorf("engine start: root is required")
	}
	root, err := filepath.Abs(options.Root)
	if err != nil {
		return nil, Run{}, err
	}
	if !validRunID(options.Request.RunID) {
		return nil, Run{}, fmt.Errorf("repair run identity is required")
	}
	unlock, err := coordination.AcquirePathWaiting(RepairWorkspace(root, options.Request.RunID)+".lock", "program repair startup")
	if err != nil {
		return nil, Run{}, err
	}
	defer unlock()
	if established, err := runDirectoryEstablished(filepath.Join(root, EngineNamespace, options.Request.RunID)); err != nil {
		return nil, Run{}, err
	} else if established {
		return nil, Run{}, fmt.Errorf("engine start: run %q already exists", options.Request.RunID)
	}
	native, err := vcs.Select(root, options.Request.VCS, dependencies.vcsRunner(root))
	if err != nil {
		return nil, Run{}, err
	}
	if native != "git" {
		return nil, Run{}, fmt.Errorf("program self-repair requires the formal-gates Git source repository")
	}
	provider := dependencies.nativeVCSProvider(root, native)
	base, err := provider.Resolve()
	if err != nil {
		return nil, Run{}, err
	}
	if options.Request.BaseSnapshot != "" {
		base, err = provider.BindIdentity(options.Request.BaseSnapshot)
		if err != nil {
			return nil, Run{}, err
		}
	}
	workspace := RepairWorkspace(root, options.Request.RunID)
	if err := provider.AddWorktree(workspace, base); err != nil {
		return nil, Run{}, err
	}
	options.Request.BaseSnapshot = base
	f, run, err := dependencies.startRun(options, nil, workspace)
	if err != nil {
		if established, _ := runDirectoryEstablished(filepath.Join(root, EngineNamespace, options.Request.RunID)); !established {
			if cleanupErr := provider.RemoveWorktree(workspace); cleanupErr != nil {
				return nil, Run{}, fmt.Errorf("%w; repair workspace cleanup: %v", err, cleanupErr)
			}
		}
	}
	return f, run, err
}

func RepairWorkspace(root, runID string) string {
	return filepath.Join(root, ".gates", "tmp", "repair-workspaces", runID)
}

func RetireRepairWorkspace(root, runID string) error {
	workspace := RepairWorkspace(root, runID)
	provider := vcs.NewNative(root, "git", nil)
	exists, err := provider.WorkspaceExists(workspace, vcs.WorkspaceHandle{})
	if err != nil || !exists {
		return err
	}
	return provider.RemoveWorktree(workspace)
}

// RepairBinding is frozen with the original requirements, including the exact
// installation authority that the user selects for repair and resumption.
type RepairBinding struct {
	Root      string    `json:"root"`
	RunID     string    `json:"runId"`
	Admission Admission `json:"admission"`
}

func OriginalRepairBinding(root, runID string) (RepairBinding, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return RepairBinding{}, err
	}
	if !validRunID(runID) {
		return RepairBinding{}, fmt.Errorf("repair requires an original run")
	}
	admission, err := UnfinishedRunAdmission(root, runID)
	if err != nil {
		return RepairBinding{}, err
	}
	if admission == nil {
		return RepairBinding{}, fmt.Errorf("repair requires an unfinished original run")
	}
	return RepairBinding{Root: root, RunID: runID, Admission: *admission}, nil
}

func RepairRequirementBinding(content string) (*RepairBinding, error) {
	const prefix = "<!-- formal-gates-repair "
	start := strings.Index(content, prefix)
	if start < 0 {
		return nil, nil
	}
	line, _, _ := strings.Cut(content[start+len(prefix):], "\n")
	data, ok := strings.CutSuffix(strings.TrimSpace(line), " -->")
	if !ok {
		return nil, fmt.Errorf("invalid repair requirement binding")
	}
	var binding RepairBinding
	if err := json.Unmarshal([]byte(data), &binding); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(binding.Root) || !validRunID(binding.RunID) {
		return nil, fmt.Errorf("invalid original repair run")
	}
	return &binding, nil
}

// RepairForRun reads only the requirement version bound by this run. Editing
// the archive cannot redirect installation or retroactively narrow a review.
func RepairForRun(root string, run Run) (*RepairBinding, error) {
	if run.IntakeReceipt == nil {
		return nil, nil
	}
	receipt := run.IntakeReceipt.Confirmation
	if run.IntakeConfirmationReceipt != nil {
		receipt = *run.IntakeConfirmationReceipt
	}
	if !strings.HasPrefix(receipt.RequirementSource, ".gates/tmp/repair-requirements/") {
		return nil, nil
	}
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(receipt.RequirementSource)))
	if err != nil {
		return nil, err
	}
	if RequirementContentRevision(data) != receipt.RequirementRevision {
		return nil, fmt.Errorf("repair requirement differs from its frozen revision: %s", receipt.RequirementSource)
	}
	return RepairRequirementBinding(string(data))
}

func ValidateRepairConfiguration(root string, run Run) error {
	if run.IntakeReceipt == nil {
		return fmt.Errorf("repair intake receipt is missing")
	}
	data, err := os.ReadFile(filepath.Join(root, run.IntakeReceipt.Confirmation.RequirementSource))
	if err != nil {
		return err
	}
	return validateRepairConfiguration(string(data), run.Configuration.Configuration)
}

func validateRepairConfiguration(content string, configuration settings.Configuration) error {
	binding, err := RepairRequirementBinding(content)
	if err != nil || binding == nil {
		return err
	}
	for _, node := range []string{"development", "gate", "repair"} {
		if !configuration.FlowNodeRuns(node) {
			return fmt.Errorf("program repair requires enabled %s", node)
		}
	}
	for _, gate := range []string{"complexity-gate", "implementation-quality-gate"} {
		if configuration.Gates != nil && !slices.Contains(*configuration.Gates, gate) {
			return fmt.Errorf("program repair requires independent %s", gate)
		}
	}
	return nil
}
