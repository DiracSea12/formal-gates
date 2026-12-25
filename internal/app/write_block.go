package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"formal-gates/internal/engine/worker"
	"formal-gates/internal/host"
)

// The auxiliary write wall reads current engine issuance, owner identity and
// confirmed document paths. It does not admit events or decide workflow state.
// Development/QA authors may edit their work; owners and reviewers remain read-only.

// reviewerAgentTypes 是审查类代理的 agent_type：product-review、start-readiness、
// qa-review、qa-execution、各门审查。这些代理不得写代码或 run 状态。
var reviewerAgentTypes = map[string]bool{
	"product-review":              true,
	"start-readiness":             true,
	"qa-review":                   true,
	"qa-execution":                true,
	"gate-review":                 true,
	"merge-review":                true,
	"complexity-gate":             true,
	"implementation-quality-gate": true,
}

// writeAllowedAgentTypes 是允许写代码/测试/用例文档的 agent_type：development-worker
// （写代码）、qa-design（白盒写测试、黑盒写用例文档）。
var writeAllowedAgentTypes = map[string]bool{
	"development-worker": true,
	"qa-design":          true,
}

// writeBlockPayload carries the tool's native target and working directory.
type writeBlockPayload struct {
	filePath string // Edit/Write/MultiEdit 的目标路径
	cwd      string // host 窗口工作目录，用于解析相对写目标
	toolName string // PreToolUse 工具名，决定从哪里读写目标
}

// hookToolName 从 payload 提取 PreToolUse 的 tool_name。Codex / Claude Code /
// Cursor 的 PreToolUse 载荷都以 tool_name 标识工具。
func hookToolName(value any, providers ...string) string {
	if object, ok := value.(map[string]any); ok {
		for _, name := range []string{"tool_name", "toolName", "tool"} {
			if scalar := scalarHookString(object[name]); scalar != "" {
				if len(providers) > 0 && strings.HasPrefix(scalar, "mcp__") {
					if descriptor, err := host.Lookup(providers[0]); err == nil && descriptor.Hook.Protocol == host.ProtocolCodex {
						if _, tool, ok := strings.Cut(strings.TrimPrefix(scalar, "mcp__"), "__"); ok {
							return tool
						}
					}
				}
				return scalar
			}
		}
		if nested, ok := object["value"].(map[string]any); ok {
			return hookToolName(nested, providers...)
		}
	}
	return ""
}

// hookToolInputFilePath 从 tool_input 提取被编辑的文件路径。
func hookToolInputFilePath(value any) string {
	if object, ok := value.(map[string]any); ok {
		for _, container := range []string{"tool_input", "toolInput", "input", "params"} {
			if input, ok := object[container].(map[string]any); ok {
				for _, name := range []string{"file_path", "filePath", "path", "filename"} {
					if scalar := scalarHookString(input[name]); scalar != "" {
						return scalar
					}
				}
			}
		}
	}
	return ""
}

// hookAgentType 从 payload 提取调用者的 agent_type（subagent 身份）。主线程（无
// agent 身份字段）返回空串。
func hookAgentType(value any) string {
	if object, ok := value.(map[string]any); ok {
		for _, name := range []string{"agent_type", "agentType", "agent_id", "agentId", "agent_name", "agentName"} {
			if scalar := scalarHookString(object[name]); scalar != "" {
				return scalar
			}
		}
		if nested, ok := object["value"].(map[string]any); ok {
			return hookAgentType(nested)
		}
	}
	return ""
}

// hookPayloadCwd 优先使用 payload 目录；缺省时读取平台声明的项目目录环境变量。
func hookPayloadCwd(value any, providers ...string) string {
	if object, ok := value.(map[string]any); ok {
		for _, name := range []string{"cwd", "projectDir", "project_dir", "workspace_root"} {
			if scalar := scalarHookString(object[name]); scalar != "" {
				return scalar
			}
		}
		if nested, ok := object["value"].(map[string]any); ok {
			return hookPayloadCwd(nested, providers...)
		}
	}
	if len(providers) > 0 {
		if descriptor, err := host.Lookup(providers[0]); err == nil && descriptor.Hook.ProjectDirEnv != "" {
			return strings.TrimSpace(os.Getenv(descriptor.Hook.ProjectDirEnv))
		}
	}
	return ""
}

