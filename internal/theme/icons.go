package theme

import (
	"math"
	"strings"

	"github.com/egoist/mygo/plugins/sfsymbols"
	"github.com/egoist/mygo/ui"
)

// IconSpec holds a crisp 24x24 vector SVG rendered through MyGo's pixel-snapped
// glyph-atlas icon pipeline (`ui.Icon`), guaranteeing 1:1 physical Retina sharpness
// across macOS, Linux, and Windows without CoreGraphics bitmap downscale blur.
type IconSpec struct {
	SFName   string
	Weight   sfsymbols.Weight
	Fallback *ui.SVG
}

var (
	IconWorkload = IconSpec{
		SFName: "calendar", Weight: sfsymbols.Regular,
		Fallback: svg24(`<rect x="3" y="5" width="18" height="16" rx="2"/><path d="M7 3v4m10-4v4M3 10h18M7 14h6m-2 3h6"/>`),
	}
	IconDatabase = IconSpec{
		SFName: "cylinder", Weight: sfsymbols.Regular,
		Fallback: svg24(`<ellipse cx="12" cy="5.5" rx="8" ry="3.5"/><path d="M4 5.5v13a8 3.5 0 0 0 16 0v-13M4 12a8 3.5 0 0 0 16 0"/>`),
	}
	IconBook = IconSpec{
		SFName: "book", Weight: sfsymbols.Regular,
		Fallback: svg24(`<path d="M12 6c-3-2-6-2-10-1v14c4-1 7-1 10 1 3-2 6-2 10-1V5c-4-1-7-1-10 1zm0 0v14"/>`),
	}
	IconPluginCenter = IconSpec{
		SFName: "square.grid.2x2", Weight: sfsymbols.Regular,
		Fallback: svg24(`<rect x="3" y="3" width="7" height="7" rx="1.5"/><rect x="14" y="3" width="7" height="7" rx="1.5"/><rect x="3" y="14" width="7" height="7" rx="1.5"/><rect x="14" y="14" width="7" height="7" rx="1.5"/>`),
	}
	IconPin = IconSpec{
		SFName: "pin", Weight: sfsymbols.Regular,
		Fallback: svg24(`<path d="M14 3l7 7-3 1-4 5v3L5 10h3l5-4zM10 14l-7 7"/>`),
	}
	IconPinFill = IconSpec{
		SFName: "pin.fill", Weight: sfsymbols.Regular,
		Fallback: svg24Fill(`<path d="M14 2l8 8-4 2-3 4-.5 4L4 9.5l4-.5 4-3zM9 13l2 2-9 7z"/>`),
	}
	IconSidebar = IconSpec{
		SFName:   "sidebar.left",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<rect width="18" height="18" x="3" y="3" rx="2.5"/><path d="M9 3v18"/>`),
	}
	IconFolder = IconSpec{
		SFName:   "folder",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="M20 20a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2h-7.9a2 2 0 0 1-1.69-.9L9.6 3.9A2 2 0 0 0 7.93 3H4a2 2 0 0 0-2 2v13a2 2 0 0 0 2 2Z"/>`),
	}
	IconFolderFill = IconSpec{
		SFName:   "folder.fill",
		Weight:   sfsymbols.Regular,
		Fallback: svg24Fill(`<path d="M20 20a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2h-7.9a2 2 0 0 1-1.69-.9L9.6 3.9A2 2 0 0 0 7.93 3H4a2 2 0 0 0-2 2v13a2 2 0 0 0 2 2Z"/>`),
	}
	IconSearch = IconSpec{
		SFName:   "magnifyingglass",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<circle cx="11" cy="11" r="7.5"/><path d="m20.5 20.5-4.3-4.3"/>`),
	}
	IconGit = IconSpec{
		SFName:   "arrow.triangle.branch",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<line x1="6" x2="6" y1="3" y2="15"/><circle cx="18" cy="6" r="3"/><circle cx="6" cy="18" r="3"/><path d="M18 9a9 9 0 0 1-9 9"/>`),
	}
	IconClock = IconSpec{
		SFName:   "arrow.clockwise",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="M21 12a9 9 0 1 1-2.64-6.36L21 8"/><path d="M21 3v5h-5"/>`),
	}
	IconBack = IconSpec{
		SFName:   "chevron.left",
		Weight:   sfsymbols.Medium,
		Fallback: svg24(`<path d="m15 18-6-6 6-6"/>`),
	}
	IconForward = IconSpec{
		SFName:   "chevron.right",
		Weight:   sfsymbols.Medium,
		Fallback: svg24(`<path d="m9 18 6-6-6-6"/>`),
	}
	IconPlay = IconSpec{
		SFName:   "play.fill",
		Weight:   sfsymbols.Regular,
		Fallback: svg24Fill(`<polygon points="6 4 20 12 6 20 6 4"/>`),
	}
	IconStop = IconSpec{
		SFName:   "stop.fill",
		Weight:   sfsymbols.Regular,
		Fallback: svg24Fill(`<rect x="5" y="5" width="14" height="14" rx="2.5"/>`),
	}
	IconRename = IconSpec{
		SFName:   "pencil",
		Weight:   sfsymbols.Medium,
		Fallback: svg24(`<path d="m4 16 12-12a2.8 2.8 0 0 1 4 4L8 20l-5 1zM14 6l4 4"/>`),
	}
	IconSend = IconSpec{
		SFName:   "arrow.up",
		Weight:   sfsymbols.Medium,
		Fallback: svg24(`<path d="M12 20V4m-7 7 7-7 7 7"/>`),
	}
	IconMicrophone = IconSpec{
		SFName:   "mic",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<rect x="9" y="2" width="6" height="13" rx="3"/><path d="M5 10v2a7 7 0 0 0 14 0v-2M12 19v3M9 22h6"/>`),
	}
	IconSchedule = IconSpec{
		SFName:   "clock",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<circle cx="12" cy="12" r="9"/><path d="M12 6v6l4 2"/>`),
	}
	IconStepOvr = IconSpec{
		SFName:   "arrow.uturn.right",
		Weight:   sfsymbols.Medium,
		Fallback: svg24(`<path d="M4 12a8 8 0 0 1 13.7-5.6L20 9"/><path d="M20 4v5h-5"/><circle cx="12" cy="18" r="2"/>`),
	}
	IconStepIn = IconSpec{
		SFName:   "arrow.down.to.line",
		Weight:   sfsymbols.Medium,
		Fallback: svg24(`<path d="M12 3v12"/><path d="m7 10 5 5 5-5"/><circle cx="12" cy="20" r="1.8"/>`),
	}
	IconPanel = IconSpec{
		SFName:   "rectangle.bottomthird.inset.filled",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<rect width="18" height="18" x="3" y="3" rx="2.5"/><path d="M3 15h18"/>`),
	}
	IconDockR = IconSpec{
		SFName:   "rectangle.rightthird.inset.filled",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<rect width="18" height="18" x="3" y="3" rx="2.5"/><path d="M15 3v18"/>`),
	}
	IconMax = IconSpec{
		SFName:   "arrow.up.left.and.arrow.down.right",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="M15 3h6v6"/><path d="M9 21H3v-6"/><path d="m21 3-7 7"/><path d="m3 21 7-7"/>`),
	}
	IconGear = IconSpec{
		SFName:   "gearshape",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="M12.22 2h-.44a2 2 0 0 0-2 2v.18a2 2 0 0 1-1 1.73l-.43.25a2 2 0 0 1-2 0l-.15-.08a2 2 0 0 0-2.73.73l-.22.38a2 2 0 0 0 .73 2.73l.15.1a2 2 0 0 1 1 1.72v.51a2 2 0 0 1-1 1.74l-.15.09a2 2 0 0 0-.73 2.73l.22.38a2 2 0 0 0 2.73.73l.15-.08a2 2 0 0 1 2 0l.43.25a2 2 0 0 1 1 1.73V20a2 2 0 0 0 2 2h.44a2 2 0 0 0 2-2v-.18a2 2 0 0 1 1-1.73l.43-.25a2 2 0 0 1 2 0l.15.08a2 2 0 0 0 2.73-.73l.22-.39a2 2 0 0 0-.73-2.73l-.15-.08a2 2 0 0 1-1-1.74v-.5a2 2 0 0 1 1-1.74l.15-.09a2 2 0 0 0 .73-2.73l-.22-.38a2 2 0 0 0-2.73-.73l-.15.08a2 2 0 0 1-2 0l-.43-.25a2 2 0 0 1-1-1.73V4a2 2 0 0 0-2-2z"/><circle cx="12" cy="12" r="3"/>`),
	}
	IconClose = IconSpec{
		SFName:   "xmark",
		Weight:   sfsymbols.Medium,
		Fallback: svg24(`<path d="M18 6 6 18"/><path d="m6 6 12 12"/>`),
	}
	IconPlus = IconSpec{
		SFName:   "plus",
		Weight:   sfsymbols.Medium,
		Fallback: svg24(`<path d="M12 5v14"/><path d="M5 12h14"/>`),
	}
	IconFile = IconSpec{
		SFName:   "doc.text",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="M15 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7Z"/><path d="M14 2v4a2 2 0 0 0 2 2h4"/>`),
	}
	IconChevR = IconSpec{
		SFName:   "chevron.right",
		Weight:   sfsymbols.Light,
		Fallback: svg24(`<path d="m9 18 6-6-6-6"/>`),
	}
	IconChevD = IconSpec{
		SFName:   "chevron.down",
		Weight:   sfsymbols.Light,
		Fallback: svg24(`<path d="m6 9 6 6 6-6"/>`),
	}
	IconStash = IconSpec{
		SFName:   "archivebox",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<rect width="20" height="5" x="2" y="3" rx="1"/><path d="M4 8v11a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8"/><path d="M10 12h4"/>`),
	}
	IconCode = IconSpec{
		SFName:   "chevron.left.forwardslash.chevron.right",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="m18 16 4-4-4-4"/><path d="m6 8-4 4 4 4"/><path d="m14.5 4-5 16"/>`),
	}
	IconTest = IconSpec{
		SFName:   "checkmark.seal",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<circle cx="12" cy="12" r="9"/><path d="m9 12 2 2 4-4"/>`),
	}
	IconCube = IconSpec{
		SFName:   "shippingbox",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="M11 21.73a2 2 0 0 0 2 0l7-4A2 2 0 0 0 21 16V8a2 2 0 0 0-1-1.73l-7-4a2 2 0 0 0-2 0l-7 4A2 2 0 0 0 3 8v8a2 2 0 0 0 1 1.73z"/><path d="M12 22V12"/><path d="m3.3 7 8.7 5 8.7-5"/>`),
	}
	IconBraces = IconSpec{
		SFName:   "curlybraces",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="M8 3H7a2 2 0 0 0-2 2v5a2 2 0 0 1-2 2 2 2 0 0 1 2 2v5c0 1.1.9 2 2 2h1"/><path d="M16 21h1a2 2 0 0 0 2-2v-5c0-1.1.9-2 2-2a2 2 0 0 1-2-2V5a2 2 0 0 0-2-2h-1"/>`),
	}
	IconSliders = IconSpec{
		SFName:   "slider.horizontal.3",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<line x1="4" x2="20" y1="6" y2="6"/><line x1="4" x2="20" y1="12" y2="12"/><line x1="4" x2="20" y1="18" y2="18"/><circle cx="9" cy="6" r="2"/><circle cx="15" cy="12" r="2"/><circle cx="10" cy="18" r="2"/>`),
	}
	IconTerm = IconSpec{
		SFName:   "terminal",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<rect width="18" height="18" x="3" y="3" rx="2.5"/><path d="m7 15 3-3-3-3"/><path d="M13 15h4"/>`),
	}
	IconAI = IconSpec{
		SFName:   "sparkles",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="M12 3l1.9 5.8L20 11l-6.1 2.2L12 19l-1.9-5.8L4 11l6.1-2.2L12 3Z"/>`),
	}
	IconDebug = IconSpec{
		SFName:   "ladybug",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="m8 2 1.88 1.88"/><path d="M14.12 3.88 16 2"/><path d="M9 7.13v-1a3 3 0 1 1 6 0v1"/><path d="M12 20c-3.3 0-6-2.7-6-6v-3a4 4 0 0 1 4-4h4a4 4 0 0 1 4 4v3c0 3.3-2.7 6-6 6"/><path d="M12 20v-9"/><path d="M6.53 9C4.6 8.8 3 7.1 3 5"/><path d="M6 13H2"/><path d="M3 21c0-2.1 1.7-3.9 3.8-4"/><path d="M20.97 5c0 2.1-1.6 3.8-3.5 4"/><path d="M22 13h-4"/><path d="M17.2 17c2.1.1 3.8 1.9 3.8 4"/>`),
	}
	IconProfiler = IconSpec{
		SFName:   "flame",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="M8.5 14.5A2.5 2.5 0 0 0 11 12c0-1.38-.5-2-1-3-1.072-2.143-.224-4.054 2-6 .5 2.5 2 4.9 4 6.5 2 1.6 3 3.5 3 5.5a7 7 0 1 1-14 0c0-1.153.433-2.294 1-3a2.5 2.5 0 0 0 2.5 2.5z"/>`),
	}
	IconSmartStep = IconSpec{
		SFName:   "arrow.turn.down.right",
		Weight:   sfsymbols.Medium,
		Fallback: svg24(`<polyline points="15 10 20 15 15 20"/><path d="M4 4v7a4 4 0 0 0 4 4h12"/>`),
	}
	IconFolderOpen = IconSpec{
		SFName:   "folder.fill",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="m6 14 1.5-2.9A2 2 0 0 1 9.24 10H20a2 2 0 0 1 1.94 2.5l-1.54 6a2 2 0 0 1-1.95 1.5H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h3.9a2 2 0 0 1 1.69.9l.81 1.2a2 2 0 0 0 1.67.9H18a2 2 0 0 1 2 2v2"/>`),
	}
	IconNewFile = IconSpec{
		SFName:   "doc.badge.plus",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="M15 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7Z"/><path d="M14 2v4a2 2 0 0 0 2 2h4"/><path d="M9 15h6"/><path d="M12 18v-6"/>`),
	}
	IconNewFolder = IconSpec{
		SFName:   "folder.badge.plus",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="M12 10v6"/><path d="M9 13h6"/><path d="M20 20a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2h-7.9a2 2 0 0 1-1.69-.9L9.6 3.9A2 2 0 0 0 7.93 3H4a2 2 0 0 0-2 2v13a2 2 0 0 0 2 2Z"/>`),
	}
	IconCollapseAll = IconSpec{
		SFName:   "rectangle.compress.vertical",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="m7 20 5-5 5 5"/><path d="m7 4 5 5 5-5"/>`),
	}
	IconLocate = IconSpec{
		SFName:   "scope",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<circle cx="12" cy="12" r="8"/><line x1="22" x2="18" y1="12" y2="12"/><line x1="6" x2="2" y1="12" y2="12"/><line x1="12" x2="12" y1="6" y2="2"/><line x1="12" x2="12" y1="22" y2="18"/>`),
	}
	IconCommand = IconSpec{
		SFName:   "command",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="M15 6v12a3 3 0 1 0 3-3H6a3 3 0 1 0 3 3V6a3 3 0 1 0-3 3h12a3 3 0 1 0-3-3"/>`),
	}
	IconSymbol = IconSpec{
		SFName:   "list.bullet.indent",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<line x1="4" x2="20" y1="6" y2="6"/><line x1="8" x2="20" y1="12" y2="12"/><line x1="8" x2="20" y1="18" y2="18"/>`),
	}
	IconPull = IconSpec{
		SFName:   "arrow.down",
		Weight:   sfsymbols.Medium,
		Fallback: svg24(`<path d="M12 5v14"/><path d="m19 12-7 7-7-7"/>`),
	}
	IconPush = IconSpec{
		SFName:   "arrow.up",
		Weight:   sfsymbols.Medium,
		Fallback: svg24(`<path d="m5 12 7-7 7 7"/><path d="M12 19V5"/>`),
	}
	IconUndo = IconSpec{
		SFName:   "arrow.uturn.backward",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="M9 14 4 9l5-5"/><path d="M4 9h10.5a5.5 5.5 0 0 1 5.5 5.5a5.5 5.5 0 0 1-5.5 5.5H11"/>`),
	}
	IconMinus = IconSpec{
		SFName:   "minus",
		Weight:   sfsymbols.Medium,
		Fallback: svg24(`<path d="M5 12h14"/>`),
	}
	IconClear = IconSpec{
		SFName:   "trash",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="M3 6h18"/><path d="M19 6v14c0 1-1 2-2 2H7c-1 0-2-1-2-2V6"/><path d="M8 6V4c0-1 1-2 2-2h4c1 0 2 1 2 2v2"/>`),
	}
	IconAlert = IconSpec{
		SFName:   "exclamationmark.triangle",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="m21.73 18-8-14a2 2 0 0 0-3.48 0l-8 14A2 2 0 0 0 4 21h16a2 2 0 0 0 1.73-3Z"/><path d="M12 9v4"/><path d="M12 17h.01"/>`),
	}
	IconErrorCircle = IconSpec{
		SFName:   "xmark.circle",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<circle cx="12" cy="12" r="9.5"/><path d="m15 9-6 6"/><path d="m9 9 6 6"/>`),
	}
	IconImage = IconSpec{
		SFName:   "photo",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<rect width="18" height="18" x="3" y="3" rx="2.5"/><circle cx="9" cy="9" r="2"/><path d="m21 15-3.086-3.086a2 2 0 0 0-2.828 0L6 21"/>`),
	}
	IconAttachment = IconSpec{
		SFName:   "paperclip",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="m20 11-8.6 8.6a5.5 5.5 0 0 1-7.8-7.8L13 2.5a3.7 3.7 0 0 1 5.2 5.2l-9.4 9.4a1.8 1.8 0 0 1-2.6-2.6L15 5.8"/>`),
	}
	IconMention = IconSpec{
		SFName: "at", Weight: sfsymbols.Regular,
		Fallback: svg24(`<circle cx="12" cy="12" r="4"/><path d="M16 8v5a3 3 0 0 0 6 0v-1a10 10 0 1 0-4 8"/>`),
	}
	IconSlash = IconSpec{
		SFName: "square.slash", Weight: sfsymbols.Regular,
		Fallback: svg24(`<rect width="18" height="18" x="3" y="3" rx="2.5"/><path d="m9.5 16.5 5-9"/>`),
	}
	IconPlug = IconSpec{
		SFName: "powerplug", Weight: sfsymbols.Regular,
		Fallback: svg24(`<path d="M12 22v-5M9 8V2m6 6V2M6 8h12v5a4 4 0 0 1-4 4h-4a4 4 0 0 1-4-4z"/>`),
	}
	IconPermission = IconSpec{
		SFName: "lock.shield", Weight: sfsymbols.Regular,
		Fallback: svg24(`<path d="M12 2.5 4 5.5v7c0 4.5 3.4 7.6 8 9 4.6-1.4 8-4.5 8-9v-7z"/><rect x="9" y="11" width="6" height="5" rx="1"/><path d="M10 11V9.5a2 2 0 0 1 4 0V11"/>`),
	}
	IconNewWindow = IconSpec{
		SFName:   "macwindow.badge.plus",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<rect width="18" height="16" x="3" y="4" rx="2.5"/><path d="M3 9h18"/><path d="M15 12.5v5"/><path d="M12.5 15h5"/>`),
	}
	IconOpenExternal = IconSpec{
		SFName:   "arrow.up.right.square",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="M15 3h6v6"/><path d="M10 14 21 3"/><path d="M18 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h6"/>`),
	}
	IconPalette = IconSpec{
		SFName:   "paintpalette",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<circle cx="13.5" cy="6.5" r=".75"/><circle cx="17.5" cy="10.5" r=".75"/><circle cx="8.5" cy="7.5" r=".75"/><circle cx="6.5" cy="12.5" r=".75"/><path d="M12 2C6.5 2 2 6.5 2 12s4.5 10 10 10c.926 0 1.648-.746 1.648-1.688 0-.437-.18-.835-.437-1.125-.29-.289-.438-.652-.438-1.125a1.64 1.64 0 0 1 1.668-1.668h1.996c3.051 0 5.555-2.503 5.555-5.554C21.965 6.012 17.461 2 12 2z"/>`),
	}
	IconKeyboard = IconSpec{
		SFName:   "keyboard",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<rect width="20" height="14" x="2" y="5" rx="2.5"/><path d="M6 9h.01"/><path d="M10 9h.01"/><path d="M14 9h.01"/><path d="M18 9h.01"/><path d="M7 15h10"/>`),
	}
	IconGlobe = IconSpec{
		SFName:   "globe",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<circle cx="12" cy="12" r="9.5"/><path d="M12 2.5a14.5 14.5 0 0 0 0 19 14.5 14.5 0 0 0 0-19"/><path d="M2.5 12h19"/>`),
	}
	IconInfo = IconSpec{
		SFName:   "info.circle",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<circle cx="12" cy="12" r="9.5"/><path d="M12 16v-4"/><path d="M12 8h.01"/>`),
	}
	IconDownload = IconSpec{
		SFName:   "arrow.down.circle",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<circle cx="12" cy="12" r="9.5"/><path d="M12 8v8"/><path d="m8 12 4 4 4-4"/>`),
	}
	IconCopy = IconSpec{
		SFName:   "doc.on.doc",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<rect width="14" height="14" x="8" y="8" rx="2"/><path d="M4 16c-1.1 0-2-.9-2-2V4c0-1.1.9-2 2-2h10c1.1 0 2 .9 2 2"/>`),
	}
	IconCheck = IconSpec{
		SFName:   "checkmark",
		Weight:   sfsymbols.Medium,
		Fallback: svg24(`<path d="M20 6 9 17l-5-5"/>`),
	}
	IconSplit = IconSpec{
		SFName:   "rectangle.split.2x1",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<rect width="18" height="18" x="3" y="3" rx="2.5"/><path d="M12 3v18"/>`),
	}
	IconDiff = IconSpec{
		SFName:   "plus.forwardslash.minus",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="M12 3v14"/><path d="M5 10h14"/><path d="M5 21h14"/>`),
	}
	IconRefresh = IconSpec{
		SFName:   "arrow.triangle.2.circlepath",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="M3 12a9 9 0 0 1 9-9 9.75 9.75 0 0 1 6.74 2.74L21 8"/><path d="M21 3v5h-5"/><path d="M21 12a9 9 0 0 1-9 9 9.75 9.75 0 0 1-6.74-2.74L3 16"/><path d="M8 16H3v5"/>`),
	}
	IconHistory = IconSpec{
		SFName:   "clock.arrow.circlepath",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="M3 12a9 9 0 1 0 9-9 9.75 9.75 0 0 0-6.74 2.74L3 8"/><path d="M3 3v5h5"/><path d="M12 7v5l4 2"/>`),
	}
	IconMap = IconSpec{
		SFName:   "map",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<rect width="18" height="18" x="3" y="3" rx="2.5"/><path d="M15 3v18"/><path d="M6.5 8h5.5"/><path d="M6.5 12h4"/><path d="M6.5 16h5.5"/><path d="M17.5 8h1"/><path d="M17.5 11.5h1"/><path d="M17.5 15h1"/>`),
	}
	IconPhoto = IconSpec{
		SFName:   "photo",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<rect width="18" height="18" x="3" y="3" rx="2.5"/><circle cx="9" cy="9" r="1.8"/><path d="m21 15-4.5-4.5a2 2 0 0 0-2.83 0L6 18.2"/>`),
	}
	IconStar = IconSpec{
		SFName:   "star",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<polygon points="12 2.5 15.09 8.76 22 9.77 17 14.64 18.18 21.52 12 18.27 5.82 21.52 7 14.64 2 9.77 8.91 8.76 12 2.5"/>`),
	}
	IconStarFill = IconSpec{
		SFName:   "star.fill",
		Weight:   sfsymbols.Regular,
		Fallback: svg24Fill(`<polygon points="12 2 15.09 8.26 22 9.27 17 14.14 18.18 21.02 12 17.77 5.82 21.02 7 14.14 2 9.27 8.91 8.26 12 2"/>`),
	}
	IconPR = IconSpec{
		SFName:   "arrow.triangle.pull",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<circle cx="6" cy="6" r="2.5"/><circle cx="18" cy="18" r="2.5"/><circle cx="6" cy="18" r="2.5"/><path d="M6 8.5v7"/><path d="M13 6h2a3 3 0 0 1 3 3v6.5"/><path d="M15.5 3.5 13 6l2.5 2.5"/>`),
	}
	IconPRMerge = IconSpec{
		SFName:   "arrow.triangle.merge",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<circle cx="6" cy="6" r="2.5"/><circle cx="18" cy="18" r="2.5"/><circle cx="6" cy="18" r="2.5"/><path d="M6 8.5v7"/><path d="M8.5 6.5c4 1 6.5 4.5 9.5 9"/>`),
	}
	IconComment = IconSpec{
		SFName:   "bubble.left",
		Weight:   sfsymbols.Regular,
		Fallback: svg24(`<path d="M21 11.5a8.38 8.38 0 0 1-.9 3.8 8.5 8.5 0 0 1-7.6 4.7 8.38 8.38 0 0 1-3.8-.9L3 21l1.9-5.7a8.38 8.38 0 0 1-.9-3.8 8.5 8.5 0 0 1 4.7-7.6 8.38 8.38 0 0 1 3.8-.9h.5a8.48 8.48 0 0 1 8 8v.5z"/>`),
	}
)

