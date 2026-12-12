package ui

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo/plugins/glass"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/git"
	"gode/internal/keymap"
	"gode/internal/theme"
)

type ideaMergeUIState struct {
	modalHandle       ui.Handle
	needsModalFocus   bool
	loadSeq           uint64
	vScroll           ui.ScrollState
	hScrollL          ui.ScrollState
	hScrollM          ui.ScrollState
	hScrollR          ui.ScrollState
	collapseUnchanged bool
	expandedGaps      map[int]bool
	editHunk          int
	editLine          int
	editBufHunk       int
	editBufLine       int
	editBuf           string
	editSaved         bool
	redoStack         [][]git.MergeHunk
	needsAutoScroll   bool
	tokMF             *git.MergeFile
	tokRelPath        string
	leftTokens        [][]editor.Token
	rightTokens       [][]editor.Token
}

func (st *ideaMergeUIState) clearInlineEdit() {
	st.editHunk = -1
	st.editLine = -1
	st.editBufHunk = -1
	st.editBufLine = -1
	st.editBuf = ""
	st.editSaved = false
}

func (st *ideaMergeUIState) startInlineEdit(mf *git.MergeFile, hunkIdx, lineIdx int, alreadySaved bool) {
	if mf == nil || hunkIdx < 0 || hunkIdx >= len(mf.Hunks) {
		st.clearInlineEdit()
		return
	}
	lines := mf.Hunks[hunkIdx].ResultLines
	if lineIdx < 0 || lineIdx >= len(lines) {
		st.clearInlineEdit()
		return
	}
	st.editHunk = hunkIdx
	st.editLine = lineIdx
	st.editBufHunk = hunkIdx
	st.editBufLine = lineIdx
	st.editBuf = lines[lineIdx]
	st.editSaved = alreadySaved
}

var (
	ideaMergeStateMu sync.Mutex
	ideaMergeStates  = map[*App]*ideaMergeUIState{}
)

func (a *App) ideaMergeState() *ideaMergeUIState {
	ideaMergeStateMu.Lock()
	defer ideaMergeStateMu.Unlock()
	st, ok := ideaMergeStates[a]
	if !ok {
		st = &ideaMergeUIState{
			collapseUnchanged: true,
			expandedGaps:      map[int]bool{},
			editHunk:          -1,
			editLine:          -1,
			editBufHunk:       -1,
			editBufLine:       -1,
		}
		ideaMergeStates[a] = st
	}
	return st
}

// openConflictsDialog opens IntelliJ IDEA's multi-file Conflicts dialog.
func (a *App) openConflictsDialog() {
	a.conflictsModalOpen = true
	if len(a.gitStatus.Conflicts) > 0 && a.cfSelectedRel == "" {
		a.cfSelectedRel = a.gitStatus.Conflicts[0].RelPath
	}
}

// openIdeaMergeModal loads Base/Ours/Theirs for relPath and opens IDEA's 3-Way Merge Revisions modal.
func (a *App) openIdeaMergeModal(relPath string) {
	if a.gitRepo == nil || relPath == "" {
		return
	}
	a.conflictsModalOpen = false
	a.ideaMergeOpen = true
	a.ideaMergeRelPath = relPath
	a.ideaMergeFile = nil
	a.ideaMergeInitial = nil
	a.ideaMergeUndo = nil
	a.ideaMergeErr = ""
	a.ideaMergeFocusIdx = 0

	st := a.ideaMergeState()
	st.loadSeq++
	loadSeq := st.loadSeq
	st.expandedGaps = map[int]bool{}
	st.clearInlineEdit()
	st.redoStack = nil
	st.needsAutoScroll = true
	st.needsModalFocus = true
	st.vScroll.ScrollTo(0, 0, ui.Animation{})
	st.hScrollL.ScrollTo(0, 0, ui.Animation{})
	st.hScrollM.ScrollTo(0, 0, ui.Animation{})
	st.hScrollR.ScrollTo(0, 0, ui.Animation{})

	load := func() (*git.MergeFile, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		return a.gitRepo.LoadMergeFile(ctx, relPath)
	}
	if a.win == nil {
		mf, err := load()
		if err != nil {
			a.ideaMergeErr = err.Error()
		} else {
			a.ideaMergeFile = mf
			a.ideaMergeInitial = cloneMergeHunks(mf.Hunks)
		}
		return
	}
	repo := a.gitRepo
	go func() {
		mf, err := load()
		a.postUI(func() {
			if st.loadSeq != loadSeq || !a.ideaMergeOpen || a.ideaMergeRelPath != relPath || a.gitRepo != repo {
				return
			}
			if err != nil {
				a.ideaMergeErr = err.Error()
				return
			}
			a.ideaMergeFile = mf
			a.ideaMergeInitial = cloneMergeHunks(mf.Hunks)
		})
	}()
}

func cloneMergeHunks(src []git.MergeHunk) []git.MergeHunk {
	out := make([]git.MergeHunk, len(src))
	for i, h := range src {
		c := h
		c.ResultLines = append([]string(nil), h.ResultLines...)
		c.AppliedOrder = append([]string(nil), h.AppliedOrder...)
		out[i] = c
	}
	return out
}

func (a *App) pushIdeaMergeUndo() {
	if a.ideaMergeFile == nil {
		return
	}
	a.ideaMergeUndo = append(a.ideaMergeUndo, cloneMergeHunks(a.ideaMergeFile.Hunks))
	if len(a.ideaMergeUndo) > 50 {
		a.ideaMergeUndo = a.ideaMergeUndo[1:]
	}
	st := a.ideaMergeState()
	st.redoStack = nil
}

func (a *App) ideaMergeUndoStep() {
	if a.ideaMergeFile == nil || len(a.ideaMergeUndo) == 0 {
		a.statusMsg = a.tr("没有可撤销的合并操作", "Nothing to undo in merge")
		return
	}
	st := a.ideaMergeState()
	st.clearInlineEdit()
	st.needsModalFocus = true
	st.redoStack = append(st.redoStack, cloneMergeHunks(a.ideaMergeFile.Hunks))
	if len(st.redoStack) > 50 {
		st.redoStack = st.redoStack[1:]
	}
	last := a.ideaMergeUndo[len(a.ideaMergeUndo)-1]
	a.ideaMergeUndo = a.ideaMergeUndo[:len(a.ideaMergeUndo)-1]
	a.ideaMergeFile.Hunks = last
	a.statusMsg = a.tr("↩ 已撤销上一步合并操作", "↩ Undid last merge action")
}

func (a *App) ideaMergeRedoStep() {
	st := a.ideaMergeState()
	if a.ideaMergeFile == nil || len(st.redoStack) == 0 {
		a.statusMsg = a.tr("没有可重做的合并操作", "Nothing to redo in merge")
		return
	}
	st.clearInlineEdit()
	st.needsModalFocus = true
	a.ideaMergeUndo = append(a.ideaMergeUndo, cloneMergeHunks(a.ideaMergeFile.Hunks))
	if len(a.ideaMergeUndo) > 50 {
		a.ideaMergeUndo = a.ideaMergeUndo[1:]
	}
	next := st.redoStack[len(st.redoStack)-1]
	st.redoStack = st.redoStack[:len(st.redoStack)-1]
	a.ideaMergeFile.Hunks = next
	a.statusMsg = a.tr("↪ 已重做合并操作", "↪ Redid merge action")
}

func (a *App) ideaMergeResetAll() {
	if a.ideaMergeFile == nil || len(a.ideaMergeInitial) == 0 {
		return
	}
	st := a.ideaMergeState()
	st.clearInlineEdit()
	st.needsModalFocus = true
	a.pushIdeaMergeUndo()
	a.ideaMergeFile.Hunks = cloneMergeHunks(a.ideaMergeInitial)
	a.statusMsg = a.tr("↺ 已重置中间合并结果回初始 Base 状态", "↺ Reset merge result to Base")
}

// ideaMergeApplySide implements IntelliJ IDEA's sequential combine model:
// - First side accepted replaces Base cleanly.
// - Second side accepted APPENDS right after the first side (keeping both in chosen order!).
// - Ignoring a side dims it and converts the other side into a non-conflict change.
func (a *App) ideaMergeApplySide(hunkIdx int, side, op string) {
	if a.ideaMergeFile == nil || hunkIdx < 0 || hunkIdx >= len(a.ideaMergeFile.Hunks) {
		return
	}
	st := a.ideaMergeState()
	st.clearInlineEdit()
	st.needsModalFocus = true
	a.pushIdeaMergeUndo()
	h := &a.ideaMergeFile.Hunks[hunkIdx]
	if op == "ignore" {
		if side == "left" {
			h.LeftState = git.SideIgnored
		} else {
			h.RightState = git.SideIgnored
		}
		return
	}
	src := h.Left
	if side == "right" {
		src = h.Right
	}
	if len(h.AppliedOrder) == 0 {
		h.ResultLines = append([]string(nil), src...)
	} else {
		h.ResultLines = append(h.ResultLines, src...)
	}
	h.AppliedOrder = append(h.AppliedOrder, side)
	if side == "left" {
		h.LeftState = git.SideAccepted
	} else {
		h.RightState = git.SideAccepted
	}
}

