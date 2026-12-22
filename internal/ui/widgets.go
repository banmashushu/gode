package ui

import (
	"github.com/egoist/mygo/plugins/glass"
	"github.com/egoist/mygo/plugins/loading"
	"github.com/egoist/mygo/ui"

	"gode/internal/theme"
)

type segPillMatch struct {
	Key string
}

// wincVerticalSash renders an invisible 6px Island-gap vertical resize handle
// that softly illuminates a sleek 2px pill on hover/drag and resets on double-click.
func wincVerticalSash(c *ui.Context, p theme.Palette, key string, size *float32, minV, maxV, defV float32, invert bool) bool {
	sash := ui.Row(c.Key(key)).Width(theme.IslandGap).Shrink(0).FillHeight().
		Center().Cursor(ui.CursorResizeEW)
	dragging := sash.Dragging()
	if dx, _, ok := sash.Dragged(); ok {
		if invert {
			*size -= dx
		} else {
			*size += dx
		}
		if *size < minV {
			*size = minV
		}
		if *size > maxV {
			*size = maxV
		}
		dragging = true
	}
	if sash.DoubleClicked() {
		*size = defV
	}
	active := dragging || sash.Hovered()
	sash.Children(func() {
		pillCol := ui.Transparent
		pillH := float32(28)
		if dragging {
			pillCol = p.Accent
			pillH = 56
		} else if active {
			pillCol = p.Accent.Alpha(0.55)
			pillH = 38
		}
		ui.Box(c.Key(key + ":pill")).Width(2).Height(pillH).Radius(1).
			Background(pillCol).Transition(theme.SlideTransition())
	})
	return dragging
}

// wincHorizontalSash renders an invisible 6px Island-gap horizontal resize handle
// for bottom-docked panels (Terminal / Git Log / Debug).
func wincHorizontalSash(c *ui.Context, p theme.Palette, key string, size *float32, minV, maxV, defV float32, invert bool) bool {
	sash := ui.Row(c.Key(key)).Height(theme.IslandGap).Shrink(0).FillWidth().
		Center().Cursor(ui.CursorResizeNS)
	dragging := sash.Dragging()
	if _, dy, ok := sash.Dragged(); ok {
		if invert {
			*size -= dy
		} else {
			*size += dy
		}
		if *size < minV {
			*size = minV
		}
		if *size > maxV {
			*size = maxV
		}
		dragging = true
	}
	if sash.DoubleClicked() {
		*size = defV
	}
	active := dragging || sash.Hovered()
	sash.Children(func() {
		pillCol := ui.Transparent
		pillW := float32(32)
		if dragging {
			pillCol = p.Accent
			pillW = 64
		} else if active {
			pillCol = p.Accent.Alpha(0.55)
			pillW = 44
		}
		ui.Box(c.Key(key + ":pill")).Width(pillW).Height(2).Radius(1).
			Background(pillCol).Transition(theme.SlideTransition())
	})
	return dragging
}

// wincIconBtn renders Winc's signature borderless icon button: transparent at
// rest, soft rounded Hover background, tinted active state, zero boxy border.
func wincIconBtn(c *ui.Context, p theme.Palette, key string, ic theme.IconSpec, size float32, active, disabled bool, tip string) bool {
	btn := ui.Row(c.Key(key)).Width(size).Height(size).Shrink(0).Center().Radius(theme.RadiusRow).
		Transition(theme.HoverTransition())
	if !disabled {
		btn.Cursor(ui.CursorPointer)
	}
	if tip != "" {
		btn.Label(tip).Tooltip(tip)
	}
	fg := p.TextMuted
	if disabled {
		fg = p.TextDim
	} else if active {
		btn.Background(p.CurrentFile)
		fg = p.Accent
	} else if btn.Hovered() {
		btn.Background(p.Hover)
		fg = p.Text
	}
	iconSz := float32(14)
	switch {
	case size >= 28:
		iconSz = 16
	case size >= 25:
		iconSz = 15
	case size < 21:
		iconSz = 12
	}
	btn.Children(func() {
		theme.DrawIcon(c, ic, iconSz, fg)
	})
	if disabled {
		return false
	}
	return btn.Clicked()
}

// wincColoredIconBtn renders a borderless icon button with a semantic accent tint.
func wincColoredIconBtn(c *ui.Context, p theme.Palette, key string, ic theme.IconSpec, size float32, tint ui.Color, tip string) bool {
	btn := ui.Row(c.Key(key)).Width(size).Height(size).Shrink(0).Center().Radius(theme.RadiusRow).
		Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
	if tip != "" {
		btn.Label(tip).Tooltip(tip)
	}
	if btn.Hovered() {
		btn.Background(p.Hover)
	}
	iconSz := float32(14)
	if size >= 26 {
		iconSz = 15
	}
	btn.Children(func() {
		theme.DrawIcon(c, ic, iconSz, tint)
	})
	return btn.Clicked()
}

