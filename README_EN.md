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
| The AI makes decisions that should be yours | Starting, deciding on review findings, going back, and running the full test suite are **yours alone to approve** |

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
./install.command --host claude --scope global

# Windows
install.bat -Host claude -Scope global
```

Set `--host` to the tool you use:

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
> Each stage can be run by a different tool, not necessarily the one you're chatting in. If you start the workflow from Cursor, ZCode, WorkBuddy, or Devin, pick a **different** tool for the execution stages. Claude Code, Codex, and DeepSeek Harness can run stages themselves.

- The install scripts support macOS (Apple silicon and Intel), Linux x86_64, and Windows x86_64.
- `--scope global` installs for all of your projects. `--scope project --project <path>` installs into a single project.
- To pick a version, add `--version v0.1.0` (Windows: `-Version v0.1.0`). Without it, the script reads `FORMAL_GATES_VERSION`, then falls back to `v0.1.0`; it does not use the version of the archive it runs from.
- When upgrading from an older version, add `--force` (Windows: `-Force`).

The installer verifies the downloads' SHA256 checksums, then merges its rules and hooks into your tool's configuration. Your existing settings and hooks are left untouched.

### Start using it

Open your AI tool and say:

> Use formal-gates for this change.

## What does using it look like?

```mermaid
flowchart LR
    A[Clarify] --> B[Pick a route] --> C[Confirm start] --> D[Product review<br/>Technical review]
    D --> E[Build in batches] --> F[QA and gates]
    F -->|problems found| G[Repair] --> F
    F -->|all passed| H[Seal]
    classDef you fill:#fff3cd,stroke:#d4a106,color:#000
    class B,C,D you
```

<sub>Yellow steps need you. The program drives everything else.</sub>

| Step | What happens | What you do |
| --- | --- | --- |
| 1. Clarify | The AI reads your repo and writes the requirements, plan, and acceptance criteria into one formal document | Answer the questions it genuinely can't resolve |
| 2. Pick a route | A configuration panel opens so you can choose which stages run (reviews, QA, quality gates, …) | Click in the panel, or just say it in chat |
| 3. Confirm start | The AI explains the current issues and concrete approach; the full requirements remain available | Say "confirm start" |
| 4. Product and technical review | Two independent reviewers look for problems in the plan. The technical review also splits the work into batches | Accept, reject, or defer each finding, then confirm the development plan |
| 5. Build in batches | Each batch is written by a fresh AI session, so context doesn't leak between batches | Wait |
| 6. QA and gates | Independent QA and several quality gates (implementation quality, complexity, …) check the result. Problems are fixed in one combined repair round | Wait |
| 7. Seal | Once everything passes, the result is sealed and temporary resources are cleaned up | Take delivery |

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

AI:  "默认" (Default) selected. Confirm start?
You: Confirm start.

AI:  Product review raised 2 issues (current problems and proposed changes below…).
     Decide them in your current host's dedicated confirmation window. The original report remains available.
     …
AI:  All gates passed and the run is sealed. Summary of changes…
```

## Everyday actions

| You want to… | Do this |
| --- | --- |
| Open the configuration panel | Tell the AI "open the panel", or run `formal-gates config` in your project directory |
| Choose a route | Click in the panel or tell the AI in chat. Either works |
| Resume after an interruption | Tell the AI "continue" |
| Go back to an earlier step | Ask in chat; the program shows a confirmation for you to approve |
| Run the full test suite | The program asks for your approval for that run specifically. No other confirmation counts as approval |

### Two built-in configurations

| Configuration | What it includes | Good for |
| --- | --- | --- |
| **默认 (Default)** | Reviews, development, and quality gates on; ordinary QA **off** | Most changes. Faster and uses fewer tokens |
| **全量路线 (Full route)** | Everything on, including black-box and white-box QA | Important changes. The most thorough, but slower and more token-hungry |

You can copy, edit, and save your own configurations in the panel. You can also set the platform, model, and reasoning effort separately for each stage.

## Troubleshooting

| Symptom | Cause and fix |
| --- | --- |
| In a new conversation, the AI reports leftover workflow state | An earlier run didn't finish. Tell the AI whether to continue it or end it through the workflow. The AI won't decide on its own |
| A version or installation identity mismatch blocks reads and writes | The run was created by an older version and can't be continued by this one. Start a new run with the current version. The AI can inspect the old one read-only with `workflow diagnose` |
| Reinstalling stops and lists conflicting files | Prompts you edited conflict with the new release. Back them up, decide what to keep or merge them by hand, then reinstall. `--force` won't overwrite them either |
| You get `HOST_SUBAGENT_UNAVAILABLE` | This stage's execution platform is the tool you're using, but that tool has no subagent interface the program can call (only Claude Code, Codex, and DeepSeek Harness do today). The task stays where it was. Open the panel, switch this stage to another platform, then say "continue" |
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
No. Starting a run and each specific full test invocation need your explicit authorization in chat. Returning to a completed node, skipping a selected future node through chat, and deciding requirements, product review, or technical review findings need your decision in the current host's dedicated confirmation window. Changes you personally save to future nodes in the configuration panel take effect directly. The panel provides configuration and reference views; it cannot replace that confirmation window. Ordinary permissions follow your tool's YOLO/bypass setting, while protected decisions still require you.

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
