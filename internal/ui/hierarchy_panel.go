package ui

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/engine"
	"gode/internal/lsp"
	"gode/internal/theme"
)

const (
	hierarchyDefaultListWidth = float32(380)
	hierarchyMaxRenderDepth   = 24
	lspMsgReqTimeout          = 60 * time.Second
)

type hierFlatRow struct {
	pathKey       string
	nodeKey       string
	node          engine.HierarchyNode
	depth         int
	expanded      bool
	loading       bool
	cyclic        bool
	hasKnownEmpty bool
	ancestors     map[string]bool
}

func hierarchyNodeKey(node engine.HierarchyNode) string {
	if node.Key != "" {
		return node.Key
	}
	if node.Path == "" && node.Name == "" {
		return ""
	}
	return fmt.Sprintf("%s:%d:%s", node.Path, node.Line, node.Name)
}

func hierarchyNodeRelPath(a *App, node engine.HierarchyNode) string {
	if strings.TrimSpace(node.RelPath) != "" {
		return filepath.ToSlash(node.RelPath)
	}
	if strings.TrimSpace(node.Path) != "" {
		if a != nil && a.eng != nil {
			if rel := a.eng.VirtualRelPath(node.Path); rel != "" {
				return filepath.ToSlash(rel)
			}
		}
		return filepath.Base(node.Path)
	}
	return ""
}

func hierarchyKindBadge(kind string, p theme.Palette) (tag string, col ui.Color) {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "function":
		return "fn", p.SynFunc
	case "method":
		return "mt", p.SynFunc
	case "constructor":
		return "ct", p.SynFunc
	case "interface":
		return "if", p.AIViolet
	case "struct", "class":
		return "st", p.SynType
	case "typeparameter", "enum":
		return "ty", p.SynType
	case "constant":
		return "co", p.SynNumber
	case "field", "property", "variable":
		return "vr", p.Accent
	case "package", "module", "namespace":
		return "pk", p.SynKeyword
	default:
		return "sy", p.TextMuted
	}
}

// openCallHierarchy prepares and displays the LSP Call Hierarchy for the symbol
// at byte offset in doc, defaulting to Incoming callers and auto-expanding root 0.
func (a *App) openCallHierarchy(doc *engine.Document, offset int) {
	a.openHierarchy("call", "incoming", doc, offset)
}

// openTypeHierarchy prepares and displays the LSP Type Hierarchy for the symbol
// at byte offset in doc, defaulting to Supertypes and auto-expanding root 0.
func (a *App) openTypeHierarchy(doc *engine.Document, offset int) {
	a.openHierarchy("type", "supertypes", doc, offset)
}

func (a *App) openHierarchy(mode, dir string, doc *engine.Document, offset int) {
	if doc == nil || a.eng == nil {
		a.statusMsg = a.tr("请先打开代码文件以查看层级", "Open a file to inspect hierarchy")
		return
	}
	eng := a.eng
	a.hierSeq++
	seq := a.hierSeq

	a.hierMode = mode
	a.hierDirection = dir
	a.hierSymbol = ""
	a.hierRoots = nil
	a.hierExpanded = make(map[string]bool)
	a.hierChildren = make(map[string][]engine.HierarchyNode)
	a.hierLoadingKeys = make(map[string]bool)
	a.hierSelectedKey = ""
	a.hierSelectedNode = nil
	a.hierLoading = true
	a.hierErr = ""
	a.hierListScroll.Y = 0
	a.openBottomDock(bottomHierarchy)

	if mode == "type" {
		a.statusMsg = a.tr("正在通过语言服务器查询类型层级...", "Querying type hierarchy via LSP...")
	} else {
		a.statusMsg = a.tr("正在通过语言服务器查询调用层级...", "Querying call hierarchy via LSP...")
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), lspNavTimeout)
		defer cancel()
		var (
			roots []engine.HierarchyNode
			err   error
		)
		if mode == "type" {
			roots, err = eng.PrepareTypeHierarchyAtOffset(ctx, doc, offset)
		} else {
			roots, err = eng.PrepareCallHierarchyAtOffset(ctx, doc, offset)
		}
		a.postUI(func() {
			if seq != a.hierSeq {
				return
			}
			a.hierLoading = false
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				msg := a.formatNavError(doc, err)
				a.hierErr = msg
				a.statusMsg = msg
				return
			}
			a.hierRoots = roots
			if len(roots) == 0 {
				if mode == "type" {
					a.statusMsg = a.tr("当前光标处未找到类型层级符号", "No type hierarchy item at cursor")
				} else {
					a.statusMsg = a.tr("当前光标处未找到调用层级符号", "No call hierarchy item at cursor")
				}
				return
			}
			root0 := roots[0]
			a.hierSymbol = root0.Name
			a.hierSelectedKey = hierarchyNodeKey(root0)
			rootCopy := root0
			a.hierSelectedNode = &rootCopy
			if mode == "type" {
				a.statusMsg = fmt.Sprintf(a.tr("已打开 %s 的类型层级", "Opened type hierarchy for %s"), root0.Name)
			} else {
				a.statusMsg = fmt.Sprintf(a.tr("已打开 %s 的调用层级", "Opened call hierarchy for %s"), root0.Name)
			}
			a.expandHierarchyNode(root0, nil)
		})
	}()
}

