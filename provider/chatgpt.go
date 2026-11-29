package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"

	"github.com/flakerimi/harness/auth"
)

// The ChatGPT adapter talks to the backend a ChatGPT subscription is served
// from, the way the open-source Codex CLI does: the Responses API under
// chatgpt.com, authenticated with the subscription's OAuth token. It is a
// different service from the API-key "openai" provider (Chat Completions on
// api.openai.com) and shares nothing with it but the vendor.
//
// Every constant and wire shape below is read from the Codex CLI's source
// (github.com/openai/codex at 4999d81, 2026-11-29) and names the file it came
// from. Where that source does not settle a point the comment says UNVERIFIED:
// only a request with a real subscription can confirm it.
const (
	// codex-rs/model-provider-info/src/lib.rs: CHATGPT_CODEX_BASE_URL, with
	// "/responses" appended by codex-rs/codex-api/src/endpoint/responses.rs.
	chatgptBaseURL = "https://chatgpt.com/backend-api/codex"

	// codex-rs/http-client/src/openai_headers.rs: CHATGPT_ACCOUNT_ID_HEADER.
	chatgptAccountHeader = "chatgpt-account-id"

	// codex-rs/core/src/client.rs: X_OPENAI_INTERNAL_CODEX_RESPONSES_LITE_HEADER,
	// sent as "true" for models whose catalogue entry says use_responses_lite.
	chatgptLiteHeader = "x-openai-internal-codex-responses-lite"

	// The CLI sends its own release as a "version" header
	// (model-provider-info/src/lib.rs: http_headers). This is the release
	// current when the source was read (rust-v0.172.0); the newest models ask
	// for at least 0.166.0 (models.json: minimal_client_version). UNVERIFIED
	// whether the backend enforces that on this endpoint.
	chatgptClientVersion = "0.172.0"

	// codex-rs/protocol/src/tool_name.rs: DEFAULT_FUNCTION_NAMESPACE — the
	// namespace plain function tools are declared under for a lite model.
	chatgptFunctionNamespace = "functions"
)

// chatgptModel is one entry of the Codex model catalogue
// (codex-rs/models-manager/models.json), reduced to what shapes a request.
type chatgptModel struct {
	label, id string
	lite      bool   // use_responses_lite: tools travel as an input item
	effort    string // default_reasoning_level
}

// chatgptModels are the catalogue's listed models a ChatGPT plan can pick, in
// its priority order, without the ones it marks superseded — except gpt-5.5,
// kept because it is the one model still on the standard (non-lite) request.
var chatgptModels = []chatgptModel{
	{"6.2-sol", "gpt-6.2-sol", true, "low"},
	{"6.2-astra", "gpt-6.2-astra", true, "low"},
	{"6.1-terra", "gpt-6.1-terra", true, "low"},
	{"6-luna", "gpt-6-luna", true, "medium"},
	{"5.5 (legacy)", "gpt-5.5", false, "medium"},
}

// chatgptModelFor looks a model up in the catalogue. One it does not list is
// taken to be lite with the server's own reasoning default: every model the
// catalogue has gained since gpt-5.5 is.
func chatgptModelFor(id string) chatgptModel {
	for _, m := range chatgptModels {
		if m.id == id {
			return m
		}
	}
	return chatgptModel{id: id, lite: true}
}

// ChatGPTTokens yields the subscription's access token and the account it
// belongs to. *auth.ChatGPTTokenSource satisfies it.
type ChatGPTTokens interface {
	TokenSource
	AccountID() string
}

// ChatGPT adapts the ChatGPT backend's Responses API to the neutral Provider
// interface.
type ChatGPT struct {
	BaseURL string // default https://chatgpt.com/backend-api/codex
	HTTP    *http.Client
	Tokens  ChatGPTTokens

	// session stands in for the CLI's session and thread ids, which it sends
	// as headers on every request (codex-api/src/requests/headers.rs).
	session string
}

// NewChatGPT builds a ChatGPT provider over a signed-in subscription.
func NewChatGPT(tokens ChatGPTTokens) *ChatGPT {
	return &ChatGPT{BaseURL: chatgptBaseURL, HTTP: http.DefaultClient, Tokens: tokens, session: newUUID()}
}

