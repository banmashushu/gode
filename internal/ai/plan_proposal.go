package ai

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// PlanProposal is a structured implementation plan attached to an assistant
// message and rendered as a dedicated Claude-Code-style Plan Card with
// Approve & Implement / Revise / Dismiss actions.
type PlanProposal struct {
	Title    string   `json:"title,omitempty"`
	Summary  string   `json:"summary,omitempty"`
	Content  string   `json:"content"`
	FilePath string   `json:"file_path,omitempty"`
	Steps    []string `json:"steps,omitempty"`
	Source   string   `json:"source,omitempty"` // "exit_plan_mode", "plan_fence", "plan_mode"
	Status   string   `json:"status,omitempty"` // "", "approved", "dismissed"
}

const (
	PlanSourceExitPlanMode = "exit_plan_mode"
	PlanSourceFence        = "plan_fence"
	PlanSourceModePlan     = "plan_mode"

	PlanStatusPending   = ""
	PlanStatusApproved  = "approved"
	PlanStatusDismissed = "dismissed"

	maxPlanFileBytes = 256 * 1024
)

func (p *PlanProposal) clone() *PlanProposal {
	if p == nil {
		return nil
	}
	cp := *p
	cp.Steps = slices.Clone(p.Steps)
	return &cp
}

func (p *PlanProposal) normalize() {
	if p == nil {
		return
	}
	p.Content = strings.TrimSpace(p.Content)
	p.Title = strings.TrimSpace(p.Title)
	p.Summary = strings.TrimSpace(p.Summary)
	p.FilePath = strings.TrimSpace(p.FilePath)
	if p.Title == "" {
		p.Title = ExtractPlanTitle(p.Content)
	}
	if p.Summary == "" {
		p.Summary = ExtractPlanSummary(p.Content)
	}
	if len(p.Steps) == 0 {
		p.Steps = ExtractPlanSteps(p.Content)
	}
}

func isShortContinuationPrompt(text string) bool {
	low := strings.ToLower(strings.TrimSpace(text))
	if low == "" || len([]rune(low)) > 24 {
		return false
	}
	cleaned := strings.Trim(low, " \t\r\n.,!?;:。，！？；：")
	if cleaned == "" {
		return false
	}
	for _, exact := range []string{
		"继续", "继续吧", "继续查", "继续写", "继续做", "继续分析", "继续完成", "继续执行", "继续推进",
		"接着", "接着来", "接着查", "接着写", "接着做", "往下继续",
		"continue", "go on", "keep going", "resume", "carry on", "proceed", "please continue",
	} {
		if cleaned == exact {
			return true
		}
	}
	return false
}

func (req TurnRequest) wantsPlanProposal() bool {
	if req.DisableTools || req.interactiveAt.IsZero() || req.schedulePermission != "" {
		return false
	}
	if req.Mode == ModePlan {
		return true
	}
	if req.Mode != ModeAgent {
		return false
	}
	matches := func(text string) bool {
		low := strings.ToLower(strings.TrimSpace(text))
		if low == "" {
			return false
		}
		for _, kw := range []string{
			"技术方案", "实现方案", "设计方案", "实施方案", "改造方案", "重构方案", "开发方案",
			"出个方案", "出一个方案", "给个方案", "先给方案", "先出方案", "先做规划", "先规划",
			"架构设计", "规划一下", "制定计划", "实现计划", "实施计划", "先不要改", "先别改", "不要直接改",
			"spec文档", "spec 文档", "规格文档", "技术规格", "出一个spec", "出个spec", "先出spec", "先写spec", "写个spec", "写一份spec",
			"出一个 spec", "出个 spec", "先出 spec", "先写 spec", "写个 spec", "写一份 spec",
			"implementation plan", "technical design", "design doc", "design spec", "technical spec", "write a spec", "draft a spec",
			"propose a plan", "make a plan", "draft a plan", "plan before", "before coding", "without editing",
		} {
			if strings.Contains(low, kw) {
				return true
			}
		}
		return false
	}
	if matches(req.Prompt) {
		return true
	}
	continuation := isShortContinuationPrompt(req.Prompt)
	checkedPriorUser := false
	for i := len(req.History) - 1; i >= 0 && i >= len(req.History)-3; i-- {
		m := req.History[i]
		if m.PlanProposal != nil {
			if m.PlanProposal.Status == PlanStatusPending {
				return true
			}
			// An earlier plan was already approved or dismissed; do not re-trigger
			// plan mode from the older user request on a "继续" follow-up.
			return false
		}
		if continuation && !checkedPriorUser && m.Role == "user" {
			checkedPriorUser = true
			if matches(m.Text) {
				return true
			}
		}
	}
	return false
}

