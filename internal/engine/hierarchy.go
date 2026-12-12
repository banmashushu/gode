package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/egoist/mygo/ui/editor"

	"gode/internal/lsp"
)

var _ HierarchyProvider = (*Engine)(nil)

const (
	defaultHierarchyMaxDepth = 2
	maxHierarchyMaxDepth     = 5
)

func clampHierarchyDepth(maxDepth int) int {
	if maxDepth <= 0 {
		return defaultHierarchyMaxDepth
	}
	if maxDepth > maxHierarchyMaxDepth {
		return maxHierarchyMaxDepth
	}
	return maxDepth
}

func normalizeCallHierarchyDirection(direction string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(direction)) {
	case "", "incoming":
		return "incoming", nil
	case "outgoing":
		return "outgoing", nil
	default:
		return "", fmt.Errorf("invalid call hierarchy direction %q (expected \"incoming\" or \"outgoing\")", direction)
	}
}

func normalizeTypeHierarchyDirection(direction string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(direction)) {
	case "", "subtypes":
		return "subtypes", nil
	case "supertypes":
		return "supertypes", nil
	default:
		return "", fmt.Errorf("invalid type hierarchy direction %q (expected \"supertypes\" or \"subtypes\")", direction)
	}
}

func hierarchyItemPos(sel, full lsp.Range) lsp.Position {
	zeroRange := lsp.Range{}
	if sel != zeroRange {
		return sel.Start
	}
	return full.Start
}

func hierarchyCycleKey(uri string, line1 int, name string) string {
	return fmt.Sprintf("%s:%d:%s", uri, line1, name)
}

func hierarchyNodePath(path, uri string) string {
	if strings.TrimSpace(path) != "" {
		return filepath.Clean(path)
	}
	if strings.TrimSpace(uri) != "" {
		return filepath.Clean(lsp.URIToPath(uri))
	}
	return ""
}

func (e *Engine) callHierarchyNode(item lsp.CallHierarchyItem, callSites []LocationInfo) HierarchyNode {
	pos := hierarchyItemPos(item.SelectionRange, item.Range)
	var absPath, relPath string
	if item.URI != "" {
		absPath = filepath.Clean(lsp.URIToPath(item.URI))
		relPath = e.VirtualRelPath(absPath)
	}
	line := pos.Line + 1
	col := pos.Character + 1
	rawCopy := item
	return HierarchyNode{
		Key:       hierarchyCycleKey(item.URI, line, item.Name),
		Name:      item.Name,
		Detail:    item.Detail,
		Kind:      lsp.SymbolKindName(item.Kind),
		Path:      absPath,
		RelPath:   relPath,
		Line:      line,
		Col:       col,
		CallSites: callSites,
		RawCall:   &rawCopy,
	}
}

func (e *Engine) typeHierarchyNode(item lsp.TypeHierarchyItem) HierarchyNode {
	pos := hierarchyItemPos(item.SelectionRange, item.Range)
	var absPath, relPath string
	if item.URI != "" {
		absPath = filepath.Clean(lsp.URIToPath(item.URI))
		relPath = e.VirtualRelPath(absPath)
	}
	line := pos.Line + 1
	col := pos.Character + 1
	rawCopy := item
	return HierarchyNode{
		Key:     hierarchyCycleKey(item.URI, line, item.Name),
		Name:    item.Name,
		Detail:  item.Detail,
		Kind:    lsp.SymbolKindName(item.Kind),
		Path:    absPath,
		RelPath: relPath,
		Line:    line,
		Col:     col,
		RawType: &rawCopy,
	}
}

func (e *Engine) locationsFromRanges(uri string, ranges []lsp.Range, previewCache map[string][]string) []LocationInfo {
	if len(ranges) == 0 || uri == "" {
		return nil
	}
	abs := filepath.Clean(lsp.URIToPath(uri))
	rel := e.VirtualRelPath(abs)
	out := make([]LocationInfo, 0, len(ranges))
	for _, r := range ranges {
		out = append(out, LocationInfo{
			Path:    abs,
			RelPath: rel,
			Line:    r.Start.Line + 1,
			Col:     r.Start.Character + 1,
			Preview: e.readLinePreviewCached(previewCache, abs, r.Start.Line),
		})
	}
	return out
}

