package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// "Sign in with ChatGPT" is the authorization-code + PKCE flow the open-source
// Codex CLI runs against OpenAI's auth server. Every constant below is read
// from that CLI's source (github.com/openai/codex at 4999d81, 2026-11-29) and
// names the file it came from — none is written from memory.
const (
	// codex-rs/login/src/server.rs: DEFAULT_ISSUER, "{issuer}/oauth/authorize".
	chatgptIssuer       = "https://auth.openai.com"
	chatgptAuthorizeURL = chatgptIssuer + "/oauth/authorize"

	// codex-rs/login/src/auth/manager.rs: CLIENT_ID.
	chatgptClientID = "app_EMoamEEZ73f0CkXaXp7hrann"

	// codex-rs/login/src/server.rs: "http://127.0.0.1:{port}/auth/callback" with
	// DEFAULT_PORT 1455. The auth server only redirects to addresses on its
	// allow-list, so this is fixed: nothing of ours listens there. A person
	// signing in from another device sees the redirect fail to load and pastes
	// the address back (see ExchangeChatGPTCode).
	chatgptRedirectURI = "http://127.0.0.1:1455/auth/callback"

	// codex-rs/login/src/server.rs: build_authorize_url.
	chatgptScopes = "openid profile email offline_access api.connectors.read api.connectors.invoke"

	// ChatGPTOriginator is the client name the Codex CLI sends, both as an
	// authorize parameter and as a request header to the ChatGPT backend
	// (codex-rs/login/src/auth/default_client.rs: DEFAULT_ORIGINATOR).
	ChatGPTOriginator = "codex_cli_rs"

	// chatgptRefreshWindow is how close to expiry an access token is replaced
	// (codex-rs/login/src/auth/manager.rs:
	// CHATGPT_ACCESS_TOKEN_REFRESH_WINDOW_MINUTES).
	chatgptRefreshWindow = 5 * time.Minute

	// chatgptAuthClaim is the id_token claim holding the ChatGPT account
	// (codex-rs/login/src/token_data.rs: AuthClaims.chatgpt_account_id).
	chatgptAuthClaim = "https://api.openai.com/auth"
)

// chatgptTokenURL ("{issuer}/oauth/token" in codex-rs/login/src/server.rs, and
// REFRESH_TOKEN_URL in auth/manager.rs) is a var only so tests can point it at
// an httptest server.
var chatgptTokenURL = chatgptIssuer + "/oauth/token"

// ChatGPTTokenURLForTest swaps the ChatGPT token endpoint and returns the
// previous value — the counterpart of TokenURLForTest.
func ChatGPTTokenURLForTest(u string) string {
	old := chatgptTokenURL
	chatgptTokenURL = u
	return old
}

// CallbackError is a pasted sign-in answer that cannot be exchanged: it belongs
// to another login, the sign-in page reported a refusal, or it holds no code.
// Its text is written for the person who pasted it.
type CallbackError struct{ msg string }

func (e *CallbackError) Error() string { return e.msg }

// ChatGPTManualAuthURL builds a PKCE authorize URL for a ChatGPT subscription
// login and returns it with the verifier and state needed to finish it. As in
// AnthropicManualAuthURL the state is independent of the verifier: the state
// travels through the browser, the verifier never leaves this process.
func ChatGPTManualAuthURL() (authURL, verifier, state string, err error) {
	verifier, challenge, err := generatePKCE()
	if err != nil {
		return "", "", "", err
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", "", err
	}
	state = base64.RawURLEncoding.EncodeToString(buf)
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", chatgptClientID)
	q.Set("redirect_uri", chatgptRedirectURI)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("state", state)
	q.Set("scope", chatgptScopes)
	// Issuer-specific extras, codex-rs/login/src/server.rs: build_authorize_url.
	q.Set("id_token_add_organizations", "true")
	q.Set("codex_cli_simplified_flow", "true")
	q.Set("originator", ChatGPTOriginator)
	return chatgptAuthorizeURL + "?" + q.Encode(), verifier, state, nil
}

// ChatGPTCallbackState reads the state out of a pasted redirect address. It is
// empty for a bare code, which carries none.
func ChatGPTCallbackState(pasted string) string {
	if q, ok := callbackQuery(pasted); ok {
		return q.Get("state")
	}
	return ""
}

