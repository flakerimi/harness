package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flakerimi/harness/auth"
)

// fakeTokenEndpoint points the auth package's exchange at a local server for
// the duration of a test.
func fakeTokenEndpoint(t *testing.T) {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "acc", "refresh_token": "ref", "expires_in": 3600,
		})
	}))
	t.Cleanup(ts.Close)
	old := auth.TokenURLForTest(ts.URL)
	t.Cleanup(func() { auth.TokenURLForTest(old) })
}

func withAuthStore(t *testing.T, srv *Server) *auth.Store {
	t.Helper()
	store := auth.NewStore(filepath.Join(t.TempDir(), "auth.json"))
	srv.AuthStore = func(string) *auth.Store { return store }
	return store
}

func startClaudeAuth(t *testing.T, srv *Server) string {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/auth/claude/start", strings.NewReader(`{}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("start = %d %s", rec.Code, rec.Body.String())
	}
	var out struct{ URL, State string }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.URL, "claude.ai/oauth/authorize") || out.State == "" {
		t.Fatalf("start payload = %+v", out)
	}
	return out.State
}

func TestClaudeAuthFlow(t *testing.T) {
	srv := newTestServer(t)
	store := withAuthStore(t, srv)
	fakeTokenEndpoint(t)

	state := startClaudeAuth(t, srv)

	// Wrong state → 400.
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/auth/claude/complete",
		strings.NewReader(`{"code":"c#wrongstate"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("wrong state = %d", rec.Code)
	}

	// Right state → credentials land in the store.
	rec = httptest.NewRecorder()
	body := `{"code":"thecode#` + state + `"}`
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/auth/claude/complete", strings.NewReader(body)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "connected") {
		t.Fatalf("complete = %d %s", rec.Code, rec.Body.String())
	}
	creds, err := store.Load("claude")
	if err != nil || creds.Access != "acc" || creds.Refresh != "ref" {
		t.Fatalf("stored creds = %+v err=%v", creds, err)
	}

	// State is single use.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/auth/claude/complete", strings.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("replayed state = %d, want 400", rec.Code)
	}
}

func TestClaudeAuthUnconfigured(t *testing.T) {
	srv := newTestServer(t) // no AuthStore
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/auth/claude/start", strings.NewReader(`{}`)))
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("unconfigured start = %d, want 501", rec.Code)
	}
}

// startClaudeAuthFull is startClaudeAuth with the whole answer, sent to host.
func startClaudeAuthFull(t *testing.T, srv *Server, host, body string) (state, page string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/auth/claude/start", strings.NewReader(body))
	req.Host = host
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	var out struct{ State, Page string }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.State == "" {
		t.Fatalf("start = %d %s", rec.Code, rec.Body.String())
	}
	return out.State, out.Page
}

func claudeStatus(t *testing.T, srv *Server, state string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/auth/claude/status?state="+state, nil))
	var out struct{ Status string }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	return out.Status
}

func postSignIn(srv *Server, state, code string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/signin/claude/"+state, strings.NewReader("code="+code))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// The hosted page finishes a login from a phone: no API token on the page, the
// starting client only polls status.
func TestClaudeSignInPageFlow(t *testing.T) {
	srv := newTestServer(t)
	store := withAuthStore(t, srv)
	fakeTokenEndpoint(t)

	state, page := startClaudeAuthFull(t, srv, "lisaos.example", `{}`)
	if want := "https://lisaos.example/signin/claude/" + state; page != want {
		t.Fatalf("page = %q, want %q", page, want)
	}
	if got := claudeStatus(t, srv, state); got != "pending" {
		t.Fatalf("status before = %q", got)
	}

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/signin/claude/"+state, nil))
	html := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(html, "claude.ai/oauth/authorize") ||
		!strings.Contains(html, `action="/signin/claude/`+state+`"`) {
		t.Fatalf("page = %d %s", rec.Code, html)
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Content-Security-Policy") == "" {
		t.Fatalf("page headers = %v", rec.Header())
	}

	// The whole "code#state" pasted, as Claude's page copies it.
	rec = postSignIn(srv, state, "thecode%23"+state)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Signed in") {
		t.Fatalf("post = %d %s", rec.Code, rec.Body.String())
	}
	if creds, err := store.Load("claude"); err != nil || creds.Access != "acc" {
		t.Fatalf("stored creds = %+v err=%v", creds, err)
	}
	if got := claudeStatus(t, srv, state); got != "connected" {
		t.Fatalf("status after = %q", got)
	}
	// Reloading the finished page says so; it does not offer the form again.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/signin/claude/"+state, nil))
	if !strings.Contains(rec.Body.String(), "Signed in") || strings.Contains(rec.Body.String(), "<form") {
		t.Fatalf("finished page = %s", rec.Body.String())
	}
}

func TestClaudeSignInPageUnknownState(t *testing.T) {
	srv := newTestServer(t)
	store := withAuthStore(t, srv)
	fakeTokenEndpoint(t)

	for _, method := range []string{http.MethodGet, http.MethodPost} {
		req := httptest.NewRequest(method, "/signin/claude/not-a-real-state", strings.NewReader("code=abc"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "<form") {
			t.Fatalf("%s unknown state = %d %s", method, rec.Code, rec.Body.String())
		}
	}
	if _, err := store.Load("claude"); err == nil {
		t.Fatal("an unknown state must not store credentials")
	}
	if got := claudeStatus(t, srv, "not-a-real-state"); got != "expired" {
		t.Fatalf("status of unknown state = %q", got)
	}
}

// A code Anthropic refuses must leave the login open for another paste.
func TestClaudeSignInRetryAfterRefusedCode(t *testing.T) {
	srv := newTestServer(t)
	store := withAuthStore(t, srv)

	refuse := true
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refuse {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "acc", "refresh_token": "ref", "expires_in": 3600})
	}))
	t.Cleanup(ts.Close)
	old := auth.TokenURLForTest(ts.URL)
	t.Cleanup(func() { auth.TokenURLForTest(old) })

	state, _ := startClaudeAuthFull(t, srv, "h.example", `{}`)
	rec := postSignIn(srv, state, "mistyped")
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "<form") {
		t.Fatalf("refused = %d %s", rec.Code, rec.Body.String())
	}
	if got := claudeStatus(t, srv, state); got != "pending" {
		t.Fatalf("status after refusal = %q, want pending", got)
	}
	refuse = false
	if rec = postSignIn(srv, state, "right"); rec.Code != http.StatusOK {
		t.Fatalf("retry = %d %s", rec.Code, rec.Body.String())
	}
	if _, err := store.Load("claude"); err != nil {
		t.Fatalf("retry stored nothing: %v", err)
	}
}

// The profile named at start is the one the hosted page connects.
func TestClaudeSignInPageUsesStartProfile(t *testing.T) {
	srv := newTestServer(t)
	fakeTokenEndpoint(t)
	saved := map[string]*auth.Store{}
	dir := t.TempDir()
	srv.AuthStore = func(profile string) *auth.Store {
		if saved[profile] == nil {
			saved[profile] = auth.NewStore(filepath.Join(dir, profile+".json"))
		}
		return saved[profile]
	}
	state, _ := startClaudeAuthFull(t, srv, "h.example", `{"profile":"work"}`)
	if rec := postSignIn(srv, state, "c"); rec.Code != http.StatusOK {
		t.Fatalf("post = %d %s", rec.Code, rec.Body.String())
	}
	if saved["work"] == nil {
		t.Fatalf("stores touched = %v, want work", saved)
	}
	if _, err := saved["work"].Load("claude"); err != nil {
		t.Fatalf("work profile has no claude creds: %v", err)
	}
}

// With an API token set, the page stays open and the status endpoint does not.
func TestClaudeSignInPageNeedsNoTokenButStatusDoes(t *testing.T) {
	srv := newTestServer(t)
	withAuthStore(t, srv)
	state, _ := startClaudeAuthFull(t, srv, "h.example", `{}`)
	srv.Token = "secret"

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/signin/claude/"+state, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("page with token set = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/auth/claude/status?state="+state, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status without token = %d, want 401", rec.Code)
	}
}
