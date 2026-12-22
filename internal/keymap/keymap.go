package keymap

import (
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
)

// ActionID uses JetBrains IntelliJ/GoLand canonical action IDs so importing
// JetBrains keymaps/*.xml maps 1:1 without brittle translation tables.
type ActionID string

const (
	// Navigation
	ActionGotoDeclaration     ActionID = "GotoDeclaration"
	ActionGotoImplementation  ActionID = "GotoImplementation"
	ActionGotoTypeDeclaration ActionID = "GotoTypeDeclaration"
	ActionGotoTest            ActionID = "GotoTest"
	ActionFindUsages          ActionID = "FindUsages"
	ActionCallHierarchy       ActionID = "CallHierarchy"
	ActionTypeHierarchy       ActionID = "TypeHierarchy"
	ActionBack                ActionID = "Back"
	ActionForward             ActionID = "Forward"
	ActionLastEditLocation    ActionID = "JumpToLastChange"
	ActionSearchEverywhere    ActionID = "SearchEverywhere"
	ActionCommandPalette      ActionID = "CommandPalette"
	ActionFileStructure       ActionID = "FileStructurePopup"
	ActionGotoSymbol          ActionID = "GotoSymbol"
	ActionQuickDefinition     ActionID = "QuickImplementations"
	ActionGotoLine            ActionID = "GotoLine"
	ActionSelectInTree        ActionID = "SelectInProjectView"
	ActionPrevMethod          ActionID = "MethodUp"
	ActionNextMethod          ActionID = "MethodDown"
	ActionNextError           ActionID = "GotoNextError"
	ActionPrevError           ActionID = "GotoPreviousError"
	ActionPrevTab             ActionID = "PreviousTab"
	ActionNextTab             ActionID = "NextTab"
	ActionMoveToBracket       ActionID = "EditorMatchBrace"
	ActionToggleBookmark      ActionID = "ToggleBookmark"
	ActionShowBookmarks       ActionID = "ShowBookmarks"

	// Search & Replace
	ActionFind          ActionID = "Find"
	ActionReplace       ActionID = "Replace"
	ActionFindNext      ActionID = "FindNext"
	ActionFindPrev      ActionID = "FindPrevious"
	ActionFindInPath    ActionID = "FindInPath"
	ActionReplaceInPath ActionID = "ReplaceInPath"

	// Editing & Folding
	ActionDuplicateLine      ActionID = "EditorDuplicate"
	ActionDeleteLine         ActionID = "EditorDeleteLine"
	ActionToggleLineComment  ActionID = "CommentByLineComment"
	ActionToggleBlockComment ActionID = "CommentByBlockComment"
	ActionExtendSelection    ActionID = "EditorSelectWord"
	ActionShrinkSelection    ActionID = "EditorUnselectWord"
	ActionMoveLineUp         ActionID = "MoveLineUp"
	ActionMoveLineDown       ActionID = "MoveLineDown"
	ActionMoveStatementUp    ActionID = "MoveStatementUp"
	ActionMoveStatementDown  ActionID = "MoveStatementDown"
	ActionStartNewLine       ActionID = "EditorStartNewLine"
	ActionStartNewLineBefore ActionID = "EditorStartNewLineBefore"
	ActionJoinLines          ActionID = "EditorJoinLines"
	ActionToggleCase         ActionID = "EditorToggleCase"
	ActionReformatCode       ActionID = "ReformatCode"
	ActionOptimizeImports    ActionID = "OptimizeImports"
	ActionCodeCompletion     ActionID = "CodeCompletion"
	ActionQuickDoc           ActionID = "QuickJavaDoc"
	ActionCollapseAll        ActionID = "CollapseAllRegions"
	ActionExpandAll          ActionID = "ExpandAllRegions"

	// Refactoring
	ActionRenameElement        ActionID = "RenameElement"
	ActionShowIntentionActions ActionID = "ShowIntentionActions"
	ActionGenerate             ActionID = "Generate"

	// Run & Debug
	ActionRunProject       ActionID = "Run"
	ActionDebugProject     ActionID = "Debug"
	ActionToggleBreakpoint ActionID = "ToggleLineBreakpoint"
	ActionViewBreakpoints  ActionID = "ViewBreakpoints"
	ActionResume           ActionID = "Resume"
	ActionStepOver         ActionID = "StepOver"
	ActionStepInto         ActionID = "StepInto"
	ActionSmartStepInto    ActionID = "SmartStepInto"
	ActionStepOut          ActionID = "StepOut"
	ActionStopDebug        ActionID = "Stop"

	// Git / VCS
	ActionCheckinProject ActionID = "CheckinProject"
	ActionGitLog         ActionID = "ActivateVersionControlToolWindow"
	ActionVcsPull        ActionID = "Vcs.UpdateProject"
	ActionVcsPush        ActionID = "Vcs.Push"
	ActionToggleDiff     ActionID = "Diff.ShowDiff"

	// Tool Windows
	ActionShowSettings      ActionID = "ShowSettings"
	ActionToggleSidebar     ActionID = "ToggleSidebar"
	ActionToggleDebugWindow ActionID = "ActivateDebugToolWindow"
	ActionToggleProblems    ActionID = "ActivateProblemsViewToolWindow"
	ActionToggleOutline     ActionID = "ActivateStructureToolWindow"
	ActionToggleBottomPanel ActionID = "ToggleBottomPanel"
	ActionToggleTerminal    ActionID = "ToggleTerminal"
	ActionHideAllWindows    ActionID = "HideAllWindows"
	ActionTabSwitcher       ActionID = "Switcher"

	// AI Agent
	ActionToggleAI          ActionID = "ToggleAIAgent"
	ActionSendSelectionToAI ActionID = "SendSelectionToAI"
	ActionInlineAIEdit      ActionID = "InlineAIEdit"
	ActionToggleAgents      ActionID = "ToggleAgentsSidebar"
	ActionDelegateAgent     ActionID = "DelegateParallelAgent"
)

// Binding describes a single shortcut entry shown in Settings → Keymap.
type Binding struct {
	ID       ActionID
	Label    string
	Category string
	Stroke   string // Normalized display stroke, e.g. "⌘B", "⇧⌘F", "⌥⌘["
}

// PresetInfo describes a built-in keymap preset.
type PresetInfo struct {
	ID   string
	Name string
}

// Presets returns all built-in keymap presets.
func Presets() []PresetInfo {
	return []PresetInfo{
		{ID: "idea", Name: "GoLand / IntelliJ IDEA (macOS)"},
		{ID: "winc", Name: "Winc 默认"},
		{ID: "vscode", Name: "VS Code (macOS)"},
	}
}

// PresetName returns the display name of preset id.
func PresetName(id string) string {
	for _, p := range Presets() {
		if p.ID == id {
			return p.Name
		}
	}
	return "GoLand / IntelliJ IDEA (macOS)"
}

// BaseBindings returns a fresh copy of the bindings for preset ("idea", "winc", "vscode").
func BaseBindings(preset string) []Binding {
	return baseBindingsForPlatform(preset, ui.Cmd == ui.Ctrl)
}

