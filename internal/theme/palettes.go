package theme

import (
	"math"
	"strings"

	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
)

// ID identifies a Winc-aligned palette preset or custom theme.
type ID string

const (
	// Light built-in themes (8)
	Light     ID = "light"     // Winc 晴昼 / Daylight
	Paper     ID = "paper"     // 宣纸 / Warm Paper
	Sky       ID = "sky"       // 晴空 / Clear Sky
	Alabaster ID = "alabaster" // 素纸 / Alabaster
	Cinnabar  ID = "cinnabar"  // 朱砂 / Cinnabar
	Mist      ID = "mist"      // 晨雾 / Morning Mist
	Snow      ID = "snow"      // 雪幕 / Snow
	Gauze     ID = "gauze"     // 纱幕 / Gauze

	// Dark built-in themes (8)
	Dark     ID = "dark"     // Winc 夜航 / Night (Default)
	Ember    ID = "ember"    // 炭火 / Ember
	Midnight ID = "midnight" // 深夜 / Midnight
	Dusk     ID = "dusk"     // 暮色 / Dusk
	Nord     ID = "nord"     // 苍松 / Nord
	Obsidian ID = "obsidian" // 曜石 / Obsidian
	Mocha    ID = "mocha"    // 咖啡 / Mocha
	Tokyo    ID = "tokyo"    // 极光 / Tokyo Night

	// Dynamic system-following pseudo-ID (kept for legacy compatibility)
	System ID = "system" // 跟随系统
)

// ThemeMeta describes a built-in or user-imported theme for Settings pickers
// and Winc's 4-column mini-window theme preview grid.
type ThemeMeta struct {
	ID          string
	Name        string
	EnglishName string
	Dark        bool
	Custom      bool
	SourcePath  string
	Palette     Palette
}

// Preset describes a selectable palette in legacy Settings views.
type Preset struct {
	ID      ID
	Name    string
	Sub     string
	Dark    bool
	SwatchA ui.Color // FrameBg preview
	SwatchB ui.Color // CardBg preview
	SwatchC ui.Color // Accent preview
}

// AllPresets returns all built-in + custom themes plus System in legacy Preset form.
func AllPresets() []Preset {
	themes := AllThemes()
	out := make([]Preset, 0, len(themes)+1)
	for _, tm := range themes {
		sub := tm.EnglishName
		if tm.Custom {
			sub = tm.EnglishName + " · Custom"
		}
		out = append(out, Preset{
			ID:      ID(tm.ID),
			Name:    tm.Name,
			Sub:     sub,
			Dark:    tm.Dark,
			SwatchA: tm.Palette.FrameBg,
			SwatchB: tm.Palette.CardBg,
			SwatchC: tm.Palette.Accent,
		})
	}
	out = append(out, Preset{
		ID:      System,
		Name:    "跟随系统",
		Sub:     "自动切换 晴昼 / 夜航",
		Dark:    true,
		SwatchA: ui.Hex("#14161A"),
		SwatchB: ui.Hex("#FFFFFF"),
		SwatchC: ui.Hex("#5B8DEF"),
	})
	return out
}

// Palette holds every semantic color token used across Gode's Winc Island UI.
type Palette struct {
	ID   ID
	Dark bool

	FrameBg     ui.Color
	CardBg      ui.Color
	GroupBg     ui.Color
	PopupBg     ui.Color
	PopupBorder ui.Color
	Border      ui.Color
	Hover       ui.Color
	CurrentFile ui.Color // Winc neutral translucent active-file row in sidebar (no loud blue!)
	Selected    ui.Color
	CurrentLine ui.Color
	IndentGuide ui.Color
	TabDivider  ui.Color

	TabFill   ui.Color
	TabEdge   ui.Color
	TabIdleBg ui.Color

	Text      ui.Color
	TextMuted ui.Color
	TextDim   ui.Color
	Gutter    ui.Color
	GutterCur ui.Color

	Accent     ui.Color
	AccentFill ui.Color
	OnAccent   ui.Color

	GitAdd      ui.Color
	GitMod      ui.Color
	GitDel      ui.Color
	GitConflict ui.Color

	DiffModBg   ui.Color
	DiffModEdge ui.Color
	DiffModWord ui.Color
	DiffAddBg   ui.Color
	DiffAddEdge ui.Color
	DiffAddWord ui.Color
	DiffDelBg   ui.Color
	DiffDelEdge ui.Color
	DiffDelWord ui.Color

	ConflictBg   ui.Color
	ConflictEdge ui.Color
	ConflictWord ui.Color

	Error    ui.Color
	Warning  ui.Color
	Success  ui.Color
	AIViolet ui.Color

	// Syntax colors (Winc OKLCH equal-lightness harmony)
	SynKeyword ui.Color
	SynType    ui.Color
	SynFunc    ui.Color
	SynString  ui.Color
	SynNumber  ui.Color
	SynComment ui.Color
	SynText    ui.Color

	// Optional explicit ANSI 16-color palette (used by imported VS Code / custom themes)
	TerminalANSI    [16]ui.Color
	HasTerminalANSI bool
}

type wincTokens struct {
	id              ID
	dark            bool
	frame           ui.Color
	card            ui.Color
	popup           ui.Color
	text            ui.Color
	textMuted       ui.Color
	textDim         ui.Color
	accent          ui.Color
	accentFill      ui.Color
	selection       ui.Color
	gutter          ui.Color
	gutterCur       ui.Color
	errCol          ui.Color
	warnCol         ui.Color
	gitMod          ui.Color
	gitAdd          ui.Color
	gitDel          ui.Color
	gitConf         ui.Color
	aiViolet        ui.Color
	synText         ui.Color
	synKey          ui.Color
	synType         ui.Color
	synFunc         ui.Color
	synStr          ui.Color
	synNum          ui.Color
	synCom          ui.Color
	terminalANSI    [16]ui.Color
	hasTerminalANSI bool
}

