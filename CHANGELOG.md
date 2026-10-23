# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Portable canary 卸载保持用户目录隔离（2026-10-23）

- 改动：各宿主 canary 沿已安装的稳定入口与同一私有环境执行公开卸载，依据真实退出结果及原安装目标继续核 runtime、hook 和宿主指令内容清理；不从父进程用户目录取得设置锁。
- 验证与限制：独立私有安装先复现父进程卸载读取 ambient 设置锁失败，同一目标沿私有环境稳定入口卸载成功。回归持有真实 ambient 配置锁，核全部宿主检查与配置、锁文件原字节；不改实际用户目录、权限、登录或当前安装，不调用外部模型，不推进真实项目 run。

### CLI 受理测试沿用本次原候选与启动前置条件（2026-10-23）

- 改动：测试按本次预检实际发布的位置和身份核原候选，重复预检保留相同材料绑定、产生独立受理身份，并核所有既有候选完整字节不变；清除固定首份和最后一份候选的假设。计划展示与运行时目录隔离夹具通过真实公共预检标记澄清完成、独立选择配置后启动；公共入口列表包含已确认的 select。
- 验证与限制：主代理用原测试复现六项失败，再独立核六项修正用例及六项相关检查通过，保留缺失、无效、过期澄清和缺独立选择的拒绝断言。只改测试及本日志，不修改生产启动校验、材料、状态、权限或登录；未把其他全包失败写成通过。

### 宿主子执行的并发投影与重复领取（2026-10-23）

- 改动：宿主材料选择、调用准备与原生来源观察共用现有写入窗口，领取完成后观察真实当前调用，结果接纳后投影当前材料；完成结果继续接纳该次原目录，不重新选择后续调用。已有真实子执行的观察不依赖当前终端会话，仅锁内确需准备新调用时要求当前真实 caller。同一子执行的重复领取保留原请求字节，避免使已发布的工具事实失去原始证明。
- 验证与限制：原公开观察入口及真实工具读取后的重复领取均先复现再修；覆盖并发投影与领取、重开观察、不同子执行与轮次拒绝、原请求字节、后续读取、提交、观察和结果证明。未新增状态、重签历史证据、改权限、安装或更改活跃 run；CLI 完整检查发现的受理与公开入口契约失败已由原源码复现，另行记录。

### 开发候选与程序检查的提交边界（2026-10-23）

- 改动：开发与适用批次的返修共用完成指引，明确编辑和调用准备完成后提交候选，程序随后冻结源码、运行批准检查并决定批次完成。DoD 与交接区分实现证据和待程序验证项，不把等待检查写成未完编辑，也不宣称尚未执行的检查通过；只读 EDIT 调用准备仍不能提交完成。
- 验证与限制：已有开发／返修渲染回归先核缺失指引，再核诚实候选、真正未完的 CONTINUE、只读准备与原终态路径事实边界；已有引擎检查用例核未收齐真实收据和失败检查都不能完成批次。未改结果 schema、状态或接纳规则，未安装、推进真实 run、提交或调用业务模型。

### 黑盒 QA 优先适用的真实测试平台（2026-10-23）

- 改动：黑盒设计优先选用适合项目且现场可用的真实测试平台或组件，以游戏、Web、移动端、机器人、数据服务和嵌入式为例，仍经产品真实公开入口取证。面板保留工作量、耗时和 token 警告，并建议搭配真实测试平台；节点提示与详情沿同一字段显示。
- 验证与限制：已有真实浏览器 DOM 用例通过，核风险提醒、平台建议、节点与详情同源及白盒不继承；原角色渲染用例通过，另以真实渲染核黑盒设计只注入一次、白盒不注入。不扩执行或工具权限，未安装、未推进活跃 run、未调用业务模型，不宣称模型已遵循新提示。

### Devin 受管工具的独立启动配置（2026-10-23）

