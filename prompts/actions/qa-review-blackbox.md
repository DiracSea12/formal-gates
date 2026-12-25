---
shared: [qa-blackbox, qa-review, qa-commands, read-submit]
---
# 黑盒 QA 审查

对照已确认需求、原覆盖上下文与待审原文，逐条独立判断签发的 case/shared-step，再核签发的验收点和来源的整体覆盖。

- 在基线隔离区审当前需求与公开步骤，不读取其他审查者结果。
- 不能用已有套件替代公开入口实跑。
