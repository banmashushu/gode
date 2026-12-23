package doccomment

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Edit is the change from one text of a document to the next, for the
// anchors to move along with it.
type Edit struct {
	old, src       string
	prefix, suffix int // bytes both share at their ends, each at its longest
	equal          []equal
	compared       bool
}

// equal is a run of text that an edit kept, at a in the old text and at b in
// the new.
type equal struct{ a, b, n int }

// Comparing takes time and memory by the product of the sizes.
const (
	maxLineTable = 2 << 20
	maxRuneTable = 1 << 20
)

// NewEdit compares two texts. Without the old one, anchors are searched for.
func NewEdit(old, src string) *Edit {
	e := &Edit{old: old, src: src}
	for e.prefix < min(len(old), len(src)) && old[e.prefix] == src[e.prefix] {
		e.prefix++
	}
	for e.prefix > 0 && (e.prefix < len(old) && !utf8.RuneStart(old[e.prefix]) || e.prefix < len(src) && !utf8.RuneStart(src[e.prefix])) {
		e.prefix--
	}
	for e.suffix < min(len(old), len(src)) && old[len(old)-1-e.suffix] == src[len(src)-1-e.suffix] {
		e.suffix++
	}
	for e.suffix > 0 && (!utf8.RuneStart(old[len(old)-e.suffix]) || !utf8.RuneStart(src[len(src)-e.suffix])) {
		e.suffix--
	}
	return e
}

// shift returns where the old text from start to end is in the new one, or
// what took its place. It isn't ok when nothing did, or when too little
// around it was kept to tell.
func (e *Edit) shift(start, end int) (from, to int, ok bool) {
	if end <= e.prefix {
		return start, end, true
	}
	if delta := len(e.src) - len(e.old); start >= len(e.old)-e.suffix {
		return start + delta, end + delta, true
	}
	kept := e.around(start, end)
	from, to = 0, len(e.src)
	for _, k := range kept {
		if k.a+k.n > start {
			if k.a <= start {
				from = k.b + start - k.a
			}
			break
		}
		from = k.b + k.n
	}
	for _, k := range slices.Backward(kept) {
		if k.a < end {
			if k.a+k.n >= end {
				to = k.b + end - k.a
			}
			break
		}
		to = k.b
	}
	if from < to && e.src[from:to] != e.old[start:end] {
		// Words added right beside rewritten ones belong to the rewrite, up to
		// the next punctuation.
		for i, k := range kept {
			if k.a == start && i > 0 && kept[i-1].a+kept[i-1].n == start {
				if at := kept[i-1].b + kept[i-1].n; isWord(e.src[at:from]) {
					from = at
				}
			}
			if k.a+k.n == end && i+1 < len(kept) && kept[i+1].a == end {
				if at := kept[i+1].b; isWord(e.src[to:at]) {
					to = at
				}
			}
		}
	}
	if from >= to || to-from > 4*(end-start)+400 || strings.TrimSpace(e.src[from:to]) == "" {
		return 0, 0, false
	}
	return from, to, e.vouched(kept, start, end)
}

