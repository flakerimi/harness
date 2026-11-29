package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fakeJWT builds an unsigned token with the given claims — enough for code
// that only reads the payload.
func fakeJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none"}`)) + "." + enc(payload) + "." + enc([]byte("sig"))
}

func idTokenFor(t *testing.T, account string) string {
	t.Helper()
	return fakeJWT(t, map[string]any{
		"email":          "someone@example.com",
		chatgptAuthClaim: map[string]any{"chatgpt_account_id": account, "chatgpt_plan_type": "plus"},
	})
}

// chatgptTokenServer answers the token endpoint with resp and records each
// request's content type and decoded body.
func chatgptTokenServer(t *testing.T, resp func() (int, map[string]any)) (calls *[]map[string]string) {
	t.Helper()
	calls = &[]map[string]string{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := map[string]string{"content-type": r.Header.Get("Content-Type")}
		raw, _ := io.ReadAll(r.Body)
		if got["content-type"] == "application/json" {
			_ = json.Unmarshal(raw, &got)
			got["content-type"] = "application/json"
		} else if form, err := url.ParseQuery(string(raw)); err == nil {
			for k := range form {
				got[k] = form.Get(k)
			}
		}
		*calls = append(*calls, got)
		status, body := resp()
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(ts.Close)
	old := ChatGPTTokenURLForTest(ts.URL)
	t.Cleanup(func() { ChatGPTTokenURLForTest(old) })
	return calls
}

func TestChatGPTManualAuthURL(t *testing.T) {
	authURL, verifier, state, err := ChatGPTManualAuthURL()
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	if got := u.Scheme + "://" + u.Host + u.Path; got != "https://auth.openai.com/oauth/authorize" {
		t.Errorf("authorize endpoint = %q", got)
	}
	q := u.Query()
	for key, want := range map[string]string{
		"response_type":              "code",
		"client_id":                  "app_EMoamEEZ73f0CkXaXp7hrann",
		"redirect_uri":               "http://127.0.0.1:1455/auth/callback",
		"scope":                      "openid profile email offline_access api.connectors.read api.connectors.invoke",
		"code_challenge_method":      "S256",
		"id_token_add_organizations": "true",
		"codex_cli_simplified_flow":  "true",
		"originator":                 "codex_cli_rs",
		"state":                      state,
	} {
		if got := q.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if q.Get("code_challenge") == "" || q.Get("code_challenge") == verifier {
		t.Errorf("code_challenge = %q, want the S256 hash of the verifier", q.Get("code_challenge"))
	}
	if state == "" || state == verifier {
		t.Error("state must be set and must NOT be the PKCE verifier — it travels through the browser")
	}
}

func TestExchangeChatGPTCode(t *testing.T) {
	exp := time.Now().Add(2 * time.Hour).Unix()
	const redirect = "http://127.0.0.1:1455/auth/callback"
	tests := []struct {
		name     string
		pasted   string
		wantCode string // posted to the token endpoint; "" means refused before it
	}{
		{"bare code", "  thecode  ", "thecode"},
		{"bare code with padding", "the=code==", "the=code=="},
		{"whole redirect address", redirect + "?code=thecode&state=st-1", "thecode"},
		{"localhost spelling", "http://localhost:1455/auth/callback?code=thecode&state=st-1", "thecode"},
		{"address without scheme", "127.0.0.1:1455/auth/callback?state=st-1&code=the%2Fcode", "the/code"},
		{"query only", "code=thecode&state=st-1", "thecode"},
		{"wrong state", redirect + "?code=thecode&state=someone-elses", ""},
		{"missing state", redirect + "?code=thecode", ""},
		{"refused at sign-in", redirect + "?error=access_denied&state=st-1", ""},
		{"address with no code", redirect + "?state=st-1", ""},
		{"address with no query", redirect, ""},
		{"empty", "   ", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			calls := chatgptTokenServer(t, func() (int, map[string]any) {
				return http.StatusOK, map[string]any{
					"id_token":      idTokenFor(t, "acct-123"),
					"access_token":  fakeJWT(t, map[string]any{"exp": exp}),
					"refresh_token": "ref",
				}
			})
			creds, err := ExchangeChatGPTCode(context.Background(), tc.pasted, "verif", "st-1")
			if tc.wantCode == "" {
				var cb *CallbackError
				if !errors.As(err, &cb) {
					t.Fatalf("err = %v, want a CallbackError", err)
				}
				if len(*calls) != 0 {
					t.Fatalf("token endpoint was called %d times for a refused paste", len(*calls))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(*calls) != 1 {
				t.Fatalf("token endpoint calls = %d", len(*calls))
			}
			got := (*calls)[0]
			for key, want := range map[string]string{
				"content-type":  "application/x-www-form-urlencoded",
				"grant_type":    "authorization_code",
				"client_id":     chatgptClientID,
				"code":          tc.wantCode,
				"redirect_uri":  redirect,
				"code_verifier": "verif",
			} {
				if got[key] != want {
					t.Errorf("posted %s = %q, want %q", key, got[key], want)
				}
			}
			if _, sent := got["state"]; sent {
				t.Error("state must not be posted to the token endpoint")
			}
			if creds.Refresh != "ref" || creds.AccountID != "acct-123" || creds.Expires != exp*1000 {
				t.Errorf("creds = %+v, want refresh ref, account acct-123, expiry %d", creds, exp*1000)
			}
		})
	}
}

func TestExchangeChatGPTCodeRefusedByIssuer(t *testing.T) {
	chatgptTokenServer(t, func() (int, map[string]any) {
		return http.StatusBadRequest, map[string]any{"error": "invalid_grant"}
	})
	_, err := ExchangeChatGPTCode(context.Background(), "stale", "verif", "st-1")
	var cb *CallbackError
	if err == nil || errors.As(err, &cb) {
		t.Fatalf("err = %v, want a plain exchange failure", err)
	}
}

func TestChatGPTCallbackState(t *testing.T) {
	for pasted, want := range map[string]string{
		"barecode": "",
		"http://127.0.0.1:1455/auth/callback?code=c&state=st-9": "st-9",
		"code=c&state=st-9":                         "st-9",
		"http://127.0.0.1:1455/auth/callback":       "",
		"http://127.0.0.1:1455/auth/callback?x=%zz": "",
	} {
		if got := ChatGPTCallbackState(pasted); got != want {
			t.Errorf("ChatGPTCallbackState(%q) = %q, want %q", pasted, got, want)
		}
	}
}

func TestChatGPTAccountID(t *testing.T) {
	tests := []struct {
		name, token, want string
	}{
		{"claim present", idTokenFor(t, "acct-123"), "acct-123"},
		{"no auth claim", fakeJWT(t, map[string]any{"email": "a@b.c"}), ""},
		{"auth claim without account", fakeJWT(t, map[string]any{chatgptAuthClaim: map[string]any{"chatgpt_user_id": "u"}}), ""},
		{"auth claim of the wrong type", fakeJWT(t, map[string]any{chatgptAuthClaim: "nope"}), ""},
		{"not a jwt", "opaque-token", ""},
		{"empty segment", "a..c", ""},
		{"empty", "", ""},
	}
	for _, tc := range tests {
		if got := ChatGPTAccountID(tc.token); got != tc.want {
			t.Errorf("%s: account id = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestChatGPTExpiry(t *testing.T) {
	exp := time.Now().Add(time.Hour).Unix()
	if got := chatgptExpiry(fakeJWT(t, map[string]any{"exp": exp}), 60); got != exp*1000 {
		t.Errorf("expiry = %d, want the token's own exp %d", got, exp*1000)
	}
	// An opaque token falls back to expires_in, then to an hour.
	for expiresIn, want := range map[int64]time.Duration{600: 10 * time.Minute, 0: time.Hour} {
		got := time.UnixMilli(chatgptExpiry("opaque", expiresIn))
		if d := time.Until(got); d < want-time.Minute || d > want+time.Minute {
			t.Errorf("expires_in %d: expiry in %v, want about %v", expiresIn, d, want)
		}
	}
}

func TestChatGPTTokenSourceRefresh(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	store := NewStore(path)
	exp := time.Now().Add(3 * time.Hour).Unix()
	newAccess := fakeJWT(t, map[string]any{"exp": exp})
	calls := chatgptTokenServer(t, func() (int, map[string]any) {
		return http.StatusOK, map[string]any{"access_token": newAccess, "refresh_token": "ref-2"}
	})

	// Inside the refresh window: a token with two minutes left is replaced.
	if err := store.Save("chatgpt", &Credentials{
		Access: "old", Refresh: "ref-1", AccountID: "acct-123",
		Expires: time.Now().Add(2 * time.Minute).UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	src := NewChatGPTTokenSource(store, "chatgpt")
	tok, err := src.Token(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if tok != newAccess {
		t.Fatalf("token = %q, want the refreshed one", tok)
	}
	if len(*calls) != 1 {
		t.Fatalf("refresh calls = %d", len(*calls))
	}
	got := (*calls)[0]
	for key, want := range map[string]string{
		"content-type":  "application/json",
		"grant_type":    "refresh_token",
		"client_id":     chatgptClientID,
		"refresh_token": "ref-1",
	} {
		if got[key] != want {
			t.Errorf("posted %s = %q, want %q", key, got[key], want)
		}
	}
	// The rotated refresh token is on disk; the account id, which this answer
	// did not repeat, is kept.
	saved, err := store.Load("chatgpt")
	if err != nil {
		t.Fatal(err)
	}
	if saved.Access != newAccess || saved.Refresh != "ref-2" || saved.AccountID != "acct-123" || saved.Expires != exp*1000 {
		t.Errorf("saved = %+v", saved)
	}
	if src.AccountID() != "acct-123" {
		t.Errorf("account id = %q", src.AccountID())
	}

	// A second call reuses the cached token, and so does a fresh source reading
	// the file — neither spends the refresh token.
	if _, err := src.Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	if tok, err := NewChatGPTTokenSource(store, "chatgpt").Token(context.Background()); err != nil || tok != newAccess {
		t.Fatalf("fresh source token = %q err=%v", tok, err)
	}
	if len(*calls) != 1 {
		t.Fatalf("refresh calls after reuse = %d, want 1", len(*calls))
	}
}

func TestChatGPTTokenSourceRefreshFailures(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "auth.json"))
	src := NewChatGPTTokenSource(store, "chatgpt")
	if _, err := src.Token(context.Background()); err == nil {
		t.Fatal("no stored login must be an error")
	}

	expired := time.Now().Add(-time.Hour).UnixMilli()
	if err := store.Save("chatgpt", &Credentials{Access: "old", Expires: expired}); err != nil {
		t.Fatal(err)
	}
	if _, err := src.Token(context.Background()); err == nil {
		t.Fatal("an expired token with no refresh token must be an error")
	}

	chatgptTokenServer(t, func() (int, map[string]any) {
		return http.StatusUnauthorized, map[string]any{"error": map[string]any{"code": "refresh_token_expired"}}
	})
	if err := store.Save("chatgpt", &Credentials{Access: "old", Refresh: "dead", Expires: expired}); err != nil {
		t.Fatal(err)
	}
	if _, err := src.Token(context.Background()); err == nil {
		t.Fatal("a refused refresh must be an error")
	}
	// The stored login is left as it was for the next attempt or a new sign-in.
	if saved, _ := store.Load("chatgpt"); saved == nil || saved.Refresh != "dead" {
		t.Fatalf("saved after refused refresh = %+v", saved)
	}
}

// An auth.json written before the account id existed still loads, and saving a
// credential without one writes the file the way it always was.
func TestStoreLoadsAuthFileWithoutAccountID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	old := `{
  "claude": {
    "type": "oauth",
    "credentials": {
      "access": "a",
      "refresh": "r",
      "expires": 1234
    }
  }
}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	store := NewStore(path)
	creds, err := store.Load("claude")
	if err != nil {
		t.Fatal(err)
	}
	if creds.Access != "a" || creds.Refresh != "r" || creds.Expires != 1234 || creds.AccountID != "" {
		t.Fatalf("creds = %+v", creds)
	}
	// Re-saving it leaves the bytes untouched: no account_id key appears.
	if err := store.Save("claude", creds); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(path); string(after) != old {
		t.Fatalf("rewritten file changed:\n%s", after)
	}
	// A ChatGPT login beside it keeps its account id and leaves claude alone.
	if err := store.Save("chatgpt", &Credentials{Access: "x", Refresh: "y", Expires: 5, AccountID: "acct-123"}); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Load("chatgpt"); err != nil || got.AccountID != "acct-123" {
		t.Fatalf("chatgpt creds = %+v err=%v", got, err)
	}
	if got, err := store.Load("claude"); err != nil || got.Access != "a" {
		t.Fatalf("claude creds after chatgpt save = %+v err=%v", got, err)
	}
}
