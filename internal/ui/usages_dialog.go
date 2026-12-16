package ui

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/egoist/mygo/plugins/glass"
	"github.com/egoist/mygo/ui"

	"gode/internal/engine"
	"gode/internal/theme"
)

type usagesFilterCache struct {
	dataSeq  uint64
	firstPtr *engine.UsageItem
	count    int
	filter   string
	query    string
	items    []engine.UsageItem

	countsSeq      uint64
	countsFirstPtr *engine.UsageItem
	countsLen      int
	calls          int
	tests          int
	decls          int
}

type navChoicesFilterCache struct {
	dataSeq  uint64
	firstPtr *engine.NavChoice
	count    int
	filter   string
	query    string
	items    []engine.NavChoice

	countsSeq      uint64
	countsFirstPtr *engine.NavChoice
	countsLen      int
	impls          int
	tests          int
	ifaces         int
}

type usagePreviewCache struct {
	valid   bool
	dataSeq uint64
	path    string
	line    int
	docVer  uint64
	lines   []engine.SearchPreviewLine
}

// findUsages queries gopls textDocument/references off the UI thread and opens
// Winc's lightweight floating Places/Usages peek card anchored beside the mouse
// (or editor caret when invoked via keyboard shortcuts via findUsagesAnchored).
func (a *App) findUsages(doc *engine.Document, offset int) {
	a.findUsagesAnchored(doc, offset, a.capturePointerAnchor(doc, offset))
}

func (a *App) findUsagesAnchored(doc *engine.Document, offset int, anchor popupAnchor) {
	a.findUsagesAnchoredWithDefs(doc, offset, anchor, nil)
}

func (a *App) findUsagesAnchoredWithDefs(doc *engine.Document, offset int, anchor popupAnchor, knownDefs []engine.LocationInfo) {
	if doc == nil {
		return
	}
	eng := a.eng
	if eng == nil {
		return
	}
	a.closeNavChoices()
	a.usagesSeq++
	seq := a.usagesSeq
	if a.usagesCancel != nil {
		a.usagesCancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), lspUsagesTimeout)
	a.usagesCancel = cancel

	a.usagesOpen = true
	a.usagesLoading = true
	a.usagesErr = ""
	a.usagesSelIdx = 0
	a.usagesFilter = "all"
	a.usagesQuery = ""
	a.usagesAnchor = anchor
	a.usagesScroll.Y = 0
	a.usagesPanelScroll.Y = 0
	a.usagesScrollToSel = false
	if a.usagesCollapsed != nil {
		clear(a.usagesCollapsed)
	}
	a.statusMsg = a.tr("正在通过语言服务器查找用法...", "Finding usages via LSP...")

	go func() {
		defer cancel()
		res, err := eng.ReferencesAtOffsetWithDefs(ctx, doc, offset, true, knownDefs)
		a.postUI(func() {
			if seq != a.usagesSeq {
				return
			}
			a.usagesCancel = nil
			a.usagesLoading = false
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				msg := a.formatNavError(doc, err)
				a.usagesErr = msg
				a.usagesItems = nil
				a.usagesDataSeq++
				a.usagePreviewCache.valid = false
				a.statusMsg = "Find Usages 失败: " + msg
				return
			}
			a.usagesSymbol = res.Symbol
			a.usagesItems = res.Items
			a.usagesDataSeq++
			a.usagePreviewCache.valid = false
			a.usagesSelIdx = 0
			a.usagesScroll.Y = 0
			a.usagesPanelScroll.Y = 0
			a.usagesScrollToSel = false
			if len(res.Items) == 0 {
				a.statusMsg = fmt.Sprintf("未找到 %s 的其他引用", res.Symbol)
			} else {
				a.statusMsg = fmt.Sprintf("找到 %s 的 %d 处用法", res.Symbol, len(res.Items))
			}
		})
	}()
}

// windowedRowRange computes the visible half-open slice range [first, last)
// for a virtualized fixed-stride list inside a scrollable viewport.
func windowedRowRange(scrollY, viewH, padTop, stride float32, total, overscan int) (first, last int) {
	if total <= 0 || stride <= 0 {
		return 0, 0
	}
	if viewH <= 0 {
		viewH = 320
	}
	visTop := scrollY - padTop - float32(overscan)*stride
	if visTop < 0 {
		visTop = 0
	}
	visBottom := scrollY - padTop + viewH + float32(overscan)*stride
	first, last = visibleRowRange(0, stride, total, visTop, visBottom)
	if last <= first {
		// Guard against stale scrollY beyond the end of a freshly filtered list.
		maxRows := int(viewH/stride) + overscan + 2
		if maxRows < 1 {
			maxRows = 1
		}
		return 0, min(total, maxRows)
	}
	return first, last
}

// ensureVirtualRowVisible scrolls st just enough so row idx is inside the
// viewport and returns the effective scrollY to use during the current frame.
func ensureVirtualRowVisible(st *ui.ScrollState, idx int, padTop, stride, viewH float32) float32 {
	if st == nil {
		return 0
	}
	sy := st.Y
	if idx < 0 || stride <= 0 || viewH <= 0 {
		return sy
	}
	rowTop := padTop + float32(idx)*stride
	rowBottom := rowTop + stride
	if rowTop < sy {
		target := rowTop - padTop
		if target < 0 {
			target = 0
		}
		st.Y = target
		return target
	}
	if rowBottom > sy+viewH {
		target := rowBottom - viewH + padTop
		if target < 0 {
			target = 0
		}
		st.Y = target
		return target
	}
	return sy
}

func matchesLocationQuery(relPath, preview, query string) bool {
	tokens := strings.Fields(strings.ToLower(strings.TrimSpace(query)))
	if len(tokens) == 0 {
		return true
	}
	hay := strings.ToLower(relPath + " " + preview)
	for _, tok := range tokens {
		if !strings.Contains(hay, tok) {
			return false
		}
	}
	return true
}

func cycleFilterKey(current string, keys []string, delta int) string {
	if len(keys) <= 1 {
		return current
	}
	idx := 0
	for i, k := range keys {
		if k == current || (k == "all" && current == "") {
			idx = i
			break
		}
	}
	next := (idx + delta%len(keys) + len(keys)) % len(keys)
	return keys[next]
}

func (a *App) filteredUsages() []engine.UsageItem {
	filter := a.usagesFilter
	query := strings.TrimSpace(a.usagesQuery)
	if (filter == "" || filter == "all") && query == "" {
		return a.usagesItems
	}
	var firstPtr *engine.UsageItem
	if len(a.usagesItems) > 0 {
		firstPtr = &a.usagesItems[0]
	}
	if a.usagesCache.dataSeq == a.usagesDataSeq &&
		a.usagesCache.firstPtr == firstPtr &&
		a.usagesCache.count == len(a.usagesItems) &&
		a.usagesCache.filter == filter &&
		a.usagesCache.query == query &&
		a.usagesCache.items != nil {
		return a.usagesCache.items
	}
	tokens := strings.Fields(strings.ToLower(query))
	out := make([]engine.UsageItem, 0, len(a.usagesItems))
	for _, it := range a.usagesItems {
		if filter == "call" && it.Kind != "call" {
			continue
		}
		if filter == "test" && it.Kind != "test" {
			continue
		}
		if len(tokens) > 0 && !matchesLocationTokens(it.Location.RelPath, it.Location.Preview, tokens) {
			continue
		}
		out = append(out, it)
	}
	a.usagesCache.dataSeq = a.usagesDataSeq
	a.usagesCache.firstPtr = firstPtr
	a.usagesCache.count = len(a.usagesItems)
	a.usagesCache.filter = filter
	a.usagesCache.query = query
	a.usagesCache.items = out
	return out
}

func matchesLocationTokens(relPath, preview string, tokens []string) bool {
	if len(tokens) == 0 {
		return true
	}
	hay := strings.ToLower(relPath + " " + preview)
	for _, tok := range tokens {
		if !strings.Contains(hay, tok) {
			return false
		}
	}
	return true
}

