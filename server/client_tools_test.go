package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flakerimi/harness/agent"
	"github.com/flakerimi/harness/provider"
	"github.com/flakerimi/harness/tool"
)

// scriptedCall is one tool call the scripted model makes on its first step.
type scriptedCall struct{ id, name, input string }

// toolCallProvider is the scripted model: its first step calls the scripted
// tools, every later step answers with text. It keeps each request it was
// sent, so a test can see which tools were offered and what results came back.
type toolCallProvider struct {
	calls []scriptedCall

	mu   sync.Mutex
	reqs []provider.Request
}

func (p *toolCallProvider) Name() string { return "scripted" }

func (p *toolCallProvider) Stream(_ context.Context, req provider.Request, emit func(provider.Event)) error {
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	step := len(p.reqs)
	p.mu.Unlock()
	if step == 1 {
		for i, c := range p.calls {
			emit(provider.Event{Type: provider.EventToolUseStart, Index: i, ToolUseID: c.id, ToolName: c.name})
			emit(provider.Event{Type: provider.EventToolUseDelta, Index: i, InputDelta: c.input})
		}
		emit(provider.Event{Type: provider.EventStop, StopReason: provider.StopToolUse})
		return nil
	}
	emit(provider.Event{Type: provider.EventTextDelta, TextDelta: "after tools"})
	emit(provider.Event{Type: provider.EventStop, StopReason: provider.StopEndTurn})
	return nil
}

func (p *toolCallProvider) requests() []provider.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]provider.Request(nil), p.reqs...)
}

// toolResults are the tool results the model saw on its second step, by call id.
func (p *toolCallProvider) toolResults(t *testing.T) map[string]provider.ToolResultBlock {
	t.Helper()
	reqs := p.requests()
	if len(reqs) < 2 {
		t.Fatalf("model was called %d times, want a follow-up step", len(reqs))
	}
	out := map[string]provider.ToolResultBlock{}
	for _, m := range reqs[1].Messages {
		for _, b := range m.Content {
			if b.Type == provider.BlockToolResult && b.ToolResult != nil {
				out[b.ToolResult.ToolUseID] = *b.ToolResult
			}
		}
	}
	return out
}

// serverEcho stands in for one of the server's own tools.
type serverEcho struct{}

func (serverEcho) Spec() tool.Spec {
	return tool.Spec{Name: "server_echo", Description: "echo", InputSchema: map[string]any{"type": "object"}}
}
func (serverEcho) Run(_ context.Context, input json.RawMessage, _ *tool.Env) (tool.Result, error) {
	return tool.Result{Content: "echo " + string(input)}, nil
}