// ideaResolveSimpleConflicts implements IDEA's Magic Wand button: auto-applies
// every non-conflicting single-side change while leaving true red conflicts untouched.
func (a *App) ideaResolveSimpleConflicts() {
	if a.ideaMergeFile == nil {
		return
	}
	count := 0
	for _, h := range a.ideaMergeFile.Hunks {
		if h.IsSimplePending() {
			count++
		}
	}
	if count == 0 {
		a.statusMsg = a.tr("当前没有可自动解决的简单单侧变更", "No simple non-conflicting changes to resolve")
		return
	}
	st := a.ideaMergeState()
	st.clearInlineEdit()
	st.needsModalFocus = true
	a.pushIdeaMergeUndo()
	for i := range a.ideaMergeFile.Hunks {
		h := &a.ideaMergeFile.Hunks[i]
		if !h.IsSimplePending() {
			continue
		}
		if h.LeftState == git.SidePending {
			if len(h.AppliedOrder) == 0 {
				h.ResultLines = append([]string(nil), h.Left...)
			} else {
				h.ResultLines = append(h.ResultLines, h.Left...)
			}
			h.LeftState = git.SideAccepted
			h.AppliedOrder = append(h.AppliedOrder, "left")
		} else if h.RightState == git.SidePending {
			if len(h.AppliedOrder) == 0 {
				h.ResultLines = append([]string(nil), h.Right...)
			} else {
				h.ResultLines = append(h.ResultLines, h.Right...)
			}
			h.RightState = git.SideAccepted
			h.AppliedOrder = append(h.AppliedOrder, "right")
		}
	}
	a.statusMsg = fmt.Sprintf(a.tr("✨ 魔棒已自动解决 %d 处无冲突变更，仅剩红色冲突待决策", "✨ Auto-resolved %d non-conflicting change(s)"), count)
}

func (a *App) ideaAcceptAll(side string) {
	if a.ideaMergeFile == nil {
		return
	}
	st := a.ideaMergeState()
	st.clearInlineEdit()
	st.needsModalFocus = true
	a.pushIdeaMergeUndo()
	for i := range a.ideaMergeFile.Hunks {
		h := &a.ideaMergeFile.Hunks[i]
		if h.LeftState != git.SidePending && h.RightState != git.SidePending {
			continue
		}
		if side == "left" {
			if h.LeftState != git.SideNone {
				h.ResultLines = append([]string(nil), h.Left...)
				h.LeftState = git.SideAccepted
				h.AppliedOrder = []string{"left"}
			}
			if h.RightState == git.SidePending {
				h.RightState = git.SideIgnored
			}
		} else {
			if h.RightState != git.SideNone {
				h.ResultLines = append([]string(nil), h.Right...)
				h.RightState = git.SideAccepted
				h.AppliedOrder = []string{"right"}
			}
			if h.LeftState == git.SidePending {
				h.LeftState = git.SideIgnored
			}
		}
	}
}

// conflictsDialogModal renders IntelliJ IDEA's multi-file Conflicts dialog.
func (a *App) conflictsDialogModal(c *ui.Context, p theme.Palette) {
	if !a.conflictsModalOpen {
		return
	}
	wincDialog(c, p, &a.conflictsModalOpen, 660, 0, true, func() {
		root := ui.Column(c.Key("cfd-root")).FillWidth()
		if len(a.gitStatus.Conflicts) > 0 {
			selIdx := 0
			for i, cf := range a.gitStatus.Conflicts {
				if cf.RelPath == a.cfSelectedRel {
					selIdx = i
					break
				}
			}
			if root.OverlayShortcut(0, ui.KeyDown) {
				selIdx = (selIdx + 1) % len(a.gitStatus.Conflicts)
				a.cfSelectedRel = a.gitStatus.Conflicts[selIdx].RelPath
			} else if root.OverlayShortcut(0, ui.KeyUp) {
				selIdx = (selIdx - 1 + len(a.gitStatus.Conflicts)) % len(a.gitStatus.Conflicts)
				a.cfSelectedRel = a.gitStatus.Conflicts[selIdx].RelPath
			} else if root.OverlayShortcut(0, ui.KeyEnter) {
				a.openIdeaMergeModal(a.gitStatus.Conflicts[selIdx].RelPath)
				return
			}
		}
		root.Children(func() {
			ui.Row(c).Height(42).Padding(0, 14).Gap(8).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				theme.DrawIcon(c, theme.IconAlert, 14, p.Error)
				ui.Text(c, a.tr("合并冲突 — Conflicts", "Merge Conflicts")).FontSize(13.5).Bold().TextColor(p.Text).Grow(1).SingleLine()
				ui.Textf(c, a.tr("%d 个冲突文件", "%d conflicted file(s)"), len(a.gitStatus.Conflicts)).FontSize(11).TextColor(p.TextMuted).Shrink(0).SingleLine()
				if wincIconBtn(c, p, "cfd-close", theme.IconClose, 22, false, false, a.tr("关闭", "Close")) {
					a.conflictsModalOpen = false
				}
			})

			ui.Row(c).Padding(14, 16).Gap(14).AlignItems(ui.Start).FillWidth().Children(func() {
				// Left: Conflicted files table
				ui.Column(c).Grow(1).MinWidth(0).Background(p.CardBg).Radius(theme.RadiusBar).
					BorderWidth(1).BorderColor(p.Border).Children(func() {
					if len(a.gitStatus.Conflicts) == 0 {
						ui.Text(c, a.tr("✓ 所有冲突文件均已解决！", "✓ All conflicts resolved!")).FontSize(12.5).Bold().TextColor(p.GitAdd).Padding(20)
						return
					}
					for _, f := range a.gitStatus.Conflicts {
						cf := f
						sel := a.cfSelectedRel == cf.RelPath
						row := ui.Row(c.Key("cfd:"+cf.RelPath)).Height(38).Padding(0, 10).Gap(8).AlignItems(ui.Center).Clip().Cursor(ui.CursorPointer)
						if sel {
							row.Background(p.Selected)
						} else if row.Hovered() {
							row.Background(p.Hover)
						}
						row.Children(func() {
							theme.DrawFileIcon(c, filepath.Base(cf.RelPath), p)
							ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
								ui.Text(c, filepath.Base(cf.RelPath)).FontSize(12).Bold().TextColor(p.Text).MinWidth(0).SingleLine().Ellipsis("…")
								ui.Text(c, filepath.ToSlash(filepath.Dir(cf.RelPath))).FontSize(10.5).TextColor(p.TextDim).MinWidth(0).SingleLine().Ellipsis("…")
							})
							ui.Text(c, a.tr("双方均已修改", "Both modified")).FontSize(10.5).Bold().TextColor(p.Error).Shrink(0).SingleLine()
						})
						if row.Clicked() {
							if sel {
								a.openIdeaMergeModal(cf.RelPath)
								return
							}
							a.cfSelectedRel = cf.RelPath
						}
					}
				})

				// Right: IDEA 3-button action stack
				ui.Column(c).Width(156).Shrink(0).Gap(8).Children(func() {
					selRel := a.cfSelectedRel
					if selRel == "" && len(a.gitStatus.Conflicts) > 0 {
						selRel = a.gitStatus.Conflicts[0].RelPath
					}
					if wincPillBtn(c, p, "cfd-ours", a.tr("采用己方 (Yours)", "Accept Yours"), false) && selRel != "" {
						rel := selRel
						a.runGitOp(a.tr("采用己方 ", "Accept Yours ")+filepath.Base(rel), func(ctx context.Context) error {
							return a.gitRepo.ResolveSideQuickly(ctx, rel, "ours")
						})
					}
					if wincPillBtn(c, p, "cfd-theirs", a.tr("采用对方 (Theirs)", "Accept Theirs"), false) && selRel != "" {
						rel := selRel
						a.runGitOp(a.tr("采用对方 ", "Accept Theirs ")+filepath.Base(rel), func(ctx context.Context) error {
							return a.gitRepo.ResolveSideQuickly(ctx, rel, "theirs")
						})
					}
					if wincPillBtn(c, p, "cfd-merge", a.tr("合并... (Merge)", "Merge..."), true) && selRel != "" {
						a.openIdeaMergeModal(selRel)
					}
					ui.Text(c, a.tr("点击文件后点「合并...」打开 IDEA 三栏合并窗口。", "Select a file and click Merge... to open the 3-way merge window.")).FontSize(10.5).TextColor(p.TextDim)
				})
			})

			ui.Row(c).Height(40).Padding(0, 14).Justify(ui.End).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
				if wincPillBtn(c, p, "cfd-done", a.tr("关闭", "Close"), false) {
					a.conflictsModalOpen = false
				}
			})
		})
	})
}

type mergeCtxSegment struct {
	head     []string // shown before fold bar
	folded   []string // hidden lines (non-empty when collapsed)
	tail     []string // shown after fold bar
	gapID    int
	headBase int // 1-based starting line offset within this ctx slice
	tailBase int
}

const (
	mergeCtxKeep      = 3
	mergeFoldMinLines = 8 // only collapse when at least 8 unchanged lines can be folded
)

func planMergeCtxSegment(lines []string, gapID int, collapse bool, expanded bool, hasBefore, hasAfter bool) mergeCtxSegment {
	if !collapse || expanded || len(lines) < mergeFoldMinLines {
		return mergeCtxSegment{head: lines, gapID: gapID}
	}
	keepHead := mergeCtxKeep
	keepTail := mergeCtxKeep
	if !hasBefore {
		keepHead = 0
	}
	if !hasAfter {
		keepTail = 0
	}
	if keepHead+keepTail+2 >= len(lines) {
		return mergeCtxSegment{head: lines, gapID: gapID}
	}
	return mergeCtxSegment{
		head:     lines[:keepHead],
		folded:   lines[keepHead : len(lines)-keepTail],
		tail:     lines[len(lines)-keepTail:],
		gapID:    gapID,
		headBase: 0,
		tailBase: len(lines) - keepTail,
	}
}

