package installation

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"formal-gates/internal/engine/vcs"
)

type preparedHostConfig struct {
	Files []hostConfigFile
}

type hostConfigFile struct {
	Before outerFileSnapshot
	After  string `json:",omitempty"`
}

type stagedHostConfigFile struct {
	before outerFileSnapshot
	local  string
}

// prepareHostConfig runs the native editors on private copies. A path shared
// by hooks and control uses one copy, so each editor sees the other's edits.
func (p *preparedInstall) prepareHostConfig(target installTarget, snapshot outerTargetSnapshot, private, rule string) error {
	var config preparedHostConfig
	var staged []stagedHostConfigFile
	stage := func(before outerFileSnapshot, local string) (string, error) {
		if before.Path == "" {
			return "", nil
		}
		for _, file := range staged {
			if vcs.SamePath(file.before.Path, before.Path) {
				return file.local, nil
			}
		}
		if before.Existed {
			mode := os.FileMode(before.Mode)
			if before.Kind == "symlink" {
				info, err := os.Stat(before.Backup)
				if os.IsNotExist(err) {
					info, err = os.Stat(before.Path)
					if err == nil {
						err = copyFile(before.Path, before.Backup, info.Mode().Perm())
					}
				}
				if err != nil {
					return "", err
				}
				mode = info.Mode().Perm()
			}
			if err := copyFile(before.Backup, local, mode); err != nil {
				return "", err
			}
		}
		staged = append(staged, stagedHostConfigFile{before, local})
		return local, nil
	}
	hookPath := filepath.Join(private, "hook")
	if snapshot.HookState.Path != "" {
		adapter, err := platformAdapterFor(target.host)
		if err != nil {
			return err
		}
		// Publish the captured pre-install state before the settings it describes.
		if _, err := stage(snapshot.HookState, adapter.hookStatePath(hookPath)); err != nil {
			return err
		}
	}
	hookPath, err := stage(snapshot.Hook, hookPath)
	if err != nil {
		return err
	}
	p.HookChanged, err = configureHookConfig(target, hookPath)
	if err != nil {
		return err
	}
	p.ControlChanged = false
	for i, before := range snapshot.Controls {
		controlPath, err := stage(before, filepath.Join(private, fmt.Sprintf("control-%d", i)))
		if err != nil {
			return err
		}
		changed, err := configureControlFile(target, before.Path, controlPath, false)
		if err != nil {
			return err
		}
		p.ControlChanged = p.ControlChanged || changed
	}
	rulePath, err := stage(snapshot.Rule, filepath.Join(private, "rule"))
	if err != nil {
		return err
	}
	if rulePath != "" {
		p.RuleChanged, err = manageManagedRuleFile(rulePath, rule)
		if err != nil {
			return fmt.Errorf("managed rule configuration %s: %w", snapshot.Rule.Path, err)
		}
	}
	for _, file := range staged {
		prepared := hostConfigFile{Before: file.before}
		if body, err := os.ReadFile(file.local); err == nil {
			changed, err := differsFromFileSnapshot(file.before, body)
			if err != nil {
				return err
			}
			if changed {
				prepared.After = file.local
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		config.Files = append(config.Files, prepared)
	}
	p.HostConfig = &config
	return nil
}

func differsFromFileSnapshot(before outerFileSnapshot, body []byte) (bool, error) {
	if !before.Existed {
		return true, nil
	}
	original, err := os.ReadFile(before.Backup)
	return !bytes.Equal(original, body), err
}

func (j *outerInstallJournal) reconcileHostConfig(path string) error {
	plan := j.PreparedInstall
	snapshot := j.Targets[0]
	snapshot.Controls = slices.Clone(snapshot.Controls)
	previous := plan.HostConfig.Files
	var changed []int
	applied := map[string]hostConfigFile{}
	for i, file := range previous {
		before, after, err := matchInstallFile(file.Before, file.After)
		if err != nil {
			return err
		}
		if !before && !after {
			changed = append(changed, i)
		} else if after {
			applied[file.Before.Path] = file
		}
	}
	if len(changed) == 0 {
		return nil
	}
	// Prepare into an unused private directory. A crash before the journal
	// switch leaves the original before-images and payloads readable.
	private, err := os.MkdirTemp(j.TransactionRoot, "host-")
	if err != nil {
		return err
	}
	inputs := slices.Clone(previous)
	if file, ok := applied[snapshot.HookStatePath]; ok {
		// A partial publication already captured the original hook flags.
		// Seed the same state into a replay of the shared configuration file.
		info, err := os.Stat(file.After)
		if err != nil {
			return err
		}
		file.Before.Existed, file.Before.Backup, file.Before.Mode = true, file.After, uint32(info.Mode().Perm())
		inputIndex := slices.IndexFunc(inputs, func(input hostConfigFile) bool { return input.Before.Path == file.Before.Path })
		inputs[inputIndex] = file
	}
	for _, i := range changed {
		file, err := snapshotOuterFile(inputs[i].Before.Path, filepath.Join(private, fmt.Sprintf("%d.before", i)))
		if err != nil {
			return err
		}
		inputs[i].Before = file
	}
	for _, dest := range snapshot.configSnapshots() {
		for _, file := range inputs {
			if dest.Path != "" && vcs.SamePath(dest.Path, file.Before.Path) {
				*dest = file.Before
				break
			}
		}
	}
	recordIndex := slices.IndexFunc(plan.Registry.Records, func(record RegistryRecord) bool { return record.ID == plan.RecordID })
	if recordIndex < 0 {
		return fmt.Errorf("prepared installation registry target is missing")
	}
	record := &plan.Registry.Records[recordIndex]
	target := installTarget{host: record.Host, targetPath: record.Target, launcherPath: j.Binary.Path, hookLauncherPath: plan.HookLauncherPath, hookConfig: snapshot.HookPath, managedRulePath: snapshot.RulePath}
	rule, err := j.approvedHostRule()
	if err != nil {
		return err
	}
	refreshed := *plan
	if err := refreshed.prepareHostConfig(target, snapshot, private, rule); err != nil {
		return err
	}
	for i, file := range refreshed.HostConfig.Files {
		if published, ok := applied[file.Before.Path]; ok {
			refreshed.HostConfig.Files[i] = published
		}
	}
	refreshed.HookChanged = refreshed.HookChanged || plan.HookChanged
	refreshed.ControlChanged = refreshed.ControlChanged || plan.ControlChanged
	refreshed.RuleChanged = refreshed.RuleChanged || plan.RuleChanged
	if len(snapshot.Controls) != 0 {
		refreshed.Registry.Records = slices.Clone(plan.Registry.Records)
		updated := &refreshed.Registry.Records[recordIndex]
		updated.ControlConfigs = make(map[string]bool, len(snapshot.Controls))
		maps.Copy(updated.ControlConfigs, record.ControlConfigs)
		for _, i := range changed {
			before, current := previous[i].Before, inputs[i].Before
			if before.Existed == current.Existed {
				continue
			}
			for _, control := range snapshot.Controls {
				if vcs.SamePath(current.Path, control.Path) {
					updated.ControlConfigs[control.Path] = !current.Existed
				}
			}
		}
	}
	journal := *j
	journal.PreparedInstall = &refreshed
	if err := persistOuterJournal(path, journal); err != nil {
		return err
	}
	*plan = refreshed
	return nil
}

func (j *outerInstallJournal) publishPreparedHostFiles(path string) error {
	plan := j.PreparedInstall
	if plan.HostConfig != nil {
		if err := j.reconcileHostConfig(path); err != nil {
			return err
		}
		if err := installFault("hook"); err != nil {
			return err
		}
		if j.Targets[0].RulePath != "" {
			if err := installFault("managed-rule"); err != nil {
				return err
			}
		}
	}
	if err := publishInstallFiles(*j, 0, plan.HostFiles); err != nil {
		return err
	}
	if plan.HostConfig == nil {
		return nil
	}
	if err := publishHostConfig(plan.HostConfig.Files); err != nil {
		var changed installPublicationConflict
		if !errors.As(err, &changed) {
			return err
		}
		if err := j.reconcileHostConfig(path); err != nil {
			return err
		}
		return publishHostConfig(plan.HostConfig.Files)
	}
	return nil
}

func publishHostConfig(files []hostConfigFile) error {
	for _, file := range files {
		if file.After != "" {
			if err := publishInstallFile(file.Before, file.After); err != nil {
				return err
			}
		}
	}
	return nil
}

func (j *outerInstallJournal) approvedHostRule() (string, error) {
	// The installed tree was bound to the approved candidate before any
	// external configuration is published.
	path := filepath.Join(j.Targets[0].TargetPath, managedRuleSourceRelativePath)
	body, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(body))
	for _, entry := range j.PreparedInstall.Manifest {
		if entry.Path == managedRuleSourceRelativePath && entry.Size == int64(len(body)) && entry.SHA256 == digest {
			return extractManagedRule(string(body))
		}
	}
	return "", installPublicationConflict{path}
}

func (target *outerTargetSnapshot) configSnapshots() []*outerFileSnapshot {
	files := []*outerFileSnapshot{&target.Hook, &target.HookState, &target.Rule}
	if target.Control != nil {
		files = append(files, target.Control)
	}
	for i := range target.Controls {
		files = append(files, &target.Controls[i])
	}
	return files
}

func (j *outerInstallJournal) restorePreparedHostConfig() error {
	config := j.PreparedInstall.HostConfig
	if config == nil {
		return nil
	}
	var result error
	for _, file := range config.Files {
		if file.After == "" {
			continue
		}
		_, applied, err := matchInstallFile(file.Before, file.After)
		if applied {
			err = restoreOuterFile(file.Before)
		}
		if err != nil {
			result = errors.Join(result, fmt.Errorf("restore configuration %s: %w", file.Before.Path, err))
		}
	}
	return result
}
