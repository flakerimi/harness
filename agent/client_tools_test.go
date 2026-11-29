package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/flakerimi/harness/provider"
	"github.com/flakerimi/harness/tool"
)

// waitingTool is a tool.Starter: it logs when each call starts and when its
// result is collected, so a test can see the order the agent drives them in.
type waitingTool struct{ log *[]string }

func (w waitingTool) Spec() tool.Spec {
	return tool.Spec{Name: "echo", Description: "echo", InputSchema: map[string]any{"type": "object"}}
}

func (w waitingTool) Run(ctx context.Context, input json.RawMessage, env *tool.Env) (tool.Result, error) {
	return w.Start(ctx, input, env)()
}

func (w waitingTool) Start(_ context.Context, input json.RawMessage, _ *tool.Env) func() (tool.Result, error) {
	*w.log = append(*w.log, "start "+string(input))
	return func() (tool.Result, error) {
		*w.log = append(*w.log, "wait "+string(input))
		return tool.Result{Content: "answered " + string(input)}, nil
	}
}

// Every Starter call of a model step is started before any result is
// collected, and results still come back in call order.
func TestStarterToolsStartTogether(t *testing.T) {
	var log []string
	reg := tool.NewRegistry()
	reg.Register(waitingTool{log: &log})
	ag := New(&parallelProvider{}, reg, Options{Model: "x"})

	h := &recHandler{}
	msgs, err := ag.Continue(context.Background(), nil, "go", h)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(log, " | "), `start {"n":0} | start {"n":1} | wait {"n":0} | wait {"n":1}`; got != want {
		t.Errorf("order = %s\nwant    %s", got, want)
	}
	if h.toolResults != 2 {
		t.Errorf("handler saw %d tool results, want 2", h.toolResults)
	}
	var results []string
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type == provider.BlockToolResult {
				results = append(results, b.ToolResult.ToolUseID+"="+b.ToolResult.Content)
			}
		}
	}
	if got, want := strings.Join(results, " | "), `c0=answered {"n":0} | c1=answered {"n":1}`; got != want {
		t.Errorf("results = %s\nwant      %s", got, want)
	}
}

// A denied Starter call is never started.
func TestStarterToolHonoursPermission(t *testing.T) {
	var log []string
	reg := tool.NewRegistry()
	reg.Register(waitingTool{log: &log})
	deny := func(context.Context, string, json.RawMessage) Permission { return Deny }
	ag := New(&scriptedProvider{}, reg, Options{Model: "x", Permission: deny})

	msgs, err := ag.Continue(context.Background(), nil, "go", &recHandler{})
	if err != nil {
		t.Fatal(err)
	}
	if len(log) != 0 {
		t.Errorf("a denied call was started: %v", log)
	}
	denied := false
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type == provider.BlockToolResult && b.ToolResult.IsError && strings.Contains(b.ToolResult.Content, "permission denied") {
				denied = true
			}
		}
	}
	if !denied {
		t.Error("the model was not told the call was denied")
	}
}

// WithTools adds tools to a copy; the agent it came from is untouched.
func TestWithToolsLeavesOriginalAlone(t *testing.T) {
	base := New(&scriptedProvider{}, tool.NewRegistry(), Options{Model: "x"})
	extra := &echoTool{}
	with := base.WithTools(extra)

	if base.HasTool("echo") || len(base.providerTools()) != 0 {
		t.Error("WithTools changed the original agent")
	}
	if !with.HasTool("echo") {
		t.Fatal("the copy lacks the extra tool")
	}
	if pt := with.providerTools(); len(pt) != 1 || pt[0].Name != "echo" || pt[0].InputSchema["type"] != "object" {
		t.Errorf("extra tool not described to the provider: %+v", pt)
	}
	if err := with.Run(context.Background(), "go", &recHandler{}); err != nil {
		t.Fatal(err)
	}
	if extra.called != 1 {
		t.Errorf("extra tool ran %d times, want 1", extra.called)
	}
}
