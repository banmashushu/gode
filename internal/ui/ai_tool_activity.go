package ui

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"gode/internal/ai"
	"gode/internal/theme"
)

// Group only adjacent calls. A paragraph or thinking block always stays in
// its original position, including while new calls arrive in the same turn.
type aiDisplaySegment struct {
	kind     string
	blockIdx int
	block    ai.ContentBlock
	tools    []ai.ContentBlock
}

func groupAssistantBlocks(blocks []ai.ContentBlock) []aiDisplaySegment {
	var out []aiDisplaySegment
	for i := 0; i < len(blocks); {
		b := blocks[i]
		start := i
		i++
		seg := aiDisplaySegment{kind: b.Type, blockIdx: start, block: b}
		switch b.Type {
		case "tool":
			if b.Tool == nil {
				continue
			}
			for i < len(blocks) && blocks[i].Type == "tool" && blocks[i].Tool != nil {
				i++
			}
			seg.tools = blocks[start:i]
		case "text", "thinking":
			if strings.TrimSpace(b.Text) == "" {
				continue
			}
		default:
			continue
		}
		out = append(out, seg)
	}
	return out
}

type activitySummary struct {
	label                    string
	started                  time.Time
	running, failed, stopped bool
}

// Disclosure state must follow the call when a newly rendered plan hides
// a preceding tool. Older imported records may have no call IDs.
func activityToolKey(t *ai.ToolCallBlock, index int) string {
	if t.ID != "" {
		return fmt.Sprintf("id-%q", t.ID)
	}
	return fmt.Sprintf("index-%d-%q", index, t.Name)
}

func activityStatus(t *ai.ToolCallBlock, live bool) string {
	status := cmp.Or(t.BackgroundStatus, t.Outcome)
	if status == "cancelled" || status == "interrupted" {
		return status
	}
	if t.IsError {
		return "failed"
	}
	if t.Running || status == "in_progress" {
		if !live {
			return "interrupted"
		}
		return "in_progress"
	}
	return status
}

type fileActivity struct {
	verb, target string
	count        int
}

func fileActivityLabel(t *ai.ToolCallBlock, name, status string) (string, string) {
	target := t.FilePath
	if target != "" {
		target = filepath.Base(target)
	}
	if status == "" && t.AddedLines == 0 && t.DeletedLines == 0 {
		// A legacy transcript may contain only the request.
		return tr("文件操作未确认", "Unconfirmed file action"), target
	}
	switch name {
	case "workspace_create_file":
		return tr("已创建", "Created"), target
	case "Write":
		return tr("已写入", "Wrote"), target
	case "workspace_delete_path":
		return tr("已删除", "Deleted"), target
	case "workspace_rename_path":
		if old, newPath, ok := strings.Cut(t.Target, " → "); ok {
			target = filepath.Base(old) + " → " + filepath.Base(newPath)
			if filepath.Base(old) == filepath.Base(newPath) {
				target = t.Target
			}
		}
		return tr("已重命名", "Renamed"), target
	case "editor_save":
		return tr("已保存", "Saved"), target
	case "lsp_format":
		return tr("已格式化", "Formatted"), target
	}
	return tr("已编辑", "Edited"), target
}

