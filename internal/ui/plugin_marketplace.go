package ui

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"gode/internal/buildinfo"
	"gode/internal/config"
	"gode/internal/plugins"
	"gode/internal/secrets"
	"gode/internal/theme"
	"gode/pkg/godeplugin"
)

// settingsPluginsPage renders "Settings -> Plugins & Marketplace" with three tabs:
//   - Discover (Marketplace search, README Markdown preview, SHA-256 verified install/upgrade)
//   - Installed (Enable/Disable, JSON Schema dynamic settings form, Test Connection, stderr logs, Uninstall)
//   - Registries (Official & private registry management, Direct URL install, Local Dev plugin loader)
func (a *App) settingsPluginsPage(c *ui.Context, p theme.Palette) {
	mk := &a.plugins.market
	if mk.SubTab == "" {
		mk.SubTab = "discover"
	}

	// Top sub-tab bar
	ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
		discoverLbl := a.tr("发现市场", "Discover")
		if n := a.pluginUpdateCount(); n > 0 {
			discoverLbl = fmt.Sprintf(a.tr("发现市场 (%d 可更新)", "Discover (%d)"), n)
		}
		if wincPillBtn(c, p, "pmk-tab-discover", discoverLbl, mk.SubTab == "discover") {
			mk.SubTab = "discover"
			if !mk.LoadedOnce && !mk.Loading {
				a.refreshMarketplaceAsync()
			}
		}
		installedCount := 0
		if a.plugins.mgr != nil {
			installedCount = a.plugins.mgr.PluginCount()
		}
		if wincPillBtn(c, p, "pmk-tab-installed", fmt.Sprintf(a.tr("已安装 (%d)", "Installed (%d)"), installedCount), mk.SubTab == "installed") {
			mk.SubTab = "installed"
		}
		if wincPillBtn(c, p, "pmk-tab-registries", a.tr("插件源与本地加载", "Registries & Dev"), mk.SubTab == "registries") {
			mk.SubTab = "registries"
		}
		ui.Box(c).Grow(1)
		if mk.SubTab == "discover" {
			if wincPillBtn(c, p, "pmk-refresh", a.tr("刷新市场", "Refresh"), false) && !mk.Loading {
				mk.ReadmeAttempted = map[string]bool{}
				a.refreshMarketplaceAsync()
			}
		} else if mk.SubTab == "installed" {
			if wincPillBtn(c, p, "pmk-rescan", a.tr("重新扫描", "Rescan"), false) && a.plugins.mgr != nil && !a.blockFileEditorChange("") {
				mgr := a.plugins.mgr
				go func() {
					mgr.Reload()
					a.postUI(func() {})
				}()
			}
		}
	})

	// Live install progress bar
	if mk.Installing {
		ui.Row(c).FillWidth().Padding(8, 12).Gap(8).AlignItems(ui.Center).Radius(theme.RadiusRow).
			Background(p.Accent.Alpha(0.12)).BorderWidth(1).BorderColor(p.Accent.Alpha(0.35)).Children(func() {
			msg := mk.InstallProgress.Message
			if msg == "" {
				msg = a.tr("正在安装插件...", "Installing plugin...")
			}
			ui.Text(c, msg).FontSize(11.5).Bold().TextColor(p.Accent).Grow(1)
			if mk.InstallProgress.Total > 0 {
				pct := int(mk.InstallProgress.Bytes * 100 / mk.InstallProgress.Total)
				ui.Textf(c, "%d%%", pct).FontSize(11).TextColor(p.Accent)
			}
		})
	}
	if mk.InstallErr != "" {
		ui.Row(c).FillWidth().Padding(8, 12).Gap(8).AlignItems(ui.Center).Radius(theme.RadiusRow).
			Background(p.Error.Alpha(0.12)).BorderWidth(1).BorderColor(p.Error.Alpha(0.35)).Children(func() {
			ui.Text(c, mk.InstallErr).FontSize(11).TextColor(p.Error).Grow(1).Wrap()
			if wincIconBtn(c, p, "pmk-err-x", theme.IconClose, 18, false, false, "") {
				mk.InstallErr = ""
			}
		})
	}

	switch mk.SubTab {
	case "installed":
		a.settingsPluginsInstalledTab(c, p)
	case "registries":
		a.settingsPluginsRegistriesTab(c, p)
	default:
		a.settingsPluginsDiscoverTab(c, p)
	}
}

