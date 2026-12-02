package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/flakerimi/harness/provider"
	"github.com/flakerimi/harness/tool"
)

// summarizerProvider emits a fixed summary as text — stands in for a fast-tier
// model so compaction is testable without a real backend.
type summarizerProvider struct{ calls int }

func (s *summarizerProvider) Name() string { return "sum" }

func (s *summarizerProvider) Stream(_ context.Context, _ provider.Request, emit func(provider.Event)) error {
	s.calls++
	emit(provider.Event{Type: provider.EventTextDelta, TextDelta: "- earlier context summarized"})
	emit(provider.Event{Type: provider.EventStop, StopReason: provider.StopEndTurn})
	return nil
}

func uMsg(text string) provider.Message {
	return provider.Message{Role: "user", Content: []provider.Block{{Type: provider.BlockText, Text: text}}}
}
func aMsg(text string) provider.Message {
	return provider.Message{Role: "assistant", Content: []provider.Block{{Type: provider.BlockText, Text: text}}}
}

func TestSplitForCompaction(t *testing.T) {
	h := []provider.Message{
		uMsg("u1"), aMsg("a1"),
		uMsg("u2"), aMsg("a2"),
		uMsg("u3"), aMsg("a3"),
	}
	prefix, tail := splitForCompaction(h, 2) // keep last 2 user-turns
	if len(prefix) != 2 || len(tail) != 4 {
		t.Fatalf("split sizes = %d/%d, want 2/4", len(prefix), len(tail))
	}
	if tail[0].Role != "user" || tail[0].Content[0].Text != "u2" {
		t.Errorf("tail should start at u2, got %+v", tail[0])
	}

	// Keeping more turns than exist → nothing to summarize.
	pre, tl := splitForCompaction(h, 9)
	if pre != nil || len(tl) != len(h) {
		t.Errorf("keep>turns should not split: %d/%d", len(pre), len(tl))
	}
}

func TestSplitTailNeverOrphansToolResult(t *testing.T) {
	h := []provider.Message{
		uMsg("u1"),
		{Role: "assistant", Content: []provider.Block{{Type: provider.BlockToolUse, ToolUse: &provider.ToolUseBlock{ID: "t", Name: "x"}}}},
		{Role: "tool", Content: []provider.Block{{Type: provider.BlockToolResult, ToolResult: &provider.ToolResultBlock{ToolUseID: "t", Content: "r"}}}},
		aMsg("a1"),
		uMsg("u2"), aMsg("a2"),
	}
	_, tail := splitForCompaction(h, 1)
	if tail[0].Role != "user" {
		t.Fatalf("tail must start on a user turn, got role %q", tail[0].Role)
	}
}

func TestCapToolResult(t *testing.T) {
	if got := capToolResult("small"); got != "small" {
		t.Errorf("small result should pass through, got %q", got)
	}
	big := strings.Repeat("x", maxToolResultBytes+5000)
	got := capToolResult(big)
	if len(got) >= len(big) {
		t.Errorf("oversized result should shrink: %d >= %d", len(got), len(big))
	}
	if !strings.Contains(got, "truncated") {
		t.Error("truncated result should carry a marker")
	}
}

func TestEstimateTokens(t *testing.T) {
	msgs := []provider.Message{uMsg(strings.Repeat("x", 300))}
	if got := estimateTokens(msgs); got != 300/charsPerToken {
		t.Errorf("estimateTokens = %d, want %d", got, 300/charsPerToken)
	}
	img := provider.Message{Role: "user", Content: []provider.Block{{Type: provider.BlockImage, Image: &provider.ImageBlock{}}}}
	if got := estimateTokens([]provider.Message{img}); got != imageTokens {
		t.Errorf("an image should cost %d, got %d", imageTokens, got)
	}
}