// newClientToolServer serves a test Server over real HTTP (the client reads the
// stream while it posts results) with the scripted model behind it.
func newClientToolServer(t *testing.T, calls ...scriptedCall) (*Server, *toolCallProvider, *httptest.Server) {
	t.Helper()
	srv := newTestServer(t)
	prov := &toolCallProvider{calls: calls}
	srv.Factory = func(_ context.Context, _, _, _ string) (*agent.Agent, error) {
		reg := tool.NewRegistry()
		reg.Register(serverEcho{})
		return agent.New(prov, reg, agent.Options{}), nil
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, prov, ts
}

const openAppTool = `{"name":"open_app","description":"Open an app on the TV","input_schema":{"type":"object","properties":{"app":{"type":"string"}},"required":["app"]}}`

type sseEvent struct{ event, data string }

// sseStream reads one chat response frame by frame.
type sseStream struct {
	t    *testing.T
	body io.ReadCloser
	r    *bufio.Reader
}

func openChat(t *testing.T, ts *httptest.Server, body string) *sseStream {
	t.Helper()
	client := &http.Client{Timeout: 10 * time.Second} // a hung stream fails the test instead of the run
	resp, err := client.Post(ts.URL+"/v1/chat", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("POST /v1/chat = %d %s", resp.StatusCode, b)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return &sseStream{t: t, body: resp.Body, r: bufio.NewReader(resp.Body)}
}

// next returns the next frame; ok is false once the stream has ended.
func (s *sseStream) next() (ev sseEvent, ok bool) {
	s.t.Helper()
	for {
		line, err := s.r.ReadString('\n')
		if err != nil {
			return sseEvent{}, false
		}
		line = strings.TrimRight(line, "\n")
		switch {
		case strings.HasPrefix(line, "event: "):
			ev.event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			ev.data = strings.TrimPrefix(line, "data: ")
		case line == "" && ev.event != "":
			return ev, true
		}
	}
}

// until reads frames up to and including the first one named want, returning
// every frame read on the way.
func (s *sseStream) until(want string) []sseEvent {
	s.t.Helper()
	var seen []sseEvent
	for {
		ev, ok := s.next()
		if !ok {
			s.t.Fatalf("stream ended before a %q frame; saw %+v", want, seen)
		}
		seen = append(seen, ev)
		if ev.event == want {
			return seen
		}
	}
}

type clientToolFrame struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

func (s *sseStream) clientTool() clientToolFrame {
	s.t.Helper()
	frames := s.until("client_tool")
	var f clientToolFrame
	if err := json.Unmarshal([]byte(frames[len(frames)-1].data), &f); err != nil {
		s.t.Fatalf("client_tool frame is not JSON: %v", err)
	}
	if f.ID == "" {
		s.t.Fatalf("client_tool frame has no id: %+v", f)
	}
	return f
}

func postToolResult(t *testing.T, ts *httptest.Server, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(ts.URL+"/v1/chat/tool_result", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b))
}

func answerBody(session, id, content string, isError bool) string {
	b, _ := json.Marshal(map[string]any{"session": session, "id": id, "content": content, "is_error": isError})
	return string(b)
}

func pendingClientCalls(srv *Server) int {
	srv.clientCalls.mu.Lock()
	defer srv.clientCalls.mu.Unlock()
	n := 0
	for _, calls := range srv.clientCalls.pending {
		n += len(calls)
	}
	return n
}

func frameNamed(frames []sseEvent, name string) (sseEvent, bool) {
	for _, f := range frames {
		if f.event == name {
			return f, true
		}
	}
	return sseEvent{}, false
}

// (a) The model calls a client tool, the client answers over HTTP, and the
// model's next step sees exactly that answer.
func TestClientToolRoundTrip(t *testing.T) {
	srv, prov, ts := newClientToolServer(t, scriptedCall{"c1", "open_app", `{"app":"netflix"}`})
	stream := openChat(t, ts, `{"session":"tv","message":"open netflix","client_tools":[`+openAppTool+`]}`)

	before := stream.until("client_tool")
	if _, ok := frameNamed(before, "tool_start"); !ok {
		t.Errorf("tool_start must precede client_tool, saw %+v", before)
	}
	var call clientToolFrame
	if err := json.Unmarshal([]byte(before[len(before)-1].data), &call); err != nil {
		t.Fatal(err)
	}
	if call.ID == "" || call.Name != "open_app" || string(call.Input) != `{"app":"netflix"}` {
		t.Fatalf("client_tool frame = %+v", call)
	}

	if code, body := postToolResult(t, ts, answerBody("tv", call.ID, "Netflix is open", false)); code != http.StatusOK || body != `{"ok":true}` {
		t.Fatalf("tool_result = %d %s, want 200 {\"ok\":true}", code, body)
	}

	after := stream.until("done")
	res, ok := frameNamed(after, "tool_result")
	if !ok || !strings.Contains(res.data, `"content":"Netflix is open"`) || !strings.Contains(res.data, `"is_error":false`) || !strings.Contains(res.data, `"name":"open_app"`) {
		t.Errorf("tool_result frame = %+v", res)
	}
	if text, ok := frameNamed(after, "text"); !ok || !strings.Contains(text.data, "after tools") {
		t.Errorf("model follow-up text missing: %+v", after)
	}

	// The model saw the posted content, as a normal result.
	got := prov.toolResults(t)["c1"]
	if got.Content != "Netflix is open" || got.IsError {
		t.Errorf("model saw %+v, want the posted content", got)
	}

	// The client tool reached the provider as an ordinary tool definition,
	// next to the server's own.
	offered := map[string]provider.Tool{}
	for _, pt := range prov.requests()[0].Tools {
		offered[pt.Name] = pt
	}
	oa, ok := offered["open_app"]
	if !ok || oa.Description != "Open an app on the TV" || oa.InputSchema["type"] != "object" {
		t.Errorf("open_app not offered to the provider as declared: %+v", offered)
	}
	if _, ok := offered["server_echo"]; !ok {
		t.Errorf("server tools must still be offered: %+v", offered)
	}

	// A re-attached stream replays the client_tool frame from the journal.
	waitIdle(t, srv.turns(), "personal/tv")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/chat/stream?session=tv&after=0", nil))
	if out := rec.Body.String(); !strings.Contains(out, "event: client_tool\ndata: ") || !strings.Contains(out, call.ID) {
		t.Errorf("re-attached stream lost the client_tool frame:\n%s", out)
	}
	if n := pendingClientCalls(srv); n != 0 {
		t.Errorf("%d client calls still pending after the turn", n)
	}
}

// The tools last for their turn only: the next request without client_tools
// offers the model the server's tools and nothing else.
func TestClientToolsAreTurnScoped(t *testing.T) {
	_, prov, ts := newClientToolServer(t, scriptedCall{"c1", "open_app", `{}`})
	stream := openChat(t, ts, `{"session":"scope","message":"go","client_tools":[`+openAppTool+`]}`)
	call := stream.clientTool()
	if string(call.Input) != `{}` {
		t.Errorf("input = %s, want {}", call.Input)
	}
	postToolResult(t, ts, answerBody("scope", call.ID, "ok", false))
	stream.until("done")

	openChat(t, ts, `{"session":"scope","message":"again"}`).until("done")
	reqs := prov.requests()
	last := reqs[len(reqs)-1]
	if len(last.Tools) != 1 || last.Tools[0].Name != "server_echo" {
		t.Errorf("a later turn still offers client tools: %+v", last.Tools)
	}
}

// (b) is_error reaches the model and the tool_result frame.
func TestClientToolErrorResult(t *testing.T) {
	_, prov, ts := newClientToolServer(t, scriptedCall{"c1", "open_app", `{"app":"nope"}`})
	stream := openChat(t, ts, `{"session":"err","message":"open nope","client_tools":[`+openAppTool+`]}`)
	call := stream.clientTool()
	if code, body := postToolResult(t, ts, answerBody("err", call.ID, "no such app", true)); code != http.StatusOK {
		t.Fatalf("tool_result = %d %s", code, body)
	}
	after := stream.until("done")
	if res, ok := frameNamed(after, "tool_result"); !ok || !strings.Contains(res.data, `"is_error":true`) || !strings.Contains(res.data, "no such app") {
		t.Errorf("tool_result frame = %+v", res)
	}
	if got := prov.toolResults(t)["c1"]; got.Content != "no such app" || !got.IsError {
		t.Errorf("model saw %+v, want an error result", got)
	}
}

// (c) No answer in time: the model is told so and the turn carries on.
func TestClientToolTimeout(t *testing.T) {
	srv, prov, ts := newClientToolServer(t, scriptedCall{"c1", "open_app", `{"app":"netflix"}`})
	srv.ClientToolTimeout = 40 * time.Millisecond
	stream := openChat(t, ts, `{"session":"slow","message":"open","client_tools":[`+openAppTool+`]}`)
	call := stream.clientTool()

	after := stream.until("done")
	if res, ok := frameNamed(after, "tool_result"); !ok || !strings.Contains(res.data, "the device did not answer in time") || !strings.Contains(res.data, `"is_error":true`) {
		t.Errorf("tool_result frame = %+v", res)
	}
	if text, ok := frameNamed(after, "text"); !ok || !strings.Contains(text.data, "after tools") {
		t.Errorf("turn did not continue after the timeout: %+v", after)
	}
	if got := prov.toolResults(t)["c1"]; got.Content != "the device did not answer in time" || !got.IsError {
		t.Errorf("model saw %+v", got)
	}
	// Too late now: the call is gone.
	if code, _ := postToolResult(t, ts, answerBody("slow", call.ID, "late", false)); code != http.StatusNotFound {
		t.Errorf("late answer = %d, want 404", code)
	}
	if n := pendingClientCalls(srv); n != 0 {
		t.Errorf("%d client calls still pending after the timeout", n)
	}
}

func TestClientToolDefaultTimeout(t *testing.T) {
	if got := (&Server{}).clientToolTimeout(); got != 45*time.Second {
		t.Errorf("default wait = %v, want 45s", got)
	}
}

// A cancelled turn ends the wait long before the client tool timeout.
func TestClientToolWaitEndsWithTurn(t *testing.T) {
	srv, prov, ts := newClientToolServer(t, scriptedCall{"c1", "open_app", `{}`})
	srv.TurnTimeout = 60 * time.Millisecond
	srv.ClientToolTimeout = time.Minute
	stream := openChat(t, ts, `{"session":"gone","message":"open","client_tools":[`+openAppTool+`]}`)
	call := stream.clientTool()

	start := time.Now()
	stream.until("done")
	if waited := time.Since(start); waited > 5*time.Second {
		t.Errorf("wait outlived the cancelled turn by %v", waited)
	}
	if got := prov.toolResults(t)["c1"]; !got.IsError || got.Content == "the device did not answer in time" || got.Content == "" {
		t.Errorf("model saw %+v, want a cancelled-turn error", got)
	}
	waitIdle(t, srv.turns(), "personal/gone")
	if code, _ := postToolResult(t, ts, answerBody("gone", call.ID, "late", false)); code != http.StatusNotFound {
		t.Errorf("answer after the turn = %d, want 404", code)
	}
	if n := pendingClientCalls(srv); n != 0 {
		t.Errorf("%d client calls still pending after the turn was cancelled", n)
	}
}

// (d) Unknown ids and second answers are 404s with an error sentence.
func TestClientToolResultUnknownAndTwice(t *testing.T) {
	_, _, ts := newClientToolServer(t, scriptedCall{"c1", "open_app", `{}`})

	code, body := postToolResult(t, ts, answerBody("twice", "ct_nope", "x", false))
	if code != http.StatusNotFound || !strings.Contains(body, `"error":"`) {
		t.Errorf("unknown id = %d %s, want 404 with an error", code, body)
	}

	stream := openChat(t, ts, `{"session":"twice","message":"open","client_tools":[`+openAppTool+`]}`)
	call := stream.clientTool()

	// Right id, wrong session: the call belongs to its own turn.
	if code, _ := postToolResult(t, ts, answerBody("other", call.ID, "x", false)); code != http.StatusNotFound {
		t.Errorf("answer from another session = %d, want 404", code)
	}
	if code, body := postToolResult(t, ts, answerBody("twice", call.ID, "first", false)); code != http.StatusOK {
		t.Fatalf("first answer = %d %s", code, body)
	}
	code, body = postToolResult(t, ts, answerBody("twice", call.ID, "second", false))
	if code != http.StatusNotFound || !strings.Contains(body, `"error":"`) {
		t.Errorf("second answer = %d %s, want 404 with an error", code, body)
	}
	after := stream.until("done")
	if res, _ := frameNamed(after, "tool_result"); !strings.Contains(res.data, `"content":"first"`) {
		t.Errorf("the first answer must be the one that counts: %+v", res)
	}
}

func TestClientToolResultGuards(t *testing.T) {
	srv, _, ts := newClientToolServer(t)

	if code, _ := postToolResult(t, ts, `{not json`); code != http.StatusBadRequest {
		t.Errorf("malformed body = %d, want 400", code)
	}
	big := answerBody("s", "ct_x", strings.Repeat("a", 64<<10), false)
	if code, body := postToolResult(t, ts, big); code != http.StatusRequestEntityTooLarge || !strings.Contains(body, "64 KiB") {
		t.Errorf("oversized body = %d %s, want 413", code, body)
	}

	srv.Token = "secret"
	if code, _ := postToolResult(t, ts, answerBody("s", "ct_x", "x", false)); code != http.StatusUnauthorized {
		t.Errorf("tool_result without the token = %d, want 401", code)
	}
}

// (e) Every validation rule is a 400 with an error sentence, and no turn starts.
func TestClientToolValidation(t *testing.T) {
	def := func(name, desc, schema string) string {
		return fmt.Sprintf(`{"name":%q,"description":%q,"input_schema":%s}`, name, desc, schema)
	}
	obj := `{"type":"object"}`
	var many []string
	for i := range 33 {
		many = append(many, def(fmt.Sprintf("tool_%d", i), "", obj))
	}
	bigSchema := `{"type":"object","description":"` + strings.Repeat("x", 8<<10) + `"}`

	cases := []struct {
		name, tools, wantErr string
	}{
		{"empty name", def("", "", obj), "name must match"},
		{"uppercase name", def("OpenApp", "", obj), "name must match"},
		{"leading digit", def("1app", "", obj), "name must match"},
		{"dash in name", def("open-app", "", obj), "name must match"},
		{"name of 49 chars", def("a"+strings.Repeat("b", 48), "", obj), "name must match"},
		{"too many tools", strings.Join(many, ","), "exceeds the limit of 32"},
		{"long description", def("open_app", strings.Repeat("d", 1025), obj), "description exceeds"},
		{"oversized schema", def("open_app", "", bigSchema), "input_schema exceeds"},
		{"schema is an array", def("open_app", "", `[]`), "input_schema must be a JSON object"},
		{"schema is a string", def("open_app", "", `"object"`), "input_schema must be a JSON object"},
		{"schema is null", def("open_app", "", `null`), "input_schema must be a JSON object"},
		{"schema missing", `{"name":"open_app","description":"d"}`, "input_schema must be a JSON object"},
		{"duplicate name", def("open_app", "", obj) + "," + def("open_app", "", obj), "declared twice"},
		{"collides with a server tool", def("server_echo", "", obj), "already a server tool"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, prov, _ := newClientToolServer(t)
			rec := httptest.NewRecorder()
			body := `{"session":"bad","message":"hi","client_tools":[` + tc.tools + `]}`
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat", strings.NewReader(body)))
			var out map[string]string
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			if rec.Code != http.StatusBadRequest || !strings.Contains(out["error"], tc.wantErr) {
				t.Errorf("got %d %q, want 400 mentioning %q", rec.Code, rec.Body.String(), tc.wantErr)
			}
			if _, running := srv.turns().Running("personal/bad"); running || len(prov.requests()) != 0 {
				t.Error("a rejected request must not start a turn")
			}
		})
	}

	// The limits themselves are allowed.
	t.Run("at the limits", func(t *testing.T) {
		srv, _, _ := newClientToolServer(t)
		atLimit := def("a"+strings.Repeat("b", 47), strings.Repeat("d", 1024), obj) + "," + strings.Join(many[:31], ",")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat",
			strings.NewReader(`{"session":"ok","message":"hi","client_tools":[`+atLimit+`]}`)))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "event: done") {
			t.Errorf("32 valid tools = %d %s", rec.Code, rec.Body.String())
		}
	})
}