func (a *App) settingsPluginsDiscoverTab(c *ui.Context, p theme.Palette) {
	mk := &a.plugins.market
	if !mk.LoadedOnce && !mk.Loading {
		a.refreshMarketplaceAsync()
	}

	// Search + category filters
	ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
		ui.SearchField(c.Key("pmk-search"), &mk.Search).Grow(1).
			Placeholder(a.tr("搜索插件名称、标签或功能（如 Confluence、Jira）...", "Search plugins by name, tag, or feature..."))
	})
	ui.Row(c).FillWidth().Gap(4).AlignItems(ui.Center).Children(func() {
		cats := [][2]string{
			{"", a.tr("全部", "All")},
			{"editor", a.tr("编辑器", "Editors")},
			{"collaboration", a.tr("协作与文档", "Docs & Issues")},
			{"ai", a.tr("AI 与 MCP", "AI & MCP")},
			{"git", "Git"},
			{"productivity", a.tr("效率工具", "Productivity")},
		}
		for _, cat := range cats {
			k, lbl := cat[0], cat[1]
			if wincPillBtn(c, p, "pmk-cat-"+k, lbl, mk.Category == k) {
				mk.Category = k
			}
		}
	})

	if mk.Loading {
		ui.Text(c, a.tr("正在拉取插件市场索引...", "Fetching marketplace registries...")).FontSize(11.5).TextColor(p.TextMuted)
	}
	for _, fe := range mk.FetchErrs {
		ui.Textf(c, a.tr("源 %s 拉取失败：%v", "Registry %s failed: %v"), fe.Name, fe.Err).
			FontSize(10.5).TextColor(p.Warning).Wrap()
	}

	q := strings.ToLower(strings.TrimSpace(mk.Search))
	var filtered []plugins.MarketplaceEntry
	for _, e := range mk.Entries {
		if mk.Category != "" && !strings.EqualFold(e.Plugin.Category, mk.Category) {
			continue
		}
		if q != "" {
			hay := strings.ToLower(e.Plugin.ID + " " + e.Plugin.Name + " " + e.Plugin.Summary + " " + strings.Join(e.Plugin.Tags, " "))
			if !strings.Contains(hay, q) {
				continue
			}
		}
		filtered = append(filtered, e)
	}

	if len(filtered) == 0 && !mk.Loading {
		enabledRegs := 0
		for _, r := range a.cfg.Plugins.Registries {
			if r.Enabled && strings.TrimSpace(r.URL) != "" {
				enabledRegs++
			}
		}
		pluginSettingsCard(c, p, a.tr("插件市场", "Marketplace"), func() {
			msg := a.tr("暂无匹配的远端插件。你可以在「插件源与本地加载」添加企业私有 Registry URL 或加载本地插件目录。",
				"No matching marketplace plugins found. Add a private Registry URL or load a local plugin directory under Registries & Dev.")
			if enabledRegs == 0 {
				msg = a.tr("所有插件市场源当前均已禁用。请在「插件源与本地加载」中启用官方源或添加私有源。",
					"All plugin registries are currently disabled. Enable a registry under Registries & Dev.")
			}
			ui.Text(c, msg).FontSize(11.5).TextColor(p.TextMuted).Wrap()
		})
		return
	}

	var selected *plugins.MarketplaceEntry
	for i := range filtered {
		if filtered[i].Plugin.ID == mk.SelectedID {
			selected = &filtered[i]
			break
		}
	}
	if selected == nil && len(filtered) > 0 {
		selected = &filtered[0]
		mk.SelectedID = selected.Plugin.ID
	}

	ui.Row(c).FillWidth().Gap(12).AlignItems(ui.Stretch).Children(func() {
		// Left list (240px)
		ui.Column(c).Width(240).Shrink(0).Gap(6).Children(func() {
			for i := range filtered {
				e := filtered[i]
				active := selected != nil && selected.Plugin.ID == e.Plugin.ID
				card := ui.Column(c.Key("pmk-card-"+e.Plugin.ID)).FillWidth().Padding(8, 10).Gap(3).
					Radius(theme.RadiusRow).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).
					Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
				if active {
					card.BorderColor(p.Accent).Background(p.Accent.Alpha(0.08))
				} else if card.Hovered() {
					card.Background(p.Hover)
				}
				card.Children(func() {
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
						ui.Text(c, e.Plugin.Name).FontSize(12).Bold().TextColor(p.Text).Grow(1).SingleLine().Ellipsis("…")
						if e.UpdateAvailable {
							ui.Text(c, a.tr("可更新", "Update")).FontSize(9.5).Bold().TextColor(p.Accent)
						} else if e.Installed {
							ui.Text(c, a.tr("已安装", "Installed")).FontSize(9.5).Bold().TextColor(p.Success)
						}
					})
					ui.Text(c, e.Plugin.Summary).FontSize(10.5).TextColor(p.TextMuted).SingleLine().Ellipsis("…")
					ui.Textf(c, "v%s · %s", e.Plugin.Latest, e.RegistryName).FontSize(9.5).TextColor(p.TextDim).SingleLine()
				})
				if card.Clicked() {
					mk.SelectedID = e.Plugin.ID
				}
			}
		})

		// Right detail pane
		if selected != nil {
			sel := *selected
			var compatReport plugins.CompatibilityReport
			support := ""
			if a.plugins.mgr != nil && sel.LatestVersion != nil && len(sel.LatestVersion.Artifacts) > 0 {
				compatReport = a.plugins.mgr.CompatibilityReport(*sel.LatestVersion)
				support = compatReport.Status
			}
			a.ensureMarketplaceReadmeLoaded(sel)
			ui.Column(c).Grow(1).MinWidth(0).Padding(12, 14).Gap(10).Radius(theme.RadiusCard).
				Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
						ui.Text(c, sel.Plugin.Name).FontSize(14).Bold().TextColor(p.Text)
						ui.Textf(c, "%s · v%s · %s", sel.Plugin.ID, sel.Plugin.Latest, sel.Plugin.Publisher).
							FontSize(10.5).TextColor(p.TextDim)
					})
					if support == "unsupported" && (!sel.Installed || sel.UpdateAvailable) {
						ui.Text(c, a.tr("此版本不兼容", "Incompatible version")).FontSize(11).TextColor(p.Warning)
					} else if sel.UpdateAvailable && sel.LatestVersion != nil {
						if wincPillBtn(c, p, "pmk-upgrade-btn", fmt.Sprintf(a.tr("更新至 v%s", "Update to v%s"), sel.LatestVersion.Version), true) && !mk.Installing {
							a.requestInstallMarketplaceEntry(sel, true)
						}
					} else if !sel.Installed && sel.LatestVersion != nil {
						if wincPillBtn(c, p, "pmk-install-btn", a.tr("安装", "Install"), true) && !mk.Installing {
							a.requestInstallMarketplaceEntry(sel, false)
						}
					} else if sel.Installed {
						hasConfig := false
						canUninstall := true
						if a.plugins.mgr != nil {
							if inst, ok := a.plugins.mgr.Instance(sel.Plugin.ID); ok {
								hasConfig = len(inst.Manifest.Contributes.SettingsSchema) > 0
								if inst.Source != plugins.SourceInstalled {
									canUninstall = false
								}
							}
						}
						if hasConfig && wincPillBtn(c, p, "pmk-cfg-btn", a.tr("配置", "Configure"), false) {
							mk.SubTab = "installed"
							a.selectPluginForConfig(sel.Plugin.ID)
						}
						if canUninstall && wincPillBtn(c, p, "pmk-uninst-btn", a.tr("卸载", "Uninstall"), false) && !mk.Installing {
							a.uninstallPluginAsync(sel.Plugin.ID)
						}
					}
				})
				ui.Text(c, sel.Plugin.Summary).FontSize(11.5).TextColor(p.TextMuted).Wrap()
				if support != "" {
					detail := a.formatCompatibilityMessage(compatReport)
					col := p.TextMuted
					if support == "unsupported" {
						col = p.Warning
					}
					ui.Text(c, detail).FontSize(11).TextColor(col).Wrap()
				}

				if sel.LatestVersion != nil && len(sel.LatestVersion.Permissions) > 0 {
					ui.Column(c).FillWidth().Padding(8, 10).Gap(4).Radius(theme.RadiusRow).
						Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
						ui.Text(c, a.tr("所需权限（SHA-256 校验安装）", "Requested Permissions (SHA-256 Verified)")).
							FontSize(11).Bold().TextColor(p.Text)
						for _, perm := range sel.LatestVersion.Permissions {
							ui.Text(c, "• "+describePluginPermission(a, perm)).FontSize(10.5).TextColor(p.TextMuted).Wrap()
						}
					})
				}

				readme := mk.ReadmeCache[sel.Plugin.ID]
				if readme == "" && sel.LatestVersion != nil && strings.TrimSpace(sel.LatestVersion.Changelog) != "" {
					readme = "### 更新日志\n\n" + sel.LatestVersion.Changelog
				}
				if readme != "" {
					if mk.ReadmeMdOpts == nil || mk.ReadmeMdPalette != string(p.ID) || mk.ReadmeMdDark != p.Dark {
						mk.ReadmeMdOpts = &markdown.Options{Theme: buildMarkdownTheme(p, 12)}
						mk.ReadmeMdPalette = string(p.ID)
						mk.ReadmeMdDark = p.Dark
					}
					markdown.View(c.Key("pmk-readme-"+sel.Plugin.ID), readme, mk.ReadmeMdOpts).FillWidth()
				}
			})
		}
	})
}

