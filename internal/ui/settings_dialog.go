package ui

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/config"
	"gode/internal/engine"
	"gode/internal/keymap"
	"gode/internal/lsp"
	"gode/internal/pr"
	"gode/internal/secrets"
	"gode/internal/theme"
)

type settingsNavItem struct {
	id       string
	zhLabel  string
	enLabel  string
	icon     theme.IconSpec
	keywords string
}

var settingsNavItems = []settingsNavItem{
	{id: "general", zhLabel: "通用", enLabel: "General", icon: theme.IconSliders, keywords: "general language locale startup autosave save hot exit"},
	{id: "appearance", zhLabel: "外观", enLabel: "Appearance", icon: theme.IconPalette, keywords: "appearance theme light dark vscode custom layout"},
	{id: "editor", zhLabel: "编辑器", enLabel: "Editor", icon: theme.IconCode, keywords: "editor font size thicken ligatures minimap sticky wrap cursor tab blame inlay error lens codelens"},
	{id: "formatting", zhLabel: "格式化", enLabel: "Formatting", icon: theme.IconSymbol, keywords: "format formatting formatter autosave auto save fmt gofmt goimports gofumpt gopls prettier biome ruff black rustfmt java imports"},
	{id: "lsp", zhLabel: "语言服务器", enLabel: "LSP Servers", icon: theme.IconCube, keywords: "lsp gopls vtsls pyright rust jdtls language server memory rss gomemlimit scope exclude staticcheck composite literal inlay goproxy goprivate goroot maven java_home toolchain deps build 内存 聚焦 休眠 排除 静态分析 字面量 工具链 依赖 构建 仓库"},
	{id: "git", zhLabel: "Git", enLabel: "Git", icon: theme.IconGit, keywords: "git diff split unified blame whitespace pull merge rebase strategy sync fetch pr pull request github ghe token auth 认证 凭据"},
	{id: "terminal", zhLabel: "终端", enLabel: "Terminal", icon: theme.IconTerm, keywords: "terminal shell zsh bash fish venv prompt cursor blink weight debug"},
	{id: "keymap", zhLabel: "快捷键", enLabel: "Keymap", icon: theme.IconKeyboard, keywords: "keymap shortcut idea goland vscode winc xml"},
	{id: "modules", zhLabel: "模块", enLabel: "Modules", icon: theme.IconPanel, keywords: "modules git terminal lsp debug dap mcp enable disable"},
	{id: "mcp", zhLabel: "AI 与 MCP", enLabel: "AI & MCP", icon: theme.IconAI, keywords: "ai mcp agent claude cli openai ollama deepseek gemini keychain preset passenger permission ask auto deny follow"},
	{id: "plugins", zhLabel: "插件市场", enLabel: "Plugins", icon: theme.IconCube, keywords: "plugins marketplace atlassian jira confluence extension registry 市场 插件"},
	{id: "about", zhLabel: "关于 Gode", enLabel: "About", icon: theme.IconInfo, keywords: "about version update changelog github"},
}

func normalizeSettingsPage(page string) string {
	switch strings.ToLower(strings.TrimSpace(page)) {
	case "":
		return "general"
	case "golsp":
		return "lsp"
	case "debug":
		return "terminal"
	default:
		return page
	}
}

func (a *App) openSettings(page string) {
	a.ai.projectRulesRoot = ""
	if page != "" {
		a.settingsPage = normalizeSettingsPage(page)
	}
	if a.settingsPage == "" {
		a.settingsPage = "general"
	} else {
		a.settingsPage = normalizeSettingsPage(a.settingsPage)
	}
	a.settingsOpen = true
	a.editingActionID = ""
	a.lspExcludeSynced = false
	if a.settingsPage == "mcp" {
		a.extMCP.focusedServerName = ""
		a.extMCP.focusedConfigPath = ""
		a.extMCP.focusedScope = ""
		a.refreshExternalMCPDiscoveryAsync()
	}
}

func (a *App) persistSettings() {
	a.cfg.AutoSave = a.cfg.EffectiveAutoSaveMode() != "off"
	a.bindings = keymap.Resolve(a.cfg.KeymapPreset, a.cfg.KeymapOverrides)
	a.editorBindingsGen++
	if a.eng != nil {
		a.eng.SetMCPPolicy(a.cfg.MCPMode, a.eng.MCPSessionAllowed())
		a.reconfigureLSPs()
		a.applyFormatterConfig(a.eng)
		a.syncDepsToolchainEnv()
	}
	// Sync a changed MCP permission policy across all open workspace windows.
	// Saving anything else must not push it: a window that could not read the
	// settings holds the default, which may allow more than the user chose.
	if mode := a.cfg.MCPMode; a.cfgBase["mcp_mode"] != any(mode) {
		for _, other := range snapshotWindowApps() {
			if other == nil || other == a {
				continue
			}
			target := other
			target.postUI(func() {
				target.cfg.MCPMode = mode
				target.alreadySaved("mcp_mode")
				if target.eng != nil {
					target.eng.SetMCPPolicy(mode, target.eng.MCPSessionAllowed())
				}
			})
		}
	}
	a.syncPluginConfigSnapshot()
	_ = a.saveSettings()
}

// saveSettings writes the preferences changed in this window and keeps what
// other windows saved. An App without a settings path, which only tests
// create, has nowhere to save: an empty path would mean the user's real file.
func (a *App) saveSettings() error {
	if a.cfgPath == "" {
		return nil
	}
	base, err := config.SaveChanges(a.cfgPath, a.cfgBase, a.cfg)
	if err != nil {
		return err
	}
	a.cfgBase = base
	return nil
}

// saveEvenIfSame makes the next save write the value at this JSON path, or
// remove it if the window has none. Call it for a value the user just set or
// cleared: the file may hold a different one from another window.
func (a *App) saveEvenIfSame(path ...string) {
	a.cfgBase = a.cfgBase.MarkEdited(path...)
}

// alreadySaved keeps the value at this JSON path from being saved as this
// window's own edit. Call it after taking over a value another window saved.
func (a *App) alreadySaved(path ...string) {
	a.cfgBase = a.cfgBase.MarkSaved(a.cfg, path...)
}

func (a *App) setGenerateFollowUps(enabled bool) {
	a.cfg.AI.GenerateFollowUps = enabled
	a.persistSettings()
	a.syncAIBackends()
	for _, other := range snapshotWindowApps() {
		if other != nil && other != a && other.cfgPath == a.cfgPath {
			other.postUI(func() {
				other.cfg.AI.GenerateFollowUps = enabled
				other.alreadySaved("ai", "generate_follow_ups")
				other.syncAIBackends()
			})
		}
	}
}

func (a *App) settingsModal(c *ui.Context, p theme.Palette) {
	if !a.settingsOpen {
		return
	}
	a.settingsPage = normalizeSettingsPage(a.settingsPage)
	wasOpen := a.settingsOpen

	wincDialog(c, p, &a.settingsOpen, 840, 580, true, func() {
		ui.Row(c).Fill().Children(func() {
			// Left Translucent Glass Navigation Sidebar (176px)
			sidebarBg := p.FrameBg.Alpha(0.46)
			if !p.Dark {
				sidebarBg = p.GroupBg.Alpha(0.68)
			}
			ui.Column(c).Width(176).Shrink(0).FillHeight().Padding(12, 8).Gap(2).Background(sidebarBg).
				BorderWidth(0, 1, 0, 0).BorderColor(p.Border).Children(func() {
				// Top Search Settings field (matching Winc)
				ui.Box(c).FillWidth().Padding(0, 2, 8, 2).Children(func() {
					ui.SearchField(c.Key("set-search"), &a.settingsFilter).FillWidth().
						Placeholder(a.tr("搜索设置", "Search settings"))
				})

				q := strings.ToLower(strings.TrimSpace(a.settingsFilter))
				for _, item := range settingsNavItems {
					active := a.settingsPage == item.id
					lbl := a.tr(item.zhLabel, item.enLabel)
					if q != "" && !active && a.settingsPage != "keymap" &&
						!strings.Contains(strings.ToLower(item.zhLabel), q) &&
						!strings.Contains(strings.ToLower(item.enLabel), q) &&
						!strings.Contains(item.keywords, q) {
						continue
					}
					row := ui.Row(c.Key("setnav:"+item.id)).Height(30).Padding(0, 10).Gap(8).
						AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
						Transition(theme.HoverTransition())
					if active {
						if p.Dark {
							row.Background(p.CurrentFile)
						} else {
							row.Background(p.Selected.Alpha(0.65))
						}
					} else if row.Hovered() {
						row.Background(p.Hover)
					}
					row.Children(func() {
						icCol := p.TextMuted
						if active {
							icCol = p.Text
						}
						theme.DrawIcon(c, item.icon, 13, icCol)
						txt := ui.Text(c, lbl).FontSize(12).Grow(1).SingleLine().Ellipsis("…")
						if active {
							txt.Bold().TextColor(p.Text)
						} else {
							txt.TextColor(p.TextMuted)
						}
						if item.id == "about" && (a.updateResult.HasUpdate || a.updateNeedsRelaunch) {
							ui.Box(c).Width(7).Height(7).Radius(3.5).Background(p.Accent)
						}
						if item.id == "plugins" && a.pluginUpdateCount() > 0 {
							ui.Box(c).Width(7).Height(7).Radius(3.5).Background(p.Accent)
						}
					})
					if row.Clicked() {
						a.settingsPage = item.id
						a.editingActionID = ""
						if item.id == "mcp" {
							a.extMCP.focusedServerName = ""
							a.extMCP.focusedConfigPath = ""
							a.extMCP.focusedScope = ""
							a.refreshExternalMCPDiscoveryAsync()
						}
					}
				}
				ui.Box(c).Grow(1)
				ui.Text(c, a.tr("配置已实时保存至", "Saved automatically to")).FontSize(9.5).TextColor(p.TextDim).Padding(0, 8)
				ui.Text(c, "~/.config/gode/settings.json").FontSize(9.5).TextColor(p.TextMuted).Padding(0, 8).SingleLine().Ellipsis("…")
			})

			// Right Settings Content Column
			ui.Column(c).Grow(1).MinWidth(0).FillHeight().Children(func() {
				// Header Breadcrumb: 设置 › 外观
				pageTitle := a.tr("通用", "General")
				for _, it := range settingsNavItems {
					if it.id == a.settingsPage {
						pageTitle = a.tr(it.zhLabel, it.enLabel)
						break
					}
				}
				ui.Row(c).Height(44).Padding(0, 18).Gap(6).AlignItems(ui.Center).
					BorderWidth(0, 0, 1, 0).BorderColor(p.Border.Alpha(0.75)).Children(func() {
					ui.Text(c, a.tr("设置", "Settings")).FontSize(13).TextColor(p.TextMuted)
					ui.Text(c, "›").FontSize(13).TextColor(p.TextDim)
					ui.Text(c, pageTitle).FontSize(13.5).Bold().TextColor(p.Text).Grow(1)
					if wincIconBtn(c, p, "set-close", theme.IconClose, 24, false, false, a.tr("关闭 (Esc)", "Close (Esc)")) {
						a.settingsOpen = false
					}
				})

				// Scrollable page body
				ui.Scroll(c).Grow(1).FillWidth().Children(func() {
					ui.Column(c).Padding(16, 20, 22, 20).Gap(16).FillWidth().Children(func() {
						switch a.settingsPage {
						case "general":
							a.settingsGeneralPage(c, p)
						case "appearance":
							a.settingsAppearancePage(c, p)
						case "editor":
							a.settingsEditorPage(c, p)
						case "formatting":
							a.settingsFormattingPage(c, p)
						case "terminal":
							a.settingsTerminalPage(c, p)
						case "lsp":
							a.settingsGoLSPPage(c, p)
						case "git":
							a.settingsGitPage(c, p)
						case "keymap":
							a.settingsKeymapPage(c, p)
						case "modules":
							a.settingsModulesPage(c, p)
						case "mcp":
							a.settingsMCPPage(c, p)
						case "plugins":
							a.settingsPluginsPage(c, p)
						case "about":
							a.settingsAboutPage(c, p)
						}
					})
				})
			})
		})
	})
	if wasOpen && !a.settingsOpen {
		a.flushPendingToolchainApply()
	}
}

func settingsCard(c *ui.Context, p theme.Palette, title string, body func()) {
	ui.Column(c).Gap(6).FillWidth().Children(func() {
		if title != "" {
			ui.Text(c, title).FontSize(11).Bold().TextColor(p.TextMuted).Padding(0, 2)
		}
		cardBg := p.CardBg.Alpha(0.78)
		if !p.Dark {
			cardBg = p.CardBg.Alpha(0.92)
		}
		ui.Column(c).FillWidth().Background(cardBg).Radius(theme.RadiusBar).
			BorderWidth(1).BorderColor(p.Border).Children(body)
	})
}

func (a *App) applyLSPConfigChange() {
	a.persistSettings()
	for _, t := range a.tabs {
		if t != nil {
			t.lspInlaysVer = 0
		}
	}
	if a.eng != nil {
		a.eng.RestartLSP("go")
	}
}

func (a *App) settingsSwitchRow(c *ui.Context, p theme.Palette, key, title, desc string, val *bool, last bool) {
	a.settingsSwitchRowOnChange(c, p, key, title, desc, val, last, nil)
}

func (a *App) settingsSwitchRowOnChange(c *ui.Context, p theme.Palette, key, title, desc string, val *bool, last bool, onChange func()) {
	bw := float32(1)
	if last {
		bw = 0
	}
	prev := *val
	triggered := false
	fire := func() {
		if triggered {
			return
		}
		triggered = true
		if onChange != nil {
			onChange()
		} else {
			a.persistSettings()
		}
	}
	row := ui.Row(c.Key("swrow:"+key)).Padding(10, 14).Gap(12).AlignItems(ui.Center).
		BorderWidth(0, 0, bw, 0).BorderColor(p.Border).Cursor(ui.CursorPointer)
	row.Children(func() {
		ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
			ui.Text(c, title).FontSize(12.5).TextColor(p.Text)
			if desc != "" {
				ui.Text(c, desc).FontSize(11).TextColor(p.TextMuted)
			}
		})
		sw := ui.Switch(c.Key("sw:"+key), val).Label(title)
		sw.OnClick(fire)
	})
	if row.Clicked() {
		*val = !*val
		fire()
	}
	if *val != prev {
		fire()
	}
}

func (a *App) settingsSegRow(c *ui.Context, p theme.Palette, key, title, desc, current string, opts []wincSegOption, last bool, onChange func(string)) {
	bw := float32(1)
	if last {
		bw = 0
	}
	ui.Row(c.Key("segrow:"+key)).Padding(10, 14).Gap(12).AlignItems(ui.Center).
		BorderWidth(0, 0, bw, 0).BorderColor(p.Border).Children(func() {
		ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
			ui.Text(c, title).FontSize(12.5).TextColor(p.Text)
			if desc != "" {
				ui.Text(c, desc).FontSize(11).TextColor(p.TextMuted)
			}
		})
		wincSegControl(c, p, "seg:"+key, current, opts, onChange)
	})
}

func (a *App) settingsGeneralPage(c *ui.Context, p theme.Palette) {
	settingsCard(c, p, a.tr("语言与界面", "Language"), func() {
		curLocale := a.cfg.Locale
		if curLocale != "en" {
			curLocale = "zh-Hans"
		}
		a.settingsSegRow(c, p, "gen-locale",
			a.tr("界面语言", "Interface Language"),
			a.tr("实时切换中英文界面并持久化", "Switch UI language live and persist"),
			curLocale,
			[]wincSegOption{
				{Value: "zh-Hans", Label: "简体中文"},
				{Value: "en", Label: "English"},
			},
			true,
			func(v string) {
				a.cfg.Locale = v
				SetUILocale(v)
				a.persistSettings()
				a.notifyToast(a.tr("界面语言已切换", "Language Updated"), a.tr("已切换为简体中文", "Switched to English"), "info")
			},
		)
	})

	settingsCard(c, p, a.tr("启动、保存与会话", "Startup, Save & Session"), func() {
		a.settingsSwitchRow(c, p, "gen-restore",
			a.tr("恢复上次打开的工作区与窗口", "Restore Last Workspaces & Windows"),
			a.tr("启动 Gode 时自动重新打开上次退出前的所有项目窗口与标签页", "Automatically reopen all project windows and tabs from the previous session on launch"),
			&a.cfg.RestoreLastWorkspace, false)
		a.settingsSwitchRow(c, p, "gen-bounds",
			a.tr("记住窗口位置和大小", "Remember Window Bounds"),
			a.tr("下次启动时恢复上次退出前的窗口尺寸与屏幕坐标", "Restore window geometry across launches"),
			&a.cfg.RememberWindowBounds, false)
		a.settingsSegRow(c, p, "gen-autosave-mode",
			a.tr("自动保存", "Auto-Save"),
			a.tr("支持停顿延迟保存或切换标签/失焦自动保存（可在「格式化」页配置延迟与 fmt）", "Save automatically after delay or on tab/window focus change"),
			a.cfg.EffectiveAutoSaveMode(),
			[]wincSegOption{
				{Value: "off", Label: a.tr("关闭", "Off")},
				{Value: "afterDelay", Label: a.tr("延迟保存", "After Delay")},
				{Value: "onFocusChange", Label: a.tr("切页/失焦", "On Focus Change")},
			},
			false,
			func(v string) {
				a.cfg.AutoSaveMode = v
				a.cfg.AutoSave = v != "off"
				a.persistSettings()
			},
		)
		a.settingsSwitchRow(c, p, "gen-hotexit",
			a.tr("热退出 · 保留未保存缓冲区", "Hot Exit · Preserve Unsaved Buffers"),
			a.tr("退出或重启时无损保存未落盘修改，下次启动自动还原编辑状态", "Keep unsaved buffer edits across restarts without prompting"),
			&a.cfg.HotExit, true)
	})

	settingsCard(c, p, a.tr("工作区与快捷入口", "Workspace & Quick Access"), func() {
		ui.Row(c).Padding(10, 14).Gap(12).AlignItems(ui.Center).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, a.tr("当前项目根目录", "Active Workspace Root")).FontSize(12.5).TextColor(p.Text)
				ui.Text(c, a.eng.RootDir()).FontSize(11).TextColor(p.TextMuted).SingleLine().Ellipsis("…")
			})
			if wincPillBtn(c, p, "gen-refresh", a.tr("刷新索引", "Refresh Index"), false) {
				a.refreshFiles()
				a.refreshGit()
				a.statusMsg = a.tr("已刷新工作区文件索引", "Workspace file index refreshed")
			}
		})

		kmSummary := keymap.PresetName(a.cfg.KeymapPreset)
		if a.cfg.KeymapImportSrc != "" {
			kmSummary += " · " + filepath.Base(a.cfg.KeymapImportSrc)
		}
		ui.Row(c).Padding(10, 14).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, a.tr("快捷配置与软件更新", "Quick Preferences & Updates")).FontSize(12.5).TextColor(p.Text)
				ui.Textf(c, a.tr("当前快捷键：%s · 主题模式：%s", "Keymap: %s · Theme mode: %s"), kmSummary, a.cfg.ThemeMode).
					FontSize(11).TextColor(p.TextMuted).SingleLine().Ellipsis("…")
			})
			if wincPillBtn(c, p, "gen-go-theme", a.tr("外观主题", "Themes"), false) {
				a.settingsPage = "appearance"
			}
			if wincPillBtn(c, p, "gen-go-keymap", a.tr("快捷键", "Keymap"), false) {
				a.settingsPage = "keymap"
			}
			if wincPillBtn(c, p, "gen-go-about", a.tr("检查更新", "Updates"), true) {
				a.settingsPage = "about"
				a.checkForUpdatesAsync(true)
			}
		})
	})
}

