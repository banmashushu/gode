package doccomment

import (
	"strings"
	"testing"
)

// nth anchors the nth occurrence of s in src, counting from 1.
func nth(t *testing.T, src, s string, n int) Anchor {
	t.Helper()
	start := 0
	for ; n > 0; n-- {
		i := strings.Index(src[start:], s)
		if i < 0 {
			t.Fatalf("%q not in %q", s, src)
		}
		start += i + len(s)
	}
	return NewAnchor(src, start-len(s), start, s, false)
}

func TestLocate(t *testing.T) {
	const src = "- 甲：无\n- 乙：无\n\n重试三次后放弃，并写入日志。\n"
	const quote = "重试三次后放弃"
	for _, tt := range []struct {
		name, text string
		anchor     Anchor
		want       string
		before     string // what precedes the place found
		match      Match
	}{
		{"unchanged", src, nth(t, src, quote, 1), quote, "\n\n", Exact},
		{"text added above", "新增一段\n\n" + src, nth(t, src, "无", 2), "无", "乙：", Exact},
		{"first of equal words", src, nth(t, src, "无", 1), "无", "甲：", Exact},
		{"rewritten", strings.Replace(src, quote, "最多重试五次", 1), nth(t, src, quote, 1), "最多重试五次", "\n\n", Changed},
		{"rewritten and moved", "前言\n\n" + strings.Replace(src, "三次", "五次", 1), nth(t, src, quote, 1), "重试五次后放弃", "\n\n", Changed},
		{"moved with new neighbors", "开头。" + quote + "。结尾", nth(t, src, quote, 1), "", "", Lost},
		{"document replaced", "全部重写。\n", nth(t, src, quote, 1), "", "", Lost},
		{"same word elsewhere", "- 甲：无\n", nth(t, src, "无", 2), "", "", Lost},
		{"deleted", strings.Replace(src, quote, "", 1), nth(t, src, quote, 1), "", "", Lost},
		{"whole document", "一句话", nth(t, "一句话", "一句话", 1), "一句话", "", Exact},
	} {
		start, end, match := tt.anchor.Locate(tt.text)
		if match != tt.match {
			t.Errorf("%s: match %v, want %v", tt.name, match, tt.match)
			continue
		}
		if match != Lost && (tt.text[start:end] != tt.want || !strings.HasSuffix(tt.text[:start], tt.before)) {
			t.Errorf("%s: found %q after %q", tt.name, tt.text[start:end], tt.text[:start])
		}
	}
}

func TestLocateLongQuoteSurvivesNewNeighbors(t *testing.T) {
	const quote = "请求失败后最多重试三次，仍然失败时写入日志并通知值班人员"
	a := nth(t, "甲。"+quote+"。乙", quote, 1)
	text := "完全不同的开头：" + quote + "，以及别的内容"
	if start, end, match := a.Locate(text); match != Exact || text[start:end] != quote {
		t.Fatalf("long quote not followed: %v", match)
	}
}

func TestLocateFindsNearestOfIdenticalRows(t *testing.T) {
	src := strings.Repeat("| 无 | 无 | 无 | 无 | 无 | 无 | 无 | 无 | 无 | 无 | 无 | 无 |\n", 20)
	at := strings.LastIndex(src[:len(src)/2], "无")
	a := NewAnchor(src, at, at+len("无"), "无", false)
	if start, _, match := a.Locate(src); match != Exact || start != at {
		t.Fatalf("moved from %d to %d (%v)", at, start, match)
	}
}

func TestFollowKeepsUpWithEdits(t *testing.T) {
	const src = "网络请求失败时，客户端重试三次后放弃，并写入日志。\n"
	a := nth(t, src, "重试三次", 1)
	for _, step := range []struct {
		text, want string
		match      Match
	}{
		{strings.Replace(src, "三次", "五次", 1), "重试五次", Changed},
		{"网络请求失败时，SDK 自动重试五次后放弃，并写入日志。\n", "重试五次", Changed}, // the words before it change too
		{"前言\n\n网络请求失败时，SDK 自动重试五次后停止，并报警。\n", "重试五次", Changed},
		{"前言\n\n网络请求失败时，SDK 自动重试三次后停止，并报警。\n", "重试三次", Exact}, // back to what was commented on
		{"没有了\n", "", Lost},
		{"前言\n\n网络请求失败时，SDK 自动重试三次后停止，并报警。\n", "重试三次", Exact}, // undone
	} {
		next, start, end, match := a.Follow(step.text)
		if match != step.match || match != Lost && step.text[start:end] != step.want {
			t.Fatalf("%q: %v %q", step.text, match, step.text[start:end])
		}
		if next.Display != "重试三次" {
			t.Fatalf("forgot the selection: %+v", next)
		}
		a = next
	}
}

func TestFollowRecognizesUndoneRewrite(t *testing.T) {
	const src = "请求失败时重试三次后放弃，并写入日志。\n"
	a := nth(t, src, "三次", 1)
	for _, text := range []string{"前言\n\n" + strings.Replace(src, "三次", "五次", 1), "没有了\n"} {
		a, _, _, _ = a.Follow(text)
	}
	if _, start, end, match := a.Follow(src); match != Exact || src[start:end] != "三次" {
		t.Fatalf("undone edit left the comment %v at %q", match, src[start:end])
	}
}