type mergeBandPlan struct {
	hunkIdx int
	l0, l1  float32
	m0, m1  float32
	r0, r1  float32
}

type mergeLayoutPlan struct {
	ctxBefore []mergeCtxSegment
	ctxAfter  mergeCtxSegment
	bands     []mergeBandPlan
	totalH    float32
	lMinW     float32
	mMinW     float32
	rMinW     float32
}

func estimateCodeWidth(lines []string, charW float32) float32 {
	maxCols := 0
	for _, s := range lines {
		cols := 0
		for _, r := range s {
			if r == '\t' {
				cols += 4
			} else if utf8.RuneLen(r) > 1 {
				cols += 2
			} else {
				cols++
			}
		}
		if cols > maxCols {
			maxCols = cols
		}
	}
	w := float32(maxCols)*charW + 32
	if w < 320 {
		w = 320
	}
	return w
}

func buildMergeLayoutPlan(mf *git.MergeFile, st *ideaMergeUIState, lh, charW float32) mergeLayoutPlan {
	plan := mergeLayoutPlan{
		ctxBefore: make([]mergeCtxSegment, len(mf.Hunks)),
		bands:     make([]mergeBandPlan, 0, len(mf.Hunks)),
		lMinW:     320,
		mMinW:     340,
		rMinW:     320,
	}
	updateMax := func(dst *float32, lines []string) {
		if w := estimateCodeWidth(lines, charW); w > *dst {
			*dst = w
		}
	}

	var lY, mY, rY float32
	for hi, h := range mf.Hunks {
		seg := planMergeCtxSegment(h.CtxBefore, hi, st.collapseUnchanged, st.expandedGaps[hi], hi > 0, true)
		plan.ctxBefore[hi] = seg
		ctxRows := len(seg.head) + len(seg.tail)
		if len(seg.folded) > 0 {
			ctxRows++
		}
		ctxH := float32(ctxRows) * lh
		lY += ctxH
		mY += ctxH
		rY += ctxH
		updateMax(&plan.lMinW, seg.head)
		updateMax(&plan.lMinW, seg.tail)
		updateMax(&plan.mMinW, seg.head)
		updateMax(&plan.mMinW, seg.tail)
		updateMax(&plan.rMinW, seg.head)
		updateMax(&plan.rMinW, seg.tail)

		l0, m0, r0 := lY, mY, rY
		if len(h.Left) > 0 {
			lY += float32(len(h.Left)) * lh
			updateMax(&plan.lMinW, h.Left)
		} else {
			lY += 4
		}
		if len(h.ResultLines) > 0 {
			mY += float32(len(h.ResultLines)) * lh
			updateMax(&plan.mMinW, h.ResultLines)
		} else {
			mY += lh
		}
		if len(h.Right) > 0 {
			rY += float32(len(h.Right)) * lh
			updateMax(&plan.rMinW, h.Right)
		} else {
			rY += 4
		}
		plan.bands = append(plan.bands, mergeBandPlan{hunkIdx: hi, l0: l0, l1: lY, m0: m0, m1: mY, r0: r0, r1: rY})
	}
	afterGapID := len(mf.Hunks)
	afterSeg := planMergeCtxSegment(mf.CtxAfter, afterGapID, st.collapseUnchanged, st.expandedGaps[afterGapID], len(mf.Hunks) > 0, false)
	plan.ctxAfter = afterSeg
	afterRows := len(afterSeg.head) + len(afterSeg.tail)
	if len(afterSeg.folded) > 0 {
		afterRows++
	}
	afterH := float32(afterRows) * lh
	lY += afterH
	mY += afterH
	rY += afterH
	updateMax(&plan.lMinW, afterSeg.head)
	updateMax(&plan.lMinW, afterSeg.tail)
	updateMax(&plan.mMinW, afterSeg.head)
	updateMax(&plan.mMinW, afterSeg.tail)
	updateMax(&plan.rMinW, afterSeg.head)
	updateMax(&plan.rMinW, afterSeg.tail)

	plan.totalH = max(lY, max(mY, rY)) + 36
	return plan
}

