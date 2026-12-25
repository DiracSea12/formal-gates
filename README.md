# formal-gates

[![Release](https://img.shields.io/github/v/release/DiracSea12/formal-gates)](https://github.com/DiracSea12/formal-gates/releases)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.24.2%2B-00ADD8.svg)](go.mod)

**让 AI 写代码时，像一个靠谱的团队那样走流程：先把需求说清楚，再写，再由别人审、别人测，全部过关才算完成。**

支持 Claude Code、Codex、Cursor、DeepSeek Harness、ZCode、WorkBuddy、Devin。

[English](README_EN.md) | [中文](README.md)

[快速开始](#快速开始) · [怎么用](#用起来是什么样的) · [常用操作](#常用操作) · [遇到问题](#遇到问题) · [常见问题](#常见问题) · [文档](#深入了解)

---

## 为什么用它？

AI 编程助手改小东西很顺手，改动一大，问题就来了。formal-gates 针对的就是这些：

| 常见问题 | formal-gates 的做法 |
| --- | --- |
| 需求没对齐就开写，写到一半发现理解错了 | 先把需求、方案、验收标准写成一份正式文档，你确认后才动手 |
| 自己写、自己审、自己说“好了” | 写、审、测分别交给**互相隔离**的 AI 会话，审查者看不到开发者的思路 |
| 对话一长就忘事，定好的决定被推翻 | 每一步的进度和结果由**程序**记录在项目里，不靠 AI 的记忆 |
| 中途断了不知道做到哪 | 说一句“继续”，从断开的地方接着跑 |
| AI 自作主张替你拍板 | 启动、处置审查意见、回退等关键决定，**只能由你来做** |

> [!NOTE]
> formal-gates 默认不打扰你。普通改动只会顺带提醒一次，**只有你明确说要走，才会启动正式流程**。

## 快速开始

### 方式一：让 AI 帮你装

把下面这段话发给你正在用的 AI 助手：

```text
请帮我安装 formal-gates：到 https://github.com/DiracSea12/formal-gates/releases
下载最新版本的源码包并解压，在解压目录里运行安装脚本（macOS/Linux 用 install.command，
Windows 用 install.bat），--host 填你自己这个工具对应的值，--scope 用 global，
并用 --version（Windows 为 -Version）指定刚才下载的版本号；脚本不会自动识别所在源码包的版本。
装完把安装结果告诉我。
```

### 方式二：自己装

不需要装 Go。到 [Releases](https://github.com/DiracSea12/formal-gates/releases) 下载源码包，解压后在包里运行：

```bash
# macOS / Linux
./install.command --version vX.Y.Z --host claude --scope global

# Windows
install.bat -Version vX.Y.Z -Host claude -Scope global
```

把 `vX.Y.Z` 换成下载的发行版本，`--host` 换成你用的工具。

| 你用的工具 | `--host` 填 |
| --- | --- |
| Claude Code | `claude` |
| Codex | `codex` |
| Cursor | `cursor` |
| DeepSeek Harness | `dsh` |
| ZCode | `zcode` |
| WorkBuddy | `workbuddy` |
| Devin | `devin` |

> [!TIP]
> 每个环节都可以指定由哪个工具来执行，不一定是你正在对话的那个。没有指定时由发起流程的工具自己执行：Claude Code、Codex、DeepSeek Harness 在当前对话里派子代理，Cursor、ZCode、WorkBuddy、Devin 由程序另开独立会话。后四个工具发起的流程目前拿不到运行命令的权限，开发和返修会被拒绝，见[原生安装](references/install-and-hooks.md#原生安装)。

- 安装脚本支持 macOS（Apple 芯片和 Intel）、Linux x86_64、Windows x86_64。
- `--scope global` 装给当前用户的所有项目；`--scope project --project <项目路径>` 只装到某个项目。
- 安装发布版本时，macOS/Linux 用 `--version vX.Y.Z`，Windows 用 `-Version vX.Y.Z`，也可设置 `FORMAL_GATES_VERSION`。安装早期版本如 `v0.1.0` 时，使用该版本发布的脚本。从当前源码本机构建时，按[原生安装说明](references/install-and-hooks.md#原生安装)安装。
- 从旧版本升级，加上 `--force`（Windows 为 `-Force`）。

安装器会校验下载文件的 SHA256，并把规则和 hook 合并进你工具的配置里。你已有的配置和 hook 不会被覆盖。

### 开始用

打开你的 AI 工具，说：

> 帮我用 formal-gates 处理这次改动。

## 用起来是什么样的？

```mermaid
flowchart LR
    A[说清需求] --> B[选流程并决定启动] --> D[产品审<br/>技术审]
    D --> E[分批开发] --> F[QA 与质量门]
    F -->|有问题| G[返修] --> F
    F -->|全部通过| H[封存完成]
    classDef you fill:#fff3cd,stroke:#d4a106,color:#000
    class B,D you
```

<sub>黄色的步骤需要你参与，其余由程序自动推进。</sub>

| 步骤 | 发生什么 | 你要做什么 |
| --- | --- | --- |
| 1. 说清需求 | AI 读你的仓库，把需求、方案、验收标准写进一份正式需求文档 | 回答它真正拿不准的问题 |
| 2. 选流程并启动 | 一并展示绑定的需求、方案和配置，可以选跑哪些环节（审查、QA、质量门等） | 在面板里点选，或直接在对话里说；本次选择同时决定启动 |
| 3. 产品审、技术审 | 两个独立的审查者挑方案的毛病，技术审还会把活拆成若干批次 | 在同一表单决定同期的审查意见和开发计划改动，计划改动合成一项：勾选即采纳，默认全部勾选，只有主代理核实不成立的意见默认不勾选。对计划有异议就写在说明里，会先改好计划再开工 |
| 4. 分批开发 | 每个批次由一个全新的 AI 会话来写，互不串味 | 等着 |
| 5. QA 与质量门 | 独立的 QA 和多道质量门（实现质量、复杂度等）检查成果，有问题统一返修 | 等着。用例同一处反复审不过时，主代理裁决并在对话里告诉你结果和理由，流程不停；不同意直接说。只有要改需求或方案时才请你决定 |
| 6. 封存完成 | 全部通过后封存（Seal），清理临时资源 | 收货 |

一次对话大概是这样的（示意，实际措辞会不同）：

```text
你：帮我用 formal-gates 给 todo 工具加一个归档命令，完成的任务能移进归档，还能查看归档列表。

AI：我读了仓库。有一点需要你定：归档后的任务是否还能恢复？
你：可以恢复。

AI：需求文档已留档。当前方案是把完成任务移入归档，并提供列表和恢复命令。配置面板已经打开，你可以在面板里选，也可以直接告诉我。
你：用默认配置。

AI：已选“默认”，按本次需求、方案和配置启动。

AI：产品审提出 2 条问题（当前问题和具体改法如下……），请在当前宿主的专用确认窗口处置；原报告保留可查。
    ……
AI：全部门审通过，已封存。交付版本 3f2c1ab，改动 6 个文件：归档命令、归档列表和恢复命令。用时 1 小时 20 分钟……
```

## 常用操作

| 想做什么 | 怎么做 |
| --- | --- |
| 打开配置面板 | 对 AI 说“打开面板”，或在项目目录的终端运行 `formal-gates config` |
| 选流程配置 | 面板里点，或直接在对话里告诉 AI，两种方式都行 |
| 中断后继续 | 对 AI 说“继续” |
| 想回退到某一步 | 在对话里提出，程序会弹出确认让你批准 |
| 跑全量测试 | 按项目自身规则和已确认检查合同执行，保留实际执行证据 |

### 内置的两套配置

| 配置 | 包含什么 | 适合 |
| --- | --- | --- |
| **默认** | 审查、开发、质量门都开，**不跑**普通 QA | 大多数改动，省时省 token |
| **全量路线** | 全部环节都开，包括黑盒 QA 和白盒 QA | 重要改动，最稳，但更慢、更费 token |

可以在面板里复制、修改、另存成你自己的配置，也可以给每个环节分别指定平台、模型和推理强度。

“验证取舍”决定返修后哪些测试和门要重做。它随 QA 和质量门启用，不能单独关闭。

## 遇到问题

| 现象 | 原因和办法 |
| --- | --- |
| 新开对话时，AI 说发现了残留的流程状态 | 之前有一次流程没走完。告诉 AI 是继续推进，还是通过流程结束它。AI 不会自己处理 |
| 提示版本或安装身份不匹配，拒绝读写 | 让 AI 用 `workflow diagnose` 查看原因。换回运行这个流程的原安装后可以继续。[经确认的兼容升级](references/install-and-hooks.md#原生安装)只在原安装仍在使用、新版本的状态格式和流程定义都没变时才能延续原流程 |
| 重新安装时停下来，列出了一些冲突文件 | 你改过的提示词和新版本冲突了。先备份，决定保留哪个或手动合并，再重装。`--force` 也不会强行覆盖 |
| 提示派发模块没有响应 | 任务还没派出去，或者派出去后收不到进展。提示里给了代码或调用方法时照它做，否则退出并重新打开运行这个流程的会话，再说“继续”。已完成的部分会保留 |
| Devin 安装提示配置文件不能写 | 配置文件里带了注释（JSONC），暂不支持。去掉注释后重装 |

## 自定义审查标准

审查和质量门的要求都是普通 Markdown，直接改就行，改完不用重新编译：

- `gates/*.md`：各道质量门的检查标准
- `prompts/actions/*.md`、`prompts/reviewer-base.md`：各角色的工作说明
- `prompts/shared/*.md`：多个角色共用的规则，改一处所有引用它的角色都生效

注意要改**已安装**的那份（例如 `~/.claude/skills/formal-gates/`），改源码目录里的不会生效。重新安装时，你改过的文件会被保留。

## 卸载

参数和安装时保持一致：

```bash
# macOS / Linux
~/.local/bin/formal-gates uninstall --host claude --scope global

# Windows
%LOCALAPPDATA%\formal-gates\bin\formal-gates.exe uninstall --host claude --scope global
```

卸载只会删除 formal-gates 自己加的东西，你自己的配置和 hook 会保留。

## 常见问题

**进度存在哪？**
在项目目录的 `.gates/` 下。这也是“断了能接着跑”的原因。

**AI 会不会替我点“同意”？**
不会。本次路线/配置选择同时决定启动；测试授权遵守项目自身规则；回到已完成节点、通过对话跳过后续已选节点，以及处置需求、产品审和技术审意见，需要你在当前宿主的专用确认窗口亲自决定。你直接在配置面板修改并保存后续节点时，真实选择直接生效。面板只供配置和查阅，专用确认窗口不是设置面板。普通权限跟随 AI 工具的 YOLO/bypass 设置，受保护决定仍须你本人作出。

**为什么写和审要分成不同会话？**
同一个会话既写又审，很容易“自己觉得没问题”。分开以后，审查的 AI 只看到需求和代码改动，不知道开发时是怎么想的，挑毛病更客观。

**会很费 token 吗？**
会比直接让 AI 改更费，因为多了审查和检查。“默认”配置不跑普通 QA，比较省；“全量路线”最费。小改动不需要走正式流程。

**支持 Git 以外的版本控制吗？**
支持 Git、SVN 和 Perforce（P4）。

## 深入了解

这份 README 只讲怎么用。想了解内部机制：

| 文档 | 讲什么 |
| --- | --- |
| [一次完整运行的例子](references/example-run.md) | 从需求到封存，一次运行的全过程 |
| [正式流程规则](references/formal-flow.md) | 每一步的确认点、收据和调用方式 |
| [配置说明](references/user-configuration.md) | 面板、配置库、轮数上限、执行组 |
| [安装与 Hook](references/install-and-hooks.md) | 每个工具具体写了哪些文件 |
| [大任务拆分](references/sliced-runs.md) | 拆成多个分片并行开发、最后合并 |
| [版本控制快照](references/vcs-snapshots.md) | Git / SVN / P4 下怎么冻结和提交 |
| [QA 规则](references/qa-operations.md) | 黑盒、白盒 QA 怎么设计和执行用例 |

## 参与开发

从源码构建需要 Go 1.24.2 或更高版本。源码构建出的程序只用于验证，不能用来正式安装：

```bash
go build -o bin/formal-gates ./cmd/formal-gates
bin/formal-gates package validate --root .
bin/formal-gates canary portable --root . --format json
```

Windows 下用 `bin\formal-gates.exe`。更多检查见[本地验证](references/local-validation.md)。改了行为请同步更新 [CHANGELOG](CHANGELOG.md)，问题和建议欢迎提 [Issue](https://github.com/DiracSea12/formal-gates/issues)。

## 许可证

[MIT](LICENSE)