// wincPillBtn renders a compact Winc/IDEA-style rounded action button.
func wincPillBtn(c *ui.Context, p theme.Palette, key, label string, primary bool) bool {
	return wincPillBtnBusy(c, p, key, label, primary, false)
}

// wincPillBtnBusy renders a Winc pill button with tactile press feedback and an
// optional inline spinner while an asynchronous action is in flight.
func wincPillBtnBusy(c *ui.Context, p theme.Palette, key, label string, primary, busy bool) bool {
	btn := ui.Row(c.Key(key)).Height(24).Padding(0, 10).Gap(5).Center().Shrink(0).Radius(theme.RadiusRow).
		Role(ui.RoleButton).Label(label).Transition(theme.HoverTransition())
	if busy {
		btn.Cursor(ui.CursorDefault).Opacity(0.84)
	} else {
		btn.Cursor(ui.CursorPointer)
	}
	fg := p.Text
	if primary {
		btn.Background(p.AccentFill)
		if !busy {
			if btn.Pressed() {
				btn.Background(p.AccentFill.Mix(ui.RGB(0, 0, 0), 0.16))
			} else if btn.Hovered() {
				btn.Background(p.Accent)
			}
		}
		fg = p.OnAccent
	} else {
		btn.Background(p.Hover).BorderWidth(1).BorderColor(p.Border)
		if !busy {
			if btn.Pressed() {
				btn.Background(p.Selected).BorderColor(p.Accent.Alpha(0.55))
			} else if btn.Hovered() {
				btn.Background(p.CurrentFile)
			}
		}
	}
	btn.Children(func() {
		if busy {
			wincSpinner(c, 11, fg)
		}
		txt := ui.Text(c, label).FontSize(11.5).TextColor(fg).SingleLine()
		if primary {
			txt.Bold()
		}
	})
	return !busy && btn.Clicked()
}

// wincModeSeg renders Winc's compact 2-option segmented toggle (e.g. 代码 | 差异)
// with a matched-geometry sliding pill indicator.
func wincModeSeg(c *ui.Context, p theme.Palette, key string, selected *int, optA, optB string) {
	ui.Row(c.Key(key)).Height(26).Padding(2).Gap(2).Radius(theme.RadiusTab).
		Background(p.Hover).AlignItems(ui.Center).Children(func() {
		drawOpt := func(idx int, label string) {
			el := ui.Row(c.Key(label)).Height(22).Padding(0, 10).Center().Radius(theme.RadiusRow).
				Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
			if *selected != idx && el.Hovered() {
				el.Background(p.Hover)
			}
			el.Children(func() {
				if *selected == idx {
					pill := ui.Box(c.Key("seg-pill")).Absolute().Fill().ZIndex(-1).Radius(theme.RadiusRow).
						Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).
						Transition(theme.PillMatchTransition(segPillMatch{Key: key}))
					if p.Dark {
						pill.Background(p.CurrentFile).BorderColor(p.PopupBorder)
					} else {
						pill.Shadow(0, 1, 2, 0, ui.RGBA(0, 0, 0, 0.08))
					}
				}
				txt := ui.Text(c, label).FontSize(11.5)
				if *selected == idx {
					txt.Bold().TextColor(p.Text)
				} else {
					txt.TextColor(p.TextMuted)
				}
			})
			if el.Clicked() {
				*selected = idx
			}
		}
		drawOpt(0, optA)
		drawOpt(1, optB)
	})
}

// wincSep renders a subtle 14px vertical separator inside toolbars.
func wincSep(c *ui.Context, p theme.Palette) {
	ui.Box(c).Width(1).Height(14).Background(p.Border)
}

// wincDialog wraps MyGo's ui.DialogBase with a crisp elevated card chrome
// (solid PopupBg so Metal keeps partial dirty-rect redraw instead of forcing
// full-window backdrop blur passes on every hover/input frame inside a modal),
// crisp 1px border, soft elevation shadow, and optional light dim scrim.
func wincDialog(c *ui.Context, p theme.Palette, open *bool, width, height float32, dimBackdrop bool, body func()) {
	ui.DialogBase(c, open, func(backdrop, panel ui.Element) {
		if dimBackdrop {
			backdrop.Background(ui.RGBA(0, 0, 0, 0.36))
		} else {
			backdrop.Background(ui.Transparent)
		}
		shadowAlpha := float32(0.44)
		if !p.Dark {
			shadowAlpha = 0.16
		}
		panel.Padding(0).Radius(theme.RadiusIsland).
			Background(p.PopupBg).
			BorderWidth(1).BorderColor(p.PopupBorder).Clip().
			Shadow(0, 10, 26, 0, ui.RGBA(0, 0, 0, shadowAlpha)).
			Transition(theme.DialogTransition())
		if width > 0 {
			panel.Width(width)
		}
		if height > 0 {
			panel.Height(height)
		}
		body()
	})
}