func summarizeActivity(blocks []ai.ContentBlock, live bool) activitySummary {
	var s activitySummary
	var commands, edits, running, failed, interrupted, cancelled int
	var changes []fileActivity
	var current *ai.ToolCallBlock
	var reads []*ai.ToolCallBlock
	for _, b := range blocks {
		t := b.Tool
		status := activityStatus(t, live)
		switch status {
		case "cancelled":
			cancelled++
		case "interrupted":
			interrupted++
		case "failed":
			failed++
		case "in_progress":
			running++
			if current == nil || b.StartedAt.After(s.started) {
				s.started, current = b.StartedAt, t
			}
		default:
			if t.IsCommand() {
				commands++
			} else if t.ReadOnly {
				reads = append(reads, t)
			} else if meta := ai.ClassifyTool(t.Name, ""); meta.Category == "edit" {
				edits++
				verb, target := fileActivityLabel(t, meta.CanonicalName, status)
				at := slices.IndexFunc(changes, func(f fileActivity) bool { return f.verb == verb })
				if at < 0 {
					changes = append(changes, fileActivity{verb, target, 1})
				} else {
					changes[at].count++
				}
			}
		}
	}
	s.running = running > 0
	s.failed = failed > 0
	s.stopped = interrupted+cancelled > 0
	var parts []string
	if s.failed {
		parts = append(parts, fmt.Sprintf(tr("%d 项失败", "%d failed"), failed))
	}
	if interrupted > 0 {
		parts = append(parts, tr("未完成", "Incomplete"))
	}
	if cancelled > 0 {
		parts = append(parts, tr("已取消", "Cancelled"))
	}
	if current != nil {
		switch {
		case running > 1:
			parts = append(parts, fmt.Sprintf(tr("%d 项运行中", "%d running"), running))
		case current.BackgroundStatus == "in_progress":
			parts = append(parts, tr("后台运行中", "In background"))
		case current.IsCommand():
			parts = append(parts, tr("正在执行命令", "Running a command"))
		default:
			parts = append(parts, tr("正在调用工具", "Running a tool"))
		}
	}
	if len(parts) > 0 {
		if !s.running && failed+interrupted+cancelled < len(blocks) {
			parts = append(parts, fmt.Sprintf(tr("共 %d 项操作", "%d actions total"), len(blocks)))
		}
		s.label = strings.Join(parts, " · ")
		return s
	}
	switch {
	case len(reads) == len(blocks):
		if UILocale() == "en" {
			planCount := 0
			for _, t := range reads {
				if ai.ClassifyTool(t.Name, "").Category == "plan" {
					planCount++
				}
			}
			if planCount == len(reads) {
				if len(reads) == 1 {
					s.label = "Updated task checklist"
				} else {
					s.label = fmt.Sprintf("Updated task checklist (%d)", len(reads))
				}
			} else {
				nonPlan := len(reads) - planCount
				s.label = fmt.Sprintf("Explored %d items", nonPlan)
				if nonPlan == 1 {
					s.label = "Explored 1 item"
				}
			}
		} else {
			s.label = ai.SummarizeReadOnlyTools(reads)
		}
	case commands+edits > 0:
		for _, action := range changes {
			label := action.verb
			if action.count > 1 {
				label += fmt.Sprintf(tr(" %d 次", " %d times"), action.count)
			} else if action.target != "" {
				label += " " + action.target
			}
			parts = append(parts, label)
		}
		s.label = strings.Join(parts, tr("、", ", "))
		if commands > 0 {
			verb := tr("已执行 ", "Ran ")
			if edits > 0 {
				verb = tr("，执行了 ", ", ran ")
			}
			unit := tr(" 条命令", " commands")
			if commands == 1 {
				unit = tr(" 条命令", " command")
			}
			s.label += fmt.Sprintf("%s%d%s", verb, commands, unit)
		}
		if other := len(blocks) - commands - edits; other == 1 {
			s.label += tr(" · 另 1 项操作", " · 1 more action")
		} else if other > 1 {
			s.label += fmt.Sprintf(tr(" · 另 %d 项操作", " · %d more actions"), other)
		}
	case len(blocks) == 1:
		s.label = toolActivityTitle(blocks[0].Tool)
	default:
		s.label = fmt.Sprintf(tr("已完成 %d 项操作", "Completed %d actions"), len(blocks))
	}
	return s
}

func toolActivityTitle(t *ai.ToolCallBlock) string {
	if t.IsCommand() {
		var args struct {
			Description string `json:"description"`
		}
		if json.Unmarshal([]byte(t.InputJSON), &args) == nil && strings.TrimSpace(args.Description) != "" {
			return strings.TrimSpace(args.Description)
		}
	}
	verb := t.DisplayVerb
	if verb == "" || UILocale() == "en" {
		verb = t.Name
	}
	if t.Target != "" && t.Target != verb {
		return strings.TrimSpace(verb + " " + t.Target)
	}
	if verb == "" {
		return tr("工具调用", "Tool call")
	}
	return verb
}

func activityDots(c *ui.Context, p theme.Palette) {
	phase := 0.0
	if !c.Preferences().ReduceMotion {
		phase = 2 * math.Pi * float64(c.Now().UnixMilli()%1600) / 1600
		c.After(80 * time.Millisecond)
	}
	color := ui.Hex("#D88260")
	if !p.Dark {
		color = ui.Hex("#B85026")
	}
	ui.Box(c).Size(16, 16).Shrink(0).Draw(func(pt *ui.Painter, r ui.Rect) {
		for i := 0; i < 4; i++ {
			angle := phase + math.Pi/4 + float64(i)*math.Pi/2
			x, y := float32(math.Cos(angle))*5.4, float32(math.Sin(angle))*5.4
			pt.Fill(ui.Rect{X: r.X + 6.2 + x, Y: r.Y + 6.2 + y, W: 3.6, H: 3.6}, color, 1.8)
		}
	})
}

