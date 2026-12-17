package godeplugin

import (
	"encoding/base64"
	"math"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	MaxMarkdownBytes         = 256 << 10
	MaxMarkdownLines         = 4096
	MaxMarkdownTableCols     = 32
	MaxMarkdownTableCells    = 4096
	MaxWidgetImageBytes      = 512 << 10
	MaxWidgetImageTotalBytes = 2 << 20
	MaxWidgetImagesPerView   = 16
	MaxWidgetImageDim        = 2048
	MaxWidgetImagePixels     = 1 << 20 // 1M px -> 4 MiB RGBA
	MaxListItemsPerView      = 2000
	MaxTreeDepth             = 32
)

type CardProps struct {
	Title    string `json:"title,omitempty"`
	Subtitle string `json:"subtitle,omitempty"`
}

type DividerProps struct {
	Direction string `json:"direction,omitempty"` // "", "horizontal", "vertical"
}

type ProgressProps struct {
	Value         *float64 `json:"value,omitempty"` // 0..1 when not indeterminate
	Indeterminate bool     `json:"indeterminate,omitempty"`
	Label         string   `json:"label,omitempty"`
}

type MarkdownProps struct {
	Text string `json:"text"`
}

type ImageProps struct {
	Data   string  `json:"data"` // base64 PNG/JPEG/WebP
	Width  float32 `json:"width,omitempty"`
	Height float32 `json:"height,omitempty"`
	Fit    string  `json:"fit,omitempty"` // "", "contain", "cover", "fill"
}

type SplitProps struct {
	Direction string  `json:"direction,omitempty"` // "", "horizontal", "vertical"
	Ratio     float32 `json:"ratio,omitempty"`     // 0.1..0.9 (default 0.5)
	MinFirst  float32 `json:"minFirst,omitempty"`  // >= 0
	MinSecond float32 `json:"minSecond,omitempty"` // >= 0
}

type ListItem struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Subtitle string `json:"subtitle,omitempty"`
	Badge    string `json:"badge,omitempty"`
	Tone     string `json:"tone,omitempty"`
}

type ListProps struct {
	Items      []ListItem `json:"items"`
	Selected   string     `json:"selected,omitempty"`
	Searchable bool       `json:"searchable,omitempty"`
}

type TreeNode struct {
	ID         string     `json:"id"`
	Title      string     `json:"title"`
	Subtitle   string     `json:"subtitle,omitempty"`
	Badge      string     `json:"badge,omitempty"`
	Tone       string     `json:"tone,omitempty"`
	Expandable bool       `json:"expandable,omitempty"`
	Expanded   bool       `json:"expanded,omitempty"`
	Children   []TreeNode `json:"children,omitempty"`
}

type TreeProps struct {
	Nodes    []TreeNode `json:"nodes"`
	Selected string     `json:"selected,omitempty"`
}

func isWidgetControl(typ string) bool {
	switch typ {
	case "card", "badge", "divider", "progress", "markdown", "image", "split", "list", "tree":
		return true
	}
	return false
}

func isContainerControl(typ string) bool {
	switch typ {
	case "row", "column", "card", "split":
		return true
	}
	return false
}

// IsViewOnlyWidgetEvent reports whether a widget event updates only view-local
// presentation (never document content or history).
func IsViewOnlyWidgetEvent(typ string) bool {
	switch typ {
	case "list.select", "tree.select", "tree.toggle":
		return true
	}
	return false
}

func widgetReadOnlyEvent(typ string) bool {
	return IsViewOnlyWidgetEvent(typ)
}