// baseBindingsForPlatform resolves preset defaults; on Linux/Windows
// (ctrlIsCmd, where ui.Cmd == ui.Ctrl) pcOverrides replaces the macOS strokes
// that would collide there.
func baseBindingsForPlatform(preset string, ctrlIsCmd bool) []Binding {
	var list []Binding
	switch preset {
	case "winc":
		list = []Binding{
			// 导航
			{ID: ActionGotoDeclaration, Label: "智能跳转到实现 / 定义", Category: "导航", Stroke: "⌘B"},
			{ID: ActionGotoImplementation, Label: "列出全部接口实现", Category: "导航", Stroke: "⇧⌘B"},
			{ID: ActionGotoTypeDeclaration, Label: "跳转到类型定义", Category: "导航", Stroke: "⌥⇧⌘B"},
			{ID: ActionGotoTest, Label: "在源码与测试文件间跳转", Category: "导航", Stroke: "⇧⌘T"},
			{ID: ActionFindUsages, Label: "查找所有用法 (Find Usages)", Category: "导航", Stroke: "⇧⌘U"},
			{ID: ActionCallHierarchy, Label: "调用层级 (Call Hierarchy)", Category: "导航", Stroke: "⌃⌥H"},
			{ID: ActionTypeHierarchy, Label: "类型层级 (Type Hierarchy)", Category: "导航", Stroke: "⌃H"},
			{ID: ActionBack, Label: "导航后退", Category: "导航", Stroke: "⌥⌘←"},
			{ID: ActionForward, Label: "导航前进", Category: "导航", Stroke: "⌥⌘→"},
			{ID: ActionLastEditLocation, Label: "跳转到上次编辑位置", Category: "导航", Stroke: "⇧⌘⌫"},
			{ID: ActionSearchEverywhere, Label: "快速打开文件", Category: "导航", Stroke: "⌘P"},
			{ID: ActionCommandPalette, Label: "命令面板 (Command Palette)", Category: "导航", Stroke: "⌘K"},
			{ID: ActionFileStructure, Label: "文件内符号结构", Category: "导航", Stroke: "⌘F12"},
			{ID: ActionGotoSymbol, Label: "全工程符号搜索", Category: "导航", Stroke: "⌥⌘O"},
			{ID: ActionQuickDefinition, Label: "快速定义预览", Category: "导航", Stroke: "⌥Space"},
			{ID: ActionGotoLine, Label: "跳转到指定行", Category: "导航", Stroke: "⌘L"},
			{ID: ActionSelectInTree, Label: "在文件树中定位当前文件", Category: "导航", Stroke: "⌥F1"},
			{ID: ActionPrevMethod, Label: "上一个函数 / 方法", Category: "导航", Stroke: "⌃↑"},
			{ID: ActionNextMethod, Label: "下一个函数 / 方法", Category: "导航", Stroke: "⌃↓"},
			{ID: ActionNextError, Label: "下一个错误 / 警告", Category: "导航", Stroke: "F2"},
			{ID: ActionPrevError, Label: "上一个错误 / 警告", Category: "导航", Stroke: "⇧F2"},
			{ID: ActionPrevTab, Label: "切换到左侧标签页", Category: "导航", Stroke: "⌃←"},
			{ID: ActionNextTab, Label: "切换到右侧标签页", Category: "导航", Stroke: "⌃→"},
			{ID: ActionMoveToBracket, Label: "跳转到匹配括号", Category: "导航", Stroke: "⌃M"},
			{ID: ActionToggleBookmark, Label: "添加 / 移除书签", Category: "导航", Stroke: "F3"},
			{ID: ActionShowBookmarks, Label: "显示全部书签", Category: "导航", Stroke: "⌘F3"},

			// 搜索
			{ID: ActionFind, Label: "文件内查找", Category: "搜索", Stroke: "⌘F"},
			{ID: ActionReplace, Label: "文件内替换", Category: "搜索", Stroke: "⌥⌘F"},
			{ID: ActionFindNext, Label: "查找下一个", Category: "搜索", Stroke: "⌘G"},
			{ID: ActionFindPrev, Label: "查找上一个", Category: "搜索", Stroke: "⇧⌘G"},
			{ID: ActionFindInPath, Label: "悬浮全局搜索", Category: "搜索", Stroke: "⇧⌘F"},
			{ID: ActionReplaceInPath, Label: "全局替换 (Replace in Files)", Category: "搜索", Stroke: "⇧⌘R"},

			// 编辑
			{ID: ActionDuplicateLine, Label: "复制当前行 / 选区", Category: "编辑", Stroke: "⇧⌘D"},
			{ID: ActionDeleteLine, Label: "删除当前行", Category: "编辑", Stroke: "⌃⇧K"},
			{ID: ActionToggleLineComment, Label: "切换行注释", Category: "编辑", Stroke: "⌘/"},
			{ID: ActionToggleBlockComment, Label: "切换块注释", Category: "编辑", Stroke: "⌥⌘/"},
			{ID: ActionExtendSelection, Label: "扩大语法选区", Category: "编辑", Stroke: "⌥↑"},
			{ID: ActionShrinkSelection, Label: "缩小语法选区", Category: "编辑", Stroke: "⌥↓"},
			{ID: ActionMoveLineUp, Label: "向上移动当前行", Category: "编辑", Stroke: "⌥⇧↑"},
			{ID: ActionMoveLineDown, Label: "向下移动当前行", Category: "编辑", Stroke: "⌥⇧↓"},
			{ID: ActionMoveStatementUp, Label: "向上移动语句块", Category: "编辑", Stroke: "⇧⌘↑"},
			{ID: ActionMoveStatementDown, Label: "向下移动语句块", Category: "编辑", Stroke: "⇧⌘↓"},
			{ID: ActionStartNewLine, Label: "在下方开启新行", Category: "编辑", Stroke: "⇧Enter"},
			{ID: ActionStartNewLineBefore, Label: "在上方开启新行", Category: "编辑", Stroke: "⌥⌘Enter"},
			{ID: ActionJoinLines, Label: "合并当前行与下一行", Category: "编辑", Stroke: "⌃⇧J"},
			{ID: ActionToggleCase, Label: "切换大小写", Category: "编辑", Stroke: "⌥⇧U"},
			{ID: ActionReformatCode, Label: "格式化并整理导入", Category: "编辑", Stroke: "⇧⌘I"},
			{ID: ActionOptimizeImports, Label: "整理并优化导入", Category: "编辑", Stroke: "⌃⌥O"},
			{ID: ActionCodeCompletion, Label: "触发代码补全", Category: "编辑", Stroke: "⌃Space"},
			{ID: ActionQuickDoc, Label: "显示悬浮文档", Category: "编辑", Stroke: "F1"},
			{ID: ActionCollapseAll, Label: "折叠全部代码块", Category: "编辑", Stroke: "⇧⌘-"},
			{ID: ActionExpandAll, Label: "展开全部代码块", Category: "编辑", Stroke: "⇧⌘="},

			// 重构
			{ID: ActionRenameElement, Label: "跨文件重命名符号 (Rename)", Category: "重构", Stroke: "⌃⌘R"},
			{ID: ActionShowIntentionActions, Label: "快速修复 / 自动导包 (Quick Fix)", Category: "重构", Stroke: "⌘."},
			{ID: ActionGenerate, Label: "代码生成 (Generate...)", Category: "重构", Stroke: "⌘N"},

			// 调试
			{ID: ActionRunProject, Label: "运行当前配置", Category: "调试", Stroke: "⌃R"},
			{ID: ActionDebugProject, Label: "调试当前配置", Category: "调试", Stroke: "⌃D"},
			{ID: ActionToggleBreakpoint, Label: "打/消断点", Category: "调试", Stroke: "⌘F8"},
			{ID: ActionViewBreakpoints, Label: "查看全部断点 (View Breakpoints)", Category: "调试", Stroke: "⇧⌘F8"},
			{ID: ActionResume, Label: "继续运行 (Continue)", Category: "调试", Stroke: "⌘R"},
			{ID: ActionStepOver, Label: "单步跳过 (Step Over)", Category: "调试", Stroke: "F6"},
			{ID: ActionStepInto, Label: "步入函数 (Step Into)", Category: "调试", Stroke: "F7"},
			{ID: ActionSmartStepInto, Label: "智能步入 (Smart Step Into)", Category: "调试", Stroke: "⇧F7"},
			{ID: ActionStepOut, Label: "跳出函数 (Step Out)", Category: "调试", Stroke: "⇧F6"},
			{ID: ActionStopDebug, Label: "停止调试", Category: "调试", Stroke: "⌘F2"},

			// Git
			{ID: ActionCheckinProject, Label: "Git 提交面板", Category: "Git", Stroke: "⇧⌘K"},
			{ID: ActionGitLog, Label: "打开 Git Log 历史图", Category: "Git", Stroke: "⌥⌘G"},
			{ID: ActionVcsPull, Label: "拉取远程更新 (Git Pull)", Category: "Git", Stroke: "⌥⌘P"},
			{ID: ActionVcsPush, Label: "推送提交 (Git Push)", Category: "Git", Stroke: "⌥⇧⌘P"},
			{ID: ActionToggleDiff, Label: "切换代码 / Diff 视图", Category: "Git", Stroke: "⌘D"},

			// 窗口
			{ID: ActionShowSettings, Label: "打开设置", Category: "窗口", Stroke: "⌘,"},
			{ID: ActionToggleSidebar, Label: "展开/收起侧边栏", Category: "窗口", Stroke: "⌥⌘S"},
			{ID: ActionToggleDebugWindow, Label: "打开调试工具窗口", Category: "窗口", Stroke: "⌘5"},
			{ID: ActionToggleProblems, Label: "打开问题工具窗口", Category: "窗口", Stroke: "⌘6"},
			{ID: ActionToggleOutline, Label: "展开/收起大纲结构", Category: "窗口", Stroke: "⌘7"},
			{ID: ActionToggleBottomPanel, Label: "展开/收起底部面板", Category: "窗口", Stroke: "⇧⌘J"},
			{ID: ActionToggleTerminal, Label: "展开/收起内置终端", Category: "窗口", Stroke: "⌥⌘T"},
			{ID: ActionHideAllWindows, Label: "隐藏全部工具窗口 (专注模式)", Category: "窗口", Stroke: "⇧⌘F12"},
			{ID: ActionTabSwitcher, Label: "切换最近标签页", Category: "窗口", Stroke: "⌃Tab"},

			// AI Agent
			{ID: ActionToggleAI, Label: "展开/收起 AI Agent 侧栏", Category: "AI", Stroke: "⌘I"},
			{ID: ActionSendSelectionToAI, Label: "发送当前选区到 AI 侧栏", Category: "AI", Stroke: "⇧⌘L"},
			{ID: ActionInlineAIEdit, Label: "编辑器内联 AI 编辑 (Inline AI Edit)", Category: "AI", Stroke: "⌥⌘K"},
			{ID: ActionToggleAgents, Label: "展开/收起并行代理侧栏 (Agents)", Category: "AI", Stroke: "⌥⌘A"},
			{ID: ActionDelegateAgent, Label: "派发任务给并行代理 (Delegate Agent)", Category: "AI", Stroke: "⌥⇧⌘A"},
		}
	case "vscode":
		list = []Binding{
			// 导航
			{ID: ActionGotoDeclaration, Label: "跳转到定义 (Go to Definition)", Category: "导航", Stroke: "F12"},
			{ID: ActionGotoImplementation, Label: "列出全部接口实现", Category: "导航", Stroke: "⌘F12"},
			{ID: ActionGotoTypeDeclaration, Label: "跳转到类型定义", Category: "导航", Stroke: "⌥F12"},
			{ID: ActionGotoTest, Label: "在源码与测试文件间跳转", Category: "导航", Stroke: "⇧⌘T"},
			{ID: ActionFindUsages, Label: "查找所有引用 (Find References)", Category: "导航", Stroke: "⇧F12"},
			{ID: ActionCallHierarchy, Label: "调用层级 (Call Hierarchy)", Category: "导航", Stroke: "⇧⌥H"},
			{ID: ActionTypeHierarchy, Label: "类型层级 (Type Hierarchy)", Category: "导航", Stroke: "⌃⌥H"},
			{ID: ActionBack, Label: "导航后退", Category: "导航", Stroke: "⌃-"},
			{ID: ActionForward, Label: "导航前进", Category: "导航", Stroke: "⌃⇧-"},
			{ID: ActionLastEditLocation, Label: "跳转到上次编辑位置", Category: "导航", Stroke: "⇧⌘⌫"},
			{ID: ActionSearchEverywhere, Label: "快速打开文件 (Quick Open)", Category: "导航", Stroke: "⌘P"},
			{ID: ActionCommandPalette, Label: "命令面板 (Command Palette)", Category: "导航", Stroke: "⇧⌘P"},
			{ID: ActionFileStructure, Label: "文件内符号跳转 (Go to Symbol)", Category: "导航", Stroke: "⇧⌘O"},
			{ID: ActionGotoSymbol, Label: "全工程符号搜索", Category: "导航", Stroke: "⌘T"},
			{ID: ActionQuickDefinition, Label: "快速定义预览 (Peek Definition)", Category: "导航", Stroke: "⌥F1"},
			{ID: ActionGotoLine, Label: "跳转到指定行", Category: "导航", Stroke: "⌃G"},
			{ID: ActionSelectInTree, Label: "在文件树中定位当前文件", Category: "导航", Stroke: "⌥⌘E"},
			{ID: ActionPrevMethod, Label: "上一个函数 / 方法", Category: "导航", Stroke: "⌃↑"},
			{ID: ActionNextMethod, Label: "下一个函数 / 方法", Category: "导航", Stroke: "⌃↓"},
			{ID: ActionNextError, Label: "下一个错误 / 警告", Category: "导航", Stroke: "F8"},
			{ID: ActionPrevError, Label: "上一个错误 / 警告", Category: "导航", Stroke: "⇧F8"},
			{ID: ActionPrevTab, Label: "切换到左侧标签页", Category: "导航", Stroke: "⌥⌘←"},
			{ID: ActionNextTab, Label: "切换到右侧标签页", Category: "导航", Stroke: "⌥⌘→"},
			{ID: ActionMoveToBracket, Label: "跳转到匹配括号", Category: "导航", Stroke: "⇧⌘\\"},
			{ID: ActionToggleBookmark, Label: "添加 / 移除书签", Category: "导航", Stroke: "F3"},
			{ID: ActionShowBookmarks, Label: "显示全部书签", Category: "导航", Stroke: "⌘F3"},

			// 搜索
			{ID: ActionFind, Label: "文件内查找", Category: "搜索", Stroke: "⌘F"},
			{ID: ActionReplace, Label: "文件内替换", Category: "搜索", Stroke: "⌥⌘F"},
			{ID: ActionFindNext, Label: "查找下一个", Category: "搜索", Stroke: "⌘G"},
			{ID: ActionFindPrev, Label: "查找上一个", Category: "搜索", Stroke: "⇧F3"},
			{ID: ActionFindInPath, Label: "全局搜索 (Search in Files)", Category: "搜索", Stroke: "⇧⌘F"},
			{ID: ActionReplaceInPath, Label: "全局替换 (Replace in Files)", Category: "搜索", Stroke: "⇧⌘H"},

			// 编辑
			{ID: ActionDuplicateLine, Label: "向下复制当前行", Category: "编辑", Stroke: "⇧⌥↓"},
			{ID: ActionDeleteLine, Label: "删除当前行", Category: "编辑", Stroke: "⇧⌘K"},
			{ID: ActionToggleLineComment, Label: "切换行注释", Category: "编辑", Stroke: "⌘/"},
			{ID: ActionToggleBlockComment, Label: "切换块注释", Category: "编辑", Stroke: "⇧⌥A"},
			{ID: ActionExtendSelection, Label: "扩大选区 (Expand Selection)", Category: "编辑", Stroke: "⌃⇧→"},
			{ID: ActionShrinkSelection, Label: "缩小选区 (Shrink Selection)", Category: "编辑", Stroke: "⌃⇧←"},
			{ID: ActionMoveLineUp, Label: "向上移动当前行", Category: "编辑", Stroke: "⌥↑"},
			{ID: ActionMoveLineDown, Label: "向下移动当前行", Category: "编辑", Stroke: "⌥↓"},
			{ID: ActionMoveStatementUp, Label: "向上移动语句块", Category: "编辑", Stroke: "⇧⌥↑"},
			{ID: ActionMoveStatementDown, Label: "向下移动语句块", Category: "编辑", Stroke: "⇧⌘↓"},
			{ID: ActionStartNewLine, Label: "在下方插入空行", Category: "编辑", Stroke: "⌘Enter"},
			{ID: ActionStartNewLineBefore, Label: "在上方插入空行", Category: "编辑", Stroke: "⇧⌘Enter"},
			{ID: ActionJoinLines, Label: "合并行", Category: "编辑", Stroke: "⌃J"},
			{ID: ActionToggleCase, Label: "切换大小写", Category: "编辑", Stroke: "⌥⇧U"},
			{ID: ActionReformatCode, Label: "格式化文档 (Format Document)", Category: "编辑", Stroke: "⇧⌥F"},
			{ID: ActionOptimizeImports, Label: "整理导入 (Organize Imports)", Category: "编辑", Stroke: "⇧⌥O"},
			{ID: ActionCodeCompletion, Label: "触发代码补全", Category: "编辑", Stroke: "⌃Space"},
			{ID: ActionQuickDoc, Label: "显示悬浮文档", Category: "编辑", Stroke: "⌥K"},
			{ID: ActionCollapseAll, Label: "折叠全部代码块", Category: "编辑", Stroke: "⌥⌘-"},
			{ID: ActionExpandAll, Label: "展开全部代码块", Category: "编辑", Stroke: "⌥⌘="},

			// 重构
			{ID: ActionRenameElement, Label: "重命名符号 (Rename Symbol)", Category: "重构", Stroke: "F2"},
			{ID: ActionShowIntentionActions, Label: "快速修复 (Quick Fix)", Category: "重构", Stroke: "⌘."},
			{ID: ActionGenerate, Label: "代码生成 (Generate...)", Category: "重构", Stroke: "⌃⌥N"},

			// 调试
			{ID: ActionRunProject, Label: "运行当前配置", Category: "调试", Stroke: "⌃F5"},
			{ID: ActionDebugProject, Label: "调试当前配置", Category: "调试", Stroke: "⌥F5"},
			{ID: ActionToggleBreakpoint, Label: "打/消断点", Category: "调试", Stroke: "F9"},
			{ID: ActionViewBreakpoints, Label: "查看全部断点 (View Breakpoints)", Category: "调试", Stroke: "⇧⌘F9"},
			{ID: ActionResume, Label: "继续运行 (Continue)", Category: "调试", Stroke: "F5"},
			{ID: ActionStepOver, Label: "单步跳过 (Step Over)", Category: "调试", Stroke: "F10"},
			{ID: ActionStepInto, Label: "步入函数 (Step Into)", Category: "调试", Stroke: "F11"},
			{ID: ActionSmartStepInto, Label: "智能步入 (Smart Step Into)", Category: "调试", Stroke: "⌥F11"},
			{ID: ActionStepOut, Label: "跳出函数 (Step Out)", Category: "调试", Stroke: "⇧F11"},
			{ID: ActionStopDebug, Label: "停止调试", Category: "调试", Stroke: "⇧F5"},

			// Git
			{ID: ActionCheckinProject, Label: "源代码管理 / Git 面板", Category: "Git", Stroke: "⇧⌘G"},
			{ID: ActionGitLog, Label: "打开 Git Log 历史图", Category: "Git", Stroke: "⌃⇧G"},
			{ID: ActionVcsPull, Label: "拉取远程更新 (Git Pull)", Category: "Git", Stroke: "⌥⌘P"},
			{ID: ActionVcsPush, Label: "推送提交 (Git Push)", Category: "Git", Stroke: "⌥⇧⌘P"},
			{ID: ActionToggleDiff, Label: "切换代码 / Diff 视图", Category: "Git", Stroke: "⌥⌘D"},

			// 窗口
			{ID: ActionShowSettings, Label: "打开设置", Category: "窗口", Stroke: "⌘,"},
			{ID: ActionToggleSidebar, Label: "展开/收起侧边栏", Category: "窗口", Stroke: "⌘B"},
			{ID: ActionToggleDebugWindow, Label: "打开调试工具窗口", Category: "窗口", Stroke: "⇧⌘D"},
			{ID: ActionToggleProblems, Label: "打开问题面板 (Problems)", Category: "窗口", Stroke: "⇧⌘M"},
			{ID: ActionToggleOutline, Label: "展开/收起大纲结构", Category: "窗口", Stroke: "⌥⌘7"},
			{ID: ActionToggleBottomPanel, Label: "展开/收起底部面板", Category: "窗口", Stroke: "⌘J"},
			{ID: ActionToggleTerminal, Label: "展开/收起内置终端", Category: "窗口", Stroke: "⌃`"},
			{ID: ActionHideAllWindows, Label: "专注模式 (Zen Mode)", Category: "窗口", Stroke: "⌥⌘Z"},
			{ID: ActionTabSwitcher, Label: "切换最近标签页", Category: "窗口", Stroke: "⌃Tab"},

			// AI Agent
			{ID: ActionToggleAI, Label: "展开/收起 AI Agent 侧栏", Category: "AI", Stroke: "⌘I"},
			{ID: ActionSendSelectionToAI, Label: "发送当前选区到 AI 侧栏", Category: "AI", Stroke: "⇧⌘L"},
			{ID: ActionInlineAIEdit, Label: "编辑器内联 AI 编辑 (Inline AI Edit)", Category: "AI", Stroke: "⌥⌘K"},
			{ID: ActionToggleAgents, Label: "展开/收起并行代理侧栏 (Agents)", Category: "AI", Stroke: "⌥⌘A"},
			{ID: ActionDelegateAgent, Label: "派发任务给并行代理 (Delegate Agent)", Category: "AI", Stroke: "⌥⇧⌘A"},
		}
	default: // "idea" (GoLand / IntelliJ IDEA macOS)
		list = []Binding{
			// 导航
			{ID: ActionGotoDeclaration, Label: "智能跳转到实现 / 定义", Category: "导航", Stroke: "⌘B"},
			{ID: ActionGotoImplementation, Label: "列出全部接口实现", Category: "导航", Stroke: "⌥⌘B"},
			{ID: ActionGotoTypeDeclaration, Label: "跳转到类型定义", Category: "导航", Stroke: "⇧⌘B"},
			{ID: ActionGotoTest, Label: "在源码与测试文件间跳转", Category: "导航", Stroke: "⇧⌘T"},
			{ID: ActionFindUsages, Label: "查找所有用法 (Find Usages)", Category: "导航", Stroke: "⌥F7"},
			{ID: ActionCallHierarchy, Label: "调用层级 (Call Hierarchy)", Category: "导航", Stroke: "⌃⌥H"},
			{ID: ActionTypeHierarchy, Label: "类型层级 (Type Hierarchy)", Category: "导航", Stroke: "⌃H"},
			{ID: ActionBack, Label: "导航后退 (Back)", Category: "导航", Stroke: "⌥⌘←"},
			{ID: ActionForward, Label: "导航前进 (Forward)", Category: "导航", Stroke: "⌥⌘→"},
			{ID: ActionLastEditLocation, Label: "跳转到上次编辑位置", Category: "导航", Stroke: "⇧⌘⌫"},
			{ID: ActionSearchEverywhere, Label: "快速打开文件 (Go to File)", Category: "导航", Stroke: "⇧⌘O"},
			{ID: ActionCommandPalette, Label: "查找操作 (Find Action)", Category: "导航", Stroke: "⇧⌘A"},
			{ID: ActionFileStructure, Label: "文件结构 / 符号跳转 (File Structure)", Category: "导航", Stroke: "⌘F12"},
			{ID: ActionGotoSymbol, Label: "全工程符号搜索 (Go to Symbol)", Category: "导航", Stroke: "⌥⌘O"},
			{ID: ActionQuickDefinition, Label: "快速定义预览 (Quick Definition)", Category: "导航", Stroke: "⌘Y"},
			{ID: ActionGotoLine, Label: "跳转到指定行 (Go to Line)", Category: "导航", Stroke: "⌘L"},
			{ID: ActionSelectInTree, Label: "在文件树中定位当前文件 (Select In)", Category: "导航", Stroke: "⌥F1"},
			{ID: ActionPrevMethod, Label: "上一个函数 / 方法 (Method Up)", Category: "导航", Stroke: "⌃↑"},
			{ID: ActionNextMethod, Label: "下一个函数 / 方法 (Method Down)", Category: "导航", Stroke: "⌃↓"},
			{ID: ActionNextError, Label: "下一个错误 / 警告", Category: "导航", Stroke: "F2"},
			{ID: ActionPrevError, Label: "上一个错误 / 警告", Category: "导航", Stroke: "⇧F2"},
			{ID: ActionPrevTab, Label: "切换到左侧标签页", Category: "导航", Stroke: "⌃←"},
			{ID: ActionNextTab, Label: "切换到右侧标签页", Category: "导航", Stroke: "⌃→"},
			{ID: ActionMoveToBracket, Label: "跳转到匹配括号", Category: "导航", Stroke: "⌃M"},
			{ID: ActionToggleBookmark, Label: "添加 / 移除书签 (Toggle Bookmark)", Category: "导航", Stroke: "F3"},
			{ID: ActionShowBookmarks, Label: "显示全部书签 (Show Bookmarks)", Category: "导航", Stroke: "⌘F3"},

			// 搜索
			{ID: ActionFind, Label: "文件内查找 (Find)", Category: "搜索", Stroke: "⌘F"},
			{ID: ActionReplace, Label: "文件内替换 (Replace)", Category: "搜索", Stroke: "⌘R"},
			{ID: ActionFindNext, Label: "查找下一个", Category: "搜索", Stroke: "⌘G"},
			{ID: ActionFindPrev, Label: "查找上一个", Category: "搜索", Stroke: "⇧⌘G"},
			{ID: ActionFindInPath, Label: "全局搜索 (Find in Files)", Category: "搜索", Stroke: "⇧⌘F"},
			{ID: ActionReplaceInPath, Label: "全局替换 (Replace in Files)", Category: "搜索", Stroke: "⇧⌘R"},

			// 编辑
			{ID: ActionDuplicateLine, Label: "复制当前行 / 选区 (Duplicate)", Category: "编辑", Stroke: "⌘D"},
			{ID: ActionDeleteLine, Label: "删除当前行 (Delete Line)", Category: "编辑", Stroke: "⌘⌫"},
			{ID: ActionToggleLineComment, Label: "切换行注释 (Line Comment)", Category: "编辑", Stroke: "⌘/"},
			{ID: ActionToggleBlockComment, Label: "切换块注释 (Block Comment)", Category: "编辑", Stroke: "⌥⌘/"},
			{ID: ActionExtendSelection, Label: "扩大语法选区 (Extend Selection)", Category: "编辑", Stroke: "⌥↑"},
			{ID: ActionShrinkSelection, Label: "缩小语法选区 (Shrink Selection)", Category: "编辑", Stroke: "⌥↓"},
			{ID: ActionMoveLineUp, Label: "向上移动当前行 (Move Line Up)", Category: "编辑", Stroke: "⌥⇧↑"},
			{ID: ActionMoveLineDown, Label: "向下移动当前行 (Move Line Down)", Category: "编辑", Stroke: "⌥⇧↓"},
			{ID: ActionMoveStatementUp, Label: "向上移动语句 (Move Statement Up)", Category: "编辑", Stroke: "⇧⌘↑"},
			{ID: ActionMoveStatementDown, Label: "向下移动语句 (Move Statement Down)", Category: "编辑", Stroke: "⇧⌘↓"},
			{ID: ActionStartNewLine, Label: "在下方开启新行 (Start New Line)", Category: "编辑", Stroke: "⇧Enter"},
			{ID: ActionStartNewLineBefore, Label: "在上方开启新行 (Start Line Before)", Category: "编辑", Stroke: "⌥⌘Enter"},
			{ID: ActionJoinLines, Label: "合并行 (Join Lines)", Category: "编辑", Stroke: "⌃⇧J"},
			{ID: ActionToggleCase, Label: "切换大小写 (Toggle Case)", Category: "编辑", Stroke: "⇧⌘U"},
			{ID: ActionReformatCode, Label: "格式化并整理导入 (Reformat Code)", Category: "编辑", Stroke: "⌥⌘L"},
			{ID: ActionOptimizeImports, Label: "整理并优化导入 (Optimize Imports)", Category: "编辑", Stroke: "⌃⌥O"},
			{ID: ActionCodeCompletion, Label: "触发代码补全 (Code Completion)", Category: "编辑", Stroke: "⌃Space"},
			{ID: ActionQuickDoc, Label: "快速文档悬浮窗 (Quick Documentation)", Category: "编辑", Stroke: "F1"},
			{ID: ActionCollapseAll, Label: "折叠全部代码块 (Collapse All)", Category: "编辑", Stroke: "⇧⌘-"},
			{ID: ActionExpandAll, Label: "展开全部代码块 (Expand All)", Category: "编辑", Stroke: "⇧⌘="},

			// 重构
			{ID: ActionRenameElement, Label: "跨文件重命名符号 (Rename)", Category: "重构", Stroke: "⇧F6"},
			{ID: ActionShowIntentionActions, Label: "快速修复 / 自动导包 (Intention Actions)", Category: "重构", Stroke: "⌥Enter"},
			{ID: ActionGenerate, Label: "代码生成 (Generate...)", Category: "重构", Stroke: "⌘N"},

			// 调试
			{ID: ActionRunProject, Label: "运行当前配置 (Run)", Category: "调试", Stroke: "⌃R"},
			{ID: ActionDebugProject, Label: "调试当前配置 (Debug)", Category: "调试", Stroke: "⌃D"},
			{ID: ActionToggleBreakpoint, Label: "打/消断点 (Toggle Breakpoint)", Category: "调试", Stroke: "⌘F8"},
			{ID: ActionViewBreakpoints, Label: "查看全部断点 (View Breakpoints)", Category: "调试", Stroke: "⇧⌘F8"},
			{ID: ActionResume, Label: "继续运行 (Resume)", Category: "调试", Stroke: "⌥⌘R"},
			{ID: ActionStepOver, Label: "单步跳过 (Step Over)", Category: "调试", Stroke: "F8"},
			{ID: ActionStepInto, Label: "步入函数 (Step Into)", Category: "调试", Stroke: "F7"},
			{ID: ActionSmartStepInto, Label: "智能步入 (Smart Step Into)", Category: "调试", Stroke: "⇧F7"},
			{ID: ActionStepOut, Label: "跳出函数 (Step Out)", Category: "调试", Stroke: "⇧F8"},
			{ID: ActionStopDebug, Label: "停止调试 (Stop)", Category: "调试", Stroke: "⌘F2"},

			// Git
			{ID: ActionCheckinProject, Label: "Git 提交面板 (Commit)", Category: "Git", Stroke: "⌘K"},
			{ID: ActionGitLog, Label: "打开 Git Log 历史图 (Git)", Category: "Git", Stroke: "⌘9"},
			{ID: ActionVcsPull, Label: "拉取远程更新 (Update Project / Pull)", Category: "Git", Stroke: "⌘T"},
			{ID: ActionVcsPush, Label: "推送提交 (Git Push)", Category: "Git", Stroke: "⇧⌘K"},
			{ID: ActionToggleDiff, Label: "切换代码 / Diff 视图", Category: "Git", Stroke: "⌥⌘D"},

			// 窗口
			{ID: ActionShowSettings, Label: "打开设置 (Preferences)", Category: "窗口", Stroke: "⌘,"},
			{ID: ActionToggleSidebar, Label: "展开/收起项目侧边栏 (Project)", Category: "窗口", Stroke: "⌘1"},
			{ID: ActionToggleDebugWindow, Label: "打开调试工具窗口 (Debug)", Category: "窗口", Stroke: "⌘5"},
			{ID: ActionToggleProblems, Label: "打开问题工具窗口 (Problems)", Category: "窗口", Stroke: "⌘6"},
			{ID: ActionToggleOutline, Label: "展开/收起大纲结构 (Structure)", Category: "窗口", Stroke: "⌘7"},
			{ID: ActionToggleBottomPanel, Label: "展开/收起底部面板", Category: "窗口", Stroke: "⌘J"},
			{ID: ActionToggleTerminal, Label: "展开/收起内置终端 (Terminal)", Category: "窗口", Stroke: "⌥F12"},
			{ID: ActionHideAllWindows, Label: "隐藏全部工具窗口 (Hide All Windows)", Category: "窗口", Stroke: "⇧⌘F12"},
			{ID: ActionTabSwitcher, Label: "切换最近标签页 (Switcher)", Category: "窗口", Stroke: "⌃Tab"},

			// AI Agent
			{ID: ActionToggleAI, Label: "展开/收起 AI Agent 侧栏 (AI Agent)", Category: "AI", Stroke: "⌘I"},
			{ID: ActionSendSelectionToAI, Label: "发送当前选区到 AI 侧栏", Category: "AI", Stroke: "⇧⌘L"},
			{ID: ActionInlineAIEdit, Label: "编辑器内联 AI 编辑 (Inline AI Edit)", Category: "AI", Stroke: "⌥⌘K"},
			{ID: ActionToggleAgents, Label: "展开/收起并行代理侧栏 (Agents)", Category: "AI", Stroke: "⌥⌘A"},
			{ID: ActionDelegateAgent, Label: "派发任务给并行代理 (Delegate Agent)", Category: "AI", Stroke: "⌥⇧⌘A"},
		}
	}
	if ctrlIsCmd {
		overrides := pcOverrides(preset)
		for i := range list {
			if st, ok := overrides[list[i].ID]; ok {
				list[i].Stroke = st
			}
		}
	}
	return list
}