// ideaMergeModal renders IntelliJ IDEA's iconic 3-Way Merge Revisions modal:
// Local (Yours) | GPU Left Bezier Ribbon (» ×) | Result (Syntax-highlighted + Click-to-Edit) | GPU Right Bezier Ribbon (× «) | Remote (Theirs)
func (a *App) ideaMergeModal(c *ui.Context, p theme.Palette) {
	if !a.ideaMergeOpen {
		return
	}
	st := a.ideaMergeState()

	mf := a.ideaMergeFile
	font := a.diffCodeFont()
	charW := font.Size * 0.62
	if charW < 6.5 {
		charW = 7.4
	}

	var (
		conflictsCnt int
		simpleCnt    int
		navHunks     []int // conflict hunks first; falls back to all hunks if 0 conflicts
		plan         mergeLayoutPlan
		focusedHunk  = -1
	)
	recomputeMergeView := func() {
		mf = a.ideaMergeFile
		conflictsCnt, simpleCnt = 0, 0
		navHunks = navHunks[:0]
		focusedHunk = -1
		plan = mergeLayoutPlan{}
		if mf == nil {
			st.clearInlineEdit()
			return
		}
		if st.editHunk >= 0 {
			if st.editHunk >= len(mf.Hunks) || st.editLine < 0 || st.editLine >= len(mf.Hunks[st.editHunk].ResultLines) {
				st.clearInlineEdit()
			}
		}
		for hi, h := range mf.Hunks {
			if h.IsConflict() {
				conflictsCnt++
				navHunks = append(navHunks, hi)
			} else if h.IsSimplePending() {
				simpleCnt++
			}
		}
		if len(navHunks) == 0 {
			for hi := range mf.Hunks {
				navHunks = append(navHunks, hi)
			}
		}
		plan = buildMergeLayoutPlan(mf, st, theme.MergeLineHeight, charW)
		if len(navHunks) > 0 {
			if a.ideaMergeFocusIdx < 0 || a.ideaMergeFocusIdx >= len(navHunks) {
				a.ideaMergeFocusIdx = 0
			}
			focusedHunk = navHunks[a.ideaMergeFocusIdx]
		}
	}
	recomputeMergeView()

	scrollToHunk := func(hunkIdx int, smooth bool) {
		for _, b := range plan.bands {
			if b.hunkIdx == hunkIdx {
				targetY := b.m0 - 96
				if targetY < 0 {
					targetY = 0
				}
				if smooth {
					st.vScroll.ScrollTo(0, targetY, ui.Smooth)
				} else {
					st.vScroll.ScrollTo(0, targetY, ui.Animation{})
				}
				return
			}
		}
	}

	if mf != nil && st.needsAutoScroll && len(navHunks) > 0 {
		st.needsAutoScroll = false
		a.ideaMergeFocusIdx = 0
		focusedHunk = navHunks[0]
		scrollToHunk(navHunks[0], false)
	}

	applyResolved := func() {
		if mf == nil {
			return
		}
		if conflictsCnt > 0 {
			a.statusMsg = fmt.Sprintf(a.tr("还有 %d 处红色冲突未处理，请先采纳或忽略", "%d conflict(s) still unresolved"), conflictsCnt)
			if len(navHunks) > 0 {
				a.ideaMergeFocusIdx = 0
				scrollToHunk(navHunks[0], true)
			}
			return
		}
		rel := mf.RelPath
		content := mf.RenderResult()
		a.ideaMergeOpen = false
		a.runGitOp(a.tr("标记已解决 ", "Resolve ")+filepath.Base(rel), func(ctx context.Context) error {
			return a.gitRepo.SaveResolved(ctx, rel, content)
		})
	}

	stepConflict := func(delta int) {
		if mf == nil || len(navHunks) == 0 {
			return
		}
		st.editHunk = -1
		st.editLine = -1
		st.editSaved = false
		st.needsModalFocus = true
		a.ideaMergeFocusIdx = (a.ideaMergeFocusIdx + delta + len(navHunks)) % len(navHunks)
		scrollToHunk(navHunks[a.ideaMergeFocusIdx], true)
	}

	// Register shortcuts INSIDE the Modal overlay (via OverlayShortcut + modalHandle.OnShortcut)
	// because mygo's .Modal() blocks window-level c.Shortcut() outside the modal subtree, and
	// macOS RoleEditMenu routes Cmd+Z / Shift+Cmd+Z / Cmd+C via the focused element's shortcut chain.
	didUndo, didRedo, didCopy := false, false, false
	doUndo := func() {
		if !didUndo {
			didUndo = true
			a.ideaMergeUndoStep()
		}
	}
	doRedo := func() {
		if !didRedo {
			didRedo = true
			a.ideaMergeRedoStep()
		}
	}
	doCopyFocused := func() {
		if didCopy || mf == nil || focusedHunk < 0 || focusedHunk >= len(mf.Hunks) {
			return
		}
		didCopy = true
		txt := strings.Join(mf.Hunks[focusedHunk].ResultLines, "\n")
		c.WriteClipboard(txt)
		a.notifyToast(a.tr("已复制合并块代码", "Copied Merge Block"), fmt.Sprintf(a.tr("%d 行", "%d line(s)"), len(mf.Hunks[focusedHunk].ResultLines)), "info")
	}

	vw, vh := a.viewportSize(c)
	dlgW := min(float32(1340), max(float32(760), vw-48))
	dlgH := min(float32(800), max(float32(480), vh-48))

	shadowAlpha := float32(0.44)
	tintAlpha := float32(0.88)
	if !p.Dark {
		shadowAlpha = 0.16
		tintAlpha = 0.90
	}

	ui.Overlay(c, func() {
		back := ui.Box(c.Key("im-backdrop")).Absolute().Left(0).Top(0).Right(0).Bottom(0).
			Center().Modal().Background(ui.RGBA(0, 0, 0, 0.36))
		if back.OverlayShortcut(0, ui.KeyEscape) {
			if st.editHunk >= 0 {
				// First Escape exits inline line edit cleanly without discarding merge progress.
				st.clearInlineEdit()
				st.needsModalFocus = true
			} else {
				a.ideaMergeOpen = false
				return
			}
		}
		if back.OverlayShortcut(ui.Cmd, ui.KeyS) || back.OverlayShortcut(ui.Cmd, ui.KeyEnter) {
			st.clearInlineEdit()
			applyResolved()
			if !a.ideaMergeOpen {
				return
			}
		}
		if st.editHunk < 0 {
			mutated := false
			if back.OverlayShortcut(ui.Cmd|ui.Shift, ui.KeyZ) || back.OverlayShortcut(ui.Cmd, ui.KeyY) {
				doRedo()
				mutated = true
			} else if back.OverlayShortcut(ui.Cmd, ui.KeyZ) {
				doUndo()
				mutated = true
			} else if back.OverlayShortcut(ui.Cmd, ui.KeyC) {
				doCopyFocused()
			}
			if back.OverlayShortcut(0, ui.KeyF7) || back.OverlayShortcut(ui.Alt, ui.KeyDown) || back.OverlayShortcut(ui.Cmd, ui.KeyDown) {
				stepConflict(1)
			} else if back.OverlayShortcut(ui.Shift, ui.KeyF7) || back.OverlayShortcut(ui.Alt, ui.KeyUp) || back.OverlayShortcut(ui.Cmd, ui.KeyUp) {
				stepConflict(-1)
			}
			if mf != nil && focusedHunk >= 0 && focusedHunk < len(mf.Hunks) {
				fh := &mf.Hunks[focusedHunk]
				if back.OverlayShortcut(ui.Alt, ui.KeyRight) || back.OverlayShortcut(ui.Ctrl, ui.KeyRight) {
					if fh.LeftState == git.SidePending {
						a.ideaMergeApplySide(focusedHunk, "left", "accept")
						mutated = true
					}
				} else if back.OverlayShortcut(ui.Alt, ui.KeyLeft) || back.OverlayShortcut(ui.Ctrl, ui.KeyLeft) {
					if fh.RightState == git.SidePending {
						a.ideaMergeApplySide(focusedHunk, "right", "accept")
						mutated = true
					}
				} else if back.OverlayShortcut(ui.Alt, ui.KeyBackspace) {
					if fh.LeftState == git.SidePending {
						a.ideaMergeApplySide(focusedHunk, "left", "ignore")
						mutated = true
					} else if fh.RightState == git.SidePending {
						a.ideaMergeApplySide(focusedHunk, "right", "ignore")
						mutated = true
					}
				}
			}
			if back.OverlayShortcut(ui.Cmd|ui.Alt, ui.KeyR) {
				a.ideaResolveSimpleConflicts()
				mutated = true
			}
			if mutated {
				recomputeMergeView()
			}
		}
		if back.Clicked() {
			a.ideaMergeOpen = false
			return
		}
		panel := ui.Column(c.Key("im-panel")).Bind(&st.modalHandle).Focusable().
			Width(dlgW).Height(dlgH).Padding(0).Radius(theme.RadiusIsland).
			Material(glass.Glass{Tint: p.PopupBg.Alpha(tintAlpha), Clarity: 0.35}).
			BorderWidth(1).BorderColor(p.PopupBorder).Clip().
			Shadow(0, 14, 38, 0, ui.RGBA(0, 0, 0, shadowAlpha)).
			Transition(theme.DialogTransition()).Background(p.CardBg)
		if st.needsModalFocus && st.editHunk < 0 {
			st.needsModalFocus = false
			st.modalHandle.Focus(c)
		}
		if st.editHunk < 0 {
			st.modalHandle.OnShortcut(c, ui.Cmd, ui.KeyZ, doUndo)
			st.modalHandle.OnShortcut(c, ui.Cmd|ui.Shift, ui.KeyZ, doRedo)
			st.modalHandle.OnShortcut(c, ui.Cmd, ui.KeyY, doRedo)
			st.modalHandle.OnShortcut(c, ui.Cmd, ui.KeyC, doCopyFocused)
		}
		panel.Children(func() {
			// 1. Titlebar
			ui.Row(c).Height(40).Padding(0, 14).Gap(8).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				theme.DrawIcon(c, theme.IconDiff, 14, p.Error)
				ui.Textf(c, "Merge Revisions · %s", a.ideaMergeRelPath).FontSize(13).Bold().TextColor(p.Text).
					MinWidth(0).SingleLine().Ellipsis("…").Tooltip(a.ideaMergeRelPath)
				badgeTxt := fmt.Sprintf(a.tr("%d 处冲突 · %d 处非冲突变更", "%d conflict(s) · %d non-conflicting"), conflictsCnt, simpleCnt)
				badgeCol := p.Error
				if conflictsCnt == 0 && simpleCnt == 0 {
					badgeTxt = a.tr("✓ 全部已处理", "✓ All resolved")
					badgeCol = p.GitAdd
				} else if conflictsCnt == 0 {
					badgeCol = p.Accent
				}
				ui.Row(c).Height(20).Padding(0, 8).Center().Radius(99).Shrink(0).
					Background(p.CardBg).BorderWidth(1).BorderColor(p.Border).Children(func() {
					ui.Text(c, badgeTxt).FontSize(11).Bold().TextColor(badgeCol).SingleLine()
				})
				ui.Box(c).Grow(1)
				if wincPillBtn(c, p, "im-list-btn", a.tr("冲突文件列表...", "Conflicts..."), false) {
					a.ideaMergeOpen = false
					a.openConflictsDialog()
				}
				if wincIconBtn(c, p, "im-close", theme.IconClose, 22, false, false, a.tr("关闭 (Esc)", "Close (Esc)")) {
					a.ideaMergeOpen = false
				}
			})

			// 2. IDEA Top Merge Toolbar (Magic Wand, conflict jump ↑/↓, collapse, Undo/Redo/Reset)
			ui.Row(c).Height(36).Padding(0, 12).Gap(6).AlignItems(ui.Center).Background(p.CardBg).
				BorderWidth(0, 0, 1, 0).BorderColor(p.Border).Children(func() {
				if wincPillBtn(c, p, "im-wand", a.tr("✨ 自动解决简单变更", "✨ Resolve Simple"), simpleCnt > 0) {
					a.ideaResolveSimpleConflicts()
				}
				wincSep(c, p)
				if mf != nil && len(navHunks) > 0 {
					navLabel := fmt.Sprintf(a.tr("冲突 %d/%d", "Conflict %d/%d"), a.ideaMergeFocusIdx+1, len(navHunks))
					if conflictsCnt == 0 {
						navLabel = fmt.Sprintf(a.tr("变更 %d/%d", "Change %d/%d"), a.ideaMergeFocusIdx+1, len(navHunks))
					}
					if wincIconBtn(c, p, "im-prev", theme.IconPush, 22, false, len(navHunks) == 0, a.tr("上一处冲突/变更 (⇧F7 / ⌥↑)", "Previous Conflict/Change (⇧F7 / ⌥↑)")) {
						stepConflict(-1)
					}
					ui.Text(c, navLabel).FontSize(11).Bold().TextColor(p.TextMuted).FontFeatures("tnum").SingleLine()
					if wincIconBtn(c, p, "im-next", theme.IconPull, 22, false, len(navHunks) == 0, a.tr("下一处冲突/变更 (F7 / ⌥↓)", "Next Conflict/Change (F7 / ⌥↓)")) {
						stepConflict(1)
					}
					wincSep(c, p)
				}
				foldLbl := a.tr("折叠未变更", "Collapse Unchanged")
				if wincPillBtn(c, p, "im-fold-ctx", foldLbl, st.collapseUnchanged) {
					st.collapseUnchanged = !st.collapseUnchanged
					st.expandedGaps = map[int]bool{}
					if mf != nil && len(navHunks) > 0 {
						st.needsAutoScroll = true
					}
				}
				wincSep(c, p)
				if wincPillBtn(c, p, "im-all-l", a.tr("全部采用左侧", "Accept All Left"), false) {
					a.ideaAcceptAll("left")
				}
				if wincPillBtn(c, p, "im-all-r", a.tr("全部采用右侧", "Accept All Right"), false) {
					a.ideaAcceptAll("right")
				}
				wincSep(c, p)
				undoLbl := a.tr("↩ 撤销", "↩ Undo")
				if len(a.ideaMergeUndo) > 0 {
					undoLbl = fmt.Sprintf(a.tr("↩ 撤销 (%d)", "↩ Undo (%d)"), len(a.ideaMergeUndo))
				}
				if wincPillBtn(c, p, "im-undo-top", undoLbl, false) {
					a.ideaMergeUndoStep()
				}
				redoLbl := a.tr("↪ 重做", "↪ Redo")
				if len(st.redoStack) > 0 {
					redoLbl = fmt.Sprintf(a.tr("↪ 重做 (%d)", "↪ Redo (%d)"), len(st.redoStack))
				}
				if wincPillBtn(c, p, "im-redo-top", redoLbl, false) {
					a.ideaMergeRedoStep()
				}
				if wincPillBtn(c, p, "im-reset-top", a.tr("↺ 重置", "↺ Reset"), false) {
					a.ideaMergeResetAll()
				}
				ui.Box(c).Grow(1)
				ui.Row(c).Gap(8).AlignItems(ui.Center).Shrink(0).Children(func() {
					ui.Text(c, a.tr("■ 冲突", "■ Conflict")).FontSize(10.5).Bold().TextColor(p.Error).SingleLine()
					ui.Text(c, a.tr("■ 修改", "■ Modified")).FontSize(10.5).Bold().TextColor(p.Accent).SingleLine()
					ui.Text(c, a.tr("■ 新增", "■ Added")).FontSize(10.5).Bold().TextColor(p.GitAdd).SingleLine()
				})
			})

			if a.ideaMergeErr != "" {
				ui.Column(c).Grow(1).Center().Children(func() {
					ui.Text(c, "⚠ "+a.ideaMergeErr).FontSize(13).TextColor(p.Error)
				})
				return
			}
			if mf == nil {
				ui.Column(c).Grow(1).Center().Gap(8).Children(func() {
					wincSpinner(c, 18, p.Accent)
					ui.Text(c, a.tr("正在加载 Base / Local / Remote 三方版本...", "Loading Base / Local / Remote revisions...")).FontSize(12.5).TextColor(p.TextMuted)
				})
				return
			}

			// 3. Strictly Single-Line 3-Column Headers (zero wrapping on long branch names!)
			leftTitle := fmt.Sprintf(a.tr("你的版本 · Local (%s)", "Your Version · Local (%s)"), mf.OursLabel)
			midTitle := fmt.Sprintf(a.tr("合并结果 · Result (%s)", "Merge Result (%s)"), filepath.Base(mf.RelPath))
			rightTitle := fmt.Sprintf(a.tr("对方版本 · Remote (%s)", "Remote Version (%s)"), mf.TheirsLabel)
			ui.Row(c).Height(30).Shrink(0).Background(p.GroupBg).BorderWidth(0, 0, 1, 0).BorderColor(p.Border).AlignItems(ui.Center).Children(func() {
				ui.Row(c).Grow(1).MinWidth(0).Padding(0, 10).AlignItems(ui.Center).Clip().Tooltip(leftTitle).Children(func() {
					ui.Text(c, leftTitle).FontSize(11.5).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				})
				ui.Row(c).Width(46).Height(30).Shrink(0).Center().BorderWidth(0, 1, 0, 1).BorderColor(p.Border).Children(func() {
					ui.Text(c, "» ×").FontSize(10.5).TextColor(p.TextMuted).SingleLine()
				})
				ui.Row(c).Grow(1.15).MinWidth(0).Padding(0, 10).Gap(6).AlignItems(ui.Center).Clip().Tooltip(midTitle).Children(func() {
					ui.Text(c, midTitle).FontSize(11.5).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
					ui.Text(c, a.tr("点击结果行可编辑", "Click result line to edit")).FontSize(10).TextColor(p.TextDim).Shrink(0).SingleLine()
				})
				ui.Row(c).Width(46).Height(30).Shrink(0).Center().BorderWidth(0, 1, 0, 1).BorderColor(p.Border).Children(func() {
					ui.Text(c, "× «").FontSize(10.5).TextColor(p.TextMuted).SingleLine()
				})
				ui.Row(c).Grow(1).MinWidth(0).Padding(0, 10).AlignItems(ui.Center).Clip().Tooltip(rightTitle).Children(func() {
					ui.Text(c, rightTitle).FontSize(11.5).Bold().TextColor(p.Text).Grow(1).MinWidth(0).SingleLine().Ellipsis("…")
				})
				// Spacer matching 10px overview bar
				ui.Box(c).Width(10).Shrink(0)
			})

			// 4. Synchronized 3-Pane Body + Right-Edge Overview Bar
			a.renderIdeaMergeBody(c, p, mf, st, plan, font, focusedHunk)

			// 5. Footer Bar (status + keyboard shortcut cheatsheet + Apply button)
			ui.Row(c).Height(44).Shrink(0).Padding(0, 14).Gap(10).AlignItems(ui.Center).Background(p.GroupBg).
				BorderWidth(1, 0, 0, 0).BorderColor(p.Border).Children(func() {
				ui.Column(c).Grow(1).MinWidth(0).Gap(1).Children(func() {
					if conflictsCnt > 0 {
						ui.Textf(c, a.tr("● 剩余 %d 处红色冲突（点 » / « 可先后追加保留两侧，或点 × 忽略）", "● %d conflict(s) remaining (click » / « sequentially to keep both, or × to ignore)"), conflictsCnt).
							FontSize(11).Bold().TextColor(p.Error).SingleLine().Ellipsis("…")
					} else {
						ui.Text(c, a.tr("✓ 0 处冲突，按 ⌘↵ / ⌘S 或点击右侧「应用」写入并标记已解决", "✓ 0 conflicts — press ⌘↵ / ⌘S or click Apply to save & resolve")).
							FontSize(11).Bold().TextColor(p.GitAdd).SingleLine().Ellipsis("…")
					}
					ui.Text(c, fmt.Sprintf(a.tr("%s 撤销 · %s 重做 · F7/⇧F7 切换冲突 · ⌥→/⌥← 采纳左/右 · %s 复制当前块 · ⇧↵ 插入新行", "%s Undo · %s Redo · F7/⇧F7 Next/Prev · ⌥→/⌥← Accept L/R · %s Copy block · ⇧↵ New line"),
						keymap.DisplayStroke("⌘Z"), keymap.DisplayStroke("⇧⌘Z"), keymap.DisplayStroke("⌘C"))).
						FontSize(9.5).TextColor(p.TextDim).SingleLine().Ellipsis("…")
				})
				if wincPillBtn(c, p, "im-cancel", a.tr("取消", "Cancel"), false) {
					a.ideaMergeOpen = false
				}
				if wincPillBtn(c, p, "im-apply", fmt.Sprintf(a.tr("应用并标记已解决 (%s)", "Apply & Resolve (%s)"), keymap.DisplayStroke("⌘↵")), conflictsCnt == 0) {
					applyResolved()
				}
			})
		})
	})
}

