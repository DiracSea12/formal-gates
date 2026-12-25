# 任务拆分与主线集成

拆分在技术审之后随开发计划确定：用户决定是否采纳计划改动后，程序绑定定下的计划中开发单元的边界、数量、依赖与并行度，
不另设拓扑确认；不拆分的理由留痕。start 不预判拆分、不创建 child。调用合同见
[正式流程](formal-flow.md)，计划依据见 [Batch ADR](../refactor-plan/adr-002-development-batching-and-verification-tiers.md)。

## 拆分判据

Batch 围绕连贯能力或风险闭环，具有独立 DoD/测试、稳定责任/接口/状态边界和恢复/回滚
协议，依赖屏障与交接成本可管理。Subtask 只是同一 Batch 的连续实现步骤，不独立派发。
编号、提交数、文件数、行数或开发阶段不能成为拆分理由；大而连贯的单一 run 是正常做法。

Run 级 split 与 Batch 分组分开。绑定之前可以调整拆法，绑定之后要改变就修改需求、重置或终止流程。
引擎校验已确认的拆分图，不从自然语言重新设计拆法。

## Child 与 merge

engine 从 master 的确认拓扑创建独立 child 工作区和 run，持久化 sliceID→childRunID。
child 继承整体产品/技术审和需求 revision，不重做受理与整体双审；child 从已确认拓扑投影精确开发计划，一致时沿用父确认；
只有实质变化才展示差异并请用户确认，不单独选择门子集。child 继承 master 绑定的配置名，按名现读同一配置库；
各批次、分片的同一职责共用节点开关、门集合、执行选择和轮数上限。
child 的候选不含普通黑盒/白盒 QA，不选择也不执行；master 按启用职责执行
merge QA 与 merge gate。容量允许时并行派发独立 child，依赖边等待由 engine 管理。

工作区间的依赖来自已确认开发单元的跨 owner 依赖，工作区图必须无环，不能依赖最终主线单元。
只有依赖工作区已经合并并通过配置所选合并门，程序才从该有效合并候选创建后继工作区；
无关 child 不构成屏障。确认展示按依赖层列出工作区分段，执行按各工作区自身依赖就绪推进。
段间门与最终合并门共用原验证波次、意见裁决和主线返修；普通 QA 只在最终主线候选执行。
工作区起点、合并顺序和已过门候选分别由原 workspace 证明、merge 收据和验证波次持有，恢复沿同一创建、释放和接纳路径。

运行中编辑绑定配置，保存后 master 与尚未进入主线的 child 在下一次派发评估读取新值，
不换绑、不生成改配置 Ask。未领取的派发改用新值；已领取调用按原配置跑完，关闭不撤回。
父流程正在对账分片输入、claims 未定时，改变验证路线的配置推迟评估；分片已进入主线后，
变化只在该片应用值历史中记为“已越过”，不再实际应用，剩余工作由 master 的合并 QA/门/返修承接。
配置与存量迁移的完整规则见[用户与项目设置](user-configuration.md#绑定与运行中生效)。

child 完整候选、适用门结果、成本和 durable receipt 固定后形成 SLICE_READY。
VCS adapter 集成 child，只有精确冲突需要语义选择时才派窄主线开发动作；adapter 核验
全部冲突解决后 resolve、commit/submit、snapshot。已合并的 child 重新交付时，在主线当前内容
（含已完成的返修）上再合并一次，主线整体重新验证。merge QA 在 child 开发时并发设计/
审查，最终在主线候选执行；merge gate 审集成变更、跨 child 接缝与完整需求符合性。

merge finding 由主线 worker 修复。只改 integration-owned 内容时只补 merge 双验证；
触及 child-owned 内容则在最终主线候选补该 child 的受影响义务，不回 child 开第二条
返修路径。AffectedChildSet、结果继承和 cleanup 均共用当前提交与恢复合同。

master 接收需求变化并级联受影响 child；未受影响 receipt 经精确绑定保留。reset/abort
和终态清理覆盖全部登记 child/merge 资源；不能手工创建第二个总任务、替换原基线或
绕过 engine 重拼集成顺序。Git/SVN/P4 通过同一 adapter 合同承载工作副本/client，
实际支持与验证以同一候选的 provider 证据为准。