func scalarHookString(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case float64, bool:
		data, err := json.Marshal(typed)
		if err != nil {
			return ""
		}
		return string(data)
	default:
		return ""
	}
}

// vcsWriteMarkers 是写墙要拦截的 VCS 状态写入命令关键词：git / svn / p4 三套后端
// 的提交、推送、合并、重置、丢弃、暂存、删除/移动/复制等会变更仓库或工作区状态的
// 命令。formal-gates 声明支持这三种 VCS，写墙必须对它们一视同仁，不能只拦 git 而
// 漏掉 svn / p4。
var vcsWriteMarkers = []string{
	// git
	"git commit", "git push", "git merge", "git rebase", "git reset --hard",
	"git checkout --", "git clean", "git add",
	// svn
	"svn commit", "svn ci", "svn add", "svn delete", "svn del", "svn remove",
	"svn rm", "svn move", "svn mv", "svn rename", "svn copy", "svn cp",
	"svn merge", "svn import", "svn revert", "svn propset", "svn propedit",
	"svn propdel",
	// p4
	"p4 submit", "p4 add", "p4 edit", "p4 delete", "p4 del", "p4 move",
	"p4 mv", "p4 copy", "p4 integrate", "p4 integ", "p4 revert", "p4 shelve",
	"p4 reconcile",
}

// isVCSWriteCommand reports whether a command carries a VCS state-write marker
// (git / svn / p4 的提交类或变更工作区状态的命令)。
func isVCSWriteCommand(command string) bool {
	for _, segment := range commandSegments(command) {
		tokens := executableCommandTokens(segment)
		if len(tokens) == 0 {
			continue
		}
		tokens[0] = filepath.Base(tokens[0])
		for _, marker := range vcsWriteMarkers {
			words := strings.Fields(marker)
			if len(tokens) >= len(words) && slices.EqualFunc(tokens[:len(words)], words, strings.EqualFold) {
				return true
			}
		}
	}
	return false
}

// redirectWriteTargets 解析命令中的输出重定向，返回真正写入文件的目标列表。只读惯用法
// 不命中：> /dev/null、> NUL（丢弃输出）、2>&1、>&2（stdout/stderr 合并）、2>&-（关闭
// fd）。解析跳过单/双引号字符串与反斜杠转义，避免把字符串参数里的 '>' 误判为重定向。
func redirectWriteTargets(command string) []string {
	var targets []string
	for i := 0; i < len(command); i++ {
		switch command[i] {
		case '\'':
			// 单引号字符串：跳到闭引号（循环的 i++ 落到闭引号之后）。
			if end := strings.IndexByte(command[i+1:], '\''); end < 0 {
				return targets
			} else {
				i += end + 1
			}
		case '"':
			// 双引号字符串：跳到未转义闭引号（循环的 i++ 落到闭引号之后）。
			i++
			for i < len(command) {
				if command[i] == '\\' && i+1 < len(command) {
					i += 2
					continue
				}
				if command[i] == '"' {
					break
				}
				i++
			}
		case '<':
			if strings.HasPrefix(command[i:], "<<") {
				if end := heredocEnd(command, i); end > i {
					headerEnd := i + strings.IndexByte(command[i:], '\n')
					targets = append(targets, redirectWriteTargets(command[i:headerEnd])...)
					i = end - 1
				}
			}
		case '>':
			if target, next := redirectTarget(command, i); target != "" {
				if !redirectTargetReadOnly(target) {
					targets = append(targets, target)
				}
				i = next - 1 // 循环的 i++ 落到目标之后
			}
		}
	}
	return targets
}

