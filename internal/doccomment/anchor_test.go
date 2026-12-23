package doccomment

import (
	"math/rand/v2"
	"strings"
	"testing"
	"unicode/utf8"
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
	a, old := nth(t, src, "重试三次", 1), src
	for _, step := range []struct {
		text, want string
		match      Match
	}{
		{strings.Replace(src, "三次", "五次", 1), "重试五次", Changed},
		{"网络请求失败时，SDK 自动重试五次后放弃，并写入日志。\n", "重试五次", Changed}, // the words before it change too
		{"前言\n\n网络请求失败时，SDK 自动重试五次后停止，并报警。\n", "重试五次", Changed},
		{"前言\n\n网络请求失败时，SDK 自动重试三次后停止，并报警。\n", "重试三次", Exact}, // back to what was commented on
	} {
		next, start, end, match := a.Follow(NewEdit(old, step.text))
		if match != step.match || match != Lost && step.text[start:end] != step.want {
			t.Fatalf("%q: %v %q", step.text, match, step.text[start:end])
		}
		if next.Display != "重试三次" {
			t.Fatalf("forgot the selection: %+v", next)
		}
		a, old = next, step.text
	}
}

// follow takes an anchor through a series of texts, as the preview does: a
// lost anchor has no place to start from.
func follow(a Anchor, texts ...string) (Anchor, int, int, Match) {
	old, start, end, match := texts[0], 0, 0, Exact
	for _, text := range texts[1:] {
		if match == Lost {
			old = ""
		}
		a, start, end, match = a.Follow(NewEdit(old, text))
		old = text
	}
	return a, start, end, match
}

func TestFollowRecognizesUndoneRewrite(t *testing.T) {
	const src = "请求失败时重试三次后放弃，并写入日志。\n"
	a := nth(t, src, "三次", 1)
	_, start, end, match := follow(a, src, "前言\n\n"+strings.Replace(src, "三次", "五次", 1), "没有了\n", src)
	if match != Exact || src[start:end] != "三次" {
		t.Fatalf("undone edit left the comment %v at %q", match, src[start:end])
	}
}

const sections = "# 分工\n\n### 模块甲\n\n- 负责人：待定\n- 状态：待定\n\n### 模块乙\n\n- 负责人：待定\n- 状态：待定\n"

// Sections made from a template hold the same words among the same neighbors.
func TestCommentStaysInItsSection(t *testing.T) {
	a := nth(t, sections, "待定", 1)
	edited := strings.Replace(sections, "负责人：待定", "负责人：张三", 1)
	check := func(name, text string, start, end int, match, wantMatch Match, want string) {
		t.Helper()
		if match != wantMatch || match != Lost && (text[start:end] != want || !strings.HasSuffix(text[:start], "模块甲\n\n- 负责人：")) {
			t.Errorf("%s: %v at %q after %q", name, match, text[start:end], text[:start])
		}
	}
	_, start, end, match := follow(a, sections, edited)
	check("edited", edited, start, end, match, Changed, "张三")
	_, start, end, match = follow(a, sections, edited, sections)
	check("reverted", sections, start, end, match, Exact, "待定")
	start, end, match = a.Locate(edited)
	check("edited while closed", edited, start, end, match, Changed, "张三")

	without := strings.Replace(sections, "### 模块甲\n\n- 负责人：待定\n- 状态：待定\n\n", "", 1)
	if _, start, end, match := follow(a, sections, without); match != Lost {
		t.Errorf("section deleted: %v at %q after %q", match, without[start:end], without[:start])
	}
	if start, end, match := a.Locate(without); match != Lost {
		t.Errorf("section deleted while closed: %v at %q after %q", match, without[start:end], without[:start])
	}
	_, start, end, match = follow(a, sections, without, sections)
	check("section restored", sections, start, end, match, Exact, "待定")
}

func TestRepeatedLongLineKeepsItsPlace(t *testing.T) {
	const line = "上线前需要通知值班人员并确认回滚方案"
	src := "## 预发布\n\n检查配置。\n\n" + line + "\n\n## 生产\n\n检查权限。\n\n" + line + "\n"
	without := src[strings.Index(src, "## 生产"):]
	a := nth(t, src, line, 1)
	if _, _, _, match := follow(a, src, without); match != Lost {
		t.Errorf("deleted section: %v", match)
	}
	if _, _, match := a.Locate(without); match != Lost {
		t.Errorf("deleted while closed: %v", match)
	}
	b := nth(t, src, line, 2)
	if _, start, _, match := follow(b, src, without); match != Exact || without[start:start+len(line)] != line {
		t.Errorf("the other section's comment: %v", match)
	}
	if _, _, match := b.Locate(without); match != Exact {
		t.Errorf("the other section's comment, while closed: %v", match)
	}
}