// pcOverrides returns the Linux/Windows strokes of preset that replace its
// macOS ones. There ⌘ becomes Ctrl, so a macOS ⌘X / ⌃X pair collapses into one
// combo (IDEA's ⌃R Run vs ⌘R Replace), and macOS ⌃/⌘ keys can take the
// platform's standard editing keys: Ctrl+←/→ word moves, Ctrl+Shift+←/→ word
// selection, Ctrl+Backspace word deletion and Ctrl+Y redo. The replacements
// are the keys JetBrains and VS Code ship on Linux/Windows where those are
// free, and otherwise a free neighbour.
func pcOverrides(preset string) map[ActionID]string {
	switch preset {
	case "winc":
		return map[ActionID]string{
			ActionPrevTab:         "⌥←", // JetBrains Select Previous / Next Tab
			ActionNextTab:         "⌥→",
			ActionToggleBookmark:  "F11", // JetBrains Toggle / Show Bookmarks
			ActionShowBookmarks:   "⇧F11",
			ActionRenameElement:   "⌥⌘R",
			ActionRunProject:      "⇧F10",
			ActionDebugProject:    "⇧F9",
			ActionDeleteLine:      "⌥⇧K",
			ActionJoinLines:       "⌥⇧J",
			ActionOptimizeImports: "⌃⌥⇧O",
		}
	case "vscode":
		return map[ActionID]string{
			ActionFindNext:        "F3",
			ActionBack:            "⌥←", // VS Code Windows Go Back / Forward; Ctrl+- folds
			ActionForward:         "⌥→",
			ActionPrevTab:         "⌃PgUp", // VS Code previous / next editor
			ActionNextTab:         "⌃PgDn",
			ActionExtendSelection: "⌥⇧→", // VS Code Expand / Shrink Selection
			ActionShrinkSelection: "⌥⇧←",
			ActionToggleBookmark:  "⌃⌥K", // VS Code Bookmarks extension; F3 is Find Next
			ActionJoinLines:       "⌥⇧J",
			ActionGitLog:          "⌥⇧G",
			ActionInlineAIEdit:    "⌘K", // Cursor / Copilot standard Ctrl+K on Linux/Windows VS Code
		}
	default: // "idea"
		return map[ActionID]string{
			ActionPrevTab:         "⌥←", // JetBrains Select Previous / Next Tab
			ActionNextTab:         "⌥→",
			ActionQuickDefinition: "⌃⇧I",   // JetBrains Quick Definition
			ActionDeleteLine:      "⌃⇧Del", // JetBrains' Ctrl+Y would take Redo
			ActionToggleBookmark:  "F11",   // JetBrains Toggle / Show Bookmarks
			ActionShowBookmarks:   "⇧F11",
			ActionRunProject:      "⇧F10",
			ActionDebugProject:    "⇧F9",
			ActionOptimizeImports: "⌃⌥⇧O",
		}
	}
}

