# Gode Go 原生插件渲染 SDK 技术方案（`ui.widgets/1` · `ui.canvas/1` · `ui.bitmap/1`）

> 状态：v2（已吸收 Codex 架构与安全评审意见） · 2026-12-17  
> 关联基线：[通用插件扩展协议](plugin-extension-protocol.md) · [宿主渲染器](../internal/ui/plugin_native_render.go) · [插件 SDK](../pkg/godeplugin/README.md) · [双仓校验脚本](../scripts/check-plugin-pair.py)

---

## 1. 背景与目标

当前 Gode Plugin Platform v2 提供两类渲染形态：
1. **声明式基础原生界面（`ui.native/1` + `ui.grid/1`）**：仅包含 `column`、`row`、`text`、`input`、`button`、`toggle`、`select`、`tabs`、`grid` 9 个节点，无法表达自定义可视化画布、像素级渲染或复杂分栏/树形工具面板。
2. **离线 WebView（`ui.webview/1`）**：需前端技术栈、依赖平台 WebView 支持（当前仅在已验证的 macOS 环境开放）且需额外申请 `ui:webview` 权限。

本方案的目标是**在保持 Protocol v1、进程隔离、Go 1.24+ 纯标准库 SDK 与三端一致性的前提下**，一次性在宿主和双仓 `pkg/godeplugin` 中补齐互补的 Go 原生渲染能力，使插件完全用 Go 即可构建任意原生界面：

| 能力标识 | 定位 | 底层宿主映射（MyGo `v0.11.1`） | 典型适用场景 |
| --- | --- | --- | --- |
| **`ui.widgets/1`** | 扩展声明式原生控件 | `ui.List`、`ui.SplitPercent` / `ui.SplitVerticalPercent`、`markdown.View`、`ui.Image` 等 | 数据库/Redis/API/日志工具、属性面板、分栏/树形/文档界面 |
| **`ui.canvas/1`** | 2D 矢量画布（Display List + 宿主侧相机/命中/本地拖拽预览 + 单次提交） | `ui.Painter`（`Fill`/`Stroke`/`StrokePolyline`/`FillPath`/`StrokePath`/`TextLayout`/`Clip`/`Transform`） | 流程图、ER 图、架构图、时间轴、自定义图形编辑器（如 `gode.canvas` 原生主视图） |
| **`ui.bitmap/1`** | 有界像素帧渲染（宿主拉取 + inline PNG，安全预检解码） | 统一图片预检解码服务 + `ui.Bitmap.Update` | 接入第三方 Go 图像/图表/渲染库（`gonum/plot`、`gg`、`oksvg`/`resvg`、像素滤镜、热力图） |
| **`ui.bitmap.shm/1`**（M4 可选优化） | 跨平台安全共享内存传输优化（独立协商） | Linux `memfd`+seal / Windows 分页文件映射+`DuplicateHandle` / 不支持平台自动回退 inline | 高频大尺寸位图刷新场景（基于 M3 实测数据决定引入） |

### 非目标与硬约束
- **不引入 Go `.so` 动态加载（`plugin` 包）**：跨平台不可用且崩溃拖垮宿主。
- **不将 `ProtocolVersion` 升为 2**：沿用 `engines.protocol: 1` + 精确版本化能力协商。
- **双仓 SDK 保持 Go 1.24 兼容且零外部依赖**：`gode/pkg/godeplugin` 与 `gode-plugins/pkg/godeplugin` 逐字节同步（`scripts/check-plugin-pair.py` 升级为递归覆盖全部 `*.go` 与 `testdata/*.json`）。
- **在每个能力版本发布前冻结其功能集合**：同一主版本（如 `ui.widgets/1`）发布后不静默追加新控件，避免新插件误判旧宿主支持度。

---

## 2. 协议基建与能力协商（M0）

### 2.1 能力常量与清单约束（修正 B1 / B2）
在 `pkg/godeplugin/extensions.go` 新增能力常量：

```go
const (
    CapabilityWidgets   = "ui.widgets/1"    // 依赖 ui.native/1
    CapabilityCanvas    = "ui.canvas/1"     // 依赖 ui.native/1
    CapabilityBitmap    = "ui.bitmap/1"     // 依赖 ui.native/1
    CapabilityBitmapSHM = "ui.bitmap.shm/1" // M4 可选，依赖 ui.bitmap/1
)
```