// switchHierarchyDirection switches between incoming/outgoing (call hierarchy) or
// supertypes/subtypes (type hierarchy), clearing cached child trees and re-expanding root 0.
func (a *App) switchHierarchyDirection(dir string) {
	if dir == "" || dir == a.hierDirection {
		return
	}
	a.hierSeq++
	a.hierDirection = dir
	a.hierExpanded = make(map[string]bool)
	a.hierChildren = make(map[string][]engine.HierarchyNode)
	a.hierLoadingKeys = make(map[string]bool)
	a.hierListScroll.Y = 0
	a.hierErr = ""
	if len(a.hierRoots) > 0 {
		root0 := a.hierRoots[0]
		a.hierSelectedKey = hierarchyNodeKey(root0)
		rootCopy := root0
		a.hierSelectedNode = &rootCopy
		a.expandHierarchyNode(root0, nil)
	}
}

// expandHierarchyNode expands node in the current hierarchy tree, lazily fetching
// its children from LSP off the UI thread if not already cached.
func (a *App) expandHierarchyNode(node engine.HierarchyNode, ancestors map[string]bool) {
	key := hierarchyNodeKey(node)
	if key == "" || node.Cyclic || ancestors[key] {
		return
	}
	if a.hierExpanded == nil {
		a.hierExpanded = make(map[string]bool)
	}
	if a.hierChildren == nil {
		a.hierChildren = make(map[string][]engine.HierarchyNode)
	}
	if a.hierLoadingKeys == nil {
		a.hierLoadingKeys = make(map[string]bool)
	}
	a.hierExpanded[key] = true

	if _, cached := a.hierChildren[key]; cached {
		return
	}
	if len(node.Children) > 0 {
		a.hierChildren[key] = node.Children
		return
	}
	if a.hierLoadingKeys[key] {
		return
	}
	eng := a.eng
	if eng == nil {
		return
	}
	mode := a.hierMode
	if mode == "type" && node.RawType == nil {
		return
	}
	if mode != "type" && node.RawCall == nil {
		return
	}

	a.hierLoadingKeys[key] = true
	seq := a.hierSeq
	dir := a.hierDirection
	ancCopy := make(map[string]bool, len(ancestors)+1)
	for k, v := range ancestors {
		ancCopy[k] = v
	}
	ancCopy[key] = true

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), lspNavTimeout)
		defer cancel()
		var (
			children []engine.HierarchyNode
			err      error
		)
		if mode == "type" {
			children, err = eng.ExpandTypeHierarchyNode(ctx, node, dir, ancCopy)
		} else {
			children, err = eng.ExpandCallHierarchyNode(ctx, node, dir, ancCopy)
		}
		a.postUI(func() {
			if seq != a.hierSeq {
				return
			}
			delete(a.hierLoadingKeys, key)
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					a.statusMsg = a.tr("展开层级节点失败: ", "Failed to expand hierarchy node: ") + err.Error()
				}
				return
			}
			if a.hierChildren == nil {
				a.hierChildren = make(map[string][]engine.HierarchyNode)
			}
			if children == nil {
				children = []engine.HierarchyNode{}
			}
			a.hierChildren[key] = children
		})
	}()
}

