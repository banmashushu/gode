package ui

import (
	"maps"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui/editor"
)

func TestMinimapChangedLines(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("文本", 4000)
	for _, tt := range []struct {
		name, original, current string
		want                    map[int]byte
	}{
		{"trim and reorder", "a\r\n\tb\r\n", " b\na\n", nil},
		{"duplicate", "a\nb\n", "a\na\n", map[int]byte{1: 'M'}},
		{"final newline", "a", "a\n", map[int]byte{1: 'A'}},
		{"empty", "a", "", map[int]byte{0: 'M'}},
		{"across chunks", long + "\nA\n", long + "\nB\n", map[int]byte{1: 'M'}},
		{"line limit", "a", strings.Repeat("a\n", 15000), nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := minimapChangedLines(t.Name(), editor.NewBuffer(tt.current), editor.NewBuffer(tt.original))
			if !maps.Equal(got, tt.want) {
				t.Fatalf("changed lines = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestMinimapReplacedBuffers(t *testing.T) {
	t.Parallel()
	path := t.Name() + ".go"
	buf := editor.NewBuffer("package p\n")
	entry := minimapPrepareEntry(buf, path, path, buf.Version())
	minimapChangedLines(path, buf, editor.NewBuffer("package p\n"))
	// Loading HEAD replaces the disk baseline without editing the document.
	base := editor.NewBuffer("package q\n")
	if got := minimapChangedLines(path, buf, base); got[0] != 'M' {
		t.Errorf("replacing baseline left stale markers: %v", got)
	}
	reopened := editor.NewBuffer("package q\n")
	if got := minimapChangedLines(path, reopened, base); len(got) != 0 {
		t.Errorf("reopening file left stale markers: %v", got)
	}
	if minimapPrepareEntry(reopened, path, path, reopened.Version()) == entry {
		t.Error("reopening file reused previous syntax tokens")
	}
}

func BenchmarkMinimapChangedLines(b *testing.B) {
	text := strings.Repeat("func example() { println(123) }\n", 5000)
	buf, base := editor.NewBuffer(text), editor.NewBuffer(text)
	b.ReportAllocs()
	replacement, next := "F", "X"
	for b.Loop() {
		buf.Edit(editor.Edit{Start: 0, End: 1, Text: replacement})
		replacement, next = next, replacement
		if minimapChangedLines(b.Name(), buf, base)[0] != 'M' {
			b.Fatal("missing modified line")
		}
	}
}
