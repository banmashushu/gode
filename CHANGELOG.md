# Changelog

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