// mixColor blends fg over opaque bg by factor t in [0, 1] (exact Winc theme.rs::mix).
func mixColor(fg, bg ui.Color, t float32) ui.Color {
	mix := func(f, b uint8) uint8 {
		v := float32(b) + (float32(f)-float32(b))*t + 0.5
		if v < 0 {
			return 0
		}
		if v > 255 {
			return 255
		}
		return uint8(v)
	}
	return ui.Color{
		R: mix(fg.R, bg.R),
		G: mix(fg.G, bg.G),
		B: mix(fg.B, bg.B),
		A: 255,
	}
}

func relativeLuminance(c ui.Color) float64 {
	lin := func(u uint8) float64 {
		v := float64(u) / 255.0
		if v <= 0.03928 {
			return v / 12.92
		}
		return math.Pow((v+0.055)/1.055, 2.4)
	}
	return 0.2126*lin(c.R) + 0.7152*lin(c.G) + 0.0722*lin(c.B)
}

func buildPalette(t wincTokens) Palette {
	ink := ui.Hex("#FFFFFF")
	if !t.dark {
		ink = ui.Hex("#000000")
	}

	// Winc theme.rs exact surface & chrome derivation:
	var groupT, borderT, popupBorderA, hoverA, curFileA, curLineA, indentA, tabDivA float32
	var tabFillT, tabEdgeT, selT float32
	var diffLineT, diffWordT, diffEdgeT float32
	if t.dark {
		groupT, borderT, popupBorderA = 0.035, 0.07, 0.09
		hoverA, curFileA, curLineA, indentA, tabDivA = 0.05, 0.08, 0.03, 0.07, 0.08
		tabFillT, tabEdgeT, selT = 0.24, 0.56, 0.30
		diffLineT, diffWordT, diffEdgeT = 0.16, 0.34, 0.48
	} else {
		groupT, borderT, popupBorderA = 0.03, 0.08, 0.09
		hoverA, curFileA, curLineA, indentA, tabDivA = 0.045, 0.07, 0.028, 0.08, 0.10
		tabFillT, tabEdgeT, selT = 0.10, 0.42, 0.16
		diffLineT, diffWordT, diffEdgeT = 0.13, 0.26, 0.44
	}

	delGray := ui.Hex("#9DA1A8")
	if !t.dark {
		delGray = ui.Hex("#70737D")
	}

	selected := mixColor(t.accentFill, t.card, selT)
	if t.selection.A > 0 {
		selected = t.selection
	}

	onAccent := ui.Hex("#FFFFFF")
	if relativeLuminance(t.accentFill) > 0.26 {
		onAccent = ui.Hex("#14161A")
	}

	return Palette{
		ID:              t.id,
		Dark:            t.dark,
		FrameBg:         t.frame,
		CardBg:          t.card,
		GroupBg:         mixColor(ink, t.card, groupT),
		PopupBg:         t.popup,
		PopupBorder:     ink.Alpha(popupBorderA),
		Border:          mixColor(ink, t.card, borderT),
		Hover:           ink.Alpha(hoverA),
		CurrentFile:     ink.Alpha(curFileA),
		Selected:        selected,
		CurrentLine:     ink.Alpha(curLineA),
		IndentGuide:     ink.Alpha(indentA),
		TabDivider:      ink.Alpha(tabDivA),
		TabFill:         mixColor(t.accentFill, t.card, tabFillT),
		TabEdge:         mixColor(t.accentFill, t.card, tabEdgeT),
		TabIdleBg:       ui.Transparent,
		Text:            t.text,
		TextMuted:       t.textMuted,
		TextDim:         t.textDim,
		Gutter:          t.gutter,
		GutterCur:       t.gutterCur,
		Accent:          t.accent,
		AccentFill:      t.accentFill,
		OnAccent:        onAccent,
		GitAdd:          t.gitAdd,
		GitMod:          t.gitMod,
		GitDel:          t.gitDel,
		GitConflict:     t.gitConf,
		DiffModBg:       mixColor(t.gitMod, t.card, diffLineT),
		DiffModEdge:     mixColor(t.gitMod, t.card, diffEdgeT),
		DiffModWord:     mixColor(t.gitMod, t.card, diffWordT),
		DiffAddBg:       mixColor(t.gitAdd, t.card, diffLineT),
		DiffAddEdge:     mixColor(t.gitAdd, t.card, diffEdgeT),
		DiffAddWord:     mixColor(t.gitAdd, t.card, diffWordT),
		DiffDelBg:       mixColor(delGray, t.card, diffLineT),
		DiffDelEdge:     mixColor(delGray, t.card, diffEdgeT),
		DiffDelWord:     mixColor(delGray, t.card, diffWordT),
		ConflictBg:      mixColor(t.errCol, t.card, diffLineT),
		ConflictEdge:    mixColor(t.errCol, t.card, diffEdgeT+0.10),
		ConflictWord:    mixColor(t.errCol, t.card, diffWordT),
		Error:           t.errCol,
		Warning:         t.warnCol,
		Success:         t.gitAdd,
		AIViolet:        t.aiViolet,
		SynKeyword:      t.synKey,
		SynType:         t.synType,
		SynFunc:         t.synFunc,
		SynString:       t.synStr,
		SynNumber:       t.synNum,
		SynComment:      t.synCom,
		SynText:         t.synText,
		TerminalANSI:    t.terminalANSI,
		HasTerminalANSI: t.hasTerminalANSI,
	}
}