func (a *App) flattenHierarchyRows() []hierFlatRow {
	var out []hierFlatRow
	var walk func(nodes []engine.HierarchyNode, depth int, parentPath string, ancestors map[string]bool)
	walk = func(nodes []engine.HierarchyNode, depth int, parentPath string, ancestors map[string]bool) {
		if depth > hierarchyMaxRenderDepth {
			return
		}
		for i, n := range nodes {
			nk := hierarchyNodeKey(n)
			pk := fmt.Sprintf("%s/%d:%s", parentPath, i, nk)
			isCyclic := n.Cyclic || (nk != "" && ancestors[nk])
			expanded := !isCyclic && a.hierExpanded != nil && a.hierExpanded[nk]
			loading := !isCyclic && a.hierLoadingKeys != nil && a.hierLoadingKeys[nk]

			var children []engine.HierarchyNode
			hasCached := false
			if a.hierChildren != nil {
				if ch, ok := a.hierChildren[nk]; ok {
					children = ch
					hasCached = true
				}
			}
			if !hasCached && len(n.Children) > 0 {
				children = n.Children
				hasCached = true
			}

			rowNode := n
			rowNode.Cyclic = isCyclic
			out = append(out, hierFlatRow{
				pathKey:       pk,
				nodeKey:       nk,
				node:          rowNode,
				depth:         depth,
				expanded:      expanded,
				loading:       loading,
				cyclic:        isCyclic,
				hasKnownEmpty: hasCached && len(children) == 0 && !loading,
				ancestors:     ancestors,
			})
			if expanded && !isCyclic && len(children) > 0 {
				nextAnc := make(map[string]bool, len(ancestors)+1)
				for k, v := range ancestors {
					nextAnc[k] = v
				}
				if nk != "" {
					nextAnc[nk] = true
				}
				walk(children, depth+1, pk, nextAnc)
			}
		}
	}
	walk(a.hierRoots, 0, "r", nil)
	return out
}

func (a *App) jumpToHierarchyNode(node engine.HierarchyNode) {
	targetPath := node.Path
	targetLine := node.Line
	targetCol := node.Col
	if targetPath == "" && len(node.CallSites) > 0 {
		targetPath = node.CallSites[0].Path
		targetLine = node.CallSites[0].Line
		targetCol = node.CallSites[0].Col
	}
	if targetPath == "" {
		return
	}
	a.pushHistory()
	a.navigateTo(targetPath, targetLine, targetCol)
}

