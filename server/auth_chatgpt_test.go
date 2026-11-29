package server

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/flakerimi/harness/auth"
)

// chatgptRedirect is the address a phone's browser ends up on after approving:
// it never loads, and is what the person pastes back.
func chatgptRedirect(code, state string) string {
	return "http://127.0.0.1:1455/auth/callback?code=" + code + "&state=" + state
}

// fakeChatGPTTokenEndpoint points the ChatGPT exchange at a local server for
// the duration of a test and counts the exchanges it was asked for. While
// refuse is set it answers as the issuer does to a bad code.
func fakeChatGPTTokenEndpoint(t *testing.T, refuse *atomic.Bool) *atomic.Int32 {
	t.Helper()
	enc := base64.RawURLEncoding.EncodeToString
	idToken := enc([]byte(`{"alg":"none"}`)) + "." +
		enc([]byte(`{"https://api.openai.com/auth":{"chatgpt_account_id":"acct-123"}}`)) + "." + enc([]byte("sig"))
	calls := &atomic.Int32{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if refuse != nil && refuse.Load() {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id_token": idToken, "access_token": "acc", "refresh_token": "ref", "expires_in": 3600,
		})
	}))
	t.Cleanup(ts.Close)
	old := auth.ChatGPTTokenURLForTest(ts.URL)
	t.Cleanup(func() { auth.ChatGPTTokenURLForTest(old) })
	return calls
}

// startChatGPTAuth starts a login as a client reaching the server on host.
func startChatGPTAuth(t *testing.T, srv *Server, host, body string) (state, page, authURL string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/auth/chatgpt/start", strings.NewReader(body))
	req.Host = host
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	var out struct{ URL, State, Page string }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.State == "" {
		t.Fatalf("start = %d %s", rec.Code, rec.Body.String())
	}
	return out.State, out.Page, out.URL
}

func chatgptStatus(t *testing.T, srv *Server, state string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/auth/chatgpt/status?state="+state, nil))
	var out struct{ Status string }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	return out.Status
}

func completeChatGPT(srv *Server, code, state string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]string{"code": code, "state": state})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/auth/chatgpt/complete", strings.NewReader(string(body))))
	return rec
}

func postChatGPTSignIn(srv *Server, state, pasted string) *httptest.ResponseRecorder {
	form := url.Values{"code": {pasted}}
	req := httptest.NewRequest(http.MethodPost, "/signin/chatgpt/"+state, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestChatGPTAuthFlow(t *testing.T) {
	srv := newTestServer(t)
	store := withAuthStore(t, srv)
	calls := fakeChatGPTTokenEndpoint(t, nil)

	state, _, authURL := startChatGPTAuth(t, srv, "h.example", `{}`)
	u, err := url.Parse(authURL)
	if err != nil || u.Host != "auth.openai.com" || u.Path != "/oauth/authorize" || u.Query().Get("state") != state {
		t.Fatalf("authorize url = %q err=%v", authURL, err)
	}

	// An address from some other login, with nothing else to go on → 400.
	if rec := completeChatGPT(srv, chatgptRedirect("c", "wrongstate"), ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("wrong state = %d", rec.Code)
	}
	// The same address sent with this login's state is still refused: the
	// address must belong to the login it is finishing.
	if rec := completeChatGPT(srv, chatgptRedirect("c", "wrongstate"), state); rec.Code != http.StatusBadRequest {
		t.Fatalf("mismatched address = %d %s", rec.Code, rec.Body.String())
	}
	// A bare code names no login at all.
	if rec := completeChatGPT(srv, "barecode", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("bare code without state = %d", rec.Code)
	}
	if calls.Load() != 0 {
		t.Fatalf("refused pastes reached the token endpoint %d times", calls.Load())
	}
	if _, err := store.Load("chatgpt"); err == nil {
		t.Fatal("a refused paste must not store credentials")
	}

	// The whole redirect address, carrying its own state → credentials land in
	// the store under chatgpt, account id included.
	rec := completeChatGPT(srv, chatgptRedirect("thecode", state), "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "connected") {
		t.Fatalf("complete = %d %s", rec.Code, rec.Body.String())
	}
	creds, err := store.Load("chatgpt")
	if err != nil || creds.Access != "acc" || creds.Refresh != "ref" || creds.AccountID != "acct-123" {
		t.Fatalf("stored creds = %+v err=%v", creds, err)
	}
	if _, err := store.Load("claude"); err == nil {
		t.Fatal("a ChatGPT sign-in must not write claude credentials")
	}

	// State is single use.
	if rec := completeChatGPT(srv, chatgptRedirect("thecode", state), ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("replayed state = %d, want 400", rec.Code)
	}

	// A bare code with the state beside it works too.
	state2, _, _ := startChatGPTAuth(t, srv, "h.example", `{}`)
	if rec := completeChatGPT(srv, "barecode", state2); rec.Code != http.StatusOK {
		t.Fatalf("bare code with state = %d %s", rec.Code, rec.Body.String())
	}
}

func TestChatGPTAuthUnconfigured(t *testing.T) {
	srv := newTestServer(t) // no AuthStore
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/auth/chatgpt/start", strings.NewReader(`{}`)))
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("unconfigured start = %d, want 501", rec.Code)
	}
}

// The hosted page finishes a login from a phone: no API token on the page, the
// starting client only polls status.
func TestChatGPTSignInPageFlow(t *testing.T) {
	srv := newTestServer(t)
	store := withAuthStore(t, srv)
	fakeChatGPTTokenEndpoint(t, nil)

	state, page, _ := startChatGPTAuth(t, srv, "lisaos.example", `{}`)
	if want := "https://lisaos.example/signin/chatgpt/" + state; page != want {
		t.Fatalf("page = %q, want %q", page, want)
	}
	if got := chatgptStatus(t, srv, state); got != "pending" {
		t.Fatalf("status before = %q", got)
	}

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/signin/chatgpt/"+state, nil))
	html := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(html, "https://auth.openai.com/oauth/authorize?") ||
		!strings.Contains(html, `action="/signin/chatgpt/`+state+`"`) {
		t.Fatalf("page = %d %s", rec.Code, html)
	}
	// It says plainly that the page after approving fails to load, and that
	// the address of that page is what to paste.
	for _, want := range []string{"Sign in with ChatGPT", "127.0.0.1", "localhost", "That is expected", "address bar of that failed page", "Paste the address here"} {
		if !strings.Contains(html, want) {
			t.Errorf("page does not say %q:\n%s", want, html)
		}
	}
	if strings.Contains(html, "Claude") {
		t.Errorf("the ChatGPT page mentions Claude:\n%s", html)
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Content-Security-Policy") == "" {
		t.Fatalf("page headers = %v", rec.Header())
	}

	// The whole address pasted, as the address bar gives it.
	rec = postChatGPTSignIn(srv, state, chatgptRedirect("thecode", state))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Signed in") {
		t.Fatalf("post = %d %s", rec.Code, rec.Body.String())
	}
	if creds, err := store.Load("chatgpt"); err != nil || creds.Access != "acc" || creds.AccountID != "acct-123" {
		t.Fatalf("stored creds = %+v err=%v", creds, err)
	}
	if got := chatgptStatus(t, srv, state); got != "connected" {
		t.Fatalf("status after = %q", got)
	}
	// Reloading the finished page says so; it does not offer the form again.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/signin/chatgpt/"+state, nil))
	if !strings.Contains(rec.Body.String(), "ChatGPT is connected") || strings.Contains(rec.Body.String(), "<form") {
		t.Fatalf("finished page = %s", rec.Body.String())
	}
}