func activityChevron(c *ui.Context, p theme.Palette, open bool) {
	ic := theme.IconChevR
	if open {
		ic = theme.IconChevD
	}
	theme.DrawIcon(c, ic, 11, p.TextMuted)
}

func (a *App) activityHeader(c *ui.Context, p theme.Palette, key string, s activitySummary, elapsed time.Duration) bool {
	open := a.ai.expandedActivities[key]
	row := ui.Row(c.Key("summary")).AlignSelf(ui.Start).MaxWidthPercent(100).Padding(2, 3).Gap(6).
		AlignItems(ui.Center).Radius(6).Unselectable().Cursor(ui.CursorPointer).
		Role(ui.RoleButton).Label(s.label).Expanded(open).Focusable()
	col := p.TextMuted
	if row.Hovered() {
		col = p.Text
		row.Background(p.Hover.Alpha(.55))
	}
	if s.failed {
		col = p.Error
	} else if s.stopped {
		col = p.Warning
	}
	if row.Clicked() {
		open = !open
		a.ai.expandedActivities[key] = open
		// Disengage sticky-bottom and restore the finite pre-frame Y before
		// revealing the header so expanding a tall group keeps the clicked
		// summary anchored instead of scrolling past it or jumping to top.
		a.pauseAIStreamAutoScroll()
		row.ScrollIntoView()
	}
	fs := max(float32(11), a.aiChatFontSize()-.5)
	row.Children(func() {
		if s.running {
			activityDots(c, p)
			if !s.started.IsZero() {
				elapsed = c.Now().Sub(s.started)
				c.After(time.Second)
			}
		}
		ui.Text(c, s.label).FontSize(fs).TextColor(col).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(s.label)
		if elapsed >= time.Second {
			ui.Text(c, formatScheduleElapsed(elapsed)).FontSize(fs).TextColor(p.TextMuted).SingleLine().Shrink(0)
		}
		activityChevron(c, p, open)
	})
	return open
}

func (a *App) aiThinkingAccordion(c *ui.Context, p theme.Palette, key string, b ai.ContentBlock, active bool) {
	s := activitySummary{label: tr("思考过程", "Thinking"), running: active, started: b.StartedAt}
	if active {
		s.label = tr("正在思考", "Thinking")
	} else if b.Duration >= 1000 {
		s.label = tr("已思考", "Thought for")
	}
	ui.Column(c.Key(key)).FillWidth().Gap(7).Children(func() {
		if !a.activityHeader(c, p, key, s, time.Duration(b.Duration)*time.Millisecond) {
			return
		}
		ui.Box(c).FillWidth().Padding(4, 12).BorderWidth(0, 0, 0, 2).BorderColor(p.Border).Children(func() {
			ui.Text(c, b.Text).FontSize(max(float32(10), a.aiChatFontSize()-1)).LineHeight(1.5).TextColor(p.TextMuted).Wrap()
		})
	})
}

func (a *App) aiToolActivity(c *ui.Context, p theme.Palette, key string, blocks []ai.ContentBlock, live bool) {
	ui.Column(c.Key(key)).FillWidth().Gap(7).Unselectable().Children(func() {
		if !a.activityHeader(c, p, key, summarizeActivity(blocks, live), 0) {
			return
		}
		ui.Column(c.Key("details")).FillWidth().Padding(0, 0, 0, 16).Children(func() {
			ui.Column(c).FillWidth().Radius(11).BorderWidth(1).BorderColor(p.Border).Clip().Children(func() {
				for i, b := range blocks {
					if i > 0 {
						ui.Box(c).FillWidth().Height(1).Background(p.Border.Alpha(.7))
					}
					rowKey := key + "-row-" + activityToolKey(b.Tool, i)
					a.toolActivityRow(c, p, rowKey, b.Tool, live)
				}
			})
		})
	})
}

