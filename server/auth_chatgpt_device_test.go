package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flakerimi/harness/auth"
)

// fakeChatGPTDevice stands in for the issuer: the code is "entered" once
// entered is set, and the token endpoint then hands out credentials.
func fakeChatGPTDevice(t *testing.T, usercodeStatus int) (entered *atomic.Bool) {
	t.Helper()
	entered = &atomic.Bool{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/accounts/deviceauth/usercode", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(usercodeStatus)
		_, _ = io.WriteString(w, `{"device_auth_id":"dev-1","user_code":"WXYZ-9876","interval":"5"}`)
	})
	mux.HandleFunc("POST /api/accounts/deviceauth/token", func(w http.ResponseWriter, r *http.Request) {
		if !entered.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"authorization_code": "ac", "code_verifier": "v"})
	})
	mux.HandleFunc("POST /oauth/token", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "acc", "refresh_token": "ref", "expires_in": 3600})
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	t.Cleanup(auth.ChatGPTDeviceForTest(ts.URL+"/api/accounts", time.Millisecond))
	old := auth.ChatGPTTokenURLForTest(ts.URL + "/oauth/token")
	t.Cleanup(func() { auth.ChatGPTTokenURLForTest(old) })
	return entered
}

func TestChatGPTDeviceSignIn(t *testing.T) {
	srv := newTestServer(t)
	store := withAuthStore(t, srv)
	entered := fakeChatGPTDevice(t, 200)

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/auth/chatgpt/device", strings.NewReader(`{}`)))
	var out struct {
		State     string
		UserCode  string `json:"user_code"`
		VerifyURL string `json:"verify_url"`
		ExpiresIn int    `json:"expires_in"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("device start = %d %s", rec.Code, rec.Body.String())
	}
	if out.UserCode != "WXYZ-9876" || out.VerifyURL != "https://auth.openai.com/codex/device" || out.State == "" || out.ExpiresIn != 900 {
		t.Fatalf("device start payload = %+v", out)
	}

	// Until the person enters the code: pending, nothing stored, and no paste page for it.
	time.Sleep(20 * time.Millisecond)
	if got := chatgptStatus(t, srv, out.State); got != "pending" {
		t.Fatalf("status before entry = %q", got)
	}
	if _, err := store.Load("chatgpt"); err == nil {
		t.Fatal("credentials stored before the code was entered")
	}
	page := httptest.NewRecorder()
	srv.Handler().ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/signin/chatgpt/"+out.State, nil))
	if page.Code != http.StatusNotFound || strings.Contains(page.Body.String(), "<form") {
		t.Fatalf("paste page for a device login = %d", page.Code)
	}

	entered.Store(true)
	deadline := time.Now().Add(3 * time.Second)
	for chatgptStatus(t, srv, out.State) != "connected" {
		if time.Now().After(deadline) {
			t.Fatalf("never connected; status = %q", chatgptStatus(t, srv, out.State))
		}
		time.Sleep(5 * time.Millisecond)
	}
	if creds, err := store.Load("chatgpt"); err != nil || creds.Access != "acc" || creds.Refresh != "ref" {
		t.Fatalf("stored creds = %+v err=%v", creds, err)
	}
}

func TestChatGPTDeviceSignInDisabledForAccount(t *testing.T) {
	srv := newTestServer(t)
	withAuthStore(t, srv)
	fakeChatGPTDevice(t, 404)

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/auth/chatgpt/device", strings.NewReader(`{}`)))
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "device code sign-in is not enabled") {
		t.Fatalf("disabled = %d %s", rec.Code, rec.Body.String())
	}
}

func TestChatGPTDeviceSignInNeedsToken(t *testing.T) {
	srv := newTestServer(t)
	withAuthStore(t, srv)
	srv.Token = "secret"
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/auth/chatgpt/device", strings.NewReader(`{}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("device start without token = %d, want 401", rec.Code)
	}
}
