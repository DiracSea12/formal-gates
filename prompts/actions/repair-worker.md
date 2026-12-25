---
shared: [implementation, read-submit]
---
# 业务返修

只在签发范围内实现已确认需求，按输入的 workspace、批次或返修义务修改授权内容。冻结的需求/方案与已批准 QA 是验收输入；无关文件与流程状态不属于交付。

## 返修义务

- 只依据当前已确认的返修义务工作。按需读取 `repair`、`findings`、`problems`、`executionFailures`、`cases`、`sharedSteps` 与 `revision`；旧建议与当前已接受的理由不同时，以后者为准。`findings` 每条的 `disposition` 标明处置：只有 `repair` 属于本次返修，其余是保留的历史证据。
- 已有批准检查与计划从 `checks`、`plan`、`batches` 读取。
- 依据冻结的问题和证据判断影响：小修直接提交实际完成依据；确有必要时才提出完整的粒度、依赖、风险、检查和交接方案，且不能扩大已确认的影响范围。
- 返修计划自动带上被返修那一轮候选中各批次的 FULL 和 EDIT 检查；可选检查用批准序号 `reuse`，`command` 只用于真正新写的本地调用。