func (a *App) settingsAppearancePage(c *ui.Context, p theme.Palette) {
	// 1. Theme Mode Selector Card (matching Winc's exact top bar)
	settingsCard(c, p, a.tr("主题", "Theme"), func() {
		ui.Row(c).Padding(10, 14).Gap(10).AlignItems(ui.Center).Children(func() {
			ui.Text(c, a.tr("模式", "Mode")).FontSize(12.5).TextColor(p.Text)
			if a.cfg.ThemeMode != "system" || a.cfg.LightTheme != string(theme.Light) || a.cfg.DarkTheme != string(theme.Dark) {
				resetLink := ui.Row(c.Key("theme-reset-def")).Height(20).Padding(0, 6).Center().Radius(4).Cursor(ui.CursorPointer)
				if resetLink.Hovered() {
					resetLink.Background(p.Hover)
				}
				resetLink.Children(func() {
					ui.Text(c, a.tr("恢复默认", "Reset")).FontSize(11).TextColor(p.TextDim)
				})
				if resetLink.Clicked() {
					a.resetThemes()
					a.themeImportErr = ""
					a.themeImportNote = a.tr("已恢复默认配色方案", "Reset to default themes")
				}
			}
			ui.Box(c).Grow(1)
			mode := a.cfg.ThemeMode
			if mode == "" {
				mode = "system"
			}
			wincSegControl(c, p, "theme-mode-seg", mode, []wincSegOption{
				{Value: "system", Label: a.tr("跟随系统", "System")},
				{Value: "light", Label: a.tr("浅色", "Light")},
				{Value: "dark", Label: a.tr("深色", "Dark")},
			}, func(v string) {
				a.setThemeMode(v)
			})
		})
	})

	// Import VS Code Theme accent link row (exact Winc placement above Light Themes!)
	ui.Column(c).Gap(6).FillWidth().Children(func() {
		ui.Row(c).Gap(12).AlignItems(ui.Center).Children(func() {
			impBtn := ui.Row(c.Key("theme-import-vscode")).Height(24).Padding(0, 6).Gap(4).
				AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
				Tooltip(a.tr("从本地选择任意 VS Code 配色主题 JSON / JSONC 文件导入", "Import a VS Code color theme JSON/JSONC file"))
			if impBtn.Hovered() {
				impBtn.Background(p.Accent.Alpha(0.12))
			}
			impBtn.Children(func() {
				ui.Text(c, a.tr("+ 导入 VS Code 配色主题…", "+ Import VS Code Theme…")).
					FontSize(12).Bold().TextColor(p.Accent)
			})
			if impBtn.Clicked() {
				a.pickAndImportVSCodeTheme()
			}

			reloadBtn := ui.Row(c.Key("theme-reload-custom")).Height(24).Padding(0, 6).Gap(4).
				AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
				Tooltip(a.tr("重新扫描 ~/.config/gode/themes/*.json", "Rescan ~/.config/gode/themes/*.json"))
			if reloadBtn.Hovered() {
				reloadBtn.Background(p.Hover)
			}
			reloadBtn.Children(func() {
				theme.DrawIcon(c, theme.IconRefresh, 11.5, p.TextMuted)
				ui.Text(c, a.tr("刷新自定义主题", "Reload Custom")).FontSize(11).TextColor(p.TextMuted)
			})
			if reloadBtn.Clicked() {
				loaded := theme.ReloadCustomThemes()
				a.themeImportErr = ""
				a.themeImportNote = fmt.Sprintf(a.tr("已刷新自定义主题（共 %d 个）", "Reloaded %d custom themes"), len(loaded))
			}
		})

		if a.themeImportNote != "" {
			ui.Text(c, "✓ "+a.themeImportNote).FontSize(11).TextColor(p.Success).Padding(0, 4)
		}
		if a.themeImportErr != "" {
			ui.Text(c, "⚠ "+a.themeImportErr).FontSize(11).TextColor(p.Error).Padding(0, 4)
		}
	})

	// 2. Light Themes — 4-Column Miniature IDE Window Preview Grid
	settingsCard(c, p, a.tr("浅色主题", "Light Themes"), func() {
		a.renderThemeMiniGrid(c, p, theme.LightThemes(), false)
	})

	// "+ 新建主题" row right between Light Themes and Dark Themes (exact Winc rhythm!)
	ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
		newBtn := ui.Row(c.Key("theme-create-new")).Height(26).Padding(0, 8).Gap(4).
			AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer).
			Tooltip(a.tr("在 ~/.config/gode/themes/ 生成可编辑的主题 JSON 模板并在编辑器中打开", "Create an editable theme JSON template and open it in Gode"))
		if newBtn.Hovered() {
			newBtn.Background(p.Accent.Alpha(0.12))
		}
		newBtn.Children(func() {
			ui.Text(c, a.tr("+ 新建主题", "+ New Theme")).FontSize(12).Bold().TextColor(p.Accent)
		})
		ui.TextInput(c.Key("theme-new-name"), &a.newThemeNameInput).Width(190).
			Placeholder(a.tr("新主题名称（留空自动命名）", "Theme name (optional)"))
		if newBtn.Clicked() {
			a.createAndEditCustomTheme(p.Dark)
		}
	})

	// 3. Dark Themes — 4-Column Miniature IDE Window Preview Grid
	settingsCard(c, p, a.tr("深色主题", "Dark Themes"), func() {
		a.renderThemeMiniGrid(c, p, theme.DarkThemes(), true)
	})

	// 4. Layout preferences
	settingsCard(c, p, a.tr("界面布局", "Interface Layout"), func() {
		a.settingsSwitchRow(c, p, "app-dock-r",
			a.tr("底部面板停靠到右侧", "Dock Bottom Panel to Right"),
			a.tr("在宽屏显示器上将调试/终端/测试面板移至右侧浮岛", "Move bottom panel island to the right side on wide displays"),
			&a.cfg.PanelDockRight, false)
		a.settingsSwitchRow(c, p, "app-codelens",
			a.tr("Go 测试函数行间 ▶ Run / Debug 按钮", "Go Test CodeLens ▶ Run / Debug"),
			a.tr("在 *_test.go 的每个 Test / Benchmark 函数上方渲染交互式快捷运行块", "Render inline Run / Debug buttons above Go test functions"),
			&a.cfg.TestCodeLens, true)
	})
}

func (a *App) pickAndImportVSCodeTheme() {
	a.themeImportErr = ""
	win := a.windowSnapshot()
	if win == nil {
		return
	}
	go func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent:      win,
			Title:       a.tr("导入 VS Code 配色主题 (.json)", "Import VS Code Color Theme (.json)"),
			ButtonLabel: a.tr("导入", "Import"),
			Filters: []mygo.FileFilter{
				{Name: "Color Theme JSON", Extensions: []string{"json", "jsonc"}},
			},
		})
		if err != nil || len(paths) == 0 || strings.TrimSpace(paths[0]) == "" {
			return
		}
		meta, impErr := theme.ImportVSCodeTheme(paths[0])
		a.postUI(func() {
			if impErr != nil {
				a.themeImportErr = a.tr("导入失败: ", "Import failed: ") + impErr.Error()
				a.themeImportNote = ""
				a.notifyToast(a.tr("主题导入失败", "Theme Import Failed"), impErr.Error(), "error")
				return
			}
			a.selectTheme(theme.ID(meta.ID), meta.Dark)
			a.themeImportErr = ""
			a.themeImportNote = fmt.Sprintf(a.tr("已导入并应用主题「%s」", "Imported & applied theme %q"), meta.Name)
			a.statusMsg = a.themeImportNote
			a.notifyToast(a.tr("已导入配色主题", "Theme Imported"), meta.Name, "success")
		})
	}()
}

func (a *App) createAndEditCustomTheme(dark bool) {
	name := strings.TrimSpace(a.newThemeNameInput)
	meta, filePath, err := theme.CreateCustomThemeTemplate(name, dark)
	if err != nil {
		a.themeImportErr = a.tr("创建主题失败: ", "Create theme failed: ") + err.Error()
		a.themeImportNote = ""
		return
	}
	a.newThemeNameInput = ""
	a.selectTheme(theme.ID(meta.ID), meta.Dark)
	a.themeImportErr = ""
	a.themeImportNote = fmt.Sprintf(a.tr("已创建主题「%s」并打开配置 JSON", "Created theme %q and opened JSON"), meta.Name)
	a.statusMsg = a.themeImportNote
	a.notifyToast(a.tr("已新建自定义主题", "Custom Theme Created"), filepath.Base(filePath), "success")
	a.openFileTab(filePath)
	a.settingsOpen = false
}

func (a *App) renderThemeMiniGrid(c *ui.Context, p theme.Palette, themes []theme.ThemeMeta, dark bool) {
	cols := theme.ThemeGridCols
	if cols < 1 {
		cols = 4
	}
	selectedID := a.cfg.LightTheme
	if dark {
		selectedID = a.cfg.DarkTheme
	}

	ui.Column(c).Padding(14).Gap(12).FillWidth().Children(func() {
		for start := 0; start < len(themes); start += cols {
			end := start + cols
			if end > len(themes) {
				end = len(themes)
			}
			ui.Row(c).Gap(12).FillWidth().Children(func() {
				for _, tm := range themes[start:end] {
					item := tm
					selected := strings.EqualFold(selectedID, item.ID)
					a.renderMiniThemeCard(c, p, item, selected, dark)
				}
				// Pad partial trailing row so all cards maintain exact 4-column width.
				for pad := end - start; pad < cols; pad++ {
					ui.Box(c).Grow(1).MinWidth(0)
				}
			})
		}
	})
}

// renderMiniThemeCard renders a pixel-crisp Winc miniature IDE window preview
// using the theme's real Palette tokens (traffic dots, mini sidebar, mini syntax bars).
func (a *App) renderMiniThemeCard(c *ui.Context, p theme.Palette, tm theme.ThemeMeta, selected, dark bool) {
	tp := tm.Palette
	title := a.tr(tm.Name, tm.EnglishName)

	card := ui.Column(c.Key("themecard:" + tm.ID)).Grow(1).MinWidth(0).Gap(6).
		AlignItems(ui.Center).Cursor(ui.CursorPointer)
	hovered := card.Hovered()
	card.Children(func() {
		// Miniature IDE Window Frame
		winFrame := ui.Column(c).FillWidth().Height(theme.ThemeCardHeight - 10).Radius(theme.RadiusCard).
			Background(tp.FrameBg).Padding(5).Gap(3).Clip().Transition(theme.HoverTransition())
		if selected {
			winFrame.BorderWidth(2).BorderColor(p.Accent)
		} else if hovered {
			winFrame.BorderWidth(1).BorderColor(p.Accent.Alpha(0.55))
		} else {
			winFrame.BorderWidth(1).BorderColor(p.Border)
		}

		winFrame.Children(func() {
			// Micro top bar: 3 traffic-light dots + active tab pill
			ui.Row(c).Height(6).FillWidth().Padding(0, 1).Gap(2.5).AlignItems(ui.Center).Children(func() {
				dotCol := tp.TextDim.Alpha(0.65)
				ui.Box(c).Width(3.5).Height(3.5).Radius(1.75).Background(dotCol)
				ui.Box(c).Width(3.5).Height(3.5).Radius(1.75).Background(dotCol)
				ui.Box(c).Width(3.5).Height(3.5).Radius(1.75).Background(dotCol)
				ui.Box(c).Grow(1)
				ui.Box(c).Width(20).Height(3.5).Radius(1.75).Background(tp.Accent.Alpha(0.55))
			})

			// Micro island split: Mini Sidebar + Mini Editor
			ui.Row(c).Grow(1).FillWidth().Gap(3).Children(func() {
				// Mini Sidebar Island
				ui.Column(c).Grow(0.32).MinWidth(0).FillHeight().Radius(3.5).Background(tp.CardBg).
					BorderWidth(0.5).BorderColor(tp.Border).Padding(4, 3).Gap(3).Clip().Children(func() {
					ui.Box(c).Width(16).Height(2.5).Radius(1.25).Background(tp.TextMuted.Alpha(0.55))
					// Highlighted active file row inside mini sidebar
					ui.Row(c).FillWidth().Height(5).Radius(1.5).Padding(0, 2).AlignItems(ui.Center).
						Background(tp.Selected).Children(func() {
						ui.Box(c).Width(14).Height(2.2).Radius(1.1).Background(tp.Accent)
					})
					ui.Box(c).Width(18).Height(2.5).Radius(1.25).Background(tp.GitAdd.Alpha(0.8))
					ui.Box(c).Width(12).Height(2.5).Radius(1.25).Background(tp.TextDim.Alpha(0.6))
				})

				// Mini Editor Island with syntax-colored code bars
				ui.Column(c).Grow(0.68).MinWidth(0).FillHeight().Radius(3.5).Background(tp.CardBg).
					BorderWidth(0.5).BorderColor(tp.Border).Padding(5, 5).Gap(3.5).Clip().Children(func() {
					// Line 1: keyword + func + type
					ui.Row(c).Gap(2.5).AlignItems(ui.Center).Children(func() {
						ui.Box(c).Width(13).Height(2.8).Radius(1.4).Background(tp.SynKeyword)
						ui.Box(c).Width(22).Height(2.8).Radius(1.4).Background(tp.SynFunc)
						ui.Box(c).Width(12).Height(2.8).Radius(1.4).Background(tp.SynType)
					})
					// Line 2 (indented): type + text + string
					ui.Row(c).Padding(0, 0, 0, 5).Gap(2.5).AlignItems(ui.Center).Children(func() {
						ui.Box(c).Width(11).Height(2.8).Radius(1.4).Background(tp.SynType)
						ui.Box(c).Width(16).Height(2.8).Radius(1.4).Background(tp.SynText.Alpha(0.55))
						ui.Box(c).Width(18).Height(2.8).Radius(1.4).Background(tp.SynString)
					})
					// Line 3 (indented): keyword + string + number
					ui.Row(c).Padding(0, 0, 0, 5).Gap(2.5).AlignItems(ui.Center).Children(func() {
						ui.Box(c).Width(10).Height(2.8).Radius(1.4).Background(tp.SynKeyword)
						ui.Box(c).Width(20).Height(2.8).Radius(1.4).Background(tp.SynString)
						ui.Box(c).Width(9).Height(2.8).Radius(1.4).Background(tp.SynNumber)
					})
					// Line 4 (indented): comment line
					ui.Row(c).Padding(0, 0, 0, 8).Gap(2.5).AlignItems(ui.Center).Children(func() {
						ui.Box(c).Width(32).Height(2.5).Radius(1.25).Background(tp.SynComment.Alpha(0.8))
					})
					// Line 5: func + text + accent
					ui.Row(c).Gap(2.5).AlignItems(ui.Center).Children(func() {
						ui.Box(c).Width(16).Height(2.8).Radius(1.4).Background(tp.SynFunc)
						ui.Box(c).Width(14).Height(2.8).Radius(1.4).Background(tp.SynText.Alpha(0.45))
						ui.Box(c).Width(10).Height(2.8).Radius(1.4).Background(tp.GitMod)
					})
				})
			})

			// Crisp blue checkmark badge when selected
			if selected {
				ui.Row(c).Absolute().Right(4).Bottom(4).Width(15).Height(15).Radius(7.5).Center().
					Background(p.Accent).Children(func() {
					theme.DrawIcon(c, theme.IconCheck, 9, p.OnAccent)
				})
			}
		})

		// Theme title underneath
		lbl := ui.Text(c, title).FontSize(11).SingleLine().Ellipsis("…")
		if selected {
			lbl.Bold().TextColor(p.Text)
		} else {
			lbl.TextColor(p.TextMuted)
		}
	})

	if tm.Custom {
		card.ContextMenu(func(m *ui.Menu) {
			if tm.SourcePath != "" {
				if m.Item(a.tr("编辑主题 JSON", "Edit Theme JSON")).Chosen() {
					a.openFileTab(tm.SourcePath)
					a.settingsOpen = false
				}
			}
			if m.Item(a.tr("重新加载主题", "Reload Themes")).Chosen() {
				theme.ReloadCustomThemes()
			}
			m.Separator()
			if m.Item(a.tr("删除自定义主题", "Delete Custom Theme")).Danger().Chosen() {
				if err := theme.DeleteCustomTheme(tm.ID); err != nil {
					a.themeImportErr = err.Error()
				} else {
					if strings.EqualFold(a.cfg.LightTheme, tm.ID) {
						a.cfg.LightTheme = string(theme.Light)
					}
					if strings.EqualFold(a.cfg.DarkTheme, tm.ID) {
						a.cfg.DarkTheme = string(theme.Dark)
					}
					a.persistSettings()
					a.themeImportNote = a.tr("已删除自定义主题 ", "Deleted custom theme ") + tm.Name
				}
			}
		})
	}

	if card.Clicked() {
		a.selectTheme(theme.ID(tm.ID), dark)
		a.statusMsg = a.tr("已切换主题: ", "Switched theme: ") + title
	}
}

func (a *App) settingsEditorPage(c *ui.Context, p theme.Palette) {
	settingsCard(c, p, a.tr("字体与排版", "Font & Typography"), func() {
		// Font family selector
		ui.Row(c).Padding(10, 14).Gap(8).AlignItems(ui.Center).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, a.tr("代码字体", "Font Family")).FontSize(12.5).TextColor(p.Text)
				ui.Text(c, a.tr("等宽编程字体，实时应用于编辑区与 Diff 视图", "Monospace font for editor and diff views")).FontSize(11).TextColor(p.TextMuted)
			})
			for _, fam := range []string{"JetBrains Mono", "SF Mono", "Menlo"} {
				if wincPillBtn(c, p, "ff:"+fam, fam, a.cfg.FontFamily == fam) {
					a.cfg.FontFamily = fam
					a.persistSettings()
				}
			}
		})
		// Font size stepper
		ui.Row(c).Padding(10, 14).Gap(8).AlignItems(ui.Center).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, a.tr("代码字号 (px)", "Font Size (px)")).FontSize(12.5).TextColor(p.Text)
				ui.Text(c, a.tr("实时生效并持久化保存", "Applied live and saved automatically")).FontSize(11).TextColor(p.TextMuted)
			})
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				if wincPillBtn(c, p, "fs-dec", "−", false) && a.cfg.FontSize > 10 {
					a.cfg.FontSize -= 0.5
					a.persistSettings()
				}
				ui.Textf(c, "%.1f", a.cfg.FontSize).FontSize(12).Bold().TextColor(p.Text)
				if wincPillBtn(c, p, "fs-inc", "+", false) && a.cfg.FontSize < 22 {
					a.cfg.FontSize += 0.5
					a.persistSettings()
				}
			})
		})
		a.settingsSwitchRow(c, p, "ed-thicken",
			a.tr("字体加粗微调 (Font Thicken)", "Font Thicken"),
			a.tr("增强 Retina 屏幕上细体等宽代码的笔画清晰度", "Subtle glyph thickening for crisp Retina rendering"),
			&a.cfg.FontThicken, false)
		a.settingsSwitchRow(c, p, "ed-ligatures",
			a.tr("编程连字 (Ligatures)", "Font Ligatures"),
			a.tr("渲染 :=、!=、->、<= 等编程连字字形", "Render programming ligatures like :=, !=, ->"),
			&a.cfg.Ligatures, true)
	})

	settingsCard(c, p, a.tr("显示、光标与缩进", "Display, Cursor & Indentation"), func() {
		a.settingsSwitchRow(c, p, "ed-minimap",
			a.tr("代码导航地图 (Code Map)", "Code Navigation Map"),
			a.tr("在编辑器右侧展示带函数地标、断点、Git 与诊断标记的可交互代码全景地图", "Show interactive code map with symbol landmarks, breakpoints, Git & diagnostic markers"),
			&a.cfg.Minimap, false)
		a.settingsSwitchRow(c, p, "ed-sticky",
			a.tr("粘性滚动 (Sticky Scroll)", "Sticky Scroll"),
			a.tr("滚动长函数时顶部吸顶显示外层 func / type 声明", "Pin enclosing symbol headers while scrolling"),
			&a.cfg.StickyScroll, false)
		a.settingsSwitchRow(c, p, "ed-wrap",
			a.tr("自动换行 (Soft Wrap)", "Soft Wrap"),
			a.tr("长代码行按窗口宽度自动折行显示", "Wrap long lines to fit editor viewport"),
			&a.cfg.SoftWrap, false)

		lnMode := a.cfg.LineNumbers
		if lnMode == "" {
			lnMode = "on"
		}
		a.settingsSegRow(c, p, "ed-linenums",
			a.tr("行号显示", "Line Numbers"),
			a.tr("控制编辑器左侧装订线的行号模式", "Configure gutter line numbering"),
			lnMode,
			[]wincSegOption{
				{Value: "on", Label: a.tr("开启", "On")},
				{Value: "relative", Label: a.tr("相对", "Relative")},
				{Value: "off", Label: a.tr("关闭", "Off")},
			},
			false,
			func(v string) {
				a.cfg.LineNumbers = v
				a.persistSettings()
			},
		)

		curShape := a.cfg.CursorShape
		if curShape == "" {
			curShape = "bar"
		}
		a.settingsSegRow(c, p, "ed-cursor",
			a.tr("光标样式", "Cursor Shape"),
			a.tr("选择编辑区主光标外观", "Select editor caret style"),
			curShape,
			[]wincSegOption{
				{Value: "bar", Label: a.tr("竖线", "Bar")},
				{Value: "block", Label: a.tr("方块", "Block")},
				{Value: "underline", Label: a.tr("下划线", "Underline")},
			},
			false,
			func(v string) {
				a.cfg.CursorShape = v
				a.persistSettings()
			},
		)

		wsMode := a.cfg.Whitespace
		if wsMode == "" {
			wsMode = "none"
		}
		a.settingsSegRow(c, p, "ed-ws",
			a.tr("空白字符", "Whitespace"),
			a.tr("是否在编辑器中可视化空格与制表符", "Render whitespace indicators"),
			wsMode,
			[]wincSegOption{
				{Value: "none", Label: a.tr("关闭", "Off")},
				{Value: "selection", Label: a.tr("选中时", "Selection")},
				{Value: "all", Label: a.tr("全部", "All")},
			},
			false,
			func(v string) {
				a.cfg.Whitespace = v
				a.persistSettings()
			},
		)

		tabSz := a.cfg.TabSize
		if tabSz != 2 && tabSz != 4 && tabSz != 8 {
			tabSz = 4
		}
		a.settingsSegRow(c, p, "ed-tabsize",
			a.tr("制表符宽度", "Tab Size"),
			a.tr("每个 Tab 对应的显示与缩进列宽", "Number of columns per tab stop"),
			strconv.Itoa(tabSz),
			[]wincSegOption{
				{Value: "2", Label: "2"},
				{Value: "4", Label: "4"},
				{Value: "8", Label: "8"},
			},
			false,
			func(v string) {
				if n, err := strconv.Atoi(v); err == nil {
					a.cfg.TabSize = n
					a.persistSettings()
				}
			},
		)

		a.settingsSwitchRow(c, p, "ed-spaces",
			a.tr("使用空格缩进", "Insert Spaces"),
			a.tr("按下 Tab 键时插入空格而非制表符（Go 文件默认保留 Tab）", "Insert spaces instead of tab characters when pressing Tab"),
			&a.cfg.InsertSpaces, false)
		saveKey := keymap.DisplayStroke("⌘S")
		a.settingsSwitchRow(c, p, "ed-fmt",
			a.tr("保存时自动格式化", "Format on Save"),
			fmt.Sprintf(a.tr("按 %s 或自动保存时调用已选格式化工具（在「格式化」页可按语言选择 gofmt / goimports / gofumpt / Prettier 等）", "Run selected formatter on save via %s or auto-save (configure per-language tools in Formatting)"), saveKey),
			&a.cfg.FmtOnSave, false)
		a.settingsSwitchRow(c, p, "ed-autofollow",
			a.tr("自动跟随文件树", "Auto-Follow File Tree"),
			a.tr("跳转定义、切换标签或快速打开文件时自动展开并定位侧栏", "Automatically reveal and scroll to the active file in explorer"),
			&a.cfg.AutoFollowTree, true)
	})

	settingsCard(c, p, a.tr("智能标注与 Git Blame", "Code Hints & Git Blame"), func() {
		a.settingsSwitchRow(c, p, "ed-blame",
			a.tr("行内 Git Blame", "Inline Git Blame"),
			a.tr("在当前行尾静默展示最近提交作者、相对时间与提交说明", "Show commit author, time and summary at end of active line"),
			&a.cfg.InlineBlame, false)
		a.settingsSwitchRow(c, p, "ed-gblame",
			a.tr("Diff 侧栏 Blame", "Diff Gutter Blame"),
			a.tr("在 Diff 视图与精简模式下展示行级 Git 归属标注", "Show compact per-line blame annotations"),
			&a.cfg.GutterBlame, false)
		a.settingsSwitchRow(c, p, "ed-inlay",
			a.tr("Inlay Hints", "Inlay Hints"),
			a.tr("在调用参数与类型推断处显示语言服务器行内提示", "Display LSP parameter names and inferred type hints"),
			&a.cfg.InlayHints, false)
		a.settingsSwitchRow(c, p, "ed-errlens",
			a.tr("Error Lens", "Error Lens"),
			fmt.Sprintf(a.tr("直接在报错行尾渲染编译错误摘要，配合 %s / %s 快速跳转", "Render inline diagnostics directly at end of lines (%s / %s to jump)"), a.shortcutHint(keymap.ActionNextError), a.shortcutHint(keymap.ActionPrevError)),
			&a.cfg.ErrorLens, false)
		a.settingsSwitchRow(c, p, "ed-codelens",
			a.tr("Test CodeLens", "Test CodeLens"),
			a.tr("在 Go 测试与 Benchmark 函数上方展示 ▶ Run / Debug 快捷按钮", "Show interactive Run / Debug controls above test functions"),
			&a.cfg.TestCodeLens, true)
	})

	settingsCard(c, p, a.tr("Markdown 与文档预览", "Markdown & Document Preview"), func() {
		mdMode := a.cfg.MarkdownDefaultMode
		if mdMode == "" {
			mdMode = "preview"
		}
		a.settingsSegRow(c, p, "ed-md-mode",
			a.tr("Markdown 默认打开模式", "Markdown Default View"),
			a.tr("打开 .md / .mdx 文件时默认进入渲染预览、左右分栏或源码编辑", "Choose default mode when opening Markdown documents"),
			mdMode,
			[]wincSegOption{
				{Value: "preview", Label: a.tr("预览", "Preview")},
				{Value: "split", Label: a.tr("分栏", "Split")},
				{Value: "source", Label: a.tr("源码", "Source")},
			},
			false,
			func(v string) {
				a.cfg.MarkdownDefaultMode = v
				a.mdPreviewMode = a.cfg.EffectiveMarkdownMode()
				a.persistSettings()
			},
		)
		a.settingsSwitchRow(c, p, "ed-md-width",
			a.tr("居中阅读宽度 (780px)", "Centered Reading Width (780px)"),
			a.tr("在宽屏预览 Markdown / Word 文档时自动居中排版，关闭则铺满整宽", "Constrain document preview to a comfortable centered reading column"),
			&a.cfg.MarkdownMaxWidth, true)
	})
}

