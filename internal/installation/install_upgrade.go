package installation

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/app"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/vcs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

func installRunRefusal(runs []app.InstallationRun) error {
	var paths []string
	for _, run := range runs {
		paths = append(paths, run.RunID+": "+run.Path)
	}
	return fmt.Errorf("INSTALL_ACTIVE_RUN: 未结束的 run 仍绑定本次安装：\n%s\n重新安装会更换程序包和安装凭据，使这些 run 无法继续；--force 不会绕过此保护。项目修改可通过原 run 的返修或需求变更；插件修复请请求 --upgrade-runs，在对话或真实终端确认兼容升级，或由用户明确取消并完成收尾后再安装", strings.Join(paths, "\n"))
}

func checkInstallRuns(options InstallOptions, target installTarget, registry string) error {
	runs, err := collectInstallRuns(options, target, false, registry)
	if err != nil {
		return err
	}
	if len(runs) > 0 {
		return installRunRefusal(runs)
	}
	return nil
}

func prepareInstallRuns(options InstallOptions, target installTarget, replaceLauncher bool, registry string, source PackageReceiptReport) (*InstallUpgradeCandidate, error) {
	runs, err := collectInstallRuns(options, target, replaceLauncher, registry)
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 && options.OriginalUpgrade == nil {
		return nil, nil
	}
	if !options.UpgradeRuns {
		return nil, installRunRefusal(runs)
	}
	for _, run := range runs {
		command := exec.Command(filepath.Join(source.Root, "bin", NativeBinaryName()), "install", "check-run", run.Root, run.RunID)
		if output, err := command.CombinedOutput(); err != nil {
			reason := strings.TrimSpace(string(output))
			if strings.HasPrefix(reason, persistence.UnsupportedRunVersionCode+":") {
				return nil, fmt.Errorf("INSTALL_UPGRADE_INCOMPATIBLE: %s: %s (%w); 保留当前安装，或由用户终止流程并完成收尾后安装", run.Path, reason, err)
			}
			return nil, fmt.Errorf("INSTALL_UPGRADE_CHECK_FAILED: %s: %s (%w)", run.Path, reason, err)
		}
	}
	candidate, err := installUpgradeCandidate(options, target, registry, source, runs)
	if err != nil {
		return nil, err
	}
	if options.ConfirmUpgrade == nil {
		return nil, &InstallUpgradeRequired{Candidate: candidate}
	}
	if err := options.ConfirmUpgrade(candidate); err != nil {
		return nil, err
	}
	return &candidate, nil
}

// InstallUpgradeCandidate is the exact installation operation awaiting a user decision.
// It is payload evidence; the registry and original runs retain authority.
type InstallUpgradeCandidate struct {
	Options        InstallOptions
	PackageDigest  string
	Targets        []string
	RegistryDigest string
	Runs           []app.InstallationRun
}

type InstallUpgradeRequired struct {
	Candidate InstallUpgradeCandidate
}

func (e *InstallUpgradeRequired) Error() string {
	return "INSTALL_UPGRADE_CONFIRMATION_REQUIRED: 请展示本次升级影响后，由用户在对话或原生窗口决定；未更改安装或 run"
}

func installUpgradeCandidate(options InstallOptions, target installTarget, registry string, source PackageReceiptReport, runs []app.InstallationRun) (InstallUpgradeCandidate, error) {
	options, err := installOperationOptions(options, registry, source.Root)
	if err != nil {
		return InstallUpgradeCandidate{}, err
	}
	data, err := os.ReadFile(registry)
	if err != nil {
		return InstallUpgradeCandidate{}, err
	}
	candidate := InstallUpgradeCandidate{Options: options, PackageDigest: source.Digest, RegistryDigest: fmt.Sprintf("%x", sha256.Sum256(data)), Runs: slices.Clone(runs), Targets: []string{target.targetPath}}
	slices.SortFunc(candidate.Runs, func(a, b app.InstallationRun) int {
		return strings.Compare(a.Root+"\x00"+a.RunID, b.Root+"\x00"+b.RunID)
	})
	return candidate, nil
}

func installOperationOptions(options InstallOptions, registry, source string) (InstallOptions, error) {
	options.ConfirmUpgrade = nil
	options.OriginalUpgrade = nil
	options.Context = nil
	options.Source = source
	options.RegistryPath = registry
	for _, path := range []*string{&options.Project, &options.ReleaseRoot, &options.BinaryTarget, &options.RegistryPath} {
		if *path != "" {
			absolute, err := filepath.Abs(*path)
			if err != nil {
				return InstallOptions{}, err
			}
			*path = absolute
		}
	}
	return options, nil
}

