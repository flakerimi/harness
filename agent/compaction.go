package agent

import (
	"context"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"

	"github.com/flakerimi/harness/provider"
	"github.com/flakerimi/harness/router"
)

const (
	defaultKeepTurns = 4
	// charsPerToken is a deliberately conservative token estimate. Tool output
	// (JSON, HTML) and non-English text run well under four characters a token,
	// and an underestimate is what lets a prompt overflow the window.
	charsPerToken = 3
	// imageTokens is the flat estimate charged for one image block.
	imageTokens = 1600

	// summaryChunkChars bounds one summarizer request. A long prefix is folded
	// into the brief chunk by chunk, so the summarizer's own prompt can never
	// outgrow the fast model's window however long the conversation is.
	summaryChunkChars = 120_000
	summaryMaxTokens  = 2048
	// Caps applied when flattening messages for the summarizer.
	renderTextCap       = 4000
	renderToolResultCap = 500

	// maxShrink bounds how often a context-overflow answer may halve the budget.
	maxShrink = 2
	// protectedToolMessages is how many of the newest tool-result messages
	// clearToolResults never touches: the model is still working from them.
	protectedToolMessages = 2

	clearedToolResult = "[tool output cleared to save context]"
	omittedNote       = "[Part of the earlier conversation could not be summarized and is omitted here.]"
)

// Compaction is the summarized head of a conversation: Summary stands in for
// the first Covered messages. Anchor fingerprints the last covered message, so
// a history that was reset or edited underneath is detected and the summary
// dropped instead of being applied to a conversation it never described.
//
// A surface that persists conversations stores this beside the history and
// seeds the next agent with it (SeedCompaction / Compaction) — otherwise every
// request would re-summarize the whole conversation from the top.
type Compaction struct {
	Summary string
	Covered int
	Anchor  uint64
}

// covers reports whether c is a usable summary of the head of msgs: it must end
// where a user turn begins, and the message before that must be the one it was
// taken over.
func (c Compaction) covers(msgs []provider.Message) bool {
	if c.Summary == "" || c.Covered <= 0 || c.Covered >= len(msgs) {
		return false
	}
	return msgs[c.Covered].Role == "user" && anchorOf(msgs[c.Covered-1]) == c.Anchor
}

// SeedCompaction hands the agent a summary persisted from an earlier request.
func (a *Agent) SeedCompaction(c Compaction) { a.comp = c }

// Compaction returns the current summary state, for the surface to persist.
func (a *Agent) Compaction() Compaction { return a.comp }

// budget is the compaction threshold in estimated tokens, halved once for each
// time the provider answered that the prompt was too long.
func (a *Agent) budget() int { return a.opts.CompactTokens >> a.shrink }

// ExpireContext marks the conversation as picked up again after a pause: the
// turns before the incoming message are folded into the brief, so the new
// request starts fresh instead of replaying a finished exchange in full. An
// assistant's conversation is mostly a run of unrelated requests; what carries
// over is the brief and the identity's memory, not the transcript.
func (a *Agent) ExpireContext() { a.expire = true }

// assemble produces the messages to send this turn: the context strategy's
// selection with the summarized head replaced by its brief, compacted further
// when that still exceeds the token budget. It never mutates the retained
// history, and once compaction is on it never returns a prompt it estimates to
// be over budget when a smaller one can be built.
func (a *Agent) assemble(ctx context.Context, history []provider.Message) []provider.Message {
	msgs := a.strategy().Assemble(history)
	c := a.comp
	if !c.covers(msgs) {
		c = Compaction{}
		a.comp = c // a summary of some other history must not be persisted again
	}
	if a.expire {
		// Everything before the incoming user message belongs to an earlier
		// sitting. The flag stays up until the fold succeeds, so every model
		// call of this turn sees the same fresh start.
		ok := true
		if cut := turnStart(msgs, 1); cut > c.Covered {
			c, ok = a.advance(ctx, c, msgs, cut)
		}
		a.expire = !ok
	}
	view := withSummary(c.Summary, msgs[c.Covered:])
	budget := a.budget()
	if budget <= 0 || estimateTokens(view) <= budget {
		return view
	}

	// Over budget: move the cut forward to a later turn boundary, keeping fewer
	// recent turns verbatim when the usual number is itself too large.
	keep := a.opts.KeepTurns
	if keep <= 0 {
		keep = defaultKeepTurns
	}
	cut := c.Covered
	for k := keep; k >= 1; k-- {
		if i := turnStart(msgs, k); i > cut {
			cut = i
		}
		if cut > c.Covered && estimateTokens(msgs[cut:]) <= budget*3/4 {
			break
		}
	}
	if cut > c.Covered {
		c, _ = a.advance(ctx, c, msgs, cut)
		view = withSummary(c.Summary, msgs[c.Covered:])
	}
	if estimateTokens(view) > budget {
		view = clearToolResults(view, budget)
	}
	return view
}

