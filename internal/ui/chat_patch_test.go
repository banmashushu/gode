package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
)

func TestChatPatchRejectsUnsafeOrStaleInput(t *testing.T) {
	a := chatTestApp(t)
	root := a.eng.RootDir()
	first, second := filepath.Join(root, "first.txt"), filepath.Join(root, "second.txt")
	for _, f := range []string{first, second} {
		if err := os.WriteFile(f, []byte("old\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	a.openFileTab(first)
	const patch = "--- a/first.txt\n+++ b/first.txt\n@@ -1 +1 @@\n-old\n+new\n"
	other := strings.ReplaceAll(patch, "first.txt", "second.txt")
	for _, text := range []string{
		patch + patch, patch + strings.Replace(other, "-old", "-changed", 1),
		strings.ReplaceAll(patch, "first.txt", "../first.txt"),
		strings.ReplaceAll(patch, "first.txt", ".git/config"),
		strings.Replace(patch, "a/first.txt", "/dev/null", 1),
		strings.Replace(patch, "b/first.txt", "b/renamed.txt", 1),
		strings.Replace(patch, "+1", "-3", 1),
		strings.Replace(patch, "@@ -1 +1", "@@ -1,3000000010 +1", 1),
		patch + "unexpected text\n", "index deadbeef..deadbeef\n", "GIT binary patch\n",
	} {
		a.previewChatPatch(text)
		p := a.ai.blockPreview
		if p == nil || p.problem == "" {
			t.Fatalf("unsafe patch accepted: %q", text)
		}
		a.confirmChatBlock(p)
		if a.eng.PendingReviewCount() != 0 || a.tabs[first].doc.Buffer.String() != "old\n" {
			t.Fatal("invalid patch mutated a buffer")
		}
	}
	a.previewChatPatch(patch + other)
	p := a.ai.blockPreview
	if p.problem != "" || len(p.edits) != 2 {
		t.Fatalf("invalid preview %+v", p)
	}
	a.tabs[second].doc.Buffer.Reset("later\n")
	a.confirmChatBlock(p)
	if a.tabs[first].doc.Buffer.String() != "old\n" || a.tabs[second].doc.Buffer.String() != "later\n" || a.eng.PendingReviewCount() != 0 {
		t.Fatal("applied a stale patch partially")
	}
	a.tabs[second].doc.Buffer.Reset("old\n")
	a.previewChatPatch(patch + other)
	a.confirmChatBlock(a.ai.blockPreview)
	for _, f := range []string{first, second} {
		if !a.eng.IsAgentEdited(f) || a.tabs[f].doc.Buffer.String() != "new\n" || !containsString(a.openOrder, f) {
			t.Fatalf("missing reviewed tab %q", f)
		}
		if d, _ := os.ReadFile(f); string(d) != "old\n" {
			t.Fatal("changed disk")
		}
	}
}

func TestChatPatchMultipleHunksAndEndings(t *testing.T) {
	t.Parallel()
	patch := "--- a/f.go\n+++ b/f.go\n@@ -1 +1,2 @@\n-a\n+A\n+extra\n@@ -3 +4 @@\n-c\n\\ No newline at end of file\n+C\n\\ No newline at end of file\n"
	p, err := parseChatPatch(patch)
	if err != nil || len(p) != 1 {
		t.Fatal(err)
	}
	if got, err := p[0].apply("a\nb\nc"); err != nil || got != "A\nextra\nb\nC" {
		t.Fatalf("bad patch: %q %v", got, err)
	}
}

func TestChatPatchCannotCrossSymlinkOrAliasTwice(t *testing.T) {
	a, left, right := workspacePair(t)
	target := filepath.Join(left, "harbor.txt")
	if err := os.Symlink(filepath.Join(right, "dashboard.txt"), filepath.Join(left, "link.txt")); err == nil {
		a.previewChatPatch("--- a/link.txt\n+++ b/link.txt\n@@ -1 +1 @@\n-sample project\n+wrong\n")
		if a.ai.blockPreview.problem == "" {
			t.Fatal("patch followed a link")
		}
	}
	const one = "--- a/harbor.txt\n+++ b/harbor.txt\n@@ -1 +1 @@\n-sample project\n+changed\n"
	a.previewChatPatch(one + strings.ReplaceAll(one, "harbor.txt", "harbor/harbor.txt"))
	if a.ai.blockPreview.problem == "" || a.eng.IsAgentEdited(target) {
		t.Fatal("same physical target appeared twice")
	}
}

func TestChatIncompleteAndScheduledBlocksAreCopyOnly(t *testing.T) {
	a := chatTestApp(t)
	for _, language := range []string{"gitcommit", "patch", "go", "bash"} {
		a.ai.popover = ""
		tt := ui.NewTester(func(c *ui.Context) { chatActionPreview(c, a, language) }, 420, 380)
		for _, popover := range []string{"", "schedules"} {
			a.ai.popover = popover
			tt.Frame()
			if !tt.HasText("复制") || tt.HasText("预览改动") || tt.HasText("填入提交说明") || tt.HasText("查看差异") || tt.HasText("在终端运行") {
				t.Errorf("unsafe %q action for %q: %v", language, popover, tt.Texts())
			}
		}
	}
}

func chatActionPreview(c *ui.Context, a *App, language string) {
	opts := a.ensureAIMarkdownOptions(c, a.activePalette(c))
	open := "```" + language + "\nexample"
	if a.ai.popover == "schedules" {
		markdown.View(c, open+"\n```", opts)
	} else {
		markdown.Stream(c, open, opts)
	}
}

func TestChatPatchCannotFollowParentLink(t *testing.T) {
	a := chatTestApp(t)
	root := a.eng.RootDir()
	dir := filepath.Join(root, "target")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte("old\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(root, "alias")); err != nil {
		t.Skip(err)
	}
	a.previewChatPatch("--- a/alias/config\n+++ b/alias/config\n@@ -1 +1 @@\n-old\n+changed\n")
	if a.ai.blockPreview.problem == "" {
		t.Fatal("patch silently redirected through a directory symlink")
	}
}

func TestChatPatchHonorsPluginEditorOwnership(t *testing.T) {
	const patch = "--- a/also.properties\n+++ b/also.properties\n@@ -1 +1 @@\n-x=first\n+x=patched\n"
	t.Run("patch opens in source", func(t *testing.T) {
		h := newEditorHarness(t)
		h.ai.activeID = "chat"
		h.openFileTab(h.path)
		h.plugins.editorDefaults = map[string]string{".properties": demoEditorID}
		path := filepath.Join(filepath.Dir(h.path), "also.properties")
		h.previewChatPatch(patch)
		if p := h.ai.blockPreview; p == nil || p.problem != "" {
			t.Fatalf("missing patch preview: %+v", p)
		}
		h.confirmChatBlock(h.ai.blockPreview)
		tab := h.tabs[path]
		if tab == nil || tab.surface != nil || tab.doc.Buffer.String() != "x=patched\n" || len(h.eng.AgentEditedReviewsForSession("chat")) != 1 {
			t.Fatal("default plugin took over the source patch during confirmation")
		}
	})
	t.Run("plugin opened during preview", func(t *testing.T) {
		h := newEditorHarness(t)
		h.ai.activeID = "chat"
		path := filepath.Join(filepath.Dir(h.path), "also.properties")
		h.previewChatPatch(patch)
		p := h.ai.blockPreview
		if p == nil || p.problem != "" {
			t.Fatalf("missing patch preview: %+v", p)
		}
		h.chooseFileEditor(path, demoEditorID, true, "")
		tab := h.tabs[path]
		if tab == nil || tab.surface == nil {
			t.Fatal("expected read-only plugin editor")
		}
		h.wait(t, func() bool { return tab.surface == nil || !tab.surface.busy })
		if tab.surface == nil || !tab.surface.readOnly {
			t.Fatal("plugin did not open read-only")
		}
		h.confirmChatBlock(p)
		if tab.doc.Buffer.String() != "x=first\n" || h.eng.PendingReviewCount() != 0 {
			t.Fatal("applied a source patch behind a read-only plugin")
		}
		h.previewChatPatch(patch)
		if h.ai.blockPreview.problem == "" {
			t.Fatal("plugin-managed source offered a second patch")
		}
	})
}
