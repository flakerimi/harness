package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/flakerimi/harness/auth"
)

// fakeChatGPTTokens stands in for a signed-in subscription.
type fakeChatGPTTokens struct {
	access, account string
	err             error
}

func (f fakeChatGPTTokens) Token(context.Context) (string, error) { return f.access, f.err }
func (f fakeChatGPTTokens) AccountID() string                     { return f.account }

// sseEvents renders payloads the way the backend frames them: an "event:" line
// naming the type, then the "data:" line.
func sseEvents(payloads ...string) string {
	var b strings.Builder
	for _, p := range payloads {
		var head struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal([]byte(p), &head)
		b.WriteString("event: " + head.Type + "\ndata: " + p + "\n\n")
	}
	return b.String()
}

const chatgptDone = `{"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}}`

// chatgptCapture serves one canned stream and keeps the request it received.
type chatgptCapture struct {
	path   string
	header http.Header
	body   map[string]any
}

func chatgptServer(t *testing.T, status int, stream string) (*ChatGPT, *chatgptCapture) {
	t.Helper()
	got := &chatgptCapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path, got.header = r.URL.Path, r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got.body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(stream))
	}))
	t.Cleanup(srv.Close)
	p := NewChatGPT(fakeChatGPTTokens{access: "tok", account: "acct-123"})
	p.BaseURL, p.HTTP = srv.URL+"/backend-api/codex", srv.Client()
	return p, got
}

// jsonValue decodes a JSON literal for comparison with a decoded request body.
func jsonValue(t *testing.T, s string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("bad test JSON: %v\n%s", err, s)
	}
	return v
}