// advance folds msgs[c.Covered:cut] into the brief and records the result. When
// the summarizer is unavailable it reports false and returns a stand-in for
// this request only: sending the full history is a certain rejection, so the
// prompt carries what fits and says what is missing. The stored history is
// intact and the next request tries again.
func (a *Agent) advance(ctx context.Context, c Compaction, msgs []provider.Message, cut int) (Compaction, bool) {
	if s, ok := a.fold(ctx, c.Summary, msgs[c.Covered:cut]); ok {
		a.comp = Compaction{Summary: s, Covered: cut, Anchor: anchorOf(msgs[cut-1])}
		return a.comp, true
	}
	note := omittedNote
	if c.Summary != "" {
		note = c.Summary + "\n\n" + omittedNote
	}
	return Compaction{Summary: note, Covered: cut}, false
}

// withSummary prepends the brief to the kept tail as a clean user→assistant
// pair, so role alternation holds and the tail (which starts on a user turn)
// follows naturally.
func withSummary(summary string, tail []provider.Message) []provider.Message {
	if summary == "" {
		return tail
	}
	out := make([]provider.Message, 0, len(tail)+2)
	out = append(out,
		provider.Message{Role: "user", Content: []provider.Block{{
			Type: provider.BlockText,
			Text: "Summary of our earlier conversation (for context):\n" + summary,
		}}},
		provider.Message{Role: "assistant", Content: []provider.Block{{
			Type: provider.BlockText,
			Text: "Got it — I'll keep that context in mind.",
		}}},
	)
	return append(out, tail...)
}

// fold merges msgs into the running brief, one bounded chunk at a time. It
// reports false when any chunk fails, leaving the previous brief in force.
func (a *Agent) fold(ctx context.Context, prev string, msgs []provider.Message) (string, bool) {
	summary := prev
	for _, chunk := range chunkLines(renderForSummary(msgs), summaryChunkChars) {
		in := "Conversation:\n" + chunk
		if summary != "" {
			in = "Brief so far:\n" + summary + "\n\nThe conversation continued:\n" + chunk
		}
		s := a.summarize(ctx, in)
		if s == "" {
			return "", false
		}
		summary = s
	}
	return summary, summary != ""
}

// summarize asks the fast-tier model for the brief. On any error it returns "".
func (a *Agent) summarize(ctx context.Context, text string) string {
	var sb strings.Builder
	err := a.prov.Stream(ctx, provider.Request{
		Model:     a.modelFor(router.TierFast),
		MaxTokens: summaryMaxTokens,
		System:    "You maintain the running brief of a long conversation between a user and their assistant. You are given either a conversation excerpt, or the brief so far followed by how the conversation continued. Write the updated brief: every fact, decision, name, number, preference and open thread needed to carry on, with later information replacing what it supersedes. Tight bullet points, under about 1200 words; when it would grow past that, merge and drop the least important detail. No preamble, no commentary.",
		Messages:  []provider.Message{{Role: "user", Content: []provider.Block{{Type: provider.BlockText, Text: text}}}},
	}, func(ev provider.Event) {
		if ev.Type == provider.EventTextDelta {
			sb.WriteString(ev.TextDelta)
		}
	})
	if err != nil {
		return ""
	}
	return strings.TrimSpace(sb.String())
}

// turnStart returns the index of the keepTurns-th user message from the end —
// where a tail keeping that many turns begins — or -1 when the history holds
// fewer. A tail cut there always starts on a turn boundary, never on an orphan
// tool_result whose matching tool_use was summarized away.
func turnStart(msgs []provider.Message, keepTurns int) int {
	seen := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			seen++
			if seen == keepTurns {
				return i
			}
		}
	}
	return -1
}

// splitForCompaction divides history into a prefix to summarize and a tail of
// keepTurns turns to keep verbatim.
func splitForCompaction(history []provider.Message, keepTurns int) (prefix, tail []provider.Message) {
	if keepTurns < 1 {
		keepTurns = 1
	}
	cut := turnStart(history, keepTurns)
	if cut <= 0 {
		return nil, history // everything is within the kept turns
	}
	return history[:cut], history[cut:]
}