func (a *App) settingsTerminalPage(c *ui.Context, p theme.Palette) {
	settingsCard(c, p, "Shell", func() {
		// Default Shell quick selector + custom path input
		prevShell := a.cfg.DefaultShell
		ui.Column(c).Padding(10, 14).Gap(8).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
				ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
					ui.Text(c, a.tr("默认 Shell", "Default Shell")).FontSize(12.5).TextColor(p.Text)
					ui.Text(c, a.tr("新终端使用的 Shell，可快捷选择或输入自定义绝对路径", "Shell binary for new terminals")).FontSize(11).TextColor(p.TextMuted)
				})
				shellPreset := a.cfg.DefaultShell
				if shellPreset != "" && shellPreset != "/bin/zsh" && shellPreset != "/bin/bash" && shellPreset != "fish" {
					shellPreset = "__custom__"
				}
				wincSegControl(c, p, "term-shell-seg", shellPreset, []wincSegOption{
					{Value: "", Label: a.tr("自动检测", "Auto")},
					{Value: "/bin/zsh", Label: "zsh"},
					{Value: "/bin/bash", Label: "bash"},
					{Value: "fish", Label: "fish"},
				}, func(v string) {
					a.cfg.DefaultShell = v
					a.persistSettings()
				})
			})
			ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
				ui.Text(c, a.tr("自定义路径", "Custom Path")).FontSize(11).TextColor(p.TextDim).Width(70)
				ui.TextInput(c.Key("term-shell-input"), &a.cfg.DefaultShell).Grow(1).
					Placeholder(a.tr("留空自动检测系统默认 Shell（如 /opt/homebrew/bin/fish）", "Leave empty to auto-detect default shell"))
			})
		})
		if a.cfg.DefaultShell != prevShell {
			a.persistSettings()
		}

		// Custom prompt input
		prevPrompt := a.cfg.TerminalPrompt
		ui.Row(c).Padding(10, 14).Gap(12).AlignItems(ui.Center).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, a.tr("自定义提示符", "Custom Prompt")).FontSize(12.5).TextColor(p.Text)
				ui.Text(c, a.tr("覆盖默认 PS1/PROMPT，留空保持原生 Shell 提示符", "Override default shell prompt (leave empty for native)")).FontSize(11).TextColor(p.TextMuted)
			})
			ui.TextInput(c.Key("term-prompt-input"), &a.cfg.TerminalPrompt).Width(210).
				Placeholder(a.tr("如 %~ ❯ ", "e.g. %~ ❯ "))
		})
		if a.cfg.TerminalPrompt != prevPrompt {
			a.persistSettings()
		}

		a.settingsSwitchRow(c, p, "term-shell-int",
			a.tr("Shell 集成 (自动激活 Python .venv)", "Shell Integration (Auto-activate Python .venv)"),
			a.tr("自动检测工作区虚拟环境、集成命令块提示与工作目录同步", "Automatically activate workspace .venv and enable shell integration"),
			&a.cfg.TerminalShellIntegration, true)
	})

	settingsCard(c, p, a.tr("字体", "Typography"), func() {
		fw := a.cfg.TerminalFontWeight
		if fw == "" {
			fw = "normal"
		}
		a.settingsSegRow(c, p, "term-weight",
			a.tr("字重", "Font Weight"),
			a.tr("调节嵌入式终端文本渲染粗细", "Adjust terminal glyph weight"),
			fw,
			[]wincSegOption{
				{Value: "normal", Label: a.tr("常规", "Normal")},
				{Value: "medium", Label: a.tr("中等", "Medium")},
				{Value: "semibold", Label: a.tr("半粗", "Semibold")},
			},
			true,
			func(v string) {
				a.cfg.TerminalFontWeight = v
				a.persistSettings()
			},
		)
	})

	settingsCard(c, p, a.tr("光标与调试面板", "Cursor & Panel"), func() {
		cs := a.cfg.TerminalCursorStyle
		if cs == "" {
			cs = "bar"
		}
		a.settingsSegRow(c, p, "term-cursor",
			a.tr("光标样式", "Cursor Style"),
			a.tr("程序未指定形状时使用的终端光标样式", "Default cursor shape when program does not override"),
			cs,
			[]wincSegOption{
				{Value: "bar", Label: a.tr("竖线", "Bar")},
				{Value: "block", Label: a.tr("方块", "Block")},
				{Value: "underline", Label: a.tr("下划线", "Underline")},
			},
			false,
			func(v string) {
				a.cfg.TerminalCursorStyle = v
				a.persistSettings()
			},
		)
		a.settingsSwitchRow(c, p, "term-blink",
			a.tr("光标闪烁", "Cursor Blink"),
			a.tr("开启终端光标周期性柔和闪烁", "Enable blinking cursor in terminal"),
			&a.cfg.TerminalCursorBlink, false)
		a.settingsSwitchRow(c, p, "dbg-inline",
			a.tr("暂停行尾内联显示调试变量值 (Inline Values)", "Inline Debug Values"),
			a.tr("如 GoLand 一样在 Delve 断点暂停行尾显示局部变量实时值", "Show live variable values inline when paused in Delve"),
			&a.cfg.InlineDebugVars, false)
		a.settingsSwitchRow(c, p, "dbg-dock",
			a.tr("调试与终端面板停靠在右侧", "Dock Terminal & Debug on Right"),
			a.tr("关闭时停靠在编辑器下方浮岛", "When disabled, panels dock below the editor"),
			&a.cfg.PanelDockRight, true)
	})
}

func (a *App) settingsFormattingPage(c *ui.Context, p theme.Palette) {
	autoMode := a.cfg.EffectiveAutoSaveMode()
	settingsCard(c, p, a.tr("自动保存与保存时格式化", "Auto-Save & Format on Save"), func() {
		a.settingsSegRow(c, p, "fmt-autosave-mode",
			a.tr("自动保存模式", "Auto-Save Mode"),
			a.tr("选择「延迟保存」在停顿后自动落盘，或「切页/失焦」在切换标签/窗口时自动保存", "Save after idle delay or when switching tabs / leaving the window"),
			autoMode,
			[]wincSegOption{
				{Value: "off", Label: a.tr("关闭", "Off")},
				{Value: "afterDelay", Label: a.tr("延迟保存", "After Delay")},
				{Value: "onFocusChange", Label: a.tr("切页/失焦", "On Focus")},
			},
			false,
			func(v string) {
				a.cfg.AutoSaveMode = v
				a.cfg.AutoSave = v != "off"
				a.persistSettings()
			},
		)
		if autoMode == "afterDelay" {
			curDelay := strconv.Itoa(a.cfg.EffectiveAutoSaveDelayMs())
			a.settingsSegRow(c, p, "fmt-autosave-delay",
				a.tr("自动保存延迟", "Auto-Save Delay"),
				a.tr("停止输入后等待多久自动触发保存（避免打字中途频繁落盘）", "Idle delay after the last keystroke before auto-saving"),
				curDelay,
				[]wincSegOption{
					{Value: "500", Label: "0.5s"},
					{Value: "1000", Label: "1s"},
					{Value: "2000", Label: "2s"},
					{Value: "3000", Label: "3s"},
				},
				false,
				func(v string) {
					if ms, err := strconv.Atoi(v); err == nil && ms >= 200 {
						a.cfg.AutoSaveDelayMs = ms
						a.persistSettings()
					}
				},
			)
		}
		saveKey := keymap.DisplayStroke("⌘S")
		a.settingsSwitchRow(c, p, "fmt-onsave",
			a.tr("保存时自动格式化 (Format on Save)", "Format on Save"),
			fmt.Sprintf(a.tr("按 %s 保存文件时自动使用下方所选格式化工具执行格式化", "Format buffer with the configured language formatter on %s"), saveKey),
			&a.cfg.FmtOnSave, false)
		a.settingsSwitchRow(c, p, "fmt-onautosave",
			a.tr("自动保存时同步格式化", "Format on Auto-Save"),
			a.tr("开启自动保存时一并执行格式化；若代码尚未写完存在语法错误则静默跳过格式化并安全保存", "Also format during auto-save; silently skips formatting on incomplete syntax"),
			&a.cfg.FmtOnAutoSave, false)
		a.settingsSwitchRow(c, p, "fmt-imports",
			a.tr("格式化时自动整理 Imports", "Organize Imports on Format"),
			a.tr("自动补全缺失导入并清理未使用的 import（对 Go / TS / Python 等支持 LSP 的语言生效）", "Automatically add missing imports and remove unused imports during formatting"),
			&a.cfg.FormatOrganizeImports, true)
	})

	type langFmtSpec struct {
		group   string
		titleZh string
		titleEn string
		descZh  string
		descEn  string
		options []wincSegOption
		hint    string
	}
	specs := []langFmtSpec{
		{
			group:   "go",
			titleZh: "Go",
			titleEn: "Go",
			descZh:  ".go 文件（支持 gopls / gofmt / goimports / gofumpt 或自定义命令）",
			descEn:  ".go files (gopls / gofmt / goimports / gofumpt or custom command)",
			options: []wincSegOption{
				{Value: "auto", Label: a.tr("自动", "Auto")},
				{Value: "gopls", Label: "gopls"},
				{Value: "gofmt", Label: "gofmt"},
				{Value: "goimports", Label: "goimports"},
				{Value: "gofumpt", Label: "gofumpt"},
				{Value: "none", Label: a.tr("关闭", "Off")},
			},
			hint: "gofumpt -extra",
		},
		{
			group:   "web",
			titleZh: "TypeScript / JS / JSON / CSS / Markdown",
			titleEn: "TypeScript / JS / JSON / CSS / Markdown",
			descZh:  "前端与配置文件（自动优先检测项目 node_modules/.bin 中的 Biome / Prettier）",
			descEn:  "Web & config files (prefers workspace node_modules/.bin)",
			options: []wincSegOption{
				{Value: "auto", Label: a.tr("自动", "Auto")},
				{Value: "prettier", Label: "Prettier"},
				{Value: "biome", Label: "Biome"},
				{Value: "lsp", Label: "LSP"},
				{Value: "none", Label: a.tr("关闭", "Off")},
			},
			hint: "prettier --stdin-filepath {file}",
		},
		{
			group:   "python",
			titleZh: "Python",
			titleEn: "Python",
			descZh:  ".py / .pyi 文件",
			descEn:  ".py / .pyi files",
			options: []wincSegOption{
				{Value: "auto", Label: a.tr("自动", "Auto")},
				{Value: "ruff", Label: "Ruff"},
				{Value: "black", Label: "Black"},
				{Value: "lsp", Label: "LSP"},
				{Value: "none", Label: a.tr("关闭", "Off")},
			},
			hint: "ruff format --stdin-filename {file} -",
		},
		{
			group:   "rust",
			titleZh: "Rust",
			titleEn: "Rust",
			descZh:  ".rs 文件",
			descEn:  ".rs files",
			options: []wincSegOption{
				{Value: "auto", Label: a.tr("自动", "Auto")},
				{Value: "rustfmt", Label: "rustfmt"},
				{Value: "lsp", Label: "LSP"},
				{Value: "none", Label: a.tr("关闭", "Off")},
			},
			hint: "rustfmt --edition 2021 --emit stdout",
		},
		{
			group:   "java",
			titleZh: "Java",
			titleEn: "Java",
			descZh:  ".java 文件",
			descEn:  ".java files",
			options: []wincSegOption{
				{Value: "auto", Label: a.tr("自动", "Auto")},
				{Value: "google-java-format", Label: "google-java-format"},
				{Value: "lsp", Label: "LSP"},
				{Value: "none", Label: a.tr("关闭", "Off")},
			},
			hint: "google-java-format --aosp -",
		},
	}

	root := ""
	if a.eng != nil {
		root = a.eng.RootDir()
	}

	settingsCard(c, p, a.tr("各语言格式化工具（参考 Winc 按语言配置）", "Formatters by Language"), func() {
		for idx, sp := range specs {
			spec := sp
			bw := float32(1)
			if idx == len(specs)-1 {
				bw = 0
			}
			cur := a.cfg.FormatterFor(spec.group)
			isPreset := false
			for _, opt := range spec.options {
				if strings.EqualFold(opt.Value, cur) {
					isPreset = true
					cur = opt.Value
					break
				}
			}
			segVal := cur
			if !isPreset {
				segVal = "__custom__"
			}
			binPath, installed := engine.DetectFormatterTool(root, a.cfg.FormatterFor(spec.group))

			ui.Column(c.Key("fmt-lang:"+spec.group)).Padding(10, 14).Gap(8).
				BorderWidth(0, 0, bw, 0).BorderColor(p.Border).Children(func() {
				ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
					ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
						ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
							ui.Text(c, a.tr(spec.titleZh, spec.titleEn)).FontSize(12.5).Bold().TextColor(p.Text)
							dotCol := p.Success
							badgeTxt := a.tr("就绪", "Ready")
							if cur == "none" {
								dotCol = p.TextDim
								badgeTxt = a.tr("已禁用", "Disabled")
							} else if !installed {
								dotCol = p.Warning
								badgeTxt = a.tr("未检测到命令", "Not found")
							} else if binPath != "" && binPath != "LSP" {
								badgeTxt = filepath.Base(binPath)
							}
							ui.Row(c).Height(18).Padding(0, 6).Gap(4).AlignItems(ui.Center).Radius(9).
								Background(dotCol.Alpha(0.14)).Tooltip(binPath).Children(func() {
								ui.Box(c).Width(5).Height(5).Radius(2.5).Shrink(0).Background(dotCol)
								ui.Text(c, badgeTxt).FontSize(10).TextColor(dotCol).SingleLine()
							})
						})
						ui.Text(c, a.tr(spec.descZh, spec.descEn)).FontSize(11).TextColor(p.TextMuted)
					})
				})
				ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
					wincSegControl(c, p, "fmt-seg:"+spec.group, segVal, spec.options, func(v string) {
						a.cfg.SetFormatter(spec.group, v)
						delete(a.formatterCustomInputs, spec.group)
						a.persistSettings()
					})
				})
				if a.formatterCustomInputs == nil {
					a.formatterCustomInputs = map[string]string{}
				}
				customVal := a.formatterCustomInputs[spec.group]
				if !isPreset && customVal == "" {
					customVal = a.cfg.FormatterFor(spec.group)
				}
				prevCustom := customVal
				ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
					ui.Text(c, a.tr("自定义命令", "Custom CLI")).FontSize(11).TextColor(p.TextDim).Width(64).Shrink(0)
					inp := ui.TextInput(c.Key("fmt-custom:"+spec.group), &customVal).Grow(1).
						Placeholder(a.tr("可选：输入通过 stdin/stdout 工作的命令，如 ", "Optional stdin/stdout command, e.g. ") + spec.hint)
					if customVal != prevCustom {
						a.formatterCustomInputs[spec.group] = customVal
					}
					if inp.Submitted() || (customVal != prevCustom && strings.TrimSpace(customVal) != "" && !isPreset) {
						if trimmed := strings.TrimSpace(customVal); trimmed != "" {
							a.cfg.SetFormatter(spec.group, trimmed)
							a.persistSettings()
						}
					}
					if strings.TrimSpace(customVal) != "" {
						if wincPillBtn(c, p, "fmt-apply:"+spec.group, a.tr("应用", "Apply"), !isPreset && customVal == a.cfg.FormatterFor(spec.group)) {
							a.cfg.SetFormatter(spec.group, strings.TrimSpace(customVal))
							a.persistSettings()
							a.notifyToast(a.tr("已更新格式化工具", "Formatter Updated"), spec.titleEn+" → "+strings.TrimSpace(customVal), "info")
						}
					}
				})
			})
		}
	})
}

