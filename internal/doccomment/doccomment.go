// Package doccomment keeps comments on the text of Markdown documents. They
// live beside Gode's settings, never in the documents, and find their text
// again after it is edited.
package doccomment

import "time"

// Thread is a comment on one place of a document, with its replies.
type Thread struct {
	ID       string            `json:"id"`
	Anchor   Anchor            `json:"anchor"`
	Entries  []Entry           `json:"entries"`
	Sessions map[string]string `json:"sessions,omitempty"` // AI backend → conversation
	Resolved bool              `json:"resolved,omitempty"`

	CreatedAt time.Time `json:"created_at"`
}

// Entry is one message of a thread: the user's, or an agent's when Backend
// is set.
type Entry struct {
	ID          string     `json:"id"`
	Text        string     `json:"text"`
	Backend     string     `json:"backend,omitempty"`
	BackendName string     `json:"backend_name,omitempty"`
	SessionID   string     `json:"session_id,omitempty"`
	MessageID   string     `json:"message_id,omitempty"` // the prompt this entry answers
	Error       string     `json:"error,omitempty"`
	Done        bool       `json:"done,omitempty"` // an agent's reply is complete
	Files       []Attached `json:"files,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
}

// Attached is a file that goes with a message, where it is on disk.
type Attached struct {
	Label string `json:"label"`
	Path  string `json:"path"`
}

// File holds the comments of one document.
type File struct {
	Path    string   `json:"path"`
	Threads []Thread `json:"threads"`
}

// Thread returns the thread named id, or nil.
func (f *File) Thread(id string) *Thread {
	for i := range f.Threads {
		if f.Threads[i].ID == id {
			return &f.Threads[i]
		}
	}
	return nil
}