func (a *App) cachedUsageCounts() (calls, tests, decls int) {
	var firstPtr *engine.UsageItem
	if len(a.usagesItems) > 0 {
		firstPtr = &a.usagesItems[0]
	}
	if a.usagesCache.countsSeq == a.usagesDataSeq &&
		a.usagesCache.countsFirstPtr == firstPtr &&
		a.usagesCache.countsLen == len(a.usagesItems) {
		return a.usagesCache.calls, a.usagesCache.tests, a.usagesCache.decls
	}
	calls, tests, decls = usageCounts(a.usagesItems)
	a.usagesCache.countsSeq = a.usagesDataSeq
	a.usagesCache.countsFirstPtr = firstPtr
	a.usagesCache.countsLen = len(a.usagesItems)
	a.usagesCache.calls = calls
	a.usagesCache.tests = tests
	a.usagesCache.decls = decls
	return calls, tests, decls
}

func usageCounts(items []engine.UsageItem) (calls, tests, decls int) {
	for _, it := range items {
		switch it.Kind {
		case "call":
			calls++
		case "test":
			tests++
		case "decl":
			decls++
		}
	}
	return
}

func usageKindStyle(kind string, p theme.Palette) (label string, col ui.Color) {
	switch kind {
	case "call":
		return "CALL", p.Accent
	case "test":
		return "TEST", p.Warning
	default:
		return "DECL", p.TextDim
	}
}

// usagesModal renders Winc's exact lightweight floating Places/Usages card (view/editor/places.rs):
// - Zero heavy dark scrim, zero double border, auto-hugging height (no giant empty space!)
// - Compact header (symbol name + count + subtle filter + Dock to Panel icon)
// - Scannable 28px rows: file icon + filename:line + amber-highlighted symbol in code line
// - Single click or Enter jumps straight to the target; clean 24px full-path footer.
func (a *App) usagesModal(c *ui.Context, p theme.Palette) {
	if !a.usagesOpen {
		return
	}
	items := a.filteredUsages()
	if a.usagesSelIdx >= len(items) {
		a.usagesSelIdx = 0
	}
	calls, tests, _ := a.cachedUsageCounts()
	var filterKeys []string
	if calls > 0 && tests > 0 {
		filterKeys = []string{"all", "call", "test"}
	}
	cycleUsageTab := func(delta int) {
		if len(filterKeys) < 2 {
			return
		}
		a.usagesFilter = cycleFilterKey(a.usagesFilter, filterKeys, delta)
		a.usagesSelIdx = 0
		a.usagesScroll.Y = 0
		a.usagesScrollToSel = false
	}

	// Auto-hugging list height (up to 9 rows max, bounded by viewport height so it never clips!)
	winW, winH := a.viewportSize(c)
	visibleRows := len(items)
	if visibleRows < 1 {
		visibleRows = 1
	}
	if visibleRows > 9 {
		visibleRows = 9
	}
	listH := float32(visibleRows)*29 + 8
	availH := winH - max(float32(12), c.TitleBar().Height+6) - float32(theme.StatusBarHeight+8)
	if maxList := availH - 98; maxList > 56 && listH > maxList {
		listH = maxList
	}
	estH := 35 + 30 + listH + 26 + 4

	wincAnchoredFloatingCard(c, p, "usages", &a.usagesOpen, 700, estH, a.usagesAnchor, winW, winH, func(cardW float32) {
		leftColW := min(float32(220), cardW*0.44)
		prevQuery := a.usagesQuery
		prevFilter := a.usagesFilter
		// Compact 34px Winc header row
		ui.Row(c).Height(34).Padding(0, 10, 0, 12).Gap(6).AlignItems(ui.Center).
			BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			sym := a.usagesSymbol
			if sym == "" {
				sym = "Usages"
			}
			ui.Text(c, sym).FontSize(12.5).Bold().TextColor(p.Text).MinWidth(0).SingleLine().Ellipsis("…")
			if a.usagesLoading {
				ui.Text(c, "查询中...").FontSize(11).TextColor(p.TextDim).Shrink(0).SingleLine()
			} else if strings.TrimSpace(a.usagesQuery) != "" {
				ui.Textf(c, "%d/%d 处用法", len(items), len(a.usagesItems)).FontSize(11).TextColor(p.Accent).Shrink(0).SingleLine()
			} else {
				ui.Textf(c, "%d 处用法", len(a.usagesItems)).FontSize(11).TextColor(p.TextMuted).Shrink(0).SingleLine()
			}
			ui.Box(c).Grow(1)

			// Subtle filter pills only when both production and test usages exist
			if calls > 0 && tests > 0 {
				if searchOptChip(c, p, "uf-all", "全部", a.usagesFilter == "all" || a.usagesFilter == "", "显示全部引用 (Tab 切换)") {
					a.usagesFilter = "all"
					a.usagesSelIdx = 0
				}
				if searchOptChip(c, p, "uf-call", fmt.Sprintf("生产 %d", calls), a.usagesFilter == "call", "仅生产调用 (Tab 切换)") {
					a.usagesFilter = "call"
					a.usagesSelIdx = 0
				}
				if searchOptChip(c, p, "uf-test", fmt.Sprintf("测试 %d", tests), a.usagesFilter == "test", "仅测试引用 (Tab 切换)") {
					a.usagesFilter = "test"
					a.usagesSelIdx = 0
				}
			}

			if wincIconBtn(c, p, "uf-dock", theme.IconPanel, 22, false, false, "在底部面板中固定并预览上下文") {
				a.usagesOpen = false
				a.showBottom = true
				a.bottomTab = bottomUsages
			}
			if wincIconBtn(c, p, "uf-close", theme.IconClose, 20, false, false, "关闭 (Esc)") {
				a.usagesOpen = false
			}
		})

		// Slim 30px auto-focused instant keyword filter bar (type directly to filter; Tab cycles pills!)
		handledKey := false
		resetScroll := false
		ui.Row(c).Height(30).Padding(0, 10, 0, 11).Gap(6).AlignItems(ui.Center).
			Background(p.GroupBg.Alpha(0.55)).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			theme.DrawIcon(c, theme.IconSearch, 11.5, p.TextDim)
			ph := a.tr("输入关键字过滤文件或代码…", "Type to filter files or code…")
			if len(filterKeys) >= 2 {
				ph = a.tr("输入关键字过滤文件或代码… (Tab 切换分类)", "Type to filter… (Tab to switch category)")
			}
			ui.TextInput(c.Key("usages-filter-input"), &a.usagesQuery).Grow(1).AutoFocus().
				Background(ui.Transparent).BorderWidth(0).Placeholder(ph).
				OnTextKey(func(k ui.TextKey) bool {
					switch {
					case k.Key == ui.KeyEscape && k.Mods == 0:
						handledKey = true
						a.usagesOpen = false
						return true
					case k.Key == ui.KeyTab && (k.Mods == 0 || k.Mods == ui.Shift):
						handledKey = true
						if len(filterKeys) >= 2 {
							if k.Mods == ui.Shift {
								cycleUsageTab(-1)
							} else {
								cycleUsageTab(1)
							}
						}
						return true
					case k.Key == ui.KeyDown && k.Mods == 0:
						handledKey = true
						if len(items) > 0 {
							a.usagesSelIdx = (a.usagesSelIdx + 1) % len(items)
							a.usagesScrollToSel = true
						}
						return true
					case k.Key == ui.KeyUp && k.Mods == 0:
						handledKey = true
						if len(items) > 0 {
							a.usagesSelIdx = (a.usagesSelIdx - 1 + len(items)) % len(items)
							a.usagesScrollToSel = true
						}
						return true
					case k.Key == ui.KeyEnter && k.Mods == 0:
						handledKey = true
						if len(items) > 0 {
							idx := min(a.usagesSelIdx, len(items)-1)
							loc := items[idx].Location
							a.pushHistory()
							a.navigateTo(loc.Path, loc.Line, loc.Col)
							a.usagesOpen = false
						}
						return true
					}
					return false
				})
			if a.usagesQuery != "" {
				if wincIconBtn(c, p, "uf-clear-q", theme.IconClose, 18, false, false, a.tr("清除筛选", "Clear filter")) {
					a.usagesQuery = ""
					a.usagesSelIdx = 0
				}
			}
		})
		if a.usagesQuery != prevQuery || a.usagesFilter != prevFilter {
			a.usagesSelIdx = 0
			a.usagesScroll.Y = 0
			resetScroll = true
			items = a.filteredUsages()
		}

		// Fallback keyboard navigation when focus is outside the search input
		if !handledKey {
			if len(filterKeys) >= 2 {
				if c.Shortcut(ui.Shift, ui.KeyTab) {
					cycleUsageTab(-1)
					a.usagesScroll.Y = 0
					resetScroll = true
					items = a.filteredUsages()
				} else if c.Shortcut(0, ui.KeyTab) {
					cycleUsageTab(1)
					a.usagesScroll.Y = 0
					resetScroll = true
					items = a.filteredUsages()
				}
			}
			if len(items) > 0 {
				if c.Shortcut(0, ui.KeyDown) {
					a.usagesSelIdx = (a.usagesSelIdx + 1) % len(items)
					a.usagesScrollToSel = true
				}
				if c.Shortcut(0, ui.KeyUp) {
					a.usagesSelIdx = (a.usagesSelIdx - 1 + len(items)) % len(items)
					a.usagesScrollToSel = true
				}
				if c.Shortcut(0, ui.KeyEnter) {
					idx := min(a.usagesSelIdx, len(items)-1)
					loc := items[idx].Location
					a.pushHistory()
					a.navigateTo(loc.Path, loc.Line, loc.Col)
					a.usagesOpen = false
					return
				}
			}
		}

		const (
			usageRowH      float32 = 28
			usageRowGap    float32 = 1
			usageRowStride float32 = usageRowH + usageRowGap
			usagePadTop    float32 = 4
		)
		scrollY := a.usagesScroll.Y
		if resetScroll {
			scrollY = 0
			a.usagesScrollToSel = false
		} else if a.usagesScrollToSel && len(items) > 0 {
			scrollY = ensureVirtualRowVisible(&a.usagesScroll, a.usagesSelIdx, usagePadTop, usageRowStride, listH)
			a.usagesScrollToSel = false
		}

		ui.Scroll(c.Key("usages-scroll")).Height(listH).FillWidth().TrackScroll(&a.usagesScroll).Children(func() {
			ui.Column(c).Padding(usagePadTop, 5).Gap(usageRowGap).FillWidth().Children(func() {
				if a.usagesLoading {
					ui.Text(c, "正在通过 gopls 检索跨包引用...").FontSize(11.5).TextColor(p.TextDim).Padding(5, 8)
					return
				}
				if a.usagesErr != "" {
					ui.Text(c, "⚠ "+a.usagesErr).FontSize(11.5).TextColor(p.Error).Padding(5, 8)
					return
				}
				if len(items) == 0 {
					emptyMsg := "未找到其他用法"
					if strings.TrimSpace(a.usagesQuery) != "" {
						emptyMsg = "无匹配筛选结果"
					}
					ui.Text(c, emptyMsg).FontSize(11.5).TextColor(p.TextDim).Padding(5, 8)
					return
				}
				first, last := windowedRowRange(scrollY, listH, usagePadTop, usageRowStride, len(items), 4)
				if first > 0 {
					ui.Box(c.Key("usg-top-spacer")).Height(float32(first)*usageRowStride - usageRowGap).Shrink(0).FillWidth()
				}
				for i := first; i < last; i++ {
					it := items[i]
					sel := i == a.usagesSelIdx
					loc := it.Location
					row := ui.Row(c.Key(fmt.Sprintf("usg:%s:%d:%d", loc.RelPath, loc.Line, i))).
						Height(usageRowH).Padding(0, 8).Gap(8).AlignItems(ui.Center).Radius(theme.RadiusRow).
						Clip().Cursor(ui.CursorPointer).Tooltip(strings.TrimSpace(loc.Preview))
					if sel {
						row.Background(p.Selected)
					} else if row.Hovered() {
						row.Background(p.Hover)
					}
					row.Children(func() {
						// Left column: file icon + filename:line + subtle TEST/DECL badge
						ui.Row(c).Width(leftColW).Shrink(0).FillHeight().Gap(5).AlignItems(ui.Center).Clip().Children(func() {
							theme.DrawFileIcon(c, filepath.Base(loc.RelPath), p)
							ui.Text(c, filepath.Base(loc.RelPath)).FontSize(12).TextColor(p.Text).MinWidth(0).SingleLine().Ellipsis("…")
							ui.Textf(c, ":%d", loc.Line).FontSize(11).TextColor(p.TextDim).Shrink(0).SingleLine().FontFeatures("tnum")
							if it.Kind == "test" || it.Kind == "decl" {
								kLbl, kCol := usageKindStyle(it.Kind, p)
								ui.Text(c, kLbl).FontSize(9.5).Bold().TextColor(kCol).Shrink(0).SingleLine()
							}
						})
						// Right column: Winc places.rs amber-highlighted symbol inside single-line clipped code snippet!
						renderAmberSymbolSnippet(c, p, loc.Preview, a.usagesSymbol, sel)
					})
					if row.Clicked() {
						a.pushHistory()
						a.navigateTo(loc.Path, loc.Line, loc.Col)
						a.usagesOpen = false
						return
					}
				}
				if last < len(items) {
					ui.Box(c.Key("usg-bot-spacer")).Height(float32(len(items)-last)*usageRowStride - usageRowGap).Shrink(0).FillWidth()
				}
			})
		})

		// Compact 24px Winc footer showing selected item's full relative path & line
		if len(items) > 0 && a.usagesSelIdx < len(items) {
			cur := items[a.usagesSelIdx].Location
			ui.Row(c).Height(25).Padding(0, 12).Gap(8).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
				ui.Textf(c, "%s:%d", cur.RelPath, cur.Line).FontSize(10.5).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				ui.Text(c, "点击或 Enter 跳转").FontSize(10).TextColor(p.TextDim).Shrink(0).SingleLine()
			})
		}
	})
}