- 改动：Devin 通过标准库临时目录承载原生项目本地 MCP 配置，工具回调保持原调用目录，ACP 业务工作区、来源材料、账户环境与原生会话身份保持原值。同工作区的并行调用各有独立配置，正常退出与启动失败清理临时目录；探测和模型目录查询不挂载受管工具。公共 ACP 仅显式区分可选进程启动目录与业务工作区，其他平台默认行为不变。
- 验证与限制：原受管服务直接握手正常；真实无模型并行对照核正确回调，Go 原生进程实验证明正常深调用目录不能直接充当 Windows 启动目录。严格本地配置夹具覆盖并行不同回调与结果、长调用路径、重复构造、账户继承、身份与来源、错误清理、探测及恢复分类；相关 Devin／DSH 检查通过。未安装、未更改账户或权限、未推进活跃 run，未重复调用业务模型，不宣称真实 Devin 双门已通过。

### 原生任务的 QA 命令创作指引（2026-10-23）

- 改动：公共任务渲染删除跨平台通用 Unix 变量提示，明确注册候选目录、ARGV 原参数、实际 Windows／POSIX shell 与变量语法、现场工具和完整套件的真实发现／运行数量。同一指引覆盖原有命令准备职责及 QA 首次缺调用绑定，不扩大任何角色的创作、审批或执行权限。
- 验证与限制：主代理以当前真实 ZCode 原材料独立重渲染，原源码精确重现已签发提示且缺平台／套件约束，修后包含正确约束，原输入、结果 schema 和只读边界保持。11 项已有 worker 合同及 Windows 注册工作区真实进程检查通过；无测试断言修改、新状态或执行旁路。当前实跑安装版本冻结，本项尚未安装或重签发真实模型请求，不宣称模型已遵循新提示或项目完成。

### QA 操作的实际平台与套件入口（2026-10-23）

- 改动：公共操作指引明确注册工作区已提供执行目录，ARGV 不展开 shell 变量；SHELL 按实际 Windows／POSIX 解释器和变量语法编写，选用现场可用工具。完整套件须核真实发现与运行数量，不从命令名称或零退出码推定覆盖。
- 验证与限制：主代理独立复现 Windows 下 Unix 变量命令失败及默认发现零测试，并核对公共执行器的实际 cwd、ARGV 和 shell 归属。仅修正文档，不改已批准操作、不新增实现或重复全量测试；原真实项目已通过引擎正常结束为 ABORTED，替代实跑尚未启动，不宣称完整项目通过。

### 宿主 QA 材料的协议值比较（2026-10-23）

- 改动：宿主子执行的输入核验复用原材料序列化等价判据，避免将可选空列表写盘后省略、读回为空值误判为输入变化。实际任务、执行选择、验证候选与原生命令结果变化仍拒绝；不增加状态、恢复旁路或测试专用业务分支。
- 验证与限制：真实 QA 签发、首次命令准备、材料持久化重开、完整命令输出及实际字段变化负控覆盖；主代理用同一新回归对原源码独立复现失败，再对修复源码执行通过。当前真实项目在安装版本下仍被阻断，尚未完成该项目白盒执行，不能以回归通过代替实跑结果。

### Devin 继承原生 CLI 账户（2026-10-23）

- 改动：Devin 原生执行沿 CLI 已有账户建立或恢复会话，移除额外凭据读取和未经本机服务宣告的认证请求；同时清理公共 ACP 中无其他使用者的认证扩展点。宿主自身返回的认证错误原样保留，不自动登录或生成成功证据。
- 验证与限制：本机原生握手在不发送认证、不调用模型、不更改凭据的情况下成功建立会话；严格协议夹具覆盖环境／文件来源及创建、恢复、无模型探测，核原始身份、选择、结果与拒绝边界。主代理独立核原始失败，并以同一新回归在原源码失败、修复源码通过；相关 Devin／DSH 检查通过，Windows 不支持的原 DSH 夹具照实跳过。当前真实项目的 Devin 双门仍未通过，等待修复版实跑。

### 面板保存到已有配置（2026-10-23）

- 改动：在原“存为新配置”输入、层级和按钮旁增加已有配置下拉框与独立保存按钮，标明真实配置名和项目／用户层级；沿用原保存、覆盖确认和修订冲突路径，不提供内置配置覆盖，不切换草稿或自动保存。
- 交互：刷新保留两组输入、选择及聚焦控件；目标消失保持不可用提示，不能静默改存其他配置。原列表点选保存和新配置保存保留，窄屏自然换行。
- 验证：真实浏览器 DOM 先证实缺少下拉，修后覆盖选择不写入、焦点和输入跨刷新、取消覆盖、实际请求的目标／层级／修订／完整草稿身份、真实用户层持久内容、目标被删除及窄屏边界；原配置库、新建、取消保存与修订冲突用例通过。未调用业务模型、未创建或推进真实项目 run，未运行全量 CI。