func (a *App) settingsPluginsInstalledTab(c *ui.Context, p theme.Palette) {
	if a.plugins.mgr == nil {
		return
	}
	mk := &a.plugins.market
	registry := a.plugins.mgr.Registry()
	if issues := registry.Diagnostics(); len(issues) != 0 {
		pluginSettingsCard(c, p, a.tr("未加载的插件", "Skipped plugins"), func() {
			for _, issue := range issues {
				ui.Text(c, issue.Dir).FontSize(11).Bold().TextColor(p.Text).Wrap()
				ui.Text(c, issue.Message).FontSize(10.5).TextColor(p.Error).Wrap()
			}
		})
	}
	snaps := registry.List()
	pluginSettingsCard(c, p, a.tr("插件视图渲染偏好", "Plugin Surface Rendering"), func() {
		curPref := plugins.NormalizeRendererPreference(a.cfg.Plugins.RendererPreference)
		ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
			opts := [][2]string{
				{plugins.RendererPreferencePlugin, a.tr("按插件默认", "Plugin Default")},
				{plugins.RendererPreferenceNative, a.tr("优先原生渲染", "Prefer Native")},
				{plugins.RendererPreferenceWebView, a.tr("优先 WebView", "Prefer WebView")},
			}
			for _, opt := range opts {
				val, lbl := opt[0], opt[1]
				if wincPillBtn(c, p, "pmk-rpref-"+val, lbl, curPref == val) && curPref != val {
					if val == plugins.RendererPreferencePlugin {
						a.cfg.Plugins.RendererPreference = ""
					} else {
						a.cfg.Plugins.RendererPreference = val
					}
					a.persistSettings()
					a.syncPluginConfigSnapshot()
				}
			}
			if n := len(a.cfg.Plugins.RendererOverrides); n > 0 {
				ui.Box(c).Grow(1)
				if wincPillBtn(c, p, "pmk-rpref-clear", fmt.Sprintf(a.tr("清除单项覆盖 (%d)", "Reset Per-View Overrides (%d)"), n), false) {
					a.cfg.Plugins.RendererOverrides = nil
					a.persistSettings()
					a.syncPluginConfigSnapshot()
				}
			}
		})
		ui.Text(c, a.tr("仅对同时提供原生与 WebView 渲染器的插件生效；也可在面板或编辑器顶部栏按单个视图单独切换。",
			"Applies to plugins offering both native and WebView renderers. You can also toggle per view in its title bar.")).
			FontSize(10.5).TextColor(p.TextDim).Wrap()
	})
	if len(snaps) == 0 {
		pluginSettingsCard(c, p, a.tr("已安装插件", "Installed Plugins"), func() {
			ui.Text(c, a.tr("当前尚未安装任何插件。可前往「发现市场」安装，或在「插件源与本地加载」添加本地开发目录。",
				"No plugins installed yet. Browse Discover or load a local plugin under Registries & Dev.")).
				FontSize(11.5).TextColor(p.TextMuted).Wrap()
		})
		return
	}

	for _, s := range snaps {
		snap := s
		id := snap.Manifest.ID
		pluginSettingsCard(c, p, fmt.Sprintf("%s  (v%s · %s)", snap.Manifest.Name, snap.Manifest.Version, snap.Source), func() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
					ui.Text(c, snap.Manifest.Description).FontSize(11).TextColor(p.TextMuted).Wrap()
					statusLine := fmt.Sprintf("ID: %s · %s", id, snap.State)
					if snap.StatusText != "" {
						statusLine += " · " + snap.StatusText
					}
					ui.Text(c, statusLine).FontSize(10).TextColor(p.TextDim)
					for _, editor := range snap.Manifest.Contributes.Editors {
						ed := editor
						ui.Row(c.Key("pmk-ed-" + id + "-" + ed.ID)).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
							ui.Textf(c, a.tr("编辑器 %s · %s", "Editor %s · %s"), ed.Title, strings.Join(ed.Extensions, ", ")).
								FontSize(11).TextColor(p.TextMuted).Grow(1).MinWidth(0).Wrap()
							if snap.Trusted && !a.cfg.Plugins.Disabled[id] && len(ed.Extensions) > 0 {
								allDef, _ := a.pluginEditorDefaultState(id, ed)
								if allDef {
									ui.Text(c, a.tr("已设为默认", "Default")).FontSize(10.5).Bold().TextColor(p.Success).Shrink(0)
									if wincPillBtn(c, p, "pmk-ed-undef-"+id+"-"+ed.ID, a.tr("恢复内置", "Reset Default"), false) {
										a.setPluginEditorDefault(id, ed, false)
									}
								} else {
									if wincPillBtn(c, p, "pmk-ed-def-"+id+"-"+ed.ID, a.tr("设为默认", "Set Default"), false) {
										a.setPluginEditorDefault(id, ed, true)
									}
								}
							}
						})
					}
					for _, panel := range snap.Manifest.Contributes.Panels {
						ui.Textf(c, a.tr("面板 %s · %s", "Panel %s · %s"), panel.Title, panel.Location).
							FontSize(11).TextColor(p.TextMuted).Wrap()
					}
					if !snap.Trusted {
						ui.Text(c, a.tr("尚未授权，此插件不会启动。", "This plugin cannot start until approved.")).
							FontSize(11).TextColor(p.Warning).Wrap()
					} else if snap.Manifest.Contributes.HasExtensions() {
						if len(snap.Manifest.Contributes.Editors) > 0 {
							ui.Text(c, a.tr("在文件或标签的右键菜单中选择「打开方式」。", "Use Open With from the file or tab context menu.")).
								FontSize(11).TextColor(p.TextDim).Wrap()
						}
						if len(snap.Manifest.Contributes.Panels) > 0 {
							ui.Text(c, a.tr("可在插件中心搜索或固定工具面板。", "Find or pin tool panels in Plugin Center.")).FontSize(11).TextColor(p.TextDim).Wrap()
						}
						ui.Text(c, a.tr("本机独立进程，未启用系统级沙箱。", "Local process running without an OS sandbox.")).FontSize(11).TextColor(p.TextMuted).Wrap()
						if instance, ok := a.plugins.mgr.Instance(id); ok {
							for _, permission := range a.plugins.mgr.EffectivePermissions(instance) {
								description := describePluginPermission(a, permission)
								if permission == godeplugin.PermissionWebView && !a.plugins.mgr.WebViewAvailable(id) {
									description += a.tr("（当前不可用，优先使用原生备选）", " (currently unavailable, using a native alternative when provided)")
								}
								ui.Text(c, description).FontSize(11).TextColor(p.TextMuted).Wrap()
							}
						}
					}
					if snap.LastError != "" {
						ui.Text(c, snap.LastError).FontSize(10.5).TextColor(p.Error).Wrap()
					}
				})
				enabled := !a.cfg.Plugins.Disabled[id]
				prev := enabled
				ui.Switch(c.Key("pmk-en-"+id), &enabled)
				if enabled != prev && (enabled || !a.blockMarketplaceChange(id)) {
					if a.cfg.Plugins.Disabled == nil {
						a.cfg.Plugins.Disabled = map[string]bool{}
					}
					if enabled {
						delete(a.cfg.Plugins.Disabled, id)
					} else {
						a.releaseFileEditors(id)
						a.cfg.Plugins.Disabled[id] = true
						a.clearPluginUIOnDisableOrUninstall(id, false)
						mgr := a.plugins.mgr
						pid := id
						go func() {
							_ = mgr.StopPlugin(pid)
							a.postUI(func() {})
						}()
					}
					a.persistSettings()
					a.syncPluginMCPBridge()
				}
			})

			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
				if snap.Trusted && len(snap.Manifest.Contributes.SettingsSchema) > 0 {
					isOpen := mk.ConfigPluginID == id
					if wincPillBtn(c, p, "pmk-open-cfg-"+id, a.tr("配置", "Configure"), isOpen) {
						if isOpen {
							mk.ConfigPluginID = ""
						} else {
							a.selectPluginForConfig(id)
						}
					}
				}
				if snap.State == plugins.StateFaulted {
					if wincPillBtn(c, p, "pmk-reset-"+id, a.tr("解除熔断并重启", "Reset & Restart"), true) {
						if inst, ok := a.plugins.mgr.Instance(id); ok {
							inst.ResetCircuitBreaker()
						}
					}
				}
				if wincPillBtn(c, p, "pmk-logs-"+id, a.tr("运行日志", "Logs"), mk.ShowLogsPluginID == id) {
					if mk.ShowLogsPluginID == id {
						mk.ShowLogsPluginID = ""
					} else {
						mk.ShowLogsPluginID = id
					}
				}
				if snap.Source == plugins.SourceInstalled {
					if wincPillBtn(c, p, "pmk-del-"+id, a.tr("卸载", "Uninstall"), false) {
						a.uninstallPluginAsync(id)
					}
				}
			})

			// Dynamic JSON Schema Settings Form
			if snap.Trusted && mk.ConfigPluginID == id {
				ui.Column(c).FillWidth().Padding(10, 12).Gap(8).Radius(theme.RadiusRow).
					Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
					// Plugin-contributed Settings Actions (e.g. OAuth 2.0 1-Click Login / Switch Site / Logout)
					if len(snap.Manifest.Contributes.SettingsActions) > 0 {
						authMode := strings.TrimSpace(mk.ConfigDraft["authMode"])
						if authMode == "" {
							authMode = "oauth2"
						}
						if authMode == "oauth2" {
							savedCfg := a.cfg.Plugins.Configs[id]
							oauthAcc := strings.TrimSpace(savedCfg["oauthAccountName"])
							oauthSite := strings.TrimSpace(savedCfg["siteURL"])
							if oauthAcc != "" || strings.TrimSpace(savedCfg["oauthCloudId"]) != "" {
								ui.Row(c).FillWidth().Padding(6, 10).Gap(6).AlignItems(ui.Center).
									Radius(theme.RadiusRow).Background(p.Success.Alpha(0.10)).
									BorderWidth(1).BorderColor(p.Success.Alpha(0.30)).Children(func() {
									label := a.tr("OAuth 已登录", "OAuth Connected")
									if oauthAcc != "" {
										label += "：" + oauthAcc
									}
									if oauthSite != "" {
										label += " · " + oauthSite
									}
									ui.Text(c, label).FontSize(11).Bold().TextColor(p.Success).Wrap()
								})
							}
							ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Children(func() {
								for _, act := range snap.Manifest.Contributes.SettingsActions {
									actCopy := act
									if wincPillBtn(c, p, "pmk-sact-"+id+"-"+actCopy.ID, actCopy.Label, actCopy.Primary) {
										_ = a.savePluginConfigForm(id)
										a.executePluginAction(id, godeplugin.ActionExecuteParams{
											ActionID: actCopy.ID,
											Payload:  actCopy.Payload,
										})
									}
								}
							})
						}
					}

					for _, f := range snap.Manifest.Contributes.SettingsSchema {
						field := f
						if !pluginSettingFieldVisible(field, mk.ConfigDraft) {
							continue
						}
						ui.Column(c).FillWidth().Gap(3).Children(func() {
							ui.Text(c, field.Label).FontSize(11).Bold().TextColor(p.Text)
							if field.Type == "enum" && len(field.Options) > 0 {
								curVal := strings.TrimSpace(mk.ConfigDraft[field.Key])
								if curVal == "" {
									curVal = field.Default
								}
								ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
									for _, opt := range field.Options {
										o := opt
										lbl := formatPluginEnumOption(a, field.Key, o)
										if wincPillBtn(c, p, "pmk-enum-"+id+"-"+field.Key+"-"+o, lbl, strings.EqualFold(curVal, o)) {
											mk.ConfigDraft[field.Key] = o
										}
									}
								})
							} else if field.Type == "secret" {
								savedRef := a.cfg.Plugins.SecretRefs[id][field.Key]
								hasSaved := secrets.Has(secrets.ServicePlugins, savedRef)
								ph := field.Placeholder
								if hasSaved {
									ph = a.tr("已保存于系统钥匙串（留空保持不变，或输入新值覆盖）", "Saved in Keychain (leave blank to keep)")
								}
								v := mk.SecretDraft[field.Key]
								ui.TextInput(c.Key("pmk-sec-"+id+"-"+field.Key), &v).FillWidth().Placeholder(ph)
								mk.SecretDraft[field.Key] = v
							} else {
								v := mk.ConfigDraft[field.Key]
								ui.TextInput(c.Key("pmk-cfg-"+id+"-"+field.Key), &v).FillWidth().Placeholder(field.Placeholder)
								mk.ConfigDraft[field.Key] = v
							}
							if field.Description != "" {
								ui.Text(c, field.Description).FontSize(10).TextColor(p.TextDim).Wrap()
							}
						})
					}
					ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
						if wincPillBtn(c, p, "pmk-save-cfg-"+id, a.tr("保存配置", "Save Settings"), true) {
							mk.ConnTestPluginID = id
							if err := a.savePluginConfigForm(id); err != nil {
								mk.ConnTestOK = false
								mk.ConnTestMsg = err.Error()
							} else {
								mk.ConnTestOK = true
								mk.ConnTestMsg = a.tr("配置已保存并热推送至插件", "Settings saved and pushed to plugin")
							}
						}
						if wincPillBtn(c, p, "pmk-test-conn-"+id, a.tr("测试连接", "Test Connection"), false) && !mk.ConnTestRunning {
							mk.ConnTestPluginID = id
							if a.cfg.Plugins.Disabled[id] {
								mk.ConnTestOK = false
								mk.ConnTestMsg = a.tr("该插件当前已禁用，请先启用开关后再测试连接", "Enable this plugin before testing connection")
							} else if err := a.savePluginConfigForm(id); err != nil {
								mk.ConnTestOK = false
								mk.ConnTestMsg = err.Error()
							} else {
								mk.ConnTestRunning = true
								mk.ConnTestMsg = a.tr("正在测试连接...", "Testing connection...")
								mgr := a.plugins.mgr
								pid := id
								go func() {
									ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
									defer cancel()
									res, err := mgr.TestConnection(ctx, pid)
									a.postUI(func() {
										mk.ConnTestRunning = false
										if mk.ConnTestPluginID != pid {
											return
										}
										if err != nil {
											mk.ConnTestOK = false
											mk.ConnTestMsg = err.Error()
										} else {
											mk.ConnTestOK = res.OK
											mk.ConnTestMsg = res.Message
										}
									})
								}()
							}
						}
					})
					if mk.ConnTestMsg != "" && (mk.ConnTestPluginID == "" || mk.ConnTestPluginID == id) {
						col := p.Error
						if mk.ConnTestOK {
							col = p.Success
						}
						ui.Text(c, mk.ConnTestMsg).FontSize(11).TextColor(col).Wrap()
					}
				})
			}

			// Captured stderr logs viewer (bounded scroll container)
			if mk.ShowLogsPluginID == id {
				if inst, ok := a.plugins.mgr.Instance(id); ok {
					logs := inst.Logs()
					logText := strings.Join(logs, "\n")
					if logText == "" {
						logText = a.tr("（暂无 stderr 运行日志）", "(no stderr logs yet)")
					}
					ui.Scroll(c.Key("pmk-logs-scroll-" + id)).FillWidth().MaxHeight(220).Radius(theme.RadiusRow).
						Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
						ui.Column(c).FillWidth().Padding(8, 10).Children(func() {
							ui.Text(c, logText).FontSize(10.5).TextColor(p.TextMuted).Wrap()
						})
					})
				}
			}
		})
	}
}

