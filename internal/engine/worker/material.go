// Package worker renders issued engine inputs and decodes worker evidence.
// It does not schedule work, record completion or decide user/Operator choices.
package worker

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

// WorkspaceAccess binds the original material and current input to one admitted
// operation. Read its context and message index inside the window.
type WorkspaceAccess struct {
	Files   vcs.RuntimeFiles
	Context func() (Material, *workflow.WorkerInput, error)
	// CheckSubmission applies the acceptance rules to a submission of the current
	// input and returns the workspace changes it covers. Only a SubmissionRejection
	// asks the worker to correct its content.
	CheckSubmission func(workflow.WorkerInput, []byte, []LocationFact) ([]string, error)
	Messages        func(string) ([]workflow.TaskMessage, error)
	VerifyWrite     func() error
	NativeCommand   func(string, string) (func() (json.RawMessage, error), error)
	NativeEditCheck func(string, workflow.NativeEditCheck) (func() (json.RawMessage, error), error)
	Release         func()
}

// SubmissionRejection is a content defect that the worker corrects in its turn.
type SubmissionRejection struct{ Reason string }

func (r SubmissionRejection) Error() string { return r.Reason }

// EditCheckWorkspaceDigest verifies the original registered source of an edit check.
func EditCheckWorkspaceDigest(input workflow.WorkerInput, files vcs.RuntimeFiles) (string, error) {
	if input.Validation == nil || input.Validation.Workspace == nil {
		return "", fmt.Errorf("edit check requires its original registered workspace")
	}
	resource := input.Validation.Workspace
	return vcs.NewNative(resource.Path, input.VCS, nil).At(resource.Path, resource.Handle).WithRuntimeFiles(files).WorkingTreeDigest(resource.Source)
}

type Material struct {
	Input    workflow.WorkerInput  `json:"input"`
	ReadOnly bool                  `json:"readOnly"`
	Prompt   string                `json:"prompt"`
	Prompts  prompts.PromptCatalog `json:"prompts"`
}

type materialFields Material

type materialArchive struct {
	materialFields
	Prompt     *string `json:"prompt,omitempty"`
	TaskPrompt *string `json:"taskPrompt,omitempty"`
}

// ReadMaterialFile reads the immutable bytes referenced by an issued duty.
func ReadMaterialFile(path, digest string) (Material, []byte, error) {
	body, err := atomicfile.ReadFile(path)
	if err != nil {
		return Material{}, nil, err
	}
	value, err := DecodeMaterial(body, digest)
	if err != nil {
		return value, nil, err
	}
	return value, body, nil
}

// DecodeMaterial verifies a sampled input against its issued reference.
func DecodeMaterial(body []byte, digest string) (Material, error) {
	if digest != definition.Digest(body) {
		return Material{}, fmt.Errorf("worker material proof differs")
	}
	var value Material
	err := json.Unmarshal(body, &value)
	return value, err
}

// UnmarshalJSON restores the original prompt and numbered sources from their archive.
func (material *Material) UnmarshalJSON(body []byte) error {
	var archive materialArchive
	if err := json.Unmarshal(body, &archive); err != nil {
		return err
	}
	value := Material(archive.materialFields)
	switch {
	case archive.Prompt != nil:
		value.Prompt = *archive.Prompt
	case archive.TaskPrompt != nil:
		prefix := value.frozenPromptPrefix()
		if prefix == "" {
			return fmt.Errorf("worker task prompt lacks its frozen prompt sources")
		}
		value.Prompt = prefix + *archive.TaskPrompt
	}
	if i := requirementMaterialIndex(value.Input); i >= 0 && value.Input.Materials[i].Content == "" {
		value.Input.Materials[i].Content = value.Input.RequirementDocument.Content
	}
	*material = value
	return nil
}