### 面板保持打开与显式选择（2026-10-23）

- 改动：删除面板空闲超时关闭、活动计时、对应设置和编辑项，以及超时返回默认配置的分支。浏览器连接正常时，受理和配置库面板持续打开；手动关闭、完成选择、浏览器失联和服务退出仍通过原窗口清理路径处理。
- 兼容：已有配置中的 `panelIdleTimeout` 只读忽略，不重新发布为设置、不迁移写盘；其他未知设置仍报错。面板、CLI、MCP 合同和用户文档统一说明必须显式选择，不因等待自动选路或创建 run。
- 验证：真实 HTTP 心跳与可注入时钟覆盖健康受理跨两小时仍无选择、材料不变及失联取消；真实托管浏览器配合可注入时钟跨十分钟仍存活，显式关闭后清理进程和配置目录。原选择、重复选择、手动关闭、失联、服务退出和修订冲突检查保留；真实浏览器 DOM 验证设置编辑及冲突回退，CLI 与配置加载验证废弃字段兼容。未调用业务模型、未推进真实项目 run，未运行全量 CI。

### 面板当前需求阅读侧栏（2026-10-23）

- 改动：面板增加“当前需求”按钮，可随时展开、关闭只读全文侧栏；显示本窗口受理材料或所选流程当前绑定的正式需求文件、版本与确认状态，完整保留需求和技术方案原文。
- 同步：复用面板两秒刷新节拍读取最新文件；外改版本显示待确认，不改原受理、配置选择或启动条件。内容不变保留正文与阅读位置，切换流程丢弃迟到响应，缺文件显示错误并自动恢复。
- 验证：真实后端与 HTTP 用例覆盖原受理、当前确认绑定变更、外改、CRLF 版本语义及只读边界；桌面和窄屏真实浏览器验证全文、长行、原始 HTML 字面量、选择文本、开关与焦点、滚动保留、异步切换和窗口结束。未调用业务模型或推进真实项目流程。

### Reset 预览绑定请求事务终态（2026-10-23）

- 改动：Reset 请求在统一提交点完成配置应用和事务收尾后，按实际生效的状态生成本次 Ask 的保留与清理预览；完整需求材料和 child 快照沿既有载体保存。确认复用同一预览计算，后续范围变化仍拒绝旧预览，重放和恢复不刷新旧 Ask。
- 验证：主 run 与 child、有无外部材料的八项回归先在原源码实际失败，修后通过；相关 Reset、配置和写入前观察检查通过。原 `TestParentAbortAfterUnconfirmedResetCleansBothChildren` 全文及断言未改，实际完整通过，覆盖未确认 Reset 后父子终止、原资源清理、终态重放与重复恢复；原始输出和状态证据保留在 `.gates/tmp/reset-preview-repair/`。未调用真实业务模型或推进真实项目 run，未运行全套 CI，定时任务保持暂停。

### 启动前需求澄清标记（2026-10-23）

- 受理：明确需求澄清、核对需求与方案、路线草案、选择配置、对话确认启动的顺序。先查上下文与事实，只询问实质缺口，完整明确的需求须说明无需继续提问。
- 启动：显式预检 `--clarification-complete` 在原受理收据记录当前完整材料 digest；公共主 run Start 拒绝缺失、格式错误或过期标记并报告具体原因。普通预览、选路、面板和启动不补标记，普通设置面板不增加限制；child 继承和既有恢复沿原路径。
- 边界：模型负责实际澄清，不新增聊天来源鉴别、真人弹窗、签名或审批系统。

### 受理选择材料归属（2026-10-23）

- 改动：本次受理的选择收据、锁和预检候选复用既有 `.gates/tmp/` 运行材料目录，避免它们被原生版本控制识别为未提交的交付文件；run 内部保留材料目录不变。
- 验证：选路与持久化用例保留原身份、选择前置和证据断言；Perforce 删除交付的原失败路径由主代理独立复核。不增加版本控制过滤规则或平行路径归属。