func (a *App) settingsPluginsRegistriesTab(c *ui.Context, p theme.Palette) {
	mk := &a.plugins.market

	// 1. Registered official & private registries
	pluginSettingsCard(c, p, a.tr("插件市场源（支持官方源与企业私有源）", "Plugin Registries (Official & Private)"), func() {
		pendingDeleteRegIdx := -1
		regToggled := false
		for i := range a.cfg.Plugins.Registries {
			idx := i
			reg := &a.cfg.Plugins.Registries[idx]
			ui.Row(c.Key("pmk-reg-"+reg.ID)).FillWidth().Padding(6, 8).Gap(8).AlignItems(ui.Center).
				Radius(theme.RadiusRow).Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
				ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
					ui.Text(c, reg.Name).FontSize(11.5).Bold().TextColor(p.Text)
					ui.Text(c, reg.URL).FontSize(10).TextColor(p.TextDim).SingleLine().Ellipsis("…")
				})
				en := reg.Enabled
				ui.Switch(c.Key("pmk-reg-en-"+reg.ID), &en)
				if en != reg.Enabled {
					reg.Enabled = en
					regToggled = true
				}
				if reg.ID != "official" {
					if wincPillBtn(c, p, "pmk-reg-del-"+reg.ID, a.tr("删除", "Remove"), false) {
						pendingDeleteRegIdx = idx
					}
				}
			})
		}
		if pendingDeleteRegIdx >= 0 && pendingDeleteRegIdx < len(a.cfg.Plugins.Registries) {
			a.cfg.Plugins.Registries = append(a.cfg.Plugins.Registries[:pendingDeleteRegIdx], a.cfg.Plugins.Registries[pendingDeleteRegIdx+1:]...)
			a.persistSettings()
			a.refreshMarketplaceAsync()
		} else if regToggled {
			a.persistSettings()
			a.refreshMarketplaceAsync()
		}

		// Add private registry form
		ui.Column(c).FillWidth().Padding(8, 10).Gap(6).Radius(theme.RadiusRow).Background(p.CardBg).
			BorderWidth(1).BorderColor(p.Border).Children(func() {
			ui.Text(c, a.tr("添加私有插件源", "Add Private Registry")).FontSize(11.5).Bold().TextColor(p.Text)
			ui.TextInput(c.Key("pmk-newreg-name"), &mk.NewRegName).FillWidth().Placeholder(a.tr("源名称（例如：公司内网插件源）", "Registry Name"))
			ui.TextInput(c.Key("pmk-newreg-url"), &mk.NewRegURL).FillWidth().Placeholder("https://internal.corp/gode-plugins/index.json 或 file:///path/index.json")
			ui.TextInput(c.Key("pmk-newreg-tok"), &mk.NewRegToken).FillWidth().Placeholder(a.tr("可选：私有源 Bearer Token（存入系统钥匙串或填 $ENV_VAR）", "Optional Bearer Token (Keychain or $ENV_VAR)"))
			if mk.NewRegErr != "" {
				ui.Text(c, mk.NewRegErr).FontSize(10.5).TextColor(p.Error)
			}
			if wincPillBtn(c, p, "pmk-newreg-add", a.tr("添加并刷新市场", "Add Registry"), true) {
				name := strings.TrimSpace(mk.NewRegName)
				u := strings.TrimSpace(mk.NewRegURL)
				if name == "" || u == "" {
					mk.NewRegErr = a.tr("请填写源名称与索引 URL", "Name and URL are required")
				} else {
					regID := fmt.Sprintf("custom-%d", time.Now().Unix())
					tokRef := ""
					if rawTok := strings.TrimSpace(mk.NewRegToken); rawTok != "" {
						if strings.HasPrefix(rawTok, "$") {
							tokRef = rawTok
						} else if ref, err := secrets.Save(secrets.ServicePlugins, secrets.RegistryAccount(regID), rawTok); err == nil {
							tokRef = ref
						} else {
							mk.NewRegErr = err.Error()
							return
						}
					}
					a.cfg.Plugins.Registries = append(a.cfg.Plugins.Registries, config.PluginRegistryConfig{
						ID:       regID,
						Name:     name,
						URL:      u,
						Enabled:  true,
						TokenRef: tokRef,
					})
					mk.NewRegName, mk.NewRegURL, mk.NewRegToken, mk.NewRegErr = "", "", "", ""
					a.persistSettings()
					a.refreshMarketplaceAsync()
				}
			}
		})
	})

	// 2. Direct archive URL install (with optional SHA-256)
	pluginSettingsCard(c, p, a.tr("通过安装包 URL 直接安装", "Install from Archive URL"), func() {
		ui.TextInput(c.Key("pmk-direct-url"), &mk.DirectArchive).FillWidth().Placeholder("https://.../plugin.tar.gz 或 file:///path/plugin.tar.gz")
		ui.TextInput(c.Key("pmk-direct-sha"), &mk.DirectSHA256).FillWidth().Placeholder(a.tr("推荐：64 位 SHA-256 校验摘要（留空仅限受信任本地包）", "Recommended: 64-hex SHA-256 checksum"))
		if mk.DirectErr != "" {
			ui.Text(c, mk.DirectErr).FontSize(10.5).TextColor(p.Error)
		}
		if wincPillBtn(c, p, "pmk-direct-go", a.tr("校验并安装", "Verify & Install"), false) && !mk.Installing {
			u := strings.TrimSpace(mk.DirectArchive)
			if u == "" {
				mk.DirectErr = a.tr("请输入安装包 URL", "Archive URL is required")
			} else {
				mk.DirectErr = ""
				sha := strings.TrimSpace(mk.DirectSHA256)
				warnLines := []string{
					a.tr("来源：", "Source: ") + u,
				}
				if sha == "" {
					warnLines = append(warnLines, a.tr("未提供 SHA-256 校验摘要：仅建议安装受信任的本地/内网构建包", "No SHA-256 checksum provided: only install trusted packages"))
				} else {
					warnLines = append(warnLines, "SHA-256: "+sha)
				}
				warnLines = append(warnLines, a.tr("旧版插件沿用清单权限。新扩展会在安装前单独请求授权。插件进程没有系统级沙箱。", "Legacy plugins receive their declared permissions. New extensions require a separate approval. Plugin processes have no OS sandbox."))
				a.confirmDirectInstall(u, sha, nil, pluginPermConfirmState{
					Open:        true,
					Title:       a.tr("确认通过 URL 安装插件", "Confirm Direct URL Plugin Install"),
					Subtitle:    a.tr("请确认安装包来源可信后再继续：", "Confirm this archive comes from a trusted source:"),
					Permissions: warnLines,
				})
			}
		}
	})

	// 3. Local dev plugin directories
	pluginSettingsCard(c, p, a.tr("本地开发调试目录", "Local Development Directories"), func() {
		pendingDeleteDevIdx := -1
		for i, dir := range a.cfg.Plugins.DevPluginDirs {
			idx := i
			ui.Row(c.Key(fmt.Sprintf("pmk-devdir-%d", idx))).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, dir).FontSize(11).TextColor(p.TextMuted).Grow(1).SingleLine().Ellipsis("…")
				if wincPillBtn(c, p, fmt.Sprintf("dev-review-%d", idx), a.tr("检查并调试", "Inspect and debug"), false) {
					a.openDeveloperDirectory(dir)
				}
				if wincPillBtn(c, p, fmt.Sprintf("pmk-devdir-rm-%d", idx), a.tr("移除", "Remove"), false) {
					pendingDeleteDevIdx = idx
				}
			})
		}
		if pendingDeleteDevIdx >= 0 && pendingDeleteDevIdx < len(a.cfg.Plugins.DevPluginDirs) && !a.blockFileEditorChange("") {
			a.cfg.Plugins.DevPluginDirs = append(a.cfg.Plugins.DevPluginDirs[:pendingDeleteDevIdx], a.cfg.Plugins.DevPluginDirs[pendingDeleteDevIdx+1:]...)
			a.persistSettings()
			if a.plugins.mgr != nil {
				mgr := a.plugins.mgr
				dirsCopy := append([]string(nil), a.cfg.Plugins.DevPluginDirs...)
				go func() {
					mgr.SetDevDirs(dirsCopy)
					a.postUI(func() {})
				}()
			}
		}
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
			ui.TextInput(c.Key("pmk-devdir-in"), &mk.DevDirInput).Grow(1).Placeholder("/path/to/my-plugin-dir")
			if wincPillBtn(c, p, "pmk-devdir-add", a.tr("加载目录", "Load Dir"), false) {
				d := strings.TrimSpace(mk.DevDirInput)
				if d != "" && !a.blockFileEditorChange("") {
					a.cfg.Plugins.DevPluginDirs = append(a.cfg.Plugins.DevPluginDirs, d)
					mk.DevDirInput = ""
					a.persistSettings()
					a.openDeveloperDirectory(d)
					if a.plugins.mgr != nil {
						mgr := a.plugins.mgr
						dirsCopy := append([]string(nil), a.cfg.Plugins.DevPluginDirs...)
						go func() {
							mgr.SetDevDirs(dirsCopy)
							a.postUI(func() {})
						}()
					}
				}
			}
		})
	})
}

