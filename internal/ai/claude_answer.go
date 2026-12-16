package ai

import (
	"slices"
	"strings"
)

// Claude Code can emit partial deltas followed by an assistant envelope
// for each completed block. Multiple envelopes can share a message ID.
// Only a block index within a message or a replayed UUID identifies a repeat.
type claudeAnswer struct {
	sequence  int
	partial   map[int]*claudeText
	current   int
	byUUID    map[string][]int
	last      *claudeText
	firstText int // first text block since the last tool call
}

type claudeText struct {
	id       int
	text     strings.Builder
	complete bool
}

func (p *claudeStreamParser) newText() *claudeText {
	p.answer.sequence++
	return &claudeText{id: p.answer.sequence}
}

func (p *claudeStreamParser) streamText(index int, delta string) {
	a := &p.answer
	if a.partial == nil {
		a.partial = make(map[int]*claudeText)
	}
	a.current = index
	b := a.partial[index]
	if b == nil {
		b = p.newText()
		a.partial[index] = b
	}
	if delta != "" && !b.complete {
		p.background.resume()
		b.text.WriteString(delta)
		p.publishText(b, delta)
	}
}

func (p *claudeStreamParser) publishText(b *claudeText, delta string) {
	if p.answer.firstText == 0 {
		p.answer.firstText = b.id
	}
	p.answer.last = b
	p.emit(Event{Kind: EventTextDelta, Text: delta, textBlock: b.id, textSnapshot: b.text.String()})
}

// Keep the actual Markdown, including whitespace. Only emit the missing
// suffix when the completed text is a continuation of the streamed prefix.
func (p *claudeStreamParser) finishText(b *claudeText, text string) {
	b.complete = true
	previous := b.text.String()
	if text == previous {
		return
	}
	delta, extends := strings.CutPrefix(text, previous)
	if !extends {
		b.text.Reset()
	}
	b.text.WriteString(delta)
	p.publishText(b, delta)
}

func (p *claudeStreamParser) assistantText(uuid string, index int, single bool, text string) {
	a := &p.answer
	if single {
		index = a.current
	}
	b := a.partial[index]
	if b == nil || b.complete {
		b = p.newText()
	}
	p.finishText(b, text)
	if uuid != "" {
		a.byUUID[uuid] = append(a.byUUID[uuid], b.id)
	}
}

func (p *claudeStreamParser) beginEnvelope(uuid string, supersedes []string) bool {
	a := &p.answer
	if uuid != "" {
		if _, seen := a.byUUID[uuid]; seen {
			return false
		}
		if a.byUUID == nil {
			a.byUUID = make(map[string][]int)
		}
		a.byUUID[uuid] = nil
	}
	// Replace obsolete response text only. Tool history and approvals
	// remain a faithful record of what actually ran.
	for _, old := range supersedes {
		for _, id := range a.byUUID[old] {
			p.emit(Event{Kind: EventTextDelta, textBlock: id})
			if a.last != nil && a.last.id == id {
				if a.firstText == id {
					a.firstText = 0
				}
				a.last = nil
			}
		}
	}
	return true
}

func (p *claudeStreamParser) finalAnswer(text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	b := p.answer.last
	if b != nil && strings.TrimSpace(text) == strings.TrimSpace(b.text.String()) {
		return
	}
	switch {
	case b == nil || p.answer.firstText == 0:
		p.finishText(p.newText(), text)
	case !b.complete || strings.HasPrefix(text, b.text.String()) || p.answer.firstText == b.id:
		// Only the text after the last tool is the final response. Earlier
		// progress shouldn't suppress a correction to a single answer.
		// Avoid replaying an aggregate result over multiple text blocks.
		p.finishText(b, text)
	}
}

// applyTextDelta is shared by sidebar turns and one-shot completions.
// Zero is the original append-only protocol used by non-Claude backends.
func (m *Message) applyTextDelta(ev Event) {
	if ev.textBlock == 0 {
		if n := len(m.Blocks); n > 0 && m.Blocks[n-1].Type == "text" {
			m.Blocks[n-1].Text += ev.Text
		} else {
			m.Blocks = append(m.Blocks, ContentBlock{Type: "text", Text: ev.Text})
		}
		return
	}
	for i := len(m.Blocks) - 1; i >= 0; i-- {
		if m.Blocks[i].textBlock != ev.textBlock {
			continue
		}
		if ev.textSnapshot == "" {
			m.Blocks = slices.Delete(m.Blocks, i, i+1)
		} else {
			m.Blocks[i].Text = ev.textSnapshot
		}
		return
	}
	if ev.textSnapshot != "" {
		m.Blocks = append(m.Blocks, ContentBlock{Type: "text", Text: ev.textSnapshot, textBlock: ev.textBlock})
	}
}