// A conversation with a tool call and its result in history, for both request
// shapes the backend takes.
func TestChatGPTRequestShape(t *testing.T) {
	req := Request{
		System:    "be brief",
		MaxTokens: 500,
		Tools: []Tool{
			{Name: "search", Description: "find things", InputSchema: map[string]any{
				"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}, "required": []any{"q"},
			}},
			{Name: "ping", Description: "no arguments", InputSchema: map[string]any{"type": "object"}},
		},
		CapFlags: []string{CapTools},
		Messages: []Message{
			{Role: "user", Content: []Block{{Type: BlockText, Text: "find go"}}},
			{Role: "assistant", Content: []Block{
				{Type: BlockText, Text: "Looking."},
				{Type: BlockToolUse, ToolUse: &ToolUseBlock{ID: "call_1", Name: "search", Input: map[string]any{"q": "go"}}},
				{Type: BlockToolUse, ToolUse: &ToolUseBlock{ID: "call_2", Name: "ping"}},
			}},
			{Role: "tool", Content: []Block{
				{Type: BlockToolResult, ToolResult: &ToolResultBlock{ToolUseID: "call_1", Content: "golang.org"}},
				{Type: BlockToolResult, ToolResult: &ToolResultBlock{ToolUseID: "call_2", Content: "boom", IsError: true}},
			}},
			{Role: "user", Content: []Block{{Type: BlockText, Text: "thanks"}}},
		},
	}
	const tools = `[
		{"type":"function","name":"search","description":"find things","strict":false,
		 "parameters":{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}},
		{"type":"function","name":"ping","description":"no arguments","strict":false,
		 "parameters":{"type":"object","properties":{}}}]`
	const conversation = `
		{"type":"message","role":"developer","content":[{"type":"input_text","text":"be brief"}]},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"find go"}]},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Looking."}]},
		{"type":"function_call","name":"search","arguments":"{\"q\":\"go\"}","call_id":"call_1"},
		{"type":"function_call","name":"ping","arguments":"{}","call_id":"call_2"},
		{"type":"function_call_output","call_id":"call_1","output":"golang.org"},
		{"type":"function_call_output","call_id":"call_2","output":"boom"},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"thanks"}]}`

	tests := []struct {
		model     string
		lite      bool
		reasoning string
		input     string
		tools     string // top-level "tools"; "" means the key must be absent
	}{
		{
			model: "gpt-6.2-sol", lite: true,
			reasoning: `{"effort":"low","context":"all_turns"}`,
			input: `[{"type":"additional_tools","role":"developer","tools":[
				{"type":"namespace","name":"functions","description":"","tools":` + tools + `}]},` + conversation + `]`,
		},
		{
			model: "gpt-5.5", lite: false,
			reasoning: `{"effort":"medium"}`,
			input:     `[` + conversation + `]`,
			tools:     tools,
		},
		{
			// Not in the catalogue: taken to be lite, effort left to the server.
			model: "gpt-9-nova", lite: true,
			reasoning: `{"context":"all_turns"}`,
			input: `[{"type":"additional_tools","role":"developer","tools":[
				{"type":"namespace","name":"functions","description":"","tools":` + tools + `}]},` + conversation + `]`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.model, func(t *testing.T) {
			p, got := chatgptServer(t, http.StatusOK, sseEvents(chatgptDone))
			r := req
			r.Model = tc.model
			collect(t, p, r)

			if got.path != "/backend-api/codex/responses" {
				t.Errorf("path = %q", got.path)
			}
			for name, want := range map[string]string{
				"Authorization":      "Bearer tok",
				"Chatgpt-Account-Id": "acct-123",
				"Originator":         "codex_cli_rs",
				"Version":            chatgptClientVersion,
				"Accept":             "text/event-stream",
				"Content-Type":       "application/json",
			} {
				if g := got.header.Get(name); g != want {
					t.Errorf("header %s = %q, want %q", name, g, want)
				}
			}
			session := got.header.Get("Session-Id")
			if len(session) != 36 || got.header.Get("Thread-Id") != session || got.header.Get("X-Client-Request-Id") != session {
				t.Errorf("session headers = %q / %q / %q", session, got.header.Get("Thread-Id"), got.header.Get("X-Client-Request-Id"))
			}
			lite := got.header.Get("X-Openai-Internal-Codex-Responses-Lite")
			if (lite == "true") != tc.lite {
				t.Errorf("lite header = %q, want lite=%v", lite, tc.lite)
			}

			for key, want := range map[string]any{
				"model":               tc.model,
				"stream":              true,
				"store":               false,
				"tool_choice":         "auto",
				"parallel_tool_calls": !tc.lite,
				"include":             []any{},
				"reasoning":           jsonValue(t, tc.reasoning),
				"input":               jsonValue(t, tc.input),
			} {
				if !reflect.DeepEqual(got.body[key], want) {
					g, _ := json.Marshal(got.body[key])
					w, _ := json.Marshal(want)
					t.Errorf("body %s =\n  %s\nwant\n  %s", key, g, w)
				}
			}
			if tc.tools == "" {
				if _, ok := got.body["tools"]; ok {
					t.Errorf("a lite request must not carry top-level tools: %v", got.body["tools"])
				}
			} else if !reflect.DeepEqual(got.body["tools"], jsonValue(t, tc.tools)) {
				t.Errorf("body tools = %v", got.body["tools"])
			}
			// The system prompt is an input item, and the request has no
			// output-token limit to set.
			for _, absent := range []string{"instructions", "max_output_tokens", "max_tokens", "messages"} {
				if _, ok := got.body[absent]; ok {
					t.Errorf("body must not carry %q", absent)
				}
			}
			if _, mutated := req.Tools[1].InputSchema["properties"]; mutated {
				t.Error("tool's own InputSchema map was mutated")
			}
		})
	}
}