- **遵守现行清单约束（不打破旧宿主）**：
  - 现行 `manifest.schema.json` 与 `manifest_extensions.go` 规定同一提供者的 `renderers` 最多 2 项、每种 `kind`（`native` / `webview`）最多出现 1 次。**不得在同一提供者中声明两个 `native` 候选**。
  - 合法组合示例（`native` 优先，`webview` 备选；或仅单 `native`）：
    ```json
    "renderers": [
      { "kind": "native", "requires": ["ui.canvas/1", "ui.widgets/1"] },
      {
        "kind": "webview",
        "entry": "ui/index.html",
        "resources": ["ui/canvas.css", "ui/canvas.js"]
      }
    ]
    ```
  - 若需兼容不支持 `ui.canvas/1` 的旧版 Linux/Windows 宿主的基础表单，应保留独立提供者或按 `engines.gode` 版本分发，不承诺旧宿主自动在双 `native` 间回退。
- **权限模型**：新增 4 个渲染能力均不新增系统敏感权限；图片/Markdown 均禁用外网拉取与本地任意路径读取。

### 2.2 逐层收窄的会话渲染能力（修正 B2）
不引入重复的 `SurfaceProviderInfo`，直接扩展既有 `SurfaceOptions`：

```go
type SurfaceOptions struct {
    Panel   bool `json:"panel,omitempty"`
    Native  bool `json:"native,omitempty"`
    Grid    bool `json:"grid,omitempty"`
    Widgets bool `json:"widgets,omitempty"`
    Canvas  bool `json:"canvas,omitempty"`
    Bitmap  bool `json:"bitmap,omitempty"`
    WebView bool `json:"webview,omitempty"`
}
```

- 保持 `RegisterPanel(id, provider)` 现有签名不变（固定 `Panel: true, Native: true`）；需携带 `Widgets`/`Canvas`/`Bitmap` 的面板或编辑器统一通过 `RegisterSurface(id, provider, opts)` 注册。
- **五重交集收窄（禁止跨提供者借用能力）**：
  每个会话独立计算只读渲染能力集 `renderCaps`：
  ```text
  renderCaps = 宿主 DesktopCapabilities
             ∩ 进程 Initialize 握手协商能力
             ∩ 当前 Provider 注册的 SurfaceOptions
             ∩ 本次选中 Renderer 候选声明的 requires（含隐含的 ui.native/1）
             ∩ (仅当实际 renderer == "native")
  ```
- 在 `OpenRequest` 新增可选字段 `RenderCapabilities []string`（`json:"renderCapabilities,omitempty"`），宿主在 `surface/open` 时下发本次会话实际允许的 `renderCaps`，SDK 与宿主两端完全对齐校验边界。旧插件未协商 `surface.providers/1` 时按原有 v1 逻辑运行，新能力默认关闭。

### 2.3 统一视图校验、RPC 限额与消息方向（修正 B3）
1. **统一视图校验入口**：
   - 保留现有 `ValidateView(view)` 与 `ValidateSurfaceView(view, renderer)` 的向后兼容行为；
   - 新增 `ValidateSurfaceViewWithCapabilities(view ViewResult, renderer string, renderCaps []string) error`，由宿主 `EditorSession.View` 与 SDK `editorSession.view` 共同调用：
     - `webview` 保持单根节点规则；
     - `native` 下仅放行 `renderCaps` 允许的节点类型（未声明 `ui.widgets/1` 拒绝新增控件，未声明 `ui.canvas/1` 拒绝 `canvas`，未声明 `ui.bitmap/1` 拒绝 `bitmap`）。
2. **统一宿主拉取模型（无插件主动推帧/推请求）**：
   - 严格遵守 `host.go` 单向请求约束：仅宿主发起 `surface/canvas` 与 `surface/bitmapRender` 请求；不新增 `surface/bitmapFrame` 或无 ID 通知。
   - 若插件在后台异步改变画面并协商了 `events/1`，沿用既有 `surface/invalidate` 通知触发宿主拉取；未协商 `events/1` 时通过正常 `EventResult` 的 `refresh: "view"` 触发刷新。
3. **按方法区分 RPC 响应大小上限与严格流式解码**：
   复用 `grid_decode.go` 的有界严格解码模式，为各方法设置独立原始 JSON 响应上限（总传输层仍保持 32 MiB）：

   | 方法 | 原始 JSON 上限 | 载荷上限说明 |
   | --- | ---: | --- |
   | `surface/view` | `1 MiB` | 保持不变 |
   | `surface/query` | `2 MiB` | 保持不变 |
   | `surface/canvas` | `4 MiB` | 矢量场景 JSON |
   | `surface/bitmapRender` | `4 MiB` | 容纳最多 `2 MiB` 二进制 PNG（Base64 约 `2.67 MiB`）+ 元数据 |

