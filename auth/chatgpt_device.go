package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Device-code sign-in for a ChatGPT subscription: the flow for a client with
// no browser and no keyboard (a TV). The client shows a short code, the person
// enters it at ChatGPTDeviceVerifyURL on any device, and we poll until the
// issuer hands over an authorization code. Nothing is pasted back.
//
// Taken from codex-rs/login/src/device_code_auth.rs (openai/codex): the two
// endpoints under {issuer}/api/accounts/deviceauth, their bodies, 403/404 as
// "not yet", the 15-minute limit, and the exchange against the issuer's own
// {issuer}/deviceauth/callback with the verifier the poll returns.

const (
	// ChatGPTDeviceVerifyURL is where the person types the code.
	ChatGPTDeviceVerifyURL = chatgptIssuer + "/codex/device"

	chatgptDeviceRedirect = chatgptIssuer + "/deviceauth/callback"

	// ChatGPTDeviceLifetime is how long a code can be entered.
	ChatGPTDeviceLifetime = 15 * time.Minute

	chatgptDeviceDefaultInterval = 5 * time.Second
)

// chatgptDeviceBase and chatgptDeviceInterval are variables only so tests can
// point the flow at a local server and not wait seconds between polls.
var (
	chatgptDeviceBase     = chatgptIssuer + "/api/accounts"
	chatgptDeviceInterval time.Duration // 0: use what the issuer asks for
)

// ChatGPTDeviceForTest swaps the device endpoints' base URL and the poll
// interval, returning a function that restores both.
func ChatGPTDeviceForTest(base string, interval time.Duration) (restore func()) {
	oldBase, oldInterval := chatgptDeviceBase, chatgptDeviceInterval
	chatgptDeviceBase, chatgptDeviceInterval = base, interval
	return func() { chatgptDeviceBase, chatgptDeviceInterval = oldBase, oldInterval }
}

// ErrDeviceCodeDisabled means the issuer refused to start a device-code login
// at all: the account or workspace has not allowed it.
var ErrDeviceCodeDisabled = errors.New("device code sign-in is not enabled for this ChatGPT account — turn on “Enable device code authorization for Codex” in ChatGPT's security settings, or use the browser sign-in")

// ChatGPTDeviceCode is one device-code login in progress.
type ChatGPTDeviceCode struct {
	VerifyURL string // where the person goes
	UserCode  string // what they type there

	deviceAuthID string
	interval     time.Duration
}

// RequestChatGPTDeviceCode starts a device-code login and returns the code to show.
func RequestChatGPTDeviceCode(ctx context.Context) (*ChatGPTDeviceCode, error) {
	body, _ := json.Marshal(map[string]string{"client_id": chatgptClientID})
	status, raw, err := chatgptDevicePost(ctx, "/deviceauth/usercode", body)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, ErrDeviceCodeDisabled
	}
	if status < 200 || status > 299 {
		return nil, fmt.Errorf("device code request failed with HTTP %d", status)
	}
	var out struct {
		DeviceAuthID string          `json:"device_auth_id"`
		UserCode     string          `json:"user_code"`
		UserCodeAlt  string          `json:"usercode"`
		Interval     json.RawMessage `json:"interval"` // the issuer sends it as a string
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("device code parse: %w", err)
	}
	if out.UserCode == "" {
		out.UserCode = out.UserCodeAlt
	}
	if out.DeviceAuthID == "" || out.UserCode == "" {
		return nil, fmt.Errorf("device code answer is missing its code")
	}
	interval := chatgptDeviceDefaultInterval
	if n, err := strconv.Atoi(strings.Trim(strings.TrimSpace(string(out.Interval)), `"`)); err == nil && n > 0 {
		interval = time.Duration(n) * time.Second
	}
	if chatgptDeviceInterval > 0 {
		interval = chatgptDeviceInterval
	}
	return &ChatGPTDeviceCode{
		VerifyURL:    ChatGPTDeviceVerifyURL,
		UserCode:     out.UserCode,
		deviceAuthID: out.DeviceAuthID,
		interval:     interval,
	}, nil
}

// Wait polls until the person has entered the code, then exchanges the result
// for credentials. It gives up when ctx ends or the code's lifetime runs out.
func (d *ChatGPTDeviceCode) Wait(ctx context.Context) (*Credentials, error) {
	ctx, cancel := context.WithTimeout(ctx, ChatGPTDeviceLifetime)
	defer cancel()
	body, _ := json.Marshal(map[string]string{"device_auth_id": d.deviceAuthID, "user_code": d.UserCode})
	for {
		status, raw, err := chatgptDevicePost(ctx, "/deviceauth/token", body)
		switch {
		case err != nil && ctx.Err() != nil:
			return nil, fmt.Errorf("device code sign-in was not finished in time")
		case err != nil:
			// A dropped connection is not an answer; the next poll may get through.
		case status >= 200 && status <= 299:
			var ok struct {
				AuthorizationCode string `json:"authorization_code"`
				CodeVerifier      string `json:"code_verifier"`
			}
			if err := json.Unmarshal(raw, &ok); err != nil || ok.AuthorizationCode == "" {
				return nil, fmt.Errorf("device code answer is missing its authorization code")
			}
			return chatgptExchange(ctx, ok.AuthorizationCode, ok.CodeVerifier, chatgptDeviceRedirect)
		case status == http.StatusForbidden || status == http.StatusNotFound:
			// Not entered yet.
		default:
			return nil, fmt.Errorf("device code sign-in failed with HTTP %d", status)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("device code sign-in was not finished in time")
		case <-time.After(d.interval):
		}
	}
}

func chatgptDevicePost(ctx context.Context, path string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, chatgptDeviceBase+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, raw, nil
}
