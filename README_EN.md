# formal-gates

[![Release](https://img.shields.io/github/v/release/DiracSea12/formal-gates)](https://github.com/DiracSea12/formal-gates/releases)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.24.2%2B-00ADD8.svg)](go.mod)

**Make your AI coding assistant work like a reliable team: agree on the requirements first, then build, then have someone else review and test it. Nothing counts as done until it passes.**

Works with Claude Code, Codex, Cursor, DeepSeek Harness, ZCode, WorkBuddy, and Devin.

[English](README_EN.md) | [中文](README.md)

[Quick start](#quick-start) · [How it works](#what-does-using-it-look-like) · [Everyday actions](#everyday-actions) · [Troubleshooting](#troubleshooting) · [FAQ](#faq) · [Docs](#learn-more)

---

## Why use it?

AI coding assistants handle small edits well. Larger changes tend to go wrong in predictable ways, and formal-gates targets each of them:

| Common problem | What formal-gates does |
| --- | --- |
| Coding starts before the requirements are clear, and the misunderstanding shows up halfway through | Requirements, plan, and acceptance criteria go into one formal document, and work starts only after you confirm it |
| The same agent writes, reviews, and approves its own work | Writing, reviewing, and testing run in **isolated** AI sessions. Reviewers never see the developer's reasoning |
| Long conversations forget things, and earlier decisions get overturned | The **program** records every step and its result in your project, so nothing depends on the AI's memory |
| A broken session leaves you not knowing where things stopped | Say "continue" and it picks up where it stopped |
| The AI makes decisions that should be yours | Key decisions such as starting, deciding on review findings, and going back are **yours alone to make** |

> [!NOTE]
> formal-gates stays out of your way by default. For ordinary edits it mentions itself once at most. **The formal workflow only starts when you explicitly ask for it.**

## Quick start

### Option 1: let your AI install it

Paste this into the AI assistant you're using:

```text
Please install formal-gates: download the latest source archive from
https://github.com/DiracSea12/formal-gates/releases, extract it, and run the install script
inside it (install.command on macOS/Linux, install.bat on Windows). Set --host to the value
for the tool you are running in, use --scope global, and pass the downloaded version with --version
(-Version on Windows); the script does not detect the archive's own version. Tell me the result when done.
```

### Option 2: install it yourself

You don't need Go. Download the source archive from [Releases](https://github.com/DiracSea12/formal-gates/releases), extract it, and run this inside the extracted folder:

```bash
# macOS / Linux
./install.command --version vX.Y.Z --host claude --scope global

# Windows
install.bat -Version vX.Y.Z -Host claude -Scope global
```

Replace `vX.Y.Z` with the release version and set `--host` to the tool you use.

| Your tool | `--host` value |
| --- | --- |
| Claude Code | `claude` |
| Codex | `codex` |
| Cursor | `cursor` |
| DeepSeek Harness | `dsh` |
| ZCode | `zcode` |
| WorkBuddy | `workbuddy` |
| Devin | `devin` |

> [!TIP]
> Each stage can be run by a different tool, not necessarily the one you're chatting in. Stages you leave unassigned run on the tool that started the workflow: Claude Code, Codex, and DeepSeek Harness use subagents in the current conversation, while Cursor, ZCode, WorkBuddy, and Devin get separate sessions opened by the program. Workflows started from those last four can't pass on permission to run commands yet, so development and repair are refused; see [native installation](references/install-and-hooks.md#原生安装).

- The install scripts support macOS (Apple silicon and Intel), Linux x86_64, and Windows x86_64.
- `--scope global` installs for all of your projects. `--scope project --project <path>` installs into a single project.
- To install a release, pass `--version vX.Y.Z` (Windows: `-Version vX.Y.Z`) or set `FORMAL_GATES_VERSION`. For an early release such as `v0.1.0`, use the installer published with that release. For a local build from the current source, follow the [native installation instructions](references/install-and-hooks.md#原生安装).
- When upgrading from an older version, add `--force` (Windows: `-Force`).

The installer verifies the downloads' SHA256 checksums, then merges its rules and hooks into your tool's configuration. Your existing settings and hooks are left untouched.

### Start using it

Open your AI tool and say:

> Use formal-gates for this change.

## What does using it look like?

```mermaid
flowchart LR
    A[Clarify] --> B[Pick a route and start] --> D[Product review<br/>Technical review]
    D --> E[Build in batches] --> F[QA and gates]
    F -->|problems found| G[Repair] --> F
    F -->|all passed| H[Seal]
    classDef you fill:#fff3cd,stroke:#d4a106,color:#000
    class B,D you
```

<sub>Yellow steps need you. The program drives everything else.</sub>

| Step | What happens | What you do |
| --- | --- | --- |
| 1. Clarify | The AI reads your repo and writes the requirements, plan, and acceptance criteria into one formal document | Answer the questions it genuinely can't resolve |
| 2. Pick a route and start | You see the requirements, plan, and configuration together, and choose which stages run (reviews, QA, quality gates, …) | Click in the panel, or just say it in chat. This choice also starts the run |
| 3. Product and technical review | Two independent reviewers look for problems in the plan. The technical review also splits the work into batches | Decide on the findings and the development plan of the same round in one form. The plan is one item, however many changes it has. Checked items are accepted. All start checked except findings the main agent verified as invalid. Write any objection to the plan in the note, and the plan is revised before work starts |
| 4. Build in batches | Each batch is written by a fresh AI session, so context doesn't leak between batches | Wait |
| 5. QA and gates | Independent QA and several quality gates (implementation quality, complexity, …) check the result. Problems are fixed in one combined repair round | Wait. If the same part of the test cases keeps failing review, the main agent rules on it and tells you the outcome and reason in chat without stopping. Say so if you disagree. You are asked only when the requirements or the plan must change |
| 6. Seal | Once everything passes, the result is sealed and temporary resources are cleaned up | Take delivery |

A conversation looks roughly like this (illustrative; real wording varies):

```text
You: Use formal-gates to add an archive command to the todo tool. Completed tasks
     should move into an archive, and I want to list the archive.

AI:  I've read the repo. One thing for you to decide: can archived tasks be restored?
You: Yes.

AI:  The requirements are saved. The plan moves completed tasks into an archive
     and adds list and restore commands. The configuration panel is open.
     Pick there, or just tell me.
You: Use the default configuration.

AI:  "默认" (Default) selected. Starting with these requirements, this plan, and this configuration.

AI:  Product review raised 2 issues (current problems and proposed changes below…).
     Decide them in your current host's dedicated confirmation window. The original report remains available.
     …
AI:  All gates passed and the run is sealed. Delivered as 3f2c1ab, 6 files changed:
     the archive command, the archive list, and the restore command. Took 1 h 20 min…
```

## Everyday actions

| You want to… | Do this |
| --- | --- |
| Open the configuration panel | Tell the AI "open the panel", or run `formal-gates config` in your project directory |
| Choose a route | Click in the panel or tell the AI in chat. Either works |
| Resume after an interruption | Tell the AI "continue" |
| Go back to an earlier step | Ask in chat; the program shows a confirmation for you to approve |
| Run the full test suite | Follows your project's own rules and the confirmed check contract, and keeps the actual execution evidence |

### Two built-in configurations

| Configuration | What it includes | Good for |
| --- | --- | --- |
| **默认 (Default)** | Reviews, development, and quality gates on; ordinary QA **off** | Most changes. Faster and uses fewer tokens |
| **全量路线 (Full route)** | Everything on, including black-box and white-box QA | Important changes. The most thorough, but slower and more token-hungry |

You can copy, edit, and save your own configurations in the panel. You can also set the platform, model, and reasoning effort separately for each stage.

The judgement stage (验证取舍) decides which tests and gates to redo after a repair. It runs with QA and the quality gates and cannot be turned off on its own.

## Troubleshooting

| Symptom | Cause and fix |
| --- | --- |
| In a new conversation, the AI reports leftover workflow state | An earlier run didn't finish. Tell the AI whether to continue it or end it through the workflow. The AI won't decide on its own |
| A version or installation identity mismatch blocks reads and writes | Ask the AI to inspect the cause with `workflow diagnose`. You can continue after switching back to the installation that runs this workflow. A [confirmed compatible upgrade](references/install-and-hooks.md#原生安装) keeps the run going only while that installation is still in use and the new version has the same state format and workflow definition |
| Reinstalling stops and lists conflicting files | Prompts you edited conflict with the new release. Back them up, decide what to keep or merge them by hand, then reinstall. `--force` won't overwrite them either |
| The dispatch module isn't responding (派发模块没有响应) | The task wasn't sent out, or its progress can't be received. If the message gives code or a call to make, use it. Otherwise exit and reopen the session that runs the workflow, then say "continue". Finished work is kept |
| The Devin install says it can't write the config file | The config file contains comments (JSONC), which isn't supported yet. Remove the comments and reinstall |

## Customize the review criteria

Review and gate instructions are plain Markdown. Edit them directly; nothing needs to be recompiled:

- `gates/*.md`: what each quality gate checks
- `prompts/actions/*.md`, `prompts/reviewer-base.md`: instructions for each role
- `prompts/shared/*.md`: rules shared by several roles; edit once and every role that uses them picks it up

Edit the **installed** copy (for example `~/.claude/skills/formal-gates/`). Changes to the source checkout have no effect. Reinstalling keeps your edits.

## Uninstall

Use the same options you installed with:

```bash
# macOS / Linux
~/.local/bin/formal-gates uninstall --host claude --scope global

# Windows
%LOCALAPPDATA%\formal-gates\bin\formal-gates.exe uninstall --host claude --scope global
```

Uninstalling removes only what formal-gates added. Your own settings and hooks stay.

## FAQ

**Where is progress stored?**
Under `.gates/` in your project. That's what makes resuming possible.

**Can the AI click "approve" for me?**
No. Choosing the route and configuration is also your decision to start. Test authorization follows your project's own rules. Returning to a completed node, skipping a selected future node through chat, and deciding requirements, product review, or technical review findings need your decision in the current host's dedicated confirmation window. Changes you personally save to future nodes in the configuration panel take effect directly. The panel provides configuration and reference views; it cannot replace that confirmation window. Ordinary permissions follow your tool's YOLO/bypass setting, while protected decisions still require you.

**Why separate the writer and the reviewer?**
An agent that reviews its own work tends to find nothing wrong. A separate reviewer sees only the requirements and the code change, not the developer's reasoning, so its review is more objective.

**Does it use a lot of tokens?**
More than letting the AI edit directly, because of the extra reviews and checks. "默认" (Default) skips ordinary QA and is the cheaper option; "全量路线" (Full route) costs the most. Small changes don't need the formal workflow.

**Does it support version control other than Git?**
Yes: Git, SVN, and Perforce (P4).

## Learn more

This README only covers usage. For how things work inside (the reference docs are in Chinese):

| Document | Covers |
| --- | --- |
| [A complete example run](references/example-run.md) | One run from requirements to seal |
| [Formal workflow rules](references/formal-flow.md) | Confirmation points, receipts, and invocation forms |
| [Configuration](references/user-configuration.md) | The panel, configuration library, round limits, and execution groups |
| [Installation and hooks](references/install-and-hooks.md) | Exactly which files each tool gets |
| [Splitting large tasks](references/sliced-runs.md) | Building in parallel slices and merging them |
| [VCS snapshots](references/vcs-snapshots.md) | How freezing and committing work under Git, SVN, and P4 |
| [QA rules](references/qa-operations.md) | How black-box and white-box QA design and run test cases |

## Contributing

Building from source requires Go 1.24.2 or later. A source build is for validation only and can't be used for a real install:

```bash
go build -o bin/formal-gates ./cmd/formal-gates
bin/formal-gates package validate --root .
bin/formal-gates canary portable --root . --format json
```

On Windows, use `bin\formal-gates.exe`. See [local validation](references/local-validation.md) for more checks. Update the [CHANGELOG](CHANGELOG.md) when you change behavior, and open an [issue](https://github.com/DiracSea12/formal-gates/issues) for bugs or ideas.

## License

[MIT](LICENSE)