func (e *Engine) lspClientForHierarchyPath(absPath string) *lsp.Client {
	if absPath != "" {
		clean := filepath.Clean(absPath)
		e.mu.RLock()
		doc := e.docs[clean]
		e.mu.RUnlock()
		if doc != nil {
			if c := e.getLSPForDoc(doc); c != nil {
				return c
			}
		}
		if c := e.getLSPForPath(clean); c != nil {
			return c
		}
		if c := e.getLSPForLang(e.detectLanguageIDForPath(clean)); c != nil {
			return c
		}
	}
	if active := e.allActiveLSPs(); len(active) > 0 {
		return active[0]
	}
	return nil
}

// PrepareCallHierarchyAtOffset resolves the call hierarchy root item(s) at byte offset in doc.
func (e *Engine) PrepareCallHierarchyAtOffset(ctx context.Context, doc *Document, offset int) ([]HierarchyNode, error) {
	if doc == nil || doc.Buffer == nil {
		return nil, e.lspNotReadyError(doc)
	}
	client := e.waitForLSP(ctx, doc)
	if client == nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, ctx.Err()
		}
		return nil, e.lspNotReadyError(doc)
	}
	e.syncDocToLSP(doc)
	pos := offsetToLSPPos(doc.Buffer, offset)
	items, err := client.PrepareCallHierarchy(ctx, doc.URI, pos)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	out := make([]HierarchyNode, 0, len(items))
	for _, it := range items {
		out = append(out, e.callHierarchyNode(it, nil))
	}
	return out, nil
}

// ExpandCallHierarchyNode lazily expands one level of incoming callers or outgoing callees
// for node. Any child whose canonical key appears in ancestors (or equals node.Key) is
// marked Cyclic=true so recursive call graphs never loop infinitely.
func (e *Engine) ExpandCallHierarchyNode(ctx context.Context, node HierarchyNode, direction string, ancestors map[string]bool) ([]HierarchyNode, error) {
	dir, err := normalizeCallHierarchyDirection(direction)
	if err != nil {
		return nil, err
	}
	if node.RawCall == nil {
		return nil, errors.New("call hierarchy node missing raw LSP item")
	}
	client := e.lspClientForHierarchyPath(hierarchyNodePath(node.Path, node.RawCall.URI))
	if client == nil {
		return nil, e.lspNotReadyError(nil)
	}
	return e.expandCallHierarchyWithClient(ctx, client, node, dir, ancestors)
}

func (e *Engine) expandCallHierarchyWithClient(ctx context.Context, client *lsp.Client, node HierarchyNode, dir string, ancestors map[string]bool) ([]HierarchyNode, error) {
	if node.RawCall == nil {
		return nil, errors.New("call hierarchy node missing raw LSP item")
	}
	previewCache := make(map[string][]string)
	if dir == "incoming" {
		calls, err := client.IncomingCalls(ctx, *node.RawCall)
		if err != nil || len(calls) == 0 {
			return nil, err
		}
		out := make([]HierarchyNode, 0, len(calls))
		for _, call := range calls {
			sites := e.locationsFromRanges(call.From.URI, call.FromRanges, previewCache)
			child := e.callHierarchyNode(call.From, sites)
			if child.Key == node.Key || ancestors[child.Key] {
				child.Cyclic = true
			}
			out = append(out, child)
		}
		return out, nil
	}

	calls, err := client.OutgoingCalls(ctx, *node.RawCall)
	if err != nil || len(calls) == 0 {
		return nil, err
	}
	callerURI := node.RawCall.URI
	out := make([]HierarchyNode, 0, len(calls))
	for _, call := range calls {
		sites := e.locationsFromRanges(callerURI, call.FromRanges, previewCache)
		child := e.callHierarchyNode(call.To, sites)
		if child.Key == node.Key || ancestors[child.Key] {
			child.Cyclic = true
		}
		out = append(out, child)
	}
	return out, nil
}