// (f) Without client_tools the factory still runs inside the turn, on the
// turn's context, and the stream is what it always was.
func TestChatWithoutClientToolsUnchanged(t *testing.T) {
	srv := newTestServer(t)
	builds := 0
	var buildCtx context.Context
	srv.Factory = func(ctx context.Context, _, _, _ string) (*agent.Agent, error) {
		builds++
		buildCtx = ctx
		return agent.New(textProvider{}, tool.NewRegistry(), agent.Options{}), nil
	}
	for _, body := range []string{
		`{"session":"plain","message":"hi"}`,
		`{"session":"plain2","message":"hi","client_tools":[]}`,
		`{"session":"plain3","message":"hi","client_tools":null}`,
	} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat", strings.NewReader(body)))
		out := rec.Body.String()
		var events []string
		for line := range strings.SplitSeq(out, "\n") {
			if name, ok := strings.CutPrefix(line, "event: "); ok {
				events = append(events, name)
			}
		}
		if got := strings.Join(events, ","); got != "ready,route,text,text,stop,done" {
			t.Errorf("%s: frames = %s", body, got)
		}
		if _, hasDeadline := buildCtx.Deadline(); !hasDeadline {
			t.Errorf("%s: the factory must run on the turn's own (timeout-bound) context", body)
		}
	}
	if builds != 3 {
		t.Errorf("factory ran %d times for 3 turns", builds)
	}
}