func (c *ChatGPT) Name() string { return "chatgpt" }

func (c *ChatGPT) Stream(ctx context.Context, req Request, emit func(Event)) error {
	if c.Tokens == nil {
		return errors.New("chatgpt: not signed in")
	}
	model := chatgptModelFor(req.Model)
	body, err := json.Marshal(c.buildBody(req, model))
	if err != nil {
		return fmt.Errorf("chatgpt: marshal body: %w", err)
	}

	url := strings.TrimRight(c.BaseURL, "/") + "/responses"
	newReq := func() (*http.Request, error) {
		access, err := c.Tokens.Token(ctx)
		if err != nil {
			return nil, fmt.Errorf("chatgpt: sign-in token: %w", err)
		}
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "text/event-stream")
		// codex-rs/model-provider/src/bearer_auth_provider.rs.
		r.Header.Set("Authorization", "Bearer "+access)
		if id := c.Tokens.AccountID(); id != "" {
			r.Header.Set(chatgptAccountHeader, id)
		}
		// codex-rs/login/src/auth/default_client.rs (originator) and
		// codex-api/src/endpoint/responses.rs (the three ids).
		r.Header.Set("originator", auth.ChatGPTOriginator)
		r.Header.Set("version", chatgptClientVersion)
		r.Header.Set("User-Agent", "harness/0.1")
		if c.session != "" {
			r.Header.Set("session-id", c.session)
			r.Header.Set("thread-id", c.session)
			r.Header.Set("x-client-request-id", c.session)
		}
		if model.lite {
			r.Header.Set(chatgptLiteHeader, "true")
		}
		return r, nil
	}

	resp, err := httpDoRetry(ctx, c.HTTP, newReq)
	if err != nil {
		return fmt.Errorf("chatgpt: request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		hint := ""
		if resp.StatusCode == http.StatusUnauthorized {
			hint = " — sign in with ChatGPT again"
		}
		return fmt.Errorf("chatgpt: http %d: %s%s", resp.StatusCode, strings.TrimSpace(string(msg)), hint)
	}

	st := &chatgptStream{emit: emit}
	if err := parseSSE(resp.Body, st.handle); err != nil {
		return err
	}
	if !st.done {
		// As the CLI does: a stream that closes without its terminal event is a
		// failure, not a short answer.
		return errors.New("chatgpt: stream closed before response.completed")
	}
	return nil
}

// buildBody renders the request the way codex-rs/core/src/client.rs
// (build_responses_request) fills codex-api's ResponsesApiRequest. Two things
// differ from the public Responses API and are deliberate:
//
//   - there is no top-level "instructions": the system prompt is the first
//     message of input, with role "developer" (core/src/context/
//     base_instructions.rs; core/tests/suite/responses_lite.rs asserts it);
//   - for a lite model there is no top-level "tools" either: they travel as an
//     "additional_tools" input item ahead of it.
//
// The request has no field for an output-token limit, so MaxTokens is not sent.
// The optional fields the CLI adds for its own bookkeeping (client_metadata,
// prompt_cache_key, text, item ids) are left out — UNVERIFIED that the backend
// accepts a request without them.
func (c *ChatGPT) buildBody(req Request, model chatgptModel) map[string]any {
	var input []map[string]any
	body := map[string]any{
		"model":       req.Model,
		"stream":      true,
		"tool_choice": "auto",
		// The CLI turns parallel calls off for lite models.
		"parallel_tool_calls": !model.lite,
		"store":               false,
		// The CLI asks for encrypted reasoning to replay it next turn; neutral
		// messages have nowhere to keep it, so nothing extra is requested.
		"include": []string{},
	}

	reasoning := map[string]any{}
	if model.effort != "" {
		reasoning["effort"] = model.effort
	}
	if model.lite {
		reasoning["context"] = "all_turns"
	}
	body["reasoning"] = reasoning

	if len(req.Tools) > 0 && req.HasCap(CapTools) {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			// codex-rs/tools/src/responses_api.rs: ResponsesApiTool — flat,
			// unlike Chat Completions' nested "function" object.
			tools = append(tools, map[string]any{
				"type":        "function",
				"name":        t.Name,
				"description": t.Description,
				"strict":      false,
				"parameters":  chatgptToolSchema(t.InputSchema),
			})
		}
		if model.lite {
			// codex-rs/tools/src/tool_spec.rs: create_tools_json_for_responses_lite.
			input = append(input, map[string]any{
				"type": "additional_tools",
				"role": "developer",
				"tools": []map[string]any{{
					"type":        "namespace",
					"name":        chatgptFunctionNamespace,
					"description": "",
					"tools":       tools,
				}},
			})
		} else {
			body["tools"] = tools
		}
	}

	if req.System != "" {
		input = append(input, chatgptMessage("developer", []map[string]any{
			{"type": "input_text", "text": req.System},
		}))
	}
	body["input"] = append(input, chatgptInput(req.Messages, req.HasCap(CapVision))...)
	return body
}