// validateMarkdownBudget prevents GFM table-expansion OOM bombs where a compact
// pipe-heavy markdown payload expands into millions of cells during parsing.
func validateMarkdownBudget(text string) error {
	if len(text) > MaxMarkdownBytes {
		return viewError(CodeLimit, "Markdown exceeds 256 KiB")
	}
	lines := strings.Split(text, "\n")
	if len(lines) > MaxMarkdownLines {
		return viewError(CodeLimit, "Markdown exceeds %d lines", MaxMarkdownLines)
	}
	totalTableCells := 0
	inTable := false
	tableCols := 0
	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if !inTable {
			// Detect GFM table header + delimiter row pair.
			if i+1 < len(lines) && strings.Contains(trimmed, "|") && isMarkdownTableDelimiter(strings.TrimSpace(lines[i+1])) {
				cols := countPipeCols(trimmed)
				if cols > MaxMarkdownTableCols {
					return viewError(CodeLimit, "Markdown table exceeds %d columns", MaxMarkdownTableCols)
				}
				if cols > 0 {
					inTable = true
					tableCols = cols
					totalTableCells += cols
					i++ // skip delimiter line
					if totalTableCells > MaxMarkdownTableCells {
						return viewError(CodeLimit, "Markdown tables exceed %d cells", MaxMarkdownTableCells)
					}
				}
			}
			continue
		}
		if trimmed == "" || !strings.Contains(trimmed, "|") {
			inTable = false
			tableCols = 0
			continue
		}
		if countPipeCols(trimmed) > MaxMarkdownTableCols {
			return viewError(CodeLimit, "Markdown table exceeds %d columns", MaxMarkdownTableCols)
		}
		totalTableCells += tableCols
		if totalTableCells > MaxMarkdownTableCells {
			return viewError(CodeLimit, "Markdown tables exceed %d cells", MaxMarkdownTableCells)
		}
	}
	return nil
}

func isMarkdownTableDelimiter(line string) bool {
	if line == "" || !strings.Contains(line, "-") || !strings.Contains(line, "|") {
		return false
	}
	for _, r := range line {
		switch r {
		case '|', '-', ':', ' ', '\t':
		default:
			return false
		}
	}
	return true
}

func countPipeCols(line string) int {
	s := strings.TrimSpace(line)
	s = strings.TrimPrefix(s, "|")
	s = strings.TrimSuffix(s, "|")
	if strings.TrimSpace(s) == "" {
		return 0
	}
	return strings.Count(s, "|") + 1
}

func finiteRange(v float64, lo, hi float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= lo && v <= hi
}

