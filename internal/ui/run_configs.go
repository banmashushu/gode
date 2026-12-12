package ui

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/egoist/mygo/ui"

	"gode/internal/config"
	"gode/internal/dap"
	"gode/internal/theme"
)

// pickedRunConfig returns the configuration active in the terminal header run picker
// (the one its green ▶, ⌃R and ⌃D act on), including auto-detected project tasks. It
// reports false when the user has neither saved nor picked any configuration.
func (a *App) pickedRunConfig() (config.RunConfig, bool) {
	if len(a.runConfigs.Configs) == 0 && strings.TrimSpace(a.runConfigs.Active) == "" {
		return config.RunConfig{}, false
	}
	return a.selectedTerminalRunConfig(a.mergedRunConfigs())
}

// isDelveDebuggable reports whether rc targets a single Go main/test package or a
// remote Delve endpoint that Delve can launch/attach to (shell tasks and multi-package
// `./...` patterns cannot be debugged).
func isDelveDebuggable(rc config.RunConfig) bool {
	switch rc.EffectiveKind() {
	case "go-run", "go-test":
		return !strings.Contains(rc.Package, "...")
	case "go-remote":
		return strings.TrimSpace(rc.RemoteAddr) != ""
	}
	return false
}

func (a *App) persistRunConfigs() {
	if a.cfgPath != config.DefaultPath() {
		return
	}
	_ = config.SaveRunConfigs(a.eng.RootDir(), a.runConfigs)
}

// normalizeRunConfigForEdit promotes structured/auto-detected fields into the
// modal's editable string fields so user edits always take effect cleanly.
func normalizeRunConfigForEdit(rc config.RunConfig) config.RunConfig {
	rc.AutoDetected = false
	if rc.Args == "" && len(rc.CommandArgs) > 0 {
		rc.Args = strings.Join(rc.CommandArgs, " ")
	}
	rc.CommandArgs = nil
	if rc.Env == "" && len(rc.CommandEnv) > 0 {
		rc.Env = strings.Join(rc.CommandEnv, ";")
	}
	rc.CommandEnv = nil
	if rc.WorkDir == "" && strings.TrimSpace(rc.WorkingDir) != "" {
		rc.WorkDir = strings.TrimSpace(rc.WorkingDir)
	}
	rc.WorkingDir = ""
	kind := rc.EffectiveKind()
	rc.Kind = kind
	if kind == "go-test" {
		rc.Mode = "test"
	} else if kind == "go-remote" {
		rc.Mode = "remote"
	} else if kind == "go-run" || kind == "go-build" {
		rc.Mode = "debug"
	}
	return rc
}

// openRunConfigForEdit opens the Run/Debug Configurations dialog focused on rc,
// automatically promoting an auto-detected task into a saved editable config if needed.
func (a *App) openRunConfigForEdit(rc config.RunConfig) {
	a.runConfigOpen = true
	a.runConfigSubPathsKey = ""
	for i, existing := range a.runConfigs.Configs {
		if existing.Name == rc.Name {
			a.runConfigSelIdx = i
			a.runConfigs.Active = existing.Name
			return
		}
	}
	promoted := normalizeRunConfigForEdit(rc)
	a.runConfigs.Configs = append(a.runConfigs.Configs, promoted)
	a.runConfigSelIdx = len(a.runConfigs.Configs) - 1
	a.runConfigs.Active = promoted.Name
	a.persistRunConfigs()
}

// uniqueRunConfigName returns the first "Go Build #n" (counting from the number of
// saved configurations + 1) that no saved configuration uses yet.
func (a *App) uniqueRunConfigName() string {
	taken := make(map[string]bool, len(a.runConfigs.Configs))
	for _, rc := range a.runConfigs.Configs {
		taken[rc.Name] = true
	}
	for n := len(a.runConfigs.Configs) + 1; ; n++ {
		if name := fmt.Sprintf("Go Build #%d", n); !taken[name] {
			return name
		}
	}
}