// wincFloatingCard renders a lightweight Winc Liquid Glass peek/picker floating
// card (places.rs, tab_switch.rs, picker.rs): zero dark backdrop dimming,
// auto-hugging height, RADIUS_BAR (8px), crisp 1px border, and soft elevation shadow.
func wincFloatingCard(c *ui.Context, p theme.Palette, open *bool, width float32, body func()) {
	ui.DialogBase(c, open, func(backdrop, panel ui.Element) {
		backdrop.Background(ui.Transparent)
		shadowAlpha := float32(0.42)
		tintAlpha := float32(0.90)
		if !p.Dark {
			shadowAlpha = 0.14
			tintAlpha = 0.92
		}
		panel.Padding(0).Radius(theme.RadiusBar).
			Material(glass.Glass{Tint: p.PopupBg.Alpha(tintAlpha), Clarity: 0.32}).
			BorderWidth(1).BorderColor(p.PopupBorder).Clip().
			Shadow(0, 10, 30, 0, ui.RGBA(0, 0, 0, shadowAlpha)).
			Transition(theme.PopupTransition())
		if width > 0 {
			panel.Width(width)
		}
		body()
	})
}

// popupAnchor describes the window-DIP target span (cursor line or mouse point)
// that an anchored floating peek card should open beside.
type popupAnchor struct {
	X       float32
	TopY    float32
	BottomY float32
	Valid   bool
}

// computeAnchoredCardLayout computes the clamped top-left (x, y) coordinates and
// safe (cardW, maxH) bounds for a floating peek card anchored beside anchor so it
// opens cleanly beneath the target line/cursor, flips above anchor.TopY when near
// the bottom edge (without covering the target line), and NEVER clips outside any
// edge of the window viewport (respecting top titlebar & bottom status bar insets).
func computeAnchoredCardLayout(
	anchor popupAnchor,
	prefW, estH, winW, winH, topInset, bottomInset float32,
) (x, y, cardW, maxH float32) {
	const sideMargin float32 = 12
	if winW <= 0 {
		winW = 1280
	}
	if winH <= 0 {
		winH = 820
	}
	topMargin := float32(12)
	if topInset+6 > topMargin {
		topMargin = topInset + 6
	}
	bottomMargin := float32(14)
	if bottomInset+8 > bottomMargin {
		bottomMargin = bottomInset + 8
	}

	availW := winW - sideMargin*2
	if availW < 240 {
		availW = max(160, winW-8)
	}
	availH := winH - topMargin - bottomMargin
	if availH < 120 {
		availH = max(96, winH-24)
		topMargin = 12
		bottomMargin = 12
	}

	cardW = prefW
	if cardW <= 0 {
		cardW = 680
	}
	if cardW > availW {
		cardW = availW
	}
	maxH = availH

	cardH := estH
	if cardH < 72 {
		cardH = 72
	}
	if cardH > maxH {
		cardH = maxH
	}

	// Horizontal position: slightly left of anchor X, strictly clamped inside [sideMargin, winW-sideMargin-cardW].
	x = anchor.X - 24
	if maxX := winW - sideMargin - cardW; x > maxX {
		x = maxX
	}
	if x < sideMargin {
		x = sideMargin
	}

	// Vertical position: prefer below anchor.BottomY; flip above anchor.TopY if overflowing bottom;
	// finally strictly clamp inside [topMargin, winH-bottomMargin-cardH] so nothing ever clips!
	topY := anchor.TopY
	bottomY := anchor.BottomY
	if bottomY < topY {
		bottomY = topY
	}
	belowY := bottomY + 6
	aboveY := topY - 6 - cardH
	maxY := winH - bottomMargin - cardH
	if maxY < topMargin {
		maxY = topMargin
	}

	switch {
	case belowY <= maxY:
		y = belowY
	case aboveY >= topMargin:
		y = aboveY
	default:
		// Neither side fits completely without overlap: clamp cleanly to the side with more room.
		spaceBelow := (winH - bottomMargin) - bottomY
		spaceAbove := topY - topMargin
		if spaceAbove > spaceBelow {
			y = topMargin
		} else {
			y = maxY
		}
	}
	if y > maxY {
		y = maxY
	}
	if y < topMargin {
		y = topMargin
	}
	return x, y, cardW, maxH
}