// pluginPermConfirmModal asks the user to explicitly grant permissions before installing
// a new plugin or upgrading a plugin that requests newly added permissions.
func (a *App) pluginPermConfirmModal(c *ui.Context, p theme.Palette) {
	pc := &a.plugins.permConfirm
	if !pc.Open {
		return
	}
	dlgHeight := float32(340)
	if pc.OfferDefaultEditor {
		dlgHeight = 376
	}
	wincDialog(c, p, &pc.Open, 480, dlgHeight, true, func() {
		ui.Column(c).Fill().Padding(16, 18).Gap(10).Children(func() {
			ui.Text(c, pc.Title).FontSize(14).Bold().TextColor(p.Text)
			if pc.Subtitle != "" {
				ui.Text(c, pc.Subtitle).FontSize(11.5).TextColor(p.TextMuted).Wrap()
			}
			ui.Scroll(c.Key("pperm-scroll")).Grow(1).MinHeight(0).FillWidth().Children(func() {
				ui.Column(c).FillWidth().Padding(10, 12).Gap(6).Radius(theme.RadiusCard).
					Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
					if len(pc.Permissions) == 0 {
						ui.Text(c, a.tr("该插件未申请额外敏感权限。", "This plugin requests no special permissions.")).
							FontSize(11.5).TextColor(p.TextMuted)
					}
					for _, perm := range pc.Permissions {
						ui.Text(c, "• "+describePluginPermission(a, perm)).FontSize(11.5).TextColor(p.Text).Wrap()
					}
				})
			})
			if pc.OfferDefaultEditor {
				defLabel := a.tr("设为对应文件后缀的默认编辑器（保留已有默认设置）", "Set as default editor for its file extensions (keeps existing defaults)")
				if len(pc.DefaultExtensions) > 0 {
					defLabel = fmt.Sprintf(
						a.tr("设为 %s 的默认编辑器（保留已有默认设置）", "Set as default editor for %s (keeps existing defaults)"),
						strings.Join(pc.DefaultExtensions, ", "),
					)
				}
				ui.Checkbox(c.Key("pperm-default-editor"), &pc.SetAsDefaultEditor, defLabel)
			}
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Box(c).Grow(1)
				if wincPillBtn(c, p, "pperm-cancel", a.tr("取消", "Cancel"), false) {
					pc.Open = false
				}
				if wincPillBtn(c, p, "pperm-confirm", a.tr("授权并安装", "Grant & Install"), true) && pc.Open {
					fn := pc.OnConfirm
					pc.OnConfirm = nil
					if fn != nil {
						fn()
					}
					pc.Open = false
				}
			})
		})
	})
	if !pc.Open && pc.OnConfirm != nil {
		pc.OnConfirm = nil
		a.plugins.market.directInstallSeq++
	}
}