func buildMergePaneSource(mf *git.MergeFile, side string) string {
	if mf == nil {
		return ""
	}
	var b strings.Builder
	first := true
	writeLines := func(lines []string) {
		for _, s := range lines {
			if !first {
				b.WriteByte('\n')
			}
			first = false
			b.WriteString(s)
		}
	}
	for _, h := range mf.Hunks {
		writeLines(h.CtxBefore)
		switch side {
		case "left":
			writeLines(h.Left)
		case "right":
			writeLines(h.Right)
		default:
			writeLines(h.ResultLines)
		}
	}
	writeLines(mf.CtxAfter)
	return b.String()
}

func (a *App) renderIdeaMergeBody(
	c *ui.Context,
	p theme.Palette,
	mf *git.MergeFile,
	st *ideaMergeUIState,
	plan mergeLayoutPlan,
	font ui.Font,
	focusedHunk int,
) {
	const lh = theme.MergeLineHeight
	langName, tok := tokenizerForPath(mf.RelPath)
	if st.tokMF != mf || st.tokRelPath != mf.RelPath {
		st.tokMF = mf
		st.tokRelPath = mf.RelPath
		st.leftTokens = tokenizeSourceLinesCached(mf.RelPath, buildMergePaneSource(mf, "left"))
		st.rightTokens = tokenizeSourceLinesCached(mf.RelPath, buildMergePaneSource(mf, "right"))
	}
	leftTokens := st.leftTokens
	rightTokens := st.rightTokens
	midTokens := tokenizeSourceLinesCached(mf.RelPath, buildMergePaneSource(mf, "mid"))

	tokensAt := func(paneToks [][]editor.Token, idx int) []editor.Token {
		if idx >= 0 && idx < len(paneToks) {
			return paneToks[idx]
		}
		return nil
	}

	renderFoldBar := func(key string, seg mergeCtxSegment, minW float32) {
		bar := ui.Row(c.Key(key)).Height(lh).MinWidth(minW).FillWidth().Padding(0, 10).Gap(6).
			AlignItems(ui.Center).Background(p.GroupBg).
			BorderWidth(1, 0, 1, 0).BorderColor(p.Border).Cursor(ui.CursorPointer).Clip()
		if bar.Hovered() {
			bar.Background(p.Hover)
		}
		bar.Children(func() {
			ui.Textf(c, a.tr("↕ 展开 %d 行未变更代码", "↕ Expand %d unchanged lines"), len(seg.folded)).
				FontSize(10.5).TextColor(p.TextMuted).SingleLine()
		})
		if bar.Clicked() {
			st.expandedGaps[seg.gapID] = true
		}
	}

	renderFoldGutter := func(key string) {
		ui.Row(c.Key(key)).Height(lh).FillWidth().Center().Background(p.GroupBg).
			BorderWidth(1, 0, 1, 0).BorderColor(p.Border).Children(func() {
			ui.Text(c, "⋯").FontSize(10).TextColor(p.TextDim).SingleLine()
		})
	}

	renderGutterNum := func(key string, ln int, bg ui.Color, active bool) {
		row := ui.Row(c.Key(key)).Height(lh).FillWidth().Padding(0, 6).Justify(ui.End).AlignItems(ui.Center).Clip()
		if bg != ui.Transparent {
			row.Background(bg)
		}
		row.Children(func() {
			if ln > 0 {
				col := p.Gutter
				if active {
					col = p.GutterCur
				}
				ui.Textf(c, "%d", ln).FontSize(10.5).TextColor(col).FontFeatures("tnum").SingleLine()
			}
		})
	}

	renderCodeLine := func(key string, text string, lineToks []editor.Token, spans []git.WordSpan, bg, wordBg ui.Color, minW float32, dimmed bool) {
		row := ui.Row(c.Key(key)).Height(lh).MinWidth(minW).FillWidth().Padding(0, 8).AlignItems(ui.Center).Clip().Tooltip(text)
		if bg != ui.Transparent {
			row.Background(bg)
		}
		row.Children(func() {
			if dimmed {
				ui.Text(c, strings.ReplaceAll(text, "\t", "    ")).Font(font.Family).FontSize(font.Size).TextColor(p.TextDim).SingleLine()
				return
			}
			if len(lineToks) > 0 {
				renderSyntaxDiffLineTokens(c, p, lineToks, text, spans, wordBg, font)
				return
			}
			renderSyntaxDiffLineNamed(c, p, langName, tok, text, spans, wordBg, font)
		})
	}

	renderCtxGutter := func(prefix string, seg mergeCtxSegment, startLn int) int {
		ln := startLn
		for i := range seg.head {
			renderGutterNum(fmt.Sprintf("%s-h-%d", prefix, i), ln, ui.Transparent, false)
			ln++
		}
		if len(seg.folded) > 0 {
			renderFoldGutter(prefix + "-fg")
			ln += len(seg.folded)
		}
		for i := range seg.tail {
			renderGutterNum(fmt.Sprintf("%s-t-%d", prefix, i), ln, ui.Transparent, false)
			ln++
		}
		return ln
	}

	renderCtxCode := func(prefix string, seg mergeCtxSegment, minW float32, paneToks [][]editor.Token, startIdx int) int {
		idx := startIdx
		for i, s := range seg.head {
			renderCodeLine(fmt.Sprintf("%s-hc-%d", prefix, i), s, tokensAt(paneToks, idx), nil, ui.Transparent, ui.Transparent, minW, false)
			idx++
		}
		if len(seg.folded) > 0 {
			renderFoldBar(prefix+"-fc", seg, minW)
			idx += len(seg.folded)
		}
		for i, s := range seg.tail {
			renderCodeLine(fmt.Sprintf("%s-tc-%d", prefix, i), s, tokensAt(paneToks, idx), nil, ui.Transparent, ui.Transparent, minW, false)
			idx++
		}
		return idx
	}

	ui.Row(c).Grow(1).FillWidth().MinHeight(0).Children(func() {
		ui.Scroll(c.Key("im-vscroll")).TrackScroll(&st.vScroll).Grow(1).MinWidth(0).FillHeight().Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Start).Children(func() {
				// 1. LEFT PANE (Local / Yours): Horizontal-scroll Code + Right-pinned Gutter
				ui.Row(c).Grow(1).MinWidth(0).AlignItems(ui.Start).Children(func() {
					ui.ScrollHorizontal(c.Key("im-hx-l")).TrackScroll(&st.hScrollL).Grow(1).MinWidth(0).Children(func() {
						ui.Column(c).MinWidth(plan.lMinW).Children(func() {
							lIdx := 0
							for hi, h := range mf.Hunks {
								lIdx = renderCtxCode(fmt.Sprintf("mlc-%d", hi), plan.ctxBefore[hi], plan.lMinW, leftTokens, lIdx)
								bg, wbg := mergeSideColors(h, "left", p)
								if len(h.Left) == 0 {
									ui.Box(c).Height(4).MinWidth(plan.lMinW).FillWidth().Background(p.DiffAddEdge.Alpha(0.55))
								} else {
									for li, s := range h.Left {
										var spans []git.WordSpan
										if li < len(h.LeftSpans) {
											spans = h.LeftSpans[li]
										}
										renderCodeLine(fmt.Sprintf("ml-%d-%d", hi, li), s, tokensAt(leftTokens, lIdx), spans, bg, wbg, plan.lMinW, h.LeftState == git.SideIgnored)
										lIdx++
									}
								}
							}
							renderCtxCode("mla", plan.ctxAfter, plan.lMinW, leftTokens, lIdx)
						})
					})
					ui.Column(c).Width(46).Shrink(0).BorderWidth(0, 0, 0, 1).BorderColor(p.Border.Alpha(0.5)).Children(func() {
						ln := 1
						for hi, h := range mf.Hunks {
							ln = renderCtxGutter(fmt.Sprintf("mlg-%d", hi), plan.ctxBefore[hi], ln)
							bg, _ := mergeSideColors(h, "left", p)
							if len(h.Left) == 0 {
								ui.Box(c).Height(4).FillWidth().Background(p.DiffAddEdge.Alpha(0.55))
							} else {
								for li := range h.Left {
									renderGutterNum(fmt.Sprintf("mlgn-%d-%d", hi, li), ln, bg, h.LeftState == git.SidePending)
									ln++
								}
							}
						}
						renderCtxGutter("mlga", plan.ctxAfter, ln)
					})
				})

				// 2. LEFT GPU BEZIER RIBBON (46px) + » / × buttons
				type ribbonDrawSpec struct {
					a0, a1, b0, b1 float32
					fill, edge     ui.Color
					pending        bool
				}
				leftRibbons := make([]ribbonDrawSpec, 0, len(plan.bands))
				for _, b := range plan.bands {
					if b.hunkIdx < 0 || b.hunkIdx >= len(mf.Hunks) {
						continue
					}
					h := mf.Hunks[b.hunkIdx]
					if h.LeftState == git.SideNone {
						continue
					}
					fill, edge := mergeRibbonColors(h, "left", p)
					leftRibbons = append(leftRibbons, ribbonDrawSpec{
						a0: b.l0, a1: b.l1, b0: b.m0, b1: b.m1,
						fill: fill, edge: edge, pending: h.LeftState == git.SidePending,
					})
				}
				visY0 := max(float32(0), st.vScroll.Y-160)
				visY1 := st.vScroll.Y + 1200
				ui.Box(c).Width(46).Height(plan.totalH).Shrink(0).Background(p.CardBg).
					BorderWidth(0, 1, 0, 1).BorderColor(p.Border).Children(func() {
					canvas := ui.Box(c).Fill()
					canvas.Draw(func(pt *ui.Painter, r ui.Rect) {
						for _, rb := range leftRibbons {
							if max(rb.a1, rb.b1)+4 < visY0 || min(rb.a0, rb.b0) > visY1 {
								continue
							}
							drawBezierBand(pt, r, rb.a0, rb.a1, rb.b0, rb.b1, rb.fill, rb.edge, rb.pending)
						}
					})
					for _, b := range plan.bands {
						if b.hunkIdx < 0 || b.hunkIdx >= len(mf.Hunks) {
							continue
						}
						h := mf.Hunks[b.hunkIdx]
						if h.LeftState != git.SidePending {
							continue
						}
						idx := b.hunkIdx
						cy := (b.l0+b.l1+b.m0+b.m1)/4 - 9
						if cy < 2 {
							cy = 2
						}
						ui.Row(c.Key(fmt.Sprintf("mlact-%d", idx))).Absolute().Left(4).Top(cy).Gap(2).Children(func() {
							if mergeMicroBtn(c, p, fmt.Sprintf("mla-%d", idx), "»", p.Accent, a.tr("采用左侧改动", "Accept Left")) {
								a.ideaMergeApplySide(idx, "left", "accept")
							}
							if mergeMicroBtn(c, p, fmt.Sprintf("mlr-%d", idx), "×", p.Error, a.tr("忽略左侧改动", "Ignore Left")) {
								a.ideaMergeApplySide(idx, "left", "ignore")
							}
						})
					}
				})

				// 3. CENTER RESULT PANE (Left-pinned Gutter + Horizontal-scroll Syntax-highlighted / Click-to-Edit Code)
				ui.Row(c).Grow(1.15).MinWidth(0).AlignItems(ui.Start).Children(func() {
					ui.Column(c).Width(46).Shrink(0).BorderWidth(0, 1, 0, 0).BorderColor(p.Border.Alpha(0.5)).Children(func() {
						ln := 1
						for hi := range mf.Hunks {
							h := &mf.Hunks[hi]
							ln = renderCtxGutter(fmt.Sprintf("mmg-%d", hi), plan.ctxBefore[hi], ln)
							bg := mergeCenterBg(*h, p)
							if len(h.ResultLines) == 0 {
								renderGutterNum(fmt.Sprintf("mmge-%d", hi), 0, bg, false)
							} else {
								for mi := range h.ResultLines {
									renderGutterNum(fmt.Sprintf("mmgn-%d-%d", hi, mi), ln, bg, h.IsConflict() || h.IsSimplePending())
									ln++
								}
							}
						}
						renderCtxGutter("mmga", plan.ctxAfter, ln)
					})
					ui.ScrollHorizontal(c.Key("im-hx-m")).TrackScroll(&st.hScrollM).Grow(1).MinWidth(0).Children(func() {
						ui.Column(c).MinWidth(plan.mMinW).Children(func() {
							mIdx := 0
							for hi := range mf.Hunks {
								h := &mf.Hunks[hi]
								mIdx = renderCtxCode(fmt.Sprintf("mmc-%d", hi), plan.ctxBefore[hi], plan.mMinW, midTokens, mIdx)
								bg := mergeCenterBg(*h, p)
								isFocused := hi == focusedHunk
								focusCol := ui.Transparent
								if isFocused {
									focusCol = p.Accent
									if h.IsConflict() {
										focusCol = p.Error
									}
								}
								if len(h.ResultLines) == 0 {
									hint := mergeEmptyResultHint(a, *h)
									emptyRow := ui.Row(c.Key(fmt.Sprintf("mmempty-%d", hi))).Height(lh).MinWidth(plan.mMinW).FillWidth().
										Padding(0, 10).Gap(8).AlignItems(ui.Center).Clip().Cursor(ui.CursorPointer).
										BorderWidth(1, 0, 1, 0).BorderColor(p.Border)
									if bg != ui.Transparent {
										emptyRow.Background(bg)
									}
									if isFocused {
										emptyRow.BorderWidth(1, 0, 1, 2).BorderColor(focusCol)
									}
									emptyRow.Children(func() {
										ui.Text(c, hint).FontSize(11).TextColor(p.TextMuted).SingleLine()
									})
									if emptyRow.Clicked() {
										a.pushIdeaMergeUndo()
										h.ResultLines = []string{""}
										st.startInlineEdit(mf, hi, 0, true)
									}
								} else {
									// Defer structural mutations of h.ResultLines (insert/delete line) until
									// AFTER iterating the slice so we never index out of bounds mid-loop.
									pendingInsertAfter := -1
									pendingDeleteAt := -1
									pendingMoveToLine := -1
									pendingStartEditLine := -1
									pendingExitEdit := false

									for mi := range h.ResultLines {
										hunkI, lineI := hi, mi
										lineText := h.ResultLines[lineI]
										lineToks := tokensAt(midTokens, mIdx)
										mIdx++
										editing := st.editHunk == hunkI && st.editLine == lineI
										row := ui.Row(c.Key(fmt.Sprintf("mm-%d-%d", hunkI, lineI))).
											Height(lh).MinWidth(plan.mMinW).FillWidth().Padding(0, 8).AlignItems(ui.Center).Clip()
										if bg != ui.Transparent {
											row.Background(bg)
										}
										if isFocused {
											row.BorderWidth(0, 0, 0, 2).BorderColor(focusCol)
										}
										if editing {
											row.Background(p.CurrentLine)
											row.Children(func() {
												prev := h.ResultLines[lineI]
												if st.editBufHunk != hunkI || st.editBufLine != lineI {
													st.editBuf = prev
													st.editBufHunk = hunkI
													st.editBufLine = lineI
												}
												inp := ui.TextInput(c.Key(fmt.Sprintf("mminp-%d-%d", hunkI, lineI)), &st.editBuf).
													Grow(1).MinWidth(0).AutoFocus().
													Font(font.Family).FontSize(font.Size).
													Background(ui.Transparent).BorderWidth(0).
													Label(a.tr("编辑合并结果", "Edit merge result"))
												if st.editBuf != prev && lineI >= 0 && lineI < len(h.ResultLines) {
													h.ResultLines[lineI] = st.editBuf
													if !st.editSaved {
														snap := cloneMergeHunks(mf.Hunks)
														if hunkI >= 0 && hunkI < len(snap) && lineI < len(snap[hunkI].ResultLines) {
															snap[hunkI].ResultLines[lineI] = prev
														}
														a.ideaMergeUndo = append(a.ideaMergeUndo, snap)
														if len(a.ideaMergeUndo) > 50 {
															a.ideaMergeUndo = a.ideaMergeUndo[1:]
														}
														st.redoStack = nil
														st.editSaved = true
													}
													a.statusMsg = fmt.Sprintf(a.tr("已手工编辑合并结果（%s 可撤销）", "Edited merge result (%s to undo)"), keymap.DisplayStroke("⌘Z"))
												}
												if inp.Shortcut(ui.Shift, ui.KeyEnter) || row.OverlayShortcut(ui.Shift, ui.KeyEnter) {
													pendingInsertAfter = lineI
												} else if (inp.Shortcut(0, ui.KeyDown) || row.OverlayShortcut(0, ui.KeyDown)) && lineI+1 < len(h.ResultLines) {
													pendingMoveToLine = lineI + 1
												} else if (inp.Shortcut(0, ui.KeyUp) || row.OverlayShortcut(0, ui.KeyUp)) && lineI > 0 {
													pendingMoveToLine = lineI - 1
												} else if st.editBuf == "" && len(h.ResultLines) > 1 && (inp.Shortcut(0, ui.KeyBackspace) || row.OverlayShortcut(0, ui.KeyBackspace)) {
													pendingDeleteAt = lineI
												} else if inp.Submitted() {
													pendingExitEdit = true
												}
											})
										} else {
											row.Cursor(ui.CursorPointer).Tooltip(a.tr("点击编辑此行：", "Click to edit: ") + lineText)
											if row.Hovered() {
												row.Background(p.Hover)
											}
											row.Children(func() {
												if len(lineToks) > 0 {
													renderSyntaxDiffLineTokens(c, p, lineToks, lineText, nil, ui.Transparent, font)
												} else {
													renderSyntaxDiffLineNamed(c, p, langName, tok, lineText, nil, ui.Transparent, font)
												}
											})
											row.ContextMenu(func(m *ui.Menu) {
												if m.Item(a.tr("编辑此行", "Edit This Line")).Chosen() {
													pendingStartEditLine = lineI
												}
												if m.Item(a.tr("在下方插入新行", "Insert Line Below")).Chosen() {
													pendingInsertAfter = lineI
												}
												if m.Item(a.tr("复制此块合并结果 (⌘C)", "Copy Result Block (⌘C)")).Chosen() {
													c.WriteClipboard(strings.Join(h.ResultLines, "\n"))
													a.notifyToast(a.tr("已复制合并块代码", "Copied Merge Block"), fmt.Sprintf(a.tr("%d 行", "%d line(s)"), len(h.ResultLines)), "info")
												}
												if len(h.Left) > 0 {
													if m.Item(a.tr("复制左侧代码块", "Copy Left Block")).Chosen() {
														c.WriteClipboard(strings.Join(h.Left, "\n"))
													}
												}
												if len(h.Right) > 0 {
													if m.Item(a.tr("复制右侧代码块", "Copy Right Block")).Chosen() {
														c.WriteClipboard(strings.Join(h.Right, "\n"))
													}
												}
											})
											if row.Clicked() {
												pendingStartEditLine = lineI
											}
										}
									}

									switch {
									case pendingInsertAfter >= 0 && pendingInsertAfter < len(h.ResultLines):
										a.pushIdeaMergeUndo()
										next := make([]string, 0, len(h.ResultLines)+1)
										next = append(next, h.ResultLines[:pendingInsertAfter+1]...)
										next = append(next, "")
										next = append(next, h.ResultLines[pendingInsertAfter+1:]...)
										h.ResultLines = next
										st.startInlineEdit(mf, hi, pendingInsertAfter+1, true)
									case pendingDeleteAt >= 0 && pendingDeleteAt < len(h.ResultLines) && len(h.ResultLines) > 1:
										a.pushIdeaMergeUndo()
										next := make([]string, 0, len(h.ResultLines)-1)
										next = append(next, h.ResultLines[:pendingDeleteAt]...)
										next = append(next, h.ResultLines[pendingDeleteAt+1:]...)
										h.ResultLines = next
										nextLine := pendingDeleteAt - 1
										if nextLine < 0 {
											nextLine = 0
										}
										st.startInlineEdit(mf, hi, nextLine, true)
									case pendingMoveToLine >= 0 && pendingMoveToLine < len(h.ResultLines):
										st.startInlineEdit(mf, hi, pendingMoveToLine, false)
									case pendingStartEditLine >= 0 && pendingStartEditLine < len(h.ResultLines):
										st.startInlineEdit(mf, hi, pendingStartEditLine, false)
									case pendingExitEdit:
										st.clearInlineEdit()
										st.needsModalFocus = true
									}
								}
							}
							renderCtxCode("mma", plan.ctxAfter, plan.mMinW, midTokens, mIdx)
						})
					})
				})

				// 4. RIGHT GPU BEZIER RIBBON (46px) + × / « buttons
				rightRibbons := make([]ribbonDrawSpec, 0, len(plan.bands))
				for _, b := range plan.bands {
					if b.hunkIdx < 0 || b.hunkIdx >= len(mf.Hunks) {
						continue
					}
					h := mf.Hunks[b.hunkIdx]
					if h.RightState == git.SideNone {
						continue
					}
					fill, edge := mergeRibbonColors(h, "right", p)
					rightRibbons = append(rightRibbons, ribbonDrawSpec{
						a0: b.m0, a1: b.m1, b0: b.r0, b1: b.r1,
						fill: fill, edge: edge, pending: h.RightState == git.SidePending,
					})
				}
				ui.Box(c).Width(46).Height(plan.totalH).Shrink(0).Background(p.CardBg).
					BorderWidth(0, 1, 0, 1).BorderColor(p.Border).Children(func() {
					canvas := ui.Box(c).Fill()
					canvas.Draw(func(pt *ui.Painter, r ui.Rect) {
						for _, rb := range rightRibbons {
							if max(rb.a1, rb.b1)+4 < visY0 || min(rb.a0, rb.b0) > visY1 {
								continue
							}
							drawBezierBand(pt, r, rb.a0, rb.a1, rb.b0, rb.b1, rb.fill, rb.edge, rb.pending)
						}
					})
					for _, b := range plan.bands {
						if b.hunkIdx < 0 || b.hunkIdx >= len(mf.Hunks) {
							continue
						}
						h := mf.Hunks[b.hunkIdx]
						if h.RightState != git.SidePending {
							continue
						}
						idx := b.hunkIdx
						cy := (b.m0+b.m1+b.r0+b.r1)/4 - 9
						if cy < 2 {
							cy = 2
						}
						ui.Row(c.Key(fmt.Sprintf("mract-%d", idx))).Absolute().Left(4).Top(cy).Gap(2).Children(func() {
							if mergeMicroBtn(c, p, fmt.Sprintf("mrr-%d", idx), "×", p.Error, a.tr("忽略右侧改动", "Ignore Right")) {
								a.ideaMergeApplySide(idx, "right", "ignore")
							}
							if mergeMicroBtn(c, p, fmt.Sprintf("mra-%d", idx), "«", p.GitAdd, a.tr("采用右侧改动", "Accept Right")) {
								a.ideaMergeApplySide(idx, "right", "accept")
							}
						})
					}
				})

				// 5. RIGHT PANE (Remote / Theirs): Left-pinned Gutter + Horizontal-scroll Code
				ui.Row(c).Grow(1).MinWidth(0).AlignItems(ui.Start).Children(func() {
					ui.Column(c).Width(46).Shrink(0).BorderWidth(0, 1, 0, 0).BorderColor(p.Border.Alpha(0.5)).Children(func() {
						ln := 1
						for hi, h := range mf.Hunks {
							ln = renderCtxGutter(fmt.Sprintf("mrg-%d", hi), plan.ctxBefore[hi], ln)
							bg, _ := mergeSideColors(h, "right", p)
							if len(h.Right) == 0 {
								ui.Box(c).Height(4).FillWidth().Background(p.DiffAddEdge.Alpha(0.55))
							} else {
								for ri := range h.Right {
									renderGutterNum(fmt.Sprintf("mrgn-%d-%d", hi, ri), ln, bg, h.RightState == git.SidePending)
									ln++
								}
							}
						}
						renderCtxGutter("mrga", plan.ctxAfter, ln)
					})
					ui.ScrollHorizontal(c.Key("im-hx-r")).TrackScroll(&st.hScrollR).Grow(1).MinWidth(0).Children(func() {
						ui.Column(c).MinWidth(plan.rMinW).Children(func() {
							rIdx := 0
							for hi, h := range mf.Hunks {
								rIdx = renderCtxCode(fmt.Sprintf("mrc-%d", hi), plan.ctxBefore[hi], plan.rMinW, rightTokens, rIdx)
								bg, wbg := mergeSideColors(h, "right", p)
								if len(h.Right) == 0 {
									ui.Box(c).Height(4).MinWidth(plan.rMinW).FillWidth().Background(p.DiffAddEdge.Alpha(0.55))
								} else {
									for ri, s := range h.Right {
										var spans []git.WordSpan
										if ri < len(h.RightSpans) {
											spans = h.RightSpans[ri]
										}
										renderCodeLine(fmt.Sprintf("mr-%d-%d", hi, ri), s, tokensAt(rightTokens, rIdx), spans, bg, wbg, plan.rMinW, h.RightState == git.SideIgnored)
										rIdx++
									}
								}
							}
							renderCtxCode("mra", plan.ctxAfter, plan.rMinW, rightTokens, rIdx)
						})
					})
				})
			})
		})

		// Right-edge 10px Conflict & Change Overview Map (click to jump!)
		type overviewMark struct {
			m0, m1 float32
			col    ui.Color
		}
		ovMarks := make([]overviewMark, 0, len(plan.bands))
		for _, b := range plan.bands {
			if b.hunkIdx < 0 || b.hunkIdx >= len(mf.Hunks) {
				continue
			}
			h := mf.Hunks[b.hunkIdx]
			col := p.Accent.Alpha(0.70)
			if h.IsConflict() {
				col = p.Error
			} else if !h.IsSimplePending() {
				col = p.TextDim.Alpha(0.35)
			} else if strings.HasSuffix(h.Kind, "_add") {
				col = p.GitAdd
			}
			ovMarks = append(ovMarks, overviewMark{m0: b.m0, m1: b.m1, col: col})
		}
		totalH := plan.totalH
		ov := ui.Box(c.Key("im-overview")).Width(10).Shrink(0).FillHeight().Background(p.GroupBg).
			BorderWidth(0, 0, 0, 1).BorderColor(p.Border).Cursor(ui.CursorPointer)
		ov.Draw(func(pt *ui.Painter, r ui.Rect) {
			if totalH <= 0 || r.H <= 0 {
				return
			}
			for _, m := range ovMarks {
				y0 := r.Y + (m.m0/totalH)*r.H
				bh := ((m.m1 - m.m0) / totalH) * r.H
				if bh < 4 {
					bh = 4
				}
				pt.Fill(ui.Rect{X: r.X + 2, Y: y0, W: r.W - 3, H: bh}, m.col, 1.5)
			}
		})
		if ov.Clicked() && plan.totalH > 0 {
			bounds := ov.Bounds()
			if _, py, ok := ov.PointerPosition(); ok && bounds.H > 0 {
				ratio := py / bounds.H
				if ratio < 0 {
					ratio = 0
				}
				if ratio > 1 {
					ratio = 1
				}
				targetY := ratio*plan.totalH - 120
				if targetY < 0 {
					targetY = 0
				}
				st.vScroll.ScrollTo(0, targetY, ui.Smooth)
			}
		}
	})
}