// newRunConfig always appends a fresh, uniquely named Go Main configuration for the
// workspace's first main package and opens the Run/Debug dialog on it. Unlike
// openRunConfigModal's prefill (used by gutter ▶ entry points, which intentionally
// reuse a matching configuration) it never selects an existing one.
func (a *App) newRunConfig() {
	pkg := "."
	if mains := a.workspaceMainPackages(); len(mains) > 0 {
		pkg = mains[0]
	}
	rc := config.RunConfig{
		Name:    a.uniqueRunConfigName(),
		Kind:    "go-run",
		Mode:    "debug",
		Package: pkg,
	}
	a.runConfigs.Configs = append(a.runConfigs.Configs, rc)
	a.runConfigSelIdx = len(a.runConfigs.Configs) - 1
	a.runConfigs.Active = rc.Name
	a.runConfigSubPathsKey = ""
	a.runConfigOpen = true
	a.persistRunConfigs()
}

func (a *App) openRunConfigModal(prefill *config.RunConfig) {
	a.runConfigOpen = true
	a.runConfigSubPathsKey = ""
	if prefill != nil {
		promoted := normalizeRunConfigForEdit(*prefill)
		// Check if matching name or package+mode already exists; otherwise append.
		for i, rc := range a.runConfigs.Configs {
			pKind := promoted.EffectiveKind()
			if rc.Name == promoted.Name || (pKind != "command" && pKind != "go-remote" && rc.Package == promoted.Package && rc.Mode == promoted.Mode) {
				a.runConfigSelIdx = i
				a.runConfigs.Active = rc.Name
				return
			}
		}
		a.runConfigs.Configs = append(a.runConfigs.Configs, promoted)
		a.runConfigSelIdx = len(a.runConfigs.Configs) - 1
		a.runConfigs.Active = promoted.Name
		a.persistRunConfigs()
		return
	}
	if len(a.runConfigs.Configs) == 0 {
		pkg := "."
		mode := "debug"
		if mains := a.workspaceMainPackages(); len(mains) > 0 {
			pkg = mains[0]
		}
		if tab := a.currentTab(); tab != nil && tab.doc.RelPath != "" {
			dir := filepath.ToSlash(filepath.Dir(filepath.ToSlash(tab.doc.RelPath)))
			if strings.HasSuffix(tab.doc.RelPath, "_test.go") {
				mode = "test"
				if dir != "." && dir != "" {
					pkg = "./" + dir
				} else {
					pkg = "."
				}
			} else if isPackageMainFile(tab) {
				if dir != "." && dir != "" {
					pkg = "./" + dir
				} else {
					pkg = "."
				}
			}
		}
		a.runConfigs.Configs = []config.RunConfig{{
			Name:    filepath.Base(a.eng.RootDir()) + " (" + pkg + ")",
			Mode:    mode,
			Package: pkg,
		}}
		a.runConfigs.Active = a.runConfigs.Configs[0].Name
		a.runConfigSelIdx = 0
		a.persistRunConfigs()
	} else {
		for i, rc := range a.runConfigs.Configs {
			if rc.Name == a.runConfigs.Active {
				a.runConfigSelIdx = i
				break
			}
		}
	}
}