func (a *App) filteredNavChoices() []engine.NavChoice {
	filter := a.navChoicesFilter
	query := strings.TrimSpace(a.navChoicesQuery)
	if (filter == "" || filter == "all") && query == "" {
		return a.navChoices
	}
	var firstPtr *engine.NavChoice
	if len(a.navChoices) > 0 {
		firstPtr = &a.navChoices[0]
	}
	if a.navChoicesCache.dataSeq == a.navChoicesDataSeq &&
		a.navChoicesCache.firstPtr == firstPtr &&
		a.navChoicesCache.count == len(a.navChoices) &&
		a.navChoicesCache.filter == filter &&
		a.navChoicesCache.query == query &&
		a.navChoicesCache.items != nil {
		return a.navChoicesCache.items
	}
	tokens := strings.Fields(strings.ToLower(query))
	out := make([]engine.NavChoice, 0, len(a.navChoices))
	for _, ch := range a.navChoices {
		if filter != "" && filter != "all" {
			if filter == "impl" {
				if ch.Kind != "impl" && ch.Kind != "" {
					continue
				}
			} else if ch.Kind != filter {
				continue
			}
		}
		if len(tokens) > 0 && !matchesLocationTokens(ch.Location.RelPath, ch.Location.Preview, tokens) {
			continue
		}
		out = append(out, ch)
	}
	a.navChoicesCache.dataSeq = a.navChoicesDataSeq
	a.navChoicesCache.firstPtr = firstPtr
	a.navChoicesCache.count = len(a.navChoices)
	a.navChoicesCache.filter = filter
	a.navChoicesCache.query = query
	a.navChoicesCache.items = out
	return out
}