// DrawIcon draws ic via MyGo's pixel-snapped vector SVG glyph renderer (`ui.Icon`),
// rasterizing directly at 1:1 physical Retina pixels with zero bilinear upscaling blur.
func DrawIcon(c *ui.Context, ic IconSpec, size float32, color ui.Color) {
	if ic.Fallback == nil {
		return
	}
	px := float32(math.Round(float64(size)))
	if px < 9 {
		px = 9
	}
	ui.Icon(c, ic.Fallback).FontSize(px).TextColor(color).Shrink(0)
}

// drawLangBadge renders a Winc-style crisp borderless colored monogram icon
// (e.g. GO in cyan, JA in coral-orange, TS in cobalt, PY in blue, RS in rust)
// directly on the row surface with zero boxy background tile so file trees and
// tabs stay airy, calm, and immediately scannable on both Light and Dark themes.
func drawLangBadge(c *ui.Context, label string, darkCol, lightCol ui.Color, p Palette) {
	col := darkCol
	if !p.Dark {
		col = lightCol
	}
	fontSize := float32(8.6)
	if len(label) == 1 {
		fontSize = 10.5
	}
	ui.Row(c).Width(17).Height(15).Shrink(0).Center().Children(func() {
		ui.Text(c, label).FontSize(fontSize).Bold().TextColor(col).SingleLine()
	})
}