// chatgptToolSchema gives every tool an object schema with properties, copying
// rather than touching the tool's own spec map.
func chatgptToolSchema(schema map[string]any) map[string]any {
	if schema == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	if _, ok := schema["properties"]; ok {
		return schema
	}
	norm := make(map[string]any, len(schema)+1)
	maps.Copy(norm, schema)
	norm["properties"] = map[string]any{}
	return norm
}

func chatgptMessage(role string, content []map[string]any) map[string]any {
	return map[string]any{"type": "message", "role": role, "content": content}
}

// chatgptInput translates neutral messages into Responses input items
// (codex-rs/protocol/src/models.rs: ResponseItem, ContentItem). Text and images
// gather into one message per turn; a tool call and a tool result are items of
// their own — function_call and function_call_output, tied by call_id — placed
// where they occurred. vision reports whether the model can see images; when
// false, image blocks degrade to a text placeholder.
func chatgptInput(msgs []Message, vision bool) []map[string]any {
	var out []map[string]any
	for _, m := range msgs {
		role, textType := "user", "input_text"
		if m.Role == "assistant" {
			role, textType = "assistant", "output_text"
		}
		var content []map[string]any
		flush := func() {
			if len(content) > 0 {
				out = append(out, chatgptMessage(role, content))
				content = nil
			}
		}
		for _, b := range m.Content {
			switch b.Type {
			case BlockText:
				if b.Text != "" {
					content = append(content, map[string]any{"type": textType, "text": b.Text})
				}
			case BlockImage:
				if b.Image == nil {
					continue
				}
				if !vision || role != "user" {
					content = append(content, map[string]any{"type": textType, "text": ImagePlaceholder(b.Image)})
					continue
				}
				content = append(content, map[string]any{"type": "input_image", "image_url": dataURL(b.Image)})
			case BlockToolUse:
				if b.ToolUse == nil {
					continue
				}
				flush()
				input := b.ToolUse.Input
				if input == nil {
					input = map[string]any{}
				}
				// The arguments are a string holding JSON, not an object. A lite
				// model's call may come back naming its namespace; a neutral
				// tool-use block cannot carry that, and the CLI itself reads a
				// missing namespace as the default one. UNVERIFIED that the
				// backend does too.
				args, _ := json.Marshal(input)
				out = append(out, map[string]any{
					"type":      "function_call",
					"name":      b.ToolUse.Name,
					"arguments": string(args),
					"call_id":   b.ToolUse.ID,
				})
			case BlockToolResult:
				if b.ToolResult == nil {
					continue
				}
				flush()
				// The wire has no error flag: success is the CLI's own
				// bookkeeping (FunctionCallOutputPayload), so a failed tool
				// speaks for itself through its output text.
				out = append(out, map[string]any{
					"type":    "function_call_output",
					"call_id": b.ToolResult.ToolUseID,
					"output":  b.ToolResult.Content,
				})
			}
		}
		flush()
	}
	return out
}