// MarshalMaterial stores each frozen prompt block and requirement source once.
func MarshalMaterial(value Material) ([]byte, error) {
	if i := requirementMaterialIndex(value.Input); i >= 0 && value.Input.Materials[i].Content == value.Input.RequirementDocument.Content {
		value.Input.Materials = slices.Clone(value.Input.Materials)
		value.Input.Materials[i].Content = ""
	}
	archive := materialArchive{materialFields: materialFields(value), Prompt: &value.Prompt}
	if prefix := value.frozenPromptPrefix(); prefix != "" {
		if task, ok := strings.CutPrefix(value.Prompt, prefix); ok {
			archive.Prompt, archive.TaskPrompt = nil, &task
		}
	}
	return json.MarshalIndent(archive, "", "  ")
}

func requirementMaterialIndex(input workflow.WorkerInput) int {
	document := input.RequirementDocument
	if document.Path == "" || document.ContentDigest == "" || document.Content == "" {
		return -1
	}
	return slices.IndexFunc(input.Materials, func(source workflow.IntakeMaterial) bool {
		return source.Path == document.Path && source.Revision == document.ContentDigest
	})
}

// MaterialSourceProjection exposes the frozen text and any line mapping for
// its signed role. A nil mapping identifies unchanged source line numbers.
func MaterialSourceProjection(input workflow.WorkerInput, path, content string) (string, []int, error) {
	if requirementOrSolution(input, path) {
		return workflow.RequirementBusinessProjection(content)
	}
	return content, nil, nil
}

func requirementOrSolution(input workflow.WorkerInput, path string) bool {
	return path == input.RequirementDocument.Path || input.Intake != nil && path == input.Intake.SolutionSource
}

func authorsQAOperations(input workflow.WorkerInput) bool {
	role, err := semanticRole(input)
	if err != nil {
		return false
	}
	_, commands := role.(*CommandBindings)
	return commands || designingCases(role)
}

// QACommandAttachment selects ordinary attachments for a duty that authors operations.
func QACommandAttachment(input workflow.WorkerInput, path string) bool {
	return !requirementOrSolution(input, path) && authorsQAOperations(input)
}

func (material Material) restoreQAEvidenceContract(input *workflow.WorkerInput) {
	input.CandidateFiles = material.Input.CandidateFiles
}

// Context carries current business progress with the original material's file
// facts and route choices. The application supplies the
// confirmed materials for the current requirement revision.
func (material Material) Context(input workflow.WorkerInput) workflow.WorkerInput {
	material.restoreQAEvidenceContract(&input)
	input.ImplementationChanges = material.Input.ImplementationChanges
	input.AvailableRouteCandidates = material.Input.AvailableRouteCandidates
	return input
}

// FrozenRoleContext combines the verified materials of the current attempt.
// Gate sources remain subject to the task's own binding.
func FrozenRoleContext(input *workflow.WorkerInput, originals map[workflow.WorkerMaterial]Material) (*prompts.PromptCatalog, error) {
	var frozen *prompts.PromptCatalog
	var routes []string
	for ref, original := range originals {
		if ref.ActionID != input.Pending.ActionID || ref.AttemptID != input.Pending.AttemptID {
			continue
		}
		if len(original.Prompts.Actions) == 0 {
			return nil, fmt.Errorf("issued worker material lacks its selected prompt sources")
		}
		value := original.Prompts
		if input.Handler == definition.HandlerGate {
			value.Gates = nil
		}
		if frozen != nil && !sameRolePrompts(*frozen, value) {
			return nil, fmt.Errorf("issued worker materials disagree on selected prompt sources")
		}
		frozen = &value
		original.restoreQAEvidenceContract(input)
		if routes != nil && !slices.Equal(routes, original.Input.AvailableRouteCandidates) {
			return nil, fmt.Errorf("issued worker materials disagree on available route choices")
		}
		routes = original.Input.AvailableRouteCandidates
	}
	if frozen != nil {
		input.AvailableRouteCandidates = slices.Clone(routes)
	}
	return frozen, nil
}