// Without the tools capability nothing is advertised, in either shape.
func TestChatGPTRequestWithoutToolsCap(t *testing.T) {
	for _, model := range []string{"gpt-6.2-sol", "gpt-5.5"} {
		p, got := chatgptServer(t, http.StatusOK, sseEvents(chatgptDone))
		collect(t, p, Request{
			Model:    model,
			Tools:    []Tool{{Name: "search"}},
			Messages: []Message{{Role: "user", Content: []Block{{Type: BlockText, Text: "hi"}}}},
		})
		want := jsonValue(t, `[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]`)
		if _, ok := got.body["tools"]; ok || !reflect.DeepEqual(got.body["input"], want) {
			t.Errorf("%s: tools=%v input=%v", model, got.body["tools"], got.body["input"])
		}
	}
}

func TestChatGPTImages(t *testing.T) {
	msgs := []Message{{Role: "user", Content: []Block{
		{Type: BlockText, Text: "what is this"},
		{Type: BlockImage, Image: &ImageBlock{MediaType: "image/png", Data: []byte("png")}},
	}}}
	tests := []struct {
		caps []string
		want string
	}{
		{[]string{CapVision}, `{"type":"input_image","image_url":"data:image/png;base64,cG5n"}`},
		{nil, `{"type":"input_text","text":"[image omitted: image/png, 3 bytes — this model has no vision capability]"}`},
	}
	for _, tc := range tests {
		got := chatgptInput(msgs, slices.Contains(tc.caps, CapVision))
		raw, _ := json.Marshal(got)
		want := jsonValue(t, `[{"type":"message","role":"user","content":[{"type":"input_text","text":"what is this"},`+tc.want+`]}]`)
		if !reflect.DeepEqual(jsonValue(t, string(raw)), want) {
			t.Errorf("caps %v: input = %s", tc.caps, raw)
		}
	}
	if !VisionCapable("chatgpt", "gpt-6.2-sol") {
		t.Error("chatgpt models read images")
	}
}

// A recorded-style stream: text in deltas, a tool call that arrives whole on
// its finished item, then usage on the terminal event.
func TestChatGPTStreamParsing(t *testing.T) {
	stream := sseEvents(
		`{"type":"response.created","response":{"id":"resp_1"}}`,
		`{"type":"response.output_item.added","item":{"type":"reasoning","id":"rs_1","summary":[]}}`,
		`{"type":"response.output_item.done","item":{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"opaque"}}`,
		`{"type":"response.output_item.added","item":{"type":"message","id":"msg_1","role":"assistant","content":[]}}`,
		`{"type":"response.content_part.added","item_id":"msg_1","part":{"type":"output_text","text":""}}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","delta":"Let me "}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","delta":"look."}`,
		`{"type":"response.output_text.done","item_id":"msg_1","text":"Let me look."}`,
		`{"type":"response.output_item.done","item":{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"Let me look."}]}}`,
		`{"type":"response.output_item.added","item":{"type":"function_call","id":"fc_1","call_id":"call_abc","name":"search","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"q\":"}`,
		`{"type":"response.function_call_arguments.done","item_id":"fc_1","arguments":"{\"q\":\"go\"}"}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","id":"fc_1","call_id":"call_abc","name":"search","namespace":"functions","arguments":"{\"q\":\"go\"}"}}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","id":"fc_2","call_id":"call_def","name":"ping","arguments":"{}"}}`,
		`{"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":120,"input_tokens_details":{"cached_tokens":100,"cache_write_tokens":7},"output_tokens":30,"output_tokens_details":{"reasoning_tokens":12},"total_tokens":150}}}`,
	)
	p, _ := chatgptServer(t, http.StatusOK, stream)
	evs := collect(t, p, Request{Model: "gpt-6.2-sol"})

	// Block stops only mark boundaries; everything else must match exactly.
	evs = slices.DeleteFunc(evs, func(e Event) bool { return e.Type == EventBlockStop })
	want := []Event{
		{Type: EventTextDelta, TextDelta: "Let me "},
		{Type: EventTextDelta, TextDelta: "look."},
		{Type: EventToolUseStart, Index: 0, ToolUseID: "call_abc", ToolName: "search"},
		{Type: EventToolUseDelta, Index: 0, InputDelta: `{"q":"go"}`},
		{Type: EventToolUseStart, Index: 1, ToolUseID: "call_def", ToolName: "ping"},
		{Type: EventToolUseDelta, Index: 1, InputDelta: `{}`},
		{Type: EventUsage, Usage: Usage{InputTokens: 120, OutputTokens: 30, CacheRead: 100, CacheWrite: 7}},
		{Type: EventStop, StopReason: StopToolUse},
	}
	if !reflect.DeepEqual(evs, want) {
		t.Fatalf("events =\n  %+v\nwant\n  %+v", evs, want)
	}
}

