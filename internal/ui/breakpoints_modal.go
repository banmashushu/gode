package ui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/engine"
	"gode/internal/keymap"
	"gode/internal/theme"
)

func (a *App) openBreakpointsModal() {
	a.breakpointsOpen = true
	a.bpCondKey = ""
}

// hasPanicBreakFilter reports whether filters enables breaking on panics or fatal throws.
// Legacy "runtime.fatalpanic" from older saved sessions is still recognized as enabled.
func hasPanicBreakFilter(filters []string) bool {
	return slices.Contains(filters, "runtime-fatal-throw") ||
		slices.Contains(filters, "unrecovered-panic") ||
		slices.Contains(filters, "runtime.fatalpanic")
}

var updateBreakpointSpecFunc = func(eng *engine.Engine, path string, line int, enabled *bool, condition, hitCondition, logMessage string) error {
	return eng.UpdateBreakpointSpec(path, line, enabled, condition, hitCondition, logMessage)
}

// toggleBreakpointsMuted flips global breakpoint muting off the UI thread.
func (a *App) toggleBreakpointsMuted() {
	if a.eng == nil {
		return
	}
	next := !a.eng.BreakpointsMuted()
	eng := a.eng
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := eng.SetBreakpointsMuted(ctx, next)
		a.postUI(func() {
			if err != nil {
				a.notifyToast(a.tr("切换静音断点失败", "Failed to Toggle Mute Breakpoints"), err.Error(), "error")
				return
			}
			if next {
				a.notifyToast(a.tr("已静音全部断点", "Breakpoints Muted"), a.tr("调试器将忽略所有断点", "Debugger will skip all breakpoints"), "warning")
			} else {
				a.notifyToast(a.tr("已恢复全部断点", "Breakpoints Unmuted"), a.tr("所有已启用断点重新生效", "All enabled breakpoints are active"), "info")
			}
		})
	}()
}

// toggleBreakOnPanic flips Delve exception breakpoint filters for panics off the UI thread.
func (a *App) toggleBreakOnPanic() {
	if a.eng == nil {
		return
	}
	enabled := hasPanicBreakFilter(a.eng.ExceptionBreakFilters())
	var nextFilters []string
	if !enabled {
		nextFilters = []string{"runtime-fatal-throw", "unrecovered-panic"}
	}
	eng := a.eng
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := eng.SetExceptionBreakFilters(ctx, nextFilters)
		a.postUI(func() {
			if err != nil {
				a.notifyToast(a.tr("更新 Panic 断点失败", "Failed to Update Panic Breakpoint"), err.Error(), "error")
				return
			}
			if len(nextFilters) > 0 {
				a.notifyToast(a.tr("已开启在 Panic 时中断", "Break on Panic Enabled"), "runtime-fatal-throw · unrecovered-panic", "info")
			} else {
				a.notifyToast(a.tr("已关闭在 Panic 时中断", "Break on Panic Disabled"), "", "info")
			}
		})
	}()
}

// breakpointKey identifies a breakpoint independently of its position in the list.
func breakpointKey(bp engine.Breakpoint) string {
	return fmt.Sprintf("%s:%d", bp.Path, bp.Line)
}

// selectBreakpoint selects bp in the Breakpoints dialog and loads its condition,
// hit condition, and log message for editing.
func (a *App) selectBreakpoint(idx int, bp engine.Breakpoint) {
	a.bpSelIdx = idx
	a.bpCondKey = breakpointKey(bp)
	a.bpCondInput = bp.Condition
	a.bpHitCondInput = bp.HitCondition
	a.bpLogMsgInput = bp.LogMessage
}

// resolveBreakpointSelection keeps the dialog's selection on the same breakpoint, keyed
// by Path:Line in a.bpCondKey (preserving in-progress edits in a.bpCondInput,
// a.bpHitCondInput, and a.bpLogMsgInput), while MCP or the editor add and remove
// breakpoints. When that breakpoint is gone, or nothing is selected yet, it falls back
// to the one now at the previous index (a.bpSelIdx). It returns the selected index, or
// -1 when there are no breakpoints.
func (a *App) resolveBreakpointSelection(bps []engine.Breakpoint) int {
	if len(bps) == 0 {
		return -1
	}
	for i, bp := range bps {
		if breakpointKey(bp) == a.bpCondKey {
			a.bpSelIdx = i
			return i
		}
	}
	idx := min(max(a.bpSelIdx, 0), len(bps)-1)
	a.selectBreakpoint(idx, bps[idx])
	return idx
}