// chatgptEvent is one SSE payload, reduced to the fields
// codex-rs/codex-api/src/sse/responses.rs (process_responses_event) reads.
type chatgptEvent struct {
	Type  string          `json:"type"`
	Delta json.RawMessage `json:"delta"`
	Item  *struct {
		Type      string `json:"type"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
		CallID    string `json:"call_id"`
		Content   []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"item"`
	Response *struct {
		Usage *struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
			Details      *struct {
				CachedTokens     int `json:"cached_tokens"`
				CacheWriteTokens int `json:"cache_write_tokens"`
			} `json:"input_tokens_details"`
		} `json:"usage"`
		Error      *chatgptError `json:"error"`
		Incomplete *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
	} `json:"response"`
	Error *chatgptError `json:"error"`
}

type chatgptError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *chatgptError) String() string {
	switch {
	case e == nil:
		return "no detail given"
	case e.Code != "" && e.Message != "":
		return e.Code + ": " + e.Message
	case e.Message != "":
		return e.Message
	case e.Code != "":
		return e.Code
	}
	return "no detail given"
}

// chatgptStream turns the Responses event stream into neutral events.
type chatgptStream struct {
	emit  func(Event)
	calls int  // function calls seen; also the next tool index
	text  bool // the message in progress has streamed text deltas
	done  bool // the terminal event arrived
}

func (s *chatgptStream) handle(data string) error {
	var e chatgptEvent
	if err := json.Unmarshal([]byte(data), &e); err != nil {
		return nil // tolerate keep-alive / non-JSON lines
	}
	switch e.Type {
	case "response.output_text.delta":
		var delta string
		if json.Unmarshal(e.Delta, &delta) == nil && delta != "" {
			s.text = true
			s.emit(Event{Type: EventTextDelta, TextDelta: delta})
		}
	case "response.output_item.done":
		if e.Item == nil {
			return nil
		}
		switch e.Item.Type {
		case "function_call":
			// A call arrives whole on its finished item: the CLI reads no
			// argument deltas for function calls, so none are relied on here.
			idx := s.calls
			s.calls++
			s.emit(Event{Type: EventToolUseStart, Index: idx, ToolUseID: e.Item.CallID, ToolName: e.Item.Name})
			if e.Item.Arguments != "" {
				s.emit(Event{Type: EventToolUseDelta, Index: idx, InputDelta: e.Item.Arguments})
			}
			s.emit(Event{Type: EventBlockStop, Index: idx})
		case "message":
			// Normally the text already streamed as deltas. If a message
			// finishes without any, take it from the finished item instead of
			// dropping the answer.
			if !s.text {
				for _, part := range e.Item.Content {
					if part.Type == "output_text" && part.Text != "" {
						s.emit(Event{Type: EventTextDelta, TextDelta: part.Text})
					}
				}
			}
			s.text = false
			s.emit(Event{Type: EventBlockStop})
		}
	case "response.completed", "response.incomplete":
		stop := StopEndTurn
		if s.calls > 0 {
			stop = StopToolUse
		}
		if e.Type == "response.incomplete" {
			reason := "unknown"
			if e.Response != nil && e.Response.Incomplete != nil && e.Response.Incomplete.Reason != "" {
				reason = e.Response.Incomplete.Reason
			}
			// The CLI fails the turn on every incomplete response; the two
			// reasons with a neutral meaning are reported as stops instead.
			switch reason {
			case "max_output_tokens":
				stop = StopMaxTokens
			case "content_filter":
				stop = StopRefusal
			default:
				return fmt.Errorf("chatgpt: response incomplete: %s", reason)
			}
		}
		if e.Response != nil && e.Response.Usage != nil {
			u := Usage{InputTokens: e.Response.Usage.InputTokens, OutputTokens: e.Response.Usage.OutputTokens}
			if d := e.Response.Usage.Details; d != nil {
				u.CacheRead, u.CacheWrite = d.CachedTokens, d.CacheWriteTokens
			}
			s.emit(Event{Type: EventUsage, Usage: u})
		}
		s.done = true
		s.emit(Event{Type: EventStop, StopReason: stop})
	case "response.failed":
		var detail *chatgptError
		if e.Response != nil {
			detail = e.Response.Error
		}
		return fmt.Errorf("chatgpt: response failed: %s", detail)
	case "error":
		return fmt.Errorf("chatgpt: %s", e.Error)
	}
	return nil
}

// newUUID returns a random (version 4) UUID, or "" if the system has no
// randomness to give.
func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
