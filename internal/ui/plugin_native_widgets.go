package ui

import (
	"cmp"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"gode/internal/theme"
	"gode/pkg/godeplugin"
)

type pluginTreeRow struct {
	id         string
	title      string
	subtitle   string
	badge      string
	tone       string
	depth      int
	expandable bool
	expanded   bool
}

type nativeWidgetState struct {
	kind         string
	visible      bool
	disabled     bool
	locked       bool
	splitPercent float32
	splitInit    bool
	paneScroll   [2]ui.ScrollState
	listState    ui.ListState
	listFilter   string
	treeState    ui.ListState
	treeFlat     []pluginTreeRow
	treeSrc      []godeplugin.TreeNode
	mdOpts       *markdown.Options
	mdPalette    theme.ID
	mdDark       bool
}

func isViewOnlyWidgetEvent(typ string) bool {
	switch typ {
	case "list.select", "tree.select", "tree.toggle":
		return true
	}
	return false
}

// validatePluginMarkdownURL permits only absolute http/https URLs with a host
// and no embedded user credentials (rejecting mailto, file, UNC, javascript, etc.).
func validatePluginMarkdownURL(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 2048 {
		return "", false
	}
	u, err := url.Parse(s)
	if err != nil || !u.IsAbs() {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	if strings.TrimSpace(u.Hostname()) == "" || u.User != nil {
		return "", false
	}
	return u.String(), true
}

// isFullHeightRoot reports whether the top-level root itself should claim the
// full bounded viewport height without an outer vertical scroller (avoiding
// clipping sibling form controls when a split is nested inside a long form).
func isFullHeightRoot(n *godeplugin.Node) bool {
	if n == nil {
		return false
	}
	switch n.Type {
	case "grid", "split", "canvas", "bitmap":
		return true
	}
	return false
}

func hasFullHeightWidget(n *godeplugin.Node) bool {
	return isFullHeightRoot(n)
}

func (v *nativeSurfaceView) preserveCompositionWidgets(n *godeplugin.Node) {
	if n == nil {
		return
	}
	if st := v.widgets[n.ID]; st != nil {
		st.visible = true
	}
	for i := range n.Children {
		v.preserveCompositionWidgets(&n.Children[i])
	}
}

func (v *nativeSurfaceView) syncWidget(n *godeplugin.Node, disabled, locked bool) {
	if v.widgets == nil {
		v.widgets = make(map[string]*nativeWidgetState)
	}
	st := v.widgets[n.ID]
	if st == nil || st.kind != n.Type {
		st = &nativeWidgetState{kind: n.Type}
		v.widgets[n.ID] = st
	}
	st.visible = true
	st.disabled = disabled
	st.locked = locked
	if n.Type == "split" && !st.splitInit {
		ratio := float32(0.5)
		if n.Props.Split != nil && n.Props.Split.Ratio > 0 {
			ratio = n.Props.Split.Ratio
		}
		pct := ratio * 100
		if pct < 10 {
			pct = 10
		} else if pct > 90 {
			pct = 90
		}
		st.splitPercent = pct
		st.splitInit = true
	}
	if n.Type == "list" && (n.Props.List == nil || !n.Props.List.Searchable) {
		st.listFilter = ""
	}
	if n.Type == "tree" && n.Props.Tree != nil {
		if !treeNodesSliceEqual(st.treeSrc, n.Props.Tree.Nodes) {
			st.treeSrc = n.Props.Tree.Nodes
			st.treeFlat = flattenTreeNodes(n.Props.Tree.Nodes, 0, st.treeFlat[:0])
		}
	}
}

func (v *nativeSurfaceView) pruneWidgets() {
	for id, st := range v.widgets {
		if !st.visible {
			delete(v.widgets, id)
		}
	}
}

func treeNodesSliceEqual(a, b []godeplugin.TreeNode) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].Title != b[i].Title || a[i].Subtitle != b[i].Subtitle ||
			a[i].Badge != b[i].Badge || a[i].Tone != b[i].Tone ||
			a[i].Expandable != b[i].Expandable || a[i].Expanded != b[i].Expanded ||
			!treeNodesSliceEqual(a[i].Children, b[i].Children) {
			return false
		}
	}
	return true
}