// Resolve merges preset defaults with user/imported overrides.
func Resolve(preset string, overrides map[string]string) []Binding {
	list := BaseBindings(preset)
	for i := range list {
		if ov, ok := overrides[string(list[i].ID)]; ok && strings.TrimSpace(ov) != "" {
			list[i].Stroke = ov
		}
	}
	return list
}

// FindConflicts reports bindings whose strokes press the same key combo on
// this platform, keyed by each conflicting binding's own Stroke. Strokes are
// compared as parsed (modifiers, key), so "⌘⇧F" matches "⇧⌘F" and, on
// Linux/Windows where ⌘ is Ctrl, "⌃R" matches "⌘R".
func FindConflicts(bindings []Binding) map[string][]ActionID {
	groups := map[string][]Binding{}
	for _, b := range bindings {
		s := strings.TrimSpace(b.Stroke)
		if s == "" {
			continue
		}
		key := "raw:" + s
		if mods, k, ok := ParseStroke(s); ok {
			key = fmt.Sprintf("%d:%d", mods, k)
		}
		groups[key] = append(groups[key], b)
	}
	conflicts := map[string][]ActionID{}
	for _, group := range groups {
		if len(group) < 2 {
			continue
		}
		ids := make([]ActionID, 0, len(group))
		for _, b := range group {
			ids = append(ids, b.ID)
		}
		for _, b := range group {
			conflicts[b.Stroke] = slices.Clone(ids)
		}
	}
	return conflicts
}