// hierarchyPanelView renders the docked Call / Type Hierarchy panel inside the
// Bottom/Right Tool Drawer with a resizable two-pane split and syntax-highlighted preview.
func (a *App) hierarchyPanelView(c *ui.Context, p theme.Palette) {
	isType := a.hierMode == "type"

	availW, _ := a.viewportSize(c)
	if a.cfg.PanelDockRight && a.rightPanelW > 0 {
		availW = a.rightPanelW
	} else if a.showSidebar && a.sidebarWidth > 0 {
		availW -= a.sidebarWidth + theme.IslandGap
	}
	if availW < 440 {
		availW = 860
	}
	minLeftW := float32(220)
	maxLeftW := availW - 220
	if maxLeftW < minLeftW+40 {
		maxLeftW = minLeftW + 40
	}
	defLeftW := hierarchyDefaultListWidth
	if defLeftW > maxLeftW {
		defLeftW = maxLeftW
	}
	if defLeftW < minLeftW {
		defLeftW = minLeftW
	}
	if a.hierListWidth <= 0 {
		a.hierListWidth = defLeftW
	}
	if a.hierListWidth < minLeftW {
		a.hierListWidth = minLeftW
	}
	if a.hierListWidth > maxLeftW {
		a.hierListWidth = maxLeftW
	}

	ui.Column(c.Key("hier-panel-root")).Grow(1).FillWidth().MinHeight(0).Children(func() {
		// Top bar (32px): Mode badge, symbol name, direction toggle pills, Close button
		ui.Row(c.Key("hier-panel-topbar")).Height(32).Padding(0, 10).Gap(8).AlignItems(ui.Center).
			Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			modeBadge := "Call Hierarchy"
			badgeCol := p.Accent
			if isType {
				modeBadge = "Type Hierarchy"
				badgeCol = p.AIViolet
			}
			ui.Row(c.Key("hier-mode-badge")).Height(20).Padding(0, 7).Center().Radius(4).
				Background(badgeCol.Alpha(0.16)).Shrink(0).Children(func() {
				ui.Text(c, modeBadge).FontSize(10.5).Bold().TextColor(badgeCol).SingleLine()
			})

			sym := a.hierSymbol
			if sym == "" && len(a.hierRoots) > 0 {
				sym = a.hierRoots[0].Name
			}
			if sym == "" {
				sym = a.tr("未选择符号", "No symbol")
			}
			ui.Text(c, sym).FontSize(12).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")

			if isType {
				if searchOptChip(c, p, "hier-dir-super", a.tr("父类型 (Supertypes)", "Supertypes"), a.hierDirection == "supertypes" || a.hierDirection == "", a.tr("查看实现的接口与父类型", "Show supertypes")) {
					a.switchHierarchyDirection("supertypes")
				}
				if searchOptChip(c, p, "hier-dir-sub", a.tr("子类型 (Subtypes)", "Subtypes"), a.hierDirection == "subtypes", a.tr("查看实现此接口的子类型", "Show subtypes")) {
					a.switchHierarchyDirection("subtypes")
				}
			} else {
				if searchOptChip(c, p, "hier-dir-in", a.tr("被调用 (Incoming)", "Incoming"), a.hierDirection == "incoming" || a.hierDirection == "", a.tr("查看调用此符号的调用方", "Show incoming callers")) {
					a.switchHierarchyDirection("incoming")
				}
				if searchOptChip(c, p, "hier-dir-out", a.tr("调用了 (Outgoing)", "Outgoing"), a.hierDirection == "outgoing", a.tr("查看此符号调用的目标", "Show outgoing callees")) {
					a.switchHierarchyDirection("outgoing")
				}
			}

			if wincIconBtn(c, p, "hier-close", theme.IconClose, 20, false, false, a.tr("关闭层级面板", "Close Hierarchy Panel")) {
				a.showBottom = false
				a.panelMax = false
			}
		})

		// Split two-pane body: Left recursive tree + vertical sash + Right source preview
		ui.Row(c.Key("hier-panel-split")).Grow(1).FillWidth().MinHeight(0).AlignItems(ui.Stretch).Children(func() {
			leftCol := ui.Column(c.Key("hier-list-col")).Width(a.hierListWidth).Shrink(0).FillHeight().
				BorderWidth(0, 1, 0, 0).BorderColor(p.Border)
			if !a.hierDraggingSash && !c.WindowHidden() {
				leftCol.Transition(theme.NoTransition())
			}
			leftCol.Children(func() {
				if a.hierLoading {
					ui.Column(c.Key("hier-loading")).Grow(1).FillWidth().Center().Gap(8).Children(func() {
						wincSpinner(c, 16, p.Accent)
						ui.Text(c, a.tr("正在向语言服务器查询层级...", "Loading hierarchy from LSP...")).
							FontSize(11.5).TextColor(p.TextMuted)
					})
					return
				}
				if a.hierErr != "" {
					ui.Column(c.Key("hier-error")).Grow(1).FillWidth().Padding(16).Center().Gap(6).Children(func() {
						theme.DrawIcon(c, theme.IconAlert, 16, p.Error)
						ui.Text(c, a.hierErr).FontSize(11.5).TextColor(p.Error)
					})
					return
				}
				if len(a.hierRoots) == 0 {
					ui.Column(c.Key("hier-empty")).Grow(1).FillWidth().Padding(16).Center().Gap(4).Children(func() {
						ui.Text(c, a.tr("暂无层级数据", "No hierarchy items")).FontSize(12).Bold().TextColor(p.TextMuted)
						ui.Text(c, a.tr("在函数或类型上使用命令面板打开调用/类型层级", "Run Call or Type Hierarchy on a function or type")).
							FontSize(11).TextColor(p.TextDim)
					})
					return
				}

				rows := a.flattenHierarchyRows()
				ui.Scroll(c.Key("hier-list-scroll")).TrackScroll(&a.hierListScroll).Grow(1).FillWidth().Children(func() {
					ui.Column(c).Padding(4, 6).Gap(2).FillWidth().Children(func() {
						for _, flat := range rows {
							r := flat
							sel := r.nodeKey != "" && r.nodeKey == a.hierSelectedKey
							if sel && a.hierSelectedNode == nil {
								nCopy := r.node
								a.hierSelectedNode = &nCopy
							}
							indent := float32(6 + r.depth*14)
							rel := hierarchyNodeRelPath(a, r.node)
							locTip := fmt.Sprintf("%s · %s:%d", r.node.Name, rel, r.node.Line)
							row := ui.Row(c.Key("hier-row:"+r.pathKey)).Height(26).Padding(0, 6, 0, indent).Gap(5).
								AlignItems(ui.Center).Radius(theme.RadiusRow).Clip().Cursor(ui.CursorPointer).
								Tooltip(locTip)
							if sel {
								row.Background(p.Selected)
							} else if row.Hovered() {
								row.Background(p.Hover)
							}

							actionClicked := false
							row.Children(func() {
								switch {
								case r.cyclic:
									ui.Box(c.Key("hier-chev-spc:" + r.pathKey)).Width(16).Height(18).Shrink(0)
								case r.loading:
									ui.Row(c.Key("hier-spin:" + r.pathKey)).Width(16).Height(18).Center().Shrink(0).Children(func() {
										wincSpinner(c, 10, p.Accent)
									})
								default:
									chevBtn := ui.Row(c.Key("hier-chev:" + r.pathKey)).Width(16).Height(18).Center().
										Radius(3).Shrink(0).Cursor(ui.CursorPointer).
										Label(a.tr("展开/折叠 ", "Toggle ") + r.node.Name)
									if chevBtn.Hovered() {
										chevBtn.Background(p.Hover)
									}
									chevIcon := theme.IconChevR
									if r.expanded {
										chevIcon = theme.IconChevD
									}
									chevBtn.Children(func() {
										theme.DrawIcon(c, chevIcon, 9, p.TextDim)
									})
									if chevBtn.Clicked() {
										actionClicked = true
										if r.expanded {
											delete(a.hierExpanded, r.nodeKey)
										} else {
											a.expandHierarchyNode(r.node, r.ancestors)
										}
									}
								}

								tag, tagCol := hierarchyKindBadge(r.node.Kind, p)
								ui.Row(c.Key("hier-kind:" + r.pathKey)).Width(18).Height(16).Center().Radius(3).
									Background(tagCol.Alpha(0.16)).Shrink(0).Children(func() {
									ui.Text(c, tag).FontSize(9).Bold().TextColor(tagCol).SingleLine()
								})

								nameTxt := ui.Text(c, r.node.Name).FontSize(11.5).Shrink(0).SingleLine()
								if sel {
									nameTxt.Bold().TextColor(p.Text)
								} else {
									nameTxt.TextColor(p.Text)
								}

								if rel != "" && r.node.Line > 0 {
									ui.Textf(c, "%s:%d", rel, r.node.Line).FontSize(10.5).TextColor(p.TextDim).
										Grow(1).MinWidth(0).SingleLine().Ellipsis("…").FontFeatures("tnum")
								} else if r.node.Detail != "" {
									ui.Text(c, r.node.Detail).FontSize(10.5).TextColor(p.TextDim).
										Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
								} else {
									ui.Box(c).Grow(1)
								}

								if r.cyclic {
									ui.Row(c.Key("hier-cyc:"+r.pathKey)).Height(16).Padding(0, 5).Center().Radius(8).
										Background(p.Warning.Alpha(0.16)).Shrink(0).
										Tooltip(a.tr("循环引用（已阻止无限展开）", "Cyclic reference (expansion stopped)")).Children(func() {
										ui.Text(c, "↻").FontSize(10).Bold().TextColor(p.Warning).SingleLine()
									})
								}

								if (sel || row.Hovered()) && r.node.Path != "" {
									if wincIconBtn(c, p, "hier-jump:"+r.pathKey, theme.IconOpenExternal, 18, false, false, a.tr("跳转到源码", "Jump to source")) {
										actionClicked = true
										a.hierSelectedKey = r.nodeKey
										nCopy := r.node
										a.hierSelectedNode = &nCopy
										a.jumpToHierarchyNode(r.node)
									}
								}
							})

							if !actionClicked && row.DoubleClicked() {
								a.hierSelectedKey = r.nodeKey
								nCopy := r.node
								a.hierSelectedNode = &nCopy
								a.jumpToHierarchyNode(r.node)
							} else if !actionClicked && row.Clicked() {
								a.hierSelectedKey = r.nodeKey
								nCopy := r.node
								a.hierSelectedNode = &nCopy
							}

							if r.expanded && r.hasKnownEmpty {
								emptyIndent := float32(28 + r.depth*14)
								emptyLabel := a.tr("(无下级节点)", "(no items)")
								switch a.hierDirection {
								case "incoming":
									emptyLabel = a.tr("(无上游调用方)", "(no incoming callers)")
								case "outgoing":
									emptyLabel = a.tr("(无下游调用目标)", "(no outgoing calls)")
								case "supertypes":
									emptyLabel = a.tr("(无父类型 / 实现接口)", "(no supertypes)")
								case "subtypes":
									emptyLabel = a.tr("(无子类型 / 具体实现)", "(no subtypes)")
								}
								ui.Row(c.Key("hier-none:"+r.pathKey)).Height(22).Padding(0, 8, 0, emptyIndent).AlignItems(ui.Center).Children(func() {
									ui.Text(c, emptyLabel).FontSize(10.5).TextColor(p.TextDim).SingleLine()
								})
							}
						}
					})
				})
			})

			a.hierDraggingSash = wincVerticalSash(c, p, "hier-split-sash", &a.hierListWidth, minLeftW, maxLeftW, defLeftW, false)

			ui.Column(c.Key("hier-preview-col")).Grow(1).MinWidth(180).FillHeight().Children(func() {
				a.hierarchyPreviewPane(c, p)
			})
		})
	})
}

