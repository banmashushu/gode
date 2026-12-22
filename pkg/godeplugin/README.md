# Gode 插件协议与 Go SDK

当前实现为 **Protocol v1**。宿主启动独立插件进程，通过标准输入和输出传递带 `Content-Length` 的 JSON-RPC 消息。

- [types.go](types.go) 定义插件清单、初始化、命令、文档和工具消息。[sidebar.go](sidebar.go) 定义侧栏筛选和文档详情。
- [sdk.go](sdk.go) 提供 `Handler`、`BaseHandler` 和 `ServeStdio`。[transport.go](transport.go) 负责消息分帧。
- [internal/plugins](../../internal/plugins) 负责发现、安装、权限记录和进程通信。对外的插件开发 SDK 位于 [gode-plugins/pkg/godeplugin](https://github.com/banmashushu/gode-plugins/tree/main/pkg/godeplugin)。

## 通用扩展协议 · 阶段 A 至 F

[Gode Plugin Platform v2 技术方案](../../docs/gode-plugin-platform-v2.md) · [消息与生命周期](../../docs/plugin-extension-protocol.md) · [清单约束](../../docs/plugin-extension/manifest.schema.json) · [CSV 编辑会话](../../docs/plugin-extension/csv-session.json)

本分支增加[五类贡献声明](extensions.go)、可选的 `hostCapabilities` / `capabilities` 以及按完整版本名取交集的 `NegotiateCapabilities`。已有插件可以继续嵌入 `BaseHandler` 和调用 `ServeStdio`，无需实现新方法。两个工作树的 SDK 实现已同步。对外开发 SDK 的发布与本分支独立。

双方协商 `surface.providers/1` 后，SDK 会在初始化结果的 `surfaceProviders` 中列出实际注册的本地 ID，以及各自的 `panel`、`native`、`grid` 和 `webview` 标志。按清单原样注册 ID 即可，无需手写这张表。Gode 会在热加载时逐个核对当前平台可用的入口，即使尚未打开文件也能发现拼写错误。旧 SDK 未协商此能力时，宿主在 `surface/open` 检查实际入口。

### 从清单到注册表

1. 读取 [表格](../../docs/plugin-extension/spreadsheet.json)、[配置文件](../../docs/plugin-extension/properties.json)或[画布](../../docs/plugin-extension/canvas.json)样例。它们描述接口，未附带二进制或 HTML。新清单需要显式的 `engines.protocol: 1` 和 `stdio-rpc`。原有 v1 插件允许省略协议号，纯声明式侧栏仍然可用。
2. 宿主调用 `plugins.LoadManifest(dir)` 检查 JSON 结构和声明语义。已有 Go 结构可用 `plugins.ValidateManifest(m)`。安装和扫描还检查当前平台或 `any` 对应的实际文件、包内页面路径、最低 Gode 版本。单个无效包不会阻止其他插件加载。
3. `mgr.Registry()` 返回同一版本的静态注册表。通过各类型的 `Entries()` 与 `Lookup(pluginID, localID)` 获取副本。查询会检查启用状态，不启动进程。可用 `Diagnostics()` 获取被跳过的包及原因。插件设置的「已安装」页也会展示这些错误。
4. 保存用户偏好时只持久化 `QualifiedID()`。不要持久化 `ExtensionRef`，它只在同一个实例代次内有效。重载后按完整 ID 再查一次。

以下是 Gode 宿主内部的调用顺序。插件作者只需提供清单和支持的能力，无需导入宿主内部包。

```go
func choose(ctx context.Context, mgr *plugins.Manager, name string, readOnly bool) (plugins.ProviderActivation, error) {
    registry := mgr.Registry()
    selected, err := registry.ResolveEditor(name, plugins.EditorSelection{
        Workspace: map[string]string{".csv": "example.spreadsheet/delimited"},
    })
    if err != nil || selected.PluginID == "" {
        return plugins.ProviderActivation{}, err
    }
    return mgr.ActivateProvider(ctx, selected.ExtensionRef, readOnly)
}
```

`MatchEditors(name)` 可供打开方式列表使用。按完整后缀长度降序、提供者 ID 升序去重。显式选择优先于工作区和用户默认映射。`Explicit: "builtin"` 跳过插件，未选中或无有效默认值时保留内置处理。选择失败和激活失败都应提示原因并回退，不能静默改用另一个插件。

### 激活的边界

- `ManagerOptions.HostCapabilities` 默认空。测试宿主可以声明自己实际支持的能力。宿主先检查权限和候选，再按需启动目标进程，握手后按双方交集重新选择第一个可用渲染器。缺少写授权时只允许 `read`。未获得用户信任的开发包、缺少有效授权记录的已安装扩展不能启动。
- 新开发包和内置包通过 `ManagerOptions.ExtensionGrants` 接受宿主明确的信任决策。回调只应查询已记录的授权，不能因目录存在而信任它。决定变化后调用 `Reload()`。旧版插件沿用原加载方式。
- 当前桌面宿主使用 `DesktopCapabilities`。`ActivateProvider` 只完成握手和模式选择，`OpenEditor` 与 `OpenPanel` 创建相应会话。授权、页面和服务细节见[阶段 E 验收说明](../../docs/plugin-extension/stage-e.md)。

### 编写原生编辑器

[Properties 示例](../../examples/plugins/properties/README.md) 包含清单、完整实现、打包命令和安装步骤。这个示例使用本仓库的 SDK，独立表格插件使用插件仓库的 SDK。两者都只依赖 Go 标准库。

```go
server := godeplugin.NewServer(os.Stdout, godeplugin.BaseHandler{})
if err := server.RegisterEditor("properties", properties.Provider{}); err != nil {
    log.Fatal(err)
}
if err := server.Serve(context.Background(), os.Stdin); err != nil {
    log.Fatal(err)
}
```

1. 在 `Serve` 前注册与清单 `contributes.editors[].id` 相同的本地 ID。插件仍可通过 `Handler` 提供原有命令和虚拟文档。标准输出只写协议帧。
2. 实现 [Provider 和 Session](surface_server.go)。`Open` 收到已校验的只读 `Snapshot`，可用 `io.NewSectionReader(src, 0, src.Size())` 读取。快照在会话关闭时失效。插件只拿到文件名、格式、大小、摘要和不透明 ID。初始 `Revision` 为 0，`StateID` 非空。
3. `View` 根据 `ViewID` 返回[原生控件树](surface.go)。首次 `ViewVersion` 为 1。ID 在重排、筛选和刷新后仍应指向同一逻辑控件。布局用 `column`、`row`，展示用 `text`，交互用 `input`、`select`、`toggle`、`tabs`、`button`。双方使用 [ValidateView 和 ValidateEvent](surface_validation.go) 校验树与事件。
4. `Event` 只处理完整事务。输入框、下拉框和开关声明 `change`，负载为 `{"value":...}`。分组标签声明 `select`，负载为 `{"id":"..."}`。按钮声明 `activate`。历史操作为 `undo`、`redo`。业务修改成功时版本加一，撤销回旧状态时重用该状态的 ID。纯视图操作只更新视图版本，返回 `refresh: "view"` 重新获取树。
5. 失败或取消时保持原模型，使用带错误码的 `RPCError` 返回原因。已经提交的修改即使稍后收到取消，也要返回成功状态。SDK 对操作 ID 去重，支持查询已应用、已拒绝、正在执行或未知的结果。一个会话的修改回调串行，只读分页可并行，不同文件也可并行。
6. 可写模型实现 `FileWriter.Serialize`，将指定版本的完整字节写入传入的 `io.Writer`。SDK 负责冻结、分块、SHA-256 和释放，宿主负责文件选择、备份与原子提交。只读会话可以省略该接口。释放分栏状态可实现 `ViewDetacher`，`Close` 负责最终清理。

当前单文档上限 64 MiB、单块 512 KiB。原生树最多 2,000 个节点、32 层、编码后 1 MiB。未经确认的输入留在宿主控件中，确认后可自动生成私有恢复副本。插件没有通用文件写入 RPC，也没有系统级沙箱。

### 可编辑的原生网格

参见 [CSV/TSV 试用和验收](../../docs/plugin-extension/stage-c.md)、[网格类型](grid.go)和[协议方法表](../../docs/plugin-extension-protocol.md#32-方法表)。

- 为本地编辑器声明 `"renderers":[{"kind":"native","requires":["ui.grid/1"]}]`，在服务启动前调用 `server.RegisterGridEditor("delimited", provider{})`。普通表单继续调用 `RegisterEditor`。
- 返回 `Type: "grid"` 的节点，在 `Events` 中列出允许的操作。只读会话可使用 `grid.sort` 和 `grid.filter`。编辑需要 `Editable: true` 和相应的事件声明。宿主不会把整个数据集保存在原生控件树里。
- 会话实现 `Query(context.Context, RangeRequest) (RangeResult, error)`。按视图位置取数，结果回显请求身份和版本。按列顺序返回完整的矩形，空数组为 `[]`，单元格的 `Value` 始终为字符串。每页最多 200 行、64 列及 2 MiB。最多两个在途读取共享同一分栏，插件要处理上下文取消。
- 修改用 `GridEditPayload`，整批按稳定 ID 校验，再一次性写入并增加一个撤销点。只更新值时可返回 `refresh: "data"`，改变映射必须增加 `ViewVersion` 并返回 `refresh: "view"`。跨分栏更新需要重新检查每个视图的映射。

### 回归验证

在 Gode 仓库根目录运行以下命令。最后一项需要已解压的本机 Atlassian v1 插件包，测试使用本地模拟服务。

```sh
go test -race -count=1 ./pkg/godeplugin/... ./internal/plugins/... ./internal/engine/... ./examples/plugins/properties/...
./scripts/package-properties-plugin.sh "$PWD/dist/plugins/properties.zip"
GODE_TEST_PROPERTIES_ZIP="$PWD/dist/plugins/properties.zip" CGO_ENABLED=0 go test -count=1 -run 'Test(Plugin|DirectInstall|ActivityRail|Rail|PropertiesPlugin|NativeSurface|FileEditor|NativeGrid|Grid)' ./internal/ui/...
GODE_TEST_ATLASSIAN_DIR=/path/to/unpacked-plugin CGO_ENABLED=0 go test -count=1 -run '^TestAtlassianWorkbenchRPC$' ./internal/ui/...
```

## 面板、页面与工作区服务

[注册 API](surface_server.go) · [服务数据类型](surface_extensions.go) · [通知接口](events.go)

```go
if err := server.RegisterSurface("canvas", provider, godeplugin.SurfaceOptions{
    Native: true, WebView: true,
}); err != nil {
    log.Fatal(err)
}
if err := server.RegisterPanel("library", provider); err != nil {
    log.Fatal(err)
}
```

两个 ID 与清单一一对应，注册必须在 `Serve` 之前完成。面板的 `Open` 收到 `Mode == "panel"` 和空快照，直接返回初始状态。面板不请求保存，状态变化通过视图版本表达。编辑器根据 `OpenRequest.Renderer` 选择展示方式，文件模型、版本、撤销和完整序列化共用同一套实现。

```json
[
  { "kind": "webview", "entry": "ui/index.html", "resources": ["ui/view.js", "ui/style.css"] },
  { "kind": "native" }
]
```

将这组候选填入 `renderers` 并声明 `ui:webview`。只有已通过隔离测试且获授权的桌面环境会选择首项。当前为 macOS，其他平台需要原生备选。页面上的脚本和样式必须是独立的本地文件。页面主节点为 `type: "webview"`，对象数据放在 `NodeProps.Data`，可编辑时只声明 `message`。在插件脚本之前加载宿主的 `/_gode/bridge.js`。

```js
window.gode.subscribe(({data, dark, readOnly, busy}) => {
  document.documentElement.classList.toggle("dark", dark);
  document.querySelector("h1").textContent = data.title;
  document.querySelector("button").disabled = readOnly || busy;
});
document.querySelector("button").onclick = () => {
  window.gode.postMessage({op: "add"});
};
```

插件在 `Session.Event` 验证业务负载、权限和当前状态后才更新模型。页面消息最多 64 KiB。只将 `postMessage` 的结果视为入队状态，收到新的视图状态后再确认操作。未提交的页面本地草稿可能随页面销毁，重要修改应尽快提交给插件。

- 菜单和快捷键需在 `Initialize` 中协商 `menus/1`、`keybindings/1`。`ExecuteAction` 使用 `params.Context` 检查提供者，可返回 `OpenSurface: &godeplugin.SurfaceTarget{ProviderID: "library"}`。文件树命令可以请求为本次选择打开同一插件的匹配编辑器，其他场景只能打开本插件的面板。
- 侧栏条目（`ViewItem`）、关联文档条目（`LinkedItem`）与排期任务条（`ScheduleTask`）支持可选的 `ClickAction` 字段（保留 `DocumentURI` 作为旧版宿主的兼容回退）。支持该字段的宿主在点击时优先通过 `action/execute` 派发 `ClickAction`（例如返回 `OpenSurface` 直连已有工作台面板并高亮侧栏选中项），实现侧栏、文档与面板的双向联动。
- 原生按钮可在 `EventResult` 中返回 `Effects: &godeplugin.EffectList{{ID: "roots", Type: "workspace.list"}}`。必须先协商对应能力并实现 `EffectReceiver.EffectResult` 接收异步结果，不在回调内继续请求服务或变更文档：
  - `workspace.list/1` 要求 `workspace:read`；`workspace.pick/1` 要求 `document:read`，只允许明确选择文件并另开只读会话；`storage/1` 要求 `storage:read-write`，每个插件的每个工作区限 64 KiB 非敏感偏好。
  - `action/1` 支持 `Type: "plugin.action"`（字段 `ActionID`、可选 `Payload` 与 `DocumentURI`），仅限原生 `button` 的 `activate` 触发；`ActionID` 非空且不超过 128 字节（不含首尾空白与控制字符），`Payload` 不超过 4 KiB，`DocumentURI` 不超过 1 KiB。宿主将其路由至标准 `action/execute` 权限链路（复用 `ai:invoke`、`workflow:run`、外部链接仅允许 `http`/`https` 等校验）。
- 声明 `subscriptions` 并实现 `EventHandler` 后，SDK 按顺序交付订阅快照与提示。回调与会话可能并发，访问共享状态时应同步。用 `Server.Invalidate` 请求刷新本插件仍存活的视图。通知不能作为写盘回执，序号不连续时重新读取状态。

## 开发工具与热加载

阶段 F 宿主可用 `gode plugin validate <dir>` 查看当前平台的渲染选择和缺失能力。`<dir>` 应包含清单、当前平台的可执行文件和声明的页面资源。`gode plugin test <dir>` 只在用户确认后启动插件，回放包内样例。`--native` 可单独验证无 WebView 时的回退。`--json` 提供机器可读报告，`--approve SHA256` 只接受校验过的开发构建摘要。

在 `gode-plugin.test.json` 中给出 `cases` 数组。单个样例可写为以下形式。

```json
{
  "cases": [{
    "providerId": "properties",
    "sample": "app.properties",
    "event": {"type": "change", "nodeId": "field-0", "payload": {"value": "replay.invalid"}}
  }]
}
```

- 每次运行至多 32 个样例，文件必须直接位于开发包根目录，后缀与编辑器匹配。选择一项能实际改变内容的操作。页面与原生提交不同消息时可增加 `webEvent`。表格可改用 `"cell": {"row": 0, "column": 1, "kind": "text", "value": "Matcha"}`，行列从 0 开始。
- `gode plugin dev <dir> --watch` 观察已完成的构建产物，不执行目录中的脚本。同一目录和标识、没有新增权限的构建可在授权后自动载入。`--debug` 仅为此开发进程设置 `GODE_DEBUG_ATTACH=1`，在面板显示 PID。附加调试器受操作系统权限限制。本机进程没有操作系统级沙箱。
- 需要保留未保存文档时，请使 `Serialize` 的备份可以重新打开并逐字节重现。版本、文档基线、提供者、文件模式和输入状态必须匹配。不兼容时保留旧进程，保存并关闭相关文档后再试。完整切换会重置撤销历史，仅更新页面资源时保留历史。
- 页面可调用 `window.gode.setViewState?.({zoom, selection})`，首次订阅从 `state.viewState` 恢复。每个分栏独立，单次请求含信封最多 8 KiB，不写入磁盘。仅传视口和选区等非敏感信息。宿主桥接会标记文本输入和输入法组合。自绘拖动等操作用 `window.gode.setDraft?.(true)` 标记，取消或恢复原值后显式传 `false`。提交成功后由桥接清理对应标志。在页面确认输入安全之前不会热替换。页面内存状态不能替代模型备份。
- [能力矩阵](testdata/compatibility.json) 与 [CSV 会话](testdata/csv-session.json) 在两端回放。`Manifest.CapabilityProfile()` 生成可选市场摘要，宿主逐入口选择首个可用候选，握手时复核。旧插件无需声明此字段。

完整流程和平台限制见[第六阶段验收](../../docs/plugin-extension/stage-f.md)。