// SelectGate uses a claimed source for the same task, or the current gate for
// a task that has not yet bound a source.
func SelectGate(input workflow.WorkerInput, originals map[workflow.WorkerMaterial]Material, isClaimed func(workflow.WorkerMaterial) bool, readCatalog func() (prompts.PromptCatalog, error)) (*prompts.PromptDefinition, error) {
	if input.Validation == nil || input.Validation.Gate == nil {
		return nil, fmt.Errorf("gate material lacks exact gate duty")
	}
	id := input.Validation.Gate.Gate
	var selected *prompts.PromptDefinition
	if input.Pending.Task.Valid() {
		for ref, material := range originals {
			if material.Input.Pending.Task != input.Pending.Task || material.Input.RunID != input.RunID || material.Input.Handler != definition.HandlerGate {
				continue
			}
			if !isClaimed(ref) {
				continue
			}
			gate := material.gateSource()
			if gate == nil || gate.ID != id {
				return nil, fmt.Errorf("claimed gate material lacks its exact gate source")
			}
			if selected != nil && !samePromptDefinition(*selected, *gate) {
				return nil, fmt.Errorf("gate task has conflicting claimed gate sources")
			}
			selected = gate
		}
	}
	if selected != nil {
		return selected, nil
	}
	catalog, err := readCatalog()
	if err != nil {
		return nil, err
	}
	gate, ok := catalog.Gate(id)
	if !ok {
		return nil, fmt.Errorf("gate %s has no bound prompt", id)
	}
	return &gate, nil
}

func (material Material) gateSource() *prompts.PromptDefinition {
	if len(material.Prompts.Gates) == 1 {
		return &material.Prompts.Gates[0]
	}
	return nil
}

// MatchesGate reports whether the material carries the selected gate source.
func (material Material) MatchesGate(selected *prompts.PromptDefinition) bool {
	source := material.gateSource()
	return source != nil && selected != nil && samePromptDefinition(*source, *selected)
}

func sameRolePrompts(a, b prompts.PromptCatalog) bool {
	return a.Base == b.Base &&
		(a.Gates == nil) == (b.Gates == nil) &&
		slices.EqualFunc(a.Gates, b.Gates, samePromptDefinition) &&
		slices.EqualFunc(a.Actions, b.Actions, samePromptDefinition)
}

func samePromptDefinition(a, b prompts.PromptDefinition) bool {
	return a.ID == b.ID && a.Content == b.Content && a.Description == b.Description &&
		slices.Equal(a.Shared, b.Shared) &&
		a.Layer == b.Layer && a.Path == b.Path && slices.Equal(a.Layers, b.Layers)
}

// ExecutionPrompt is the first prompt of a child of the main conversation. It
// carries the declarations of the child's tools, so no call has to fetch them.
func (material Material) ExecutionPrompt(tools string) string {
	prompt := material.Prompt + "\n\n[工具]\n" +
		"全部工具都用 worker 调用，只填 operation 和 arguments：operation 填下面列出的工具名，arguments 按该工具的 inputSchema 填写。程序按登记的会话识别你的工作，不填其他字段。\n" +
		"第一步调用 operation=workspace，arguments={\"action\":\"context\"}，取得本职责的材料。\n" +
		"提交结果用 operation=submit。\n" +
		"缺少已确认的决策时按提交格式写明原因，由主代理答复，不直接问用户。不属于需求、只有用户当场能定的事才用 operation=input。原主对话会展示内容并打开表单，只有用户在表单里确认的内容算回答。取消、拒绝或连接失败都表示没有得到回答。\n" +
		tools
	if !NativeCommands(material.Input.Handler) {
		prompt += "\n\n" + ManagedToolInstructions(material.Input.Handler)
	}
	return prompt
}

// Render updates the input while preserving the sources of the issued material.
func (material Material) Render(input workflow.WorkerInput) (Material, error) {
	return Render(input, material.Prompts, material.gateSource())
}

// NeedsRouteCandidates reports whether this unfrozen input uses live gate choices.
func NeedsRouteCandidates(input workflow.WorkerInput) bool {
	return len(input.AvailableRouteCandidates) == 0 && (input.Review != nil && input.Review.Action == review.StartReadiness && !input.DevelopmentDisabled ||
		input.Handler == definition.HandlerDevelopmentPlan || input.Handler == definition.HandlerRepair)
}

