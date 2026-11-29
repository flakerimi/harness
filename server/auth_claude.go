package server

import (
	"context"
	"encoding/json"
	"html/template"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/flakerimi/harness/auth"
)

// pendingAuth is one in-flight paste-code login: the PKCE verifier waiting for
// its pasted code, with what the hosted sign-in page needs to finish it without
// the client that started it. Short lived; removed once it connects.
type pendingAuth struct {
	verifier string
	authURL  string
	profile  string
	expires  time.Time
}

// claudeAuth guards the two-step paste-code flow for connecting a Claude
// subscription from a client app — the deployed daemon can't run the CLI's
// localhost callback, so the user pastes the code Anthropic's page displays.
type claudeAuth struct {
	mu      sync.Mutex
	pending map[string]pendingAuth
	done    map[string]time.Time // state → until when "connected" is still reported
	now     func() time.Time
}

func (c *claudeAuth) put(state string, p pendingAuth) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.now()
	for k, old := range c.pending { // sweep expired starts
		if t.After(old.expires) {
			delete(c.pending, k)
		}
	}
	for k, until := range c.done {
		if t.After(until) {
			delete(c.done, k)
		}
	}
	p.expires = t.Add(10 * time.Minute)
	c.pending[state] = p
}

// get returns a live login without consuming it: a mistyped code must not
// cost the user the whole flow.
func (c *claudeAuth) get(state string) (pendingAuth, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.pending[state]
	if !ok || c.now().After(p.expires) {
		return pendingAuth{}, false
	}
	return p, true
}

// finish retires a login that connected; its state is single use from here on.
func (c *claudeAuth) finish(state string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.pending, state)
	if c.done == nil {
		c.done = map[string]time.Time{}
	}
	c.done[state] = c.now().Add(10 * time.Minute)
}

// status reports where a login stands, for a client waiting on the hosted page.
func (c *claudeAuth) status(state string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.now()
	if until, ok := c.done[state]; ok && !t.After(until) {
		return "connected"
	}
	if p, ok := c.pending[state]; ok && !t.After(p.expires) {
		return "pending"
	}
	return "expired"
}

func (s *Server) claude() *claudeAuth {
	s.claudeOnce.Do(func() {
		s.claudeFlow = &claudeAuth{pending: map[string]pendingAuth{}, done: map[string]time.Time{}, now: time.Now}
	})
	return s.claudeFlow
}

// handleClaudeAuthStart mints the authorize URL for the app to open in the
// browser; the PKCE verifier stays server-side, keyed by state. The answer also
// carries `page`: a sign-in page this server hosts, for clients with no browser
// or keyboard of their own (a TV shows it as a QR code and polls
// /v1/auth/claude/status).
func (s *Server) handleClaudeAuthStart(w http.ResponseWriter, r *http.Request) {
	if s.AuthStore == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "auth not configured"})
		return
	}
	var req struct{ Profile string }
	_ = json.NewDecoder(r.Body).Decode(&req) // an empty body is fine
	url, verifier, state, err := auth.AnthropicManualAuthURL()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	// The verifier never leaves this process; the browser only sees state.
	s.claude().put(state, pendingAuth{verifier: verifier, authURL: url, profile: req.Profile})
	writeJSON(w, http.StatusOK, map[string]string{
		"url":   url,
		"state": state,
		"page":  requestBase(r) + "/signin/claude/" + state,
	})
}

// requestBase is the scheme and host the caller reached us on, so links we hand
// back work on whichever of the server's names the client is using.
func requestBase(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if p := r.Header.Get("X-Forwarded-Proto"); p == "http" || p == "https" {
		scheme = p
	}
	return scheme + "://" + r.Host
}

// completeClaude exchanges a pasted code for credentials and stores them. It
// returns the HTTP status and a sentence for the person when it fails.
func (s *Server) completeClaude(ctx context.Context, code, state, profile string) (int, string) {
	code = strings.TrimSpace(code)
	// A pasted "code#state" carries its own state; an explicit one wins.
	if i := strings.IndexByte(code, '#'); i >= 0 && state == "" {
		state = strings.TrimSpace(code[i+1:])
	}
	if code == "" {
		return http.StatusBadRequest, "code required"
	}
	if state == "" {
		return http.StatusBadRequest, "state required — paste the full code Claude shows (code#state)"
	}
	p, ok := s.claude().get(state)
	if !ok {
		return http.StatusBadRequest, "login expired — start over"
	}
	creds, err := auth.ExchangeManualCode(ctx, code, p.verifier, state)
	if err != nil {
		return http.StatusBadGateway, err.Error()
	}
	prof := orDefault(orDefault(profile, p.profile), s.DefaultProfile)
	if err := s.AuthStore(prof).Save("claude", creds); err != nil {
		return http.StatusInternalServerError, err.Error()
	}
	s.claude().finish(state)
	return http.StatusOK, ""
}

