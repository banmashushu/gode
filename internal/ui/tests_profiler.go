package ui

import (
	"context"
	"fmt"
	"hash/fnv"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"weak"

	"github.com/egoist/mygo/plugins/loading"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/chart"

	"gode/internal/ai"
	"gode/internal/dap"
	"gode/internal/gotools"
	"gode/internal/theme"
)

var testLogFileLineRe = regexp.MustCompile(`([A-Za-z0-9_./-]+\.go):(\d+)`)

// testsPanelView renders the dedicated Go `Tests` tree panel with Package → Test → Subtest
// hierarchy, Pass/Fail/All filter chips, per-test Rerun & Debug buttons, and clickable log links.
func (a *App) testsPanelView(c *ui.Context, p theme.Palette) {
	rep := a.eng.LastTestReport()

	ui.Column(c).Grow(1).FillWidth().Children(func() {
		// Top Test Runner Toolbar
		ui.Row(c).Height(32).Padding(0, 10).Gap(6).AlignItems(ui.Center).Background(p.GroupBg).
			BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			filterChip := func(id, label string, count int, col ui.Color) {
				active := a.testFilter == id
				chip := ui.Row(c.Key("tf:"+id)).Height(22).Padding(0, 8).Gap(4).AlignItems(ui.Center).Radius(5)
				if active {
					chip.Background(p.Selected)
				} else if chip.Hovered() {
					chip.Background(p.Hover)
				}
				chip.Children(func() {
					txt := ui.Text(c, label).FontSize(11)
					if active {
						txt.Bold().TextColor(p.Text)
					} else {
						txt.TextColor(p.TextMuted)
					}
					if rep != nil {
						ui.Textf(c, "%d", count).FontSize(10.5).Bold().TextColor(col)
					}
				})
				if chip.Clicked() {
					a.testFilter = id
				}
			}

			total := 0
			passed, failed, skipped := 0, 0, 0
			if rep != nil {
				total = len(rep.Cases)
				passed, failed, skipped = rep.Passed, rep.Failed, rep.Skipped
			}
			filterChip("all", a.tr("全部", "All"), total, p.TextMuted)
			filterChip("pass", a.tr("通过", "Pass"), passed, p.Success)
			filterChip("fail", a.tr("失败", "Fail"), failed, p.Error)
			filterChip("skip", a.tr("跳过", "Skip"), skipped, p.TextDim)

			ui.Box(c).Grow(1)
			if rep != nil && len(rep.Coverage) > 0 {
				covLabel := fmt.Sprintf(a.tr("覆盖率 %.1f%%", "Coverage %.1f%%"), rep.CoveragePct)
				if wincPillBtn(c, p, "tests-cov-overlay", covLabel, a.testShowCovOverlay) {
					a.testShowCovOverlay = !a.testShowCovOverlay
				}
			}
			ui.Checkbox(c, &a.testRace, "-race")
			ui.Checkbox(c, &a.testCoverage, "-cover")
			if a.testRunning {
				ui.Row(c.Key("tests-running-pill")).Gap(5).AlignItems(ui.Center).Padding(0, 4).Children(func() {
					loading.Arc(c, loading.Options{Size: 12, Color: p.Accent}).Label(a.tr("测试运行中", "Running tests"))
					ui.Text(c, a.tr("运行中", "Running")).FontSize(10.5).TextColor(p.Accent)
				})
				if wincDangerBtn(c, p, "tests-cancel", a.tr("⏹ 停止", "⏹ Stop")) {
					if a.testCancel != nil {
						a.testCancel()
					}
					a.testRunning = false
					a.statusMsg = a.tr("已取消正在运行的 Go 测试", "Cancelled running Go tests")
				}
			} else {
				if wincPillBtn(c, p, "tests-run-pkg", a.tr("▶ 运行当前包", "▶ Run Package"), true) {
					a.runTestsFiltered(a.currentPkgPattern(), "")
				}
				if wincPillBtn(c, p, "tests-run-all", a.tr("▶ 运行全部 (./...)", "▶ Run All (./...)"), false) {
					a.runTestsFiltered("./...", "")
				}
			}
		})

		if a.testRunning {
			ui.Row(c.Key("tests-stream-bar")).Height(24).Padding(0, 12).Gap(8).AlignItems(ui.Center).
				Background(p.Accent.Alpha(0.08)).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				loading.Arc(c, loading.Options{Size: 12, Color: p.Accent}).Label(a.tr("正在执行测试", "Running tests"))
				ui.Text(c, a.tr("正在执行测试", "Running tests")).FontSize(10.5).Bold().TextColor(p.Accent)
				if a.testStreamLine != "" {
					ui.Text(c, a.testStreamLine).FontSize(10.5).TextColor(p.TextMuted).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				}
			})
		}

		if rep == nil {
			ui.Column(c).Grow(1).Center().Gap(8).Children(func() {
				theme.DrawIcon(c, theme.IconTest, 22, p.TextDim)
				ui.Text(c, a.tr("Go 测试树就绪 (go test -json)", "Go Test Runner Ready (go test -json)")).FontSize(13).Bold().TextColor(p.Text)
				ui.Text(c, a.tr("点击上方「运行当前包」或「运行全部」，也可让 AI Agent 通过 go_test_run 触发并实时同步结果。",
					"Click Run Package or Run All above, or let an AI Agent invoke go_test_run to stream results live.")).
					FontSize(11.5).TextColor(p.TextMuted)
			})
			return
		}

		// Group cases by package while preserving execution order
		type pkgGroup struct {
			pkg   string
			cases []gotools.TestCaseResult
			pass  int
			fail  int
		}
		var groups []*pkgGroup
		byPkg := make(map[string]*pkgGroup)
		var selectedCase *gotools.TestCaseResult

		for i := range rep.Cases {
			tc := rep.Cases[i]
			if a.testFilter != "" && a.testFilter != "all" && tc.Status != a.testFilter {
				continue
			}
			g, ok := byPkg[tc.Package]
			if !ok {
				g = &pkgGroup{pkg: tc.Package}
				byPkg[tc.Package] = g
				groups = append(groups, g)
			}
			g.cases = append(g.cases, tc)
			if tc.Status == "pass" {
				g.pass++
			} else if tc.Status == "fail" {
				g.fail++
			}
			key := tc.Package + "::" + tc.Name
			if a.selectedTestKey == "" && tc.Status == "fail" {
				a.selectedTestKey = key
			}
			if a.selectedTestKey == key {
				cp := tc
				selectedCase = &cp
			}
		}
		if selectedCase == nil && len(groups) > 0 && len(groups[0].cases) > 0 {
			cp := groups[0].cases[0]
			selectedCase = &cp
			a.selectedTestKey = cp.Package + "::" + cp.Name
		}

		// Split Body: Left Tree (390px) | Right Output Log
		ui.Row(c).Grow(1).FillWidth().AlignItems(ui.Stretch).Children(func() {
			// Left: Hierarchical Package -> Test -> Subtest Tree
			ui.Scroll(c).Width(390).Shrink(0).FillHeight().BorderWidth(0, 1, 0, 0).BorderColor(p.Border).Children(func() {
				ui.Column(c).Padding(6).Gap(3).FillWidth().Children(func() {
					if rep.BuildErr != "" {
						ui.Row(c).Padding(6, 8).Radius(theme.RadiusRow).Background(p.Error.Alpha(0.12)).Children(func() {
							ui.Text(c, a.tr("编译错误 (Build Failed)", "Build Failed")).FontSize(11.5).Bold().TextColor(p.Error)
						})
					}
					for _, g := range groups {
						grp := g
						shortPkg := grp.pkg
						if idx := strings.LastIndex(shortPkg, "/"); idx >= 0 {
							shortPkg = shortPkg[idx+1:]
						}
						// Package header row
						ui.Row(c.Key("tpkg:"+grp.pkg)).Height(24).Padding(0, 6).Gap(6).AlignItems(ui.Center).
							Radius(theme.RadiusRow).Background(p.GroupBg).Children(func() {
							theme.DrawIcon(c, theme.IconFolderOpen, 11.5, p.Accent)
							ui.Text(c, shortPkg).FontSize(11).Bold().TextColor(p.Text).Grow(1)
							ui.Textf(c, "✓%d", grp.pass).FontSize(10).TextColor(p.Success)
							if grp.fail > 0 {
								ui.Textf(c, "✕%d", grp.fail).FontSize(10).Bold().TextColor(p.Error)
							}
						})

						for _, tc := range grp.cases {
							item := tc
							key := item.Package + "::" + item.Name
							sel := a.selectedTestKey == key
							depth := strings.Count(item.Name, "/")
							displayName := item.Name
							if slash := strings.LastIndex(item.Name, "/"); slash >= 0 {
								displayName = item.Name[slash+1:]
							}
							indent := float32(10 + depth*14)

							row := ui.Row(c.Key("tc:"+key)).Height(26).Padding(0, 6, 0, indent).Gap(6).
								AlignItems(ui.Center).Radius(theme.RadiusRow)
							if sel {
								row.Background(p.Selected)
							} else if row.Hovered() {
								row.Background(p.Hover)
							}

							var actionHit bool
							row.Children(func() {
								stCol := p.Success
								stMark := "✓"
								if item.Status == "fail" {
									stCol = p.Error
									stMark = "✕"
								} else if item.Status == "skip" {
									stCol = p.TextDim
									stMark = "⊘"
								}
								ui.Text(c, stMark).FontSize(11).Bold().TextColor(stCol)
								lbl := ui.Text(c, displayName).FontSize(11.5).Grow(1)
								if sel {
									lbl.Bold().TextColor(p.Text)
								} else {
									lbl.TextColor(p.TextMuted)
								}
								ui.Textf(c, "%.2fs", item.Elapsed).FontSize(10).TextColor(p.TextDim)

								if item.Status == "fail" {
									aiBtn := ui.Row(c.Key("tai:"+key)).Height(18).Padding(0, 5).Gap(2).AlignItems(ui.Center).
										Radius(4).Background(p.AIViolet.Alpha(0.15)).Cursor(ui.CursorPointer)
									if aiBtn.Hovered() {
										aiBtn.Background(p.AIViolet.Alpha(0.26))
									}
									aiBtn.Children(func() {
										theme.DrawIcon(c, theme.IconAI, 9.5, p.AIViolet)
										ui.Text(c, a.tr("AI 修复", "AI Fix")).FontSize(9.5).Bold().TextColor(p.AIViolet).SingleLine()
									})
									if aiBtn.Clicked() {
										actionHit = true
										a.sendFailingTestToAI(item)
									}
								}
								if sel || row.Hovered() {
									if wincColoredIconBtn(c, p, "trun:"+key, theme.IconPlay, 20, p.Success, a.tr("重跑此测试", "Rerun Test")) {
										actionHit = true
										a.runTestsFiltered(a.pkgImportToLocal(item.Package), "^"+regexp.QuoteMeta(item.Name)+"$")
									}
									if wincColoredIconBtn(c, p, "tdbg:"+key, theme.IconDebug, 20, p.AIViolet, a.tr("用 Delve 调试此测试", "Debug Test with Delve")) {
										actionHit = true
										a.debugSingleTest(a.pkgImportToLocal(item.Package), item.Name)
									}
								}
							})
							row.ContextMenu(func(m *ui.Menu) {
								pkg := a.pkgImportToLocal(item.Package)
								pat := "^" + regexp.QuoteMeta(item.Name) + "$"
								if m.Item(a.tr("运行此测试", "Run This Test")).Chosen() {
									a.runTestsFiltered(pkg, pat)
								}
								if m.Item(a.tr("使用 -race 运行此测试", "Run with -race")).Chosen() {
									prev := a.testRace
									a.testRace = true
									a.runTestsFiltered(pkg, pat)
									a.testRace = prev
								}
								if m.Item(a.tr("用 Delve 调试此测试", "Debug with Delve")).Chosen() {
									a.debugSingleTest(pkg, item.Name)
								}
								m.Separator()
								if m.Item(a.tr("复制测试名称", "Copy Test Name")).Chosen() {
									c.WriteClipboard(item.Name)
									a.statusMsg = a.tr("已复制 ", "Copied ") + item.Name
								}
								if m.Item(a.tr("复制失败日志", "Copy Test Output")).Disabled(strings.TrimSpace(item.Output) == "").Chosen() {
									c.WriteClipboard(item.Output)
									a.statusMsg = a.tr("已复制测试日志", "Copied test output")
								}
							})
							if row.Clicked() && !actionHit {
								a.selectedTestKey = key
							}
						}
					}
				})
			})

			// Right: Selected Test Output & Clickable file:line links
			ui.Column(c).Grow(1).MinWidth(0).FillHeight().Children(func() {
				if selectedCase != nil {
					sc := *selectedCase
					ui.Row(c).Height(30).Padding(0, 10).Gap(8).AlignItems(ui.Center).Background(p.GroupBg).
						BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
						ui.Text(c, sc.Name).FontSize(11.5).Bold().TextColor(p.Text).Grow(1)
						ui.Textf(c, "%.3fs", sc.Elapsed).FontSize(10.5).TextColor(p.TextDim)
						if sc.Status == "fail" {
							aiFix := ui.Row(c.Key("sel-test-aifix")).Height(22).Padding(0, 8).Gap(4).AlignItems(ui.Center).
								Radius(5).Background(p.AIViolet.Alpha(0.16)).BorderWidth(1).BorderColor(p.AIViolet.Alpha(0.35)).Cursor(ui.CursorPointer)
							if aiFix.Hovered() {
								aiFix.Background(p.AIViolet.Alpha(0.28))
							}
							aiFix.Children(func() {
								theme.DrawIcon(c, theme.IconAI, 10.5, p.AIViolet)
								ui.Text(c, a.tr("AI 修复", "Fix with AI")).FontSize(10.5).Bold().TextColor(p.AIViolet).SingleLine()
							})
							if aiFix.Clicked() {
								a.sendFailingTestToAI(sc)
							}
						}
						if wincPillBtn(c, p, "sel-test-run", a.tr("▶ 重跑", "▶ Rerun"), false) {
							a.runTestsFiltered(a.pkgImportToLocal(sc.Package), "^"+regexp.QuoteMeta(sc.Name)+"$")
						}
						if wincPillBtn(c, p, "sel-test-dbg", a.tr("调试", "Debug"), true) {
							a.debugSingleTest(a.pkgImportToLocal(sc.Package), sc.Name)
						}
					})
				}
				ui.Scroll(c).Grow(1).FillWidth().Children(func() {
					ui.Column(c).Padding(8, 12).Gap(3).FillWidth().Children(func() {
						if rep.BuildErr != "" {
							for i, line := range strings.Split(rep.BuildErr, "\n") {
								a.testOutputLine(c, p, fmt.Sprintf("berr-%d", i), line, p.Error)
							}
							return
						}
						if selectedCase == nil {
							ui.Text(c, a.tr("选择左侧测试用例查看输出。", "Select a test case on the left to inspect output.")).
								FontSize(11.5).TextColor(p.TextMuted)
							return
						}
						if strings.TrimSpace(selectedCase.Output) == "" {
							ui.Textf(c, a.tr("✓ %s 通过 (%.3fs)，无失败日志。", "✓ %s passed (%.3fs) with no failure logs."),
								selectedCase.Name, selectedCase.Elapsed).
								FontSize(11.5).TextColor(p.Success)
							return
						}
						for i, line := range strings.Split(selectedCase.Output, "\n") {
							col := p.TextMuted
							if strings.Contains(line, "FAIL") || strings.Contains(line, "Error") || strings.Contains(line, "panic") {
								col = p.Error
							}
							a.testOutputLine(c, p, fmt.Sprintf("tout-%d", i), line, col)
						}
					})
				})
			})
		})
	})
}