func Render(input workflow.WorkerInput, catalog prompts.PromptCatalog, gate *prompts.PromptDefinition) (Material, error) {
	if input.Pending.ActionID == "" || input.Pending.AttemptID == "" || input.Provider == "" || input.RequirementDocument.Content == "" {
		return Material{}, fmt.Errorf("worker material requires issued identity and confirmed requirement context")
	}
	if NeedsRouteCandidates(input) {
		input.AvailableRouteCandidates = catalog.RouteCandidates()
	}
	actionID, independent, _, err := workerAction(input.Handler)
	if err != nil {
		return Material{}, err
	}
	readOnly, err := ReadOnly(input)
	if err != nil {
		return Material{}, err
	}
	value := Material{Input: input, ReadOnly: readOnly}
	switch input.Handler {
	case definition.HandlerQADesign, definition.HandlerQAReview, definition.HandlerQAExecution:
		if input.Validation == nil {
			return Material{}, fmt.Errorf("worker material has no typed QA input")
		}
		mode := settings.BlackboxQAID
		if input.Validation.Manifest.Binding.ReviewKind == qa.ReviewWhitebox {
			mode = settings.WhiteboxQAID
		}
		switch input.Handler {
		case definition.HandlerQADesign:
			actionID = "qa-design-" + mode
		case definition.HandlerQAReview:
			actionID = "qa-review-" + mode
		case definition.HandlerQAExecution:
			actionID = "qa-execution-" + mode
		}
	}
	if _, err := semanticRole(input); err != nil {
		return Material{}, err
	}
	if input.Review != nil && input.Review.Action != review.ProductReview && input.Review.Action != review.StartReadiness {
		return Material{}, fmt.Errorf("unsupported review role %s", input.Review.Action)
	}
	action, ok := catalog.ActionSource(actionID)
	if !ok {
		return Material{}, fmt.Errorf("worker action %s has no bound prompt", actionID)
	}
	value.Prompts.Actions = []prompts.PromptDefinition{action}
	if independent {
		value.Prompts.Base = catalog.Base
	}
	if input.Handler == definition.HandlerGate {
		if input.Validation.Gate == nil {
			return Material{}, fmt.Errorf("gate material lacks exact gate duty")
		}
		if gate == nil || gate.ID != input.Validation.Gate.Gate {
			return Material{}, fmt.Errorf("gate %s has no bound prompt", input.Validation.Gate.Gate)
		}
		value.Prompts.Gates = []prompts.PromptDefinition{*gate}
	}
	var task strings.Builder
	task.WriteString("用 workspace 的 requirement 读取本次签发的完整需求，用 context 读取本职责的全部材料。返回里有 next 时，带上其中的 from 继续读，直到没有 next。\n")
	task.WriteString("提交并被接纳，这项工作才算完成。做不了时按提交格式写明原因提交。提交被退回时，按退回内容一次改完再提交。\n")
	if input.Intake != nil && input.Intake.SolutionSource != "" && input.Intake.SolutionSource != input.RequirementDocument.Path {
		for i, material := range input.Materials {
			if material.Path == input.Intake.SolutionSource {
				fmt.Fprintf(&task, "本次确认的方案见 requirement 的 material=%d（%s）。\n", i+1, material.Path)
				break
			}
		}
	}
	if NativeCommands(input.Handler) && input.Validation != nil && input.Validation.Workspace != nil {
		fmt.Fprintf(&task, "原生命令使用本职责工作区：%s。宿主启动目录可能不同，请显式指定该工作目录；业务决定仍由原程序入口处理。\n", input.Validation.Workspace.Path)
	}
	if input.BaseSnapshot != "" {
		fmt.Fprintf(&task, "本 run 原生基准：%s（%s）；基准不含未提交改动。\n", input.BaseSnapshot, input.VCS)
	}
	switch {
	case !value.ReadOnly:
		task.WriteString("工作区允许本职责范围内的编辑。\n")
	case input.Handler == definition.HandlerDevelopmentBatch:
		task.WriteString("先提交缺少的编辑检查调用。被接纳之前工作区只读，被接纳之后可以在本职责范围内编辑。\n")
	default:
		task.WriteString("工作区只读。\n")
	}
	if input.Handler == definition.HandlerReadinessPlan && input.DevelopmentDisabled {
		task.WriteString("本次开发已关闭，只完成技术审查。\n")
	}
	if input.PlanRedo != nil {
		task.WriteString("本轮为增量重做：以上一版提案（batches）为起点，只按 redo 的确认变化与 materialChanges 修改受影响部分；未受影响的批次原样沿用。\n")
	}
	if input.Scope != nil {
		task.WriteString("当前承担已确认的分片职责；原责任及验收归属见 scope。\n")
	}
	if len(input.SentBack) != 0 {
		task.WriteString("这份工作由主代理核对后派回。ruling 是答复和理由，按它处理。有没通过的命令时附改动前的结果，checkResults 是改动后的结果。\n")
	}
	if input.Validation != nil {
		v := input.Validation
		if v.Development != nil {
			fmt.Fprintf(&task, "当前交付：%s\n", v.Development.Batch.Deliverable)
		}
		if v.Development != nil && v.Development.Result != nil || v.Repair != nil && v.Repair.Result != nil {
			task.WriteString("读取 progress，接着已完成的部分继续当前工作。\n")
		}
		if input.Handler == definition.HandlerQAExecution && len(input.CandidateFiles) > 0 {
			task.WriteString("context 的 candidateFiles 只列交付清单中已变更且未删除的文件及其版本库对象标识，缺项不代表文件不存在。" +
				"按原判据核对快照变化时比较原对象与候选对象，核对检出文件时比较实际字节。附件 contentDigest 只标识冻结正文。\n")
		}
		if v.RevisionInstruction != nil && len(v.RevisionInstruction.FailedRuns) != 0 {
			task.WriteString("用户重开了执行没有通过的用例。revision.failedRuns 是上次执行与判据的差异和执行记录，用户写了理由时见 notes。据此找出原做法的问题，再修订。\n")
		}
		commandOnly := len(v.CommandCases) > 0
		if input.Handler == definition.HandlerQADesign && !commandOnly {
			if v.SourceResult != "" {
				task.WriteString("上次 checkpoint 已保存。从 context 中 cases 和 sharedSteps 的当前内容继续，每次 checkpoint 都要有实质改动。\n")
			}
			if revision := v.RevisionInstruction; revision != nil && revision.Execution != nil && len(revision.Execution.CommandSources) != 0 {
				task.WriteString("revision.executionInterruption.missingCalls 记录原中断时缺失的调用，当前操作以 cases 和 sharedSteps 为准。按原序号核对批准范围内的条目：仍需执行且可修改的缺项须填写实际 operations 或精确 Go 测试引用，只改文字不算补齐。可用 checkpoint 分次补充，送审前补齐全部实际验证和失败对照，准备操作不能代替验证。保留全部验收条件和有效判据，授权内可换用更简单的等效方法。reported 是执行者的原说明，noValidSubmission 只表示该回合未有效提交，两者都不能用来判定各项失败或增加验收条件。\n")
			}
		}
		if commandOnly {
			if v.Binding.QACommandIssue != "" {
				task.WriteString("当前只更正 calls 中的原调用。对照 cases 的已批准步骤、输入和判据，按 facts 的问题和回执修正整组命令。reportedOperation 和 reuse 都按 facts.operations 从 1 计数，不含共享准备。复用时省略字段保留原值。\n")
			} else if len(v.CommandCases) == 1 {
				task.WriteString("本次只准备 calls 中的一项调用。按 cases 和 sharedSteps 的原步骤、输入和判据，在 commands 中提交它的全部有序操作。程序逐条执行并保留 stdout、stderr 和退出码，无需先试跑。\n")
			} else {
				fmt.Fprintf(&task, "当前有 %d 项已批准的调用待准备。编号见 calls，原步骤与判据见 cases 和 sharedSteps。\n", len(v.CommandCases))
			}
		}
		author := authorsQAOperations(input)
		if author {
			task.WriteString("命令须保留用例步骤、输入原值和 oracle，由程序执行并记录退出码。不自行执行 shell，也不提前判 PASS。" +
				"裸程序名须能在当前 PATH 找到，否则会退回，在同一轮修正。\n")
			if len(v.Manifest.Cases) != 0 || len(v.Manifest.SharedSteps) != 0 {
				task.WriteString("跨条目复用脚本时，按原操作 stdin 指向的 section、entry、record 读取 context，把返回的 stdin 对象直接填入新操作，不必重抄。\n")
			}
			task.WriteString("命令需要整份签发附件时，用 workspace 的 context 指定 section=materials 和原附件编号 entry，取得 stdin 对象和 contentDigest，不读取附件正文。" +
				"把返回的 stdin 对象直接填入 ARGV 的 stdin。")
			if commandOnly {
				task.WriteString("例如 {\"read\":7,\"from\":1,\"to\":12}。")
			}
			task.WriteString("\n")
		}
		if author || input.Handler == definition.HandlerQAReview {
			task.WriteString("程序按附件引用把冻结正文原样送到命令的标准输入，无须附件的物理路径。\n")
			task.WriteString("各用例会同时执行，共用候选源目录，所以会写文件的命令（包括构建）都写到每例专用的目录。" +
				"程序执行用例命令和 `independent` 为 true 的共享准备时，用以下变量给出这些目录：" +
				"`FORMAL_GATES_QA_INPUT_DIR`、`FORMAL_GATES_QA_WORK_DIR`、`FORMAL_GATES_QA_OUTPUT_DIR` 及 `TMPDIR`/`TMP`/`TEMP`。" +
				"需要可修改的副本时，将所需文件复制到 `FORMAL_GATES_QA_WORK_DIR`，每条使用副本的命令都要显式进入副本目录或指定副本路径。" +
				"要共用的产物由普通共享准备写到它声明的共享产物路径。\n")
		}
		if v.Interruption != nil {
			if input.Handler == definition.HandlerQAExecution && commandOnly {
				task.WriteString("读取 recovery 的原中断反馈。工具是否可用以本次声明和实际报错为准，不能仅凭上次自述判断。\n")
			} else {
				task.WriteString("有未处理的执行反馈，原文见 recovery。\n")
			}
		}
		if v.Conflict != nil {
			for _, conflict := range v.Conflict.Evidence.Conflicts {
				fmt.Fprintf(&task, "冲突文件：%s\n", conflict.Path)
			}
		}
	}
	value.Prompt = value.frozenPromptPrefix() + task.String() + "\n"
	return value, nil
}