func (a *App) hierarchyPreviewPane(c *ui.Context, p theme.Palette) {
	ui.Column(c.Key("hier-preview-root")).Grow(1).FillWidth().Background(p.CardBg).Children(func() {
		sel := a.hierSelectedNode
		if sel == nil {
			ui.Column(c.Key("hier-prev-empty")).Grow(1).Center().Children(func() {
				ui.Text(c, a.tr("选中左侧层级节点预览源码上下文", "Select a hierarchy node to preview source")).
					FontSize(12).TextColor(p.TextDim)
			})
			return
		}

		rel := hierarchyNodeRelPath(a, *sel)
		targetLine := max(1, sel.Line)

		// Preview header bar (28px)
		ui.Row(c.Key("hier-prev-hdr")).Height(28).Padding(0, 10).Gap(6).AlignItems(ui.Center).
			Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			if rel != "" {
				theme.DrawFileIcon(c, filepath.Base(rel), p)
			}
			hdr := fmt.Sprintf(a.tr("%s · 第 %d 行", "%s · Line %d"), rel, targetLine)
			if rel == "" {
				hdr = sel.Name
			}
			ui.Text(c, hdr).FontSize(11).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			if sel.Detail != "" {
				ui.Text(c, sel.Detail).FontSize(10.5).TextColor(p.TextDim).Shrink(0).SingleLine()
			}
			if sel.Path != "" {
				if wincPillBtn(c, p, "hier-prev-jump", a.tr("跳转", "Jump"), false) {
					a.jumpToHierarchyNode(*sel)
				}
			}
		})

		if sel.Path == "" {
			ui.Column(c.Key("hier-prev-nopath")).Grow(1).Center().Children(func() {
				ui.Text(c, a.tr("该节点缺少源文件路径", "Source path unavailable for this node")).
					FontSize(11.5).TextColor(p.TextDim)
			})
			return
		}

		previewLines, previewTokens, startLine := a.sourcePreviewLinesAndTokens(sel.Path, rel, targetLine, 6)
		langName, tok := tokenizerForPath(rel)
		if langName == "" {
			langName, tok = tokenizerForPath(sel.Path)
		}
		font := a.diffCodeFont()

		ui.Scroll(c.Key("hier-prev-scroll")).Grow(1).FillWidth().Children(func() {
			ui.Column(c).Padding(6, 0).FillWidth().Children(func() {
				for i, txt := range previewLines {
					ln := startLine + i
					isHit := ln == targetLine
					lrow := ui.Row(c.Key(fmt.Sprintf("hprev:%d", ln))).Height(theme.CodeLineHeight).
						Padding(0, 12, 0, 0).AlignItems(ui.Center).Clip()
					if isHit {
						lrow.Background(p.CurrentLine).BorderWidth(0, 0, 0, 2).BorderColor(p.Accent)
					}
					lrow.Children(func() {
						numCol := p.Gutter
						if isHit {
							numCol = p.Accent
						}
						ui.Row(c).Width(42).Shrink(0).Padding(0, 8, 0, 0).Justify(ui.End).Children(func() {
							ui.Textf(c, "%d", ln).FontSize(11).TextColor(numCol).SingleLine().FontFeatures("tnum")
						})
						if i < len(previewTokens) && len(previewTokens[i]) > 0 {
							renderSyntaxDiffLineTokens(c, p, previewTokens[i], txt, nil, ui.Transparent, font)
						} else {
							renderSyntaxDiffLineNamed(c, p, langName, tok, txt, nil, ui.Transparent, font)
						}
					})
				}
			})
		})

		if len(sel.CallSites) > 0 {
			ui.Row(c.Key("hier-prev-sites")).Height(26).Padding(0, 10).Gap(6).AlignItems(ui.Center).
				Background(p.GroupBg).BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
				ui.Textf(c, a.tr("调用点 (%d):", "Call sites (%d):"), len(sel.CallSites)).
					FontSize(10.5).Bold().TextColor(p.TextDim).Shrink(0)
				for i, cs := range sel.CallSites {
					if i >= 6 {
						break
					}
					site := cs
					if searchOptChip(c, p, fmt.Sprintf("hier-site-%d", i), fmt.Sprintf(":%d", site.Line), false, strings.TrimSpace(site.Preview)) {
						a.pushHistory()
						a.navigateTo(site.Path, site.Line, site.Col)
					}
				}
			})
		}
	})
}

