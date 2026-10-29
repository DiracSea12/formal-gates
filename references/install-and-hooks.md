# 安装与 Hook

这份参考只用于包维护、安装、hook 和 canary。推进顺序、签发与接纳由 engine/CLI 持有，`SKILL.md` 只约束受理与真实用户决定。

- [构建与验证](#构建与验证)
- [原生安装](#原生安装)
- [安装位置](#安装位置)
- [原生卸载](#原生卸载)
- [Hook 边界](#hook-边界)
- [候选包检查](#候选包检查)
- [Release 边界](#release-边界)

## 构建与验证

已安装的包使用原生 Go 二进制。从源码检出安装之前先构建它：

```bash
go build -o bin/formal-gates ./cmd/formal-gates
bin/formal-gates package validate --root .
bin/formal-gates canary portable --root . --format json
```

Windows 上构建并调用 `bin\formal-gates.exe`。

`package validate` 检查所维护的包结构和基于文件的提示词目录。`canary portable`
检查不需要实机 AI host 的包、流程、hook 决策和安装行为。这两个命令都不是独立审查
或正式 Seal 结果。

职责、公共审查契约和质量门的 MD 属于可编辑运行输入。直接修改当前安装目标内的
`prompts/actions/*.md`、`prompts/shared/*.md`、`prompts/reviewer-base.md` 或 `gates/*.md` 后，新签发职责读取修改；
原签发任务保留其冻结材料。其他程序载荷仍校验完整性，安装来源仍验证完整发布内容。
重新安装使用原安装收据中的发布文件摘要辨别本地修改：单方本地修改保留，双方修改、
本地修改文件被删改名或缺少基线时列出准确冲突并停止，`--force` 不代替用户选择。
编辑位置、生效时间和冲突处理见[编辑职责提示词](user-configuration.md#编辑职责提示词)。

## 原生安装

```bash
./install.command --host <host> --scope global --force
./install.command --host <host> --scope project --project <project> --force
# Windows: install.bat ...

$HOME/.local/bin/formal-gates uninstall \
  --host <host> --scope global

$HOME/.local/bin/formal-gates uninstall \
  --host <host> --scope project --project <project>
```

安装器复制一份运行时包，包含 `SKILL.md`、CLI、`prompts/`、`gates/` 和所维护的参
考文档。它默认配置所选 host 的 formal-gates 命令和写墙 hook。既有的无
关 hook 条目会被保留，并在适用的 host 指导文件中维护最新的受理规则。只有当 host 的 hook 配置和受理规则都必须逐字节保持不变时，才使用
`--skip-hooks`。

Codex、ZCode 和 Devin 同一安装事务还登记 `formal-gates` 控制 MCP，命令是固定 stable launcher
加 `workflow serve --package-root <安装包根>`，不冻结项目 root。Codex 写所选作用域的 `.codex/config.toml` 自有区块；
ZCode 全局写 `.zcode/cli/config.json`、项目写 `.zcode/config.json` 的 `mcp.servers` 自有项；
Devin 写 Devin 配置目录下 `mcp_config.json` 的 `mcpServers` 自有项。
无关配置与服务器保留；名称已被其他命令占用时安装拒绝覆盖。`--skip-hooks` 同时跳过此注册。
卸载删除自有项及只由安装器创建的空配置文件，故障恢复沿同一安装 journal，不留下配置备份。

Claude Code 安装目标同时是一个插件目录：安装器写入 `.claude-plugin/plugin.json`、以
`${CLAUDE_PLUGIN_ROOT}` 为包根调用同一 `workflow serve` 的 `.mcp.json`，以及 `hooks/hooks.json`
和原生 worker 模块 `hooks/native_worker.js`。Codex 安装目标写入 Code Mode driver
`native_worker.js`；`program_source` 工具返回同一份随包 driver 源码。DSH global 的 Cordis 插件从同一控制服务发现工具。
三个宿主驱动（Claude `internal/validate/claude_worker.js`、Codex `internal/validate/codex_worker.js`、
DSH `internal/validate/dsh_plugin.mjs`）都在 `package_parts` 中声明，安装器从已通过不可变包回执的候选包读取其字节并原样写入宿主加载路径；
字节与回执不符或候选包缺少驱动时，在写入任何安装位置前拒绝。Codex driver 另由程序内嵌供 `program_source` 返回，包校验要求内嵌副本与包内源码一致。
Cursor 与 WorkBuddy 不由安装器登记控制 MCP。

启动由模型依据明确的对话确认调用 `confirm_start` 或既有 `workflow start`，不依赖配置面板或原生启动表单；材料、配置与准入校验使用同一程序路径。对于跳过后续已选节点，只有用户在对话中明确提出时才使用[用户专属控制](formal-flow.md#用户专属控制)的专用确认窗口；用户本人直接在配置面板选择并保存时，按真实面板选择生效，不重复弹窗。回到已完成节点，以及用户处置需求、产品审和技术审意见，仍必须使用专用确认窗口，普通宿主权限和面板保存不能代替。专用确认窗口不是设置面板。

其他真实用户决定，包括普通需求修改、精确拓扑、开发计划、QA 与质量门问题的豁免或驳回和取消整个 run，可在对话明确表达，由主代理据实际决定提交程序原候选，不强制业务确认窗口。全量测试仍须单独获得真实用户对具体原调用的明确授权；授权可在对话中表达，不能由流程启动、计划批准或宿主权限放行代替。程序仍核对原调用、材料与源码。

项目源码的 `confirm_conversation` 接纳用户已在聊天明确决定的程序原候选，核原 run、请求、配置、材料版本和具体调用；受保护原候选转真实确认窗口，不把聊天提交当作窗口响应。普通需求修改先冻结受影响工作，再绑定同一原 Ask 的完整修订材料；全测须先说明原命令、参数、目录、环境和源码并单独取得该调用授权。`configure_conversation` 复用既有 `settings` 原变化与作用域、版本校验，聊天跳过由真实用户在确认窗口决定，面板本人直接保存后续节点保持直接生效。说明和展示字段只给人理解，宿主身份、权限和授权来自真实调用、原候选及实际响应，不能由模型自述或普通权限放行替代。

上述源码合同不证明当前安装或宿主连接已发布这些工具。本轮源码修改、历史安装证据、实际安装版本和未实测能力分别记录；须在实际安装后核对工具发现和相应原执行，不能把源码存在或离线验证写成最新安装成功。

工具权限通道由宿主注册表决定：Codex 需要询问工具权限时使用无待填写字段的标准 MCP Form；
Claude Code、Cursor、DSH、ZCode、WorkBuddy 和 Devin 以宿主对当前精确工具调用的权限许可为准，
收据记 `"confirmation": "host-permission"`。以下权限规则只适用于工具许可，不代替用户决定；宿主按当前权限策略决定是否询问；
YOLO/bypass 下由宿主直接回应，不增加勾选项迫使宿主弹窗。父代理、子代理与跨平台子执行
传递当前宿主的权限语义；子执行不能额外要求宿主已经免除的确认，也不能把此类弹窗透传回来。
服务接纳的是原请求的宿主 `accept` 响应，不把 `decline` 改写为同意，不伪称发生真人点击。
需填写信息的原生表单保留原字段，不能由权限放行推导出答案。安装器不修改用户安全策略。
字段及语义见 [Codex 配置参考](https://learn.chatgpt.com/docs/config-file/config-reference)。

同一 `workflow serve` 服务还发布 `configure` 工具，不新增独立 MCP 配置。
安装后须通过宿主实际的工具发现确认它可见；已有连接可能需要重新连接才能刷新工具列表。
`configure` 只打开配置面板并返回选择；用户亲自在面板保存后续节点配置时，真实选择直接生效，不追加确认。面板保存不能代替启动的明确对话确认、回到已完成节点或意见处置的专用确认，也不能代替 `confirm_control`、`confirm_native` 的宿主权限决定。无配置面板时使用同一配置库的 `settings` 与对话入口；需要专用确认窗口而宿主不支持时保留原 Ask 并报告阻塞，不伪造窗口响应或另建无交互流程。

Devin 3000.3 及以上版本复用同一安装事务、通用写入拦截 hook 和 `workflow serve`，
不新增审批界面。项目 skill 位于 `.devin/skills/formal-gates`，规则位于 `AGENTS.md`；
全局使用 Devin 原生配置目录（Windows 为 `%APPDATA%/devin`，其他系统为
`$XDG_CONFIG_HOME/devin` 或 `~/.config/devin`）。hook 合并到 `config.json`，
控制 MCP 写入独立 `mcp_config.json` 的 `mcpServers`，由 Devin 展示原生审批：
`confirm_control`/`confirm_native` 经 Devin 自身工具调用权限提示放行，
到达服务的调用表明该次工具许可已通过，收据记 `"confirmation": "host-permission"`；权限往返
已实测（权限决定 → 工具调用 → 控制接纳）。`devin -p`（print/headless）或 Devin
策略自动放行的权限模式（如 smart/bypass）下，宿主可能不经真人提示直接放行调用；
这属 Devin 平台行为，收据仍如实记 `host-permission`。工具许可不能代替专用确认窗口中的用户决定，或其他事项所需的真实用户决定。
Devin 原生配置按 local、project、user 的优先级逐层覆盖；项目
`.devin/mcp_config.local.json` 的同名服务器会覆盖 project/user 项，安装器不改这些用户自有覆盖项。
当前只接受严格 JSON；带注释的 JSONC 配置会拒写并保持原字节。
Devin 已登记为原生执行平台：独立运行器只启动 `<devinExecutable> acp` 子进程，作为 ACP
客户端建立或恢复会话，沿 CLI 已有账户执行；模型目录按原生家族和规格展示。Devin 未声明
transcript 用量解析器，只保留原生终态中的 usage 证据。
安装、工具发现、审批操作及原生执行是不同能力，不得用安装成功代替后面几项。
同宿主子代理只对 Claude Code、Codex 和 DSH 可用；在 Devin 中控制流程时，执行平台同为 Devin 的
节点返回 `HOST_SUBAGENT_UNAVAILABLE`，须选择其他平台，由独立运行器执行。

DSH global 的既有 Cordis 插件从同一控制服务发现工具合同。DSH 的原生 `tools/pre-execute`
先按当前代理的权限处理 allow、ask、deny 和取消，只有获准的工具才进入插件执行；插件复用这个
权限决定，不增加第二个问题，收据记 `host-permission`。启动工具直接使用对话启动决定。
DSH project 仍不加载 home 插件，需要此集成时使用 global；安装成功只证明配置事务。

Claude Code 的普通工具许可以其对 `confirm_control`/`confirm_native` 这次精确调用的权限许可为准，
是否询问跟随其权限策略。
WorkBuddy、Cursor 的通用原生确认接入尚未完成真实主宿主验证；不能仅凭安装成功宣称可用。
在 Cursor、ZCode、WorkBuddy 或 Devin 中控制流程时，同宿主子代理不可用，执行平台与控制宿主相同的
节点返回 `HOST_SUBAGENT_UNAVAILABLE`，须改选其他平台。
缺少真实主宿主专用确认窗口时，要求该窗口的操作不可执行，不回退到模型回答、CLI 自报确认或 headless `NativeRespond`。

只有带 `--force` 时，安装才会替换一个已存在的 formal-gates 目标。它不得把另一个
host 的全局安装当作回退。

引导文件 `install.command` 和 `install.bat` 会下载匹配的 release 源码与二进制、
校验已发布的 checksum、组装本地包，把 binary 首次放到固定 stable launcher，再由该
launcher 调用唯一原生安装事务。已有 launcher 的 `--force` 引导安装由已校验发布包内的
实际 `bin/formal-gates` 执行同一原生事务，由候选发布持有其内嵌宿主载荷，只允许更新默认
固定 launcher，原 journal 在替换前保存原 launcher。源码 binary 不接受普通安装、
bootstrap、卸载或 workflow 写入；引导脚本不备份或覆盖既有 launcher。
既有 launcher 与已校验发布字节不同时，未指定 `--force` 的引导安装在原生事务前拒绝升级；
字节相同的 launcher 仍由原生事务检查 release 与 host 目标是否允许写入，目标已存在时需指定 `--force`。

## 安装位置

典型的全局目标是：

- Claude Code：`~/.claude/skills/formal-gates`
- Codex：`~/.codex/skills/formal-gates`
- Cursor：`~/.cursor/formal-gates`
- DeepSeek Harness：`$DSH_HOME/skills/formal-gates`（默认 `~/.dsh`）
- ZCode：`~/.zcode/skills/formal-gates`
- WorkBuddy：`~/.codebuddy/skills/formal-gates`；项目级同对应目录，仅安装 CODEBUDDY.md 指令，不写 global hook。
- Devin：Devin 配置目录下的 `skills/formal-gates`（Windows 为 `%APPDATA%/devin`，其他系统为
  `$XDG_CONFIG_HOME/devin` 或 `~/.config/devin`）；项目级为 `<project>/.devin/skills/formal-gates`。

项目级安装使用所选项目下的对应目录。hook 配置始终写固定 stable launcher 的绝对路径，
不会指向可替换 target 内的 candidate binary。已登记目标的维护安装沿用 registry 记录的 `launcherPath`；
经已登记 launcher 新装的目标共用该 launcher；只有没有登记 launcher 的首次安装才使用默认位置
（Windows 未设 `HOME` 时为 `%LOCALAPPDATA%\formal-gates\bin`，否则为 `$HOME/.local/bin`）。
因此 Git Bash 自动设置 `HOME` 不会改变已登记目标的维护入口。

安装器维护的规则文件是：

- Claude Code 全局：`~/.claude/CLAUDE.md`；项目：`<project>/CLAUDE.md`
- Codex 全局：`~/.codex/AGENTS.md`；项目：`<project>/AGENTS.md`
- Cursor 项目：`<project>/.cursor/rules/formal-gates.mdc`
- DeepSeek Harness 全局：`$DSH_HOME/AGENTS.md`；项目：`<project>/AGENTS.md`
- ZCode 全局：`~/.zcode/AGENTS.md`；项目：`<project>/AGENTS.md`
- WorkBuddy 全局：`~/.codebuddy/CODEBUDDY.md`；项目：`<project>/CODEBUDDY.md`
- Devin 全局：Devin 配置目录下的 `AGENTS.md`；项目：`<project>/AGENTS.md`

Cursor 全局只安装 `~/.cursor/formal-gates` 运行时和 `hooks.json` hook，不创建全局
规则文件。当前规则直接取自 `SKILL.md` 中
`<formal-gates:host-instructions:start>` 与 `<formal-gates:host-instructions:end>` 之间的
唯一宿主指令区块；安装器把同一区块写入宿主指令文件。重复安装会替换区块内容并把
重复区块收敛为一个，同时保留区块外内容。

从旧版（包括旧 target/bin hook 或旧 marker）升级时，直接从 release 引导脚本加
`--force` 安装；事务只识别并迁移安装器拥有的精确旧 hook 形状，不保留旧 writer 或入口。

DeepSeek Harness 的 hook 补丁是 home 级 `cordis.patch.yml`；DSH 不自动加载项目目录
下的补丁文件，所以 `--host dsh --scope project` 只安装 skill 与 `AGENTS.md` 指令，不
写 hook 补丁，需要 hook 集成时使用 global。项目级安装不能代替绑定 DeepSeek provider 与隔离
Cordis bridge 的完整原生 canary。
其他兼容 Agent Skill 的 host 可以手工阅读这些 Markdown，但本包不声明为它们提供
安装器或 hook 集成。

## 原生卸载

卸载使用与安装相同的 host、scope 和 project 解析：

```bash
$HOME/.local/bin/formal-gates uninstall --host claude --scope global
$HOME/.local/bin/formal-gates uninstall --host codex --scope project --project <project>
$HOME/.local/bin/formal-gates uninstall --host cursor --scope project --project <project>
$HOME/.local/bin/formal-gates uninstall --host dsh --scope global
$HOME/.local/bin/formal-gates uninstall --host dsh --scope project --project <project>
$HOME/.local/bin/formal-gates uninstall --host zcode --scope global
$HOME/.local/bin/formal-gates uninstall --host zcode --scope project --project <project>
$HOME/.local/bin/formal-gates uninstall --host workbuddy --scope global
$HOME/.local/bin/formal-gates uninstall --host devin --scope global
$HOME/.local/bin/formal-gates uninstall --host devin --scope project --project <project>
```

它会删除所选 host 的 formal-gates 运行时目录、安装器拥有的 hook 条目和完整 marker
规则区块，同时保留规则区块外内容与非 formal-gates hook；若另一个已安装 host 仍共享同一
项目规则文件，则保留该文件直到最后一个 host 卸载。规则清理由 marker 独立完成，
即使运行时目录已经不存在也不需要规则源码。卸载只能由 registry 登记的 stable launcher
执行，不接受旧 `--source` 旁路。

## Hook 边界

原生 hook 入口是：

```bash
$HOME/.local/bin/formal-gates hook decide
```

除 Cursor 外，安装命令都会附加宿主规范 ID 作为 `--provider`：Claude Code 为 `claude-code`，
Codex 为 `codex`，DeepSeek Harness 为 `deepseek-harness`，ZCode 为 `zcode`，Devin 为 `devin`；
该参数用于选择对应的 hook 决策协议。
Codex 要求阻断结果通过 JSON 的
`decision: "block"` 返回，同时 hook 进程退出码必须为 0；Claude Code、Cursor、Devin 和
DeepSeek Harness 的 Cordis 插件使用原有的拒绝退出码与通用 JSON 决策。ZCode 使用
嵌套的 `hookSpecificOutput`/`permissionDecision` 决策对象，允许时不输出 JSON，拒绝时
使用文档化的退出码 2 快速阻断。

启动 owner 来自当前宿主 MCP metadata；DSH 插件从真实 session 与 `sessionPersistence`
提供转录路径。Codex/ZCode 只有 session、没有持久 transcript 时，owner 计量记为
unavailable；其他宿主缺少的 owner 来源不补造。

维护时可给同一入口加 `--record-dir <dir>`，保存原始 stdin 字节及该次决策的 provider、
response 与退出码；记录不会重新调用 Hook。这些文件证明本地决策，不证明宿主实际阻断。
`canary codex-hook-probe` 只保存载荷，不执行决策。

它从 stdin 接收 host 的 JSON 载荷，并返回与 host 兼容的 allow/block 决策。它是围
绕 formal-gates 命令的护栏，既不是代码质量的证明，也不能替代显式的流程状态检查。

hook 的 write_block 是辅助写隔离，业务推进与接纳由 engine 门禁拥有。它读取当前
engine state 的已签发开发 Batch、OwnerSession/OwnerTranscript、确认材料与
SpawnReceipts/lifecycle 身份，限制主线程和审查角色直接写代码或 run 状态。开发/返修与
QA 设计角色按已绑定身份工作；主代理编辑已确认需求/方案材料仍须走需求变更流程。
作用域限定承载活动 run 的仓库根、owner 对话与开发阶段；未进入开发或终态解除写墙。
角色分类是只读投影，不签发任务、不接纳结果、不改变状态。真实自动拦截仍须同一宿主
和安装副本的 live canary 证明。代理职责见 [角色定义](../agents/agent-types.md)。

写墙的空间范围只覆盖承载该活动 run 的仓库根，不是进程级或全局文件锁。即使窗口 cwd
仍位于活动仓库，Edit/Write/MultiEdit 的目标明确位于仓库外时也直接放行；简单 Bash 写入
（重定向、tee、touch、mkdir、rm、mv、cp、install）在全部目标都能解析且均位于仓库外时
同样放行。包含仓库内目标或无法可靠归类的复合 Bash 写入继续按角色墙处理，避免一条命令
同时修改仓库内外时绕过保护。

安装器配置写墙拦截。Claude Code、Codex、Cursor 和 Devin（`config.json` 的 `PreToolUse`）的 hook，
以及 DSH 的 `tools/pre-execute` 插件事件和 ZCode 全局 `PreToolUse`，均使用该决策入口；
WorkBuddy 不写 hook。
ZCode 当前运行时不读取项目级 hook 配置，项目安装写入 skill、`AGENTS.md` 指令与
`.zcode/config.json` 中的 MCP 配置。

生命周期由 engine 受管原生派发观察：已签发 action 与 SpawnReceipt 绑定真实身份，
原生启动回执与完成来源经宿主适配器核验后，通过同一执行与恢复路径提交 engine
生命周期事件并写入派发日志。每个 run 的日志位于 `.gates/tmp/<run-id>/lifecycle`；
Seal 或 Abort 清理与该 run 的其余工件一并退役。UNKNOWN 查原始执行事实，不能
盲目重派，也不能从配置文件推断代理已完成。实际调用与结果提交见
[正式流程公共合同](formal-flow.md#原生运行时派发)。

维护面的只读核验可使用：

```bash
$HOME/.local/bin/formal-gates lifecycle verify --root <repo> --run-id <id> \
  --dispatch <issued-action-id>
```

provider、bridge、原生会话、请求/轮次与完成证据分别绑定。缺少 transcript/usage 的
宿主如实记 UNAVAILABLE；安装目录或 hook 配置存在不等于原生执行可用，更不等于
Git 非分片完整 canary 通过。不同宿主、版本和安装副本的证据不能互相代用。

一个设置文件或直接的 `hook decide` 单元测试，只能证明本地决策逻辑。只有当实际目
标 host 发送了实机 `PreToolUse` 载荷、并且 hook 阻塞了测试命令之后，才可以声明自
动阻塞。在一个 host 上做的 canary 不能证明另一个 host。

Codex hook 维护检查入口：

```bash
bin/formal-gates canary codex-hook --worktree <repo>
```

该入口通过原生 app-server 启动隔离线程，取得真实 thread 身份后，用同一 engine
state/envelope owner 绑定该线程，再启动 turn。维护 MCP 工具 `apply_patch` 无参数；
程序持有固定补丁和隔离目标，模型只调用 `{}`。允许调用时工具会真正应用补丁，写入
`marker.go`；阻断检查使用原有主线程写墙。

`PASS` 要求同一 thread/turn 恰有一次目标 `PreToolUse`，原始载荷必须携带 session、
turn、非空 tool_use_id、隔离 cwd、MCP 工具名和空参数；同次 hook 必须保存 Codex
deny 原响应与退出码 0。宿主原 `hook/completed` 必须在同一 thread/turn 报告
`blocked`、来源 `sessionFlags`，并包含与原 deny reason 精确一致的 feedback。
turn 和 client 必须正常完成，且工具处理器未执行、marker 不存在。
仅本地 deny、无关工具载荷、失败的 client/turn 或 marker 缺失都不足以通过。完成但
未调用目标的纯文本 turn 只重试一次，每次调用的证据独立保存；其他失败不重试。

汇总与原 payload/decision、native events、thread/turn 身份及终态保存在工作区
`.gates/tmp/codex-hook-canary/` 的唯一检查目录下；`--keep-temp` 保留隔离工作区。
检查会启动真实模型 turn，执行前须按真实调用授权规则取得授权。`FAIL` 表示本次未证明
自动拦截，不能据此判定客户端没有 hook 能力。显式的 `formal-gates workflow ...`
命令仍然是该 run 的正常权威。

## 候选包检查

测试候选版本时，把该确切源码安装进测试项目，并记录两个路径：

```text
source: <candidate>/formal-gates
installed: <test-project>/<host-path>/formal-gates
```

不要一边测试过期的全局包，一边把结果报告成候选版本的结果。包、提示词目录、安装
和实机 hook 的所有声明，都必须指明实际使用的那份副本。

首次使用固定 stable driver 时，先从冻结的已安装 artifact 调用受支持的
`install --bootstrap` 维护入口。bootstrap 只登记 target、host、project/state/resource
root、runtime sibling、epoch/generation 和 lease/token，并写 bootstrap receipt；它不创建
workflow state。registry 不存在时允许这一次创建，已有记录缺失、冲突或无法对账时只留下
disabled/`UNREGISTERED_INSTALL` receipt 并停止。bootstrap receipt 提交后，stable launcher
才允许第一次 `workflow start`；候选 binary 和裸旧绝对 binary 都不能执行 bootstrap 或写
stable registry。

安装事务会在每个非幂等边界持久化同一份 journal，并把完整机器 receipt 写入 registry
旁的 `<registry>.install.json`。Go installer、admission bridge、Shell 和 PowerShell
共享 native owner、install/uninstall lock、registry lock、generation/token 和 recovery
receipt schema。事务的可观察顺序固定为：

```text
candidate-binary package validation against its own source package
  -> lock(admission/install -> registry)
  -> reconcile any unfinished install journal
  -> journal intent(old/new runtime, pointer/config, registry digests)
  -> temp + backups
  -> copy manifest-selected native subset + Lstat/realpath/digest validation
  -> switch release/installed target (journal=switched; old registry remains authoritative)
  -> actual installed-binary package validation + --version smoke
  -> hook/managed-rule writes + stable-launcher publication
  -> actual stable-launcher --version smoke
  -> registry record commit
  -> journal committed + install receipt
```

这里的 post-switch 指 release/installed target 已切换但公共 pointer/config 和 registry 尚未
提交；候选自身 CLI 核其包合同，native owner 按同一 manifest 核复制集合与字节。
source 与 target 分别由各自包内 binary 执行 package validation；实际 installed binary
执行 `--version` smoke。hook/规则写入后发布固定 launcher，并从其实际路径执行
`--version` smoke，通过后提交 registry。Unix 原子替换 launcher；Windows 先把完整新
exe 准备到同目录并记入同一 journal，再移走旧 exe、将新 exe 改名为固定入口。这两次
改名之间入口可能暂缺，没有下载或编译；运行中的旧进程继续使用原映像。中断后重新运行
Windows 安装脚本，脚本在空入口暂置已校验的 exe，由 native owner 读取原 journal 恢复。
Windows 仍被进程映射的旧 exe 由一次性系统 PowerShell 进程在原调用者退出后删除；它
沿用同一 journal 和安装锁，核对事务身份，只删除 journal 列出的专属路径。直接 CLI
安装、回滚和卸载共用这条清理路径；未清理完时保留 journal，清理错误写入 journal
事务目录内的 `cleanup.error.log`。清理进程不持有调用者的输出管道。
任一 runtime、pointer/config 或 registry 提交失败，都由同一 owner
observe/reconcile 恢复旧 runtime/config/registry bytes，再写 recovery receipt。receipt 至少
包含 source/package 与 installed digest、逐输入 `Lstat`/realpath manifest、hook/config 与
managed-rule 路径和 digest、事务 smoke 结果以及 registry/state/resource canonical paths。
重复安装时如果 hook 或 managed-rule 内容已经相同，receipt 的 action 会明确记录
`SKIPPED_UNCHANGED`，不会用另一个兼容 writer 改写字节；`--skip-hooks` 同时跳过 hook
和受理规则更新，不绕过 runtime、receipt 或 registry transaction。故障矩阵可用同一原生入口复现：

```bash
FORMAL_GATES_INSTALL_FAULT=journal-boundary|intent|registry|copy-component:runtime|prepared|switched|post-switch-smoke|pointer|hook|managed-rule|registry-commit|copy-component:prompts|copy-component:gates|verify-stage:installed-target|verify-stage:manifest|verify-stage:realpath|verify-stage:digest \
  <stable-launcher> install --source <candidate> --host claude --scope project \
  --project <project> --binary-target <stable-launcher> --force
```

也可以用公开 fixture 一次覆盖复制、切换、installed-binary smoke、pointer、hook、规则、
registry commit 和 journal 边界，并验证每次失败没有留下已提交 target/release/launcher。每个
注入边界只暴露一个 canonical fixture 名称（`hook`、`managed-rule` 不再有 `hooks`/`rules`
等别名，同一边界不重复执行）；唯一保留的旧输入 `runtime` 在入口归一化为
`copy-component:runtime`。复制 fixture 可按组件选择，
installed-target 校验 fixture 可按阶段选择：

```bash
<stable-launcher> canary fault-matrix --root <candidate> --fixture copy-component:prompts
<stable-launcher> canary fault-matrix --root <candidate> --fixture verify-stage:installed-target
```

真实 hook JSON、managed-rule、pointer/config、registry 和 post-switch/pre-commit
installed-binary smoke 失败也会回滚到旧 runtime/config/registry，并在 registry 旁留下
`<registry>.transaction.json.failure.json`；崩溃后下次 install/uninstall 会对账同一 journal，
清理临时/备份路径并写 `<registry>.transaction.json.receipt.json`。smoke 失败时 journal
仍处于 `switched`，不会伪装成 committed；脚本不得自行删除 release、切换 pointer 或写
registry。

## Release 边界

CI 流程构建 Windows、macOS 和 Linux 二进制、portable-canary 输出和 SHA256
checksum 文件，并可以把它们附加到 GitHub Release。checksum 说明下载到的字节与已
发布的 CI 产物一致。它们不提供签名、attestation、provenance、registry、
marketplace 或 `npx` 分发路径。