func TestChatGPTStreamEndings(t *testing.T) {
	msgDone := `{"type":"response.output_item.done","item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"whole answer"}]}}`
	tests := []struct {
		name     string
		status   int
		stream   string
		wantText string
		wantStop string
		wantErr  string // substring; "" means the stream succeeds
	}{
		{name: "plain answer", stream: sseEvents(`{"type":"response.output_text.delta","delta":"hi"}`, chatgptDone), wantText: "hi", wantStop: StopEndTurn},
		{name: "message without deltas", stream: sseEvents(msgDone, chatgptDone), wantText: "whole answer", wantStop: StopEndTurn},
		{name: "cut off by length", stream: sseEvents(`{"type":"response.output_text.delta","delta":"par"}`,
			`{"type":"response.incomplete","response":{"id":"r","incomplete_details":{"reason":"max_output_tokens"}}}`), wantText: "par", wantStop: StopMaxTokens},
		{name: "filtered", stream: sseEvents(`{"type":"response.incomplete","response":{"incomplete_details":{"reason":"content_filter"}}}`), wantStop: StopRefusal},
		{name: "incomplete for another reason", stream: sseEvents(`{"type":"response.incomplete","response":{"incomplete_details":{"reason":"interrupted"}}}`), wantErr: "incomplete: interrupted"},
		{name: "failed", stream: sseEvents(`{"type":"response.failed","response":{"error":{"code":"rate_limit_exceeded","message":"slow down"}}}`), wantErr: "rate_limit_exceeded: slow down"},
		{name: "error event", stream: sseEvents(`{"type":"error","error":{"type":"invalid_request_error","message":"bad model"}}`), wantErr: "bad model"},
		{name: "closed early", stream: sseEvents(`{"type":"response.output_text.delta","delta":"hi"}`), wantErr: "closed before response.completed"},
		{name: "signed out", status: http.StatusUnauthorized, stream: `{"detail":"token expired"}`, wantErr: "sign in with ChatGPT again"},
		{name: "refused request", status: http.StatusBadRequest, stream: `{"detail":"Unsupported model"}`, wantErr: "http 400: {\"detail\":\"Unsupported model\"}"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status := tc.status
			if status == 0 {
				status = http.StatusOK
			}
			p, _ := chatgptServer(t, status, tc.stream)
			var text strings.Builder
			stop := ""
			err := p.Stream(context.Background(), Request{Model: "gpt-6.2-sol"}, func(e Event) {
				switch e.Type {
				case EventTextDelta:
					text.WriteString(e.TextDelta)
				case EventStop:
					stop = e.StopReason
				}
			})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want it to mention %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if text.String() != tc.wantText || stop != tc.wantStop {
				t.Errorf("text %q stop %q, want %q / %q", text.String(), stop, tc.wantText, tc.wantStop)
			}
		})
	}
}

func TestChatGPTTokenFailureIsReported(t *testing.T) {
	p, got := chatgptServer(t, http.StatusOK, sseEvents(chatgptDone))
	p.Tokens = fakeChatGPTTokens{err: errors.New("refresh refused")}
	err := p.Stream(context.Background(), Request{Model: "gpt-6.2-sol"}, func(Event) {})
	if err == nil || !strings.Contains(err.Error(), "refresh refused") {
		t.Fatalf("err = %v", err)
	}
	if got.path != "" {
		t.Fatal("no request may be sent without a token")
	}
}

