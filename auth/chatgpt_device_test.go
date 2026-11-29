package auth

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeDeviceIssuer stands in for auth.openai.com's device endpoints and token
// endpoint. pendingPolls is how many polls answer "not yet" (403) first.
func fakeDeviceIssuer(t *testing.T, usercodeStatus int, usercodeBody string, pendingPolls int32) (polls *atomic.Int32, exchange *url.Values) {
	t.Helper()
	polls = &atomic.Int32{}
	exchange = &url.Values{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/accounts/deviceauth/usercode", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]string
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["client_id"] != chatgptClientID {
			t.Errorf("usercode client_id = %q", req["client_id"])
		}
		w.WriteHeader(usercodeStatus)
		_, _ = io.WriteString(w, usercodeBody)
	})
	mux.HandleFunc("POST /api/accounts/deviceauth/token", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]string
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["device_auth_id"] != "dev-1" || req["user_code"] != "ABCD-1234" {
			t.Errorf("poll body = %v", req)
		}
		if polls.Add(1) <= pendingPolls {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"authorization_code": "auth-code", "code_challenge": "ch", "code_verifier": "the-verifier",
		})
	})
	mux.HandleFunc("POST /oauth/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		*exchange = r.PostForm
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "acc", "refresh_token": "ref", "expires_in": 3600})
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	t.Cleanup(ChatGPTDeviceForTest(ts.URL+"/api/accounts", time.Millisecond))
	old := ChatGPTTokenURLForTest(ts.URL + "/oauth/token")
	t.Cleanup(func() { ChatGPTTokenURLForTest(old) })
	return polls, exchange
}

func TestChatGPTDeviceCodeFlow(t *testing.T) {
	polls, exchange := fakeDeviceIssuer(t, 200, `{"device_auth_id":"dev-1","user_code":"ABCD-1234","interval":"5"}`, 2)

	code, err := RequestChatGPTDeviceCode(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if code.UserCode != "ABCD-1234" || code.VerifyURL != "https://auth.openai.com/codex/device" {
		t.Fatalf("code = %+v", code)
	}
	creds, err := code.Wait(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if creds.Access != "acc" || creds.Refresh != "ref" {
		t.Fatalf("creds = %+v", creds)
	}
	if got := polls.Load(); got != 3 {
		t.Fatalf("polls = %d, want 2 pending + 1 success", got)
	}
	// The exchange uses the issuer's device callback and the verifier the poll returned.
	want := map[string]string{
		"grant_type": "authorization_code", "code": "auth-code", "code_verifier": "the-verifier",
		"redirect_uri": "https://auth.openai.com/deviceauth/callback", "client_id": chatgptClientID,
	}
	for k, v := range want {
		if exchange.Get(k) != v {
			t.Errorf("exchange %s = %q, want %q", k, exchange.Get(k), v)
		}
	}
}

func TestChatGPTDeviceCodeIntervalAndAliases(t *testing.T) {
	for name, body := range map[string]string{
		"string interval": `{"device_auth_id":"dev-1","user_code":"ABCD-1234","interval":"7"}`,
		"number interval": `{"device_auth_id":"dev-1","user_code":"ABCD-1234","interval":7}`,
		"usercode alias":  `{"device_auth_id":"dev-1","usercode":"ABCD-1234","interval":"7"}`,
	} {
		t.Run(name, func(t *testing.T) {
			fakeDeviceIssuer(t, 200, body, 0)
			t.Cleanup(ChatGPTDeviceForTest(chatgptDeviceBase, 0)) // let the issuer's own interval through
			code, err := RequestChatGPTDeviceCode(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if code.UserCode != "ABCD-1234" || code.interval != 7*time.Second {
				t.Fatalf("code = %+v", code)
			}
		})
	}
}

func TestChatGPTDeviceCodeDisabledAndBroken(t *testing.T) {
	fakeDeviceIssuer(t, 404, ``, 0)
	if _, err := RequestChatGPTDeviceCode(context.Background()); !errors.Is(err, ErrDeviceCodeDisabled) {
		t.Fatalf("404 err = %v, want ErrDeviceCodeDisabled", err)
	}
	fakeDeviceIssuer(t, 500, ``, 0)
	if _, err := RequestChatGPTDeviceCode(context.Background()); err == nil || errors.Is(err, ErrDeviceCodeDisabled) {
		t.Fatalf("500 err = %v", err)
	}
	fakeDeviceIssuer(t, 200, `{"device_auth_id":"dev-1"}`, 0)
	if _, err := RequestChatGPTDeviceCode(context.Background()); err == nil || !strings.Contains(err.Error(), "missing its code") {
		t.Fatalf("no user code err = %v", err)
	}
}

func TestChatGPTDeviceCodeWaitStopsWithItsContext(t *testing.T) {
	polls, _ := fakeDeviceIssuer(t, 200, `{"device_auth_id":"dev-1","user_code":"ABCD-1234","interval":"5"}`, 1<<30)
	code, err := RequestChatGPTDeviceCode(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if _, err := code.Wait(ctx); err == nil || !strings.Contains(err.Error(), "not finished in time") {
		t.Fatalf("err = %v", err)
	}
	if polls.Load() < 2 {
		t.Fatalf("polls = %d, expected it to keep asking while pending", polls.Load())
	}
}