// bpTogglePill renders a compact toggle pill with an embedded checkbox glyph for
// global Breakpoints dialog options (Mute All, Break on Panic).
func bpTogglePill(c *ui.Context, p theme.Palette, key, label, tip string, active bool, activeCol ui.Color) bool {
	pill := ui.Row(c.Key(key)).Height(24).Padding(0, 8).Gap(6).AlignItems(ui.Center).
		Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Transition(theme.HoverTransition())
	if tip != "" {
		pill.Tooltip(tip)
	}
	if active {
		pill.Background(activeCol.Alpha(0.16)).BorderWidth(1).BorderColor(activeCol.Alpha(0.65))
		if pill.Hovered() {
			pill.Background(activeCol.Alpha(0.24))
		}
	} else {
		pill.Background(p.CardBg).BorderWidth(1).BorderColor(p.Border)
		if pill.Hovered() {
			pill.Background(p.Hover)
		}
	}
	pill.Children(func() {
		chkBox := ui.Row(c).Width(12).Height(12).Shrink(0).Center().Radius(3)
		if active {
			chkBox.Background(activeCol)
			chkBox.Children(func() {
				theme.DrawIcon(c, theme.IconCheck, 9, p.OnAccent)
			})
		} else {
			chkBox.Background(ui.Transparent).BorderWidth(1.2).BorderColor(p.TextDim)
		}
		txt := ui.Text(c, label).FontSize(11).SingleLine()
		if active {
			txt.Bold().TextColor(activeCol)
		} else {
			txt.TextColor(p.TextMuted)
		}
	})
	return pill.Clicked()
}