### 2.4 统一只读并发屏障与版本职责（修正 H1 / H2）
1. **通用读取调度器（覆盖 Grid / Canvas / Bitmap）**：
   - 抽取 `grid_server.go` 与 `editor_grid.go` 的读写屏障为通用机制：
     - `surface/canvas` 允许每视图最多 2 个并发只读查询；
     - `surface/bitmapRender` 同一节点最多 1 个在途请求；
     - `surface/event`、`surface/view`、`surface/detach`、`surface/prepareSave`、`surface/close` 在获取独占权前暂停新读取、取消过期读取并等待在途读取结束；读取结束时**不重新争抢写锁 `gate`**；
     - SDK 返回前深拷贝/冻结响应（同步补齐 `cloneControl` 对所有新增指针/切片的深拷贝）；
     - 隐藏标签暂停拉取请求，切回可见时按需恢复；区分 `CodeBusy`（可重试）与 `CodeLimit`（超限报错）。
2. **唯一清晰的版本职责**：

   | 字段 | 唯一职责 |
   | --- | --- |
   | `Revision` | 文档内容修改、撤销、重做 |
   | `ViewVersion` | 控件树结构、节点映射或视图投影变化 |
   | `SceneVersion` | 单个 `canvas` 节点的矢量场景内容变化（单调递增；文档或视图影响画布内容时必须递增） |
   | `FrameSeq` | 单个 `bitmap` 节点的像素内容变化（单调递增；内容改变时递增；DPI/主题变化由宿主请求参数驱动重绘） |
   | `CameraSeq` | 单个 `canvas` 节点的一次性相机指令序号（可选，每节点独立递增，同号只执行一次） |
   | `RequestSeq` | 宿主本地请求序号，用于丢弃乱序/过期回复 |

   - 宿主缓存键严格绑定：`进程代次 + SessionID + ViewID + NodeID + NodeType + Revision + ViewVersion + (SceneVersion 或 FrameSeq)`（Bitmap 额外绑定 `PixelWidth × PixelHeight + Scale + Dark`）。
   - **首版刷新简化**：任何改变 `canvas`/`bitmap` 占位属性（含 `sceneVersion`/`frameSeq`）的操作均返回 `refresh: "view"`；避免与现有 `refresh: "data"` 的 Grid 快速路径混用导致旧占位节点未更新。

---

## 3. 能力一：`ui.widgets/1` 扩展声明式原生控件（M1）

### 3.1 零破坏的类型定义（修正 H12）
**不修改**现有 `Option` 结构或 `NodeProps.Items`/`Value` 的类型（避免破坏已有位置字面量调用方）。为新增复杂控件引入独立可选属性子结构：

```go
type NodeProps struct {
    // 既有字段保持 100% 不变 ...

    Card     *CardProps     `json:"card,omitempty"`
    Divider  *DividerProps  `json:"divider,omitempty"`
    Progress *ProgressProps `json:"progress,omitempty"`
    Markdown *MarkdownProps `json:"markdown,omitempty"`
    Image    *ImageProps    `json:"image,omitempty"`
    Split    *SplitProps    `json:"split,omitempty"`
    List     *ListProps     `json:"list,omitempty"`
    Tree     *TreeProps     `json:"tree,omitempty"`
    Canvas   *CanvasProps   `json:"canvas,omitempty"`
    Bitmap   *BitmapProps   `json:"bitmap,omitempty"`
}
```

### 3.2 9 个控件契约与校验规则（修正 H10 / H11 / H12 / M1 / M3 / S3）