func (candidate InstallUpgradeCandidate) digest() (string, error) {
	data, err := json.Marshal(candidate)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// completedInstallUpgrade reuses the existing installation receipt when a
// launcher has already recovered the same confirmed publication.
func completedInstallUpgrade(candidate InstallUpgradeCandidate) (*InstallReport, error) {
	path := candidate.Options.RegistryPath
	report, records, err := currentInstallReport(path)
	if err != nil || report == nil {
		return nil, err
	}
	digest, err := candidate.digest()
	if err != nil {
		return nil, err
	}
	report.Targets = slices.DeleteFunc(report.Targets, func(item InstallTargetReport) bool {
		return item.UpgradeDigest != digest || !activeInstallGeneration(records, item.RegistryRecordID, item.RegistryEpoch) || !slices.ContainsFunc(candidate.Targets, func(target string) bool {
			return vcs.SamePath(target, item.TargetPath)
		})
	})
	if len(report.Targets) != len(candidate.Targets) || len(report.Targets) == 0 {
		return nil, nil
	}
	target := report.Targets[0]
	report.UpgradeDigest, report.RegistryEpoch = digest, target.RegistryEpoch
	report.PackageDigest, report.VCSIdentity = target.PackageDigest, target.VCSIdentity
	report.ReboundRuns = slices.DeleteFunc(report.ReboundRuns, func(run InstallReboundRun) bool {
		return run.Generation != target.RegistryEpoch || !activeInstallGeneration(records, run.RecordID, run.Generation) ||
			!slices.Contains(candidate.Runs, run.InstallationRun)
	})
	if len(report.ReboundRuns) != len(candidate.Runs) {
		return nil, nil
	}
	return report, nil
}

// CurrentInstallUpgrade reads the approved run references still covered by
// their installed record generations.
func CurrentInstallUpgrade(path, launcher string) (*InstallReport, error) {
	if path == "" {
		path = installRegistryPath(InstallOptions{})
	}
	if path == "" {
		return nil, nil
	}
	report, records, err := currentInstallReport(path)
	if err != nil || report == nil {
		return nil, err
	}
	records = slices.DeleteFunc(records, func(record RegistryRecord) bool {
		return !vcs.SamePath(record.LauncherPath, launcher)
	})
	report.ReboundRuns = activeReboundRuns(report.ReboundRuns, records)
	if len(report.ReboundRuns) == 0 {
		return nil, nil
	}
	return report, nil
}

func currentInstallReport(path string) (*InstallReport, []RegistryRecord, error) {
	report, err := readInstallReceipt(path)
	if err != nil || report == nil {
		return nil, nil, err
	}
	document, err := LoadRegistry(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return report, document.Records, nil
}

func readInstallReceipt(path string) (*InstallReport, error) {
	data, err := os.ReadFile(path + ".install.json")
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var report InstallReport
	if err := json.Unmarshal(data, &report); err != nil {
		return nil, err
	}
	if !vcs.SamePath(report.Registry, path) {
		return nil, nil
	}
	return &report, nil
}

func activeInstallGeneration(records []RegistryRecord, id string, generation uint64) bool {
	if id == "" || generation == 0 {
		return false
	}
	return slices.ContainsFunc(records, func(record RegistryRecord) bool {
		return strings.EqualFold(record.Status, "active") && record.ID == id && record.Generation == generation
	})
}

func activeReboundRuns(runs []InstallReboundRun, records []RegistryRecord) []InstallReboundRun {
	return slices.DeleteFunc(runs, func(run InstallReboundRun) bool {
		return !activeInstallGeneration(records, run.RecordID, run.Generation)
	})
}

// Match compares every displayed input again inside the original installation lock.
func (candidate InstallUpgradeCandidate) Match(current InstallUpgradeCandidate) error {
	original, err := json.Marshal(candidate)
	if err != nil {
		return err
	}
	next, err := json.Marshal(current)
	if err != nil {
		return err
	}
	if string(original) != string(next) {
		return fmt.Errorf("INSTALL_UPGRADE_CANDIDATE_CHANGED: 候选包、目标安装或受影响 run 已变化；未更改安装或 run，请重新请求升级")
	}
	return nil
}
