package provider

import "strings"

// overflowMarkers are the phrases vendors use when a request does not fit the
// model's context window. Adapters return the vendor's error body verbatim, so
// this is the one place that knows how each of them words it.
var overflowMarkers = []string{
	"prompt is too long",      // Anthropic
	"context_length_exceeded", // OpenAI and most compatible vendors
	"maximum context length",  // OpenAI-compatible (DeepSeek, Fireworks, Moonshot)
	"context window",          // Ollama, Gemini-compatible
	"exceeds the maximum number of tokens",
	"input is too long",
	"too many tokens",
}

// IsContextOverflow reports whether err is a provider rejecting a request for
// being larger than the model's context window — a condition the caller can
// recover from by sending less, unlike any other request error.
func IsContextOverflow(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, m := range overflowMarkers {
		if strings.Contains(msg, m) {
			return true
		}
	}
	return false
}