func (a *App) formatCompatibilityMessage(rep plugins.CompatibilityReport) string {
	var reasons []string
	if rep.VersionMismatch {
		reasons = append(reasons, fmt.Sprintf(
			a.tr("需要 Gode %s（当前 %s）", "Requires Gode %s (current %s)"),
			rep.RequiredGodeVersion, rep.CurrentGodeVersion,
		))
	}
	if rep.ProtocolMismatch {
		reasons = append(reasons, fmt.Sprintf(
			a.tr("插件协议 v%d 不兼容（当前支持 v%d）", "Protocol v%d incompatible (host supports v%d)"),
			rep.RequiredProtocol, rep.HostProtocol,
		))
	}
	if rep.MissingPlatform {
		reasons = append(reasons, fmt.Sprintf(
			a.tr("缺少当前平台 (%s) 的安装包", "No package available for %s"),
			rep.Platform,
		))
	}
	if len(rep.MissingCapabilities) > 0 {
		reasons = append(reasons, fmt.Sprintf(
			a.tr("缺少宿主能力：%s", "Missing host capabilities: %s"),
			strings.Join(rep.MissingCapabilities, ", "),
		))
	}
	switch rep.Status {
	case "supported":
		return a.tr("当前宿主具备全部入口所需的能力", "All required providers supported")
	case "fallback":
		return a.tr("当前平台使用备选渲染器", "An alternative renderer will be used")
	case "partial":
		if len(reasons) > 0 {
			return a.tr("仅部分入口可用：", "Some providers are unavailable: ") + strings.Join(reasons, "；")
		}
		return a.tr("仅部分入口可用", "Some providers are unavailable")
	case "legacy":
		return a.tr("使用原有协议入口", "Legacy entries available")
	case "unspecified":
		return a.tr("旧索引未列出能力，安装时检查清单", "Capabilities not listed. Checked during install.")
	case "unsupported":
		if len(reasons) > 0 {
			return a.tr("不兼容原因：", "Incompatible: ") + strings.Join(reasons, "；")
		}
		return a.tr("请检查平台、最低宿主版本和渲染器要求", "Check platform, minimum host version and required renderers")
	default:
		return ""
	}
}

// pluginUpdateCount returns the number of installed plugins that have a
// compatible newer version available in the cached marketplace entries.
func (a *App) pluginUpdateCount() int {
	n := 0
	for _, e := range a.plugins.market.Entries {
		if !e.Installed || !e.UpdateAvailable || e.LatestVersion == nil {
			continue
		}
		if a.plugins.mgr != nil && len(e.LatestVersion.Artifacts) > 0 && a.plugins.mgr.Compatibility(*e.LatestVersion) == "unsupported" {
			continue
		}
		n++
	}
	return n
}

// checkPluginUpdatesOnStartupAsync silently checks enabled marketplace
// registries shortly after startup when at least one plugin is installed.
func (a *App) checkPluginUpdatesOnStartupAsync() {
	if a.plugins.registry == nil || a.plugins.installer == nil || a.plugins.mgr == nil {
		return
	}
	mk := &a.plugins.market
	if mk.StartupChecked || mk.Loading || a.plugins.mgr.PluginCount() == 0 {
		return
	}
	hasEnabledReg := false
	for _, r := range a.cfg.Plugins.Registries {
		if r.Enabled && strings.TrimSpace(r.URL) != "" {
			hasEnabledReg = true
			break
		}
	}
	if !hasEnabledReg {
		return
	}
	mk.StartupChecked = true
	mk.Loading = true
	regs := append([]config.PluginRegistryConfig(nil), a.cfg.Plugins.Registries...)
	rc := a.plugins.registry
	ins := a.plugins.installer
	mgr := a.plugins.mgr
	run := func(publish func(func())) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		entries, errs := rc.FetchAll(ctx, regs, ins.LoadInstalled(), mgr.List())
		publish(func() {
			mk.Loading = false
			if a.plugins.registry != rc || a.plugins.installer != ins || a.plugins.mgr != mgr {
				return
			}
			// Keep startup checks silent on network errors when no remote registry succeeded.
			if len(errs) > 0 && len(entries) == 0 {
				return
			}
			mk.Entries = entries
			mk.LoadedOnce = true
			if len(errs) == 0 {
				mk.FetchErrs = nil
			}
			if mk.StartupNotified {
				return
			}
			var updatable []string
			for _, e := range entries {
				if !e.Installed || !e.UpdateAvailable || e.LatestVersion == nil {
					continue
				}
				if len(e.LatestVersion.Artifacts) > 0 && mgr.Compatibility(*e.LatestVersion) == "unsupported" {
					continue
				}
				updatable = append(updatable, fmt.Sprintf("%s v%s", e.Plugin.Name, e.LatestVersion.Version))
			}
			if len(updatable) > 0 {
				mk.StartupNotified = true
				a.notifyToast(
					a.tr("发现插件更新", "Plugin Updates Available"),
					fmt.Sprintf(a.tr("%s 可在「设置 → 插件市场」更新", "%s available in Settings → Plugins"), strings.Join(updatable, "、")),
					"info",
				)
			}
		})
	}
	if a.isHeadless() {
		run(func(fn func()) { fn() })
		return
	}
	go run(a.postUI)
}

func (a *App) refreshMarketplaceAsync() {
	if a.plugins.registry == nil || a.plugins.installer == nil || a.plugins.mgr == nil {
		return
	}
	mk := &a.plugins.market
	mk.Loading = true
	mk.LoadedOnce = true
	regs := append([]config.PluginRegistryConfig(nil), a.cfg.Plugins.Registries...)
	rc := a.plugins.registry
	ins := a.plugins.installer
	mgr := a.plugins.mgr
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		entries, errs := rc.FetchAll(ctx, regs, ins.LoadInstalled(), mgr.List())
		a.postUI(func() {
			mk.Loading = false
			mk.Entries = entries
			mk.FetchErrs = errs
		})
	}()
}