// breakpointsModal renders GoLand's View Breakpoints dialog (⇧⌘F8):
// left pane lists every active breakpoint across all files (User & AI),
// right pane shows a live syntax-highlighted source preview + condition/hit/logpoint editor.
func (a *App) breakpointsModal(c *ui.Context, p theme.Palette) {
	if !a.breakpointsOpen || a.eng == nil {
		return
	}
	bps, _ := a.eng.ListBreakpoints(context.Background())
	selIdx := a.resolveBreakpointSelection(bps)
	muted := a.eng.BreakpointsMuted()
	breakOnPanic := hasPanicBreakFilter(a.eng.ExceptionBreakFilters())

	wincDialog(c, p, &a.breakpointsOpen, 780, 540, true, func() {
		ui.Column(c).Fill().Children(func() {
			// Header
			ui.Row(c).Height(42).Padding(0, 14).Gap(8).AlignItems(ui.Center).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				dotCol := p.Error
				if muted {
					dotCol = p.Warning
				}
				ui.Box(c).Width(9).Height(9).Radius(4.5).Background(dotCol)
				ui.Text(c, fmt.Sprintf(a.tr("全部断点 (Breakpoints · %s)", "Breakpoints (%s)"), a.shortcutHint(keymap.ActionViewBreakpoints))).FontSize(13).Bold().TextColor(p.Text)
				ui.Row(c).Height(18).Padding(0, 6).Center().Radius(9).Background(p.GroupBg).
					BorderWidth(1).BorderColor(p.Border).Children(func() {
					ui.Textf(c, "%d", len(bps)).FontSize(10.5).Bold().TextColor(p.TextMuted).FontFeatures("tnum")
				})
				ui.Box(c).Grow(1)
				if len(bps) > 0 {
					if wincDangerBtn(c, p, "bp-clear-all", a.tr("清空全部", "Remove All")) {
						a.eng.ClearBreakpoints()
						a.bpSelIdx = 0
						a.bpCondKey = ""
						a.bpCondInput = ""
						a.bpHitCondInput = ""
						a.bpLogMsgInput = ""
						a.notifyToast(a.tr("已清空全部断点", "Cleared All Breakpoints"), "", "info")
					}
				}
				if wincIconBtn(c, p, "bp-close", theme.IconClose, 22, false, false, a.tr("关闭", "Close")) {
					a.breakpointsOpen = false
				}
			})

			// Global Breakpoint Controls Bar: Mute All + Break on Panic
			ui.Row(c.Key("bp-global-controls")).Height(36).Padding(0, 14).Gap(8).AlignItems(ui.Center).
				Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				if bpTogglePill(c, p, "bp-mute-all",
					a.tr("静音全部断点 (Mute All)", "Mute All Breakpoints"),
					a.tr("临时忽略所有断点，不删除配置", "Temporarily mute all breakpoints without removing them"),
					muted, p.Warning) {
					a.toggleBreakpointsMuted()
				}
				if bpTogglePill(c, p, "bp-break-panic",
					a.tr("在 Panic 时中断 (Break on Panic)", "Break on Panic"),
					a.tr("发生未恢复的 panic 或致命 runtime throw 时自动暂停", "Automatically pause on runtime-fatal-throw or unrecovered-panic"),
					breakOnPanic, p.Accent) {
					a.toggleBreakOnPanic()
				}
				ui.Box(c).Grow(1)
				if muted {
					ui.Text(c, a.tr("已全局静音", "Muted")).FontSize(10.5).Bold().TextColor(p.Warning)
				}
			})

			if len(bps) == 0 {
				ui.Column(c).Grow(1).Center().Gap(8).Padding(24).Children(func() {
					ui.Box(c).Width(14).Height(14).Radius(7).Background(p.Error.Alpha(0.30))
					ui.Text(c, a.tr("当前没有设置断点", "No Breakpoints Set")).FontSize(13.5).Bold().TextColor(p.Text)
					toggleHint := a.shortcutHint(keymap.ActionToggleBreakpoint)
					ui.Text(c, fmt.Sprintf(a.tr("点击编辑器行号区域，或按 %s 在当前行添加/取消断点。", "Click the editor gutter or press %s to toggle a line breakpoint."), toggleHint)).
						FontSize(11.5).TextColor(p.TextMuted)
				})
				return
			}

			// Body: Left Breakpoint List | Right Source Preview + Condition/Hit/Logpoint Editor
			ui.Row(c).Grow(1).FillWidth().MinHeight(0).AlignItems(ui.Stretch).Children(func() {
				var listMutated bool
				// Left list
				ui.Column(c).Width(300).Shrink(0).FillHeight().Background(p.GroupBg).
					BorderWidth(0, 1, 0, 0).BorderColor(p.Border).Children(func() {
					ui.Scroll(c.Key("bp-list-scroll")).Grow(1).FillWidth().Children(func() {
						ui.Column(c).Padding(8).Gap(3).FillWidth().Children(func() {
							for i, item := range bps {
								idx := i
								bp := item
								sel := idx == selIdx
								enabled := bp.IsEnabled()
								isLog := strings.TrimSpace(bp.LogMessage) != ""
								isHit := strings.TrimSpace(bp.HitCondition) != ""
								isCond := strings.TrimSpace(bp.Condition) != ""

								row := ui.Row(c.Key(fmt.Sprintf("bp-row:%s:%d", bp.RelPath, bp.Line))).
									Height(30).Padding(0, 8).Gap(6).AlignItems(ui.Center).Radius(theme.RadiusRow).
									Cursor(ui.CursorPointer)
								if sel {
									row.Background(p.CurrentFile)
								} else if row.Hovered() {
									row.Background(p.Hover)
								}
								var delClicked bool
								var toggleClicked bool
								row.Children(func() {
									chkTip := fmt.Sprintf(a.tr("启用/禁用断点 %s:%d", "Toggle Breakpoint %s:%d"), filepath.Base(bp.RelPath), bp.Line)
									if wincMicroCheckbox(c, p, fmt.Sprintf("bp-en:%s:%d", bp.RelPath, bp.Line), enabled, chkTip) {
										toggleClicked = true
										listMutated = true
										if _, err := a.eng.ToggleBreakpointEnabled(bp.Path, bp.Line); err != nil {
											a.notifyToast(a.tr("切换断点状态失败", "Failed to Toggle Breakpoint"), err.Error(), "error")
										}
									}

									// Breakpoint type dot: hollow ring when disabled, orange for logpoint, violet for AI, red for standard.
									dot := ui.Box(c).Width(8).Height(8).Radius(4).Shrink(0)
									if !enabled {
										dot.Background(ui.Transparent).BorderWidth(1.5).BorderColor(p.TextDim)
									} else if isLog {
										dot.Background(p.Warning)
									} else if bp.Source == "ai" {
										dot.Background(p.AIViolet)
									} else {
										dot.Background(p.Error)
									}

									lbl := fmt.Sprintf("%s:%d", filepath.Base(bp.RelPath), bp.Line)
									txt := ui.Text(c, lbl).FontSize(11.5).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
									if !enabled {
										txt.TextColor(p.TextDim)
										if sel {
											txt.Bold()
										}
									} else if sel {
										txt.Bold().TextColor(p.Text)
									} else {
										txt.TextColor(p.TextMuted)
									}

									if isLog {
										ui.Row(c).Height(15).Padding(0, 4).Center().Radius(3).Shrink(0).Background(p.Warning.Alpha(0.16)).Children(func() {
											ui.Text(c, "LOG").FontSize(9).Bold().TextColor(p.Warning)
										})
									}
									if isHit {
										ui.Row(c).Height(15).Padding(0, 4).Center().Radius(3).Shrink(0).Background(p.Success.Alpha(0.16)).Children(func() {
											ui.Text(c, "#").FontSize(9.5).Bold().TextColor(p.Success)
										})
									}
									if isCond {
										ui.Row(c).Height(15).Padding(0, 4).Center().Radius(3).Shrink(0).Background(p.Accent.Alpha(0.14)).Children(func() {
											ui.Text(c, "?").FontSize(9.5).Bold().TextColor(p.Accent)
										})
									}
									if bp.Source == "ai" {
										ui.Row(c).Height(15).Padding(0, 4).Center().Radius(3).Shrink(0).Background(p.AIViolet.Alpha(0.16)).Children(func() {
											ui.Text(c, "AI").FontSize(9).Bold().TextColor(p.AIViolet)
										})
									}
									if sel || row.Hovered() {
										if wincIconBtn(c, p, fmt.Sprintf("bp-del:%s:%d", bp.RelPath, bp.Line), theme.IconClose, 18, false, false, a.tr("移除断点", "Remove Breakpoint")) {
											delClicked = true
											listMutated = true
											if _, err := a.eng.ToggleBreakpoint(context.Background(), bp.Path, bp.Line, "", bp.Source); err != nil {
												a.notifyToast(a.tr("移除断点失败", "Failed to Remove Breakpoint"), err.Error(), "error")
											}
										}
									}
								})
								// Re-clicking the selected row keeps the fields being typed.
								if row.Clicked() && !delClicked && !toggleClicked && breakpointKey(bp) != a.bpCondKey {
									a.selectBreakpoint(idx, bp)
								}
							}
						})
					})
				})

				// Right details + live code preview + condition/hit/logpoint editor (re-resolved
				// so a row clicked or toggled this frame reflects immediately).
				if listMutated {
					bps, _ = a.eng.ListBreakpoints(context.Background())
				}
				selIdx = a.resolveBreakpointSelection(bps)
				if selIdx < 0 {
					return
				}
				sel := bps[selIdx]

				ui.Column(c).Grow(1).MinWidth(0).FillHeight().Padding(12, 16).Gap(9).Children(func() {
					// File path + line + jump button
					ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
						ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
							ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
								ui.Textf(c, "%s:%d", filepath.Base(sel.RelPath), sel.Line).FontSize(13).Bold().TextColor(p.Text)
								if !sel.IsEnabled() {
									ui.Row(c).Height(16).Padding(0, 5).Center().Radius(3).Background(p.Hover).Children(func() {
										ui.Text(c, a.tr("已禁用", "Disabled")).FontSize(9.5).Bold().TextColor(p.TextDim)
									})
								} else if strings.TrimSpace(sel.LogMessage) != "" {
									ui.Row(c).Height(16).Padding(0, 5).Center().Radius(3).Background(p.Warning.Alpha(0.16)).Children(func() {
										ui.Text(c, a.tr("日志断点", "Logpoint")).FontSize(9.5).Bold().TextColor(p.Warning)
									})
								}
							})
							ui.Text(c, sel.RelPath).FontSize(11).TextColor(p.TextDim).SingleLine().Ellipsis("…")
						})
						if wincPillBtn(c, p, "bp-jump-src", a.tr("跳转到源码", "Go to Source"), true) {
							a.breakpointsOpen = false
							a.pushHistory()
							a.navigateTo(sel.Path, sel.Line, 1)
						}
					})

					// 1. Condition expression
					var submitted bool
					ui.Column(c).FillWidth().Gap(3).Children(func() {
						ui.Text(c, a.tr("条件表达式 (Condition)", "Condition")).
							FontSize(11).Bold().TextColor(p.TextMuted).SingleLine().Ellipsis("…")
						if ui.TextInput(c.Key("bp-cond-input"), &a.bpCondInput).FillWidth().Height(26).
							Placeholder(a.tr("例如: i > 10 && err != nil", "e.g. i > 10 && err != nil")).Submitted() {
							submitted = true
						}
					})

					// 2. Hit condition expression
					ui.Column(c).FillWidth().Gap(3).Children(func() {
						ui.Text(c, a.tr("命中次数 (Hit Condition · 如 == 5, >= 10)", "Hit Condition (e.g. == 5, >= 10)")).
							FontSize(11).Bold().TextColor(p.TextMuted).SingleLine().Ellipsis("…")
						if ui.TextInput(c.Key("bp-hit-input"), &a.bpHitCondInput).FillWidth().Height(26).
							Placeholder(a.tr("例如: == 5, >= 10, % 3 == 0", "e.g. == 5, >= 10, % 3 == 0")).Submitted() {
							submitted = true
						}
					})

					// 3. Logpoint message
					ui.Column(c).FillWidth().Gap(3).Children(func() {
						ui.Text(c, a.tr("日志断点 (Log Message · 不暂停直接打印到 Console，如 user={u.ID})", "Log Message (prints to Console without suspending, e.g. user={u.ID})")).
							FontSize(11).Bold().TextColor(p.TextMuted).SingleLine().Ellipsis("…")
						if ui.TextInput(c.Key("bp-log-input"), &a.bpLogMsgInput).FillWidth().Height(26).
							Placeholder(a.tr("例如: user={u.ID} count={n}", "e.g. user={u.ID} count={n}")).Submitted() {
							submitted = true
						}
					})

					// Apply row (single Apply button + Enter in any of the 3 inputs)
					ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
						ui.Text(c, a.tr("按 Enter 或点击按钮保存三项配置", "Press Enter or click Apply to save")).
							FontSize(10.5).TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
						saveBtn := ui.Row(c.Key("bp-save-cond")).Height(24).Padding(0, 12).Gap(5).Center().
							Radius(theme.RadiusRow).Cursor(ui.CursorPointer).Transition(theme.HoverTransition()).
							Label(a.tr("保存条件", "Apply"))
						saveBtn.Background(p.AccentFill)
						if saveBtn.Hovered() {
							saveBtn.Background(p.Accent)
						}
						saveBtn.Children(func() {
							ui.Text(c, a.tr("保存断点配置", "Apply")).FontSize(11.5).Bold().TextColor(p.OnAccent)
						})
						if saveBtn.Clicked() || submitted {
							if err := updateBreakpointSpecFunc(a.eng, sel.Path, sel.Line, sel.Enabled, a.bpCondInput, a.bpHitCondInput, a.bpLogMsgInput); err != nil {
								a.notifyToast(a.tr("更新断点配置失败", "Failed to Update Breakpoint"), err.Error(), "error")
							} else {
								a.notifyToast(a.tr("已保存断点配置", "Breakpoint Config Saved"), fmt.Sprintf("%s:%d", filepath.Base(sel.RelPath), sel.Line), "success")
							}
						}
					})

					// Live 7-line code snippet preview centered around sel.Line
					ui.Column(c).Grow(1).FillWidth().MinHeight(0).Gap(4).Children(func() {
						ui.Text(c, a.tr("源码预览", "Source Preview")).FontSize(11).Bold().TextColor(p.TextMuted)
						previewLines, previewTokens, startLine := a.sourcePreviewLinesAndTokens(sel.Path, sel.RelPath, sel.Line, 3)
						langName, tok := tokenizerForPath(sel.RelPath)
						if langName == "" {
							langName, tok = tokenizerForPath(sel.Path)
						}
						font := a.diffCodeFont()
						ui.Scroll(c.Key("bp-prev-scroll")).Grow(1).FillWidth().
							Radius(theme.RadiusRow).Background(p.GroupBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
							ui.Column(c).Padding(6, 0).Gap(0).FillWidth().Children(func() {
								for i, txt := range previewLines {
									ln := startLine + i
									isBP := ln == sel.Line
									row := ui.Row(c.Key(fmt.Sprintf("bp-pv-%d", ln))).Height(theme.CodeLineHeight).FillWidth().
										Padding(0, 10).Gap(8).AlignItems(ui.Center)
									if isBP {
										hlCol := p.Error
										if !sel.IsEnabled() {
											hlCol = p.TextDim
										} else if strings.TrimSpace(sel.LogMessage) != "" {
											hlCol = p.Warning
										}
										row.Background(hlCol.Alpha(0.16))
									}
									row.Children(func() {
										if isBP {
											dot := ui.Box(c).Width(6).Height(6).Radius(3).Shrink(0)
											if !sel.IsEnabled() {
												dot.Background(ui.Transparent).BorderWidth(1.5).BorderColor(p.TextDim)
											} else if strings.TrimSpace(sel.LogMessage) != "" {
												dot.Background(p.Warning)
											} else {
												dot.Background(p.Error)
											}
										} else {
											ui.Box(c).Width(6).Height(6).Shrink(0)
										}
										numCol := p.Gutter
										if isBP {
											if !sel.IsEnabled() {
												numCol = p.TextDim
											} else if strings.TrimSpace(sel.LogMessage) != "" {
												numCol = p.Warning
											} else {
												numCol = p.Error
											}
										}
										ui.Textf(c, "%4d", ln).FontSize(10.5).TextColor(numCol).FontFeatures("tnum").Shrink(0)
										if i < len(previewTokens) && len(previewTokens[i]) > 0 {
											renderSyntaxDiffLineTokens(c, p, previewTokens[i], txt, nil, ui.Transparent, font)
										} else {
											renderSyntaxDiffLineNamed(c, p, langName, tok, txt, nil, ui.Transparent, font)
										}
									})
								}
							})
						})
					})
				})
			})
		})
	})
}