| `type` | 容器性 | 核心字段与校验约束 | 命名空间事件 | MyGo 实现 |
| --- | --- | --- | --- | --- |
| `card` | 允许 `Children` | `Title`, `Subtitle`（≤ 512B）, `Padding`/`Gap` 受限，`Tone` 合法 | 无 | `ui.Column` + `RadiusCard` + `GroupBg` + `Border` |
| `badge` | 叶子 | `Text`（非空 ≤ 64B）, `Tone` 合法 | 无 | 圆角胶囊 `ui.Row` + `ui.Text` |
| `divider` | 叶子 | `Direction`: `"horizontal"` \| `"vertical"` | 无 | 1px `Border` `ui.Box` |
| `progress` | 叶子 | `Indeterminate` 与 `Value`（有限 `0..1`）互斥校验，`Label`（≤ 256B）, `Tone` | 无 | 进度轨道 / `wincSpinner` |
| `markdown` | 叶子 | `Text`（UTF-8 ≤ 256 KiB），限制块与嵌套规模；**首版链接完全由宿主托管，不发插件事件** | 无 | 独立 `pluginMarkdownOptions`（见下方安全规则） |
| `image` | 叶子 | `Data`（base64 PNG/JPEG/WebP，解码前 ≤ 512 KiB 二进制、解码后 ≤ 2048×2048 且 ≤ 4 MiB 像素），`Width`/`Height`（有限正数），`Fit` 枚举；禁止 URL/文件路径 | 无 | 统一图片预检解码服务 + LRU 字节预算缓存 + `ui.Image` |
| `split` | 恰好 2 个 `Children` | `Direction`: `"horizontal"` \| `"vertical"`, `Ratio`: 有限 `0.1..0.9`, `MinFirst`/`MinSecond`（≥ 40） | 无（宿主本地保存每节点拖拽比例） | 复用 MyGo `ui.SplitPercent` / `ui.SplitVerticalPercent`（协议 `0..1` 映射至 `0..100`） |
| `list` | 叶子 | `Items []ListItem`（`ID` 唯一且 `ValidSurfaceID`，`Title` 非空，可选 `Subtitle`/`Badge`/`Tone`），整视图累计 ≤ 2,000 项；`Selected` 必须命中或为空；`Searchable` 宿主本地过滤 | `list.select`, `list.activate` | `ui.List` 虚拟滚动（`ItemKey` 使用稳定 `item.ID`，绝不用过滤后下标） |
| `tree` | 叶子 | `Nodes []TreeNode`（全树 `ID` 唯一、节点总数与深度同时计入 `MaxViewNodes`/`MaxViewDepth`），`Expanded` 由插件权威持有、`Selected` 有效 | `tree.select`, `tree.activate`, `tree.toggle` | 缓存扁平化可见行（仅树数据变化时重建）+ `ui.List` 虚拟滚动 |

### 3.3 安全、权限与混合布局规则
- **事件命名空间与权限隔离（修正 H10）**：
  - 所有新控件事件统一带前缀（`list.select`/`list.activate`/`tree.select`/`tree.activate`/`tree.toggle`）。
  - `ValidateEffects` 结合**当前已验证节点类型**校验，首版继续**仅允许 `button` 的 `activate` 事件**发起 `workspace.pick`/`workspace.list`/`storage` 等宿主服务调用，防止新列表/树事件扩大授权面。
- **插件专用 `pluginMarkdownOptions`（修正 H11）**：
  - 不直接复用 `office_preview.go` 的链接回调；
  - 显式设置 `LoadImage = nil`（禁止远端/本地图片加载），禁用原始 HTML 与任务勾选改写；
  - 显式设置 `OnLink`：用 `net/url.Parse` 校验必须为绝对 `http` 或 `https`、存在有效 Host、**无 `userinfo`（禁止凭据）**、拒绝 `mailto:`/`file:`/UNC 路径，且打开前**必须经宿主弹窗向用户展示真实目标 URL 并确认**。
- **混合布局与递归同步（修正 M1）**：
  - `syncNode`（`plugin_native.go`）扩展为同时递归 `row`、`column`、`card`、`split`，保证嵌套表单的只读继承、草稿保留、焦点管理与不可用草稿兜底一致；
  - 滚动策略不再粗暴因为存在单个大型控件而禁用全局滚动：
    - `split` 每个子 Pane 独立决定滚动策略；
    - 当 `canvas`/`bitmap`/`list`/`tree` 位于普通滚动流中且未显式获得有界高度时，宿主赋予合理默认高度（如 `minHeight`/`aspect`）或让独占全高根容器分配剩余空间，避免表单按钮被挤出屏幕无法访问。

---

## 4. 能力二：`ui.canvas/1` 2D 矢量画布（M2）

### 4.1 节点与交互事务模型（修正 B4 / H3 / H4 / M4 / M5 / S2）

#### A. 核心事务决策：**一次拖拽 = 一次提交（首版禁止 30Hz `dragMove` 修改事务）**
为了完全兼容 Gode 现有 `plugin_editor_actions.go` 的 `busy` 锁定、备份快照与单步撤销模型：
- **PointerDown**：命中 `Draggable == true` 的 `HitRegion`（且画布非只读、非禁用、无在途事务）时，宿主锁定初始 `hitId`、`sceneVersion`、初始世界坐标 `(startX, startY)`，进入 `Dragging` 状态。
- **PointerMove**：**完全在宿主本地 60fps 绘制拖拽预览**（如虚线幽灵框与实时位移标注），不发送任何 `surface/event` RPC，不污染撤销历史。
- **PointerUp**：仅当位移超过点击阈值（如 3px）时，宿主进入 `Submitting` 状态，提交**唯一一次** `canvas.dragEnd` 事件（1 次事务、1 个撤销点、1 次备份）；若位移未超阈值则视为 `canvas.click`。
- **取消与异常**：按 `Esc`、窗口失焦、指针取消、节点被移除、或期间场景已变时，立即取消本地拖拽并回到 `Idle`；提交若遇 `CodeStale`，转入 `Conflict` 提示并自动重新拉取场景；提交超时复用既有 `surface/status` 对账机制。
- **草稿态完整接入（修正 H3）**：拖拽状态机 `Idle` / `Dragging` / `Submitting` / `Conflict` 正式接入 `nativeSurfaceView.Dirty()`、`Flush()`、分栏关闭保护、应用退出与 `plugin_developer.go` 热加载前检查。明确：崩溃恢复仅保证最后一次成功生成的备份副本，不承诺恢复未松手的本地拖拽预览。

