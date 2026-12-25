package app

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
)

// Preparation inputs bind native tree entries and actual bytes of working changes.
// Declared untracked outputs are products, never replacements for tracked input.
func (f *Application) qaPreparationInput(s *workflow.State, p workflow.CheckParameters, request map[string]any) (string, error) {
	for _, operation := range p.QA.Preparation.Operations {
		if operation.Kind != qa.OperationArgv || len(operation.Argv) != 1 || operation.Stdin != "" {
			return "", nil
		}
		if !strings.ContainsAny(operation.Argv[0], `/\`) {
			return "", nil
		}
	}
	workspace := s.NativeResources[p.WorkspaceID]
	native := f.vcs.At(workspace.Path, workspace.Handle)
	entries, err := native.TreeEntries(p.SourceIdentity)
	if err != nil {
		return "", err
	}
	inputs := map[string]string{}
	for path, identity := range entries {
		if path != "." {
			inputs[path] = identity
		}
	}
	changes, err := native.WorkingChanges()
	if err != nil {
		return "", err
	}
	for _, path := range changes {
		_, tracked := entries[path]
		output := slices.ContainsFunc(p.QA.OutputArtifacts, func(name string) bool {
			return path == name || strings.HasPrefix(path, name+"/")
		})
		if !tracked && output {
			continue
		}
		identity, _, err := preparationPathIdentity(filepath.Join(workspace.Path, filepath.FromSlash(path)))
		if err != nil {
			return "", err
		}
		inputs[path] = identity
	}
	environment := map[string]string{}
	for _, entry := range os.Environ() {
		name, value, _ := strings.Cut(entry, "=")
		switch name {
		case "_", "SHLVL", "PWD", "OLDPWD", "CODEX_THREAD_ID", "CODEX_SESSION_ID":
			continue
		}
		environment[name] = value
	}
	for name, value := range request["environment"].(map[string]any) {
		if strings.HasPrefix(name, "FORMAL_GATES_QA_") || name == "TMPDIR" || name == "TMP" || name == "TEMP" {
			delete(environment, name)
			continue
		}
		environment[name], _ = value.(string)
	}
	tools := map[string]string{}
	for _, operation := range p.QA.Preparation.Operations {
		program := operation.Argv[0]
		path := program
		if !filepath.IsAbs(path) {
			path = filepath.Join(workspace.Path, p.QA.Directory, path)
		}
		identity, script, err := preparationPathIdentity(path)
		if err != nil {
			return "", err
		}
		if script {
			return "", nil
		}
		tools[program] = identity
	}
	step := *p.QA.Preparation
	step.ID = ""
	return controlDigest(struct {
		Inputs, Tools map[string]string
		Environment   string
		Step          qa.SharedStep
	}{inputs, tools, controlDigest(environment), step}), nil
}

func preparationPathIdentity(path string) (identity string, script bool, err error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return "missing", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if info.IsDir() {
		return "directory", false, nil
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return "", false, err
	}
	return controlDigest(struct {
		Mode fs.FileMode
		Body []byte
	}{info.Mode(), body}), len(body) >= 2 && body[0] == '#' && body[1] == '!', nil
}

func preparationArtifacts(p *workflow.QACheckParameters) (map[string]string, error) {
	if p.Preparation.Independent || p.PreparationOrdinal != len(p.Preparation.Operations)-1 {
		return nil, nil
	}
	artifacts := map[string]string{}
	for _, name := range p.Preparation.Artifacts {
		root := filepath.Join(p.WorkspaceRoot, filepath.FromSlash(name))
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			key, err := filepath.Rel(p.WorkspaceRoot, path)
			if err != nil {
				return err
			}
			artifacts[filepath.ToSlash(key)], _, err = preparationPathIdentity(path)
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("准备结束后，相对候选源目录没有找到 artifacts 登记的 %s：%w", name, err)
		}
	}
	return artifacts, nil
}

func preparationCaseIntent(s *workflow.State, p workflow.CheckParameters, ordinal int) (workflow.HostActionIntent, bool, error) {
	qa := *p.QA
	qa.PreparationOrdinal = ordinal
	p.QA = &qa
	for _, intent := range s.CommonPreparationIntents(p) {
		var issued workflow.CheckParameters
		if err := decodeNativeParams(intent, &issued); err != nil {
			return workflow.HostActionIntent{}, false, err
		}
		if issued.Binding == p.Binding && issued.QA.CaseID == p.QA.CaseID && issued.QA.Source == p.QA.Source {
			return intent, true, nil
		}
	}
	return workflow.HostActionIntent{}, false, nil
}

// reusePreparation observes the original admitted job and preserves all of its
// execution identities. A preparing or unknown original job never grants a launch.
func (f *Application) reusePreparation(s *workflow.State, intent workflow.HostActionIntent, p workflow.CheckParameters, input string) (nativeResult, bool, bool, error) {
	prefixSource := ""
	if input != "" && p.QA.PreparationOrdinal > 0 {
		prefix, found, err := preparationCaseIntent(s, p, 0)
		if err != nil || !found {
			return nativeResult{}, false, false, err
		}
		receipt, recorded := s.HostActionReceipts[prefix.ActionID]
		if !recorded {
			return nativeResult{}, false, true, nil
		}
		var evidence workflow.CheckEvidence
		if err := decodeReceiptEvidence(receipt, &evidence); err != nil {
			return nativeResult{}, false, false, err
		}
		prefixSource = evidence.PreparationSourceAction
		if prefixSource == "" {
			return nativeResult{}, false, false, nil
		}
	}
	for _, original := range s.CommonPreparationIntents(p) {
		if original.ActionID == intent.ActionID {
			continue
		}
		directory := f.checkDirectory(original.ActionID)
		var request map[string]any
		if err := readCheckDocument(filepath.Join(directory, "request.json"), &request); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return nativeResult{}, false, false, err
		}
		if input != "" && request["qaPreparationInput"] != input {
			continue
		}
		receipt, recorded := s.HostActionReceipts[original.ActionID]
		if !recorded {
			return nativeResult{}, false, true, nil
		}
		if input == "" {
			continue
		}
		var prior workflow.CheckEvidence
		if err := decodeReceiptEvidence(receipt, &prior); err != nil {
			return nativeResult{}, false, false, err
		}
		if !prior.Succeeded() || prior.PreparationSourceAction != "" || prior.PreparationInput != input {
			continue
		}
		var originalParams workflow.CheckParameters
		if err := decodeNativeParams(original, &originalParams); err != nil {
			return nativeResult{}, false, false, err
		}
		if prefixSource != "" {
			prefix, found, err := preparationCaseIntent(s, originalParams, 0)
			if err != nil {
				return nativeResult{}, false, false, err
			}
			if !found || prefix.ActionID != prefixSource {
				continue
			}
		}
		last := len(p.QA.Preparation.Operations) - 1
		final, found, err := preparationCaseIntent(s, originalParams, last)
		if err != nil {
			return nativeResult{}, false, false, err
		}
		if !found {
			continue
		}
		finalReceipt, recorded := s.HostActionReceipts[final.ActionID]
		if !recorded {
			return nativeResult{}, false, true, nil
		}
		var complete workflow.CheckEvidence
		if err := decodeReceiptEvidence(finalReceipt, &complete); err != nil {
			return nativeResult{}, false, false, err
		}
		if finalReceipt.Status != workflow.HostActionStatusExecuted || !complete.Succeeded() || complete.PreparationSourceAction != "" || complete.PreparationInput != input {
			continue
		}
		qa := *p.QA
		qa.PreparationOrdinal = last
		artifacts, err := preparationArtifacts(&qa)
		if err != nil || controlDigest(artifacts) != controlDigest(complete.PreparationArtifacts) {
			continue
		}
		invoked := false
		observed, done, err := f.checkEvidence(s, final, false, &invoked)
		if err != nil || !done {
			return nativeResult{}, false, true, err
		}
		if observed.Check == nil || controlDigest(*observed.Check) != controlDigest(complete) {
			return nativeResult{}, false, false, fmt.Errorf("shared preparation final evidence differs")
		}
		if final.ActionID == original.ActionID {
			prior.PreparationSourceAction = original.ActionID
			return nativeResult{Check: &prior}, true, true, nil
		}
		observed, done, err = f.checkEvidence(s, original, false, &invoked)
		if err != nil || !done {
			return nativeResult{}, false, true, err
		}
		if observed.Check == nil || controlDigest(*observed.Check) != controlDigest(prior) {
			return nativeResult{}, false, false, fmt.Errorf("shared preparation original evidence differs")
		}
		prior.PreparationSourceAction = original.ActionID
		return nativeResult{Check: &prior}, true, true, nil
	}
	return nativeResult{}, false, false, nil
}
