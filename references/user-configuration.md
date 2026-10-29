# 用户与项目设置

## 目录

- [编辑职责提示词](#编辑职责提示词)
- [图形面板](#图形面板)
- [配置库与编辑](#配置库与编辑)：写入修订校验
- [自动轮数上限](#自动轮数上限)
- [全局标量设置](#全局标量设置)
- [执行组](#执行组)
- [绑定与运行中生效](#绑定与运行中生效)

## 概览

一套命名配置同时保存六项主流程开关、黑盒/白盒 QA 的整组选择、普通门子集，以及
七个执行组各自的平台、模型和推理强度、五项自动轮数上限。程序提供内建“默认”和“全量路线”：
两者主流程全部可用、普通门全部选取；“默认”不选普通黑盒/白盒 QA，“全量路线”选择两类 QA。
初始启用项仍是“默认”，各执行组沿 run 宿主与全局模型/推理强度。其他名称由用户提供或复制时自动生成。
并发、token cap、认证和原生路径不打包进命名配置。

图形面板、MCP `configure` 与 `settings` 使用同一配置库。用户在项目目录运行
`formal-gates config`，或让代理调用 `configure` 打开面板；也可直接在对话指定选择，由代理用
既有 `settings` 与配置准备入口完成同等操作。两种方式不互斥；按 `panelSelection` 默认弹出的面板
已经打开时，也随时接受对话选择，不要求先关开关或面板、不要求再点面板。
对话选好后先用 `settings` 保存配置，再以原 `intake` 和 `configuration` 调用 `select_intake`（CLI `workflow select`），通过当前宿主原生选择表单接纳本人本次选择后记录、关闭对应受理窗口并让原 `configure` 返回 `selected`。若程序已有有效的本次选择且用户未要求更改，沿原选择继续，不重选。说明当前问题、具体方案及必要配置影响，取得用户明确的对话启动确认后，调用 `confirm_start` 或既有 CLI `workflow start` 启动。
无已开面板时，不为对话选择启动服务或开窗口。选择前代理须用 `settings show`、
`settings show --gates` 和一次不带 `--execution-node` 的 `settings execution-options` 读取并列出当前可选节点及每项选择、
配置选项与后果，节点和取值只取程序当前枚举。面板保存与对话选择都不代表启动批准，
不自行触发正式流程；启动仍须用户明确的对话确认。回到已完成节点及通过对话跳过后续已选节点须经当前宿主的专用确认窗口，YOLO/bypass 不能代答。

## 编辑职责提示词

编辑当前安装包内的 `prompts/actions/*.md`、`prompts/shared/*.md`、`prompts/reviewer-base.md` 和 `gates/*.md`，
正文保存后无需重新编译。动作提示词可在 frontmatter 的 `shared` 列表中引用 `prompts/shared/` 下的公共块，
程序加载时按列表顺序把它们接在该动作正文之后；同一条公共规则只需改一处。当前包根由安装报告中的 `targetPath` 确认；
例如 Codex 全局安装通常为 `~/.codex/skills/formal-gates`，项目安装为项目内的
`.codex/skills/formal-gates`。修改源码副本不会改变已安装包。

职责提示词的新签发任务读取当时的 MD，已经签发的任务使用原冻结材料；质量门正文的领取与生效时机见下文。文件必须是非空 UTF-8，
action 文件名由职责目录合同固定；门沿文件发现规则，修改或删除门后仍须满足保存配置的引用。
空文件、编码和元数据错误会报告具体文件；程序、脚本和其他安装载荷仍按安装身份核验。

重新安装逐文件比较原安装收据中的发布基线、本地文件和待安装发布文件：只有本地修改且发布原文未变时保留修改，
本地未改时采用发布文件。基线可用且发布包没有同路径新增时，门的本地新增文件会保留；
本地删除的门在发布原文未变时保持删除。
双方都改、本地修改的文件被发布包删除或改名、同路径新增内容不同，或缺少基线而无法判断时，安装器在替换前列出冲突路径并停止。
先备份文件，再选择发布内容，或把决定保留／合并的内容放入待安装来源并验证后重试；
`--force` 不静默覆盖提示词冲突。安装与升级不调整宿主权限或登录态。

## 图形面板

面板由流程画布、右侧节点检查器和默认打开的配置库抽屉组成。点节点编辑职责；
批次、分片和合并处的同一职责共享配置，不能单独配置某个分片。
受理时按主代理在正式方案材料中提供的本项目路线展示批次、分片、依赖与并行关系，标注待审；
未提供路线时显示待拟定，不预设批次或分片数量。审查形成提案、计划确认后，面板分别显示
当前提案或已确认的执行计划。路线与计划的材料、确认边界见[启动前受理](formal-flow.md#启动前受理)。
新增开发、门、合并及合并 QA 等实例继续共享同类配置，包括开关、门集合、平台、模型和推理强度；
路线变化不启用用户关闭的职责，也不主动重新弹出配置面板。
每个交付批次后都有普通质量门，使用同一组门选择及执行配置；依赖它的批次须等门通过，
相互独立的批次仍可并行。关闭质量门或清空普通门后跳过该义务，QA 保留所选验证档位。
运行中节点是否可编辑由引擎投影决定，已完成和已领取未返回的节点只读。
如需回退，在对话中向代理提出，沿原确认路径处理。

“保存”或“保存并应用”打开抽屉的保存模式：可在已有配置下拉框中选目标，再点旁边的“保存”；
也可点列表中的配置保存到它。写回当前配置直接保存，覆盖其他配置须确认；内置配置同样可以覆盖保存。
原新名称输入、项目／用户层级和“存为新配置”按钮独立保留；已有覆盖值保持目标的原层级，尚未覆盖的内置配置写入所选项目／用户层。保存不改变启用指针，
“设为默认”才修改启用指针。运行中不能换绑，保存到其他名称不影响当前 run。
配置列表中的内置“全量路线”初始选择全部节点、两类 QA 和全部普通门，平台、模型、推理强度和轮数跟随默认。
它与“默认”一样可选择、复制、另存、覆盖保存和设为默认，不能重命名或删除；运行中的 run 仍使用原绑定名称。
黑盒 QA 的检查器提示实际操作与验证可能增加工作量、耗时和 token 消耗。

普通门始终列出具体门，“全部门”随各项呈现全选、部分选中或未选状态；可批量全选或清空，空集合与全部门不同。
“全部门”位于独立汇总栏，具体门在下方列出。门提示词 Markdown 可在文件开头添加 YAML 简介：

```markdown
---
简介: |
  检查职责与复杂度。
  多行内容会在门名称下换行显示。
---

# 门提示词正文
```

也可使用 `description:`；同时提供时以 `简介:` 为准。未填写或内容为空时不显示简介。
简介按纯文本显示，支持自然换行，不影响门的选择或提示词正文。


受理面板的“选好了”要求先保存修改，再校验原材料与配置组合，并记录原 intake 的本次选择。
对话配置名仅是提案，用 `select_intake` 发起当前宿主原生选择表单，CLI `workflow select` 则要求真实交互终端；程序接纳实际选择后才记录，拒绝、取消或无交互能力均不记完成，已有有效本次选择且用户未要求更改时不重选。随后说明当前问题、具体方案及必要配置影响，取得用户明确的对话启动确认后调用 `confirm_start` 或既有 CLI `workflow start`。
`panelSelection` 只决定是否默认呼出面板，不使面板和对话互斥；面板已开时，对话提案经当前原生选择交互接纳后也会关闭对应窗口。明确要求面板时代理可传 `force`，
用户终端运行 `formal-gates config` 始终不受该开关限制。
面板不会因用户空闲而关闭；手动关闭、完成选择或浏览器连接失效时结束对应窗口。

外部修改时，面板提示发生变化的配置层；本地草稿保留。重新加载会丢弃草稿，
“用我的覆盖”在用户明确选择后使用当前 revision 再保存，不绕过锁内版本检查。

### 质量门内容与分层

点击「质量门」节点，普通门列表显示当前生效来源、覆盖关系和正文摘要；每一行的「查看/编辑」可打开 Markdown 编辑与预览，「＋ 新建门」可选择用户层、项目层或两者。三个目录从低到高依次为当前安装目标的 `gates/`、用户 `~/.config/formal-gates/gates/`、项目 `.gates/gates/`；同 ID 由最高层生效。安装目标位置见[编辑职责提示词](#编辑职责提示词)。

新建门写入所选层的 `<id>.md`，ID 只能包含小写字母、数字和单个连字符，不能使用保留 ID 或与所选层已有门重名。编辑保存到当前生效文件，包括安装目标内的门；门正文直接写入文件，不属于配置草稿。运行中的配置节点被锁定时仍可编辑门正文。支持 Ctrl/Cmd+S 保存，关闭未保存内容时需确认；如果打开后的正文或生效来源已被其他地方修改，保存会拒绝过期写入并保留编辑内容，请重新查看后处理。

删除只移除当前生效层：若低层有同名门则回退，配置选择不变；否则确认框列出受影响项，并从当前项目和用户配置文件的显式门列表中移除该 ID，包括被遮蔽的配置，当前未保存草稿也会同步移除。“全部门”不变。如果未结束的已确认路线选用该门，删除会移除其最后来源或所绑定配置的选择时会被拒绝。合并门在「自动附加」中，可编辑但不可删除，也不进入普通门列表。

保存的门正文和来源在尚未领取的门节点下一次领取时生效；预览或尚未领取的派发不冻结正文。已领取节点及其重试、中断恢复继续使用领取时的正文与来源；其他已开始的并行节点不变，已完成节点不重跑，后续新节点读取当时最新内容。这不改变配置开关、模型或 QA 的生效时机。安装目标内门文件升级时按[逐文件比较规则](#编辑职责提示词)处理；用户层和项目层门文件不属于安装目标。

## 配置库与编辑

通过同一个 `settings` 入口查看、命名保存、修改、启用、重命名和删除；只传原选项序号或语义值，
程序编码配置文件。未写 `--configuration` 时操作当前启用的配置。保存复制选中配置，
不会自动启用；已有名称用 `set` 修改。`show` 同时展示名称、来源、当前启用项、流程、
QA、执行组、轮数与 `revisions`；`show --gates` 读取当前已注册 runtime 的普通门目录。
内建“默认”和“全量路线”可直接编辑或覆盖保存，值存入现有用户／项目层；不可删除或改名。没有覆盖值时使用程序提供的内置值。

`save` 不传 `--name` 时自动使用“原名 副本”，重名依次使用“原名 副本 2”、“原名 副本 3”。
名字在同一个双层锁内按合并配置库避重并保存，命令输出展示实际创建名。
显式空白名字或已有名字仍拒绝；复制内建配置同样适用，不改变启用指针或任何 run 绑定。

```bash
formal-gates settings show --root <repo>
formal-gates settings save --root <repo> --scope user --name '<用户命名>' --configuration 1
formal-gates settings save --root <repo> --configuration '<用户命名>'
formal-gates settings set --root <repo> --configuration '<用户命名>' --flow-node 1 --enabled false
formal-gates settings set --root <repo> --configuration '<用户命名>' --qa-mode blackbox --enabled true
formal-gates settings show --root <repo> --gates
formal-gates settings set --root <repo> --configuration '<用户命名>' --gate <原序号>
formal-gates settings set --root <repo> --configuration '<用户命名>' --all-gates
formal-gates settings set --root <repo> --configuration '<用户命名>' --no-gates
formal-gates settings execution-options --root <repo> --configuration '<用户命名>' --execution-node qa-whitebox --platform workbuddy
formal-gates settings set --root <repo> --configuration '<用户命名>' --execution-node qa-whitebox --platform workbuddy --model 1 --effort high
formal-gates settings remove --root <repo> --configuration '<用户命名>' --execution-node qa-whitebox
formal-gates settings use --root <repo> --configuration '<用户命名>'
formal-gates settings rename --root <repo> --scope project --configuration '<用户命名>' --name '<新名字>'
formal-gates settings delete --root <repo> --scope project --configuration '<新名字>'
```

`--gate` 可重复，保存普通门任意子集；`--all-gates` 保存 `Gates=nil`，表示全部普通门
（包括将来新增），与显式枚举当前全部门不同；`--no-gates` 保存空集。合并门不在普通门勾选项中。
质量门职责整体关闭时，普通门、分片门、合并门、返修成员门均不派发。
QA 模式按整组选取；`flowNodes` 的 `qa` 总开关关闭时优先显示两组均关闭，
即使文件中还留有 QA 模式。用 `--qa-mode` 启用任一组时会规整总开关与模式字段，
关闭最后一组同时关闭 QA 总开关；`--flow-node qa` 是两组的总开关。一次 `set` 只编辑一个类别。
`remove --execution-node` 删除该组覆盖值，恢复继承。节点开关与 QA 选择不查询原生模型；
模型/effort 使用原生选项验证，不能凭空补造型号或强度。平台枚举和保存值使用宿主描述符的规范 ID；输入仍接受宿主已注册的别名，载入与保存时统一成同一个平台身份。

命名配置和启用名称保存在既有用户/项目 `config.json` 的 `configurations` 与
`configuration` 字段。用户可手改；同一 loader 校验名称、结构、节点和选择值。
项目同名配置覆盖用户同名配置，项目启用名称覆盖用户启用名称。创建、复制或改名时，
新名字不能与合并视图中已有名字重复；内建名称的文件条目同样按项目层优先于用户层加载。
编辑写入 `--scope` 指定层（缺省 project）；删除、改名时须选配置的源层，仅改变该层；
覆盖普通命名配置时，目标层与合并视图中的来源层不符则拒绝且不写入，即使目标层有被遮蔽的同名配置。内建名称可在所选层保存覆盖值，仍遵循项目优先的读取规则。
例如项目层 A 改为 B 后，用户层被遮蔽的 A 重新浮出，按名字 A 读取它属于预期行为。
删除自定义配置时，该文件中指向它的启用项回落到内建“默认”；改名同时更新该文件中的对应指针。

“默认配置”指启用指针 `configuration` 的目标，不等于内建“默认”。
`settings use` 缺省写项目层，只重写指针，不复制跨层配置，且校验目标在合并配置库中存在。
悬空指针不静默回落；可在其他配置内容合法时，直接执行 `settings use --configuration <有效名称>`
修复指针，即使此前 `show` 因指针悬空失败。坏 JSON、未知字段等内容问题仍须先修正。
保存、编辑和 use 都不自动改变任何已有 run 的绑定名。

未结束 run 绑定的配置可编辑、复制，不可删除或改名；即使删除后会浮出同名低层值，
正规删除入口仍拒绝。绑定名单只计引擎能正常打开的未结束 run，child 归入 master，
打不开或损坏的 run 不计入。若在文件中移除遮蔽层，同名低层值浮出后 run 仍按名字现读。

### 写入修订校验

`settings show` 返回用户层与项目层文件内容的 SHA256，位于 `revisions.user` 和
`revisions.project`；文件不存在时为 `""`，不是字段级差异。写入时可重复传
`--revision scope=sha256`，缺失文件使用 `--revision 'user='` 或 `--revision 'project='`。

```bash
formal-gates settings set --root <repo> --configuration '<用户命名>' --round-limit repair --value 5 \
  --revision 'user=<所读user哈希>' --revision 'project=<所读project哈希>'
```

所有 settings 写操作共用 `editOverlay`：按用户层→项目层顺序持有双 overlay 内核锁，
在锁内读取并比对携带的两层修订，直到写入完成才释放；
任一不符拒绝写入，重新读取后再决定如何保存；不提供字段 diff。未携带修订时不作该比对。
要保护整个所读合并视图，须同时携带两层哈希，不能只带写入层的哈希。

## 自动轮数上限

`roundLimits` 随命名配置保存，五个键均缺省为 3、范围 1–64；1 表示第一个自动轮后
再加轮须用户授权。`show.roundLimits` 展示原序号、有效值及是否使用默认值。

| 键 | 计数口径 |
| --- | --- |
| `product-review` | 产品审查轮数；跑满后每加一轮须授权。 |
| `tech-review` | 开发前技术审查轮数，独立于产品审查。 |
| `qa-blackbox` | 黑盒设计↔审查返工的连续 FAIL 上限；一轮为一次设计返工，达到上限锁定等待用户决定。 |
| `qa-whitebox` | 白盒设计审查同口径；合并 QA 的设计审查上限跟随此值。 |
| `repair` | 最大自动返修轮数，实际计入“验证波次数 + 每批业务返修轮次（按门链深度计）”，不只是 wave 数；验证波次与返修轮次各计一。 |

```bash
formal-gates settings set --root <repo> --configuration '<用户命名>' --round-limit product-review --value 5
formal-gates settings remove --root <repo> --configuration '<用户命名>' --round-limit product-review
```

`remove --round-limit` 恢复该键默认 3，不是禁用职责。上限按（值，生效序号）追加区间账；
series/wave 创建时记当时值，再跑一轮时读最新值。降低上限不倒判已完成轮次，已授权轮不收回；
历史合法性按各轮执行时的上限核对。当前格式在创建时写齐区间账，派发记录原轮身份，
重试与替换沿用原轮的上限和授权，不在加载时补旧账。

## 全局标量设置

模型通过 `settings show` 的原字段序号和 `settings set/remove --field <序号>` 修改配置，
只填写新的语义值；程序保留其他字段并编码原配置文件。用户仍可人工编辑。启动时按字段覆盖，优先级从低到高：默认值、用户
`~/.config/formal-gates/config.json`、项目 `.gates/token-cap.json` 的既有有限 cap、
项目 `.gates/config.json`。旧 cap 输入只接受 `engineDispatchMaxTotalTokens`；新配置
使用 `tokenCap`。同一 loader 校验所有输入，非法、未知字段或 null 明确报错，不静默
禁用额度。删除字段表示继承。

```bash
formal-gates settings show --root <repo>
formal-gates settings set --root <repo> --scope project --field <原序号> --value <新值>
formal-gates settings remove --root <repo> --scope project --field <原序号>
```

| 字段 | 默认与含义 |
| --- | --- |
| `capacity` | 16；1–64 个在途任务。达到上限排队，不判 FAIL。 |
| `qaCapacity` | 4；1–64 个在途 QA 任务，仍受总并发限制。独立其他任务继续推进。 |
| `model` | 未设置则不覆盖原生 CLI 的选择；指定时直接传原模型 ID，不自动换模型。 |
| `reasoningEffort` | 未设置则不覆盖；可写 minimal/low/medium/high/xhigh/max/ultra，由所选宿主核其实际支持。 |
| `tokenCap` | 未设置为 unavailable；非负 token 数。0 停止自动治理调用，继续须原 typed 额度处置。 |
| `panelSelection` | true；布尔值，只决定是否默认弹面板；面板已开时仍可对话选择，不替代启动确认。 |

`panelSelection` 已加入全局标量编辑路径，不属于命名配置；也可按字段名编辑：

```bash
formal-gates settings set panelSelection false --root <repo> --scope project
formal-gates settings remove panelSelection --root <repo> --scope project
```

`panelSelection=false` 默认走
对话选择，true 默认弹面板；两者不互斥，面板已开时也可对话提出选择，经当前原生选择表单接纳后关闭对应窗口。对话选择不以关闭此开关为前提，
该开关也不禁用用户主动呼出面板的能力。当前修改此设置不会打开窗口或启动 run。

原生路径也是平面 JSON 字段，由对应 adapter 读取：

| 宿主 | 字段与默认 |
| --- | --- |
| Claude | `claudeExecutable`: claude；`claudeHome`: 当前用户 HOME。 |
| Codex | `codexExecutable`: codex；`codexHome`: 当前用户 HOME。 |
| Cursor | `cursorExecutable`: cursor-agent；`cursorHome`: 当前用户 HOME。 |
| DSH | `dshExecutable`: dsh。 |
| ZCode | `zcodeExecutable`: node；`zcodeScript`: 原环境指定或标准 app-server；`zcodeHome`: 原宿主数据 HOME。 |
| WorkBuddy | `workbuddyExecutable`: codebuddy（PATH 不存在时核 PATH 上的 WorkBuddy 桌面安装锚点，再核标准 macOS app bundle；包内 CLI 由桌面自身运行时承接）；`workbuddyHome`: 原用户 HOME；`workbuddyProductConfig`: 原桌面 product config。 |
| Devin | `devinExecutable`: devin（PATH 上没有时，以 PATH 上的 `devin-desktop` 为安装锚点，使用桌面包内随附的独立 CLI）。 |

原生 home 留空继承当前宿主环境；显式字段须非空。路径配置只传入对应子进程，不改
进程全局环境，不复制认证文件。WorkBuddy 默认配置根是原 `.workbuddy`；product config
通常位于其 `cache/acc-product-config-v3.json`，安装位置仍为 `.codebuddy/skills`。
桌面包通过自身原生存储 API 和内存凭据初始化通道读取已有登录态，不要求重新登录，
不复制明文凭据，也不新建登录存储。加密策略来自原安装包；独立 codebuddy/cbc CLI
继续使用其原生认证。桌面安装包缺少所需原生能力时会明确报告初始化不可用。
WorkBuddy CLI 的 effort 合同为 minimal/low/medium/high/xhigh/max，模型实际支持另由
宿主决定；`deepseek-v4.1-flash` 的官方默认 effort 为 high。

运行执行所需的全局标量有效值与来源在 `show` 可查。启动时冻结到原 `state.json`，child 继承该冻结值；恢复
不重读修改后的配置，不重置用量、次数、授权或并发。动态 token cap/授权仍由原
cost/guard owner 持有，设置展示只投影其当前有效值。这些执行默认值的修改作用于后续新 run，
不等于下述命名配置的现读语义；panel 字段是面板设置，不控制 worker 的运行与恢复。

## 执行组

节点可写 `settings show` 的 `executionNodes` 序号、节点 ID 或完整描述；用
`settings execution-options` 查询目标平台的原生选项：不带 `--execution-node` 时返回 `configuration` 和 `nodes` 数组；成功项包含 `options`（含节点、有效选择和原生目录）、编号的 `platforms` 和 `models`，失败项包含 `node` 和 `error`，其他节点仍正常返回。进程内可复用已读取的原生目录；目录不完整或读取失败等情况下可能再次读取。只查询或改选某个节点的平台/模型时才带节点。模型和 effort 可写返回的序号或原名称；
通过 `settings set --execution-node` 保存到绑定配置，不需要抄请求 ID、摘要或执行绑定。

同平台只给模型或 effort 时，其他项沿用该节点当前有效选择。改变平台时只传同时
指定的项，未给的模型或 effort 保留省略参数，由新平台原生默认执行；选项查询中的
默认值只展示原生报告的事实，不补造可选项或参数。
平台原生报告的可写附加参数保存在执行组 `options` 中，使用原生键和值；模型级参数随目标模型查询，平台级参数由平台目录提供。面板按目录分别显示选项或有边界的整数输入，每项可跟随原生默认；只报告当前值而未声明可写的参数只展示。默认值不写成显式覆盖，配置按每个键继承，切换平台会清除其他平台的参数。

CLI 查询仍使用 `settings execution-options --execution-node development --platform codex`；例如原生目录确实提供对应键时，可用 `settings set --execution-node development --option service_tier=fast --option model_context_window=200000`，`--option 原生键=原生值` 可重复。语义选择校验当前目录的选项和范围；整份配置保存仍允许离线编辑，执行时拒绝未实现或非法参数，不静默忽略。已领取节点及恢复执行沿用签发的原参数，未来节点按绑定配置读取。

当前 Codex 同宿主子代理接口不能传递这些附加参数，执行入口会明确报告 `HOST_OPTIONS_UNAVAILABLE`，须使用该接口支持的默认值；独立 Codex 原生 runner 可传递其实际支持的参数。其他平台没有报告并实现的参数同样明确拒绝。

缺少原生程序、adapter、模型或 effort 时，查询或保存返回具体问题和原可选值，
不安装、换模型或降档；无效保存不改变库内原值。

`flowNodes` 展示产品审查、开发前技术审查、开发、QA、普通/合并门、返修六项流程
开关，执行顺序不变。`executionNodes` 将 QA 展开为 `qa-blackbox`（黑盒 QA）和
`qa-whitebox`（白盒 QA）；两组各自选择平台、模型和 effort，每组内部的设计、独立
审查与执行共用该组选择。其余执行组沿用流程节点 ID。合并 QA 的执行选择优先跟随
启用的白盒组，否则跟随黑盒组，两者都关则不执行合并 QA；不提供共享 `qa` 执行组覆盖。

## 绑定与运行中生效

启动的 `confirm_start.configuration` 只指定绑定的保存配置名（省略取启用指针），不改变指针，也不能补做本次配置选择。启动前须已有当前原 intake 的有效面板本人选择或 `select_intake` 当前原生交互（CLI `workflow select` 真实 TTY 交互）记录，证据绑定当前原材料与保存配置完整值，同名配置改值后须重新选择；保存、启用配置及历史选择均不替代本次选择。
run 固定绑定这个名字，child 继承名字并同样现读，不能运行中换绑。执行行为由保存配置的启用节点决定，
详见[启动前受理](formal-flow.md#启动前受理)。初始路线仍确认精确拓扑与开发计划，
不逐 run/分片选择门、QA 或节点；批准时从库当前值重算。

配置库是节点、QA、门集合、执行选择和轮数上限的唯一权威。启动记录初始应用值，
以后每次派发评估按绑定名读取当前值；变化及字段级新值、未完成工作的复用/重做处置记入
按时间排列的应用值历史，派发保存实际使用值。历史是应用记录，不是用户决定快照，也不伪造批准。
同名配置被多个 run 绑定时，编辑它影响所有这些 run；保存到另一名字则不影响本次 run。

保存即生效指下一次派发评估，不是写入瞬间。已签发未领取派发作废或重取材料并改绑新值；
已领取调用（含恢复）保留原平台、模型、effort、权限与费用归属，按原配置跑完。
关闭节点时记录“待生效/关闭中”，待已领取调用结束才关闭，不撤回调用；此后不再派该职责。
配置字段相关待决 Ask 批准时按库当前值重算，选项失效则作废重发；不另设运行中配置或执行选择 Ask。

父流程 claims 未定、正在对账分片输入时，改变验证路线的配置推迟评估；
分片已经进入主线则在其应用值历史记“已越过”，不实际应用，剩余义务由 master 的合并 QA/门/返修承接。
已完成或跳过节点的重新执行仍须原节点继续、reset 或需求变更确认；编辑配置不等于回退。

读库瞬态失败可沿用上次应用值并在下次评估重试；持续读取失败、坏 JSON/未知字段、
绑定名不存在、启用指针悬空或没有任何启用且仍欠派发的节点时，须停止新派发并通过
Next/Show 报告具体原因，不静默换配置。已领取结果仍正常接纳。修好库、补回绑定名、
用 `settings use` 修复指针或恢复有未完成义务的节点后，再 `workflow drive` 评估恢复。
文件 I/O 首次失败的引擎评估沿用上次应用值；下一次评估仍失败即停止新派发，失败事实跨重新打开运行保留。同一次评估内部的多次读取不累计为多次失败；Next/Show 只读报告原因，不写状态。读库成功后自动清除失败事实并恢复，无需额外授权。

只支持当前格式 run：创建时写齐绑定名、初始应用历史和轮数区间账。同版本、同安装身份内
支持正常中断恢复与精确事件重放，保留原调用的生命周期、费用、权限及真实批准决定的工作来源与轮次授权。
旧格式状态和跨安装重装或升级的接管不受支持，沿现有版本与身份检查明确拒绝，不迁移、不删除原文件。
完整退休终态的只读查看与回放仍使用原不可变结果，不接管执行；活动状态与未完成清理仍要求原安装身份。