// clearToolResults replaces tool output with a short marker, oldest first,
// until msgs fits the budget. It is the last resort for a kept tail that is too
// large on its own — one long agentic turn — where there is no turn boundary
// left to cut at. The newest results stay, and msgs itself is not modified.
func clearToolResults(msgs []provider.Message, budget int) []provider.Message {
	last := len(msgs)
	for i, seen := len(msgs)-1, 0; i >= 0 && seen < protectedToolMessages; i-- {
		if msgs[i].Role == "tool" {
			seen++
			last = i
		}
	}
	out := slices.Clone(msgs)
	over := estimateTokens(out) - budget
	for i := 0; i < last && over > 0; i++ {
		if out[i].Role != "tool" {
			continue
		}
		blocks := slices.Clone(out[i].Content)
		for j, b := range blocks {
			if b.ToolResult == nil || len(b.ToolResult.Content) <= len(clearedToolResult) {
				continue
			}
			tr := *b.ToolResult
			over -= (len(tr.Content) - len(clearedToolResult)) / charsPerToken
			tr.Content = clearedToolResult
			blocks[j].ToolResult = &tr
		}
		out[i].Content = blocks
	}
	return out
}

// renderForSummary flattens messages into plain text for the summarizer, one
// line group per block, with long text and tool output clipped.
func renderForSummary(msgs []provider.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		for _, blk := range m.Content {
			switch {
			case blk.Image != nil:
				fmt.Fprintf(&b, "%s: [sent an image]\n", m.Role)
			case blk.Text != "":
				fmt.Fprintf(&b, "%s: %s\n", m.Role, truncate(blk.Text, renderTextCap))
			case blk.ToolUse != nil:
				fmt.Fprintf(&b, "%s called %s(%s)\n", m.Role, blk.ToolUse.Name, truncate(fmt.Sprint(blk.ToolUse.Input), renderToolResultCap))
			case blk.ToolResult != nil:
				fmt.Fprintf(&b, "tool result: %s\n", truncate(blk.ToolResult.Content, renderToolResultCap))
			}
		}
	}
	return b.String()
}

// chunkLines splits text into pieces of at most max bytes, breaking at line
// ends where it can.
func chunkLines(text string, max int) []string {
	var out []string
	for len(text) > max {
		cut := strings.LastIndexByte(text[:max], '\n') + 1
		if cut <= 0 {
			cut = max
		}
		out = append(out, text[:cut])
		text = text[cut:]
	}
	if strings.TrimSpace(text) != "" {
		out = append(out, text)
	}
	return out
}

// anchorOf fingerprints one message for Compaction.Anchor.
func anchorOf(m provider.Message) uint64 {
	h := fnv.New64a()
	h.Write([]byte(m.Role))
	for _, b := range m.Content {
		h.Write([]byte{0})
		h.Write([]byte(b.Type))
		h.Write([]byte(b.Text))
		if b.ToolUse != nil {
			h.Write([]byte(b.ToolUse.ID))
			h.Write([]byte(b.ToolUse.Name))
		}
		if b.ToolResult != nil {
			h.Write([]byte(b.ToolResult.ToolUseID))
			h.Write([]byte(b.ToolResult.Content))
		}
	}
	return h.Sum64()
}

// estimateTokens approximates the token footprint of messages.
func estimateTokens(msgs []provider.Message) int {
	chars, images := 0, 0
	for _, m := range msgs {
		for _, b := range m.Content {
			chars += len(b.Text)
			if b.Image != nil {
				images++
			}
			if b.ToolUse != nil {
				chars += len(b.ToolUse.Name)
				for k, v := range b.ToolUse.Input {
					chars += len(k) + len(fmt.Sprint(v))
				}
			}
			if b.ToolResult != nil {
				chars += len(b.ToolResult.Content)
			}
		}
	}
	return chars/charsPerToken + images*imageTokens
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// maxToolResultBytes caps a single tool result fed back to the model, so a huge
// file read or web fetch can't blow the context window in one shot.
const maxToolResultBytes = 100_000

// capToolResult truncates an oversized tool result, keeping the head and noting
// how much was dropped so the model can refine the request.
func capToolResult(s string) string {
	if len(s) <= maxToolResultBytes {
		return s
	}
	return s[:maxToolResultBytes] + fmt.Sprintf("\n\n[... truncated %d bytes — narrow the query or read a smaller range]", len(s)-maxToolResultBytes)
}