func (a *App) sendFailingTestToAI(tc gotools.TestCaseResult) {
	out := strings.TrimSpace(tc.Output)
	if len(out) > 8000 {
		out = out[:8000] + "\n... [truncated]"
	}
	var snippet strings.Builder
	fmt.Fprintf(&snippet, "Package: %s\nTest: %s\nOutput:\n%s\n", tc.Package, tc.Name, out)
	prompt := fmt.Sprintf(a.tr("请定位并修复失败的 Go 测试 `%s`（包 `%s`），修改缓冲区代码后重跑测试验证。", "Diagnose and fix failing Go test `%s` in package `%s`, edit live buffers, and re-run to verify."), tc.Name, tc.Package)
	a.openAIWithPrompt(prompt, []ai.ContextAttachment{{
		Kind:    "test_failure",
		Label:   "FAIL " + tc.Name,
		Content: snippet.String(),
	}}, false)
}

func (a *App) testOutputLine(c *ui.Context, p theme.Palette, key, line string, col ui.Color) {
	m := testLogFileLineRe.FindStringSubmatch(line)
	if len(m) == 3 {
		fileRef := m[1]
		lineNum, _ := strconv.Atoi(m[2])
		row := ui.Row(c.Key(key)).Padding(1, 4).Radius(3)
		if row.Hovered() {
			row.Background(p.Hover)
		}
		row.Children(func() {
			ui.Text(c, line).FontSize(11).TextColor(p.Accent)
		})
		if row.Clicked() {
			if abs := a.resolveWorkspaceFile(fileRef); abs != "" {
				a.pushHistory()
				a.navigateTo(abs, lineNum, 1)
			}
		}
		return
	}
	ui.Text(c.Key(key), line).FontSize(11).TextColor(col)
}

func (a *App) isProfilingActive() bool {
	return strings.HasPrefix(a.statusMsg, "正在采集 ") || strings.HasPrefix(a.statusMsg, "Profiling ")
}

func (a *App) selectProfileHotspot(prof *gotools.ProfileReport, idx int, jump bool) {
	if prof == nil || idx < 0 || idx >= len(prof.Top) {
		return
	}
	a.selectedProfIdx = idx
	if !jump {
		return
	}
	entry := prof.Top[idx]
	if entry.File != "" {
		if target := a.resolveWorkspaceFile(entry.File); target != "" {
			a.pushHistory()
			a.navigateTo(target, entry.Line, 1)
			a.statusMsg = fmt.Sprintf(a.tr("跳转到热点源码 %s:%d", "Jumped to hotspot %s:%d"), filepath.Base(target), entry.Line)
		}
	}
}

// profilerPanelView renders the dedicated `Profiler (pprof)` panel with a 3-tab
// switcher (Flamegraph, Top Hotspots, Benchmarks comparator), CPU/Heap/Goroutines
// mode chips, interactive GPU canvas flamegraph + Profile Diff, Top Functions chart,
// and benchstat regression comparator.
func (a *App) profilerPanelView(c *ui.Context, p theme.Palette) {
	a.profilerPanelViewWithData(c, p, a.eng.LastProfileReport(), a.eng.ProfileHistory(), a.eng.BenchHistory())
}

func (a *App) profilerPanelViewWithData(c *ui.Context, p theme.Palette, prof *gotools.ProfileReport, profHist []*gotools.ProfileReport, benchHist []*gotools.BenchSnapshot) {
	if a.profileKind == "" {
		a.profileKind = "cpu"
	}
	activeTab := a.profViewTab
	if activeTab == "" {
		if (prof != nil && prof.FlameRoot != nil) || (a.profDiffGraph != nil && a.profDiffGraph.Root != nil) {
			activeTab = "flame"
		} else {
			activeTab = "top"
		}
	}

	ui.Column(c).Grow(1).FillWidth().Children(func() {
		// Top Profiler Toolbar
		ui.Row(c).Height(34).Padding(0, 10).Gap(6).AlignItems(ui.Center).Background(p.GroupBg).
			BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			wincSegControl(c, p, "prof-view-tabs", activeTab, []wincSegOption{
				{Value: "flame", Label: a.tr("火焰图 (Flamegraph)", "Flamegraph")},
				{Value: "top", Label: a.tr("Top 热点列表", "Top Hotspots")},
				{Value: "bench", Label: a.tr("Benchmarks 对比", "Benchmarks")},
			}, func(v string) {
				a.profViewTab = v
			})

			if activeTab != "bench" {
				wincSep(c, p)
				modeChip := func(id, label string) {
					active := a.profileKind == id
					chip := ui.Row(c.Key("pmode:"+id)).Height(22).Padding(0, 8).AlignItems(ui.Center).Radius(5).
						Cursor(ui.CursorPointer)
					if active {
						chip.Background(p.Selected)
					} else if chip.Hovered() {
						chip.Background(p.Hover)
					}
					chip.Children(func() {
						txt := ui.Text(c, label).FontSize(11).SingleLine()
						if active {
							txt.Bold().TextColor(p.Text)
						} else {
							txt.TextColor(p.TextMuted)
						}
					})
					if chip.Clicked() {
						a.profileKind = id
					}
				}

				modeChip("cpu", a.tr("CPU 采样", "CPU Profile"))
				modeChip("mem", a.tr("Heap 内存", "Heap Memory"))
				modeChip("goroutine", a.tr("Goroutines / Block", "Goroutines / Block"))
			}

			ui.Box(c).Grow(1)
			if a.isProfilingActive() {
				ui.Row(c.Key("prof-sampling-ind")).Gap(5).AlignItems(ui.Center).Padding(0, 6).Children(func() {
					loading.Arc(c, loading.Options{Size: 12, Color: p.Accent}).Label(a.tr("采样中", "Profiling"))
					ui.Text(c, a.tr("采样中...", "Profiling...")).FontSize(10.5).TextColor(p.Accent).SingleLine()
				})
			}
			if activeTab != "bench" {
				if prof != nil && len(prof.Top) > 0 {
					if wincPillBtn(c, p, "prof-copy-agent", a.tr("复制热点给 Agent", "Copy Hotspots for Agent"), false) {
						c.WriteClipboard(formatProfileForAgent(prof))
						a.statusMsg = a.tr("已复制 pprof Top 热点 Markdown 到剪贴板", "Copied pprof Top hotspots Markdown to clipboard")
					}
				}
				if wincPillBtn(c, p, "prof-capture", a.tr("⚡ 开始采样", "⚡ Capture Profile"), true) {
					a.runCurrentPkgProfile(a.profileKind)
				}
			}
		})

		switch activeTab {
		case "bench":
			a.profilerBenchView(c, p, benchHist)
		case "flame":
			a.profilerFlameView(c, p, prof, profHist)
		default:
			a.profilerTopView(c, p, prof)
		}
	})
}