func TestAssembleCompacts(t *testing.T) {
	sp := &summarizerProvider{}
	ag := New(sp, tool.NewRegistry(), Options{CompactTokens: 50, KeepTurns: 2})

	// Build a history well over the 50-token (≈200 char) budget.
	var h []provider.Message
	for range 6 {
		h = append(h, uMsg(strings.Repeat("a", 200)), aMsg(strings.Repeat("b", 200)))
	}

	out := ag.assemble(context.Background(), h)
	if sp.calls != 1 {
		t.Fatalf("expected exactly 1 summarize call, got %d", sp.calls)
	}
	if out[0].Role != "user" || !strings.Contains(out[0].Content[0].Text, "summarized") {
		t.Errorf("first message should be the summary: %+v", out[0])
	}
	if out[1].Role != "assistant" {
		t.Errorf("second message should be the ack, got role %q", out[1].Role)
	}
	if out[2].Role != "user" {
		t.Errorf("kept tail should start on a user turn, got role %q", out[2].Role)
	}
	// The compacted prompt must be smaller than the raw history.
	if estimateTokens(out) >= estimateTokens(h) {
		t.Errorf("compaction did not shrink the prompt: %d >= %d", estimateTokens(out), estimateTokens(h))
	}

	// A second assemble over the same prefix reuses the cached summary.
	_ = ag.assemble(context.Background(), h)
	if sp.calls != 1 {
		t.Errorf("summary should be cached, got %d calls", sp.calls)
	}
}

func TestAssembleUnderBudgetIsNoop(t *testing.T) {
	sp := &summarizerProvider{}
	ag := New(sp, tool.NewRegistry(), Options{CompactTokens: 10000})
	h := []provider.Message{uMsg("short"), aMsg("reply")}
	out := ag.assemble(context.Background(), h)
	if len(out) != 2 || sp.calls != 0 {
		t.Errorf("under-budget history should pass through untouched: len=%d calls=%d", len(out), sp.calls)
	}
}

func TestAssembleDisabledByDefault(t *testing.T) {
	sp := &summarizerProvider{}
	ag := New(sp, tool.NewRegistry(), Options{}) // CompactTokens 0 → off
	var h []provider.Message
	for range 50 {
		h = append(h, uMsg(strings.Repeat("a", 200)))
	}
	out := ag.assemble(context.Background(), h)
	if len(out) != len(h) || sp.calls != 0 {
		t.Errorf("compaction must be off when CompactTokens=0: len=%d calls=%d", len(out), sp.calls)
	}
}

// scriptProvider records every request and answers from fn, so a test can play
// a summarizer that fails, or a model that rejects an oversized prompt.
type scriptProvider struct {
	reqs []provider.Request
	fn   func(provider.Request) (string, error)
}

func (s *scriptProvider) Name() string { return "script" }

func (s *scriptProvider) Stream(_ context.Context, req provider.Request, emit func(provider.Event)) error {
	s.reqs = append(s.reqs, req)
	text, err := s.fn(req)
	if err != nil {
		return err
	}
	emit(provider.Event{Type: provider.EventTextDelta, TextDelta: text})
	emit(provider.Event{Type: provider.EventStop, StopReason: provider.StopEndTurn})
	return nil
}

func reqText(r provider.Request) string { return r.Messages[0].Content[0].Text }

func toolTurn(id, result string) []provider.Message {
	return []provider.Message{
		{Role: "assistant", Content: []provider.Block{{Type: provider.BlockToolUse, ToolUse: &provider.ToolUseBlock{ID: id, Name: "read_file"}}}},
		{Role: "tool", Content: []provider.Block{{Type: provider.BlockToolResult, ToolResult: &provider.ToolResultBlock{ToolUseID: id, Content: result}}}},
	}
}

// longHistory builds turns user/assistant pairs of the given text size.
func longHistory(turns, size int) []provider.Message {
	var h []provider.Message
	for i := range turns {
		h = append(h, uMsg(strings.Repeat("u", size)+" "+string(rune('a'+i%26))), aMsg(strings.Repeat("b", size)))
	}
	return h
}

// A prefix far larger than one summarizer request is folded chunk by chunk:
// no single request outgrows the bound, however long the conversation is.
func TestFoldBoundsEverySummarizerRequest(t *testing.T) {
	sp := &scriptProvider{fn: func(provider.Request) (string, error) { return "- brief", nil }}
	ag := New(sp, tool.NewRegistry(), Options{CompactTokens: 20000, KeepTurns: 2})
	h := longHistory(200, 3000) // ≈1.2M chars — ten summarizer windows

	out := ag.assemble(context.Background(), h)
	if len(sp.reqs) < 2 {
		t.Fatalf("a long prefix should take several summarizer calls, got %d", len(sp.reqs))
	}
	for i, r := range sp.reqs {
		if n := len(reqText(r)); n > summaryChunkChars+1000 {
			t.Errorf("summarizer request %d is %d chars, over the %d bound", i, n, summaryChunkChars)
		}
	}
	if !strings.Contains(reqText(sp.reqs[1]), "Brief so far:\n- brief") {
		t.Error("later chunks should extend the brief written so far")
	}
	if got := estimateTokens(out); got > 20000 {
		t.Errorf("assembled prompt is %d tokens, over the 20000 budget", got)
	}
}