func TestChatGPTSignInPageUnknownState(t *testing.T) {
	srv := newTestServer(t)
	store := withAuthStore(t, srv)
	fakeChatGPTTokenEndpoint(t, nil)

	for _, method := range []string{http.MethodGet, http.MethodPost} {
		req := httptest.NewRequest(method, "/signin/chatgpt/not-a-real-state", strings.NewReader("code=abc"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "<form") {
			t.Fatalf("%s unknown state = %d %s", method, rec.Code, rec.Body.String())
		}
	}
	if _, err := store.Load("chatgpt"); err == nil {
		t.Fatal("an unknown state must not store credentials")
	}
	if got := chatgptStatus(t, srv, "not-a-real-state"); got != "expired" {
		t.Fatalf("status of unknown state = %q", got)
	}
}

// A state belongs to the provider that minted it: a Claude login cannot be
// finished, seen or polled through the ChatGPT endpoints, nor the reverse.
func TestSignInStatesAreNotSharedAcrossProviders(t *testing.T) {
	srv := newTestServer(t)
	store := withAuthStore(t, srv)
	fakeTokenEndpoint(t)
	fakeChatGPTTokenEndpoint(t, nil)

	claudeState := startClaudeAuth(t, srv)
	chatgptState, _, _ := startChatGPTAuth(t, srv, "h.example", `{}`)

	if got := chatgptStatus(t, srv, claudeState); got != "expired" {
		t.Errorf("claude state on chatgpt status = %q", got)
	}
	if got := claudeStatus(t, srv, chatgptState); got != "expired" {
		t.Errorf("chatgpt state on claude status = %q", got)
	}
	if rec := postChatGPTSignIn(srv, claudeState, "c"); rec.Code != http.StatusNotFound {
		t.Errorf("claude state on chatgpt page = %d", rec.Code)
	}
	if rec := postSignIn(srv, chatgptState, "c"); rec.Code != http.StatusNotFound {
		t.Errorf("chatgpt state on claude page = %d", rec.Code)
	}
	if rec := completeChatGPT(srv, "c", claudeState); rec.Code != http.StatusBadRequest {
		t.Errorf("claude state on chatgpt complete = %d", rec.Code)
	}
	for _, key := range []string{"claude", "chatgpt"} {
		if _, err := store.Load(key); err == nil {
			t.Errorf("%s credentials were stored through the other provider's endpoints", key)
		}
	}
	// Both logins are still open on their own endpoints.
	if claudeStatus(t, srv, claudeState) != "pending" || chatgptStatus(t, srv, chatgptState) != "pending" {
		t.Error("a cross-provider attempt must not disturb either login")
	}
}

// Neither a code the issuer refuses nor a wrong address may cost the person
// the login: the form stays up for another paste.
func TestChatGPTSignInRetryAfterRefusedPaste(t *testing.T) {
	srv := newTestServer(t)
	store := withAuthStore(t, srv)
	refuse := &atomic.Bool{}
	refuse.Store(true)
	calls := fakeChatGPTTokenEndpoint(t, refuse)

	state, _, _ := startChatGPTAuth(t, srv, "h.example", `{}`)

	// An address from a different sign-in: refused here, nothing exchanged.
	rec := postChatGPTSignIn(srv, state, chatgptRedirect("c", "another-login"))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "<form") ||
		!strings.Contains(rec.Body.String(), "different sign-in") {
		t.Fatalf("wrong address = %d %s", rec.Code, rec.Body.String())
	}
	// Denied on the consent screen.
	rec = postChatGPTSignIn(srv, state, "http://127.0.0.1:1455/auth/callback?error=access_denied&state="+state)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "access_denied") {
		t.Fatalf("denied = %d %s", rec.Code, rec.Body.String())
	}
	if calls.Load() != 0 {
		t.Fatalf("unusable pastes reached the token endpoint %d times", calls.Load())
	}

	// A code the issuer refuses.
	rec = postChatGPTSignIn(srv, state, chatgptRedirect("stale", state))
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "<form") {
		t.Fatalf("refused = %d %s", rec.Code, rec.Body.String())
	}
	if got := chatgptStatus(t, srv, state); got != "pending" {
		t.Fatalf("status after refusals = %q, want pending", got)
	}

	refuse.Store(false)
	if rec = postChatGPTSignIn(srv, state, chatgptRedirect("right", state)); rec.Code != http.StatusOK {
		t.Fatalf("retry = %d %s", rec.Code, rec.Body.String())
	}
	if _, err := store.Load("chatgpt"); err != nil {
		t.Fatalf("retry stored nothing: %v", err)
	}
}