func (a *App) cachedNavChoiceCounts() (impls, tests, ifaces int) {
	var firstPtr *engine.NavChoice
	if len(a.navChoices) > 0 {
		firstPtr = &a.navChoices[0]
	}
	if a.navChoicesCache.countsSeq == a.navChoicesDataSeq &&
		a.navChoicesCache.countsFirstPtr == firstPtr &&
		a.navChoicesCache.countsLen == len(a.navChoices) {
		return a.navChoicesCache.impls, a.navChoicesCache.tests, a.navChoicesCache.ifaces
	}
	impls, tests, ifaces = navChoiceCounts(a.navChoices)
	a.navChoicesCache.countsSeq = a.navChoicesDataSeq
	a.navChoicesCache.countsFirstPtr = firstPtr
	a.navChoicesCache.countsLen = len(a.navChoices)
	a.navChoicesCache.impls = impls
	a.navChoicesCache.tests = tests
	a.navChoicesCache.ifaces = ifaces
	return impls, tests, ifaces
}

func navChoiceCounts(items []engine.NavChoice) (impls, tests, ifaces int) {
	for _, ch := range items {
		switch ch.Kind {
		case "test":
			tests++
		case "interface":
			ifaces++
		case "def":
			// Generic definition candidate (not an implementation bucket)
		default:
			impls++
		}
	}
	return
}

func navChoiceKindStyle(kind string, p theme.Palette) (label string, col ui.Color) {
	switch kind {
	case "test":
		return "TEST", p.Warning
	case "interface":
		return "IFACE", p.Accent
	case "def":
		return "DEF", p.Accent
	default:
		return "IMPL", p.GitAdd
	}
}

