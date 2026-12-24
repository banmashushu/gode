# Changelog

## v0.9.6 (2026-12-24)

### 中文

> v0.9.5 因自动构建未完成，没有发布安装包。本版本包含 v0.9.5 的全部内容，见下方「设置不再丢失」「AI 预设的 API Key」等条目。

- **Markdown 文档评论**（PR #8 by @MingLiu0923）：
  - 在 `.md` 预览里选中文字即可评论，评论框在原文旁弹出。`@Claude` 等 agent 会在评论里回复，也可以修改文档，改动需要你审阅后接受或撤销。
  - 同一份文档的请求按顺序处理，agent 回复时可以继续提问，也能取消排队中的请求。不交给 agent 时，评论就是一条批注。
  - 表格、代码块和图表也能评论。评论会跟随原文移动，工具栏可以查看全部评论。评论只保存在本机，不会写进文档。
- **AI 输入框**（PR #8 by @MingLiu0923）：
  - 输入时直接显示 Markdown 样式，⇧↵ 自动续写列表和引用。发出的消息按 Markdown 显示。
  - `/`、`@` 和附件图标合并为一个 `+` 菜单，可添加文件（⌘U）、文件夹和上下文，或使用斜杠命令、插件和权限模式。直接输入 `/` 和 `@` 仍然有效。
  - 修复输入框有草稿时从列表选择斜杠命令，草稿被发送或清空的问题。
- **降低内存占用**：
  - 以前每个 AI 对话都会一直保留自己的 agent 进程和它启动的 MCP 服务，直到退出 Gode；实测每个 Claude 对话约占 200 MB。现在空闲 10 分钟的进程会自动关闭；同一种 agent 的空闲进程超过 3 个时，最久没用的会提前关闭。
  - 正在回复、等待你确认或仍有后台任务的 Claude 对话不受影响。给进程已关闭的对话再发消息时，会重新启动进程并接着原来的对话继续，所以第一条回复会稍慢一些。
- **设置不再丢失**：
  - 修复同时打开多个窗口时，较早打开的窗口保存设置会覆盖其他窗口的改动，导致主题恢复默认、插件（如 Atlassian）登录掉线的问题。现在每个窗口只保存自己改过的内容。
  - 两个窗口分别增删或修改 AI 预设、语言服务器、Git 主机等条目时，改动会合并，不再互相覆盖。
  - 设置文件暂时读不出来时，不再用默认设置覆盖它。
- **AI 预设的 API Key（建议检查）**：
  - 修复没有填写 Key 的 AI 预设，重新打开 Gode 后可能沿用默认预设的 `$OPENAI_API_KEY`，把 OpenAI Key 发到该预设地址的问题。
  - 旧版本可能已经把它写进设置。请在「设置 → AI 与 MCP」中检查：如果某个预设显示 `ENV $OPENAI_API_KEY` 而你并没有这样设置，请编辑它，清空 Key 后保存，然后重启 Gode。
  - 编辑预设时清空 `$ENV_VAR`，现在会真正移除 Key；以前仍会保留原来的值。
  - 新增的 AI 预设使用不重复的标识，避免两个窗口各加一个预设时混用 Key。
  - 修复编辑一个预设时删除另一个预设，保存后可能覆盖错误预设的问题。
- **编辑器与 AI 对话**：
  - 修复文件被保存或替换的瞬间，恰好有 AI 或 MCP 工具读取它时，已打开的文档可能被误判为失效的问题。插件编辑器遇到这种情况后会无法保存。
  - 点击代码块的复制按钮后，按钮上会显示「已复制」。
- **开发与测试**：
  - 运行界面测试不再改动开发者自己的 Gode 设置。
  - 修复 PR 列表较长时，合并 PR 后的自动发版脚本报错「Argument list too long」的问题。

### English

> v0.9.5 was tagged but never published because its automated build did not complete. This release includes everything in v0.9.5: see "Settings no longer get lost", "API keys of AI presets" and the entries after them.