// builtinThemes returns all 16 built-in themes (8 Light followed by 8 Dark).
func builtinThemes() []ThemeMeta {
	return []ThemeMeta{
		// 8 Light Themes
		{ID: string(Light), Name: "Winc 晴昼", EnglishName: "Daylight", Dark: false, Palette: lightPalette()},
		{ID: string(Paper), Name: "宣纸", EnglishName: "Warm Paper", Dark: false, Palette: paperPalette()},
		{ID: string(Sky), Name: "晴空", EnglishName: "Clear Sky", Dark: false, Palette: skyPalette()},
		{ID: string(Alabaster), Name: "素纸", EnglishName: "Alabaster", Dark: false, Palette: alabasterPalette()},
		{ID: string(Cinnabar), Name: "朱砂", EnglishName: "Cinnabar", Dark: false, Palette: cinnabarPalette()},
		{ID: string(Mist), Name: "晨雾", EnglishName: "Morning Mist", Dark: false, Palette: mistPalette()},
		{ID: string(Snow), Name: "雪幕", EnglishName: "Snow", Dark: false, Palette: snowPalette()},
		{ID: string(Gauze), Name: "纱幕", EnglishName: "Gauze", Dark: false, Palette: gauzePalette()},

		// 8 Dark Themes
		{ID: string(Dark), Name: "Winc 夜航", EnglishName: "Night", Dark: true, Palette: darkPalette()},
		{ID: string(Ember), Name: "炭火", EnglishName: "Ember", Dark: true, Palette: emberPalette()},
		{ID: string(Midnight), Name: "深夜", EnglishName: "Midnight", Dark: true, Palette: midnightPalette()},
		{ID: string(Dusk), Name: "暮色", EnglishName: "Dusk", Dark: true, Palette: duskPalette()},
		{ID: string(Nord), Name: "苍松", EnglishName: "Nord", Dark: true, Palette: nordPalette()},
		{ID: string(Obsidian), Name: "曜石", EnglishName: "Obsidian", Dark: true, Palette: obsidianPalette()},
		{ID: string(Mocha), Name: "咖啡", EnglishName: "Mocha", Dark: true, Palette: mochaPalette()},
		{ID: string(Tokyo), Name: "极光", EnglishName: "Tokyo Night", Dark: true, Palette: tokyoPalette()},
	}
}

// normalizeThemeID maps legacy aliases and case variants to canonical theme IDs.
func normalizeThemeID(raw string) string {
	key := strings.ToLower(strings.TrimSpace(raw))
	switch key {
	case "winc-light", "winc_light", "day", "daylight", "winc-day":
		return string(Light)
	case "winc-dark", "winc_dark", "night", "winc-night":
		return string(Dark)
	case "warm-paper", "warm_paper":
		return string(Paper)
	case "clear-sky", "clear_sky":
		return string(Sky)
	case "morning-mist", "morning_mist":
		return string(Mist)
	case "tokyo-night", "tokyo_night", "tokyonight":
		return string(Tokyo)
	case "catppuccin-mocha", "catppuccin_mocha":
		return string(Mocha)
	default:
		return key
	}
}

// AllThemes returns all 16 built-in themes plus any user custom themes loaded from
// ~/.config/gode/themes/*.json.
func AllThemes() []ThemeMeta {
	base := builtinThemes()
	custom := loadedCustomThemes()
	if len(custom) == 0 {
		return base
	}
	out := make([]ThemeMeta, 0, len(base)+len(custom))
	out = append(out, base...)
	out = append(out, custom...)
	return out
}

// LightThemes returns all Light themes (8 built-in + any custom light themes).
func LightThemes() []ThemeMeta {
	var out []ThemeMeta
	for _, tm := range AllThemes() {
		if !tm.Dark {
			out = append(out, tm)
		}
	}
	return out
}

// DarkThemes returns all Dark themes (8 built-in + any custom dark themes).
func DarkThemes() []ThemeMeta {
	var out []ThemeMeta
	for _, tm := range AllThemes() {
		if tm.Dark {
			out = append(out, tm)
		}
	}
	return out
}

// LookupTheme finds a theme by canonical ID, legacy alias, or custom theme ID.
func LookupTheme(id string) (ThemeMeta, bool) {
	norm := normalizeThemeID(id)
	if norm == "" {
		return ThemeMeta{}, false
	}
	for _, tm := range AllThemes() {
		if strings.ToLower(tm.ID) == norm {
			return tm, true
		}
	}
	return ThemeMeta{}, false
}

// Resolve returns the concrete Palette for id, supporting System (based on systemDark),
// legacy aliases ("winc-light", "winc-dark", etc.), all 16 built-in themes, and custom themes.
func Resolve(id ID, systemDark bool) Palette {
	norm := normalizeThemeID(string(id))
	if norm == string(System) || norm == "" {
		if systemDark {
			return darkPalette()
		}
		return lightPalette()
	}
	if tm, ok := LookupTheme(norm); ok {
		return tm.Palette
	}
	if systemDark {
		return darkPalette()
	}
	return lightPalette()
}

// --- 8 Light Built-in Palettes ---

// lightPalette implements Winc 晴昼 / Daylight (default light).
func lightPalette() Palette {
	return buildPalette(wincTokens{
		id:         Light,
		dark:       false,
		frame:      ui.Hex("#F4F5F7"),
		card:       ui.Hex("#FFFFFF"),
		popup:      ui.Hex("#FFFFFF"),
		text:       ui.Hex("#1F2328"),
		textMuted:  ui.Hex("#59636E"),
		textDim:    ui.Hex("#8C959F"),
		accent:     ui.Hex("#2F6FEB"),
		accentFill: ui.Hex("#2F6FEB"),
		selection:  ui.Hex("#CCE0FF"),
		gutter:     ui.Hex("#9AA2AC"),
		gutterCur:  ui.Hex("#4D5560"),
		errCol:     ui.Hex("#CF222E"),
		warnCol:    ui.Hex("#9A6700"),
		gitMod:     ui.Hex("#2F6FEB"),
		gitAdd:     ui.Hex("#1A7F37"),
		gitDel:     ui.Hex("#CF222E"),
		gitConf:    ui.Hex("#A43F98"),
		aiViolet:   ui.Hex("#7C3AED"),
		synText:    ui.Hex("#1F2328"),
		synKey:     ui.Hex("#B63B36"),
		synType:    ui.Hex("#116B8A"),
		synFunc:    ui.Hex("#175CD3"),
		synStr:     ui.Hex("#1A7034"),
		synNum:     ui.Hex("#6639BA"),
		synCom:     ui.Hex("#6E7781"),
	})
}