// navChoicesModal renders Implementations / Parent Interfaces using the exact same
// Winc mouse-following Liquid Glass floating peek card as usagesModal (replacing
// the legacy bottom-docked navChoicesPane strip).
func (a *App) navChoicesModal(c *ui.Context, p theme.Palette) {
	if !a.navChoicesOpen || len(a.navChoices) == 0 {
		a.closeNavChoices()
		return
	}

	items := a.filteredNavChoices()
	if a.navChoicesSelIdx >= len(items) {
		a.navChoicesSelIdx = 0
	}
	impls, tests, ifaces := a.cachedNavChoiceCounts()
	var filterKeys []string
	kindBuckets := 0
	if impls > 0 {
		kindBuckets++
	}
	if tests > 0 {
		kindBuckets++
	}
	if ifaces > 0 {
		kindBuckets++
	}
	if kindBuckets >= 2 {
		filterKeys = append(filterKeys, "all")
		if impls > 0 {
			filterKeys = append(filterKeys, "impl")
		}
		if tests > 0 {
			filterKeys = append(filterKeys, "test")
		}
		if ifaces > 0 {
			filterKeys = append(filterKeys, "interface")
		}
	}
	cycleNavTab := func(delta int) {
		if len(filterKeys) < 2 {
			return
		}
		a.navChoicesFilter = cycleFilterKey(a.navChoicesFilter, filterKeys, delta)
		a.navChoicesSelIdx = 0
		a.navChoicesScroll.Y = 0
		a.navChoicesScrollToSel = false
	}

	winW, winH := a.viewportSize(c)
	visibleRows := len(items)
	if visibleRows < 1 {
		visibleRows = 1
	}
	if visibleRows > 9 {
		visibleRows = 9
	}
	listH := float32(visibleRows)*29 + 8
	availH := winH - max(float32(12), c.TitleBar().Height+6) - float32(theme.StatusBarHeight+8)
	if maxList := availH - 98; maxList > 56 && listH > maxList {
		listH = maxList
	}
	estH := 35 + 30 + listH + 26 + 4

	wincAnchoredFloatingCard(c, p, "nav-choices", &a.navChoicesOpen, 700, estH, a.navChoicesAnchor, winW, winH, func(cardW float32) {
		leftColW := min(float32(220), cardW*0.44)
		prevQuery := a.navChoicesQuery
		prevFilter := a.navChoicesFilter
		// Compact 34px Winc header row
		ui.Row(c).Height(34).Padding(0, 10, 0, 12).Gap(6).AlignItems(ui.Center).
			BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			sym := a.navChoicesSymbol
			if sym == "" {
				if a.navChoicesParent {
					sym = a.tr("父级接口", "Parent Interfaces")
				} else if a.navChoicesSource == engine.NavSourceAST {
					sym = a.tr("候选定义", "Candidate Definitions")
				} else {
					sym = a.tr("接口实现", "Implementations")
				}
			}
			ui.Text(c, sym).FontSize(12.5).Bold().TextColor(p.Text).MinWidth(0).SingleLine().Ellipsis("…")
			suffix := "个接口实现"
			if a.navChoicesParent {
				suffix = "个父级接口"
			} else if a.navChoicesSource == engine.NavSourceAST {
				suffix = a.tr("个候选位置", "candidates")
			}
			if strings.TrimSpace(a.navChoicesQuery) != "" {
				ui.Textf(c, "%d/%d %s", len(items), len(a.navChoices), suffix).FontSize(11).TextColor(p.Accent).Shrink(0).SingleLine()
			} else {
				ui.Textf(c, "%d %s", len(a.navChoices), suffix).FontSize(11).TextColor(p.TextMuted).Shrink(0).SingleLine()
			}
			if a.navChoicesSource == engine.NavSourceAST {
				tagLabel := a.tr("⚡ 快速 AST 候选", "⚡ AST Candidates")
				if a.navChoicesFallbackReason == "indexing" {
					tagLabel = a.tr("⚡ 快速 AST 候选 · 索引中", "⚡ AST Candidates · Indexing")
				}
				tagTip := a.tr("基于本地语法保守匹配的候选结果，请选择确认跳转", "Conservative local AST candidates — select a target to jump")
				ui.Row(c.Key("navc-ast-badge")).Height(19).Padding(0, 6).Center().Radius(4).Shrink(0).
					Background(p.Accent.Alpha(0.14)).BorderWidth(1).BorderColor(p.Accent.Alpha(0.30)).
					Tooltip(tagTip).Children(func() {
					ui.Text(c, tagLabel).FontSize(10).Bold().TextColor(p.Accent).SingleLine()
				})
			}
			ui.Box(c).Grow(1)

			// Show filter pills only when multiple categories (impl / test / interface) exist
			if kindBuckets >= 2 {
				if searchOptChip(c, p, "ncf-all", "全部", a.navChoicesFilter == "all" || a.navChoicesFilter == "", "显示全部结果 (Tab 切换)") {
					a.navChoicesFilter = "all"
					a.navChoicesSelIdx = 0
				}
				if impls > 0 {
					if searchOptChip(c, p, "ncf-impl", fmt.Sprintf("生产 %d", impls), a.navChoicesFilter == "impl", "仅生产实现 (Tab 切换)") {
						a.navChoicesFilter = "impl"
						a.navChoicesSelIdx = 0
					}
				}
				if tests > 0 {
					if searchOptChip(c, p, "ncf-test", fmt.Sprintf("测试 %d", tests), a.navChoicesFilter == "test", "仅测试/Mock 实现 (Tab 切换)") {
						a.navChoicesFilter = "test"
						a.navChoicesSelIdx = 0
					}
				}
				if ifaces > 0 {
					if searchOptChip(c, p, "ncf-iface", fmt.Sprintf("接口 %d", ifaces), a.navChoicesFilter == "interface", "仅接口声明 (Tab 切换)") {
						a.navChoicesFilter = "interface"
						a.navChoicesSelIdx = 0
					}
				}
			}

			if wincIconBtn(c, p, "ncf-close", theme.IconClose, 20, false, false, "关闭 (Esc)") {
				a.closeNavChoices()
			}
		})

		// Slim 30px auto-focused instant keyword filter bar (type directly to filter; Tab cycles pills!)
		handledKey := false
		resetScroll := false
		ui.Row(c).Height(30).Padding(0, 10, 0, 11).Gap(6).AlignItems(ui.Center).
			Background(p.GroupBg.Alpha(0.55)).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			theme.DrawIcon(c, theme.IconSearch, 11.5, p.TextDim)
			ph := a.tr("输入关键字过滤文件或代码…", "Type to filter files or code…")
			if len(filterKeys) >= 2 {
				ph = a.tr("输入关键字过滤文件或代码… (Tab 切换分类)", "Type to filter… (Tab to switch category)")
			}
			ui.TextInput(c.Key("nav-choices-filter-input"), &a.navChoicesQuery).Grow(1).AutoFocus().
				Background(ui.Transparent).BorderWidth(0).Placeholder(ph).
				OnTextKey(func(k ui.TextKey) bool {
					switch {
					case k.Key == ui.KeyEscape && k.Mods == 0:
						handledKey = true
						a.closeNavChoices()
						return true
					case k.Key == ui.KeyTab && (k.Mods == 0 || k.Mods == ui.Shift):
						handledKey = true
						if len(filterKeys) >= 2 {
							if k.Mods == ui.Shift {
								cycleNavTab(-1)
							} else {
								cycleNavTab(1)
							}
						}
						return true
					case k.Key == ui.KeyDown && k.Mods == 0:
						handledKey = true
						if len(items) > 0 {
							a.navChoicesSelIdx = (a.navChoicesSelIdx + 1) % len(items)
							a.navChoicesScrollToSel = true
						}
						return true
					case k.Key == ui.KeyUp && k.Mods == 0:
						handledKey = true
						if len(items) > 0 {
							a.navChoicesSelIdx = (a.navChoicesSelIdx - 1 + len(items)) % len(items)
							a.navChoicesScrollToSel = true
						}
						return true
					case k.Key == ui.KeyEnter && k.Mods == 0:
						handledKey = true
						if len(items) > 0 {
							idx := min(a.navChoicesSelIdx, len(items)-1)
							ch := items[idx]
							a.pushHistory()
							a.navigateTo(ch.Location.Path, ch.Location.Line, ch.Location.Col)
							a.statusMsg = fmt.Sprintf("跳转到 %s:%d", ch.Location.RelPath, ch.Location.Line)
							a.closeNavChoices()
						}
						return true
					}
					return false
				})
			if a.navChoicesQuery != "" {
				if wincIconBtn(c, p, "ncf-clear-q", theme.IconClose, 18, false, false, a.tr("清除筛选", "Clear filter")) {
					a.navChoicesQuery = ""
					a.navChoicesSelIdx = 0
				}
			}
		})
		if a.navChoicesQuery != prevQuery || a.navChoicesFilter != prevFilter {
			a.navChoicesSelIdx = 0
			a.navChoicesScroll.Y = 0
			resetScroll = true
			items = a.filteredNavChoices()
		}

		// Fallback keyboard navigation when focus is outside the search input
		if !handledKey {
			if len(filterKeys) >= 2 {
				if c.Shortcut(ui.Shift, ui.KeyTab) {
					cycleNavTab(-1)
					a.navChoicesScroll.Y = 0
					resetScroll = true
					items = a.filteredNavChoices()
				} else if c.Shortcut(0, ui.KeyTab) {
					cycleNavTab(1)
					a.navChoicesScroll.Y = 0
					resetScroll = true
					items = a.filteredNavChoices()
				}
			}
			if len(items) > 0 {
				if c.Shortcut(0, ui.KeyDown) {
					a.navChoicesSelIdx = (a.navChoicesSelIdx + 1) % len(items)
					a.navChoicesScrollToSel = true
				}
				if c.Shortcut(0, ui.KeyUp) {
					a.navChoicesSelIdx = (a.navChoicesSelIdx - 1 + len(items)) % len(items)
					a.navChoicesScrollToSel = true
				}
				if c.Shortcut(0, ui.KeyEnter) {
					idx := min(a.navChoicesSelIdx, len(items)-1)
					ch := items[idx]
					a.pushHistory()
					a.navigateTo(ch.Location.Path, ch.Location.Line, ch.Location.Col)
					a.statusMsg = fmt.Sprintf("跳转到 %s:%d", ch.Location.RelPath, ch.Location.Line)
					a.closeNavChoices()
					return
				}
			}
		}

		const (
			navRowH      float32 = 28
			navRowGap    float32 = 1
			navRowStride float32 = navRowH + navRowGap
			navPadTop    float32 = 4
		)
		scrollY := a.navChoicesScroll.Y
		if resetScroll {
			scrollY = 0
			a.navChoicesScrollToSel = false
		} else if a.navChoicesScrollToSel && len(items) > 0 {
			scrollY = ensureVirtualRowVisible(&a.navChoicesScroll, a.navChoicesSelIdx, navPadTop, navRowStride, listH)
			a.navChoicesScrollToSel = false
		}

		ui.Scroll(c.Key("nav-choices-scroll")).Height(listH).FillWidth().TrackScroll(&a.navChoicesScroll).Children(func() {
			ui.Column(c).Padding(navPadTop, 5).Gap(navRowGap).FillWidth().Children(func() {
				if len(items) == 0 {
					ui.Text(c, "当前筛选下无匹配结果").FontSize(11.5).TextColor(p.TextDim).Padding(5, 8)
					return
				}
				first, last := windowedRowRange(scrollY, listH, navPadTop, navRowStride, len(items), 4)
				if first > 0 {
					ui.Box(c.Key("navc-top-spacer")).Height(float32(first)*navRowStride - navRowGap).Shrink(0).FillWidth()
				}
				for i := first; i < last; i++ {
					ch := items[i]
					sel := i == a.navChoicesSelIdx
					loc := ch.Location
					row := ui.Row(c.Key(fmt.Sprintf("navc:%s:%d:%d", loc.RelPath, loc.Line, i))).
						Height(navRowH).Padding(0, 8).Gap(8).AlignItems(ui.Center).Radius(theme.RadiusRow).
						Clip().Cursor(ui.CursorPointer).Tooltip(strings.TrimSpace(loc.Preview))
					if sel {
						row.Background(p.Selected)
					} else if row.Hovered() {
						row.Background(p.Hover)
					}
					row.Children(func() {
						// Left column: file icon + filename:line + subtle TEST / IFACE badge
						ui.Row(c).Width(leftColW).Shrink(0).FillHeight().Gap(5).AlignItems(ui.Center).Clip().Children(func() {
							theme.DrawFileIcon(c, filepath.Base(loc.RelPath), p)
							ui.Text(c, filepath.Base(loc.RelPath)).FontSize(12).TextColor(p.Text).MinWidth(0).SingleLine().Ellipsis("…")
							ui.Textf(c, ":%d", loc.Line).FontSize(11).TextColor(p.TextDim).Shrink(0).SingleLine().FontFeatures("tnum")
							if ch.Kind == "test" || ch.Kind == "interface" {
								kLbl, kCol := navChoiceKindStyle(ch.Kind, p)
								ui.Text(c, kLbl).FontSize(9.5).Bold().TextColor(kCol).Shrink(0).SingleLine()
							}
						})
						// Right column: warm amber highlighted symbol inside single-line clipped code snippet
						renderAmberSymbolSnippet(c, p, loc.Preview, a.navChoicesSymbol, sel)
					})
					if row.Clicked() {
						a.pushHistory()
						a.navigateTo(loc.Path, loc.Line, loc.Col)
						a.statusMsg = fmt.Sprintf("跳转到 %s:%d", loc.RelPath, loc.Line)
						a.closeNavChoices()
						return
					}
				}
				if last < len(items) {
					ui.Box(c.Key("navc-bot-spacer")).Height(float32(len(items)-last)*navRowStride - navRowGap).Shrink(0).FillWidth()
				}
			})
		})

		// Compact 25px Winc footer showing selected item's full relative path & line
		if len(items) > 0 && a.navChoicesSelIdx < len(items) {
			cur := items[a.navChoicesSelIdx].Location
			ui.Row(c).Height(25).Padding(0, 12).Gap(8).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
				ui.Textf(c, "%s:%d", cur.RelPath, cur.Line).FontSize(10.5).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				ui.Text(c, "点击或 Enter 跳转").FontSize(10).TextColor(p.TextDim).Shrink(0).SingleLine()
			})
		}
	})
	if !a.navChoicesOpen && len(a.navChoices) > 0 {
		a.closeNavChoices()
	}
}