// redirectTarget 从 command[i]（必须是 '>'）解析一个输出重定向，返回目标字符串与目标
// 之后的扫描位置。支持 >、>>、>|、2>、2>>、&>、&>> 等输出重定向；目标到未被引号包围
// 的空白或 shell 元字符（< > | & ; ( )）为止，引号内空白保留，由共享 splitCommand 解码。无真实目标
// （命令以 '>' 结尾、目标为空、后随 & 起头的 fd 合并 2>&1 / >&2 等）时返回 ("", i)。
func redirectTarget(command string, i int) (string, int) {
	if command[i] != '>' {
		return "", i
	}
	j := i + 1
	// 追加重定向 >> 与 noclobber >|。
	for j < len(command) && (command[j] == '>' || command[j] == '|') {
		j++
	}
	// 跳过目标前的空白。
	for j < len(command) && isShellSpace(command[j]) {
		j++
	}
	start := j
	var quote byte
	for j < len(command) {
		if quote != 0 {
			if command[j] == quote {
				quote = 0
			}
		} else if command[j] == '\'' || command[j] == '"' {
			quote = command[j]
		} else if isShellSpace(command[j]) || isShellMeta(command[j]) {
			break
		}
		j++
	}
	dest := strings.Join(splitCommandTokens(command[start:j], true), "")
	if dest == "" {
		return "", i
	}
	return dest, j
}

// redirectTargetReadOnly 报告重定向目标是否为只读惯用法（不写真实文件）：/dev/null 与
// Windows 的 NUL（丢弃输出）。&<fd> / &-（fd 合并 / 关闭）由 redirectTarget 直接判为无
// 目标（& 是 shell 元字符，目标读到它即终止），不在此重复处理。
func redirectTargetReadOnly(dest string) bool {
	lower := strings.ToLower(strings.Trim(strings.TrimSpace(dest), `"'`))
	return lower == "/dev/null" || lower == "nul"
}

// isShellSpace 报告字节是否为 shell 空白分隔符。
func isShellSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// isShellMeta 报告字节是否为 shell 元字符：重定向 / 管道 / 后台 / 分号 / 括号。重定向
// 目标读到这些字符即终止（2>&1 的 & 因此不会进入目标）。
func isShellMeta(c byte) bool {
	switch c {
	case '<', '>', '|', '&', ';', '(', ')':
		return true
	}
	return false
}

// decideWriteBlock applies the auxiliary wall to a resolved host write.
func (scope runScope) decideWriteBlock(write hookWrite, decoded any, nativeDeveloper bool, developerRun string) host.HookDecision {
	if scope.root == "" {
		return allowHook("no active formal run; write allowed")
	}
	if err := scope.frozenMaterialWrite(write.files, developerRun); err != nil {
		return denyWrite(err.Error())
	}
	if nativeDeveloper {
		return allowHook("issued developer uses native tools under host permissions")
	}
	if !scope.development {
		return allowHook("no active formal run has entered development; write allowed")
	}
	role := hookAgentType(decoded)
	if bound := scope.boundAgentType(role); bound != "" {
		role = bound
	}
	if targetsOutsideRoot(slices.Concat(write.files, write.worktrees), scope.root) {
		return allowHook("write target is outside the active formal run root")
	}
	if writeAllowedAgentTypes[role] {
		return allowHook(role + " is allowed to write code and test/design documents")
	}
	if role == "" {
		transcript, session := hookOwnerIdentity(decoded)
		if known, same := sameOwnerIdentity(scope.owners, transcript, session); known && !same {
			return allowHook("conversation does not control the run; write allowed")
		}
		if !scope.mainAgentWriteBlocked(write) {
			return allowHook("main agent writing a non-code, non-run-state file")
		}
		return denyWrite("the main agent (main thread) must not write code or run state directly; dispatch development-worker, or edit a registered requirement/design document through the requirement change flow")
	}
	if reviewerAgentTypes[role] {
		return denyWrite(role + " is a reviewer-class agent and must not write code or run state directly")
	}
	return allowHook(role + " is not a reviewer-class agent; write allowed")
}