#### B. 统一相机坐标公式与节点级状态隔离（修正 H4 / M4）
复用 `internal/ui/mermaid_canvas.go` 的成熟相机逻辑：
```text
viewX = worldX * zoom + panX
viewY = worldY * zoom + panY

worldX = (viewX - panX) / zoom
worldY = (viewY - panY) / zoom
```
- 相机状态按 **`SessionID + ViewID + NodeID + NodeType`** 独立维护（允许同一视图存在多个 Canvas）。
- 仅读编辑器允许自由本地 Pan/Zoom 与选中查看，禁止提交修改类事件。
- 键盘事件遵守宿主保留快捷键优先（`⌘S`/`⌘Z`/`⇧⌘Z`/`⌘W` 等），仅当 Canvas 获得焦点时响应有限导航与明确声明的画布操作键（如 `Delete`/`Backspace`/`Escape`），不抢占 IME 组合输入。

#### C. `CanvasProps` 与 `HitRegion`（修正 H4 序列化错误）
```go
type CanvasProps struct {
    Label        string  `json:"label,omitempty"`
    WorldWidth   float32 `json:"worldWidth"`            // 1..32768
    WorldHeight  float32 `json:"worldHeight"`           // 1..32768
    MinZoom      float32 `json:"minZoom,omitempty"`     // 默认 0.2，范围 0.05..1.0
    MaxZoom      float32 `json:"maxZoom,omitempty"`     // 默认 4.0，范围 1.0..16.0
    GridStyle    string  `json:"gridStyle,omitempty"`   // "none" | "dots" | "lines"
    GridSpacing  float32 `json:"gridSpacing,omitempty"` // > 0（如 24），宿主按屏幕像素密度自动隐藏过密网格
    PanZoom      bool    `json:"panZoom,omitempty"`
    Interactive  bool    `json:"interactive,omitempty"`
    SceneVersion uint64  `json:"sceneVersion"`          // >= 1
}

type HitRegion struct {
    ID          string  `json:"id"`
    X           float32 `json:"x"`
    Y           float32 `json:"y"`
    W           float32 `json:"w"`
    H           float32 `json:"h"`
    Cursor      string  `json:"cursor,omitempty"`      // 枚举白名单: default|pointer|grab|move|crosshair|ew-resize|ns-resize
    HoverStroke string  `json:"hoverStroke,omitempty"` // 合法主题 Token 或 #RRGGBB(AA)
    Tooltip     string  `json:"tooltip,omitempty"`     // <= 256B
    Draggable   bool    `json:"draggable,omitempty"`
}
```
- **命中语义**：均在世界坐标系下按 `HitRegions` 倒序命中（顶层优先），采用半开区间 `[X, X+W) × [Y, Y+H)`；`ID` 在场景内唯一且满足 `ValidSurfaceID`；`W > 0 && H > 0` 且为有限浮点数。

#### D. 首版收敛的矢量指令集与正确的 MyGo 映射（修正 H5 / H6 / S2）
首版聚焦 `gode.canvas` 及常见流程图/图表所需的最小完备指令集（后续扩展另走新版本能力）：

| `CanvasOp.Kind` | 字段 | MyGo `v0.11.1` 实际映射 |
| --- | --- | --- |
| `rect` | `x, y, w, h, radius, fill, stroke, strokeWidth, dashed` | `Painter.Fill` / `Stroke` / `StrokeDashed` |
| `circle` | `cx, cy, r, fill, stroke, strokeWidth` | `ui.Path.Circle` + `FillPath` / `StrokePath` |
| `ellipse` | `cx, cy, rx, ry, fill, stroke, strokeWidth` | 4 段三次贝塞尔闭合 `ui.Path` + `FillPath` / `StrokePath` |
| `line` / `polyline` | `points []float32`（偶数长度 ≥ 4）, `stroke, strokeWidth, dashed, arrowEnd` | **`Painter.StrokePolyline` / `StrokePath`**（注意：不使用仅支持水平/垂直的 `Painter.Line`）；箭头由宿主按末段切线构造三角形填充 |
| `path` | `segments []PathSeg`（`M`/`L`/`Q`/`C`/`Z` 严格校验参数数量与首段必须为 `M`）, `fill, stroke, strokeWidth, fillRule` | 预编译为 `*ui.Path` + `FillPath` / `StrokePath` |
| `text` | `x, y, maxWidth, text, fontSize, bold, align, color` | 预计算 `MeasureText` / `TextLayout`（支持粗体、对齐、限宽截断，不依赖参数受限的基础 `Painter.Text`） |
| `clipPush` / `clipPop` | 矩形/圆角裁剪区（世界坐标，统一带类型栈校验平衡） | 预编译嵌套作用域，调用 `Painter.Clip(r, radius, fn)` |