// navPendingPillView renders a lightweight, non-blocking cursor-anchored pill
// after a navigation lookup exceeds 150ms, showing live phase/indexing progress
// and a clickable cancel (×) button without stealing editor focus.
func (a *App) navPendingPillView(c *ui.Context, p theme.Palette) {
	if !a.navPendingVisible || a.navCancel == nil || a.navChoicesOpen || a.usagesOpen {
		return
	}
	vw, vh := a.viewportSize(c)
	if vw <= 0 {
		vw = 1280
	}
	if vh <= 0 {
		vh = 820
	}
	topInset := max(float32(12), c.TitleBar().Height+6)
	bottomInset := max(float32(12), float32(theme.StatusBarHeight+8))
	const (
		pillH   float32 = 28
		sidePad float32 = 12
	)
	pillMaxW := min(float32(360), max(float32(180), vw-24))

	label := a.livePendingNavLabel()
	if label == "" {
		label = a.tr("正在查找定义...", "Looking up definition...")
	}

	left := (vw - pillMaxW) * 0.5
	top := topInset + 10
	if a.navPendingAnchor.Valid {
		left = a.navPendingAnchor.X - 18
		topY := a.navPendingAnchor.TopY
		bottomY := a.navPendingAnchor.BottomY
		if bottomY < topY {
			bottomY = topY
		}
		belowY := bottomY + 6
		aboveY := topY - 6 - pillH
		if belowY+pillH <= vh-bottomInset {
			top = belowY
		} else if aboveY >= topInset {
			top = aboveY
		} else {
			top = vh - bottomInset - pillH
		}
	}
	if left+pillMaxW > vw-sidePad {
		left = vw - pillMaxW - sidePad
	}
	if left < sidePad {
		left = sidePad
	}
	maxTop := vh - bottomInset - pillH
	if maxTop < topInset {
		maxTop = max(float32(12), vh-pillH-12)
	}
	if top > maxTop {
		top = maxTop
	}
	if top < topInset {
		top = topInset
	}
	hardMaxTop := max(float32(12), vh-pillH-12)
	if top > hardMaxTop {
		top = hardMaxTop
	}
	if top < 12 {
		top = 12
	}

	shadowAlpha := float32(0.32)
	tintAlpha := float32(0.92)
	if !p.Dark {
		shadowAlpha = 0.14
		tintAlpha = 0.94
	}

	ui.Overlay(c, func() {
		ui.Row(c.Key("nav-pending-pill")).Absolute().Left(left).Top(top).Height(pillH).MaxWidth(pillMaxW).
			Padding(0, 6, 0, 10).Gap(7).AlignItems(ui.Center).Radius(14).
			Material(glass.Glass{Tint: p.PopupBg.Alpha(tintAlpha), Clarity: 0.32}).
			BorderWidth(1).BorderColor(p.PopupBorder).
			Shadow(0, 6, 18, 0, ui.RGBA(0, 0, 0, shadowAlpha)).
			Tooltip(label).Children(func() {
			wincSpinner(c, 12, p.Accent).Shrink(0)
			ui.Text(c, label).FontSize(11.5).TextColor(p.Text).MinWidth(0).MaxWidth(max(float32(60), pillMaxW-56)).SingleLine().Ellipsis("…")
			if wincIconBtn(c, p, "nav-pending-cancel", theme.IconClose, 18, false, false, a.tr("取消跳转 (Esc)", "Cancel navigation (Esc)")) {
				a.cancelPendingNav()
			}
		})
	})
}

func normalizeSingleLineSnippet(line string) string {
	line = strings.TrimSpace(line)
	if line == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(line))
	prevSpace := false
	for _, r := range line {
		if r == '\r' || r == '\n' || r == '\t' {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		prevSpace = r == ' '
		b.WriteRune(r)
	}
	return b.String()
}

func trimSnippetPrefix(before string, maxRunes int) string {
	rs := []rune(before)
	if len(rs) <= maxRunes {
		return before
	}
	return "…" + string(rs[len(rs)-maxRunes:])
}

// renderAmberSymbolSnippet renders a code line with Winc's signature warm amber
// highlight behind the matched symbol name (view/editor/places.rs), strictly
// single-line and clipped so long calls never wrap or collide with sibling rows.
func renderAmberSymbolSnippet(c *ui.Context, p theme.Palette, line, sym string, selected bool) {
	codeCol := p.TextMuted
	if selected {
		codeCol = p.Text
	}
	amberBg := p.Warning.Alpha(0.24)
	clean := normalizeSingleLineSnippet(line)
	ui.Row(c).Grow(1).MinWidth(0).FillHeight().AlignItems(ui.Center).Clip().Children(func() {
		if sym == "" {
			ui.Text(c, clean).FontSize(11.5).TextColor(codeCol).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			return
		}
		idx := strings.Index(clean, sym)
		if idx < 0 {
			ui.Text(c, clean).FontSize(11.5).TextColor(codeCol).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			return
		}
		if idx > 0 {
			before := trimSnippetPrefix(clean[:idx], 26)
			ui.Text(c, before).FontSize(11.5).TextColor(codeCol).Shrink(0).SingleLine()
		}
		ui.Text(c, clean[idx:idx+len(sym)]).FontSize(11.5).Bold().TextColor(p.Text).Background(amberBg).Radius(2).Shrink(0).SingleLine()
		if idx+len(sym) < len(clean) {
			ui.Text(c, clean[idx+len(sym):]).FontSize(11.5).TextColor(codeCol).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		}
	})
}

type usagesTreeRowKind int

const (
	usagesTreeDir usagesTreeRowKind = iota
	usagesTreeFile
	usagesTreeItem
)

type usagesTreeRow struct {
	kind     usagesTreeRowKind
	key      string
	label    string
	relPath  string
	depth    int
	count    int
	itemIdx  int
	collapse bool
}

type indexedUsageItem struct {
	idx  int
	item engine.UsageItem
}

func (a *App) buildUsagesTreeRows(items []engine.UsageItem) ([]usagesTreeRow, []string) {
	if len(items) == 0 {
		return nil, nil
	}
	indexed := make([]indexedUsageItem, len(items))
	for i, it := range items {
		indexed[i] = indexedUsageItem{idx: i, item: it}
	}
	tree := buildCompactDirTree(indexed, func(x indexedUsageItem) string {
		return x.item.Location.RelPath
	}, true)

	var rows []usagesTreeRow
	var allKeys []string

	type fileBucket struct {
		relPath string
		base    string
		items   []indexedUsageItem
	}
	groupFiles := func(list []indexedUsageItem) []*fileBucket {
		var order []*fileBucket
		byRel := make(map[string]*fileBucket, len(list))
		for _, x := range list {
			rel := filepath.ToSlash(x.item.Location.RelPath)
			fb, ok := byRel[rel]
			if !ok {
				fb = &fileBucket{
					relPath: rel,
					base:    filepath.Base(rel),
				}
				byRel[rel] = fb
				order = append(order, fb)
			}
			fb.items = append(fb.items, x)
		}
		return order
	}

	var emitNode func(n *dirTreeNode[indexedUsageItem], depth int, isRoot bool)
	emitNode = func(n *dirTreeNode[indexedUsageItem], depth int, isRoot bool) {
		fileDepth := depth
		if !isRoot {
			dirKey := "dir:" + n.FullPath
			allKeys = append(allKeys, dirKey)
			collapsed := a.usagesCollapsed != nil && a.usagesCollapsed[dirKey]
			rows = append(rows, usagesTreeRow{
				kind:     usagesTreeDir,
				key:      dirKey,
				label:    n.Name,
				relPath:  n.FullPath,
				depth:    depth,
				count:    n.Total,
				collapse: collapsed,
			})
			if collapsed {
				return
			}
			fileDepth = depth + 1
		}
		for _, d := range n.Dirs {
			emitNode(d, fileDepth, false)
		}
		for _, fb := range groupFiles(n.Items) {
			fileKey := "file:" + fb.relPath
			allKeys = append(allKeys, fileKey)
			collapsed := a.usagesCollapsed != nil && a.usagesCollapsed[fileKey]
			rows = append(rows, usagesTreeRow{
				kind:     usagesTreeFile,
				key:      fileKey,
				label:    fb.base,
				relPath:  fb.relPath,
				depth:    fileDepth,
				count:    len(fb.items),
				collapse: collapsed,
			})
			if collapsed {
				continue
			}
			for _, x := range fb.items {
				rows = append(rows, usagesTreeRow{
					kind:    usagesTreeItem,
					key:     fmt.Sprintf("item:%s:%d:%d", fb.relPath, x.item.Location.Line, x.idx),
					relPath: fb.relPath,
					depth:   fileDepth + 1,
					itemIdx: x.idx,
				})
			}
		}
	}
	emitNode(tree, 0, true)
	return rows, allKeys
}