// CallHierarchy implements HierarchyProvider by preparing the call hierarchy at 1-based
// line:col in path and recursively expanding up to maxDepth levels (default 2, capped at 5)
// with per-path cycle guards.
func (e *Engine) CallHierarchy(ctx context.Context, path string, line, col int, direction string, maxDepth int) ([]HierarchyNode, error) {
	dir, err := normalizeCallHierarchyDirection(direction)
	if err != nil {
		return nil, err
	}
	maxDepth = clampHierarchyDepth(maxDepth)

	doc, err := e.GetOrOpenDocument(path)
	if err != nil {
		return nil, err
	}
	client := e.waitForLSP(ctx, doc)
	if client == nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, ctx.Err()
		}
		return nil, e.lspNotReadyError(doc)
	}
	e.syncDocToLSP(doc)
	pos := lsp.Position{Line: max(0, line-1), Character: max(0, col-1)}
	items, err := client.PrepareCallHierarchy(ctx, doc.URI, pos)
	if err != nil || len(items) == 0 {
		return nil, err
	}

	roots := make([]HierarchyNode, 0, len(items))
	for _, it := range items {
		roots = append(roots, e.callHierarchyNode(it, nil))
	}
	for i := range roots {
		if err := e.populateCallHierarchyChildren(ctx, client, &roots[i], dir, 0, maxDepth, nil); err != nil {
			return nil, err
		}
	}
	return roots, nil
}

func (e *Engine) populateCallHierarchyChildren(ctx context.Context, client *lsp.Client, node *HierarchyNode, dir string, depth, maxDepth int, ancestors map[string]bool) error {
	if depth >= maxDepth || node.Cyclic {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	nextAncestors := make(map[string]bool, len(ancestors)+1)
	for k, v := range ancestors {
		nextAncestors[k] = v
	}
	nextAncestors[node.Key] = true

	children, err := e.expandCallHierarchyWithClient(ctx, client, *node, dir, nextAncestors)
	if err != nil {
		if depth == 0 || ctx.Err() != nil {
			return err
		}
		return nil
	}
	for i := range children {
		if children[i].Cyclic {
			continue
		}
		if err := e.populateCallHierarchyChildren(ctx, client, &children[i], dir, depth+1, maxDepth, nextAncestors); err != nil {
			if ctx.Err() != nil {
				return err
			}
		}
	}
	node.Children = children
	return nil
}

// PrepareTypeHierarchyAtOffset resolves the type hierarchy root item(s) at byte offset in doc.
func (e *Engine) PrepareTypeHierarchyAtOffset(ctx context.Context, doc *Document, offset int) ([]HierarchyNode, error) {
	if doc == nil || doc.Buffer == nil {
		return nil, e.lspNotReadyError(doc)
	}
	client := e.waitForLSP(ctx, doc)
	if client == nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, ctx.Err()
		}
		return nil, e.lspNotReadyError(doc)
	}
	e.syncDocToLSP(doc)
	pos := offsetToLSPPos(doc.Buffer, offset)
	items, err := client.PrepareTypeHierarchy(ctx, doc.URI, pos)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	out := make([]HierarchyNode, 0, len(items))
	for _, it := range items {
		out = append(out, e.typeHierarchyNode(it))
	}
	return out, nil
}

// ExpandTypeHierarchyNode lazily expands one level of supertypes or subtypes for node,
// marking any child present in ancestors (or equal to node.Key) as Cyclic=true.
func (e *Engine) ExpandTypeHierarchyNode(ctx context.Context, node HierarchyNode, direction string, ancestors map[string]bool) ([]HierarchyNode, error) {
	dir, err := normalizeTypeHierarchyDirection(direction)
	if err != nil {
		return nil, err
	}
	if node.RawType == nil {
		return nil, errors.New("type hierarchy node missing raw LSP item")
	}
	client := e.lspClientForHierarchyPath(hierarchyNodePath(node.Path, node.RawType.URI))
	if client == nil {
		return nil, e.lspNotReadyError(nil)
	}
	return e.expandTypeHierarchyWithClient(ctx, client, node, dir, ancestors)
}

func (e *Engine) expandTypeHierarchyWithClient(ctx context.Context, client *lsp.Client, node HierarchyNode, dir string, ancestors map[string]bool) ([]HierarchyNode, error) {
	if node.RawType == nil {
		return nil, errors.New("type hierarchy node missing raw LSP item")
	}
	var (
		items []lsp.TypeHierarchyItem
		err   error
	)
	if dir == "supertypes" {
		items, err = client.Supertypes(ctx, *node.RawType)
	} else {
		items, err = client.Subtypes(ctx, *node.RawType)
	}
	if err != nil || len(items) == 0 {
		return nil, err
	}
	out := make([]HierarchyNode, 0, len(items))
	for _, it := range items {
		child := e.typeHierarchyNode(it)
		if child.Key == node.Key || ancestors[child.Key] {
			child.Cyclic = true
		}
		out = append(out, child)
	}
	return out, nil
}