func isWord(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// vouched reports whether enough of the neighbors of a range were kept, in
// runs too long to be a coincidence.
func (e *Edit) vouched(kept []equal, start, end int) bool {
	left := len(e.old[:start]) - len(lastRunes(e.old[:start], contextRunes))
	right := end + len(firstRunes(e.old[end:], contextRunes))
	count := func(from, to int) (n int) {
		if from < to {
			for _, r := range e.old[from:to] {
				if !unicode.IsSpace(r) {
					n++
				}
			}
		}
		return n
	}
	all := count(left, start) + count(end, right)
	n := 0
	for _, k := range kept {
		if utf8.RuneCountInString(strings.TrimSpace(e.old[k.a:k.a+k.n])) >= 4 {
			n += count(max(k.a, left), min(k.a+k.n, start)) + count(max(k.a, end), min(k.a+k.n, right))
		}
	}
	return n >= min(enoughRunes, all)
}

// around returns the runs of text the edit kept, letter by letter where the
// range is and by whole lines elsewhere.
func (e *Edit) around(start, end int) []equal {
	if !e.compared {
		e.compared = true
		e.equal = e.lines()
	}
	var out []equal
	a, b := 0, 0
	gap := func(toA, toB int) {
		if a < end && start < toA && a < toA && b < toB {
			out = append(out, runes(e.old[a:toA], e.src[b:toB], a, b)...)
		}
	}
	for _, k := range e.equal {
		gap(k.a, k.b)
		out = append(out, k)
		a, b = k.a+k.n, k.b+k.n
	}
	gap(len(e.old), len(e.src))
	return joined(out)
}

// lines compares the part between the shared ends line by line.
func (e *Edit) lines() []equal {
	prefix := e.prefix
	suffix := min(e.suffix, len(e.old)-prefix, len(e.src)-prefix)
	for suffix > 0 && (!utf8.RuneStart(e.old[len(e.old)-suffix]) || !utf8.RuneStart(e.src[len(e.src)-suffix])) {
		suffix--
	}
	// Whole lines only, so that the same lines compare equal.
	prefix = strings.LastIndexByte(e.old[:prefix], '\n') + 1
	if i := strings.IndexByte(e.old[len(e.old)-suffix:], '\n'); suffix > 0 && i >= 0 {
		suffix -= i + 1
	} else {
		suffix = 0
	}
	var out []equal
	if prefix > 0 {
		out = append(out, equal{0, 0, prefix})
	}
	olds := strings.SplitAfter(e.old[prefix:len(e.old)-suffix], "\n")
	news := strings.SplitAfter(e.src[prefix:len(e.src)-suffix], "\n")
	if len(olds)*len(news) <= maxLineTable {
		a, b, i, j := prefix, prefix, 0, 0
		for _, m := range common(olds, news) {
			for ; i < m[0]; i++ {
				a += len(olds[i])
			}
			for ; j < m[1]; j++ {
				b += len(news[j])
			}
			if n := len(olds[i]); n > 0 {
				out = append(out, equal{a, b, n})
			}
		}
	}
	if suffix > 0 {
		out = append(out, equal{len(e.old) - suffix, len(e.src) - suffix, suffix})
	}
	return joined(out)
}

func runes(old, src string, a, b int) (out []equal) {
	olds, news := []rune(old), []rune(src)
	if len(olds)*len(news) > maxRuneTable || !utf8.ValidString(old) || !utf8.ValidString(src) {
		return nil
	}
	i, j := 0, 0
	for _, m := range common(olds, news) {
		a += len(string(olds[i:m[0]]))
		b += len(string(news[j:m[1]]))
		i, j = m[0], m[1]
		out = append(out, equal{a, b, utf8.RuneLen(olds[i])})
	}
	return out
}

// joined merges runs that touch in both texts.
func joined(runs []equal) (out []equal) {
	for _, k := range runs {
		if n := len(out); n > 0 && out[n-1].a+out[n-1].n == k.a && out[n-1].b+out[n-1].n == k.b {
			out[n-1].n += k.n
		} else {
			out = append(out, k)
		}
	}
	return out
}

// common returns the index pairs of a longest common subsequence.
func common[T comparable](a, b []T) (out [][2]int) {
	w := len(b) + 1
	table := make([]int32, (len(a)+1)*w)
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				table[i*w+j] = table[(i+1)*w+j+1] + 1
			} else {
				table[i*w+j] = max(table[(i+1)*w+j], table[i*w+j+1])
			}
		}
	}
	for i, j := 0, 0; i < len(a) && j < len(b); {
		switch {
		case a[i] == b[j]:
			out = append(out, [2]int{i, j})
			i++
			j++
		case table[(i+1)*w+j] >= table[i*w+j+1]:
			i++
		default:
			j++
		}
	}
	return out
}