// With the summarizer down, the prompt still fits: the old behaviour — send the
// whole history — is the request the provider is certain to reject.
func TestSummaryFailureStillFitsBudget(t *testing.T) {
	sp := &scriptProvider{fn: func(provider.Request) (string, error) { return "", context.DeadlineExceeded }}
	ag := New(sp, tool.NewRegistry(), Options{CompactTokens: 2000, KeepTurns: 2})
	h := longHistory(40, 600)

	out := ag.assemble(context.Background(), h)
	if got := estimateTokens(out); got > 2000 {
		t.Fatalf("prompt is %d tokens with the summarizer down, over the 2000 budget", got)
	}
	if !strings.Contains(out[0].Content[0].Text, omittedNote) {
		t.Errorf("the model should be told part of the conversation is missing: %q", out[0].Content[0].Text)
	}
	if out[2].Role != "user" {
		t.Errorf("kept tail should start on a user turn, got %q", out[2].Role)
	}
	if c := ag.Compaction(); c.Covered != 0 {
		t.Errorf("a failed summary must not be recorded as covering anything: %+v", c)
	}
}

// The summary survives the agent: a fresh agent seeded with it sends the brief
// plus the uncovered tail without asking the summarizer again, and later folds
// only what was added since.
func TestSeededCompactionIsReusedAndExtended(t *testing.T) {
	sp := &scriptProvider{fn: func(provider.Request) (string, error) { return "- brief", nil }}
	opts := Options{CompactTokens: 2000, KeepTurns: 2}
	h := longHistory(40, 600)

	first := New(sp, tool.NewRegistry(), opts)
	first.assemble(context.Background(), h)
	saved := first.Compaction()
	if saved.Covered == 0 || saved.Summary == "" {
		t.Fatalf("compaction state was not recorded: %+v", saved)
	}
	calls := len(sp.reqs)

	h = append(h, uMsg("next question"))
	second := New(sp, tool.NewRegistry(), opts)
	second.SeedCompaction(saved)
	out := second.assemble(context.Background(), h)
	if len(sp.reqs) != calls {
		t.Errorf("a seeded summary under budget should cost no summarizer call, got %d more", len(sp.reqs)-calls)
	}
	if !strings.Contains(out[0].Content[0].Text, "- brief") || len(out) != 2+len(h)-saved.Covered {
		t.Errorf("expected the brief plus the %d uncovered messages, got %d messages", len(h)-saved.Covered, len(out))
	}

	// Grow past the budget again: only the new turns go to the summarizer.
	h = append(h, aMsg("answer"))
	h = append(h, longHistory(6, 600)...)
	second.assemble(context.Background(), h)
	if len(sp.reqs) == calls {
		t.Fatal("growing past the budget should extend the brief")
	}
	last := reqText(sp.reqs[len(sp.reqs)-1])
	if !strings.HasPrefix(last, "Brief so far:") || len(last) > 8*1300+200 {
		t.Errorf("the extension should carry the brief and only the new turns, got %d chars", len(last))
	}
	if second.Compaction().Covered <= saved.Covered {
		t.Error("the extended summary should cover more of the history")
	}
}

// A summary taken over a different history — the conversation was reset or
// edited underneath — is dropped, not applied.
func TestStaleCompactionIsDropped(t *testing.T) {
	sp := &scriptProvider{fn: func(provider.Request) (string, error) { return "- brief", nil }}
	ag := New(sp, tool.NewRegistry(), Options{CompactTokens: 100000})
	h := longHistory(6, 50)
	ag.SeedCompaction(Compaction{Summary: "- about something else", Covered: 4, Anchor: 12345})

	out := ag.assemble(context.Background(), h)
	if len(out) != len(h) {
		t.Errorf("a stale summary must not replace history: got %d messages, want %d", len(out), len(h))
	}
	if c := ag.Compaction(); c.Summary != "" {
		t.Errorf("stale state should be cleared so it is not persisted again: %+v", c)
	}
}