func (a *App) toolActivityRow(c *ui.Context, p theme.Palette, key string, t *ai.ToolCallBlock, live bool) {
	open := a.ai.expandedActivities[key]
	status := activityStatus(t, live)
	running := status == "in_progress"
	hasOutput := running && t.LiveOutput != ""
	fs := max(float32(10.5), a.aiChatFontSize()-1)
	item := ui.Column(c.Key(key)).FillWidth().Padding(0, 10).Gap(2)
	// A ticking timer or new output needn't reparse the command on each frame.
	type metadata struct {
		title, command string
		shell          bool
	}
	meta := ui.Local(item, [6]string{UILocale(), t.ToolKind, t.Name, t.DisplayVerb, t.Target, t.InputJSON}, func() metadata {
		command, shell := t.CommandText()
		return metadata{toolActivityTitle(t), command, shell}
	})
	title := meta.title
	input := t.InputJSON
	if t.IsCommand() || t.Output != "" || input == "{}" {
		input = ""
	}
	expandable := meta.command != "" || input != "" || t.Output != "" || running
	item.Children(func() {
		ui.Row(c.Key("actions")).FillWidth().MinHeight(34).AlignItems(ui.Center).Gap(6).Children(func() {
			row := ui.Row(c.Key("tool")).Grow(1).MinWidth(0).MinHeight(32).AlignItems(ui.Center).Gap(5)
			col := p.TextMuted
			if expandable {
				row.Role(ui.RoleButton).Label(title).Expanded(open).Focusable().Cursor(ui.CursorPointer)
				if row.Hovered() {
					col = p.Text
				}
				if row.Clicked() {
					open = !open
					a.ai.expandedActivities[key] = open
					a.pauseAIStreamAutoScroll()
					row.ScrollIntoView()
				}
			}
			row.Children(func() {
				switch {
				case status == "cancelled" || status == "interrupted":
					theme.DrawIcon(c, theme.IconStop, 11, p.Warning)
				case status == "failed":
					theme.DrawIcon(c, theme.IconErrorCircle, 12, p.Error)
					col = p.Error
				case running:
					ui.Box(c).Size(6, 6).Shrink(0).Radius(3).Background(p.Warning)
				}
				ui.Text(c, title).FontSize(fs).TextColor(col).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(title)
				if expandable {
					activityChevron(c, p, open)
				}
			})
			if hasOutput && !open {
				label := tr("查看实时输出", "View live output")
				link := ui.Text(c, label).FontSize(11).TextColor(p.TextMuted).Underline().SingleLine().Shrink(0).
					Role(ui.RoleButton).Label(label).Focusable().Cursor(ui.CursorPointer)
				if link.Hovered() {
					link.TextColor(p.Text)
				}
				if link.Clicked() {
					open = true
					a.ai.expandedActivities[key] = true
					a.pauseAIStreamAutoScroll()
					row.ScrollIntoView()
				}
			} else if t.BackgroundStatus != "" || status == "cancelled" || status == "interrupted" {
				label := a.progressStatus(status, running)
				ui.Text(c, label).FontSize(10.5).TextColor(p.TextMuted).SingleLine().Shrink(0)
			}
			if t.AddedLines > 0 {
				ui.Textf(c, "+%d", t.AddedLines).FontSize(11).TextColor(p.GitAdd).SingleLine().Shrink(0)
			}
			if t.DeletedLines > 0 {
				ui.Textf(c, "-%d", t.DeletedLines).FontSize(11).TextColor(p.GitDel).SingleLine().Shrink(0)
			}
			if !a.foreignSchedulePreview() && t.FilePath != "" && !running {
				label := "Diff"
				if t.ReadOnly {
					label = tr("打开", "Open")
				}
				link := ui.Row(c.Key("file")).Height(22).Padding(0, 4).AlignItems(ui.Center).Radius(4).Shrink(0).
					Cursor(ui.CursorPointer).Role(ui.RoleButton).Label(label).Focusable().Tooltip(t.FilePath)
				if link.Hovered() {
					link.Background(p.Hover)
				}
				link.Children(func() { ui.Text(c, label).FontSize(11).TextColor(p.Accent).SingleLine() })
				if link.Clicked() {
					a.openAIFileLink(t.FilePath)
				}
			}
		})
		if !open || !expandable {
			return
		}
		ui.Column(c.Key("body")).FillWidth().Gap(6).Padding(0, 0, 9, 0).Children(func() {
			if meta.command != "" {
				a.toolActivityCode(c, p, key+"-cmd", activityCode{raw: meta.command, label: tr("复制命令", "Copy command"), shell: meta.shell, framed: true})
			} else if input != "" {
				a.toolActivityCode(c, p, key+"-input", activityCode{raw: input, label: tr("复制输入", "Copy input"), framed: true})
			}
			out := t.Output
			if hasOutput {
				out = t.LiveOutput
			}
			if out != "" {
				a.toolActivityCode(c, p, key+"-out", activityCode{raw: out, label: tr("复制输出", "Copy output"), live: hasOutput})
			} else if running {
				ui.Text(c, tr("等待工具返回输出…", "Waiting for output…")).FontSize(fs).TextColor(p.TextMuted)
			}
		})
	})
}