func (a *App) toggleUsagesCollapsed(key string) {
	if a.usagesCollapsed == nil {
		a.usagesCollapsed = make(map[string]bool)
	}
	if a.usagesCollapsed[key] {
		delete(a.usagesCollapsed, key)
	} else {
		a.usagesCollapsed[key] = true
	}
}

// usagesPanelView renders the docked Usages tab inside the Bottom/Right Panel Island
// (with a draggable left/right split sash, IDEA-style directory grouping, and side-by-side code context preview).
func (a *App) usagesPanelView(c *ui.Context, p theme.Palette) {
	items := a.filteredUsages()
	if a.usagesSelIdx >= len(items) {
		a.usagesSelIdx = 0
	}
	calls, tests, _ := a.cachedUsageCounts()

	rowW := a.usagesRowHandle.Bounds(c).W
	if rowW < 400 {
		rowW = 960
	}
	minLeftW := float32(220)
	maxLeftW := rowW - 220
	if maxLeftW < minLeftW+40 {
		maxLeftW = minLeftW + 40
	}
	defLeftW := rowW * 0.50
	if defLeftW < minLeftW {
		defLeftW = minLeftW
	}
	if defLeftW > maxLeftW {
		defLeftW = maxLeftW
	}
	if a.usagesListWidth <= 0 {
		a.usagesListWidth = defLeftW
	}
	if a.usagesListWidth < minLeftW {
		a.usagesListWidth = minLeftW
	}
	if a.usagesListWidth > maxLeftW {
		a.usagesListWidth = maxLeftW
	}

	var treeRows []usagesTreeRow
	var allGroupKeys []string
	if a.cfg.UsagesGroupByDir {
		treeRows, allGroupKeys = a.buildUsagesTreeRows(items)
	}

	ui.Row(c.Key("usages-panel-split")).Bind(&a.usagesRowHandle).Grow(1).FillWidth().AlignItems(ui.Stretch).Children(func() {
		leftCol := ui.Column(c.Key("usages-list-col")).Width(a.usagesListWidth).Shrink(0).FillHeight().
			BorderWidth(0, 1, 0, 0).BorderColor(p.Border)
		if !a.usagesDraggingSash && !c.WindowHidden() {
			leftCol.Transition(theme.NoTransition())
		}
		leftCol.Children(func() {
			ui.Row(c).Height(28).Padding(0, 8, 0, 10).Gap(5).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				lbl := "Usages"
				if a.usagesSymbol != "" {
					lbl = fmt.Sprintf("Usages of %s (%d)", a.usagesSymbol, len(a.usagesItems))
				}
				ui.Text(c, lbl).FontSize(11).Bold().TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				if searchOptChip(c, p, "up-all", a.tr("全部", "All"), a.usagesFilter == "all" || a.usagesFilter == "", a.tr("全部用法", "All usages")) {
					a.usagesFilter = "all"
					a.usagesSelIdx = 0
					a.usagesPanelScroll.Y = 0
				}
				if searchOptChip(c, p, "up-call", fmt.Sprintf(a.tr("生产 %d", "Prod %d"), calls), a.usagesFilter == "call", a.tr("生产调用", "Production calls")) {
					a.usagesFilter = "call"
					a.usagesSelIdx = 0
					a.usagesPanelScroll.Y = 0
				}
				if searchOptChip(c, p, "up-test", fmt.Sprintf(a.tr("测试 %d", "Tests %d"), tests), a.usagesFilter == "test", a.tr("测试调用", "Test calls")) {
					a.usagesFilter = "test"
					a.usagesSelIdx = 0
					a.usagesPanelScroll.Y = 0
				}
				groupTip := a.tr("按目录与文件分组（点击切换平铺列表）", "Group by directory & file (click for flat list)")
				if !a.cfg.UsagesGroupByDir {
					groupTip = a.tr("按目录与文件分组", "Group by directory & file")
				}
				if searchOptChip(c, p, "up-group-dir", a.tr("按目录", "Dirs"), a.cfg.UsagesGroupByDir, groupTip) {
					a.cfg.UsagesGroupByDir = !a.cfg.UsagesGroupByDir
					a.usagesPanelScroll.Y = 0
					a.persistSettings()
				}
				if a.cfg.UsagesGroupByDir && len(allGroupKeys) > 0 {
					anyCollapsed := false
					for _, k := range allGroupKeys {
						if a.usagesCollapsed != nil && a.usagesCollapsed[k] {
							anyCollapsed = true
							break
						}
					}
					tip := a.tr("折叠全部目录与文件", "Collapse all directories & files")
					if anyCollapsed {
						tip = a.tr("展开全部目录与文件", "Expand all directories & files")
					}
					if wincIconBtn(c, p, "up-collapse-all", theme.IconCollapseAll, 20, anyCollapsed, false, tip) {
						if a.usagesCollapsed == nil {
							a.usagesCollapsed = make(map[string]bool)
						}
						if anyCollapsed {
							clear(a.usagesCollapsed)
						} else {
							for _, k := range allGroupKeys {
								a.usagesCollapsed[k] = true
							}
						}
						a.usagesPanelScroll.Y = 0
					}
				}
			})
			const (
				panelRowH      float32 = 26
				panelRowGap    float32 = 2
				panelRowStride float32 = panelRowH + panelRowGap
				panelPadTop    float32 = 4
			)
			panelViewH := a.usagesPanelHandle.Bounds(c).H
			if panelViewH < 80 {
				panelViewH = 320
			}
			ui.Scroll(c.Key("usages-panel-scroll")).Bind(&a.usagesPanelHandle).TrackScroll(&a.usagesPanelScroll).Grow(1).FillWidth().Children(func() {
				ui.Column(c).Padding(panelPadTop, 6).Gap(panelRowGap).FillWidth().Children(func() {
					if a.cfg.UsagesGroupByDir {
						first, last := windowedRowRange(a.usagesPanelScroll.Y, panelViewH, panelPadTop, panelRowStride, len(treeRows), 5)
						if first > 0 {
							ui.Box(c.Key("up-top-spacer")).Height(float32(first)*panelRowStride - panelRowGap).Shrink(0).FillWidth()
						}
						for i := first; i < last; i++ {
							tr := treeRows[i]
							indent := float32(6 + tr.depth*14)
							switch tr.kind {
							case usagesTreeDir:
								dirRow := ui.Row(c.Key("upt:"+tr.key)).Height(panelRowH).Padding(0, 8, 0, indent).Gap(5).
									AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
									Tooltip(tr.relPath).Transition(theme.HoverTransition())
								if dirRow.Hovered() {
									dirRow.Background(p.Hover)
								}
								dirRow.Children(func() {
									chev := theme.IconChevD
									fIcon := theme.IconFolderOpen
									if tr.collapse {
										chev = theme.IconChevR
										fIcon = theme.IconFolder
									}
									theme.DrawIcon(c, chev, 9, p.TextDim)
									theme.DrawIcon(c, fIcon, 12.5, p.Accent.Alpha(0.85))
									ui.Text(c, tr.label).FontSize(11.5).Bold().TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
									ui.Row(c).Height(16).Padding(0, 6).Center().Radius(8).Background(p.Hover).Shrink(0).Children(func() {
										ui.Textf(c, "%d", tr.count).FontSize(9.5).TextColor(p.TextDim).FontFeatures("tnum")
									})
								})
								if dirRow.Clicked() {
									a.toggleUsagesCollapsed(tr.key)
								}
							case usagesTreeFile:
								fileRow := ui.Row(c.Key("upt:"+tr.key)).Height(panelRowH).Padding(0, 8, 0, indent).Gap(5).
									AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
									Tooltip(tr.relPath).Transition(theme.HoverTransition())
								if fileRow.Hovered() {
									fileRow.Background(p.Hover)
								}
								fileRow.Children(func() {
									chev := theme.IconChevD
									if tr.collapse {
										chev = theme.IconChevR
									}
									theme.DrawIcon(c, chev, 9, p.TextDim)
									theme.DrawFileIcon(c, tr.label, p)
									ui.Text(c, tr.label).FontSize(11.5).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
									ui.Row(c).Height(16).Padding(0, 6).Center().Radius(8).Background(p.Accent.Alpha(0.14)).Shrink(0).Children(func() {
										ui.Textf(c, "%d", tr.count).FontSize(9.5).Bold().TextColor(p.Accent).FontFeatures("tnum")
									})
								})
								if fileRow.Clicked() {
									a.toggleUsagesCollapsed(tr.key)
								}
							case usagesTreeItem:
								it := items[tr.itemIdx]
								sel := tr.itemIdx == a.usagesSelIdx
								loc := it.Location
								row := ui.Row(c.Key("upt:"+tr.key)).Height(panelRowH).Padding(0, 8, 0, indent).Gap(6).
									AlignItems(ui.Center).Radius(theme.RadiusRow).Clip().Cursor(ui.CursorPointer).
									Tooltip(strings.TrimSpace(loc.Preview))
								if sel {
									row.Background(p.Selected)
								} else if row.Hovered() {
									row.Background(p.Hover)
								}
								row.Children(func() {
									kLbl, kCol := usageKindStyle(it.Kind, p)
									ui.Text(c, kLbl).FontSize(9.5).Bold().TextColor(kCol).Shrink(0).SingleLine()
									ui.Textf(c, ":%d", loc.Line).FontSize(10.5).TextColor(p.TextDim).Shrink(0).SingleLine().FontFeatures("tnum")
									renderAmberSymbolSnippet(c, p, loc.Preview, a.usagesSymbol, sel)
								})
								if row.Clicked() {
									a.usagesSelIdx = tr.itemIdx
									a.pushHistory()
									a.navigateTo(loc.Path, loc.Line, loc.Col)
								}
							}
						}
						if last < len(treeRows) {
							ui.Box(c.Key("up-bot-spacer")).Height(float32(len(treeRows)-last)*panelRowStride - panelRowGap).Shrink(0).FillWidth()
						}
						return
					}

					first, last := windowedRowRange(a.usagesPanelScroll.Y, panelViewH, panelPadTop, panelRowStride, len(items), 5)
					if first > 0 {
						ui.Box(c.Key("up-top-spacer")).Height(float32(first)*panelRowStride - panelRowGap).Shrink(0).FillWidth()
					}
					for i := first; i < last; i++ {
						it := items[i]
						sel := i == a.usagesSelIdx
						loc := it.Location
						row := ui.Row(c.Key(fmt.Sprintf("up:%s:%d:%d", loc.RelPath, loc.Line, i))).
							Height(panelRowH).Padding(0, 8).Gap(6).AlignItems(ui.Center).Radius(theme.RadiusRow).Clip().
							Cursor(ui.CursorPointer).Tooltip(strings.TrimSpace(loc.Preview))
						if sel {
							row.Background(p.Selected)
						} else if row.Hovered() {
							row.Background(p.Hover)
						}
						row.Children(func() {
							kLbl, kCol := usageKindStyle(it.Kind, p)
							ui.Text(c, kLbl).FontSize(9.5).Bold().TextColor(kCol).Shrink(0).SingleLine()
							theme.DrawFileIcon(c, filepath.Base(loc.RelPath), p)
							ui.Textf(c, "%s:%d", loc.RelPath, loc.Line).FontSize(11).TextColor(p.TextMuted).Shrink(0).SingleLine()
							renderAmberSymbolSnippet(c, p, loc.Preview, a.usagesSymbol, sel)
						})
						if row.Clicked() {
							a.usagesSelIdx = i
							a.pushHistory()
							a.navigateTo(loc.Path, loc.Line, loc.Col)
						}
					}
					if last < len(items) {
						ui.Box(c.Key("up-bot-spacer")).Height(float32(len(items)-last)*panelRowStride - panelRowGap).Shrink(0).FillWidth()
					}
				})
			})
		})

		a.usagesDraggingSash = wincVerticalSash(c, p, "usages-split-sash", &a.usagesListWidth, minLeftW, maxLeftW, defLeftW, false)

		ui.Column(c.Key("usages-preview-col")).Grow(1).MinWidth(180).FillHeight().Children(func() {
			a.usagePreviewPane(c, p, items)
		})
	})
}