func (a *App) profilerTopView(c *ui.Context, p theme.Palette, prof *gotools.ProfileReport) {
	if prof == nil || len(prof.Top) == 0 {
		ui.Column(c).Grow(1).Center().Gap(8).Children(func() {
			if a.isProfilingActive() {
				loading.Arc(c, loading.Options{Size: 22, Color: p.Accent}).Label(a.tr("采样中", "Profiling"))
				ui.Text(c, a.tr("正在运行 Benchmark 并采集 pprof 样本...", "Running benchmarks and capturing pprof samples...")).
					FontSize(12.5).Bold().TextColor(p.Text)
				return
			}
			theme.DrawIcon(c, theme.IconProfiler, 22, p.TextDim)
			ui.Text(c, a.tr("Go pprof 性能剖析器就绪", "Go pprof Profiler Ready")).FontSize(13).Bold().TextColor(p.Text)
			ui.Text(c, a.tr("点击右上角「⚡ 开始采样」自动运行当前包 Benchmark 并解析 Top-25 热点，或通过 MCP 调用 go_profile。",
				"Click ⚡ Capture Profile to benchmark the active package and parse Top-25 hotspots, or invoke go_profile via MCP.")).
				FontSize(11.5).TextColor(p.TextMuted)
		})
		return
	}

	if a.selectedProfIdx >= len(prof.Top) {
		a.selectedProfIdx = 0
	}

	ui.Row(c).Grow(1).FillWidth().AlignItems(ui.Stretch).Children(func() {
		// Left: Interactive Top Functions Chart + Ranked Hotspots Table
		ui.Column(c).Grow(1).MinWidth(0).FillHeight().BorderWidth(0, 1, 0, 0).BorderColor(p.Border).Children(func() {
			a.profilerTopChartView(c, p, prof)

			ui.Scroll(c.Key("prof-hotspots-scroll")).Grow(1).FillWidth().Children(func() {
				ui.Column(c).Padding(6, 10).Gap(3).FillWidth().Children(func() {
					for i, entry := range prof.Top {
						idx := i
						sel := a.selectedProfIdx == idx
						pct := parsePct(entry.FlatPct)
						if pct == 0 {
							pct = parsePct(entry.CumPct)
						}
						barCol := profileHeatColor(p, pct)
						barW := float32(pct * 1.4)
						if barW < 4 {
							barW = 4
						}
						if barW > 140 {
							barW = 140
						}

						row := ui.Row(c.Key(fmt.Sprintf("pentry-%d", idx))).Height(26).Padding(0, 8).Gap(8).
							AlignItems(ui.Center).Radius(theme.RadiusRow)
						if sel {
							row.Background(p.CurrentFile)
						} else if row.Hovered() {
							row.Background(p.Hover)
						}
						row.Children(func() {
							ui.Textf(c, "#%d", idx+1).FontSize(10).TextColor(p.TextDim).Width(22)
							// Proportional heat bar
							ui.Box(c).Width(140).Height(8).Radius(4).Background(p.Hover).Children(func() {
								ui.Box(c).Width(barW).Height(8).Radius(4).Background(barCol)
							})
							ui.Text(c, entry.FlatPct).FontSize(11).Bold().TextColor(barCol).Width(52)
							ui.Text(c, entry.CumPct).FontSize(11).TextColor(p.TextMuted).Width(52)
							ui.Text(c, entry.Function).FontSize(11.5).TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
							if entry.File != "" {
								ui.Textf(c, "%s:%d", filepath.Base(entry.File), entry.Line).FontSize(10.5).TextColor(p.TextDim)
							}
						})
						if row.Clicked() {
							a.selectProfileHotspot(prof, idx, true)
						}
					}
				})
			})
		})

		// Right: Selected Hotspot Detail Card
		cur := prof.Top[a.selectedProfIdx]
		ui.Column(c).Width(310).Shrink(0).FillHeight().Background(p.GroupBg).Padding(10, 12).Gap(8).Children(func() {
			ui.Text(c, a.tr("热点函数详情", "Hotspot Details")).FontSize(11).Bold().TextColor(p.TextDim)
			ui.Column(c).FillWidth().Padding(8, 10).Gap(6).Background(p.CardBg).
				Radius(theme.RadiusTab).BorderWidth(1).BorderColor(p.Border).Children(func() {
				ui.Text(c, cur.Function).FontSize(12).Bold().TextColor(p.Text)
				ui.Row(c).Gap(12).Children(func() {
					ui.Textf(c, "Flat: %s (%s)", cur.Flat, cur.FlatPct).FontSize(11).Bold().TextColor(p.Warning)
					ui.Textf(c, "Cum: %s (%s)", cur.Cum, cur.CumPct).FontSize(11).TextColor(p.Accent)
				})
				ui.Textf(c, a.tr("累计占比 (Sum): %s", "Cumulative Sum: %s"), cur.SumPct).FontSize(10.5).TextColor(p.TextMuted)
				if cur.File != "" {
					ui.Textf(c, a.tr("源码位置: %s:%d", "Source: %s:%d"), cur.File, cur.Line).FontSize(10.5).TextColor(p.TextDim)
					if wincPillBtn(c, p, "prof-jump-src", a.tr("跳转到热点源码", "Jump to Source"), false) {
						if target := a.resolveWorkspaceFile(cur.File); target != "" {
							a.pushHistory()
							a.navigateTo(target, cur.Line, 1)
						} else {
							a.statusMsg = a.tr("该热点位于标准库或第三方依赖: ", "Hotspot is in stdlib or external dependency: ") + cur.File
						}
					}
				}
			})
			if prof.Summary != "" {
				ui.Text(c, a.tr("采样摘要", "Profile Summary")).FontSize(11).Bold().TextColor(p.TextDim)
				ui.Text(c, prof.Summary).FontSize(10.5).TextColor(p.TextMuted)
			}
		})
	})
}

const (
	flameRowHeight  float32 = 20
	flameRowGap     float32 = 1
	flameMinCellW   float32 = 1.5
	flameCanvasPadX float32 = 6
	flameCanvasPadY float32 = 6
)

// computeFlameLayout computes exact (X, Y, W, H) rectangles for root and all
// descendants whose width >= 1.5px. Bottom-up (!icicle) places root at the
// bottom and stacks children upward; top-down (icicle) places root at the top
// and stacks children downward.
func computeFlameLayout(root *gotools.FlameNode, r ui.Rect, icicle bool) []flameHitRect {
	if root == nil || root.Total <= 0 || r.W <= 0 || r.H <= 0 {
		return nil
	}
	step := flameRowHeight + flameRowGap
	hits := make([]flameHitRect, 0, 64)

	var walk func(n *gotools.FlameNode, depth int, x, w float32)
	walk = func(n *gotools.FlameNode, depth int, x, w float32) {
		if n == nil || n.Total <= 0 || w < flameMinCellW {
			return
		}
		var y float32
		if icicle {
			y = r.Y + float32(depth)*step
		} else {
			y = r.Y + r.H - flameRowHeight - float32(depth)*step
		}
		hits = append(hits, flameHitRect{
			Rect:  ui.Rect{X: x, Y: y, W: w, H: flameRowHeight},
			Node:  n,
			Depth: depth,
		})
		if len(n.Children) == 0 {
			return
		}
		var childSum int64
		for _, ch := range n.Children {
			if ch != nil && ch.Total > 0 {
				childSum += ch.Total
			}
		}
		denom := n.Total
		if childSum > denom {
			denom = childSum
		}
		if denom <= 0 {
			return
		}
		cx := x
		for _, ch := range n.Children {
			if ch == nil || ch.Total <= 0 {
				continue
			}
			cw := w * float32(float64(ch.Total)/float64(denom))
			if cw >= flameMinCellW {
				walk(ch, depth+1, cx, cw)
			}
			cx += cw
		}
	}

	walk(root, 0, r.X, r.W)
	return hits
}

func flameTreeMaxDepth(root *gotools.FlameNode) int {
	if root == nil {
		return 0
	}
	maxD := 0
	for _, ch := range root.Children {
		if ch == nil || ch.Total <= 0 {
			continue
		}
		if d := 1 + flameTreeMaxDepth(ch); d > maxD {
			maxD = d
		}
	}
	return maxD
}

func matchesFlameQuery(n *gotools.FlameNode, query string) bool {
	if n == nil {
		return false
	}
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return false
	}
	if strings.Contains(strings.ToLower(n.Name), q) {
		return true
	}
	if n.Short != "" && strings.Contains(strings.ToLower(n.Short), q) {
		return true
	}
	if n.Pkg != "" && strings.Contains(strings.ToLower(n.Pkg), q) {
		return true
	}
	if n.File != "" && strings.Contains(strings.ToLower(n.File), q) {
		return true
	}
	return false
}

func fnv32aFlame(s string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return h.Sum32()
}

func absInt64Flame(v int64) int64 {
	if v < 0 {
		if v == math.MinInt64 {
			return math.MaxInt64
		}
		return -v
	}
	return v
}

// flameNodeColor computes semantic flamegraph fill colors for search highlights,
// differential profiles (+regression red / -speedup green), stdlib cool blue/slate,
// and warm GoLand application flame hues.
func flameNodeColor(p theme.Palette, n *gotools.FlameNode, total int64, isDiff bool, searchQuery string) ui.Color {
	if n == nil {
		return p.Hover
	}
	if strings.TrimSpace(searchQuery) != "" && matchesFlameQuery(n, searchQuery) {
		return ui.Hex("#D946EF")
	}
	if isDiff {
		if n.Diff == 0 {
			if p.Dark {
				return ui.Hex("#475569")
			}
			return ui.Hex("#94A3B8")
		}
		denom := float64(total)
		if denom <= 0 {
			denom = float64(absInt64Flame(n.Diff))
			if denom <= 0 {
				denom = 1
			}
		}
		ratio := math.Abs(float64(n.Diff)) / denom
		if ratio > 1 {
			ratio = 1
		}
		t := float32(0.2 + 0.8*math.Sqrt(ratio))
		if n.Diff > 0 {
			// Regression (slower): warm coral-red -> deep crimson
			return ui.Hex("#F29B8F").Mix(ui.Hex("#DC2626"), t)
		}
		// Speedup (faster): soft mint -> rich emerald
		return ui.Hex("#7AE5B8").Mix(ui.Hex("#059669"), t)
	}
	if n.Name == "root" {
		if p.Dark {
			return ui.Hex("#3B4252")
		}
		return ui.Hex("#CBD5E1")
	}
	key := n.Pkg
	if key == "" {
		key = n.Name
	}
	h := fnv32aFlame(key)
	if n.IsStdlib {
		stdlibHues := [...]ui.Color{
			ui.Hex("#4B6584"),
			ui.Hex("#5C7CFA"),
			ui.Hex("#4C6EF5"),
			ui.Hex("#527196"),
			ui.Hex("#3F6EA8"),
			ui.Hex("#5B7DB1"),
		}
		return stdlibHues[h%uint32(len(stdlibHues))]
	}
	appHues := [...]ui.Color{
		ui.Hex("#E8833A"), // amber
		ui.Hex("#E06C4E"), // coral
		ui.Hex("#D9534F"), // vermilion
		ui.Hex("#D47447"), // terracotta
		ui.Hex("#E59838"), // warm amber
		ui.Hex("#CF5C36"), // rust
		ui.Hex("#EC7D52"), // apricot-coral
		ui.Hex("#C86442"), // burnt sienna
	}
	return appHues[h%uint32(len(appHues))]
}

func flameContrastTextColor(bg ui.Color) ui.Color {
	lum := 0.299*float64(bg.R) + 0.587*float64(bg.G) + 0.114*float64(bg.B)
	if lum > 165 {
		return ui.Hex("#14171F")
	}
	return ui.Hex("#F8FAFC")
}

func formatFlameSignedValue(val int64, unit string) string {
	if val > 0 {
		return "+" + gotools.FormatFlameValue(val, unit)
	}
	return gotools.FormatFlameValue(val, unit)
}

