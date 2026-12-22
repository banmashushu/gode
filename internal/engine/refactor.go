package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/egoist/mygo/ui/editor"

	"gode/internal/lsp"
)

// CodeActionInfo is a GUI-friendly LSP quick fix, import organizer, or refactoring action.
type CodeActionInfo struct {
	Title       string             `json:"title"`
	Kind        string             `json:"kind,omitempty"`
	LanguageID  string             `json:"language_id,omitempty"`
	IsPreferred bool               `json:"is_preferred,omitempty"`
	Edit        *lsp.WorkspaceEdit `json:"edit,omitempty"`
	Command     *lsp.Command       `json:"command,omitempty"`
}

// PrepareRenameAtOffset validates whether the symbol at byte offset can be renamed
// and returns its current identifier text.
func (e *Engine) PrepareRenameAtOffset(ctx context.Context, doc *Document, offset int) (string, error) {
	if doc == nil || doc.Buffer == nil {
		return "", errors.New("document is nil")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	if err := e.verifyLiveDocument(doc); err != nil {
		return "", context.Canceled
	}
	syncState := e.docLSPSyncState(doc)
	if syncState == lspSyncUnsyncedLarge {
		if doc.Meta().BinaryFile {
			return "", fmt.Errorf("LSP rename is unavailable for binary file %s", doc.GetRelPath())
		}
		if IsLargeFile(int64(doc.Buffer.Len())) {
			doc.SetFileMeta(int64(doc.Buffer.Len()), true)
		}
		e.detachDocumentFromLSP(doc)
		return "", fmt.Errorf("file %s exceeds %d MiB and has unsynced edits; save before renaming", doc.GetRelPath(), MaxLSPFileBytes/(1<<20))
	}
	client := e.getLSPForDoc(doc)
	if client == nil {
		return "", e.lspNotReadyError(doc)
	}
	if syncState == lspSyncNormal {
		e.syncDocToLSP(doc)
		if !e.isCurrentDoc(doc) {
			return "", context.Canceled
		}
		if e.docLSPSyncState(doc) == lspSyncUnsyncedLarge {
			return "", fmt.Errorf("file %s exceeds %d MiB and has unsynced edits; save before renaming", doc.GetRelPath(), MaxLSPFileBytes/(1<<20))
		}
	}
	snap := doc.Buffer.Snapshot()
	pos := offsetToLSPPosSnapshot(snap, offset)
	res, err := client.PrepareRename(ctx, doc.URI, pos)
	if err != nil {
		return "", err
	}
	if res != nil && res.Placeholder != "" {
		return res.Placeholder, nil
	}
	if res != nil && res.Range.End != res.Range.Start {
		s := lspPosToOffsetSnapshot(snap, res.Range.Start)
		end := lspPosToOffsetSnapshot(snap, res.Range.End)
		if s >= 0 && end <= snap.Len() && end > s {
			return snap.Slice(s, end), nil
		}
	}
	// Fallback: extract identifier under cursor
	if _, _, ident := IdentifierRangeAtSnapshot(snap, offset); ident != "" {
		return ident, nil
	}
	return "", errors.New("当前光标位置不支持符号重命名")
}

// RenameAtOffset performs a compiler-safe workspace-wide Go symbol rename via gopls
// and applies the resulting WorkspaceEdit across open buffers and disk files.
func (e *Engine) RenameAtOffset(ctx context.Context, doc *Document, offset int, newName string) ([]string, error) {
	newName = strings.TrimSpace(newName)
	if newName == "" {
		return nil, errors.New("新符号名不能为空")
	}
	if doc == nil || doc.Buffer == nil {
		return nil, errors.New("document is nil")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if err := e.verifyLiveDocument(doc); err != nil {
		return nil, context.Canceled
	}
	syncState := e.docLSPSyncState(doc)
	if syncState == lspSyncUnsyncedLarge {
		if doc.Meta().BinaryFile {
			return nil, fmt.Errorf("LSP rename is unavailable for binary file %s", doc.GetRelPath())
		}
		if IsLargeFile(int64(doc.Buffer.Len())) {
			doc.SetFileMeta(int64(doc.Buffer.Len()), true)
		}
		e.detachDocumentFromLSP(doc)
		return nil, fmt.Errorf("file %s exceeds %d MiB and has unsynced edits; save before renaming", doc.GetRelPath(), MaxLSPFileBytes/(1<<20))
	}
	client := e.getLSPForDoc(doc)
	if client == nil {
		return nil, e.lspNotReadyError(doc)
	}
	if syncState == lspSyncNormal {
		e.syncDocToLSP(doc)
		if !e.isCurrentDoc(doc) {
			return nil, context.Canceled
		}
		if e.docLSPSyncState(doc) == lspSyncUnsyncedLarge {
			return nil, fmt.Errorf("file %s exceeds %d MiB and has unsynced edits; save before renaming", doc.GetRelPath(), MaxLSPFileBytes/(1<<20))
		}
	}
	pos := offsetToLSPPosSnapshot(doc.Buffer.Snapshot(), offset)
	wsEdit, err := client.Rename(ctx, doc.URI, pos, newName)
	if err != nil {
		return nil, err
	}
	if wsEdit == nil {
		return nil, errors.New("LSP 未返回可应用的重命名改动")
	}
	return e.ApplyWorkspaceEdit(ctx, wsEdit)
}

// CodeActionsAtOffset queries the document's LSP for Quick Fixes at a single cursor byte offset.
func (e *Engine) CodeActionsAtOffset(ctx context.Context, doc *Document, offset int) ([]CodeActionInfo, error) {
	return e.CodeActionsForRange(ctx, doc, offset, offset)
}

// CodeActionsForRange queries the document's LSP for Quick Fixes and selection-aware refactors
// across the selected byte range [startOffset, endOffset].
func (e *Engine) CodeActionsForRange(ctx context.Context, doc *Document, startOffset, endOffset int) ([]CodeActionInfo, error) {
	if doc == nil || doc.Buffer == nil {
		return nil, errors.New("document is nil")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if err := e.verifyLiveDocument(doc); err != nil {
		return nil, context.Canceled
	}
	syncState := e.docLSPSyncState(doc)
	if syncState == lspSyncUnsyncedLarge {
		if doc.Meta().BinaryFile {
			return nil, fmt.Errorf("LSP code actions are unavailable for binary file %s", doc.GetRelPath())
		}
		if IsLargeFile(int64(doc.Buffer.Len())) {
			doc.SetFileMeta(int64(doc.Buffer.Len()), true)
		}
		e.detachDocumentFromLSP(doc)
		return nil, fmt.Errorf("file %s exceeds %d MiB and has unsynced edits; save before querying LSP", doc.GetRelPath(), MaxLSPFileBytes/(1<<20))
	}
	client := e.getLSPForDoc(doc)
	if client == nil {
		return nil, e.lspNotReadyError(doc)
	}
	if syncState == lspSyncNormal {
		e.syncDocToLSP(doc)
		if !e.isCurrentDoc(doc) {
			return nil, context.Canceled
		}
		if e.docLSPSyncState(doc) == lspSyncUnsyncedLarge {
			return nil, fmt.Errorf("file %s exceeds %d MiB and has unsynced edits; save before querying LSP", doc.GetRelPath(), MaxLSPFileBytes/(1<<20))
		}
	}
	if startOffset > endOffset {
		startOffset, endOffset = endOffset, startOffset
	}
	snap := doc.Buffer.Snapshot()
	startPos := offsetToLSPPosSnapshot(snap, startOffset)
	endPos := offsetToLSPPosSnapshot(snap, endOffset)
	rng := lsp.Range{Start: startPos, End: endPos}

	// Collect diagnostics overlapping the selected line range so gopls offers targeted quick fixes!
	e.mu.RLock()
	allDiags := e.diags[doc.AbsPath]
	e.mu.RUnlock()
	var lineDiags []lsp.Diagnostic
	for _, d := range allDiags {
		if d.Range.Start.Line <= endPos.Line && d.Range.End.Line >= startPos.Line {
			lineDiags = append(lineDiags, d)
		}
	}

	actions, err := client.CodeActions(ctx, doc.URI, rng, lineDiags, nil)
	if err != nil {
		return nil, err
	}

	// Always ensure "Organize Imports" is offered if gopls didn't already include it.
	hasOrg := false
	out := make([]CodeActionInfo, 0, len(actions)+1)
	for _, ca := range actions {
		if strings.Contains(ca.Kind, "organizeImports") {
			hasOrg = true
		}
		out = append(out, CodeActionInfo{
			Title:       ca.Title,
			Kind:        ca.Kind,
			LanguageID:  doc.LanguageID,
			IsPreferred: ca.IsPreferred,
			Edit:        ca.Edit,
			Command:     ca.Command,
		})
	}
	if !hasOrg {
		if orgActions, oErr := client.CodeActions(ctx, doc.URI, rng, nil, []string{"source.organizeImports"}); oErr == nil {
			for _, ca := range orgActions {
				out = append(out, CodeActionInfo{
					Title:       ca.Title,
					Kind:        ca.Kind,
					LanguageID:  doc.LanguageID,
					IsPreferred: ca.IsPreferred,
					Edit:        ca.Edit,
					Command:     ca.Command,
				})
			}
		}
	}

	// Sort: preferred quickfixes first, then quickfix, then organizeImports, then refactors.
	sort.SliceStable(out, func(i, j int) bool {
		score := func(a CodeActionInfo) int {
			if a.IsPreferred {
				return 0
			}
			if strings.HasPrefix(a.Kind, "quickfix") {
				return 1
			}
			if strings.Contains(a.Kind, "organizeImports") {
				return 2
			}
			return 3
		}
		return score(out[i]) < score(out[j])
	})
	return out, nil
}

// ApplyCodeAction applies an LSP CodeAction's WorkspaceEdit and/or server Command.
func (e *Engine) ApplyCodeAction(ctx context.Context, action CodeActionInfo) ([]string, error) {
	var touched []string
	if action.Edit != nil {
		files, err := e.ApplyWorkspaceEdit(ctx, action.Edit)
		if err != nil {
			return nil, err
		}
		touched = append(touched, files...)
	}
	if action.Command != nil {
		client := e.getLSPForLang(action.LanguageID)
		if client == nil {
			if active := e.allActiveLSPs(); len(active) > 0 {
				client = active[0]
			}
		}
		if client == nil {
			return touched, errors.New("LSP 尚未就绪")
		}
		if err := client.ExecuteCommand(ctx, *action.Command); err != nil {
			return touched, err
		}
	}
	return touched, nil
}

// OrganizeImports asks the document's LSP server for `source.organizeImports`
// and applies it when supported.
func (e *Engine) OrganizeImports(ctx context.Context, doc *Document) (bool, error) {
	if doc == nil {
		return false, nil
	}
	if err := e.verifyLiveDocument(doc); err != nil {
		return false, err
	}
	release, err := e.reserveSourceWrite(doc.AbsPath)
	if err != nil {
		return false, err
	}
	defer release()
	if err := e.verifyLiveDocument(doc); err != nil {
		return false, err
	}
	client := e.getLSPForDoc(doc)
	if client == nil {
		return false, nil
	}
	e.syncDocToLSP(doc)
	endLine := max(doc.Buffer.LineCount()-1, 0)
	rng := lsp.Range{
		Start: lsp.Position{Line: 0, Character: 0},
		End:   lsp.Position{Line: endLine, Character: 0},
	}
	actions, err := client.CodeActions(ctx, doc.URI, rng, nil, []string{"source.organizeImports"})
	if err != nil || len(actions) == 0 {
		return false, err
	}
	applied := false
	for _, ca := range actions {
		if ca.Edit != nil {
			if files, err := e.ApplyWorkspaceEdit(ctx, ca.Edit); err == nil && len(files) > 0 {
				applied = true
			}
		} else if ca.Command != nil {
			if err := client.ExecuteCommand(ctx, *ca.Command); err == nil {
				applied = true
			}
		}
	}
	return applied, nil
}

// ApplyWorkspaceEdit applies a multi-file LSP WorkspaceEdit safely across open
// GUI buffers (in-memory) and closed workspace files (saved to disk).
func (e *Engine) ApplyWorkspaceEdit(ctx context.Context, wsEdit *lsp.WorkspaceEdit) ([]string, error) {
	fileEdits := wsEdit.FileEdits()
	if len(fileEdits) == 0 {
		return nil, nil
	}
	// Check all destinations and freeze every target's DocumentOrigin BEFORE
	// modifying any open buffer or disk file.
	checkTargetSync := func(absPath string) error {
		targetDoc, _ := e.verifyCachedDocForPath(absPath)
		if targetDoc != nil && e.docLSPSyncState(targetDoc) == lspSyncUnsyncedLarge {
			if targetDoc.Meta().BinaryFile {
				return fmt.Errorf("refusing workspace edit: binary file %s cannot be edited by LSP", targetDoc.GetRelPath())
			}
			if targetDoc.Buffer != nil && IsLargeFile(int64(targetDoc.Buffer.Len())) {
				targetDoc.SetFileMeta(int64(targetDoc.Buffer.Len()), true)
			}
			e.detachDocumentFromLSP(targetDoc)
			return fmt.Errorf("refusing workspace edit: file %s exceeds %d MiB and has unsynced edits; save before applying LSP edits", targetDoc.GetRelPath(), MaxLSPFileBytes/(1<<20))
		}
		return nil
	}
	type editTarget struct {
		uri     string
		absPath string
		origin  DocumentOrigin
		edits   []lsp.TextEdit
	}
	uris := make([]string, 0, len(fileEdits))
	for uri := range fileEdits {
		uris = append(uris, uri)
	}
	sort.Strings(uris)

	targets := make([]editTarget, 0, len(uris))
	paths := make([]string, 0, len(uris))
	for _, uri := range uris {
		absPath := filepath.Clean(lsp.URIToPath(uri))
		if err := e.CheckWorkspaceFileWrite(absPath); err != nil {
			return nil, fmt.Errorf("refusing workspace edit (%s): %w", uri, err)
		}
		if err := checkTargetSync(absPath); err != nil {
			return nil, err
		}
		origin, oErr := e.captureDocumentOrigin(absPath)
		if oErr != nil {
			return nil, fmt.Errorf("refusing workspace edit (%s): %w", uri, oErr)
		}
		if err := e.verifyDocumentOrigin(origin, absPath); err != nil {
			return nil, fmt.Errorf("refusing workspace edit (%s): %w", uri, err)
		}
		if origin.HasRoot && !origin.hasLinkRoot {
			if err := e.VerifyOpenDocumentRoot(absPath, origin.Root); err != nil {
				return nil, fmt.Errorf("refusing workspace edit (%s): %w", uri, err)
			}
		}
		targets = append(targets, editTarget{
			uri:     uri,
			absPath: absPath,
			origin:  origin,
			edits:   fileEdits[uri],
		})
		paths = append(paths, absPath)
	}
	release, err := e.reserveSourceWrite(paths...)
	if err != nil {
		return nil, err
	}
	defer release()
	for _, t := range targets {
		if err := checkTargetSync(t.absPath); err != nil {
			return nil, err
		}
		if err := e.verifyDocumentOrigin(t.origin, t.absPath); err != nil {
			return nil, fmt.Errorf("refusing workspace edit (%s): %w", t.uri, err)
		}
	}
	cp, err := e.reserveCheckpointPaths(ctx, paths...)
	if err != nil {
		return nil, err
	}
	var touched []string
	for _, t := range targets {
		absPath := t.absPath
		if err := e.verifyDocumentOrigin(t.origin, absPath); err != nil {
			return touched, fmt.Errorf("refusing workspace edit (%s): %w", t.uri, err)
		}
		if err := e.CheckWorkspaceFileWrite(absPath); err != nil {
			return touched, fmt.Errorf("refusing workspace edit (%s): %w", t.uri, err)
		}
		if cp != nil {
			e.captureSnapshot(cp, absPath)
		}
		doc, isOpen := e.verifyCachedDocForPath(absPath)

		if isOpen {
			if t.origin.HasRoot && !t.origin.hasLinkRoot {
				if err := e.VerifyOpenDocumentRoot(absPath, t.origin.Root); err != nil {
					return touched, fmt.Errorf("refusing workspace edit (%s): %w", t.uri, err)
				}
			}
			if err := e.verifyLiveDocument(doc); err != nil {
				return touched, fmt.Errorf("refusing workspace edit (%s): %w", t.uri, err)
			}
			before := doc.Buffer.Version()
			applyLSPEditsToBuffer(doc.Buffer, t.edits)
			if cp != nil && doc.Buffer.Version() != before {
				e.markTurnEdit(absPath, cp)
			}
			e.syncDocToLSP(doc)
			touched = append(touched, doc.GetRelPath())
			continue
		}

		// Closed file: apply edits in-memory on a temporary buffer and write back
		// through a verified workspace root handle under fsMutMu.
		data, err := os.ReadFile(absPath)
		if err != nil {
			return touched, fmt.Errorf("read %s: %w", absPath, err)
		}
		tmpBuf := editor.NewBuffer(string(data))
		applyLSPEditsToBuffer(tmpBuf, t.edits)
		updated := []byte(tmpBuf.String())

		unlockMut, err := e.lockFSMutation(ctx)
		if err != nil {
			return touched, err
		}
		if err := e.verifyDocumentOrigin(t.origin, absPath); err != nil {
			unlockMut()
			return touched, fmt.Errorf("refusing workspace edit (%s): %w", t.uri, err)
		}
		if err := e.CheckWorkspaceFileWrite(absPath); err != nil {
			unlockMut()
			return touched, fmt.Errorf("refusing workspace edit (%s): %w", t.uri, err)
		}
		var writeErr error
		if t.origin.HasRoot && !t.origin.externalSymlinkTarget {
			writeErr = writeFileInVerifiedRoot(t.origin.Root, absPath, updated)
		} else {
			writeErr = os.WriteFile(absPath, updated, 0o644)
		}
		unlockMut()
		if writeErr != nil {
			return touched, fmt.Errorf("write %s: %w", absPath, writeErr)
		}
		e.recordCheckpointSave(cp, absPath, updated)
		if cp != nil && !bytes.Equal(data, updated) {
			e.markTurnEdit(absPath, cp)
		}
		touched = append(touched, e.VirtualRelPath(absPath))
		if client := e.getLSPForPath(absPath); client != nil {
			_ = client.DidChangeWatchedFiles([]lsp.FileEvent{{
				URI:  lsp.PathToURI(absPath),
				Type: lsp.FileChanged,
			}})
		}
	}
	sort.Strings(touched)
	e.notifyChange()
	return touched, nil
}

func applyLSPEditsToBuffer(buf *editor.Buffer, edits []lsp.TextEdit) {
	type resolvedEdit struct {
		start int
		end   int
		text  string
	}
	resolved := make([]resolvedEdit, 0, len(edits))
	for _, ed := range edits {
		s := lspPosToOffset(buf, ed.Range.Start)
		end := lspPosToOffset(buf, ed.Range.End)
		if end < s {
			end = s
		}
		resolved = append(resolved, resolvedEdit{start: s, end: end, text: ed.NewText})
	}
	// Apply from bottom-right to top-left so earlier byte offsets remain exact.
	sort.SliceStable(resolved, func(i, j int) bool {
		if resolved[i].start != resolved[j].start {
			return resolved[i].start > resolved[j].start
		}
		return resolved[i].end > resolved[j].end
	})
	for _, ed := range resolved {
		buf.EditRemote(editor.Edit{Start: ed.start, End: ed.end, Text: ed.text})
	}
}

func identifierAtOffset(src string, offset int) string {
	if offset < 0 || offset > len(src) || len(src) == 0 {
		return ""
	}
	isIdentRune := func(r rune) bool {
		return r != utf8.RuneError && (r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r))
	}
	// Snap offset to a valid UTF-8 rune boundary.
	for offset > 0 && offset < len(src) && !utf8.RuneStart(src[offset]) {
		offset--
	}
	curStart := offset
	if curStart == len(src) {
		r, sz := utf8.DecodeLastRuneInString(src[:curStart])
		if !isIdentRune(r) {
			return ""
		}
		curStart -= sz
	} else {
		r, _ := utf8.DecodeRuneInString(src[curStart:])
		if !isIdentRune(r) {
			if curStart == 0 {
				return ""
			}
			prevR, sz := utf8.DecodeLastRuneInString(src[:curStart])
			if !isIdentRune(prevR) {
				return ""
			}
			curStart -= sz
		}
	}
	start := curStart
	for start > 0 {
		r, sz := utf8.DecodeLastRuneInString(src[:start])
		if !isIdentRune(r) {
			break
		}
		start -= sz
	}
	end := curStart
	for end < len(src) {
		r, sz := utf8.DecodeRuneInString(src[end:])
		if !isIdentRune(r) {
			break
		}
		end += sz
	}
	return src[start:end]
}

// SignatureHelpInfo is a GUI-friendly representation of active function call parameters.
type SignatureHelpInfo struct {
	Label           string
	ActiveParameter int
	ParamCount      int
}

// ApplyCompletionAutoImport resolves and applies any additionalTextEdits (e.g. Go
// auto-imports) associated with an accepted completion candidate.
func (e *Engine) ApplyCompletionAutoImport(ctx context.Context, doc *Document, label, detail string) (bool, error) {
	if doc == nil || label == "" {
		return false, nil
	}
	if err := e.verifyLiveDocument(doc); err != nil {
		return false, err
	}
	release, err := e.reserveSourceWrite(doc.AbsPath)
	if err != nil {
		return false, err
	}
	defer release()
	if err := e.verifyLiveDocument(doc); err != nil {
		return false, err
	}
	e.mu.RLock()
	cached := e.compCache[doc.AbsPath]
	var matched *lsp.CompletionItem
	for i := range cached {
		if cached[i].Label == label && (detail == "" || cached[i].Detail == detail) {
			it := cached[i]
			matched = &it
			break
		}
	}
	if matched == nil {
		for i := range cached {
			if cached[i].Label == label {
				it := cached[i]
				matched = &it
				break
			}
		}
	}
	e.mu.RUnlock()
	if matched == nil {
		return false, nil
	}

	edits := matched.AdditionalTextEdits
	if len(edits) == 0 && len(matched.Data) > 0 {
		if client := e.getLSPForDoc(doc); client != nil {
			if resolved, err := client.ResolveCompletionItem(ctx, *matched); err == nil && resolved != nil {
				edits = resolved.AdditionalTextEdits
			}
		}
	}
	if len(edits) == 0 {
		return false, nil
	}
	if err := e.verifyLiveDocument(doc); err != nil {
		return false, err
	}
	applyLSPEditsToBuffer(doc.Buffer, edits)
	e.syncDocToLSP(doc)
	e.notifyChange()
	return true, nil
}

// SignatureHelpAtOffset queries the document's LSP textDocument/signatureHelp at byte offset.
func (e *Engine) SignatureHelpAtOffset(ctx context.Context, doc *Document, offset int) (*SignatureHelpInfo, error) {
	client := e.getLSPForDoc(doc)
	if client == nil || doc == nil {
		return nil, nil
	}
	e.syncDocToLSP(doc)
	pos := offsetToLSPPos(doc.Buffer, offset)
	sh, err := client.SignatureHelp(ctx, doc.URI, pos)
	if err != nil || sh == nil || len(sh.Signatures) == 0 {
		return nil, err
	}
	idx := sh.ActiveSignature
	if idx < 0 || idx >= len(sh.Signatures) {
		idx = 0
	}
	sig := sh.Signatures[idx]
	activeParam := sh.ActiveParameter
	if sig.ActiveParameter != nil {
		activeParam = *sig.ActiveParameter
	}
	return &SignatureHelpInfo{
		Label:           sig.Label,
		ActiveParameter: activeParam,
		ParamCount:      len(sig.Parameters),
	}, nil
}

// InlayHintsForRange queries the document's LSP textDocument/inlayHint for lines [startLine0, endLine0]
// and returns MyGo editor.Inlay items ready for State.SetInlays.
func (e *Engine) InlayHintsForRange(ctx context.Context, doc *Document, startLine0, endLine0 int) ([]editor.Inlay, error) {
	client := e.getLSPForDoc(doc)
	if client == nil || doc == nil {
		return nil, nil
	}
	e.syncDocToLSP(doc)
	maxLine := max(doc.Buffer.LineCount()-1, 0)
	if startLine0 < 0 {
		startLine0 = 0
	}
	if endLine0 > maxLine {
		endLine0 = maxLine
	}
	rng := lsp.Range{
		Start: lsp.Position{Line: startLine0, Character: 0},
		End:   lsp.Position{Line: endLine0, Character: 1 << 16},
	}
	hints, err := client.InlayHints(ctx, doc.URI, rng)
	if err != nil || len(hints) == 0 {
		return nil, err
	}
	out := make([]editor.Inlay, 0, len(hints))
	for _, h := range hints {
		txt := strings.TrimSpace(h.LabelText())
		if txt == "" {
			continue
		}
		if h.PaddingLeft {
			txt = " " + txt
		}
		if h.PaddingRight {
			txt = txt + " "
		}
		off := lspPosToOffset(doc.Buffer, h.Position)
		out = append(out, editor.Inlay{
			Offset:   off,
			Text:     txt,
			Trailing: false,
		})
	}
	return out, nil
}

// TypeDefinitionAtOffset jumps to the type definition of the expression at offset.
func (e *Engine) TypeDefinitionAtOffset(ctx context.Context, doc *Document, offset int) ([]LocationInfo, error) {
	if doc == nil || doc.Buffer == nil {
		return nil, e.lspNotReadyError(doc)
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if err := e.verifyLiveDocument(doc); err != nil {
		return nil, context.Canceled
	}
	pos := offsetToLSPPosSnapshot(doc.Buffer.Snapshot(), offset)
	return e.queryDocLocations(ctx, doc, pos.Line+1, pos.Character+1, func(c *lsp.Client, uri string, p lsp.Position) ([]lsp.Location, error) {
		return c.TypeDefinition(ctx, uri, p)
	})
}

// WorkspaceSymbols searches symbols across all active workspace language servers.
func (e *Engine) WorkspaceSymbols(ctx context.Context, query string) ([]SymbolEntry, error) {
	clients := e.allActiveLSPs()
	if len(clients) == 0 {
		return nil, errors.New("尚无已就绪的语言服务器")
	}
	var out []SymbolEntry
	var firstErr error
	seen := make(map[string]bool)
	for _, client := range clients {
		raw, err := client.WorkspaceSymbols(ctx, query)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		for _, s := range raw {
			p := filepath.Clean(lsp.URIToPath(s.Location.URI))
			relSlash := e.VirtualRelPath(p)
			line := s.Location.Range.Start.Line + 1
			dedupKey := fmt.Sprintf("%s:%d:%s", relSlash, line, s.Name)
			if seen[dedupKey] {
				continue
			}
			seen[dedupKey] = true
			out = append(out, SymbolEntry{
				Name:      s.Name,
				Kind:      lsp.SymbolKindName(s.Kind),
				Signature: relSlash,
				StartLine: line,
				EndLine:   s.Location.Range.End.Line + 1,
				Tag:       symbolTag(lsp.SymbolKindName(s.Kind)),
			})
		}
	}
	if len(out) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

func symbolTag(kind string) string {
	switch kind {
	case "Function", "Method":
		return "F"
	case "Interface":
		return "I"
	case "Struct", "Class":
		return "S"
	case "Constant":
		return "C"
	case "Variable", "Field":
		return "V"
	default:
		return "T"
	}
}