// DisplayStroke renders a stroke for shortcut hints on this platform: macOS
// glyphs ("⇧⌘F8") on macOS, and "Ctrl+Shift+F8" text on Linux/Windows, where
// ⌘ means Ctrl.
func DisplayStroke(stroke string) string {
	return displayStroke(stroke, ui.Cmd == ui.Ctrl)
}

func displayStroke(stroke string, ctrlIsCmd bool) string {
	if !ctrlIsCmd {
		return stroke
	}
	mods, key, ok := parseStroke(stroke, ui.Ctrl)
	if !ok {
		return stroke
	}
	var b strings.Builder
	for _, m := range []struct {
		bit  ui.Modifiers
		name string
	}{{ui.Ctrl, "Ctrl+"}, {ui.Alt, "Alt+"}, {ui.Shift, "Shift+"}, {ui.Super, "Super+"}} {
		if mods&m.bit != 0 {
			b.WriteString(m.name)
		}
	}
	b.WriteString(pcKeyName(key))
	return b.String()
}

// pcKeyName names key as Linux/Windows shortcut hints do.
func pcKeyName(key ui.Key) string {
	switch key {
	case ui.KeyBackspace:
		return "Backspace"
	case ui.KeyDelete:
		return "Delete"
	case ui.KeyUp:
		return "Up"
	case ui.KeyDown:
		return "Down"
	case ui.KeyLeft:
		return "Left"
	case ui.KeyRight:
		return "Right"
	case ui.KeyPageUp:
		return "PageUp"
	case ui.KeyPageDown:
		return "PageDown"
	}
	return keyToString(key)
}