func flameCellLabel(n *gotools.FlameNode, total int64, isDiff bool, unit string, cellW float32) string {
	if n == nil {
		return ""
	}
	name := n.Short
	if name == "" {
		name = n.Name
	}
	if cellW >= 145 {
		if isDiff {
			return fmt.Sprintf("%s (%s)", name, formatFlameSignedValue(n.Diff, unit))
		}
		pct := 0.0
		if total > 0 {
			pct = float64(n.Total) * 100.0 / float64(total)
		}
		return fmt.Sprintf("%s (%.1f%%)", name, pct)
	}
	return name
}

func flameNodeTooltip(n *gotools.FlameNode, total int64, isDiff bool, unit string) string {
	if n == nil {
		return ""
	}
	pct := 0.0
	if total > 0 {
		pct = float64(n.Total) * 100.0 / float64(total)
	}
	var sb strings.Builder
	sb.WriteString(n.Name)
	fmt.Fprintf(&sb, "\nSelf: %s · Cum: %s (%.1f%%)",
		gotools.FormatFlameValue(n.Self, unit),
		gotools.FormatFlameValue(n.Total, unit),
		pct)
	if isDiff {
		fmt.Fprintf(&sb, "\nDiff: %s", formatFlameSignedValue(n.Diff, unit))
	}
	if n.File != "" {
		if n.Line > 0 {
			fmt.Fprintf(&sb, "\n%s:%d", n.File, n.Line)
		} else {
			fmt.Fprintf(&sb, "\n%s", n.File)
		}
	}
	return sb.String()
}

func resolveFlameZoom(root *gotools.FlameNode, path []string) (zoomed *gotools.FlameNode, chain []*gotools.FlameNode, validPath []string) {
	if root == nil {
		return nil, nil, nil
	}
	cur := root
	chain = []*gotools.FlameNode{root}
	for _, seg := range path {
		var next *gotools.FlameNode
		for _, ch := range cur.Children {
			if ch != nil && ch.Name == seg {
				next = ch
				break
			}
		}
		if next == nil {
			break
		}
		cur = next
		chain = append(chain, cur)
		validPath = append(validPath, seg)
	}
	return cur, chain, validPath
}

func findFlameNodePath(root, target *gotools.FlameNode) ([]string, bool) {
	if root == nil || target == nil {
		return nil, false
	}
	if root == target {
		return nil, true
	}
	for _, ch := range root.Children {
		if ch == nil {
			continue
		}
		if sub, ok := findFlameNodePath(ch, target); ok {
			out := make([]string, 0, 1+len(sub))
			out = append(out, ch.Name)
			out = append(out, sub...)
			return out, true
		}
	}
	return nil, false
}

func flameContainsNode(root, target *gotools.FlameNode) bool {
	if root == nil || target == nil {
		return false
	}
	if root == target {
		return true
	}
	for _, ch := range root.Children {
		if flameContainsNode(ch, target) {
			return true
		}
	}
	return false
}

func hitTestFlame(hits []flameHitRect, x, y float32) *gotools.FlameNode {
	for i := len(hits) - 1; i >= 0; i-- {
		if hits[i].Rect.Contains(x, y) {
			return hits[i].Node
		}
	}
	return nil
}

func (a *App) zoomToFlameNode(root, target *gotools.FlameNode) {
	if root == nil || target == nil {
		return
	}
	if target == root {
		a.profFlameZoomPath = nil
		return
	}
	if path, ok := findFlameNodePath(root, target); ok {
		a.profFlameZoomPath = path
	}
}

func (a *App) resolveFlameSourceFile(fileRef string) string {
	fileRef = strings.TrimSpace(fileRef)
	if fileRef == "" {
		return ""
	}
	if abs := a.resolveWorkspaceFile(fileRef); abs != "" {
		return abs
	}
	if info, err := os.Stat(fileRef); err == nil && !info.IsDir() {
		return filepath.Clean(fileRef)
	}
	if !filepath.IsAbs(fileRef) {
		if root := a.activeProjectRoot(); root != "" {
			cand := filepath.Join(root, filepath.FromSlash(fileRef))
			if info, err := os.Stat(cand); err == nil && !info.IsDir() {
				return filepath.Clean(cand)
			}
		}
	}
	return ""
}

func (a *App) jumpToFlameNode(node *gotools.FlameNode) bool {
	if node == nil || strings.TrimSpace(node.File) == "" {
		return false
	}
	target := a.resolveFlameSourceFile(node.File)
	if target == "" {
		a.statusMsg = a.tr("无法定位火焰图源码文件: ", "Cannot locate flamegraph source file: ") + node.File
		return false
	}
	line := node.Line
	if line < 1 {
		line = 1
	}
	a.pushHistory()
	a.navigateTo(target, line, 1)
	a.statusMsg = fmt.Sprintf(a.tr("跳转到火焰图源码 %s:%d", "Jumped to flame frame %s:%d"), filepath.Base(target), line)
	return true
}

const (
	flameDoubleClickWindow    = 400 * time.Millisecond
	flameDoubleClickMaxJitter = float32(8)
)

type profilerUIState struct {
	diffSeq             uint64
	lastFlameClickFrame *gotools.FlameNode
	lastFlameClickAt    time.Time
	lastFlameClickX     float32
	lastFlameClickY     float32
	pendingDoubleTarget *gotools.FlameNode
}

func (s *profilerUIState) clearFlameClick() {
	s.lastFlameClickFrame = nil
	s.lastFlameClickAt = time.Time{}
	s.lastFlameClickX = 0
	s.lastFlameClickY = 0
	s.pendingDoubleTarget = nil
}

var (
	profUIStateMu sync.Mutex
	profUIStates  = make(map[weak.Pointer[App]]*profilerUIState)
)

func (a *App) profUIState() *profilerUIState {
	wp := weak.Make(a)
	profUIStateMu.Lock()
	st, ok := profUIStates[wp]
	if !ok {
		st = &profilerUIState{}
		profUIStates[wp] = st
		profUIStateMu.Unlock()
		runtime.AddCleanup(a, func(k weak.Pointer[App]) {
			profUIStateMu.Lock()
			delete(profUIStates, k)
			profUIStateMu.Unlock()
		}, wp)
		return st
	}
	profUIStateMu.Unlock()
	return st
}

func (a *App) resetProfileDiffState() {
	st := a.profUIState()
	st.diffSeq++
	st.clearFlameClick()
	a.profDiffGraph = nil
	a.profDiffBasePath = ""
	a.profDiffLoading = false
	a.profDiffErr = ""
	a.profFlameZoomPath = nil
	a.profFlameHovered = nil
}

func (a *App) runProfileDiffAsync(basePath, currPath string) {
	basePath = strings.TrimSpace(basePath)
	currPath = strings.TrimSpace(currPath)
	if basePath == "" || currPath == "" || a.profDiffLoading {
		return
	}
	st := a.profUIState()
	st.diffSeq++
	seq := st.diffSeq
	a.profDiffLoading = true
	a.profDiffErr = ""
	a.profDiffBasePath = basePath
	a.statusMsg = a.tr("正在计算 Profile Diff...", "Computing Profile Diff...")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		fg, err := a.eng.RunProfileDiff(ctx, basePath, currPath)
		if a.win == nil {
			return
		}
		a.win.Update(func() {
			if a.profUIState().diffSeq != seq {
				return
			}
			a.profDiffLoading = false
			if err != nil {
				a.profDiffErr = err.Error()
				a.statusMsg = a.tr("Profile Diff 失败: ", "Profile Diff failed: ") + err.Error()
				return
			}
			a.profDiffGraph = fg
			a.profFlameZoomPath = nil
			a.profFlameHovered = nil
			a.profUIState().clearFlameClick()
			a.statusMsg = a.tr("Profile Diff 计算完成", "Profile Diff ready")
		})
	}()
}