// callbackQuery returns the query of a pasted redirect address, however much of
// the address came along: the whole URL, one a browser shortened by dropping
// the scheme, or only the part after the "?". ok is false for a bare code.
func callbackQuery(pasted string) (url.Values, bool) {
	s := strings.TrimSpace(pasted)
	address := strings.Contains(s, "://")
	if i := strings.IndexByte(s, '#'); i >= 0 {
		s = s[:i]
	}
	if i := strings.IndexByte(s, '?'); i >= 0 {
		s, address = s[i+1:], true
	} else if address {
		s = "" // an address with no query at all
	}
	q, err := url.ParseQuery(s)
	if err != nil {
		q = url.Values{}
	}
	// Without a scheme or "?" it is a query only if it names one of the
	// callback's parameters — a code may itself contain "=".
	if !address && !q.Has("code") && !q.Has("state") && !q.Has("error") {
		return nil, false
	}
	return q, true
}

// ExchangeChatGPTCode finishes a ChatGPT login. pasted is either the bare
// authorization code or the whole address the browser was redirected to
// (http://127.0.0.1:1455/auth/callback?code=…&state=…). An address must carry
// this login's state — checked before anything else, as the CLI's own callback
// does — and a problem with it is reported as a *CallbackError without calling
// the token endpoint. A bare code has no state to check; the caller has already
// matched the login it belongs to.
func ExchangeChatGPTCode(ctx context.Context, pasted, verifier, state string) (*Credentials, error) {
	code := strings.TrimSpace(pasted)
	if q, ok := callbackQuery(pasted); ok {
		if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
			return nil, &CallbackError{"that address belongs to a different sign-in — open the sign-in link again and paste the new address"}
		}
		if e := q.Get("error"); e != "" {
			if d := q.Get("error_description"); d != "" {
				e += ": " + d
			}
			return nil, &CallbackError{"sign-in was not approved (" + e + ")"}
		}
		code = q.Get("code")
	}
	if code == "" {
		return nil, &CallbackError{"no code in what was pasted — copy the whole address from the address bar"}
	}

	return chatgptExchange(ctx, code, verifier, chatgptRedirectURI)
}

// chatgptExchange trades an authorization code for credentials. redirect must
// be the one the code was issued for: the localhost callback for the browser
// flow, the issuer's own device callback for the device-code flow.
func chatgptExchange(ctx context.Context, code, verifier, redirect string) (*Credentials, error) {
	// Form-encoded, and no state in the body: codex-rs/login/src/oauth/client.rs
	// (exchange_code) with TokenEncoding::Form from login/src/server.rs.
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", chatgptClientID)
	form.Set("code", code)
	form.Set("redirect_uri", redirect)
	form.Set("code_verifier", verifier)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, chatgptTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	out, err := chatgptTokenRequest(&http.Client{Timeout: 30 * time.Second}, req, "token exchange")
	if err != nil {
		return nil, err
	}
	if out.AccessToken == "" {
		return nil, fmt.Errorf("token exchange returned empty access token")
	}
	return &Credentials{
		Access:    out.AccessToken,
		Refresh:   out.RefreshToken,
		Expires:   chatgptExpiry(out.AccessToken, out.ExpiresIn),
		AccountID: ChatGPTAccountID(out.IDToken),
	}, nil
}

