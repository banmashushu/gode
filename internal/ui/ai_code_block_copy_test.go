package ui

import (
	"fmt"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"gode/internal/ai"
)

func TestAIChatCodeBlockCopyButton(t *testing.T) {
	t.Parallel()
	codes := []string{"first block\n", "https://example.com/pull/147\n麻烦 @Someone 看一下\n"}
	for _, done := range []bool{true, false} {
		t.Run(fmt.Sprintf("done=%v", done), func(t *testing.T) {
			t.Parallel()
			// Both blocks are the first of their own Markdown view.
			app, _, _ := newAIChatCopyTestApp(t, []ai.Message{
				{ID: "u1", Role: "user", Text: "写一段消息", Done: true},
				{ID: "a1", Role: "assistant", Done: done, Blocks: []ai.ContentBlock{
					{Type: "text", Text: "```text\n" + codes[0] + "```"},
					{Type: "text", Text: "```text\n" + codes[1] + "```\n\n发送即可。"},
				}},
			})
			tt := ui.NewTester(app.view, 1280, 820)
			tt.Frame()
			var buttons []ui.Rect
			for _, info := range tt.AccessAll() {
				if info.Role == ui.RoleButton && info.Name == "复制代码" {
					buttons = append(buttons, info.Bounds)
				}
			}
			if len(buttons) != len(codes) {
				t.Fatalf("got %d code copy buttons, want %d", len(buttons), len(codes))
			}
			for i, r := range buttons {
				for _, x := range []float32{r.X + 8, r.X + r.W - 8} { // icon, label
					if tt.HasText("已复制") {
						t.Fatal("feedback shows before the click")
					}
					tt.ClickAt(x, r.Y+r.H/2)
					if got := tt.Clipboard(); got != codes[i] {
						t.Fatalf("clipboard = %q, want %q", got, codes[i])
					}
					shown := 0
					for _, s := range tt.Texts() {
						if s == "已复制" {
							shown++
						}
					}
					if shown != 1 {
						t.Fatalf("feedback shows on %d blocks after copying block %d, want 1", shown, i)
					}
					tt.Advance(1600 * time.Millisecond)
				}
			}
			if tt.HasText("已复制") {
				t.Fatal("feedback did not expire")
			}
		})
	}
}
