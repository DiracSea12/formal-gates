package worker

import (
	"encoding/json"
	"fmt"
	"slices"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
)

// TrialFact is the tool fact kind of one trial run.
const TrialFact = "trial"

// JobResult is the observable outcome of one owned job.
type JobResult struct {
	ExitCode int    `json:"exitCode"`
	Error    string `json:"error"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

// TrialRequest names a case by its number. Commands given by the reviewer run in
// place of the case's own.
type TrialRequest struct {
	Case     int            `json:"case"`
	Commands []qa.Operation `json:"commands,omitempty"`
}

// TrialStep is one command of a trial. A fresh step starts with the case's own
// environment, and a written one comes from the request.
type TrialStep struct {
	Argv        []string
	Stdin       string
	Directory   string
	Fresh       bool
	Preparation bool
	Written     bool
}

// Steps resolves the operations of the named case, or the commands given for it.
func (request TrialRequest) Steps(manifest qa.AcceptanceManifest) ([]TrialStep, error) {
	if _, err := selectEntry(request.Case, manifest.Cases); err != nil {
		return nil, fmt.Errorf("case：%w", err)
	}
	plans, err := qa.CaseOperationPlans(manifest, manifest.Cases[request.Case-1])
	if err != nil {
		return nil, err
	}
	written := len(request.Commands) != 0
	if written {
		plans = nil
		for _, operation := range request.Commands {
			plans = append(plans, qa.OperationPlan{Operation: operation, Directory: "."})
		}
	}
	var steps []TrialStep
	for index, plan := range plans {
		if qa.NeedsRecipe(plan.Operation, plan.GoTestRef) {
			return nil, fmt.Errorf("第 %d 步没有附命令，在 commands 中按步骤写出全部操作", index+1)
		}
		operation := plan.Operation
		if plan.GoTestRef != "" {
			resolved, err := qa.GoTestOperation(plan.GoTestRef)
			if err != nil {
				return nil, err
			}
			operation = resolved.Operation
		}
		argv, err := operation.Invocation()
		if err != nil {
			return nil, err
		}
		steps = append(steps, TrialStep{Argv: argv, Stdin: operation.Stdin, Directory: plan.Directory, Written: written,
			Preparation: plan.Preparation != nil, Fresh: plan.Preparation == nil || plan.Preparation.Independent})
	}
	return steps, nil
}

// TrialOperation is one command of a trial with its result. Only a command
// written by the reviewer is kept with its input.
type TrialOperation struct {
	Argv  []string `json:"argv,omitempty"`
	Stdin string   `json:"stdin,omitempty"`
	JobResult
	ChangedSources []string `json:"changedSources,omitempty"`
}

// Trial records what a case's operations did in the review's own copy.
type Trial struct {
	Case       string           `json:"case"`
	Operations []TrialOperation `json:"operations"`
}

// What a trial shows of its case.
const (
	trialRan         = "ran"
	trialUnrunnable  = "unrunnable"
	trialMissesError = "misses-error"
)

// shows classifies the trial. The commands of a case with its whole plan given
// are its only run; otherwise the reviewer writes them from the steps. Written
// commands that change a source and end without a failure show an error that the
// test lets through.
func (trial Trial) shows(manifest qa.AcceptanceManifest) (string, error) {
	written, changed, failed := false, false, false
	for _, operation := range trial.Operations {
		written = written || len(operation.Argv) != 0
		changed = changed || len(operation.ChangedSources) != 0
		failed = failed || operation.ExitCode != 0 || operation.Error != ""
	}
	if written && changed && !failed {
		return trialMissesError, nil
	}
	if written {
		index := slices.Index(manifest.ReviewIDs(qa.ReviewCase), trial.Case)
		plans, err := qa.CaseOperationPlans(manifest, manifest.Cases[index])
		if err != nil {
			return "", err
		}
		if !slices.ContainsFunc(plans, func(plan qa.OperationPlan) bool { return qa.NeedsRecipe(plan.Operation, plan.GoTestRef) }) {
			return "", nil
		}
	}
	if changed || failed {
		return trialUnrunnable, nil
	}
	return trialRan, nil
}

// TrialRequests declares the cases that one call tries in turn.
func TrialRequests() map[string]any {
	return list(object([]string{"case"}, fields{
		"case": position("context 的 cases 中的编号。"),
		"commands": list(object([]string{"kind"}, fields{
			"kind": choice(qa.OperationKinds(), "填法同用例的 operations。"), "argv": list(map[string]any{"type": "string"}, ""), "command": plain(""), "stdin": plain(""),
		}), "用例没附命令时，按步骤写出全部操作。附了命令的，不填才算试跑过。填写后只跑这些操作，在源码副本的根目录依次运行，改动源文件后不再跑后面的。"),
	}), "要试跑的用例，一条失败不影响其余。")
}

// trialGuide tells which trial a rejected place can name, or nothing when it
// has none to name.
func trialGuide(group qa.ReviewGroup, kind qa.ReviewKind) string {
	const missed = "判放过错误时，填在一条命令里改坏实现并运行原测试、不还原、仍以退出码 0 结束的那次试跑的编号"
	switch {
	case group == qa.ReviewCase && kind == qa.ReviewWhitebox:
		return missed + "。判跑不通时，填按这条用例自己的命令运行并失败的那次。没有试跑作依据就不填。"
	case group == qa.ReviewCase:
		return "仅判跑不通时填写，填按这条用例自己的命令或步骤运行并失败的那次试跑的编号。"
	case group != qa.ReviewSharedStep && kind == qa.ReviewWhitebox:
		return missed + "，试跑的须是本项下的用例。没有试跑作依据就不填。"
	}
	return ""
}

// bindTrials resolves the trial that a rejected place names. A case that already
// carries its commands passes only after they were run, and an approval does not
// depend on the trial it names. A number that awaits no decision is left to the
// conclusions.
func (r *CaseReview) bindTrials(input workflow.WorkerInput, facts []LocationFact) error {
	manifest, tried := input.Validation.Manifest, map[string]bool{}
	trials, shown := make([]Trial, len(facts)), make([]string, len(facts))
	for index, fact := range facts {
		if fact.Kind != TrialFact {
			continue
		}
		err := json.Unmarshal(fact.Content, &trials[index])
		if err == nil {
			shown[index], err = trials[index].shows(manifest)
		}
		if err != nil {
			return err
		}
		if shown[index] == trialRan || shown[index] == trialUnrunnable {
			tried[trials[index].Case] = true
		}
	}
	var defects []string
	for _, group := range qa.ReviewGroups() {
		field, decisions := r.decisions(group)
		ids, owed := manifest.ReviewIDs(group), owedDecisions(input.Validation, group)
		for index, decision := range decisions {
			if !slices.Contains(owed, decision.Entry-1) {
				continue
			}
			path := entryPath(field, index, decision.Entry)
			if decision.Status == qa.StatusPass {
				if group != qa.ReviewCase {
					continue
				}
				item := manifest.Cases[decision.Entry-1]
				if (len(item.Operations) != 0 || item.TestRef != "") && !tried[item.CaseID] {
					defects = append(defects, path+"：这条用例附了命令，先用 trial 试跑，再判通过。另写命令代替它的不算")
				}
				continue
			}
			if decision.Trial == 0 {
				continue
			}
			number := decision.Trial - 1
			if number < 0 || number >= len(facts) || !slices.Contains(manifest.CasesOf(group, ids[decision.Entry-1]), trials[number].Case) {
				defects = append(defects, path+"：trial 须填本次试跑返回的编号，并且试跑的是这一项的用例")
				continue
			}
			if shown[number] != trialMissesError && (group != qa.ReviewCase || shown[number] != trialUnrunnable) {
				defects = append(defects, path+"：trial 所指的试跑证明不了这条意见。"+trialGuide(group, manifest.Binding.ReviewKind))
				continue
			}
			decisions[index].run = string(facts[number].Content)
		}
	}
	return rejection(defects)
}