// paperPalette implements 宣纸 / Warm Paper.
func paperPalette() Palette {
	return buildPalette(wincTokens{
		id:         Paper,
		dark:       false,
		frame:      ui.Hex("#F7F5F0"),
		card:       ui.Hex("#FFFDF9"),
		popup:      ui.Hex("#FFFDF9"),
		text:       ui.Hex("#2B2520"),
		textMuted:  ui.Hex("#6B6056"),
		textDim:    ui.Hex("#9E9388"),
		accent:     ui.Hex("#C86D3B"),
		accentFill: ui.Hex("#B95E2C"),
		selection:  ui.Hex("#F5DEC9"),
		gutter:     ui.Hex("#A89D92"),
		gutterCur:  ui.Hex("#5B5047"),
		errCol:     ui.Hex("#C43E32"),
		warnCol:    ui.Hex("#A86A14"),
		gitMod:     ui.Hex("#3872B8"),
		gitAdd:     ui.Hex("#2E7D52"),
		gitDel:     ui.Hex("#C43E32"),
		gitConf:    ui.Hex("#9E4784"),
		aiViolet:   ui.Hex("#7D4AC4"),
		synText:    ui.Hex("#2B2520"),
		synKey:     ui.Hex("#B0482A"),
		synType:    ui.Hex("#1E6F78"),
		synFunc:    ui.Hex("#315FA8"),
		synStr:     ui.Hex("#3F7334"),
		synNum:     ui.Hex("#8C4B9E"),
		synCom:     ui.Hex("#877B6F"),
	})
}

// skyPalette implements 晴空 / Clear Sky.
func skyPalette() Palette {
	return buildPalette(wincTokens{
		id:         Sky,
		dark:       false,
		frame:      ui.Hex("#F0F5FA"),
		card:       ui.Hex("#FFFFFF"),
		popup:      ui.Hex("#FFFFFF"),
		text:       ui.Hex("#1B2636"),
		textMuted:  ui.Hex("#54667B"),
		textDim:    ui.Hex("#8B9EB3"),
		accent:     ui.Hex("#0E7AE6"),
		accentFill: ui.Hex("#0E7AE6"),
		selection:  ui.Hex("#CBE5FF"),
		gutter:     ui.Hex("#98AABF"),
		gutterCur:  ui.Hex("#475A70"),
		errCol:     ui.Hex("#CC2E3D"),
		warnCol:    ui.Hex("#A3660A"),
		gitMod:     ui.Hex("#0E7AE6"),
		gitAdd:     ui.Hex("#148063"),
		gitDel:     ui.Hex("#CC2E3D"),
		gitConf:    ui.Hex("#9A45A3"),
		aiViolet:   ui.Hex("#6346E5"),
		synText:    ui.Hex("#1B2636"),
		synKey:     ui.Hex("#B83B5E"),
		synType:    ui.Hex("#0C7489"),
		synFunc:    ui.Hex("#0B66C3"),
		synStr:     ui.Hex("#1A754F"),
		synNum:     ui.Hex("#6240B8"),
		synCom:     ui.Hex("#6B7E94"),
	})
}

// alabasterPalette implements 素纸 / Alabaster.
func alabasterPalette() Palette {
	return buildPalette(wincTokens{
		id:         Alabaster,
		dark:       false,
		frame:      ui.Hex("#F8F8F8"),
		card:       ui.Hex("#FFFFFF"),
		popup:      ui.Hex("#FFFFFF"),
		text:       ui.Hex("#18181B"),
		textMuted:  ui.Hex("#52525B"),
		textDim:    ui.Hex("#8E8E98"),
		accent:     ui.Hex("#2563EB"),
		accentFill: ui.Hex("#2563EB"),
		selection:  ui.Hex("#D4E3FF"),
		gutter:     ui.Hex("#A1A1AA"),
		gutterCur:  ui.Hex("#47474F"),
		errCol:     ui.Hex("#DC2626"),
		warnCol:    ui.Hex("#A16207"),
		gitMod:     ui.Hex("#2563EB"),
		gitAdd:     ui.Hex("#15803D"),
		gitDel:     ui.Hex("#DC2626"),
		gitConf:    ui.Hex("#9333EA"),
		aiViolet:   ui.Hex("#6D28D9"),
		synText:    ui.Hex("#18181B"),
		synKey:     ui.Hex("#9F2B36"),
		synType:    ui.Hex("#0F6B7A"),
		synFunc:    ui.Hex("#1D4ED8"),
		synStr:     ui.Hex("#1F6E3A"),
		synNum:     ui.Hex("#6D28D9"),
		synCom:     ui.Hex("#71717A"),
	})
}

// cinnabarPalette implements 朱砂 / Cinnabar.
func cinnabarPalette() Palette {
	return buildPalette(wincTokens{
		id:         Cinnabar,
		dark:       false,
		frame:      ui.Hex("#FAF5F4"),
		card:       ui.Hex("#FFFFFF"),
		popup:      ui.Hex("#FFFFFF"),
		text:       ui.Hex("#291F1F"),
		textMuted:  ui.Hex("#6B5858"),
		textDim:    ui.Hex("#A08E8E"),
		accent:     ui.Hex("#C93B3B"),
		accentFill: ui.Hex("#BC3232"),
		selection:  ui.Hex("#FAD7D7"),
		gutter:     ui.Hex("#AD9C9C"),
		gutterCur:  ui.Hex("#5D4B4B"),
		errCol:     ui.Hex("#C93B3B"),
		warnCol:    ui.Hex("#A66312"),
		gitMod:     ui.Hex("#2E6BB8"),
		gitAdd:     ui.Hex("#1F7A52"),
		gitDel:     ui.Hex("#C93B3B"),
		gitConf:    ui.Hex("#9B3B85"),
		aiViolet:   ui.Hex("#7A3EC9"),
		synText:    ui.Hex("#291F1F"),
		synKey:     ui.Hex("#B83232"),
		synType:    ui.Hex("#1A6D7A"),
		synFunc:    ui.Hex("#2D5DA8"),
		synStr:     ui.Hex("#2B7342"),
		synNum:     ui.Hex("#823BA8"),
		synCom:     ui.Hex("#826F6F"),
	})
}