// boundHostWorkerMaterial reports a hook call from a worker the host runs for
// formal-gates; each host's adapter knows how its hook payload names one.
func boundHostWorkerMaterial(value any, loaded map[string]runScope, providers ...string) (*worker.Material, host.Call, string, string) {
	if len(providers) == 0 {
		return nil, host.Call{}, "", ""
	}
	body, err := json.Marshal(value)
	if err != nil {
		return nil, host.Call{}, "", ""
	}
	caller, err := host.ReadHookCall(providers[0], body)
	if err != nil {
		return nil, host.Call{}, "", ""
	}
	root := caller.Workspace
	if root == "" {
		root = hookPayloadCwd(value, providers...)
	}
	scope := activeRunScope(root, loaded)
	for _, state := range scope.runs {
		for _, attempt := range state.ActiveAttempts() {
			execution, exists := attempt.CurrentExecution()
			if !exists || execution.ClaimRevision == 0 || execution.RetiredReason != "" || execution.StopRequestID != "" || execution.Termination() != nil || attempt.Material == nil {
				continue
			}
			native, err := host.ReadChildInvocation(execution.Reference.Provider, execution.Reference.Payload)
			if err != nil || native.Provider != caller.Provider || native.Session != caller.Session || native.Parent != caller.Parent {
				continue
			}
			_, turn, err := caller.Observe(native)
			if err != nil || turn.State != "running" {
				return nil, host.Call{}, "", ""
			}
			material, err := readWorkerMaterial(*attempt.Material)
			if err != nil {
				return nil, host.Call{}, "", ""
			}
			if err := turn.CheckSelection(caller.Provider, material.Input.Execution.Model, material.Input.Execution.ReasoningEffort); err != nil {
				return nil, host.Call{}, "", ""
			}
			return &material, caller.Call, scope.root, execution.Directory
		}
	}
	return nil, host.Call{}, "", ""
}

func managedHostWorkerTool(value any) bool {
	name := hookToolName(value)
	if name == host.WorkerTool || name == "functions.exec" || name == "functions.wait" {
		return true
	}
	if tool, found := host.FormalGatesTool(name); found {
		return tool == host.WorkerTool || tool == "workspace" || tool == "submit_semantics" || tool == "confirm_control" || tool == "confirm_native"
	}
	command := strings.TrimSpace(hookCommand(value))
	if strings.HasPrefix(command, "&") && !strings.HasPrefix(command, "&&") {
		command = strings.TrimSpace(command[1:])
	}
	if len(commandSegments(command)) != 1 || len(redirectWriteTargets(command)) != 0 {
		return false
	}
	tokens := executableCommandTokens(command)
	return len(tokens) >= 3 && isFormalGatesExecutableToken(tokens[0]) && tokens[1] == "workflow" && tokens[2] == "worker"
}

// writeTargets resolves the targets a tool call states. A file tool names its
// file and a patch its files; any other tool is read as the shell command it
// carries. What a started program writes is not stated and has no target here.
func writeTargets(input writeBlockPayload, command string) (targets, vcsTargets []string) {
	switch strings.ToLower(input.toolName) {
	case "write", "edit", "multiedit", "notebookedit", "multi_edit", "notebook_edit":
		return resolveWritePaths([]string{input.filePath}, input.cwd), nil
	}
	if isPatchTool(input.toolName) {
		return resolveWritePaths(patchTargets(command), input.cwd), nil
	}
	return bashWriteTargets(command, input.cwd)
}

// bashWriteTargets follows cd between the commands of one shell line, so a
// write after cd resolves against the directory it actually runs in.
func bashWriteTargets(command, cwd string) (targets, vcsTargets []string) {
	bindings := map[string]string{}
	for _, segment := range commandSegments(command) {
		for _, match := range powershellAssign.FindAllStringSubmatch(segment, -1) {
			bindings[strings.ToLower(match[1])] = match[2]
		}
		tokens := executableCommandTokens(segment)
		if len(tokens) != 0 && tokens[0] == "cd" {
			// An unknown directory leaves only absolute targets known.
			next := ""
			if len(tokens) == 2 {
				next, _ = resolveWritePath(splitCommandTokens(segment, true)[1], cwd)
			}
			cwd = next
			continue
		}
		var resolved []string
		for _, write := range segmentWriteTargets(segment, cwd) {
			resolved = append(resolved, write.resolve(cwd, bindings)...)
		}
		if isVCSWriteCommand(segment) {
			vcsTargets = append(vcsTargets, resolved...)
		} else {
			targets = append(targets, resolved...)
		}
	}
	return targets, vcsTargets
}

// statedWrite is a path a command names as written. A copy or move also names
// its sources: written to an existing directory, they become entries of it.
type statedWrite struct {
	path    string
	sources []string
}

func statedWrites(paths []string) []statedWrite {
	writes := make([]statedWrite, len(paths))
	for index, path := range paths {
		writes[index].path = path
	}
	return writes
}