### P4 测试夹具的独立认证（2026-10-23）

- 改动：隔离 P4 服务初始化真实 fixture 账户密码并登录；每个服务使用独立 tickets 文件，原生调用及重新打开后的执行器显式携带认证，不修改机主登录或降低服务安全设置。
- 验证与限制：本机 P4/P4D 2026.1 下，原版本选择测试的 Git、SVN、P4 全表通过；私有 tickets 缺失负控由原生服务拒绝。原删除交付测试的两个分支均已越过认证，在交付前发现未提交文件而失败，保留原断言及失败证据，未宣称删除交付通过。

### 本次受理配置选择前置（2026-10-23）

- 改动：每次预检发布独立受理身份；面板和独立对话选择统一记录原候选、材料修订与所选配置名。新增 `select_intake` / `workflow select`，无面板时也可明确选择；保存或启用配置、历史选择、默认配置及启动参数都不能代替本次选择。
- 启动：公共主 run 启动在触碰 run 锁或恢复意图前核验本次选择，`confirm_start` 只受理对话启动决定，不补做选择、不增加启动弹窗；子分片继承父级授权，配置继续按名读取当前保存值。对话或终端选择会关闭对应的已开面板。
- 验证：真实公共 Start、CLI/MCP 与面板用例覆盖未选择拒绝、同内容新受理隔离、选择证据持久化、原候选错配、并发启动与恢复；未推进保留的真实 run，未调用业务模型。

### ZCode 桌面账户与模型目录（2026-10-23）

- 改动：复用本机桌面当前账户、原生项目位置和令牌接口配置账户平台，保留原账户密钥格式；查询目录与执行选型分开，不以缺少当前模型阻止枚举。原始身份、家庭与项目作用域贯穿现有凭据助手和原生会话，不保存令牌或虚构目录。
- 验证与限制：真实原生目录返回两个模型及 GLM-5.3 / max，主代理通过独立项目安装和稳定启动器的公开查询退出 0；真实加密存储与本地 HTTP 用例覆盖重复、账户切换和退出后的凭据隔离。没有重新登录或调用模型；Unix 用例只交叉编译，不冒充实际运行。

### Claude 原生启动器兼容与错误展示（2026-10-23）

- 改动：目录查询使用原生安全模式抑制钩子及自定义内容，保留原代理启动器；执行沿原 CLAUDE_CONFIG_DIR 读取设置，MCP 配置改用原生文件参数，避免重复 --settings 和内联 JSON 与启动器冲突。公共查询失败在清理临时目录前保留最多 8 KiB 原生错误。
- 验证与限制：本机原启动器实际返回四个模型，从原生 applied 设置读取默认推理强度；正常及恢复参数、MCP 文件内容、原设置不改及拒绝错误有针对性检查。无业务模型调用，不改变代理、登录或权限。

### 原生模型规格、速度和上下文选项（2026-10-23）

- 改动：Devin 按原生家族和规格分开显示，保存精确模型编号，清理冲突推理选项；原生模型固定上限仅作只读信息。公共选项复用保存配置、原签发绑定、收据和请求，按项继承默认，切换平台清除外平台选项，恢复使用原领取值。面板统一渲染原生枚举、整数和文本；CLI 可重复传入 --option key=value。
- 复核修正：真实公开查询发现 WorkBuddy 配置读取子命令不接受 print 模式参数，已删除误传参数并补精确命令行与错误负控；原生未设置的空输出仍表示未报告，真实失败保留限长原始原因。
- 平台：Codex 接入原生服务档位与上下文覆盖；Claude 接入快速模式和自动压缩阈值，显式快速模式先作零消息原生检查，保留账户或策略拒绝；WorkBuddy 接入原生支持的上下文预算及独立压缩阈值。实际预算沿原生策略计算，不复制预算算法，也不将请求接纳说成原生回读。未报告或未实现的选项明确拒绝。
- 验证与限制：实际 Chromium 核规格切换、独立选项保存重开及清空继承，Node 184 项通过；原生子进程检查精确参数、配置受理、拒绝前无用户消息及恢复证据，实际引擎检查原领取绑定、并行、收据及重开。主代理独立默认继承 oracle 通过，替换整组选项的负控确实失败。Codex 空线程、WorkBuddy 配置控制和 Claude 元数据检查没有发送模型消息；上下文原生接口没有回读的字段不声称已回读。当前同宿主 Codex 子代理接口无法传递额外参数时在领取前拒绝，不改成独立会话或静默忽略。未运行全量 CI，定时任务保持暂停。

