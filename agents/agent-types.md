# 宿主代理角色

本文件供宿主 adapter 与 hook 识别原签发职责，不授予模型派发或改写身份的权限。角色由当前 action 的 SpawnReceipt 与 lifecycle 原观测派生；主线程由原 owner 会话/转录识别。

## 角色与可写内容

| agent_type | 职责与可写内容 |
| --- | --- |
| development-worker | 已确认开发/返修范围内的代码 |
| qa-design | 白盒测试或黑盒用例材料 |
| product-review | 产品审，内容只读 |
| start-readiness | 技术准备审，内容只读 |
| qa-review | 用例审查，内容只读 |
| qa-execution | 原生事实与判据比较，内容只读 |
| gate-review / 具体门 | 实现门审，内容只读 |

## 写隔离

write_block 只是辅助写隔离：它从当前 engine 已签发的开发 Batch 判断开发边界，不维护第二份状态。

- 只限制活动开发 run 的仓库根及原 owner/角色；开发前、终态和明确位于仓库外的目标不启用。
- 活动开发期间，主线程不直接写代码或 run 状态；需求/方案编辑以原 intake artifacts 的受理/变更范围为准。
- 开发/返修与 QA 设计只写各自授权的内容；角色不采用静态文件白名单。

## 同宿主原生子代理

Claude Code、Codex 与 DeepSeek Harness 的同宿主原生子代理保留原 run/child 身份。hook 依据原生会话或 thread/turn 与已签发 worker 记录识别受管子代理；adapter 将开发/返修、QA 设计和门审映射到对应角色，接纳与恢复仍走原 engine 路径。