// TypeHierarchy implements HierarchyProvider by preparing the type hierarchy at 1-based
// line:col in path and recursively expanding supertypes or subtypes up to maxDepth levels
// (default 2, capped at 5) with per-path cycle guards.
func (e *Engine) TypeHierarchy(ctx context.Context, path string, line, col int, direction string, maxDepth int) ([]HierarchyNode, error) {
	dir, err := normalizeTypeHierarchyDirection(direction)
	if err != nil {
		return nil, err
	}
	maxDepth = clampHierarchyDepth(maxDepth)

	doc, err := e.GetOrOpenDocument(path)
	if err != nil {
		return nil, err
	}
	client := e.waitForLSP(ctx, doc)
	if client == nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, ctx.Err()
		}
		return nil, e.lspNotReadyError(doc)
	}
	e.syncDocToLSP(doc)
	pos := lsp.Position{Line: max(0, line-1), Character: max(0, col-1)}
	items, err := client.PrepareTypeHierarchy(ctx, doc.URI, pos)
	if err != nil || len(items) == 0 {
		return nil, err
	}

	roots := make([]HierarchyNode, 0, len(items))
	for _, it := range items {
		roots = append(roots, e.typeHierarchyNode(it))
	}
	for i := range roots {
		if err := e.populateTypeHierarchyChildren(ctx, client, &roots[i], dir, 0, maxDepth, nil); err != nil {
			return nil, err
		}
	}
	return roots, nil
}