### 项目路线草案与审后面板（2026-10-22）

- 改动：主代理在首次开面板前，将本项目路线草案写入同一正式需求文档的方案材料。预检、审查与面板复用原文和精确修订；草案、审后提案及确认计划沿原来源投影，删除固定两批、两分片示意图。新增批次、分片及合并配套实例继续共享同类保存配置，不启用关闭职责，也不因路线更新重新弹配置面板。
- 复核修正：独立审查发现并复现三项显示问题，已分别恢复分片内批次 ID 作用域、删除无依赖分片的默认串行边，并从原父计划读取未确认子分片的精确职责。原失败 oracle 修后通过，原计划确认与运行状态未被展示逻辑替代。
- 提示：实质结构变化时，主代理简述变化，并告知可直接说“打开面板”或在项目目录运行 formal-gates config；收到请求实际调用 configure。首次展示、同一结构及仅理由变化不重复通知，修订草案导致变化摘要为空时仍比较已展示的结构。普通流程输出也携带原路线投影，既有启动、拓扑和开发计划确认及宿主权限保持。
- 验证与限制：主代理独立核同一实际 CLI 预检修前无路线、修后精确三批两分片，且不创建运行或授予开发权；循环依赖负控正确拒绝。真实引擎的审查开启/关闭、计划修改与确认、重开恢复检查通过；面板 Node 184 项及四项相关真实浏览器用例通过，包含原材料、窗口 API、实际节点与共享配置。没有调用真实业务模型，主代理提醒的语义通过提示词及真实工具输出契约检查，不冒充模型实际对话验收；未运行全套 CI，定时跟进保持暂停。


### 安装验收的批次门与后继开发（2026-10-22）

- 改动：安装后验收驱动在依赖开发前执行实际签发的批次门，复用既有真实测试、构建及命令检查；核保存配置对应的完整门集合、原开发批次与不可变候选身份。后继开发须从已验证快照取得相同内容，完整依赖、隔离、收据和终态断言继续保留。
- 验证与限制：原 Spike/final 在本机独立复现失败 16.608 秒，修后同例独立通过 30.773 秒；另有 Spike 四种模式、Checkpoint 两种模式和 Lifecycle 两种模式实际通过。临时让真实安装 CLI 不签发任何批次门，同一用例正确失败。仅修改两份测试文件，不改生产行为；Unix 全包结果仍待新 CI。

### 独立 Codex 执行夹具的宿主身份（2026-10-22）

- 改动：原生适配器共享夹具明确使用 WorkBuddy 控制宿主、逐节点保存 Codex 执行选择，安装、受理及启动均使用同一控制身份；从实际持久请求、重新打开的配置和签发 worker 核实二者。原协议、轮次、原生来源、结果及恢复断言保留，不恢复同平台独立会话回退。
- 验证与限制：原 Linux CI 的四个用例实际失败已保留；共享夹具 19 个调用点逐项核对。Linux 与 Darwin 测试交叉编译通过，本机没有 Unix 执行环境，交叉编译不代表这些用例实跑成功，实际结果待新 CI。仅修改测试，不改变登录或权限。

### 异步确认测试的失败退出（2026-10-22）

- 改动：两处异步确认 callback 保留原身份断言和错误消息，记录测试错误后返回实际错误，让原服务完成调用收尾；不在 callback 内以 Fatal 终止 goroutine，不增加生产超时或特殊测试分支。
- 验证与限制：原身份错误负控独立复现持续等待；修后原确认及 ServeTools 窄测试通过，两种错误身份负控均在约 0.029 秒正常报 FAIL 并退出。该证据说明夹具断言失败可能阻塞，不据此宣称远端所有长跑均由此造成。仅修改测试；旧失败 CI 已保存证据后取消，新流水线另行跟进。


### 原生启动夹具的对话确认来源（2026-10-22）

