package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/flakerimi/harness/auth"
)

// signInProvider is one subscription a client app can connect by pasting back
// what the provider's own sign-in hands the person — the deployed daemon can't
// run a CLI's localhost callback. Claude's page displays a code; ChatGPT
// redirects to a localhost address that never loads, and that address is what
// gets pasted. Everything else about the two flows is shared.
type signInProvider struct {
	slug string // path segment and auth-store key: "claude", "chatgpt"
	name string // as written for the person: "Claude", "ChatGPT"

	// authURL mints the authorize URL with the PKCE verifier and state.
	authURL func() (url, verifier, state string, err error)
	// pastedState reads the state the pasted answer itself carries, "" if none.
	pastedState func(pasted string) string
	// exchange trades the pasted answer for credentials.
	exchange func(ctx context.Context, pasted, verifier, state string) (*auth.Credentials, error)

	noState string // told to an API caller whose paste named no login

	// The hosted page's wording: what follows "Open … and approve", in order,
	// ending with the step that asks for the paste.
	steps       []string
	placeholder string
}

var claudeSignIn = &signInProvider{
	slug:    "claude",
	name:    "Claude",
	authURL: auth.AnthropicManualAuthURL,
	pastedState: func(pasted string) string {
		// A pasted "code#state" carries its own state.
		if i := strings.IndexByte(pasted, '#'); i >= 0 {
			return strings.TrimSpace(pasted[i+1:])
		}
		return ""
	},
	exchange:    auth.ExchangeManualCode,
	noState:     "state required — paste the full code Claude shows (code#state)",
	steps:       []string{"Copy the code Claude shows, come back to this tab, and paste it:"},
	placeholder: "Paste the code here",
}

var chatgptSignIn = &signInProvider{
	slug:        "chatgpt",
	name:        "ChatGPT",
	authURL:     auth.ChatGPTManualAuthURL,
	pastedState: auth.ChatGPTCallbackState,
	exchange:    auth.ExchangeChatGPTCode,
	noState:     "state required — paste the whole address the browser was sent to, or send state with the code",
	steps: []string{
		"After you approve, your browser tries to open an address that starts with 127.0.0.1 or localhost, and shows an error such as “This site can’t be reached”. That is expected — nothing is wrong.",
		"Copy the whole address from the address bar of that failed page, come back to this tab, and paste it:",
	},
	placeholder: "Paste the address here",
}

// pendingAuth is one in-flight paste-back login: the PKCE verifier waiting for
// its pasted answer, with what the hosted sign-in page needs to finish it
// without the client that started it. Short lived; removed once it connects.
type pendingAuth struct {
	verifier string
	authURL  string
	profile  string
	device   bool // a device-code login: nothing is pasted, the server polls the issuer itself
	expires  time.Time
}

// signInFlow guards one provider's two-step paste-back flow: logins that have
// started and, for a while, those that finished.
type signInFlow struct {
	mu      sync.Mutex
	pending map[string]pendingAuth
	done    map[string]time.Time // state → until when "connected" is still reported
	now     func() time.Time
}

func (c *signInFlow) put(state string, p pendingAuth) {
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
	if p.expires.IsZero() {
		p.expires = t.Add(10 * time.Minute)
	}
	c.pending[state] = p
}

// drop forgets a login that failed for good, so its status reads "expired".
func (c *signInFlow) drop(state string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.pending, state)
}

// get returns a live login without consuming it: a mistyped code must not
// cost the user the whole flow.
func (c *signInFlow) get(state string) (pendingAuth, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.pending[state]
	if !ok || c.now().After(p.expires) {
		return pendingAuth{}, false
	}
	return p, true
}

// finish retires a login that connected; its state is single use from here on.
func (c *signInFlow) finish(state string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.pending, state)
	if c.done == nil {
		c.done = map[string]time.Time{}
	}
	c.done[state] = c.now().Add(10 * time.Minute)
}