func (a *App) settingsGoLSPPage(c *ui.Context, p theme.Palette) {
	a.refreshGoplsRSSAsync()

	settingsCard(c, p, a.tr("gopls 内存与大仓库优化", "gopls Memory & Large Repo Optimization"), func() {
		totalOpen, activeLSP, hibernated, taggedViews := 0, 0, 0, 0
		if a.eng != nil {
			totalOpen, activeLSP, hibernated, taggedViews = a.eng.ActiveLSPDocStats()
		}
		goStatus := ""
		if a.eng != nil {
			_, goStatus = a.eng.LSPStatusForLanguage("go")
		}
		rssLine := a.tr("本窗口当前未运行 gopls（打开 Go 文件时按需启动，每窗口独立进程）", "No running gopls in this window (starts on demand per window)")
		if goStatus == "hibernated" {
			rssLine = a.tr("本窗口 gopls 已休眠 (0 MB · 切回编辑时从磁盘缓存快速唤醒)", "Window gopls hibernated (0 MB · wakes quickly from disk cache)")
		} else if a.goplsRSSBytes > 0 {
			rssLine = fmt.Sprintf(
				a.tr("本窗口 gopls 常驻内存 %s（%d 进程）", "Window gopls RSS %s (%d proc)"),
				lsp.FormatBytesShort(a.goplsRSSBytes), a.goplsProcCount,
			)
			if a.goplsActiveWinCount > 1 && a.goplsTotalRSSBytes > 0 {
				rssLine += fmt.Sprintf(
					a.tr(" · 全部窗口合计 %s（%d 窗口）", " · All windows %s (%d win)"),
					lsp.FormatBytesShort(a.goplsTotalRSSBytes), a.goplsActiveWinCount,
				)
			}
		}
		docSummary := fmt.Sprintf(
			a.tr("已打开 %d 个 LSP 文件：活跃 %d · 冷标签休眠 %d", "%d open LSP file(s): %d active · %d hibernated"),
			totalOpen, activeLSP, hibernated,
		)
		if taggedViews > 0 {
			docSummary += fmt.Sprintf(a.tr(" · 标签视图 %d", " · %d build-tag view(s)"), taggedViews)
		}

		// Row 1: Live RSS & Cold-Tab Hibernation Dashboard + 1-click Restart
		ui.Row(c.Key("gopls-mem-live")).Padding(10, 14).Gap(12).AlignItems(ui.Center).
			BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, a.tr("实时内存与冷标签休眠", "Live Memory & Cold-Tab Hibernation")).FontSize(12.5).TextColor(p.Text)
				ui.Text(c, rssLine+" · "+docSummary).FontSize(11).TextColor(p.TextMuted)
				ui.Text(c, a.tr("仅对当前/分屏/未保存及最近 8 个普通标签保持 didOpen；离焦的 build-tag 文件（如 wire.go）会自动休眠并在 30 秒后回收重复视图。", "Keeps didOpen active only for focused, split, dirty, and up to 8 recent tabs; unfocused build-tag views (e.g. wire.go) hibernate and reap after 30s.")).
					FontSize(10.5).TextColor(p.TextDim)
			})
			if wincPillBtn(c, p, "gopls-restart-btn", a.tr("重启 gopls 释放内存", "Restart gopls"), false) {
				a.restartGoplsAndNotify()
			}
		})

		// Row 2: Soft GOMEMLIMIT Tier Selector
		a.settingsSegRow(
			c, p, "gopls-mem-profile",
			a.tr("gopls 内存软上限 (GOMEMLIMIT)", "gopls Soft Memory Limit (GOMEMLIMIT)"),
			a.tr("每个窗口使用独立 gopls 进程与独立内存限额，互不抢 GC；达到软上限时由 Go 运行时平滑回收堆内存", "Each window runs an isolated gopls process with its own soft heap limit, avoiding cross-repo GC contention"),
			a.cfg.EffectiveGoplsMemoryProfile(),
			[]wincSegOption{
				{Value: "low", Label: "768M"},
				{Value: "balanced", Label: "1G"},
				{Value: "performance", Label: "2G"},
				{Value: "unlimited", Label: a.tr("不限制", "Unlimited")},
			},
			false,
			func(v string) {
				a.setGoplsMemoryProfile(v)
			},
		)

		// Row 2.5: Background unfocused-window gopls auto-hibernation
		a.settingsSegRow(
			c, p, "gopls-bg-hibernate",
			a.tr("后台失焦窗口自动休眠 gopls", "Auto-Hibernate Unfocused Window gopls"),
			a.tr("窗口切到后台超过设定时间后自动停止该窗口的 gopls 将内存降至 0 MB（活跃调试期间自动推迟）；切回窗口时依托磁盘 filecache 快速唤醒", "Stops an unfocused window's gopls after the timeout to reclaim 100% RAM (deferred during active debug sessions); wakes quickly via disk filecache on focus"),
			formatBgHibernateSecValue(a.cfg.GoplsBgHibernateSec),
			[]wincSegOption{
				{Value: "-1", Label: a.tr("关闭", "Off")},
				{Value: "180", Label: a.tr("3 分钟", "3m")},
				{Value: "300", Label: a.tr("5 分钟", "5m")},
				{Value: "600", Label: a.tr("10 分钟", "10m")},
				{Value: "900", Label: a.tr("15 分钟", "15m")},
			},
			false,
			func(v string) {
				if sec, err := strconv.Atoi(v); err == nil {
					a.setGoplsBgHibernateSec(sec)
				}
			},
		)

		// Row 2.6: gopls staticcheck analyzers toggle
		a.settingsSwitchRowOnChange(
			c, p, "gopls-staticcheck",
			a.tr("启用 gopls staticcheck 静态分析", "Enable gopls staticcheck analyzers"),
			a.tr("启用更全面的 staticcheck Go 代码检查规则（大仓库略增 gopls 内存占用，切换后自动重新配置 gopls）", "Enable staticcheck analyzers in gopls (slightly higher RAM on large repos; reconfigures gopls)"),
			&a.cfg.GoplsStaticcheck,
			false,
			a.applyLSPConfigChange,
		)

		// Row 2.7: gopls compositeLiteralTypes inlay hints toggle
		a.settingsSwitchRowOnChange(
			c, p, "gopls-comp-lit-types",
			a.tr("显示结构体字面量类型提示", "Show composite literal type inlay hints"),
			a.tr("在省略类型名的结构体 / 切片字面量旁显示 gopls 推断类型提示", "Show gopls compositeLiteralTypes inlay hints next to elided Go struct/slice literals"),
			&a.cfg.GoplsCompositeLiteralTypes,
			false,
			a.applyLSPConfigChange,
		)

		// Row 3: Per-Workspace Scoped Directories (Scoped Workspace)
		var scopedDirs []string
		if a.eng != nil {
			scopedDirs = a.cfg.ScopedDirsForWorkspace(a.eng.RootDir())
		}
		scopeDesc := a.tr("当前工作区：全仓库索引（超大型单体仓可按顶层目录聚焦，仅索引选中目录以大幅降内存）", "Current workspace: full repository index (scope top-level dirs on large monorepos to drastically cut RAM)")
		if len(scopedDirs) > 0 {
			scopeDesc = fmt.Sprintf(
				a.tr("当前工作区已聚焦 %d 个目录：%s（未选目录仍支持按需跳转与补全，不做后台全量分析）", "Scoped to %d directorie(s): %s (imports still resolve on demand without full background diagnostics)"),
				len(scopedDirs), strings.Join(scopedDirs, ", "),
			)
		}
		ui.Row(c.Key("gopls-scope-row")).Padding(10, 14).Gap(12).AlignItems(ui.Center).
			BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, a.tr("大仓库目录聚焦 (Scoped Workspace)", "Scoped Workspace Directories")).FontSize(12.5).TextColor(p.Text)
				ui.Text(c, scopeDesc).FontSize(11).TextColor(p.TextMuted)
			})
			if wincPillBtn(c, p, "gopls-scope-open", a.tr("选择聚焦目录...", "Choose Scope..."), len(scopedDirs) > 0) {
				a.openLSPScopeModal()
			}
		})

		// Row 4: Extra Excluded Directories (directoryFilters)
		if !a.lspExcludeSynced {
			a.lspExcludeInput = strings.Join(a.cfg.GoplsExcludeDirs, ", ")
			a.lspExcludeSynced = true
		}
		ui.Column(c.Key("gopls-exclude-row")).Padding(10, 14).Gap(6).FillWidth().Children(func() {
			ui.Text(c, a.tr("额外排除目录 (directoryFilters)", "Additional Excluded Directories (directoryFilters)")).FontSize(12.5).TextColor(p.Text)
			ui.Text(c, a.tr("默认已排除 .git / node_modules / dist / docs / coverage / tmp 等非源码目录，可追加逗号分隔目录名（如 gen, mock, e2e）", "Built-in filters skip .git, node_modules, dist, docs, coverage, tmp; add comma-separated dirs here (e.g. gen, mock, e2e)")).
				FontSize(11).TextColor(p.TextMuted)
			ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
				inp := ui.TextInput(c.Key("gopls-exclude-input"), &a.lspExcludeInput).Grow(1).
					Placeholder(a.tr("例如：gen, mock, proto/gen", "e.g. gen, mock, proto/gen"))
				applyExcludes := func() {
					dirs := parseCommaDirList(a.lspExcludeInput)
					a.cfg.GoplsExcludeDirs = dirs
					a.lspExcludeInput = strings.Join(dirs, ", ")
					a.persistSettings()
					a.reconfigureLSPs()
					if a.eng != nil {
						a.eng.RestartLSP("go")
					}
					a.notifyToast(
						a.tr("已更新 gopls 排除目录", "Updated gopls Excluded Directories"),
						a.tr("已重启 gopls 应用新的 directoryFilters", "Restarted gopls to apply updated directoryFilters"),
						"info",
					)
				}
				if inp.Submitted() {
					applyExcludes()
				}
				if wincPillBtn(c, p, "gopls-exclude-apply", a.tr("应用并重启", "Apply & Restart"), false) {
					applyExcludes()
				}
			})
		})
	})

	a.settingsToolchainCard(c, p)

	settingsCard(c, p, a.tr("语言服务器通用策略", "Language Server Policy"), func() {
		a.settingsSwitchRow(c, p, "go-mod", a.tr("Go vendor 不一致时自动降级 -mod=readonly", "Auto fallback -mod=readonly"), a.tr("无缝打开带过期 vendor/ 的 Go 仓库", "Open Go repos with stale vendor/ seamlessly"), &a.cfg.AutoModReadonly, false)
		cmdClick := "⌘Click"
		if ui.Cmd == ui.Ctrl {
			cmdClick = "Ctrl+Click"
		}
		a.settingsSwitchRow(c, p, "go-impl", a.tr("Go 接口智能直达具体实现", "Smart Jump to Go Implementation"), fmt.Sprintf(a.tr("%s / %s 命中的是 Go interface 时自动跳过接口层直达唯一生产实现", "Jump directly from interface methods to concrete implementation (%s / %s)"), a.shortcutHint(keymap.ActionGotoDeclaration), cmdClick), &a.cfg.SmartJumpImpl, false)
		a.settingsSwitchRow(c, p, "go-inlay", a.tr("行内参数名与类型提示 (LSP Inlay Hints)", "LSP Inlay Hints"), a.tr("对 Go / TypeScript / Rust / Python / Java 等支持 Inlay Hints 的 LSP 生效", "Enable inline parameter and type hints across LSPs"), &a.cfg.InlayHints, false)
		a.settingsSwitchRow(c, p, "go-errlens", a.tr("行尾内联编译报错提示 (Error Lens)", "Inline Error Lens"), fmt.Sprintf(a.tr("直接在报错行尾渲染错误摘要，配合 %s / %s 快速跳转", "Render diagnostics inline at line ends (%s / %s to jump)"), a.shortcutHint(keymap.ActionNextError), a.shortcutHint(keymap.ActionPrevError)), &a.cfg.ErrorLens, false)
		a.settingsSwitchRow(c, p, "go-fmt", a.tr("保存时自动格式化与整理 imports", "Format & Organize Imports on Save"), fmt.Sprintf(a.tr("对所有已就绪的语言服务器生效（%s）", "Apply formatting on save for active LSP servers (%s)"), keymap.DisplayStroke("⌘S")), &a.cfg.FmtOnSave, true)
	})

	// Multi-language LSP live status & enable/disable dashboard
	settingsCard(c, p, a.tr("多语言 LSP 路由（内置 Go / TS / Python / Rust / Java + 自定义）", "Multi-Language LSP Routing"), func() {
		// Managed LSP directory hint banner
		ui.Row(c.Key("lsp-managed-info")).Padding(7, 14).Gap(6).AlignItems(ui.Center).
			Background(p.GroupBg.Alpha(0.55)).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			theme.DrawIcon(c, theme.IconFolder, 11, p.TextDim)
			ui.Textf(c, a.tr("托管目录：%s（一键安装隔离存放，不污染系统环境）", "Managed dir: %s (1-click installs are isolated here)"),
				lsp.ManagedRootDir()).FontSize(10.5).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		})

		stateByKey := make(map[string]struct {
			name      string
			cmd       string
			args      []string
			installed bool
			status    string
		})
		for _, st := range a.eng.LSPServerStates() {
			stateByKey[st.Key] = struct {
				name      string
				cmd       string
				args      []string
				installed bool
				status    string
			}{st.Name, st.Command, st.Args, st.Installed, st.Status}
		}

		type lspRowItem struct {
			key        string
			title      string
			cmd        string
			cmdLine    string
			enabled    bool
			installed  bool
			managed    bool
			canInstall bool
			installTip string
			installing bool
			installMsg string
			installErr string
			isCustom   bool
			starting   bool
			status     string
			dotCol     ui.Color
		}
		var rows []lspRowItem
		builtinKeys := make(map[string]bool)
		for _, pr := range lsp.BuiltinPresets() {
			builtinKeys[pr.LanguageID] = true
			ov, hasOv := a.cfg.LSPServers[pr.LanguageID]
			enabled := !hasOv || ov.Enabled == nil || *ov.Enabled
			cmd := pr.Candidates[0].Command
			args := pr.Candidates[0].Args
			status := "disabled"
			installed := false
			if st, ok := stateByKey[pr.LanguageID]; ok {
				cmd = st.cmd
				args = st.args
				status = st.status
				installed = st.installed
			} else if enabled {
				installed = lsp.ResolveBinary(cmd) != ""
				status = "idle"
			}
			// Re-check live binary resolution in case a managed install just finished.
			if !installed && lsp.ResolveBinary(cmd) != "" {
				installed = true
			}
			managed := lsp.IsManagedBinary(cmd)
			instRun, instMsg, _, instErr := a.lspInstallSnapshot(pr.LanguageID)
			cmdLine := strings.TrimSpace(cmd + " " + strings.Join(args, " "))
			if enabled && !installed && status == "idle" {
				status = a.tr("未检测到 ", "Missing ") + cmd
			}
			dotCol := p.TextDim
			starting := false
			if instRun {
				dotCol = p.Accent
				starting = true
				if instMsg != "" {
					status = instMsg
				} else {
					status = a.tr("正在安装…", "Installing…")
				}
			} else if !enabled {
				dotCol = p.TextDim
			} else if strings.Contains(status, "ready") {
				dotCol = p.Success
			} else if strings.Contains(status, "start") || strings.Contains(status, "index") {
				dotCol = p.Warning
				starting = true
			} else if !installed || isLSPErrorStatus(status) {
				dotCol = p.Error
			}
			installTip := a.tr(pr.Install.SummaryZh, pr.Install.SummaryEn)
			canInstall := pr.Install.Supported && (!hasOv || strings.TrimSpace(ov.Command) == "")
			rows = append(rows, lspRowItem{
				key:        pr.LanguageID,
				title:      pr.DisplayName,
				cmd:        cmd,
				cmdLine:    cmdLine,
				enabled:    enabled,
				installed:  installed,
				managed:    managed,
				canInstall: canInstall,
				installTip: installTip,
				installing: instRun,
				installMsg: instMsg,
				installErr: instErr,
				starting:   starting,
				status:     status,
				dotCol:     dotCol,
			})
		}

		var customKeys []string
		for k := range a.cfg.LSPServers {
			if !builtinKeys[k] {
				customKeys = append(customKeys, k)
			}
		}
		sort.Strings(customKeys)
		for _, k := range customKeys {
			ov := a.cfg.LSPServers[k]
			enabled := ov.Enabled == nil || *ov.Enabled
			cmd := ov.Command
			args := ov.Args
			status := "disabled"
			installed := lsp.ResolveBinary(cmd) != ""
			if st, ok := stateByKey[k]; ok {
				status = st.status
				installed = st.installed
			} else if enabled {
				status = "idle"
			}
			dotCol := p.TextDim
			starting := false
			if enabled && strings.Contains(status, "ready") {
				dotCol = p.Success
			} else if enabled && (strings.Contains(status, "start") || strings.Contains(status, "index")) {
				dotCol = p.Warning
				starting = true
			} else if enabled && (!installed || isLSPErrorStatus(status)) {
				dotCol = p.Error
			}
			rows = append(rows, lspRowItem{
				key:       k,
				title:     strings.ToUpper(k) + a.tr(" (自定义)", " (Custom)"),
				cmd:       cmd,
				cmdLine:   strings.TrimSpace(cmd + " " + strings.Join(args, " ")),
				enabled:   enabled,
				installed: installed,
				isCustom:  true,
				starting:  starting,
				status:    status,
				dotCol:    dotCol,
			})
		}

		for i, item := range rows {
			it := item
			wrap := ui.Column(c.Key("lsprow:" + it.key)).FillWidth()
			if i < len(rows)-1 {
				wrap.BorderWidth(0, 0, 1, 0).BorderColor(p.Border)
			}
			wrap.Children(func() {
				ui.Row(c).Padding(9, 14).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
					if it.starting {
						spCol := p.Warning
						if it.installing {
							spCol = p.Accent
						}
						wincSpinner(c, 10, spCol)
					} else {
						ui.Box(c).Width(7).Height(7).Radius(3.5).Background(it.dotCol)
					}
					ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
						ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
							ui.Text(c, it.title).FontSize(12).Bold().TextColor(p.Text).SingleLine()
							if it.managed {
								ui.Row(c).Height(16).Padding(0, 5).Center().Radius(3).Background(p.Accent.Alpha(0.14)).Shrink(0).Children(func() {
									ui.Text(c, a.tr("托管", "Managed")).FontSize(9.5).Bold().TextColor(p.Accent).SingleLine()
								})
							}
						})
						ui.Text(c, it.cmdLine).FontSize(10.5).TextColor(p.TextMuted).SingleLine().Ellipsis("…")
					})
					statusTip := it.status
					if isLSPErrorStatus(it.status) {
						statusTip = it.status + "\n" + a.tr("可在底部「日志 / Logs」面板查看详细错误", "Open the bottom Logs panel for detailed diagnostics")
					}
					ui.Text(c, it.status).FontSize(10.5).TextColor(it.dotCol).MaxWidth(165).SingleLine().Ellipsis("…").Tooltip(statusTip)

					if it.installing {
						if wincPillBtn(c, p, "lsp-cancel:"+it.key, a.tr("取消", "Cancel"), false) {
							a.cancelManagedLSPInstall(it.key)
						}
					} else if !it.installed && it.canInstall {
						installBtn := ui.Row(c.Key("lsp-install:"+it.key)).Height(24).Padding(0, 10).Center().
							Radius(5).Background(p.Accent).Shrink(0).Cursor(ui.CursorPointer).Tooltip(it.installTip)
						if installBtn.Hovered() {
							installBtn.Background(p.Accent.Alpha(0.86))
						}
						installBtn.Children(func() {
							ui.Text(c, a.tr("一键安装", "Install")).FontSize(11).Bold().TextColor(p.OnAccent).SingleLine()
						})
						if installBtn.Clicked() {
							a.startManagedLSPInstall(it.key)
						}
					} else if it.enabled {
						if wincPillBtn(c, p, "lsp-start:"+it.key, a.tr("启动", "Start"), false) {
							key := it.key
							eng := a.eng
							if eng != nil && !a.winClosed.Load() {
								go func() {
									ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
									defer cancel()
									err := eng.StartLSPByKey(ctx, key)
									a.postUI(func() {
										if a.eng != eng {
											return
										}
										if err != nil {
											a.statusMsg = fmt.Sprintf("启动 %s LSP 失败: %v", key, err)
										} else {
											a.statusMsg = fmt.Sprintf("已启动 %s LSP", key)
										}
									})
								}()
							}
						}
						if it.managed {
							if wincIconBtn(c, p, "lsp-uninst:"+it.key, theme.IconClose, 20, false, false, a.tr("卸载 Gode 托管版本", "Uninstall Gode-Managed Server")) {
								a.uninstallManagedLSP(it.key)
							}
						}
					}
					toggleLbl := a.tr("禁用", "Disable")
					if !it.enabled {
						toggleLbl = a.tr("启用", "Enable")
					}
					if wincPillBtn(c, p, "lsp-tog:"+it.key, toggleLbl, false) {
						if a.cfg.LSPServers == nil {
							a.cfg.LSPServers = map[string]config.LSPServerSetting{}
						}
						ov := a.cfg.LSPServers[it.key]
						next := !it.enabled
						ov.Enabled = &next
						a.cfg.LSPServers[it.key] = ov
						a.persistSettings()
					}
					if it.isCustom {
						if wincIconBtn(c, p, "lsp-del:"+it.key, theme.IconClose, 20, false, false, a.tr("删除自定义 LSP", "Delete Custom LSP")) {
							delete(a.cfg.LSPServers, it.key)
							a.persistSettings()
						}
					}
				})
				if !it.installing && it.installErr != "" {
					ui.Row(c.Key("lsperr:"+it.key)).Padding(0, 14, 8, 29).FillWidth().Children(func() {
						ui.Textf(c, a.tr("安装失败：%s", "Install failed: %s"), it.installErr).
							FontSize(10.5).TextColor(p.Error).Grow(1).Wrap()
					})
				}
			})
		}
	})

	// Add or override custom LSP server directly into ~/.config/gode/settings.json
	settingsCard(c, p, a.tr("添加 / 覆盖自定义 LSP（同步写入 settings.json 的 lsp_servers）", "Add / Override Custom LSP"), func() {
		ui.Column(c).Padding(10, 14).Gap(8).FillWidth().Children(func() {
			ui.Row(c).Gap(6).FillWidth().Children(func() {
				ui.TextInput(c.Key("lsp-add-lang"), &a.lspCustomLang).Width(115).Placeholder(a.tr("语言 (如 java / zig)", "Lang (java / zig)"))
				ui.TextInput(c.Key("lsp-add-cmd"), &a.lspCustomCmd).Grow(1).Placeholder(a.tr("可执行命令 (如 jdtls / clangd / zls)", "Command (jdtls / clangd / zls)"))
			})
			ui.Row(c).Gap(6).FillWidth().Children(func() {
				ui.TextInput(c.Key("lsp-add-args"), &a.lspCustomArgs).Grow(1).Placeholder(a.tr("参数，空格分隔 (如 --stdio)", "Args (e.g. --stdio)"))
				ui.TextInput(c.Key("lsp-add-exts"), &a.lspCustomExts).Width(150).Placeholder(a.tr("扩展名 (如 .zig,.zon)", "Exts (.zig,.zon)"))
				if wincPillBtn(c, p, "lsp-add-save", a.tr("保存配置", "Save"), true) {
					langKey := strings.ToLower(strings.TrimSpace(a.lspCustomLang))
					cmdStr := strings.TrimSpace(a.lspCustomCmd)
					if langKey == "" || cmdStr == "" {
						a.lspCustomErr = a.tr("请填写语言 ID 和可执行命令", "Language ID and command are required")
					} else {
						if a.cfg.LSPServers == nil {
							a.cfg.LSPServers = map[string]config.LSPServerSetting{}
						}
						enabled := true
						ov := config.LSPServerSetting{
							Enabled: &enabled,
							Command: cmdStr,
						}
						if fields := strings.Fields(a.lspCustomArgs); len(fields) > 0 {
							ov.Args = fields
						}
						if rawExts := strings.TrimSpace(a.lspCustomExts); rawExts != "" {
							for _, part := range strings.Split(rawExts, ",") {
								if ext := strings.TrimSpace(part); ext != "" {
									ov.Extensions = append(ov.Extensions, ext)
								}
							}
						}
						a.cfg.LSPServers[langKey] = ov
						a.lspCustomLang = ""
						a.lspCustomCmd = ""
						a.lspCustomArgs = ""
						a.lspCustomExts = ""
						a.lspCustomErr = ""
						a.persistSettings()
						a.statusMsg = a.tr("已保存并热重载 LSP 配置: ", "Saved & reloaded LSP: ") + langKey
					}
				}
			})
			if a.lspCustomErr != "" {
				ui.Text(c, a.lspCustomErr).FontSize(11).TextColor(p.Error)
			}
		})
	})
}