func validateWidgetControl(n *Node, depth int, totalNodes, totalListItems, totalImages, totalImageBytes *int) error {
	p := n.Props
	switch n.Type {
	case "card":
		if p.Card != nil {
			if len(p.Card.Title) > 512 || len(p.Card.Subtitle) > 512 || !utf8.ValidString(p.Card.Title) || !utf8.ValidString(p.Card.Subtitle) {
				return viewError(CodeValidation, "Invalid card title or subtitle on %s", n.ID)
			}
		}
		if len(n.Events) > 0 {
			return viewError(CodeValidation, "Card %s cannot declare events", n.ID)
		}
	case "badge":
		if strings.TrimSpace(p.Text) == "" || len(p.Text) > 64 || !utf8.ValidString(p.Text) {
			return viewError(CodeValidation, "Invalid badge text on %s", n.ID)
		}
		if len(n.Events) > 0 {
			return viewError(CodeValidation, "Badge %s cannot declare events", n.ID)
		}
	case "divider":
		if p.Divider != nil {
			switch p.Divider.Direction {
			case "", "horizontal", "vertical":
			default:
				return viewError(CodeValidation, "Invalid divider direction on %s", n.ID)
			}
		}
		if len(n.Events) > 0 {
			return viewError(CodeValidation, "Divider %s cannot declare events", n.ID)
		}
	case "progress":
		if p.Progress == nil {
			return viewError(CodeValidation, "Missing progress props on %s", n.ID)
		}
		pr := p.Progress
		if len(pr.Label) > 256 || !utf8.ValidString(pr.Label) {
			return viewError(CodeValidation, "Invalid progress label on %s", n.ID)
		}
		if pr.Indeterminate {
			if pr.Value != nil {
				return viewError(CodeValidation, "Indeterminate progress %s must omit value", n.ID)
			}
		} else {
			if pr.Value == nil || !finiteRange(*pr.Value, 0, 1) {
				return viewError(CodeValidation, "Progress %s requires finite value in [0, 1]", n.ID)
			}
		}
		if len(n.Events) > 0 {
			return viewError(CodeValidation, "Progress %s cannot declare events", n.ID)
		}
	case "markdown":
		if p.Markdown == nil || !utf8.ValidString(p.Markdown.Text) {
			return viewError(CodeValidation, "Invalid markdown props on %s", n.ID)
		}
		if err := validateMarkdownBudget(p.Markdown.Text); err != nil {
			return err
		}
		if len(n.Events) > 0 {
			return viewError(CodeValidation, "Markdown %s cannot declare events", n.ID)
		}
	case "image":
		if p.Image == nil || p.Image.Data == "" {
			return viewError(CodeValidation, "Missing image data on %s", n.ID)
		}
		*totalImages++
		if *totalImages > MaxWidgetImagesPerView {
			return viewError(CodeLimit, "View exceeds %d images", MaxWidgetImagesPerView)
		}
		img := p.Image
		maxB64 := ((MaxWidgetImageBytes + 2) / 3) * 4
		if len(img.Data) > maxB64 {
			return viewError(CodeLimit, "Image on %s exceeds 512 KiB", n.ID)
		}
		raw, err := base64.StdEncoding.DecodeString(img.Data)
		if err != nil || len(raw) == 0 {
			return viewError(CodeValidation, "Invalid base64 image on %s", n.ID)
		}
		if len(raw) > MaxWidgetImageBytes {
			return viewError(CodeLimit, "Image on %s exceeds 512 KiB", n.ID)
		}
		*totalImageBytes += len(raw)
		if *totalImageBytes > MaxWidgetImageTotalBytes {
			return viewError(CodeLimit, "View image payload exceeds 2 MiB")
		}
		if !finiteRange(float64(img.Width), 0, 4096) || !finiteRange(float64(img.Height), 0, 4096) {
			return viewError(CodeValidation, "Invalid image dimensions on %s", n.ID)
		}
		switch img.Fit {
		case "", "contain", "cover", "fill":
		default:
			return viewError(CodeValidation, "Invalid image fit %q on %s", img.Fit, n.ID)
		}
		if len(n.Events) > 0 {
			return viewError(CodeValidation, "Image %s cannot declare events", n.ID)
		}
	case "split":
		if len(n.Children) != 2 {
			return viewError(CodeValidation, "Split %s must have exactly 2 children", n.ID)
		}
		if p.Split != nil {
			sp := p.Split
			switch sp.Direction {
			case "", "horizontal", "vertical":
			default:
				return viewError(CodeValidation, "Invalid split direction on %s", n.ID)
			}
			if sp.Ratio != 0 && !finiteRange(float64(sp.Ratio), 0.1, 0.9) {
				return viewError(CodeValidation, "Split ratio on %s must be in [0.1, 0.9]", n.ID)
			}
			if !finiteRange(float64(sp.MinFirst), 0, 2048) || !finiteRange(float64(sp.MinSecond), 0, 2048) {
				return viewError(CodeValidation, "Invalid split min sizes on %s", n.ID)
			}
		}
		if len(n.Events) > 0 {
			return viewError(CodeValidation, "Split %s cannot declare events", n.ID)
		}
	case "list":
		if p.List == nil {
			return viewError(CodeValidation, "Missing list props on %s", n.ID)
		}
		*totalListItems += len(p.List.Items)
		if *totalListItems > MaxListItemsPerView {
			return viewError(CodeLimit, "List items exceed %d per view", MaxListItemsPerView)
		}
		ids := make(map[string]bool, len(p.List.Items))
		for _, item := range p.List.Items {
			if !ValidSurfaceID(item.ID) || ids[item.ID] || strings.TrimSpace(item.Title) == "" ||
				!utf8.ValidString(item.Title) || !utf8.ValidString(item.Subtitle) || !utf8.ValidString(item.Badge) || !validTone(item.Tone) {
				return viewError(CodeValidation, "Invalid or duplicate list item on %s", n.ID)
			}
			ids[item.ID] = true
		}
		if p.List.Selected != "" && !ids[p.List.Selected] {
			return viewError(CodeValidation, "Unknown list selection %q on %s", p.List.Selected, n.ID)
		}
		seenEv := make(map[string]bool, len(n.Events))
		for _, ev := range n.Events {
			if (ev != "list.select" && ev != "list.activate") || seenEv[ev] {
				return viewError(CodeValidation, "Invalid list event %q on %s", ev, n.ID)
			}
			seenEv[ev] = true
		}
	case "tree":
		if p.Tree == nil {
			return viewError(CodeValidation, "Missing tree props on %s", n.ID)
		}
		ids := make(map[string]bool)
		var visitTree func([]TreeNode, int) error
		visitTree = func(nodes []TreeNode, d int) error {
			if d > MaxTreeDepth {
				return viewError(CodeLimit, "Tree %s exceeds max depth", n.ID)
			}
			for _, tn := range nodes {
				*totalNodes++
				if *totalNodes > MaxViewNodes {
					return viewError(CodeLimit, "Native view exceeds node limit")
				}
				if !ValidSurfaceID(tn.ID) || ids[tn.ID] || strings.TrimSpace(tn.Title) == "" ||
					!utf8.ValidString(tn.Title) || !utf8.ValidString(tn.Subtitle) || !utf8.ValidString(tn.Badge) || !validTone(tn.Tone) {
					return viewError(CodeValidation, "Invalid or duplicate tree node on %s", n.ID)
				}
				ids[tn.ID] = true
				if len(tn.Children) > 0 {
					if err := visitTree(tn.Children, d+1); err != nil {
						return err
					}
				}
			}
			return nil
		}
		if err := visitTree(p.Tree.Nodes, depth); err != nil {
			return err
		}
		if p.Tree.Selected != "" && !ids[p.Tree.Selected] {
			return viewError(CodeValidation, "Unknown tree selection %q on %s", p.Tree.Selected, n.ID)
		}
		seenEv := make(map[string]bool, len(n.Events))
		for _, ev := range n.Events {
			if (ev != "tree.select" && ev != "tree.activate" && ev != "tree.toggle") || seenEv[ev] {
				return viewError(CodeValidation, "Invalid tree event %q on %s", ev, n.ID)
			}
			seenEv[ev] = true
		}
	}
	return nil
}

