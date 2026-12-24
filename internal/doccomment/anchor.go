package doccomment

import (
	"strings"
	"unicode/utf8"
)

// Anchor remembers a range of a document by its text and the text around it.
type Anchor struct {
	Quote   string `json:"quote"` // source text, as last seen in the file
	Prefix  string `json:"prefix,omitempty"`
	Suffix  string `json:"suffix,omitempty"`
	Display string `json:"display"` // what the user selected, as shown
	Start   int    `json:"start"`   // byte offset when it was last seen
	Block   bool   `json:"block,omitempty"`
	// Twin is how much context tells the quote from equal text elsewhere in
	// the document, 0 when there is none. Sections made from a template
	// repeat their neighbors too.
	Twin int `json:"twin,omitempty"`
	// First is the anchor as the user made it, once its text has changed.
	First *Anchor `json:"first,omitempty"`
}

// Match tells how an anchor was found.
type Match uint8

const (
	Exact   Match = iota
	Changed       // the text was rewritten in its place
	Lost
)

const (
	contextRunes = 48 // kept on each side
	bracketRunes = 24 // of them, needed on each side of rewritten text
	enoughRunes  = 8  // of context that tell short equal quotes apart
	uniqueRunes  = 12 // a quote this long identifies itself
	movedRunes   = 24 // of context that moved along with a quote
)

func NewAnchor(src string, start, end int, display string, block bool) Anchor {
	a := Anchor{
		Quote: src[start:end], Prefix: lastRunes(src[:start], contextRunes), Suffix: firstRunes(src[end:], contextRunes),
		Display: display, Start: start, Block: block,
	}
	for at := range occurrences(src, a.Quote) {
		if at != start {
			a.Twin = max(a.Twin, 1+a.context(src, at))
		}
	}
	return a
}

// context counts the runes of the anchor's neighbors around its quote at at.
func (a Anchor) context(src string, at int) int {
	return commonSuffix(src[:at], a.Prefix) + commonPrefix(src[at+len(a.Quote):], a.Suffix)
}

// Follow takes the anchor through an edit. Where the anchor was known before
// it, it moves with its text, however alike other parts of the document are.
func (a Anchor) Follow(e *Edit) (next Anchor, start, end int, m Match) {
	if from, to := a.Start, a.Start+len(a.Quote); a.Quote != "" && to <= len(e.old) && e.old[from:to] == a.Quote {
		if start, end, ok := e.shift(from, to); ok {
			if e.src[start:end] == a.Quote {
				return a.at(e.src, start, end)
			}
			if at, n := a.exact(e.src); at >= 0 && n >= movedRunes {
				return a.at(e.src, at, at+len(a.Quote)) // the section moved
			}
			return a.at(e.src, start, end)
		}
		if at, _ := a.exact(e.src); at >= 0 {
			return a.at(e.src, at, at+len(a.Quote))
		}
		return a, 0, 0, Lost
	}
	if start, end, m = a.Locate(e.src); m != Lost {
		return a.at(e.src, start, end)
	}
	if a.First != nil { // all edits undone
		if at, _ := a.First.exact(e.src); at >= 0 {
			return a.at(e.src, at, at+len(a.First.Quote))
		}
	}
	return a, 0, 0, Lost
}

func (a Anchor) at(src string, start, end int) (Anchor, int, int, Match) {
	next, first := NewAnchor(src, start, end, a.Display, a.Block), a.First
	if first == nil {
		first = &a
	}
	if next.Quote == first.Quote {
		return next, start, end, Exact
	}
	next.First = first
	return next, start, end, Changed
}

// Locate finds the anchored text in a document edited out of sight. It
// prefers to lose a comment over attaching it to equal text elsewhere.
func (a Anchor) Locate(src string) (start, end int, m Match) {
	if a.Quote == "" {
		return 0, 0, Lost
	}
	if at, _ := a.exact(src); at >= 0 {
		return at, at + len(a.Quote), Exact
	}
	return a.bracket(src)
}

// exact returns where the quote stands in src, among n runes of its old
// neighbors, or -1 when equal text can't be told from it.
func (a Anchor) exact(src string) (at, n int) {
	all := utf8.RuneCountInString(a.Prefix) + utf8.RuneCountInString(a.Suffix)
	need := min(enoughRunes, all)
	if utf8.RuneCountInString(a.Quote) >= uniqueRunes {
		need = 0
	}
	need = min(max(need, a.Twin), all)
	at = -1
	for i := range occurrences(src, a.Quote) {
		if c := a.context(src, i); c >= need && (at < 0 || c > n || c == n && distance(i, a.Start) < distance(at, a.Start)) {
			at, n = i, c
		}
	}
	return at, n
}

// bracket finds what now stands between the anchor's old neighbors.
func (a Anchor) bracket(src string) (start, end int, m Match) {
	before, after := lastRunes(a.Prefix, bracketRunes), firstRunes(a.Suffix, bracketRunes)
	if a.Twin > 0 {
		before, after = a.Prefix, a.Suffix
	}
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