// mistPalette implements 晨雾 / Morning Mist.
func mistPalette() Palette {
	return buildPalette(wincTokens{
		id:         Mist,
		dark:       false,
		frame:      ui.Hex("#F2F6F5"),
		card:       ui.Hex("#FBFCFC"),
		popup:      ui.Hex("#FFFFFF"),
		text:       ui.Hex("#1D2B29"),
		textMuted:  ui.Hex("#526663"),
		textDim:    ui.Hex("#8A9E9B"),
		accent:     ui.Hex("#0F8A72"),
		accentFill: ui.Hex("#0D7C66"),
		selection:  ui.Hex("#C8EBE3"),
		gutter:     ui.Hex("#97ABA8"),
		gutterCur:  ui.Hex("#455A57"),
		errCol:     ui.Hex("#C63643"),
		warnCol:    ui.Hex("#9C6711"),
		gitMod:     ui.Hex("#236EC4"),
		gitAdd:     ui.Hex("#0F8A72"),
		gitDel:     ui.Hex("#C63643"),
		gitConf:    ui.Hex("#964499"),
		aiViolet:   ui.Hex("#6944C9"),
		synText:    ui.Hex("#1D2B29"),
		synKey:     ui.Hex("#A63D55"),
		synType:    ui.Hex("#0E776B"),
		synFunc:    ui.Hex("#1C62B5"),
		synStr:     ui.Hex("#257846"),
		synNum:     ui.Hex("#6D42B5"),
		synCom:     ui.Hex("#6B807D"),
	})
}

// snowPalette implements 雪幕 / Snow.
func snowPalette() Palette {
	return buildPalette(wincTokens{
		id:         Snow,
		dark:       false,
		frame:      ui.Hex("#F4F4FA"),
		card:       ui.Hex("#FFFFFF"),
		popup:      ui.Hex("#FFFFFF"),
		text:       ui.Hex("#211F30"),
		textMuted:  ui.Hex("#5C5970"),
		textDim:    ui.Hex("#928FA8"),
		accent:     ui.Hex("#6D4AFF"),
		accentFill: ui.Hex("#613DF0"),
		selection:  ui.Hex("#DFD8FF"),
		gutter:     ui.Hex("#9F9CB5"),
		gutterCur:  ui.Hex("#4E4B63"),
		errCol:     ui.Hex("#CC2E4C"),
		warnCol:    ui.Hex("#9E650F"),
		gitMod:     ui.Hex("#3869DB"),
		gitAdd:     ui.Hex("#17805F"),
		gitDel:     ui.Hex("#CC2E4C"),
		gitConf:    ui.Hex("#A33CA8"),
		aiViolet:   ui.Hex("#6D4AFF"),
		synText:    ui.Hex("#211F30"),
		synKey:     ui.Hex("#9E336A"),
		synType:    ui.Hex("#146F8C"),
		synFunc:    ui.Hex("#4E3BC9"),
		synStr:     ui.Hex("#1E7548"),
		synNum:     ui.Hex("#7C3AED"),
		synCom:     ui.Hex("#73708A"),
	})
}

// gauzePalette implements 纱幕 / Gauze.
func gauzePalette() Palette {
	return buildPalette(wincTokens{
		id:         Gauze,
		dark:       false,
		frame:      ui.Hex("#F6F6F3"),
		card:       ui.Hex("#FFFFFF"),
		popup:      ui.Hex("#FFFFFF"),
		text:       ui.Hex("#232823"),
		textMuted:  ui.Hex("#5B635B"),
		textDim:    ui.Hex("#909990"),
		accent:     ui.Hex("#4B7F52"),
		accentFill: ui.Hex("#407047"),
		selection:  ui.Hex("#D5E8D7"),
		gutter:     ui.Hex("#9EA69E"),
		gutterCur:  ui.Hex("#4F574F"),
		errCol:     ui.Hex("#C43C3C"),
		warnCol:    ui.Hex("#9B6A14"),
		gitMod:     ui.Hex("#326DB5"),
		gitAdd:     ui.Hex("#3D7A47"),
		gitDel:     ui.Hex("#C43C3C"),
		gitConf:    ui.Hex("#96468C"),
		aiViolet:   ui.Hex("#6D48B8"),
		synText:    ui.Hex("#232823"),
		synKey:     ui.Hex("#A64438"),
		synType:    ui.Hex("#266E75"),
		synFunc:    ui.Hex("#2C5FA3"),
		synStr:     ui.Hex("#3E7538"),
		synNum:     ui.Hex("#76459E"),
		synCom:     ui.Hex("#737C73"),
	})
}

// --- 8 Dark Built-in Palettes ---