- 改动：安装后原生服务的启动夹具从工具响应取得运行身份，随后与持久请求、原基线、完整受理材料、修订和保存配置逐项核对；确认来源必须为 conversation。任何启动 elicitation 在接受前报错，不再期待不存在的启动表单回调。
- 验证与限制：原运行中的 Linux 全量测试日志已输出多项 `start response changed its displayed run identity`，根因是陈旧夹具对弹窗身份的依赖。仅修改测试，不恢复启动弹窗。启动单独版本与最终夹具均通过 Linux 测试交叉编译；本机 Windows 不执行这些 Unix helper，实际原生启动验证仍待后续 CI，未宣称已通过。

### 确认展示预算与完整载荷的验收边界（2026-10-22）

- 改动：安装验收及原生控制夹具分别核对有预算的展示与原完整候选，不再把省略后的 input/proposal 字符串反序列化为业务 DTO。可见原文或摘录须与来源相符；原完整输入、开发计划、保存候选、RPC 身份及接纳事件仍精确核验，原事件重放不得再次要求确认。不增加展示篇幅，也不改变生产确认或工作流规则。
- 验证与限制：同一安装生命周期用例在本机独立修前失败、修后通过；另行执行并行事件重放及原生写后中断恢复代表用例通过。原有两项展示预算回归通过，Unix 原生 helper 交叉编译通过。运行中的 CI 已出现的包内真实 FAIL 如实保留，不能因为整项任务仍显示运行中就忽略；新的完整 CI 结果仍待核实。

### 分片审查夹具的逐节点执行平台（2026-10-22）

- 改动：共享分片夹具按保存配置中每个审查节点的执行选择确定预期 provider，仅在未配置时回落到原启动宿主；原材料、事件、原生来源和原始审查结果的平台身份比较继续保留。新增跨平台回归，验证主运行及两个分片重新打开后仍保留产品审查和技术审查各自的执行选择，启动宿主不随之改变。
- 验证与限制：`53276703` 的 Linux race 实际记录证实前一项修复使原四个失败中的三个通过；剩余分片用例暴露此共享夹具仍混同宿主和执行平台。本机独立、相同的混合平台用例修前失败、修后通过；仅修改测试，不改业务执行选择或同平台子代理规则。完整 Unix/race 流水线仍待后续 CI，未宣称全绿。

### Unix 独立执行夹具的平台身份（2026-10-22）