// What the person pastes is shown back only as escaped text.
func TestChatGPTSignInPageEscapesProblem(t *testing.T) {
	srv := newTestServer(t)
	withAuthStore(t, srv)
	fakeChatGPTTokenEndpoint(t, nil)

	state, _, _ := startChatGPTAuth(t, srv, "h.example", `{}`)
	pasted := "http://127.0.0.1:1455/auth/callback?error=" + url.QueryEscape(`<script>alert(1)</script>`) + "&state=" + state
	rec := postChatGPTSignIn(srv, state, pasted)
	if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "<script>") ||
		!strings.Contains(rec.Body.String(), "&lt;script&gt;") {
		t.Fatalf("problem not escaped: %d %s", rec.Code, rec.Body.String())
	}
}

// The profile named at start is the one the hosted page connects.
func TestChatGPTSignInPageUsesStartProfile(t *testing.T) {
	srv := newTestServer(t)
	fakeChatGPTTokenEndpoint(t, nil)
	saved := map[string]*auth.Store{}
	dir := t.TempDir()
	srv.AuthStore = func(profile string) *auth.Store {
		if saved[profile] == nil {
			saved[profile] = auth.NewStore(filepath.Join(dir, profile+".json"))
		}
		return saved[profile]
	}
	state, _, _ := startChatGPTAuth(t, srv, "h.example", `{"profile":"work"}`)
	if rec := postChatGPTSignIn(srv, state, chatgptRedirect("c", state)); rec.Code != http.StatusOK {
		t.Fatalf("post = %d %s", rec.Code, rec.Body.String())
	}
	if saved["work"] == nil {
		t.Fatalf("stores touched = %v, want work", saved)
	}
	if _, err := saved["work"].Load("chatgpt"); err != nil {
		t.Fatalf("work profile has no chatgpt creds: %v", err)
	}
}

// With an API token set, the page stays open and the API endpoints do not.
func TestChatGPTSignInPageNeedsNoTokenButAPIDoes(t *testing.T) {
	srv := newTestServer(t)
	withAuthStore(t, srv)
	state, _, _ := startChatGPTAuth(t, srv, "h.example", `{}`)
	srv.Token = "secret"

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/signin/chatgpt/"+state, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("page with token set = %d", rec.Code)
	}
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/v1/auth/chatgpt/status?state="+state, nil),
		httptest.NewRequest(http.MethodPost, "/v1/auth/chatgpt/start", strings.NewReader(`{}`)),
		httptest.NewRequest(http.MethodPost, "/v1/auth/chatgpt/complete", strings.NewReader(`{"code":"c"}`)),
	} {
		rec = httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without token = %d, want 401", req.Method, req.URL.Path, rec.Code)
		}
	}
}

// The page is rate-limited like the API: a guessing client is cut off.
func TestChatGPTSignInPageRateLimited(t *testing.T) {
	srv := newTestServer(t)
	withAuthStore(t, srv)
	srv.RatePerMin = 3

	last := 0
	for range 5 {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/signin/chatgpt/guess", nil))
		last = rec.Code
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("after the limit = %d, want 429", last)
	}
}