// resolve lists the paths the write changes when it runs in cwd. Entries whose
// names the command does not state have no path here.
func (write statedWrite) resolve(cwd string, bindings map[string]string) (paths []string) {
	bound := func(path string) string {
		if name, variable := strings.CutPrefix(path, "$"); variable {
			if value, found := bindings[strings.ToLower(name)]; found {
				return value
			}
		}
		return path
	}
	target, known := resolveWritePath(bound(write.path), cwd)
	if !known {
		return nil
	}
	if info, err := os.Stat(target); len(write.sources) == 0 || err != nil || !info.IsDir() {
		return []string{target}
	}
	for _, source := range write.sources {
		entry, known := resolveWritePath(filepath.Base(bound(source)), target)
		if known && filepath.Dir(entry) == target {
			paths = append(paths, entry)
		}
	}
	return paths
}

// resolveWritePaths keeps the paths that resolve.
func resolveWritePaths(paths []string, cwd string) (resolved []string) {
	for _, path := range paths {
		if target, known := resolveWritePath(path, cwd); known {
			resolved = append(resolved, target)
		}
	}
	return resolved
}

// targetsOutsideRoot reports whether a write has targets and all of them are
// outside the repository root that owns the active run.
func targetsOutsideRoot(targets []string, root string) bool {
	for _, target := range targets {
		if pathWithinRoot(target, root) {
			return false
		}
	}
	return len(targets) != 0
}

func isPatchTool(toolName string) bool {
	toolName = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(toolName)), "functions.")
	return toolName == "apply_patch" || toolName == "applypatch"
}

// hookToolInputText returns a freeform tool input such as a native patch.
func hookToolInputText(value any) string {
	if object, ok := value.(map[string]any); ok {
		if text, ok := object["tool_input"].(string); ok {
			return text
		}
	}
	return ""
}

// patchTargets lists the files a native patch adds, updates, deletes or moves to.
func patchTargets(patch string) []string {
	var targets []string
	for _, line := range strings.Split(patch, "\n") {
		for _, header := range []string{"*** Add File: ", "*** Update File: ", "*** Delete File: ", "*** Move to: "} {
			if path, found := strings.CutPrefix(strings.TrimSpace(line), header); found {
				targets = append(targets, path)
			}
		}
	}
	return targets
}

// normalizeHostPath 在 Windows 上把 POSIX 风格绝对路径（/c/Users/...）归一化成盘符
// 路径（C:/Users/...）：filepath.IsAbs 在 Windows 上不认 /c/ 前缀，会把它当相对路径
// 误判成仓库内。非 Windows 或不是 POSIX 盘符形态则原样返回。
func normalizeHostPath(path string) string {
	if runtime.GOOS != "windows" || len(path) < 3 || path[0] != '/' || path[2] != '/' {
		return path
	}
	if c := path[1]; (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
		return string(c) + ":" + path[2:]
	}
	return path
}

var powershellEnvironmentPath = regexp.MustCompile(`(?i)\$env:([[:alpha:]_][[:alnum:]_]*)|\$\{env:([^}]+)\}`)

// resolveWritePath resolves a tool/shell path against the directory it is
// written from. Dynamic shell paths, relative paths from an unknown directory
// and, on Windows, rooted paths of the shell's own file system such as /tmp are
// deliberately unknown rather than guessed; the project boundary only promises
// common normal operations.
func resolveWritePath(path, cwd string) (string, bool) {
	path = strings.TrimSpace(path)
	literal := strings.HasPrefix(path, "'") && strings.HasSuffix(path, "'")
	path = strings.Trim(path, `"'`)
	if !literal {
		path = powershellEnvironmentPath.ReplaceAllStringFunc(path, func(expression string) string {
			match := powershellEnvironmentPath.FindStringSubmatch(expression)
			key := match[1]
			if key == "" {
				key = match[2]
			}
			return "${" + key + "}"
		})
		path = os.Expand(path, func(key string) string {
			if value, found := os.LookupEnv(key); found {
				return value
			}
			return "$" + key
		})
	}
	if path == "" || strings.HasPrefix(path, "~") || strings.ContainsAny(path, "`*?[]{}") || !literal && strings.Contains(path, "$") {
		return "", false
	}
	path = normalizeHostPath(path)
	if !filepath.IsAbs(path) {
		if strings.TrimSpace(cwd) == "" || path[0] == '/' {
			return "", false
		}
		path = filepath.Join(cwd, path)
	}
	target, err := filepath.Abs(path)
	return target, err == nil
}