// OccurrenceSelectionStrokes returns the multi-cursor Select Next Occurrence
// and Select All Occurrences keys of this platform: JetBrains' ⌃G / ⌃⌘G on
// macOS, and Alt+J / Ctrl+Alt+Shift+J on Linux/Windows, where ⌃G and ⌃⌘G would
// both be Ctrl+G, which Find Next / Go to Line take.
func OccurrenceSelectionStrokes() (next, all string) {
	return occurrenceSelectionStrokes(ui.Cmd == ui.Ctrl)
}

func occurrenceSelectionStrokes(ctrlIsCmd bool) (next, all string) {
	if ctrlIsCmd {
		return "⌥J", "⌃⌥⇧J"
	}
	return "⌃G", "⌃⌘G"
}

// FormatStroke formats a MyGo (Modifiers, Key) pair into compact macOS glyph form (e.g. "⇧⌘F").
func FormatStroke(mods ui.Modifiers, key ui.Key) string {
	var b strings.Builder
	if mods&ui.Ctrl != 0 {
		b.WriteString("⌃")
	}
	if mods&ui.Alt != 0 {
		b.WriteString("⌥")
	}
	if mods&ui.Shift != 0 {
		b.WriteString("⇧")
	}
	if mods&ui.Super != 0 {
		b.WriteString("⌘")
	}
	name := keyToString(key)
	if name == "" {
		return ""
	}
	b.WriteString(name)
	return b.String()
}