func (a *App) ensureMarketplaceReadmeLoaded(e plugins.MarketplaceEntry) {
	mk := &a.plugins.market
	if mk.ReadmeAttempted == nil {
		mk.ReadmeAttempted = make(map[string]bool)
	}
	if mk.ReadmeCache[e.Plugin.ID] != "" || mk.ReadmeLoading[e.Plugin.ID] || mk.ReadmeAttempted[e.Plugin.ID] {
		return
	}
	// Fallback to local README.md for already-installed/bundled plugins when ReadmeURL is absent.
	if e.Plugin.ReadmeURL == "" {
		mk.ReadmeAttempted[e.Plugin.ID] = true
		if a.plugins.mgr != nil {
			if inst, ok := a.plugins.mgr.Instance(e.Plugin.ID); ok && inst.Dir != "" {
				localDir := inst.Dir
				pid := e.Plugin.ID
				go func() {
					b, err := os.ReadFile(filepath.Join(localDir, "README.md"))
					if err == nil && len(b) > 0 {
						a.postUI(func() {
							mk.ReadmeCache[pid] = string(b)
						})
					}
				}()
			}
		}
		return
	}
	if a.plugins.registry == nil {
		return
	}
	mk.ReadmeLoading[e.Plugin.ID] = true
	mk.ReadmeAttempted[e.Plugin.ID] = true
	rc := a.plugins.registry
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		md, err := rc.FetchReadme(ctx, e.RegistryURL, e.Plugin.ReadmeURL, e.RegistryTokenRef)
		a.postUI(func() {
			mk.ReadmeLoading[e.Plugin.ID] = false
			if err == nil && md != "" {
				mk.ReadmeCache[e.Plugin.ID] = md
			}
		})
	}()
}

func marketplaceVersionHasEditors(entry plugins.MarketplaceEntry, ver plugins.RegistryVersion) bool {
	if ver.CapabilityProfile != nil {
		for _, pr := range ver.CapabilityProfile.Providers {
			if pr.Point == "editor" {
				return true
			}
		}
		return false
	}
	return strings.EqualFold(entry.Plugin.Category, "editor")
}

func (a *App) requestInstallMarketplaceEntry(entry plugins.MarketplaceEntry, isUpgrade bool) {
	if entry.LatestVersion == nil || a.plugins.installer == nil || a.plugins.permConfirm.Open {
		return
	}
	ver := *entry.LatestVersion
	ver.Permissions = slices.Clone(ver.Permissions)
	ver.Artifacts = maps.Clone(ver.Artifacts)
	ins, mgr, eng := a.plugins.installer, a.plugins.mgr, a.eng
	permsToPrompt := slices.Clone(ver.Permissions)
	if isUpgrade {
		permsToPrompt = ins.RequiredPermissions(entry.Plugin.ID, ver.Permissions)
	}
	a.plugins.market.directInstallSeq++
	seq := a.plugins.market.directInstallSeq
	doInstall := func(setDefault bool) {
		if a.plugins.market.directInstallSeq != seq || a.plugins.mgr != mgr || a.eng != eng || a.plugins.installer != ins || a.plugins.market.Installing {
			return
		}
		if len(plugins.PermissionDiff(permsToPrompt, ins.RequiredPermissions(entry.Plugin.ID, ver.Permissions))) != 0 {
			a.plugins.market.InstallErr = a.tr("安装授权已变化，请重新核对权限。", "Installed permissions changed. Review the update again.")
			return
		}
		a.plugins.market.directInstallSeq++
		a.installMarketplaceEntryAsyncWithDefault(entry, ver, setDefault)
	}
	// If upgrading with no newly added permissions, install directly.
	if isUpgrade && len(permsToPrompt) == 0 {
		doInstall(false)
		return
	}
	title := fmt.Sprintf(a.tr("安装插件 %s v%s", "Install %s v%s"), entry.Plugin.Name, ver.Version)
	sub := a.tr("安装前将自动校验 SHA-256 摘要。请确认授予以下权限：", "Archive SHA-256 will be verified automatically. Confirm these permissions:")
	if isUpgrade {
		title = fmt.Sprintf(a.tr("更新插件 %s 至 v%s", "Update %s to v%s"), entry.Plugin.Name, ver.Version)
		sub = a.tr("新版本申请了以下新增权限，请确认后继续更新：", "This update requests newly added permissions:")
	}
	if art, ok := ver.ArtifactForPlatform("", ""); ok && art.SHA256 != "" {
		sub += "\nSHA-256  " + art.SHA256
	}
	offerDefault := !isUpgrade && marketplaceVersionHasEditors(entry, ver)
	a.plugins.permConfirm = pluginPermConfirmState{
		PluginID:           entry.Plugin.ID,
		Open:               true,
		Title:              title,
		Subtitle:           sub,
		Permissions:        permsToPrompt,
		IsUpgrade:          isUpgrade,
		OfferDefaultEditor: offerDefault,
		SetAsDefaultEditor: offerDefault,
		OnConfirm: func() {
			if a.plugins.permConfirm.Open && a.plugins.permConfirm.PluginID == entry.Plugin.ID {
				doInstall(a.plugins.permConfirm.OfferDefaultEditor && a.plugins.permConfirm.SetAsDefaultEditor)
			}
		},
	}
}

// The installer also checks the package lease. Check the development
// overlay here first, before closing even a clean document or panel.
func (a *App) blockMarketplaceChange(id string) bool {
	if d := a.plugins.developer; d != nil && (d.active != nil || d.busy) && d.initial.Report.ID == id {
		a.plugins.market.InstallErr = a.tr("请先在插件开发面板中停止此插件，再修改安装版本。", "Stop this plugin in Plugin Development before changing the installation.")
		return true
	}
	return a.blockFileEditorChange(id)
}

func (a *App) installMarketplaceEntryAsync(entry plugins.MarketplaceEntry, ver plugins.RegistryVersion) {
	a.installMarketplaceEntryAsyncWithDefault(entry, ver, false)
}

func (a *App) installMarketplaceEntryAsyncWithDefault(entry plugins.MarketplaceEntry, ver plugins.RegistryVersion, setDefault bool) {
	if a.plugins.installer == nil || a.blockMarketplaceChange(entry.Plugin.ID) {
		return
	}
	mk := &a.plugins.market
	mk.Installing = true
	mk.InstallErr = ""
	ins, mgr, eng := a.plugins.installer, a.plugins.mgr, a.eng
	current := func() bool { return a.plugins.installer == ins && a.plugins.mgr == mgr && a.eng == eng }
	guard, restore := a.guardPluginUpgrade(current)
	curVer := buildinfo.Current().Version
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		rec, err := ins.InstallFromRegistry(ctx, entry, ver, ver.Permissions, curVer, func(prog plugins.InstallProgress) {
			a.postUI(func() {
				if current() {
					mk.InstallProgress = prog
				}
			})
		}, guard)
		a.postUI(func() {
			mk.Installing = false
			if !current() {
				return
			}
			if err != nil {
				restore()
				mk.InstallErr = err.Error()
				a.notifyToast(a.tr("插件安装失败", "Plugin Install Failed"), err.Error(), "error")
				return
			}
			if setDefault {
				a.applyPluginEditorDefaults(rec.ID, false)
			}
			a.notifyToast(a.tr("插件已安装", "Plugin Installed"), fmt.Sprintf("%s v%s", entry.Plugin.Name, rec.Version), "ok")
			a.syncPluginMCPBridge()
			a.refreshMarketplaceAsync()
		})
	}()
}

// Check the original form and catalog both when presenting a review and
// when accepting it. An install itself changes the catalog on success.
func (a *App) directInstallGuard(archiveURL string) func() bool {
	mk := &a.plugins.market
	ins, mgr, eng := a.plugins.installer, a.plugins.mgr, a.eng
	inputSHA := strings.TrimSpace(mk.DirectSHA256)
	var version uint64
	if mgr != nil {
		version = mgr.CatalogVersion()
	}
	return func() bool {
		return a.plugins.installer == ins && a.plugins.mgr == mgr && a.eng == eng &&
			a.settingsOpen && a.settingsPage == "plugins" && mk.SubTab == "registries" &&
			strings.TrimSpace(mk.DirectArchive) == archiveURL && strings.TrimSpace(mk.DirectSHA256) == inputSHA &&
			(mgr == nil || mgr.CatalogVersion() == version)
	}
}