// profilerFlameView renders the Interactive GPU Canvas Flamegraph, Profile Diff selector,
// search highlighting, icicle/flame toggle, zoom breadcrumb, and bottom node inspector strip.
func (a *App) profilerFlameView(c *ui.Context, p theme.Palette, prof *gotools.ProfileReport, profHist []*gotools.ProfileReport) {
	isDiff := a.profDiffGraph != nil && a.profDiffGraph.Root != nil
	var activeRoot *gotools.FlameNode
	var sampleUnit string
	if isDiff {
		activeRoot = a.profDiffGraph.Root
		sampleUnit = a.profDiffGraph.SampleUnit
	} else if prof != nil && prof.FlameRoot != nil {
		activeRoot = prof.FlameRoot
		sampleUnit = prof.FlameSampleUnit
	}

	if activeRoot == nil || activeRoot.Total <= 0 {
		ui.Column(c).Grow(1).Center().Gap(8).Children(func() {
			if a.isProfilingActive() {
				loading.Arc(c, loading.Options{Size: 22, Color: p.Accent}).Label(a.tr("采样中", "Profiling"))
				ui.Text(c, a.tr("正在运行 Benchmark 并生成调用栈火焰图...", "Running benchmarks and building flamegraph...")).
					FontSize(12.5).Bold().TextColor(p.Text)
				return
			}
			theme.DrawIcon(c, theme.IconProfiler, 22, p.TextDim)
			if prof != nil && len(prof.Top) > 0 {
				ui.Text(c, a.tr("当前采样未包含调用栈火焰图", "No Flamegraph Tree in Current Profile")).FontSize(13).Bold().TextColor(p.Text)
				ui.Text(c, a.tr("可重新点击「⚡ 开始采样」采集完整调用栈，或切换到「Top 热点列表」查看热点函数。",
					"Click ⚡ Capture Profile again for call stacks, or switch to Top Hotspots.")).
					FontSize(11.5).TextColor(p.TextMuted)
				if wincPillBtn(c, p, "prof-flame-goto-top", a.tr("查看 Top 热点列表", "View Top Hotspots"), false) {
					a.profViewTab = "top"
				}
			} else {
				ui.Text(c, a.tr("Go 交互式 GPU 火焰图就绪", "Interactive GPU Flamegraph Ready")).FontSize(13).Bold().TextColor(p.Text)
				ui.Text(c, a.tr("点击右上角「⚡ 开始采样」自动采集当前包 pprof 并绘制火焰图；多次采样后可进行 Profile Diff 回归对比。",
					"Click ⚡ Capture Profile to profile the active package and render its flamegraph; capture multiple profiles to diff them.")).
					FontSize(11.5).TextColor(p.TextMuted)
			}
		})
		return
	}

	zoomedRoot, zoomChain, validPath := resolveFlameZoom(activeRoot, a.profFlameZoomPath)
	if len(validPath) != len(a.profFlameZoomPath) {
		a.profFlameZoomPath = validPath
	}
	if a.profFlameHovered != nil && !flameContainsNode(zoomedRoot, a.profFlameHovered) {
		a.profFlameHovered = nil
	}

	// Controls bar above canvas
	ui.Row(c.Key("prof-flame-controls")).Height(34).Padding(0, 10).Gap(8).AlignItems(ui.Center).
		Background(p.GroupBg.Alpha(0.75)).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		ui.TextInput(c.Key("prof-flame-search"), &a.profFlameSearch).Width(210).Height(24).
			Placeholder(a.tr("搜索函数/包名高亮...", "Search function / package..."))

		if strings.TrimSpace(a.profFlameSearch) != "" {
			matchedTotal, matchPct := gotools.SearchFlameMatchTotal(zoomedRoot, a.profFlameSearch)
			badgeCol := p.AIViolet
			if matchedTotal == 0 {
				badgeCol = p.TextDim
			}
			ui.Row(c.Key("prof-flame-match-badge")).Height(22).Padding(0, 8).AlignItems(ui.Center).Radius(4).
				Background(badgeCol.Alpha(0.16)).BorderWidth(1).BorderColor(badgeCol.Alpha(0.35)).Children(func() {
				ui.Textf(c, a.tr("匹配 %.1f%% (%s)", "Matched %.1f%% (%s)"),
					matchPct, gotools.FormatFlameValue(matchedTotal, sampleUnit)).
					FontSize(10.5).Bold().TextColor(badgeCol).SingleLine()
			})
			if wincPillBtn(c, p, "prof-flame-search-clear", "✕", false) {
				a.profFlameSearch = ""
			}
		}

		layoutLbl := a.tr("火焰图 ↑", "Flame ↑")
		if a.profFlameIcicle {
			layoutLbl = a.tr("冰柱图 ↓", "Icicle ↓")
		}
		if wincPillBtn(c, p, "prof-flame-layout", layoutLbl, false) {
			a.profFlameIcicle = !a.profFlameIcicle
		}

		ui.Box(c).Grow(1)

		// Profile Diff selector & exit button
		if a.profDiffLoading {
			ui.Row(c.Key("prof-diff-loading")).Gap(5).AlignItems(ui.Center).Children(func() {
				loading.Arc(c, loading.Options{Size: 12, Color: p.Accent}).Label(a.tr("计算 Diff", "Diffing"))
				ui.Text(c, a.tr("计算 Diff...", "Diffing...")).FontSize(10.5).TextColor(p.Accent).SingleLine()
			})
		}

		if isDiff {
			ui.Row(c.Key("prof-diff-legend")).Gap(6).AlignItems(ui.Center).Children(func() {
				ui.Row(c).Gap(3).AlignItems(ui.Center).Children(func() {
					ui.Box(c).Width(8).Height(8).Radius(2).Background(ui.Hex("#DC2626"))
					ui.Text(c, a.tr("+变慢", "+Slower")).FontSize(10).TextColor(p.Error).SingleLine()
				})
				ui.Row(c).Gap(3).AlignItems(ui.Center).Children(func() {
					ui.Box(c).Width(8).Height(8).Radius(2).Background(ui.Hex("#059669"))
					ui.Text(c, a.tr("-变快", "-Faster")).FontSize(10).TextColor(p.Success).SingleLine()
				})
			})
			if wincDangerBtn(c, p, "prof-diff-exit", a.tr("退出 Diff", "Exit Diff")) {
				a.resetProfileDiffState()
			}
		}

		if len(profHist) >= 2 {
			currPath := ""
			if prof != nil {
				currPath = prof.ProfilePath
			}
			if currPath == "" {
				currPath = profHist[len(profHist)-1].ProfilePath
			}
			type baseCandidate struct {
				idx  int
				prof *gotools.ProfileReport
			}
			var baselines []baseCandidate
			for i := len(profHist) - 1; i >= 0 && len(baselines) < 3; i-- {
				h := profHist[i]
				if h == nil || h.ProfilePath == "" || h.ProfilePath == currPath {
					continue
				}
				baselines = append(baselines, baseCandidate{idx: i, prof: h})
			}
			if len(baselines) > 0 && currPath != "" {
				ui.Text(c, a.tr("基线对比:", "Diff Base:")).FontSize(10.5).TextColor(p.TextMuted).SingleLine()
				for _, cand := range baselines {
					b := cand.prof
					lbl := strings.TrimSpace(b.Label)
					if lbl == "" {
						if !b.CapturedAt.IsZero() {
							lbl = fmt.Sprintf("#%d %s", cand.idx+1, b.CapturedAt.Format("15:04:05"))
						} else {
							lbl = fmt.Sprintf("#%d %s", cand.idx+1, strings.ToUpper(b.Kind))
						}
					}
					activeBase := isDiff && a.profDiffBasePath == b.ProfilePath
					if wincPillBtn(c, p, fmt.Sprintf("prof-diff-base-%d", cand.idx), lbl, activeBase) {
						a.runProfileDiffAsync(b.ProfilePath, currPath)
					}
				}
			}
		}
	})

	if a.profDiffErr != "" {
		ui.Row(c.Key("prof-diff-err")).Height(24).Padding(0, 10).Gap(8).AlignItems(ui.Center).
			Background(p.Error.Alpha(0.12)).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Text(c, a.profDiffErr).FontSize(10.5).TextColor(p.Error).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			if wincPillBtn(c, p, "prof-diff-err-close", "✕", false) {
				a.profDiffErr = ""
			}
		})
	}

	// Zoom Breadcrumb bar (visible whenever zoomed in)
	if len(a.profFlameZoomPath) > 0 {
		ui.Row(c.Key("prof-flame-breadcrumb")).Height(26).Padding(0, 10).Gap(4).AlignItems(ui.Center).
			Background(p.Accent.Alpha(0.08)).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			for i, node := range zoomChain {
				idx := i
				if idx > 0 {
					ui.Text(c, "›").FontSize(10.5).TextColor(p.TextDim)
				}
				segLbl := node.Short
				if segLbl == "" {
					segLbl = node.Name
				}
				isCur := idx == len(zoomChain)-1
				seg := ui.Row(c.Key(fmt.Sprintf("prof-crumb-%d", idx))).Height(20).Padding(0, 6).
					AlignItems(ui.Center).Radius(4).Cursor(ui.CursorPointer)
				if isCur {
					seg.Background(p.Selected)
				} else if seg.Hovered() {
					seg.Background(p.Hover)
				}
				seg.Children(func() {
					txt := ui.Text(c, segLbl).FontSize(10.5).SingleLine()
					if isCur {
						txt.Bold().TextColor(p.Text)
					} else {
						txt.TextColor(p.Accent)
					}
				})
				if seg.Clicked() && !isCur {
					if idx == 0 {
						a.profFlameZoomPath = nil
					} else {
						a.profFlameZoomPath = slices.Clone(a.profFlameZoomPath[:idx])
					}
					a.profFlameHovered = nil
					a.profUIState().clearFlameClick()
				}
			}
			ui.Box(c).Grow(1)
			if wincPillBtn(c, p, "prof-flame-reset-zoom", a.tr("重置缩放", "Reset Zoom"), false) {
				a.profFlameZoomPath = nil
				a.profFlameHovered = nil
				a.profUIState().clearFlameClick()
			}
		})
	}

	// Interactive GPU Canvas Flamegraph
	maxDepth := flameTreeMaxDepth(zoomedRoot)
	canvasH := float32(maxDepth+1)*(flameRowHeight+flameRowGap) + flameCanvasPadY*2
	if canvasH < 220 {
		canvasH = 220
	}

	bounds := a.profCanvasHandle.Bounds(c)
	if bounds.W > 0 {
		innerW := bounds.W - flameCanvasPadX*2
		innerH := canvasH - flameCanvasPadY*2
		if innerW > 0 && innerH > 0 {
			a.profFlameHits = computeFlameLayout(zoomedRoot, ui.Rect{
				X: flameCanvasPadX,
				Y: flameCanvasPadY,
				W: innerW,
				H: innerH,
			}, a.profFlameIcicle)
		} else {
			a.profFlameHits = nil
		}
	} else {
		a.profFlameHits = nil
	}

	drawRoot := zoomedRoot
	drawActiveRoot := activeRoot
	drawTotal := activeRoot.Total
	drawSearch := a.profFlameSearch
	drawIcicle := a.profFlameIcicle
	drawHovered := a.profFlameHovered
	drawIsDiff := isDiff
	drawUnit := sampleUnit

	ui.Scroll(c.Key("prof-flame-scroll")).Grow(1).FillWidth().Children(func() {
		canvas := ui.Box(c.Key("prof-flame-canvas")).Bind(&a.profCanvasHandle).
			FillWidth().Height(canvasH).Background(p.CardBg).Clip().
			Label(a.tr("火焰图画布", "Flamegraph Canvas"))
		if a.profFlameHovered != nil {
			canvas.Cursor(ui.CursorPointer).Tooltip(flameNodeTooltip(a.profFlameHovered, drawTotal, drawIsDiff, drawUnit))
		}
		canvas.Draw(func(painter *ui.Painter, r ui.Rect) {
			inner := ui.Rect{
				X: r.X + flameCanvasPadX,
				Y: r.Y + flameCanvasPadY,
				W: r.W - flameCanvasPadX*2,
				H: r.H - flameCanvasPadY*2,
			}
			if inner.W <= 0 || inner.H <= 0 {
				return
			}
			rects := computeFlameLayout(drawRoot, inner, drawIcicle)
			borderCol := ui.RGBA(0, 0, 0, 0.24)
			if !p.Dark {
				borderCol = ui.RGBA(255, 255, 255, 0.5)
			}
			hasQuery := strings.TrimSpace(drawSearch) != ""
			for _, hit := range rects {
				col := flameNodeColor(p, hit.Node, drawTotal, drawIsDiff, drawSearch)
				dimmed := hasQuery && !matchesFlameQuery(hit.Node, drawSearch)
				if dimmed {
					col = col.Alpha(0.28)
				}
				isHov := drawHovered != nil && hit.Node == drawHovered
				if isHov {
					col = col.Mix(ui.Hex("#FFFFFF"), 0.18)
				}
				paintRect := hit.Rect
				if paintRect.W > 3 {
					paintRect.X += 0.5
					paintRect.W -= 1
				}
				painter.Fill(paintRect, col, 2.5)
				if isHov {
					painter.Stroke(paintRect, p.Text, 2.5, 1.5)
				} else if paintRect.W >= 4 {
					painter.Stroke(paintRect, borderCol, 2.5, 0.5)
				}
				if paintRect.W >= 34 {
					lbl := flameCellLabel(hit.Node, drawTotal, drawIsDiff, drawUnit, paintRect.W)
					if lbl != "" {
						textCol := flameContrastTextColor(col)
						if dimmed {
							textCol = textCol.Alpha(0.55)
						}
						clipRect := ui.Rect{
							X: paintRect.X + 3,
							Y: paintRect.Y,
							W: paintRect.W - 6,
							H: paintRect.H,
						}
						if clipRect.W > 4 {
							painter.Clip(clipRect, 0, func() {
								painter.Text(clipRect.X+1, paintRect.Y+3.5, lbl, 10.5, textCol)
							})
						}
					}
				}
			}
		})
		canvasBounds := bounds
		canvas.HandleInput(func(ev ui.InputEvent) bool {
			st := a.profUIState()
			evNow := ev.Time
			if evNow.IsZero() {
				evNow = time.Now()
			}
			winX := canvasBounds.X + ev.X
			winY := canvasBounds.Y + ev.Y
			recentClickTarget := func() *gotools.FlameNode {
				if st.lastFlameClickFrame == nil || st.lastFlameClickAt.IsZero() {
					return nil
				}
				dt := evNow.Sub(st.lastFlameClickAt)
				if dt < 0 || dt > flameDoubleClickWindow {
					return nil
				}
				dx := winX - st.lastFlameClickX
				dy := winY - st.lastFlameClickY
				if dx*dx+dy*dy > flameDoubleClickMaxJitter*flameDoubleClickMaxJitter {
					return nil
				}
				if !flameContainsNode(drawActiveRoot, st.lastFlameClickFrame) {
					return nil
				}
				return st.lastFlameClickFrame
			}

			switch ev.Kind {
			case ui.InputPointerMove:
				hit := hitTestFlame(a.profFlameHits, ev.X, ev.Y)
				if hit != a.profFlameHovered {
					a.profFlameHovered = hit
					return true
				}
				return false
			case ui.InputPointerDown:
				if ev.Button != 0 {
					return false
				}
				st.pendingDoubleTarget = nil
				hit := hitTestFlame(a.profFlameHits, ev.X, ev.Y)
				recent := recentClickTarget()
				if ev.Clicks >= 2 || recent != nil {
					target := recent
					if target == nil {
						if a.profFlameHovered != nil && a.profFlameHovered == drawRoot && len(a.profFlameZoomPath) > 0 {
							target = drawRoot
						} else {
							target = hit
						}
					}
					if target != nil {
						st.pendingDoubleTarget = target
						return true
					}
					return false
				}
				if hit == nil {
					a.profFlameHovered = nil
					return false
				}
				a.profFlameHovered = hit
				return true
			case ui.InputPointerUp:
				if ev.Button != 0 || ev.Canceled {
					st.pendingDoubleTarget = nil
					return false
				}
				if ev.Clicks >= 2 || st.pendingDoubleTarget != nil {
					target := st.pendingDoubleTarget
					st.pendingDoubleTarget = nil
					if target == nil {
						target = recentClickTarget()
					}
					if target == nil {
						if a.profFlameHovered != nil && a.profFlameHovered == drawRoot && len(a.profFlameZoomPath) > 0 {
							target = drawRoot
						} else {
							target = hitTestFlame(a.profFlameHits, ev.X, ev.Y)
						}
					}
					st.clearFlameClick()
					if target != nil {
						a.profFlameHovered = target
						a.jumpToFlameNode(target)
						return true
					}
					return false
				}
				hit := hitTestFlame(a.profFlameHits, ev.X, ev.Y)
				if hit != nil {
					a.profFlameHovered = hit
					st.lastFlameClickFrame = hit
					st.lastFlameClickAt = evNow
					st.lastFlameClickX = winX
					st.lastFlameClickY = winY
					a.zoomToFlameNode(drawActiveRoot, hit)
					return true
				}
				st.clearFlameClick()
				return false
			}
			return false
		})
	})

	// Inspector strip below canvas
	inspected := a.profFlameHovered
	if inspected == nil {
		inspected = zoomedRoot
	}
	inspPct := 0.0
	if activeRoot.Total > 0 {
		inspPct = float64(inspected.Total) * 100.0 / float64(activeRoot.Total)
	}
	ui.Row(c.Key("prof-flame-inspector")).Height(32).Padding(0, 10).Gap(10).AlignItems(ui.Center).
		Background(p.GroupBg).BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
		ui.Text(c, inspected.Name).FontSize(11).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
		ui.Textf(c, "Self: %s", gotools.FormatFlameValue(inspected.Self, sampleUnit)).
			FontSize(10.5).TextColor(p.Warning).SingleLine()
		ui.Textf(c, "Cum: %s (%.1f%%)", gotools.FormatFlameValue(inspected.Total, sampleUnit), inspPct).
			FontSize(10.5).Bold().TextColor(p.Accent).SingleLine()
		if isDiff {
			diffCol := p.TextMuted
			if inspected.Diff > 0 {
				diffCol = p.Error
			} else if inspected.Diff < 0 {
				diffCol = p.Success
			}
			ui.Textf(c, "Diff: %s", formatFlameSignedValue(inspected.Diff, sampleUnit)).
				FontSize(10.5).Bold().TextColor(diffCol).SingleLine()
		}
		if inspected.File != "" {
			fileLoc := filepath.Base(inspected.File)
			if inspected.Line > 0 {
				fileLoc = fmt.Sprintf("%s:%d", fileLoc, inspected.Line)
			}
			ui.Text(c, fileLoc).FontSize(10.5).TextColor(p.TextDim).SingleLine()
			if wincPillBtn(c, p, "prof-flame-jump-src", a.tr("跳转源码", "Jump to Source"), false) {
				a.jumpToFlameNode(inspected)
			}
		}
	})
}