// chatgptTokens is the token endpoint's answer. The CLI reads the three tokens
// (login/src/server.rs: ExchangedTokens; auth/manager.rs: RefreshResponse, where
// each is optional); expires_in is read only as a fallback, see chatgptExpiry.
type chatgptTokens struct {
	IDToken      string `json:"id_token"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
}

func chatgptTokenRequest(client *http.Client, req *http.Request, what string) (*chatgptTokens, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 512 {
			msg = msg[:512]
		}
		return nil, fmt.Errorf("%s HTTP %d: %s", what, resp.StatusCode, msg)
	}
	var out chatgptTokens
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("%s parse: %w", what, err)
	}
	return &out, nil
}

// jwtClaims decodes the payload of a JWT without verifying its signature: the
// token came straight from the issuer over TLS and is only read for routing
// facts (account id, expiry), as codex-rs/login/src/token_data.rs does.
func jwtClaims(jwt string, into any) error {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return errors.New("auth: not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return err
	}
	return json.Unmarshal(payload, into)
}

// ChatGPTAccountID extracts the ChatGPT account id from an id_token, or ""
// when the token has none. The backend wants it on every request.
func ChatGPTAccountID(idToken string) string {
	var claims map[string]json.RawMessage
	if jwtClaims(idToken, &claims) != nil {
		return ""
	}
	var auth struct {
		AccountID string `json:"chatgpt_account_id"`
	}
	_ = json.Unmarshal(claims[chatgptAuthClaim], &auth)
	return auth.AccountID
}

// chatgptExpiry is when an access token stops being usable, in unix ms. The
// CLI trusts the token's own exp claim (token_data.rs: parse_jwt_expiration)
// and never reads expires_in; that field is honoured here only when the token
// carries no exp, and an hour is assumed when neither says.
func chatgptExpiry(access string, expiresIn int64) int64 {
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if jwtClaims(access, &claims) == nil && claims.Exp > 0 {
		return claims.Exp * 1000
	}
	if expiresIn <= 0 {
		expiresIn = 3600
	}
	return time.Now().UnixMilli() + expiresIn*1000
}

// ChatGPTTokenSource yields ChatGPT access tokens for one stored login,
// refreshing from the refresh token and persisting what comes back — the
// counterpart of AnthropicTokenSource, plus the account id the ChatGPT backend
// needs beside the token.
type ChatGPTTokenSource struct {
	store    *Store
	provider string // key in the auth file, "chatgpt"
	http     *http.Client

	mu      sync.Mutex
	access  string
	account string
	expires int64 // unix ms
}

// NewChatGPTTokenSource builds a token source over a credential Store.
func NewChatGPTTokenSource(store *Store, providerKey string) *ChatGPTTokenSource {
	return &ChatGPTTokenSource{
		store:    store,
		provider: providerKey,
		http:     &http.Client{Timeout: 45 * time.Second},
	}
}

// Token returns a valid access token, refreshing when the cached one is missing
// or inside the refresh window. A refresh may rotate the refresh token, so the
// new credentials are persisted before they are cached.
func (s *ChatGPTTokenSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	nowMs := time.Now().UnixMilli()
	window := chatgptRefreshWindow.Milliseconds()
	if s.access != "" && s.expires-nowMs > window {
		return s.access, nil
	}

	creds, err := s.store.Load(s.provider)
	if err != nil {
		return "", err
	}
	if creds.Access != "" && creds.Expires-nowMs > window {
		s.access, s.account, s.expires = creds.Access, creds.AccountID, creds.Expires
		return s.access, nil
	}
	if creds.Refresh == "" {
		return "", fmt.Errorf("auth: no refresh token for %q — sign in again", s.provider)
	}

	fresh, err := s.doRefresh(ctx, creds)
	if err != nil {
		return "", err
	}
	if err := s.store.Save(s.provider, fresh); err != nil {
		return "", fmt.Errorf("auth: persist refreshed token: %w", err)
	}
	s.access, s.account, s.expires = fresh.Access, fresh.AccountID, fresh.Expires
	return s.access, nil
}

// AccountID is the ChatGPT account the current token belongs to — the one
// stored at sign-in, or "" if the id_token named none.
func (s *ChatGPTTokenSource) AccountID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.account == "" {
		if creds, err := s.store.Load(s.provider); err == nil {
			s.account = creds.AccountID
		}
	}
	return s.account
}

func (s *ChatGPTTokenSource) doRefresh(ctx context.Context, old *Credentials) (*Credentials, error) {
	// JSON here, unlike the code exchange: codex-rs/login/src/auth/manager.rs
	// (request_chatgpt_token_refresh, TokenEncoding::Json). refresh_reason is a
	// diagnostic the CLI always sends.
	body, _ := json.Marshal(map[string]string{
		"grant_type":     "refresh_token",
		"client_id":      chatgptClientID,
		"refresh_token":  old.Refresh,
		"refresh_reason": "proactive_expiry",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, chatgptTokenURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	out, err := chatgptTokenRequest(s.http, req, "auth: chatgpt refresh")
	if err != nil {
		return nil, err
	}
	if out.AccessToken == "" {
		return nil, fmt.Errorf("auth: chatgpt refresh returned empty access token")
	}
	// Every field of the answer is optional; keep what it did not replace.
	fresh := &Credentials{
		Access:    out.AccessToken,
		Refresh:   old.Refresh,
		Expires:   chatgptExpiry(out.AccessToken, out.ExpiresIn),
		AccountID: old.AccountID,
	}
	if out.RefreshToken != "" {
		fresh.Refresh = out.RefreshToken
	}
	if id := ChatGPTAccountID(out.IDToken); id != "" {
		fresh.AccountID = id
	}
	return fresh, nil
}