func planProposalInstructions() string {
	return "When presenting an implementation plan for user review before making code changes, wrap the complete Markdown plan inside a single standalone ~~~~gode-plan ... ~~~~ fence (or submit it via ExitPlanMode) so Gode displays it as an interactive Plan Card with Approve & Implement. Keep brief context outside the fence; do not use the gode-plan fence for unrelated code examples."
}

// ParsePlanProposal extracts a standalone top-level ```gode-plan or ~~~~gode-plan
// fenced block from text, supporting nested code fences (e.g. ```go inside ~~~~gode-plan)
// as well as either raw Markdown or JSON {title, summary, content, steps} payloads.
func ParsePlanProposal(text string) (string, *PlanProposal) {
	if !strings.Contains(text, "gode-plan") {
		return text, nil
	}
	var marker byte
	var width, start, bodyStart int
	var collecting bool
	for offset := 0; offset < len(text); {
		next := strings.IndexByte(text[offset:], '\n')
		lineEnd := len(text)
		nextOffset := len(text)
		if next >= 0 {
			lineEnd = offset + next
			nextOffset = lineEnd + 1
		}
		line := strings.TrimSuffix(text[offset:lineEnd], "\r")
		i := 0
		for i < len(line) && i < 3 && line[i] == ' ' {
			i++
		}
		if i < len(line) && (line[i] == '`' || line[i] == '~') {
			ch := line[i]
			j := i
			for j < len(line) && line[j] == ch {
				j++
			}
			n := j - i
			info := strings.TrimSpace(line[j:])
			switch {
			case width > 0 && marker == ch && n >= width && info == "":
				if collecting {
					body := strings.TrimSpace(text[bodyStart:offset])
					if prop := decodePlanProposalBody(body); prop != nil {
						before := strings.TrimRight(text[:start], " \t\r\n")
						after := strings.TrimLeft(text[nextOffset:], " \t\r\n")
						visible := before
						if before != "" && after != "" {
							visible = before + "\n\n" + after
						} else if after != "" {
							visible = after
						}
						prop.Source = PlanSourceFence
						prop.normalize()
						return visible, prop
					}
				}
				width, collecting = 0, false
			case width == 0 && n >= 3 && (ch != '`' || !strings.ContainsRune(info, '`')):
				marker, width = ch, n
				if i == 0 && strings.EqualFold(info, "gode-plan") {
					collecting = true
					start = offset
					bodyStart = nextOffset
				}
			}
		}
		offset = nextOffset
	}
	return text, nil
}

func decodePlanProposalBody(body string) *PlanProposal {
	body = strings.TrimSpace(body)
	if body == "" {
		return nil
	}
	if strings.HasPrefix(body, "{") {
		var raw struct {
			Title    string   `json:"title"`
			Summary  string   `json:"summary"`
			Content  string   `json:"content"`
			Plan     string   `json:"plan"`
			FilePath string   `json:"file_path"`
			Steps    []string `json:"steps"`
		}
		if err := json.Unmarshal([]byte(body), &raw); err == nil {
			content := strings.TrimSpace(raw.Content)
			if content == "" {
				content = strings.TrimSpace(raw.Plan)
			}
			if content != "" {
				return &PlanProposal{
					Title:    strings.TrimSpace(raw.Title),
					Summary:  strings.TrimSpace(raw.Summary),
					Content:  content,
					FilePath: strings.TrimSpace(raw.FilePath),
					Steps:    raw.Steps,
				}
			}
		}
	}
	return &PlanProposal{Content: body}
}

var planFilePathPattern = regexp.MustCompile(`([^\s"'` + "`" + `()]+[/\\]\.claude[/\\]plans[/\\][^\s"'` + "`" + `()]+\.md)`)