// handleClaudeAuthComplete exchanges the pasted code and persists credentials
// in the profile's auth store; the claude provider picks them up on next build.
func (s *Server) handleClaudeAuthComplete(w http.ResponseWriter, r *http.Request) {
	if s.AuthStore == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "auth not configured"})
		return
	}
	var req struct{ Code, State, Profile string }
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Code == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "code required"})
		return
	}
	if status, problem := s.completeClaude(r.Context(), req.Code, req.State, req.Profile); problem != "" {
		writeJSON(w, status, map[string]string{"error": problem})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"connected": true})
}

// handleClaudeAuthStatus tells a waiting client whether the login it started
// has connected: "pending", "connected" or "expired".
func (s *Server) handleClaudeAuthStatus(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	if state == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "state required"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": s.claude().status(state)})
}

// handleClaudeSignInPage is the hosted half of the flow: a page anyone holding
// the state can open on a phone to sign in to Claude and paste the code back.
// It needs no API token — the 256-bit state in the path is the capability, and
// all it permits is finishing the one login an authorized client started.
func (s *Server) handleClaudeSignInPage(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
	if !s.allow(r) {
		w.WriteHeader(http.StatusTooManyRequests)
		_ = signInPage.Execute(w, signInView{Gone: true, Problem: "Too many tries — wait a minute."})
		return
	}
	state := r.PathValue("state")
	view := signInView{State: state}
	if s.claude().status(state) == "connected" {
		view.Done = true
		_ = signInPage.Execute(w, view)
		return
	}
	p, ok := s.claude().get(state)
	if !ok || s.AuthStore == nil {
		w.WriteHeader(http.StatusNotFound)
		view.Gone = true
		_ = signInPage.Execute(w, view)
		return
	}
	view.AuthURL = p.authURL
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		if status, problem := s.completeClaude(r.Context(), r.FormValue("code"), state, ""); problem != "" {
			w.WriteHeader(status)
			view.Problem = problem
		} else {
			view.Done = true
		}
	}
	_ = signInPage.Execute(w, view)
}

type signInView struct {
	State, AuthURL, Problem string
	Done, Gone              bool
}

var signInPage = template.Must(template.New("signin").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="referrer" content="no-referrer">
<title>Sign in with Claude</title>
<style>
body{margin:0;padding:28px 20px;background:#0b0d18;color:#f2f3ff;font:17px/1.5 system-ui,-apple-system,"Segoe UI",sans-serif}
main{max-width:440px;margin:0 auto}
h1{font-size:22px;font-weight:500;margin:0 0 18px}
ol{padding-left:20px;color:#a8adc7}li{margin-bottom:16px}
.btn{display:block;width:100%;box-sizing:border-box;margin-top:10px;padding:14px;border:0;border-radius:14px;background:#a5b4fc;color:#171941;font:inherit;font-weight:600;text-align:center;text-decoration:none}
textarea{width:100%;box-sizing:border-box;padding:14px;border-radius:14px;border:1px solid #2d3548;background:#1b1d28;color:#f2f3ff;font:15px/1.4 ui-monospace,monospace}
.err{color:#fb7185}.ok{color:#5eead4;font-size:19px}
</style></head><body><main>
{{if .Done}}<h1>Signed in</h1><p class="ok">Claude is connected. You can close this page.</p>
{{else if .Gone}}<h1>This link has expired</h1><p>{{if .Problem}}{{.Problem}}{{else}}Start the sign-in again on your device to get a new one.{{end}}</p>
{{else}}<h1>Sign in with Claude</h1>
{{if .Problem}}<p class="err">{{.Problem}}</p>{{end}}
<ol>
<li>Open Claude and approve:<a class="btn" href="{{.AuthURL}}" target="_blank" rel="noopener">Open Claude sign-in</a></li>
<li>Copy the code Claude shows, come back to this tab, and paste it:</li>
</ol>
<form method="post" action="/signin/claude/{{.State}}">
<textarea name="code" rows="3" placeholder="Paste the code here" autocapitalize="off" autocorrect="off" spellcheck="false" required></textarea>
<button class="btn" type="submit">Finish</button>
</form>
{{end}}
</main></body></html>
`))