const toolchainDebounceDelay = 450 * time.Millisecond

func (a *App) cancelToolchainDebounceTimer() {
	a.syncMu.Lock()
	if a.toolchainDebounceTimer != nil {
		a.toolchainDebounceTimer.Stop()
		a.toolchainDebounceTimer = nil
	}
	a.syncMu.Unlock()
}

func (a *App) scheduleToolchainApply() {
	a.toolchainDirty = true
	a.syncMu.Lock()
	if a.toolchainDebounceTimer != nil {
		a.toolchainDebounceTimer.Stop()
	}
	var t *time.Timer
	t = time.AfterFunc(toolchainDebounceDelay, func() {
		a.postUI(func() {
			a.syncMu.Lock()
			if a.toolchainDebounceTimer == t {
				a.toolchainDebounceTimer = nil
			}
			a.syncMu.Unlock()
			if !a.toolchainDirty {
				return
			}
			a.commitToolchainSettings(false)
		})
	})
	a.toolchainDebounceTimer = t
	a.syncMu.Unlock()
}

func (a *App) flushPendingToolchainApply() {
	a.cancelToolchainDebounceTimer()
	if !a.toolchainDirty {
		return
	}
	a.commitToolchainSettings(false)
}

func (a *App) commitToolchainSettings(notify bool) {
	a.cancelToolchainDebounceTimer()
	a.toolchainDirty = false
	if notify {
		a.cfg.GoProxy = strings.TrimSpace(a.cfg.GoProxy)
		a.cfg.GoPrivate = strings.TrimSpace(a.cfg.GoPrivate)
		a.cfg.GoRootOverride = strings.TrimSpace(a.cfg.GoRootOverride)
		a.cfg.MavenSettingsPath = strings.TrimSpace(a.cfg.MavenSettingsPath)
		a.cfg.MavenRepoLocal = strings.TrimSpace(a.cfg.MavenRepoLocal)
		a.cfg.JavaHomeOverride = strings.TrimSpace(a.cfg.JavaHomeOverride)
	}
	a.persistSettings()
	a.syncDepsToolchainEnv()
	a.reconfigureLSPs()
	a.invalidateExternalLibraries(true)
	a.refreshDepsModules(true)
	if notify {
		a.statusMsg = a.tr("已保存并同步构建与依赖工具链配置", "Saved & synced build toolchain settings")
		a.notifyToast(
			a.tr("工具链配置已生效", "Toolchain Settings Saved"),
			a.tr("已更新 Go / Maven 工具链环境并写入配置", "Updated Go / Maven toolchain overrides and saved settings"),
			"success",
		)
	}
}

func (a *App) settingsToolchainCard(c *ui.Context, p theme.Palette) {
	settingsCard(c, p, a.tr("构建与依赖工具链 (Build Systems & Toolchains)", "Build Systems & Toolchains"), func() {
		type toolchainField struct {
			key         string
			label       string
			inputLabel  string
			placeholder string
			val         *string
		}
		fields := []toolchainField{
			{
				key:         "tc-goproxy",
				label:       "GOPROXY",
				inputLabel:  a.tr("GOPROXY 输入", "GOPROXY Input"),
				placeholder: a.tr("如 https://goproxy.cn,direct", "e.g. https://goproxy.cn,direct"),
				val:         &a.cfg.GoProxy,
			},
			{
				key:         "tc-goprivate",
				label:       "GOPRIVATE",
				inputLabel:  a.tr("GOPRIVATE 输入", "GOPRIVATE Input"),
				placeholder: a.tr("如 corp.example.com/*", "e.g. corp.example.com/*"),
				val:         &a.cfg.GoPrivate,
			},
			{
				key:         "tc-goroot",
				label:       "GOROOT",
				inputLabel:  a.tr("GOROOT 输入", "GOROOT Input"),
				placeholder: a.tr("留空自动检测", "Leave empty to auto-detect"),
				val:         &a.cfg.GoRootOverride,
			},
			{
				key:         "tc-maven-settings",
				label:       "Maven settings.xml",
				inputLabel:  a.tr("Maven settings.xml 输入", "Maven settings.xml Input"),
				placeholder: a.tr("默认 ~/.m2/settings.xml", "Default ~/.m2/settings.xml"),
				val:         &a.cfg.MavenSettingsPath,
			},
			{
				key:         "tc-maven-repo",
				label:       a.tr("Maven 本地仓库", "Maven Local Repo"),
				inputLabel:  a.tr("Maven 本地仓库 输入", "Maven Local Repo Input"),
				placeholder: a.tr("留空使用 settings.xml", "Leave empty to use settings.xml"),
				val:         &a.cfg.MavenRepoLocal,
			},
			{
				key:         "tc-java-home",
				label:       "JAVA_HOME",
				inputLabel:  a.tr("JAVA_HOME 输入", "JAVA_HOME Input"),
				placeholder: a.tr("留空自动检测", "Leave empty to auto-detect"),
				val:         &a.cfg.JavaHomeOverride,
			},
		}

		for _, f := range fields {
			fld := f
			ui.Row(c.Key("tc-row:"+fld.key)).Padding(8, 14).Gap(10).AlignItems(ui.Center).FillWidth().
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				ui.Text(c, fld.label).FontSize(12).TextColor(p.Text).Width(130).Shrink(0).SingleLine()
				inp := ui.TextInput(c.Key(fld.key), fld.val).Grow(1).
					Label(fld.inputLabel).Placeholder(fld.placeholder)
				if inp.Submitted() {
					a.commitToolchainSettings(true)
				} else if inp.Changed() {
					a.scheduleToolchainApply()
				}
			})
		}

		ui.Row(c.Key("tc-footer")).Padding(9, 14).Gap(10).AlignItems(ui.Center).FillWidth().Children(func() {
			ui.Text(c, a.tr("覆盖的环境变量将自动应用于语言服务器 (LSP)、依赖图解析、构建任务与外部库加载", "Overrides apply automatically to language servers (LSP), dependency graph loading, build actions, and external libraries")).
				FontSize(10.5).TextColor(p.TextMuted).Grow(1).MinWidth(0).Wrap()
			if wincPillBtn(c, p, "tc-apply-btn", a.tr("保存并应用", "Save & Apply"), true) {
				a.commitToolchainSettings(true)
			}
		})
	})
}

func isLSPErrorStatus(status string) bool {
	s := strings.ToLower(strings.TrimSpace(status))
	return strings.HasPrefix(s, "error") ||
		strings.HasPrefix(s, "failed") ||
		s == "disconnected" ||
		strings.Contains(s, "unavailable") ||
		strings.Contains(s, "not installed")
}

type lspInstallTask struct {
	running bool
	stage   string
	message string
	percent float32
	err     string
	cancel  context.CancelFunc
}

func (a *App) lspInstallSnapshot(langKey string) (running bool, msg string, pct float32, errStr string) {
	a.lspInstallMu.Lock()
	defer a.lspInstallMu.Unlock()
	t := a.lspInstalls[langKey]
	if t == nil {
		return false, "", 0, ""
	}
	return t.running, t.message, t.percent, t.err
}

func (a *App) startManagedLSPInstall(langKey string) {
	langKey = strings.ToLower(strings.TrimSpace(langKey))
	if langKey == "" || a.winClosed.Load() {
		return
	}
	a.lspInstallMu.Lock()
	if a.lspInstalls == nil {
		a.lspInstalls = make(map[string]*lspInstallTask)
	}
	if cur := a.lspInstalls[langKey]; cur != nil && cur.running {
		a.lspInstallMu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	task := &lspInstallTask{
		running: true,
		stage:   "checking",
		message: a.tr("准备安装…", "Preparing install…"),
		percent: -1,
		cancel:  cancel,
	}
	a.lspInstalls[langKey] = task
	installFn := a.lspInstallFunc
	if installFn == nil {
		installFn = lsp.InstallServer
	}
	a.lspInstallMu.Unlock()

	if a.eng != nil {
		a.eng.Log("info", "LSP Installer", fmt.Sprintf("开始安装 %s 语言服务器到托管目录", langKey), lsp.ManagedRootDir())
	}

	run := func(publish func(func())) {
		defer cancel()
		res, err := installFn(ctx, langKey, func(prog lsp.InstallProgress) {
			a.lspInstallMu.Lock()
			if cur := a.lspInstalls[langKey]; cur == task {
				cur.stage = prog.Stage
				cur.message = prog.Message
				cur.percent = prog.Percent
			}
			a.lspInstallMu.Unlock()
			publish(func() {})
		})

		publish(func() {
			a.lspInstallMu.Lock()
			if cur := a.lspInstalls[langKey]; cur == task {
				cur.running = false
				cur.cancel = nil
				if err != nil {
					if errors.Is(err, context.Canceled) {
						cur.err = ""
						cur.message = a.tr("已取消安装", "Install cancelled")
					} else {
						cur.err = err.Error()
						cur.message = ""
					}
				} else {
					cur.err = ""
					cur.percent = 1
					cur.message = a.tr("已安装", "Installed")
				}
			}
			a.lspInstallMu.Unlock()

			if err != nil {
				if errors.Is(err, context.Canceled) {
					a.statusMsg = fmt.Sprintf(a.tr("已取消安装 %s 语言服务器", "Cancelled %s LSP install"), langKey)
					return
				}
				if a.eng != nil {
					a.eng.Log("error", "LSP Installer", fmt.Sprintf("安装 %s 语言服务器失败", langKey), err.Error())
				}
				a.statusMsg = fmt.Sprintf(a.tr("安装 %s LSP 失败: %v", "Failed to install %s LSP: %v"), langKey, err)
				a.notifyToast(a.tr("LSP 安装失败", "LSP Install Failed"), err.Error(), "error")
				return
			}

			// Reload LSP configs so Engine picks up the newly installed managed binary immediately.
			if a.eng != nil {
				a.eng.ConfigureLSPs(a.cfg.BuildLSPConfigs())
				detail := res.BinaryPath
				if res.RuntimeInfo != "" {
					detail += " (" + res.RuntimeInfo + ")"
				}
				a.eng.Log("info", "LSP Installer", fmt.Sprintf("已安装 %s 语言服务器 (%s)", langKey, res.BinaryName), detail)
			}
			a.statusMsg = fmt.Sprintf(a.tr("已安装 %s (%s)，正在启动…", "Installed %s (%s), starting…"), langKey, res.BinaryName)
			a.notifyToast(a.tr("语言服务器安装成功", "LSP Installed"), fmt.Sprintf("%s (%s)", langKey, res.BinaryName), "success")

			// Auto-start the newly installed LSP in the background if enabled.
			if eng := a.eng; eng != nil {
				ov, hasOv := a.cfg.LSPServers[langKey]
				if !hasOv || ov.Enabled == nil || *ov.Enabled {
					startLSP := func(pub func(func())) {
						startCtx, startCancel := context.WithTimeout(context.Background(), 90*time.Second)
						defer startCancel()
						startErr := eng.StartLSPByKey(startCtx, langKey)
						pub(func() {
							if a.eng != eng {
								return
							}
							if startErr != nil {
								a.statusMsg = fmt.Sprintf(a.tr("启动 %s LSP 失败: %v", "Start %s LSP failed: %v"), langKey, startErr)
							} else {
								a.statusMsg = fmt.Sprintf(a.tr("已安装并启动 %s 语言服务器", "Installed & started %s LSP"), langKey)
							}
						})
					}
					if a.isHeadless() {
						startLSP(func(fn func()) { fn() })
					} else if !a.winClosed.Load() {
						go startLSP(a.postUI)
					}
				}
			}
		})
	}
	if a.isHeadless() {
		run(func(fn func()) { fn() })
		return
	}
	go run(a.postUI)
}

func (a *App) cancelManagedLSPInstall(langKey string) {
	a.lspInstallMu.Lock()
	if cur := a.lspInstalls[langKey]; cur != nil && cur.cancel != nil {
		cur.cancel()
	}
	a.lspInstallMu.Unlock()
}

func (a *App) uninstallManagedLSP(langKey string) {
	if err := lsp.UninstallManagedServer(langKey); err != nil {
		a.statusMsg = fmt.Sprintf(a.tr("卸载 %s 托管 LSP 失败: %v", "Uninstall managed %s LSP failed: %v"), langKey, err)
		return
	}
	a.lspInstallMu.Lock()
	delete(a.lspInstalls, langKey)
	a.lspInstallMu.Unlock()
	if a.eng != nil {
		a.eng.ConfigureLSPs(a.cfg.BuildLSPConfigs())
		a.eng.Log("info", "LSP Installer", fmt.Sprintf("已卸载 Gode 托管的 %s 语言服务器", langKey), "")
	}
	a.statusMsg = fmt.Sprintf(a.tr("已卸载托管版 %s 语言服务器", "Uninstalled managed %s LSP"), langKey)
}

func (a *App) settingsGitPage(c *ui.Context, p theme.Palette) {
	settingsCard(c, p, a.tr("同步与拉取策略 (Sync & Pull)", "Sync & Pull"), func() {
		a.settingsSegRow(c, p, "git-pull-strategy",
			a.tr("默认拉取更新策略", "Default Pull Strategy"),
			a.tr("执行 Git Pull 遇到本地与远程分支分叉时的默认处理方式（可随时在拉取菜单中覆盖）", "Default reconciliation when local and remote branches diverge during Git Pull (overridable from Pull menu)"),
			a.cfg.EffectiveGitPullStrategy(),
			[]wincSegOption{
				{Value: "ask", Label: a.tr("分叉时询问 (推荐)", "Ask on Diverge")},
				{Value: "merge", Label: a.tr("合并 (Merge)", "Merge")},
				{Value: "rebase", Label: a.tr("变基 (Rebase)", "Rebase")},
				{Value: "ff-only", Label: a.tr("仅快进 (FF)", "FF-Only")},
			},
			true,
			func(v string) {
				a.cfg.GitPullStrategy = v
				a.persistSettings()
			},
		)
	})

	settingsCard(c, p, a.tr("远程自动同步 (Auto Fetch)", "Automatic Remote Fetch"), func() {
		prevAutoFetch := a.cfg.GitAutoFetch
		a.settingsSwitchRow(c, p, "git-autofetch",
			a.tr("后台定时自动 Fetch", "Background Auto-Fetch"),
			a.tr("定时静默执行 git fetch --all --prune，仅刷新远程分支与落后角标（不弹 Toast 打扰）", "Periodically run silent git fetch --all --prune in background to refresh remote branches & behind counts without toasts"),
			&a.cfg.GitAutoFetch, !a.cfg.GitAutoFetch)
		if a.cfg.GitAutoFetch != prevAutoFetch {
			a.scheduleGitAutoFetch()
		}
		if a.cfg.GitAutoFetch {
			curSec := strconv.Itoa(a.cfg.EffectiveGitAutoFetchIntervalSec())
			a.settingsSegRow(c, p, "git-autofetch-interval",
				a.tr("自动 Fetch 间隔", "Auto-Fetch Interval"),
				a.tr("默认每 3 分钟静默检查一次远端更新（遇冲突或正在执行 Git 操作时自动跳过）", "Default every 3 minutes; automatically skipped while another Git operation or conflict is active"),
				curSec,
				[]wincSegOption{
					{Value: "60", Label: a.tr("1 分钟", "1 min")},
					{Value: "180", Label: a.tr("3 分钟", "3 min")},
					{Value: "300", Label: a.tr("5 分钟", "5 min")},
					{Value: "600", Label: a.tr("10 分钟", "10 min")},
					{Value: "900", Label: a.tr("15 分钟", "15 min")},
				},
				true,
				func(v string) {
					if sec, err := strconv.Atoi(v); err == nil && sec > 0 {
						a.cfg.GitAutoFetchIntervalSec = sec
						a.persistSettings()
						a.scheduleGitAutoFetch()
					}
				},
			)
		}
	})

	settingsCard(c, p, a.tr("Git 差异与追溯（参考 Winc / IDEA）", "Git Diff & Blame"), func() {
		diffStyle := a.cfg.DiffStyle
		if diffStyle == "inline" {
			diffStyle = "unified"
		}
		if diffStyle != "unified" {
			diffStyle = "split"
		}
		a.settingsSegRow(c, p, "git-diff-style",
			a.tr("默认 Diff 视图布局", "Default Diff Layout"),
			a.tr("并排分栏（Winc 贝塞尔丝带）或单栏统一", "Side-by-side Bezier ribbon or single-column unified"),
			diffStyle,
			[]wincSegOption{
				{Value: "split", Label: a.tr("并排分栏", "Split")},
				{Value: "unified", Label: a.tr("单栏统一", "Unified")},
			},
			false,
			func(v string) {
				a.cfg.DiffStyle = v
				if v == "unified" {
					a.diffLayout = 1
				} else {
					a.diffLayout = 0
				}
				a.persistSettings()
			},
		)
		a.settingsSwitchRow(c, p, "git-ignore-ws",
			a.tr("Diff 忽略空白变更", "Ignore Whitespace in Diff"),
			a.tr("对比差异时跳过纯缩进或行尾空格修改", "Ignore indentation and trailing whitespace changes"),
			&a.cfg.DiffIgnoreWhitespace, false)
		a.settingsSwitchRow(c, p, "git-ib",
			a.tr("行内当前行末尾显示完整 Git Blame", "Inline Git Blame"),
			a.tr("显示作者 · 时间 · 提交说明", "Show author, time and commit summary at line end"),
			&a.cfg.InlineBlame, false)
		a.settingsSwitchRow(c, p, "git-gb",
			a.tr("精简 Git Blame 提示（仅作者与时间）", "Compact Gutter Blame"),
			a.tr("开启后隐藏提交说明，仅在当前行尾显示作者与相对时间", "Show compact author and relative time only"),
			&a.cfg.GutterBlame, true)
	})

	a.settingsGitPRAuthCard(c, p)
}

func (a *App) settingsGitPRAuthCard(c *ui.Context, p theme.Palette) {
	settingsCard(c, p, a.tr("Pull Requests 与 GitHub 认证", "Pull Requests & GitHub Auth"), func() {
		ui.Column(c).FillWidth().Padding(10, 14).Gap(10).Children(func() {
			// 1. Current auto-detected auth status row
			var authSt pr.AuthStatus
			var repoLabel string
			if a.pr.repos != nil {
				if cache := a.pr.repos[a.activePRRepoRoot()]; cache != nil {
					authSt = cache.AuthStatus
					if cache.RepoRef.Owner != "" && cache.RepoRef.Repo != "" {
						repoLabel = cache.RepoRef.Owner + "/" + cache.RepoRef.Repo
					}
				}
			}

			statusDotCol := p.Warning
			statusText := a.tr("未检测到登录 — 可运行 gh auth login 或在下方添加 Token", "Not authenticated — run gh auth login or add a token below")
			if authSt.Authenticated {
				statusDotCol = p.Success
				userSuffix := ""
				if authSt.User.Login != "" {
					userSuffix = " (@" + authSt.User.Login + ")"
				}
				switch authSt.Source {
				case "gh":
					statusText = a.tr("gh CLI 已登录", "gh CLI authenticated") + userSuffix
				case "env":
					statusText = a.tr("环境变量 Token", "Environment Token") + userSuffix
				case "settings":
					statusText = a.tr("自定义 Host 凭据", "Custom Host Credentials") + userSuffix
				default:
					statusText = a.tr("已认证", "Authenticated") + userSuffix
				}
				if authSt.Host != "" {
					statusText += " · " + authSt.Host
				}
			}

			ui.Row(c.Key("pr-auth-status-row")).FillWidth().Padding(8, 10).Gap(8).AlignItems(ui.Center).
				Radius(theme.RadiusRow).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
				ui.Box(c).Width(8).Height(8).Radius(4).Background(statusDotCol).Shrink(0)
				ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
					ui.Text(c, statusText).FontSize(11.5).Bold().TextColor(p.Text).Wrap()
					if repoLabel != "" {
						ui.Text(c, a.tr("当前仓库：", "Active repo: ")+repoLabel).FontSize(10).TextColor(p.TextDim).SingleLine().Ellipsis("…")
					} else if !authSt.Authenticated && authSt.Error != "" {
						ui.Text(c, authSt.Error).FontSize(10).TextColor(p.TextDim).Wrap()
					}
				})
				if wincPillBtn(c, p, "pr-auth-refresh", a.tr("刷新检测", "Refresh"), false) {
					if a.gitRepo != nil {
						a.refreshPRList(true)
					} else {
						a.testPRHostConnection()
					}
				}
			})

			// 2. Configured GitPRHosts rows
			if len(a.cfg.GitPRHosts) > 0 {
				ui.Column(c).FillWidth().Gap(5).Children(func() {
					for idx, hc := range a.cfg.GitPRHosts {
						i := idx
						item := hc
						row := ui.Row(c.Key(fmt.Sprintf("pr-host-row-%d-%s", i, item.ID))).FillWidth().Padding(7, 10).Gap(8).
							AlignItems(ui.Center).Radius(theme.RadiusRow).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border)
						if a.pr.hostForm.EditingID != "" && a.pr.hostForm.EditingID == item.ID {
							row.BorderColor(p.Accent.Alpha(0.55))
						}
						row.Children(func() {
							ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
								ui.Row(c).Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
									ui.Text(c, item.Host).FontSize(12).Bold().TextColor(p.Text).SingleLine()
									if item.OwnerFilter != "" {
										ui.Row(c).Height(16).Padding(0, 5).Center().Radius(3).Background(p.Accent.Alpha(0.14)).Shrink(0).Children(func() {
											ui.Text(c, "@"+item.OwnerFilter).FontSize(9.5).Bold().TextColor(p.Accent).SingleLine()
										})
									}
									tokenLabel := a.tr("未设置 Token", "No Token")
									if strings.HasPrefix(item.TokenRef, "keychain:") {
										tokenLabel = "🔐 " + item.TokenRef
									} else if strings.HasPrefix(item.TokenRef, "$") {
										tokenLabel = item.TokenRef
									} else if item.TokenRef != "" {
										tokenLabel = "🔐 keychain"
									}
									ui.Text(c, tokenLabel).FontSize(10.5).TextColor(p.TextMuted).SingleLine().Ellipsis("…")
								})
								if item.APIBaseURL != "" {
									ui.Text(c, "API: "+item.APIBaseURL).FontSize(10).TextColor(p.TextDim).SingleLine().Ellipsis("…")
								}
							})
							if wincPillBtn(c, p, fmt.Sprintf("pr-host-edit-%d", i), a.tr("编辑", "Edit"), false) {
								a.pr.hostForm = prHostFormState{
									EditingID:   item.ID,
									Host:        item.Host,
									OwnerFilter: item.OwnerFilter,
									APIBaseURL:  item.APIBaseURL,
								}
								if strings.HasPrefix(item.TokenRef, "$") {
									a.pr.hostForm.TokenInput = item.TokenRef
								}
							}
							if wincDangerBtn(c, p, fmt.Sprintf("pr-host-del-%d", i), a.tr("删除", "Delete")) {
								if strings.HasPrefix(item.TokenRef, "keychain:") {
									_ = secrets.Delete(secrets.ServiceGit, item.TokenRef)
								}
								a.cfg.GitPRHosts = append(a.cfg.GitPRHosts[:i], a.cfg.GitPRHosts[i+1:]...)
								if a.pr.hostForm.EditingID == item.ID {
									a.pr.hostForm.EditingID = ""
								}
								a.persistSettings()
								a.syncPRAuthConfigs()
							}
						})
					}
				})
			}

			// 3. Compact inline form: Add / Update GitHub Host Credentials
			f := &a.pr.hostForm
			ui.Column(c.Key("pr-host-form")).FillWidth().Padding(10, 12).Gap(7).Radius(theme.RadiusBar).
				Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
				formTitle := a.tr("添加 / 更新 GitHub Host 凭据", "Add / Update GitHub Host Credentials")
				if f.EditingID != "" {
					formTitle = a.tr("更新 GitHub Host 凭据", "Update GitHub Host Credentials")
				}
				ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
					ui.Text(c, formTitle).FontSize(11.5).Bold().TextColor(p.Text).Grow(1)
					if f.EditingID != "" {
						if wincPillBtn(c, p, "pr-host-cancel-edit", a.tr("取消编辑", "Cancel Edit"), false) {
							*f = prHostFormState{}
						}
					}
				})

				fieldRow := func(key, label, placeholder string, val *string) {
					ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
						ui.Text(c, label).FontSize(11).TextColor(p.TextMuted).Width(88).Shrink(0)
						ui.TextInput(c.Key(key), val).Grow(1).Placeholder(placeholder)
					})
				}
				fieldRow("pr-host-input", "Host", "github.com / gh-personal / git.company.com", &f.Host)
				fieldRow("pr-owner-input", a.tr("Owner 过滤", "Owner Filter"), a.tr("可选，如 banmashushu 或 chowbus", "Optional, e.g. banmashushu or chowbus"), &f.OwnerFilter)
				fieldRow("pr-api-input", "API Base URL", a.tr("可选（仅 GitHub Enterprise，如 https://git.company.com/api/v3）", "Optional (GHE only, e.g. https://git.company.com/api/v3)"), &f.APIBaseURL)
				fieldRow("pr-token-input", "Token", a.tr("$GITHUB_TOKEN 或粘贴 PAT（将安全存入 macOS 钥匙串）", "$GITHUB_TOKEN or paste PAT (stored safely in OS Keychain)"), &f.TokenInput)

				if f.Err != "" {
					ui.Text(c, "✕ "+f.Err).FontSize(11).TextColor(p.Error).Wrap()
				}
				if f.TestMsg != "" {
					msgCol := p.Error
					prefix := "✕ "
					if f.TestOK {
						msgCol = p.Success
						prefix = "✓ "
					}
					ui.Text(c, prefix+f.TestMsg).FontSize(11).TextColor(msgCol).Wrap()
				}

				ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
					testLbl := a.tr("测试连接", "Test Connection")
					if f.TestRunning {
						testLbl = a.tr("测试中…", "Testing…")
					}
					if wincPillBtn(c, p, "pr-host-test", testLbl, false) && !f.TestRunning {
						a.testPRHostConnection()
					}
					ui.Box(c).Grow(1)
					if wincPillBtn(c, p, "pr-host-save", a.tr("保存凭据", "Save Credentials"), true) {
						a.savePRHostForm()
					}
				})
			})
		})
	})
}