// status reports where a login stands, for a client waiting on the hosted page.
func (c *signInFlow) status(state string) string {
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

// flow is the provider's own set of logins: a state minted for one provider
// means nothing on another's endpoints.
func (s *Server) flow(sp *signInProvider) *signInFlow {
	s.signInOnce.Do(func() {
		s.signInFlows = map[string]*signInFlow{}
		for _, p := range []*signInProvider{claudeSignIn, chatgptSignIn} {
			s.signInFlows[p.slug] = &signInFlow{pending: map[string]pendingAuth{}, done: map[string]time.Time{}, now: time.Now}
		}
	})
	return s.signInFlows[sp.slug]
}

// handleAuthStart mints the authorize URL for the app to open in the browser;
// the PKCE verifier stays server-side, keyed by state. The answer also carries
// `page`: a sign-in page this server hosts, for clients with no browser or
// keyboard of their own (a TV shows it as a QR code and polls
// /v1/auth/{provider}/status).
func (s *Server) handleAuthStart(sp *signInProvider) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.AuthStore == nil {
			writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "auth not configured"})
			return
		}
		var req struct{ Profile string }
		_ = json.NewDecoder(r.Body).Decode(&req) // an empty body is fine
		url, verifier, state, err := sp.authURL()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		// The verifier never leaves this process; the browser only sees state.
		s.flow(sp).put(state, pendingAuth{verifier: verifier, authURL: url, profile: req.Profile})
		writeJSON(w, http.StatusOK, map[string]string{
			"url":   url,
			"state": state,
			"page":  requestBase(r) + "/signin/" + sp.slug + "/" + state,
		})
	}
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

// completeSignIn exchanges a pasted answer for credentials and stores them. It
// returns the HTTP status and a sentence for the person when it fails.
func (s *Server) completeSignIn(ctx context.Context, sp *signInProvider, code, state, profile string) (int, string) {
	code = strings.TrimSpace(code)
	// The paste may carry its own state; an explicit one wins.
	if state == "" {
		state = sp.pastedState(code)
	}
	if code == "" {
		return http.StatusBadRequest, "code required"
	}
	if state == "" {
		return http.StatusBadRequest, sp.noState
	}
	p, ok := s.flow(sp).get(state)
	if !ok || p.device {
		return http.StatusBadRequest, "login expired — start over"
	}
	creds, err := sp.exchange(ctx, code, p.verifier, state)
	if err != nil {
		// What was pasted is at fault, not the provider: nothing was exchanged.
		var cb *auth.CallbackError
		if errors.As(err, &cb) {
			return http.StatusBadRequest, cb.Error()
		}
		return http.StatusBadGateway, err.Error()
	}
	prof := orDefault(orDefault(profile, p.profile), s.DefaultProfile)
	if err := s.AuthStore(prof).Save(sp.slug, creds); err != nil {
		return http.StatusInternalServerError, err.Error()
	}
	s.flow(sp).finish(state)
	return http.StatusOK, ""
}

// handleAuthComplete exchanges the pasted answer and persists credentials in
// the profile's auth store; the provider picks them up on next build.
func (s *Server) handleAuthComplete(sp *signInProvider) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.AuthStore == nil {
			writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "auth not configured"})
			return
		}
		var req struct{ Code, State, Profile string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Code == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "code required"})
			return
		}
		if status, problem := s.completeSignIn(r.Context(), sp, req.Code, req.State, req.Profile); problem != "" {
			writeJSON(w, status, map[string]string{"error": problem})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"connected": true})
	}
}

// handleAuthStatus tells a waiting client whether the login it started has
// connected: "pending", "connected" or "expired".
func (s *Server) handleAuthStatus(sp *signInProvider) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		state := r.URL.Query().Get("state")
		if state == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "state required"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": s.flow(sp).status(state)})
	}
}

// handleSignInPage is the hosted half of the flow: a page anyone holding the
// state can open on a phone to sign in and paste the answer back. It needs no
// API token — the 256-bit state in the path is the capability, and all it
// permits is finishing the one login an authorized client started.
func (s *Server) handleSignInPage(sp *signInProvider) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		view := signInView{Slug: sp.slug, Name: sp.name, Steps: sp.steps, Placeholder: sp.placeholder}
		if !s.allow(r) {
			w.WriteHeader(http.StatusTooManyRequests)
			view.Gone, view.Problem = true, "Too many tries — wait a minute."
			_ = signInPage.Execute(w, view)
			return
		}
		state := r.PathValue("state")
		view.State = state
		if s.flow(sp).status(state) == "connected" {
			view.Done = true
			_ = signInPage.Execute(w, view)
			return
		}
		p, ok := s.flow(sp).get(state)
		if !ok || p.device || s.AuthStore == nil {
			w.WriteHeader(http.StatusNotFound)
			view.Gone = true
			_ = signInPage.Execute(w, view)
			return
		}
		view.AuthURL = p.authURL
		if r.Method == http.MethodPost {
			r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
			if status, problem := s.completeSignIn(r.Context(), sp, r.FormValue("code"), state, ""); problem != "" {
				w.WriteHeader(status)
				view.Problem = problem
			} else {
				view.Done = true
			}
		}
		_ = signInPage.Execute(w, view)
	}
}