- **颜色支持**：主题 Token 白名单（`theme:bg`/`surface`/`border`/`text`/`textMuted`/`accent`/`success`/`warning`/`error`/`selection`）与显式 `#RRGGBB`/`#RRGGBBAA`（深浅色主题切换时宿主当帧重新映射，无需重拉场景）。
- **场景累计预算（修正 H5）**：
  - 单场景最大 `Ops`：`8,192`；
  - 单 `path`/`polyline` 最大段/点数：`1,024`；全场景路径段总数：`32,768`；
  - 最大 `HitRegions`：`4,096`；
  - 单条文本 ≤ `4 KiB`，全场景文本累计 ≤ `256 KiB`；
  - `clip` 最大嵌套深度：`16`；
  - 场景 JSON 编码上限：`4 MiB`；所有数值字段均拒绝 `NaN`/`Inf` 及越界值；
  - 宿主在接收场景后**预编译** `[]compiledOp`（含 `*ui.Path` 与每个指令的世界包围盒），绘制时按可见视口剔除不可见图元（绝不跳过 `clipPush`/`clipPop` 状态指令）。

---

## 5. 能力三：`ui.bitmap/1` 像素帧渲染与 `ui.bitmap.shm/1` 分阶段演进（M3 & M4）

### 5.1 核心架构修正（吸收 B5 / B6 / H7 / H8 / H9 / M2 / S1）
1. **首版（M3：`ui.bitmap/1`）只实现安全可靠的 Inline PNG 宿主拉取通道**，将 SHM 拆分为独立可选能力 **`ui.bitmap.shm/1`（M4）**：
   - 首版彻底消除文件型 `mmap` 的 `SIGBUS`（TOCTOU 文件截断）与 Windows 多句柄泄漏风险；
   - 插件在 `RenderBitmap(ctx, req, dst *image.RGBA)` 中只需往标准 `*image.RGBA` 绘制，**SDK 内部对上层完全透明**（M3 由 SDK 自动 PNG 编码返回，未来 M4 协商 `ui.bitmap.shm/1` 时插件业务代码零改动即可升级为共享内存传输！）。
2. **修正像素格式与 MyGo `Bitmap.Update` 内存所有权（修正 H8）**：
   - 协议固定像素格式为**预乘 `RGBA8888`**（与 Go `*image.RGBA` 及 MyGo `scene.Image` 零转换对齐）；`image.NRGBA` 在解码/编码边界显式转换。
   - 宿主后台 Worker 解码完成后生成**不可变的独立 `*image.RGBA` 快照**，通过 `a.postUI` 在主线程调用 `(*ui.Bitmap).Update(img)`；当前显示帧的 `Pix` 切片在下次 `Update` 替换前**绝不复用或写回池中**。
   - 不依赖 `ReleasePixels()` 回收动态位图内存，而是通过移除节点引用、有界 LRU 缓存与会话/视图清理释放。

### 5.2 统一有界尺寸、解码防护与 DPI 契约（修正 B6 / H9 / M2）

```text
MaxDimension    = 4096          // 宽高各自上限
MaxPixels       = 4,194,304     // 像素总数上限（例如 2048×2048 或 3840×1092）
MaxFrameBytes   = 16 MiB        // MaxPixels * 4 (RGBA8888)
MaxInlinePNG    = 2 MiB         // 二进制 PNG 上限（JSON 响应上限 4 MiB）
HostBitmapBudget = 64 MiB       // 宿主所有插件位图解码副本总 LRU 预算
```

- **统一预检解码服务（覆盖 Widgets `image` 与 `ui.bitmap/1`）**：
  1. 校验 Base64 长度与解码后字节数 ≤ 上限；
  2. 先调用 `image.DecodeConfig` 检查格式（Inline 仅限 `png`，Widgets 仅限 `png`/`jpeg`/`webp`）与 `w > 0 && h > 0 && w <= MaxDimension && h <= MaxDimension && int64(w)*int64(h) <= MaxPixels`；
  3. 仅在预检通过后在后台并发受限 Worker 完整解码，解码后再次核对实际 `Bounds`；
  4. 超出像素预算时宿主按比例降采样请求尺寸，或拒绝超限帧并返回 `CodeLimit`。