func prHostConfigSlug(host, owner string) string {
	raw := strings.ToLower(strings.TrimSpace(host))
	if o := strings.ToLower(strings.TrimSpace(owner)); o != "" {
		raw += "-" + o
	}
	var b strings.Builder
	prevDash := false
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "github"
	}
	return slug
}

func (a *App) savePRHostForm() {
	f := &a.pr.hostForm
	f.Err = ""
	f.TestMsg = ""

	host := strings.TrimSpace(f.Host)
	owner := strings.TrimSpace(f.OwnerFilter)
	apiBase := strings.TrimSpace(f.APIBaseURL)
	tokRaw := strings.TrimSpace(f.TokenInput)
	if host == "" {
		f.Err = a.tr("请填写 Host（如 github.com、gh-personal 或 git.company.com）", "Host is required (e.g. github.com, gh-personal, or git.company.com)")
		return
	}

	existingIdx := -1
	if f.EditingID != "" {
		for i, item := range a.cfg.GitPRHosts {
			if item.ID == f.EditingID {
				existingIdx = i
				break
			}
		}
	}
	if existingIdx < 0 {
		for i, item := range a.cfg.GitPRHosts {
			if strings.EqualFold(strings.TrimSpace(item.Host), host) &&
				strings.EqualFold(strings.TrimSpace(item.OwnerFilter), owner) {
				existingIdx = i
				break
			}
		}
	}

	id := f.EditingID
	if id == "" && existingIdx >= 0 {
		id = a.cfg.GitPRHosts[existingIdx].ID
	}
	if id == "" {
		baseID := prHostConfigSlug(host, owner)
		id = baseID
		for suffix := 2; ; suffix++ {
			dup := false
			for _, item := range a.cfg.GitPRHosts {
				if item.ID == id {
					dup = true
					break
				}
			}
			if !dup {
				break
			}
			id = fmt.Sprintf("%s-%d", baseID, suffix)
		}
	}

	var tokenRef string
	if existingIdx >= 0 {
		tokenRef = a.cfg.GitPRHosts[existingIdx].TokenRef
	}
	if tokRaw != "" {
		if strings.HasPrefix(tokRaw, "$") || strings.HasPrefix(tokRaw, "keychain:") {
			tokenRef = tokRaw
		} else {
			ref, err := secrets.Save(secrets.ServiceGit, "pr:"+id, tokRaw)
			if err != nil {
				f.Err = a.tr("保存至系统钥匙串失败：", "Failed to save to OS keychain: ") + err.Error()
				return
			}
			tokenRef = ref
		}
	} else if tokenRef == "" && apiBase == "" {
		f.Err = a.tr("请输入 $ENV_VAR 或粘贴 Personal Access Token", "Enter $ENV_VAR or paste a Personal Access Token")
		return
	}

	entry := config.PRHostConfig{
		ID:          id,
		Provider:    "github",
		Host:        host,
		OwnerFilter: owner,
		APIBaseURL:  apiBase,
		TokenRef:    tokenRef,
	}
	if existingIdx >= 0 {
		a.cfg.GitPRHosts[existingIdx] = entry
	} else {
		a.cfg.GitPRHosts = append(a.cfg.GitPRHosts, entry)
	}

	a.persistSettings()
	a.syncPRAuthConfigs()
	*f = prHostFormState{
		TestOK:  true,
		TestMsg: a.tr("凭据已安全保存", "Credentials saved securely"),
	}
}

func (a *App) testPRHostConnection() {
	f := &a.pr.hostForm
	if f.TestRunning {
		return
	}
	a.syncPRAuthConfigs()
	prov := a.prProvider()
	root := a.activePRRepoRoot()
	f.TestRunning = true
	f.TestMsg = ""
	f.Err = ""

	run := func() pr.AuthStatus {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		return prov.AuthStatus(ctx)
	}
	apply := func(st pr.AuthStatus) {
		a.pr.hostForm.TestRunning = false
		if root != "" && root != "." {
			a.prRepoCacheFor(root).AuthStatus = st
		}
		if st.Authenticated {
			a.pr.hostForm.TestOK = true
			who := st.User.Login
			if who != "" {
				who = "@" + who
			} else {
				who = "OK"
			}
			host := st.Host
			if host == "" {
				host = "github.com"
			}
			a.pr.hostForm.TestMsg = fmt.Sprintf(a.tr("连接成功：%s (%s · %s)", "Connected: %s (%s · %s)"), who, host, st.Source)
		} else {
			a.pr.hostForm.TestOK = false
			if st.Error != "" {
				a.pr.hostForm.TestMsg = st.Error
			} else {
				a.pr.hostForm.TestMsg = a.tr("未检测到有效 GitHub 凭据", "No valid GitHub credentials found")
			}
		}
	}

	if a.isHeadless() {
		apply(run())
		return
	}
	if a.winClosed.Load() {
		a.pr.hostForm.TestRunning = false
		return
	}
	go func() {
		st := run()
		a.postUI(func() { apply(st) })
	}()
}

func (a *App) settingsModulesPage(c *ui.Context, p theme.Palette) {
	type modSpec struct {
		id     string
		zhName string
		enName string
		zhDesc string
		enDesc string
	}
	mods := []modSpec{
		{
			id:     "git",
			zhName: "Git 版本控制",
			enName: "Git Version Control",
			zhDesc: "侧栏变更管理、全宽 Git Log、分栏 Diff 审阅、Worktree 与 IDEA 三方合并",
			enDesc: "Git sidebar, full-width Git Log, Bezier diff, worktrees, and 3-way merge",
		},
		{
			id:     "terminal",
			zhName: "内置终端",
			enName: "Embedded Terminal",
			zhDesc: "多标签 Ghostty 终端、分屏会话、Python .venv 自动激活与 Shell 集成",
			enDesc: "Multi-session Ghostty terminal, split panes, and shell integration",
		},
		{
			id:     "lsp",
			zhName: "多语言 LSP",
			enName: "Multi-Language LSP",
			zhDesc: "自动驱动 Go / TypeScript / Python / Rust / Java 与自定义语言服务器",
			enDesc: "Completions, diagnostics, go-to-impl, and refactoring across languages",
		},
		{
			id:     "debug",
			zhName: "调试器 (DAP)",
			enName: "Debugger (DAP)",
			zhDesc: "内置 Delve 断点、调用栈、变量树、实时求值与行尾 Inline Values",
			enDesc: "Delve breakpoints, call stack, variables, eval, and inline debug values",
		},
		{
			id:     "mcp",
			zhName: "Passenger MCP",
			enName: "Passenger MCP",
			zhDesc: "AI Agent 原生 MCP 网关、调用监控日志与高危写操作审批拦截",
			enDesc: "AI-native MCP gateway, live tool telemetry, and write approval guard",
		},
	}

	settingsCard(c, p, a.tr("功能模块开关（按需启用或停用，实时持久化）", "Feature Modules"), func() {
		for idx, m := range mods {
			mod := m
			last := idx == len(mods)-1
			bw := float32(1)
			if last {
				bw = 0
			}
			title := a.tr(mod.zhName, mod.enName)
			desc := a.tr(mod.zhDesc, mod.enDesc)
			prev := a.cfg.ModuleEnabled(mod.id)
			enabled := prev
			ui.Row(c.Key("modrow:"+mod.id)).Padding(10, 14).Gap(12).AlignItems(ui.Center).
				BorderWidth(0, 0, bw, 0).BorderColor(p.Border).Children(func() {
				ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
					ui.Text(c, title).FontSize(12.5).TextColor(p.Text)
					ui.Text(c, desc).FontSize(11).TextColor(p.TextMuted)
				})
				sw := ui.Switch(c.Key("modsw:"+mod.id), &enabled).Label(title)
				sw.OnClick(func() {
					a.cfg.SetModuleEnabled(mod.id, enabled)
					a.persistSettings()
					if mod.id == "git" {
						a.scheduleGitAutoFetch()
					}
				})
			})
			if enabled != prev {
				a.cfg.SetModuleEnabled(mod.id, enabled)
				a.persistSettings()
				if mod.id == "git" {
					a.scheduleGitAutoFetch()
				}
			}
		}
	})
}

