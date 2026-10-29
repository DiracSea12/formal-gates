# 正式流程公共合同

本文件供用户查阅公共入口和维护者核对程序行为；角色任务由程序签发材料限定，文档不授予手工编排权限。
流程顺序由 engine/CLI 持有，[SKILL.md](../SKILL.md) 只约束受理和用户决定。本文件持有当前 workflow 的调用形式、
受理收据字段和步骤级执行边界。使用已登记安装的固定 launcher；候选隔离验证必须绑定
实际候选副本，不能借用全局 binary 或可变源码目录。

## 目录

- [公共入口](#公共入口)
- [启动前受理](#启动前受理)：待审路线材料、面板与对话选择流程、Typed intake receipt
- [启动与 run 控制](#启动与-run-控制)：用户专属控制
- [原生运行时派发](#原生运行时派发)
- [开发之前](#开发之前)、[开发与快照](#开发与快照)、[开发后审查](#开发后审查)
- [继承判定、修复授权与 Seal](#继承判定修复授权与-seal)
- [成本计量](#成本计量)
- [执行中的反馈与进度](#执行中的反馈与进度)
- [原需求内调整计划与转交](#原需求内调整计划与转交)
- [当前角色材料与 WorkBuddy](#当前角色材料与-workbuddy)
- [语义结果与原生问答](#语义结果与原生问答)

## 公共入口

workflow 的当前入口以 `workflow --help` 和各子命令帮助为准：

| 入口 | 职责 |
| --- | --- |
| `start` | 唯一 bootstrap 写入口，绑定已确认受理与当前安装身份。 |
| `drive` | 不携外部事件，执行确定性推进与恢复，返回下一个外部边界。 |
| `submit` | 唯一外部事件写入口，接纳用户决定、主动控制、worker 结果和原生 receipt。 |
| `show` | 只读完整 run 投影。 |
| `status` | 只读状态与可用操作。 |
| `next` | 只读下一边界及 freshness；语义选择准备确认载荷。 |
| `diagnose` | 原始只读诊断状态或终态摘要。 |
| `guard-preview` | 只读、非权威的生产 guard 计算，见 [guard 合同](guard-preview.md)。 |
| `progress` | 从原事实派生进度及原输出游标。 |
| `message` | 向原 worker 提交新语义文字或原输入文件字节。 |
| `handoff` | 为原开发职责准备受限转交 Ask。 |
| `replan` | 为原需求内计划调整准备确认候选。 |
| `serve` | 为当前主宿主提供 stdio MCP 原生确认；宿主权限策略下的响应直接进入同一引擎接纳路径。 |
| `select` | 发起并接纳本次原 intake 的真实配置选择，与 MCP `select_intake` 同一路径；不构成启动确认。 |
| `worker` | 只供已签发的宿主 worker 认领原材料、读取工作区、提交或观察结果，与 MCP `worker` 同一路径。 |
| `execution-options` | 只读查询执行组在目标平台的原生模型、推理强度与附加选项。 |

`serve` 发布的 MCP 工具为 `program_source`（Codex Code Mode driver 源码）、`drive`、`worker`、
`select_intake`、`confirm_start`、`confirm_control`、`confirm_conversation`、`confirm_native`、
`configure` 和 `configure_conversation`。

安装、卸载、hook、lifecycle、canary 和脱离 run 的 gate 检查属于维护/诊断面，
不能推进业务或改写 workflow 状态。正常加载要求当前状态格式、定义版本和定义摘要精确匹配，
同时核对原始安装包摘要、安装身份和安装凭据；不匹配时拒绝运行并保留原始文件供 diagnose。
安装重装或升级后不接管活动 run、未完成清理或半启动残留，不自动迁移或删除它们。
新 run 保存由定义摘要绑定的 `workflow.json`；同一安装身份内，正常推进和中断恢复使用
同一业务接纳路径，子 run 与父 run 使用相同的安装及定义身份。已完全退休的终态可只读查看
和精确回放原不可变结果。不可变 runtime sibling 和显式 adopt receipt 的接管能力尚未实现。
配置绑定与完整历史见[用户与项目设置](user-configuration.md#绑定与运行中生效)。

## 启动前受理

主代理先读取上下文，从仓库和已确认记录解决事实问题，只有影响范围、公开行为、验收或主要架构的
实质缺口才询问。完整明确的需求不反复提问，但须明确说明无待澄清问题。向用户回述需求与
重大技术选择、核对方案，消除实质缺口后明确说明需求澄清已完成，再拟定路线草案。完整需求与方案写入唯一正式
UTF-8 Markdown 文件；不要求用户原始输入采用固定模板。

主代理只创作标题、要求、验收条件、来源和方案的语义正文，路线草案随方案材料保存。固定 Markdown 章节、
REQ/AC 身份及未修改原文由 `requirement` 程序入口持有，不手写模板或重录已存内容。

```bash
formal-gates requirement append --root <repo> --file <新文件名> \
  --title <新标题> --requirement <新要求正文> --acceptance <新验收条件> \
  --source <实际来源> --solution <完整方案正文>
formal-gates requirement show --root <repo>
formal-gates requirement edit --root <repo> --item <原需求序号> --requirement <新正文>
formal-gates requirement edit --root <repo> --item <原需求序号> \
  --condition <原验收序号> --acceptance <新验收正文>
```

当前正式文件由原 run 的 intake 绑定取得；无 run 时使用 `show` 提供的 `--document` 序号。
省略字段保留原字节，新增名称和正文可创作。返回原完整材料与精确 revision，编辑或保存
不代表用户确认。全部改变产品/流程行为及需要 QA 保证的义务须进入需求点；纯实现位置、
代码边界与未来约束留在方案正文，不伪装为 QA 的 AC。

### 待审路线材料

主代理在首次打开配置面板前拟定本项目路线，把一处信息串为 `formal-gates-plan` 的
Markdown fenced JSON 块写入同一正式需求文件的方案节。JSON 直接使用既有
[`GranularityReview`](../internal/engine/protocol/development_plan.go) 结构：`reason`、
`batches`、`verificationTier`，以及适用的 checkpoint 字段；批次通过 `owner` 表达分片或主线职责、
`dependsOn` 表达依赖，无依赖的批次可并行。批次完整性、DoD、验证与交接要求仍采用
[开发计划合同](../prompts/shared/development-plan-contract.md)，不得只填展示用的节点名称。
沿既有 `requirement append` 或 `requirement edit --solution <完整方案正文>` 写入，
不新增路线文件、CLI 参数或面板专用计划。省略的字段按 requirement 原语义保留，
更新方案时保留其中仍适用的正文与唯一草案块。

预检解析并校验该草案，`flow` 给出当前路线；无草案的兼容入口显示待拟定，不虚构批次或分片。
路线随完整原材料留档并绑定 revision；修改后重新预检，对话只说明当前问题、具体方案与实际影响，再取得对话启动确认。
审查接收同一完整文档；产品审只通过 findings 提出路线问题，技术审或原计划准备职责
在既有 `granularityReview` 返回完整提案。草案不是拓扑批准或开发授权。

以下 `flow` 指同一条路线投影：预检结果、受理窗口及普通 `workflow show` 使用 `flow`，
普通 `workflow drive` 使用 `run.flow`；`--machine` 保留完整 Run 的 `flowProgress` 字段，
对应 show 的 `flowProgress`、drive 的 `run.flowProgress`。这些入口的路线字段语义一致。
`flow.planSource` 为 `draft`、`proposal` 或 `confirmed`，依次表示原材料草案、当前有效提案、
已确认计划；后者优先。`flow.planRevision` 标识路线结构，`flow.routeChanges` 给出相对原草案的
结构变化，不将仅理由、说明文字或同义排序变化列为路线修改。受理窗口与运行窗口使用同一投影。
主代理按 [SKILL.md](../SKILL.md) 的路线变更规则提示用户；同一结构 revision 不重复通知，
不因提案更新主动重新弹出配置面板。当前来源改变不绕过原拓扑、计划确认或宿主权限策略。

**次序固定为：需求澄清 → 核对需求与方案 → 路线草案 → 显式标记并预检、留档完整材料与精确 revision、说明当前问题与具体方案 → 面板或对话选配置 → 用户在对话明确确认开始 → start。**
启动前预检使用 start 的材料准备模式，保存载荷，不创建 run：

```bash
formal-gates workflow start --precheck --clarification-complete --document <原需求文档序号>
```

**输出。** `content` 全文、`revision` 精确内容摘要、`requirementDocument` 结构投影，以及
程序准备的 `intakeCandidate`。`materials` 含全部选定材料的规范化全文和各自 revision。
路径、内容摘要、方案绑定与固定 transport 均由程序组装，无需手抄。

**选择材料。**

- 在项目目录执行时 root 缺省为当前目录，不做项目发现。
- `--document` 只引用程序已公布清单中的序号（`requirement show` 或 `--precheck --materials` 公布并保存的那份清单），不重新枚举项目文件；尚无已公布清单或已公布文件已不存在时报错并要求重新列出。唯一候选可自动选取。预检成功时 stderr 回显“已绑定需求文档：<路径>”，stdout 的 `requirementDocument.path` 为同一路径，须核对其与要用的需求文档一致。
- `start --precheck --materials` 发布并保存项目普通文件的材料清单，不创建 run；`--solution-document <序号>` 选择独立方案，缺省使用正式文件；可重复 `--artifact-document <序号>` 添加确认材料。
- 材料选择 flags 仅供 precheck；正常 start 只接收已说明当前问题与具体方案、取得用户对话启动确认的原载荷。精确 `--requirement/--solution/--artifact` 与 `--save-candidate` 文件接口仅供人工或程序集成。

**保存与校验。**

- 预检默认把完整 candidate 存入项目所属的 `.gates/tmp/intake` 载荷目录，返回 `intake` 序号；保存候选不代表确认，不创建 run，不读取或写入 admission/registry。
- 预检总是尝试解析 REQ/AC 结构；普通材料也可形成候选，不能把候选已保存当作材料合格。启动确认前严格校验需求结构。
- 材料或配置校验失败先修正，不请求确认；材料修改后重新预检、展示和确认。
- 确认前可以拟定待审路线，但不启动开发 run、不批准或执行拆分拓扑、不派发后续代理。预检的通过不是产品审、技术审或 QA 的 PASS。

**澄清完成标记。** `--clarification-complete` 是调用方对需求澄清实际完成的显式声明。

- 只能与选定材料的 `--precheck` 使用；普通预览和材料列表不产生标记。Prepare 不产生标记；Check 与当前材料重读只保留原标记，不因材料变化刷新它。
- 程序在原 receipt 的 `clarificationDigest` 记录既有 canonical `digest`，覆盖需求、方案及全部 artifacts；标记不参与自身摘要。
- 公共主 run Start 校验标记缺失、格式无效、与当前材料版本不符，返回 `INVALID_INTAKE_CLARIFICATION` 及具体原因，且不创建 run。MCP `confirm_start`、CLI 和直接 Start 共用该校验，不自动补标记。
- 材料修改后必须重新澄清核对并显式预检。模型负责真实澄清，程序不鉴别聊天来源、不追加弹窗或签名。
- 已有 run 的 Open 恢复与 child 的父级继承不追加此启动前置。
- 保存或启用配置、历史标记、选路证据和 `confirmation=conversation` 均不替代当前材料标记。
- 普通设置库面板随时可开；受理面板顺序由上述受理规则约束，面板及 SelectIntake 本身不增加澄清硬门。

### 面板与对话选择流程

**列出选项。** 需要用户选择流程时，先用 `settings show` 读取当前配置、流程节点、QA 模式、执行组、轮数与字段选项，
用 `settings show --gates` 枚举门，用一次不带 `--execution-node` 的 `settings execution-options` 查询全部执行节点的平台、模型与推理强度。
在对话清楚列出当前可选节点及每项选择、配置选项与后果；名单和取值来自程序当前枚举，不硬编码。
明确告诉用户面板选择和对话选择都可以，且两者不互斥：面板打开后仍可直接回复选择，
也可让代理调用 `configure`，或在终端运行 `formal-gates config`，之后随时还能打开。

**面板的打开与等待。**

- 完成澄清的 `workflow start --precheck --clarification-complete` 保存新候选后，由程序按 `panelSelection` 自动打开初次面板，再输出唯一原预检 JSON，不依赖代理另调 `configure`。
- 裸 CLI 服务持有者等全部原窗口选择或关闭才结束共享服务，委托调用只等待自己的原窗口；已有 MCP 控制器沿原生命周期。
- 未完成澄清的预览、材料枚举及后续流程恢复不自动打开面板；窗口已关闭后，对话选择不自动重开，只有用户主动要求才调用 `configure`。用户明确要求打开时可传 `force`。终端 `formal-gates config` 不受选择模式开关限制，也不携带受理候选。
- `configure` 保持等待结果，但不独占同连接其它控制调用；原生确认操作仍互斥。
- 无已开窗口时，对话选择不启动面板服务或另开浏览器窗口；当前宿主原生选择表单仍须完成。已有 run 不妨碍新受理候选打开面板。

**面板打开期间的对话选择。** 对话选好后通过既有 `settings` 保存配置，再向 `select_intake` 提供原 `intake`
和 `configuration`。配置名仅为提案；程序用当前宿主原生选择表单收集本人本次选择，CLI 要求真实交互终端；普通权限批准、配置参数和模型自述都不能代替实际响应。独立选择步骤在交互后重核原候选、配置完整值与已有选择，校验接纳后关闭该受理的对应窗口，结束对应的原面板等待；显式 `configure` 的等待得到 `selected`。
说明当前问题与具体方案并取得明确的对话启动确认后，才向 `confirm_start` 提供同一原 `intake` 与所选配置；不要求先关开关或面板、不要求再点面板。

**选择不是启动批准。** 面板保存和对话选择都不代表启动批准、不自行触发正式流程；启动需在说明当前问题与具体方案后取得用户明确的对话确认。运行中用户亲自在面板选择并保存后续节点配置，按真实选择直接生效，不为该保存重复弹窗；流程内需专用确认窗口的用户决定仍由真实用户在窗口作出。
面板中的“选好了”只返回已保存配置与关闭的节点，不代表用户批准启动。

**选择结果的处理。**

| 结果 | 处理 |
| --- | --- |
| `selected` | 选择证据已保存。仍须取得用户明确的对话启动确认；结果含校验错误时先处理错误。 |
| `cancelled` / `superseded` | 本身不触发启动。用户随后明确对话选择时重新校验当前候选，失效先重新预检与展示，再取得用户明确的对话启动确认。 |
| `disabled` / `unavailable` | 说明原因，用 `settings` 保存配置后，以 `select_intake` 发起当前原生选择；宿主无原生表单时使用真实交互终端 `workflow select`，无交互能力则保持未选。 |

独立对话选择使用 `select_intake {intake, configuration}`；无 MCP 时使用
`workflow select --intake <原序号> --configuration <已保存配置名>`，精确文件集成使用
`workflow select --intake-receipt <原候选文件> --configuration <已保存配置名>`。
这些入口和面板“选好了”都调用公共选择方法，不启动 run、不请求启动弹窗。面板本人“选好了”已是本次真实选择，不追加表单；`select_intake` 必须收到当前宿主原生选择表单的实际响应，CLI 两种候选参数入口必须收到真实 TTY 输入。无可用交互、拒绝、取消和断连均不写完成记录、不关闭原面板。交互等待不持配置或选择锁，交互后按配置锁、选择锁顺序重核并接纳；迟到响应不能覆盖已完成的新选择。真实面板提交携带其实际展示的 user/project 配置版本，沿既有 `expected` 版本校验在最终接纳时核对；缺失或已变化时保留窗口与未完成选择。面板会话的关闭与选择提交在同一原窗口互斥锁内确定先后：关闭先接纳则不写选择，选择先提交则原结果保持 selected。原选择 owner 在同一提交边界写原证据，面板适配只提供展示版本及会话生命周期约束，不新增持久化批准记录。
保存或启用配置、打开面板、关闭 `panelSelection`、传启动配置参数均不能代替本次选择。
每次预检发布独立 `intakeID`，材料 digest 仍仅表达原材料绑定；同内容的新受理不能借用历史选择。
选择证据唯一归属在该 intake 的原载荷证据中，绑定原候选文件与 intakeID，选择 digest 共同覆盖原材料 digest、规范配置名及完整保存配置值；材料原件另用原 IntakeDigest 自校验。仅含材料 digest 的弱选择记录无效，同名配置变值须重新选择；
明确重选原子替换该份证据，启动在同一选择锁内核原候选并保存当时的选择事实到原 request。
公共主 run 启动在触碰 run 锁、恢复意图或 run 目录之前强制核验选择；child 沿已授权 parent 继承。
配置按名读取当前保存值，运行中原配置修改与既有拓扑/计划确认规则保持。
旧候选没有本次 intakeID 时应重新预检并独立选择。

### Typed intake receipt

`intakeCandidate` 只是待确认的材料绑定，不代表用户已确认。全部 `materials` 全文与
精确 revisions 由程序留档可查；对话只说明当前问题与具体方案，并取得用户明确回复“确认开始”等启动决定。预检已由程序保存完整原对象；模型据此调用 MCP 工具 `confirm_start`，
传入原 `intake` 序号与保存配置的 `configuration` 名称或原序号。
程序按该配置的启用节点决定执行行为；配置须至少启用一个节点，
全部节点关闭或未开发却启用 QA、门或返修的组合拒绝。
服务生成 run ID，校验原材料、所选配置与启动条件后直接启动，不请求原生启动表单。`root` 缺省为当前目录，无需模型抄写 run ID、摘要或全文。
无 MCP 工具时，模型也可在取得同一对话确认后调用既有 CLI `start --intake` / `--intake-receipt`，沿同一启动路径；CLI 的 `--run-id` 由调用方提供，不新增批准参数。保存候选不会启动 run。

程序固定 `source/authority=stable-driver` 与 `transport=stable-launcher`，登记
`requirementSource/requirementRevision`、完整 `artifacts`、选定方案的
`solutionRevision/solutionDigest` 以及 canonical `digest`。可选 `coverage` 仅表达额外
需确认的方案义务；完整 REQ/AC 投影仍来自同一已确认需求案。预检不制造
确认、选择后续路线或自动调用 start。启动收据如实记 `confirmation=conversation`；程序不扫描聊天或鉴别回复来源，模型负责依据明确回复调用。

内容 revision 将 CRLF 规范化为 LF 后计算。路径不能重复或越出项目；start 重算实际
材料内容，拒绝与 receipt 不符的文件。首次 drive 把确认与 intake digest 恰好登记一次，
后续步骤消费该确认 revision，不再重复确认相同材料。所有 run 使用同一预检与真实
已确认需求/方案材料的 typed receipt，完整原材料保留可查，对话不粘贴全文或哈希。

## 启动与 run 控制

```bash
formal-gates workflow drive
formal-gates workflow show
formal-gates workflow status
formal-gates workflow next
formal-gates workflow submit --request <当前控制类型>
formal-gates workflow next --ask <原序号> --choice <真实选择>
formal-gates workflow diagnose --root <repo> --run-id <id>
formal-gates workflow diagnose --path <state-or-summary.json>
```

启动使用主宿主 `confirm_start`；当前候选复用程序发布的原载荷序号并按控制类型接纳。需要真实用户决定时，除下述用户专属控制须使用专用确认窗口外，用户可在对话明确表达，主代理据实际决定提交原候选。宿主工具权限不替代用户决定。
确认工具由 `formal-gates workflow serve` 提供；`confirm_native` 的 `question/decision` 复用原生问题序号。`confirm_conversation` 提交用户已在聊天明确决定的原 `confirmationCandidate`；程序核原 run、请求、配置、revision 和具体调用，不扫描或鉴别聊天。普通需求修改、精确拓扑/开发计划、取消整个 run 和具体全测单独授权可走此入口，受保护原候选转真实确认窗口，不能用聊天提交代替真实窗口响应。源码定义了工具不证明当前安装或连接已包含它，实际可用性须核对安装版本和宿主工具发现。
`confirm_start` 根据用户的明确对话启动决定执行；`confirm_control` 与 `confirm_native` 按当前宿主权限策略处理原操作。宿主许可不替代用户决定，不能传入 `approved` 或替宿主回答。
需要单独进行工具权限确认时，通道由宿主注册表决定：

- Codex 采用无待填写字段的标准 MCP Form；宿主权限策略决定直接接受还是向用户询问，服务只接纳原请求的 `action=accept`。
- Claude Code、Cursor、DSH、ZCode、WorkBuddy 与 Devin 以宿主对当前这次精确工具调用的权限许可为准：调用到达服务即已经过宿主权限门，收据记 `host-permission`。这份许可只覆盖当前调用，后续操作需要各自的原生执行或请求级回调。

宿主 YOLO/bypass 不额外弹出普通工具许可，也不透传子执行弹窗；需要询问工具权限时使用宿主原生界面。取消、拒绝、缺少有效 action、能力缺失或已取消的调用均不执行；修改后可重新确认当前候选。普通数据收集表单不属于操作确认，不删除其字段，也不自动填写答案。模型、自动应答 hook 和另起的 headless client 不能伪造宿主响应。
`confirm_control` 接纳当前操作并返回下一边界；完成后沿既有 `workflow drive` 消费已授权工作，
不在确认工具调用内启动模型，也不为连续机械推进增加逐步确认。

### 用户专属控制

用户级配置可能由任意项目共享；程序不把当前项目当作全部使用者。共享配置减少职责、创建受限选择、删除或改名均须有真实用户决定，即使当前项目没有运行；用户可在对话明确提出变更，涉及受保护跳过时仍须真实确认窗口，不能将聊天请求当作窗口批准。项目级未绑定模板与已有配置的纯模型／推理参数编辑仍可正常保存；用户级修改按该源文件原值比较，不能把本地项目覆盖误当作共享原值。

对于跳过后续已选节点，只有用户在对话中明确提出时才弹专用确认窗口；用户本人直接在配置面板选择并保存时，按真实面板选择生效，不重复弹窗。回到已完成节点，以及需求、产品审和技术审意见的用户处置，仍必须由真实用户在专用确认窗口决定，面板保存不能代替。对于用户在对话中明确提出的跳过请求，或主动回到已完成节点的请求，程序先说明具体目标与失效影响，再显示确认窗口。专用确认窗口不是设置面板；宿主 YOLO/bypass、普通权限放行和模型候选均不能代替窗口中的用户决定。原报告、证据及精确版本保留可查，对话说明当前实际问题和具体改法。

其他事项所需的真实用户决定，包括普通需求修改、精确拓扑、开发计划、QA 与质量门问题的豁免或驳回、取消整个 run 和具体全量测试调用授权，可由用户在对话明确表达，不强制业务确认窗口，也不要求用户运行命令。全量测试仍须针对具体原调用单独明确批准，不能继承启动、计划批准或普通宿主权限放行；程序仍核对原调用、材料与源码。主代理只提交实际收到的决定，不把建议、沉默或待确认候选当作用户批准。

聊天配置选择通过 `configure_conversation` 复用原 `settings` 写入和原作用域变化校验，不另建配置状态。返回 `confirmation_required` 时，先向用户说明原变化，再用同一选择及程序返回的原变化摘要请求真实确认窗口；程序在写入前后核对相同原变化，变化过期则重新说明，不沿用旧响应。聊天跳过必须由真人窗口决定；真实用户在配置面板直接保存后续节点沿原面板路径生效，不重复窗口。普通需求修改先由程序冻结受影响工作，再修同一正式文件并将完整修订材料绑定同一原 Ask；整个 run 的明确取消沿原取消和 cleanup 路径，不把取消确认窗口误当作取消 run。

展示只用于帮助用户理解当前问题、具体改法及必要影响，不证明宿主身份、工具权限或用户授权。身份和受保护决定由真实宿主调用元数据、原候选及实际响应核验；聊天决定由主代理依据实际用户明确表达提交，展示字段、文字相同或模型自述均不能替代。共用分类与接纳检查复用公共归属，散落入口汇聚到同一业务路径，不新增展示或批准账本。

**审查意见处置流程**：

1. 需求、产品审和技术审的原完整报告保留在程序原材料中供查阅；主代理读取原材料并提交独立核实事实，程序接纳后要求说明时，在对话说明一次当前实际问题和具体改法。
2. 接纳核实后存在待用户处置意见时，公共消费或核验提交入口依据原 Ask 自动在当前宿主显示专用确认窗口。对话只说明当前实际问题、具体改法和本次选择的必要影响，窗口保留与原意见对应的简短提示。
3. 表单必选采纳、驳回或搁置，无默认答案，下方可输入补充文字。采纳不强制填写理由，缺少文字时由程序记录实际所选处置及未附评论的事实；驳回或搁置仍要求理由。
4. 实际响应直接进入原 SubmitUserControl；普通权限批准、模型候选及空 accept 不能替代。
5. MCP `drive` 复用原消费者，收到处置后继续到下一真实边界，不要求主代理手工逐节点续接。

边界情况：

- 宿主不支持、拒绝或取消时保留原 Ask，重新消费可重试；不启动独立浏览器、完整配置面板或外部终端作为替代。
- 纯 show/status/next 不发起确认。
- 用户本来在终端亲自运行正式 CLI 时，非专用确认窗口的交互保留当前终端键盘输入；不为模型调用另开终端。
- 没有意见的 PASS 不新增已阅确认，原报告保留可查，直接继续既有流程。
- 非阻塞问题并入当前工作，完成相关验证后统一交付；保留原流程、配置、意见和有效证据，不因小问题重启，不省略已启用节点、真实用户决定或单独全测原调用授权。
- 对话不粘贴全文、哈希、JSON 审查流水或累计用户评论；原报告、材料、证据和精确版本继续完整留档可查。

公共用户控制入口检查原候选和当前版本；专用确认窗口还核对其实际原生响应。对话决定由主代理按真实用户的明确表达提交，程序不扫描聊天或自行鉴别回复来源。拒绝、取消不执行，修改后可重试。用户在对话提出跳过后续已选节点时，须由用户在专用确认窗口决定；用户亲自在配置面板选择并保存后续节点配置时，真实选择直接生效，不追加确认。其他用户决定可在对话表达，不以要求真实终端输入作为前提。已经领取的执行保持原配置。

已接纳的挂起材料修订缺少规范原证据时，若项目材料的全部正文 revision、receipt digest 与原差异仍精确匹配原包，直接只读取回并说明当前问题和具体改法，不询问文件位置。完整原内容不可得时，消费者先在对话说明证据不可得及可用动作，原已确认材料和原请求身份保留可查。原保存文件位置未知时，可在对话中取得文件位置；提供文件只恢复材料事实，不批准变更。原完整候选经精确重放核对已接纳事件、原包、正文与差异后，只补齐缺失的规范证据，不新增业务事件、状态或审查；已有规范完整证据的重放仍零写入。恢复后说明当前实际问题、具体改法及变更影响，完整原修订材料与精确版本保留可查，再由真实用户作原材料决定。完全无原件时，只允许真实用户选择原 Ask 已提供的保留已确认需求，不提供接受修订的选择，也不声称修订原材料可供查阅；保留决定继续通过原 `PrepareControl` 与 `SubmitUserControl` 接纳。取消、不可用文件或不匹配的项目、run、事件及内容均保留原 Ask，不从漂移文件重造原材料，不搜索未知文件位置。

流程职责及黑盒/白盒 QA 组通过 `settings show` 查看、在保存配置中修改，保留原相对顺序与并行关系。
QA 启用后按原设计→独立审查→执行链运行；QA 关闭也关闭 merge QA。
质量门职责关闭时不派普通门、分片门、合并门和返修成员门；不暗跑关闭职责或伪造 PASS。
child 继承 master 的绑定名，主线仅在门职责启用时准备 child 补门目标。配置权威与执行选择见
[用户与项目设置](user-configuration.md)。

show/status/next/drive/submit/progress/message/handoff/replan 从原 engine state 或终态摘要选择当前顶层 run。只有一个时程序自动使用；多个时只读展示程序序号，以 `--run <序号>` 选择实际目标，不按最新时间猜测，也不保存第二个当前 run 指针。程序集成可显式传 `--run-id`；它不能与 `--run` 同用。确认载荷仅从所选原项目/run 的 payloads/control 取出，接纳继续核原候选的项目、run、revision 和 request。`confirm_control` 从原候选自动绑定目标，普通 `submit --confirmation` 不接纳自报批准。

不可打开的顶层 run 保留在选择列表中并显示原错误；选择它仍按原准入规则拒绝，其他当前 run 可按显示序号选择。完整只读诊断使用原 `workflow diagnose` 入口。

start/show/status/next/drive/submit 默认展示当前语义问题、短选择、必要确认材料及实际执行边界，
不输出内部派发材料或 adapter 指令。程序调用者需要完整原投影时显式使用 `--machine`；
语义 next/replan 默认在原 run 的 payloads/control 目录保存完整原对象并公布
`confirmationCandidate` 序号；纯 show/status/next 不写载荷。默认展示不改变接纳绑定。precheck 的完整材料与 revision 输出不裁减。

未显式提供 `--base-snapshot` 时，由原 VCS provider Resolve 取得实际不可变基线，
再交既有 Start 强校验；显式精确 base 仍供人工或程序集成。启动总是使用原生 VCS 基线；
不声明 split 意向。唯一正式文件同时承载需求和方案时，
单一 artifact 的确认绑定需求保证，后续文件观测不自行改变其激活事实。实际 start 按保存配置的启用节点决定执行行为。

`submit --request` 选择当前控制类型；程序创建 REQUEST Ask，不直接授权。
决定使用 `next --ask --choice`：默认展示的 `ask` 先编号当前 run
未决 Ask，再按子 run 的稳定顺序编号已建立的当前子流程 Ask；程序绑定原目标，`--machine` 保留本地投影。
`choice` 是真实用户选择，`reason` 只填写必要理由。程序保存完整
Event、原 request/token、当前 revision 和展示材料。用户在对话提出跳过后续已选节点、回到已完成节点，以及需求、产品审和技术审意见处置的决定，只接纳专用确认窗口的真实响应；用户亲自在配置面板取消后续已选节点并保存不追加确认。其他真实用户决定可按对话中的明确表达提交原候选，宿主工具权限仍按其策略处理。陈旧候选沿原 freshness 检查拒绝，不能重新绑定到另一个 Ask。
完整确认文件提供原项目和 run 目标；显式提供 `--root` 或 `--run-id` 时只核对一致性。
同 Event 的精确重放由原接纳台账处理，不重放副作用。

`confirm_start.configuration` 只指定启动绑定名，不改启用指针、不记录受理选择；省略时取指针目标，仍须与本次独立选择的配置名相符。
run 不能换绑，运行中编辑该名的保存配置，在下一次派发评估生效，不生成配置或执行选择 Ask。
初始路线 Ask 仍确认精确开发计划与拓扑，不选门子集；门、QA、节点从库当前值取，批准时重算。
待决 Ask 的配置字段按批准时库值计算；因配置变化失效的候选作废重发。
应用值历史记录实际变化及未完成工作的复用/重做处置，不伪造用户批准决定。
未领取的派发改绑新值；已领取调用及其恢复保留原执行与费用归属，关闭职责只记“关闭中”，
原调用跑完后停止后续派发，不撤回。需要回退时仍用原节点继续、reset 或需求变更确认路径，
保存或启用节点本身不授予回退权限。完整生效与故障恢复规则见
[绑定与运行中生效](user-configuration.md#绑定与运行中生效)。

运行中可让代理调用 `configure`，或在自己的终端运行 `formal-gates config`。
run 不允许换绑；用户在对话主动提出跳过后续已选节点或回到已完成节点后，在专用确认窗口核对具体目标与影响并决定，沿原 reset/需求变更确认路径处理。用户亲自在配置面板取消后续已选节点并保存时，真实选择直接生效，不追加确认。
代理在已有的授权、确认、异常、进度和结束汇报中顺带提醒这两个打开入口，
不为提醒面板单独发消息。窗口不可用时继续用对话与 `settings`，不削减配置能力。

运行中的 `businessNodes` 按当前 run 与已建立 child 的同一顺序编号真实职责。
`next --node <序号>` 只准备从该职责继续的原请求；提交保存的候选，或以
`submit --node <序号>` 创建原 Ask 后，
用户通过原 Ask 选择目标处置并给出理由。程序携带 from/to、原工作与副作用身份、
revision 和 freshness，用户不抄 run ID 或工作清单。缺少的输入仍由原职责准备，
终止选择仍走统一 cleanup；节点继续不会授权跳过必做门。

配置库的门目录、计划绑定、审查候选和 finding、reset 保留与清理范围、需求变更的
原工作身份与 child 原材料、验证摘要与 revision 均由程序读取同一权威状态。模型仅
选择短序号或业务枚举、解释语义变化，不复述身份、摘要、路径前缀或原对象。
配置门选项、review/candidate/finding、QA cases/obligations 均是一基序号；split 的 `owners`
按当前确认需求中 AC 的原顺序选择，0 表示 master-merge，正整数选择分片。开发提案、
需求与其他完整原文由候选对象提供并保留可查；不得把预览或保存当作用户批准。

用户在对话提出普通需求变化后，主代理通过程序创建请求并冻结受影响工作，无须用户运行命令；对话说明原 Ask 对应的当前问题、具体改法及实际影响，完整原候选保留可查。其他实际选择可在对话明确表达；用户在对话要求跳过后续已选节点、回到已完成节点或用户处置需求、产品审及技术审意见时，须由用户在专用确认窗口决定。用户亲自在配置面板取消后续已选节点并保存时，真实选择直接生效，不追加确认。
活动 run 修订先冻结推进，`requirement` 仅填写含义分类、重走业务项、实际影响解释及
逐项 CARRY/REDO 选择；程序从正式需求文件取全文/revision，并装配原 work/child 身份。
引擎签发的 recovery、fresh、retry、额外审查和 skip/waiver 只决定其当前 Ask，不自己
创建相应授权。Operator 核实事实和建议，不能替用户授权。

## 原生运行时派发

Next 只返回 Ready、HostAction、Ask、Wait、Operator、Complete 六类边界。普通
`workflow drive` 的现有消费者直接执行已签发任务、接纳原结果并继续推进，同宿主任务不由主代理逐步转交。程序只调用真实可用的原生子代理接口；接口缺失时返回 `HOST_SUBAGENT_UNAVAILABLE` 和原任务的可恢复位置，不改用同平台独立会话。已绑定的真实子代理仍按原材料、原执行身份与原发布记录完成读取、提交、观察和恢复。`workspace action=context` 返回当前职责的业务索引；按原 `section`、`entry` 及可选 `from/to` 读取完整原文，索引不替代内容，也不授予物理文件编辑权。

观察职责读取 `gateImpacts` 后，以 `workspace action=comparison` 的原 `entry` 选择该门影响项。
返回的 `changes` 是原门完整范围，`slices` 是原子分片范围，`changesSincePrevious` 是此前
PASS 候选至当前候选的增量；程序持有原生版本身份，调用方不提供 snapshot 字符串。
所有范围按该项原 `TestOwnedPaths` 排除 QA 正文与读取来源，普通开发者测试仍参与比较。
恢复使用原身份及签发意图；终止沿程序可调用的宿主接口并观察真实终态，缺少接口时明确报告能力阻塞，不要求主代理机械转交。跨平台使用原独立原生运行器，已经领取的独立执行保持原来源。无经核实的宿主
能力时报告 `HOST_SUBAGENT_UNAVAILABLE`，不另起同平台会话。
到真实用户决定、具体执行阻塞或完成时返回。控制 submit 接纳后
使用同一消费者推进，worker receipt/result 接纳不递归启动消费者。

材料、action/TaskKey/Attempt、候选、作用域、配方和原生身份由程序原样组装并在实际
调用前核验；角色只填写其语义结果。普通开发和返修的未完成交付沿原任务、原会话和
剩余职责继续，不当作失败重试。ADJUDICATE、受影响用例和门影响判断沿原签发的语义
职责执行；程序不猜 NEW/SAME_AS、受影响范围或用户批准。缺少配方、UNKNOWN 或无法
核实的原执行事实保留具体阻塞，不能靠模型自述、合成 transcript 或其他宿主证据推进。

独立运行器由同一原 job 的 owner、request、process、exit 和 native source 承载正常执行与恢复事实；
宿主子代理由原 request 和真实 thread、turn、原生转录承载这些事实。
完整原结果只观察并通过原 submit 接纳；原 source 丢响应时先 reconcile，不能盲目重派。
spawn、result、lifecycle 和 HostAction receipt 绑定同一 action、provider 与 Attempt。

维护时可给 drive/submit 加 `--single-step`，沿同一业务处理与接纳路径推进后返回，
不自动消费后续原生任务。该选项不授予手工扩大 payload 或绕过执行前核验的能力。
受管 native/supervisor 程序入口与宿主工具前 hook 的覆盖分别取证；没有实机证据的
宿主裸派发/恢复/模型工具入口不宣称具备完整执行前准入保证。

已释放的分片沿各自原 run 消费同一条程序路径，父流程收取原分片收据，合并后集中 QA。
子流程的实际 Ask 连同原 requestId、选项和原因保留在父输出 children 中，用户仍决定
子流程精确开发计划或实际无法推进的处置。技术准备审的已接受原计划保留在 review.readinessProposal，
确认仍绑定该完整计划及原 revision；对话只说明当前问题、具体方案和必要选择影响。拆分计划的 batch.owner
明确提出分片标识或主线合并职责；拓扑确认采用这些原标识，程序逐片验证其完整检查和
片内依赖，再从原已确认计划投影 child 的路线确认载荷。子计划摘要与确认字段由程序
产生，主线完整验证只采用主线职责的检查，child 不新增技术审或 QA。

## 开发之前

先独立产品审，再独立技术审；fresh review 读取完整最新确认文档及其绑定的路线草案。
产品审通过 findings 核实路线对需求的覆盖与交付边界，不返回开发计划；技术审结合草案和已接受的产品审意见形成完整提案。raw candidate、
Operator 逐项核实、用户 finding/remedy 决定与 effective status 分层保存。请求用户
处置前，对话只说明当前实际问题、具体改法及必要选择影响；原报告的问题、等级、定级理由、
证据与精确版本完整留档可查，授权仍由真实用户通过原意见对应的确认入口提交。严重度和项目范围唯一以 [审查契约](../prompts/reviewer-base.md) 为准。

worker 完成后，`reviewVerifications` 展示独立核实待办及其原始完整材料。
主代理读取原材料、逐 finding 独立核实后，用 `next --review-result <原序号>`，
按展示的 checks 顺序逐项追加 `--review-evidence <实际核实证据>`；每条原 finding
依次使用 `--review-finding-valid true|false --review-finding-reason <实际证据>`。
需要更正等级时再给该项的 `--review-finding-severity` 与 `--review-finding-severity-rationale`；
整结果无效或不完整使用 `--review-invalid-reason`。程序绑定原 result，不由模型抄身份。
核实完成直接提交该程序候选；这一步是 Operator 事实，不请求用户授权。
只有接纳的有效完整审查计轮；有效 finding 随后各有原 Ask，`next --ask --choice` 自动绑定该项。

产品/技术审各自有限语义轮；有效审查计轮，修订不清零。P0/P1 确认修订后完整新鲜复审；
P2/P3 逐项处置并修订，不因级别本身复审。审查修订先生成穷尽 review-delta，用户确认
变更包；meaning-preserved 保留适用 PASS，meaning-changed 明示失效、回退和容量后授权。
用户主动变化以 ImpactSet 逐项决定重走/续用，UNKNOWN 按受影响建议处理。

技术审沿草案形成或修订 `granularityReview`：Batch→Subtask、依赖、接口、状态边界、DoD、验证、
恢复与交接。审查者只选择既有检查调用或提出验证目标，不填写 command/parts；缺少调用由开发者准备，程序绑定并执行。
技术审关闭时，原开发计划准备职责使用同一草案与计划合同，不增加第二个计划入口。
审后提案和已确认计划由既有结果与确认记录持有，面板取当前有效来源；草案不替代这些确认。
用户确认精确 split 拓扑或 no-split 理由之后，确认精确开发计划。
门集合、QA、节点与执行选择由绑定配置的库内当前值决定，不逐 run 或分片选门。
配置默认值与编辑方式见[用户与项目设置](user-configuration.md)。
每个 child 独立确认自己的精确开发计划，不执行普通 QA；合并验证由 master 按启用职责执行。
Batch 是现有任务的分组，不新增生命周期；程序为每个开发 Batch 派发全新的零上下文代理，开发会话不跨批复用，Subtask 不能独立派发。
批次任务书只写仓库无法恢复的决策理由、已知问题/债务及下一任务，不复制可由 VCS、代码或测试推导的内容。TaskKey、Attempt、语义审查轮与业务返修轮分别计数。

## 开发与快照

开发只消费确认任务；选择黑盒时，在基线隔离区并发设计/审查，不接收实现、白盒或开发解释。
设计失败沿原动作的有限 attempt/语义轮或 typed Ask 及时处理。黑盒未 PASS 不挡开发，
但挡最终候选。批内正常返回、重试和恢复沿用原身份，替换必须有恢复失败事实和签发。

开发者返回语义完成情况；程序捕获原生差异并校验范围与 postcondition，
adapter 执行 track→commit→snapshot。选择白盒时，独立
审查覆盖并编写/复用测试，只有测试变化推进快照。全部已选 QA 的 FROZEN case-set 和交付文件在
ValidationCandidate 冻结前纳入其身份；Git 多提交压缩在最后必需验证前完成，Seal 不
追加文件或产生新候选。详见 [VCS 边界](vcs-snapshots.md)。

## 开发后审查

冻结唯一 expected-set，在容量内并行推进所选 QA execution 与已启用质量审查职责对应的门；一项 FAIL 或
运行错误不停止兄弟任务，每项 source/usage/guard 结算后及时 refill。门读取基线到
最终候选完整 diff，不接收独立 QA 的用例正文或执行证据。

QA 按 approved whitelist、固定步骤和判据执行，准备→目标→采集消费相同 intent、CAS
与 guard；共同准备、依赖和 checkpoint 只按已批准合同复用。工具或环境变化先提交精确
invalidated checkpoint，再完成原动作未完成部分，未执行项不得 PASS。首次 QA review/
execution 为 FULL，后续按持久化 ReviewScopeMode 使用 AFFECTED；普通质量门始终 FULL。

所有目标终结、错误处置和逐 finding 裁决结束后，以 NEW/SAME_AS/DISMISSED 归并 canonical
problems，启用业务返修时只创建一个 repair；关闭返修时保留真实失败与义务，不派返修或伪造完成。RUNTIME_ERROR/无效结果沿同 TaskKey 有限重试；
RETRY_EXHAUSTED 进入对应 Ask，授权只增加当前精确动作的一轮或一次 attempt。

## 继承判定、修复授权与 Seal

普通返修固定只跑受影响 QA 子集 AFFECTED；需要继承的结果须精确 view receipt 证明。
有效原 FULL、本候选 AFFECTED 的实际执行与合法继承须完整覆盖当前批准的 QA、门和
开发来源；本轮必需义务全部有效通过后即可完成，不自动追加最终 FULL。
首次必要 FULL、新增或受影响义务、用例重开及原来源绑定仍须核验；缺失、失效或
未完成结果阻止交付。显式 waiver/skip 沿既有授权处置，不能作为执行 PASS。
门审 P2 修复以真实构建、测试和 carry 凭据保留门 PASS，不增加门复审轮；门审 P3 仅
Seal advisory。QA Review 可选 P2/P3 在 FROZEN 前按 suggestion ID 与理由处置。

QA 设计审查连续 FAIL 达到配置上限或 QA 长期不可用时进入 qa-recovery Ask；
上限见[自动轮数上限](user-configuration.md#自动轮数上限)。可选 fresh review、重新设计、需求
变化、精确 skip/waiver 或 abort。额外 repair 绑定完整当前摘要、义务和授权，不能积累
未来授权或为兄弟任务增加额度。

promotion 固定同一候选 tree/blob/mode/ref 与需求/QA/验证绑定，核对等价 receipt。
终结先持久化可恢复 intent/summary，再清理全部登记 workspace/client/ref/changelist；
无残留 receipt 后提交终态与 Complete。清理中保持可恢复状态，不能提前宣称 SEALED。
正式 QA、Seal、主线集成和全局切换分别记录。分片见 [拆分与主线](sliced-runs.md)。

## 成本计量

source 就绪才用原生 transcript 结算同一 cost 投影；未就绪 Wait，明确不可用记
unavailable，不估算、不造第二账本。DSH、ZCode 按绑定的原生会话/完成记录解析实际
usage；不可计量 token 显示 null 并保留 reason，不能用零代替。guard 由当前 definition、route/topology、已确认
计划、expected TaskKey 与有限 retry policy 纯函数计算；host、主代理和用户不提交额度。
同一未完 dispatch 的继续与恢复用原会话累计值更新该条并按差额入总计，完成与重复提交
保持幂等；续次 source 不可用保留已计量前缀，并以 unavailable 标明当前来源资格。

Codex 原生 response ID 去重，任务墙钟包含工具等待、不含 turn 间空闲。owner 终态区间
差值只报告，不参与 in-flight guard；多 run 区间重叠或基线不可靠时不猜数字。child
cost 按 childRunID/dispatchID 汇总，保留主线与 child 原 owner 来源。

## 执行中的反馈与进度

`workflow show/status` 显示当前 worker 序号、语义进度和补充消息原文/投递状态。
`workflow message --worker <序号> --text <原文>` 只给已启动、尚未完成的同一 action
追加临时消息，不改变确认范围、TaskKey、Attempt 或额度。Codex 使用原 thread/turn 的
`turn/steer`；其他宿主排队到下一次合法的同身份调用，不接入第二个活动 writer。
PENDING、SENDING、ACCEPTED、FAILED 是原队列的投递事实；缺原生 ack 的 FAILED 保留
“投递结果未知”原因与原文，不表示宿主确定没有收到，也不自动重发。动作关闭、替换
或取消时，未投递消息明确结束并留证；任务 PASS 不能删除这些消息。

`workflow progress` 只读派生经过时间、真实运行/未启动/
受阻、当前准备/命令/原生等待/结果处理及区间、新结果、准备执行/复用和实际原生调用。
完成、失败和取消/替代分开；没有 pending 本身不证明完成。native-process 的调用数不是
计费模型请求数。缺时钟/用量源显示 unavailable，不填零或相加并行区间。`--machine`
保留完整原事实定位，普通显示不输出整份 workflow 材料。`--save-progress` 显式保存原
完整进度载荷并公布 `progress` 序号，后续 `--after <原序号>` 读取原 revision；
`--after 0` 选唯一载荷，多个则展示原位置，`--cursors` 只读列出原载荷。
原文件/API 的 `--after-file/--after-revision` 保留。设置见[用户与项目设置](user-configuration.md)。

## 原需求内调整计划与转交

`workflow replan --work <原序号> --work-disposition <CARRY|REDO> --work-reason <理由>
--changed-item <实际改变> --transitive-impact <影响> --carry-reason <保留理由>` 只准备当前未终结
run 的计划重审：正式需求字节/revision 不变，product/topology 结论保留，逐项 work
仍由用户选择 carry/redo 并给理由。按各子命令帮助选择原 work/child 的序号和新的影响解释，不写固定 JSON 外壳；
程序保存完整 RequirementChangeInput；用户主动提出后，具体影响和非专用控制的复用／重做决定可由用户在对话明确表达并据此提交。用户在对话要求跳过后续已选节点或回到已完成节点时仍须经专用确认窗口；用户亲自在配置面板取消后续已选节点并保存不追加确认。相同需求的重排保留产品、技术及拓扑结论，只重新确认变更的路线或计划；不能因停止未授权检查等执行限制自动重做技术审。真正的需求变化仍先展示影响，由用户决定是否回退及重做哪些节点，不启用保存配置关闭的审查。
不能通过自由任务正文绕过。普通相同需求的重复提交继续拒绝。

`workflow handoff --worker <开发者序号> --reason <用户理由>` 请求原 typed recovery Ask；
用户选择 fresh 后仍须观察、原 terminate receipt 与合法新执行边界。宿主不变，保留
原 TaskKey、工作区、已做工作、历史费用和原证据；主动转交不制造 transient failure，
不消费业务返修或故障 retry，但实际新用量和原 token guard 继续生效。UNKNOWN 仍先
对账，不能据请求盲目重开。确认与观察期间独立合法工作继续推进。

## 当前角色材料与 WorkBuddy

worker 统一装配各角色材料。初始材料包含当前职责的完整 MD、适用的公共审查契约或门要求、
完整业务需求与方案各一份，以及当前任务和必要语义输入；只声明本角色可用的工具操作。
用例、共享步骤、原操作事实、修订理由及其他细节按原材料索引，通过现有 workspace 的
`context` 操作读取；索引只作定位，不代表已审、已执行或已验证。各宿主交付同一份原签发
材料，重复领取、同身份继续与恢复均重放原冻结材料，不重新装配或替换正文。
原始结构化材料由引擎校验与接纳，模型不编写机械身份或直接改 workflow state。

WorkBuddy 用原 codebuddy/cbc print-mode CLI 和同一 engine MCP 工具。
安装提供 `.codebuddy/skills/formal-gates` 与 CODEBUDDY.md，不写 global hook。启动前
核原 CLI 能力与原用户 product config；续用先观察原 session store，再由 `--resume`
证明原身份。启动、等待、双流、取消、观察恢复、语义结果和费用沿共用原 owner。
CLI 会话的短 cwd 只承载原生存储，文件操作仍在已绑定的实际 workspace，取消与恢复
清理该原资源。用量只累计原 assistant UUID 的 input/output/cache-read，summary 不重复
相加；缺必需类别仍 unavailable。安装/本地 peer 通过不等于付费现场整流程通过，真实
调用须使用用户已授权的模型和额度。

## 语义结果与原生问答

各宿主向当前 worker 声明同一个 `submit_semantics` 工具。模型只提交当前角色的语义值、
枚举或原材料序号，SDK 传对象、程序编码规范结果；原 tool call、材料和宿主终态共同
证明接纳。最终普通消息不解析为 JSON 结果。同一次提交只允许精确同值重放，原任务
续用使用其当前 material 和执行实例；恢复观察原事实，不重新提交。原会话、轮次、
权限和费用继续由原 owner 持有。

原 read 的 `from/to` 选择完整行；可成对加 `fromColumn/toColumn`，表示首/末所选行的
1-based Unicode 字符列、两端包含，CR/LF 也计作原字符。`parts` 按顺序拼接这些原选择
与新创作分隔文字；程序保留原字节，不解析命令或裁剪空白。

`native show` 展示原问题，`native respond` 选择原问题/选项序号，使用
`--question`、`--choice`、`--response-question`、`--response-choice` 或新 `--response-text`；
表单以 `--form-field` 加 `--form-choice`/`--form-value` 输入新语义。程序默认保存完整
原候选并公布 `decision` 序号；获得真实确认后 `native respond --question <原问题序号>
--decision <原载荷序号>`，唯一载荷可用 `--confirm`。`--decisions` 只读列原问题候选。
候选和原输入属于原项目、run、native job 与 request，不选最新、不跨请求搬运。

已有原文由程序直接读取 stdin：`native respond --question <原序号> --prepare-text`
保存原输入问题的 bytes；表单同时选 `--form-field`，多输入问题选 `--response-question`。
随后 `--text-payload <原序号>` 读取同一原问题/字段的 bytes 准备候选，确认仍沿原
NativeRespond 接纳。`--texts` 只读列原文本。精确 `--save-decision/--decision-file`、
`--response-text-file/--form-value-file` 保留给人工或程序集成。

`workflow message --text` 输入新创作的语义转达；原文使用 `--worker <原序号>
--prepare-text` 从 stdin 保存原 bytes，不投递。`--texts` 列同一原 action/attempt 载荷，
`--text-payload <原序号>` 沿既有消息队列投递所选原文。`--text-payload 0` 可选唯一载荷，
多个则展示原位置。精确 `--text-file` 保留给人工或程序集成。没有原 chat API 的源证明时，
不能将模型转述声称为原文零复制。

`gate run --root <repo>` 发布当前包发现的门序号；`gate run --gate <原序号>` 选原门，
精确 gate ID 仅供人工或程序集成。脱离 run 的 `gate report --root <repo> --review <原序号>` 以具体 finding、证据和位置 flags
构造结果，例如 `--review-complete` 或 `--finding-severity`/`--finding-message`；原比较、
路径和总体状态由程序取得。gate run 由原 VCS provider Resolve 和 CompareWorkingTree
捕获实际 base、before/after 原内容、mode、未跟踪与删除文件，并直接发布
`[Native comparison]` 与 `locationFacts` 序号。正文行定位使用 after，删除项使用 before；
binary 以明确 base64 表达原 bytes。reviewer 不执行固定 VCS 命令或抄随机 context 路径；
原 context 文件仅作为同一结果接纳的身份材料保存。`--decision`、stdin typed JSON、精确 ID/path 接口保留给
人工或程序集成，不是模型编写模板的入口。完整参数见各命令 `--help`。