// --- LSP Server-Initiated Window Handlers (window/showMessageRequest & window/showDocument) ---

// registerLSPWindowHandlers wires Engine's server-initiated LSP window/showMessageRequest
// and window/showDocument callbacks to Gode's UI layer.
func (a *App) registerLSPWindowHandlers(eng *engine.Engine) {
	if eng == nil {
		return
	}

	eng.SetLSPMessageRequestHandler(func(title string, msgType int, actions []string) (string, bool) {
		a.winMu.RLock()
		hasWin := a.win != nil
		a.winMu.RUnlock()
		if !hasWin {
			return "", false
		}

		ch := make(chan lspMsgReqReply, 1)
		actionsCopy := slices.Clone(actions)
		a.postUI(func() {
			if a.lspMsgReqReplyCh != nil {
				a.resolveLSPMessageRequest("", false)
			}
			a.lspMsgReqTitle = title
			a.lspMsgReqType = msgType
			a.lspMsgReqActions = actionsCopy
			a.lspMsgReqReplyCh = ch
			a.lspMsgReqOpen = true
		})

		timer := time.NewTimer(lspMsgReqTimeout)
		defer timer.Stop()
		select {
		case reply := <-ch:
			return reply.action, reply.ok
		case <-timer.C:
			a.postUI(func() {
				if a.lspMsgReqReplyCh == ch {
					a.lspMsgReqOpen = false
					a.lspMsgReqReplyCh = nil
				}
			})
			return "", false
		}
	})

	eng.SetLSPShowDocumentHandler(func(uri string, external bool, sel *lsp.Range) bool {
		trimmed := strings.TrimSpace(uri)
		if trimmed == "" {
			return false
		}
		if external {
			openFileExternally(trimmed)
			return true
		}
		path := filepath.Clean(lsp.URIToPath(trimmed))
		if path == "" || path == "." {
			return false
		}
		line, col := 1, 1
		var selCopy *lsp.Range
		if sel != nil {
			r := *sel
			selCopy = &r
			line = max(1, r.Start.Line+1)
			col = max(1, r.Start.Character+1)
		}
		a.postUI(func() {
			a.pushHistory()
			a.navigateTo(path, line, col)
			if selCopy != nil {
				a.selectLSPRangeInTab(path, *selCopy)
			}
		})
		return true
	})
}