func (a *App) settingsMCPPage(c *ui.Context, p theme.Palette) {
	// 1. Unified Auto-Discovered Local Coding CLIs (Claude Code native + ACP CLIs: Antigravity, Codex, Cursor, OpenCode, Gemini, *-acp)
	// P1-6: Never auto-probe local CLIs during view build; scanning is strictly user-initiated via ai-set-scan-cli.
	settingsCard(c, p, a.tr("本机 Coding CLI（自动发现）", "Local Coding CLIs (Auto-Discovered)"), func() {
		ui.Column(c).FillWidth().Padding(10, 14).Gap(8).Children(func() {
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
				ui.Text(c, a.tr(
					"自动发现本机 Claude Code、Antigravity (agy)、Codex (codex-acp)、Cursor、OpenCode、Gemini 及 *-acp，自动挂载 Gode MCP 与审阅保护。",
					"Auto-discovers local Claude Code, Antigravity (agy), Codex (codex-acp), Cursor, OpenCode, Gemini & *-acp with Gode MCP.",
				)).FontSize(11).TextColor(p.TextMuted).Grow(1).Wrap()
				scanLbl := a.tr("重新扫描", "Rescan")
				if !a.ai.claudeChecked && !a.ai.acpChecked {
					scanLbl = a.tr("扫描本机 CLI", "Scan Local CLIs")
				}
				if a.ai.claudeChecking || a.ai.acpChecking {
					scanLbl = a.tr("扫描中…", "Scanning…")
				}
				if wincPillBtn(c, p, "ai-set-scan-cli", scanLbl, false) {
					a.triggerSettingsCLIProbe(true)
				}
				if wincPillBtn(c, p, "ai-set-add-acp", a.tr("+ 自定义", "+ Custom"), false) {
					a.ai.acpCustomOpen = !a.ai.acpCustomOpen
					a.ai.acpCustomErr = ""
				}
			})

			if !a.ai.claudeChecked && !a.ai.acpChecked && !a.ai.claudeChecking && !a.ai.acpChecking {
				ui.Text(c, a.tr(
					"点击「扫描本机 CLI」检测已安装的 Claude / Codex / ACP 适配器",
					"Click \"Scan Local CLIs\" to detect installed Claude / Codex / ACP adapters",
				)).FontSize(10.5).TextColor(p.TextDim).Wrap()
			}

			// Inline Custom ACP CLI Form
			if a.ai.acpCustomOpen {
				ui.Column(c.Key("ai-set-custom-acp-form")).FillWidth().Padding(8, 10).Gap(6).
					Radius(theme.RadiusRow).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
					ui.Row(c).FillWidth().Gap(6).Children(func() {
						ui.TextInput(c.Key("ai-acp-cname"), &a.ai.acpCustomName).Width(150).
							Placeholder(a.tr("显示名称 (如 MyAgent)", "Display Name"))
						ui.TextInput(c.Key("ai-acp-ccmd"), &a.ai.acpCustomCmd).Grow(1).
							Placeholder(a.tr("可执行文件或路径 (如 my-agent)", "Binary or path"))
					})
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						ui.TextInput(c.Key("ai-acp-cargs"), &a.ai.acpCustomArgs).Grow(1).
							Placeholder(a.tr("ACP 启动参数，空格分隔 (如 acp --stdio)", "ACP args (e.g. acp --stdio)"))
						if wincPillBtn(c, p, "ai-acp-csave", a.tr("添加", "Add"), true) {
							cmdStr := strings.TrimSpace(a.ai.acpCustomCmd)
							if cmdStr == "" {
								a.ai.acpCustomErr = a.tr("请填写可执行命令或路径", "Command is required")
							} else {
								name := strings.TrimSpace(a.ai.acpCustomName)
								if name == "" {
									name = filepath.Base(cmdStr)
								}
								id := fmt.Sprintf("acp:custom:%d", time.Now().UnixNano())
								a.cfg.AI.CustomACPs = append(a.cfg.AI.CustomACPs, config.CustomACPConfig{
									ID:      id,
									Name:    name,
									Command: cmdStr,
									Args:    strings.Fields(a.ai.acpCustomArgs),
								})
								a.ai.acpCustomName = ""
								a.ai.acpCustomCmd = ""
								a.ai.acpCustomArgs = ""
								a.ai.acpCustomErr = ""
								a.ai.acpCustomOpen = false
								a.persistSettings()
								a.syncAIBackends()
								a.probeACPCLIsAsync(true)
							}
						}
					})
					if a.ai.acpCustomErr != "" {
						ui.Text(c, a.ai.acpCustomErr).FontSize(10.5).TextColor(p.Error)
					}
				})
			}

			showClaudeRow := !a.ai.claudeChecked || a.ai.claudeStatus.Installed
			var acpList []ai.DiscoveredACP
			if a.ai.mgr != nil {
				acpList = a.ai.mgr.DiscoveredACP()
			}

			if !showClaudeRow && len(acpList) == 0 {
				ui.Text(c, a.tr("未检测到本机 Coding CLI（安装 claude / agy / codex-acp / cursor-agent 等后点击「重新扫描」自动接入）。",
					"No local coding CLIs found yet. Install claude, agy, codex-acp, or cursor-agent and click Rescan.")).
					FontSize(10.5).TextColor(p.TextDim).Wrap()
			} else {
				// 1a. Auto-discovered Claude Code (native driver preferred for live buffer MCP + checkpoints)
				if showClaudeRow {
					claudeEnabled := !a.cfg.AI.DisabledCLIs["claude_cli"]
					isDefault := a.cfg.AI.EffectiveBackend() == "claude_cli"
					row := ui.Row(c.Key("ai-cli-row-claude")).FillWidth().Padding(6, 9).Gap(8).
						AlignItems(ui.Center).Radius(theme.RadiusRow).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border)
					if isDefault && claudeEnabled {
						row.BorderColor(p.AIViolet.Alpha(0.45))
					}
					row.Children(func() {
						ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
							ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
								t := ui.Text(c, "Claude Code").FontSize(11.5).Bold()
								if claudeEnabled {
									t.TextColor(p.Text)
								} else {
									t.TextColor(p.TextDim)
								}
								ui.Row(c).Height(15).Padding(0, 5).Center().Radius(3).Background(p.AIViolet.Alpha(0.14)).Children(func() {
									ui.Text(c, a.tr("原生 · MCP", "Native · MCP")).FontSize(9).Bold().TextColor(p.AIViolet).SingleLine()
								})
								if claudeEnabled {
									claudeModelCount := 0
									if cb, ok := a.ai.mgr.Backend("claude_cli").(*ai.ClaudeCLIBackend); ok && cb != nil {
										claudeModelCount = len(cb.AvailableModels())
									}
									badgeTxt := a.tr("未检测", "Unchecked")
									badgeCol := p.TextDim
									if a.ai.claudeChecking || a.ai.claudeModelsProbing {
										badgeTxt = a.tr("检测中…", "Checking…")
										badgeCol = p.Accent
									} else if a.ai.claudeStatus.Installed {
										if claudeModelCount > 0 {
											badgeTxt = fmt.Sprintf(a.tr("已安装 · %d 模型", "Installed · %d models"), claudeModelCount)
										} else {
											badgeTxt = a.tr("已安装", "Installed")
										}
										badgeCol = p.Success
									} else if a.ai.claudeChecked {
										badgeTxt = a.tr("未检测到", "Not Found")
										badgeCol = p.Warning
									}
									ui.Row(c).Height(15).Padding(0, 5).Center().Radius(3).Background(badgeCol.Alpha(0.15)).Children(func() {
										ui.Text(c, badgeTxt).FontSize(9).Bold().TextColor(badgeCol).SingleLine()
									})
								}
								if isDefault && claudeEnabled {
									ui.Row(c).Height(15).Padding(0, 5).Center().Radius(3).Background(p.AIViolet.Alpha(0.16)).Children(func() {
										ui.Text(c, a.tr("默认", "Default")).FontSize(9).Bold().TextColor(p.AIViolet).SingleLine()
									})
								}
							})
							sub := a.tr("自动挂载 Gode 多根目录 MCP，文件改动路由至编辑缓冲区并建快照", "Mounts Gode MCP tools; routes edits to live editor buffers with checkpoints")
							if a.ai.claudeStatus.Path != "" {
								sub = a.ai.claudeStatus.Path
								if a.ai.claudeStatus.Version != "" {
									sub = a.ai.claudeStatus.Version + " · " + sub
								}
							}
							ui.Text(c, sub).FontSize(10).TextColor(p.TextDim).SingleLine().Ellipsis("…")
						})

						if claudeEnabled {
							testLbl := a.tr("测试连接", "Test")
							if a.ai.claudeChecking || a.ai.claudeModelsProbing {
								testLbl = "…"
							}
							if wincPillBtn(c, p, "ai-cli-probe-claude", testLbl, false) {
								a.probeClaudeCLIAsync(true)
								a.probeClaudeModelsAsync(true)
							}
							if !isDefault {
								if wincPillBtn(c, p, "ai-cli-def-claude", a.tr("设为默认", "Set Default"), false) {
									a.cfg.AI.DefaultBackend = "claude_cli"
									a.persistSettings()
								}
							}
						}
						togLbl := a.tr("禁用", "Disable")
						if !claudeEnabled {
							togLbl = a.tr("启用", "Enable")
						}
						if wincPillBtn(c, p, "ai-cli-tog-claude", togLbl, false) {
							if a.cfg.AI.DisabledCLIs == nil {
								a.cfg.AI.DisabledCLIs = make(map[string]bool)
							}
							if claudeEnabled {
								a.cfg.AI.DisabledCLIs["claude_cli"] = true
							} else {
								delete(a.cfg.AI.DisabledCLIs, "claude_cli")
							}
							a.persistSettings()
							a.syncAIBackends()
						}
					})
				}

				// 1b. Auto-discovered & Custom ACP CLIs (Antigravity, Codex ACP, Cursor Agent, OpenCode, Gemini, *-acp)
				for idx, item := range acpList {
					acp := item
					isDefault := a.cfg.AI.DefaultBackend == acp.ID
					row := ui.Row(c.Key(fmt.Sprintf("ai-acp-row-%d-%s", idx, acp.ID))).FillWidth().Padding(6, 9).Gap(8).
						AlignItems(ui.Center).Radius(theme.RadiusRow).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border)
					if isDefault {
						row.BorderColor(p.AIViolet.Alpha(0.45))
					}
					var probeSt ai.ACPProbeStatus
					if ab, ok := a.ai.mgr.Backend(acp.ID).(*ai.ACPBackend); ok && ab != nil {
						probeSt = ab.ProbeStatus()
					}
					probingNow := a.ai.acpProbing[acp.ID]

					row.Children(func() {
						ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
							ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
								t := ui.Text(c, acp.Name).FontSize(11.5).Bold()
								if acp.Enabled {
									t.TextColor(p.Text)
								} else {
									t.TextColor(p.TextDim)
								}
								srcTag := a.tr("自动发现", "Auto")
								if acp.Source == "wildcard" {
									srcTag = "*-acp"
								} else if acp.Source == "custom" {
									srcTag = a.tr("自定义", "Custom")
								}
								ui.Row(c).Height(15).Padding(0, 5).Center().Radius(3).Background(p.Accent.Alpha(0.14)).Children(func() {
									ui.Text(c, "ACP · "+srcTag).FontSize(9).Bold().TextColor(p.Accent).SingleLine()
								})
								if acp.Enabled {
									if probingNow {
										ui.Row(c).Height(15).Padding(0, 5).Center().Radius(3).Background(p.Accent.Alpha(0.12)).Children(func() {
											ui.Text(c, a.tr("连接中…", "Connecting…")).FontSize(9).TextColor(p.Accent).SingleLine()
										})
									} else if probeSt.Probed && probeSt.Connected {
										lbl := a.tr("已连接", "Connected")
										if probeSt.ModelCount > 0 {
											lbl = fmt.Sprintf(a.tr("已连接 · %d 模型", "Connected · %d models"), probeSt.ModelCount)
										}
										ui.Row(c).Height(15).Padding(0, 5).Center().Radius(3).Background(p.Success.Alpha(0.15)).Children(func() {
											ui.Text(c, lbl).FontSize(9).Bold().TextColor(p.Success).SingleLine()
										})
									} else if probeSt.Probed && !probeSt.Connected {
										ui.Row(c).Height(15).Padding(0, 5).Center().Radius(3).Background(p.Error.Alpha(0.15)).Children(func() {
											ui.Text(c, a.tr("连接失败", "Failed")).FontSize(9).Bold().TextColor(p.Error).SingleLine()
										})
									}
								}
								if isDefault {
									ui.Row(c).Height(15).Padding(0, 5).Center().Radius(3).Background(p.AIViolet.Alpha(0.16)).Children(func() {
										ui.Text(c, a.tr("默认", "Default")).FontSize(9).Bold().TextColor(p.AIViolet).SingleLine()
									})
								}
							})
							cmdLine := acp.Path
							if len(acp.Args) > 0 {
								cmdLine += " " + strings.Join(acp.Args, " ")
							}
							if probeSt.Probed && probeSt.Connected && probeSt.AgentVersion != "" {
								cmdLine = fmt.Sprintf("v%s · %s", strings.TrimPrefix(probeSt.AgentVersion, "v"), cmdLine)
							} else if probeSt.Probed && !probeSt.Connected && probeSt.Error != "" {
								cmdLine = "⚠ " + probeSt.Error
							}
							subCol := p.TextDim
							if probeSt.Probed && !probeSt.Connected {
								subCol = p.Warning
							}
							ui.Text(c, cmdLine).FontSize(10).TextColor(subCol).SingleLine().Ellipsis("…")
						})

						if acp.Enabled {
							testLbl := a.tr("测试连接", "Test")
							if probingNow {
								testLbl = "…"
							}
							if wincPillBtn(c, p, fmt.Sprintf("ai-acp-probe-%d", idx), testLbl, false) {
								a.probeACPBackendModelsAsync(acp.ID, true)
							}
						}
						if acp.Enabled && !isDefault {
							if wincPillBtn(c, p, fmt.Sprintf("ai-acp-def-%d", idx), a.tr("设为默认", "Set Default"), false) {
								a.cfg.AI.DefaultBackend = acp.ID
								a.persistSettings()
							}
						}
						togLbl := a.tr("禁用", "Disable")
						if !acp.Enabled {
							togLbl = a.tr("启用", "Enable")
						}
						if wincPillBtn(c, p, fmt.Sprintf("ai-acp-tog-%d", idx), togLbl, false) {
							if a.cfg.AI.DisabledCLIs == nil {
								a.cfg.AI.DisabledCLIs = make(map[string]bool)
							}
							if acp.Enabled {
								a.cfg.AI.DisabledCLIs[acp.ID] = true
							} else {
								delete(a.cfg.AI.DisabledCLIs, acp.ID)
							}
							a.persistSettings()
							a.syncAIBackends()
						}
						if acp.Source == "custom" {
							if wincIconBtn(c, p, fmt.Sprintf("ai-acp-del-%d", idx), theme.IconClose, 20, false, false, a.tr("删除自定义 ACP", "Remove Custom ACP")) {
								next := make([]config.CustomACPConfig, 0, len(a.cfg.AI.CustomACPs))
								for _, cc := range a.cfg.AI.CustomACPs {
									if cc.ID != acp.ID {
										next = append(next, cc)
									}
								}
								a.cfg.AI.CustomACPs = next
								delete(a.cfg.AI.DisabledCLIs, acp.ID)
								a.persistSettings()
								a.syncAIBackends()
								a.probeACPCLIsAsync(true)
							}
						}
					})
				}
			}
		})
	})

	// 2. Direct LLM API Presets Card (OpenAI-compatible + macOS Keychain / $ENV_VAR)
	settingsCard(c, p, a.tr("直连 LLM API 预设（OpenAI 兼容 · 零延迟直连引擎）", "Direct LLM API Presets (OpenAI-Compatible)"), func() {
		ui.Column(c).FillWidth().Padding(10, 14).Gap(8).Children(func() {
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
				ui.Text(c, a.tr("兼容 OpenAI、DeepSeek、Gemini OpenAI 端点、本地 Ollama 与 OneAPI；API Key 仅存于 macOS 钥匙串或 $ENV_VAR。",
					"Works with OpenAI, DeepSeek, Gemini OpenAI endpoint, local Ollama, and OneAPI. Keys live in macOS Keychain or $ENV_VAR.")).
					FontSize(11).TextColor(p.TextMuted).Grow(1).Wrap()
				if wincPillBtn(c, p, "ai-preset-add", a.tr("+ 新增预设", "+ Add Preset"), true) {
					a.startNewAIPresetDraft("custom", "自定义 OpenAI 兼容", "https://api.openai.com/v1", "gpt-5", "")
				}
			})

			// Quick template add chips
			ui.Row(c).FillWidth().Wrap().Gap(5).AlignItems(ui.Center).Children(func() {
				ui.Text(c, a.tr("快捷模板：", "Templates:")).FontSize(10.5).TextColor(p.TextDim)
				tplBtn := func(id, label, baseURL, model, keyRef string) {
					b := ui.Row(c.Key("ai-tpl-"+id)).Height(20).Padding(0, 7).Center().
						Radius(4).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Cursor(ui.CursorPointer)
					if b.Hovered() {
						b.Background(p.Hover)
					}
					b.Children(func() {
						ui.Text(c, "+ "+label).FontSize(10.5).TextColor(p.TextMuted).SingleLine()
					})
					if b.Clicked() {
						a.startNewAIPresetDraft(id, label, baseURL, model, keyRef)
					}
				}
				tplBtn("deepseek", "DeepSeek", "https://api.deepseek.com/v1", "deepseek-chat", "$DEEPSEEK_API_KEY")
				tplBtn("gemini-openai", "Gemini (OpenAI)", "https://generativelanguage.googleapis.com/v1beta/openai", "gemini-2.5-pro", "$GEMINI_API_KEY")
				tplBtn("ollama-local", "Ollama 本地", "http://127.0.0.1:11434/v1", "qwen2.5-coder:14b", "")
			})

			// Inline Preset Editor Drawer (opens immediately below trigger buttons so it is always visible!)
			if a.ai.editingPresetIdx >= 0 {
				a.settingsAIPresetEditor(c, p)
			}

			// Existing presets list
			for idx, pr := range a.cfg.AI.Presets {
				i := idx
				preset := pr
				isDefault := a.cfg.AI.DefaultBackend == preset.ID
				row := ui.Row(c.Key(fmt.Sprintf("ai-pr-row-%d-%s", i, preset.ID))).FillWidth().Padding(8, 10).Gap(8).
					AlignItems(ui.Center).Radius(theme.RadiusRow).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border)
				if isDefault {
					row.BorderColor(p.AIViolet.Alpha(0.45))
				}
				row.Children(func() {
					ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
						ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
							ui.Text(c, preset.Name).FontSize(12).Bold().TextColor(p.Text)
							if preset.Model != "" {
								ui.Text(c, preset.Model).FontSize(11).TextColor(p.AIViolet)
							}
							if isDefault {
								ui.Row(c).Height(16).Padding(0, 5).Center().Radius(3).Background(p.AIViolet.Alpha(0.16)).Children(func() {
									ui.Text(c, a.tr("默认", "Default")).FontSize(9.5).Bold().TextColor(p.AIViolet)
								})
							}
						})
						keyHint := a.tr("无 Key（免密）", "Keyless")
						if strings.HasPrefix(preset.KeyRef, "keychain:") {
							keyHint = a.tr("🔐 macOS 钥匙串", "🔐 macOS Keychain")
						} else if strings.HasPrefix(preset.KeyRef, "$") {
							keyHint = "ENV " + preset.KeyRef
						}
						ui.Textf(c, "%s · %s", preset.BaseURL, keyHint).FontSize(10.5).TextColor(p.TextDim).SingleLine().Ellipsis("…")
					})

					if !isDefault {
						if wincPillBtn(c, p, fmt.Sprintf("ai-pr-def-%d", i), a.tr("设为默认", "Set Default"), false) {
							a.cfg.AI.DefaultBackend = preset.ID
							a.persistSettings()
						}
					}
					if wincPillBtn(c, p, fmt.Sprintf("ai-pr-edit-%d", i), a.tr("编辑", "Edit"), false) {
						a.editAIPreset(i)
					}
					if wincDangerBtn(c, p, fmt.Sprintf("ai-pr-del-%d", i), a.tr("删除", "Delete")) {
						a.deleteAIPreset(i)
					}
				})
			}
		})
	})

	// 3. Built-in AI Agent Sidebar Policy & Layout (Strictly Independent from Passenger MCP!)
	settingsCard(c, p, a.tr("内置 AI 侧栏策略与布局", "Built-in AI Sidebar Policy & Layout"), func() {
		appr := a.cfg.AI.EffectiveApproval()
		a.settingsSegRow(c, p, "ai-default-approval",
			a.tr("内置 Agent 默认审批策略", "Built-in Agent Default Approval"),
			a.tr("与外部 Passenger MCP 独立；缓冲审阅允许代码改动进入缓冲区并建快照，仅在执行测试/调试/越界写盘时弹窗确认。",
				"Independent from external Passenger MCP. Buffer Review edits live buffers with checkpoints and prompts on commands/debug/out-of-scope writes."),
			appr,
			[]wincSegOption{
				{Value: "review", Label: a.tr("缓冲审阅", "Review")},
				{Value: "auto", Label: a.tr("自动放行", "Auto")},
				{Value: "bypass", Label: a.tr("跳过确认", "Bypass")},
				{Value: "dontAsk", Label: a.tr("不询问", "Don't Ask")},
			},
			false,
			func(v string) {
				a.setDefaultAIApproval(v)
			},
		)

		chatFS := a.aiChatFontSize()
		ui.Row(c.Key("ai-chat-font-size-row")).Padding(10, 14).Gap(8).AlignItems(ui.Center).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, a.tr("AI 对话字号 (px)", "AI Chat Font Size (px)")).FontSize(12.5).TextColor(p.Text)
				ui.Text(c, a.tr("控制 AI 侧栏消息、Markdown 回复与输入框字号，实时生效并持久化保存",
					"Controls AI sidebar messages, Markdown replies, and input font size; applied live and saved")).
					FontSize(11).TextColor(p.TextMuted)
			})
			ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
				if wincPillBtn(c, p, "ai-fs-dec", "−", false) && chatFS > config.MinAIChatFontSize {
					a.setAIChatFontSize(chatFS - 0.5)
				}
				ui.Textf(c, "%.1f", chatFS).FontSize(12).Bold().TextColor(p.Text)
				if wincPillBtn(c, p, "ai-fs-inc", "+", false) && chatFS < config.MaxAIChatFontSize {
					a.setAIChatFontSize(chatFS + 0.5)
				}
				if chatFS != config.DefaultAIChatFontSize {
					if wincPillBtn(c, p, "ai-fs-reset", a.tr("重置", "Reset"), false) {
						a.setAIChatFontSize(config.DefaultAIChatFontSize)
					}
				}
			})
		})

		autoCol := a.cfg.AI.AutoCollapseTreeOnSmall == nil || *a.cfg.AI.AutoCollapseTreeOnSmall
		prevAutoCol := autoCol
		a.settingsSwitchRow(c, p, "ai-auto-collapse-tree",
			a.tr("小屏自动收起左侧文件树", "Auto-Collapse File Tree on Narrow Windows"),
			a.tr("窗口宽度小于 1360px 且打开右侧 AI 侧栏时，自动收起文件树为代码区留出空间",
				"Automatically collapse left file tree when opening AI sidebar on windows narrower than 1360px"),
			&autoCol, false)
		if autoCol != prevAutoCol {
			v := autoCol
			a.cfg.AI.AutoCollapseTreeOnSmall = &v
			a.persistSettings()
		}

		a.settingsSwitchRowOnChange(c, p, "ai-follow-ups",
			a.tr("使用当前模型生成追问", "Generate follow-up suggestions"),
			a.tr("每次回答结束后，将本轮问题和回答的节选交给当前模型生成建议。可能产生额外用量。",
				"Send excerpts of this turn to the current model after each reply. This can incur additional usage."),
			&a.cfg.AI.GenerateFollowUps, false, func() {
				a.setGenerateFollowUps(a.cfg.AI.GenerateFollowUps)
			})

		a.settingsSwitchRow(c, p, "ai-fim-enabled",
			a.tr("编辑器 AI 幽灵补全 (FIM)", "Editor AI Ghost Completion (FIM)"),
			a.tr("编码停顿 600ms 后自动在光标后渲染淡色补全建议（Tab 采纳 / Esc 取消），需配置至少一个直连 API / Ollama 预设",
				"Show subtle trailing FIM ghost completions after 600ms idle (Tab to accept, Esc to dismiss); uses a Direct API / Ollama preset"),
			&a.cfg.AI.FIMEnabled, false)

		if a.cfg.AI.FIMEnabled && len(a.cfg.AI.Presets) > 0 {
			fimID := strings.TrimSpace(a.cfg.AI.FIMPresetID)
			if fimID == "" {
				fimID = a.cfg.AI.Presets[0].ID
			}
			opts := make([]wincSegOption, 0, len(a.cfg.AI.Presets))
			for _, pr := range a.cfg.AI.Presets {
				opts = append(opts, wincSegOption{Value: pr.ID, Label: pr.Name})
			}
			a.settingsSegRow(c, p, "ai-fim-preset",
				a.tr("FIM 补全预设", "FIM Completion Preset"),
				a.tr("建议选择本地 Ollama (如 qwen2.5-coder) 或低延迟 DeepSeek / OpenAI 模型以获得最快响应",
					"Pick a fast local Ollama or low-latency API preset for ghost code completion"),
				fimID,
				opts,
				false,
				func(v string) {
					a.cfg.AI.FIMPresetID = v
					a.persistSettings()
				},
			)
		}

		// Auto-discovered project rules status row
		ruleFiles := a.projectRuleFiles("")
		ui.Row(c.Key("ai-project-rules-badge")).FillWidth().Padding(10, 14).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, a.tr("项目 AI 规则自动加载", "Project Rules Auto-Loading")).FontSize(12.5).TextColor(p.Text)
				if len(ruleFiles) > 0 {
					ui.Textf(c, a.tr("当前工作区已自动加载：%s", "Loaded for this workspace: %s"), strings.Join(ruleFiles, ", ")).
						FontSize(11).TextColor(p.Success).SingleLine().Ellipsis("…").Tooltip(strings.Join(ruleFiles, "\n"))
				} else {
					ui.Text(c, a.tr("自动读取 .agents 和 .agent 下的 rule、rules 及项目根目录中的规则文件。",
						"Loads rule and rules under .agents and .agent, plus project instruction files.")).
						FontSize(11).TextColor(p.TextMuted)
				}
			})
			if len(ruleFiles) > 0 {
				ui.Row(c).Height(18).Padding(0, 7).Center().Radius(9).Background(p.Success.Alpha(0.15)).Children(func() {
					ui.Textf(c, a.tr("%d 份规则", "%d file(s)"), len(ruleFiles)).FontSize(10).Bold().TextColor(p.Success).SingleLine()
				})
			}
		})
	})

	// 3.5 External MCP Server Management & Distribution (Outbound: for AI clients to invoke)
	a.settingsExternalMCPSection(c, p)

	// 4. External Passenger MCP Gateway (Unified Local HTTP/SSE Endpoint, Isolated Permissions)
	settingsCard(c, p, a.tr("外部 Passenger MCP 网关（独立于内置 AI 侧栏）", "External Passenger MCP Gateway (Independent)"), func() {
		mcpURL := a.effectiveMCPGatewayURL()
		ui.Row(c.Key("set-mcp-endpoint")).FillWidth().Padding(10, 14).Gap(8).AlignItems(ui.Center).
			BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, a.tr("全局本地 MCP 入口（多项目自动路由）", "Global Local MCP Endpoint (Multi-Project Auto-Routing)")).
					FontSize(12.5).TextColor(p.Text)
				ui.Textf(c, "%s  ·  SSE: %s", mcpURL, a.effectiveMCPSSEURL()).
					FontSize(11).TextColor(p.Accent).SingleLine().Ellipsis("…")
			})
			if wincPillBtn(c, p, "set-mcp-copy", a.tr("复制 JSON", "Copy JSON"), false) {
				c.WriteClipboard(a.mcpClientConfigJSON())
				a.statusMsg = a.tr("已复制全局 MCP 配置 JSON", "Copied global MCP config JSON")
			}
			if wincPillBtn(c, p, "set-mcp-open-panel", a.tr("打开 MCP 面板", "Open MCP Panel"), false) {
				a.settingsOpen = false
				a.showBottom = true
				a.bottomTab = bottomMCP
			}
		})

		// Quick 4-client 1-click registration pills
		clients := a.mcpClientStatuses(false)
		ui.Row(c.Key("set-mcp-clients")).FillWidth().Padding(10, 14).Gap(8).AlignItems(ui.Center).
			BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, a.tr("一键注册到外部 AI 客户端", "One-Click External Client Setup")).FontSize(12.5).TextColor(p.Text)
				ui.Text(c, a.tr("全局写入一次即可跨所有项目与多窗口自动路由（支持 Claude Code / Codex / Cursor / Antigravity）",
					"Register once globally for automatic routing across all open Gode windows")).FontSize(11).TextColor(p.TextMuted)
			})
			ui.Row(c).Gap(6).Wrap().Shrink(0).Children(func() {
				for _, st := range clients {
					cl := st
					lbl := cl.Name
					primary := false
					if cl.MatchesCurrent {
						lbl = "✓ " + cl.Name
					} else if cl.Registered {
						lbl = "↻ " + cl.Name
						primary = true
					}
					if wincPillBtn(c, p, "set-mcp-inst-"+cl.ID, lbl, primary) {
						if cl.MatchesCurrent {
							if path, err := a.uninstallMCPConfig(cl.ID); err != nil {
								a.statusMsg = fmt.Sprintf("移除 %s 失败: %v", cl.Name, err)
							} else {
								a.statusMsg = fmt.Sprintf("已从 %s 移除 Gode MCP", path)
								a.notifyInboundMCPConfigMutated(cl.ID, path, true)
							}
						} else {
							if path, err := a.installMCPConfig(cl.ID); err != nil {
								a.statusMsg = fmt.Sprintf("写入 %s 失败: %v", cl.Name, err)
							} else {
								a.statusMsg = fmt.Sprintf("已注册全局 Gode MCP 到 %s", path)
								a.notifyInboundMCPConfigMutated(cl.ID, path, false)
							}
						}
					}
				}
			})
		})

		mode := a.cfg.MCPMode
		if mode == "" {
			mode = "Ask"
		}
		a.settingsSegRow(c, p, "mcp-mode",
			a.tr("外部 MCP 客户端写文件与调试权限", "External MCP Write & Debug Policy"),
			a.tr("仅作用于外部 Claude/Codex/Cursor/Antigravity 连接；内置 AI 侧栏通过内部令牌直连网关并走上方独立审批策略",
				"Applies only to external MCP clients; the built-in AI sidebar authenticates internally and uses its own approval policy"),
			mode,
			[]wincSegOption{
				{Value: "Auto", Label: a.tr("允许 (Auto)", "Allow")},
				{Value: "Ask", Label: a.tr("询问 (Ask)", "Ask")},
				{Value: "Deny", Label: a.tr("拒绝 (Deny)", "Deny")},
			},
			false,
			func(v string) {
				a.cfg.MCPMode = v
				a.persistSettings()
			},
		)
		a.settingsSwitchRow(c, p, "mcp-follow",
			a.tr("跟随 Agent 视角", "Follow Agent Focus"),
			a.tr("Agent 调用 editor_open / debug_launch 时同步切换当前窗口焦点", "Sync editor focus when an AI agent opens files or hits breakpoints"),
			&a.cfg.FollowAgent, true)
	})
}