// darkPalette implements Winc 夜航 / Night (default dark).
func darkPalette() Palette {
	return buildPalette(wincTokens{
		id:         Dark,
		dark:       true,
		frame:      ui.Hex("#14161A"),
		card:       ui.Hex("#1C1F26"),
		popup:      ui.Hex("#242832"),
		text:       ui.Hex("#D8DDE6"),
		textMuted:  ui.Hex("#959CA8"),
		textDim:    ui.Hex("#656C78"),
		accent:     ui.Hex("#5B8DEF"),
		accentFill: ui.Hex("#3B6FD4"),
		selection:  ui.Hex("#2B4369"),
		gutter:     ui.Hex("#4E5562"),
		gutterCur:  ui.Hex("#A9B0BC"),
		errCol:     ui.Hex("#F07F7F"),
		warnCol:    ui.Hex("#E2BA6A"),
		gitMod:     ui.Hex("#72A7EC"),
		gitAdd:     ui.Hex("#5FBFA0"),
		gitDel:     ui.Hex("#EB7F6C"),
		gitConf:    ui.Hex("#D898E0"),
		aiViolet:   ui.Hex("#B39DFA"),
		synText:    ui.Hex("#D8DDE6"),
		synKey:     ui.Hex("#D7915C"),
		synType:    ui.Hex("#6DDAD6"),
		synFunc:    ui.Hex("#6FB7F0"),
		synStr:     ui.Hex("#75B18B"),
		synNum:     ui.Hex("#C28EC4"),
		synCom:     ui.Hex("#7F8796"),
	})
}

// emberPalette implements 炭火 / Ember.
func emberPalette() Palette {
	return buildPalette(wincTokens{
		id:         Ember,
		dark:       true,
		frame:      ui.Hex("#181412"),
		card:       ui.Hex("#231D1A"),
		popup:      ui.Hex("#2D2521"),
		text:       ui.Hex("#E5DDD6"),
		textMuted:  ui.Hex("#A6998E"),
		textDim:    ui.Hex("#73665D"),
		accent:     ui.Hex("#E8824A"),
		accentFill: ui.Hex("#C86530"),
		selection:  ui.Hex("#543525"),
		gutter:     ui.Hex("#5E524A"),
		gutterCur:  ui.Hex("#BBAEA3"),
		errCol:     ui.Hex("#F2796B"),
		warnCol:    ui.Hex("#E8C166"),
		gitMod:     ui.Hex("#78AEEB"),
		gitAdd:     ui.Hex("#7AC28C"),
		gitDel:     ui.Hex("#EB7A67"),
		gitConf:    ui.Hex("#DF8FCC"),
		aiViolet:   ui.Hex("#C49BF5"),
		synText:    ui.Hex("#E5DDD6"),
		synKey:     ui.Hex("#E8824A"),
		synType:    ui.Hex("#72C8BF"),
		synFunc:    ui.Hex("#F0BF6E"),
		synStr:     ui.Hex("#89BD7E"),
		synNum:     ui.Hex("#D494D0"),
		synCom:     ui.Hex("#8C7E73"),
	})
}

// midnightPalette implements 深夜 / Midnight.
func midnightPalette() Palette {
	return buildPalette(wincTokens{
		id:         Midnight,
		dark:       true,
		frame:      ui.Hex("#0F141F"),
		card:       ui.Hex("#161D2D"),
		popup:      ui.Hex("#1E273B"),
		text:       ui.Hex("#DCE4F2"),
		textMuted:  ui.Hex("#8E9BB5"),
		textDim:    ui.Hex("#5B6780"),
		accent:     ui.Hex("#60A5FA"),
		accentFill: ui.Hex("#3B82F6"),
		selection:  ui.Hex("#243D66"),
		gutter:     ui.Hex("#49546B"),
		gutterCur:  ui.Hex("#A4B1C9"),
		errCol:     ui.Hex("#F87171"),
		warnCol:    ui.Hex("#FBBF24"),
		gitMod:     ui.Hex("#60A5FA"),
		gitAdd:     ui.Hex("#4ADE80"),
		gitDel:     ui.Hex("#F87171"),
		gitConf:    ui.Hex("#E879F9"),
		aiViolet:   ui.Hex("#A78BFA"),
		synText:    ui.Hex("#DCE4F2"),
		synKey:     ui.Hex("#E69973"),
		synType:    ui.Hex("#5EEAD4"),
		synFunc:    ui.Hex("#60A5FA"),
		synStr:     ui.Hex("#7DD3A0"),
		synNum:     ui.Hex("#C084FC"),
		synCom:     ui.Hex("#6F7E99"),
	})
}

// duskPalette implements 暮色 / Dusk.
func duskPalette() Palette {
	return buildPalette(wincTokens{
		id:         Dusk,
		dark:       true,
		frame:      ui.Hex("#171420"),
		card:       ui.Hex("#201C2C"),
		popup:      ui.Hex("#2A253A"),
		text:       ui.Hex("#E2DDF0"),
		textMuted:  ui.Hex("#9E95B8"),
		textDim:    ui.Hex("#6C6385"),
		accent:     ui.Hex("#A78BFA"),
		accentFill: ui.Hex("#7C5CE6"),
		selection:  ui.Hex("#3E3161"),
		gutter:     ui.Hex("#574F6E"),
		gutterCur:  ui.Hex("#B5ACD0"),
		errCol:     ui.Hex("#F47A8F"),
		warnCol:    ui.Hex("#EAC272"),
		gitMod:     ui.Hex("#82A8F5"),
		gitAdd:     ui.Hex("#6BC9A3"),
		gitDel:     ui.Hex("#F47A8F"),
		gitConf:    ui.Hex("#E392EA"),
		aiViolet:   ui.Hex("#B79CFF"),
		synText:    ui.Hex("#E2DDF0"),
		synKey:     ui.Hex("#C49BFF"),
		synType:    ui.Hex("#70D6D1"),
		synFunc:    ui.Hex("#8BB6FA"),
		synStr:     ui.Hex("#8AC999"),
		synNum:     ui.Hex("#F0A678"),
		synCom:     ui.Hex("#81779C"),
	})
}