func (a *App) runBenchmarkSnapshotAsync(defaultLabel string) {
	if a.benchRunning {
		return
	}
	pkg := strings.TrimSpace(a.benchPkgInput)
	if pkg == "" {
		pkg = a.currentPkgPattern()
	}
	bench := strings.TrimSpace(a.benchRegexInput)
	if bench == "" {
		bench = "."
	}
	count, err := strconv.Atoi(strings.TrimSpace(a.benchCountInput))
	if err != nil || count <= 0 {
		count = 6
	}
	label := strings.TrimSpace(a.benchLabelInput)
	if label == "" {
		label = defaultLabel
	}
	a.benchRunning = true
	a.benchErr = ""
	a.statusMsg = fmt.Sprintf(a.tr("正在运行基准快照 %s (-bench=%s -count=%d)...", "Running benchmark snapshot %s (-bench=%s -count=%d)..."), pkg, bench, count)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
		defer cancel()
		snap, runErr := a.eng.RunBenchmarkSnapshot(ctx, gotools.BenchRunRequest{
			Package: pkg,
			Bench:   bench,
			Count:   count,
			Label:   label,
		})
		if a.win == nil {
			return
		}
		a.win.Update(func() {
			a.benchRunning = false
			if runErr != nil {
				a.benchErr = runErr.Error()
				a.statusMsg = a.tr("基准测试运行失败: ", "Benchmark run failed: ") + runErr.Error()
				return
			}
			a.benchLabelInput = ""
			hist := a.eng.BenchHistory()
			if len(hist) >= 2 {
				a.benchBaseID = hist[len(hist)-2].ID
				a.benchCurrID = hist[len(hist)-1].ID
			} else if snap != nil {
				a.benchCurrID = snap.ID
			}
			a.statusMsg = fmt.Sprintf(a.tr("基准快照 %s 完成 (%d 项)", "Benchmark snapshot %s complete (%d benchmarks)"), label, len(snap.Entries))
		})
	}()
}