func (a *App) cachedUsagePreviewLines(cur engine.UsageItem) []engine.SearchPreviewLine {
	if len(cur.Preview) > 0 {
		return cur.Preview
	}
	if a.eng == nil || cur.Location.Path == "" || cur.Location.Line < 1 {
		return nil
	}
	docVer := a.eng.OpenDocVersion(cur.Location.Path)
	if a.usagePreviewCache.valid &&
		a.usagePreviewCache.dataSeq == a.usagesDataSeq &&
		a.usagePreviewCache.path == cur.Location.Path &&
		a.usagePreviewCache.line == cur.Location.Line &&
		a.usagePreviewCache.docVer == docVer {
		return a.usagePreviewCache.lines
	}
	lines := a.eng.PreviewLinesAt(cur.Location.Path, cur.Location.Line, 4, 5)
	a.usagePreviewCache = usagePreviewCache{
		valid:   true,
		dataSeq: a.usagesDataSeq,
		path:    cur.Location.Path,
		line:    cur.Location.Line,
		docVer:  docVer,
		lines:   lines,
	}
	return lines
}

func (a *App) usagePreviewPane(c *ui.Context, p theme.Palette, items []engine.UsageItem) {
	ui.Column(c).Grow(1).FillWidth().Background(p.CardBg).Children(func() {
		if len(items) == 0 || a.usagesSelIdx >= len(items) {
			ui.Column(c).Grow(1).Center().Children(func() {
				ui.Text(c, "选中任意调用点预览上下文代码").FontSize(12).TextColor(p.TextDim)
			})
			return
		}
		cur := items[a.usagesSelIdx]
		loc := cur.Location
		previewLines := a.cachedUsagePreviewLines(cur)
		ui.Row(c).Height(28).Padding(0, 12).AlignItems(ui.Center).Background(p.GroupBg).
			BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Textf(c, "%s · 第 %d 行", loc.RelPath, loc.Line).FontSize(11).TextColor(p.TextMuted).Grow(1)
		})
		ui.Scroll(c).Grow(1).FillWidth().Children(func() {
			ui.Column(c).Padding(6, 0).FillWidth().Children(func() {
				for _, pl := range previewLines {
					lrow := ui.Row(c.Key(fmt.Sprintf("uprev:%d", pl.Line))).Height(22).Padding(0, 12, 0, 0).AlignItems(ui.Center).Clip()
					if pl.IsHit {
						lrow.Background(p.CurrentLine).BorderWidth(0, 0, 0, 2).BorderColor(p.Accent)
					}
					lrow.Children(func() {
						numCol := p.Gutter
						txtCol := p.SynText
						if pl.IsHit {
							numCol = p.Accent
							txtCol = p.Text
						}
						ui.Row(c).Width(42).Shrink(0).Padding(0, 8, 0, 0).Justify(ui.End).Children(func() {
							ui.Textf(c, "%d", pl.Line).FontSize(11).TextColor(numCol).SingleLine().FontFeatures("tnum")
						})
						txt := ui.Text(c, pl.Text).FontSize(a.cfg.FontSize - 0.5).TextColor(txtCol).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
						if pl.IsHit {
							txt.Bold()
						}
					})
				}
			})
		})
	})
}