// nordPalette implements 苍松 / Nord.
func nordPalette() Palette {
	return buildPalette(wincTokens{
		id:         Nord,
		dark:       true,
		frame:      ui.Hex("#242933"),
		card:       ui.Hex("#2E3440"),
		popup:      ui.Hex("#3B4252"),
		text:       ui.Hex("#ECEFF4"),
		textMuted:  ui.Hex("#AAB4C5"),
		textDim:    ui.Hex("#778296"),
		accent:     ui.Hex("#88C0D0"),
		accentFill: ui.Hex("#5E81AC"),
		selection:  ui.Hex("#434C5E"),
		gutter:     ui.Hex("#616E88"),
		gutterCur:  ui.Hex("#D8DEE9"),
		errCol:     ui.Hex("#BF616A"),
		warnCol:    ui.Hex("#EBCB8B"),
		gitMod:     ui.Hex("#81A1C1"),
		gitAdd:     ui.Hex("#A3BE8C"),
		gitDel:     ui.Hex("#BF616A"),
		gitConf:    ui.Hex("#B48EAD"),
		aiViolet:   ui.Hex("#B48EAD"),
		synText:    ui.Hex("#ECEFF4"),
		synKey:     ui.Hex("#81A1C1"),
		synType:    ui.Hex("#8FBCBB"),
		synFunc:    ui.Hex("#88C0D0"),
		synStr:     ui.Hex("#A3BE8C"),
		synNum:     ui.Hex("#B48EAD"),
		synCom:     ui.Hex("#7B88A1"),
	})
}

// obsidianPalette implements 曜石 / Obsidian (true pitch-black OLED).
func obsidianPalette() Palette {
	return buildPalette(wincTokens{
		id:         Obsidian,
		dark:       true,
		frame:      ui.Hex("#0B0C0E"),
		card:       ui.Hex("#14161A"),
		popup:      ui.Hex("#1C1F26"),
		text:       ui.Hex("#E5E9F0"),
		textMuted:  ui.Hex("#929AA8"),
		textDim:    ui.Hex("#606773"),
		accent:     ui.Hex("#38BDF8"),
		accentFill: ui.Hex("#0284C7"),
		selection:  ui.Hex("#1D3B53"),
		gutter:     ui.Hex("#494F5A"),
		gutterCur:  ui.Hex("#ACB4C2"),
		errCol:     ui.Hex("#FB7185"),
		warnCol:    ui.Hex("#FACC15"),
		gitMod:     ui.Hex("#38BDF8"),
		gitAdd:     ui.Hex("#34D399"),
		gitDel:     ui.Hex("#FB7185"),
		gitConf:    ui.Hex("#E879F9"),
		aiViolet:   ui.Hex("#A78BFA"),
		synText:    ui.Hex("#E5E9F0"),
		synKey:     ui.Hex("#F59E6C"),
		synType:    ui.Hex("#5EEAD4"),
		synFunc:    ui.Hex("#38BDF8"),
		synStr:     ui.Hex("#6EE7B7"),
		synNum:     ui.Hex("#C084FC"),
		synCom:     ui.Hex("#717987"),
	})
}

// mochaPalette implements 咖啡 / Mocha (Catppuccin Mocha inspired).
func mochaPalette() Palette {
	return buildPalette(wincTokens{
		id:         Mocha,
		dark:       true,
		frame:      ui.Hex("#181825"),
		card:       ui.Hex("#1E1E2E"),
		popup:      ui.Hex("#28283D"),
		text:       ui.Hex("#CDD6F4"),
		textMuted:  ui.Hex("#A6ADC8"),
		textDim:    ui.Hex("#6C7086"),
		accent:     ui.Hex("#89B4FA"),
		accentFill: ui.Hex("#5B87D9"),
		selection:  ui.Hex("#364266"),
		gutter:     ui.Hex("#585B70"),
		gutterCur:  ui.Hex("#BAC2DE"),
		errCol:     ui.Hex("#F38BA8"),
		warnCol:    ui.Hex("#F9E2AF"),
		gitMod:     ui.Hex("#89B4FA"),
		gitAdd:     ui.Hex("#A6E3A1"),
		gitDel:     ui.Hex("#F38BA8"),
		gitConf:    ui.Hex("#F5C2E7"),
		aiViolet:   ui.Hex("#CBA6F7"),
		synText:    ui.Hex("#CDD6F4"),
		synKey:     ui.Hex("#CBA6F7"),
		synType:    ui.Hex("#94E2D5"),
		synFunc:    ui.Hex("#89B4FA"),
		synStr:     ui.Hex("#A6E3A1"),
		synNum:     ui.Hex("#FAB387"),
		synCom:     ui.Hex("#7F849C"),
	})
}

// tokyoPalette implements 极光 / Tokyo Night.
func tokyoPalette() Palette {
	return buildPalette(wincTokens{
		id:         Tokyo,
		dark:       true,
		frame:      ui.Hex("#16161E"),
		card:       ui.Hex("#1A1B26"),
		popup:      ui.Hex("#24283B"),
		text:       ui.Hex("#C0CAF5"),
		textMuted:  ui.Hex("#9AA5CE"),
		textDim:    ui.Hex("#565F89"),
		accent:     ui.Hex("#7AA2F7"),
		accentFill: ui.Hex("#4E74D6"),
		selection:  ui.Hex("#2E3C64"),
		gutter:     ui.Hex("#495175"),
		gutterCur:  ui.Hex("#A9B1D6"),
		errCol:     ui.Hex("#F7768E"),
		warnCol:    ui.Hex("#E0AF68"),
		gitMod:     ui.Hex("#7AA2F7"),
		gitAdd:     ui.Hex("#9ECE6A"),
		gitDel:     ui.Hex("#F7768E"),
		gitConf:    ui.Hex("#BB9AF7"),
		aiViolet:   ui.Hex("#BB9AF7"),
		synText:    ui.Hex("#C0CAF5"),
		synKey:     ui.Hex("#BB9AF7"),
		synType:    ui.Hex("#2AC3DE"),
		synFunc:    ui.Hex("#7AA2F7"),
		synStr:     ui.Hex("#9ECE6A"),
		synNum:     ui.Hex("#FF9E64"),
		synCom:     ui.Hex("#6A74A0"),
	})
}