// profilerBenchView renders the `benchstat` Benchmark Regression Comparator tab:
// run bar, snapshot Baseline/Current selectors, and statistical delta table.
func (a *App) profilerBenchView(c *ui.Context, p theme.Palette, history []*gotools.BenchSnapshot) {
	if a.benchPkgInput == "" {
		a.benchPkgInput = a.currentPkgPattern()
	}
	if a.benchRegexInput == "" {
		a.benchRegexInput = "."
	}
	if a.benchCountInput == "" {
		a.benchCountInput = "6"
	}
	defaultLabel := fmt.Sprintf("run-%d", len(history)+1)

	// Compact Run Bar
	ui.Row(c.Key("bench-run-bar")).Height(34).Padding(0, 10).Gap(6).AlignItems(ui.Center).
		Background(p.GroupBg.Alpha(0.75)).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		ui.Text(c, "Pkg:").FontSize(10.5).TextColor(p.TextMuted).SingleLine()
		ui.TextInput(c.Key("bench-pkg-input"), &a.benchPkgInput).Width(120).Height(24).Placeholder("./...")
		ui.Text(c, "-bench:").FontSize(10.5).TextColor(p.TextMuted).SingleLine()
		ui.TextInput(c.Key("bench-regex-input"), &a.benchRegexInput).Width(96).Height(24).Placeholder(".")
		ui.Text(c, "-count:").FontSize(10.5).TextColor(p.TextMuted).SingleLine()
		ui.TextInput(c.Key("bench-count-input"), &a.benchCountInput).Width(46).Height(24).Placeholder("6")
		ui.Text(c, a.tr("标签:", "Label:")).FontSize(10.5).TextColor(p.TextMuted).SingleLine()
		ui.TextInput(c.Key("bench-label-input"), &a.benchLabelInput).Width(104).Height(24).Placeholder(defaultLabel)

		ui.Box(c).Grow(1)
		if a.benchRunning {
			ui.Row(c.Key("bench-running-ind")).Gap(5).AlignItems(ui.Center).Children(func() {
				loading.Arc(c, loading.Options{Size: 12, Color: p.Accent}).Label(a.tr("运行中", "Running"))
				ui.Text(c, a.tr("运行基准测试中...", "Running benchmarks...")).FontSize(10.5).TextColor(p.Accent).SingleLine()
			})
		} else {
			if wincPillBtn(c, p, "bench-run-btn", a.tr("运行基准快照", "Run Benchmark Snapshot"), true) {
				a.runBenchmarkSnapshotAsync(defaultLabel)
			}
		}
	})

	if a.benchErr != "" {
		ui.Row(c.Key("bench-err-bar")).Height(26).Padding(0, 10).Gap(8).AlignItems(ui.Center).
			Background(p.Error.Alpha(0.12)).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Text(c, a.benchErr).FontSize(10.5).TextColor(p.Error).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
			if wincPillBtn(c, p, "bench-err-close", "✕", false) {
				a.benchErr = ""
			}
		})
	}

	if len(history) == 0 {
		ui.Column(c).Grow(1).Center().Gap(8).Children(func() {
			theme.DrawIcon(c, theme.IconProfiler, 22, p.TextDim)
			ui.Text(c, a.tr("Go benchstat 基准对比就绪", "Go benchstat Comparator Ready")).FontSize(13).Bold().TextColor(p.Text)
			ui.Text(c, a.tr("点击上方「运行基准快照」采集多轮样本；采集两次后自动进行中位数变化率与 Welch's t-test 显著性对比。",
				"Click Run Benchmark Snapshot to capture multi-sample runs; capture two snapshots to compare deltas with Welch's t-test.")).
				FontSize(11.5).TextColor(p.TextMuted)
		})
		return
	}

	findSnap := func(id string) *gotools.BenchSnapshot {
		for _, s := range history {
			if s != nil && s.ID == id {
				return s
			}
		}
		return nil
	}

	if len(history) >= 2 {
		baseValid := findSnap(a.benchBaseID) != nil
		currValid := findSnap(a.benchCurrID) != nil
		prevID := history[len(history)-2].ID
		latestID := history[len(history)-1].ID
		switch {
		case !baseValid && !currValid:
			a.benchBaseID = prevID
			a.benchCurrID = latestID
		case !baseValid:
			a.benchBaseID = prevID
			if a.benchCurrID == prevID {
				a.benchCurrID = latestID
			}
		case !currValid:
			a.benchCurrID = latestID
		}
	} else {
		a.benchCurrID = history[0].ID
		a.benchBaseID = ""
	}

	baseSnap := findSnap(a.benchBaseID)
	currSnap := findSnap(a.benchCurrID)

	snapName := func(i int, s *gotools.BenchSnapshot) string {
		if s == nil {
			return ""
		}
		lbl := strings.TrimSpace(s.Label)
		if lbl == "" {
			lbl = fmt.Sprintf("run-%d", i+1)
		}
		return lbl
	}

	// Snapshot Selector Bar
	ui.Row(c.Key("bench-snap-bar")).Height(32).Padding(0, 10).Gap(8).AlignItems(ui.Center).
		Background(p.GroupBg.Alpha(0.55)).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		if len(history) >= 2 {
			ui.Text(c, "Baseline:").FontSize(10.5).Bold().TextColor(p.TextMuted).SingleLine()
			for i, s := range history {
				snap := s
				if snap == nil {
					continue
				}
				active := snap.ID == a.benchBaseID
				chip := ui.Row(c.Key("bench-base-"+snap.ID)).Height(22).Padding(0, 8).AlignItems(ui.Center).
					Radius(5).Cursor(ui.CursorPointer)
				if active {
					chip.Background(p.Selected).BorderWidth(1).BorderColor(p.Accent.Alpha(0.5))
				} else if chip.Hovered() {
					chip.Background(p.Hover)
				}
				chip.Children(func() {
					t := ui.Text(c, snapName(i, snap)).FontSize(10.5).SingleLine()
					if active {
						t.Bold().TextColor(p.Text)
					} else {
						t.TextColor(p.TextMuted)
					}
				})
				if chip.Clicked() {
					a.benchBaseID = snap.ID
				}
			}

			wincSep(c, p)

			ui.Text(c, "Current:").FontSize(10.5).Bold().TextColor(p.TextMuted).SingleLine()
			for i, s := range history {
				snap := s
				if snap == nil {
					continue
				}
				active := snap.ID == a.benchCurrID
				chip := ui.Row(c.Key("bench-curr-"+snap.ID)).Height(22).Padding(0, 8).AlignItems(ui.Center).
					Radius(5).Cursor(ui.CursorPointer)
				if active {
					chip.Background(p.Selected).BorderWidth(1).BorderColor(p.Accent.Alpha(0.5))
				} else if chip.Hovered() {
					chip.Background(p.Hover)
				}
				chip.Children(func() {
					t := ui.Text(c, snapName(i, snap)).FontSize(10.5).SingleLine()
					if active {
						t.Bold().TextColor(p.Text)
					} else {
						t.TextColor(p.TextMuted)
					}
				})
				if chip.Clicked() {
					a.benchCurrID = snap.ID
				}
			}

			ui.Box(c).Grow(1)
			if wincPillBtn(c, p, "bench-swap-btn", a.tr("⇄ 交换", "⇄ Swap"), false) {
				a.benchBaseID, a.benchCurrID = a.benchCurrID, a.benchBaseID
			}
		} else if currSnap != nil {
			ui.Textf(c, a.tr("当前快照: %s (%d 项)", "Snapshot: %s (%d benchmarks)"), snapName(0, currSnap), len(currSnap.Entries)).
				FontSize(11).Bold().TextColor(p.Text).SingleLine()
			ui.Box(c).Grow(1)
			ui.Text(c, a.tr("再运行一次基准快照即可启用 benchstat 回归对比", "Run a second snapshot to enable benchstat comparison")).
				FontSize(10.5).TextColor(p.Accent).SingleLine()
		}
	})

	// Comparison Table (2 snapshots) or Single Snapshot Metrics Table (1 snapshot)
	if baseSnap != nil && currSnap != nil {
		rows := a.eng.CompareBenchmarks(baseSnap, currSnap)
		metricCols := benchComparisonMetricColumns(rows)
		tableMinW := float32(160 + 24)
		for _, metric := range metricCols {
			tableMinW += benchCompareColWidth(metric) + 10
		}
		ui.ScrollHorizontal(c.Key("bench-cmp-hscroll")).Grow(1).FillWidth().MinHeight(0).Children(func() {
			ui.Column(c).MinWidth(tableMinW).Grow(1).FillHeight().Children(func() {
				// Table Header
				ui.Row(c.Key("bench-cmp-hdr")).Height(26).Padding(0, 12).Gap(10).AlignItems(ui.Center).
					FillWidth().Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
					ui.Text(c, "Benchmark").FontSize(10.5).Bold().TextColor(p.TextDim).Grow(1).MinWidth(160)
					for _, metric := range metricCols {
						w := benchCompareColWidth(metric)
						ui.Text(c, metric).FontSize(10.5).Bold().TextColor(p.TextDim).Width(w).Shrink(0).SingleLine().Ellipsis("…")
					}
				})
				ui.Scroll(c.Key("bench-cmp-scroll")).Grow(1).FillWidth().Children(func() {
					ui.Column(c).FillWidth().Children(func() {
						if len(rows) == 0 {
							ui.Column(c).Padding(24).Center().Children(func() {
								ui.Text(c, a.tr("所选快照未包含基准测试结果。", "No benchmark entries found in selected snapshots.")).
									FontSize(11.5).TextColor(p.TextMuted)
							})
							return
						}
						for i, row := range rows {
							r := row
							bg := p.CardBg
							if i%2 == 1 {
								bg = p.GroupBg.Alpha(0.45)
							}
							byMetric := make(map[string]gotools.BenchMetricDelta, len(r.Deltas))
							for _, d := range r.Deltas {
								byMetric[d.Metric] = d
							}
							ui.Row(c.Key(fmt.Sprintf("bench-cmp-row-%d", i))).MinHeight(38).Padding(5, 12).Gap(10).
								FillWidth().AlignItems(ui.Center).Background(bg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border.Alpha(0.5)).Children(func() {
								ui.Text(c, r.Name).FontSize(11.5).Bold().TextColor(p.Text).Grow(1).MinWidth(160).SingleLine().Ellipsis("…")
								for _, metric := range metricCols {
									benchDeltaCell(c, p, fmt.Sprintf("bd-%d-%s", i, metric), byMetric[metric], benchCompareColWidth(metric))
								}
							})
						}
					})
				})
			})
		})
		return
	}

	// Single snapshot table (Median ± StdDev)
	singleCols := benchSnapshotMetricColumns(currSnap)
	singleMinW := float32(160 + 24)
	for _, metric := range singleCols {
		singleMinW += benchSingleColWidth(metric) + 10
	}
	ui.ScrollHorizontal(c.Key("bench-single-hscroll")).Grow(1).FillWidth().MinHeight(0).Children(func() {
		ui.Column(c).MinWidth(singleMinW).Grow(1).FillHeight().Children(func() {
			ui.Row(c.Key("bench-single-hdr")).Height(26).Padding(0, 12).Gap(10).AlignItems(ui.Center).
				FillWidth().Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				ui.Text(c, "Benchmark").FontSize(10.5).Bold().TextColor(p.TextDim).Grow(1).MinWidth(160)
				for _, metric := range singleCols {
					w := benchSingleColWidth(metric)
					ui.Textf(c, "%s (Median ± StdDev)", metric).FontSize(10.5).Bold().TextColor(p.TextDim).Width(w).Shrink(0).SingleLine().Ellipsis("…")
				}
			})
			ui.Scroll(c.Key("bench-single-scroll")).Grow(1).FillWidth().Children(func() {
				ui.Column(c).FillWidth().Children(func() {
					if currSnap == nil || len(currSnap.Entries) == 0 {
						ui.Column(c).Padding(24).Center().Children(func() {
							ui.Text(c, a.tr("当前快照未解析到 Benchmark 数据。", "No benchmark entries parsed in snapshot.")).
								FontSize(11.5).TextColor(p.TextMuted)
						})
						return
					}
					for i, entry := range currSnap.Entries {
						e := entry
						bg := p.CardBg
						if i%2 == 1 {
							bg = p.GroupBg.Alpha(0.45)
						}
						ui.Row(c.Key(fmt.Sprintf("bench-single-row-%d", i))).Height(30).Padding(0, 12).Gap(10).
							FillWidth().AlignItems(ui.Center).Background(bg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border.Alpha(0.5)).Children(func() {
							ui.Text(c, e.Name).FontSize(11.5).Bold().TextColor(p.Text).Grow(1).MinWidth(160).SingleLine().Ellipsis("…")
							for _, metric := range singleCols {
								ui.Text(c, formatBenchEntryMetric(e.Metrics, metric)).FontSize(11).TextColor(p.TextMuted).Width(benchSingleColWidth(metric)).Shrink(0).SingleLine()
							}
						})
					}
				})
			})
		})
	})
}

func orderBenchMetricColumns(seen map[string]bool) []string {
	cols := make([]string, 0, len(seen)+3)
	added := make(map[string]bool, len(seen)+4)
	for _, std := range []string{"ns/op", "B/op", "allocs/op"} {
		cols = append(cols, std)
		added[std] = true
	}
	if seen["MB/s"] {
		cols = append(cols, "MB/s")
		added["MB/s"] = true
	}
	var custom []string
	for m := range seen {
		if m == "" || added[m] {
			continue
		}
		added[m] = true
		custom = append(custom, m)
	}
	sort.Strings(custom)
	return append(cols, custom...)
}

func benchComparisonMetricColumns(rows []gotools.BenchComparisonRow) []string {
	seen := make(map[string]bool)
	for _, r := range rows {
		for _, d := range r.Deltas {
			if d.Metric != "" {
				seen[d.Metric] = true
			}
		}
	}
	return orderBenchMetricColumns(seen)
}

func benchSnapshotMetricColumns(snap *gotools.BenchSnapshot) []string {
	seen := make(map[string]bool)
	if snap != nil {
		for _, e := range snap.Entries {
			for m, st := range e.Metrics {
				if m != "" && len(st.Samples) > 0 {
					seen[m] = true
				}
			}
		}
	}
	return orderBenchMetricColumns(seen)
}

func benchCompareColWidth(metric string) float32 {
	if metric == "ns/op" {
		return 270
	}
	return 210
}

func benchSingleColWidth(metric string) float32 {
	if metric == "ns/op" {
		return 200
	}
	return 170
}

func benchDeltaCell(c *ui.Context, p theme.Palette, key string, d gotools.BenchMetricDelta, width float32) {
	ui.Column(c.Key(key)).Width(width).Shrink(0).Gap(2).Children(func() {
		if d.Metric == "" || d.Status == "na" {
			ui.Text(c, "—").FontSize(11).TextColor(p.TextDim)
			return
		}
		ui.Textf(c, "%s → %s", formatBenchVal(d.BaseMedian, d.Metric), formatBenchVal(d.CurrMedian, d.Metric)).
			FontSize(10.5).TextColor(p.Text).SingleLine()
		ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
			badgeCol := p.TextMuted
			badgeBg := p.Hover
			badgeBorder := p.Border
			switch d.Status {
			case "faster":
				badgeCol = p.Success
				badgeBg = p.Success.Alpha(0.16)
				badgeBorder = p.Success.Alpha(0.42)
			case "slower":
				badgeCol = p.Error
				badgeBg = p.Error.Alpha(0.16)
				badgeBorder = p.Error.Alpha(0.42)
			}
			ui.Textf(c, "%+.1f%%", d.DeltaPct).FontSize(10.5).Bold().TextColor(badgeCol).SingleLine()
			ui.Text(c, formatBenchPValue(d.PValue)).FontSize(10).TextColor(p.TextDim).SingleLine()
			ui.Row(c).Height(17).Padding(0, 6).AlignItems(ui.Center).Radius(4).
				Background(badgeBg).BorderWidth(1).BorderColor(badgeBorder).Children(func() {
				ui.Text(c, d.Status).FontSize(9.5).Bold().TextColor(badgeCol).SingleLine()
			})
		})
	})
}

func formatBenchEntryMetric(metrics map[string]gotools.BenchMetricStats, key string) string {
	st, ok := metrics[key]
	if !ok || len(st.Samples) == 0 {
		return "—"
	}
	return fmt.Sprintf("%s ± %s", formatBenchVal(st.Median, key), formatBenchVal(st.StdDev, key))
}

