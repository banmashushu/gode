package ui

import (
	"maps"
	"strconv"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
	"gode/internal/config"
	"gode/internal/theme"
)

func (a *App) claudeContextModel(s ai.Session) string {
	if a.ai.mgr != nil {
		if b, ok := a.ai.mgr.Backend(s.BackendID).(*ai.ClaudeCLIBackend); ok {
			return b.ResolveContextModel(s.Model)
		}
	}
	return s.Model
}

// An override only changes the compaction policy for this model in Gode.
// Leaving it unset preserves Claude's own settings and managed defaults.
func (a *App) claudeCompactPicker(c *ui.Context, p theme.Palette, s ai.Session, capacity int) {
	model := a.claudeContextModel(s)
	if model == "" {
		return
	}
	current := a.cfg.AI.ClaudeAutoCompact[model]
	ui.Column(c.Key("claude-compact-window")).FillWidth().Gap(5).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Children(func() {
			ui.Text(c, a.tr("自动压缩窗口", "Auto-compact window")).FontSize(10.5).Bold().TextColor(p.TextMuted).Shrink(0)
			ui.Text(c, model).FontSize(9.5).TextColor(p.TextDim).Grow(1).MinWidth(0).SingleLine().Ellipsis("…").Tooltip(model)
		})
		ui.Row(c).FillWidth().Gap(3).Children(func() {
			for _, o := range []struct{ v, label string }{{"", a.tr("跟随 CLI", "CLI")}, {"auto", a.tr("自动", "Auto")}, {"200000", "200K"}, {"400000", "400K"}, {"1000000", "1M"}} {
				n, _ := strconv.Atoi(o.v)
				if n > capacity && current != o.v {
					continue
				}
				selected := current == o.v
				button := ui.Row(c.Key("window-" + o.v)).Height(23).Grow(1).Center().Radius(5).Role(ui.RoleButton).Cursor(ui.CursorPointer).Background(p.GroupBg)
				color := p.TextMuted
				if selected {
					button.Background(p.AIViolet.Alpha(.19))
					color = p.AIViolet
				} else if button.Hovered() {
					button.Background(p.Hover)
				}
				button.Children(func() { ui.Text(c, o.label).FontSize(10.5).TextColor(color).SingleLine() })
				if button.Clicked() && !selected {
					a.setClaudeAutoCompact(model, o.v)
				}
			}
		})
		note := a.tr("跟随 Claude Code 的设置。此处的选择从下一轮生效。", "Uses Claude Code settings. Changes apply next turn.")
		if current != "" {
			note = a.tr("仅对当前模型生效。下一轮起按所选窗口压缩，预留回复空间。", "Applies next turn for this model, with room reserved for replies.")
		}
		if current == "auto" {
			note = a.tr("从下一轮起由 Claude 自动选择压缩时机。", "Claude chooses when to compact starting next turn.")
		}
		if n, _ := strconv.Atoi(current); n > capacity {
			note = a.tr("压缩窗口受当前模型的实际容量限制。", "Limited to the model’s reported capacity.")
		}
		ui.Text(c, note).FontSize(10).TextColor(p.TextDim).Wrap()
	})
}

func (a *App) setClaudeAutoCompact(model, value string) {
	changes := maps.Clone(a.cfg.AI.ClaudeAutoCompact)
	if changes == nil {
		changes = map[string]string{}
	}
	if value == "" {
		delete(changes, model)
	} else {
		changes[model] = value
	}
	cfg := a.cfg
	cfg.AI.ClaudeAutoCompact = changes
	if err := config.SavePreservingManagedMCP(a.cfgPath, cfg); err != nil {
		a.notifyToast(a.tr("无法保存压缩设置", "Could not save compaction settings"), err.Error(), "error")
		return
	}
	a.cfg.AI.ClaudeAutoCompact = changes
	a.syncAIBackends()
	for _, other := range snapshotWindowApps() {
		if other != nil && other != a && other.cfgPath == a.cfgPath {
			other.postUI(func() {
				other.cfg.AI.ClaudeAutoCompact = maps.Clone(changes)
				other.syncAIBackends()
			})
		}
	}
}
