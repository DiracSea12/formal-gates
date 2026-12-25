package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/harness"
	"formal-gates/internal/validate"
)

// diagnosedRun is the evidence file of one run and what the file says.
type diagnosedRun struct {
	path   string
	record app.RunRecord
	err    error
}

func runWorkflowDiagnose(args []string, streams IO) (int, error) {
	flags := newFlagSet("workflow diagnose", streams)
	root := flags.String("root", ".", "repository root")
	resources := flags.Bool("resources", false, "inspect native workspaces and refs against active owners")
	cleanupResources := flags.Bool("cleanup-resources", false, "remove native resources without an active owner")
	runID := flags.String("run-id", "", "run id")
	path := flags.String("path", "", "raw state or terminal summary path")
	if code, err, done := parseFlagSet(flags, args, streams.Stdout); done {
		return code, err
	}
	if *resources || *cleanupResources {
		items, err := app.InspectResources(*root, *cleanupResources)
		if err != nil {
			return 1, err
		}
		return printJSON(streams.Stdout, items)
	}
	project, err := filepath.Abs(*root)
	if err != nil {
		return 1, err
	}
	var parts []string
	if file, id := strings.TrimSpace(*path), strings.TrimSpace(*runID); file != "" || id != "" {
		run, err := diagnosedRunFile(project, id, file)
		if err != nil {
			return 1, err
		}
		parts = []string{streams.diagnosisText(run)}
	} else {
		runs, err := diagnosedProjectRuns(project)
		if err != nil {
			return 1, err
		}
		for _, run := range runs {
			parts = append(parts, streams.diagnosisText(run))
		}
		if residue := residualResourcesText(project); residue != "" {
			parts = append(parts, residue)
		}
	}
	if len(parts) == 0 {
		parts = []string{"没有发现流程状态或残留资源。"}
	}
	return printText(streams.Stdout, strings.Join(parts, "\n\n"))
}

// diagnosedRunFile reads the named file, or the current evidence of the named
// run. Only a run this program does not hold is looked up in the history.
func diagnosedRunFile(root, runID, file string) (diagnosedRun, error) {
	paths := []string{file}
	if file == "" {
		path, record, err := app.CurrentRunRecord(root, runID)
		if !errors.Is(err, fs.ErrNotExist) {
			return diagnosedRun{path, record, err}, nil
		}
		paths = []string{validate.RunStatePath(root, runID), validate.RunSummaryPath(root, runID)}
	}
	for _, path := range paths {
		path, err := filepath.Abs(path)
		if err != nil {
			return diagnosedRun{}, err
		}
		if record, err := app.ReadRunRecord(path); !errors.Is(err, fs.ErrNotExist) {
			return diagnosedRun{path, record, err}, nil
		}
	}
	return diagnosedRun{}, fmt.Errorf("没有找到流程状态文件：%s", cmp.Or(file, runID))
}

// diagnosedProjectRuns reads every state file of a project, this program's
// runs first.
func diagnosedProjectRuns(root string) ([]diagnosedRun, error) {
	var runs []diagnosedRun
	for _, namespace := range []string{app.EngineNamespace, filepath.Join(".gates", "tmp")} {
		entries, err := os.ReadDir(filepath.Join(root, namespace))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			path := filepath.Join(root, namespace, entry.Name(), "state.json")
			if record, err := app.ReadRunRecord(path); !errors.Is(err, fs.ErrNotExist) {
				runs = append(runs, diagnosedRun{path, record, err})
			}
		}
	}
	return runs, nil
}

// diagnosisText names a run and tells whether this program can go on with it.
// Reading the run as show does decides that; the file alone cannot.
func (streams IO) diagnosisText(run diagnosedRun) string {
	const discard = "不再需要时，是否删除这个文件由用户决定。"
	directory := filepath.Dir(run.path)
	lines := []string{"流程：" + cmp.Or(run.record.RunID, filepath.Base(directory)), "状态文件：" + run.path}
	if run.err != nil {
		return strings.Join(append(lines, "当前程序不能读写它：文件已损坏，流程不能继续。"+discard, "程序检查原文："+run.err.Error()), "\n")
	}
	if parent := run.record.ParentRunID; parent != "" {
		lines = append(lines, "上级流程："+parent)
	} else {
		lines = append(lines, "归属会话："+cmp.Or(run.record.OwnerSession, "没有记录"))
	}
	recorded := "流程还没有结束。"
	if run.record.Status != "" {
		recorded = "记录的状态：" + run.record.Status
	}
	root, current := strings.CutSuffix(filepath.Dir(directory), filepath.FromSlash("/"+app.EngineNamespace))
	if !current {
		return strings.Join(append(lines, recorded, "它不在当前程序的流程目录里，是历史记录，当前程序不读写它。"+discard), "\n")
	}
	id := filepath.Base(directory)
	var finished []string
	if filepath.Base(run.path) == "terminal-summary.json" {
		finished = []string{id}
	}
	_, state, err := streams.openRunChoice(root, id, finished, nil)
	if err != nil {
		lines = append(lines, recorded, "当前程序不能读写它。")
		if reason := err.Error(); strings.Contains(reason, persistence.UnsupportedRunVersionCode) || strings.Contains(reason, app.UnregisteredInstall) {
			lines[len(lines)-1] += "它由另一个版本或另一处安装写成：换回原来那个安装后可以继续读写；重新安装会更换安装凭据，不能接回它。"
		}
		message, _ := harness.OriginalError(err.Error())
		return strings.Join(append(lines, "程序检查原文："+message), "\n")
	}
	lines = append(lines, workflowRunStatusText(state))
	if !workflowFinished(state.Status) {
		lines = append(lines, "当前程序可以读写。")
	}
	return strings.Join(lines, "\n")
}

// residualResourcesText lists the resources no run uses any more.
func residualResourcesText(root string) string {
	items, err := app.InspectResources(root, false)
	if err != nil {
		// Projects without version control keep no such resources.
		return ""
	}
	lines := []string{"残留资源（没有流程在使用）："}
	for _, item := range items {
		if !item.Active {
			lines = append(lines, "- "+cmp.Or(item.Path, item.Ref))
		}
	}
	if len(lines) == 1 {
		return ""
	}
	return strings.Join(append(lines, "用 workflow diagnose --resources 查看，确认后用 workflow diagnose --cleanup-resources 清理。"), "\n")
}