func mergeCenterBg(h git.MergeHunk, p theme.Palette) ui.Color {
	if h.IsConflict() {
		return p.ConflictBg
	}
	if h.IsSimplePending() {
		if strings.HasSuffix(h.Kind, "_add") {
			return p.DiffAddBg
		}
		return p.DiffModBg
	}
	return ui.Transparent
}

func mergeEmptyResultHint(a *App, h git.MergeHunk) string {
	switch {
	case h.IsConflict():
		return a.tr("（双方在此新增 — 点左 » / 右 « 采纳，可先后追加保留两侧，或点击此处手动编辑）", "(Both added here — accept » / « sequentially, or click to type)")
	case h.LeftState == git.SidePending:
		return a.tr("（Base 无此行 — 点左侧 » 采纳，点 × 忽略，或点击此处手动编辑）", "(Added on Left — click » to accept, × to ignore, or click to edit)")
	case h.RightState == git.SidePending:
		return a.tr("（Base 无此行 — 点右侧 « 采纳，点 × 忽略，或点击此处手动编辑）", "(Added on Right — click « to accept, × to ignore, or click to edit)")
	default:
		return a.tr("（已忽略 — 合并结果不保留此块，点击此处可手动插入）", "(Ignored — empty result; click to insert a line)")
	}
}