// ParseStroke parses a display stroke (e.g. "⇧⌘F", "⌘,", "⌥⌘[", "F8") into MyGo (Modifiers, Key).
func ParseStroke(stroke string) (ui.Modifiers, ui.Key, bool) {
	return parseStroke(stroke, ui.Cmd)
}

// parseStroke parses stroke with ⌘ meaning cmd (ui.Super on macOS, ui.Ctrl elsewhere).
func parseStroke(stroke string, cmd ui.Modifiers) (ui.Modifiers, ui.Key, bool) {
	s := strings.TrimSpace(stroke)
	if s == "" {
		return 0, ui.KeyUnknown, false
	}
	var mods ui.Modifiers
	for len(s) > 0 {
		switch {
		case strings.HasPrefix(s, "⌃"):
			mods |= ui.Ctrl
			s = strings.TrimPrefix(s, "⌃")
		case strings.HasPrefix(s, "⌥"):
			mods |= ui.Alt
			s = strings.TrimPrefix(s, "⌥")
		case strings.HasPrefix(s, "⇧"):
			mods |= ui.Shift
			s = strings.TrimPrefix(s, "⇧")
		case strings.HasPrefix(s, "⌘"):
			mods |= cmd
			s = strings.TrimPrefix(s, "⌘")
		default:
			if rest, mod, ok := cutModifierPrefix(s, cmd); ok {
				mods |= mod
				s = rest
				continue
			}
			key := stringToKey(s)
			if key == ui.KeyUnknown {
				return 0, ui.KeyUnknown, false
			}
			return mods, key, true
		}
	}
	return 0, ui.KeyUnknown, false
}