// With client tools the agent is built once, ahead of the turn, and its
// context lives exactly as long as the turn.
func TestClientToolBuildContextEndsWithTurn(t *testing.T) {
	srv, prov, ts := newClientToolServer(t, scriptedCall{"c1", "open_app", `{}`})
	builds := 0
	var buildCtx context.Context
	srv.Factory = func(ctx context.Context, _, _, _ string) (*agent.Agent, error) {
		builds++
		buildCtx = ctx
		return agent.New(prov, tool.NewRegistry(), agent.Options{}), nil
	}
	stream := openChat(t, ts, `{"session":"ctx","message":"go","client_tools":[`+openAppTool+`]}`)
	call := stream.clientTool()
	if buildCtx.Err() != nil {
		t.Fatal("the agent's context ended while its turn was still running")
	}
	postToolResult(t, ts, answerBody("ctx", call.ID, "ok", false))
	stream.until("done")
	waitIdle(t, srv.turns(), "personal/ctx")
	if builds != 1 {
		t.Errorf("factory ran %d times, want 1", builds)
	}
	if buildCtx.Err() == nil {
		t.Error("the agent's context must be released when the turn ends")
	}
}

// A factory failure still surfaces as an SSE error frame when client tools are
// declared, exactly as it does without them.
func TestClientToolFactoryFailureIsAnErrorFrame(t *testing.T) {
	srv := newTestServer(t)
	srv.Factory = func(context.Context, string, string, string) (*agent.Agent, error) {
		return nil, fmt.Errorf("no credentials")
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat",
		strings.NewReader(`{"session":"ff","message":"hi","client_tools":[`+openAppTool+`]}`)))
	out := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(out, "event: error") || !strings.Contains(out, "no credentials") || !strings.Contains(out, "event: done") {
		t.Errorf("factory failure = %d\n%s", rec.Code, out)
	}
}