// pathWithinRoot checks a resolved target's containment in root.
func pathWithinRoot(target, root string) bool {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return true
	}
	// Windows 跨卷路径（例如 C:\repo 下写 D:\outside）无法用 filepath.Rel 比较，
	// 但卷名不同即可确定目标在活动仓库根之外；不要把明确的仓库外写入保守成阻断。
	rootVolume, targetVolume := filepath.VolumeName(rootAbs), filepath.VolumeName(target)
	if rootVolume != "" && targetVolume != "" && !strings.EqualFold(rootVolume, targetVolume) {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(rootAbs), filepath.Clean(target))
	return err != nil || rel == "." || rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// redirectOperatorStart returns the index of the '>' that begins a shell output
// redirection in a token, or -1 if the token is not a redirection. It skips an
// optional fd prefix (digits or &), so ">", ">>", "2>", "2>/dev/null", "&>file"
// are detected, while ordinary path tokens like "out.go" are not.
func redirectOperatorStart(token string) int {
	i := 0
	if i < len(token) && token[i] == '&' {
		i++
	} else {
		for i < len(token) && token[i] >= '0' && token[i] <= '9' {
			i++
		}
	}
	if i < len(token) && token[i] == '>' {
		return i
	}
	return -1
}

// segmentWriteTargets extracts targets only for the simple, common shell
// writes whose destination semantics are unambiguous. A git or svn write
// changes the working copy of the directory it runs in.
func segmentWriteTargets(command, cwd string) []statedWrite {
	tokens := executableCommandTokens(strings.SplitN(command, "\n", 2)[0])
	if isVCSWriteCommand(command) {
		return []statedWrite{{path: "."}}
	}
	if len(tokens) > 1 && strings.EqualFold(filepath.Base(tokens[0]), "sed") && strings.HasPrefix(tokens[1], "-i") {
		args := tokens[2:]
		if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			args = args[1:]
		}
		return statedWrites(args)
	}
	targets := statedWrites(redirectWriteTargets(command))
	if len(tokens) == 0 {
		return targets
	}
	name := strings.ToLower(filepath.Base(tokens[0]))
	if (name == "codex" || name == "codex.exe") && len(tokens) > 1 && tokens[1] == "exec" {
		for index, token := range tokens {
			if (token == "-o" || token == "--output-last-message") && index+1 < len(tokens) {
				targets = append(targets, statedWrite{path: tokens[index+1]})
			}
		}
		return targets
	}
	targets = append(targets, scriptWriteTargets(command, tokens, cwd)...)
	switch name {
	case "tee", "touch", "rm", "mv", "cp", "install":
	default:
		return targets
	}
	var args []string
	skipNextTarget := false
	for _, candidate := range tokens[1:] {
		candidate = strings.TrimSpace(candidate)
		if skipNextTarget {
			skipNextTarget = false
			continue
		}
		if candidate == "" || strings.HasPrefix(candidate, "-") {
			continue
		}
		if op := redirectOperatorStart(candidate); op >= 0 {
			// 跳过重定向算符；目标粘连在本 token（2>/dev/null、>file）时整个 token 跳过，
			// 纯算符（> / >> / 2>）时还要跳过下一个 token（分离的重定向目标）。
			j := op
			for j < len(candidate) && candidate[j] == '>' {
				j++
			}
			if j >= len(candidate) {
				skipNextTarget = true
			}
			continue
		}
		args = append(args, candidate)
	}
	if name == "tee" || name == "touch" || name == "rm" {
		return append(targets, statedWrites(args)...)
	}
	if len(args) < 2 {
		return targets
	}
	sources, destination := args[:len(args)-1], args[len(args)-1]
	if name == "mv" {
		targets = append(targets, statedWrites(sources)...)
	}
	return append(targets, statedWrite{path: destination, sources: sources})
}

func denyWrite(reason string) host.HookDecision {
	return host.HookDecision{
		Decision:                 "block",
		Reason:                   reason,
		Permission:               "deny",
		PermissionDecision:       "deny",
		PermissionDecisionReason: reason,
	}
}