type activityCode struct {
	raw, label          string
	shell, framed, live bool
}

// Bound shaping and syntax highlighting for large results. Copies always
// use the original payload. Adjacent pages share the same UTF-8 boundary.
const activityPageBytes = 32 * 1024

func activityPage(raw string, page int) string {
	cut := func(n int) int {
		if n >= len(raw) {
			return len(raw)
		}
		for n > 0 && !utf8.RuneStart(raw[n]) {
			n--
		}
		return n
	}
	return raw[cut(page*activityPageBytes):cut((page+1)*activityPageBytes)]
}

func activityPager(c *ui.Context, p theme.Palette, box ui.Element, raw string, live bool) int {
	last := (len(raw) - 1) / activityPageBytes
	if last <= 0 {
		return 0
	}
	page := ui.Local(box, "page", func() int {
		if live {
			return -1
		}
		return 0
	})
	current := *page
	if current < 0 || current > last {
		current = last
	}
	ui.Row(c.Key("pager")).Gap(8).AlignItems(ui.Center).Children(func() {
		link := func(label string, to int) {
			if to < 0 || to > last {
				return
			}
			btn := ui.Text(c.Key(label), label).FontSize(11).TextColor(p.Accent).SingleLine().
				Role(ui.RoleButton).Label(label).Focusable().Cursor(ui.CursorPointer)
			if btn.Clicked() {
				*page = to
				if live && to == last {
					*page = -1
				}
			}
		}
		link(tr("上一段", "Previous"), current-1)
		ui.Textf(c, "%d / %d", current+1, last+1).FontSize(11).TextColor(p.TextMuted)
		link(tr("下一段", "Next"), current+1)
	})
	return current
}

// Tool content is inert text. Markdown in the output can never create
// executable actions (e.g. Run / Apply) in the transcript.
func (a *App) toolActivityCode(c *ui.Context, p theme.Palette, key string, code activityCode) {
	row := ui.Row(c.Key(key)).FillWidth().Padding(7, 5, 7, 9).Gap(5).AlignItems(ui.Start)
	if code.framed {
		row.Background(p.FrameBg.Alpha(.45)).BorderWidth(1).BorderColor(p.Border).Radius(9)
	}
	fs := max(float32(10.5), a.aiChatFontSize()-1)
	row.Children(func() {
		ui.Column(c).Grow(1).MinWidth(0).Gap(5).Children(func() {
			page := activityPager(c, p, row, code.raw, code.live)
			text := activityPage(code.raw, page)
			scroller := ui.Scroll(c.Key(fmt.Sprintf("code-%d", page))).FillWidth().MaxHeight(228).Selectable()
			if code.live {
				pos := ui.Local(scroller, "scroll", func() ui.ScrollState { return ui.ScrollState{} })
				if pos.Y >= pos.MaxY {
					pos.Y = aiScrollBottomSentinel
				}
				scroller.TrackScroll(pos)
			}
			scroller.Children(func() {
				if code.shell {
					type style struct {
						theme theme.ID
						dark  bool
						code  string
					}
					spans := ui.Local(scroller, style{p.ID, p.Dark, text}, func() []ui.Span { return shellSpans(p, text) })
					ui.RichText(c, (*spans)...).Font("monospace").FontSize(fs).LineHeight(1.5).FillWidth().Wrap()
				} else {
					ui.Text(c, text).Font("monospace").FontSize(fs).LineHeight(1.5).TextColor(p.TextMuted).FillWidth().Wrap()
				}
			})
		})
		a.aiCopyActionButton(c, p, "copy", key, code.raw, code.label, code.label, tr("已复制", "Copied"))
	})
}

func shellSpans(p theme.Palette, src string) []ui.Span {
	spans := []ui.Span{{Text: "$ ", Color: p.TextDim}}
	shell := editor.LanguageNamed("shell")
	if shell == nil || shell.Tokenizer == nil {
		return append(spans, ui.Span{Text: src, Color: p.Text})
	}
	var state uint64
	var tokens []editor.Token
	colors := p.BuildEditorTheme()
	for line := range strings.SplitAfterSeq(src, "\n") {
		tokens, state = shell.Tokenizer.Tokenize(strings.TrimSuffix(line, "\n"), state, tokens[:0])
		start := 0
		for _, tok := range tokens {
			spans = append(spans, ui.Span{Text: line[start:tok.End], Color: colors.TokenColor(tok.Kind)})
			start = tok.End
		}
		if start < len(line) {
			spans = append(spans, ui.Span{Text: line[start:], Color: p.Text})
		}
	}
	return spans
}