func (a *App) selectLSPRangeInTab(absPath string, rng lsp.Range) {
	tab := a.tabs[filepath.Clean(absPath)]
	if tab == nil || tab.doc == nil || tab.doc.Buffer == nil || tab.editor == nil {
		return
	}
	startOff := lspPosToBufOffset(tab.doc.Buffer, rng.Start)
	endOff := lspPosToBufOffset(tab.doc.Buffer, rng.End)
	if endOff < startOff {
		startOff, endOff = endOff, startOff
	}
	if endOff > startOff {
		tab.editor.Select(startOff, endOff)
	}
}

func lspPosToBufOffset(buf *editor.Buffer, pos lsp.Position) int {
	if buf == nil || buf.LineCount() == 0 {
		return 0
	}
	line := max(0, min(pos.Line, buf.LineCount()-1))
	lineText := buf.Line(line)
	colBytes := lspUTF16ToByteCol(lineText, pos.Character)
	return buf.Offset(editor.Pos{Line: line, Col: colBytes})
}

func lspUTF16ToByteCol(line string, u16Col int) int {
	if u16Col <= 0 {
		return 0
	}
	units := 0
	byteIdx := 0
	for byteIdx < len(line) && units < u16Col {
		r, size := utf8.DecodeRuneInString(line[byteIdx:])
		if r == utf8.RuneError && size == 1 {
			units++
		} else {
			units += utf16.RuneLen(r)
		}
		byteIdx += size
	}
	return byteIdx
}

// resolveLSPMessageRequest delivers the user's choice back to the blocked LSP
// window/showMessageRequest handler without ever blocking or leaking.
func (a *App) resolveLSPMessageRequest(action string, ok bool) {
	ch := a.lspMsgReqReplyCh
	a.lspMsgReqOpen = false
	a.lspMsgReqReplyCh = nil
	if ch != nil {
		select {
		case ch <- lspMsgReqReply{action: action, ok: ok}:
		default:
		}
	}
}