// BuildUITheme converts a Palette into a MyGo ui.Theme so native widgets and
// in-window PopoverMenus match Winc's Island aesthetic seamlessly.
func (p Palette) BuildUITheme() *ui.Theme {
	var base ui.Theme
	if p.Dark {
		base = *ui.DarkTheme()
	} else {
		base = *ui.LightTheme()
	}
	base.Dark = p.Dark
	base.Background = p.FrameBg
	base.Surface = p.PopupBg
	base.SurfaceHover = p.Hover
	base.SurfacePressed = p.CurrentFile
	base.Border = p.Border
	base.Text = p.Text
	base.TextMuted = p.TextMuted
	base.Accent = p.AccentFill
	base.AccentHover = p.Accent
	base.AccentPressed = p.AccentFill
	base.AccentText = p.OnAccent
	base.InactiveAccent = p.Border
	base.Danger = p.Error
	base.Warning = p.Warning
	base.Success = p.Success
	base.Selection = p.Selected
	base.Focus = p.Accent
	base.Radius = RadiusRow
	base.Spacing = 4
	base.FontSize = 12.5
	return &base
}

// BuildEditorTheme builds an editor.Theme aligned with Winc's syntax & diff colors.
func (p Palette) BuildEditorTheme() *editor.Theme {
	uiT := p.BuildUITheme()
	et := editor.DefaultTheme(uiT)
	et.Background = p.CardBg
	et.Text = p.SynText
	et.LineNumber = p.Gutter
	et.ActiveLineNumber = p.GutterCur
	et.ActiveLine = p.CurrentLine
	et.Selection = p.Selected
	et.InactiveSelection = p.Selected.Alpha(0.55)
	et.Cursor = p.Text
	et.Error = p.Error
	et.Warning = p.Warning
	et.Info = p.Accent
	et.Hint = p.TextMuted
	et.Added = p.GitAdd
	et.Modified = p.GitMod
	et.Deleted = p.GitDel
	et.Tokens[editor.TokenKeyword] = editor.TokenStyle{Color: p.SynKeyword}
	et.Tokens[editor.TokenOperator] = editor.TokenStyle{Color: p.SynText}
	et.Tokens[editor.TokenType] = editor.TokenStyle{Color: p.SynType}
	et.Tokens[editor.TokenFunction] = editor.TokenStyle{Color: p.SynFunc}
	et.Tokens[editor.TokenConstant] = editor.TokenStyle{Color: p.SynNumber}
	et.Tokens[editor.TokenProperty] = editor.TokenStyle{Color: mixColor(p.SynFunc, p.SynText, 0.45)}
	et.Tokens[editor.TokenString] = editor.TokenStyle{Color: p.SynString}
	et.Tokens[editor.TokenNumber] = editor.TokenStyle{Color: p.SynNumber}
	et.Tokens[editor.TokenComment] = editor.TokenStyle{Color: p.SynComment, Italic: true}
	return et
}

// BuildTerminalTheme returns a Winc OKLCH-aligned Ghostty terminal theme whose
// background seamlessly matches the Island CardBg with zero dark-box seam.
func (p Palette) BuildTerminalTheme() *terminal.Theme {
	var ansi [16]ui.Color
	if p.HasTerminalANSI {
		ansi = p.TerminalANSI
	} else if p.Dark {
		ansi = [16]ui.Color{
			mixColor(ui.Hex("#FFFFFF"), p.CardBg, 0.14), // 0 black (elevated charcoal)
			p.Error,    // 1 red
			p.GitAdd,   // 2 green
			p.Warning,  // 3 yellow
			p.Accent,   // 4 blue
			p.AIViolet, // 5 magenta
			p.SynType,  // 6 cyan
			p.Text,     // 7 white
			p.TextDim,  // 8 bright black
			mixColor(ui.Hex("#FFFFFF"), p.Error, 0.22),   // 9 bright red
			mixColor(ui.Hex("#FFFFFF"), p.GitAdd, 0.22),  // 10 bright green
			mixColor(ui.Hex("#FFFFFF"), p.Warning, 0.2),  // 11 bright yellow
			mixColor(ui.Hex("#FFFFFF"), p.Accent, 0.22),  // 12 bright blue
			mixColor(ui.Hex("#FFFFFF"), p.AIViolet, 0.2), // 13 bright magenta
			mixColor(ui.Hex("#FFFFFF"), p.SynType, 0.22), // 14 bright cyan
			ui.Hex("#F3F6FA"), // 15 bright white
		}
	} else {
		ansi = [16]ui.Color{
			ui.Hex("#24272E"), // 0 black
			p.Error,           // 1 red
			p.GitAdd,          // 2 green
			p.Warning,         // 3 yellow
			p.Accent,          // 4 blue
			p.AIViolet,        // 5 magenta
			p.SynType,         // 6 cyan
			p.TextMuted,       // 7 white
			p.TextDim,         // 8 bright black
			mixColor(ui.Hex("#000000"), p.Error, 0.10),   // 9 bright red
			mixColor(ui.Hex("#000000"), p.GitAdd, 0.10),  // 10 bright green
			mixColor(ui.Hex("#000000"), p.Warning, 0.1),  // 11 bright yellow
			mixColor(ui.Hex("#000000"), p.Accent, 0.10),  // 12 bright blue
			mixColor(ui.Hex("#000000"), p.AIViolet, 0.1), // 13 bright magenta
			mixColor(ui.Hex("#000000"), p.SynType, 0.10), // 14 bright cyan
			ui.Hex("#FAFAFA"), // 15 bright white (high contrast on ANSI black bg in vim/htop/tmux)
		}
	}
	return &terminal.Theme{
		Foreground:     p.Text,
		Background:     p.CardBg,
		Cursor:         p.Accent,
		CursorText:     p.CardBg,
		Selection:      p.Selected,
		Search:         p.Warning.Alpha(0.32),
		SearchSelected: p.Accent.Alpha(0.45),
		Palette:        ansi,
	}
}
