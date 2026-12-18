package lsp

import (
	"encoding/json"
	"maps"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
)

// ServerConfig describes how to launch a language server.
// GoplsConfig returns the default Go configuration; additional languages
// (TypeScript, Python, Rust, Java, or custom servers) plug in via BuiltinServerConfigs
// or user settings.
type ServerConfig struct {
	Name                       string
	Command                    string
	Args                       []string
	LanguageID                 string         // Canonical routing key, e.g. "go", "typescript", "python", "rust", "java"
	LanguageIDs                []string       // All document LanguageIDs handled by this server
	Extensions                 []string       // File extensions handled by this server (e.g. ".ts", ".tsx")
	RootMarkers                []string       // Workspace marker files used for auto-start detection
	InitOptions                map[string]any // Optional custom initializationOptions
	Settings                   map[string]any // Optional workspace/configuration payload
	DisableAutoModReadonly     bool
	ExtraBuildFlags            []string          `json:"-"` // Runtime-only Go buildFlags (e.g. "-tags=wireinject")
	MemoryLimit                string            `json:"-"` // Soft GOMEMLIMIT for gopls (e.g. "768MiB", "1GiB", "2GiB", "off")
	ExtraExcludeDirs           []string          `json:"-"` // Additional gopls directoryFilters exclusions
	ScopedDirs                 []string          `json:"-"` // Optional per-workspace top-level include dirs (Scoped Workspace)
	LightweightTagView         bool              `json:"-"` // True for on-demand build-tag views (e.g. -tags=wireinject)
	GoplsStaticcheck           bool              `json:"-"` // Enable gopls staticcheck analyzers in full workspace mode
	GoplsCompositeLiteralTypes bool              `json:"-"` // Enable gopls compositeLiteralTypes inlay hints
	Env                        map[string]string `json:"-"` // Optional toolchain environment overrides (e.g. GOROOT, GOPROXY, GOPRIVATE, JAVA_HOME)
}

// SameEnv reports whether two server configurations carry identical runtime
// environment overrides (treating nil and empty maps as equal).
func (c ServerConfig) SameEnv(other ServerConfig) bool {
	return maps.Equal(c.Env, other.Env)
}

// CanonicalKey returns the normalized routing key for this server configuration.
func (c ServerConfig) CanonicalKey() string {
	k := strings.ToLower(strings.TrimSpace(c.LanguageID))
	if k != "" {
		return k
	}
	if len(c.LanguageIDs) > 0 {
		return strings.ToLower(strings.TrimSpace(c.LanguageIDs[0]))
	}
	return strings.ToLower(strings.TrimSpace(c.Name))
}

// AllLanguageIDs returns every document LanguageID routed to this server.
func (c ServerConfig) AllLanguageIDs() []string {
	seen := make(map[string]bool, len(c.LanguageIDs)+1)
	var out []string
	add := func(id string) {
		id = strings.ToLower(strings.TrimSpace(id))
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	add(c.LanguageID)
	for _, id := range c.LanguageIDs {
		add(id)
	}
	return out
}

// GoplsConfig returns the default ServerConfig for Go via gopls.
func GoplsConfig() ServerConfig {
	return ServerConfig{
		Name:        "gopls",
		Command:     "gopls",
		Args:        []string{"serve"},
		LanguageID:  "go",
		LanguageIDs: []string{"go", "go.mod", "go.work"},
		Extensions:  []string{".go", ".mod", ".work"},
		RootMarkers: []string{"go.mod", "go.work"},
	}
}

// PathToURI converts an absolute file path into an LSP file:// URI.
func PathToURI(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	slashed := filepath.ToSlash(abs)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	u := url.URL{Scheme: "file", Path: slashed}
	return u.String()
}

// URIToPath converts an LSP file:// URI back into a local file path.
func URIToPath(uri string) string {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" {
		return uri
	}
	p := u.Path
	if runtime.GOOS == "windows" && strings.HasPrefix(p, "/") && len(p) >= 3 && p[2] == ':' {
		p = p[1:]
	}
	return filepath.FromSlash(p)
}

// Position is a 0-based line and UTF-16 character offset as defined by LSP.
type Position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

// Range is a half-open range [Start, End) in a document.
type Range struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}

// Location is a range inside a specific document URI.
type Location struct {
	URI   string `json:"uri"`
	Range Range  `json:"range"`
}

// LocationLink is returned by some servers for definition/implementation requests.
type LocationLink struct {
	TargetURI            string `json:"targetUri"`
	TargetRange          Range  `json:"targetRange"`
	TargetSelectionRange Range  `json:"targetSelectionRange"`
}

// TextDocumentIdentifier identifies a text document by URI.
type TextDocumentIdentifier struct {
	URI string `json:"uri"`
}

