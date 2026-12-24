# Gode

Pure-Go AI-Native Go IDE built on [MyGo](https://github.com/egoist/mygo), uniting **Winc** floating-island craft, **GoLand** daily ergonomics, and **Passenger** MCP AI-native collaboration.

## Highlights

- **Winc Island Architecture**: OKLCH-calibrated `Winc 夜航` (Dark) & `Winc 晴昼` (Light) palettes, Compact Middle Folders, Auto-Follow explorer, Provisional preview tabs, Side-by-Side Split Editor (`⌘\`), Bezier Ribbon Git Diff, and 3-Way Merge.
- **First-Class Go (`gopls` + `dlv` + `pprof`)**:
  - `workspace/applyEdit` refactors, selection-aware Quick Fixes (`⌥Enter`), auto-import on completion accept, Signature Help, Inlay Hints, Workspace Symbols (`⌘⌥O`), Type Definition (`⇧⌘B`), Smart Interface → Implementation Jump (`⌘B`), Cross-File Rename (`⇧F6`).
  - Native interactive `▶ Run` / `Debug` / `⚡ Profile Bench` CodeLens blocks above every Go test & benchmark, streaming `go test` with `-coverprofile` editor line coverage, and `pprof` CPU/Heap/Goroutine profiling with click-to-source.
  - Shared Delve DAP debugger with Goroutine switching, expandable struct/map/slice variable tree, frame-scoped Eval REPL, `⇧F7` Smart Step Into (`stepInTargets`), and `dlv attach`.
- **Passenger AI-Native MCP Gateway (39 Tools)**:
  - Unified local Unix Socket IPC (`gode --mcp <dir>`) with transparent Late-Attach when the GUI opens later.
  - Permission Broker with 120s approval modal, red/green Diff preview for `editor_edit`, per-tool session approval, Multi-File AI Review Queue, and 1-click Claude Code / Cursor registration.

## AI chat

Use the pencil on the conversation header or **Rename** in history to edit the title. The **+** button of the composer adds images, files, a workspace folder or IDE context, and lists slash commands, plugins and the permission mode; `/` and `@` open their lists as you type, and **⌘U** picks files. You can also paste a screenshot and click its thumbnail to preview it. Files marked **Path only** require a backend that can access that local path.

The composer styles Markdown as you type: headings, bold text, code, links and list markers. **Shift+Enter** continues a list or a quote, and an empty item ends it. The agent receives the text exactly as typed, and sent messages show it rendered.

After an answer, click a suggested question to edit it in the composer or press **Tab** to insert the first suggestion. Existing action shortcuts such as running tests can still run immediately. **Settings → AI & MCP → Generate follow-up suggestions** optionally sends excerpts of the latest question and answer to the same model for up to three suggestions. This is off by default and may incur additional usage. Local suggestions work without an extra request.

The context ring shows the model's capacity separately from the auto-compaction window. In a Claude Code chat, click the ring to keep your CLI settings, choose **Auto**, or pick a fixed window up to the model's capacity. Gode remembers the choice per model and applies it to the next interactive turn without editing Claude's settings.

### Chat snippets and command approvals

Plain text and unlabelled blocks offer **Copy** only. For a proposed commit message, ask for a `gitcommit` block. **Fill commit message** shows the repository, branch and existing draft before replacing it. Filling a draft leaves the index and commit history unchanged.

Use **Preview changes** on source code to insert at the cursor or replace the selection. Replacing the whole file takes a separate selection. **View diff** accepts matching unified patches for existing workspace text files. Confirmed changes go into editor buffers for review in the current conversation. For `bash`, `sh` and `shell`, **Run in Terminal** asks for confirmation each time.

In review mode, choose **Allow once** or open **Allow for session…** to inspect a reusable command permission. Gode checks the chat, provider, working directory, repository and branch. A Git staging permission covers exactly the listed files. You can also allow regular commits when the entire staged file list matches. File contents and the commit message may change. Pushes, amendments, deletions and compound shell commands still require separate approval.

Choose **Manage** above the composer to revoke one permission or all of them. Gode keeps these permissions in memory and clears them on restart, a backend change or a switch to read-only mode.

### Local skills and rules

Gode checks both `.agents` and `.agent` under the selected workspace roots and your home directory. Put a skill in `skills/<name>/SKILL.md` or `skills/<name>.md`. Include a short YAML `description` so the agent can choose it. Use `/name arguments` to invoke it directly. Workspace skills take precedence over personal skills with the same name.

Interactive chats provide a bounded skill catalog to the model. Claude and ACP agents use their own file tools to read a matching skill. Direct tool-calling models can request it by name. Skills marked `disable-model-invocation: true` or with `policy.allow_implicit_invocation: false` in `agents/openai.yaml` remain available for manual use only in Gode.

When using Claude Code, Gode leaves `CLAUDE.md` and native skills to Claude. If a skill is also linked from `.claude/skills`, Gode forwards the slash command and its arguments to Claude and omits the duplicate catalog entry. Gode still supplies additional `.agent` and `.agents` rules and skills. The IDE provides its editing tools, approval policy and active file context, so model behavior may differ from a standalone terminal session.

Rules in `rule/` and `rules/` load automatically, including nested Markdown, MDC and text files. Single `rule.md` and `rules.md` files also work. Gode includes up to 8 KiB per rule and 16 KiB in total. Click the context ring to inspect the sources.

### Agent plans and delegation

In **Agent** mode, the model can break down multi-step work and delegate independent tasks. To request a specific assignment, type `/delegate Trace the retry path and have another agent inspect the tests`. Use **Shift+Enter** for additional lines. The model decides which tools to call. Subagents can incur additional model usage.

When the backend reports a plan or a delegation, the reply shows a live checklist. Expand a subagent to read its result, or reopen a finished reply’s progress card to review the steps. The square button stops the current turn. The ring beside it shows context usage. Hover for counts or click for details.

- Claude Code uses native research and worker agents. Workers inherit the parent permission mode and use Gode’s editing tools.
- OpenAI-compatible models with tool calling can delegate up to three tasks per turn. Read-only explorers can run in parallel. Editing workers run sequentially and share the parent’s approvals and checkpoint.
- ACP uses the connected agent’s native planning and delegation capabilities. Availability and progress events depend on the provider.

In interactive Claude Code chats, the strip above the composer tracks background commands and agents while the parent is working. Expand it to see individual jobs. A partial reply can arrive before the last job finishes.

In Agent mode, if a subagent is interrupted or the final report never arrives, Gode can ask the parent to continue once in the same Claude session. This may use additional tokens. Gode preserves the existing permissions and does not resend your original prompt or attachments. Stopping the turn or denying an approval prevents automatic recovery. If recovery fails, Gode lists the confirmed and unfinished tasks in the conversation.

### Voice input on macOS

In the packaged app, click the microphone, then **Stop & transcribe** or **Cancel**. Recording stops automatically after 60 seconds. The transcript is editable and sending is manual. Gode removes the temporary recording after transcription or cancellation.

Gode requests on-device Apple speech recognition. If it is unavailable, Gode can use [whisper.cpp](https://github.com/ggml-org/whisper.cpp) locally. To enable the optional fallback, install `whisper-cpp` with Homebrew and place the multilingual [ggml-small.bin](https://huggingface.co/ggerganov/whisper.cpp/blob/main/ggml-small.bin) or [ggml-base.bin](https://huggingface.co/ggerganov/whisper.cpp/blob/main/ggml-base.bin) in `~/.config/gode/voice/`. Gode looks for `whisper-cli` in `/opt/homebrew/bin` and `/usr/local/bin`. It does not download a model or change system dictation settings.

## Comments in Markdown previews

Open a `.md` file in **Preview** or **Split**, select some text and choose **Comment**. The box opens right at the text. Press **Enter** to send and **Shift+Enter** for a new line, attach files with **+**, or dictate with the microphone. Diagrams have a comment button beside them.

A new comment is addressed to your agent, such as `@Claude`. Type `@` to choose another. **Queue for Claude** decides whether the comment goes to the agent. Unchecked, it stays a note. Requests on one document are answered in turn, so you can keep commenting while an agent works, or take a request out of the line.

Commented text is highlighted and pinned. The pin turns while an agent works and shows its sign when there is a new answer. Click a pin or a highlight to read the discussion, reply, resolve or delete it. The comment button in the toolbar lists all comments, including resolved ones and those whose text is gone.

Each comment has a conversation of its own, apart from the chat sidebar. The agent sees the document with unsaved changes, the commented text, attachments and the discussion in the comment.

If you ask for a change, the agent can edit the document. Comments always use review mode, whatever new chats default to, so accept or revert each edit in the comment. In files outside the workspace, which are read-only, agents only answer.

Comments follow their text as the document is edited, and are marked **Text changed** once it is rewritten or removed. They follow files renamed in Gode. They are stored on this computer in `~/.config/gode/doc_comments/`. They are not written to the document, so teammates don't see them.

## Mermaid previews

Open a Markdown file with a `mermaid` fence or a standalone `.mmd` or `.mermaid` file and choose **Preview** or **Split**. Gode draws supported flowcharts, sequence diagrams, Gantt charts, mind maps, pie charts, timelines, user journeys, class diagrams, ER diagrams, state diagrams and XY charts on its native canvas. Click an element to jump to its source line. Use the toolbar to zoom, expand long diagrams or open a larger viewer.

When a diagram uses unsupported syntax, Gode automatically switches that diagram to the [bundled offline Mermaid engine](internal/ui/mermaid/README.md) in the system WebView. Editing the source back to supported syntax restores the native canvas. If a WebView is unavailable, the source remains visible. See the [examples](docs/mermaid-native-examples.md) and [syntax coverage](docs/mermaid-native-expansion.md).

## Quick Start

```bash
# Build on macOS
python3 scripts/go-macos.py build -o bin/gode ./cmd/gode

# Build on Linux or Windows
go build -o bin/gode ./cmd/gode

# Run on any Go repository
./bin/gode /path/to/your/go-repo

# Jump directly into an already-open Gode window
./bin/gode /path/to/your/go-repo/main.go:42:10

# Run as MCP server (attaches to live GUI or falls back to headless with Late-Attach)
./bin/gode --mcp /path/to/your/go-repo

# Package macOS Gode.app
./scripts/package-macos.sh

# Build the native macOS bundle with MyGo and check AppKit keyboard focus
python3 scripts/go-macos.py tool mygo build -skip-dmg
python3 scripts/go-macos.py run scripts/check-macos-focus.go
```

The macOS wrapper applies the MyGo v0.11.1 window initialization fix in a
temporary Go workspace. It leaves the shared module cache unchanged.

After changing `fileAssociations` in `mygo.json`, run `python3 scripts/sync-macos-document-types.py` to refresh the macOS file and folder declarations.