func (e *Engine) populateTypeHierarchyChildren(ctx context.Context, client *lsp.Client, node *HierarchyNode, dir string, depth, maxDepth int, ancestors map[string]bool) error {
	if depth >= maxDepth || node.Cyclic {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	nextAncestors := make(map[string]bool, len(ancestors)+1)
	for k, v := range ancestors {
		nextAncestors[k] = v
	}
	nextAncestors[node.Key] = true

	children, err := e.expandTypeHierarchyWithClient(ctx, client, *node, dir, nextAncestors)
	if err != nil {
		if depth == 0 || ctx.Err() != nil {
			return err
		}
		return nil
	}
	for i := range children {
		if children[i].Cyclic {
			continue
		}
		if err := e.populateTypeHierarchyChildren(ctx, client, &children[i], dir, depth+1, maxDepth, nextAncestors); err != nil {
			if ctx.Err() != nil {
				return err
			}
		}
	}
	node.Children = children
	return nil
}

func lspPosToOffsetClamped(buf *editor.Buffer, pos lsp.Position) int {
	if buf == nil || buf.LineCount() == 0 {
		return 0
	}
	if pos.Line >= buf.LineCount() {
		return buf.Len()
	}
	if pos.Line < 0 {
		return 0
	}
	return lspPosToOffset(buf, pos)
}

func flattenSelectionRange(buf *editor.Buffer, root *lsp.SelectionRange) []SelectionSpan {
	if buf == nil || root == nil {
		return nil
	}
	var out []SelectionSpan
	seenSpans := make(map[[2]int]bool)
	seenPtrs := make(map[*lsp.SelectionRange]bool)
	for cur := root; cur != nil; cur = cur.Parent {
		if seenPtrs[cur] {
			break
		}
		seenPtrs[cur] = true
		startPos := cur.Range.Start
		endPos := cur.Range.End
		startOff := lspPosToOffsetClamped(buf, startPos)
		endOff := lspPosToOffsetClamped(buf, endPos)
		if endOff < startOff {
			startOff, endOff = endOff, startOff
			startPos, endPos = endPos, startPos
		}
		key := [2]int{startOff, endOff}
		if seenSpans[key] {
			continue
		}
		seenSpans[key] = true
		out = append(out, SelectionSpan{
			StartOffset: startOff,
			EndOffset:   endOff,
			Line:        startPos.Line + 1,
			Col:         startPos.Character + 1,
			EndLine:     endPos.Line + 1,
			EndCol:      endPos.Character + 1,
		})
	}
	return out
}

// SelectionRangesAtOffset queries textDocument/selectionRange at byte offset in doc and
// returns the flattened Parent chain from innermost to outermost with duplicate spans removed.
func (e *Engine) SelectionRangesAtOffset(ctx context.Context, doc *Document, offset int) ([]SelectionSpan, error) {
	if doc == nil || doc.Buffer == nil {
		return nil, e.lspNotReadyError(doc)
	}
	client := e.getLSPForDoc(doc)
	if client == nil {
		return nil, e.lspNotReadyError(doc)
	}
	e.syncDocToLSP(doc)
	pos := offsetToLSPPos(doc.Buffer, offset)
	ranges, err := client.SelectionRange(ctx, doc.URI, []lsp.Position{pos})
	if err != nil || len(ranges) == 0 {
		return nil, err
	}
	return flattenSelectionRange(doc.Buffer, &ranges[0]), nil
}

// DocumentHighlightsAtOffset queries textDocument/documentHighlight at byte offset in doc
// and returns symbol occurrences ordered by byte offset.
func (e *Engine) DocumentHighlightsAtOffset(ctx context.Context, doc *Document, offset int) ([]HighlightSpan, error) {
	if doc == nil || doc.Buffer == nil || doc.LargeFile || doc.BinaryFile {
		return nil, nil
	}
	client := e.getLSPForDoc(doc)
	if client == nil {
		return nil, nil
	}
	e.syncDocToLSP(doc)
	pos := offsetToLSPPos(doc.Buffer, offset)
	raw, err := client.DocumentHighlight(ctx, doc.URI, pos)
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	out := make([]HighlightSpan, 0, len(raw))
	for _, h := range raw {
		startPos := h.Range.Start
		endPos := h.Range.End
		startOff := lspPosToOffsetClamped(doc.Buffer, startPos)
		endOff := lspPosToOffsetClamped(doc.Buffer, endPos)
		if endOff < startOff {
			startOff, endOff = endOff, startOff
			startPos, endPos = endPos, startPos
		}
		kind := h.Kind
		if kind < lsp.HighlightText || kind > lsp.HighlightWrite {
			kind = lsp.HighlightText
		}
		out = append(out, HighlightSpan{
			Line:        startPos.Line + 1,
			Col:         startPos.Character + 1,
			EndLine:     endPos.Line + 1,
			EndCol:      endPos.Character + 1,
			StartOffset: startOff,
			EndOffset:   endOff,
			Kind:        kind,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].StartOffset != out[j].StartOffset {
			return out[i].StartOffset < out[j].StartOffset
		}
		return out[i].EndOffset < out[j].EndOffset
	})
	return out, nil
}

func docSupportsCodeLens(doc *Document) bool {
	if doc == nil || doc.Buffer == nil || doc.LargeFile || doc.BinaryFile {
		return false
	}
	switch doc.LanguageID {
	case "go.mod", "go.work":
		return true
	}
	base := strings.ToLower(filepath.Base(doc.AbsPath))
	if base == "go.mod" || base == "go.work" {
		return true
	}
	return strings.Contains(doc.Buffer.String(), "//go:generate")
}

// CodeLensesForDoc queries textDocument/codeLens only for go.mod, go.work, or files
// containing //go:generate so ordinary .go files incur zero LSP round-trip overhead.
func (e *Engine) CodeLensesForDoc(ctx context.Context, doc *Document) ([]CodeLensInfo, error) {
	if !docSupportsCodeLens(doc) {
		return nil, nil
	}
	client := e.getLSPForDoc(doc)
	if client == nil {
		return nil, nil
	}
	e.syncDocToLSP(doc)
	raw, err := client.CodeLens(ctx, doc.URI)
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	out := make([]CodeLensInfo, 0, len(raw))
	for _, lens := range raw {
		info := CodeLensInfo{
			Line: lens.Range.Start.Line + 1,
			Raw:  lens,
		}
		if lens.Command != nil {
			info.Title = lens.Command.Title
			info.Command = lens.Command.Command
			info.Arguments = lens.Command.Arguments
		}
		out = append(out, info)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Line < out[j].Line
	})
	return out, nil
}