// One agentic turn too large for the budget has no turn boundary to cut at:
// old tool output is cleared instead, the newest results kept, history intact.
func TestSingleOversizedTurnClearsOldToolOutput(t *testing.T) {
	sp := &scriptProvider{fn: func(provider.Request) (string, error) { return "- brief", nil }}
	ag := New(sp, tool.NewRegistry(), Options{CompactTokens: 3000})
	h := []provider.Message{uMsg("read everything")}
	for i := range 8 {
		h = append(h, toolTurn("call_"+string(rune('a'+i)), strings.Repeat("x", 3000))...)
	}

	out := ag.assemble(context.Background(), h)
	if got := estimateTokens(out); got > 3000 {
		t.Fatalf("prompt is %d tokens, over the 3000 budget", got)
	}
	if got := out[len(out)-1].Content[0].ToolResult.Content; len(got) != 3000 {
		t.Error("the newest tool result must stay intact")
	}
	if got := out[2].Content[0].ToolResult.Content; got != clearedToolResult {
		t.Errorf("the oldest tool result should be cleared, got %d chars", len(got))
	}
	if len(out) != len(h) || out[2].Content[0].ToolResult.ToolUseID != "call_a" {
		t.Error("clearing must keep every message and its tool-call pairing")
	}
	if len(h[2].Content[0].ToolResult.Content) != 3000 {
		t.Error("the retained history must not be modified")
	}
}

// When the provider answers that the prompt did not fit, the turn is retried
// with a harder compaction instead of failing the conversation for good.
func TestContextOverflowRetriesWithSmallerBudget(t *testing.T) {
	const window = 1500 // the model's real limit, well under the configured budget
	sp := &scriptProvider{}
	sp.fn = func(r provider.Request) (string, error) {
		if strings.HasPrefix(r.System, "You maintain the running brief") {
			return "- brief", nil
		}
		if estimateTokens(r.Messages) > window {
			return "", errors.New(`anthropic: http 400: {"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 634874 tokens > 200000 maximum"}}`)
		}
		return "hello", nil
	}
	ag := New(sp, tool.NewRegistry(), Options{CompactTokens: 4000, KeepTurns: 2})
	h := longHistory(12, 400) // ≈3200 tokens: under the budget, over the window

	out, err := ag.Continue(context.Background(), h, "hi", &Collector{})
	if err != nil {
		t.Fatalf("an overflow should be recovered from, got: %v", err)
	}
	if got := out[len(out)-1].Content[0].Text; got != "hello" {
		t.Errorf("expected the retried answer, got %q", got)
	}
	if len(out) != len(h)+2 {
		t.Errorf("the stored history must stay complete: %d messages, want %d", len(out), len(h)+2)
	}
}

// After a pause the next message starts fresh: the earlier turns reach the
// model as a brief, and it stays that way for every model call of the turn.
func TestExpireContextStartsFresh(t *testing.T) {
	sp := &scriptProvider{fn: func(provider.Request) (string, error) { return "- brief of before", nil }}
	ag := New(sp, tool.NewRegistry(), Options{}) // no token budget: expiry stands alone
	h := append(longHistory(5, 100), uMsg("whats my day"))

	ag.ExpireContext()
	out := ag.assemble(context.Background(), h)
	if len(out) != 3 || !strings.Contains(out[0].Content[0].Text, "- brief of before") || out[2].Content[0].Text != "whats my day" {
		t.Fatalf("expected brief, ack and the new message only, got %d messages", len(out))
	}
	if c := ag.Compaction(); c.Covered != len(h)-1 {
		t.Errorf("the brief should cover everything before the new message: %+v", c)
	}

	// Later model calls of the same turn extend the fresh start, not undo it.
	h = append(h, toolTurn("call_a", "result")...)
	calls := len(sp.reqs)
	out = ag.assemble(context.Background(), h)
	if len(out) != 5 || len(sp.reqs) != calls {
		t.Errorf("the turn should continue from the fresh start without re-summarizing: %d messages, %d extra calls", len(out), len(sp.reqs)-calls)
	}
}

// With the summarizer down an expired conversation still starts fresh, and the
// fold is tried again rather than recorded as done.
func TestExpireContextSummarizerDown(t *testing.T) {
	sp := &scriptProvider{fn: func(provider.Request) (string, error) { return "", context.DeadlineExceeded }}
	ag := New(sp, tool.NewRegistry(), Options{})
	h := append(longHistory(5, 100), uMsg("whats my day"))

	ag.ExpireContext()
	out := ag.assemble(context.Background(), h)
	if len(out) != 3 || !strings.Contains(out[0].Content[0].Text, omittedNote) {
		t.Fatalf("expected a note plus the new message, got %d messages", len(out))
	}
	if c := ag.Compaction(); c.Covered != 0 {
		t.Errorf("nothing was summarized, so nothing may be recorded: %+v", c)
	}
}