// VersionedTextDocumentIdentifier identifies a specific version of a document.
type VersionedTextDocumentIdentifier struct {
	URI     string `json:"uri"`
	Version int    `json:"version"`
}

// TextDocumentItem is sent in textDocument/didOpen.
type TextDocumentItem struct {
	URI        string `json:"uri"`
	LanguageID string `json:"languageId"`
	Version    int    `json:"version"`
	Text       string `json:"text"`
}

// TextDocumentPositionParams identifies a position inside a text document.
type TextDocumentPositionParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Position     Position               `json:"position"`
}

// DiagnosticSeverity mirrors LSP DiagnosticSeverity (1=Error .. 4=Hint).
type DiagnosticSeverity int

const (
	SeverityError       DiagnosticSeverity = 1
	SeverityWarning     DiagnosticSeverity = 2
	SeverityInformation DiagnosticSeverity = 3
	SeverityHint        DiagnosticSeverity = 4
)

// Diagnostic is a compiler/analyzer issue published by a language server.
type Diagnostic struct {
	Range    Range              `json:"range"`
	Severity DiagnosticSeverity `json:"severity,omitempty"`
	Code     any                `json:"code,omitempty"`
	Source   string             `json:"source,omitempty"`
	Message  string             `json:"message"`
}

// PublishDiagnosticsParams is the payload of textDocument/publishDiagnostics.
type PublishDiagnosticsParams struct {
	URI         string       `json:"uri"`
	Version     *int         `json:"version,omitempty"`
	Diagnostics []Diagnostic `json:"diagnostics"`
}

// MarkupContent holds plaintext or markdown documentation.
type MarkupContent struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

// Hover is the result of textDocument/hover.
type Hover struct {
	Contents json.RawMessage `json:"contents"`
	Range    *Range          `json:"range,omitempty"`
}

// Markdown preserves MarkupContent and the language of legacy MarkedStrings
// for the editor. IPC clients can still request the original plain text.
func (h *Hover) Markdown() string { return h.text(true) }

// PlainText extracts human-readable hover text from any LSP Hover contents variant.
func (h *Hover) PlainText() string { return h.text(false) }