// ExecuteCodeLens resolves lens via codeLens/resolve if its Command is nil and
// invokes workspace/executeCommand on doc's language server.
func (e *Engine) ExecuteCodeLens(ctx context.Context, doc *Document, lens CodeLensInfo) error {
	if doc == nil {
		return e.lspNotReadyError(doc)
	}
	client := e.getLSPForDoc(doc)
	if client == nil {
		return e.lspNotReadyError(doc)
	}
	e.syncDocToLSP(doc)

	cmd := lens.Raw.Command
	if cmd == nil && strings.TrimSpace(lens.Command) != "" {
		cmd = &lsp.Command{
			Title:     lens.Title,
			Command:   lens.Command,
			Arguments: lens.Arguments,
		}
	}
	if cmd == nil {
		resolved, err := client.CodeLensResolve(ctx, lens.Raw)
		if err != nil {
			return err
		}
		if resolved != nil {
			cmd = resolved.Command
		}
	}
	if cmd == nil || strings.TrimSpace(cmd.Command) == "" {
		return errors.New("code lens has no executable command")
	}
	return client.ExecuteCommand(ctx, *cmd)
}

func isModernizeOrFixAllAction(ca lsp.CodeAction) bool {
	kind := strings.ToLower(strings.TrimSpace(ca.Kind))
	title := strings.ToLower(strings.TrimSpace(ca.Title))
	if strings.HasPrefix(kind, "source.fixall") || strings.Contains(kind, "modernize") {
		return true
	}
	if strings.Contains(title, "modernize") || strings.Contains(title, "fix all") {
		return true
	}
	return false
}

// ApplyModernizeFixes requests document-wide source.fixAll / modernize code actions for doc
// and applies matching actions via ApplyCodeAction, returning the sorted list of touched files.
func (e *Engine) ApplyModernizeFixes(ctx context.Context, doc *Document) ([]string, error) {
	if doc == nil || doc.Buffer == nil {
		return nil, e.lspNotReadyError(doc)
	}
	client := e.getLSPForDoc(doc)
	if client == nil {
		return nil, e.lspNotReadyError(doc)
	}
	e.syncDocToLSP(doc)

	endLine := max(doc.Buffer.LineCount()-1, 0)
	endLineText := ""
	if doc.Buffer.LineCount() > 0 {
		endLineText = doc.Buffer.Line(endLine)
	}
	rng := lsp.Range{
		Start: lsp.Position{Line: 0, Character: 0},
		End:   lsp.Position{Line: endLine, Character: byteColToUTF16Units(endLineText, len(endLineText))},
	}

	e.mu.RLock()
	docDiags := slices.Clone(e.diags[doc.AbsPath])
	e.mu.RUnlock()

	actions, err := client.CodeActions(ctx, doc.URI, rng, docDiags, []string{"source.fixAll"})
	if err != nil {
		return nil, err
	}
	var matched []lsp.CodeAction
	for _, ca := range actions {
		if isModernizeOrFixAllAction(ca) {
			matched = append(matched, ca)
		}
	}
	if len(matched) == 0 {
		var modDiags []lsp.Diagnostic
		for _, d := range docDiags {
			if strings.Contains(strings.ToLower(d.Source), "modernize") ||
				strings.Contains(strings.ToLower(d.Message), "modernize") {
				modDiags = append(modDiags, d)
			}
		}
		if len(modDiags) > 0 {
			if quickActions, qErr := client.CodeActions(ctx, doc.URI, rng, modDiags, []string{"quickfix"}); qErr == nil {
				for _, ca := range quickActions {
					if isModernizeOrFixAllAction(ca) || strings.HasPrefix(strings.ToLower(ca.Kind), "quickfix") {
						matched = append(matched, ca)
					}
				}
			}
		}
	}
	if len(matched) == 0 {
		return nil, nil
	}

	seen := make(map[string]bool)
	var touched []string
	for _, ca := range matched {
		files, applyErr := e.ApplyCodeAction(ctx, CodeActionInfo{
			Title:       ca.Title,
			Kind:        ca.Kind,
			LanguageID:  doc.LanguageID,
			IsPreferred: ca.IsPreferred,
			Edit:        ca.Edit,
			Command:     ca.Command,
		})
		if applyErr != nil {
			return touched, applyErr
		}
		for _, f := range files {
			if !seen[f] {
				seen[f] = true
				touched = append(touched, f)
			}
		}
	}
	sort.Strings(touched)
	return touched, nil
}
