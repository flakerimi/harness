package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/flakerimi/harness/tool"
)

// Client tools are tools the model can call but the client app runs: a TV
// opening an app, a phone toggling a setting. A chat request declares them for
// its own turn; when the model calls one the server emits a client_tool frame,
// waits for POST /v1/chat/tool_result, and hands the answer back to the model.

const (
	maxClientTools           = 32
	maxClientToolDescription = 1024
	maxClientToolSchema      = 8 << 10
	maxClientToolResultBody  = 64 << 10
	defaultClientToolTimeout = 45 * time.Second

	clientToolTimedOut  = "the device did not answer in time"
	clientToolCancelled = "the turn ended before the device answered"
)

var clientToolName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,47}$`)

// clientToolDef is one entry of a chat request's client_tools.
type clientToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// clientToolSpecs validates a request's client tools and turns them into the
// same tool.Spec every server tool advertises. The error is a sentence for the
// client developer; it names the offending entry.
func clientToolSpecs(defs []clientToolDef) ([]tool.Spec, error) {
	if len(defs) > maxClientTools {
		return nil, fmt.Errorf("client_tools: %d tools exceeds the limit of %d", len(defs), maxClientTools)
	}
	specs := make([]tool.Spec, 0, len(defs))
	seen := map[string]bool{}
	for i, d := range defs {
		if !clientToolName.MatchString(d.Name) {
			return nil, fmt.Errorf("client_tools[%d]: name must match %s", i, clientToolName)
		}
		if seen[d.Name] {
			return nil, fmt.Errorf("client_tools[%d]: name %q is declared twice", i, d.Name)
		}
		seen[d.Name] = true
		if len(d.Description) > maxClientToolDescription {
			return nil, fmt.Errorf("client_tools[%d]: description exceeds the %d byte limit", i, maxClientToolDescription)
		}
		if len(d.InputSchema) > maxClientToolSchema {
			return nil, fmt.Errorf("client_tools[%d]: input_schema exceeds the %d KiB limit", i, maxClientToolSchema>>10)
		}
		var schema map[string]any
		raw := bytes.TrimSpace(d.InputSchema)
		if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &schema) != nil {
			return nil, fmt.Errorf("client_tools[%d]: input_schema must be a JSON object", i)
		}
		specs = append(specs, tool.Spec{Name: d.Name, Description: d.Description, InputSchema: schema})
	}
	return specs, nil
}

// clientAnswer is what the client posted for one call.
type clientAnswer struct {
	content string
	isError bool
}

// clientCalls is the registry of client tool calls waiting for an answer:
// turn key (profile/session) → call id → the waiter's channel. An entry leaves
// when it is answered, when its wait gives up (timeout or cancelled turn), or
// with the rest of its turn when the turn ends. The zero value is ready.
type clientCalls struct {
	mu      sync.Mutex
	pending map[string]map[string]chan clientAnswer
}

// add registers a call and returns the channel its answer arrives on.
func (c *clientCalls) add(key, id string) chan clientAnswer {
	ch := make(chan clientAnswer, 1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending == nil {
		c.pending = map[string]map[string]chan clientAnswer{}
	}
	if c.pending[key] == nil {
		c.pending[key] = map[string]chan clientAnswer{}
	}
	c.pending[key][id] = ch
	return ch
}

// remove unregisters a call; it reports false when the call was already gone.
func (c *clientCalls) remove(key, id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.removeLocked(key, id) != nil
}

func (c *clientCalls) removeLocked(key, id string) chan clientAnswer {
	ch := c.pending[key][id]
	if ch == nil {
		return nil
	}
	delete(c.pending[key], id)
	if len(c.pending[key]) == 0 {
		delete(c.pending, key)
	}
	return ch
}

// answer delivers a client's result to its waiter. It reports false for an id
// that is unknown, already answered, or no longer waited on. The send happens
// under the lock (the channel has room for exactly this one value), so a
// waiter that finds its entry gone can rely on the answer already being there.
func (c *clientCalls) answer(key, id string, a clientAnswer) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := c.removeLocked(key, id)
	if ch == nil {
		return false
	}
	ch <- a
	return true
}

// dropTurn forgets every call of a finished turn.
func (c *clientCalls) dropTurn(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.pending, key)
}

// clientTool is one client-declared tool, bound to the turn that declared it.
type clientTool struct {
	spec    tool.Spec
	key     string // the turn's profile/session key
	calls   *clientCalls
	emit    func(event string, data any)
	timeout time.Duration
}

func (t *clientTool) Spec() tool.Spec { return t.spec }

func (t *clientTool) Run(ctx context.Context, input json.RawMessage, env *tool.Env) (tool.Result, error) {
	return t.Start(ctx, input, env)()
}

// Start announces the call to the client and returns the wait for its answer.
// The clock starts here, so parallel calls time out together rather than one
// after another.
func (t *clientTool) Start(ctx context.Context, input json.RawMessage, _ *tool.Env) func() (tool.Result, error) {
	id := newClientCallID()
	if in := bytes.TrimSpace(input); len(in) == 0 || bytes.Equal(in, []byte("null")) {
		input = json.RawMessage(`{}`)
	}
	ch := t.calls.add(t.key, id) // registered before the frame: a fast client must find it
	timer := time.NewTimer(t.timeout)
	t.emit("client_tool", map[string]any{"id": id, "name": t.spec.Name, "input": input})

	return func() (tool.Result, error) {
		defer timer.Stop()
		gaveUp := clientToolTimedOut
		select {
		case a := <-ch:
			return tool.Result{Content: a.content, IsError: a.isError}, nil
		case <-timer.C:
		case <-ctx.Done():
			gaveUp = clientToolCancelled
		}
		if !t.calls.remove(t.key, id) {
			// The answer won the race and was told 200: honour it.
			select {
			case a := <-ch:
				return tool.Result{Content: a.content, IsError: a.isError}, nil
			default:
			}
		}
		return tool.Result{Content: gaveUp, IsError: true}, nil
	}
}

func newClientCallID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "ct_" + hex.EncodeToString(b[:])
}

// clientToolTimeout is how long a client tool call waits for its answer.
func (s *Server) clientToolTimeout() time.Duration {
	if s.ClientToolTimeout > 0 {
		return s.ClientToolTimeout
	}
	return defaultClientToolTimeout
}

// clientToolsFor binds validated client tool specs to one turn.
func (s *Server) clientToolsFor(key string, specs []tool.Spec) []tool.Tool {
	out := make([]tool.Tool, 0, len(specs))
	for _, spec := range specs {
		out = append(out, &clientTool{
			spec: spec, key: key, calls: &s.clientCalls, timeout: s.clientToolTimeout(),
			emit: func(event string, data any) { s.turns().emit(key, event, data) },
		})
	}
	return out
}

type toolResultRequest struct {
	Session string `json:"session"`
	Profile string `json:"profile"`
	ID      string `json:"id"`
	Content string `json:"content"`
	IsError bool   `json:"is_error"`
}

// handleChatToolResult takes the client's answer to a client_tool frame.
func (s *Server) handleChatToolResult(w http.ResponseWriter, r *http.Request) {
	var req toolResultRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": fmt.Sprintf("body exceeds the %d KiB limit", tooBig.Limit>>10)})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	key := orDefault(req.Profile, s.DefaultProfile) + "/" + orDefault(req.Session, "default")
	if !s.clientCalls.answer(key, req.ID, clientAnswer{content: req.Content, isError: req.IsError}) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no client tool call with that id is waiting for an answer in this session"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
