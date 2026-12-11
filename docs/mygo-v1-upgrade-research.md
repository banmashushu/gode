# 升级 MyGo (`v0.11.1` → `v1.0.0-beta.10`) 深度调研与迁移摸底报告

> **核心结论**：升级到 MyGo `v1.0.0-beta.10` 带来的是一次**范式级大重写**——从每帧全量重建的即时模式（Immediate Mode）转向“视图只运行一次 + 细粒度信号（Signals）”的保留树架构，布局基准提速约 **37×（零分配）**，流式列表与大文件/文件监听等 IDE 关键路径有数倍至数十倍的性能与内存跃升，Linux 也全面切换至 **GTK 4.14+ & Vulkan**。实测 Spike 摸底显示：非 UI 包（含 `engine`/`keymap`/`lsp`/`git` 等 13 个包）几乎零成本兼容，但 `internal/ui/` 经 `mygo migrate-ui` 自动迁移后仍有 **1,194 个生产编译错误 + 48 个测试编译错误 + 3,994 个 TODO**，且真正卡点在于将状态驱动改造成 1.0 的响应式模型。鉴于当前 `v1.0.0-beta` 仍以每 6–8 小时一版的节奏高频修复 0.11 回归，**主干暂缓升级，待 `v1.0.0` 正式版发布后按本报告清单分阶段迁移。**

*(调研基线：Gode `v0.6.9` / `mygo v0.11.1` → `mygo v1.0.0-beta.10`，2026-12-10)*

---

## 1. 升级到 MyGo 1.0 Beta 的核心提升