- **DPI 与尺寸变化契约（`BitmapRenderRequest`）**：
  ```go
  type BitmapRenderRequest struct {
      SessionID     string  `json:"sessionId"`
      ViewID        string  `json:"viewId"`
      NodeID        string  `json:"nodeId"`
      Revision      uint64  `json:"revision"`
      ViewVersion   uint64  `json:"viewVersion"`
      FrameSeq      uint64  `json:"frameSeq"`
      LogicalWidth  float32 `json:"logicalWidth"`  // DIP
      LogicalHeight float32 `json:"logicalHeight"` // DIP
      PixelWidth    int     `json:"pixelWidth"`    // 宿主结合 Scale 与 MaxPixels 计算
      PixelHeight   int     `json:"pixelHeight"`
      Scale         float32 `json:"scale"`
      Dark          bool    `json:"dark"`
  }
  ```
  - 窗口拖拽缩放时合并 resize 请求（debounce ~50ms），期间临时平滑缩放展示上一帧；
  - 跨屏 DPI 变化或深浅色主题切换时即使 `FrameSeq` 不变也触发重新渲染；零尺寸或隐藏标签暂停拉取；
  - `fit`（`contain`/`cover`/`fill`/`native`）各自实现精确的指针坐标逆映射（窗口坐标 → 逻辑/像素坐标），且修正描述：MyGo `Pixelated()` 在放大时采用最近邻采样，缩小时仍可平滑采样。

### 5.3 M4：`ui.bitmap.shm/1` 安全共享内存演进原则（修正 B5 / H7）
仅在 M3 实测验证高频大图场景确实存在 PNG 编解码瓶颈后，再按独立能力 `ui.bitmap.shm/1` 实现，且严格遵守以下平台安全要求：
- **彻底放弃“普通磁盘文件 + `Stat` + `mmap`”方案**；
- **Linux**：使用固定大小 `memfd_create` + `F_SEAL_SHRINK | F_SEAL_GROW`，杜绝截断引发 `SIGBUS`；
- **Windows**：使用分页文件支持的 `CreateFileMapping` + 不可继承句柄 + `DuplicateHandle` 定向复制到目标进程，映射偏移遵循系统分配粒度，显式区分并释放文件/Mapping/View 三类句柄；
- **macOS**：采用宿主持有 fd 的有界普通文件 `ReadAt` 校验短读，或系统级安全共享内存原语；无法保证映射安全时自动回退至 `ui.bitmap/1` inline PNG；
- 独立状态机（`Free → Writing → Ready → Reading → Free`），配合随机 `BufferID`、显式 `surface/bitmapDetach` 释放确认，以及独立权限/生命周期目录（不混用 `0755` 的通用 `asset_cache`）。

---

## 6. 统一渲染控制与双仓同步（修正 S4 / H13 / H14）

### 6.1 统一 `nativeSurfaceView` 生命周期管理
不在 `internal/ui/` 堆叠多套平行控制器，而是在现有 `nativeSurfaceView` 下统一调度所有原生节点状态：

```text
nativeSurfaceView
 ├── fields       (基础表单 + 嵌套于 card/split 内)
 ├── grids        (现有 Grid 分页与草稿)
 ├── widgets      (split 拖拽比例、tree 扁平缓存、image LRU 引用、markdown 配置)
 ├── canvases     (每节点相机、预编译场景、HitRegion 悬停、4 态拖拽事务机)
 ├── bitmaps      (每节点 ui.Bitmap、当前帧快照、resize/DPI/主题跟踪)
 └── 统一异步读取调度（版本校验、取消、过期丢弃、隐藏暂停、节点移除回收）
```

### 6.2 双仓 SDK 同步与测试基建升级（修正 H13 / H14）
1. 升级 `scripts/check-plugin-pair.py`：将 `inventory()` 改为递归覆盖 `sdk.rglob("*.go")` 与 `(sdk / "testdata").rglob("*.json")`（显式维护单仓例外表），确保新增平台文件与测试绝不漂移。
2. 同步补齐 `gode-plugins` 当前缺失的 `extensions_test.go` 与 `grid_wire_test.go`。
3. 扩展 `internal/plugins/dev_replay.go` 与 `gode plugin test`，支持 `widgets`、`canvas`（含 `surface/canvas` 拉取与 `canvas.dragEnd`）和 `bitmap`（`surface/bitmapRender`）的真实端到端回放验证。
4. 调整 `gode.canvas` 测试用例（`plugin_canvas_archive_test.go`、`plugin_editor_draft_test.go`、`dev_acceptance_test.go`），通过显式传入不同 `HostCapabilities` 分别覆盖基础 Native、Canvas Native 与 WebView 三条路径。