// wincAnchoredFloatingCard renders the same Liquid Glass floating peek card as
// wincFloatingCard, anchored beside anchor via ui.Overlay (clamped cleanly inside
// the window viewport on all 4 edges). When anchor.Valid is false, it falls back
// to centered wincFloatingCard.
func wincAnchoredFloatingCard(
	c *ui.Context,
	p theme.Palette,
	key string,
	open *bool,
	prefW, estHeight float32,
	anchor popupAnchor,
	winW, winH float32,
	body func(cardW float32),
) {
	if open == nil || !*open {
		return
	}
	if !anchor.Valid {
		wincFloatingCard(c, p, open, prefW, func() { body(prefW) })
		return
	}

	if winW <= 0 || winH <= 0 {
		winW, winH = c.Size()
	}
	topInset := c.TitleBar().Height
	bottomInset := float32(theme.StatusBarHeight)
	x, y, cardW, maxH := computeAnchoredCardLayout(anchor, prefW, estHeight, winW, winH, topInset, bottomInset)

	shadowAlpha := float32(0.42)
	tintAlpha := float32(0.90)
	if !p.Dark {
		shadowAlpha = 0.14
		tintAlpha = 0.92
	}

	ui.Overlay(c, func() {
		if c.Shortcut(0, ui.KeyEscape) {
			*open = false
			return
		}
		backdrop := ui.Box(c.Key(key + "-backdrop")).Absolute().Fill().Background(ui.Transparent)
		if backdrop.Clicked() {
			*open = false
			return
		}
		ui.Column(c.Key(key+"-panel")).Absolute().Left(x).Top(y).Width(cardW).MaxWidth(cardW).MaxHeight(maxH).
			Padding(0).Radius(theme.RadiusBar).
			Material(glass.Glass{Tint: p.PopupBg.Alpha(tintAlpha), Clarity: 0.32}).
			BorderWidth(1).BorderColor(p.PopupBorder).Clip().
			Shadow(0, 10, 30, 0, ui.RGBA(0, 0, 0, shadowAlpha)).
			Transition(theme.PopupTransition()).
			Children(func() { body(cardW) })
	})
}

// wincSpinner renders a smooth MyGo loading.Arc progress spinner.
func wincSpinner(c *ui.Context, size float32, col ui.Color) ui.Element {
	return loading.Arc(c, loading.Options{
		Size:   size,
		Color:  col,
		Easing: loading.EaseInOut,
	})
}

type wincSegOption struct {
	Value string
	Label string
}

// wincSegControl renders a sleek Winc N-way segmented control with a
// matched-geometry sliding pill indicator (e.g. 跟随系统 | 浅色 | 深色).
func wincSegControl(c *ui.Context, p theme.Palette, key, current string, opts []wincSegOption, onChange func(string)) {
	ui.Row(c.Key(key)).Height(26).Padding(2).Gap(2).Radius(theme.RadiusTab).
		Background(p.Hover).AlignItems(ui.Center).Children(func() {
		for _, opt := range opts {
			o := opt
			active := o.Value == current
			el := ui.Row(c.Key(key+":"+o.Value)).Height(22).Padding(0, 10).Center().Radius(theme.RadiusRow).
				Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
			if !active && el.Hovered() {
				el.Background(p.Hover)
			}
			el.Children(func() {
				if active {
					pill := ui.Box(c.Key("segc-pill")).Absolute().Fill().ZIndex(-1).Radius(theme.RadiusRow).
						Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).
						Transition(theme.PillMatchTransition(segPillMatch{Key: key}))
					if p.Dark {
						pill.Background(p.CurrentFile).BorderColor(p.PopupBorder)
					} else {
						pill.Shadow(0, 1, 2, 0, ui.RGBA(0, 0, 0, 0.08))
					}
				}
				txt := ui.Text(c, o.Label).FontSize(11.5)
				if active {
					txt.Bold().TextColor(p.Text)
				} else {
					txt.TextColor(p.TextMuted)
				}
			})
			if el.Clicked() && !active && onChange != nil {
				onChange(o.Value)
			}
		}
	})
}

// wincDangerBtn renders a compact destructive/deny pill button in Winc style.
func wincDangerBtn(c *ui.Context, p theme.Palette, key, label string) bool {
	b := ui.Row(c.Key(key)).Height(24).Padding(0, 10).Center().Shrink(0).
		Radius(theme.RadiusRow).BorderWidth(1).BorderColor(p.Error.Alpha(0.45)).
		Cursor(ui.CursorPointer).Role(ui.RoleButton).Label(label).Transition(theme.HoverTransition())
	if b.Hovered() {
		b.Background(p.Error.Alpha(0.24))
	} else {
		b.Background(p.Error.Alpha(0.14))
	}
	b.Children(func() {
		ui.Text(c, label).FontSize(11.5).Bold().TextColor(p.Error).SingleLine()
	})
	return b.Clicked()
}