type signInView struct {
	Slug, Name              string
	Steps                   []string
	Placeholder             string
	State, AuthURL, Problem string
	Done, Gone              bool
}

var signInPage = template.Must(template.New("signin").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="referrer" content="no-referrer">
<title>Sign in with {{.Name}}</title>
<style>
body{margin:0;padding:28px 20px;background:#0b0d18;color:#f2f3ff;font:17px/1.5 system-ui,-apple-system,"Segoe UI",sans-serif}
main{max-width:440px;margin:0 auto}
h1{font-size:22px;font-weight:500;margin:0 0 18px}
ol{padding-left:20px;color:#a8adc7}li{margin-bottom:16px}
.btn{display:block;width:100%;box-sizing:border-box;margin-top:10px;padding:14px;border:0;border-radius:14px;background:#a5b4fc;color:#171941;font:inherit;font-weight:600;text-align:center;text-decoration:none}
textarea{width:100%;box-sizing:border-box;padding:14px;border-radius:14px;border:1px solid #2d3548;background:#1b1d28;color:#f2f3ff;font:15px/1.4 ui-monospace,monospace}
.err{color:#fb7185}.ok{color:#5eead4;font-size:19px}
</style></head><body><main>
{{if .Done}}<h1>Signed in</h1><p class="ok">{{.Name}} is connected. You can close this page.</p>
{{else if .Gone}}<h1>This link has expired</h1><p>{{if .Problem}}{{.Problem}}{{else}}Start the sign-in again on your device to get a new one.{{end}}</p>
{{else}}<h1>Sign in with {{.Name}}</h1>
{{if .Problem}}<p class="err">{{.Problem}}</p>{{end}}
<ol>
<li>Open {{.Name}} and approve:<a class="btn" href="{{.AuthURL}}" target="_blank" rel="noopener">Open {{.Name}} sign-in</a></li>
{{range .Steps}}<li>{{.}}</li>
{{end}}</ol>
<form method="post" action="/signin/{{.Slug}}/{{.State}}">
<textarea name="code" rows="3" placeholder="{{.Placeholder}}" autocapitalize="off" autocorrect="off" spellcheck="false" required></textarea>
<button class="btn" type="submit">Finish</button>
</form>
{{end}}
</main></body></html>
`))

// handleChatGPTDevice starts a device-code login for a client that can show a
// code but cannot open a browser (a TV): the answer is the code and where to
// type it. The server polls the issuer in the background and stores the
// credentials itself; the client only polls /v1/auth/chatgpt/status.
func (s *Server) handleChatGPTDevice(w http.ResponseWriter, r *http.Request) {
	if s.AuthStore == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "auth not configured"})
		return
	}
	var req struct{ Profile string }
	_ = json.NewDecoder(r.Body).Decode(&req) // an empty body is fine
	code, err := auth.RequestChatGPTDeviceCode(r.Context())
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	state := base64.RawURLEncoding.EncodeToString(buf)
	flow := s.flow(chatgptSignIn)
	flow.put(state, pendingAuth{profile: req.Profile, device: true, expires: flow.now().Add(auth.ChatGPTDeviceLifetime)})
	store := s.AuthStore(orDefault(req.Profile, s.DefaultProfile))
	go func() {
		// Outlives the request on purpose: the person is typing the code on another device.
		creds, err := code.Wait(context.Background())
		if err == nil {
			err = store.Save(chatgptSignIn.slug, creds)
		}
		if err != nil {
			flow.drop(state)
			return
		}
		flow.finish(state)
	}()
	writeJSON(w, http.StatusOK, map[string]any{
		"state":      state,
		"user_code":  code.UserCode,
		"verify_url": code.VerifyURL,
		"expires_in": int(auth.ChatGPTDeviceLifetime.Seconds()),
	})
}