// ExtractExitPlanProposal extracts a PlanProposal from Claude CLI's ExitPlanMode
// tool_use input and/or tool_use_result payload (falling back to reading an
// existing ~/.claude/plans/*.md file if referenced).
func ExtractExitPlanProposal(inputJSON string, toolResult json.RawMessage, resultText string) *PlanProposal {
	var in struct {
		Plan         string `json:"plan"`
		Content      string `json:"content"`
		Title        string `json:"title"`
		Summary      string `json:"summary"`
		PlanFilePath string `json:"planFilePath"`
		PlanFile     string `json:"plan_file_path"`
		FilePath     string `json:"filePath"`
		FilePathAlt  string `json:"file_path"`
		Path         string `json:"path"`
	}
	if strings.TrimSpace(inputJSON) != "" {
		_ = json.Unmarshal([]byte(inputJSON), &in)
	}
	var res struct {
		Plan         string `json:"plan"`
		Content      string `json:"content"`
		Title        string `json:"title"`
		Summary      string `json:"summary"`
		FilePath     string `json:"filePath"`
		FilePathAlt  string `json:"file_path"`
		PlanFilePath string `json:"planFilePath"`
	}
	if len(toolResult) > 0 {
		_ = json.Unmarshal(toolResult, &res)
	}

	content := firstNonEmpty(res.Plan, res.Content, in.Plan, in.Content)
	filePath := firstNonEmpty(res.FilePath, res.FilePathAlt, res.PlanFilePath, in.PlanFilePath, in.PlanFile, in.FilePath, in.FilePathAlt, in.Path)
	if filePath == "" && resultText != "" {
		if m := planFilePathPattern.FindStringSubmatch(resultText); m != nil {
			filePath = m[1]
		}
	}
	if content == "" && filePath != "" {
		if disk := readAllowedPlanFile(filePath); disk != "" {
			content = disk
		}
	}
	if content == "" {
		return nil
	}
	prop := &PlanProposal{
		Title:    firstNonEmpty(res.Title, in.Title),
		Summary:  firstNonEmpty(res.Summary, in.Summary),
		Content:  content,
		FilePath: filePath,
		Source:   PlanSourceExitPlanMode,
	}
	prop.normalize()
	return prop
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// readAllowedPlanFile reads a Claude plan Markdown file safely (bounded to
// 256 KiB and restricted to regular .md files under a .claude/plans directory).
func readAllowedPlanFile(rawPath string) string {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[2:])
		}
	}
	clean := filepath.Clean(p)
	if !strings.EqualFold(filepath.Ext(clean), ".md") {
		return ""
	}
	slash := filepath.ToSlash(clean)
	if !strings.Contains(slash, "/.claude/plans/") {
		return ""
	}
	info, err := os.Stat(clean)
	if err != nil || info.IsDir() || info.Size() <= 0 || info.Size() > maxPlanFileBytes {
		return ""
	}
	data, err := os.ReadFile(clean)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

var (
	numberedStepPattern = regexp.MustCompile(`^\s*\d+[.)、]\s+(.+)$`)
	checkboxStepPattern = regexp.MustCompile(`^\s*[-*+]\s+\[[ xX]\]\s+(.+)$`)
)

// ExtractPlanTitle derives a concise display title from a Markdown plan.
func ExtractPlanTitle(content string) string {
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			title := strings.TrimSpace(strings.TrimLeft(line, "#"))
			title = stripInlineMarkdown(title)
			if title != "" {
				return truncatePreview(title, 72)
			}
		}
	}
	for _, raw := range strings.Split(content, "\n") {
		line := stripInlineMarkdown(strings.TrimSpace(raw))
		if line != "" && !strings.HasPrefix(line, "```") && !strings.HasPrefix(line, "~~~") {
			return truncatePreview(line, 72)
		}
	}
	return "实施规划"
}

// ExtractPlanSummary extracts the first concise non-heading overview line.
func ExtractPlanSummary(content string) string {
	inFence := false
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence || line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "---") || strings.HasPrefix(line, "|") {
			continue
		}
		clean := stripInlineMarkdown(line)
		clean = strings.TrimLeft(clean, "-*+• ")
		if clean != "" {
			return truncatePreview(clean, 140)
		}
	}
	return ""
}