func flattenTreeNodes(nodes []godeplugin.TreeNode, depth int, dst []pluginTreeRow) []pluginTreeRow {
	for i := range nodes {
		tn := &nodes[i]
		expandable := tn.Expandable || len(tn.Children) > 0
		dst = append(dst, pluginTreeRow{
			id:         tn.ID,
			title:      tn.Title,
			subtitle:   tn.Subtitle,
			badge:      tn.Badge,
			tone:       tn.Tone,
			depth:      depth,
			expandable: expandable,
			expanded:   tn.Expanded,
		})
		if tn.Expanded && len(tn.Children) > 0 {
			dst = flattenTreeNodes(tn.Children, depth+1, dst)
		}
	}
	return dst
}

func (v *nativeSurfaceView) drawPendingLinkConfirm(c *ui.Context, p theme.Palette) {
	if v.pendingLinkURL == "" {
		return
	}
	services := c.Services()
	ui.Row(c.Key("plugin-link-confirm")).FillWidth().Shrink(0).Padding(8, 12).Gap(8).AlignItems(ui.Center).
		Radius(theme.RadiusRow).Background(p.Accent.Alpha(0.10)).BorderWidth(1).BorderColor(p.Accent.Alpha(0.4)).Children(func() {
		ui.Text(c, fmt.Sprintf(tr("确认打开外部链接：%s", "Confirm opening external link: %s"), v.pendingLinkURL)).
			FontSize(11.5).TextColor(p.Text).Grow(1).MinWidth(0).Wrap()
		if ui.Button(c.Key("plugin-link-open"), tr("打开链接", "Open Link")).Clicked() {
			target := v.pendingLinkURL
			v.pendingLinkURL = ""
			services.OpenURL(target)
		}
		if ui.Button(c.Key("plugin-link-cancel"), tr("取消", "Cancel")).Clicked() {
			v.pendingLinkURL = ""
		}
	})
}