// DrawFileIcon renders a distinct, high-clarity Winc-style borderless file icon
// across Go, Java, TypeScript, JavaScript, Python, Rust, Kotlin, C/C++, Swift,
// Zig, Protobuf, SQL, Web, Config, Build manifests, Shell, Markdown, and Media.
func DrawFileIcon(c *ui.Context, name string, p Palette) {
	lower := strings.ToLower(name)
	switch {
	// Go
	case strings.HasSuffix(lower, "_test.go"):
		drawLangBadge(c, "GT", ui.Hex("#58DBA8"), ui.Hex("#0F7A54"), p)
	case strings.HasSuffix(lower, ".go"):
		drawLangBadge(c, "GO", ui.Hex("#4AD4F2"), ui.Hex("#00799A"), p)
	case lower == "go.mod" || lower == "go.sum" || lower == "go.work":
		DrawIcon(c, IconCube, 14, pickThemeColor(p, "#4AD4F2", "#00799A"))

	// Java & JVM (Maven / Gradle / Kotlin / Scala)
	case strings.HasSuffix(lower, "test.java") || strings.HasSuffix(lower, "tests.java"):
		drawLangBadge(c, "JT", ui.Hex("#5FD19F"), ui.Hex("#127A56"), p)
	case strings.HasSuffix(lower, ".java"):
		drawLangBadge(c, "JA", ui.Hex("#F58359"), ui.Hex("#C5431A"), p)
	case lower == "pom.xml":
		drawLangBadge(c, "MV", ui.Hex("#D48CF0"), ui.Hex("#8635A6"), p)
	case strings.HasPrefix(lower, "build.gradle") || strings.HasPrefix(lower, "settings.gradle") || strings.HasSuffix(lower, ".gradle"):
		drawLangBadge(c, "GR", ui.Hex("#50D1BD"), ui.Hex("#0F7B6C"), p)
	case strings.HasSuffix(lower, ".kt") || strings.HasSuffix(lower, ".kts"):
		drawLangBadge(c, "KT", ui.Hex("#B88FFF"), ui.Hex("#693B9E"), p)
	case strings.HasSuffix(lower, ".scala"):
		drawLangBadge(c, "SC", ui.Hex("#F06C6C"), ui.Hex("#BF2D2D"), p)

	// TypeScript, JavaScript & Web Frameworks
	case strings.HasSuffix(lower, ".tsx"):
		drawLangBadge(c, "TX", ui.Hex("#5BD7EC"), ui.Hex("#097B9E"), p)
	case strings.HasSuffix(lower, ".ts") || strings.HasSuffix(lower, ".mts") || strings.HasSuffix(lower, ".cts"):
		drawLangBadge(c, "TS", ui.Hex("#6AAEFF"), ui.Hex("#1E60B5"), p)
	case strings.HasSuffix(lower, ".jsx"):
		drawLangBadge(c, "JX", ui.Hex("#6AD4E6"), ui.Hex("#0C7793"), p)
	case strings.HasSuffix(lower, ".js") || strings.HasSuffix(lower, ".mjs") || strings.HasSuffix(lower, ".cjs"):
		drawLangBadge(c, "JS", ui.Hex("#F0CC59"), ui.Hex("#9D6E00"), p)
	case strings.HasSuffix(lower, ".vue"):
		drawLangBadge(c, "VU", ui.Hex("#5AD09A"), ui.Hex("#178054"), p)
	case strings.HasSuffix(lower, ".svelte"):
		drawLangBadge(c, "SV", ui.Hex("#F77E54"), ui.Hex("#C93E14"), p)
	case lower == "package.json" || lower == "tsconfig.json" || lower == "jsconfig.json":
		DrawIcon(c, IconCube, 14, pickThemeColor(p, "#5FBFA0", "#147D5B"))

	// Python
	case strings.HasSuffix(lower, ".py") || strings.HasSuffix(lower, ".pyi"):
		drawLangBadge(c, "PY", ui.Hex("#73ADFF"), ui.Hex("#265EA6"), p)
	case lower == "pyproject.toml" || lower == "requirements.txt" || lower == "setup.py":
		DrawIcon(c, IconCube, 14, pickThemeColor(p, "#73ADFF", "#265EA6"))

	// Rust
	case strings.HasSuffix(lower, ".rs"):
		drawLangBadge(c, "RS", ui.Hex("#EC8A62"), ui.Hex("#B53E0B"), p)
	case lower == "cargo.toml" || lower == "cargo.lock":
		DrawIcon(c, IconCube, 14, pickThemeColor(p, "#EC8A62", "#B53E0B"))

	// C / C++ / Swift / Zig / Lua / Ruby / PHP / Dart
	case strings.HasSuffix(lower, ".cpp") || strings.HasSuffix(lower, ".cc") || strings.HasSuffix(lower, ".cxx") || strings.HasSuffix(lower, ".hpp"):
		drawLangBadge(c, "C+", ui.Hex("#93A3FF"), ui.Hex("#3B4DB2"), p)
	case strings.HasSuffix(lower, ".c") || strings.HasSuffix(lower, ".h"):
		drawLangBadge(c, "C", ui.Hex("#82ACDC"), ui.Hex("#365C8C"), p)
	case strings.HasSuffix(lower, ".swift"):
		drawLangBadge(c, "SW", ui.Hex("#F87F5D"), ui.Hex("#CC3E1C"), p)
	case strings.HasSuffix(lower, ".zig"):
		drawLangBadge(c, "ZG", ui.Hex("#F5AF52"), ui.Hex("#AF6200"), p)
	case strings.HasSuffix(lower, ".lua"):
		drawLangBadge(c, "LU", ui.Hex("#82ABFA"), ui.Hex("#2758BF"), p)
	case strings.HasSuffix(lower, ".rb"):
		drawLangBadge(c, "RB", ui.Hex("#F06E7A"), ui.Hex("#BE2937"), p)
	case strings.HasSuffix(lower, ".php"):
		drawLangBadge(c, "PH", ui.Hex("#9B95F2"), ui.Hex("#4F48AD"), p)
	case strings.HasSuffix(lower, ".dart"):
		drawLangBadge(c, "DT", ui.Hex("#58C6F2"), ui.Hex("#0A72A8"), p)

	// IDL / Data / Web / Infra
	case strings.HasSuffix(lower, ".proto"):
		drawLangBadge(c, "PB", ui.Hex("#C79CF8"), ui.Hex("#753CC2"), p)
	case strings.HasSuffix(lower, ".graphql") || strings.HasSuffix(lower, ".gql"):
		drawLangBadge(c, "GQ", ui.Hex("#ED74B8"), ui.Hex("#B82679"), p)
	case strings.HasSuffix(lower, ".sql"):
		drawLangBadge(c, "SQ", ui.Hex("#5DCEC7"), ui.Hex("#107C75"), p)
	case strings.HasSuffix(lower, ".html") || strings.HasSuffix(lower, ".htm"):
		drawLangBadge(c, "HT", ui.Hex("#F0825F"), ui.Hex("#C24722"), p)
	case strings.HasSuffix(lower, ".css") || strings.HasSuffix(lower, ".scss") || strings.HasSuffix(lower, ".less"):
		drawLangBadge(c, "CS", ui.Hex("#69ADF5"), ui.Hex("#205FB0"), p)
	case strings.HasPrefix(lower, "dockerfile") || strings.HasPrefix(lower, "docker-compose"):
		drawLangBadge(c, "DK", ui.Hex("#56B4F8"), ui.Hex("#185EB2"), p)
	case strings.HasSuffix(lower, ".tf") || strings.HasSuffix(lower, ".tfvars"):
		drawLangBadge(c, "TF", ui.Hex("#A88BF5"), ui.Hex("#613DC2"), p)
	case strings.HasSuffix(lower, ".xml"):
		drawLangBadge(c, "XM", ui.Hex("#E7A860"), ui.Hex("#A25F13"), p)
	case strings.HasSuffix(lower, ".json") || strings.HasSuffix(lower, ".jsonc"):
		DrawIcon(c, IconBraces, 14, p.Warning)
	case strings.HasSuffix(lower, ".jsonl") || strings.HasSuffix(lower, ".ndjson"):
		drawLangBadge(c, "JL", ui.Hex("#F0BE52"), ui.Hex("#A56700"), p)
	case strings.HasSuffix(lower, ".xlsx") || strings.HasSuffix(lower, ".xlsm") || strings.HasSuffix(lower, ".xls"):
		drawLangBadge(c, "XL", ui.Hex("#4ADE80"), ui.Hex("#15803D"), p)
	case strings.HasSuffix(lower, ".csv") || strings.HasSuffix(lower, ".tsv"):
		drawLangBadge(c, "TB", ui.Hex("#2DD4BF"), ui.Hex("#0F766E"), p)
	case strings.HasSuffix(lower, ".docx") || strings.HasSuffix(lower, ".doc"):
		drawLangBadge(c, "WD", ui.Hex("#60A5FA"), ui.Hex("#1D4ED8"), p)
	case strings.HasSuffix(lower, ".pdf"):
		drawLangBadge(c, "PD", ui.Hex("#F87171"), ui.Hex("#B91C1C"), p)
	case strings.HasSuffix(lower, ".yaml") || strings.HasSuffix(lower, ".yml") || strings.HasSuffix(lower, ".toml") || strings.HasSuffix(lower, ".env") || strings.HasSuffix(lower, ".properties") || strings.HasSuffix(lower, ".ini") || lower == ".gitignore" || lower == ".gitattributes":
		DrawIcon(c, IconSliders, 14, p.Error.Alpha(0.85))
	case strings.HasSuffix(lower, ".sh") || strings.HasSuffix(lower, ".zsh") || strings.HasSuffix(lower, ".bash") || lower == "makefile" || lower == "gnumakefile":
		DrawIcon(c, IconTerm, 14, p.GitAdd)
	case strings.HasSuffix(lower, ".md") || strings.HasSuffix(lower, ".mdx") || strings.HasSuffix(lower, ".markdown"):
		col := pickThemeColor(p, "#63A4F5", "#2B6CB0")
		ui.Row(c).Width(17).Height(15).Shrink(0).Center().Children(func() {
			ui.Text(c, "#").FontSize(12.5).Bold().TextColor(col).SingleLine()
		})
	case strings.HasSuffix(lower, ".png") || strings.HasSuffix(lower, ".jpg") || strings.HasSuffix(lower, ".jpeg") || strings.HasSuffix(lower, ".gif") || strings.HasSuffix(lower, ".webp") || strings.HasSuffix(lower, ".svg") || strings.HasSuffix(lower, ".ico"):
		DrawIcon(c, IconImage, 14, p.AIViolet)
	default:
		DrawIcon(c, IconFile, 14, p.TextMuted)
	}
}

func pickThemeColor(p Palette, darkHex, lightHex string) ui.Color {
	if p.Dark {
		return ui.Hex(darkHex)
	}
	return ui.Hex(lightHex)
}

func svg24(body string) *ui.SVG {
	return ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.85" stroke-linecap="round" stroke-linejoin="round">` + body + `</svg>`))
}

func svg24Fill(body string) *ui.SVG {
	return ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="currentColor" stroke="none">` + body + `</svg>`))
}