func mergeSideColors(h git.MergeHunk, side string, p theme.Palette) (bg, wordBg ui.Color) {
	st := h.LeftState
	if side == "right" {
		st = h.RightState
	}
	if st == git.SideNone || st == git.SideIgnored {
		return ui.Transparent, ui.Transparent
	}
	if h.IsConflict() {
		return p.ConflictBg, p.ConflictWord
	}
	if strings.HasSuffix(h.Kind, "_add") {
		return p.DiffAddBg, p.DiffAddWord
	}
	return p.DiffModBg, p.DiffModWord
}

func mergeRibbonColors(h git.MergeHunk, side string, p theme.Palette) (fill, edge ui.Color) {
	if h.IsConflict() {
		return p.ConflictBg, p.ConflictEdge
	}
	if side == "left" && h.Kind == "left_add" {
		return p.DiffAddBg, p.DiffAddEdge
	}
	if side == "right" && h.Kind == "right_add" {
		return p.DiffAddBg, p.DiffAddEdge
	}
	return p.DiffModBg, p.DiffModEdge
}

func drawBezierBand(pt *ui.Painter, r ui.Rect, ay0, ay1, by0, by1 float32, fill, edge ui.Color, pending bool) {
	a1 := max(ay1, ay0+4)
	b1 := max(by1, by0+4)
	if !pending {
		fill = fill.Alpha(0.28)
		edge = edge.Alpha(0.28)
	}
	path := &ui.Path{}
	path.MoveTo(r.X, r.Y+ay0)
	path.CubeTo(r.X+r.W*0.55, r.Y+ay0, r.X+r.W*0.45, r.Y+by0, r.X+r.W, r.Y+by0)
	path.LineTo(r.X+r.W, r.Y+b1)
	path.CubeTo(r.X+r.W*0.45, r.Y+b1, r.X+r.W*0.55, r.Y+a1, r.X, r.Y+a1)
	path.Close()
	pt.FillPath(path, fill)
	pt.StrokePath(path, 1, edge)
}

func mergeMicroBtn(c *ui.Context, p theme.Palette, key, label string, hoverTint ui.Color, tip string) bool {
	btn := ui.Row(c.Key(key)).Width(18).Height(18).Center().Radius(4).
		Background(p.PopupBg).BorderWidth(1).BorderColor(p.PopupBorder).
		Cursor(ui.CursorPointer).Tooltip(tip)
	fg := p.Text
	if btn.Hovered() {
		btn.BorderColor(hoverTint).Background(hoverTint.Alpha(0.2))
		fg = hoverTint
	}
	btn.Children(func() {
		ui.Text(c, label).FontSize(11).Bold().TextColor(fg).SingleLine()
	})
	return btn.Clicked()
}