// startNewAIPresetDraft opens the editor for a new preset. Its ID is never used
// again, not even after the preset is deleted: the API key is stored under the
// ID, so a window still holding an older preset with the same one would send
// the new key to the old address.
func (a *App) startNewAIPresetDraft(baseID, name, baseURL, model, keyRef string) {
	a.openAIPresetEditor(len(a.cfg.AI.Presets), config.AIProviderPreset{
		ID:       baseID + "-" + strings.ToLower(rand.Text()),
		Name:     name,
		Protocol: "openai",
		BaseURL:  baseURL,
		Model:    model,
		KeyRef:   keyRef,
	})
}

func (a *App) editAIPreset(idx int) {
	a.openAIPresetEditor(idx, a.cfg.AI.Presets[idx])
}

func (a *App) deleteAIPreset(idx int) {
	preset := a.cfg.AI.Presets[idx]
	if strings.HasPrefix(preset.KeyRef, "keychain:") {
		_ = ai.DeleteAPIKey(preset.KeyRef)
	}
	a.cfg.AI.Presets = slices.Delete(slices.Clone(a.cfg.AI.Presets), idx, idx+1)
	if a.cfg.AI.DefaultBackend == preset.ID {
		a.cfg.AI.DefaultBackend = "claude_cli"
	}
	switch {
	case a.ai.editingPresetIdx == idx:
		a.ai.editingPresetIdx = -1
	case a.ai.editingPresetIdx > idx:
		a.ai.editingPresetIdx--
	}
	a.persistSettings()
	a.syncAIBackends()
}

func (a *App) openAIPresetEditor(idx int, draft config.AIProviderPreset) {
	a.ai.editingPresetIdx = idx
	a.ai.presetDraft = draft
	a.ai.presetKeyInput = ""
	if strings.HasPrefix(draft.KeyRef, "$") {
		a.ai.presetKeyInput = draft.KeyRef
	}
	a.ai.presetTestMsg = ""
	a.ai.presetTestErr = ""
	a.ai.ollamaModels = nil
}

func (a *App) settingsAIPresetEditor(c *ui.Context, p theme.Palette) {
	ui.Column(c.Key("ai-preset-editor")).FillWidth().Padding(10, 12).Gap(7).Radius(theme.RadiusBar).
		Background(p.CardBg).BorderWidth(1.5).BorderColor(p.AIViolet.Alpha(0.45)).Children(func() {
		title := a.tr("编辑 API 预设", "Edit API Preset")
		if a.ai.editingPresetIdx >= len(a.cfg.AI.Presets) {
			title = a.tr("新增 OpenAI 兼容 API 预设", "New OpenAI-Compatible API Preset")
		}
		ui.Text(c, title).FontSize(12).Bold().TextColor(p.AIViolet)

		field := func(key, label, placeholder string, val *string) {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, label).FontSize(11).TextColor(p.TextMuted).Width(72)
				ui.TextInput(c.Key(key), val).Grow(1).Placeholder(placeholder)
			})
		}
		field("ai-ed-name", a.tr("名称", "Name"), "e.g. DeepSeek / OpenAI / Ollama", &a.ai.presetDraft.Name)
		field("ai-ed-url", "Base URL", "https://api.openai.com/v1", &a.ai.presetDraft.BaseURL)

		// Model row + Ollama model fetch helper
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, a.tr("模型名称", "Model")).FontSize(11).TextColor(p.TextMuted).Width(72)
			ui.TextInput(c.Key("ai-ed-model"), &a.ai.presetDraft.Model).Grow(1).Placeholder("gpt-5 / deepseek-chat / qwen2.5-coder:14b")
			isOllama := strings.Contains(strings.ToLower(a.ai.presetDraft.BaseURL), "11434") ||
				strings.Contains(strings.ToLower(a.ai.presetDraft.ID), "ollama") ||
				strings.Contains(strings.ToLower(a.ai.presetDraft.Name), "ollama")
			if isOllama {
				lbl := a.tr("拉取本地模型", "Fetch Ollama")
				if a.ai.ollamaLoading {
					lbl = a.tr("拉取中…", "Fetching…")
				}
				if wincPillBtn(c, p, "ai-ed-ollama-fetch", lbl, false) && !a.ai.ollamaLoading && !a.winClosed.Load() {
					a.ai.ollamaLoading = true
					base := a.ai.presetDraft.BaseURL
					go func() {
						ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
						defer cancel()
						models, err := ai.FetchOllamaModels(ctx, base)
						a.postUI(func() {
							a.ai.ollamaLoading = false
							if err != nil {
								a.ai.presetTestErr = err.Error()
								return
							}
							a.ai.ollamaModels = models
							if len(models) > 0 && strings.TrimSpace(a.ai.presetDraft.Model) == "" {
								a.ai.presetDraft.Model = models[0]
							}
						})
					}()
				}
			}
		})

		if len(a.ai.ollamaModels) > 0 {
			ui.Row(c).FillWidth().Wrap().Gap(4).Padding(0, 0, 0, 80).Children(func() {
				for _, m := range a.ai.ollamaModels {
					modelName := m
					chip := ui.Row(c.Key("ai-ol-m-"+modelName)).Height(19).Padding(0, 6).Center().
						Radius(4).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Cursor(ui.CursorPointer)
					if a.ai.presetDraft.Model == modelName {
						chip.Background(p.AIViolet.Alpha(0.16)).BorderColor(p.AIViolet)
					}
					chip.Children(func() {
						ui.Text(c, modelName).FontSize(10).TextColor(p.Text).SingleLine()
					})
					if chip.Clicked() {
						a.ai.presetDraft.Model = modelName
					}
				}
			})
		}

		// API Key (Keychain or $ENV_VAR, never plaintext JSON!)
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "API Key").FontSize(11).TextColor(p.TextMuted).Width(72)
			keyPH := a.tr("输入密钥自动存入 macOS 钥匙串，或填 $ENV_VAR；留空则不使用 Key", "Paste key (saved in macOS Keychain) or $ENV_VAR; blank for no key")
			if strings.HasPrefix(a.ai.presetDraft.KeyRef, "keychain:") {
				keyPH = a.tr("🔐 已保存在 macOS 钥匙串（留空保持不变，或输入新密钥覆盖）", "🔐 Stored in macOS Keychain (leave blank to keep)")
			}
			ui.TextInput(c.Key("ai-ed-key"), &a.ai.presetKeyInput).Grow(1).Placeholder(keyPH)
		})

		if a.ai.presetTestMsg != "" {
			ui.Text(c, "✓ "+a.ai.presetTestMsg).FontSize(11).TextColor(p.Success)
		}
		if a.ai.presetTestErr != "" {
			ui.Text(c, "✕ "+a.ai.presetTestErr).FontSize(11).TextColor(p.Error).Wrap()
		}

		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
			testLbl := a.tr("测试连接", "Test Connection")
			if a.ai.presetTestRunning {
				testLbl = a.tr("测试中…", "Testing…")
			}
			if wincPillBtn(c, p, "ai-ed-test", testLbl, false) && !a.ai.presetTestRunning {
				a.testAIPresetDraft()
			}
			ui.Box(c).Grow(1)
			if wincPillBtn(c, p, "ai-ed-cancel", a.tr("取消", "Cancel"), false) {
				a.ai.editingPresetIdx = -1
			}
			if wincPillBtn(c, p, "ai-ed-save", a.tr("保存预设", "Save Preset"), true) {
				a.saveAIPresetDraft()
			}
		})
	})
}

func (a *App) buildEffectiveDraftPreset() (config.AIProviderPreset, error) {
	draft := a.ai.presetDraft
	draft.Name = strings.TrimSpace(draft.Name)
	draft.BaseURL = strings.TrimSpace(draft.BaseURL)
	draft.Model = strings.TrimSpace(draft.Model)
	if draft.Protocol == "" {
		draft.Protocol = "openai"
	}
	if draft.Name == "" {
		return draft, fmt.Errorf("%s", a.tr("预设名称不能为空", "Preset name cannot be empty"))
	}
	if draft.BaseURL == "" {
		return draft, fmt.Errorf("%s", a.tr("Base URL 不能为空", "Base URL cannot be empty"))
	}
	keyInput := strings.TrimSpace(a.ai.presetKeyInput)
	if keyInput != "" {
		if strings.HasPrefix(keyInput, "$") {
			draft.KeyRef = keyInput
		} else {
			ref, err := ai.SaveAPIKey(draft.ID, keyInput)
			if err != nil {
				return draft, err
			}
			draft.KeyRef = ref
		}
	} else if strings.HasPrefix(draft.KeyRef, "$") {
		draft.KeyRef = "" // the field showed it, so the user removed it
	}
	return draft, nil
}

func (a *App) saveAIPresetDraft() {
	draft, err := a.buildEffectiveDraftPreset()
	if err != nil {
		a.ai.presetTestErr = err.Error()
		return
	}
	if a.ai.editingPresetIdx >= 0 && a.ai.editingPresetIdx < len(a.cfg.AI.Presets) {
		a.cfg.AI.Presets[a.ai.editingPresetIdx] = draft
	} else {
		a.cfg.AI.Presets = append(a.cfg.AI.Presets, draft)
	}
	a.ai.editingPresetIdx = -1
	a.ai.presetKeyInput = ""
	a.ai.presetTestMsg = ""
	a.ai.presetTestErr = ""
	a.persistSettings()
	a.syncAIBackends()
	a.notifyToast(a.tr("已保存 API 预设", "API Preset Saved"), draft.Name, "success")
}

func (a *App) testAIPresetDraft() {
	draft, err := a.buildEffectiveDraftPreset()
	if err != nil {
		a.ai.presetTestErr = err.Error()
		return
	}
	if !strings.HasPrefix(draft.KeyRef, "$") {
		a.ai.presetDraft = draft // keep the reference to a key that was just stored
	}
	a.ai.presetTestRunning = true
	a.ai.presetTestMsg = ""
	a.ai.presetTestErr = ""
	if a.isHeadless() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		msg, tErr := ai.TestOpenAIPreset(ctx, draft)
		a.ai.presetTestRunning = false
		if tErr != nil {
			a.ai.presetTestErr = tErr.Error()
		} else {
			a.ai.presetTestMsg = msg
		}
		return
	}
	if a.winClosed.Load() {
		a.ai.presetTestRunning = false
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		msg, tErr := ai.TestOpenAIPreset(ctx, draft)
		a.postUI(func() {
			a.ai.presetTestRunning = false
			if tErr != nil {
				a.ai.presetTestErr = tErr.Error()
			} else {
				a.ai.presetTestMsg = msg
			}
		})
	}()
}

func (a *App) settingsKeymapPage(c *ui.Context, p theme.Palette) {
	// 1. JetBrains IDEA / GoLand XML Importer Banner
	ui.Column(c).FillWidth().Padding(12, 14).Gap(8).Background(p.AccentFill.Alpha(0.11)).Radius(theme.RadiusBar).
		BorderWidth(1).BorderColor(p.Accent.Alpha(0.4)).Children(func() {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
				ui.Text(c, a.tr("从 IntelliJ IDEA / GoLand 导入快捷键 (.xml)", "Import IntelliJ IDEA / GoLand Keymap (.xml)")).FontSize(13).Bold().TextColor(p.Text)
				ui.Text(c, a.tr("自动解析 ~/Library/Application Support/JetBrains/GoLand*/keymaps/*.xml 中的 <action> 绑定", "Parse <action> bindings from JetBrains GoLand/IDEA keymaps XML")).FontSize(11).TextColor(p.TextMuted)
			})
			if wincPillBtn(c, p, "km-scan-goland", a.tr("自动扫描本机 GoLand / IDEA", "Scan GoLand / IDEA"), true) {
				a.scanAndImportJetBrainsKeymaps()
			}
		})

		// Display active imported JetBrains XML source clearly whenever present
		if strings.TrimSpace(a.cfg.KeymapImportSrc) != "" {
			ui.Row(c.Key("km-import-src-row")).Padding(6, 10).Gap(8).AlignItems(ui.Center).
				Radius(theme.RadiusRow).Background(p.CardBg.Alpha(0.75)).BorderWidth(1).BorderColor(p.Accent.Alpha(0.35)).Children(func() {
				theme.DrawIcon(c, theme.IconCheck, 11.5, p.Success)
				ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
					ui.Text(c, a.tr("当前已导入 JetBrains XML 来源", "Active Imported JetBrains XML Source")).FontSize(10.5).Bold().TextColor(p.Text)
					ui.Text(c, a.cfg.KeymapImportSrc).FontSize(10.5).TextColor(p.TextMuted).SingleLine().Ellipsis("…")
				})
				if wincPillBtn(c, p, "km-reimport-src", a.tr("重新导入", "Re-import"), false) {
					a.importIdeaXMLPath(a.cfg.KeymapImportSrc)
				}
			})
		}

		// Discovered local JetBrains keymap XML files (clickable chips)
		if len(a.discoveredKeymaps) > 0 {
			ui.Column(c).Gap(4).Children(func() {
				ui.Textf(c, a.tr("已在本机发现 %d 个 JetBrains 键位文件（点击任意一个导入）：", "Found %d local JetBrains keymaps (click to import):"), len(a.discoveredKeymaps)).FontSize(11).TextColor(p.TextMuted)
				for i, path := range a.discoveredKeymaps {
					if i >= 4 {
						break
					}
					short := filepath.Base(filepath.Dir(filepath.Dir(path))) + "/" + filepath.Base(path)
					if wincPillBtn(c, p, "km-disc:"+path, a.tr("导入 ", "Import ")+short, false) {
						a.importIdeaXMLPath(path)
					}
				}
			})
		}

		// Manual XML path import row
		ui.Row(c).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
			ui.TextInput(c.Key("km-xml-input"), &a.ideaXMLPathInput).Grow(1).Placeholder(a.tr("输入任意 JetBrains keymap .xml 绝对路径...", "Enter absolute path to JetBrains keymap .xml..."))
			if wincPillBtn(c, p, "km-import-path", a.tr("导入指定 XML", "Import XML"), false) && strings.TrimSpace(a.ideaXMLPathInput) != "" {
				a.importIdeaXMLPath(strings.TrimSpace(a.ideaXMLPathInput))
			}
		})

		if a.ideaImportNote != "" {
			ui.Text(c, "✓ "+a.ideaImportNote).FontSize(11).TextColor(p.Success)
		}
		if a.ideaImportErr != "" {
			ui.Text(c, "⚠ "+a.ideaImportErr).FontSize(11).TextColor(p.Error)
		}
	})

	// 2. Preset selector & Reset
	ui.Row(c).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
		ui.Text(c, a.tr("内置方案：", "Preset:")).FontSize(12).TextColor(p.TextMuted)
		for _, pr := range keymap.Presets() {
			if wincPillBtn(c, p, "kmp:"+pr.ID, pr.Name, a.cfg.KeymapPreset == pr.ID) {
				a.cfg.KeymapPreset = pr.ID
				a.cfg.KeymapOverrides = map[string]string{}
				a.cfg.KeymapImportSrc = ""
				a.ideaImportNote = ""
				a.ideaImportErr = ""
				a.persistSettings()
				a.statusMsg = a.tr("已切换快捷键方案: ", "Keymap preset: ") + pr.Name
			}
		}
		ui.Box(c).Grow(1)
		if len(a.cfg.KeymapOverrides) > 0 {
			if wincPillBtn(c, p, "km-reset", a.tr("清除自定义覆盖", "Reset Overrides"), false) {
				a.cfg.KeymapOverrides = map[string]string{}
				a.cfg.KeymapImportSrc = ""
				a.ideaImportNote = ""
				a.persistSettings()
			}
		}
	})

	// 3. Keymap bindings table with live conflict detection & inline editing
	conflicts := keymap.FindConflicts(a.bindings)
	filter := strings.ToLower(strings.TrimSpace(a.settingsFilter))
	ex1 := keymap.DisplayStroke("⌘B")
	ex2 := keymap.DisplayStroke("⇧⌘F")
	ex3 := keymap.DisplayStroke("⌥⌘L")
	settingsCard(c, p, fmt.Sprintf(a.tr("快捷键列表（共 %d 项，点击右侧胶囊可修改）", "Keybindings (%d total — click pill to edit)"), len(a.bindings)), func() {
		for idx, b := range a.bindings {
			dispStroke := keymap.DisplayStroke(b.Stroke)
			if filter != "" &&
				!strings.Contains(strings.ToLower(b.Label), filter) &&
				!strings.Contains(strings.ToLower(string(b.ID)), filter) &&
				!strings.Contains(strings.ToLower(b.Stroke), filter) &&
				!strings.Contains(strings.ToLower(dispStroke), filter) {
				continue
			}
			isConflict := len(conflicts[b.Stroke]) > 1
			isEditing := a.editingActionID == string(b.ID)
			bw := float32(1)
			if idx == len(a.bindings)-1 {
				bw = 0
			}
			ui.Row(c.Key("kmb:"+string(b.ID))).Padding(8, 14).Gap(10).AlignItems(ui.Center).
				BorderWidth(0, 0, bw, 0).BorderColor(p.Border).Children(func() {
				ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
					ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Text(c, b.Label).FontSize(12).TextColor(p.Text)
						ui.Text(c, b.Category).FontSize(10).TextColor(p.TextDim)
					})
					ui.Text(c, "IDEA Action ID: "+string(b.ID)).FontSize(10).TextColor(p.TextDim)
					if isConflict {
						ui.Text(c, a.tr("⚠ 存在键位冲突，请修改为其他组合键", "⚠ Keybinding conflict detected")).FontSize(10.5).TextColor(p.Error)
					}
				})

				if isEditing {
					ui.TextInput(c.Key("km-edit-stroke"), &a.editingStrokeText).Width(116).AutoFocus().Placeholder(fmt.Sprintf(a.tr("如 %s 或 %s", "e.g. %s or %s"), ex1, ex2))
					if wincPillBtn(c, p, "km-save:"+string(b.ID), a.tr("保存", "Save"), true) {
						s := strings.TrimSpace(a.editingStrokeText)
						if _, _, ok := keymap.ParseStroke(s); ok {
							if a.cfg.KeymapOverrides == nil {
								a.cfg.KeymapOverrides = map[string]string{}
							}
							a.cfg.KeymapOverrides[string(b.ID)] = s
							a.persistSettings()
							a.editingActionID = ""
							a.statusMsg = fmt.Sprintf("已更新 %s 快捷键为 %s", b.Label, keymap.DisplayStroke(s))
						} else {
							a.ideaImportErr = fmt.Sprintf(a.tr("无效快捷键格式，请输入如 %s、%s、%s、F8", "Invalid shortcut format (e.g. %s, %s, %s, F8)"), ex1, ex2, ex3)
						}
					}
					if wincPillBtn(c, p, "km-cancel:"+string(b.ID), a.tr("取消", "Cancel"), false) {
						a.editingActionID = ""
					}
				} else {
					pill := ui.Row(c.Key("km-pill:"+string(b.ID))).Height(24).Padding(0, 10).Center().Radius(theme.RadiusRow).
						Background(p.GroupBg).BorderWidth(1).Cursor(ui.CursorPointer)
					if isConflict {
						pill.BorderColor(p.Error)
					} else {
						pill.BorderColor(p.Border)
					}
					if pill.Hovered() {
						pill.Background(p.Hover).BorderColor(p.Accent)
					}
					pill.Children(func() {
						col := p.Text
						if isConflict {
							col = p.Error
						}
						ui.Text(c, dispStroke).FontSize(11.5).Bold().TextColor(col)
					})
					if pill.Clicked() {
						a.editingActionID = string(b.ID)
						a.editingStrokeText = dispStroke
						a.ideaImportErr = ""
					}
				}
			})
		}
	})
}

func (a *App) scanAndImportJetBrainsKeymaps() {
	a.ideaImportErr = ""
	found := keymap.DiscoverJetBrainsKeymaps()
	a.discoveredKeymaps = found
	if len(found) == 0 {
		a.cfg.KeymapPreset = "idea"
		a.persistSettings()
		a.ideaImportNote = "本机未找到自定义 JetBrains keymaps/*.xml，已为你切换为内置 GoLand / IDEA (macOS) 完整键位方案；也可在下方输入任意 .xml 路径导入"
		return
	}
	a.importIdeaXMLPath(found[0])
}

func (a *App) importIdeaXMLPath(path string) {
	a.ideaImportErr = ""
	res, err := keymap.ImportIdeaXMLFile(path)
	if err != nil {
		a.ideaImportErr = "导入失败: " + err.Error()
		return
	}
	a.cfg.KeymapPreset = "idea"
	if a.cfg.KeymapOverrides == nil {
		a.cfg.KeymapOverrides = map[string]string{}
	}
	for k, v := range res.Overrides {
		a.cfg.KeymapOverrides[k] = v
	}
	a.cfg.KeymapImportSrc = path
	a.persistSettings()
	a.ideaImportNote = fmt.Sprintf("已从 %s (%s) 解析 %d 条 Action，成功映射并生效 %d 条 Gode 核心快捷键", filepath.Base(path), res.KeymapName, res.TotalActions, res.MappedCount)
	a.statusMsg = fmt.Sprintf("已导入 IDEA 快捷键 (%d 条生效)", res.MappedCount)
}