// The chatgpt slug is the subscription: it reads the profile's sign-in, never
// an OpenAI API key — and openai keeps working from its key exactly as before.
func TestBuildChatGPTFromProfileAuthFile(t *testing.T) {
	t.Setenv("HARNESS_AUTH_FILE", "")
	t.Setenv("OPENAI_API_KEY", "sk-test")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("CHATGPT_BASE_URL", "")

	missing := filepath.Join(t.TempDir(), "missing.json")
	_, err := BuildWith("chatgpt", BuildOptions{AuthFile: missing})
	if err == nil || !strings.Contains(err.Error(), "sign in with your ChatGPT subscription") {
		t.Fatalf("no sign-in: err = %v, want it to say to sign in", err)
	}
	// A configured API key does not turn it back into the openai provider.
	if _, err := BuildWith("chatgpt", BuildOptions{APIKey: "sk-test", AuthFile: missing}); err == nil {
		t.Fatal("chatgpt must not build from an API key")
	}

	f := filepath.Join(t.TempDir(), "auth.json")
	creds := &auth.Credentials{Access: "tok", Refresh: "r", AccountID: "acct-123", Expires: time.Now().Add(time.Hour).UnixMilli()}
	if err := auth.NewStore(f).Save("chatgpt", creds); err != nil {
		t.Fatal(err)
	}
	p, err := BuildWith("chatgpt", BuildOptions{AuthFile: f})
	if err != nil {
		t.Fatalf("BuildWith with profile auth file: %v", err)
	}
	c, ok := p.(*ChatGPT)
	if !ok || p.Name() != "chatgpt" || c.BaseURL != "https://chatgpt.com/backend-api/codex" {
		t.Fatalf("provider = %T %q %+v", p, p.Name(), p)
	}
	// The stored sign-in is what authenticates the request.
	if tok, err := c.Tokens.Token(context.Background()); err != nil || tok != "tok" || c.Tokens.AccountID() != "acct-123" {
		t.Fatalf("token = %q account = %q err = %v", tok, c.Tokens.AccountID(), err)
	}
	// A Claude sign-in in the same file is not a ChatGPT one.
	onlyClaude := filepath.Join(t.TempDir(), "auth.json")
	if err := auth.NewStore(onlyClaude).Save("claude", &auth.Credentials{Access: "a", Refresh: "r"}); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildWith("chatgpt", BuildOptions{AuthFile: onlyClaude}); err == nil {
		t.Fatal("claude credentials must not sign chatgpt in")
	}

	o, err := BuildWith("openai", BuildOptions{})
	if err != nil {
		t.Fatalf("openai from OPENAI_API_KEY: %v", err)
	}
	if oa, ok := o.(*OpenAI); !ok || o.Name() != "openai" || oa.APIKey != "sk-test" || oa.BaseURL != "https://api.openai.com/v1" {
		t.Fatalf("openai provider = %T %+v", o, o)
	}
}

func TestChatGPTModelsAndDefaults(t *testing.T) {
	if !slices.Contains(Slugs(), "chatgpt") || !slices.Contains(Slugs(), "openai") {
		t.Fatalf("slugs = %v", Slugs())
	}
	if got := DefaultModel("chatgpt"); got != "gpt-6.2-sol" {
		t.Errorf("chatgpt default = %q", got)
	}
	if got := DefaultModel("openai"); got != "gpt-4o" {
		t.Errorf("openai default = %q, must be unchanged", got)
	}
	models := Models("chatgpt")
	if len(models) != len(chatgptModels) || models[0].ID != DefaultModel("chatgpt") {
		t.Fatalf("models = %+v", models)
	}
	for _, m := range models {
		if m.Label == "" || !strings.HasPrefix(m.ID, "gpt-") {
			t.Errorf("model = %+v", m)
		}
	}
	if Models("openai") != nil {
		t.Error("openai's model list must be unchanged")
	}
}