// ExtractPlanSteps collects top-level numbered/checkbox steps (or level-2/3 headings)
// from a Markdown plan for compact step-count badges and preview rows.
func ExtractPlanSteps(content string) []string {
	var numbered, headings []string
	inFence := false
	for _, raw := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence || trimmed == "" {
			continue
		}
		if m := checkboxStepPattern.FindStringSubmatch(raw); m != nil {
			if s := stripInlineMarkdown(m[1]); s != "" {
				numbered = append(numbered, truncatePreview(s, 96))
			}
			continue
		}
		// Top-level numbered steps (at most 2 spaces indent)
		if len(raw)-len(strings.TrimLeft(raw, " ")) <= 2 {
			if m := numberedStepPattern.FindStringSubmatch(raw); m != nil {
				if s := stripInlineMarkdown(m[1]); s != "" {
					numbered = append(numbered, truncatePreview(s, 96))
				}
				continue
			}
		}
		if strings.HasPrefix(trimmed, "## ") || strings.HasPrefix(trimmed, "### ") {
			h := stripInlineMarkdown(strings.TrimSpace(strings.TrimLeft(trimmed, "#")))
			if h != "" {
				headings = append(headings, truncatePreview(h, 96))
			}
		}
	}
	steps := numbered
	if len(steps) < 2 && len(headings) >= 2 {
		steps = headings
	}
	if len(steps) > 12 {
		steps = steps[:12]
	}
	return steps
}

func stripInlineMarkdown(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "**", "")
	s = strings.ReplaceAll(s, "__", "")
	s = strings.ReplaceAll(s, "`", "")
	return strings.TrimSpace(s)
}

func looksLikeImplementationPlan(text string) bool {
	trimmed := strings.TrimSpace(text)
	if len(trimmed) < 60 {
		return false
	}
	if len(ExtractPlanSteps(trimmed)) >= 2 {
		return true
	}
	hasHeading := false
	bulletCount := 0
	for _, raw := range strings.Split(trimmed, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "# ") || strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "### ") {
			hasHeading = true
		}
		if strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") {
			bulletCount++
		}
	}
	return hasHeading || bulletCount >= 3 || strings.Count(trimmed, "\n") >= 3
}

// capturePlanProposal attaches a PlanProposal to an interactive assistant reply
// when:
//  1. A native ExitPlanMode proposal was already emitted during streaming, OR
//  2. The reply contains a standalone ```gode-plan / ~~~~gode-plan fence (works in BOTH Agent & Plan mode), OR
//  3. The reply is a structured plan produced in ModePlan.
func (m *Message) capturePlanProposal(req TurnRequest) {
	if m == nil || m.Role != "assistant" || m.ScheduleProposal != nil {
		return
	}
	if m.PlanProposal != nil {
		m.PlanProposal.normalize()
		if len(m.PlanProposal.Steps) == 0 && len(m.PlanSteps) > 0 {
			for _, st := range m.PlanSteps {
				m.PlanProposal.Steps = append(m.PlanProposal.Steps, st.Title)
			}
		}
		return
	}

	// 1. Check explicit gode-plan fence (works in Agent AND Plan mode across all backends).
	for i := len(m.Blocks) - 1; i >= 0; i-- {
		if m.Blocks[i].Type != "text" || !strings.Contains(m.Blocks[i].Text, "gode-plan") {
			continue
		}
		visible, prop := ParsePlanProposal(m.Blocks[i].Text)
		if prop != nil {
			if strings.TrimSpace(visible) == "" {
				m.Blocks = slices.Delete(m.Blocks, i, i+1)
			} else {
				m.Blocks[i].Text = visible
			}
			m.PlanProposal = prop
			return
		}
	}
	if strings.Contains(m.Text, "gode-plan") {
		if visible, prop := ParsePlanProposal(m.Text); prop != nil {
			m.Text = visible
			m.PlanProposal = prop
			return
		}
	}

	// 2. Auto-promote structured ModePlan responses into a Plan Card.
	if req.Mode != ModePlan || req.DisableTools || req.schedulePermission != "" || req.interactiveAt.IsZero() {
		return
	}
	plain := strings.TrimSpace(m.PlainText())
	if !looksLikeImplementationPlan(plain) && len(m.PlanSteps) == 0 {
		return
	}
	if plain == "" {
		return
	}
	prop := &PlanProposal{
		Content: plain,
		Source:  PlanSourceModePlan,
	}
	prop.normalize()
	if len(prop.Steps) == 0 && len(m.PlanSteps) > 0 {
		for _, st := range m.PlanSteps {
			prop.Steps = append(prop.Steps, st.Title)
		}
	}
	m.PlanProposal = prop
}