func validateWidgetPropsOwnership(n *Node) error {
	p := n.Props
	if n.Type != "card" && p.Card != nil ||
		n.Type != "divider" && p.Divider != nil ||
		n.Type != "progress" && p.Progress != nil ||
		n.Type != "markdown" && p.Markdown != nil ||
		n.Type != "image" && p.Image != nil ||
		n.Type != "split" && p.Split != nil ||
		n.Type != "list" && p.List != nil ||
		n.Type != "tree" && p.Tree != nil ||
		n.Type != "canvas" && p.Canvas != nil ||
		n.Type != "bitmap" && p.Bitmap != nil {
		return viewError(CodeValidation, "Unexpected widget properties on %s", n.ID)
	}
	return nil
}

func validateWidgetEvent(n *Node, event EventRequest) error {
	if n.Props.ReadOnly && !widgetReadOnlyEvent(event.Type) {
		return viewError(CodeForbidden, "Read-only widget %s", n.ID)
	}
	val, valid := eventValue(event.Payload, "id")
	if !valid {
		return viewError(CodeValidation, "Invalid %s payload for %s", event.Type, n.ID)
	}
	id, ok := val.(string)
	if !ok || !ValidSurfaceID(id) {
		return viewError(CodeValidation, "Invalid target ID for %s on %s", event.Type, n.ID)
	}
	switch n.Type {
	case "list":
		if n.Props.List != nil && slices.ContainsFunc(n.Props.List.Items, func(it ListItem) bool { return it.ID == id }) {
			return nil
		}
	case "tree":
		if n.Props.Tree != nil && hasTreeNodeID(n.Props.Tree.Nodes, id) {
			return nil
		}
	}
	return viewError(CodeValidation, "Unknown target %q for %s on %s", id, event.Type, n.ID)
}

func hasTreeNodeID(nodes []TreeNode, id string) bool {
	for i := range nodes {
		if nodes[i].ID == id || hasTreeNodeID(nodes[i].Children, id) {
			return true
		}
	}
	return false
}

func cloneWidgetProps(p *NodeProps) {
	if p.Card != nil {
		cp := *p.Card
		p.Card = &cp
	}
	if p.Divider != nil {
		cp := *p.Divider
		p.Divider = &cp
	}
	if p.Progress != nil {
		cp := *p.Progress
		if cp.Value != nil {
			v := *cp.Value
			cp.Value = &v
		}
		p.Progress = &cp
	}
	if p.Markdown != nil {
		cp := *p.Markdown
		p.Markdown = &cp
	}
	if p.Image != nil {
		cp := *p.Image
		p.Image = &cp
	}
	if p.Split != nil {
		cp := *p.Split
		p.Split = &cp
	}
	if p.List != nil {
		cp := *p.List
		cp.Items = slices.Clone(cp.Items)
		p.List = &cp
	}
	if p.Tree != nil {
		cp := *p.Tree
		cp.Nodes = cloneTreeNodes(cp.Nodes)
		p.Tree = &cp
	}
	if p.Canvas != nil {
		cp := *p.Canvas
		p.Canvas = &cp
	}
	if p.Bitmap != nil {
		cp := *p.Bitmap
		p.Bitmap = &cp
	}
}

func cloneTreeNodes(nodes []TreeNode) []TreeNode {
	if nodes == nil {
		return nil
	}
	out := slices.Clone(nodes)
	for i := range out {
		out[i].Children = cloneTreeNodes(out[i].Children)
	}
	return out
}