---

## 7. 调整后的 5 阶段实施里程碑（吸收 Codex 建议）

| 阶段 | 核心交付 | 验收标准 |
| --- | --- | --- |
| **M0：协议与双仓基建** | 新增能力常量、`SurfaceOptions` 扩展、会话 `renderCaps` 五重收窄、`ValidateSurfaceViewWithCapabilities`、按方法 RPC 响应上限、通用读取屏障、`cloneControl` 深拷贝、`check-plugin-pair.py` 递归校验 | 新旧宿主/插件组合兼容测试、跨提供者能力隔离测试、双仓校验全绿 |
| **M1：`ui.widgets/1`** | 9 个扩展控件结构、严格校验、命名空间事件与 `ValidateEffects` 隔离、`pluginMarkdownOptions`、统一图片预检解码服务、`syncNode` 递归支持 `card`/`split`、MyGo `SplitPercent`/`List` 渲染 | 嵌套布局、滚动、焦点、只读、超限树/列表/图片炸弹、Markdown 链接确认、`-race` 全通过 |
| **M2：`ui.canvas/1`** | `CanvasProvider`/`CanvasBuilder`/`surface/canvas`、预编译 `ui.Painter` 渲染（`StrokePolyline`/`FillPath`/`TextLayout`）、本地相机/命中/拖拽预览、单次 `canvas.dragEnd` 提交与草稿接入、`gode.canvas` 接入原生矢量画布 | `gode.canvas` 无 WebView 原生拖拽/缩放/撤销/保存、双分栏隔离、`CodeStale` 恢复、热重载测试通过 |
| **M3：`ui.bitmap/1`** | `BitmapProvider`/`surface/bitmapRender`（inline PNG）、预检解码与不可变 `*image.RGBA` 快照、`postUI` + `Bitmap.Update`、DPI/resize/主题自适应、指针逆映射 + 纯 Go 像素演示插件 | 尺寸/像素预算、取消、换代、DPI/主题重绘、跨 5 平台编译与 `-race` 回归通过 |
| **M4：`ui.bitmap.shm/1`（按需）** | 独立协商的平台安全共享内存传输（Linux `memfd`+seal / Windows 分页文件映射+`DuplicateHandle` / macOS 有界读取）与 `bitmapDetach` 回收 | 三端多进程集成测试、异常退出零句柄/文件泄漏、与 M3 基准性能对比达标 |

---

## 8. Codex 审阅关键意见采纳清单

本方案 v2 已逐条采纳 Codex（`gpt-6.3-astra` 只读代码级评审）识别的全部 **6 项 Blocker** 与核心 **High/Medium/Suggestion**：
- **B1**（双 `native` 违反 `manifest.schema.json`）→ 已修正为遵守单 `kind` 规则的合法清单形态。
- **B2**（能力未收窄到提供者与会话）→ 已改为扩展 `SurfaceOptions` + 五重交集 `renderCaps` + `OpenRequest.RenderCapabilities`。
- **B3**（校验入口遗漏、1 MiB 上限冲突、消息方向冲突）→ 已统一 `ValidateSurfaceViewWithCapabilities`、按方法设置 4 MiB 上限、全部改为宿主拉取。
- **B4**（30Hz `dragMove` 冲垮编辑事务与撤销栈）→ 已改为本地预览 + 单次 `canvas.dragEnd` 事务提交 + 4 态拖拽机。
- **B5 / B6 / H7 / H8 / S1**（`Stat+mmap` 仍会 `SIGBUS`、4096×4096×双槽算术矛盾、MyGo `Bitmap.Update` 像素所有权）→ 已拆分 M3（`ui.bitmap/1` inline PNG + 统一预检解码 + 不可变快照）与 M4（独立协商的平台安全 `ui.bitmap.shm/1`），统一 `MaxDimension=4096` / `MaxPixels=4,194,304` / `MaxFrameBytes=16 MiB`。
- **H4 / H5 / H6 / H10 / H11 / H12 / H13 / H14** → 已修正 `HitRegion` JSON 标签、场景累计预算、`StrokePolyline`/`TextLayout`/`SplitPercent` 映射、事件命名空间与 `ValidateEffects` 边界、独立 `pluginMarkdownOptions`、`NodeProps` 可选子结构与 `cloneControl` 深拷贝、以及 `check-plugin-pair.py` 递归同步。