// lspMessageRequestModal renders the dialog for server-initiated LSP window/showMessageRequest.
func (a *App) lspMessageRequestModal(c *ui.Context, p theme.Palette) {
	if !a.lspMsgReqOpen {
		return
	}

	icon := theme.IconInfo
	iconCol := p.Accent
	hdrTitle := a.tr("语言服务器提示", "LSP Message")
	switch a.lspMsgReqType {
	case 1: // Error
		icon = theme.IconErrorCircle
		iconCol = p.Error
		hdrTitle = a.tr("语言服务器错误", "LSP Error")
	case 2: // Warning
		icon = theme.IconAlert
		iconCol = p.Warning
		hdrTitle = a.tr("语言服务器警告", "LSP Warning")
	case 3: // Info
		icon = theme.IconInfo
		iconCol = p.Accent
		hdrTitle = a.tr("语言服务器提示", "LSP Message")
	}

	wincDialog(c, p, &a.lspMsgReqOpen, 480, 200, true, func() {
		ui.Column(c.Key("lsp-msgreq-root")).Fill().Children(func() {
			// Header
			ui.Row(c.Key("lsp-msgreq-hdr")).Height(40).Padding(0, 14).Gap(8).AlignItems(ui.Center).
				Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				theme.DrawIcon(c, icon, 15, iconCol)
				ui.Text(c, hdrTitle).FontSize(13).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				if wincIconBtn(c, p, "lsp-msgreq-close", theme.IconClose, 20, false, false, a.tr("关闭", "Close")) {
					a.resolveLSPMessageRequest("", false)
				}
			})

			// Body message
			ui.Scroll(c.Key("lsp-msgreq-body")).Grow(1).FillWidth().Children(func() {
				ui.Column(c).Padding(12, 16).FillWidth().Children(func() {
					ui.Text(c, a.lspMsgReqTitle).FontSize(12.5).TextColor(p.Text).FillWidth()
				})
			})

			// Footer actions + Cancel
			ui.Row(c.Key("lsp-msgreq-footer")).Height(46).Padding(0, 14).Gap(8).AlignItems(ui.Center).
				Background(p.GroupBg).BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
				ui.Box(c).Grow(1)
				if wincPillBtn(c, p, "lsp-msgreq-cancel", a.tr("取消", "Cancel"), false) {
					a.resolveLSPMessageRequest("", false)
				}
				for i, actionTitle := range a.lspMsgReqActions {
					act := actionTitle
					if wincPillBtn(c, p, fmt.Sprintf("lsp-msgreq-act-%d", i), act, i == 0) {
						a.resolveLSPMessageRequest(act, true)
					}
				}
			})
		})
	})

	// If dismissed via Esc or backdrop click, immediately unblock the waiting LSP server.
	if !a.lspMsgReqOpen {
		a.resolveLSPMessageRequest("", false)
	}
}

// --- Modernize Action ---

// runModernizeFixes applies gopls source.fixAll / modernize code actions to the
// active document off the UI thread and displays a toast summary.
func (a *App) runModernizeFixes() {
	tab := a.currentTab()
	doc, _ := a.activeNavTarget(tab)
	if doc == nil {
		a.notifyToast(
			a.tr("modernize 现代 Go 修复", "Go Modernize Fixes"),
			a.tr("请先打开 Go 源文件", "Open a Go source file first"),
			"warning",
		)
		return
	}
	eng := a.eng
	if eng == nil {
		return
	}
	a.statusMsg = a.tr("正在运行 modernize 现代 Go 修复...", "Running Go modernize fixes...")

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), lspRefactorTimeout)
		defer cancel()
		files, err := eng.ApplyModernizeFixes(ctx, doc)
		a.postUI(func() {
			if err != nil {
				msg := a.formatNavError(doc, err)
				a.statusMsg = a.tr("modernize 修复失败: ", "Modernize fixes failed: ") + msg
				a.notifyToast(
					a.tr("modernize 现代 Go 修复失败", "Go Modernize Fixes Failed"),
					msg,
					"error",
				)
				return
			}
			if len(files) == 0 {
				msg := a.tr("当前文件无需 modernize 现代 Go 修复", "No Go modernize fixes needed for current file")
				a.statusMsg = msg
				a.notifyToast(
					a.tr("modernize 现代 Go 修复", "Go Modernize Fixes"),
					msg,
					"info",
				)
				return
			}
			a.refreshFiles()
			a.refreshGit()
			msg := fmt.Sprintf(a.tr("已更新 %d 个文件", "Updated %d file(s)"), len(files))
			a.statusMsg = a.tr("已应用 modernize 现代 Go 修复：", "Applied Go modernize fixes: ") + msg
			a.notifyToast(
				a.tr("已应用 modernize 现代 Go 修复", "Applied Go Modernize Fixes"),
				msg,
				"success",
			)
		})
	}()
}