以下基于 [`github.com/egoist/mygo`](https://github.com/egoist/mygo/releases) 从 `v0.11.1`（2026-12-02）到 `v1.0.0-beta.10`（2026-12-09）及 `main` 分支（截至 2026-12-10）的一手 Release Notes、源码与提交记录。

### 1.1 底层 UI 架构跃迁：即时模式 → 保留树 + 细粒度 Signals
- **视图只构建一次**（[`v1.0.0-beta.1` #2764](https://github.com/egoist/mygo/releases/tag/v1.0.0-beta.1)）：彻底取代 v0.11 每次事件/动画都重跑整棵 `func(c *ui.Context)` 视图树的即时模式，改为 `ui.NewSignal`、`ui.Show`、`ui.For` / `ui.ForStore`（类 Solid 2 的行级复刻与协调，#2861/#2878）、`ui.DynamicOn` 驱动的局部增量更新。
- **帧耗时与变更量成正比**：
  - `O(1)` 单脏节点布局、空间索引、视口外延迟布局（deferred off-screen layout）与 ASCII/字形快路径（[`v1.0.0-beta.1` #2943](https://github.com/egoist/mygo/releases/tag/v1.0.0-beta.1)）。
  - GPU 端跳过局部重绘未触及的批次，并直接复播上一帧未变化的绘制实例（#2924, #2929）。
  - 动画直接驱动绘制阶段的 `Pose` 与 `Opacity`，**零布局、零重建**（#2858）。
  - 在溢出的滚动容器内移动鼠标悬停控件时，**直接不触发新帧绘制**（[`v1.0.0-beta.7` #3126](https://github.com/egoist/mygo/releases/tag/v1.0.0-beta.7)）。
  - 类型化样式属性 `github.com/egoist/mygo/style`（`s.Width(...)`, `s.When(...)`, `GroupHover`）取代庞大的 `ui.Style` 结构体，单次刷新合并多次绑定样式更新，同时二进制内样式开销从 **53 KB 降至 1.8 KB**（[`v1.0.0-beta.1` #2873/#2876/#2940](https://github.com/egoist/mygo/releases/tag/v1.0.0-beta.1)）。

### 1.2 一手量化性能基准汇总

| 维度 | 官方实测提升（引自 Release Notes 原文） | 对应版本 / PR |
|---|---|---|
| **布局引擎** | 11 项基准测试几何平均 **提速 ~37×，且零内存分配** | [`v1.0.0-beta.7` #3088](https://github.com/egoist/mygo/releases/tag/v1.0.0-beta.7) |
| **流式文本列表（对标 AI 侧边栏）** | 流式写入 `Width(Fill)` 列表行时，每次变更布局 **3 次 → 1 次**，分配减少约 **85%** | [`v1.0.0-beta.8` #3159/#3160](https://github.com/egoist/mygo/releases/tag/v1.0.0-beta.8) |
| **大列表选项筛选** | 50,000 条下拉选项按键筛选 **9.50 ms → 5.19 ms**；50,000 条补全建议 **6.81 ms → 4.27 ms**（筛选次数 3× → 1×） | [`v1.0.0-beta.10` #3213](https://github.com/egoist/mygo/releases/tag/v1.0.0-beta.10) |
| **编辑器 CRLF/CR 保存** | 保存 18 MB / 20 万行 CRLF 文件：**14.4 ms → 11.7 ms**，内存分配 **21.1 MB → 16 KB** | [`v1.0.0-beta.10` #3103](https://github.com/egoist/mygo/releases/tag/v1.0.0-beta.10) |
| **Windows 文件监听** | 1,000 文件目录增删 **30.3 ms → 1.27 ms（~24×）**；5,000 文件 **161 ms → 5.83 ms（~28×）**，内存降至 **1/3** | [`v1.0.0-beta.10` #3210](https://github.com/egoist/mygo/releases/tag/v1.0.0-beta.10) |
| **大半径文字阴影** | sigma=24 单字形 **24.1 ms → 1.66 ms（~14.5×）** | [`v1.0.0-beta.9` #2984](https://github.com/egoist/mygo/releases/tag/v1.0.0-beta.9) |
| **Windows D3D11 模糊缓存** | 静止 1024² 模糊画布叠动效：**23.3 ms → 10.1 ms（~2.3×）** | [`v1.0.0-beta.10` #3215](https://github.com/egoist/mygo/releases/tag/v1.0.0-beta.10) |
| **样式属性二进制体积** | `counter-native` 示例样式开销 **53 KB → 1.8 KB** | [`v1.0.0-beta.1` #2876](https://github.com/egoist/mygo/releases/tag/v1.0.0-beta.1) |
| **60Hz 可交互规模** *(官方博客摘要)* | 保留树在单帧 16ms 内可承载 ~33,228 个元素的 hover/click/filter，而 0.11 在 ~3,528 (hover) / ~558 (click) 处即遇瓶颈 | MyGo 1.0 Beta 说明 |

### 1.3 IDE 核心组件升级（直击 Gode 场景）
- **`ui/editor` 代码编辑器与 Diff 视图**：
  - 新增 `State.ScrollX`/`SetScrollX`（#2700）、`MultiCursorModifier` 与 `State.OffsetAt`（#2704）、`State.FindQuery`/`DiffState.FindQuery`（#2702）、`DiffState.Refresh` 热换缓冲区（#3219）及深色模式折叠栏修复（#3214）。
  - `main` 分支（post-`beta.10`）已合入 [`#2868`](https://github.com/egoist/mygo/issues/2868) `DiffState.LineActions` / `SetExtraSelectedLines`（在 Diff 行上直接挂操作按钮，契合 Gode 的逐块回滚/暂存）和 [`#3274`](https://github.com/egoist/mygo/issues/3274)（`TextArea` 光标穿透外层滚动容器可见）。
  - 新增 `s.BreakAll`（文件路径/长 ID 断行，#2815）、`TextArea` 滚动条拖动不抢焦（#3199）、`ObserveInput` 完整接收 IME 组合/提交文本（#3143）。
- **`plugins/terminal`（Ghostty 集成终端）**：
  - 修复分屏/重建终端后帧调度停滞导致输出卡死（[`v1.0.0-beta.8` #3164](https://github.com/egoist/mygo/releases/tag/v1.0.0-beta.8)）、`Cmd+Click` 分屏后指针状态卡住（#3086）、无选区时 `Cmd+C` 正确透传给子进程（#3049）。
- **`ui/markdown` & `ui/richtext`**：
  - 长段落按视口窗口化排版 + 滚动视口块级虚拟化（#2646, #2852）；行内代码恢复圆角背景（#2977）、表格按实际渲染宽度测算列宽、GitHub 风格重名标题锚点（#2749）、`$1+z$` 数字开头数学公式解析修复（#3225）。
- **新增 IDE 常用原语**：`ShortcutRecorder` / `KeyShortcut`（快捷键录制控件，#2884，可直接替换设置页手写快捷键录入）、`ZStack` & 响应式 CSS Grid（#3088）、`MultiSelect`（#2895）、`PreviewCard`（#2894）、`Scrub` 数值拖拽（#2881）、`List.KeepOffset`（#3148）。

### 1.4 平台与打包层升级
- **macOS**：DisplayLink 离主线程等待帧同步（#2839）、后台/空闲 Metal 降功耗（#2672）、修复 View 菜单吞掉 `⌘=`/`⌘-`/`⌘0` 缩放快捷键（#3042）、`Contents/Frameworks` 由内向外签名（#2678）；`main` 已支持 `.pkg` 安装包（#3257）和生产包 i18n 目录压缩（#3271）。
- **Linux**：**全面切换至 GTK 4 (≥ 4.14) + WebKitGTK 6.0 + Vulkan**（[`v1.0.0-beta.1` #2785](https://github.com/egoist/mygo/releases/tag/v1.0.0-beta.1)），修复 Wayland 分数缩放清晰度（#3137）、NVIDIA Wayland 崩溃（#2967）、混合双显卡崩溃（#3012）、Intel ANV 着色器性能（#2978）、`Ctrl+V` 粘贴与紧随按键乱序（#3222）。
- **Windows**：原生 **DirectManipulation** 精密双指触控板滚动（#3209）、消除启动首帧白闪（#3234）、IME 候选框跟随光标（#3152）、文件监听提速 24×–28×（#3210）、D3D11 模糊缓存（#3215）。

---

## 2. Gode 代码库体量与耦合面

Gode 总代码 **123,765 行**，其中 [`internal/ui/`](../internal/ui/) 占 **50.0%**（**61,856 行** = **34 个生产文件 51,332 行** + **36 个测试文件 10,524 行**），共依赖 10 个 `mygo` 子包（`ui`、`ui/editor`、`plugins/terminal`、`ui/markdown`、`plugins/glass`、`plugins/loading`、`plugins/sfsymbols`、`ui/chart`、`ui/markdown/parser` 等）。

v0.11 即时模式关键耦合点：
- **`*ui.Context`**：243 处（31 个生产文件）+ **`c.Key(...)`**：663 处
- **链式样式调用**（`.TextColor` / `.Padding` / `.Gap` / `.Background` 等）：**10,422 处**
- **帧内轮询交互**：**575 处**（`.Hovered()` 279、`.Clicked()` 273、`.Focused()` 13、`.DoubleClicked()` 8、`.Pressed()` 2）+ **`.Chosen()` 355 处**
- **帧内快捷键分发**：`c.Shortcut` / `c.ShortcutRepeated` **108 处**（集中在 [`internal/ui/app.go`](../internal/ui/app.go)）
- **状态驱动与刷新**：`.Update(...)` **85 处**（20 个文件）；手动滚动视口切片（[`internal/ui/diff_view.go`](../internal/ui/diff_view.go), [`internal/ui/usages_dialog.go`](../internal/ui/usages_dialog.go)）
- **UI 自动化测试**：**87 处 `ui.NewTester`**、**51 处 `.Frame(`**、**13 处 `.Context(`**

---

## 3. 实跑 Spike 摸底结果（`v1.0.0-beta.10` + `mygo migrate-ui`）

在临时分支升级 `github.com/egoist/mygo@v1.0.0-beta.10`、执行 `go tool mygo migrate-ui -write .` 并以 `go build -gcflags="-e"` 全量采集无截断编译错误的实测数据如下：

### 3.1 非 UI 包与测试包兼容性（好于预期）
- **13 个非 UI 包中 12 个直接 0 报错通过**：`buildinfo`、`config`、`dap`、`docfmt`、**`engine`（含 10+ 个 `ui/editor` 文件）**、`git`、`gotools`、`ipc`、**`keymap`**、`lsp`、`mcpserver`、`ai` 全部直接编译通过。
- **唯一报错的非 UI 包**：[`internal/theme/metrics.go`](../internal/theme/metrics.go)（32 处旧 `ui.ElementTransition`/`ui.Motion`），2 分钟改为 `github.com/egoist/mygo/style` + `ui.Animate(&ui.Transition{...})` + `s.Enter`/`s.Exit` 后即 0 报错通过。
- **36 个 UI 测试文件（10,524 行）**：仅 **48 个编译错误**（集中在 8 个测试文件，其余 28 个测试文件 0 编译错误），主要是 `ScrollState.X/Y/MaxX/MaxY` 从字段变为方法以及 `tt.Move`/`tt.ClickAt` 签名微调。
- **插件子包**：`plugins/glass`、`plugins/loading`、`plugins/sfsymbols`、`ui/chart` **几乎零编译报错**。

### 3.2 `mygo migrate-ui` 与 `internal/ui` 生产代码实测错误分布
- `mygo migrate-ui -write .` 自动改写了 **44 个文件**，留下 **3,994 个 TODO**（其中 1,961 个为提示性“静态样式只执行一次”、804 个为条件样式 setter、282 个 `if` + 56 个 `for` 响应式提醒、276 个 `Hovered()`、85 个 `Transition`、78 个 `Clicked()`、53 个 `Shortcut`）。
- 解除 `internal/theme` 阻塞后，`internal/ui` 生产代码共 **1,194 个编译错误**（分布在 29 个文件，另有 5 个文件已 0 报错）。

**Top 10 报错文件**：
- [`internal/ui/ai_sidebar.go`](../internal/ui/ai_sidebar.go) (**213**) · [`internal/ui/diff_view.go`](../internal/ui/diff_view.go) (**67**) · [`internal/ui/merge_dialog.go`](../internal/ui/merge_dialog.go) (**65**) · [`internal/ui/usages_dialog.go`](../internal/ui/usages_dialog.go) (**63**) · [`internal/ui/panels.go`](../internal/ui/panels.go) (**60**) · [`internal/ui/filetree.go`](../internal/ui/filetree.go) (**60**) · [`internal/ui/tabs.go`](../internal/ui/tabs.go) (**60**) · [`internal/ui/git_log.go`](../internal/ui/git_log.go) (**55**) · [`internal/ui/settings_dialog.go`](../internal/ui/settings_dialog.go) (**54**) · [`internal/ui/app.go`](../internal/ui/app.go) (**52**)

**错误高度集中（前 7 类占 85%+）**：

| 类别 | 实测错误数 | 典型报错 | 迁移方式 |
|---|---:|---|---|
| **1. 条件/后置样式方法** | **~372** | `Element.Background` (240) / `.Bold` (64) / `.TextColor` (48) / `.BorderColor` (12) / `.BorderWidth` (8) | 将 `if sel { row.Background(...) }` 收拢到创建期 `s.Of(...)` / `s.Hover(...)` / `s.Dynamic(...)` |
| **2. 帧内轮询事件** | **~218** | `Element.Hovered()` (172) / `.Clicked()` (32) / `.Submitted()` (8) / `MenuItem.Chosen()` (6) | 改为 `s.Hover(...)` / `.OnHover(...)` / `.OnClick(...)` / `.OnSubmit(...)` |
| **3. 旧过渡动画链** | **129** | `Element.Transition(...)` undefined | 移入 `.Style(..., theme.HoverTransition())`（`metrics.go` 改为返回 `s.Attr`） |
| **4. 动态快捷键分发** | **123** | `c.Shortcut` (67) / `Element.Shortcut` (34) / `OverlayShortcut` (22) | 改为 1.0 声明式 `ui.Shortcut` / `OverlayShortcut` 新签名 |
| **5. 输入控件绑定改为 Signal** | **77** | `ui.TextInput` (47) / `ui.SearchField` (17) / `ui.Checkbox` (13) 报 `*string`/`*bool` ≠ `*ui.Signal[T]` | 将输入框绑定字段升为 `ui.Signal` 或封装薄适配 helper |
| **6. 滚动状态与元素句柄** | **~45** | `ui.Handle` (10) / `.Bind` (10) / `cannot assign to ...Scroll.Y` (25+) | `.Bind(&h)` → `.Ref(&el)`；`ScrollState` 用 `ui.NewScrollState()` + 方法调用 |
| **7. 方法链顺序 & 插件微调** | **~45** | `.OnSubmit` 放 `.Style` 之后 (21)、`markdown.View`/`Stream` 去首参 `c.Key` & `AnchorVersion` (12)、`terminal.View` 去首参 (2)、`editor.InputEvent` (1)、`c.WindowHidden().Get()` (2) | 逐点机械调整 |

### 3.3 隐蔽行为变更（Silent Changes — `docs/ui/migration.md`）
编译可能不报错、但运行期会踩坑的点：
1. `style.Color{R,G,B,A}` 字面量因未置位内部 `set` 标志会被静默忽略（[custom_theme.go](../internal/theme/custom_theme.go) 有 4 处，需改为 `s.RGBA(...)`）。
2. `win.Invalidate()` 在 1.0 **只重绘不再重跑视图函数**；`a.win.Update(func() { a.foo = bar })` 若未写入 `Signal`，UI 不会刷新。
3. `ui/editor` 修改 `State`/`DiffState` 字段后必须显式调用 `Refresh()`。
4. `plugins/terminal` 现在优先于窗口 `ui.Shortcut` 截获按键（macOS Command 组合键除外），需核对终端快捷键冲突。
5. 并发 `ui.Tester` 测试必须调用 `ui.TakeTurn(t)`（共享全局信号图）。

---

## 4. Beta 开放 Bug 与 Linux CI 风险

> [!WARNING]
> 截至 2026-12-10，`v1.0.0-beta.1` → `beta.10` 在 58 小时内连发 9 个 beta，桌面 IDE 相关的以下上游缺陷尚未全部合入发布版，待 `v1.0.0` GA 正式版前建议逐一确认已修复：

1. **Linux Wayland 侧边栏白屏（[`#3212`](https://github.com/egoist/mygo/issues/3212) — OPEN）**：GTK 4 + Vulkan Wayland 下通过 `style.Dynamic` 切换常驻侧边栏宽度时可能整块留白。
2. **macOS `TrafficLightPosition` 复位（[`#3244`](https://github.com/egoist/mygo/issues/3244) — OPEN PR）**：隐藏标题栏自定义红绿灯位置（Gode 在 [`internal/ui/windows.go`](../internal/ui/windows.go) 使用）在屏幕共享等场景下会跳回 `(9, 9)`。
3. **树/列表/表格内联输入按键冒泡（[`#3217`](https://github.com/egoist/mygo/issues/3217)、[`#3216`](https://github.com/egoist/mygo/issues/3216) — OPEN PR）**：文件树内联重命名时上下键穿透改变父列表选中项；`Shift+方向`/`⌘A` 误选表头。
4. **`RowLabel` 动态信号回归（[`#3262`](https://github.com/egoist/mygo/issues/3262) — OPEN PR）**：列表/树行动态名称不随信号更新。
5. **单行省略号文本多占宽（[`#3226`](https://github.com/egoist/mygo/issues/3226) — OPEN）**：影响面包屑路径栏间距。
6. **macOS 外接副屏拔插后窗口无法点击/假死（[`#3393`](https://github.com/egoist/mygo/issues/3393) — OPEN，影响 `v0.11.1` 及 `v1.0.0-beta.10`）**：`internal/darwin/surface.go` 一次性创建 `CADisplayLink` 且未在 `windowDidChangeScreen:` / `NSApplicationDidChangeScreenParametersNotification` 重建；外接屏热拔插导致旧 `CADisplayLink` 停跳后，`RequestFrame()` 中 `s.linkRunning` 仅在 `mygoTick:` 内清零且无超时兜底，造成帧调度永久死锁。*（暂等上游修复；若后续需在 Gode 侧临时规避，可在 `mygo.App.WhenReady` 窗口创建前通过 `purego/objc` 覆盖 `MyGoSurfaceView` 的 `displayLinkWithTarget:selector:` 返回 `nil` 走 MyGo 内置 `NSTimer` 降级路径，或做带屏幕切换重建与 250ms 看门狗的代理对象。）*
7. **Linux 运行环境门槛硬提升（[`#3277`](https://github.com/egoist/mygo/issues/3277), `beta.8` #3157）**：[`.github/workflows/release.yml`](../.github/workflows/release.yml) 仍可无 CGO 编译，但产出的 Linux 包**强制要求运行环境具备 GTK 4.14+ 与 Vulkan**，不再支持 Ubuntu 22.04 LTS / Debian 12 / Kylin V10 / UOS 20，发布 1.0 迁移版时需在 `CHANGELOG.md` 明确公告。

---

## 5. `v1.0.0` 正式版发布后的推荐迁移路线

| 阶段 | 策略 | 预估工作量 | 目标 |
|---|---|---|---|
| **Phase 1：编译清零 + 分岛屿 `DynamicOn` 跑绿测试** | ① 跑 `mygo migrate-ui -write .`；② 批量收拢 7 类机械错误（1,194 prod + 48 test）；③ 引入按 6 大岛屿分区的版本信号 `ui.DynamicOn`（TopBar / Sidebar / Editor / BottomPanel / AISidebar / Modals）接住 85 处 `.Update()` | **2–4 人周**（AI 辅助约 1–2 周） | 全量 `mygo vet` + 36 个 UI 测试 + 三端打包全部跑绿 |
| **Phase 2：热点视图真正信号化（释放 37× / -85% 分配红利）** | 优先把 [`ai_sidebar.go`](../internal/ui/ai_sidebar.go)（流式输出 + `ui.List`）、[`diff_view.go`](../internal/ui/diff_view.go)（对接 `DiffState.LineActions`）、[`usages_dialog.go`](../internal/ui/usages_dialog.go)、[`filetree.go`](../internal/ui/filetree.go) 拆为细粒度 `Signal` + `ui.ForStore` + `GroupHover` | **4–6 人周**（按模块渐进交付） | 真正拿到 1.0 保留树增量渲染与零分配布局红利 |
