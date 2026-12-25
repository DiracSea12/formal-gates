# QA 固定操作契约

## 目录

- [读取材料](#读取材料)
- [操作载荷](#操作载荷)
- [原值选择与复用](#原值选择与复用)
- [ARGV 与 SHELL 规则](#argv-与-shell-规则)
- [共享步骤与准备复用](#共享步骤与准备复用)
- [Go 精确测试引用](#go-精确测试引用)
- [执行与证据](#执行与证据)
- [测试材料归属](#测试材料归属)
- [设计续作与修订](#设计续作与修订)
- [验证取舍](#验证取舍)

## 读取材料

先完整阅读职责提示词，再用受管 `workspace action=context` 从头读完当前角色的必读材料：
既有用例、共享准备、覆盖关系、批准调用和原修订原因。返回里有 `next` 时带上其中的 `from` 继续读，
回看某一项时填 `section` 和 `entry`。读到的内容不授权重新创作未要求修改的部分。
部分完成、保留、删除、替换和覆盖以提交格式为准，重复领取及恢复继续读取原签发内容。
黑盒和门审只取得各自职责允许的上下文。
观察职责的门影响项以 `workspace action=comparison` 填 `section=gateImpacts` 和该项的 `entry`，
分别取得原门完整范围、子分片范围与此前 PASS 候选至当前候选的增量。程序保留原版本
身份，比较正文和发布读取均按该项原 QA 文件归属排除，不按测试文件名猜测归属。

## 操作载荷

`coverage.AcceptanceCase.operations` 与 `coverage.SharedStep.operations` 是 QA 设计
创作的有序操作载荷。它们随完整 case/shared-step 内容进入既有审查身份、manifest digest
和冻结。步骤、前置说明与 oracle 表达固定语义。故障注入、事件观察、取证比对等需要
自定义验证脚本时，设计或修订须随所属用例或共享步骤交付脚本及按实际执行顺序排列的
`operations`，可沿用已有有效操作。白盒用例也可使用精确 Go 测试引用。独立审查用 `trial`
按正式执行的顺序运行准备和命令，核对能否跑通。文字描述和占位操作不能替代实际调用。

独立审查按签发的提交声明逐项判断，每条用 `entry` 写明它在 `context` 中的编号，标明沿用的不再提交。PASS 的 `reason`
说明判据怎样发现违反要求的实现，用例和共享步骤可以附 `suggestedChange` 作为建议。
有命令或精确测试引用的用例须在本次审查中试跑过这些命令才能判 PASS。`trial` 一次可以试多条，
返回退出码和输出首尾各 500 字节，不作为执行证据。没有命令的用例由执行者按步骤写出命令。

判断来源和验收点时假定其下用例都成立，只看合起来是否足够。用例 FAIL 不连带它们，由程序
注明涉及的来源和验收点。每项 FAIL 都提交问题、验收影响与改法，用 `basis` 原样摘取关联
`coverage` 的 `observableBehavior`、`oracle` 或所属来源的需求正文中的相关行为，不能摘用例自己的 `oracle`。
共享步骤按引用它的用例关联，无人引用时摘取自己的 `procedure`。程序核对引文归属、原文匹配和
`evidence` 是否照抄其他字段，引文不符时列出该项可以摘取的原文。
审查者须在 `evidence` 中给出可核的原文矛盾或具体反例，核实前提可达和实际影响。
审查不要求先运行，也不得把取证工具的额外自检变成产品验收条件。

无需自定义脚本且按批准步骤可直接照做的黑盒和合并用例可暂不声明命令。
`context calls` 列出待补调用的用例编号和共享步骤编号，都是批准清单的原编号。执行者在 `commands`
中每个调用交一项，写明 `case` 或 `sharedStep` 及其有序操作。没有准备好的不写，每次至少一项。
程序把原操作绑定到当前候选及用例，以 execution checkpoint 保留，按原有顺序签发可执行的
调用。后续只签发剩余缺项；已绑定调用、批准步骤和 oracle 保持原值。
程序不从自然语言猜命令，执行者也不自行运行 shell。

每个操作只允许一种形态，可附带原样发送的 `stdin`：

```json
{"kind":"ARGV","argv":["tool","","two words","\"quoted\""],"stdin":"input\n"}
{"kind":"ARGV","argv":["sh","-c","printf '%s' \"$value\"\\n"]}
```

## 原值选择与复用

首次设计、设计续作、指定用例修订和缺 invocation 的 `commands` 使用同一原值选择。
`command` 与新增的 `argv` 参数按字符串提交，每个参数单独填写。`stdin` 和共享 `artifacts`
元素可填写新字符串，或用 `{"read":1,"from":2,"to":3}` 选择原 workspace read 的一基序号与
闭区间行号。语义提交、原结果装配与恢复共用原 native facts，保留换行、空格和引号，
逐值核真实 read、区间及最终操作。不能用新的读取替换原来源。

跨条目复用已接纳的脚本时，按原操作的 `stdin` 指向的 `section`（`approvedStdin` 或
`sharedStdin`）、`entry` 和 `record` 读取 `context`。直接将返回的 `stdin` 对象填入新操作，
即可使用整份原始输入，无需重抄。该引用只供命令标准输入使用，不可选作产物名或文件。
普通 `context` 正文不能用作输入。复用脚本不改变用例、共享步骤的编辑范围或工作目录。

修改已存在 operations 时，`{"reuse":1}` 选择原操作序号，省略字段保留原值。
显式数组决定最终顺序；未选择项删除，`[]` 清空。argv 与 artifacts 的元素还可用
`{"reuse":1}` 选择该原字段的元素序号。新项没有可复用的原元素。省略 `command` 与 `stdin`
保留原值。切换 kind 清除不适用的原 command 或 argv，并须提供相应的新调用。
最终批准与执行载荷始终只含具体原字符串。

## ARGV 与 SHELL 规则

`ARGV` 必须提供非空数组和非空 executable，不能提供 `command`；后续参数可以是空
字符串，空格、引号和特殊字符都是该参数的原值。`SHELL` 必须提供非空 `command`，
不能提供非空 `argv`；`command` 与开发检查共用引号分词规则，转成参数列表后直接执行。
默认选择 `ARGV`；两种形态都不隐式套 `cmd.exe` 或 `/bin/sh`，不展开变量、通配符或管道，
`command` 里未加引号的 `&&`、`|`、`>` 等连接或重定向符号会被拒收。
需要 shell 语义时，参数列表必须显式点名解释器，例如 `pwsh -NoProfile -Command …` 或
`sh -c …`。在设计、修订或补充操作的作者提交接纳处绑定新调用：首参为裸程序名
时，在当前平台 PATH 上找不到即退回原作者同轮修正。含路径的程序可由前序准备生成，
留到执行时解析；启动失败按实际执行收证据，不在签发时重新校验 PATH。
操作不含 cwd、env、插件、条件或循环字段。默认 cwd 为 registered QA workspace
的注册候选源目录；程序注入 `FORMAL_GATES_WORKSPACE` 环境变量。不假定外部工具存在，
按实际可用的原生工具或标准库选择操作。完整套件按项目实际测试目录或入口执行，
核实真正发现与运行的测试数；空套件或零 exit 不能代替完整覆盖。
模型不填写物理工作区路径；已批准的 `command`、`argv` 与 `stdin` 保持原文。固定物理
目录的原操作必须经原设计/审查责任修订，程序不会把它改成另一工作区。
每例实际注入独立的 `FORMAL_GATES_QA_INPUT_DIR`、`FORMAL_GATES_QA_WORK_DIR`、
`FORMAL_GATES_QA_OUTPUT_DIR` 和 `TMPDIR`/`TMP`/`TEMP`。可变输入、工作、输出与临时
文件使用这些路径；默认 cwd 保留注册候选源目录，源码、依赖和工具不逐例复制。

## 共享步骤与准备复用

共享步骤可声明 `artifacts`（共用准备产出的文件或目录，相对候选源目录）与 `independent`。普通准备在共用
源环境运行：显式路径的单一 ARGV executable、没有 kernel shebang `#!` 且无额外参数或 stdin 时，观察实际源码
及未提交输入、批准步骤、有效环境和直接工具内容，相同才复用原已完成准备。
相对 executable 路径按实际执行目录绑定；裸程序名不猜 PATH。此能力只覆盖已观察的
直接输入，不证明任意子工具或外部依赖图。SHELL、shebang 脚本、含额外参数或 stdin 等无法证明的
配方沿原批准操作真实执行，因此相同 SHELL 准备在两个用例中会执行两次；仍等待
相同准备的在途原 job，恢复已完成本例时保留原收据，不重复执行。
声明的非跟踪产物与源码输入区分；跟踪源码仍受原 immutable 检查，
不得以产物声明免检。产物缺失或变化不复用；环境仅持有摘要，私有临时路径不导致
无谓重建。`independent: true` 的准备在该例私有环境真实执行，适用于独立安装、构建
或隔离本身为目标的场景，产物不复用，也不核对 `artifacts`。相同准备在并行等待期间沿原 job/锁协调，不盲重派。

## Go 精确测试引用

设计结果用单一 `test: {read, symbol}` 选择原全文 read 及其发布的 Go 符号序号，程序按声明顺序解析、装配精确引用并将原路径关联到用例文件。已有和新写函数共用该选择；新名称只在写代码时创作，读取后不再抄写。省略选择保留原已签发引用。
白盒新用例选择 Go 测试或声明非 Go 的 approved operations，并提供 oracle；`publicEntry`、`preconditions`、`steps` 只属于黑盒与 merge 形状。测试选择自动关联原文件，`files` 可补充其它实际测试材料。

Go 白盒测试可以只保留精确引用 `<仓库相对路径>_test.go::TestName`。标准库 resolver
读取指定候选文件，解析 Go 源码，核对该文件中唯一的同名包级测试函数及
`func(*testing.T)` 签名，支持普通、别名和 dot import。测试名遵守 Go 的 `Test` 命名
规则。文件目录确定 package 工作目录，固定 invocation 为：

```text
go test -timeout=0 -count=1 -json -run ^<精确测试名>$ .
```

测试名经 `regexp.QuoteMeta` 转义。该协议只接受完整包级测试，不接受裸函数名、`#`
分隔符、子测试路径或其他语言的引用，也不搜索其他文件来猜测目标。Go 精确引用不能
同时声明 case operations；共享准备操作仍由 shared-step 单独持有。已签发的其他不透明测试引用
保留原引用，其执行需要已声明或首次执行期绑定的 operations；新设计使用 operations，
不把其他语言伪装成 Go 引用。

`coverage.ValidateGoTestReference` 核对指定工作区中的 Go 精确引用，不启动进程或判断
oracle。缺文件、缺测试、同名函数歧义、错误签名或不支持的 Go 引用，都会返回明确错误。
`coverage.GoTestOperation` 派生固定 Go invocation、package 相对目录与精确测试名。
设计合同允许尚未具备配方的部分设计，批准后由 execution checkpoint 填实际 invocation。

## 执行与证据

执行与接纳方须保留真实 exit、stdout/stderr 原始证据。对 Go invocation，须核到
`GoTestName` 对应的实际 run 和 pass/fail 事件；无匹配或 skip 不能当作执行 PASS。
普通操作的非零 exit 可以是失败用例的预期观察，零 exit 也不能代替 oracle 比较。
resolver 不负责调度、实际执行、receipt 接纳或语义比较。

程序执行沿原 `op.check`、HostActionIntent/Receipt、supervisor 与统一观察/接纳入口。
QA 参数只绑定当前冻结 ExecutionBinding、case、操作序号、来源、原批准操作或 Go
引用，以及 registered workspace；共享操作按 case 引用顺序形成前缀，同一个 case
的多个 source/point 关系只运行一遍。只执行 Required 与 Pending 的交集，Completed
和 Inherited 不重新运行。已完结的原始 receipt 只观察和接纳，不重跑命令到 PASS。

Go 源文件解析由原生 adapter 在实际启动前完成，核心计划只处理批准载荷。原始请求、
退出码和 stdout/stderr 证明留在原 check 证据目录，实际 executable 内容身份及实际
继承环境摘要由 supervisor 记录；目录路径不能充当环境身份。终态保留这些不可变证据，
进程结束与工作区清理由原 HostAction/资源入口处理。

`ValidationInput.executionFacts` 是原 receipts 的只读投影。程序优先签发已有完整回执、
尚未比较的用例，其他用例缺少调用不阻塞比较；已知有用例要退回设计者时，这套用例不再签发比较和补写调用。执行者可在同一份 checkpoint 中保存
已完成的比较，并用 `commandIssues` 指出未完成用例中需要更正的运行期调用及其具体操作。
只有用例自身在执行期补写的调用能这样更正。原批准操作和共享准备跑不起来时，由程序退回设计者，
准备命令以非零退出码结束则按用例执行失败裁决，裁为测试问题时同样退回，见[继承判定、修复授权与 Seal](formal-flow.md#继承判定修复授权与-seal)。
已报错的调用等待设计者更正，其他可执行用例继续推进。没有待比较或可报告的回执时，
再签发仍缺的调用。并行到达的回执不改变已领取的用例或原工具与环境身份。

只有全部动作完整执行，或准备以非零退出码结束的用例才能比较，后者只能判失败。Go 的无匹配/skip、进程中断或
未完成动作保留具体原始事实与未完成责任，不能产生 EXECUTED_PASS/FAIL 行。workspace
的 context `facts` 每项持有原批准用例和该项原生执行事实，编号就是批准清单的用例编号。
`records` 每项用 `case` 写明用例编号，给出执行结论 `result` 与具体理由 `comparison`，未完成的不写。
程序在发布提交事实前以原结果解码逻辑校验比较，按编号填充
原 case 身份、procedure、observation、tool、environment 并展开批准 edges；core 逐值
核原事实、当前候选和批准配方，沿原入口合并 Completed。全部所需用例与批准关联
均有比较记录后，程序才能形成整组结论。
共享复用回执的 `preparationSourceAction` 显式引用原执行 action；`preparationInput`
与 `preparationArtifacts` 持有原输入/产物身份。原 request、Directory、参数摘要、双流、
tool/environment 和执行身份不重绑为本例，executionFacts 也引用该原 action。
复用不产生第二次进程执行，不自动赋予语义 PASS。

## 测试材料归属

Case 与 shared-step 的可选 `files` 精确列出该测试材料的仓库相对文件路径；它与正文、
操作及关联一同参与原 manifest 的审查和摘要。只有 case 自身及其实际引用的 shared-step
材料进入签发范围，交付 `paths` 不是测试归属证明。`<相对文件>::<不透明测试符号>`
直接表达单个文件关联；其他不透明引用不猜测文件或测试框架语法。

原生 Go 输入图仅在明确 Go 配置或精确 Go 测试引用时作为可选事实；明确生产输入不能
由模型声明覆盖。非 Go 的既有/新增文件归属由原白盒设计声明关联，再由原独立 QA Review
读取代码、配置及签发的源/候选差异逐项判断。`QA_ARTIFACT` 只冻结隔离工作区的真实
identity 和完整 raw diff 供这次审查，不提前声称 test-only 或生产等价。每条 case/shared-step
的 PASS 与非空实际 reason 同时覆盖其材料归属及生产未污染；不确定或属于生产则 FAIL
回原设计责任，不产生新的查询、角色或审查轮。

原审查在 exact candidate/manifest 上接受、case set FROZEN 后，`REVIEW_READY` 才结合
该语义判断与程序核验的源、文件关联、mode/blob 及完整 diff 装配生产等价和 GateView。
GateView 只排除已接纳的独立 QA 产物实际改动的文件和原生输入图识别的测试；用例声明了
开发者交付的文件，质量门仍能读取。
这份证据是绑定的独立判断加机械身份核验，不是完整原生依赖图证明；未审/FAIL 材料不能
提升、排除质量门或获得这些旗标。删除与 rename 每个实际存在端点仍逐值核验。

## 设计续作与修订

用例因执行时写不出调用、跑不起来或没有通过而退回时，执行记录和裁决理由写在 `revision.feedback` 与 `exchange` 中对应的那一处，
修订方法与审查退回相同。和用到的共享步骤一起没通过的用例只在 `exchange` 中给出意见，不用答复。按已确认需求纠正调用、共享准备、白盒测试正文或取证判据，保留验收标准。
原执行结论保持不变。

用户重开执行没有通过的用例时，`revision.failedRuns` 给出上次执行与判据的差异和执行记录，用户写的理由在 `notes`。
只重开已通过的用例时没有 `failedRuns`。用户重开不计入次数上限。

执行中断后，普通可执行性修订与复审可读取 `revision.executionInterruption`。
`missingCalls` 按原执行计划和当时已接纳的调用列出原中断时的缺项，格式与 `calls` 相同。单次
重试可能只签发其中一项。`noValidSubmission` 仅说明该回合缺少有效提交，`reported` 保留执行者的中断说明。两者都不构成执行结论或新的验收条件。
获批的 `CASE_EXECUTABILITY` 修订可以用 `checkpoint` 分次补充。当前进度见 `cases` 和
`sharedSteps`。每次检查点至少补齐一项仍需执行且允许修改的缺失调用，或修订一项
本次退回且仍与审查原稿相同的可改用例或共享步骤。两类事项可分次处理，不能重新产生
缺项或恢复退回原稿。多个用例引用同一共享准备只计一项。全部处理后可继续完善实际验证和失败对照，直接送审。
保留有效准备操作，准备不能代替验证。改用更简单的等效方法时，
同步替换相关步骤和判据中的取证方法，删除被替代的工具自检，保留所有验收条件和错误对照。
送审时，原缺项中仍被使用且本次允许修改的调用必须有实际 `operations` 或精确 Go 测试引用。
只改文字或清空操作不能完成修订。原中断与补齐后的操作一起交独立审查，
已删除的调用不再要求补交。

无指定修订集合的设计续作只提交必要增量：省略的 case/shared-step 及原覆盖保留。
`cases` 条目的 `case`、`sharedSteps` 条目的 `step` 选择原列表的一基序号以修改该项；
不选择时是新增，稳定 ID 由程序分配。`removeCases` / `removeSharedSteps` 明确选择
原序号删除，`replace: true` 明确替换整个集合，不能同时逐项删除。删除 case 同时移除
其覆盖边；悬空共享引用仍拒绝。用例的 `sharedSteps` 选择原共享说明加新增说明的序号。

`coverage` 按原签发验收点顺序返回，每项选择原用例加新用例的序号。`[]` 清除该点
关系；`null` 保留原关系。合并后的完整 Manifest/Version 给独立审查、恢复和覆盖校验
消费，不建立第二份草稿或审批账。已审返修没有实质新增、修改、删除或真实测试材料
改动时拒收；重复摘要或重列原缺口不是修复。未受影响的原批准仍按完整内容与候选
视图继承，初次设计与未完草稿登记不等于覆盖 PASS。

输入含 `affectedCases` 时，写法与上面相同，每条受影响的用例都要答一次：在 `cases` 中用 `case` 写明
编号并给出改动的字段，或把编号列入 `removeCases` 删除，顺序不限。这些用例引用的共享步骤有变化时，
在 `sharedSteps` 中用 `step` 写明编号，未改的省略。程序保留原身份、未改字段、未受影响用例及原覆盖，
不填写 `caseId`、保留列表或 `coverage`。悬空引用和覆盖缺口仍须修正。改动省略 `files`
保留原文件关联，明确提交 `[]` 清除它。受影响部分仍由原独立审查验收。

## 验证取舍

`engine.validation.observation` 将当前波次尚未完成的 EXECUTION_SCOPE 与 GATE_IMPACT
投影为一个签发包，使用原生只读 worker 材料和原 WORKER_RESULT 接纳路径。
模型按输入顺序返回 scopes/gateImpacts 判断数组。受影响用例使用签发列表的一基序号表达
语义选择；程序回填原身份、kind、波次、状态和绑定，不要求模型填写 ID 或重复原对象。
程序先核完整包的当前输入身份，再在同一事务逐项调用原 observation validator；任何
一项非法不会留下包内部分判断。发现裁决（ADJUDICATE）不属该职责，由主代理核实后提交；
原 typed Operator observation API 同样保留。

EXECUTION_SCOPE 按 `approvedCases` 的一基序号选择受影响用例并说明实际理由。程序将
所选项与原 `mustExecute` 合并，再核验最终非空集合；不要求模型重列必跑项。未纳入
最终集合的用例须有真实、未受影响的原始 PASS。GATE_IMPACT 只根据该门
原始 PASS 和当前原生范围安排 INHERIT/RERUN，不提供门审结论；实际门审输入保持其
原有 QA 隔离。判断包的有限职责、TaskKey 和重试策略由原波次、输入摘要、步骤声明与
Attempt 拥有；开发计划、路线、额外额度、豁免和处置仍通过原 typed Ask 请求用户决定。