func (a *App) confirmDirectInstall(archiveURL, digest string, grants []string, prompt pluginPermConfirmState) {
	mk := &a.plugins.market
	mk.directInstallSeq++
	seq := mk.directInstallSeq
	current := a.directInstallGuard(archiveURL)
	prompt.OnConfirm = func() {
		if !a.plugins.permConfirm.Open || mk.directInstallSeq != seq || mk.Installing || !current() {
			return
		}
		if prompt.PluginID != "" {
			if len(plugins.PermissionDiff(prompt.Permissions, a.plugins.installer.RequiredPermissions(prompt.PluginID, grants))) > 0 {
				mk.InstallErr = a.tr("安装授权已变化，请重新核对权限。", "Installed permissions changed. Review the update again.")
				return
			}
			if a.blockMarketplaceChange(prompt.PluginID) {
				return
			}
		}
		setDefault := a.plugins.permConfirm.OfferDefaultEditor && a.plugins.permConfirm.SetAsDefaultEditor
		a.installDirectURLAsyncWithDefault(archiveURL, digest, grants, setDefault)
	}
	a.plugins.permConfirm = prompt
}

func (a *App) installDirectURLAsync(archiveURL, sha256Hex string, grants []string) {
	a.installDirectURLAsyncWithDefault(archiveURL, sha256Hex, grants, false)
}

func (a *App) installDirectURLAsyncWithDefault(archiveURL, sha256Hex string, grants []string, setDefault bool) {
	ins, mgr, eng := a.plugins.installer, a.plugins.mgr, a.eng
	if ins == nil || a.plugins.market.Installing {
		return
	}
	mk := &a.plugins.market
	mk.Installing = true
	mk.InstallErr = ""
	mk.InstallProgress = plugins.InstallProgress{}
	mk.directInstallSeq++
	seq := mk.directInstallSeq
	canReview := a.directInstallGuard(archiveURL)
	inputSHA := strings.TrimSpace(mk.DirectSHA256)
	current := func() bool { return a.plugins.installer == ins && a.plugins.mgr == mgr && a.eng == eng }
	guard, restore := a.guardPluginUpgrade(current)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		rec, err := ins.InstallFromURL(ctx, archiveURL, sha256Hex, "", grants, func(prog plugins.InstallProgress) {
			a.postUI(func() {
				if mk.directInstallSeq == seq && current() {
					mk.InstallProgress = prog
				}
			})
		}, guard)
		a.postUI(func() {
			if err != nil {
				restore()
			}
			if mk.directInstallSeq != seq {
				return
			}
			mk.Installing = false
			if !current() {
				return
			}
			var review *plugins.ExtensionApprovalRequired
			if grants == nil && errors.As(err, &review) {
				if !canReview() || a.plugins.permConfirm.Open {
					return
				}
				// An explicitly approved panel may request zero permissions. nil
				// would ask the installer to inspect the archive all over again.
				approved := append([]string{}, review.Permissions...)
				added, upgrade := ins.PermissionReview(review.PluginID, approved)
				title := fmt.Sprintf(a.tr("安装扩展 %s v%s", "Install extension %s v%s"), review.PluginID, review.Version)
				subtitle := a.tr("请确认以下权限。安装时将重新核对安装包摘要。", "Review these permissions. The installer will recheck the archive checksum.")
				if upgrade {
					title = fmt.Sprintf(a.tr("更新插件 %s 至 v%s", "Update %s to v%s"), review.PluginID, review.Version)
					subtitle = a.tr("仅列出本次新增的权限。安装时将重新核对摘要。", "Only additional permissions are listed. The installer will recheck the checksum.")
				}
				offerDefault := !upgrade && len(review.EditorExtensions) > 0
				a.confirmDirectInstall(archiveURL, review.SHA256, approved, pluginPermConfirmState{
					PluginID:           review.PluginID,
					Open:               true,
					Title:              title,
					Subtitle:           subtitle + "\nSHA-256  " + review.SHA256,
					Permissions:        added,
					IsUpgrade:          upgrade,
					OfferDefaultEditor: offerDefault,
					SetAsDefaultEditor: offerDefault,
					DefaultExtensions:  slices.Clone(review.EditorExtensions),
				})
				return
			}
			if err != nil {
				mk.InstallErr = err.Error()
				return
			}
			if setDefault {
				a.applyPluginEditorDefaults(rec.ID, false)
			}
			if strings.TrimSpace(mk.DirectArchive) == archiveURL && strings.TrimSpace(mk.DirectSHA256) == inputSHA {
				mk.DirectArchive, mk.DirectSHA256 = "", ""
			}
			a.notifyToast(a.tr("插件已安装", "Plugin Installed"), fmt.Sprintf("%s v%s", rec.ID, rec.Version), "ok")
			a.syncPluginMCPBridge()
			a.refreshMarketplaceAsync()
		})
	}()
}

func (a *App) uninstallPluginAsync(pluginID string) {
	if a.plugins.installer == nil || a.blockMarketplaceChange(pluginID) {
		return
	}
	a.releaseFileEditors(pluginID)
	a.clearPluginEditorDefaults(pluginID)
	a.clearPluginRendererOverrides(pluginID)
	a.clearPluginUIOnDisableOrUninstall(pluginID, true)
	ins := a.plugins.installer
	go func() {
		err := ins.Uninstall(pluginID)
		a.postUI(func() {
			if err != nil {
				a.plugins.market.InstallErr = err.Error()
				return
			}
			a.navigation.forgetPlugin(pluginID)
			a.notifyToast(a.tr("已卸载插件", "Plugin Uninstalled"), pluginID, "info")
			a.syncPluginMCPBridge()
			a.refreshMarketplaceAsync()
		})
	}()
}

func formatPluginEnumOption(a *App, fieldKey, opt string) string {
	if fieldKey == "authMode" {
		switch opt {
		case "oauth2":
			return a.tr("OAuth 2.0 一键登录（推荐）", "OAuth 2.0 Sign In (Recommended)")
		case "api_token":
			return a.tr("API Token（邮箱 + 令牌）", "API Token (Email + Token)")
		}
	}
	return opt
}

func pluginSettingsCard(c *ui.Context, p theme.Palette, title string, body func()) {
	settingsCard(c, p, title, func() {
		ui.Column(c).FillWidth().Padding(10, 14).Gap(8).Children(body)
	})
}

func describePluginPermission(a *App, perm string) string {
	perm = strings.TrimSpace(perm)
	switch {
	case strings.HasPrefix(perm, "network:"):
		target := strings.TrimPrefix(perm, "network:")
		return fmt.Sprintf(a.tr("网络访问：连接 %s", "Network access: connect to %s"), target)
	case perm == "secrets:read-write":
		return a.tr("凭据存储：读写系统钥匙串中的本插件凭据", "Secrets: read/write this plugin's credentials in OS Keychain")
	case perm == godeplugin.PermissionDocumentRead:
		return a.tr("读取你选择用此扩展打开的文档", "Read documents you open with this extension")
	case perm == godeplugin.PermissionDocumentWrite:
		return a.tr("通过 Gode 保存你授权编辑的文档", "Save documents you allow this extension to edit through Gode")
	case perm == godeplugin.PermissionWebView:
		return a.tr("使用独立的离线页面显示插件界面", "Display the plugin in an isolated offline page")
	case perm == godeplugin.PermissionStorage:
		return a.tr("读写此插件在当前工作区的偏好设置，限 64 KiB", "Store up to 64 KiB of preferences per workspace for this plugin")
	case perm == "workspace:read":
		return a.tr("工作区读取：读取当前工作区目录与文件元信息", "Workspace read: inspect open workspace roots")
	case perm == "workspace:write":
		return a.tr("工作区写入：通过 Engine 修改工作区文件", "Workspace write: edit files via Gode Engine")
	case perm == "ai:invoke":
		return a.tr("AI 联动：向内置 AI 侧栏注入上下文并发起对话", "AI invoke: attach context and start AI sidebar turns")
	case perm == "workflow:run":
		return a.tr("任务流水线：在确认后创建分支/Worktree 并自动运行测试", "Workflow: create branch/worktree & run tests after confirmation")
	case perm == "mcp:register":
		return a.tr("MCP 工具注册：向内置 AI 与全局 MCP 网关暴露工具（写操作受审批保护）", "MCP register: expose tools to AI & MCP gateway (write-guarded)")
	default:
		return perm
	}
}