// isRegisteredArtifact reports whether the edited file path (absolute, or
// relative to the repo root / cwd) matches one of the active run's registered
// IntakeConfirmationReceipt.Artifacts paths (relative to the repo root).
func isRegisteredArtifact(filePath, repoRoot string, artifacts []string) bool {
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return false
	}
	filePath = filepath.Clean(filePath)
	// 绝对路径转为仓库相对路径，已有相对路径直接用于登记匹配。
	if repoRoot != "" {
		if filepath.IsAbs(filePath) {
			if rel, err := filepath.Rel(repoRoot, filePath); err == nil {
				filePath = rel
			}
		}
	}
	filePath = filepath.ToSlash(filePath)
	for _, artifact := range artifacts {
		if filepath.ToSlash(strings.TrimSpace(artifact)) == filePath {
			return true
		}
	}
	return false
}

// mainAgentWriteBlocked classifies resolved targets within the active root.
func (scope runScope) mainAgentWriteBlocked(write hookWrite) bool {
	for _, target := range write.worktrees {
		if pathWithinRoot(target, scope.root) {
			return true
		}
	}
	for _, target := range write.files {
		if pathWithinRoot(target, scope.root) && !isRegisteredArtifact(target, scope.root, scope.artifacts) && isCodeOrRunStatePath(target) {
			return true
		}
	}
	return false
}

// isCodeOrRunStatePath classifies direct writes protected by the main-agent wall.
func isCodeOrRunStatePath(path string) bool {
	lower := strings.ToLower(filepath.ToSlash(strings.TrimSpace(path)))
	if lower == "" {
		return false
	}
	return strings.Contains(lower, ".gates") || codeFileExtensions[strings.ToLower(filepath.Ext(lower))]
}

var codeFileExtensions = map[string]bool{
	// 源码
	".go": true, ".py": true, ".js": true, ".ts": true, ".jsx": true, ".tsx": true,
	".java": true, ".c": true, ".h": true, ".cc": true, ".cpp": true, ".hpp": true,
	".cs": true, ".rs": true, ".rb": true, ".php": true, ".swift": true, ".kt": true,
	".kts": true, ".scala": true, ".dart": true, ".lua": true, ".sql": true,
	".proto": true, ".m": true, ".mm": true, ".vue": true, ".svelte": true,
	// 脚本
	".sh": true, ".bash": true, ".zsh": true, ".ps1": true, ".bat": true, ".cmd": true,
	// 构建 / 清单（影响编译与产物）
	".mod": true, ".sum": true, ".toml": true, ".yaml": true, ".yml": true,
	".json": true, ".xml": true, ".lock": true, ".gradle": true, ".bzl": true,
	".mk": true, ".hcl": true, ".tf": true,
}

// commandSegments keeps quoted arguments intact while separating native shell
// command boundaries. Each segment retains the original command bytes.
func commandSegments(command string) []string {
	segments := []string{}
	start := 0
	var quote byte
	for index := 0; index < len(command); index++ {
		char := command[index]
		if quote != 0 {
			if char == quote {
				quote = 0
			}
			continue
		}
		if char == '\'' || char == '"' {
			quote = char
		} else if char == '<' && strings.HasPrefix(command[index:], "<<") {
			if end := heredocEnd(command, index); end > index {
				index = end - 1
			}
		} else if char == ';' || char == '|' || char == '&' || char == '\n' {
			segments = append(segments, command[start:index])
			start = index + 1
		}
	}
	return append(segments, command[start:])
}

// executableCommandTokens uses the shared quote parser and the existing native
// execution prefixes; arguments after the executable remain arguments.
func executableCommandTokens(command string) []string {
	tokens := splitCommand(command)
	for len(tokens) != 0 {
		prefix := strings.ToLower(filepath.Base(tokens[0]))
		switch prefix {
		case "sudo", "env", "command":
			tokens = tokens[1:]
		default:
			return tokens
		}
		for len(tokens) != 0 && (strings.HasPrefix(tokens[0], "-") || strings.Contains(tokens[0], "=")) {
			option := tokens[0]
			tokens = tokens[1:]
			if prefix == "sudo" && option == "-u" && len(tokens) != 0 {
				tokens = tokens[1:]
			}
		}
	}
	return tokens
}