func TestFollowThroughOneBigEdit(t *testing.T) {
	const src = "# 重试\n\n第一段说明背景。\n\n请求失败时重试三次后放弃。\n\n最后一段说明日志。\n"
	for _, tt := range []struct {
		name, quote, text, want string
		match                   Match
	}{
		{"edits on both sides", "重试三次", "# 重试策略\n\n背景改写了。\n\n请求失败时重试三次后放弃。\n\n日志也改写了。\n", "重试三次", Exact},
		{"paragraph rewritten", "重试三次", "# 重试\n\n第一段说明背景。\n\n出错后最多重试五次，随后写日志。\n\n最后一段说明日志。\n", "重试五次", Changed},
		{"sections reordered", "请求失败时重试三次后放弃。", "# 重试\n\n请求失败时重试三次后放弃。\n\n最后一段说明日志。\n\n第一段说明背景。\n", "请求失败时重试三次后放弃。", Exact},
		{"text added right before and after", "三次", "# 重试\n\n第一段说明背景。\n\n请求失败时重试至少三次以上后放弃。\n\n最后一段说明日志。\n", "三次", Exact},
		{"rewritten with words added at both ends", "重试三次", "# 重试\n\n第一段说明背景。\n\n请求失败时最多重试五次左右后放弃。\n\n最后一段说明日志。\n", "最多重试五次左右", Changed},
		{"paragraph deleted", "重试三次", "# 重试\n\n第一段说明背景。\n\n最后一段说明日志。\n", "", Lost},
		{"document replaced", "重试三次", "完全是另一份文档\n\n讲的是缓存\n", "", Lost},
	} {
		a := nth(t, src, tt.quote, strings.Count(src[:strings.LastIndex(src, tt.quote)+1], tt.quote)+1)
		_, start, end, match := follow(a, src, tt.text)
		if match != tt.match || match != Lost && tt.text[start:end] != tt.want {
			t.Errorf("%s: %v at %q", tt.name, match, tt.text[start:end])
		}
	}
}

func TestFollowIdenticalRows(t *testing.T) {
	src := strings.Repeat("| 无 | 无 |\n", 9)
	at := 5*len("| 无 | 无 |\n") + 2
	a := NewAnchor(src, at, at+len("无"), "无", false)
	text := strings.Replace(src, "| 无 | 无 |\n", "| 有 | 无 |\n| 新 | 行 |\n", 1)
	if _, start, _, match := follow(a, src, text); match != Exact || start != at+len("| 新 | 行 |\n") {
		t.Fatalf("%v at %d, want %d", match, start, at+len("| 新 | 行 |\n"))
	}
}

// Every edit must leave a comment on whole characters of the new text.
func TestFollowRandomEdits(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	pieces := []string{"待定", "重试", "\n\n", "- ", "甲", "乙", "，", "a_b", "😀", "**"}
	for range 3000 {
		var b strings.Builder
		for range 5 + rng.IntN(30) {
			b.WriteString(pieces[rng.IntN(len(pieces))])
		}
		old := []rune(b.String())
		from := rng.IntN(len(old))
		to := from + 1 + rng.IntN(len(old)-from)
		src := string(old)
		start, end := len(string(old[:from])), len(string(old[:to]))
		a := NewAnchor(src, start, end, "", false)
		x := rng.IntN(len(old) + 1)
		y := x + rng.IntN(len(old)-x+1)
		insert := pieces[rng.IntN(len(pieces))]
		text := string(old[:x]) + insert + string(old[y:])
		next, s, e, match := a.Follow(NewEdit(src, text))
		if match == Lost {
			continue
		}
		if s < 0 || e > len(text) || s >= e || !utf8.ValidString(text[s:e]) || next.Quote != text[s:e] || next.Start != s {
			t.Fatalf("%q [%d:%d] → %q: [%d:%d] %v", src, start, end, text, s, e, match)
		}
		if untouched := y <= from || x >= to; untouched && text[s:e] != src[start:end] {
			t.Fatalf("%q: an edit elsewhere moved %q to %q", src, src[start:end], text[s:e])
		}
	}
}

func TestFollowInvalidUTF8(t *testing.T) {
	src := "前言 \xff\xfe 说明\n重试三次 \xe4 后放弃\n结尾 \x80\n"
	a := nth(t, src, "重试三次", 1)
	for i := range len(src) {
		for _, text := range []string{src[:i] + "\xff" + src[i:], src[:i], src[i:]} {
			if _, start, end, match := a.Follow(NewEdit(src, text)); match != Lost && (start < 0 || end > len(text) || start >= end) {
				t.Fatalf("%q: [%d:%d]", text, start, end)
			}
		}
	}
}
