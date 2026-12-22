package ui

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"gode/internal/theme"
)

func TestLocalMermaidPreview(t *testing.T) {
	t.Parallel()
	diagram := "gantt\n    title 版本排期\n    设计评审 :done, design, 2026-12-11, 1d\n    实现 :active, after design, 2d\n"
	flow := "flowchart LR\nA --> B"
	doc := "# Roadmap\n\n" + "```mermaid\n" + diagram + "```\n\n" + "```mermaid\n" + flow + "\n```\n\n```go\nvar unchanged = true\n```\n"
	app, dir := newMediaTestApp(t, map[string][]byte{"plan.md": []byte(doc), "plan.mmd": []byte(diagram), "other.MERMAID": []byte(flow)})
	tt := ui.NewTester(app.view, 1410, 870)
	for _, name := range []string{"plan.md", "plan.mmd", "other.MERMAID"} {
		app.openFileTab(filepath.Join(dir, name))
		for _, mode := range []int{1, 2} {
			app.mdPreviewMode = mode
			tt.Frame()
			tt.Frame()
			if !tt.HasText(tr("Mermaid 原生图表", "Native Mermaid diagram")) || !tt.HasText(tr("预览", "Preview")) {
				t.Fatalf("missing preview for %s", name)
			}
			if name == "plan.md" {
				entries := app.mediaState().diagrams.recent
				if !tt.HasText("Roadmap") || !tt.HasText("var unchanged") ||
					!slices.ContainsFunc(entries, func(r diagramResult) bool { return strings.Contains(r.key.source, "设计评审") }) ||
					!slices.ContainsFunc(entries, func(r diagramResult) bool { return strings.Contains(r.key.source, "flowchart LR") }) {
					t.Fatal("lost Markdown or one of the two native diagrams")
				}
			}
		}
	}
}

func TestMermaidAssetsAreLocal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		path, content string
		status        int
	}{
		{"/index.html", "default-src 'none'", 200}, {"/mermaid.min.js", "globalThis", 200}, {"/render.js", "mermaid.render", 200}, {"/LICENSE", "MIT License", 200}, {"/other", "", 404},
	} {
		w := httptest.NewRecorder()
		serveMermaid(w, httptest.NewRequest("GET", "gode-mermaid://localhost"+tc.path, nil))
		if w.Code != tc.status || !bytes.Contains(w.Body.Bytes(), []byte(tc.content)) {
			t.Errorf("missing %s (%d)", tc.path, w.Code)
		}
	}
}

func TestMermaidPreservesRawFile(t *testing.T) {
	t.Parallel()
	src := "sequenceDiagram\nA->>B: hello\n```\n![image](https://example.org)\n"
	app := &App{}
	tt := ui.NewTester(func(c *ui.Context) {
		app.markdownPreviewView(c, theme.Resolve(theme.Light, false), src, "diagram.mmd")
	}, 850, 500)
	if err := tt.Click(tr("复制", "Copy")); err != nil || tt.Clipboard() != src || !tt.HasText("![image](https://example.org)") {
		t.Fatalf("standalone source was altered or interpreted as Markdown: %q (%v)", tt.Clipboard(), err)
	}
	data := mermaidRenderRequest(src+"</script>\u2028", true, 4)
	var parsed struct {
		Source   string
		Dark     bool
		Revision int
	}
	if strings.Contains(data, "</script>") || json.Unmarshal([]byte(data), &parsed) != nil || parsed.Source != src+"</script>\u2028" || !parsed.Dark || parsed.Revision != 4 {
		t.Fatal("unsafe or changed source")
	}
}
