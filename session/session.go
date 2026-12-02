// Package session persists multi-turn conversations so an identity remembers
// the dialogue itself — not just durable facts (that's the memory package), but
// the running back-and-forth. A session is the agent's message history stored as
// JSON under a profile's data dir, loaded at the start of a turn and saved after,
// so `harness chat` can pick a conversation back up where it left off.
package session

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/flakerimi/harness/provider"
)

// Session is one persisted conversation. Provider/Model are optional per-chat
// overrides (set e.g. by a channel's /model command); empty means "use the
// surface's default".
type Session struct {
	ID       string             `json:"id"`
	Provider string             `json:"provider,omitempty"`
	Model    string             `json:"model,omitempty"`
	Title    string             `json:"title,omitempty"` // generated once after the first exchange
	History  []provider.Message `json:"history"`

	// The compacted head of History: Summary stands in for the first
	// SummaryCovered messages when the prompt is assembled, and SummaryAnchor
	// ties it to the message it ends on. History itself is never shortened.
	// Kept here so a long conversation is summarized once and then extended,
	// not re-summarized from the top on every request.
	Summary        string `json:"summary,omitempty"`
	SummaryCovered int    `json:"summary_covered,omitempty"`
	SummaryAnchor  uint64 `json:"summary_anchor,omitempty"`

	// Active is when the conversation last took a turn. A surface that expires
	// idle context compares against it; the zero value (a session saved before
	// the field existed) reads as long idle.
	Active time.Time `json:"active,omitzero"`
}

// Idle reports whether the conversation has sat untouched for longer than
// after — the cue for a surface to start the next request fresh. A zero after
// disables expiry; a conversation with no history has nothing to expire.
func (s *Session) Idle(after time.Duration) bool {
	return after > 0 && len(s.History) > 0 && time.Since(s.Active) > after
}

// Turns reports how many user messages the conversation holds — a cheap proxy
// for "how long is this conversation" without counting tool round-trips.
func (s *Session) Turns() int {
	n := 0
	for _, m := range s.History {
		if m.Role == "user" {
			n++
		}
	}
	return n
}

// Transcript renders a conversation as a readable dialogue — user and assistant
// text only; tool calls and results are omitted — for feeding a session into a
// reflection or summary run.
func Transcript(history []provider.Message) string {
	var b strings.Builder
	for _, m := range history {
		var parts []string
		for _, blk := range m.Content {
			if blk.Type == provider.BlockText && strings.TrimSpace(blk.Text) != "" {
				parts = append(parts, blk.Text)
			}
		}
		if len(parts) == 0 {
			continue // skip tool-only turns
		}
		switch m.Role {
		case "user":
			fmt.Fprintf(&b, "User: %s\n", strings.Join(parts, " "))
		case "assistant":
			fmt.Fprintf(&b, "Assistant: %s\n", strings.Join(parts, " "))
		}
	}
	return strings.TrimSpace(b.String())
}

// Store reads and writes sessions under a directory (a profile's sessions dir).
type Store struct {
	dir string
}

// NewStore builds a session store rooted at dir.
func NewStore(dir string) *Store { return &Store{dir: dir} }

// Dir returns the store's directory.
func (s *Store) Dir() string { return s.dir }

func (s *Store) path(id string) string {
	return filepath.Join(s.dir, sanitizeID(id)+".json")
}

// Load returns the session with the given id, or an empty (new) session with
// that id if none exists yet. A corrupt file is an error.
func (s *Store) Load(id string) (*Session, error) {
	raw, err := os.ReadFile(s.path(id))
	if err != nil {
		if os.IsNotExist(err) {
			return &Session{ID: id}, nil
		}
		return nil, err
	}
	var sess Session
	if err := json.Unmarshal(raw, &sess); err != nil {
		return nil, fmt.Errorf("session %s: %w", id, err)
	}
	if sess.ID == "" {
		sess.ID = id
	}
	return &sess, nil
}

// Save writes a session, creating the store dir as needed.
func (s *Store) Save(sess *Session) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(sess, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.path(sess.ID), raw, 0o600)
}

// Reset clears a session's history (the conversation starts fresh) while
// keeping the id. It is a no-op if the session doesn't exist.
func (s *Store) Reset(id string) error {
	if err := os.Remove(s.path(id)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Meta is a lightweight session listing entry. Title and Preview make a
// conversations list readable without loading each session client-side: the
// title is the opening user message (the Claude-app convention), the preview
// is the latest text either side wrote.
type Meta struct {
	ID      string
	Turns   int
	Title   string
	Preview string
	Updated time.Time
}

// List returns the stored sessions (sorted by id) with their turn counts and
// list metadata.
func (s *Store) List() ([]Meta, error) {
	matches, _ := filepath.Glob(filepath.Join(s.dir, "*.json"))
	var out []Meta
	for _, p := range matches {
		id := strings.TrimSuffix(filepath.Base(p), ".json")
		sess, err := s.Load(id)
		if err != nil {
			continue // skip unreadable/corrupt files in a listing
		}
		var updated time.Time
		if fi, err := os.Stat(p); err == nil {
			updated = fi.ModTime()
		}
		// A generated title reads better than the raw opening message; fall
		// back to the opening message until one exists.
		title := sess.Title
		if title == "" {
			title = firstUserText(sess.History)
		}
		out = append(out, Meta{
			ID:      id,
			Turns:   sess.Turns(),
			Title:   clipText(title, 60),
			Preview: clipText(lastText(sess.History), 90),
			Updated: updated,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// firstUserText is the conversation's opening user message.
func firstUserText(h []provider.Message) string {
	for _, m := range h {
		if m.Role != "user" {
			continue
		}
		for _, b := range m.Content {
			if b.Type == provider.BlockText && strings.TrimSpace(b.Text) != "" {
				return b.Text
			}
		}
	}
	return ""
}

// lastText is the newest text block either side wrote — the list preview.
func lastText(h []provider.Message) string {
	for i := len(h) - 1; i >= 0; i-- {
		if h[i].Role != "user" && h[i].Role != "assistant" {
			continue
		}
		for j := len(h[i].Content) - 1; j >= 0; j-- {
			b := h[i].Content[j]
			if b.Type == provider.BlockText && strings.TrimSpace(b.Text) != "" {
				return b.Text
			}
		}
	}
	return ""
}

// clipText flattens newlines and bounds length for list rows.
func clipText(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// Recent returns up to n sessions that have at least one user turn, most
// recently modified first — the conversations a reflection run should review.
func (s *Store) Recent(n int) ([]*Session, error) {
	matches, _ := filepath.Glob(filepath.Join(s.dir, "*.json"))
	type item struct {
		id  string
		mod int64
	}
	items := make([]item, 0, len(matches))
	for _, p := range matches {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		items = append(items, item{id: strings.TrimSuffix(filepath.Base(p), ".json"), mod: fi.ModTime().UnixNano()})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].mod > items[j].mod })

	var out []*Session
	for _, it := range items {
		if n > 0 && len(out) >= n {
			break
		}
		sess, err := s.Load(it.id)
		if err != nil || sess.Turns() == 0 {
			continue
		}
		out = append(out, sess)
	}
	return out, nil
}

// sanitizeID keeps a session id safe as a filename.
func sanitizeID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return "default"
	}
	var b strings.Builder
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "default"
	}
	return out
}
