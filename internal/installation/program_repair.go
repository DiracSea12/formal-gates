package installation

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/vcs"
)

// InstalledWorkflowProgram resolves the program to launch after publication.
// The launched program must acquire run admission in its own invocation.
func InstalledWorkflowProgram(root, recordID, registryPath string) (EngineAdmission, error) {
	return resolveEngineAdmissionBinding(root, "", recordID, false, "", registryPath)
}

// InstallCompletedRepair builds the promoted candidate in an isolated native
// workspace. The ordinary installer owns compatibility, rollback and rebinding.
// Its authority is the selected frozen repair intake, not a caller's boolean.
func InstallCompletedRepair(ctx context.Context, root string, run app.Run) (*app.RepairBinding, error) {
	binding, err := app.RepairForRun(root, run)
	if err != nil || binding == nil {
		return binding, err
	}
	if run.Status != "COMPLETE" || len(run.NotGuaranteed) != 0 || run.PromotedSnapshot == "" {
		return nil, fmt.Errorf("repair installation requires a guaranteed completed promoted candidate")
	}
	if err := app.ValidateRepairConfiguration(root, run); err != nil {
		return nil, err
	}
	unlock, err := coordination.AcquirePathWaiting(filepath.Join(root, ".gates", "tmp", "repair-install", run.RunID+".lock"), "program repair installation")
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := resumeInstallPublication(binding.Admission.RegistryPath); err != nil {
		return nil, err
	}
	doc, err := LoadRegistry(binding.Admission.RegistryPath)
	if err != nil {
		return nil, err
	}
	var record RegistryRecord
	for _, item := range doc.Records {
		if item.ID == binding.Admission.InstalledTargetIdentity {
			record = item
			break
		}
	}
	if record.ID == "" {
		return nil, fmt.Errorf("repair installation target no longer exists")
	}
	// The transaction's registry is also the recovery fact if the process ended
	// after installation but before returning to the original run.
	if record.VCSIdentity == "git:"+run.PromotedSnapshot && record.Generation > binding.Admission.Generation {
		admission, err := ResolveEngineAdmissionForRun(binding.Root, record.ID, binding.Admission.RegistryPath)
		if err != nil {
			return nil, err
		}
		if err := admission.VerifyPackage(); err != nil {
			return nil, err
		}
		return binding, app.RetireRepairWorkspace(root, run.RunID)
	}
	if record.Target != binding.Admission.Target || record.Generation != binding.Admission.Generation || record.Token != binding.Admission.Token {
		return nil, fmt.Errorf("repair installation authority changed; select a current repair intake")
	}
	provider := vcs.New(root, nil)
	if _, err := provider.Resolve(); err != nil {
		return nil, err
	}
	if err := provider.Pin("refs/formal-gates/repairs/"+run.RunID, run.PromotedSnapshot); err != nil {
		return nil, err
	}
	workspace := filepath.Join(root, ".gates", "tmp", "repair-install", run.RunID)
	if err := provider.AddWorktree(workspace, run.PromotedSnapshot); err != nil {
		return nil, err
	}
	defer provider.RemoveWorktree(workspace)
	binary := filepath.Join(workspace, "bin", NativeBinaryName())
	if err := os.MkdirAll(filepath.Dir(binary), 0700); err != nil {
		return nil, err
	}
	command := exec.CommandContext(ctx, "go", "build", "-o", binary, "./cmd/formal-gates")
	command.Dir = workspace
	if output, err := command.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("repair candidate build: %s: %w", strings.TrimSpace(string(output)), err)
	}
	options := InstallOptions{Context: ctx, Source: workspace, Host: record.Host, Scope: record.Scope, Project: record.ProjectRoot, RegistryPath: binding.Admission.RegistryPath, Force: true, UpgradeRuns: true, SkipHooks: record.SkipHooks}
	options.ConfirmUpgrade = func(candidate InstallUpgradeCandidate) error {
		runs := candidate.Runs
		for _, affected := range runs {
			if !vcs.SamePath(affected.Root, binding.Root) {
				return fmt.Errorf("repair upgrade also affects %s: %s; select its upgrade explicitly", affected.Root, affected.RunID)
			}
			if affected.RunID != binding.RunID {
				body, err := os.ReadFile(filepath.Join(affected.Root, app.EngineNamespace, affected.RunID, "request.json"))
				if err != nil {
					return err
				}
				var request app.StartRequest
				if err := json.Unmarshal(body, &request); err != nil {
					return err
				}
				if request.MasterRunID != binding.RunID {
					return fmt.Errorf("repair upgrade also affects unrelated run %s; select its upgrade explicitly", affected.RunID)
				}
			}
		}
		return nil
	}
	if _, err := Install(options); err != nil {
		return nil, err
	}
	return binding, app.RetireRepairWorkspace(root, run.RunID)
}