func (h *Hover) text(markdown bool) string {
	if h == nil || len(h.Contents) == 0 {
		return ""
	}
	var items []json.RawMessage
	if err := json.Unmarshal(h.Contents, &items); err != nil {
		items = []json.RawMessage{h.Contents}
	}
	parts := make([]string, 0, len(items))
	for _, item := range items {
		var text string
		if err := json.Unmarshal(item, &text); err != nil {
			var block struct {
				MarkupContent
				Language string `json:"language"`
			}
			if json.Unmarshal(item, &block) != nil || strings.TrimSpace(block.Value) == "" {
				continue
			}
			text = block.Value
			if markdown && (block.Kind == "plaintext" || block.Language != "") {
				text = hoverCodeBlock(block.Language, text)
			}
		}
		if text != "" {
			parts = append(parts, text)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n\n"))
}

// Keep literal text literal, even when the documentation contains its own
// Markdown examples. Find a longer fence in a single pass.
func hoverCodeBlock(lang, text string) string {
	if strings.ContainsAny(lang, "`\r\n") {
		lang = ""
	}
	width, run := 3, 0
	for _, ch := range text {
		if ch == '`' {
			run++
			width = max(width, run+1)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", width)
	return fence + lang + "\n" + strings.TrimSuffix(text, "\n") + "\n" + fence
}

// TextEdit replaces Range with NewText.
type TextEdit struct {
	Range   Range  `json:"range"`
	NewText string `json:"newText"`
}

// TextDocumentEdit groups text edits for a single versioned document URI.
type TextDocumentEdit struct {
	TextDocument VersionedTextDocumentIdentifier `json:"textDocument"`
	Edits        []TextEdit                      `json:"edits"`
}

// WorkspaceEdit represents edits across one or more workspace files (returned by
// textDocument/rename and textDocument/codeAction).
type WorkspaceEdit struct {
	Changes         map[string][]TextEdit `json:"changes,omitempty"`
	DocumentChanges []json.RawMessage     `json:"documentChanges,omitempty"`
}

// FileEdits normalizes both Changes and DocumentChanges into a map of URI -> []TextEdit.
func (w *WorkspaceEdit) FileEdits() map[string][]TextEdit {
	if w == nil {
		return nil
	}
	out := make(map[string][]TextEdit)
	for uri, edits := range w.Changes {
		if len(edits) > 0 {
			out[uri] = append(out[uri], edits...)
		}
	}
	for _, raw := range w.DocumentChanges {
		var tde TextDocumentEdit
		if err := json.Unmarshal(raw, &tde); err == nil && tde.TextDocument.URI != "" && len(tde.Edits) > 0 {
			out[tde.TextDocument.URI] = append(out[tde.TextDocument.URI], tde.Edits...)
		}
	}
	return out
}

// PrepareRenameResult describes the symbol range and placeholder returned by prepareRename.
type PrepareRenameResult struct {
	Range       Range  `json:"range"`
	Placeholder string `json:"placeholder,omitempty"`
}

// Command represents an LSP server command attached to a CodeAction.
type Command struct {
	Title     string `json:"title"`
	Command   string `json:"command"`
	Arguments []any  `json:"arguments,omitempty"`
}

// CodeAction represents a quick fix, refactoring, or source action (e.g. organize imports).
type CodeAction struct {
	Title       string         `json:"title"`
	Kind        string         `json:"kind,omitempty"`
	IsPreferred bool           `json:"isPreferred,omitempty"`
	Edit        *WorkspaceEdit `json:"edit,omitempty"`
	Command     *Command       `json:"command,omitempty"`
}

// FileChangeType mirrors LSP FileChangeType (1=Created, 2=Changed, 3=Deleted).
type FileChangeType int

const (
	FileCreated FileChangeType = 1
	FileChanged FileChangeType = 2
	FileDeleted FileChangeType = 3
)

// FileEvent notifies gopls of external disk file changes.
type FileEvent struct {
	URI  string         `json:"uri"`
	Type FileChangeType `json:"type"`
}

// CompletionItem is a single candidate returned by textDocument/completion.
type CompletionItem struct {
	Label               string          `json:"label"`
	Kind                int             `json:"kind,omitempty"`
	Detail              string          `json:"detail,omitempty"`
	Documentation       json.RawMessage `json:"documentation,omitempty"`
	FilterText          string          `json:"filterText,omitempty"`
	InsertText          string          `json:"insertText,omitempty"`
	InsertTextFormat    int             `json:"insertTextFormat,omitempty"`
	TextEdit            *TextEdit       `json:"textEdit,omitempty"`
	AdditionalTextEdits []TextEdit      `json:"additionalTextEdits,omitempty"`
	Data                json.RawMessage `json:"data,omitempty"`
}

// ApplyWorkspaceEditParams is sent by the server in workspace/applyEdit.
type ApplyWorkspaceEditParams struct {
	Label string        `json:"label,omitempty"`
	Edit  WorkspaceEdit `json:"edit"`
}

// ApplyWorkspaceEditResult is returned to the server for workspace/applyEdit.
type ApplyWorkspaceEditResult struct {
	Applied       bool   `json:"applied"`
	FailureReason string `json:"failureReason,omitempty"`
}

// ParameterInformation describes one parameter in SignatureInformation.
type ParameterInformation struct {
	Label         json.RawMessage `json:"label"`
	Documentation json.RawMessage `json:"documentation,omitempty"`
}

// SignatureInformation describes one callable signature in SignatureHelp.
type SignatureInformation struct {
	Label           string                 `json:"label"`
	Documentation   json.RawMessage        `json:"documentation,omitempty"`
	Parameters      []ParameterInformation `json:"parameters,omitempty"`
	ActiveParameter *int                   `json:"activeParameter,omitempty"`
}

// SignatureHelp is returned by textDocument/signatureHelp.
type SignatureHelp struct {
	Signatures      []SignatureInformation `json:"signatures"`
	ActiveSignature int                    `json:"activeSignature"`
	ActiveParameter int                    `json:"activeParameter"`
}

// InlayHint is returned by textDocument/inlayHint (LSP 3.17).
type InlayHint struct {
	Position     Position        `json:"position"`
	Label        json.RawMessage `json:"label"`
	Kind         int             `json:"kind,omitempty"` // 1=Type, 2=Parameter
	PaddingLeft  bool            `json:"paddingLeft,omitempty"`
	PaddingRight bool            `json:"paddingRight,omitempty"`
}

// LabelText extracts the rendered text from an InlayHint label (string or []InlayHintLabelPart).
func (h InlayHint) LabelText() string {
	if len(h.Label) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(h.Label, &s) == nil {
		return s
	}
	var parts []struct {
		Value string `json:"value"`
	}
	if json.Unmarshal(h.Label, &parts) == nil {
		var sb strings.Builder
		for _, p := range parts {
			sb.WriteString(p.Value)
		}
		return sb.String()
	}
	return ""
}

// DocumentationText extracts plain/markdown text from CompletionItem.Documentation.
func (c CompletionItem) DocumentationText() string {
	if len(c.Documentation) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(c.Documentation, &s) == nil {
		return s
	}
	var mc MarkupContent
	if json.Unmarshal(c.Documentation, &mc) == nil {
		return mc.Value
	}
	return ""
}

// CompletionList is returned by textDocument/completion when paginated/wrapped.
type CompletionList struct {
	IsIncomplete bool             `json:"isIncomplete"`
	Items        []CompletionItem `json:"items"`
}

// DocumentSymbol represents a hierarchical symbol inside a file.
type DocumentSymbol struct {
	Name           string           `json:"name"`
	Detail         string           `json:"detail,omitempty"`
	Kind           int              `json:"kind"`
	Range          Range            `json:"range"`
	SelectionRange Range            `json:"selectionRange"`
	Children       []DocumentSymbol `json:"children,omitempty"`
}

// SymbolInformation represents a flat symbol entry (returned by older/flat servers).
type SymbolInformation struct {
	Name          string   `json:"name"`
	Kind          int      `json:"kind"`
	Location      Location `json:"location"`
	ContainerName string   `json:"containerName,omitempty"`
}

// SymbolKindName converts an LSP SymbolKind integer into a readable label.
func SymbolKindName(kind int) string {
	names := map[int]string{
		1: "File", 2: "Module", 3: "Namespace", 4: "Package", 5: "Class",
		6: "Method", 7: "Property", 8: "Field", 9: "Constructor", 10: "Enum",
		11: "Interface", 12: "Function", 13: "Variable", 14: "Constant",
		15: "String", 16: "Number", 17: "Boolean", 18: "Array", 19: "Object",
		20: "Key", 21: "Null", 22: "EnumMember", 23: "Struct", 24: "Event",
		25: "Operator", 26: "TypeParameter",
	}
	if n, ok := names[kind]; ok {
		return n
	}
	return "Symbol"
}

// CallHierarchyItem represents a symbol node in an LSP call hierarchy.
type CallHierarchyItem struct {
	Name           string          `json:"name"`
	Kind           int             `json:"kind"`
	Tags           []int           `json:"tags,omitempty"`
	Detail         string          `json:"detail,omitempty"`
	URI            string          `json:"uri"`
	Range          Range           `json:"range"`
	SelectionRange Range           `json:"selectionRange"`
	Data           json.RawMessage `json:"data,omitempty"`
}

// CallHierarchyIncomingCall represents an incoming caller edge in a call hierarchy.
type CallHierarchyIncomingCall struct {
	From       CallHierarchyItem `json:"from"`
	FromRanges []Range           `json:"fromRanges"`
}

// CallHierarchyOutgoingCall represents an outgoing callee edge in a call hierarchy.
type CallHierarchyOutgoingCall struct {
	To         CallHierarchyItem `json:"to"`
	FromRanges []Range           `json:"fromRanges"`
}

// TypeHierarchyItem represents a type node in an LSP type hierarchy (LSP 3.17).
type TypeHierarchyItem struct {
	Name           string          `json:"name"`
	Kind           int             `json:"kind"`
	Tags           []int           `json:"tags,omitempty"`
	Detail         string          `json:"detail,omitempty"`
	URI            string          `json:"uri"`
	Range          Range           `json:"range"`
	SelectionRange Range           `json:"selectionRange"`
	Data           json.RawMessage `json:"data,omitempty"`
}

// SelectionRange represents a nested syntactic selection range returned by textDocument/selectionRange.
type SelectionRange struct {
	Range  Range           `json:"range"`
	Parent *SelectionRange `json:"parent,omitempty"`
}

// DocumentHighlightKind constants as defined by LSP textDocument/documentHighlight.
const (
	HighlightText  = 1
	HighlightRead  = 2
	HighlightWrite = 3
)

// DocumentHighlight represents a symbol occurrence range inside a document.
type DocumentHighlight struct {
	Range Range `json:"range"`
	Kind  int   `json:"kind,omitempty"`
}

// CodeLens represents an actionable command annotation shown above a code range.
type CodeLens struct {
	Range   Range           `json:"range"`
	Command *Command        `json:"command,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// MessageActionItem represents an action button offered in window/showMessageRequest.
type MessageActionItem struct {
	Title string `json:"title"`
}

// ShowMessageRequestParams is sent by the server in window/showMessageRequest.
type ShowMessageRequestParams struct {
	Type    int                 `json:"type"`
	Message string              `json:"message"`
	Actions []MessageActionItem `json:"actions,omitempty"`
}

// ShowDocumentParams is sent by the server in window/showDocument.
type ShowDocumentParams struct {
	URI       string `json:"uri"`
	External  bool   `json:"external,omitempty"`
	TakeFocus bool   `json:"takeFocus,omitempty"`
	Selection *Range `json:"selection,omitempty"`
}

// ShowDocumentResult is returned to the server for window/showDocument.
type ShowDocumentResult struct {
	Success bool `json:"success"`
}