- **Comments in Markdown documents** (PR #8 by @MingLiu0923):
  - Select text in a `.md` preview to comment on it, in a box that opens at the text. Agents such as `@Claude` answer in the comment and can edit the document. You review each edit before it is kept.
  - Requests on one document are handled in order. Keep asking while an agent works, or cancel a request that is waiting. Without an agent, a comment is simply a note.
  - Tables, code blocks and diagrams can be commented too. Comments follow their text, and the toolbar lists them all. They stay on this computer and are never written into the document.
- **AI composer** (PR #8 by @MingLiu0923):
  - Markdown is styled as you type, and Shift+Enter continues lists and quotes. Sent messages are shown as Markdown.
  - The `/`, `@` and attachment icons are now one `+` menu for files (⌘U), folders, context, slash commands, plugins and the permission mode. Typing `/` and `@` still works.
  - Fix choosing a slash command from the list sending or clearing a draft in the composer.
- **Lower memory use**:
  - Every AI conversation used to keep its own agent process, and the MCP servers it starts, until Gode quit. We measured about 200 MB per Claude conversation. A process is now closed after 10 idle minutes, and when more than 3 processes of one kind of agent are idle, the least recently used are closed sooner.
  - Claude conversations that are replying, waiting for your approval or running background tasks are not affected. A message to a conversation whose process was closed starts a new one and picks up where it left off, so that first reply takes a little longer.
- **Settings no longer get lost**:
  - With several windows open, a window opened earlier could overwrite what the others had saved, which reset the theme and signed plugins such as Atlassian out. Each window now saves only what it changed.
  - When two windows add, remove or edit AI presets, language servers, Git hosts and similar entries, the changes are merged instead of overwriting each other.
  - A settings file that cannot be read for a moment is no longer overwritten with the defaults.
- **API keys of AI presets (please check yours)**:
  - Fix an AI preset saved without a key taking over `$OPENAI_API_KEY` from the default preset after Gode was reopened, which sent the OpenAI key to that preset's address.
  - Earlier versions may already have written it to your settings. Check Settings → AI & MCP: if a preset shows `ENV $OPENAI_API_KEY` and you did not set that, edit it, empty the key field, save, and restart Gode.
  - Emptying a `$ENV_VAR` in the preset editor now removes the key. Before, the old value was kept.
  - New AI presets get an identifier that is never reused, so presets added in two windows cannot mix up their keys.
  - Fix saving a preset overwriting the wrong one if another preset was deleted while it was being edited.
- **Editor & AI chat**:
  - Fix an open document being dropped by mistake when an AI or MCP tool read its file at the very moment it was saved or replaced. A plugin editor could then no longer save the file.
  - The copy button on code blocks now shows "Copied" after a click.
- **Development & tests**:
  - Running the UI tests no longer changes the developer's own Gode settings.
  - Fix the automatic release after merging a PR failing with "Argument list too long" when the list of PRs was long.

## v0.9.5 (2026-12-24)

### 中文

- **设置不再丢失**：
  - 修复同时打开多个窗口时，较早打开的窗口保存设置会覆盖其他窗口的改动，导致主题恢复默认、插件（如 Atlassian）登录掉线的问题。现在每个窗口只保存自己改过的内容。
  - 两个窗口分别增删或修改 AI 预设、语言服务器、Git 主机等条目时，改动会合并，不再互相覆盖。
  - 设置文件暂时读不出来时，不再用默认设置覆盖它。
- **AI 预设的 API Key（建议检查）**：
  - 修复没有填写 Key 的 AI 预设，重新打开 Gode 后可能沿用默认预设的 `$OPENAI_API_KEY`，把 OpenAI Key 发到该预设地址的问题。
  - 旧版本可能已经把它写进设置。请在「设置 → AI 与 MCP」中检查：如果某个预设显示 `ENV $OPENAI_API_KEY` 而你并没有这样设置，请编辑它，清空 Key 后保存，然后重启 Gode。
  - 编辑预设时清空 `$ENV_VAR`，现在会真正移除 Key；以前仍会保留原来的值。
  - 新增的 AI 预设使用不重复的标识，避免两个窗口各加一个预设时混用 Key。
  - 修复编辑一个预设时删除另一个预设，保存后可能覆盖错误预设的问题。
- **编辑器**：
  - 修复文件被保存或替换的瞬间，恰好有 AI 或 MCP 工具读取它时，已打开的文档可能被误判为失效的问题。插件编辑器遇到这种情况后会无法保存。
- **AI 对话**：
  - 点击代码块的复制按钮后，按钮上会显示「已复制」。
- **开发与测试**：
  - 运行界面测试不再改动开发者自己的 Gode 设置。

### English

- **Settings no longer get lost**:
  - With several windows open, a window opened earlier could overwrite what the others had saved, which reset the theme and signed plugins such as Atlassian out. Each window now saves only what it changed.
  - When two windows add, remove or edit AI presets, language servers, Git hosts and similar entries, the changes are merged instead of overwriting each other.
  - A settings file that cannot be read for a moment is no longer overwritten with the defaults.
- **API keys of AI presets (please check yours)**:
  - Fix an AI preset saved without a key taking over `$OPENAI_API_KEY` from the default preset after Gode was reopened, which sent the OpenAI key to that preset's address.
  - Earlier versions may already have written it to your settings. Check Settings → AI & MCP: if a preset shows `ENV $OPENAI_API_KEY` and you did not set that, edit it, empty the key field, save, and restart Gode.
  - Emptying a `$ENV_VAR` in the preset editor now removes the key. Before, the old value was kept.
  - New AI presets get an identifier that is never reused, so presets added in two windows cannot mix up their keys.
  - Fix saving a preset overwriting the wrong one if another preset was deleted while it was being edited.
- **Editor**:
  - Fix an open document being dropped by mistake when an AI or MCP tool read its file at the very moment it was saved or replaced. A plugin editor could then no longer save the file.
- **AI chat**:
  - The copy button on code blocks now shows "Copied" after a click.
- **Development & tests**:
  - Running the UI tests no longer changes the developer's own Gode settings.

## v0.9.4 (2026-12-23)

### 中文

> v0.9.3 因自动构建未完成，没有发布安装包。本版本包含 v0.9.3 的全部内容。

- **AI 对话卡顿修复**：
  - 修复对话较长、工作区文件较多时，AI 对话每帧都重新扫描全部文件来识别代码链接，导致界面卡顿甚至卡死的问题。在 2 万个文件、300 处行内代码的模拟场景中，每帧的链接解析耗时从约 208 ms 降到 0.3 ms 以内。
  - 界面不再因此卡顿后，拖选文字到对话顶部边缘时，也更不容易出现松开鼠标后仍继续上滑的情况。
- **测试**：
  - 改进三个在较慢或繁忙的构建机器上会误报失败的测试，减少发布被误拦的情况。

### English

> v0.9.3 was tagged but never published because its automated build did not complete. This release includes everything in v0.9.3.

- **AI chat freeze fix**:
  - Fix stutters and freezes in long conversations in large workspaces, where the AI chat rescanned every workspace file on each frame to recognize code links. In a simulated workspace of 20,000 files with 300 inline code spans, resolving links drops from about 208 ms a frame to under 0.3 ms.
  - With those stalls gone, dragging a text selection to the top edge of the chat is also less likely to keep scrolling after the mouse button is released.
- **Tests**:
  - Improve three tests that could fail on slow or busy build machines, so they are less likely to hold up a release.

## v0.9.3 (2026-12-23)

### 中文

- **AI 对话卡顿修复**：
  - 修复对话较长、工作区文件较多时，AI 对话每帧都重新扫描全部文件来识别代码链接，导致界面卡顿甚至卡死的问题。在 2 万个文件、300 处行内代码的模拟场景中，每帧的链接解析耗时从约 208 ms 降到 0.3 ms 以内。
  - 界面不再因此卡顿后，拖选文字到对话顶部边缘时，也更不容易出现松开鼠标后仍继续上滑的情况。

### English

- **AI chat freeze fix**:
  - Fix stutters and freezes in long conversations in large workspaces, where the AI chat rescanned every workspace file on each frame to recognize code links. In a simulated workspace of 20,000 files with 300 inline code spans, resolving links drops from about 208 ms a frame to under 0.3 ms.
  - With those stalls gone, dragging a text selection to the top edge of the chat is also less likely to keep scrolling after the mouse button is released.

## v0.9.2 (2026-12-23)

### 中文

- **Windows 修复**：
  - 保存 Gode 设置，或把 MCP 配置写入 Claude、Codex、Cursor 等客户端时，若文件被杀毒软件、索引服务或另一个程序短暂占用，会自动重试，不再直接报错。
  - 重试前会重新检查 MCP 配置文件：如果占用它的程序刚好改了内容，Gode 会提示文件已被外部修改，不会覆盖对方的改动。
- **发布与测试**：
  - 发布流程新增 Intel 机器作为第三备选：两种 Apple 芯片机器都排不到时自动切换，并在打包前确认产出的仍是 Apple 芯片应用。
  - 修复几个在繁忙机器上偶发失败的测试，减少发布被误拦的情况。

### English

- **Windows fixes**:
  - Saving Gode settings, or writing MCP configs for clients such as Claude, Codex and Cursor, now retries when antivirus, an indexer or another program briefly holds the file open, instead of failing straight away.
  - The MCP config file is checked again before every retry. If the program holding it has just changed it, Gode reports that the file was modified externally and does not overwrite that change.
- **Releases & tests**:
  - Release builds now fall back to an Intel machine when neither Apple silicon pool has one free, and check that the packaged app is still built for Apple silicon.
  - Fixed several tests that occasionally failed on busy machines and could hold up a release.

## v0.9.1 (2026-12-23)

### 中文

> v0.9.0 因自动构建未通过，没有发布安装包。本版本包含 v0.9.0 的全部内容（多 Agent 并行任务工作台、执行目标隔离与草稿恢复等），详见下方 v0.9.0 条目。

- **Windows 修复**：
  - 修复目录或文件被同名替换后仍被当作原来那个的问题，避免 AI 任务、文件操作或 Git 操作作用到替换后的内容上。
  - 修复排队中的 Live 任务在轮到执行时，因路径大小写不同被误判为“目录已更换”而中断。
  - 保存会话、任务和定时计划时，若文件被杀毒软件、索引服务或另一个 Gode 窗口短暂占用，会自动重试，不再直接报错。
- **Linux 修复**：
  - 符号链接在删除确认期间被删掉重建时，即使系统复用了同一个 inode 编号也能识别出来，不再误删新的链接。
- **测试与构建**：
  - UI 测试更换 `HOME` 后继续使用原有的 Go 编译缓存，本机全量耗时从约 12 分钟降到约 4.5 分钟，测试数量不变。
  - Linux 与 Windows 的 UI 测试改为分片并行；每个 CI 与发布流程只占用一台 macOS 机器，减少排队。

### English

> v0.9.0 was tagged but never published because its automated build failed. This release includes everything in v0.9.0 (the multi-agent parallel workspace, execution target isolation, draft recovery and more); see the v0.9.0 entry below.

- **Windows fixes**:
  - Detect a directory or file that was replaced by another of the same name, so AI tasks, file operations and Git operations no longer act on the replacement.
  - Queued Live tasks are no longer interrupted as "replaced or retargeted" when their turn comes just because the path differs in letter case.
  - Saving sessions, tasks and schedules now retries when antivirus, an indexer or another Gode window briefly holds the file open, instead of failing straight away.
- **Linux fixes**:
  - Recognize a symlink that was deleted and recreated while a delete was being confirmed, even when the system reuses its inode number, so the new link is not deleted by mistake.
- **Tests & builds**:
  - UI tests keep the existing Go build cache when they replace `HOME`. A full local run drops from about 12 minutes to about 4.5 with the same tests.
  - UI tests run in parallel shards on Linux and Windows, and each CI or release workflow uses a single macOS machine to reduce queueing.

## v0.9.0 (2026-12-22)

### 中文

- **多 Agent / 多项目并行编排工作台（Plan A 架构）**：
  - 全新左侧 **并行任务（Agents）** 侧栏与 **中央审阅（Agent Review Tab）** 工作区，与文件树独立切换而不挤占右侧常驻 AI 对话；支持在同一窗口内并行管理多个跨项目 / Live 工作区 / 独立 Git Worktree 的 Agent 任务。
  - 引入跨窗口轻量化 **`ai.Hub` 与 `TargetSpec` 三维状态模型**（执行态 × 可用态 × 合入/清理态），支持实时 FIFO Live 写锁调度、同仓文件改动重叠提醒、跨窗口待审批角标通知与只读预览访问控制，彻底杜绝跨窗口并发误写或跨任务误合入/误清理。
  - 新增 **原生异步子代理委派（`DelegationService`）**：可在当前对话中一键派发不同模型或项目的并行子任务，并支持任务完成后将结果安全回传/合并回原会话继续协作，带持久化不可逆交付确认终态与父会话代次校验。
- **端到端执行目标隔离与事务性安全加固**：
  - **冻结准入作用域（`TurnGuard` & `ScopeBinding`）**：每个回合准入时冻结可见工作区根目录集合与路由代次（后端实例、模型、上下文代次、审批与模式策略），对读/写/聚合枚举/子代理/命令授权/Git 暂存及传输层统一执行写前与出队校验，彻底阻断晚挂载第三方项目越权访问、切后端/切模型残留发送与悬空 HTTP 重定向重放。
  - **物理目录与文档来源绑定（`DocumentOrigin` & `fsMutMu`）**：所有打开的文档缓冲绑定物理根身份与打开代次，同路径换仓时自动驱逐重载干净文档并将脏缓冲隔离至恢复存储，防止旧缓存内容泄露或覆盖新仓库；新增文件创建/删除/重命名前置条件与 `os.SameFile` 校验，在弹出审批卡前即拦截缺失源或已占用目标，并防止审批等待期间被同名替换目标误删或误改名。
  - **不可变 `GitStagePlan` 与 Reftable 监听防护**：`git_stage` 支持跨多仓统一规划、类型化 `index.lock` 重试、`DryRunStage` 后置重验与启动前纯内存无阻塞最终门禁；新增 `internal/gitidentity` 原生解析 Git `files` 与 `reftable` 布局并配合目录事件监听与进程组生命周期管理，防范验证期间切分支、换仓或残留子进程污染工作区。
- **可逆草稿恢复与待重新确认交互升级**：
  - 引入基于不可变来源键（`ReconfirmOriginKey`）与渲染期版本化句柄（`PendingReconfirmRef`）的 `ComposerDocument` 草稿恢复机制，支持跨窗口计划冲突连续刷新迁移、非活跃草稿独立解歧、原位恢复文本/附件不重复填充，并严格隔离删除重建后的旧草稿与过时按钮点击。

### English

- **Multi-Agent & Multi-Project Parallel Orchestration Workspace (Plan A)**:
  - Introduced a dedicated **Agents** drawer and central **Agent Review Tab** alongside the file tree while keeping the right-hand AI chat continuously pinned, enabling concurrent orchestration of Live workspace and isolated Git Worktree agent tasks across multiple repositories.
  - Added the cross-window **`ai.Hub` and 3-axis `TargetSpec` state model** (execution × availability × land/cleanup) with FIFO Live write-slot scheduling, overlapping-file warnings across tasks in the same repo, cross-window pending-approval badges, and read-only preview enforcement to prevent cross-window write races or accidental cross-task merge/cleanup.
  - Added **native asynchronous subagent delegation (`DelegationService`)**, letting users spawn parallel worker agents on different models or projects and reliably deliver results back into the parent conversation with persistent irreversible delivery confirmation and parent-epoch validation.
- **End-to-End Execution Target Isolation & Transactional Safeguards**:
  - **Frozen Admission Scope (`TurnGuard` & `ScopeBinding`)**: Freezes admitted workspace roots and route epochs (backend instance, model, context epoch, mode/approval policy) at turn admission across read/write/aggregate/subagent/command/stage tools and HTTP/CLI/ACP transports, blocking late-attached root access, mid-flight backend/model bleed, and unsafe redirects.
  - **Physical Root & Document Origin Binding (`DocumentOrigin` & `fsMutMu`)**: Binds open editor buffers to their physical root identity and open generation—reloading clean buffers and quarantining dirty buffers on same-path repo swaps so stale content never leaks or overwrites a replacement repo. Enforces pre-approval existence and `os.SameFile` preconditions (`CreateFileVerified`, `DeletePathVerified`, `RenamePathVerified`) across direct tools, isolated worktrees, and MCP server calls.
  - **Immutable `GitStagePlan` & Reftable Drift Guards**: Upgraded multi-repo `git_stage` with split command construction, post-`DryRunStage` re-verification, non-blocking pre-launch finalization, typed `index.lock` retry gating across all repos before first mutation, server-side handle ownership/TTL/IPC epoch checks, native Git `files`/`reftable` parsing (`internal/gitidentity`), directory-event drift watches, and process-group cleanup.
- **Reversible Composer Recovery & Pending Re-Confirmation**:
  - Unified `ComposerDocument` recovery around immutable `ReconfirmOriginKey` identities and render-bound `PendingReconfirmRef` tokens, supporting continuous cross-window refresh migration, true inactive-draft resolution without text duplication, atomic CAS removal rejecting stale clicks, and strict isolation across delete-and-recreate boundaries.

## v0.7.32 (2026-12-22)

### 中文

- **原生插件 `tabs` 组件新增通用可关闭标签能力（`ui.tabs.close/1`）**：
  - 协议层的 `NodeProps` 新增可选 `Closable` 属性与 `tabs.close` 事件（`ui.tabs.close/1` 宿主能力，100% 向后兼容旧版插件与宿主）。
  - Gode 原生 `drawTabs` 为可关闭标签渲染带边框的药丸胶囊并在胶囊内部右侧原生绘制无边框 `×` 图标（悬停高亮，点击 `×` 仅触发 `tabs.close` 不误触切换），同时统一 `32px` 高度以与同行按钮和徽章齐平。
- **AI 计划清单与跨平台测试稳定性修复**：
  - 修复 AI 回复前清单收尾、跨轮计划更新支持与计划工具展示标签，并修正 Windows 上 `canonicalSchedulePath` 大小写断言。

### English

- **Add general-purpose closable pill tabs (`ui.tabs.close/1`) for native plugin surfaces**:
  - Extended `NodeProps` with optional `Closable` and the `tabs.close` event gated by the `ui.tabs.close/1` host capability (100% backwards-compatible with existing plugins and older hosts).
  - Updated Gode's native `drawTabs` renderer to style closable tabs as bordered pills with an inline borderless `×` close button inside each pill (hover-highlighted and isolated from tab selection) at a uniform `32px` height aligned with sibling buttons and badges.
- **AI checklist & cross-platform test fixes**:
  - Finalize checklists before AI replies, support cross-turn plan updates, fix plan tool labeling, and normalize Windows `canonicalSchedulePath` test expectations.

## v0.7.31 (2026-12-22)

### 中文

- **Git 差异还原与左侧变更列表响应大幅提速（消除卡顿与长时间不消失）**：
  - **消除 UI 主线程阻塞**：将单文件放弃更改、还原改动块及 `⌘Z`/`⇧⌘Z` 撤回/重做后的同步全盘扫描 `refreshFiles()` 改为异步 `requestFilesRefresh()`，并将工作区还原/保存后的刷新从重型全量 `refreshGit()` 切换为轻量 `refreshGitStatusOnly()`。
  - **批量目录丢弃与忽略目录快判**：新增 `DiscardFilesExact`（`git ls-files -z` 批量分拣后单次 `git checkout --` / `git clean -fd --`，严格使用字面 pathspec 防止误伤兄弟文件）与 `StatusFast`（增量状态刷新省略 `--ignored=matching` 并复用已缓存忽略表），大幅削减大仓库中的 `git` 子进程数与磁盘扫描开销。
  - **即时乐观更新与多仓库解耦**：单文件/目录/批量丢弃及 Diff 视图还原最后一个改动块后立即从左侧未暂存列表乐观移除并同步干净的已打开缓冲，同时解耦活跃仓库状态发布与 `NumStat`/其他挂载仓库刷新，不再被多根工作区中较慢的兄弟仓库阻塞。
- **全面优化启动、Git/LSP/macOS 路径探测与单测性能**：
  - **Git / 路径 / LSP 热路径加速**：新增非 Git 目录快判、`NewRepo`/`gitDir`/`StashList`/`BranchesWithStatus`/`annotateCommitStatus` 磁盘直读与空引用跳过（单次刷新子进程数削减约 3.5 倍）；macOS `canonicalSchedulePath` 改为 O(1) `fcntl(F_GETPATH)` 替代逐级 `os.ReadDir`；LSP `findToolFallback` 按父目录 mtime 缓存 Homebrew/版本管理器 glob 展开；清理合并弹窗、分支选择器和浮卡冗余的毛玻璃软光栅开销。
  - **UI 测试并发化与稳定性加固**：为 379 条严格隔离的 `internal/ui` 单测开启 `t.Parallel()`，并修复 `platform_keys_test` 键表初始化顺序及异步 MCP 测试清理竞态，使 UI 测试耗时显著缩短。
- **插件扩展文档完善**：
  - 补充 `action/1` Surface Effect 与 `ClickAction` 三向联动的 SDK 与协议文档说明。

### English

- **Make Git diff discard/revert and sidebar updates instantaneous**:
  - **Eliminate UI thread freezes**: Replaced synchronous full-workspace `refreshFiles()` walks after file discard, hunk revert, and diff `⌘Z`/`⇧⌘Z` undo/redo with asynchronous `requestFilesRefresh()`, and switched working-tree revert/save refreshes from heavy full `refreshGit()` to lightweight `refreshGitStatusOnly()`.
  - **Batched directory discard & fast status scan**: Added `DiscardFilesExact` (batch `git ls-files -z` partitioning followed by a single literal-pathspec `git checkout --` / `git clean -fd --`) and `StatusFast` (omitting `--ignored=matching` during incremental refreshes while preserving cached ignored entries) to avoid redundant subprocesses and ignored-tree walks in large repositories.
  - **Optimistic UI removal & multi-root decoupling**: Discarding files/directories or reverting the final hunk in Diff View now optimistically prunes `Unstaged` entries and syncs clean open buffers immediately, while decoupling active-repository status publication from `NumStat` and slower sibling workspace repositories.
- **Accelerate runtime Git/LSP/macOS path hot paths and UI test execution**:
  - **Git, path, and LSP fast paths**: Added on-disk fast paths for non-Git directories, `NewRepo`, `gitDir`, `StashList`, `BranchesWithStatus`, and `annotateCommitStatus` (~3.5x fewer git forks per refresh); replaced per-segment `os.ReadDir` in macOS `canonicalSchedulePath` with O(1) `fcntl(F_GETPATH)`; cached LSP `findToolFallback` glob expansions by parent directory mtime; and removed unnecessary modal/card glass backdrop blur overhead.
  - **Safe UI test parallelism & hardening**: Enabled `t.Parallel()` across 379 strictly isolated `internal/ui` tests and fixed latent `platform_keys_test` default-binding initialization ordering and async MCP cleanup races.
- **Plugin extension documentation**:
  - Documented the `action/1` surface effect and `ClickAction` three-way linkage across the plugin SDK and protocol docs.

## v0.7.30 (2026-12-21)

### 中文

- **支持插件侧栏、关联文档与排期视图直连原生工作台（`ClickAction` 与 `action/1`）**：
  - 协议层的 `ViewItem`、`LinkedItem`、`ScheduleTask` 新增可选 `ClickAction` 字段（保留 `DocumentURI` 对旧版 100% 兼容）；点击侧栏工单、Confluence 关联工单或排期任务条时优先执行动作直达对应插件面板，并在侧栏同步高亮当前选中项。
  - 新增 `action/1` 宿主能力与原生按钮专用 `plugin.action` Surface Effect（`RunEffectsWithHandlers`），使 `panel/1` 原生工作台按钮可复用现有权限体系安全触发 AI 对话、一键工作流、文档跳转与外部链接。
  - 宿主侧对插件动作返回及右键菜单触发的外部链接（`OpenURL` / `open_browser`）统一强制校验 `http`/`https` 协议与非空 Host，拦截不安全的自定义 scheme。
- **修复插件启动阶段因短超时/钥匙串等待引发的连锁误熔断**：
  - `Instance.EnsureStarted` 在获取生命周期锁后若调用方 `ctx` 已过期直接返回，不再拉起子进程或计入 60 秒 3 次崩溃熔断；`plugin/initialize` 握手改用独立 15 秒超时预算，同时支持 `Stop()` / `retire()` 立即中断挂死握手。

### English

- **Enable direct three-way plugin linkage (`ClickAction`) and native surface actions (`action/1`)**:
  - Added optional `ClickAction` to `ViewItem`, `LinkedItem`, and `ScheduleTask` (keeping `DocumentURI` intact for full backwards compatibility) so clicking sidebar items, linked document references, or schedule task bars can route directly into a plugin's native panel with active sidebar selection highlighting.
  - Added the `action/1` host capability and native-button-gated `plugin.action` surface effect (`RunEffectsWithHandlers`), allowing `panel/1` native workspace buttons to trigger AI prompts, workflows, virtual documents, and browser links through the existing permission-checked action pipeline.
  - Enforced strict `http`/`https` URL validation across plugin action `OpenURL` results and sidebar `open_browser` context menu actions.
- **Prevent false plugin startup circuit-breaker trips from short caller deadlines**:
  - `Instance.EnsureStarted` now rejects already-expired caller contexts after acquiring the lifecycle lock without spawning subprocesses or counting against the crash circuit breaker, while `plugin/initialize` uses a dedicated 15s budget that can still be cancelled immediately by `Stop()` or `retire()`.

## v0.7.29 (2026-12-21)

### 中文

- **支持 Claude Code CLI 与 Codex ACP 轮内实时注入消息（Mid-Turn Steering）**：
  - **Claude Code CLI 实时注入**：为持久双向 `stream-json` 会话启用 `--replay-user-messages` 并携带 RFC 4122 UUID 回执，在工具执行或思考期间发送补充说明时，立即写入运行中的 `stdin` 并在当前步骤结束后直接并入本轮对话上屏（`EventUserInjected`），无需干等整轮结束；若恰好赶上纯文本收尾阶段则自动挂起首段 `result` 无缝续接，异常或超时自动丢弃脏进程并无损回退。
  - **Codex ACP 实时注入**：握手阶段自动识别 `_meta.steering.supported`，在 `session/prompt` 执行期间通过 `_session/steering`（`idleBehavior: "promptRequired"`）将补充指令实时注入当前轮次并直接上屏，同时不打断运行中的工具调用并正确回填其完成状态；若遇到 `promptRequired`、报错或后端不支持，自动无损回退至队列头并在轮末续发。
  - **在途状态可见且可取消恢复**：已送入流但等待边界回执的补充消息在底部显示「已送达本轮 / 注入中」状态，避免消息短暂消失或误触撤回；若在落地前点击停止，仍会自动恢复回输入框不丢失任何内容。

### English

- **Add mid-turn message steering for Claude Code CLI and Codex ACP**:
  - **Claude Code CLI live injection**: Enabled `--replay-user-messages` with RFC 4122 UUID acknowledgments on persistent bidirectional `stream-json` sessions so follow-up instructions submitted during tool execution flow directly into live `stdin` and merge into the active turn at the next step boundary (`EventUserInjected`) without waiting for the entire turn to finish. Late steers arriving during final text streaming cleanly hold the interim `result` until acknowledged, with lossless subprocess drop and requeue fallback on timeout or error.
  - **Codex ACP live injection**: Detected `_meta.steering.supported` during `initialize` and wired concurrent `_session/steering` calls (`idleBehavior: "promptRequired"`) while `session/prompt` is running, injecting messages directly into the transcript without falsely interrupting in-flight tool calls and losslessly requeuing on `promptRequired`, errors, or unsupported adapters.
  - **In-flight delivery visibility & stop recovery**: Messages already written to a live stream awaiting boundary acknowledgment display an explicit "Joining turn / Injecting" badge instead of vanishing, and stopping the turn before landing still restores them cleanly to the composer.

## v0.7.28 (2026-12-21)

### 中文

- **为插件操作按钮与表单提交按钮增加按压态反馈与异步加载动画**：
  - 为通用胶囊按钮（`wincPillBtn` / `wincPillBtnBusy`）补充 `Pressed()` 按下态视觉反馈，并支持在异步动作执行期间内联展示旋转加载动画（`wincSpinner`）及自动防重复点击。
  - 在宿主 `executePluginAction` 中按 `(pluginID, documentURI, actionID)` 追踪进行中的插件异步动作，并在插件停用/卸载时自动清理未完成的挂起状态。
  - 全面接入插件虚拟文档顶部工具栏（如 Jira 的「一键执行任务」「变更状态」「登记工时」「添加评论」「父子任务视图」「刷新」等）、右侧工时登记卡片及表单弹窗提交按钮，后台刷新文档时顶部面包屑亦同步显示加载指示。

### English

- **Add pressed-state feedback and inline loading spinners for plugin action buttons**:
  - Added `Pressed()` visual feedback to `wincPillBtn` / `wincPillBtnBusy` along with an inline `wincSpinner` busy state that clearly indicates in-flight work and prevents accidental duplicate clicks.
  - Tracked in-flight plugin actions by `(pluginID, documentURI, actionID)` inside `executePluginAction`, clearing pending state automatically on completion or plugin disable/uninstall.
  - Wired live loading indicators across plugin document header actions (such as Jira workflow/transition/worklog/comment/refresh buttons), the right-hand time-tracking card, modal form submit buttons, and the document header breadcrumb during background reloads.

## v0.7.27 (2026-12-21)

### 中文

- **修复发版 CI 在无 `claude` CLI 的 Runner 上误报单测失败的问题**：
  - 将 `TestCompleteMCPAuthWithOutputSurfacesSanitizedCLIError` 中的桩二进制路径从硬编码 `/bin/false` 改为跨平台必存在的 `os.Executable()`，确保在干净的 macOS / Linux / Windows CI 环境下稳定通过预发测试并完成全平台出包。
- **本版本完整包含此前合并的更新**：
  - **AI 任务清单卡片固定于底部并首轮即加载**：为本地 `gode` MCP 配置启用 `"alwaysLoad": true` 且仅预加载 `mcp__gode__update_plan`（其余工具继续延迟加载），将最新一轮任务清单卡片固定停靠在输入区正上方并移除底部重复的紫色进度细条。
  - **HTTP/SSE 外部 MCP 一键登录与报错透出**：macOS / Linux 后台执行 `claude mcp login` 自动分配纯 Go 伪终端（PTY），并透出清洗 ANSI 及脱敏凭据后的真实 CLI 报错信息。
  - **模态弹窗流畅度优化**：移除弹窗实时毛玻璃离屏模糊与弹窗期间的根节点指针追踪，并缓存插件 Markdown 文档目录大纲。

### English

- **Fix release CI pre-flight test failure on runners without `claude` CLI installed**:
  - Replaced the hardcoded `/bin/false` stub path in `TestCompleteMCPAuthWithOutputSurfacesSanitizedCLIError` with `os.Executable()` so pre-release tests pass reliably on clean macOS, Linux, and Windows CI runners.
- **Includes all accumulated improvements since `v0.7.23`**:
  - **Eager-loaded, bottom-pinned AI task checklist card**: Enabled `"alwaysLoad": true` on the local `gode` MCP config with only `mcp__gode__update_plan` eagerly loaded (keeping all other tools deferred), pinned the latest turn's checklist card above the composer, and removed the duplicate purple bottom progress bar.
  - **One-click HTTP/SSE MCP OAuth login & error reporting**: Allocated a pure-Go background PTY on macOS/Linux for `RunMCPLoginCLI` and surfaced sanitized, ANSI-stripped CLI output on non-zero exit.
  - **Modal dialog frame-rate optimization**: Replaced live `glass.Glass` backdrop blur on `wincDialog` with opaque `PopupBg`, skipped root pointer tracking while modals are open, and cached plugin virtual document Markdown outlines.

## v0.7.26 (2026-12-21)

### 中文

- **修复模态弹窗内鼠标滑动与点击明显掉帧的问题**：
  - 将 `wincDialog` 从实时毛玻璃材质 `glass.Glass` 改为不透明 `PopupBg` 卡片与轻量化阴影，避免弹窗内每次悬停/点击动画在 Metal 渲染器上触发整窗全量重绘与多 Pass 离屏高斯模糊，恢复局部脏矩形重绘。
  - 在任意模态弹窗打开期间跳过 `gode-root` 根节点的 `PointerPosition()` 追踪，消除鼠标每移动 1 像素触发整棵 UI 树全量重建的问题。
  - 缓存插件虚拟文档（Jira/Confluence）的 Markdown 目录大纲提取结果，避免背景文档在每帧重建时重复全量扫描正文。

### English

- **Fix modal dialog hover and click frame drops**:
  - Switched `wincDialog` from live `glass.Glass` backdrop-blur material to an opaque `PopupBg` card with a lighter elevation shadow, restoring Metal partial dirty-rect redraw instead of forcing full-window redraws and multi-pass offscreen blur on every hover/click animation frame.
  - Skipped `gode-root` `PointerPosition()` tracking while a blocking modal is open so pointer movement across dialogs no longer triggers full-window UI tree rebuilds on every pixel moved.
  - Cached parsed Markdown outline headings on plugin virtual document tabs (Jira/Confluence) so background documents no longer rescan the full Markdown body on each frame.

## v0.7.25 (2026-12-21)

### 中文

- **AI 任务清单卡片固定至对话框底部并移除重复进度条（对齐 Claude Desktop）**：
  - 将当前/最新一轮对话的完整任务清单卡片固定停靠在输入区正上方（消息滚动区之外），无论流式输出多长或向上翻阅历史记录都不会被顶走；默认展开显示自然语言引导句与全部步骤状态，点击卡片头部可一键折叠为紧凑单行（不打断消息滚动位置），超长任务清单在卡片内部独立限高滚动，避免挤占聊天区。
  - 移除底部原有的紫色 `任务进度 X/Y` 细条（`aiStickyLivePlanBar`），同时避免在最新一轮消息流中重复渲染同一张卡片；发起新一轮对话后，上一轮卡片自动回归对应历史消息内联展示，定时任务日志预览保持原内联行为不受影响。

### English

- **Pin the latest AI task checklist card above the composer & remove duplicate progress strip**:
  - Pinned the active/latest turn's full Claude Desktop-style task checklist card cleanly above the AI composer (outside the scrollable transcript) so long outputs and scrolling never push it out of view; keeps cards expanded by default with one-click collapse to a compact single-line summary (without disturbing transcript scroll position) and caps expanded body height with internal scrolling for long checklists.
  - Removed the redundant purple `Tasks X/Y` bottom strip (`aiStickyLivePlanBar`) and suppressed inline duplication for the pinned turn; starting a follow-up turn settles the previous card inline in history while scheduled-task transcript previews continue rendering inline.

## v0.7.24 (2026-12-21)

### 中文

- **修复 Claude CLI 下 `mcp__gode__update_plan` 被延迟加载导致任务卡片未触发的问题**：
  - 在交互式 Claude 会话的临时 `--mcp-config` 中为本地 `gode` MCP 服务启用 `"alwaysLoad": true`，同时仅为 `update_plan` 标注 `_meta["anthropic/alwaysLoad"] = true`（并将 `update_plan` 加入内置保留工具名防插件覆盖），其余 40+ 个内置及插件 MCP 工具统一标注 `_meta["anthropic/alwaysLoad"] = false` 继续保持 `ToolSearch` 延迟加载，在不增加上下文负担的前提下确保首轮即完整暴露 `mcp__gode__update_plan` schema。
  - 将 `update_plan` 工具描述与 Claude 指令对齐 Claude Desktop 的并行首调约定——要求模型在改文件或执行多步工具/命令时与首个工具并行发送 `update_plan`（零额外轮次），推进步骤时同步并行发送 `{"advance": true}`。
- **修复普通 HTTP/SSE 外部 MCP 一键登录报 `exit status 1` 及吞掉真实报错的问题**：
  - 在 macOS / Linux 下为 `RunMCPLoginCLI` 分配纯 Go 后台伪终端（PTY，无需 CGo，并在上下文取消时干净回收进程组与主设备，失败时自动降级管道），满足 Claude CLI 对 HTTP/SSE MCP 服务 `claude mcp login <name>` 的交互式 TTY 校验，点击「登录」即可直接拉起浏览器完成 OAuth 并自动热重连。
  - 修复 `CompleteMCPAuthWithOutput` 在登录命令非 0 退出时丢弃 `cliOutput` 的问题，统一清洗 ANSI 转义与回车并脱敏凭据后展示真实失败原因，不再仅显示 `exit status 1`。

### English

- **Fix `mcp__gode__update_plan` being deferred behind Claude CLI's `ToolSearch`**:
  - Enabled `"alwaysLoad": true` on the local `gode` MCP server entry for interactive Claude turns while opting in only `update_plan` (`_meta["anthropic/alwaysLoad"] = true`, also reserved against plugin shadowing) and marking all other 40+ built-in and plugin MCP tools with `_meta["anthropic/alwaysLoad"] = false` so `mcp__gode__update_plan` is eagerly loaded on Turn 1 with zero extra prompt bloat.
  - Updated `update_plan`'s tool description and Claude instructions to match Claude Desktop's zero-extra-round-trip convention: emit `update_plan` in parallel with the very first tool call for multi-step/editing turns and send `{"advance": true}` alongside each next step.
- **Fix one-click HTTP/SSE MCP login failing with `exit status 1` and hiding CLI errors**:
  - Allocated a pure-Go background PTY (macOS & Linux, zero CGo, with clean process-group cancellation and pipe fallback) inside `RunMCPLoginCLI` so `claude mcp login <name>` passes Claude CLI's interactive TTY check for standard HTTP/SSE OAuth servers and opens the browser cleanly in one click.
  - Updated `CompleteMCPAuthWithOutput` to surface sanitized, ANSI-stripped, secret-redacted `cliOutput` on non-zero exit instead of discarding it for a bare `exit status 1`.

## v0.7.23 (2026-12-19)

### 中文

- **AI 侧栏任务清单卡片全面对齐 Claude Desktop 体验**：
  - 将任务清单卡片固定锚定在助手回复顶部（紧跟用户气泡下方），无论流式生成中还是回复结束后都不再从底部跳到顶部；默认保持展开显示（点击头部仍可手动折叠/展开），并在卡片顶部直接呈现自然语言引导句（`PlanIntro`），下方配齐等径旋转圆环（进行中）、虚线圆（待处理）、勾选圆（已完成）与错误图标，同时自动隐藏带前缀的原始 `update_plan` 工具调用行。
  - 在 Gode 内置 MCP 服务新增只读免审批工具 `mcp__gode__update_plan`（并开放至交互式 Agent / Plan 模式白名单），支持一次调用写入引导句 `intro` + 任务列表 `items`，以及单次增量推进（`{"advance": true}`、`{"done": [...], "start": N}`、`{"fail": N}`），大幅降低多步任务更新成本。
  - 统一 Claude CLI、ACP（Codex / OpenCode，带重复通知幂等保护）、Direct API 后端以及本机历史对话导入的计划状态机（`ApplyPlanUpdateJSON`）与 `PlanIntro` 持久化透传，并优化多步任务触发引导（覆盖 2 步及以上的 Slack/Jira/日志排查、文档对比、方案撰写与代码实现）。

### English

- **Claude Desktop-style AI task checklist card & low-friction `update_plan` tool**:
  - Anchored the AI sidebar task checklist card consistently at the top of each assistant reply (directly beneath the user bubble, without jumping from bottom to top on completion), kept cards expanded by default (while preserving manual collapse/expand on header click), rendered the natural-language overview sentence (`PlanIntro`) above matched-diameter spinning ring / dashed circle / check / error step icons, and hid raw prefixed `update_plan` tool rows.
  - Added a read-only, zero-approval built-in MCP tool `mcp__gode__update_plan` (allowed automatically in interactive Agent and Plan modes) supporting single-call initialization with `intro` + `items` and lightweight incremental transitions (`{"advance": true}`, `{"done": [...], "start": N}`, `{"fail": N}`).
  - Unified checklist state handling (`ApplyPlanUpdateJSON`) and `PlanIntro` persistence across Claude CLI, ACP (with per-tool-call idempotent advancement), Direct API backends, and imported local Claude Desktop transcripts, and lowered multi-step checklist guidance to 2+ step investigations, log/Slack/Jira checks, spec drafting, and coding tasks.

## v0.7.22 (2026-12-18)

### 中文

- **文件树大目录与多项目滚动性能优化**：
  - 为左侧「文件」树接入基于预计算累计行偏移（兼容多根工作区首行 `26px` 与普通行 `24px`）的 `O(log N)` 虚拟滚动，仅渲染视口及上下 `8` 行缓冲区，大幅降低展开大目录时的每帧元素构建与文本排版耗时；同时在 `TrackScroll` 前同步键盘焦点跳转、自动跟随定位与内联新建/重命名的滚动偏移，确保目标行同帧可见。
  - 移除文件树目录行与文件行的 115ms `HoverTransition` 过渡动画，改为瞬时 hover 背景，彻底消除快速滚轮滑动时的多行灰影残影与连续动画重绘。
  - 为多根目录工作区的 `mergedTreeGitStatus()` 增加基于工作区根与各仓快照的轻量 `O(roots)` 指纹缓存（同时加速文件树与顶部标签栏），避免每帧重复拷贝全量 Git 变更切片与 `.gitignore` 映射表。
  - 消除文件树单选/未选状态下的全树遍历，并在渲染循环外一次性预计算多选拖拽条目、剪切集合与 `AgentEditedFiles()` 快照，避免逐行重复遍历和加锁。

### English

- **Smooth file-explorer scrolling for large directories & multi-root workspaces**:
  - Virtualized the sidebar file tree using cached cumulative row offsets (supporting mixed `26px` workspace-root headers and `24px` item rows) and `O(log N)` viewport windowing with an 8-row overscan buffer, cutting per-frame layout work from all expanded rows down to the visible viewport while syncing keyboard navigation, auto-follow reveal, and inline create/rename scroll targets on the same frame.
  - Removed 115ms `HoverTransition` animations from file-tree rows in favor of crisp instant hover states, eliminating stacked gray hover trails and animation storms during fast trackpad/wheel scrolling.
  - Added an automatic `O(roots)` fingerprint cache to `mergedTreeGitStatus()` (benefiting both the file tree and the top tab bar), eliminating per-frame allocations and full `.gitignore` map copies in multi-root workspaces.
  - Skipped full-tree selection scans in single/empty selection states and hoisted multi-select drag payload construction, cut-path lookups, and `AgentEditedFiles()` snapshots out of the per-row render loop.

## v0.7.21 (2026-12-18)

### 中文

- **修复 GUI 启动下 `gopls` 找不到 `go` 命令与工具链环境未同步问题**：
  - 将「设置 → 构建与依赖工具链」中的 `GOROOT`、`GOPROXY`、`GOPRIVATE` 与 `JAVA_HOME` 覆盖自动透传到 Go / Java 语言服务器及 `vendor` 一致性检测，优先把 `<GOROOT>/bin`（及 `<JAVA_HOME>/bin`）前置到 LSP 子进程 `PATH`，保存工具链配置后实时同步 LSP。
  - 扩展 `go` 工具链兜底发现与启动 `PATH` 合并，覆盖 GoLand / `golang.org/dl` 的 `~/sdk/go*/bin`（按版本号自然倒序优先最新）、`mise`（`~/.local/share/mise/shims` 与 `installs/go/*/bin`）、`goenv`、`gvm`、`asdf`、Homebrew keg-only `go` / `go@*` 及 `GOROOT`/`GOPATH` 环境变量。
  - 优化登录 Shell 环境变量探测超时（总超时 `6s`、单次 `3.5s`），区分超时与快失败：重型 `~/.zshrc` 在 `-ilc` 超时时不再重复消耗预算重试，直接降级 `-lc`，并自动合入捕获到的 `GOROOT/bin`。
- **设置页英文文案与 LSP 错误状态提示修复**：补齐英文模式下缺失的 `%s` 格式化占位符（消除 `%!(EXTRA ...)` 渲染异常）；将 `error: workspace load failed`、`failed`、`disconnected` 等 LSP 错误状态统一显示为红色指示点，并增加悬停提示引导查看底部日志面板。
- **多仓库 Git 切换交互精简**：移除工作区底部重复的「Git 仓库」托盘，将状态栏「Git 操作仓库」弹窗中的仓库行拆分为两个独立操作——点击仓库行直接切换当前活跃仓库（不固定），点击右侧图钉按钮才固定/取消固定。
- **AI 任务进度面板与计划提案触发修复**：修复 `SendPromptWait` 误将普通交互对话标记为非交互任务导致 Claude 跳过任务进度追踪的问题，强化多步任务清单提示词，并增强 `spec` 关键词、「继续」续写轮次回溯及字母数字任务 ID 识别。
- **Go 插件原生渲染 SDK（M0–M4）与插件市场体验升级**：新增 `ui.widgets/1`、`ui.canvas/1`、`ui.bitmap/1` 与跨平台共享内存 `ui.bitmap.shm/1` 原生渲染能力、按会话能力收敛与 RPC 体积保护；优化自定义编辑器插件默认关联、内置预览快速切换、市场编辑器分类、兼容性诊断以及启动时插件更新检查。

### English

- **Fix `gopls` failing with `exec: "go": executable file not found in $PATH` on GUI launches**:
  - Wired `GOROOT`, `GOPROXY`, `GOPRIVATE`, and `JAVA_HOME` overrides from **Settings → Build Systems & Toolchains** into Go/Java LSP configs and `vendor` consistency checks, prepending `<GOROOT>/bin` (and `<JAVA_HOME>/bin`) to LSP subprocess `PATH` and syncing LSP configs on toolchain save.
  - Expanded Go toolchain fallback discovery and startup `PATH` merging to cover GoLand / `golang.org/dl` (`~/sdk/go*/bin`, natural newest-first), `mise` (`~/.local/share/mise/shims` and `installs/go/*/bin`), `goenv`, `gvm`, `asdf`, Homebrew keg-only `go` / `go@*`, and `GOROOT`/`GOPATH` env vars.
  - Raised login-shell env hydration timeouts (`6s` total, `3.5s` per probe) and distinguished timeout from fast failure so slow `~/.zshrc` startups in `-ilc` fall through directly to `-lc` without burning a second probe budget, while ensuring captured `GOROOT/bin` is merged into `PATH`.
- **Fix Settings English formatting & LSP error indicator**: Added missing `%s` format verbs to English Editor/LSP policy descriptions (eliminating `%!(EXTRA ...)` text), rendered `error:` / `failed` / `disconnected` LSP statuses with a red error dot, and added a status tooltip pointing to the bottom Logs panel.
- **Streamline multi-repo Git switching**: Removed the duplicate bottom Git repository tray and separated rows in the status bar's Git repository picker into clicking the row body to switch active repo (without pinning) vs. clicking the right-side pin button to toggle pinning.
- **Fix AI task checklist & plan proposal detection**: Stopped `SendPromptWait` from misclassifying interactive chats as non-interactive tasks, strengthened multi-step checklist instructions, and improved plan-proposal detection for `spec` prompts, continuation follow-ups, and alphanumeric task IDs.
- **Go native plugin rendering SDK (M0–M4) & plugin marketplace UX**: Implemented `ui.widgets/1`, `ui.canvas/1`, `ui.bitmap/1`, and cross-platform `ui.bitmap.shm/1` shared-memory surfaces with per-session capability narrowing and per-method RPC size limits; added opt-in plugin editor defaults, built-in preview quick switch, marketplace editor category, compatibility diagnostics, and startup plugin update checks.

## v0.7.20 (2026-12-17)

### 中文

- **MCP 异常提示统一收拢至 MCP 管理浮窗**：移除 AI 对话输入区上方自动弹出的内联 MCP 异常恢复卡，避免未登录服务反复打断聊天或忽略后重新弹出；所有 MCP 状态、登录、终端登录、401 改凭据、403 缺失权限及热重连入口均集中在工具栏 `MCP` 胶囊打开的 MCP 管理浮窗与设置页中。
- **`claude.ai` 云端连接器一键登录自动轮询重连**：针对 `claude.ai Gendo`、`claude.ai Zoom for Claude` 等云端连接器在 `claude mcp login` 打开浏览器后立即退出 0 导致首次 `mcp_reconnect` 返回 `needs-auth`、需要点击两次的问题，改为自动识别并进入「等待浏览器…」后台轮询状态（支持随时取消），在浏览器完成授权后自动重连接通，超时则保持温和提示而非误报失败。
- **准确识别 Gode 自身本地 Passenger MCP 网关**：将 `~/.claude.json` 等配置中由 Gode 自己注册的本机 loopback 网关（如 `http://127.0.0.1:64345/mcp`）识别为中性的「Gode 网关(下方管理)」，不再误标红色「保留名冲突(已隔离)」且不在 AI 侧栏重复报警；同时保留防误复制到外部托管库的保护，并继续隔离真正的第三方同名 `gode` 服务。

### English

- **Keep MCP alerts in the MCP manager instead of chat**: Removed intrusive inline MCP recovery cards above the AI chat composer so unauthenticated or dismissed servers never interrupt conversations; all MCP login, terminal auth, 401 credential update, 403 missing-scope inspection, and hot-reconnect controls live cleanly inside the toolbar `MCP` popover and Settings.
- **Auto-poll `claude.ai` cloud connector browser OAuth (no second click required)**: Recognized `claude.ai` cloud connectors whose `claude mcp login` opens the browser and exits `0` immediately before browser consent completes, transitioning to a cancellable `Browser…` polling state that automatically reconnects once authorized instead of failing on the first click with `Server status: needs-auth`.
- **Recognize Gode's own local Passenger MCP gateway**: Distinguished Gode's own loopback Passenger MCP endpoint (e.g. `http://127.0.0.1:64345/mcp`) as a calm `Gode Gateway (Managed Below)` entry rather than a red `Reserved Conflict (Quarantined)` warning (and suppressed duplicate conflict rows in the AI sidebar), while continuing to guard it from external hub copying and still quarantining genuine third-party `gode` conflicts.

## v0.7.19 (2026-12-17)

### 中文

- **外部 MCP 服务全生命周期管理与 AI 侧栏 OAuth 登录恢复**：
  - 在 AI 侧栏新增 MCP 状态浮窗与内联认证异常恢复卡（支持 OAuth 过期、403 缺失权限等场景），按会话、后端、CLI 进程实例与配置来源代次严格隔离，绝不跨客户端串用登录态或让旧授权回调污染新配置。
  - **Claude Code**：接入实时 `mcp_status`、`mcp_reconnect` 与 `mcp_toggle` 控制通道，支持内置终端一键发起交互式 OAuth 登录并自动完成两步在线重连复查（保护复查期间新出现的 403 异常），同时支持项目级停用/启用与同项目多会话同步；保留内置 `gode` MCP 网关并隔离外部同名冲突。
  - **Codex ACP**：支持本地 MCP 配置只读观测、显式标明 SSE 限制，以及带进程取消保护的一键重载生效。
- **多客户端 MCP 配置安全发现、差异预览分发与条件回滚（设置 → AI & MCP）**：
  - 默认只读扫描 Claude（用户级 `~/.claude.json` 与项目级 `.mcp.json`）、Codex（`~/.codex/config.toml`）、Cursor（`~/.cursor/mcp.json`）与 Antigravity（`~/.gemini/antigravity/mcp_config.json`），完整展示来源、作用域、覆盖优先级与实际生效节点。
  - 提供客户端分发矩阵、冻结差异预览、明文凭据与内部网关令牌防泄漏审计、冲突默认跳过与项目级 STDIO 提升至全局配置二次确认，以及跨窗口事务性托管库保存，避免多窗口并发保存丢失更新。
  - 写入引擎采用保留注释与客户端专有字段的 JSON/TOML 精准补丁、原子替换与整节点 SHA-256 校验，支持按批次串行化仅重试失败项与条件回滚（跳过外部改动文件），并在跨工作区快切与发起窗口关闭后仍准确通知存活窗口失效旧状态。
- **AI 聊天交互与默认策略修复**：新建对话时正确沿用已配置的默认 AI 审批策略并同步空草稿；折叠或展开 AI 聊天中的活动分组与计划卡片时保持滚动条锚点稳定不跳动。
- **发布流水线 macOS 备用池加速**：Release CI 中 `macos-15` 排队超过 3 分钟即自动切换至备用 `macos-26` Runner，显著缩短发版等待时间。

### English

- **External MCP server management & AI sidebar OAuth recovery**:
  - Added an AI sidebar MCP status popover and inline auth-recovery cards (handling expired OAuth tokens and HTTP 403 missing scopes) strictly scoped per session, backend, CLI process instance, and config source generation so auth states never bleed across clients and stale OAuth callbacks never revive replaced configs.
  - **Claude Code**: Wired live `mcp_status`, `mcp_reconnect`, and `mcp_toggle` control channels with one-click interactive terminal OAuth login and two-step live reconnect verification (preserving freshly arrived 403 incidents on verification failure), project-level enable/disable with same-project session sync, and strict isolation of the built-in `gode` gateway from reserved-name conflicts.
  - **Codex ACP**: Added read-only local MCP observation, explicit SSE transport restriction notices, and cancellation-safe one-click reload.
- **Safe multi-client MCP discovery, frozen diff distribution & conditional rollback (Settings → AI & MCP)**:
  - Read-only local discovery across Claude (`~/.claude.json` & project `.mcp.json`), Codex (`~/.codex/config.toml`), Cursor (`~/.cursor/mcp.json`), and Antigravity (`~/.gemini/antigravity/mcp_config.json`), displaying exact source files, scopes, override precedence, and effective nodes.
  - Added a client distribution matrix, frozen diff previews with conflict SKIP-by-default, plaintext credential & internal gateway token leak audits, secondary confirmation when promoting project-scoped STDIO servers to global scope, and transactional multi-window catalog persistence.
  - Format-preserving JSON/TOML patching with atomic writes and full raw-node SHA-256 digest checks, serialized per-batch failed-only retry and conditional file rollback (skipping externally modified files), plus cross-window and workspace-switch runtime invalidation even if the initiating window closes mid-flight.
- **AI chat UX & default policy fixes**: Honored the configured default AI approval policy on new chats with clean empty-draft syncing, and kept AI chat scroll anchored when toggling activity and plan disclosure panels.
- **Faster Release CI macOS fallback**: Switched Release CI from `macos-15` to the `macos-26` fallback runner after 3 minutes in queue to reduce release build wait times.

## v0.7.18 (2026-12-16)

### 中文

- **`Cmd+Click` 未建好索引秒跳与超大单测本地 Go AST 兜底**：在 `gopls` 尚未就绪、正在索引或面对超过 2 MiB 的大文件 / 超长单测函数时，自动通过本地保守 Go AST 与分段词法边界扫描快速定位定义（支持同文件、同包白盒/黑盒 `*_test.go`、跨包 `go.work`/`vendor`/`replace` 与构建标签过滤、以及带防环保护的接收者/多返回下标类型推断）；高置信度直接秒跳，无法完全确认时以「⚡ 快速 AST 候选」列表呈现、绝不盲目误跳；慢包超过 600ms 启动备选竞速，同时严格保护 Go 接口第二阶段 `Implementations` 直达唯一生产实现不被抢占。
- **大文件同步安全、重命名隔离与导航即时反馈**：修复文件跨过 2 MiB 阈值未发 `DidClose`、大文件保存后需等 watcher 轮询、保存期间并发编辑误标已保存以及已关闭文档毒化 `gopls` 的问题；保持 `DefinitionAtOffset` 纯精准 LSP 且禁止对未保存大文件执行 LSP 重命名或工作区编辑；修复中文/emoji 行上 LSP UTF-16 列号偏移与同行使用处误判为自声明；新增超过 150ms 显示的光标旁可取消等待胶囊（防右边缘溢出）、状态栏瞬态提示、精确复合键防重复点击重置，以及 Quick Definition 优先读取未保存内存快照与全场景取消/去重。
- **Claude 后台任务追踪、中断自动恢复与聊天内联活动分组（PR #7 by @MingLiu0923，含未发布的 `v0.7.17` 变更）**：在 AI 对话内将计划、命令与实时输出按活动分组内联展示；持续追踪并保留 Claude 后台命令与子代理进度直到最终回复完成，并在新启动到来时正确退役旧轮次；支持中断的子代理任务自动续跑一次并汇总未完成项，同时协调恢复后的运行状态并保留聊天工具执行结果。
- **发布流水线 macOS 自动备用 Runner 回退**：在 GitHub Release 工作流中为 `build-macos` 增加 `outputs.started` 哨兵检测，当主 `macos-15` arm64 资源池拥堵排队超时未能分配到机器时，自动切换到备用 `macos-26` 池完成构建与发布，避免单次排队阻塞发版且绝不掩盖真实测试或编译失败。

### English

- **Instant `Cmd+Click` Go AST fallback & huge unit-test navigation**: When `gopls` is starting/indexing or on `> 2 MiB` large files and multi-MiB unit tests, falls back to a conservative local Go AST and segmented lexical boundary navigator (supporting same-file, white-box/black-box `*_test.go` packages, `go.work`/`vendor`/`replace` and build-constraint parity with `go list`, and cycle-safe receiver & multi-return index inference). High-confidence matches jump immediately while uncertain matches open an `⚡ AST Candidates` picker without blind mis-jumps; slow packages trigger a 600ms backup race while strictly protecting Phase-2 Go interface `Implementations` resolution from preemption.
- **Large-file LSP sync safety, rename isolation & live navigation feedback**: Fixed stale `gopls` overlays when crossing the 2 MiB threshold (`DidClose`), immediate `DidChangeWatchedFiles` on large-file save/reload, concurrent-edit save guards (`diskSavedVer`), and closed-document LSP poisoning; kept `DefinitionAtOffset` strictly precise for Rename and blocked LSP rename/workspace edits against unsynced large files; fixed LSP UTF-16-to-UTF-8 byte column alignment on CJK/emoji lines and same-line self-declaration checks; added a 150ms right-edge-clamped cancellable waiting pill, status bar transient hints, exact composite-key dedup/invalidation, and open-buffer Quick Definition previews with full cancel/dedup lifecycle.
- **Claude background activity tracking, automatic subagent recovery & inline chat activity grouping (PR #7 by @MingLiu0923, including unpublished `v0.7.17` changes)**: Grouped AI chat activity to display plans, commands, and live output inline; kept Claude background commands and subagent progress visible through the final reply and retired prior runs when a new launch arrives; enabled one-time automatic continuation for interrupted subagent work with unfinished-task reporting while reconciling resumed runs and preserving chat tool outcomes.
- **Automatic macOS fallback runner in Release CI**: Added an `outputs.started` sentinel to `build-macos` in `.github/workflows/release.yml` so when the primary `macos-15` arm64 pool fails to acquire a hosted runner, `build-macos-fallback` automatically takes over on `macos-26` without masking real test or build failures.

## v0.7.17 (2026-12-16)

### 中文

- **新增**：(ui) group chat activity and show plans, commands and live output inline
- **修复**：(ai) keep Claude background tasks visible until the final reply (#7 by @MingLiu0923)
- **修复**：(ai) retire the original Claude run when a new launch arrives first
- **修复**：(ai) reconcile resumed Claude runs and preserve chat tool outcomes
- **修复**：(ai) let Claude resume interrupted subagent work once and report unfinished tasks
- **修复**：(ai) keep Claude background work visible through the final reply

### English

- **New**: (ui) group chat activity and show plans, commands and live output inline
- **Fixed**: (ai) keep Claude background tasks visible until the final reply (#7 by @MingLiu0923)
- **Fixed**: (ai) retire the original Claude run when a new launch arrives first
- **Fixed**: (ai) reconcile resumed Claude runs and preserve chat tool outcomes
- **Fixed**: (ai) let Claude resume interrupted subagent work once and report unfinished tasks
- **Fixed**: (ai) keep Claude background work visible through the final reply

## v0.7.16 (2026-12-16)

### 中文

- **大文件方法跳转与编辑器流畅度优化**：将代码缩略图（Minimap）分词与 Diff 变更计算彻底移出 UI 主线程，大文件改为仅对可见采样行后台分词；大纲（`ensureTabOutline`）改为带超时的异步懒加载且折叠态零开销，大纲侧栏与 `⌘F12` 符号弹窗均接入虚拟滚动；修复每帧无条件调用 `SetInlays`/`SetDiagnostics` 清空行排版缓存及离屏覆盖层强行排版的问题；同时缓存 Go 接口定义检测、`.editorconfig`、`//go:generate` 扫描与同文件快速跳转，显著消除大文件跳转与滚动卡顿。
- **偶发崩溃与并发安全全面加固**：全 UI 层清零裸 `a.win.Update` 并在 `postUI` 与窗口生命周期（`setWindow`/`markWindowClosed`）中加入主线程关闭门控与显式无头测试隔离，防止关闭窗口时后台回调触发空指针或并发 map 崩溃；为工作区切换的引擎引用、AI 流式会话快照、PR 主机配置及文档元数据补齐并发保护；加固自动导包部分 AST 切片与 Mermaid 画布零尺寸防护，并在启动时默认记录 `crash.log` 方便问题追踪。
- **Gode 插件平台 v2（宿主、SDK 与扩展表面）**：新增插件扩展注册、自定义编辑器会话与文件占用保护、原生界面与 WebView 面板表面、高性能虚拟数据网格（Grid）控件、工作区服务及本地插件开发/打包/兼容性校验工具链，并优化 macOS 滚动同步与 Metal 恢复帧率节奏。
- **AI 对话级改动审阅、代码片段预览与会话级命令授权**：按对话隔离原生及 MCP 的 AI 文件改动审阅与批量操作（共享修改仍保留在工作区审阅中）；AI 聊天代码块支持按类型路由为复制、填入 `gitcommit` 提交草稿、光标/选区「预览改动」、Unified Patch「查看 Diff」及终端确认执行；命令审批新增可审查、可随时在输入框上方「管理」撤销的会话级本地授权，并严格校验 Git 文件清单与分支范围。

### English

- **Large-file navigation & editor performance**: Moved minimap syntax tokenization and diff hashing off the UI thread with sampled-only background tokenization for large files; made document outline loading asynchronous with timeouts and zero work while collapsed, and virtualized both the Outline sidebar and `⌘F12` File Structure picker; guarded `SetInlays`/`SetDiagnostics` to stop wiping MyGo's line layout cache every frame and viewport-culled off-screen gutter overlays before calling `Rect`; cached Go interface checks, `.editorconfig`, `//go:generate` checks, and added a same-file jump fast path.
- **Crash & concurrency hardening**: Replaced all raw `a.win.Update` calls across `internal/ui` with close-gated `postUI`, unified window init/teardown (`setWindow`/`markWindowClosed`), and explicit headless test guards so closing a window never races or executes UI mutations off-thread; protected workspace engine swaps, streaming AI session snapshots, PR host configs, and document metadata; added partial-AST slice bounds and zero-size Mermaid canvas guards, plus early `crash.log` capture on GUI startup.
- **Gode Plugin Platform v2 (Host, SDK & Surfaces)**: Added extension registration, custom editor sessions with ownership/recovery safeguards, native and WebView panel surfaces, a virtualized data grid widget, workspace services, plugin development/packaging/compatibility tooling, and macOS scroll-linking & Metal resume frame-pacing improvements.
- **Chat-scoped AI reviews, snippet previews & session command grants**: Scoped AI edit review ownership and bulk actions per conversation across native and MCP edits while keeping shared files in workspace review; added typed chat block actions for copy, `gitcommit` draft filling, cursor/selection edit previews, unified patch diffs, and terminal confirmation; added revocable in-memory session command grants with Git file-list and branch revalidation manageable above the composer.

## v0.7.15 (2026-12-15)

### 中文

- **修复**：(editor) render long LSP hover docs in a scrollable popup (#6 by @MingLiu0923)
- **修复**：(ai) recognize quoted Windows drive paths in command approvals
- **修复**：(editor) keep long LSP hover documentation inside a scrollable pane

### English

- **Fixed**: (editor) render long LSP hover docs in a scrollable popup (#6 by @MingLiu0923)
- **Fixed**: (ai) recognize quoted Windows drive paths in command approvals
- **Fixed**: (editor) keep long LSP hover documentation inside a scrollable pane

## v0.7.14 (2026-12-15)

### 中文

- 从左上角的**工作区**菜单切换项目，保留已打开的文件。底部列出各仓库及当前分支，Git 可跟随当前编辑的文件，也可固定到指定仓库。各仓库的提交草稿、差异标签和撤销记录独立保存。
- 每个对话都可以单独选择 **AI 范围**，包括全部项目、指定项目或当前文件所属项目。切换文件或 Git 仓库不会改变已经发出的命令审批请求。
- **ACP 和 Claude Code 命令审批**会显示命令原文、工作目录及工作区外提示。可以拒绝或仅允许本次执行。后台对话有待审批命令时，点击通知即可返回对应对话。
- 如果工具报错但没有发来审批请求，可以展开**命令记录**查看每次尝试，确认加入外部项目，或核对完整命令后在独立终端运行。「重新请求审批」会填入可编辑的草稿，发送前不会重试。
- 通过对话里的 **AI 计划卡片**批准实施、提出修改意见或忽略计划。任务进度固定在输入框上方，聊天可以跟随新内容滚动，也可以在阅读历史消息后跳回底部。
- 重启 Gode 后可继续**审阅 AI 改动或恢复对话检查点**。本地快照会去重、压缩并按容量和保留时间清理。文件在外部还原或删除后，审阅列表也会更新。

### English

- Switch projects from the **Workspace** menu without closing your files. The repository list shows each current branch. Git can follow the active editor or stay pinned to one repository. Commit drafts, diff tabs and undo history stay separate for each repository.
- Set the **AI scope** for each conversation to all projects, a specific project or the project containing the active file. Switching files or Git repositories leaves pending command requests unchanged.
- Review **ACP and Claude Code commands** with the original command, working directory and an indicator for targets outside the workspace. Deny the request or allow it once. A notification takes you to the conversation waiting for approval.
- If a tool reports that approval is required but sends no request, open **Command history** to inspect each attempt. You can confirm adding an external project or review the full command before running it in a separate terminal. Requesting approval again prepares an editable draft and waits for you to send it.
- Use **AI plan cards** in chat to approve implementation, request changes or dismiss a plan. A progress bar above the composer tracks active tasks. Follow new messages automatically or jump back to the latest reply after reading earlier messages.
- Resume **AI edit reviews and restore turn checkpoints** after restarting Gode. Local snapshots are deduplicated, compressed and pruned by size and age. The review list updates when files are reverted or deleted outside Gode.

## v0.7.13 (2026-12-15)

- feat(ai): show agent plans and delegation, and keep chat available during scheduled tasks (#5 by @MingLiu0923)
- test(ai,ui): wait for cancelled turn persistence before TempDir cleanup (d144d2d)
- fix(git,ai,ui): prevent worktree index.lock leaks with unlock-retry UI and add non-interrupting AI mid-turn follow-ups (db1b0b8)
- fix(ipc): release unused connections when scheduled task servers stop (c6d2c19)
- fix(ai): reconcile Claude replies and refresh legacy context estimates (7735712)
- fix(engine): preserve prior drafts and file contents on checkpoint restore (807ed2a)
- feat(ui,config): enable selectable AI chat copy, message copy buttons, and adjustable chat font size (e8a3b3a)
- feat(ai): show agent progress and keep chat available during scheduled tasks (a5b6938)
- perf(ui): coalesce terminal redraws and skip hidden sessions (e2002f7)

## v0.7.12 (2026-12-15)

### 中文

- **统一单行顶栏与红绿灯对齐修复**：将侧栏开关、工作区切换器与文件标签栏合并到 44px 单行顶栏，macOS 红绿灯居中落在无边框外框区不再压到侧边栏圆角；下方 Activity Rail、侧边栏、编辑器与 AI 浮岛顶边严格齐平，保留代码区垂直高度；收起侧栏时标签栏自动向左扩宽，点击顶栏标签可退出最大化 Git Log；同时将插件视图与当前子标签的两个图钉图标合并为标题栏单个图钉菜单。
- **报错通知直达日志与完整通知弹窗**：右下角 `error` / `warning` Toast 支持 2 行摘要展示，去掉冗余按钮改为整卡直接点击一键打开底部「日志 → 错误/警告」并自动关闭；普通通知与带动作通知点击正文可打开可滚动的完整通知详情弹窗（支持一键复制全部）。
- **AI 对话中安全执行 Shell 命令**：在 AI 聊天代码块的 Bash / Shell 片段中支持先核对命令与工作目录后，在独立终端会话中执行并保留输出，命令结束后自动刷新 Git 状态。
- **新增七种原生 Mermaid 图表**：在原有四种图基础上，扩展类图、ER 图、状态图、饼图、时间线、用户旅程图和 XY 折线/柱状图的原生画布绘制与逐图兼容回退。
- **Markdown 预览滚动性能优化**：为本地预览、插件正文与评论引入行内代码路径查询缓存，大工作区滚动不再反复扫描文件；对 1,024 块以上的超长纯文字文档启用分组按需布局与快照复用，显著降低滚动耗时。
- **插件文档进度条动作联动**：支持插件在文档进度条中声明并一键触发工具栏动作。

### English

- **Unified single-row top bar & macOS traffic-light alignment**: Combined the sidebar toggle, workspace switcher, and file tab strip into a single 44px borderless top bar so macOS traffic lights sit cleanly centered without clipping the sidebar island border. Activity Rail, Sidebar, Editor, and AI islands now align flush at the top while preserving full vertical editor height. Collapsing the sidebar expands the tab strip leftward, clicking any tab exits maximized Git Log, and duplicate plugin/sub-tab pin buttons are merged into one header pin menu.
- **Clickable error toasts & full notification details**: Error and warning toasts now display up to two lines and open Bottom Logs → Errors directly when clicking the toast body (without a redundant button). Clicking informational or action toasts opens a scrollable full-text notification dialog with one-click Copy All.
- **Confirm and run shell commands from AI chat**: Review command text and working directory before executing Bash/shell snippets from AI chat in a dedicated terminal session, keeping output visible and refreshing Git status on exit.
- **Seven more native Mermaid diagram types**: Added native canvas rendering (with per-diagram WebView fallback) for class, ER, state, pie, timeline, user journey, and XY chart diagrams.
- **Markdown preview scrolling performance**: Added inline code-link path resolution caching across local previews, plugin documents, and comments, plus grouped on-demand layout and snapshot reuse for long plain-prose documents (1,024+ blocks).
- **Plugin document progress actions**: Allowed plugins to declare and trigger toolbar actions directly from document progress indicators.

## v0.7.11 (2026-12-14)

- feat: improve AI chat suggestions, attachments, voice input and recent projects (#4 by @MingLiu0923)
- fix(ai): protect Windows chat history replacements from concurrent readers (96bcf67)
- test(chat): wait for the final transcript before workspace cleanup (8c932d7)
- test(mermaid): tolerate subpixel rounding after collapsing long diagrams (647d5e2)
- feat: suggest next questions and fall back to local Whisper for voice input (fe8d1a0)
- feat: improve AI chat attachments, voice input and recent projects (a326373)

## v0.7.10 (2026-12-14)

### 中文

- **切回插件标签即可继续浏览**。Jira、Confluence 和工时分别记住搜索条件、列表、展开的目录和滚动位置。切回时先显示已加载的结果，过期后在后台更新。点击刷新可以立即重查。
- **Jira 工单筛选与排序**。用快捷视图查看当前迭代、今日任务或逾期工单，组合状态、类型、优先级、项目、经办人和截止日期。可保存常用筛选、切换排序或加载下一页。工单详情新增工时进度和排期入口。
- **Confluence 常用文档**。首页集中展示收藏、最近阅读、工单关联文档和常用空间。可按空间、作者和更新时间缩小搜索范围，也可以从技术方案返回关联工单。
- **升级提示**。上述 Atlassian 功能需要同时安装 [Atlassian Cloud v0.3.0](https://github.com/banmashushu/gode-plugins/releases/tag/atlassian-v0.3.0)。新版侧栏控件是插件协议 v1 的可选功能，旧插件仍可使用原来的界面。
- **构建与发布**。发布时复用 macOS 验证，避免普通 CI 重复占用同一批运行器。手动发布可选择备用 macOS 运行器。

### English

- **Keep your place when switching plugin tabs.** Jira, Confluence and workload views retain their searches, lists, expanded folders and scroll positions. Returning to a tab shows cached results immediately and refreshes stale data in the background. Use Refresh to fetch the latest data on demand.
- **Filter and sort Jira issues.** Start with a view such as the current sprint, today's tasks or overdue issues. Combine status, type, priority, project, assignee and due date filters. Save a view, change the sort order or load more results. Issue details now show time tracking progress and a shortcut to your schedule.
- **Find Confluence pages faster.** The home view brings together favorites, recently read pages, linked documents and pinned spaces. Narrow searches by space, author and modification date, or follow a link from a design document back to its Jira issue.
- **Upgrade both components.** Install [Atlassian Cloud v0.3.0](https://github.com/banmashushu/gode-plugins/releases/tag/atlassian-v0.3.0) alongside this Gode release to use the new Atlassian views. The new sidebar controls are optional extensions to plugin protocol v1, so existing plugins keep their familiar interface.
- **Builds and releases.** Release pushes now avoid duplicate macOS CI jobs. Maintainers can select an alternate macOS runner for manual releases.

## v0.7.9 (2026-12-14)

### 中文

- **四种 Mermaid 图默认原生绘制**。打开 Markdown、`.mmd` 或 `.mermaid` 文件时，流程图、时序图、甘特图和思维导图优先使用 Gode 画布。插件文档和 AI 消息也支持原生预览。
- **逐图自动兼容**。遇到暂不支持的图种、语法或布局，只将这张图切换到内置 Mermaid 的离线 WebView。编辑后恢复支持的语法会自动切回原生。语法错误、超时和资源超限会显示诊断和源码。
- **长图阅读和源码定位**。行内长图可展开，独立文件可滚动浏览。大图视图支持适宽、原始大小和全图。长时序图和甘特图可固定表头。点击图形可跳到本地源码行，只读内容会显示对应源码。
- **常驻工具栏**。收起侧边栏后，仍可从左侧竖栏打开文件、搜索、Git 变更与 PR、依赖与构建以及插件中心。常用入口支持固定、拖动排序和取消固定。
- **插件中心**。按类别浏览已启用的插件，搜索视图、标签页和命令。每个工作区分别记住已固定和最近使用的工具，窄栏中也能切换插件标签和筛选条件。
- **跨平台验证**。修正长图滚动和收起测试对小数坐标的精度要求。新增[七种后续图表的接入方案与示例](https://github.com/banmashushu/gode/blob/v0.7.9/docs/mermaid-native-expansion.md)，这些图表目前仍使用兼容预览。

### English

- **Four Mermaid diagram types now render natively by default.** Gode draws supported flowcharts, sequence diagrams, Gantt charts and mind maps in Markdown, `.mmd` and `.mermaid` files, plugin documents and AI messages.
- **Automatic fallback works per diagram.** Unsupported diagram types, syntax and layouts use the bundled Mermaid engine in an offline WebView. Editing a diagram back to supported syntax restores native rendering. Invalid input, timeouts and resource limits show a diagnostic and the source.
- **Explore long diagrams and jump to source.** Expand inline diagrams, scroll standalone files or open a larger viewer with fit-width, actual-size and fit-all controls. Long sequence and Gantt diagrams can keep their headers visible. Click an element to jump to its source line or see the corresponding source in a read-only view.
- **Persistent activity rail.** Open Files, Search, Git changes and pull requests, Dependencies & Build, and the Plugin Center even when the sidebar is collapsed. Pin tools to the rail, drag to reorder them or unpin them.
- **Plugin Center.** Browse enabled plugins by category and search for views, tabs and commands. Each workspace remembers pinned and recent tools independently. Plugin tabs and filters also adapt to narrow sidebars.
- **Cross-platform checks.** Long-diagram tests account for fractional coordinates when scrolling and collapsing. The [plan and examples for seven more diagram types](https://github.com/banmashushu/gode/blob/v0.7.9/docs/mermaid-native-expansion.md) cover diagrams that still use the compatibility renderer.

## v0.7.8 (2026-12-14)

### 中文

- 此版本未发布，原生 Mermaid 和自动回退功能随 v0.7.9 发布。

### English

- This version was not published. Version 0.7.9 includes native Mermaid rendering and automatic WebView fallback.

## v0.7.7 (2026-12-14)

### 中文

- **修复副屏全屏 / 宽屏下 PR 面板布局与溢出问题**：
  - 重构 PR Overview 双栏布局：移除写死的 820px 宽度上限，左侧主内容自适应铺满可用宽度，右侧元信息栏固定贴右（`296px` + 独立滚动区与分隔线），彻底消除 2K/4K 副屏全屏下右侧大片空白及滚动后右栏消失的问题；Commits 页签同步移除左对齐宽度上限。
  - 修复「分支与 Worktree」卡片内超长下划线分支名冲出卡片边框的问题，改为带裁剪省略的双行展示并提供一键复制分支名；同步优化 PR 顶栏操作区宽度适配，防止窄宽下按钮被右侧截断。
- **PR 标签与标题在线编辑**：
  - 新增 GitHub PR 标签读写支持（`ListRepoLabels` / `SetPRLabels`）：右栏「标签」卡片改为常驻显示并新增 **`编辑`** / **`+ 添加标签`** 入口，弹出交互式标签选择器（支持实时搜索、勾选仓库标签、移除已选标签与回车添加自定义标签），保存后即时同步刷新 PR 详情与列表。
  - 新增原地修改 PR 标题（`PATCH /repos/{owner}/{repo}/pulls/{number}`）：点击顶栏标题旁 **`改标题`** 或双击标题即可直接编辑，`Enter` 保存、`Esc` 取消。
- **PR 评论 Markdown 渲染、HTML 注释清洗、复制与一键带入 AI**：
  - 新增 `pr.SanitizeMarkdown`：在保留围栏代码块与行内反引号的前提下，自动隐藏代码块外的 HTML 元数据注释（如 `<!-- codex-ocr-finding:... -->`），并规范 `<br>` 与 `<details>/<summary>` 标签。
  - 行内评审线程评论与 `suggestion` 前后文全面改用原生 `markdown.View`（支持鼠标划词、`⌘C`、`⇧⌘C` 复制为 Markdown 及代码路径点击跳转），并在 PR 描述、Timeline 评论、Overview/Diff 评审线程及单条回复上新增一键 **`复制`** 按钮。
  - 新增一键 **`✦ 带入 AI`**（单条评论/评审线程连同附近 Diff 片段）与 **`+ 带入 AI`**（整个 PR 的描述、变更文件、未解决评论、Checks 状态与 Diff 节选；支持 PR 顶栏与侧栏右键菜单），自动打开右侧 AI 侧栏并注入上下文胶囊（不自动发送）。

### English

- **Fixed Wide / Secondary-Display Fullscreen PR Layout & Overflows**:
  - Rebuilt the PR Overview two-column layout: removed the fixed 820px cap so main content expands smoothly across wide/2K/4K fullscreen monitors, and docked the right metadata rail (`296px`) with its own independent scroll container and divider so it never leaves a right-side void or scrolls out of view. Removed the left-aligned `960px` cap on the PR Commits tab as well.
  - Fixed long underscore branch names overflowing the **Branch & Worktree** card by clipping/truncating cleanly across two lines with a full tooltip and a 1-click Copy button; auto-hides the duplicate header branch pill on tighter widths so action buttons never clip.
- **Inline PR Title & Labels Editing**:
  - Added GitHub repository label listing and atomic PR label updates (`ListRepoLabels` / `SetPRLabels`) with an always-visible **Labels** card and interactive **Edit PR Labels** modal (search filter, color-coded repo checkboxes, removable chips, and custom label entry).
  - Added inline PR title renaming (`PATCH /repos/{owner}/{repo}/pulls/{number}`) via the **Rename** button or double-clicking the title (`Enter` to save, `Esc` to cancel), syncing immediately across the tab and PR inbox cache.
- **PR Comment Markdown Rendering, Sanitization, Copy & Send-to-AI**:
  - Added `pr.SanitizeMarkdown` to strip hidden HTML metadata comments (e.g. `<!-- codex-ocr-finding:... -->`) and normalize `<br>` / `<details>/<summary>` outside fenced and inline code spans.
  - Switched all inline review thread comments and suggestion prose to native selectable `markdown.View` (supporting drag-select, `⌘C`, `⇧⌘C` Copy as Markdown, and clickable file paths), and added 1-click **Copy** buttons across PR descriptions, timeline comments, review threads, and individual replies.
  - Added **`✦ To AI`** on review threads and timeline comments (attaching sanitized thread text plus surrounding diff context) and **`+ Send to AI`** on the PR header and sidebar context menu (attaching full PR metadata, description, changed files, open comments, checks, and diff excerpt as a non-auto-sending AI context chip).

## v0.7.6 (2026-12-14)

### 中文

- **原生 GitHub Pull Requests 模块与 Git / Worktree 深度联动**：
  - 在 Git 侧栏顶部新增 **`变更 | PR`** 分段切换，内置 PR 收件箱（支持按 Open / Merged / Closed、分配给我、我创建的与关键词筛选，当前分支对应 PR 置顶高亮）；支持自动复用本机 `gh auth token`、SSH Host 别名映射，以及在 **设置 → Git → Pull Requests 与 GitHub 认证** 中按 Host/组织配置独立 PAT（统一存入系统钥匙串）。
  - 新增独立 **PR 编辑器标签页**，包含 **Overview**（原生 Markdown 渲染、评论对话、审查者与合并状态）、**Files**（Split / Unified Diff 视图、行内评论线程、Pending 草稿队列、回复与 Resolve，以及代码 `suggestion` 块一键应用到本地分支）、**Commits** 与 **Checks**（实时查看各检查项日志与状态）。
  - 打通全 IDE 联动：支持底部状态栏 `#PR` 状态胶囊、分支选择器 PR 徽标、Git Log 提交记录 `#PR` 直达、推送无 PR 分支后的快捷创建横幅（支持 AI 一键生成 PR 标题与正文）、隔离引用拉取（`refs/gode-pr/...`，不污染当前工作区）、一键在独立 **Git Worktree** 新窗口打开 PR，以及合并后一键切回主分支并清理分支。
- **AI PR Review（`Plan` 模式只读起草 + 人工一键确认）**：
  - 点击 `✦ AI Review` 自动在右侧 AI 侧栏以原生 **`Plan` 只读模式**（继承当前默认权限档位，`⇧Tab` 可切出）开启实时流式代码审查对话，并同步风险摘要与 `file:line` 热点到 PR Overview 卡片。
  - 支持 **AI 起草 + 人工确认发出**：在 Overview 卡片可直接一键 **`填入 Review 总结`**、**`+ 一键加入待提交 Review`**（存入个人私密 Pending 草稿队列，绝不自动公开）或 **`填入评论框`** 跳至对应行微调。
  - 新增 PR MCP 工具集：只读工具 `pr_list` / `pr_get`（Plan 模式可用），写入工具 `pr_add_comment` / `pr_add_inline_comment`（默认 `as_pending=true`）与 `pr_submit_review`（Plan 模式硬拦截；Agent 模式下无论内置 AI 或 `Auto` 权限均强制弹出 **PR 审批与评论** 预览确认框，逐次人工确认才发送）。
- **状态栏 `gopls` 加载失败状态提示优化**：
  - 当 `gopls` 通过 `$/progress` 或 `window/showMessage` 报告工作区加载失败（如 `Error loading workspace`）时，状态栏明确显示红点与「加载失败」提示并在悬停中透出原始错误信息，恢复正常后自动切回常规就绪状态。

### English

- **Native GitHub Pull Requests & Deep Git / Worktree Linkages**:
  - Added a **`Changes | PR`** switcher in the Git sidebar with a PR inbox (state filters, author/assignee views, search, and current-branch PR spotlight). Automatically reuses `gh auth token` and SSH host aliases, with per-host/owner PAT overrides stored in the OS Keychain under **Settings → Git → Pull Requests & GitHub Auth**.
  - Added a dedicated **PR Editor Tab** featuring **Overview** (native Markdown, timeline comments, reviewers, and merge status), **Files** (Split & Unified Diff with inline review threads, Pending draft queue, replies, resolve toggles, and 1-click local apply for GitHub `suggestion` blocks), **Commits**, and **Checks** (live check run logs and status).
  - Connected PR workflows across the IDE: status bar `#PR` chip, Branch Picker PR badges, clickable `#PR` pills in Git Log, post-push Create PR quick banner (with AI title/body drafting), isolated ref fetching (`refs/gode-pr/...`), 1-click **Git Worktree** checkout in a new window, and post-merge branch cleanup.
- **AI PR Review (`Plan` Mode Read-Only Drafting + Human 1-Click Confirmation)**:
  - Clicking `✦ AI Review` launches a streaming review session in the AI sidebar using native read-only **`Plan` mode** (inheriting your default approval policy, toggleable via `⇧Tab`) and syncs summary and `file:line` risk hotspots back to the PR Overview card.
  - Supports **AI drafting + mandatory human confirmation**: prefill the Review dialog with **`Prefill Review`**, queue hotspots into your private GitHub Pending review draft via **`+ Queue All as Pending`** (never auto-published), or prefill the local inline diff composer.
  - Exposed PR MCP tools: read-only `pr_list` / `pr_get` (available in Plan mode) and mutating `pr_add_comment` / `pr_add_inline_comment` (defaulting to `as_pending=true`) / `pr_submit_review` (blocked in Plan mode; in Agent mode always gated by a dedicated **PR Review & Comment** human-readable confirmation dialog regardless of built-in AI or `Auto` MCP mode).
- **Clearer `gopls` Workspace Load Failure Indicator**:
  - Updated the bottom status bar to display a red error dot and **Load failed** label (with the underlying error in the tooltip) whenever `gopls` reports a persistent workspace load failure via `$/progress` or `window/showMessage`, recovering cleanly once indexing succeeds.

## v0.7.5 (2026-12-14)

### 中文

- **修复检查更新时的 HTTP 403**。GitHub API 达到请求上限时，Gode 改用同一仓库的公开发布页查找最新稳定版。只在该版本的 SHA-256 清单列出匹配当前平台的安装包时提供一键更新，安装前仍会校验文件。
- 启动时如果已是最新版本，Gode 不再额外请求 GitHub API。遇到限流后，各窗口会共享重试时间。如果发布页也暂时不可用，「关于 Gode」会显示本地重试时间和手动下载入口。
- 如果旧版本仍然显示 403，可从本页下载对应平台的安装包完成这次升级。

### English

- **Fixed HTTP 403 errors when checking for updates.** When the GitHub API rate limit is reached, Gode checks the same repository's public release page for the latest stable version. One-click updates through this fallback require a matching platform package in the release's SHA-256 manifest. Gode verifies the download before installation.
- Startup checks skip the extra API request when Gode is up to date. Windows share a retry deadline after rate limiting. If the release page is also unavailable, About Gode shows the local retry time and a link to open the release page.
- If an older version still reports HTTP 403, download the installer for your platform from this page to complete this upgrade.

## v0.7.4 (2026-12-14)

### 中文

- **离线预览 Mermaid 图表**　在 Markdown 中使用 `mermaid` 代码块，或直接打开 `.mmd`、`.mermaid` 文件。选择「预览」或「分栏」即可查看甘特图、流程图、时序图、类图等。支持缩放、适应宽度和切换源码。图表由内置 Mermaid 引擎和系统 WebView 在本机渲染，无需安装 Atlassian 插件或登录。系统 WebView 不可用时保留源码。
- **个人工时与排期**　在插件市场安装或升级 [Atlassian Cloud v0.2.0](https://github.com/banmashushu/gode-plugins/releases/tag/atlassian-v0.2.0)，打开「Atlassian → 工时」。日、周、月视图会显示计划工时、可用工时和超载情况。点击日期查看当天安排，点击任务条直接打开 Jira 工单。缺少日期或预估的任务会列在「待补全」中。
- **执行任务与转 AI**　任务确认窗口和 AI 输入框会先打开，工单和相关文档在后台加载。等待时可以编辑分支名、测试范围或提示词，资料就绪后再执行或发送。切换会话后，旧请求返回的资料不会加入新对话。
- **工单刷新**　保存预估或工时后，再次查看关联工单、改动历史或排期时，Gode 会重新获取数据。

### English

- **Offline Mermaid previews** — Open a Markdown document with a `mermaid` code block or a standalone `.mmd` or `.mermaid` file. Choose Preview or Split to view Gantt charts, flowcharts, sequence diagrams, class diagrams and more. Zoom, fit the diagram or switch to source. The bundled Mermaid engine runs locally in the system WebView without an Atlassian account or plugin. If the WebView is unavailable, Gode shows the source.
- **Personal workload and schedules** — Install or update [Atlassian Cloud v0.2.0](https://github.com/banmashushu/gode-plugins/releases/tag/atlassian-v0.2.0) in the Plugin Marketplace. Open the workload tab in the Atlassian sidebar to see planned hours, capacity and overloads by day, week or month. Select a date to inspect that day or a task bar to open its Jira issue. Tasks missing dates or estimates appear under “Needs details”.
- **Task and AI workflows** — The task dialog and AI composer open while issue details and linked documents load in the background. You can edit the branch, test scope or prompt as you wait, then start the task or send the prompt when the context is ready. Switching sessions keeps late attachments out of the new conversation.
- **Fresh issue data** — After an estimate or worklog edit, Gode reloads affected issues, change history and schedules when you revisit them.

## v0.7.3 (2026-12-14)

- perf: speed up minimap edits, multi-root startup and AI diff review (#3 by @MingLiu0923)
- fix(macos): attach the content view before assigning keyboard focus (5cd3b94)
- fix(ai): deliver ACP commands queued during turn setup (1480e8c)
- perf(ui): reuse the restored session for initial window dimensions (44f8522)
- perf(ui): defer workspace scans and load Git baselines for visible editors (b6a08d5)
- perf(ui): scan minimap lines in one pass over immutable snapshots (d6b8aff)
- perf(engine): cache AI review hunks and highlights per open document (d4506e9)

## v0.7.2 (2026-12-14)

### 中文

- **全新插件系统与官方插件市场（Plugin Host Protocol v1 + Marketplace）**：
  - 新增独立子进程 `stdio` JSON-RPC 2.0 插件宿主（`pkg/godeplugin` + `internal/plugins`），支持声明式原生侧栏视图、虚拟文档标签页（含原生 `markdown.View`、目录大纲 TOC、鉴权图片缓存 `gode-asset://` 与代码路径直跳）、命令面板入口、底部状态栏项以及内置/全局 MCP 工具桥接（写操作继承 Gode 审批保护，禁止覆盖内置工具）。
  - 在 **设置 → 插件市场** 新增完整的「发现市场 / 已安装 / 插件源与本地加载」管理页：默认接入官方静态市场源 `banmashushu/gode-plugins`（首批上架 **Atlassian Cloud · Confluence & Jira** 官方插件，支持 OAuth 2.0 浏览器一键登录与 API Token 双模式），并支持添加企业私有源（同源 HTTPS Bearer Token）、URL 直装与本地开发目录加载。
  - 全链路安装与运行时安全防护：安装/升级前强制弹出权限确认弹窗，自动执行 SHA-256 摘要校验、防路径穿越/符号链接/256 MiB 解压炸弹拦截、压缩包内 `gode-plugin.json` 权限一致性校验；内置 60 秒 3 次崩溃熔断保护与运行时 stderr 日志查看。
  - 统一抽取 `internal/secrets` 跨平台系统钥匙串封装（macOS Keychain + `$ENV_VAR` 引用），插件凭据与 OAuth 刷新令牌支持 `host/persistState` 命名空间隔离回写，绝不向 `settings.json` 写入明文密钥；设置表单支持 `enum` 分段切换、`showWhen` 条件显隐与声明式操作按钮。
- **插件驱动的「一键执行任务 & 自动跑测」流水线（`internal/workflow`）**：
  - 新增插件任务确认弹窗与本地执行流水线：支持自动带入工单与关联技术文档上下文，默认在**当前工作区新建规范分支**（检测到未提交改动时支持一键切换为**独立 Git Worktree** 或自动 Stash 隔离），确定性驱动内置 AI 侧栏完成编码，并自动执行 `go vet` + `go test` 循环校验与失败自动回传 AI 修复。

### English

- **Plugin System & Official Plugin Marketplace (Plugin Host Protocol v1)**:
  - Introduced an out-of-process stdio JSON-RPC 2.0 plugin host (`pkg/godeplugin` + `internal/plugins`) with declarative native sidebar views, virtual document tabs (native `markdown.View`, TOC outline, authenticated `gode-asset://` image caching, and clickable source links), Command Palette commands, status bar pills, and built-in/global MCP tool bridging (preserving write approval guards and protecting built-in tool names from shadowing).
  - Added **Settings → Plugin Marketplace** with **Discover**, **Installed**, and **Registries & Dev** tabs: connects to the official static registry `banmashushu/gode-plugins` (featuring the first official **Atlassian Cloud · Confluence & Jira** plugin with OAuth 2.0 browser sign-in and API Token modes), plus private enterprise registries with same-origin HTTPS Bearer tokens, direct archive URL installs, and local dev plugin directories.
  - Enforced end-to-end install & runtime security: explicit permission confirmation modal before install/upgrade, mandatory SHA-256 verification, safe archive extraction (blocking path traversal, symlinks, and 256 MiB decompression bombs), archive manifest permission enforcement, 3-crashes-in-60s circuit breaker, and bounded stderr log viewer.
  - Unified OS Keychain credential storage in `internal/secrets` with scoped plugin `host/persistState` writeback for OAuth token rotation (never writing plaintext secrets to `settings.json`), plus `enum` segmented controls, `showWhen` conditional visibility, and declarative `settingsActions` in plugin configuration forms.
- **One-Click Plugin Task & Auto-Test Workflow (`internal/workflow`)**:
  - Added a confirmation modal and local workflow runner for plugin-launched tasks: pre-attaches issue/doc context, defaults to creating a new branch in the current workspace (with dirty-tree guard and 1-click switch to an isolated Git Worktree or stash), deterministically runs the built-in AI sidebar turn, and runs automated `go vet` + `go test` verification with auto-fix retries.

## v0.7.1 (2026-12-14)

### 中文

- **定时任务历史会话支持后续对话并完整携带上下文**：
  - 在**执行对话（Run conversation）**底部新增内联追问输入框（`Enter` 发送、`⇧↵` 换行），并在执行对话顶栏与历史执行卡片上新增「**继续对话**」入口；发起后续对话时自动克隆为新的交互式持久化会话，原历史执行记录保持不变。
  - 自动携带完整执行上下文：包含全部历史对话消息、任务元信息胶囊（任务名、状态、来源、起止时间、摘要/错误、执行 Worktree 路径与当前活动编辑器文件）以及当前 IDE 工作区上下文；同目录 Claude CLI 原生走 `--resume --fork-session` 无损分叉继承，跨目录 / 独立 Worktree / 外部 Codex / 切换后端时自动注入高保真 `<prior_conversation>` 历史上下文（预算升级至 16 条 / 32 KB，超长消息保留头尾，避免中文长报告与代码块被截断）。
  - 实时监听当前打开的运行中执行对话：任务一旦完成即自动刷新内容并即时解锁续聊入口。
- **新增 Running（运行中）任务列表**：
  - 定时任务面板工具栏新增 **`运行中 (N)` / `Running`** 入口，主聊天顶部的运行中提示条点击直达「**运行中的任务**」专页；任务列表顶部同步展示紧凑的运行中汇总区，对应任务卡片附带可点击的实时运行中胶囊。
  - 运行中任务卡片展示实时加载状态、审批/回答待处理徽标、已运行时长、任务/执行来源与 Worktree 路径，支持一键查看执行对话、处理审批、停止本地运行中任务以及手动刷新外部 Claude / Codex 活跃状态。

### English

- **Follow-Up Conversations on Historical Scheduled Runs with Full Context**:
  - Added an inline follow-up composer (`Enter` to send, `⇧↵` for newline) at the bottom of **Run conversation** alongside **Continue** actions in both the conversation header and **Run history** cards. Continuing clones the run into a new persisted interactive chat session while keeping the archived run transcript untouched.
  - Preserves complete context on follow-up: full historical messages, a structured `scheduled_run` context chip (task name, status, source, timestamps, summary/error, execution worktree path, and current active editor file), and live IDE workspace context. Same-directory Claude CLI runs natively fork via `--resume --fork-session`; cross-directory, worktree, external Codex, or switched-backend runs receive an upgraded high-fidelity `<prior_conversation>` handoff (up to 16 messages / 32 KB total with head+tail preservation so long reports and trailing code blocks stay intact).
  - Automatically syncs live run completion when viewing an active run transcript, unlocking follow-up controls as soon as the run finishes.
- **Dedicated Running Tasks List**:
  - Added a **`Running (N)`** tab in the **Scheduled tasks** toolbar, wired the chat running banner directly to the **Running tasks** view, added an inline running summary section at the top of the task list when active runs exist, and added live clickable **Running** badges on active task cards.
  - Each running card shows live status (`Running`, `Approval needed`, or `Input needed`), elapsed duration, source badges, worktree path copy, one-click **View conversation / Review approval**, **Stop run** for local runs, and manual **Refresh** to rescan live external Claude/Codex sessions immediately.

## v0.7.0 (2026-12-12)

### 中文

- **Go 深度编码体验升级（Call / Type Hierarchy、接口 `↑/↓` 导航、Postfix 与 `⌘N` 代码生成）**：
  - 完整接入 `gopls` **调用层级（Call Hierarchy，`⌃⌥H`）**与**类型层级（Type Hierarchy，`⌃H` / macOS `⌃⌘H`）**，新增底部层级面板（支持双向切换 Incoming/Outgoing、Supertypes/Subtypes、懒加载展开、防环检测与右侧源码预览），并同步开放 `lsp_call_hierarchy` / `lsp_type_hierarchy` MCP 工具。
  - 新增编辑器左侧**接口 `↑/↓` Gutter 图标**（支持多窗格防抖合并与 AST 精准识别分组 `type (...)` / 泛型接口），一键直达接口定义或弹出全部实现列表；补齐 `ignoredError` 诊断、AST 智能扩展/收缩选区（`⌥↑`/`⌥↓`）及 `window/showMessageRequest` 交互弹窗。
  - 新增纯 Go **Postfix 补全**（`.err` / `.if` / `.else` / `.nn` / `.nil` / `.for` / `.forr` / `.var` / `.return` / `.len` / `.print`）与 **`⌘N` 代码生成菜单**（生成构造函数自动避让包名/结构体名/泛型参数遮蔽、实现接口桩支持跨包前缀与自动补 import、批量结构体 Tag 与泛型表驱动测试生成），以及 **`⇧F6` 重命名字段同步更新 `json`/`yaml`/`db`/`gorm` Struct Tag**（支持从调用点跨文件反查声明）。
- **Delve 调试器与性能剖析全面补完（Watch、高级断点、Remote Attach、GPU 火焰图与 Benchstat）**：
  - 调试面板新增 **Watch 监视表达式**、**条件断点 / 命中次数（HitCondition）/ 日志点（Logpoints）**、**在 Panic 时中断**（`runtime-fatal-throw` + `unrecovered-panic`）与**静音全部断点**、断点校验错误透出、**变量原地改值（`setVariable`）**（按稳定变量路径保活展开树，跨暂停无句柄串值）、**Goroutine 分组导出**与**行内调试变量幽灵值**。
  - 新增**本地进程选择器**（支持 macOS/Linux 完整命令行解析与精准工作区标记）与**远端无头 Delve Attach**（支持符号链接规范化 `substitutePath` 及保存为 `go-remote` 运行配置），并同步扩展 `debug_watch` / `debug_set_variable` / `debug_processes` / `debug_attach` / `debug_goroutine_dump` MCP 工具。
  - 性能面板升级为三视图（**交互式 GPU 火焰图 + Profile Diff** / **Top 热点列表** / **纯 Go Benchstat 回归对比**），采用与官方 `benchstat` 一致的 Mann-Whitney U 检验，支持多包区分与 `MB/s` / 自定义指标列动态渲染。
- **多语言依赖管理与外部依赖库只读浏览（Go / Maven / Gradle / Cargo / Node / Python）**：
  - 新增左侧**依赖（Dependencies）工具窗**与统一多语言 Provider 架构：原生支持 Go Modules（含 `vendor/` 仓库 `-mod=readonly` 与 `go.work`）、Maven（含 `settings.xml`/Profile/多模块去重与 `jdtls` 项目同步）、Gradle、Cargo、Node 与 Python，支持依赖树浏览、更新检查、安全审计（`govulncheck`）、清单文件脏标记同步横幅、`Skip Tests` 开关，以及 `deps_list` / `deps_sync` / `deps_vulncheck` MCP 工具；同步支持 Maven / Gradle / Java 主类运行配置自动探测与设置页工具链覆盖（450ms 防抖生效）。
  - 文件树底部新增常驻可折叠 **`External Libraries`** 抽屉，支持浏览 Go SDK / `GOMODCACHE`、Maven/Gradle `.jar`（内置 `zip://`/`jar://` 虚拟文件系统与 `javap` `.class` 骨架反编译）、Cargo、Node `node_modules` 及 Python 虚拟环境，并全面实施**外部依赖只读锁定保护**（拦截编辑器、替换、重构、代码生成与 AI 写入）。
- **纯 Go AST 语法高亮引擎与编辑器/Diff 体验修复**：
  - 新增基于 `go/parser` 的纯 Go AST 语法高亮器（支持自定义类型、常量、结构体字段、泛型调用与复合强转、词法作用域遮蔽与大文件非阻塞后台解析），并统一接入主编辑器及 **7 处次级代码视图**（分屏/统一/行内 Diff、三向合并、层级预览、断点预览、右侧 Minimap），同时为非 Go 语言补齐跨行有状态词法高亮。
  - 修复可编辑 Diff 界面点击「还原」改动块后 Git 变更列表未即时刷新的问题，以及 Sticky Scroll 偶尔重复吸顶当前首行声明的问题。

### English

- **Go Deep Coding Experience (Call/Type Hierarchy, Interface `↑/↓` Gutter, Postfix & `⌘N` Codegen)**:
  - Integrated `gopls` **Call Hierarchy (`⌃⌥H`)** and **Type Hierarchy (`⌃H` / macOS `⌃⌘H`)** with a bottom Hierarchy panel (Incoming/Outgoing and Supertypes/Subtypes switching, lazy expansion, cycle protection, and source preview) plus `lsp_call_hierarchy` and `lsp_type_hierarchy` MCP tools.
  - Added clickable **Interface `↑/↓` Gutter icons** (with split-pane anti-thrashing and AST-accurate detection for grouped `type (...)` and generic interfaces), `ignoredError` diagnostics, AST smart expand/shrink selection (`⌥↑`/`⌥↓`), and `window/showMessageRequest` interactive prompts.
  - Added pure-Go **Postfix completions** (`.err`, `.if`, `.else`, `.nn`, `.nil`, `.for`, `.forr`, `.var`, `.return`, `.len`, `.print`), **`⌘N` Go Code Generation** (shadowing-safe constructors, cross-package/multi-file interface stubs with auto-imports, batch struct tags, and generic/pointer-safe table-driven tests), and **`⇧F6` Rename Struct Tag Sync** for `json`/`yaml`/`db`/`gorm` tags (including usage-site cross-file declaration lookup).
- **Delve Debugger & Profiler Expansion (Watch, Advanced Breakpoints, Remote Attach, GPU Flamegraph & Benchstat)**:
  - Upgraded the Debugger with **Watch expressions**, **Conditional / HitCondition / Logpoint breakpoints**, **Break on Panic** (`runtime-fatal-throw` + `unrecovered-panic`), **Mute All Breakpoints**, Delve breakpoint verification error reporting, **in-place `setVariable` editing** (with stable logical-path tree expansion across stops), **grouped Goroutine Dump**, and inline debug variable overlays.
  - Added a **Local Process Picker** (untruncated `ps -ww` executable parsing & accurate workspace matching) and **Remote Headless Delve Attach** (symlink-normalized `substitutePath` + `go-remote` run configs), along with `debug_watch`, `debug_set_variable`, `debug_processes`, `debug_attach`, and `debug_goroutine_dump` MCP tools.
  - Upgraded the Profiler panel with **Interactive GPU Flamegraph & Profile Diff**, **Top Hotspots**, and a pure-Go **Benchstat** regression comparator using Mann-Whitney U significance testing, multi-package disambiguation, and dynamic `MB/s` / custom metric columns.
- **Multi-Language Dependencies & Read-Only External Libraries (Go / Maven / Gradle / Cargo / Node / Python)**:
  - Added a **Dependencies** sidebar and pluggable provider engine supporting Go Modules (including vendored `-mod=readonly` repos and `go.work`), Maven (`settings.xml`, profiles, reactor deduplication, and `jdtls` project sync), Gradle, Cargo, Node, and Python — featuring dependency graphs, outdated checks, `govulncheck` auditing, manifest dirty sync banners, `Skip Tests` toggles, `deps_list`/`deps_sync`/`deps_vulncheck` MCP tools, Maven/Gradle/Java run configuration detection, and debounced Toolchain Settings overrides.
  - Added a pinned collapsible **`External Libraries`** drawer in the Files sidebar for browsing Go SDK / `GOMODCACHE`, Maven/Gradle JAR archives (`zip://`/`jar://` ZipFS + `javap` `.class` skeleton inspection), Cargo, `node_modules`, and Python virtualenvs with full **read-only protection** across editor, find/replace, codegen, rename, and AI edit flows.
- **Pure-Go AST Syntax Highlighter & Editor/Diff Fixes**:
  - Built a pure-Go `go/parser` AST syntax highlighter (custom types, constants, struct fields, generic calls, composite conversions, lexical scope shadowing, and non-blocking async parsing for large files) and wired it alongside stateful multi-line lexing into both the main editor and all **7 secondary code views** (split/unified/inline Git Diff, 3-way Merge Resolver, Hierarchy preview, Breakpoints preview, and Minimap).
  - Fixed Editable Diff hunk revert not immediately refreshing the Git changes sidebar, and fixed Sticky Scroll occasionally duplicating an already-visible top scope header.

## v0.6.14 (2026-12-11)

- fix(macos): open documents selected in Finder (#2 by @MingLiu0923)
- fix(macos): handle Finder folders, minimized windows and restored carets (7640174)
- test(dap): synchronize lifecycle checks with the actual Go build (37b5329)
- fix(windows): recognize stale sockets and verify worktree history by identity (a706dc0)
- fix(macos): open Finder documents in the owning workspace (0845653)

## v0.6.13 (2026-12-11)

### 中文

- **AI 工作区定时任务与对话式创建（PR #1）**：
  - AI 侧栏新增「定时任务」面板，支持按一次、每日、每周（本地时区）定时调度工作区任务，可独立配置后端、模型、推理强度、快速模式与执行方式（问答 / 规划 / 执行），并支持在聊天中直接描述计划生成可调整的任务草稿，确认后进入本地调度。
  - 支持在**当前工作区**或**独立 Git Worktree** 中执行定时任务：独立工作树每次从目标仓库 `HEAD` 创建 detached worktree（兼容多根工作区选择仓库根目录），与当前未提交改动彻底隔离，任务结束后保留工作树并支持在执行历史中一键复制路径。
  - 内置跨窗口/跨进程调度锁与中断恢复机制：项目窗口打开时自动随项目运行、关闭后暂停，重新打开时对过期任务最多补跑一次，并将被进程退出打断的历史运行自动标记为「已中断」。
- **任务级细粒度执行权限与安全隔离**：
  - 每个定时任务独立保存执行权限（**只读** / **需审批** / **自动执行**）并兼容旧版存储自动迁移；原生后端运行时强制校验权限边界，支持任务作用域 MCP 权限隔离与运行中审批卡交互。
- **从 Claude Code 与 Codex 导入定时任务及历史保留策略**：
  - 支持从 Claude Code Desktop 与 Codex（自动读取自动化 TOML 与本机只读 SQLite 历史）按来源与导入状态筛选导入定时任务及运行记录，自动去重并识别可复用的 cron / 固定时刻计划规则，分别标记任务来源与执行来源。
  - 新增工作区级**历史保留期限**设置（默认全部保留，可选 7 / 30 / 90 / 365 天按结束时间清理索引，不删除外部原始数据与 Git worktree）。
- **发版与 CI 流程优化**：
  - 将 PR 自动发版工作流调整为基于 `main` 分支 `push` 触发并采用三级合并 PR 查找，同时将 Release 预检测试升级为动态发现全部非 UI 包并分别执行 `-race` 与非 `-race` 双重校验。

### English

- **AI Workspace Scheduled Tasks & Chat-Driven Task Creation (PR #1)**:
  - Added a **Scheduled Tasks** manager in the AI sidebar supporting one-time, daily, and weekly (local timezone) workspace schedules with per-task backend, model, reasoning effort, fast mode, and mode (Ask / Plan / Execute) settings, plus natural-language task proposals directly in chat with editable settings before confirmation.
  - Supports running scheduled tasks in either the **current workspace** or an **isolated Git worktree** (creating a detached worktree from the selected repository's `HEAD`, supporting multi-root repo selection, isolating uncommitted changes, and preserving the checkout path for one-click copy in run history).
  - Includes cross-window/cross-process scheduling locks, crash-interruption recovery (marking interrupted runs on reopen), and bounded catch-up execution (at most once per missed schedule when a project reopens).
- **Per-Task Execution Permissions & Scoped MCP Isolation**:
  - Added explicit per-task permission levels (**Read-Only** / **Require Approval** / **Auto-Execute**) with automatic migration from legacy settings, strict runtime enforcement across backends, task-scoped MCP permission isolation, and interactive approval cards for active runs.
- **Claude Code & Codex Schedule Import + Opt-In Run History Retention**:
  - Supports importing scheduled tasks and run histories from Claude Code Desktop and Codex (via read-only local SQLite and automation TOML parsing) with source/status filters, deduplication, reusable cron/fixed-time schedule parsing, and separate task-origin vs. execution-origin badges.
  - Added opt-in per-workspace **Run History Retention** (`All`, `7`, `30`, `90`, or `365` days) pruning only local history index entries while preserving external data and Git worktrees.
- **Release & CI Pipeline Improvements**:
  - Updated the PR auto-release workflow to trigger on `main` pushes with 3-tier merged-PR resolution, and upgraded `release.yml` pre-release verification to dynamically discover all non-UI packages for both `-race` and non-`-race` test passes.

## v0.6.12 (2026-12-10)

### 中文

- **全局固定本地 MCP 网关与多项目自动路由（对标 IDEA MCP）**：
  - Gode 启动时在本地固定端口（默认 `127.0.0.1:64345`，支持配置与端口冲突自动顺延）同时提供 **Streamable HTTP (`/mcp`)** 与 **兼容 SSE (`/sse`)** 双协议入口；外部客户端全局只需注册一次，跨所有已打开项目窗口通用。
  - 新增 `workspace_windows` 与 `workspace_select` 工具，并支持全工具动态路由：绝对路径自动命中对应项目窗口、未指定时自动跟随当前聚焦窗口，相对路径与文件名筛选保持在当前会话窗口内绝不误路由。
  - `/health` 与 MCP 端点内置本地 `Host` 校验防止 DNS Rebinding 攻击，并新增状态栏常驻 `● MCP :64345` 快捷入口。
- **Claude Code / Codex / Cursor / Antigravity 四端无损一键接入**：
  - 底部 MCP 控制中心与「设置 → AI 与 MCP」实时检测四端接入状态（`已接入` / `旧配置` / `未接入`），支持一键接入、更新与移除，无损保留 `~/.claude.json`、`~/.codex/config.toml`（含注释与兄弟服务）、`~/.cursor/mcp.json` 与 `~/.gemini/config/mcp_config.json` 原有配置。
- **内外 AI 调用统一网关、权限真正隔离与 `Deny` 策略修复**：
  - 内置 Claude Code / ACP 侧栏通过进程内存令牌直连本地 HTTP MCP 网关，免去每轮对话冷启动 `gode --mcp` 子进程，权限彻底独立于外部 `MCPMode`；OpenAI / Ollama 直连工具同步写入统一 MCP 审计日志，支持按 `全部 / 外部 / 内置` 筛选查看来源标签。
  - 修复历史 `MCPMode = "Deny"` 时外部请求未立即拒绝而阻塞等待 120 秒的问题，并在多窗口间实时同步外部 MCP 权限策略。

### English

- **Global Fixed-Port Local MCP Gateway & Multi-Project Auto-Routing (IDEA-Style)**:
  - Gode now serves a unified localhost MCP gateway (default `127.0.0.1:64345`, configurable with automatic port fallback) exposing both **Streamable HTTP (`/mcp`)** and **legacy SSE (`/sse`)** so external clients register once globally and work across every open project window.
  - Added `workspace_windows` and `workspace_select` tools alongside automatic routing: absolute file paths auto-route to the matching open window while relative paths and pattern filters stay safely on the session's pinned or focused window.
  - Added localhost `Host` header DNS-rebinding protection on `/health` (matching `/mcp` and `/sse`) and a quiet live `● MCP :64345` status bar indicator.
- **One-Click Lossless Setup for Claude Code, Codex, Cursor & Antigravity**:
  - Upgraded the MCP Control Center and **Settings → AI & MCP** to live-detect registration status (`Connected` / `Legacy` / `Not Configured`) and install, upgrade, or remove Gode MCP cleanly across `~/.claude.json`, `~/.codex/config.toml` (preserving comments and sibling servers), `~/.cursor/mcp.json`, and `~/.gemini/config/mcp_config.json` (+ legacy `~/.gemini/antigravity/mcp_config.json`).
- **Unified Internal + External MCP Architecture, Permission Isolation & `Deny` Policy Fix**:
  - Built-in Claude Code and ACP sidebar backends now connect directly to the live HTTP MCP gateway with an in-memory per-process internal token (eliminating per-turn `gode --mcp` subprocess cold starts and external `MCPMode` interference); direct OpenAI/Ollama tool calls also log to the unified MCP activity stream with `All / External / Built-in` source filtering.
  - Fixed external `MCPMode = "Deny"` previously blocking for 120s instead of rejecting immediately, and synchronized `MCPMode` updates across all open workspace windows.

## v0.6.11 (2026-12-10)

### 中文

- **调试器变量完整值查看器与未截断复制**：
  - 捕获 DAP 变量的 `evaluateName` 并新增 `clipboard` 求值上下文（`EvaluateClipboard` / `DebugEvaluateFull`），查看或复制被 Delve 截断（如 `...+128 more`）的长字符串/结构体字段时自动拉取完整未截断内容。
  - 新增可滚动、可选中的「变量完整值查看」弹窗，支持 **原始值 / 纯文本反转义 / JSON 自动格式化** 切换、自动换行开关、字符/字节统计以及一键复制；变量树新增悬停操作图标（查看完整值 / 复制值）、右键菜单（复制纯文本值 / 复制表达式 / 复制 `Name = Value`），并将变量展开嵌套深度上限提升至 10 层。
- **修复调试快速重启端口冲突与控制台清空滚动异常**：
  - 在 `Engine.DebugLaunch` / `DebugControl` / `DebugClear` 中等待前一次调试会话与 Delve 进程彻底关闭并释放监听端口后再启动新会话，解决快速重跑调试时的端口占用冲突。
  - 修复点击调试控制台「清空」后遗留旧 `MaxY` 滚动偏移导致新日志不可见的问题，清空后新输出立即可见并保持自动跟随底部（Follow）。
- **关于与更新页原生 Markdown 渲染与双语切换**：
  - 「设置 → 关于 Gode 与更新」中的**发布说明 (Release Notes)**与内置**更新日志 (`CHANGELOG.md`)**升级为 MyGo 原生 `markdown.View` 渲染，移除 18/24 行硬截断。
  - 自动按当前界面语言优先展示中文或英文，支持一键切换 `中文` / `English` / `全部`，并提供历史版本一键展开/收起。

### English

- **Debugger Full Variable Value Inspector & Untruncated Clipboard Copy**:
  - Preserved DAP `evaluateName` on variables and added `EvaluateClipboard` / `DebugEvaluateFull` (`context: "clipboard"`) so inspecting or copying Delve-truncated previews (e.g. `...+128 more`) fetches the full untruncated value automatically.
  - Added a scrollable, selectable **Variable Value Inspector** modal with **Raw / Unquoted Text / Pretty-Printed JSON** modes, soft-wrap toggle, character/byte counts, and 1-click copy; added row hover actions (`View Full Value` / `Copy Value`), context-menu copy helpers (`Copy Unquoted Text`, `Copy Expression`, `Copy Name = Value`), and raised nested variable tree expansion depth from 4 to 10.
- **Fix Rapid Debug Rerun Port Conflicts & Console Clear Scroll Glitch**:
  - Synchronized `Engine.DebugLaunch`, `DebugControl`, and `DebugClear` to wait for any prior Delve process teardown to finish releasing listening ports before launching the next debug session.
  - Fixed Debug Console **Clear** retaining stale `MaxY` scroll state so newly arriving logs appear immediately at the top with Follow preserved.
- **Native Markdown Release Notes & Bilingual Changelog in Settings → About**:
  - Upgraded both **Release Notes** and embedded **`CHANGELOG.md`** in **Settings → About** to render with MyGo's native `markdown.View`, removing raw Markdown syntax and fixed line truncation.
  - Automatically displays Chinese or English matching the active UI locale with a `中文` / `English` / `All` toggle and collapsible full release history.

## v0.6.10 (2026-12-10)

### 中文

- **修复应用内更新重启卡死与退出死锁**：
  - macOS 自动更新改为下载校验后暂存至同目录隐藏目录，由独立会话的 post-exit helper 在旧进程退出后再原子替换 `.app` 包（失败自动回滚）并通过 `open` 无 `-n` 参数平滑拉起，不再破坏运行中的 `.app` 与 TCC 权限；同时为更新下载增加 HTTP 响应头超时与 60 秒断流检测。
  - 为 `gopls`、`dlv` 与登录 Shell 环境变量探测启用独立进程组隔离（`Setpgid`）、`WaitDelay` 与限时退出回收，彻底解决子孙进程持有 `stderr`/`stdout` 导致关闭或启动无限阻塞的问题。
  - 将「立即重启」改为离帧去重执行：冻结多窗口快照并保存全部窗口会话，保留完整多窗口恢复并走优雅 `Quit`（附带 4 秒兜底看门狗）；将窗口关闭时的终端、AI 后端与引擎销毁移出 AppKit 主线程并做 2.5 秒并行限时收尾；后台恢复窗口改用 `ShowInactive()` 避免抢焦点。
- **活跃调试期间自动推迟后台 `gopls` 休眠**：当窗口存在活跃 Debug 会话（`starting` / `running` / `paused`）时，自动推迟失焦窗口的 `gopls` 休眠，保证后台联调切回断点零延迟；待调试结束后再重新按失焦时长正常计时释放内存。
- **IDEA 风格调试面板与虚拟化 ANSI 控制台**：重构底部调试面板，支持 Debugger / Console 子标签页、分屏视图与高性能虚拟化 ANSI 彩色输出控制台。

### English

- **Fix In-App Update Restart Hang & Shutdown Deadlocks**:
  - Switched macOS self-updates to stage the verified `.app` bundle beside the running app without touching the live bundle; a detached post-exit helper waits for the current PID to exit, atomically swaps the bundle (with rollback on failure), cleans up staging files, and relaunches cleanly via `open` (without `-n`), alongside HTTP response-header and 60s stalled-download timeouts.
  - Isolated `gopls`, `dlv`, and login-shell env probe subprocesses in their own process groups (`Setpgid`) with `WaitDelay` and bounded teardown waits, preventing `cmd.Wait()` deadlocks when grandchild processes inherit `stderr`/`stdout`.
  - Moved `relaunchAfterUpdate` off the UI render frame with deduplication, full multi-window session saving & restore preservation, graceful `mygo.App.Quit()` with a 4s failsafe watchdog, non-blocking off-main-thread window teardown (parallel bounded 2.5s `cleanupAll`), and `ShowInactive()` on restored background windows to prevent focus stealing.
- **Defer Background `gopls` Auto-Hibernation While Debugging**: Automatically defers unfocused-window `gopls` auto-hibernation whenever that window has an active debug session (`starting` / `running` / `paused`), resuming a fresh idle countdown once debugging ends.
- **IDEA-Style Debugger/Console Sub-Tabs, Split View & Virtualized ANSI Console**: Upgraded the bottom Debug panel with Debugger/Console sub-tabs, side-by-side split view, and a virtualized ANSI color console.

## v0.6.9 (2026-12-10)

- **Multi-Window Project Session Restore**: Persists all open project windows in focus order (`sessions/open_windows.json`) and automatically restores every open project window & its tabs on relaunch from Finder / Dock / Spotlight, protecting the full multi-window snapshot across `⌘Q` / `SIGTERM` shutdowns while still shrinking when individual windows are closed manually.
- **Lazy `gopls` Startup & Auto-Hibernation for Restored Background Windows**: Restored secondary windows start unfocused (`winFocused = false`) with deferred LSP startup (showing `· 已休眠` at 0 MB in the status bar and waking `gopls` on demand the moment you focus that window or click the status bar), and skip duplicate startup update checks.
- **Ephemeral CLI Session Protection & Window Deduplication**: Prevents temporary CLI launches (`gode --diff`, `gode <path>`, or `cd <dir> && gode` when a session is already saved) from overwriting `open_windows.json`, and focuses already-open project windows instead of spawning duplicate windows or redundant `gopls` instances.

## v0.6.8 (2026-12-10)

- **Per-Window Isolated `gopls` Architecture**: Switched each workspace window to run its own isolated stdio `gopls` instance by default (leveraging `gopls`'s shared on-disk filecache while preserving opt-in `-remote=auto` via `GODE_ENABLE_GOPLS_REMOTE=1`), giving true single-window `GOMEMLIMIT` / restart isolation and eliminating cross-window GC contention on large multi-project setups.
- **Accurate Per-Window PID Tree RSS Tracking**: Replaced host-wide `gopls` memory aggregation with exact process-tree PID sampling (`QueryProcessTreeMemory` on Unix `ps` and Windows `tasklist`), surfacing both **this window's `gopls` RSS** and **total multi-window RSS** in the status bar while ignoring unrelated editors' `gopls` processes.
- **Background Window Auto-Hibernation & One-Click Wake/Hibernate**: Added configurable unfocused-window `gopls` auto-hibernation (`gopls_bg_hibernate_sec`, default 5 minutes, adjustable in **Settings → LSP**), instant status-bar right-click **Hibernate / Wake** controls (plus left-click wake when hibernated), automatic wake on window focus, and expanded Scoped Workspace modal controls.

## v0.6.7 (2026-12-10)

- **IDEA-Style Favorite Branches**: Added persistent per-repository favorite/starred branches (shared across linked Worktrees, with separate local/remote tracking and automatic sync on branch rename/delete), featuring clickable left-gutter star icons (`★` / hover `☆`), a collapsible top **`★ 收藏分支` / `★ 收藏`** quick-access group, Current → Favorites → Recent/Name priority sorting across Branch Picker and Git Log Branch Tree, collapsed folder favorite badges, and context-menu / Action Pane star toggles.
- **3-Way Merge Conflict Resolver Crash Fixes**: Eliminated Go runtime slice-bounds panics and build/paint races in the 3-way conflict resolver by moving inline-edit line insertions (`Shift+Enter`) and empty-line deletions (`Backspace`) out of `h.ResultLines` iteration, binding `ui.TextInput` to a stable line-indexed buffer, capturing immutable Bezier ribbon and overview-bar paint snapshots, recomputing layout immediately after `⌘Z`/`⇧⌘Z` shortcuts, and guarding rapid file switches with sequence checks.
- **`.git/index.lock` Concurrency Fix & Refresh Coalescing**: Set `GIT_OPTIONAL_LOCKS=0` / `--no-optional-locks` on read-only Git queries, serialized per-repo index-mutating Git commands with bounded transient-lock retry and graceful `os.Interrupt` cancellation, and coalesced overlapping UI Git refreshes so Stage 1 status/numstat is never killed mid-flight.
- **`gopls` Memory Optimization & 1-Click Managed LSP Installer**: Added configurable `gopls` soft memory profiles (`768M` / `1G` / `2G` / Unlimited), live `gopls` RSS monitoring in the status bar with one-click restart, per-workspace **Scoped Workspace** directory filtering, cold-tab LSP hibernation (keeping dirty/pinned/MRU tabs hot), deferred background session LSP open, short-TTL lightweight build-tag views (`wireinject`), and a Gode-managed directory with 1-click LSP installation.
- **Global Workspace File Undo/Redo (`⌘Z` / `⇧⌘Z`), Directory Tree Grouping & Polish**: Added global `⌘Z` / `⇧⌘Z` (and `Ctrl+Z` / `Ctrl+Shift+Z` / `Ctrl+Y` on Linux & Windows) undo/redo for accidental Explorer folder/file moves, renames, pastes, duplicates, and creations with inline Undo/Redo toasts, File Tree clipboard (`⌘C`/`⌘X`/`⌘V`/`⌘D`), `⇧⌘S` Save All, `⌥⇧⌘T` Reopen Closed Tab, resizable Usages split sash, IDEA-style compacted directory tree grouping in both Git Changes and Find Usages, restored smooth bottom-drawer slide transitions, and fixed Linux/Windows CI test git identity portability.

## v0.6.6 (2026-12-09)

- **IDEA & Lazygit-Grade Git Suite**: Added Git Log per-commit merge status indicators (merged into `HEAD`, unmerged, cherry-picked `=`, incoming/outgoing), branch compare mode, Pull strategy dialog (`Merge` / `Rebase` / `Fast-Forward Only`) with divergent-branch guidance, IDEA-style 2-pane **Push Commits Preview** (left outgoing commit list with `↑↓` navigation & double-click commit diff; right changed-files pane with single-click select, double-click / `⌘D` file diff, right-click menu, `--tags` / `--force-with-lease` / `-u` flags, `Enter` push, and live `⌘R` / auto-refresh), named Stash creation & branch-from-stash, Reflog viewer, commit Reword, force-delete prompt for unmerged branches, zero-jump anchored Branch Picker with full arrow-key navigation, reusable preview Diff tabs with `◀ i/N ▶` file stepper & Pin, and mutual-exclusion bottom dock tabs across Terminal and Git Log.
- **Full Git Worktree Lifecycle**: Added Worktree creation from new or existing branches, lock/unlock/move/remove/prune dialogs, prunable/locked/branch-checkout badges, and left-click default opening in an independent new workspace window.
- **3-Way Merge Editor Shortcuts & Inline Editing**: Added native modal focus capture and keyboard shortcuts inside the 3-Way Merge conflict resolver—`⌘Z` undo, `⇧⌘Z`/`⌘Y` 50-step redo, `⌘C` copy block, `F7`/`⇧F7`/`⌥↓`/`⌥↑` conflict navigation, `⌥→`/`⌥←`/`⌥⌫` accept/ignore, `⌥⌘R` Magic Wand, `⌘↵`/`⌘S` apply, inline line editing with two-stage `Esc`, and widened 46px line-number gutters.
- **Concurrent Git Engine & Instant Branch/Workspace Refresh**: Parallelized `Status`, `NumStat`, `Branches`, `PushPreview`, `CompareBranchCommits`, and `annotateCommitStatus` (raising `rev-list` cap to `20000` with DAG parent/child propagation and bounded worker pools to eliminate multi-second stalls on large repos); rebuilt UI Git refresh into cancellable progressive multi-stage updates with 150ms watcher debouncing, window-focus sync, async file walks, instant stale-state clearing on project switch, and fixed branch-tree cache invalidation so `↓N`/`↑N` badges disappear immediately after updating branches (while updating remote-tracking refs in the same fetch).
- **Reliability & Security Hardening**: Hardened workspace/search/refactor path guards, AI/LSP/update checks, and unified bottom terminal/tool drawer tabs for a cleaner vertical layout.

## v0.6.5 (2026-12-09)

- **IDEA-Style Live-Editable Diff Viewer**: Upgraded working-tree single-file Diff tabs (including untracked/new files) to MyGo's native live-editable `editor.DiffView` backed directly by the shared document buffer, supporting real-time editing on the right pane with live diff highlights & stats, per-hunk `↩ 还原` revert, `⌘S` save (plus auto-save before staging), native `⌘Z`/`⇧⌘Z` editor undo/redo, dirty indicator on diff tab pills, and one-click switching to `逐行勾选` / `Blame` Patch mode.
- **Historical Commit File Diff & Full Commit Diff**: Added single-file and multi-file read-only historical commit diff tabs in Git Log (supporting root commits, merge commits, `-M -z` renames, deleted/binary files, and ref-aware unchanged-line expansion), triggered by clicking any changed file, using the **「查看全部差异」** header button, or via commit/file context menus.
- **Checkout-MRU & Natural Branch Sorting**: Parsed Git `HEAD` reflog checkout order so switching to any branch (including `/`-prefixed branches) immediately floats it and its folder group to the very top with recent switch history preserved; unified folder/leaf ordering with a persistent **「最近切换 / 名称 A-Z」** toggle in both the Branch Picker and Git Log branch tree.
- **macOS 26 Titlebar Fix & Native Appearance Sync**: Switched workspace windows from `TitleBarHiddenInset` to `TitleBarHidden` with explicit `TrafficLightPosition` (`{14, 19}`) and synced `mygo.Theme.SetSource` & window `BackgroundColor`, eliminating the oversized solid white native `NSToolbar` strip on macOS 26.

## v0.6.4 (2026-12-08)

- **Unified Caret/Mouse-Anchored Usages & Implementations Floating Picker**: Replaced the bottom-docked implementations list with the unified floating picker style used by Find Usages (distinguishing `N 个接口实现` vs `N 个父级接口`), anchored keyboard triggers (`⌘B` / `⌥⌘B` / `⌥F7` / Command Palette, including split editors) to the editor caret and mouse triggers (`⌘+Click` / context menus) to the cursor with 4-edge viewport anti-clipping and flip-above placement, and added instant auto-focused keyword filtering alongside `Tab` / `Shift+Tab` category pill cycling.
- **Live AI Context Window Usage & Detail Popover**: Improved real-time context window usage tracking across Claude CLI and imported sessions, adding a detailed context breakdown popover in the AI sidebar.
- **Automatic Go Build Tags (`wireinject`) & Logs Panel**: Automatically detects `//go:build` and `// +build` constraints (such as `wireinject`) for seamless `gopls` navigation in build-tagged Go files, and adds a bottom Logs panel with status bar access.

## v0.6.3 (2026-12-08)

- **AI Composer `Enter` to Send & `Shift+Enter` for Newline**: Switched the AI Agent sidebar composer to native `TextArea.OnTextKey` handling so `Enter` sends messages immediately (and executes highlighted `/` slash commands) while `Shift+Enter` (`⇧↵`) inserts newlines, keeping `⌘↵` compatibility, `Tab` ghost-suggestion fill / slash completion, and `⇧Tab` Plan Mode toggle.

## v0.6.2 (2026-12-08)

- **Next-Turn Prompt Suggestions & Live Claude Model Version Probing**: Added native `--prompt-suggestions` streaming for Claude Code alongside IDE context-aware follow-up suggestions (Plan-to-Agent implementation, failing tests, LSP errors, pending AI reviews, paused Delve stack, Git diff) with empty-composer `Tab` ghost fill and clickable follow-up chips; added background Claude CLI `stream-json` `initialize` capability probing to display exact live model versions (e.g. `claude-opus-5-5`, per-model efforts, Fast Mode support) in the model picker and Settings.
- **Multimodal Image & Screenshot Input**: Added clipboard screenshot paste (`⌘V` / image button), `@` context picker image attachments, and Finder image drag-and-drop (PNG/JPEG/GIF/WebP, 10 MB cap), natively encoded across Claude CLI (`stream-json` base64 image blocks), ACP agents (`image` content blocks), and OpenAI-compatible Vision APIs (`image_url` data URIs).
- **Editor Inline AI Edit (`⌥⌘K`) & Opt-In FIM Ghost Code Completion**: Added floating inline AI edit bar (`⌥⌘K` on macOS, `Ctrl+Alt+K` / `Ctrl+K` on Linux & Windows, plus editor context menu & Command Palette) with quick presets and Pre-Turn Checkpoint protection routing edits directly into inline per-hunk `✓ / ✕` review; added opt-in debounced Fill-In-the-Middle ghost completion rendered via native trailing editor inlays (`Tab` accept / `Esc` dismiss) configurable in **Settings → AI & MCP**.
- **Structured Plan Steps, Interactive `AskUserQuestion` Card & Context Window Meter**: Added a collapsible Plan Steps progress bar parsing Claude `TodoWrite`/`update_steps`, ACP `plan`, and direct-API `update_plan` updates, a pinned interactive question card (`ask_user_question`) with option buttons and free-text replies, and a real-time context window usage meter highlighting ≥ 75% with a one-click `/compact` action.
- **Git Sidebar AI Commit Message & Project Rules Auto-Loading**: Added one-click **「✨ AI 生成」** Conventional Commit generation in the Git sidebar commit composer (analyzing staged or working-tree/untracked diffs) and automatic deduplicated workspace project rules loading (`AGENTS.md`, `CLAUDE.md`, `.cursorrules`, `.github/copilot-instructions.md`) for direct LLM API backends with a status badge in Settings.

## v0.6.1 (2026-12-08)

- **Large-Project LSP Navigation Reliability & Progress Feedback**: Removed forced `GOGC=50` and raised default `GOMEMLIMIT` from `300MiB` to `2GiB` on `gopls` to eliminate GC thrashing during initial workspace loading, widened LSP startup/navigation/refactor timeouts (`60s` start, `45s` jump/implementations/usages/rename, `30s` peek), added LSP `$/cancelRequest` + latest-wins navigation cancellation (`navSeq`/`navCancel`), wired `$/progress` work-done tracking into the status bar spinner & tooltip, bounded `vendor/` checks with context timeouts, and replaced raw `context deadline exceeded` errors with localized indexing feedback.
- **Virtualized Multi-File & Single-File Diff Rendering**: Added pixel-exact file-, hunk-, and line-level viewport virtualization across both Split (with pinned gutters & horizontal scroll) and Inline Diff views (including All Changes, Stash, and expanded unchanged lines), raised the syntax-token cache cap from `2048` to `8192`, switched Diff Blame lookup to O(1) index/binary search, coalesced dense overview-bar ticks, eliminated redundant `Join`+`Split` copying in multi-file diff parsing, and added stale-load guarding with wider timeouts for large working trees.

## v0.6.0 (2026-12-08)

- **Native AI Agent Sidebar, Pre-Turn Checkpoints & Inline Hunk Review**: Added a right-docked native AI Agent Island (`⌘I` / `Ctrl+I`, `⇧⌘L` send selection, Tests & gopls Quick Fix AI Fix) with per-turn Engine checkpoints (`↺ 回到此处`, preserving unsaved user edits), inline editor per-hunk `✓ 接受 / ✕ 撤销` controls, collapsible Review Tray, Sticky Approval Card (`review` / `auto` / `bypass` / `dontAsk`), `/` slash command palette (built-in + `.claude/commands/*.md` + `.agents/skills/*/SKILL.md` + live CLI/ACP commands), `@` IDE context chips (files, selection, LSP diagnostics, failing tests, Git diff, Delve paused stack/locals), full reasoning effort controls (`minimal`–`ultra`/`max`), ⚡ Fast Mode, and orthogonal Plan Mode (`⇧Tab`).
- **Unified Local Coding CLI & ACP Auto-Discovery + Direct LLM APIs**: Auto-discovers installed local CLIs in one unified list across Settings and the backend switcher—native **Claude Code** (with live editor buffer MCP routing) alongside **ACP (Agent Client Protocol)** stdio agents including **Antigravity (`agy`)**, **Codex (`codex-acp`)**, **Cursor Agent**, **OpenCode**, **Gemini CLI**, **Goose**, **Kimi**, **Qwen**, **Kiro**, **Copilot**, and custom `*-acp` binaries—with automatic background connection probing, dynamic model/effort/Fast-Mode discovery, interactive `session/request_permission` approval routing, and direct OpenAI-compatible/Ollama API presets backed by macOS Keychain or `$ENV_VAR`.
- **Project-Scoped Local History Import & Seamless Continuation**: Added `/import` and Conversation List import modal to scan and import local **Claude Code** (`~/.claude/projects/*/*.jsonl`) and **Codex** (`~/.codex/sessions/`) conversations by current project (including multi-root workspaces and Git worktrees) or grouped across all local projects, with idempotent deduplication and native continuation (`claude --resume` / `codex-acp session/load`).
- **Multi-Root Workspace & Multi-Root MCP/IPC**: Added mounting multiple project folders in one window with virtual root paths across Explorer, Search, LSP, Go Test/Build/Vet, Git, and the 38-tool MCP/IPC bridge, persisting extra roots per workspace session.
- **IDEA-Style Git Branch Picker, 3-Way Merge, Diff & Refactoring Upgrades**: Upgraded the Git Branch Picker, 3-way merge conflict resolver, split/unified Diff view, Git sidebar/log, Find Usages, and Refactor dialogs with richer branch operations, checkout/merge helpers, and cross-platform CI test portability.

## v0.5.1 (2026-12-08)

- **Cross-Platform Keymap & Shortcut Hints**: Resolved all remaining Linux/Windows Ctrl/Cmd shortcut collisions across IDEA, Winc, and VS Code presets (preserving native PC editing keys, moving bookmarks through the keymap, and updating multi-cursor occurrence bindings), added `Ctrl+`/`Alt+`/`Shift+` stroke parsing, and rendered all tooltips, context menus, command palette entries, and **Settings → Keymap** in platform-aware notation.
- **Delve Debugger & Run Configuration Reliability**: Kept debug state `"starting"` until the debuggee runs, applied breakpoints edited during compilation, detached cleanly instead of killing processes on attach-session stop, killed `dlv`'s entire process group and isolated build artifacts in per-session temp directories, prevented stopped sessions from resurrecting as `"paused"`, preserved selection in the Breakpoints dialog, ensured `"New run configuration"` always creates a new entry, and preserved `-mod=readonly` when custom `BuildFlags` are set.
- **Document Preview Hardening & macOS PDF Stability**: Added cached `PDFDocument` and serialized latest-request-wins `PDFRenderer`, switched macOS CoreGraphics PDF backing to `CFData` with GC cleanup (fixing `runtime.Pinner` leaks/panics), bounded untrusted `.xlsx`/`.docx`/`.jsonl` parsing against zip bombs and runaway allocations, escaped DOCX Markdown text while providing unescaped plain text for search/copy, and hardened UI document previews against hostile files.
- **Git Diff Undo Safety, Workspace Guards & CLI Fast-Path**: Made Git path matching literal across stage/unstage/discard/merge/log, ensured diff undo snapshots are mode- and symlink-safe and never clobber unsaved or subsequent buffer edits, rejected workspace file operations that escape the root through symlinks, ignored stale LSP callbacks after idle reap/restart, protected unsaved tabs and filter container folders during Explorer bulk delete, and skipped login-shell env hydration for `--version`, `--help`, and `--install-cli`.

## v0.5.0 (2026-12-07)

- **File Tree Keyboard Multi-Selection, Navigation & Batch Delete**: Added full Explorer multi-selection (`⌘+Click` / `Ctrl+Click` toggle, `⇧+Click` range select, `⇧+↑/↓` keyboard range select, `⌘A` select all, `Esc` clear), arrow-key folder expand/collapse and parent/child traversal (`←`/`→`/`↑`/`↓`/`Enter`), batch deletion via `⌘⌫`/`Delete`, selection action bar, or right-click multi-select context menu with confirmation dialog, ancestor deduplication, automatic closing of affected open/split tabs, and multi-item drag-and-drop moves.
- **Native Office, PDF, JSONL & Markdown Previews**: Added pure-Go multi-sheet Excel (`.xlsx`/`.xlsm`) viewer with search, sorting and copy-as-CSV, Word (`.docx`) reader, HiDPI CoreGraphics PDF viewer on macOS (with metadata fallback elsewhere), JSONL/NDJSON table viewer, expanded OS file associations, and clipped Markdown/TOC layout so long documents never overlap headers or tabs.
- **Delve Debugger Overhaul & View All Breakpoints (`⇧⌘F8`)**: Captured `dlv` stderr and compiler build errors into the Debug console, added cancellable launches, automatic `-mod=readonly` fallback for inconsistent `vendor/`, `cmd/*` main-package discovery, synchronized step/pause/continue state handling (eliminating stale `"debuggee is running"` errors), non-intrusive Debug panel auto-focus, and a GoLand-style **View All Breakpoints** modal (`⇧⌘F8`) with condition editing and bulk clear.
- **Git Diff Lossless Undo/Redo, Code Navigation Map & Run Config Ergonomics**: Added `⌘Z`/`⇧⌘Z` undo/redo for stage/revert actions in the Diff view (restoring working-tree and Git index state even when the diff becomes empty), upgraded the docked Code Navigation Map (`代码导航地图`) with Go method landmarks and top-right toggle, surfaced quick Edit/New actions at the top of the run configuration picker, made Run (`⌃R`) and Debug (`⌃D`) act on the configuration selected in that picker, added Markdown default-mode (Preview / Split / Source) and centered reading-width settings, enabled the Minimap by default for new installs, fixed overflowing tab-bar close bounce, moved Explorer refreshes off the UI thread, and hardened MCP workspace path guards & version reporting.

## v0.4.0 (2026-12-07)

- **Winc Visual Overhaul & Crisp 2x Retina Vector Icons**: Upgraded all UI icons to pixel-snapped 24×24 vector SVGs (`ui.Icon`), refined the Winc-style file tree (borderless colored file monograms, continuous 1px indent guides, circular project avatar), widened the bottom status bar to 36px with generous typography, added auto-scrolling tab strip with overflow buttons, dual bottom panels (Terminal + full-width Git Log), syntax-highlighted Diff view, GPU Minimap, Liquid Glass settings with 16 built-in themes + VS Code theme importer, and native Markdown/SVG/Image previews.
- **Auto-Save & Dedicated Formatting Settings**: Added configurable Auto-Save modes (`Off`, `After Delay` 0.5s–3s, `On Focus Change` across tab switches & window blur), Format-on-Auto-Save with silent syntax-error guard, and a dedicated **Settings → Formatting** page for per-language formatter selection (`gopls` / `gofmt` / `goimports` / `gofumpt` / `Prettier` / `Biome` / `Ruff` / `Black` / `rustfmt` / `google-java-format` + custom stdin/stdout CLI commands) and `.editorconfig` support.
- **74-Action JetBrains IDEA / GoLand macOS Keymap**: Complete GoLand/IDEA macOS shortcut parity (`⌥⌘←/→` Back/Forward, `⌘D` Duplicate, `⌘⌫` Delete Line, `⌥↑/↓` Extend/Shrink Selection, `⌥⇧↑/↓` Move Line, `⇧Enter` New Line Below, `⌘/` Comment, `⇧⌘U` Toggle Case, `⌘K` Git Commit, `⌘L` Go to Line, `⌘E` Recent Files, `⌘R` Replace, `⇧⌘T` Switch Test, `⇧⌘⌫` Last Edit, `⌃↑/↓` Method Jump, `⇧⌘F12` Hide Tool Windows) overriding default editor bindings cleanly.
- **Multi-Language LSP, Shared `gopls` Daemon & macOS GUI Env Hydration**: Added multi-language LSP routing (Go, TypeScript/JS, Python, Rust, Java + custom servers), lazy on-demand LSP startup with 2-minute idle auto-reap, shared `gopls -remote=auto` daemon + `directoryFilters` + runtime memory limits (`GOGC=50`/`GOMEMLIMIT`), wait-for-ready definition navigation, and automatic interactive login-shell environment hydration (`PATH`/`GOROOT`/`GOPATH`/`GOPRIVATE`/`GOPROXY`) when launching `gode.app` from macOS Finder/Dock.
- **Git Engine & CLI / OS Integration**: Fixed 3-way merge, added multi-lane Git commit graph and line-level diff staging/discard, native filesystem watcher, `.gitignore`-aware search, atomic Hot Exit config, macOS multi-window support, `gode://` URL scheme, `--diff`, `--install-cli`, and file associations.

## v0.3.0 (2026-12-06)

- Initial public release of **Gode**, a pure-Go AI-native Go IDE built on MyGo.
- **Winc Floating-Island UI & OKLCH Themes**: Dark/Light/Mocha/Nord presets, tab reorder, provisional preview tabs, side-by-side Split Editor with full LSP/gutter/context-menu parity, and Markdown/Image/SVG preview.
- **GoLand Developer Ergonomics**: `gopls` LSP integration (hover, completion, inlay hints, error lens + `F2`/`⇧F2`, quick definition peek `⌘Y`, find usages, rename, quick fix, workspace symbols `⌘⌥O`), GoLand-style emerald gutter `▶` play buttons for `func main()` / `Test*` / `Benchmark*`, Run/Debug Configurations, Delve DAP debugger (breakpoints, call stack, variable inspector, attach PID), streaming `go test` + coverage overlay, and `pprof` profiling.
- **Full Git & Search Suite**: Global Replace in Files (`⇧⌘R`), Recent Files (`⌘E`), Bookmarks (`F3`/`⌘F3`), branch/worktree picker, inline Git Blame, Bezier split/unified Diff viewer, and 3-way merge conflict resolver.
- **Passenger AI-Native MCP Gateway**: 38-tool stdio MCP server with live GUI auto-attach over IPC, Ask/Auto permission guard, AI Review Queue, and exact LCS lavender line highlights.
- **In-App Update Checker & Self-Updater**: Automatic startup update check against GitHub Releases (`banmashushu/gode`), About & Updates panel in Settings, SHA256-verified self-update, and multi-platform CI/Release pipeline.