// (g) Two client tool calls from one model step are both announced before
// either is answered, carry their own ids, and can be answered in any order.
func TestClientToolParallelCallsAnsweredInReverse(t *testing.T) {
	srv, prov, ts := newClientToolServer(t,
		scriptedCall{"c1", "open_app", `{"app":"netflix"}`},
		scriptedCall{"c2", "set_volume", `{"level":7}`},
	)
	volume := `{"name":"set_volume","description":"Set the volume","input_schema":{"type":"object"}}`
	stream := openChat(t, ts, `{"session":"par","message":"both","client_tools":[`+openAppTool+`,`+volume+`]}`)

	first := stream.clientTool()
	second := stream.clientTool() // arrives with the first still unanswered
	if first.ID == second.ID {
		t.Fatalf("parallel calls share the id %q", first.ID)
	}
	if first.Name != "open_app" || second.Name != "set_volume" {
		t.Fatalf("frames = %+v, %+v", first, second)
	}
	if n := pendingClientCalls(srv); n != 2 {
		t.Fatalf("%d calls pending, want 2", n)
	}

	if code, body := postToolResult(t, ts, answerBody("par", second.ID, "volume is 7", false)); code != http.StatusOK {
		t.Fatalf("second answer = %d %s", code, body)
	}
	if code, body := postToolResult(t, ts, answerBody("par", first.ID, "Netflix is open", false)); code != http.StatusOK {
		t.Fatalf("first answer = %d %s", code, body)
	}

	after := stream.until("done")
	var results []string
	for _, f := range after {
		if f.event == "tool_result" {
			results = append(results, f.data)
		}
	}
	if len(results) != 2 || !strings.Contains(results[0], "Netflix is open") || !strings.Contains(results[1], "volume is 7") {
		t.Errorf("tool_result frames = %v, want both, in call order", results)
	}
	seen := prov.toolResults(t)
	if seen["c1"].Content != "Netflix is open" || seen["c2"].Content != "volume is 7" {
		t.Errorf("each answer must reach its own call: %+v", seen)
	}
	if n := pendingClientCalls(srv); n != 0 {
		t.Errorf("%d client calls still pending", n)
	}
}

// A server tool and a client tool in the same step: the server tool runs as
// ever, the client tool waits, both results reach the model.
func TestClientToolAlongsideServerTool(t *testing.T) {
	_, prov, ts := newClientToolServer(t,
		scriptedCall{"c1", "server_echo", `{"msg":"hi"}`},
		scriptedCall{"c2", "open_app", `{"app":"netflix"}`},
	)
	stream := openChat(t, ts, `{"session":"mix","message":"both","client_tools":[`+openAppTool+`]}`)
	call := stream.clientTool()
	postToolResult(t, ts, answerBody("mix", call.ID, "opened", false))
	stream.until("done")
	seen := prov.toolResults(t)
	if seen["c1"].Content != `echo {"msg":"hi"}` || seen["c2"].Content != "opened" {
		t.Errorf("results = %+v", seen)
	}
}
