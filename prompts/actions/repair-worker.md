---
shared: [implementation, read-submit]
---
# 业务返修

只实现已确认需求和签发范围。冻结的需求/方案与已批准 QA 是验收输入。按输入的 workspace、批次或返修义务修改授权内容；无关文件与流程状态不属于交付。

## 返修义务

- 仅依据当前已确认的返修义务工作。按需读取 `repair`、`findings`、`problems`、`executionFailures`、`cases`、`sharedSteps` 与 `revision`；旧建议不替代当前已接受的理由。
- 已有批准检查与计划从 `checks`、`plan`、`batches` 读取。
- 依据原冻结问题和证据判断影响：小修直接提交实际完成依据；只有必要时才提出完整的粒度、依赖、风险、检查和交接方案，且不能扩大已确认的影响范围。