func (v *nativeSurfaceView) drawWidgetNode(c *ui.Context, p theme.Palette, n *godeplugin.Node, inRow, frozen, bounded bool) {
	st := v.widgets[n.ID]
	disabled := n.Props.Disabled || (st != nil && st.disabled)
	locked := disabled || n.Props.ReadOnly || (st != nil && st.locked)

	switch n.Type {
	case "card":
		pad := n.Props.Padding
		if pad == 0 {
			pad = 12
		}
		gap := n.Props.Gap
		if gap == 0 {
			gap = 8
		}
		card := ui.Column(c.Key(n.ID)).Padding(pad).Gap(gap).Radius(theme.RadiusCard).
			Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border)
		if bounded && hasFullHeightWidget(n) {
			card.Grow(cmp.Or(n.Props.Grow, 1)).MinWidth(0).MinHeight(0).Clip()
		} else if inRow {
			card.Basis(160).Grow(cmp.Or(n.Props.Grow, 1)).MinWidth(0)
		} else {
			card.FillWidth().Shrink(0)
		}
		card.Children(func() {
			if n.Props.Card != nil && (n.Props.Card.Title != "" || n.Props.Card.Subtitle != "") {
				ui.Column(c).FillWidth().Shrink(0).Gap(2).Children(func() {
					if n.Props.Card.Title != "" {
						ui.Text(c, n.Props.Card.Title).FontSize(13).Bold().TextColor(nativeTone(p, n.Props.Tone)).FillWidth()
					}
					if n.Props.Card.Subtitle != "" {
						ui.Text(c, n.Props.Card.Subtitle).FontSize(11).TextColor(p.TextMuted).FillWidth()
					}
				})
			}
			for i := range n.Children {
				v.drawNodeLayout(c, p, &n.Children[i], false, frozen, bounded && hasFullHeightWidget(n))
			}
		})

	case "badge":
		col := nativeTone(p, n.Props.Tone)
		bg := p.Hover
		if n.Props.Tone != "" && n.Props.Tone != "default" {
			bg = col.Alpha(0.14)
		}
		ui.Row(c.Key(n.ID)).Height(20).Padding(0, 8).Shrink(0).Center().Radius(10).
			Background(bg).BorderWidth(1).BorderColor(col.Alpha(0.30)).Children(func() {
			ui.Text(c, n.Props.Text).FontSize(10.5).Bold().TextColor(col).SingleLine()
		})

	case "divider":
		vertical := n.Props.Divider != nil && n.Props.Divider.Direction == "vertical"
		if vertical {
			ui.Box(c.Key(n.ID)).Width(1).FillHeight().Shrink(0).Background(p.Border)
		} else {
			ui.Box(c.Key(n.ID)).Height(1).FillWidth().Shrink(0).Background(p.Border)
		}

	case "progress":
		pr := n.Props.Progress
		if pr == nil {
			return
		}
		col := p.Accent
		if n.Props.Tone != "" && n.Props.Tone != "default" {
			col = nativeTone(p, n.Props.Tone)
		}
		wrap := ui.Column(c.Key(n.ID)).Gap(4).Shrink(0)
		if inRow {
			wrap.Basis(140).Grow(cmp.Or(n.Props.Grow, 1)).MinWidth(0)
		} else {
			wrap.FillWidth()
		}
		wrap.Children(func() {
			if pr.Indeterminate {
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
					wincSpinner(c, 16, col)
					if pr.Label != "" {
						ui.Text(c, pr.Label).FontSize(11.5).TextColor(p.TextMuted).SingleLine().Ellipsis("…")
					}
				})
				return
			}
			pct := 0.0
			if pr.Value != nil {
				pct = *pr.Value
			}
			if pr.Label != "" {
				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Text(c, pr.Label).FontSize(11.5).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
					ui.Textf(c, "%.0f%%", pct*100).FontSize(11).TextColor(p.TextDim).FontFeatures("tnum").Shrink(0)
				})
			}
			ui.Row(c).FillWidth().Height(6).Radius(3).Background(p.Hover).Clip().Children(func() {
				if pct > 0 {
					ui.Box(c).FillHeight().WidthPercent(float32(pct * 100)).Radius(3).Background(col)
				}
			})
		})

	case "markdown":
		if n.Props.Markdown == nil || st == nil {
			return
		}
		if st.mdOpts == nil {
			st.mdOpts = &markdown.Options{}
		}
		if st.mdOpts.Theme == nil || st.mdPalette != p.ID || st.mdDark != p.Dark {
			st.mdOpts.Theme = buildMarkdownTheme(p, 13)
			st.mdPalette = p.ID
			st.mdDark = p.Dark
		}
		// Plugin markdown strictly disables remote/local image loading and requires
		// explicit user confirmation for http/https links only (ignored when disabled).
		st.mdOpts.LoadImage = nil
		mdDisabled := disabled
		st.mdOpts.OnLink = func(rawURL string) {
			if mdDisabled {
				return
			}
			if safe, ok := validatePluginMarkdownURL(rawURL); ok {
				v.pendingLinkURL = safe
			}
		}
		wrap := ui.Column(c.Key(n.ID)).MinWidth(0)
		if inRow {
			wrap.Basis(180).Grow(cmp.Or(n.Props.Grow, 1))
		} else {
			wrap.FillWidth().Shrink(0)
		}
		wrap.Children(func() {
			markdown.View(c.Key("md:"+n.ID), n.Props.Markdown.Text, st.mdOpts).FillWidth()
		})

	case "image":
		if n.Props.Image == nil {
			return
		}
		bm, loading, errMsg := sharedPluginImages.getOrDecodeAsync(
			n.Props.Image.Data,
			godeplugin.MaxWidgetImageBytes,
			godeplugin.MaxWidgetImageDim,
			godeplugin.MaxWidgetImagePixels,
			func() { c.Invalidate() },
		)
		wrap := ui.Column(c.Key(n.ID)).Shrink(0)
		if inRow {
			wrap.Grow(n.Props.Grow).MinWidth(0)
		} else {
			wrap.FillWidth()
		}
		wrap.Children(func() {
			if loading {
				ui.Text(c, tr("正在解码图片…", "Decoding image…")).FontSize(11).TextColor(p.TextMuted)
				return
			}
			if errMsg != "" || bm == nil {
				ui.Text(c, tr("图片无法显示：", "Unable to display image: ")+errMsg).FontSize(11).TextColor(p.Warning)
				return
			}
			w, h := n.Props.Image.Width, n.Props.Image.Height
			bw, bh := bm.Size()
			if w <= 0 && h <= 0 {
				w, h = float32(bw), float32(bh)
			} else if w > 0 && h <= 0 && bw > 0 {
				h = w * float32(bh) / float32(bw)
			} else if h > 0 && w <= 0 && bh > 0 {
				w = h * float32(bw) / float32(bh)
			}
			fit := ui.Contain
			switch n.Props.Image.Fit {
			case "cover":
				fit = ui.Cover
			case "fill":
				fit = ui.FillBox
			}
			el := ui.Image(c.Key("img:"+n.ID), bm).Fit(fit)
			if w > 0 {
				el.Width(w)
			}
			if h > 0 {
				el.Height(h)
			}
		})

	case "split":
		if len(n.Children) != 2 || st == nil {
			return
		}
		vertical := n.Props.Split != nil && n.Props.Split.Direction == "vertical"
		renderPane := func(idx int) {
			child := &n.Children[idx]
			if hasFullHeightWidget(child) {
				ui.Column(c.Key(fmt.Sprintf("%s:pane%d", n.ID, idx))).Fill().MinWidth(0).MinHeight(0).Clip().Children(func() {
					v.drawNodeLayout(c, p, child, false, frozen, true)
				})
				return
			}
			ui.Scroll(c.Key(fmt.Sprintf("%s:scroll%d", n.ID, idx))).TrackScroll(&st.paneScroll[idx]).Fill().MinWidth(0).MinHeight(0).Clip().Children(func() {
				ui.Column(c).FillWidth().Shrink(0).Padding(8).Gap(8).Children(func() {
					v.drawNodeLayout(c, p, child, false, frozen, false)
				})
			})
		}
		var sp ui.Element
		if vertical {
			sp = ui.SplitVerticalPercent(c.Key(n.ID), &st.splitPercent, func() { renderPane(0) }, func() { renderPane(1) })
		} else {
			sp = ui.SplitPercent(c.Key(n.ID), &st.splitPercent, func() { renderPane(0) }, func() { renderPane(1) })
		}
		if n.Props.Split != nil && (n.Props.Split.MinFirst > 0 || n.Props.Split.MinSecond > 0) {
			sp.SplitLimits(ui.SplitLimits{FirstMin: n.Props.Split.MinFirst, SecondMin: n.Props.Split.MinSecond})
		}
		if bounded {
			sp.Grow(cmp.Or(n.Props.Grow, 1)).FillWidth().MinWidth(0).MinHeight(0).Clip()
		} else {
			sp.FillWidth().Height(320).Shrink(0).Clip()
		}

	case "list":
		if n.Props.List == nil || st == nil {
			return
		}
		canSelect := !disabled && !frozen && slices.Contains(n.Events, "list.select")
		canActivate := !locked && !v.readOnly && slices.Contains(n.Events, "list.activate") && (!frozen || (v.pending != nil && isViewOnlyWidgetEvent(v.pending.typ)))
		box := ui.Column(c.Key(n.ID)).Gap(6).Radius(theme.RadiusRow).BorderWidth(1).BorderColor(p.Border).Background(p.GroupBg).Padding(6).Clip()
		if bounded {
			box.Grow(cmp.Or(n.Props.Grow, 1)).FillWidth().MinWidth(0).MinHeight(0)
		} else if inRow {
			box.Basis(180).Grow(cmp.Or(n.Props.Grow, 1)).Height(240).MinWidth(0)
		} else {
			box.FillWidth().Height(240).Shrink(0)
		}
		box.Children(func() {
			if n.Props.Label != "" {
				ui.Text(c, n.Props.Label).FontSize(11.5).Bold().TextColor(p.TextMuted).Shrink(0)
			}
			if n.Props.List.Searchable {
				ui.SearchField(c.Key("list-search:"+n.ID), &st.listFilter).FillWidth().Shrink(0).
					Placeholder(tr("筛选列表...", "Filter items..."))
			}
			q := strings.ToLower(strings.TrimSpace(st.listFilter))
			visible := n.Props.List.Items
			if q != "" {
				filtered := make([]godeplugin.ListItem, 0, len(visible))
				for _, it := range visible {
					if strings.Contains(strings.ToLower(it.Title+" "+it.Subtitle+" "+it.Badge), q) {
						filtered = append(filtered, it)
					}
				}
				visible = filtered
			}
			st.listState.RowHeight = 32
			st.listState.Key = func(i int) any {
				if i >= 0 && i < len(visible) {
					return visible[i].ID
				}
				return i
			}
			ui.List(c.Key("list-items:"+n.ID), &st.listState, len(visible), func(i int) {
				if i < 0 || i >= len(visible) {
					return
				}
				it := visible[i]
				selected := it.ID == n.Props.List.Selected
				row := ui.Row(c.Key(it.ID)).FillWidth().Height(30).Padding(0, 8).Gap(8).AlignItems(ui.Center).
					Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Focusable()
				if selected {
					row.Background(p.Selected)
				} else if row.Hovered() {
					row.Background(p.Hover)
				}
				row.Children(func() {
					ui.Text(c, it.Title).FontSize(12).TextColor(nativeTone(p, it.Tone)).SingleLine().Ellipsis("…").Grow(1).MinWidth(0)
					if it.Subtitle != "" {
						ui.Text(c, it.Subtitle).FontSize(10.5).TextColor(p.TextMuted).SingleLine().Ellipsis("…").Shrink(1)
					}
					if it.Badge != "" {
						ui.Text(c, it.Badge).FontSize(10).Bold().TextColor(p.Accent).SingleLine().Shrink(0)
					}
				})
				if row.DoubleClicked() && canActivate && v.action == nil {
					row.Focus()
					v.action = &nativeInteraction{id: n.ID, typ: "list.activate", value: it.ID}
				} else if row.Clicked() && canSelect && v.action == nil {
					row.Focus()
					v.action = &nativeInteraction{id: n.ID, typ: "list.select", value: it.ID}
				}
			}).Grow(1).FillWidth().MinHeight(0)
		})

	case "tree":
		if n.Props.Tree == nil || st == nil {
			return
		}
		canSelect := !disabled && !frozen && slices.Contains(n.Events, "tree.select")
		canToggle := !disabled && !frozen && slices.Contains(n.Events, "tree.toggle")
		canActivate := !locked && !v.readOnly && slices.Contains(n.Events, "tree.activate") && (!frozen || (v.pending != nil && isViewOnlyWidgetEvent(v.pending.typ)))
		box := ui.Column(c.Key(n.ID)).Gap(4).Radius(theme.RadiusRow).BorderWidth(1).BorderColor(p.Border).Background(p.GroupBg).Padding(6).Clip()
		if bounded {
			box.Grow(cmp.Or(n.Props.Grow, 1)).FillWidth().MinWidth(0).MinHeight(0)
		} else if inRow {
			box.Basis(180).Grow(cmp.Or(n.Props.Grow, 1)).Height(260).MinWidth(0)
		} else {
			box.FillWidth().Height(260).Shrink(0)
		}
		box.Children(func() {
			if n.Props.Label != "" {
				ui.Text(c, n.Props.Label).FontSize(11.5).Bold().TextColor(p.TextMuted).Shrink(0)
			}
			flat := st.treeFlat
			st.treeState.RowHeight = 28
			st.treeState.Key = func(i int) any {
				if i >= 0 && i < len(flat) {
					return flat[i].id
				}
				return i
			}
			ui.List(c.Key("tree-items:"+n.ID), &st.treeState, len(flat), func(i int) {
				if i < 0 || i >= len(flat) {
					return
				}
				item := flat[i]
				selected := item.id == n.Props.Tree.Selected
				row := ui.Row(c.Key(item.id)).FillWidth().Height(26).Padding(0, 6, 0, 6+float32(item.depth)*14).Gap(6).
					AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Focusable()
				if selected {
					row.Background(p.Selected)
				} else if row.Hovered() {
					row.Background(p.Hover)
				}
				toggled := false
				row.Children(func() {
					if item.expandable {
						icon := theme.IconChevR
						if item.expanded {
							icon = theme.IconChevD
						}
						chev := ui.Row(c.Key("chev:" + item.id)).Width(16).Height(16).Center().Shrink(0).Radius(3)
						if chev.Hovered() {
							chev.Background(p.Hover)
						}
						chev.Children(func() {
							theme.DrawIcon(c, icon, 10, p.TextMuted)
						})
						if chev.Clicked() && canToggle && v.action == nil {
							v.action = &nativeInteraction{id: n.ID, typ: "tree.toggle", value: item.id}
							toggled = true
						}
					} else {
						ui.Box(c).Width(16).Height(16).Shrink(0)
					}
					ui.Text(c, item.title).FontSize(12).TextColor(nativeTone(p, item.tone)).SingleLine().Ellipsis("…").Grow(1).MinWidth(0)
					if item.subtitle != "" {
						ui.Text(c, item.subtitle).FontSize(10.5).TextColor(p.TextMuted).SingleLine().Ellipsis("…").Shrink(1)
					}
					if item.badge != "" {
						ui.Text(c, item.badge).FontSize(10).Bold().TextColor(p.Accent).SingleLine().Shrink(0)
					}
				})
				if !toggled {
					if row.DoubleClicked() && canActivate && v.action == nil {
						row.Focus()
						v.action = &nativeInteraction{id: n.ID, typ: "tree.activate", value: item.id}
					} else if row.Clicked() && canSelect && v.action == nil {
						row.Focus()
						v.action = &nativeInteraction{id: n.ID, typ: "tree.select", value: item.id}
					}
				}
			}).Grow(1).FillWidth().MinHeight(0)
		})
	}
}