func toDAPPathMappings(mappings []config.DebugPathMapping) []dap.PathMapping {
	if len(mappings) == 0 {
		return nil
	}
	out := make([]dap.PathMapping, 0, len(mappings))
	for _, m := range mappings {
		from := strings.TrimSpace(m.From)
		to := strings.TrimSpace(m.To)
		if from == "" || to == "" {
			continue
		}
		out = append(out, dap.PathMapping{From: from, To: to})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// runConfigToLaunchConfig converts a saved RunConfig into a Delve DAP LaunchConfig,
// supporting local launch ("go-run"/"go-test") and remote headless attach ("go-remote").
func runConfigToLaunchConfig(rc config.RunConfig) dap.LaunchConfig {
	var hideSys *bool
	if rc.HideSystemGoroutines != nil {
		v := *rc.HideSystemGoroutines
		hideSys = &v
	}
	if rc.EffectiveKind() == "go-remote" {
		return dap.LaunchConfig{
			Mode:                 "remote",
			RemoteAddr:           strings.TrimSpace(rc.RemoteAddr),
			SubstitutePath:       toDAPPathMappings(rc.SubstitutePath),
			HideSystemGoroutines: hideSys,
		}
	}
	pkg := strings.TrimSpace(rc.Package)
	if pkg == "" {
		pkg = "."
	}
	mode := rc.Mode
	if rc.EffectiveKind() == "go-test" || strings.EqualFold(strings.TrimSpace(mode), "test") {
		mode = "test"
	} else {
		mode = "debug"
	}
	return dap.LaunchConfig{
		Mode:                 mode,
		Program:              pkg,
		Args:                 rc.EffectiveArgs(),
		Env:                  rc.EffectiveEnv(),
		WorkDir:              rc.EffectiveWorkDir(),
		BuildFlags:           strings.TrimSpace(rc.BuildFlags),
		HideSystemGoroutines: hideSys,
	}
}

// debugRunConfig launches Delve DAP using rc's exact Mode, Package/RemoteAddr,
// SubstitutePath, HideSystemGoroutines, Args, Env, BuildFlags, and WorkDir.
func (a *App) debugRunConfig(rc config.RunConfig) {
	cfg := runConfigToLaunchConfig(rc)
	if cfg.HideSystemGoroutines == nil {
		hideSys := !a.dbgShowSystemGoroutines
		cfg.HideSystemGoroutines = &hideSys
	}
	label := strings.TrimSpace(rc.Name)
	if label == "" {
		if cfg.Mode == "remote" && cfg.RemoteAddr != "" {
			label = cfg.RemoteAddr
		} else {
			label = cfg.Program
		}
	}
	a.launchDebugConfig(label, cfg)
}

// runConfigModal renders GoLand's Run/Debug Configurations editor modal.
func (a *App) runConfigModal(c *ui.Context, p theme.Palette) {
	if !a.runConfigOpen {
		return
	}
	if a.runConfigSelIdx >= len(a.runConfigs.Configs) {
		a.runConfigSelIdx = max(0, len(a.runConfigs.Configs)-1)
	}

	wincDialog(c, p, &a.runConfigOpen, 700, 470, true, func() {
		ui.Column(c).Fill().Children(func() {
			// Header
			ui.Row(c).Height(42).Padding(0, 14).Gap(8).AlignItems(ui.Center).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				theme.DrawIcon(c, theme.IconPlay, 12.5, p.GitAdd)
				ui.Text(c, "运行与调试配置 (Run / Debug Configurations)").FontSize(13).Bold().TextColor(p.Text).Grow(1)
				if wincPillBtn(c, p, "rc-add", "+ 新建配置", false) {
					a.newRunConfig()
				}
				if wincIconBtn(c, p, "rc-close", theme.IconClose, 22, false, false, "关闭") {
					a.runConfigOpen = false
				}
			})

			// Body: left config list + right form
			ui.Row(c).Grow(1).FillWidth().AlignItems(ui.Stretch).Children(func() {
				// Left sidebar list (Saved + click-to-edit Auto-Detected tasks)
				ui.Column(c).Width(220).Shrink(0).FillHeight().Background(p.GroupBg).
					BorderWidth(0, 1, 0, 0).BorderColor(p.Border).Padding(8).Gap(3).Children(func() {
					ui.Scroll(c).Grow(1).FillWidth().Children(func() {
						ui.Column(c).Gap(2).Children(func() {
							savedNames := make(map[string]bool, len(a.runConfigs.Configs))
							for i, rc := range a.runConfigs.Configs {
								savedNames[rc.Name] = true
								idx := i
								sel := idx == a.runConfigSelIdx
								row := ui.Row(c.Key(fmt.Sprintf("rc-item-%d", idx))).Height(28).Padding(0, 8).Gap(6).
									AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
								if sel {
									row.Background(p.CurrentFile)
								} else if row.Hovered() {
									row.Background(p.Hover)
								}
								row.Children(func() {
									ic := theme.IconPlay
									col := p.GitAdd
									switch rc.EffectiveKind() {
									case "go-test":
										ic = theme.IconTest
										col = p.Accent
									case "go-remote":
										ic = theme.IconGlobe
										col = p.AIViolet
									case "command":
										ic = theme.IconTerm
										col = p.Warning
									}
									theme.DrawIcon(c, ic, 11, col)
									lbl := ui.Text(c, rc.Name).FontSize(11.5).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
									if sel {
										lbl.Bold().TextColor(p.Text)
									} else {
										lbl.TextColor(p.TextMuted)
									}
								})
								if row.Clicked() {
									a.runConfigSelIdx = idx
									a.runConfigs.Active = rc.Name
									a.runConfigSubPathsKey = ""
									a.persistRunConfigs()
								}
							}

							// Auto-detected project tasks (1 click promotes into editable saved config)
							var extras []config.RunConfig
							for _, d := range a.cachedDetectedRunConfigs() {
								if !savedNames[d.Name] {
									extras = append(extras, d)
								}
							}
							if len(extras) > 0 {
								ui.Text(c, a.tr("自动检测（点击编辑）", "Auto-Detected (Click to Edit)")).
									FontSize(10).Bold().TextColor(p.TextDim).Padding(8, 6, 2, 6)
								for i, det := range extras {
									rcDet := det
									row := ui.Row(c.Key(fmt.Sprintf("rc-det-%d-%s", i, rcDet.Name))).Height(26).Padding(0, 8).Gap(6).
										AlignItems(ui.Center).Radius(theme.RadiusRow).Cursor(ui.CursorPointer)
									if row.Hovered() {
										row.Background(p.Hover)
									}
									row.Children(func() {
										ic := theme.IconPlay
										col := p.TextDim
										if rcDet.EffectiveKind() == "go-test" {
											ic = theme.IconTest
										} else if rcDet.EffectiveKind() == "go-remote" {
											ic = theme.IconGlobe
										} else if rcDet.EffectiveKind() == "command" {
											ic = theme.IconTerm
										}
										theme.DrawIcon(c, ic, 10.5, col)
										ui.Text(c, rcDet.Name).FontSize(11).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
									})
									if row.Clicked() {
										a.openRunConfigForEdit(rcDet)
									}
								}
							}
						})
					})
				})

				// Right editor form
				ui.Column(c).Grow(1).MinWidth(0).FillHeight().Padding(14, 16).Gap(10).Children(func() {
					if len(a.runConfigs.Configs) == 0 {
						ui.Text(c, "点击右上角「+ 新建配置」或左侧自动检测项创建可编辑配置。").FontSize(12).TextColor(p.TextMuted)
						return
					}
					rc := &a.runConfigs.Configs[a.runConfigSelIdx]
					// Ensure legacy structured fields are flattened for direct editing.
					if rc.Args == "" && len(rc.CommandArgs) > 0 {
						rc.Args = strings.Join(rc.CommandArgs, " ")
						rc.CommandArgs = nil
					}
					if rc.Env == "" && len(rc.CommandEnv) > 0 {
						rc.Env = strings.Join(rc.CommandEnv, ";")
						rc.CommandEnv = nil
					}
					if rc.WorkDir == "" && strings.TrimSpace(rc.WorkingDir) != "" {
						rc.WorkDir = strings.TrimSpace(rc.WorkingDir)
						rc.WorkingDir = ""
					}
					kind := rc.EffectiveKind()

					fieldRow := func(key, label string, val *string, placeholder string) {
						ui.Row(c).Gap(10).AlignItems(ui.Center).FillWidth().Children(func() {
							ui.Text(c, label).FontSize(11.5).TextColor(p.TextMuted).Width(98).SingleLine().Ellipsis("…")
							ui.TextInput(c.Key("rc-inp-"+key), val).Grow(1).Placeholder(placeholder)
						})
					}

					prevName := rc.Name
					fieldRow("name", a.tr("配置名称", "Name"), &rc.Name, a.tr("例如: API Server", "e.g. API Server"))
					if rc.Name != prevName {
						a.runConfigs.Active = rc.Name
					}
					ui.Row(c).Gap(6).AlignItems(ui.Center).FillWidth().Wrap().Children(func() {
						ui.Text(c, a.tr("运行类型", "Kind")).FontSize(11.5).TextColor(p.TextMuted).Width(98)
						if wincPillBtn(c, p, "rc-mode-main", "Go Main", kind == "go-run" || kind == "go-build") {
							rc.Kind = "go-run"
							rc.Mode = "debug"
							rc.Command = ""
						}
						if wincPillBtn(c, p, "rc-mode-test", "Go Test", kind == "go-test") {
							rc.Kind = "go-test"
							rc.Mode = "test"
							rc.Command = ""
						}
						if wincPillBtn(c, p, "rc-mode-remote", a.tr("远端 Delve", "Remote Delve"), kind == "go-remote") {
							rc.Kind = "go-remote"
							rc.Mode = "remote"
							rc.Command = ""
							if strings.TrimSpace(rc.RemoteAddr) == "" {
								rc.RemoteAddr = "127.0.0.1:2345"
							}
							a.runConfigSubPathsKey = ""
						}
						if wincPillBtn(c, p, "rc-mode-cmd", a.tr("自定义命令", "Command"), kind == "command") {
							rc.Kind = "command"
							rc.Mode = ""
						}
					})
					kind = rc.EffectiveKind()
					if kind == "command" {
						fieldRow("cmd", a.tr("执行命令", "Command"), &rc.Command, a.tr("例如: make / npm / cargo", "e.g. make / npm / cargo"))
						fieldRow("cmd-args", a.tr("命令参数 Args", "Args"), &rc.Args, a.tr("例如: dev-web 或 run dev", "e.g. dev-web or run dev"))
					} else if kind == "go-remote" {
						subKey := fmt.Sprintf("idx-%d", a.runConfigSelIdx)
						if a.runConfigSubPathsKey != subKey {
							a.runConfigSubPathsKey = subKey
							a.runConfigSubPathsInput = config.FormatSubstitutePaths(rc.SubstitutePath)
						}
						fieldRow("remote-addr", a.tr("远端地址", "Remote Addr"), &rc.RemoteAddr, "127.0.0.1:2345")
						fieldRow("remote-subpaths", a.tr("路径映射", "Path Map"), &a.runConfigSubPathsInput, a.tr("local=remote，多条用 ; 分隔", "local=remote, separated by ;"))
						rc.SubstitutePath = config.ParseSubstitutePaths(a.runConfigSubPathsInput)
						ui.Column(c).FillWidth().Padding(6, 10).Gap(2).Radius(theme.RadiusRow).
							Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
							ui.Text(c, a.tr("远端地址 (Remote Addr) 与路径映射 (local=remote) 用于连接无头 Delve：", "Remote Addr & SubstitutePath (local=remote) connect to headless Delve:")).
								FontSize(10.5).TextColor(p.TextMuted)
							ui.Text(c, "dlv debug --headless --listen=:2345 --api-version=2 --accept-multiclient").
								FontSize(10.5).TextColor(p.Accent).Selectable()
						})
					} else {
						fieldRow("pkg", a.tr("目标包路径", "Package"), &rc.Package, a.tr("./cmd/web 或 .", "./cmd/web or ."))
						fieldRow("args", a.tr("程序参数 Args", "Args"), &rc.Args, "--port=8080 --config=dev.yaml")
						fieldRow("bflags", "Build Flags", &rc.BuildFlags, "-tags=integration -mod=readonly")
					}
					fieldRow("env", a.tr("环境变量 Env", "Env"), &rc.Env, "APP_ENV=local;DEBUG=1")
					fieldRow("cwd", a.tr("工作目录 Cwd", "WorkDir"), &rc.WorkDir, a.tr("留空默认当前工作区根目录", "Defaults to workspace root"))
				})
			})

			// Footer
			ui.Row(c).Height(50).Padding(0, 14).Gap(8).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
				if len(a.runConfigs.Configs) > 0 {
					if wincDangerBtn(c, p, "rc-del", "删除配置") {
						a.runConfigs.Configs = append(a.runConfigs.Configs[:a.runConfigSelIdx], a.runConfigs.Configs[a.runConfigSelIdx+1:]...)
						if a.runConfigSelIdx >= len(a.runConfigs.Configs) {
							a.runConfigSelIdx = max(0, len(a.runConfigs.Configs)-1)
						}
						if len(a.runConfigs.Configs) > 0 {
							a.runConfigs.Active = a.runConfigs.Configs[a.runConfigSelIdx].Name
						} else {
							a.runConfigs.Active = ""
						}
						a.runConfigSubPathsKey = ""
						a.persistRunConfigs()
					}
				}
				ui.Box(c).Grow(1)
				if wincPillBtn(c, p, "rc-save", "保存", false) {
					a.persistRunConfigs()
					a.runConfigOpen = false
					a.statusMsg = "已保存运行配置"
				}
				if len(a.runConfigs.Configs) > 0 {
					cur := a.runConfigs.Configs[a.runConfigSelIdx]
					if isDelveDebuggable(cur) {
						if wincPillBtn(c, p, "rc-dbg-now", "Debug 调试", false) {
							a.persistRunConfigs()
							a.runConfigOpen = false
							a.debugRunConfig(cur)
						}
					}
					if wincPillBtn(c, p, "rc-run-now", "▶ 运行", true) {
						a.persistRunConfigs()
						a.runConfigOpen = false
						a.runTaskInTerminal(cur)
					}
				}
			})
		})
	})
}
