package ai

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
)

const (
	maxSingleRuleBytes = 8 * 1024
	maxTotalRulesBytes = 16 * 1024
)

var projectRuleRelPaths = []string{
	"AGENTS.md",
	"CLAUDE.md",
	".cursorrules",
	filepath.Join(".github", "copilot-instructions.md"),
}

// EstimateContextWindow returns the approximate context window size (in tokens)
// for a given model ID when a backend doesn't explicitly report one.
func EstimateContextWindow(model string) int {
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.HasSuffix(m, "[1m]") || strings.Contains(m, "gemini") || nativeClaudeMillion(m):
		return 1_000_000
	case strings.Contains(m, "gpt-5") || strings.Contains(m, "gpt-6") || strings.Contains(m, "o3") || strings.Contains(m, "o4"):
		return 272_000
	case strings.Contains(m, "gpt-4.1"):
		return 1_000_000
	case strings.Contains(m, "deepseek"):
		return 128_000
	case strings.Contains(m, "claude") || strings.Contains(m, "opus") || strings.Contains(m, "sonnet") || strings.Contains(m, "haiku") || strings.Contains(m, "fable"):
		return 200_000
	default:
		return 200_000
	}
}

// EstimateSessionContextUsed returns the current context window usage (in tokens)
// for sess. When the backend or importer recorded an exact ContextUsed value it is
// returned with estimated=false; otherwise, for non-empty sessions (e.g. legacy
// imported sessions persisted before ContextUsed tracking), it falls back to a
// lightweight UTF-8 byte-based token estimate (~4 bytes/token across English/code
// and CJK) with estimated=true.
func EstimateSessionContextUsed(sess Session) (used int, estimated bool) {
	if sess.ContextUsed > 0 {
		return sess.ContextUsed, false
	}
	if len(sess.Messages) == 0 {
		return 0, false
	}
	totalBytes := 0
	for _, msg := range sess.Messages {
		totalBytes += len(msg.Text)
		for _, att := range msg.Attachments {
			totalBytes += len(att.Label) + len(att.Path) + len(att.Content)
		}
		for _, blk := range msg.Blocks {
			totalBytes += len(blk.Text)
			if blk.Tool != nil {
				totalBytes += len(blk.Tool.Name) + len(blk.Tool.InputJSON) + len(blk.Tool.Output)
			}
		}
	}
	// Baseline system/tool prompt overhead (~1.2k tok) + ~24 tok framing per message.
	est := 1200 + len(sess.Messages)*24 + totalBytes/4
	if sess.InputTokens > 0 && len(sess.Messages) <= 2 && sess.InputTokens > est {
		est = sess.InputTokens
	}
	return est, true
}

// NormalizePlanStepStatus preserves cancellation separately from failure.
func NormalizePlanStepStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "completed", "done", "finished", "success", "passed":
		return "done"
	case "in_progress", "in-progress", "running", "active", "working":
		return "in_progress"
	case "cancelled", "canceled":
		return "cancelled"
	case "interrupted":
		return "interrupted"
	case "failed", "error":
		return "failed"
	default:
		return "pending"
	}
}

// IsPlanToolName reports whether a tool name represents a task/plan checklist update.
func IsPlanToolName(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	for _, kw := range []string{"todowrite", "update_plan", "update_steps", "update steps"} {
		if strings.Contains(n, kw) {
			return true
		}
	}
	return false
}

type flexIntList []int

func (l *flexIntList) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*l = nil
		return nil
	}
	var one int
	if err := json.Unmarshal(data, &one); err == nil {
		*l = []int{one}
		return nil
	}
	var many []int
	if err := json.Unmarshal(data, &many); err == nil {
		*l = many
		return nil
	}
	return nil
}

type rawPlanItem struct {
	Content    string `json:"content"`
	Title      string `json:"title"`
	Step       string `json:"step"`
	ActiveForm string `json:"activeForm"`
	Status     string `json:"status"`
}

func parseRawPlanItems(items []rawPlanItem) []PlanStep {
	var out []PlanStep
	for _, it := range items {
		t := strings.TrimSpace(it.Content)
		if t == "" {
			t = strings.TrimSpace(it.Title)
		}
		if t == "" {
			t = strings.TrimSpace(it.Step)
		}
		if t == "" {
			t = strings.TrimSpace(it.ActiveForm)
		}
		if t != "" {
			out = append(out, PlanStep{Title: t, Status: NormalizePlanStepStatus(it.Status)})
		}
	}
	return out
}

func planListsOverlap(a, b []PlanStep) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	seen := make(map[string]struct{}, len(a))
	for _, s := range a {
		if t := strings.TrimSpace(s.Title); t != "" {
			seen[t] = struct{}{}
		}
	}
	for _, s := range b {
		if _, ok := seen[strings.TrimSpace(s.Title)]; ok {
			return true
		}
	}
	return false
}