// cutModifierPrefix strips one leading "Ctrl+", "Alt+", "Shift+", "Cmd+", or
// "Super+" token (case-insensitive) so Linux/Windows text strokes parse too.
func cutModifierPrefix(s string, cmd ui.Modifiers) (rest string, mod ui.Modifiers, ok bool) {
	idx := strings.IndexByte(s, '+')
	if idx <= 0 {
		return "", 0, false
	}
	tok := strings.ToUpper(strings.TrimSpace(s[:idx]))
	switch tok {
	case "CTRL", "CONTROL":
		mod = ui.Ctrl
	case "ALT", "OPT", "OPTION":
		mod = ui.Alt
	case "SHIFT":
		mod = ui.Shift
	case "CMD", "COMMAND", "META":
		mod = cmd
	case "SUPER":
		mod = ui.Super
	default:
		return "", 0, false
	}
	return strings.TrimSpace(s[idx+1:]), mod, true
}

func keyToString(k ui.Key) string {
	switch k {
	case ui.KeyEnter:
		return "Enter"
	case ui.KeyEscape:
		return "Esc"
	case ui.KeyTab:
		return "Tab"
	case ui.KeySpace:
		return "Space"
	case ui.KeyBackspace:
		return "⌫"
	case ui.KeyDelete:
		return "Del"
	case ui.KeyUp:
		return "↑"
	case ui.KeyDown:
		return "↓"
	case ui.KeyLeft:
		return "←"
	case ui.KeyRight:
		return "→"
	case ui.KeyPageUp:
		return "PgUp"
	case ui.KeyPageDown:
		return "PgDn"
	case ui.KeyHome:
		return "Home"
	case ui.KeyEnd:
		return "End"
	case ui.KeyMinus:
		return "-"
	case ui.KeyEqual:
		return "="
	case ui.KeyComma:
		return ","
	case ui.KeyPeriod:
		return "."
	case ui.KeySlash:
		return "/"
	case ui.KeySemicolon:
		return ";"
	case ui.KeyBracketLeft:
		return "["
	case ui.KeyBracketRight:
		return "]"
	case ui.KeyBackslash:
		return "\\"
	case ui.KeyBackquote:
		return "`"
	}
	if k >= ui.KeyF1 && k <= ui.KeyF12 {
		return fmt.Sprintf("F%d", int(k-ui.KeyF1)+1)
	}
	if k >= ui.Key0 && k <= ui.Key9 {
		return string(rune('0' + int(k-ui.Key0)))
	}
	if k >= ui.KeyA && k <= ui.KeyZ {
		return string(rune('A' + int(k-ui.KeyA)))
	}
	return ""
}

func stringToKey(s string) ui.Key {
	u := strings.ToUpper(strings.TrimSpace(s))
	switch u {
	case "ENTER", "RETURN", "↵":
		return ui.KeyEnter
	case "ESC", "ESCAPE":
		return ui.KeyEscape
	case "TAB":
		return ui.KeyTab
	case "SPACE":
		return ui.KeySpace
	case "BACKSPACE", "BACK_SPACE", "⌫":
		return ui.KeyBackspace
	case "DEL", "DELETE":
		return ui.KeyDelete
	case "UP", "KP_UP", "↑":
		return ui.KeyUp
	case "DOWN", "KP_DOWN", "↓":
		return ui.KeyDown
	case "LEFT", "KP_LEFT", "←":
		return ui.KeyLeft
	case "RIGHT", "KP_RIGHT", "→":
		return ui.KeyRight
	case "PGUP", "PAGEUP", "PAGE_UP", "⇞":
		return ui.KeyPageUp
	case "PGDN", "PAGEDOWN", "PAGE_DOWN", "⇟":
		return ui.KeyPageDown
	case "HOME", "↖":
		return ui.KeyHome
	case "END", "↘":
		return ui.KeyEnd
	case "-", "MINUS", "SUBTRACT":
		return ui.KeyMinus
	case "=", "+", "EQUALS", "PLUS", "ADD":
		return ui.KeyEqual
	case ",", "COMMA":
		return ui.KeyComma
	case ".", "PERIOD":
		return ui.KeyPeriod
	case "/", "SLASH":
		return ui.KeySlash
	case ";", "SEMICOLON":
		return ui.KeySemicolon
	case "[", "OPEN_BRACKET":
		return ui.KeyBracketLeft
	case "]", "CLOSE_BRACKET":
		return ui.KeyBracketRight
	case "\\", "BACK_SLASH":
		return ui.KeyBackslash
	case "`", "BACK_QUOTE":
		return ui.KeyBackquote
	case "F1":
		return ui.KeyF1
	case "F2":
		return ui.KeyF2
	case "F3":
		return ui.KeyF3
	case "F4":
		return ui.KeyF4
	case "F5":
		return ui.KeyF5
	case "F6":
		return ui.KeyF6
	case "F7":
		return ui.KeyF7
	case "F8":
		return ui.KeyF8
	case "F9":
		return ui.KeyF9
	case "F10":
		return ui.KeyF10
	case "F11":
		return ui.KeyF11
	case "F12":
		return ui.KeyF12
	}
	if len(u) == 1 {
		ch := u[0]
		if ch >= 'A' && ch <= 'Z' {
			return ui.KeyA + ui.Key(ch-'A')
		}
		if ch >= '0' && ch <= '9' {
			return ui.Key0 + ui.Key(ch-'0')
		}
	}
	return ui.KeyUnknown
}