type bpPreviewCacheEntry struct {
	path       string
	line       int
	radius     int
	modTime    int64
	lines      []string
	startLine1 int
}

var (
	bpPreviewCacheMu sync.Mutex
	bpPreviewCache   bpPreviewCacheEntry
)

func (a *App) breakpointPreviewLines(bp engine.Breakpoint, ctxRadius int) (lines []string, startLine1 int) {
	var fullLines []string
	if t, ok := a.tabs[bp.Path]; ok && t != nil && t.doc != nil && !t.doc.Meta().BinaryFile {
		n := t.doc.Buffer.LineCount()
		start0 := max(0, bp.Line-1-ctxRadius)
		end0 := min(n-1, bp.Line-1+ctxRadius)
		for i := start0; i <= end0; i++ {
			fullLines = append(fullLines, t.doc.Buffer.Line(i))
		}
		return fullLines, start0 + 1
	}
	var mtime int64
	if st, sErr := os.Stat(bp.Path); sErr == nil {
		mtime = st.ModTime().UnixNano()
	}
	bpPreviewCacheMu.Lock()
	if bpPreviewCache.path == bp.Path && bpPreviewCache.line == bp.Line && bpPreviewCache.radius == ctxRadius && bpPreviewCache.modTime == mtime && len(bpPreviewCache.lines) > 0 {
		cachedLines := slices.Clone(bpPreviewCache.lines)
		cachedStart := bpPreviewCache.startLine1
		bpPreviewCacheMu.Unlock()
		return cachedLines, cachedStart
	}
	bpPreviewCacheMu.Unlock()
	data, err := os.ReadFile(bp.Path)
	if err != nil {
		return []string{"(无法读取源文件)"}, bp.Line
	}
	all := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	start0 := max(0, bp.Line-1-ctxRadius)
	end0 := min(len(all)-1, bp.Line-1+ctxRadius)
	var out []string
	if start0 <= end0 {
		out = all[start0 : end0+1]
	}
	bpPreviewCacheMu.Lock()
	bpPreviewCache = bpPreviewCacheEntry{
		path:       bp.Path,
		line:       bp.Line,
		radius:     ctxRadius,
		modTime:    mtime,
		lines:      slices.Clone(out),
		startLine1: start0 + 1,
	}
	bpPreviewCacheMu.Unlock()
	return out, start0 + 1
}