// ParsePlanIntroFromJSON extracts an optional overview sentence (`intro` or
// `explanation`) from a plan/checklist tool input JSON payload.
func ParsePlanIntroFromJSON(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var p struct {
		Intro       string `json:"intro"`
		Explanation string `json:"explanation"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return ""
	}
	if intro := strings.TrimSpace(p.Intro); intro != "" {
		return intro
	}
	return strings.TrimSpace(p.Explanation)
}

// ParsePlanStepsFromJSON parses structured task steps from ACP `plan` notifications
// or TodoWrite / update_plan / update_steps tool inputs.
func ParsePlanStepsFromJSON(raw []byte) ([]PlanStep, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var p struct {
		Items   []rawPlanItem `json:"items"`
		Entries []rawPlanItem `json:"entries"`
		Steps   []rawPlanItem `json:"steps"`
		Plan    []rawPlanItem `json:"plan"`
		Todos   []rawPlanItem `json:"todos"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, false
	}
	for _, list := range [][]rawPlanItem{p.Items, p.Entries, p.Steps, p.Plan, p.Todos} {
		if steps := parseRawPlanItems(list); len(steps) > 0 {
			return steps, true
		}
	}
	return nil, false
}

// ApplyPlanUpdateJSON applies either a full checklist replacement (`items` /
// `steps` / `plan` / `todos` / `entries`) or a lightweight incremental update
// (`advance`, 1-based `done`, `start`, `fail`) and optional `intro` /
// `explanation` onto the turn's previous checklist state.
func ApplyPlanUpdateJSON(prev []PlanStep, prevIntro string, raw []byte) ([]PlanStep, string, bool) {
	if len(raw) == 0 {
		return nil, "", false
	}
	var p struct {
		Intro       string        `json:"intro"`
		Explanation string        `json:"explanation"`
		Items       []rawPlanItem `json:"items"`
		Entries     []rawPlanItem `json:"entries"`
		Steps       []rawPlanItem `json:"steps"`
		Plan        []rawPlanItem `json:"plan"`
		Todos       []rawPlanItem `json:"todos"`
		Advance     bool          `json:"advance"`
		Done        flexIntList   `json:"done"`
		Start       flexIntList   `json:"start"`
		Fail        flexIntList   `json:"fail"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, "", false
	}
	newIntro := strings.TrimSpace(p.Intro)
	if newIntro == "" {
		newIntro = strings.TrimSpace(p.Explanation)
	}

	var parsedSteps []PlanStep
	for _, list := range [][]rawPlanItem{p.Items, p.Entries, p.Steps, p.Plan, p.Todos} {
		if steps := parseRawPlanItems(list); len(steps) > 0 {
			parsedSteps = steps
			break
		}
	}

	var next []PlanStep
	intro := strings.TrimSpace(prevIntro)
	changed := false

	if len(parsedSteps) > 0 {
		next = parsedSteps
		changed = true
		if newIntro != "" {
			intro = newIntro
		} else if !planListsOverlap(prev, parsedSteps) {
			intro = ""
		}
	} else {
		if len(prev) == 0 {
			return nil, "", false
		}
		next = append([]PlanStep(nil), prev...)
		if newIntro != "" {
			intro = newIntro
			changed = true
		}
	}

	if p.Advance && len(next) > 0 {
		activeIdx := -1
		for i := range next {
			if next[i].Status == "in_progress" {
				activeIdx = i
				break
			}
		}
		if activeIdx < 0 {
			for i := range next {
				if next[i].Status == "interrupted" {
					activeIdx = i
					break
				}
			}
		}
		if activeIdx >= 0 {
			next[activeIdx].Status = "done"
			changed = true
			promoted := false
			for i := activeIdx + 1; i < len(next); i++ {
				if next[i].Status == "pending" {
					next[i].Status = "in_progress"
					promoted = true
					break
				}
			}
			if !promoted {
				for i := 0; i < activeIdx; i++ {
					if next[i].Status == "pending" {
						next[i].Status = "in_progress"
						break
					}
				}
			}
		} else {
			for i := range next {
				if next[i].Status == "pending" {
					next[i].Status = "in_progress"
					changed = true
					break
				}
			}
		}
	}

	for _, n := range p.Done {
		if n >= 1 && n <= len(next) {
			next[n-1].Status = "done"
			changed = true
		}
	}
	for _, n := range p.Fail {
		if n >= 1 && n <= len(next) {
			next[n-1].Status = "failed"
			changed = true
		}
	}
	for _, n := range p.Start {
		if n >= 1 && n <= len(next) {
			next[n-1].Status = "in_progress"
			changed = true
		}
	}

	if !changed {
		return nil, "", false
	}
	return next, intro, true
}

// latestHistoryPlan returns a cloned copy of the most recent assistant
// message's checklist from prior turns, so incremental follow-up updates
// (such as {"done": [3, 4]} or {"advance": true}) can continue the previous
// list without emitting a stale card on unrelated turns.
func latestHistoryPlan(history []Message) ([]PlanStep, string) {
	for i := len(history) - 1; i >= 0; i-- {
		m := history[i]
		if m.Role == "assistant" && len(m.PlanSteps) > 0 {
			return slices.Clone(m.PlanSteps), strings.TrimSpace(m.PlanIntro)
		}
	}
	return nil, ""
}