- 改动：独立 supervisor 用例明确区分 Codex 宿主与 WorkBuddy 执行平台，在启动前通过原配置保存执行选择，并核对实际签发材料和 supervisor 原生请求的 provider；分片沿原配置继承执行平台。显式测试同宿主绑定的用例保留原含义。
- 原因：[流水线 39884120576](https://github.com/DiracSea12/formal-gates/actions/runs/39884120576) 的 Unix race 检查中，四个用例把宿主和执行平台都设为 WorkBuddy，却预期独立会话启动。该输入应触发已有的同平台原生子代理能力检查，不能作为跨平台独立执行的夹具。
- 验证与限制：保留原启动次数、归属、取消、需求替换、分片与恢复断言；本机同平台拒绝独立会话的负控通过。仅调整测试，不恢复同平台独立会话回退，不改变业务调度或权限规则。本机没有 Unix 执行环境，Unix 实际执行及 race 结果继续由后续 CI 核实，当前不宣称 CI 通过。

### 面板选项与选择状态（2026-10-22）

- 改动：平台、模型选项共用缓存，手动刷新和级联刷新只更新下游选项；模型及推理强度跟随实际默认。强化已选择/未选择样式；全部门单独展示并随具体门状态变化；识别提示词中的中英文简介并换行；增加黑盒 QA 消耗提示和配置列表中的“全量”路线。
- 验证与限制：面板 Node 测试通过，真实 DOM 的流程画布及移动边界用例通过。缓存与展示检查属于前端验证，实际执行效果结合后续批门及真实项目记录核验。

本组及以下七项从原汇总提交 `59ef3a3f` 按功能重组，共涉及原 139 个文件；除本变更日志外，最终跟踪文件内容保持相同。累计原实现的独立复杂度门、实现质量门均 PASS，冻结输入 SHA256 为 `20a6e841a24c01f52e6f5293f1007dd005b260939acf79d25dfb76596c0d18cd`。这些事实不代表 CI 全绿：[原推送流水线](https://github.com/DiracSea12/formal-gates/actions/runs/39882713458) 的三项 Unix race 检查已失败，其余结果以 Actions 为准；新提交继续跟进 CI。原始日志和运行证据保留本地，不将临时状态、登录资料或无关材料提交入库。

### 每批质量门与统一配置（2026-10-22）

- 改动：每个开发批次具有独立执行职责，是否启用及所选门由命名配置统一控制；依赖批次等待前批所选门。处理分片、独立批次并行、取消后重开和返修配置恢复；合并评审携带各分片原始 base/head 比较。技审前弹出配置面板的时机保持原产品策略。
- 验证与限制：真实 Git/引擎边界、配置反复保存与恢复回归通过；真实项目为两分片各两批、八次普通门通过，原执行时间戳证明并行。返修关闭时业务 FAIL 阻断由协议负控验证，真实模型运行未产生该 FAIL finding。

### 对话启动、宿主确认与原生子代理（2026-10-22）

- 改动：启动采用对话明确决定，删除启动强制弹窗；流程内操作确认遵循宿主原生权限。免交互宿主不额外索取真人输入，询问宿主保留原生确认；拒绝/取消不执行，修改后可以重提。公共操作确认不再附加必填数据字段，DSH 删除原生工具放行后的第二次提问。限制确认展示篇幅；同平台 Codex 采用真实原生子代理，继续和恢复复用原身份与接纳路径。
- 验证与限制：公共确认的接受/拒绝/取消/过期及普通数据表单回归通过；真实 DSH 原生权限对照通过。实际 Codex 子代理的父子来源、never/full 策略和控制候选接纳已核验。七平台已审计，但没有全部进行真实模型完整运行，未支持的原生子代理能力仍明确报错。

### WorkBuddy 桌面认证与模型目录（2026-10-22）

- 改动：通过 WorkBuddy 原生桌面存储及进程内桥接初始化原 CLI 所需认证，复用现有登录态，不另建登录存储或明文凭据副本；模型目录从原生元数据发现，安装包包含对应 helper。受管工具列表沿用公共归属。
- 验证与限制：固定启动器真实元数据查询获得 22 个模型，使用现有桌面登录态的 Hy3 实际调用成功；安装资产哈希和 WorkBuddy 相关回归通过。异常 socket 断开只有源码核查，未宣称已有独立断开负控实跑；其他平台的认证实测范围分别记录，未要求重新登录。

### Git 候选与工作区逻辑一致性（2026-10-22）

- 改动：跟踪及就绪判断使用 Git 原生修改文件与逻辑差异，正确处理 Windows CRLF、索引 stat 刷新与原生过滤；不将仅物理换行或 stat 差异当作新业务候选，不制造空提交。
- 验证与限制：真实 Windows Git 红绿回归、重复只读与 HEAD/index/逻辑内容不变检查通过；原真实项目 UNKNOWN 执行通过原观察接纳路径继续，候选快照保持，没有手工重写状态或索引。

### Windows 状态发布窗口（2026-10-22）

- 改动：持久化状态的替换与读取、诊断读取复用现有 atomicfile 能力；正常读取和恢复保持同一权威状态及原校验路径，不新增第二份状态或恢复账本。
- 验证与限制：加入并执行 Windows 原生发布窗口相关回归，核对并发读取及发布后的实际内容；本次提交拆分另核编译与最终树一致性，不把 Windows 检查写作 Unix 实测。

### 完整终态结果读取（2026-10-22）

- 改动：COMPLETE/ABORTED 不再刷新已清理的活动子状态，保留历史投影；完全退休结果读取提取原引擎唯一判据，供 Drive、CLI 和控制视图共用。安装更新后可只读原完整终态，活动运行、未完成清理及真正写入仍受原安装身份限制。
- 验证与限制：隔离安装更新后的 show/status/next/drive 重复读取、原文件树字节不变，以及活动运行/未完清理/新写入拒绝负控通过。最新版稳定入口实际重读原项目返回 COMPLETE、修订 198、exit 0、无 stderr；原主运行和两个子运行活动状态未重建。

### Codex MCP 安装幂等与配置保留（2026-10-22）

- 改动：以原生 TOML 解码和已有工具参数所有权判据识别自有未标记 MCP 配置；匹配时重复安装保持原字节，外来条目拒绝覆盖。卸载仅处理实际自有表，排除多行说明文字中的伪表头。新增 BurntSushi/toml 依赖，避免自行实现 TOML 语法。
- 验证与限制：自有/外来/裸参数/多行说明伪表头及安装回滚回归通过；正常全局安装成功，注册表仅保留一个全局记录。宿主配置和登录文件摘要保持，源构建、稳定入口、全局安装二进制摘要一致。

### Added

- 新增 DeepSeek Harness (`dsh`) 宿主目标：global 安装把 skill 装到 `$DSH_HOME/skills/formal-gates`，维护 `$DSH_HOME/AGENTS.md` 规则，并把包内最小 Cordis 插件挂进 home 级 `cordis.patch.yml`，把 `tools/pre-execute` 转发到原生 `hook decide`；project 安装只装 skill 与 `AGENTS.md`（DSH 只自动加载 home 级补丁）。写墙通过 lifecycle claim 绑定反查子代理类型，保证 development-worker / qa-design 放行、审查类代理阻断。实机阻断仍须同宿主 live canary。

### Changed

- runWorkflow 拆为子命令表驱动 runner。
- Extend native installation with ordered managed intake-rule migration and
  symmetric uninstall cleanup for runtime directories, hooks, and host guidance
  files across Claude Code, Codex, and Cursor project installs.
- Accept an ancestor (or equal) `--base-snapshot` at `workflow start`, making
  already-committed in-flight work fall inside the base-to-current review diff.
- Strengthen the implementation-quality gate's performance review for observable
  regressions.
- Discover independent review gates from package-local `gates/*.md` files.
- Compose every gate task from one shared reviewer base and one gate-specific
  prompt.
- Replace the receipt/closure workflow with one resumable run-state file and
  one retained seal or abort summary.
- Run selected QA Execution and selected independent gates in parallel on the
  current native VCS snapshot.
- Resolve and verify immutable identities through the selected Git, SVN, or P4
  command for preparation, snapshots, results, Carry, and Seal.
- Reserve `qa` for the built-in QA flow so a discovered gate cannot collide
  with its routing and result ownership.
- Use the selected Git, SVN, or P4 command directly for cumulative and repair
  comparisons.
- Reject Seal while selected work is pending or lacks a matching PASS or
  permitted user skip authorization.

### Removed

- The formal `none` route and its empty-run branches.
- Fixed four-gate registries, extension manifests, prompt copies, context
  bundles, receipt and closure graphs, recursive Carry chains, generated
  handoffs, detailed gate-state trees, and their compatibility paths.
- The duplicate `formal-gates-validate` command, old evidence demos, and the
  standalone prompt-pollution pattern catalog.

---

## [0.1.0] — 2026-06-13

### Added
- Portable `formal-gates-validate` Go CLI for cross-platform package and artifact validation
- Host canary results for Claude / Codex / Cursor
- Darwin (macOS) strict test prompts
- `requirements-clarification-gate` with `DRAFT_BLOCKED` enforcement
- `complexity-gate` for scope creep and over-engineering prevention
- `architecture-health-gate` for module boundary and dependency health checks
- `code-quality-gate` for correctness, dead code, and test quality review
- `qa-test-gate` for test case design and evidence validation
- `enforce-gate-sequence.ps1` hook for machine-layer gate enforcement
- `gate-workflow.ps1` for recording gate workflow artifacts
- English translations for README and SKILL

### Changed
- Trim non-runtime package materials from distribution
- Improve public validation summary output
- Optimize formal-gates skill workflow convergence stop rule
- Harden formal gates hook validation logic
- Clarify Codex hook enforcement boundary (auxiliary guardrail only)
- Refine formal gates packaging for public release
- Bind gate reviews to dispatch prompts

### Fixed
- Formal gates hook and workflow regressions
- Document write gate for OpenSpec proposal phase

---

## [0.0.1] — 2026-06-05

### Added
- Initial release with core four-gate system
- SKILL.md entry point for AI routing
- Gate-specific reference documents (`references/`)
- PowerShell installation and canary scripts
- `examples/` with GateWorkflow and behavior-check prompt samples
