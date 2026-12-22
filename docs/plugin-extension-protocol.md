# Gode 通用插件扩展协议

分支实现与协议约定 · 2026-12-15 · 以 [`bb38e3e`](https://github.com/banmashushu/gode/tree/bb38e3e6b81a3819ee56ea6491dc0cb56e641283) 为基线 · [平台总览](gode-plugin-platform-v2.md) · [SDK 入口](../pkg/godeplugin/README.md) · [清单约束](plugin-extension/manifest.schema.json) · [完整 CSV 会话](plugin-extension/csv-session.json)

**目标是让宿主只认识文件、视图、交互和保存，插件负责解释业务数据。** 实现本协议后，同一个 Gode 二进制应能先后安装表格编辑器、配置编辑器和自定义画布。新增文件扩展名、格式解析、校验规则、工具按钮和插件内部操作都可以独立发布。新增系统级权限、宿主挂载位置或原生控件仍需更新 Gode。

本分支已实现阶段 A 至 F。[开发与分发指引](plugin-extension/stage-f.md) 介绍只读校验、故障回放、开发窗口、权限差异和热加载。包括自定义编辑器、无文件面板、原生控件、分页网格、离线页面、作用于当前提供者的命令、工作区服务与订阅。桌面能力按平台、授权及插件握手取交集。[阶段 E 复测](plugin-extension/stage-e.md)列出受支持环境和安装步骤。

[可运行的 Properties 示例](../examples/plugins/properties/README.md) 使用基础表单。[阶段 C 表格插件](plugin-extension/stage-c.md) 只注册 CSV 与 TSV。下文示例清单还包含阶段 D 的工作簿入口。

## 1. 从现有代码演进

| 当前实现 | 一次性的宿主改造 |
| --- | --- |
| [协议类型](../pkg/godeplugin/types.go) 和 [侧栏控件](../pkg/godeplugin/sidebar.go) 已覆盖命令、侧栏、虚拟文档、表单、排期与 MCP | 保留所有 v1 行为。增加通用编辑器和面板，停止向 `DocumentView` 增加按插件命名的字段 |
| [SDK](../pkg/godeplugin/sdk.go) 已有固定的 `Handler` 和并发分发 | 新接口可选。插件按清单 ID 注册提供者，SDK 管理会话、取消、串行写操作和分块传输 |
| [宿主](../internal/plugins/host.go) 先校验消息方向和所属进程，再匹配 ID，插件可发送白名单通知 | 文件数据将由宿主推入、按需拉回，避免嵌套 RPC 和 ID 混淆 |
| [清单](../internal/plugins/manifest.go) 和 [安装器](../internal/plugins/installer.go) 检查协议号 | 基础通信协议继续用 `1`，功能按版本化能力协商。平台第二阶段可称 v2，不把 `ProtocolVersion` 直接改成 2 |
| [文件预览](../internal/ui/media_preview.go) 按文件类型分支，[Excel 预览](../internal/ui/office_preview.go) 使用可能截断的[预览模型](../internal/docfmt/xlsx.go) | 在本地文件标签的默认渲染路径之前查编辑器注册表。已有原生预览和源码保留为内置候选 |
| [文件引擎](../internal/engine/engine.go) 的 `saveDocument` 拒绝把二进制当文本写入。[快捷键](../internal/ui/app.go) 对虚拟文档和普通文件采用不同路径 | 给本地文件增加通用文档控制器，统一脏状态、保存、撤销和关闭。保留二进制保护，新增由宿主控制的字节流保存路径 |

### 后续编辑功能的目标体验

1. 安装表格插件后，右键 `orders.xlsx` 选择「打开方式 → 工作簿」。可以设为当前工作区的默认方式。安装本身不抢占已有默认值。
2. 双击单元格、粘贴矩形区域、撤销和保存都发生在普通文件标签中。标签上的未保存标记、关闭确认、分栏和快捷键沿用 Gode。
3. 插件不支持某个工作簿时，显示原因并提供内置预览。插件失联时，未保存的文件进入恢复流程，禁止将预览文本或空内容写回。
4. 以后要增加 `.ods`，只在插件中增加选择器、格式适配器和测试。前提是它可以用现有的网格或自定义页面表达交互。

## 2. 注册与协商

### 2.1 静态贡献点

清单保留 `gode-plugin.json` 的 `engines.protocol: 1` 和 `runtime.kind: "stdio-rpc"`。宿主扫描清单即可列出入口，第一次实际打开才启动进程。纯声明式包不能注册需要运行时代码的提供者。

仅当使用以下五个新字段之一时启用严格扩展校验。此时必须显式声明协议号，至少提供一个编辑器或面板。出现的编辑器、面板列表不得为空。新增对象拒绝未知字段、重复键与空值，旧字段继续使用 v1 解码规则。每个提供者按声明顺序选择渲染器，每种 `kind` 最多出现一次。语法合法但未协商的 `requires` 不会使整个插件无效。

文件编辑器须声明 `document:read`，声明 `access: "edit"` 时还需 `document:write`。任何 WebView 候选需要 `ui:webview`。工作区文件变更订阅需要 `workspace:read`。菜单、快捷键和订阅的重复判断分别使用 `location/target/command`、`target/规范化键位` 和 `topic/scope`。菜单和快捷键只能引用本插件的提供者与命令。

| 清单字段 | 最小契约 |
| --- | --- |
| `contributes.editors[]` | `id, title, extensions, source, access, renderers`。每项描述一个文件编辑器。输入类型为 `text` 或 `bytes`，访问上限为 `read` 或 `edit` |
| `contributes.panels[]` | `id, title, location, renderers`。位置可为 `sidebar`、`bottom`、`tab`，没有隐含的文件访问权 |
| `contributes.menus[]` | `location, target, command`。放到编辑器标题、上下文菜单、面板标题或文件树。文件树只在选中文件匹配目标编辑器时出现 |
| `contributes.keybindings[]` | `key, target, command`。仅目标视图聚焦时生效，经过现有按键映射，用户绑定优先，不能覆盖保存、撤销等保留操作 |
| `contributes.subscriptions[]` | `topic, scope`。仅注册允许的主题与资源范围，实例启动后再按授权激活 |

其中 `target` 指同一插件声明的编辑器或面板，`command` 引用已有 `contributes.commands`。局部 ID 在同一插件的编辑器和面板之间唯一，跨插件用 `pluginId/providerId`。重复 ID、悬空引用、位置与目标类型不匹配均在注册时报告。不可把任意字符串解释为 Gode 命令、表达式或脚本。

**表格插件的两个入口**使用同一个网格能力。完整可校验的清单见 [spreadsheet.json](plugin-extension/spreadsheet.json)。

```json
{
  "editors": [
    {
      "id": "delimited", "title": "分隔文本表格",
      "extensions": [".csv", ".tsv"], "source": "text", "access": "edit",
      "renderers": [{ "kind": "native", "requires": ["ui.grid/1"] }]
    },
    {
      "id": "workbook", "title": "工作簿",
      "extensions": [".xlsx"], "source": "bytes", "access": "edit",
      "renderers": [{ "kind": "native", "requires": ["ui.grid/1"] }]
    }
  ]
}
```

[配置编辑器](plugin-extension/properties.json)只用原生表单、菜单和侧栏参考面板。[矢量画布](plugin-extension/canvas.json)需要自定义交互，使用插件包内的 WebView 页面。清单是协议样例，未附可执行文件。配套 [JSON Schema](plugin-extension/manifest.schema.json) 仅约束新增字段，仍需 v1 的清单、平台入口、授权与跨引用检查。

选择器按文件名小写后做完整后缀匹配，支持 `.tar.gz` 等多段后缀，不允许通配符、绝对路径或正则。决策顺序为本次明确选择、工作区默认、用户默认、内置行为。默认映射先取最长匹配后缀，映射值为完整提供者 ID。多个插件命中时在「打开方式」全部列出，按后缀长度和完整 ID 稳定排序。没有默认值时不按安装顺序自动选插件。配置失效时回到内置行为并解释原因。插件中心重载后按当前注册表重算入口，不扫描或启动全部工作区文件。

### 2.2 能力与授权

`plugin/initialize` 的 `InitParams` 增加可选 `hostCapabilities: string[]`，`InitResult` 增加可选 `capabilities: string[]`。每个字符串是完整的能力名和主版本，例如 `ui.grid/1`。宿主取交集，不能根据更高版本号推导向下兼容。能力决定能否表达操作，权限决定能否对该资源执行操作。

| 能力 | 何时必需 |
| --- | --- |
| `surface/1` | 所有新会话，包含基本生命周期、视图、事件和取消 |
| `surface.providers/1` | 可选。进程在初始化时返回已注册的编辑器和面板，允许宿主在没有活动文档时检查入口 |
| `editor/1` | 文件编辑器，含快照输入、事务、撤销与保存 |
| `panel/1` | 无文件面板 |
| `ui.native/1` | 声明式基础控件 |
| `ui.grid/1` | 可编辑虚拟表格，依赖 `ui.native/1` |
| `ui.webview/1` | 插件自带的离线页面 |
| `menus/1`、`keybindings/1` | 各自独立协商，缺失时隐藏对应入口，命令仍可从命令面板调用 |
| `events/1` | 订阅受限的宿主状态通知。未协商时照常响应用户请求，不发送订阅通知 |
| `workspace.pick/1`、`workspace.list/1`、`storage/1` | 可选宿主服务，分别开放选择额外资源、列出授权目录与插件私有存储。首版表格编辑不依赖这些能力 |
| `action/1` | 可选宿主服务，允许原生按钮通过 `plugin.action` 效果安全派发插件 `action/execute` 动作（如触发 AI、工作流、虚拟文档与外链） |

- 按清单顺序选择首个可用渲染器。`native` 隐含 `ui.native/1`，`webview` 隐含 `ui.webview/1`，每个渲染器的 `requires` 必须全部满足。未知能力仅淘汰依赖它的候选。WebView 还需系统支持、资源校验通过和单独授权。没有可用候选时不发送文件。
- 新增权限 `document:read`、`document:write`、`ui:webview` 和 `storage:read-write`。使用[已授予权限](../internal/plugins/manager.go)与清单声明的交集。市场安装记录缺失时，新能力默认不授权。开发插件也要经过信任确认。文件授权绑定插件、工作区、文档和会话，不能拿旧的 `workspace:read` 自动换取写入权限。
- 无文档读权限则不可打开。缺写权限、外部只读文件或用户选择只读时，宿主只发 `mode: "read"`，禁止编辑事件和保存。插件不能支持只读时可拒绝打开。面板不会随焦点变化自动收到当前文件。
- 新旧双方任一缺少能力列表，按原 v1 运行，不试探调用新方法。新宿主校验握手返回的协议版本。老插件遗漏版本时只走旧路径。仅依赖新界面的插件在发版时把首个支持版本写入 `engines.gode` 与市场 `minGodeVersion`，并在初始化时检测能力。示例不虚构尚未发布的最低版本。旧宿主可能忽略未知清单字段，插件不能依靠清单自动获得权限。
- 保留 `action/execute`。菜单调用可附加 `context: {providerId, sessionId?, viewId?, documentId?}`，只传宿主签发的标识。结果可选 `openSurface: {providerId}` 请求打开本插件面板或为本次选中的文件启动匹配编辑器，宿主重做权限和选择器校验。已有 `openDocumentUri` 仍表示虚拟文档，禁止用它传本地路径来代替授权。`ViewItem`、`LinkedItem` 与 `ScheduleTask` 可附带可选 `clickAction` 字段（保留 `documentUri` 兼容旧宿主），支持点击直连 `action/execute`（如聚焦面板）。宿主对 `openUrl` 与侧栏 `open_browser` 强制校验仅允许 `http`/`https` 绝对地址。

### 2.3 可选的运行时入口清单

只有在双方协商 `surface.providers/1` 时，宿主才读取初始化结果中的 `surfaceProviders`。键为清单中对应编辑器或面板的本地 ID。值的四个布尔字段默认均为 `false`。`panel` 区分面板与文件编辑器，另外三个字段分别表示实现了原生控件、网格和页面。以下是一个初始化结果片段。

```json
{
  "capabilities": ["surface/1", "surface.providers/1", "editor/1", "panel/1", "ui.native/1", "ui.grid/1"],
  "surfaceProviders": {
    "delimited": {"native": true, "grid": true},
    "guide": {"panel": true, "native": true}
  }
}
```

SDK 根据注册函数自动生成入口清单。宿主按入口缩小进程的已协商能力，`guide` 不能借用 `delimited` 的网格。每个入口仍需通过宿主支持、清单要求及权限校验。已协商却缺失本地 ID、类型不符或没有可用渲染器时，拒绝该入口。开发热加载会在发布前核对当前平台支持的所有已声明入口。旧进程未协商该能力时，仍通过 `surface/open` 核对。市场摘要仅用于下载前的静态判断。

## 3. 会话、数据和消息

沿用 [transport.go](../pkg/godeplugin/transport.go) 的 JSON-RPC 2.0 和 `Content-Length`，每条消息上限仍为 32 MiB。示例中的一个 JSON 对象对应一个帧，数组只用于把一次会话存在同一个文件中。请求 ID 继续使用宿主递增数字。新方法需要返回协议错误时，SDK 保留业务错误码，不能全部包装成 `-32603`。

### 3.1 标识与状态

| 字段 | 签发方和含义 |
| --- | --- |
| `documentId` | 宿主给已解析、获准打开的资源签发的不透明标识，绑定工作区和文件身份，不能自行拼接路径 |
| `sessionId` | 宿主为某提供者和一份文档模型创建的唯一会话，绑定进程代次。进程重启或文档重载后换新 |
| `viewId` | 宿主给一个可见实例的标识。两个分栏共享模型和撤销栈，各有选择、滚动、筛选及当前工作表 |
| `revision` | 插件确认的文档操作序号，初始为 0。每次成功修改、撤销、重做各加 1，失败和纯视图操作不变 |
| `stateId` | 插件的历史状态标识。撤销回原状态会重用原 ID。不同编辑分支即使操作序号相同也不能混用状态 |
| `viewVersion` | 插件给每个视图的布局和查询映射版本，初始为 1。切表、排序、筛选或重建控件树后增加 |
| `opId`、`saveId` | 宿主为一次逻辑操作或输出事务签发的唯一 ID。网络或进程通信重试使用原值，不复用 JSON-RPC ID |

宿主以规范化文件身份保证同一文档最多有一个可写模型。一个会话可以挂多个视图。跨窗口重复打开时，共用文档服务或将第二份设为只读。外部应用修改文件还需在保存时检查。所有计数使用非负安全整数，字符串 ID 只对绑定的实例和代次有效。

```text
打开 → 传入快照 → 就绪 → 编辑 → 有未保存更改 → 准备输出 → 宿主提交 → 就绪
                         ↑                  │
                         └── 冲突、写入失败 ──┘
任意活动状态 → 进程退出 → 恢复或另存副本
最后一个视图关闭 → 处理未保存更改 → 释放会话
```

宿主记录 `savedStateId` 与磁盘基线，按 `stateId != savedStateId` 判定已确认的修改。界面还有未提交的输入或待确认操作时，关闭和保存同样需要等待。撤销回保存点消除脏标记，但操作序号仍向前走。面板只有视图状态，不接受文件修改或保存请求。

### 3.2 方法表

下表是 `surface/1` 与 `editor/1` 的约定。所有方法由宿主调用，参数都带 `sessionId`。`View` 代表额外携带 `viewId`，`State` 代表 `revision, stateId, canUndo, canRedo`。问号表示可省略。实际 JSON 使用小驼峰，完整消息见 [csv-session.json](plugin-extension/csv-session.json)。

| 方法 | 其他入参 | 成功结果 |
| --- | --- | --- |
| `surface/open` | `providerId, mode, renderer, source?` | 文件返回 `status=loading`，面板直接返回 `status=ready` 与 State |
| `surface/load` | `offset, data, last` | `nextOffset, status`。最后一块校验成功后返回 `ready` 与 State |
| `surface/view` | View、`revision` | 首次调用挂载视图，后续调用取完整视图。返回 `revision, viewVersion, root`。离线页面的数据在 `root.props.data` |
| `surface/query` | View、`revision, viewVersion, nodeId, row, col, rows, cols` | 回显会话、视图、两个版本和节点，返回 `totalRows, totalCols, columns, rows` |
| `surface/event` | View、`opId, baseRevision, viewVersion, type, nodeId?, payload?` | State、`opId, refresh, viewVersion?, effects?`。整次事件原子成功或失败 |
| `surface/status` | `opId?` | 当前 State。查指定操作时附 `operation`，取 `applied`、`rejected`、`pending` 或 `unknown` |
| `surface/prepareSave` | `saveId, revision, purpose` | 冻结输出，返回 `saveId, revision, stateId, size, sha256` |
| `surface/readOutput` | `saveId, offset, length` | `offset, data, eof`。可按相同偏移重读，不改变模型 |
| `surface/finishSave` | `saveId, outcome, sha256?` | `{ "ok": true }`，记录结果并释放输出。重复提交相同结论幂等 |
| `surface/detach` | View | `{ "ok": true }`，释放该视图及其请求 |
| `surface/close` | `reason` | `{ "ok": true }`，释放会话。原因包括 `clean`、`discard`、`reload`、`disable`、`error` |

- 编辑器 `mode` 取 `read` 或 `edit`，面板取 `panel`。`renderer` 是选定的 `native` 或 `webview`。`source` 含 `documentId, name, kind, size, sha256`。只给文件名和不可变快照，不传可写绝对路径。面板省略 `source`。
- `data` 是标准 Base64，偏移和大小均以解码后的字节计，摘要为完整字节流的 SHA-256 小写十六进制。单块建议上限 512 KiB。按确认偏移顺序发送，空文件也要发送空的最后一块。相同偏移和数据的重试返回原确认，错位或哈希不符中止载入。大文件可以先写入各自受限的临时存储，避免在消息或内存中放整份工作簿。
- 宿主按会话串行派发修改操作。插件仅接受当前 `baseRevision` 与 `viewVersion`，对已确认的同一 `opId` 和同一负载返回原结果，其他负载复用 ID 属于错误。先检查幂等记录，再检查版本。读操作可并行，只能读取一致的快照。
- `refresh` 为 `none`、`data` 或 `view`。内容改变时，所有分栏按新 `revision` 作废旧数据。结构改变时重新获取视图。纯筛选仅使当前视图的映射失效。响应落地前核对进程代次、会话、视图、文档版本和视图版本。同一请求槽位只接受最新序号。
- SDK 保存有界操作结果。超时先查 `surface/status`。已应用的操作重新获取视图，明确拒绝的操作回滚输入，仍运行的操作继续等待。遇到 `unknown` 或进程换代时停止写操作并恢复，禁止把不确定的操作当成失败再执行一遍。

### 3.3 原生视图和事件

`root` 是控件树。每个节点含视图内稳定的 `id`、已协商的 `type`、按类型校验的 `props`、可选 `children` 和 `events`。宿主按节点 ID 保持焦点与滚动位置。第一版在结构改变后重新获取结构树，行数据单独分页。视图与业务模型之间没有 MyGo 指针或可执行代码。

| 控件 | 主要属性 | 可以上报的事件 |
| --- | --- | --- |
| `column`、`row` | `gap`、`padding`、`grow`，子节点顺序决定布局 | 无 |
| `text`、`button` | `text`、`tone`、`disabled` | 按钮支持 `activate` |
| `input`、`select`、`toggle` | `label`、`value`、`options`、`readOnly` | `change`，文本在确认或失焦时提交 |
| `tabs` | `items: [{id,title}]`、`selected` | `select`，负载是选中 ID |
| `grid` | `editable`、`selection`、`frozenRows`、`frozenCols` | `grid.edit`、`grid.sort`、`grid.filter` 等已声明的事件 |

`button` 事件只携带当前控件 ID 和点击上下文，插件按 ID 实现插入列、格式化、导出等操作。宿主不解析业务命令名称。插件不能从属性里指定任意函数、宿主路径或回调 URL。控件树建议限制为 2,000 个节点、32 层、编码后 1 MiB。重复 ID、未知必需控件或非法事件使本次视图构建失败，避免遗漏重要字段后仍允许编辑。

例如配置插件可返回以下原生视图。点击保存仍使用文件会话的统一事务。

```json
{
  "id": "settings",
  "type": "column",
  "props": { "gap": 8 },
  "children": [
    { "id": "port", "type": "input", "props": { "label": "端口", "value": "8080" }, "events": ["change"] },
    { "id": "enabled", "type": "toggle", "props": { "label": "启用", "value": true }, "events": ["change"] }
  ]
}
```

#### 网格契约

- 清单为选定的原生渲染器声明 `requires: ["ui.grid/1"]`，SDK 用 `RegisterGridEditor` 注册。只有握手确认且当前提供者已声明时才挂载网格。同一包中的普通表单可以继续用 `RegisterEditor`。控件属性为 `editable`、`sortColumn`、`sortDirection`、`filter`，另有通用的 `label`、`disabled` 和 `readOnly`。
- `row` 和 `col` 是从零开始的视图位置，`rows` 和 `cols` 是请求数量。每页最多 200 行、64 列和 2 MiB 编码负载。宿主按 64 行 × 16 列分块，只为与视口相交的块发起浏览查询。每视图最多两个并发请求，缓存最多 12 页。超出字节预算时缩小请求范围，单格超限返回明确错误，禁止截断后覆盖。复制粘贴可以单独补查选区尚未加载的部分。
- 页面回显 `sessionId, viewId, nodeId, revision, viewVersion`，返回 `totalRows, totalCols`。页尾按总量裁剪，行列和单元格必须构成完整矩形，空数组使用 `[]`。同一映射中的 ID 需与其他缓存页一致。
- 列返回 `id, title`，行返回 `id, cells`。单元格含 `columnId, kind, value` 和可选 `display, readOnly, tone, tip`。值使用字符串表示，`kind` 可为 `blank, text, number, boolean, date, formula`。保留长整数、前导零、原始表达式与显示值的区别。宿主不计算公式，不把粘贴文本自动升级为公式。
- `grid.edit` 的 `payload.edits` 是 `{rowId,columnId,kind,value}` 数组。按稳定 ID 写入，禁止使用排序后的行号回写。切换工作表后即使列位置相同也要换 `viewVersion`。同一事件内重复坐标、失效 ID 或只读单元格使整批失败，返回首个错误位置。一次矩形粘贴只生成一个撤销点。
- `grid.sort` 传 `columnId, direction`，方向为 `asc`、`desc` 或 `none`。`grid.filter` 传 `query`。两者只改变视图，不能修改文档。映射变化时须返回 `refresh: "view"` 并递增视图版本。普通内容变更若映射不变，可返回 `refresh: "data"`，发起方直接查询新文档版本，其他分栏先确认自身映射。撤销与重做由宿主发起，插件维护模型级历史。
- `grid.insertRow` 与 `grid.insertColumn` 携带稳定的 `rowId` 或 `columnId` 和 `position`（`before` 或 `after`）。空轴可以省略锚点。新增列可指定 `title`。`grid.deleteRow`、`grid.deleteColumn` 只传对应 ID，`grid.renameColumn` 传 `columnId, title`。插件验证锚点，分配不复用的新 ID，并使受影响的分栏重新取视图。
- 首版将单次粘贴限制在 10,000 格和 2 MiB 以内。大批量另行协商分块事务，未协商时明确拒绝，禁止拆成多个部分成功的操作。

## 4. 保存、外部变更与恢复

宿主为每份文件维护磁盘基线、编辑器状态和保存点。所有保存入口，包括快捷键、保存全部、关闭确认和自动保存，都经过同一个控制器。禁用文本编辑器对插件二进制文件的格式化、LSP 同步和文本写入。手动保存先交付，自动保存只在支持稳定序列化和恢复后开放。

### 4.1 提交步骤

1. 宿主提交仍在编辑的单元格，等待已派发修改完成并校验写权限。对文档加保存锁，首版冻结写操作，允许读取。记录当前 `revision`、`stateId` 和目标文件基线。
2. 发 `surface/prepareSave`。插件冻结一份完整输出并报告长度、摘要与对应版本。宿主核对版本和配额。插件判断不能保真写回时返回错误，原文件不变。
3. 宿主用 `surface/readOutput` 分块读取，校验偏移、长度、末块及摘要。阶段 B 单块最多 512 KiB，单文档最多 64 MiB。SDK 使用私有临时文件，宿主在有大小上限的内存中核对完整输出，再写入目标目录的独立临时文件。发生取消、磁盘满或插件退出时清理未提交的输出，保留脏状态。
4. 替换前再次解析目标、校验文件身份、工作区边界、只读状态、授权和磁盘基线。基线包含打开时的文件身份与内容摘要，时间戳和长度仅作快速筛选。检测到外部变化时停止，提供比较、重新载入或另存副本。不得默默覆盖。
5. 宿主保留必要文件属性，刷新临时文件并用平台支持的同目录原子替换提交。不能安全替换时保留原文件并报告原因。原子替换只能避免暴露半写文件，无法单独保证与其他进程之间的条件写入。实现时应配合文件协调或锁，并在最终提交点复核基线。
6. 替换成功后更新文档保存点、文件摘要、预览缓存、文件监听和 Git 状态，最后通知 `surface/finishSave`。成功写盘后即使确认丢失，也按宿主保存记录和磁盘摘要对账，禁止再次盲写。任何分支都释放保存锁。

| `purpose` | `outcome` | 影响 |
| --- | --- | --- |
| `save` | `committed` | 更新当前文件与保存点 |
| `copy` | `exported` | 用户通过宿主选择另一目标。原文件仍保留未保存状态 |
| `backup` | `backedUp` | 存入宿主私有恢复区域，不改变保存点 |
| 任意 | `aborted` | 本次未提交，释放输出，脏状态不变 |

### 4.2 编辑所有权

阶段 B 仅开放工作区内可解析到真实挂载根目录的普通文件。外部依赖和虚拟文档保持内置处理。写入时 Gode 使用文件与路径锁协调窗口和进程，同目录暂存后替换目标，保留普通权限位。外部程序若忽略锁，最终校验和替换之间仍有竞争窗口。恢复文件位于 `~/.config/gode/editor-recovery/`，`~/.config/gode/editor-locks/` 保留空锁文件以稳定文件身份。恢复内容含完整文档，应按源文件敏感程度保护本机用户目录。

- **文本。** `text` 使用完整 UTF-8 快照，包括 BOM 和换行。先处理已有未保存的源码修改，再向插件移交写权。切换回源码前完成保存或由用户明确放弃。首版不允许两个独立的写入者。成功后将完整文本同步给 `Document.Buffer` 和 `Original`，重新建立文本侧历史基线。CSV 插件负责分隔符、空字段、引号、换行和行尾格式。遇到不能无损转换的编码，保留只读或显式导出。
- **二进制。** `bytes` 使用完整、未转码的源字节。XLSX 插件维护原始工作簿和修改记录，按工作表身份和原始坐标更新。禁止从 `SpreadsheetSheet.Rows` 反向重建工作簿。已有预览可能截断，还会将字段变为显示字符串。默认不编辑 `.xlsm`、受保护或加密文件。未验证的公式、样式、合并区域、图表、外部链接等内容无法保留时，拒绝覆盖原件。另存必须说明可能丢失的内容。
- **并发写入。** 文件引擎同时服务普通编辑器、Diff、MCP 和 AI。插件持有写权时，其他入口必须经过文档协调器。首版拒绝冲突写入，读取时明确给出磁盘版本或可用的已确认快照。文件系统监听到外部变更时，干净会话可以关闭并重开，脏会话进入冲突状态。改名、删除、工作区切换或权限撤销使旧资源授权失效。
- **恢复。** 宿主在确认修改后合并生成带校验的恢复副本，记录插件版本、源基线、对应的 `stateId` 与快照格式。恢复时启动新会话并保持脏标记，不能把恢复内容误认为磁盘基线。快照未完成前发生崩溃只保证恢复到最后一次成功备份，应显示时间与可能缺失的更改。没有可靠备份时禁止静默热重载、卸载或丢弃编辑。用户确认保存或丢弃后清理恢复数据。

### 4.3 错误与方向

保留 JSON-RPC 标准错误。新增应用错误使用现有 `RPCError.Code` 和 `Message`。可选 `error.data` 只传结构化位置或版本，旧端忽略。宿主用错误码选择交互，不匹配字符串。以下为本提案保留的范围。

| 错误码 | 含义与处理 |
| --- | --- |
| `-32040` | 能力、格式或操作不支持。干净会话可换候选，脏会话必须先保存或恢复 |
| `-32041` | 文档或视图版本过期。获取当前状态和数据，不自动将旧输入套用到新行 |
| `-32042` | 无权限、文档只读或授权失效。停止写入并说明原因 |
| `-32043` | 业务校验失败。保留输入，标出节点、行列或字段 |
| `-32044` | 请求、文件、树或输出超限。不得用截断内容保存 |
| `-32045` | 会话、视图或保存事务失效。旧连接的结果全部丢弃 |
| `-32046` | 不能无损序列化。原件保持不变，允许明确选择导出 |
| `-32047` | 操作取消。结果未知时先查状态 |
| `-32048` | 宿主检测到外部写入冲突。中止提交并保留未保存版本 |
| `-32049` | 查询并发或队列已满。宿主在原有超时内限次重试同一范围，禁止因此拆小页面或重复修改 |

仅宿主发带 ID 的请求。插件发通知时不能带 ID。宿主读循环先区分 `method` 与 `result/error`，禁止把插件发来的请求误配到待完成的调用。SDK 收到 `$/cancelRequest` 通知时按请求 ID 取消对应上下文。超时不代表插件没有执行写操作。视图关闭后丢弃所有未完成查询，文档关闭前处理完写操作和输出事务。

### 离线页面与工具面板

`RegisterPanel` 注册原生无文件面板，`RegisterSurface` 可为同一提供者开启多种渲染器。面板使用 `mode: "panel"`，直接返回 `ready`，不接收 `surface/load`。面板的 `revision` 固定为 0，不能保存文件、撤销或重做。交互变化使用 `viewVersion` 和 `refresh` 表示。点击入口前不启动子进程。菜单与快捷键只传当前提供者的上下文。文件树上的命令只获得提供者 ID，选中的路径留在宿主中。

```json
{
  "revision": 2, "viewVersion": 3,
  "root": {
    "id": "page", "type": "webview", "events": ["message"],
    "props": { "data": { "title": "项目关系图", "nodes": [] } }
  }
}
```

- 清单的 `renderer.entry` 是 `ui/` 下的 HTML，`renderer.resources` 枚举该提供者所需的 JS、CSS、JSON、图片、字体。入口加资源全包最多 128 个文件，单文件 4 MiB，总量 16 MiB。路径和类型限制见[清单 Schema](plugin-extension/manifest.schema.json)。禁止链接、目录枚举和路径跳转。安装时同时记录归档摘要和贡献声明、资源名与文件内容的组合摘要。页面从打开时核对过的内存快照取资源。
- 页面使用 `<script src="/_gode/bridge.js" defer></script>`，再按顺序加载插件脚本。通过 `window.gode.subscribe(fn)` 接收当前状态及后续发布，返回取消监听函数。状态包含 `seq, revision, viewVersion, dark, locale, readOnly, busy, data`，不携带宿主路径、凭据、插件 ID 或会话 ID。样例中的 `title` 和 `nodes` 是插件业务字段。
- `window.gode.postMessage(object)` 只向本页 `POST /_gode/event` 提交 `{type:"message",seq,revision,viewVersion,payload}`。正文必须为 JSON，含信封最多 64 KiB。只允许根节点声明的 `message`，禁止后台服务、任意 RPC 和直接保存。返回 `true` 表示进入宿主队列，最终内容以随后发布的状态为准。只读页不接收修改。
- [页面路由](../internal/pluginweb/bridge.go)用 MyGo 的 `CallerPage` 和本次挂载的随机来源同时验证请求。发布新状态后旧序号失效。每页单独使用非持久化会话、`Untrusted`、CSP 与内容过滤规则。导航、跨页请求、远程脚本和网络访问默认拒绝。关闭或重载页面时撤销路由并销毁 WebView，重新挂载从插件已确认的模型开始。
- 隐藏没有草稿的分栏时销毁页面。已向宿主报告草稿的分栏保留原输入框，暂停模型读取、页面事件和视口写入。重新显示后宿主以新序号恢复通信。任一分栏仍有草稿时，用户需要先确认或取消输入，再保存、撤销或切换插件版本。关闭标签与退出应用进入未保存提示。

### 4.4 可选的宿主服务与事件

基础编辑会话不要求以下扩展。双方协商相应能力后，才允许在 `surface/event` 结果中附加 `effects: [{id,type,...}]`。每个效果绑定原操作与视图，宿主对 `sessionId + opId + id` 去重并检查是否来自未过期的用户操作。宿主在释放事件锁后才执行，插件不得阻塞当前请求等待结果。

| 方法 | 方向和主要字段 |
| --- | --- |
| `surface/effectResult` | 宿主请求。含 `sessionId, viewId, opId, effectId, status, result?`。插件只确认接收，返回 `{ "ok": true }`。后续文档修改必须经过新事件与版本检查 |
| `plugin/subscriptions` | 宿主通知。含 `subscriptions: [{subscriptionId,topic,scope,scopeId}]`，整体替换实例的生效订阅 |
| `workspace/event` | 宿主通知。含 `subscriptionId, seq, topic, scopeId, origin, payload, resync?`。不能作为保存完成回执 |
| `surface/invalidate` | 插件通知。含 `sessionId, viewId?, revision, refresh`，只允许 `data` 和 `view` 两种刷新 |
| `$/cancelRequest` | 宿主通知。含 `id`，指向同一实例的原始 JSON-RPC 请求 |

本阶段仅允许已声明原生按钮的 `activate` 提交服务请求。一次最多 4 个，合计 64 KiB，ID 不得重复。宿主保存绑定当前会话、操作、视图和版本的一次性请求，10 秒内开始处理。选择器独占本次请求。回执状态为 `ok`、`denied`、`cancelled` 或 `failed`。SDK 的 `EffectReceiver` 处理结果后宿主刷新视图，回执不携带后续请求。

| 请求 | 授权与约束 | 成功结果 |
| --- | --- | --- |
| `workspace.list` | `workspace:read`。不带参数列出工作区根目录。之后使用 `rootId` 和相对目录 `path`，可传 `cursor` 和 `limit`，默认 50 项，最多 100 项。单目录超过 50,000 项拒绝扫描。跳过隐藏项、非普通项和符号链接 | `entries[]` 返回 `id, name, kind, size?`，有下一页时返回 `next`。仅元信息 |
| `workspace.pick` | `document:read`。要求 `mode: "read"` 和 1 至 16 个扩展名。系统选择器确认后，重新校验目录、文件身份和本插件的后缀匹配 | 返回不透明 ID、名称、类型与大小。宿主在 30 秒内消费一次选择，在独立只读标签复用 `surface/open` 和分块快照。没有按 ID 任意读写的接口 |
| `storage.get`、`storage.set`、`storage.delete` | `storage:read-write`。按插件和工作区隔离，键符合本地 ID 规则。单个字符串最多 8 KiB，最多 256 键，序列化合计 64 KiB | `found`、`value?`。个人偏好保存在插件私有目录。禁止存放凭据 |
| `plugin.action` | 需协商 `action/1`，仅限原生 `button` 的 `activate` 触发。`actionId` 非空、无首尾空白与控制字符、≤ 128 字节；`payload` ≤ 4 KiB；`documentUri` ≤ 1 KiB；均须合法 UTF-8。宿主交由标准 `action/execute` 链路执行权限与 `http`/`https` 外链校验 | `{ "ok": true }`（动作本身由宿主异步派发） |

[订阅服务](../internal/plugins/surface_events.go)在视图成功挂载后下发订阅。窗口、工作区与文档范围独立，目录变化只提示 `changed`，文档事件提供不透明标识和版本。相同主题和范围的通知可在 100 毫秒内合并，队列最多 256 项。写入前再校验订阅代次，溢出或序号跳跃时以 `resync` 提醒重新读取状态。关闭最后一个视图取消订阅。主项目变化后更换扩展进程。附加目录变化撤销原有工作区授权和面板，仍然挂载的文件保留编辑历史。

## 5. 一次可以手工复核的编辑

[完整交互记录](plugin-extension/csv-session.json) 从初始化开始，包含 15 对请求与响应。宿主加载 `stock.csv` 的 17 个字节，保留 CRLF，修改第二列，模拟一次并发冲突，再撤销、重做、保存和关闭。

| 操作 | 文档版本 | 状态 ID | 宿主是否标脏 |
| --- | --- | --- | --- |
| 载入两行 CSV | 0 | `a` | 否 |
| 将 Tea 的数量从 2 改为 3 | 1 | `b` | 是 |
| 另一个操作仍按版本 0 提交 4，返回 `-32041` | 1 | `b` | 是 |
| 撤销 | 2 | `a` | 否 |
| 重做 | 3 | `b` | 是 |
| 宿主校验并写入成功 | 3 | `b` | 否 |

验收要同时检查内容、保存点与行身份。将同一份表格排序后改第一行，落盘必须命中当前可见行的稳定 ID。把输入换成多工作表 XLSX 时，方法和保存流程不变，只替换提供者、源类型、视图结构和字节流。

## 开发包、市场和兼容性

`gode plugin validate` 读取当前平台入口、原始清单及其中声明的离线资源，输出开发构建摘要和各入口的渲染选择。市场包用整个归档文件的 SHA-256。两种摘要的输入不同。开发构建授权绑定目录、标识、构建摘要与本窗口，不写入市场安装记录。

市场的每个版本可带 `capabilityProfile`。该值由 [Manifest.CapabilityProfile](../pkg/godeplugin/compatibility.go) 生成。`providers` 数组中每项的 `point` 为 `editor` 或 `panel`，`id` 为插件内标识，`alternatives` 中每一组代表一个候选渲染器所需的全部能力。保留候选顺序，每组去重并排序。缺少可选摘要的旧索引仍能读取。下载后按实际清单重新计算，声明与内容不一致则终止安装。协议版本、最低宿主版本、可用平台、权限差异和摘要分别校验。静态能力摘要不授予文件访问权。

混合包的 `legacy` 保留 v1 侧栏、状态栏、URL 处理、设置操作及未被扩展菜单或快捷键绑定的独立命令。只有扩展关联命令的插件不能凭此绕过能力要求。已声明的扩展全部不可用时，仍可使用独立的 v1 入口。

`gode plugin test` 在临时目录中读取 [gode-plugin.test.json](../examples/plugins/properties/gode-plugin.test.json) 的 `cases`，每项按 `providerId` 和 `sample` 选择一个包根目录下的普通文件。可指定一次 `event`、页面专用的 `webEvent` 或定位一个可写单元格的 `cell`。回放经过已有 `surface/*` 请求，保留协议 1。测试用的样例、回放文件及构建脚本不进入开发进程的程序目录。

页面桥接通过 `setViewState(object)` 和 `setDraft(boolean)` 暂存分栏状态及未提交标志。单次请求含信封上限 8 KiB，仅传非敏感的视口和选择信息。旧序号写入被拒绝时，桥接在下一轮发布时带上最新视口。视口格式或大小不合规时单独发送草稿标志。该信息不写入文件、不进入插件 RPC。忙碌页面只有在专门的刷新检查中可提交最后一份状态。超时或存在输入时保留现有页面。页面进程异常退出后只能恢复已确认备份，无法从草稿标志还原未提交的文字。详见[审查复验](plugin-extension/stage-f-review.md)。

两端分别回放[相同的 15 对请求与响应](../pkg/godeplugin/testdata/csv-session.json)和[兼容矩阵](../pkg/godeplugin/testdata/compatibility.json)。流程与验收边界见[平台 v2 方案](gode-plugin-platform-v2.md)。
