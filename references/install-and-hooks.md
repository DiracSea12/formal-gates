# 安装与 Hook

这份参考用于包维护、安装、hook 和 canary。流程怎样使用见 [SKILL.md](../SKILL.md) 和[正式流程公共合同](formal-flow.md)。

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
检查不需要实机 AI host 的包、流程、hook 决策和安装行为；Cursor、ZCode、WorkBuddy 和 Devin 的安装
不能把运行命令的权限交给独立会话，流程检查只走产品审与技术审。这两个命令都不是独立审查
或正式 Seal 结果。

职责、公共审查契约和质量门的 MD 属于可编辑运行输入。直接修改当前安装目标内的
`prompts/actions/*.md`、`prompts/shared/*.md`、`prompts/reviewer-base.md` 或 `gates/*.md` 后，新签发职责读取修改；
原签发任务保留其冻结材料。其他程序载荷只在安装（含升级、修复和 `package validate`）时与
启动新的正式 run 时完整核对，运行期间只核对登记的安装身份；安装来源仍验证完整发布内容。
安装身份覆盖 `package_parts` 声明的内容及安装器写入的宿主配置、驱动；宿主另行生成的
文件不改变登记摘要。项目运行时文件发现仍包含这些生成文件，避免将其纳入业务改动。
重新安装使用原安装收据中的发布文件摘要辨别本地修改：单方本地修改保留，双方修改、
本地修改文件被删改名或缺少基线时列出准确冲突并停止，`--force` 不代替用户选择。
编辑位置、生效时间和冲突处理见[编辑职责提示词](user-configuration.md#编辑职责提示词)。

## 原生安装

从当前源码构建后，可直接安装本地包。用 `bin/formal-gates install --print-launcher --host <host> --scope <scope>`
查询对应的稳定启动器。项目级安装的查询与安装都加上 `--project <项目路径>`。
首次安装时，把构建出的 `bin/formal-gates` 复制到查询结果的位置，再用该启动器执行
`install --source <本地包目录> --host <host> --scope <scope>`。
升级已有安装时，调用本地候选的 `bin/formal-gates` 执行
`install --source <本地包目录> --host <host> --scope <scope> --binary-target <已登记的稳定启动器> --force`。
原登记有发布目录时，加上 `--release-root <已登记的发布目录>`。
Windows 的文件名为 `formal-gates.exe`。

安装与卸载事务会先检查所替换运行时及共用 launcher 的未结束 run，仅阻止仍持有当前安装凭据的运行，列出原状态路径并以
`INSTALL_ACTIVE_RUN` 默认拒绝重新安装；`--force` 不绕过此保护。项目修改可在原 run 内通过返修或需求变更接纳。

活动 run 需要插件程序修复时，请使用已构建的本地候选发起受控升级；`install.bat`、`install.ps1` 是发布版本下载入口，不会安装本地工作树。PowerShell 示例：

```powershell
$candidate = '<本地候选目录>'
& "$candidate/bin/formal-gates.exe" install --source $candidate --host claude --scope global --project '<项目目录>' --binary-target '<已登记的稳定启动器路径>' --force --upgrade-runs
```

macOS/Linux 对应调用 `$candidate/bin/formal-gates`，其余 CLI 参数相同。路径应与原安装匹配。
已有安装的启动器和发布包目录以注册记录中的 `launcherPath` 和 `releaseRoot` 为准。
用 `formal-gates registry show --path <用户主目录>/.formal-gates/registry.json` 查看。
原登记有发布目录时，加上 `--release-root <已登记的发布目录>`。

无交互终端时命令返回绑定候选包、安装目标和受影响 run 的 `installationCandidate`；说明影响并取得用户在对话中的明确决定后，以同一项目根和候选编号调用 `confirm_conversation` 的 `installation` 参数，或用 `confirm_control` 请求原生确认。真实交互终端仍可按提示输入 `upgrade`。拒绝、取消或候选变化不改安装和 run；无活动 run 的普通安装不要求确认。

确认后，事务安装候选包，并将绑定被替换安装的未结束父／子 run 及未完成启动重新绑定到新安装代际。
run 的冻结包身份、任务材料、已签发执行及原生生命周期证据保持原内容；重新打开原 run 后沿原 Drive 与恢复路径继续。
已经打开的旧进程写入仍受旧凭据隔离，须重新打开原 run；宿主可重新连接控制 MCP 后继续。
安装 journal 同时保护运行准入绑定与安装文件，中断或失败由原安装恢复事务一并回滚，不手工改写状态或凭据。
候选版本不支持原状态 schema／定义，或缺少兼容检查入口时，以 `INSTALL_UPGRADE_INCOMPATIBLE` 拒绝，保留原安装与 run；
可选择提供兼容修复版本，或明确终止流程并完成收尾后再安装。卸载与会移除旧准入身份的 bootstrap 仍拒绝活动 run；
仅核验并保留同一安装身份的 bootstrap 不替换运行时。已失效凭据不阻止安装，也不恢复失效 run 的写权限。

```bash
./install.command --version vX.Y.Z --host <host> --scope global --force
./install.command --version vX.Y.Z --host <host> --scope project --project <project> --force
# Windows: install.bat -Version vX.Y.Z ...

$HOME/.local/bin/formal-gates uninstall \
  --host <host> --scope global

$HOME/.local/bin/formal-gates uninstall \
  --host <host> --scope project --project <project>
```

安装器复制一份运行时包，包含 `SKILL.md`、CLI、`prompts/`、`gates/` 和所维护的参
考文档。它默认配置所选 host 的 formal-gates 命令和写墙 hook。既有的无
关 hook 条目会被保留，并在适用的 host 指导文件中维护最新的受理规则。只有当 host 的 hook 配置和受理规则都必须逐字节保持不变时，才使用
`--skip-hooks`。该选项保留外部 hook、控制 MCP 和指令文件的字节。有效安装仍有自有 hook
登记时，安装事务会从同一候选包发布驱动，恢复缺失的文件并保持现有宿主配置可加载。

Codex、Cursor、ZCode、WorkBuddy 和 Devin 同一安装事务还登记 `formal-gates` 控制 MCP，命令是固定 stable launcher
加 `workflow serve --package-root <安装包根>`，不冻结项目 root。Codex 写所选作用域的 `.codex/config.toml` 自有区块，
其中 `tool_timeout_sec` 未设置时写入 86400，ZCode 条目的 `timeoutMs` 未设置时写入 86400000，让 `drive` 可以长时间等待，用户已设的值保留；
Cursor 写所选作用域的 `.cursor/mcp.json` 的 `mcpServers` 自有项，供桌面和 CLI 读取；
ZCode 全局写 `.zcode/cli/config.json`、项目写 `.zcode/config.json` 的 `mcp.servers` 自有项；
Devin 写 Devin 配置目录下 `mcp_config.json` 的 `mcpServers` 自有项。
WorkBuddy 项目级写当前生效的 `.mcp.json` 或 `mcp.json`，全局同时写 CodeBuddy CLI 的生效配置
与 WorkBuddy Desktop 的 `$WORKBUDDY_CONFIG_DIR/mcp.json`（默认 `~/.workbuddy/mcp.json`）。
无关配置与服务器保留；名称已被其他命令占用时安装拒绝覆盖。`--skip-hooks` 同时跳过此注册。
卸载删除自有项及只由安装器创建的空配置文件，故障恢复沿同一安装 journal，不留下配置备份。

Claude Code 安装目标同时是一个插件目录：安装器写入 `.claude-plugin/plugin.json`、以
`${CLAUDE_PLUGIN_ROOT}` 为包根调用同一 `workflow serve` 的 `.mcp.json`，以及 `hooks/hooks.json`
和原生 worker 模块 `hooks/native_worker.js`。Codex 安装目标写入 Code Mode driver
`native_worker.js`；`program_source` 工具返回同一份随包 driver 源码。Codex 0.178.0 默认不向 Code Mode 开放子代理工具，主会话派发 Codex 子代理前，须由用户在 Codex 的 `config.toml` 中设置 `[features.multi_agent_v2]` 的 `non_code_mode_only = false` 并新开会话，安装器不修改此项。DSH global 的 Cordis 插件从同一控制服务发现工具。
三个宿主驱动（Claude `internal/validate/claude_worker.js`、Codex `internal/validate/codex_worker.js`、
DSH `internal/validate/dsh_plugin.mjs`）都在 `package_parts` 中声明，安装器从已通过不可变包回执的候选包读取其字节并原样写入宿主加载路径；
字节与回执不符或候选包缺少驱动时，在写入任何安装位置前拒绝。Codex driver 另由程序内嵌供 `program_source` 返回，包校验要求内嵌副本与包内源码一致。

启动、推进和用户决定的规则见[启动与 run 控制](formal-flow.md#启动与-run-控制)，工具权限怎样询问和记录见[展示与表单](formal-flow.md#展示与表单)。安装器不修改用户的安全策略。
Codex 配置字段的含义见 [Codex 配置参考](https://learn.chatgpt.com/docs/config-file/config-reference)。

沙箱里的 CLI 无权读取用户配置或登记时，改用当前主会话的 MCP 工具：[`settings`](user-configuration.md) 查询配置与执行选项，`precheck_intake` 预检，`drive` 续跑，`workflow_next` 读取运行。不用修改权限或切换用户目录。

同一 `workflow serve` 服务还发布 `configure` 工具，不新增独立 MCP 配置。
安装后须通过宿主实际的工具发现确认它可见；已有连接可能需要重新连接才能刷新工具列表。
`configure` 打开配置面板并返回窗口结果。没有配置面板时，用 `settings` 和对话入口修改同一配置库。面板保存对哪些决定生效，见[用户专属控制](formal-flow.md#用户专属控制)。

Devin 3000.3 及以上版本复用同一安装事务、通用写入拦截 hook 和 `workflow serve`，
不新增审批界面。项目 skill 位于 `.devin/skills/formal-gates`，规则位于 `AGENTS.md`；
全局使用 Devin 原生配置目录（Windows 为 `%APPDATA%/devin`，其他系统为
`$XDG_CONFIG_HOME/devin` 或 `~/.config/devin`）。hook 合并到 `config.json`，
控制 MCP 写入独立 `mcp_config.json` 的 `mcpServers`，由 Devin 展示原生审批：
`confirm_control`/`confirm_native` 经 Devin 自身工具调用权限提示放行，
到达服务的调用表明该次工具许可已通过，收据记 `"confirmation": "host-permission"`。`devin -p`（print/headless）或 Devin
策略自动放行的权限模式（如 smart/bypass）下，宿主可能不经真人提示直接放行调用，收据同样记 `host-permission`。
Devin 原生配置按 local、project、user 的优先级逐层覆盖；项目
`.devin/mcp_config.local.json` 的同名服务器会覆盖 project/user 项，安装器不改这些用户自有覆盖项。
当前只接受严格 JSON；带注释的 JSONC 配置会拒写并保持原字节。
Devin 已登记为原生执行平台：独立运行器只启动 `<devinExecutable> acp` 子进程，作为 ACP
客户端建立或恢复会话，沿 CLI 已有账户执行；模型目录按原生家族和规格展示。Devin 未声明
transcript 用量解析器，只保留原生终态中的 usage 证据。

DSH global 的既有 Cordis 插件从同一控制服务发现工具合同。DSH 的原生 `tools/pre-execute`
先按当前代理的权限处理 allow、ask、deny 和取消，只有获准的工具才进入插件执行；插件复用这个
权限决定，不增加第二个问题，收据记 `host-permission`。启动工具消费本次路线/配置选择中的启动决定。
用户拒绝或 `never` 策略自动拒绝时，只有 DSH 明确返回 `ApprovalError`（`APPROVAL_REJECTED`）且原权限请求提供单次拒绝选项，子代理才会收到拒绝答复。
DSH project 不加载 home 插件，需要此集成时使用 global。

ZCode 作主会话时，须先在 ZCode“设置 → MCP 服务器”里信任本项目的 `formal-gates` 工具，否则 ZCode 不启动它，也弹不出配置选择。
项目级安装还须在“设置 → 钩子”里信任 `formal-gates` 的两条 hook，否则写入拦截和[结束回合时的续接](#回合结束时续接流程)都不生效。
信任后再点一次“新建任务”：ZCode 打开项目时已经建好一个会话，它不会加载之后才信任的工具和 hook，页面也没有提示。

WorkBuddy、Cursor 的原生确认窗口尚未在真实主会话中验证。
在 Cursor、ZCode、WorkBuddy 或 Devin 中控制流程时，由同一平台执行的节点另开独立会话，不是主会话的子代理。
独立会话使用该平台自己的执行程序和登录，与它给其他主会话当执行平台时相同。主会话的命令权限不会带过去：
审查、开发计划、QA、质量门和验证取舍可以执行，开发、返修和合并冲突处理报告 `HOST_PERMISSION_UNAVAILABLE`。

只有带 `--force` 时，安装才会替换一个已存在的 formal-gates 目标。它不得把另一个
host 的全局安装当作回退。

Git 源码归档保留包清单引用的当前需求文件，历史验收材料继续存放在仓库。
引导文件 `install.command` 和 `install.bat` 会下载匹配的 release 源码与二进制、
校验已发布的 checksum、组装本地包。用已校验的候选查询所选目标的稳定启动器，把 binary
首次放到该位置，再由该 launcher 调用唯一原生安装事务。已有 launcher 的 `--force` 引导安装由已校验发布包内的
实际 `bin/formal-gates` 执行同一原生事务，由候选发布持有其内嵌宿主载荷。原 journal
在替换前保存原 launcher。事务同时提交准入记录和回执。使用 `--upgrade-runs`
（Windows 为 `-UpgradeRuns`）且程序返回 `installationCandidate` 时，脚本保留已校验的候选包，
供原确认入口继续使用。当前脚本要求所选发布版本支持 `install --print-launcher`
与原生安装事务。安装早期版本如 `v0.1.0` 时，使用同一版本发布的安装脚本。
源码 binary 不接受普通安装、
bootstrap、卸载或 workflow 写入；引导脚本不备份或覆盖既有 launcher。
既有 launcher 与已校验发布字节不同时，未指定 `--force` 的引导安装在原生事务前拒绝升级；
字节相同的 launcher 仍由原生事务检查 release 与 host 目标是否允许写入，目标已存在时需指定 `--force`。

## 安装位置

典型的全局目标是：

- Claude Code：`~/.claude/skills/formal-gates`
- Codex：`~/.codex/skills/formal-gates`
- Cursor：`~/.cursor/formal-gates`
- DeepSeek Harness 全局安装位于所选配置目录下的 `skills/formal-gates`，目录选择规则见下文。
- ZCode：`~/.zcode/skills/formal-gates`
- WorkBuddy：`~/.codebuddy/skills/formal-gates`；项目级使用 `<project>/.codebuddy/skills/formal-gates`。两种作用域均登记控制 MCP 和自有 `CODEBUDDY.md` 指令区块。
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
- DeepSeek Harness 全局使用所选配置目录下的 `AGENTS.md`，项目使用 `<project>/AGENTS.md`。
- ZCode 全局：`~/.zcode/AGENTS.md`；项目：`<project>/AGENTS.md`
- WorkBuddy 全局：`~/.codebuddy/CODEBUDDY.md`；项目：`<project>/CODEBUDDY.md`
- Devin 全局：Devin 配置目录下的 `AGENTS.md`；项目：`<project>/AGENTS.md`

Cursor 全局安装 `~/.cursor/formal-gates` 运行时和 `hooks.json` hook，并在 `~/.cursor/mcp.json`
登记控制 MCP。Cursor 的规则文件只在项目级安装时创建。当前规则直接取自 `SKILL.md` 中
`<formal-gates:host-instructions:start>` 与 `<formal-gates:host-instructions:end>` 之间的
唯一宿主指令区块；安装器把同一区块写入宿主指令文件。重复安装会替换区块内容并把
重复区块收敛为一个，同时保留区块外内容。

从旧版（包括旧 target/bin hook 或旧 marker）升级时，直接从 release 引导脚本加
`--force` 安装；事务只识别并迁移安装器拥有的精确旧 hook 形状，不保留旧 writer 或入口。

DeepSeek Harness 全局安装维护默认沿用已有登记目录。显式设置 `DSH_HOME` 可选择另一目录，独立 CLI 仍优先运行。若有多个全局登记，维护或卸载时用 `DSH_HOME` 指明目标。DSH 控制服务按加载插件的目录选择对应登记，项目安装和显式指定的软件包仍按原有规则优先。

首次全局安装未指定 `DSH_HOME` 时，优先保留检测到的原插件目录。没有原插件时，默认使用独立 CLI 的 `~/.dsh`。如果程序选用了桌面版随附的运行时，则使用系统用户配置目录下的 `dsh-desktop/harness`（Windows 为 `%APPDATA%\dsh-desktop\harness`）。桌面配置目录在当前用户 HOME 之外时，沿用 `~/.dsh`。
所选目录中的 `cordis.patch.yml` 用相对路径加载安装的插件。
插件通过安装器写入的 `plugin/launcher.json` 取得同次登记的稳定启动器。
DSH 不自动加载项目目录
下的补丁文件，所以 `--host dsh --scope project` 只安装 skill 与 `AGENTS.md` 指令，不
写 hook 补丁，需要 hook 集成时使用 global。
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

由插件打开登录页完成的 ZCode 登录存放在 `~/.config/formal-gates/login/zcode`，与用户保存的配置一样，卸载时保留。
不再使用时直接删除这个目录，ZCode 自己的登录不受影响。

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

### 回合结束时续接流程

ZCode 和 Codex 的 `Stop` 事件也运行同一命令。主会话要结束一轮时，如果它控制的流程不必等用户说话就能继续，
命令返回 `decision: "block"`，让主会话再次调用 `drive`：有工作项要交回、有表单待打开，或有执行要等待。
流程已结束、没有流程，或只剩用户在对话里决定的事（包括用户关闭过的表单）时放行。命令只读流程状态。
续接次数由宿主控制：ZCode 每轮最多 3 次，Codex 每轮 1 次。
其他宿主没有这项续接，主会话停下后需要用户说“继续”。Claude Code 由插件在有新进展或提问时唤醒空闲的主会话。

维护时可给同一入口加 `--record-dir <dir>`，保存原始 stdin 字节及该次决策的 provider、
response 与退出码；记录不会重新调用 Hook，也不表示宿主已经阻断。
`canary codex-hook-probe` 只保存载荷，不执行决策。

它从 stdin 接收 host 的 JSON 载荷，并返回与 host 兼容的 allow/block 决策。它是围
绕 formal-gates 命令的护栏，既不是代码质量的证明，也不能替代显式的流程状态检查。

hook 的 write_block 是辅助写隔离，业务推进与接纳由 engine 门禁拥有。它读取当前
engine state 的已签发开发批次、所有者会话、确认材料与已绑定的执行身份，
限制主线程和审查角色直接写代码或 run 状态。开发/返修与
QA 设计角色按已绑定身份工作。自 run 启动起，确认材料（正式需求、方案及纳入的引用文档）
只在该 run 有未决需求修订待办时可写：其他时候，写明目标是确认材料的写入都在写入前被拒绝，
拒绝原因写明文件、run、冻结版本与修改需求的办法；`requirement edit/append/remove` 用同一判定。
程序运行中改动的，下次签发任务或冻结候选时停下，写明文件与恢复办法。
其余角色墙的作用域限定承载活动 run 的仓库根、owner 对话与开发阶段；未进入开发或终态解除。
角色分类是只读投影，不签发任务、不接纳结果、不改变状态。代理职责见 [角色定义](agent-types.md)。

写墙的空间范围只覆盖承载该活动 run 的仓库根，不是进程级或全局文件锁。即使窗口 cwd
仍位于活动仓库，Edit/Write/MultiEdit 与原生补丁的目标明确位于仓库外时也直接放行；Bash 写入
（重定向、tee、touch、rm、mv、cp、install，以及作用于所在目录工作副本的 git/svn/p4
写入）按每段命令实际所在目录解析它写入或删除的路径，跟随同一行里先前的 `cd`，目标均位于
仓库外时同样放行。包含仓库内目标的写入按角色墙处理，避免一条命令同时修改仓库内外时绕过保护；
读不出目标的命令（如运行程序或测试）放行。

安装器配置写墙拦截。Claude Code、Codex、Cursor 和 Devin（`config.json` 的 `PreToolUse`）的 hook，
以及 DSH 的 `tools/pre-execute` 插件事件和 ZCode 的 `PreToolUse`，均使用该决策入口；
WorkBuddy 不写 hook。
ZCode 的 hook 与 MCP 配置同在一个文件：全局 `.zcode/cli/config.json`，项目 `.zcode/config.json`。

引擎将已签发 action 关联到每次原生执行。宿主适配器核验启动、运行及结束的来源后，
引擎在正常执行与恢复时沿同一路径接纳观察，保存在该次执行的原记录中。Seal 或 Abort
后可从终态摘要查保留的记录。实际调用与结果提交见
[正式流程公共合同](formal-flow.md#原生运行时派发)。

维护面的只读核验可使用：

```bash
$HOME/.local/bin/formal-gates lifecycle verify --root <repo> --run-id <id> \
  --dispatch <issued-action-id>
```

同一个 action 有多次执行时，用 `--dispatch <execution-id>` 指定要核验的原执行。
命令显示引擎已接纳的启动和结束事实以及原观察来源。原执行暂时无法观测时返回
`UNAVAILABLE`。当前运行及终态摘要中没有指定执行时返回 `REJECTED`。只有该运行 ID
尚无引擎状态或终态摘要时，才可用原派发 ID 只读核验留存的历史派发日志。原生执行观察与用量
量取各自使用宿主所提供的证据。

Codex hook 维护检查入口：

```bash
bin/formal-gates canary codex-hook --worktree <repo>
```

该入口通过原生 app-server 启动隔离线程，取得真实 thread 身份后，用同一 engine
state/envelope owner 绑定该线程，再启动 turn。维护 MCP 工具 `write` 只接受
`file_path` 为 `marker.go`，隔离工作区和写入内容由程序持有。允许调用时工具会真正写入
`marker.go`；阻断检查使用原有主线程写墙，按调用写明的目标判断。

`PASS` 要求同一 thread/turn 恰有一次目标 `PreToolUse`，原始载荷必须携带 session、
turn、非空 tool_use_id、隔离 cwd、MCP 工具名和该目标；同次 hook 必须保存 Codex
deny 原响应与退出码 0。宿主原 `hook/completed` 必须在同一 thread/turn 报告
`blocked`、来源 `sessionFlags`，并包含与原 deny reason 精确一致的 feedback。
turn 和 client 必须正常完成，且工具处理器未执行、marker 不存在。
仅本地 deny、无关工具载荷、失败的 client/turn 或 marker 缺失都不足以通过。完成但
未调用目标的纯文本 turn 只重试一次，每次调用的证据独立保存；其他失败不重试。

汇总与原 payload/decision、native events、thread/turn 身份及终态保存在工作区
`.gates/tmp/codex-hook-canary/` 的唯一检查目录下；`--keep-temp` 保留隔离工作区。
检查会启动真实模型 turn，执行前先取得用户同意。

检查的结论只适用于所测的宿主和安装副本；配置文件或直接运行 `hook decide` 只能说明本地判定。
`FAIL` 表示本次没有证明自动拦截，不等于客户端没有 hook 能力。自动拦截未被证明时，
`formal-gates workflow` 命令仍是该运行的正常控制入口。

## 候选包检查

测试候选版本时，把该确切源码安装进测试项目，并记录两个路径：

```text
source: <candidate>/formal-gates
installed: <test-project>/<host-path>/formal-gates
```

普通安装提交准入记录和回执后，固定 stable launcher 可执行 `workflow start`。
需要从冻结的已安装 artifact 重新核验并登记准入时，使用 `install --bootstrap` 维护入口。
bootstrap 只登记 target、host、project/state/resource
root、runtime sibling、epoch/generation 和 lease/token，并写 bootstrap receipt；它不创建
workflow state。registry 不存在时允许这一次创建，已有记录缺失、冲突或无法对账时只留下
disabled/`UNREGISTERED_INSTALL` receipt 并停止。候选 binary 和裸旧绝对 binary 都不能执行
bootstrap 或写 stable registry。

安装事务会在每个非幂等边界持久化同一份 journal，并把完整机器 receipt 写入 registry
旁的 `<registry>.install.json`。Go installer、admission bridge、Shell 和 PowerShell
共享 native owner、install/uninstall lock、registry lock、generation/token 和 recovery
receipt schema。事务的可观察顺序固定为：

```text
candidate-binary package validation against its own source package
  -> lock(admission/install -> registry)
  -> reconcile any unfinished install journal
  -> journal intent + temp/backups
  -> copy manifest-selected native subset + Lstat/realpath/digest validation
  -> match the approved operation, prepare hook/config and run-binding bytes
  -> persist the exact operation and prepared identities before the first switch
  -> switch release/installed target (journal=switched)
  -> actual installed-binary package validation + --version smoke
  -> hook/managed-rule writes + stable-launcher publication
  -> actual stable-launcher --version smoke
  -> publish registry, precise run bindings and install receipts
  -> journal committed + cleanup
```

这里的 post-switch 指 release/installed target 已切换但公共 pointer/config 和 registry 尚未
提交；候选自身 CLI 核其包合同，native owner 按同一 manifest 核复制集合与字节。
source 与 target 分别由各自包内 binary 执行 package validation；实际 installed binary
执行 `--version` smoke。hook/规则写入后发布固定 launcher，并从其实际路径执行
`--version` smoke，通过后提交 registry。Unix 原子替换 launcher。Windows 将完整新 exe
暂存到同目录，并在同一 journal 中记录暂存和清理路径。有旧 exe 时先为原映像建立同卷
NTFS 硬链接，再一次替换固定路径的目录项。中断发生在替换前时，固定入口仍是旧 exe，
接续时复用指向原映像的硬链接；替换后固定入口已是原确认的新版，仍在运行的旧进程继续
使用原映像。开始、推进或重新连接工作流时，固定入口读取原 journal 完成接续。已有的
旧格式 journal 仍可由 native owner 恢复，其中可能记录已搬走旧 exe 的清理路径。
Windows 仍被进程映射的旧 exe 由一次性系统 PowerShell 进程在原调用者退出后删除；它
沿用同一 journal 和安装锁，核对事务身份，只删除 journal 列出的专属路径。直接 CLI
安装、回滚和卸载共用这条清理路径；未清理完时保留 journal，清理错误写入 journal
事务目录内的 `cleanup.error.log`。清理进程不持有调用者的输出管道。其他会话仍映射退休
文件时，后续从固定入口开始、推进或重连即可在原安装锁下继续清理。已提交的清理不妨碍
原运行接纳。
候选在切换前取消或校验失败时，安装器放弃暂存。切换后候选在真实安装路径的校验或 smoke
失败时，原事务恢复旧字节并记录失败。已签发的操作因进程中断时，原安装事务按实际树和文件
身份继续缺失步骤。发布注册前若用户修改了宿主钩子、控制配置或规则，安装器从当前文档重新
合成已批准的插件配置，保留用户修改，并在同一 journal 中保存该次更新的原字节和准备内容。
格式错误时报告实际配置路径，保留用户文件并回滚安装。注册、运行重绑定和收据发布开始后，
写入失败时保留原发布内容以供接续。不可变安装文件与原备份及预备内容均不一致时，报告冲突
并保留现场。receipt 至少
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

兼容升级中断后，原稳定启动器启动服务或推进运行时先接续同一安装事务。已经切好的安装树和
已经发布的文件保留原身份，已接受的升级决定继续有效。查看或查询运行状态时只报告待接续。
安装校验失败的回滚记录留在 `<registry>.transaction.json.failure.json`，不含已签发发布
内容的旧事务沿原回滚路径记录 `<registry>.transaction.json.receipt.json`。脚本不得自行
删除 release、切换 pointer 或写 registry。

## Release 边界

CI 流程构建 Windows、macOS 和 Linux 二进制、portable-canary 输出和 SHA256
checksum 文件，并可以把它们附加到 GitHub Release。checksum 说明下载到的字节与已
发布的 CI 产物一致。它们不提供签名、attestation、provenance、registry、
marketplace 或 `npx` 分发路径。