// These separators are part of the archive format for frozen prompt bytes.
func (material Material) frozenPromptPrefix() string {
	catalog := material.Prompts
	if len(catalog.Actions) != 1 || len(catalog.Gates) > 1 {
		return ""
	}
	v := material.Input.Validation
	duty := catalog.Actions[0].Duty(material.Input.DevelopmentDisabled, v != nil && len(v.CommandCases) > 0)
	blocks := []string{"[职责]\n" + duty}
	if catalog.Base != "" {
		blocks = append(blocks, "[公共审查契约]\n"+catalog.Base)
	}
	if len(catalog.Gates) == 1 {
		blocks = append(blocks, "[门职责]\n"+catalog.Gates[0].Content)
	}
	return strings.Join(append(blocks, "[当前任务]\n"), "\n\n")
}

// ReadOnly derives workspace permission from the current issued business input.
// Immutable materials retain the policy with which they were first rendered.
func ReadOnly(input workflow.WorkerInput) (bool, error) {
	_, _, editable, err := workerAction(input.Handler)
	if err != nil {
		return false, err
	}
	switch input.Handler {
	case definition.HandlerDevelopmentBatch:
		return missingEditCalls(input), nil
	case definition.HandlerQADesign:
		if input.Validation == nil {
			return false, fmt.Errorf("worker material has no typed QA input")
		}
		return input.Validation.Binding.QACommandIssue != "" || input.Validation.Manifest.Binding.ReviewKind != qa.ReviewWhitebox, nil
	default:
		return !editable, nil
	}
}