func formatBenchVal(v float64, metric string) string {
	switch metric {
	case "ns/op":
		switch {
		case v >= 1e9:
			return fmt.Sprintf("%.2fs", v/1e9)
		case v >= 1e6:
			return fmt.Sprintf("%.2fms", v/1e6)
		case v >= 1e3:
			return fmt.Sprintf("%.2fµs", v/1e3)
		default:
			return fmt.Sprintf("%.1fns", v)
		}
	case "B/op":
		switch {
		case v >= 1024*1024:
			return fmt.Sprintf("%.2fMB", v/(1024*1024))
		case v >= 1024:
			return fmt.Sprintf("%.1fKB", v/1024)
		default:
			return fmt.Sprintf("%.0fB", v)
		}
	case "allocs/op":
		if math.Abs(v-math.Round(v)) < 0.05 {
			return fmt.Sprintf("%.0f", v)
		}
		return fmt.Sprintf("%.1f", v)
	case "MB/s":
		return fmt.Sprintf("%.2f MB/s", v)
	default:
		return fmt.Sprintf("%.2f", v)
	}
}

func formatBenchPValue(p float64) string {
	if p < 0.001 {
		return "p<0.001"
	}
	return fmt.Sprintf("p=%.3f", p)
}

func profileHeatColor(p theme.Palette, pct float64) ui.Color {
	switch {
	case pct >= 25:
		return p.Error
	case pct >= 10:
		return p.Warning
	default:
		return p.Accent
	}
}

func shortProfileFuncLabel(rank int, fn string) string {
	s := strings.TrimSpace(fn)
	if slash := strings.LastIndexByte(s, '/'); slash >= 0 && slash+1 < len(s) {
		s = s[slash+1:]
	}
	if dot := strings.LastIndexByte(s, '.'); dot >= 0 && dot+1 < len(s) {
		s = s[dot+1:]
	}
	const maxRunes = 10
	if utf8.RuneCountInString(s) > maxRunes {
		rs := []rune(s)
		s = string(rs[:maxRunes-1]) + "…"
	}
	if s == "" {
		return fmt.Sprintf("#%d", rank+1)
	}
	return fmt.Sprintf("#%d %s", rank+1, s)
}

// profilerTopChartView renders an interactive ui/chart bar plot of the top pprof
// hotspot functions (Flat% solid foreground over Cum% translucent backdrop).
func (a *App) profilerTopChartView(c *ui.Context, p theme.Palette, prof *gotools.ProfileReport) {
	if prof == nil || len(prof.Top) == 0 {
		return
	}

	topN := min(len(prof.Top), 10)
	labels := make([]string, topN)
	flatVals := make([]float64, topN)
	cumVals := make([]float64, topN)
	maxVal := 0.0

	for i := 0; i < topN; i++ {
		e := prof.Top[i]
		labels[i] = shortProfileFuncLabel(i, e.Function)
		flatVals[i] = parsePct(e.FlatPct)
		cumVals[i] = parsePct(e.CumPct)
		if flatVals[i] > maxVal {
			maxVal = flatVals[i]
		}
		if cumVals[i] > maxVal {
			maxVal = cumVals[i]
		}
	}
	if maxVal <= 0 {
		maxVal = 10
	}

	x := chart.NewBand(labels...).Padding(0.28, 0.10)
	y := chart.NewLinear(0, maxVal).Nice(4)
	y.Format = func(v float64) string { return fmt.Sprintf("%.0f%%", v) }
	ticks := y.Ticks(4)

	ui.Column(c.Key("prof-chart-card")).FillWidth().Padding(8, 12, 6, 12).Gap(6).
		Background(p.GroupBg.Alpha(0.65)).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
			ui.Text(c, a.tr("Top 热点函数分布", "Top Functions Flame/Bar Chart")).FontSize(11).Bold().TextColor(p.Text)
			ui.Textf(c, "(%s · Top %d)", strings.ToUpper(prof.Kind), topN).FontSize(10).TextColor(p.TextDim)
			ui.Box(c).Grow(1)
			// Legend: Flat% & Cum%
			ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
				ui.Box(c).Width(8).Height(8).Radius(2).Background(p.Accent)
				ui.Text(c, "Flat%").FontSize(10).TextColor(p.TextMuted)
			})
			ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
				ui.Box(c).Width(8).Height(8).Radius(2).Background(p.Accent.Alpha(0.25)).BorderWidth(1).BorderColor(p.Accent.Alpha(0.6))
				ui.Text(c, "Cum%").FontSize(10).TextColor(p.TextMuted)
			})
		})

		axisLabel := func(side chart.Side, tick chart.Tick) {
			ui.Text(c, tick.Label).NoWrap().FontSize(9.5).TextColor(p.TextDim)
		}

		chart.Plot(c.Key("pprof-top-chart"), chart.Axes{
			Left:   ticks,
			Bottom: x.Ticks(),
			Label:  axisLabel,
		}, func(area ui.Element) {
			area.Draw(func(painter *ui.Painter, r ui.Rect) {
				gridCol := p.Border.Alpha(0.55)
				for _, tick := range ticks {
					ty := chart.Y(r, tick.At)
					painter.Line(r.X, ty, r.X+r.W, ty, 1, gridCol)
				}
			})

			for i := 0; i < topN; i++ {
				idx := i
				entry := prof.Top[idx]
				flatV := flatVals[idx]
				cumV := cumVals[idx]
				primaryV := flatV
				if primaryV <= 0 {
					primaryV = cumV
				}
				topV := max(flatV, cumV)
				barCol := profileHeatColor(p, primaryV)
				sel := a.selectedProfIdx == idx
				tip := fmt.Sprintf("#%d %s\nFlat: %s (%s) · Cum: %s (%s)",
					idx+1, entry.Function, entry.Flat, entry.FlatPct, entry.Cum, entry.CumPct)

				if cumV > 0 {
					cumBar := chart.Rect(c.Key(fmt.Sprintf("pchart-cum-%d", idx)), x.Band(idx), y.Span(0, cumV)).
						Radius(3).Background(barCol.Alpha(0.22)).Cursor(ui.CursorPointer).Tooltip(tip)
					if sel {
						cumBar.BorderWidth(1).BorderColor(barCol)
					}
					if cumBar.Clicked() {
						a.selectProfileHotspot(prof, idx, false)
					}
				}

				if primaryV > 0 {
					flatBar := chart.Rect(c.Key(fmt.Sprintf("pchart-flat-%d", idx)), x.Band(idx), y.Span(0, primaryV)).
						Radius(3).Background(barCol).Cursor(ui.CursorPointer).Tooltip(tip).
						Label(fmt.Sprintf("#%d %s %.1f%%", idx+1, entry.Function, primaryV))
					if sel {
						flatBar.BorderWidth(1.5).BorderColor(p.Text)
					}
					if flatBar.Clicked() {
						a.selectProfileHotspot(prof, idx, false)
					}
				}

				if topV > 0 {
					chart.Anchor(c.Key(fmt.Sprintf("pchart-val-%d", idx)), x.At(idx), y.At(topV), ui.Center, ui.End, func() {
						ui.Textf(c, "%.0f%%", primaryV).NoWrap().FontSize(9.5).TextColor(p.TextMuted).Margin(0, 0, 2, 0)
					})
				}
			}
		}).Height(118).Gap(6).FillWidth().Label(a.tr("pprof 热点分布图", "pprof Top Hotspots Chart"))
	})
}

func (a *App) currentPkgPattern() string {
	if tab := a.currentTab(); tab != nil && tab.doc.AbsPath != "" {
		_, localRel := a.gitRepoPathFor(tab.doc.AbsPath)
		if localRel != "" && !strings.HasPrefix(localRel, "..") {
			dir := filepath.ToSlash(filepath.Dir(localRel))
			if dir != "." && dir != "" {
				return "./" + dir
			}
			return "."
		}
	}
	return "./..."
}

func (a *App) pkgImportToLocal(importPath string) string {
	// Map module import path back to relative workspace directory when possible.
	for _, f := range a.files {
		dir := filepath.ToSlash(filepath.Dir(f.RelPath))
		if dir != "." && strings.HasSuffix(importPath, "/"+dir) {
			return "./" + dir
		}
	}
	return "."
}

func (a *App) resolveWorkspaceFile(fileRef string) string {
	slash := filepath.ToSlash(fileRef)
	for _, f := range a.files {
		rel := filepath.ToSlash(f.RelPath)
		if rel == slash || strings.HasSuffix(rel, "/"+slash) || filepath.Base(rel) == slash {
			return f.AbsPath
		}
	}
	return ""
}

func (a *App) runTestsFiltered(pkg, runRegex string) {
	a.runTestsFilteredInRoot(a.activeProjectRoot(), pkg, runRegex)
}

func (a *App) runTestsFilteredInRoot(rootDir, pkg, runRegex string) {
	if pkg == "" {
		pkg = "./..."
	}
	if a.testCancel != nil {
		a.testCancel()
	}
	race := a.testRace
	cov := a.testCoverage
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	a.testCancel = cancel
	a.testRunning = true
	a.testStreamLine = fmt.Sprintf("go test %s...", pkg)
	a.showBottom = true
	a.bottomTab = bottomTests
	a.statusMsg = fmt.Sprintf(a.tr("正在运行 go test %s...", "Running go test %s..."), pkg)
	go func() {
		defer cancel()
		rep, err := a.eng.RunTestsInRoot(ctx, rootDir, gotools.TestRequest{
			Package:  pkg,
			Run:      runRegex,
			Race:     race,
			Coverage: cov,
			OnLine: func(line string) {
				if a.win != nil {
					a.win.Update(func() {
						a.testStreamLine = line
					})
				}
			},
		})
		if a.win == nil {
			a.testRunning = false
			return
		}
		a.win.Update(func() {
			a.testRunning = false
			a.testStreamLine = ""
			if err != nil {
				a.statusMsg = a.tr("测试运行失败: ", "Tests failed: ") + err.Error()
			} else {
				a.selectedTestKey = ""
				if cov && len(rep.Coverage) > 0 {
					a.testShowCovOverlay = true
					a.statusMsg = fmt.Sprintf(a.tr("Tests %s: %d 通过, %d 失败 · 覆盖率 %.1f%%", "Tests %s: %d passed, %d failed · Coverage %.1f%%"),
						pkg, rep.Passed, rep.Failed, rep.CoveragePct)
				} else {
					a.statusMsg = fmt.Sprintf(a.tr("Tests %s: %d 通过, %d 失败", "Tests %s: %d passed, %d failed"),
						pkg, rep.Passed, rep.Failed)
				}
			}
		})
	}()
}

func (a *App) debugSingleTest(pkg, testName string) {
	if pkg == "" {
		pkg = "."
	}
	a.launchDebugConfig(testName, dap.LaunchConfig{
		Mode:    "test",
		Program: pkg,
		Args:    []string{"-test.run", "^" + regexp.QuoteMeta(testName) + "$"},
	})
}

func parsePct(s string) float64 {
	s = strings.TrimSpace(strings.TrimSuffix(s, "%"))
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

func formatProfileForAgent(rep *gotools.ProfileReport) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "## Gode pprof (%s) Hotspots\n", strings.ToUpper(rep.Kind))
	if rep.Summary != "" {
		fmt.Fprintf(&sb, "%s\n\n", rep.Summary)
	}
	sb.WriteString("| # | Flat | Flat% | Cum | Cum% | Function |\n")
	sb.WriteString("|---|------|-------|-----|------|----------|\n")
	limit := len(rep.Top)
	if limit > 15 {
		limit = 15
	}
	for i := 0; i < limit; i++ {
		e := rep.Top[i]
		fmt.Fprintf(&sb, "| %d | %s | %s | %s | %s | `%s` |\n",
			i+1, e.Flat, e.FlatPct, e.Cum, e.CumPct, e.Function)
	}
	return sb.String()
}
