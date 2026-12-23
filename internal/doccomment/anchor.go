package doccomment

import (
	"cmp"
	"strings"
	"unicode/utf8"
)

// Anchor remembers a range of a document by its text and the text around it.
type Anchor struct {
	Quote    string `json:"quote"`              // source text, as last seen in the file
	Original string `json:"original,omitempty"` // the quote commented on, once it changed
	Prefix   string `json:"prefix,omitempty"`
	Suffix   string `json:"suffix,omitempty"`
	Display  string `json:"display"` // what the user selected, as shown
	Start    int    `json:"start"`   // byte offset when it was last seen
	Block    bool   `json:"block,omitempty"`
}

// Match tells how an anchor was found.
type Match uint8

const (
	Exact   Match = iota
	Changed       // the text was rewritten between the same neighbors
	Lost
)

const (
	contextRunes = 48 // kept on each side
	bracketRunes = 24 // of them, needed on each side of rewritten text
	enoughRunes  = 8  // of context that tell short equal quotes apart
	uniqueRunes  = 12 // a quote this long identifies itself
)

func NewAnchor(src string, start, end int, display string, block bool) Anchor {
	return Anchor{
		Quote: src[start:end], Prefix: lastRunes(src[:start], contextRunes), Suffix: firstRunes(src[end:], contextRunes),
		Display: display, Start: start, Block: block,
	}
}

// Follow locates the anchor in an edited src and anchors it there anew, so
// that it survives a series of edits around and within its text.
func (a Anchor) Follow(src string) (next Anchor, start, end int, m Match) {
	start, end, m = a.Locate(src)
	if m != Exact && a.Original != "" { // edits undone
		was := a
		was.Quote = a.Original
		if at, to, back := was.Locate(src); back == Exact {
			start, end, m = at, to, back
		}
	}
	if m == Lost {
		return a, 0, 0, Lost
	}
	next = NewAnchor(src, start, end, a.Display, a.Block)
	if original := cmp.Or(a.Original, a.Quote); original != next.Quote {
		next.Original = original
		return next, start, end, Changed
	}
	return next, start, end, Exact
}

// Locate finds the anchored text in src. It prefers to lose a comment over
// attaching it to equal text elsewhere.
func (a Anchor) Locate(src string) (start, end int, m Match) {
	if a.Quote == "" {
		return 0, 0, Lost
	}
	need := min(enoughRunes, utf8.RuneCountInString(a.Prefix)+utf8.RuneCountInString(a.Suffix))
	if utf8.RuneCountInString(a.Quote) >= uniqueRunes {
		need = 0
	}
	best, score := -1, 0
	for at := range occurrences(src, a.Quote) {
		n := commonSuffix(src[:at], a.Prefix) + commonPrefix(src[at+len(a.Quote):], a.Suffix)
		if n < need || best >= 0 && (n < score || n == score && distance(at, a.Start) >= distance(best, a.Start)) {
			continue
		}
		best, score = at, n
	}
	if best >= 0 {
		return best, best + len(a.Quote), Exact
	}
	return a.bracket(src)
}

// bracket finds what now stands between the anchor's old neighbors.
func (a Anchor) bracket(src string) (start, end int, m Match) {
	before, after := lastRunes(a.Prefix, bracketRunes), firstRunes(a.Suffix, bracketRunes)
	if utf8.RuneCountInString(before)+utf8.RuneCountInString(after) < enoughRunes {
		return 0, 0, Lost
	}
	limit := 4*len(a.Quote) + 400
	start = -1
	for at := range occurrences(src, before) {
		from := at + len(before)
		n := len(src) - from
		if after != "" {
			n = strings.Index(src[from:], after)
		}
		if n <= 0 || n > limit || strings.TrimSpace(src[from:from+n]) == "" ||
			start >= 0 && distance(from, a.Start) >= distance(start, a.Start) {
			continue
		}
		start, end = from, from+n
	}
	if start < 0 {
		return 0, 0, Lost
	}
	return start, end, Changed
}

// occurrences yields where s starts in src: only at 0 when s is empty, as the
// text before the start of a document is.
func occurrences(src, s string) func(func(int) bool) {
	return func(yield func(int) bool) {
		if s == "" {
			yield(0)
			return
		}
		for from := 0; ; {
			i := strings.Index(src[from:], s)
			if i < 0 || !yield(from+i) {
				return
			}
			_, size := utf8.DecodeRuneInString(src[from+i:])
			from += i + size
		}
	}
}

func distance(a, b int) int { return max(a-b, b-a) }

func firstRunes(s string, n int) string {
	for i := range s {
		if n == 0 {
			return s[:i]
		}
		n--
	}
	return s
}

func lastRunes(s string, n int) string {
	i := len(s)
	for ; n > 0 && i > 0; n-- {
		_, size := utf8.DecodeLastRuneInString(s[:i])
		i -= size
	}
	return s[i:]
}

// commonPrefix counts the runes a and b share at their start.
func commonPrefix(a, b string) (n int) {
	for a != "" && b != "" {
		r, size := utf8.DecodeRuneInString(a)
		if q, _ := utf8.DecodeRuneInString(b); q != r {
			break
		}
		a, b, n = a[size:], b[size:], n+1
	}
	return n
}

// commonSuffix counts the runes a and b share at their end.
func commonSuffix(a, b string) (n int) {
	for a != "" && b != "" {
		r, size := utf8.DecodeLastRuneInString(a)
		if q, _ := utf8.DecodeLastRuneInString(b); q != r {
			break
		}
		a, b, n = a[:len(a)-size], b[:len(b)-size], n+1
	}
	return n
}
