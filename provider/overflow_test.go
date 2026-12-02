package provider

import (
	"errors"
	"testing"
)

func TestIsContextOverflow(t *testing.T) {
	overflow := []string{
		`anthropic: http 400: {"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 634874 tokens > 200000 maximum"}}`,
		`openai: http 400: {"error":{"message":"This model's maximum context length is 131072 tokens.","code":"context_length_exceeded"}}`,
	}
	for _, s := range overflow {
		if !IsContextOverflow(errors.New(s)) {
			t.Errorf("should be an overflow: %s", s)
		}
	}
	other := []string{
		`openai: http 429: {"error":{"message":"Your account is suspended due to insufficient balance"}}`,
		`openai: http 404: {"error":{"message":"Model not found, inaccessible, and/or not deployed"}}`,
		`anthropic: http 400: {"type":"error","error":{"type":"invalid_request_error","message":"messages.3: tool_use ids must be unique"}}`,
	}
	for _, s := range other {
		if IsContextOverflow(errors.New(s)) {
			t.Errorf("should not be an overflow: %s", s)
		}
	}
	if IsContextOverflow(nil) {
		t.Error("nil is not an overflow")
	}
}
