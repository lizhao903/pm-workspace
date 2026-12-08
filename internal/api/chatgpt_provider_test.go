// powered by dsh - https://github.com/deepseek-ai/deepseek-harness

package api

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lizhao903/pm-workspace/internal/store/sqlite"
	"github.com/lizhao903/pm-workspace/internal/vault"
)

type chatGPTFakeTransport func(*http.Request) (*http.Response, error)

func (f chatGPTFakeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testChatGPTIDToken(t *testing.T, key *rsa.PrivateKey, client, nonce string) string {
	t.Helper()
	claims, err := json.Marshal(map[string]any{
		"iss": chatGPTAuthOrigin, "aud": client, "nonce": nonce, "sub": "fake-sub",
		"email": "example@example.test", "exp": time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	body := b64([]byte(`{"alg":"RS256","kid":"fake"}`)) + "." + b64(claims)
	digest := sha256.Sum256([]byte(body))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return body + "." + b64(sig)
}

func TestChatGPTProviderOAuth(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "workbench.db")
	st, err := sqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	v, _, err := vault.Open(ctx, path, vault.KeyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	if _, err := st.AttachVault(ctx, v); err != nil {
		t.Fatal(err)
	}
	s := New(st, Options{})
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	const clientID = "oaiapp_fake"
	var expectedAuthorization atomic.Value
	var refreshCount atomic.Int32
	var revokeCount atomic.Int32
	var revoked atomic.Bool
	var nextToken atomic.Value
	nextToken.Store("fake-access-1")
	s.chatGPT.client.Transport = chatGPTFakeTransport(func(req *http.Request) (*http.Response, error) {
		reply := func(body string) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		switch req.URL.String() {
		case chatGPTAuthOrigin + "/api/accounts/oauth/token":
			if err := req.ParseForm(); err != nil {
				t.Error(err)
			}
			if req.Form.Get("client_id") != clientID || req.Form.Get("resource") != chatGPTAPI {
				t.Error("token request used the wrong registration or resource")
			}
			if req.Form.Get("grant_type") == "refresh_token" {
				refreshCount.Add(1)
				if req.Form.Get("refresh_token") != "fake-refresh-1" {
					t.Error("wrong original refresh token")
				}
				nextToken.Store("fake-access-2")
				return reply(`{"access_token":"fake-access-2","refresh_token":"fake-refresh-2","expires_in":3600,"token_type":"Bearer"}`)
			}
			authQuery := expectedAuthorization.Load().(url.Values)
			digest := sha256.Sum256([]byte(req.Form.Get("code_verifier")))
			if req.Form.Get("redirect_uri") != authQuery.Get("redirect_uri") ||
				base64.RawURLEncoding.EncodeToString(digest[:]) != authQuery.Get("code_challenge") {
				t.Error("invalid code exchange parameters")
			}
			switch req.Form.Get("code") {
			case "expired-code":
				return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`))}, nil
			case "fake-code":
			default:
				t.Error("unexpected authorization code")
			}
			token := testChatGPTIDToken(t, key, clientID, authQuery.Get("nonce"))
			return reply(fmt.Sprintf(`{"id_token":%q,"access_token":"fake-access-1","refresh_token":"fake-refresh-1","expires_in":3600,"token_type":"Bearer","scope":%q}`, token, chatGPTPlanScope))
		case chatGPTAuthOrigin + "/.well-known/jwks.json":
			enc := base64.RawURLEncoding.EncodeToString
			return reply(fmt.Sprintf(`{"keys":[{"kty":"RSA","kid":"fake","n":%q,"e":%q}]}`, enc(key.N.Bytes()), enc(big.NewInt(int64(key.E)).Bytes())))
		case chatGPTAPI + "/models":
			if req.Header.Get("Authorization") != "Bearer "+nextToken.Load().(string) {
				t.Error("model list did not use the ChatGPT access token")
			}
			return reply(`{"models":[{"slug":"hidden","visibility":"hidden"},{"slug":"gpt-fake","visibility":"list"},{"slug":"gpt-other","visibility":"list"}]}`)
		case chatGPTAuthOrigin + "/.well-known/openid-configuration":
			return reply(`{"revocation_endpoint":"https://auth.openai.com/mock-revoke"}`)
		case chatGPTAuthOrigin + "/mock-revoke":
			if err := req.ParseForm(); err != nil {
				t.Error(err)
			}
			if revokeCount.Add(1) == 1 {
				return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			revoked.Store(req.Form.Get("token") == "fake-refresh-2" && req.Form.Get("client_id") == clientID)
			return reply("")
		default:
			t.Errorf("unexpected provider URL: %s", req.URL)
			return nil, fmt.Errorf("unexpected URL")
		}
	})

	request := func(method, endpoint, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1:7777"+endpoint, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:50125"
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("%s %s: %d %s", method, endpoint, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), "fake-access") || strings.Contains(w.Body.String(), "fake-refresh") || strings.Contains(w.Body.String(), "id_token") {
			t.Fatalf("credentials leaked in %s", endpoint)
		}
		return w
	}
	base := "/api/agent-providers/chatgpt/oauth"
	start := dataObj(t, request("POST", base, `{"name":"ChatGPT 本机"}`))
	status := base + "/" + start["id"].(string)
	authURL, err := url.Parse(start["authorization_url"].(string))
	if err != nil {
		t.Fatal(err)
	}
	authQuery := authURL.Query()
	expectedAuthorization.Store(authQuery)
	redirect := authQuery.Get("redirect_uri")
	if authQuery.Get("client_id") != chatGPTClientID || authQuery.Get("agent_name_hint") != "一人之下" ||
		!strings.HasPrefix(redirect, "http://127.0.0.1:") || !strings.HasSuffix(redirect, "/auth/callback") {
		t.Fatalf("unexpected authorization URL: %s", authURL)
	}
	if state := dataObj(t, request("GET", status, ""))["status"]; state != "pending" {
		t.Fatalf("status = %v", state)
	}

	browser := &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	callback := func(state, code, returnedClient string, want int) *http.Response {
		t.Helper()
		resp, err := browser.Get(redirect + "?" + url.Values{"state": {state}, "client_id": {returnedClient}, "code": {code}}.Encode())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("callback status = %d, want %d", resp.StatusCode, want)
		}
		return resp
	}
	callback("invalid-state", "fake-code", clientID, 400)
	retry, err := callback(authQuery.Get("state"), "expired-code", clientID, 303).Location()
	if err != nil {
		t.Fatal(err)
	}
	retryQuery := retry.Query()
	if retryQuery.Get("client_id") != clientID || retryQuery.Has("agent_name_hint") || retryQuery.Get("redirect_uri") != redirect ||
		retryQuery.Get("state") == authQuery.Get("state") || retryQuery.Get("nonce") == authQuery.Get("nonce") ||
		retryQuery.Get("code_challenge") == authQuery.Get("code_challenge") {
		t.Fatal("authorization retry did not reuse the issued ID with fresh proof values")
	}
	if pending := dataObj(t, request("GET", status, "")); pending["status"] != "pending" || pending["authorization_url"] != retry.String() {
		t.Fatalf("authorization retry was not available in the workbench: %v", pending)
	}
	expectedAuthorization.Store(retryQuery)
	callback(retryQuery.Get("state"), "fake-code", "", 200)
	connected := dataObj(t, request("GET", status, ""))
	if connected["status"] != "connected" {
		t.Fatalf("login result: %v", connected)
	}
	p := connected["provider"].(map[string]any)
	if p["kind"] != "chatgpt" || p["model"] != "gpt-fake" || p["oauth_connected"] != true || p["has_api_key"] != false {
		t.Fatalf("unexpected provider: %v", p)
	}
	id := p["id"].(string)
	providerPath := "/api/agent-providers/" + id
	if apiKey, err := st.ProviderAPIKey(ctx, id); err != nil || apiKey != "" {
		t.Fatal("API Key route exposed an OAuth credential")
	}
	secrets, err := v.List(ctx)
	if err != nil || len(secrets) != 1 || secrets[0].Hint != "ChatGPT OAuth" {
		t.Fatalf("unexpected vault metadata: %v %v", secrets, err)
	}

	// Concurrent requests that each received a 401 with the old token rotate only once.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if got, err := s.chatGPT.accessToken(ctx, id, "fake-access-1"); got != "fake-access-2" || err != nil {
				t.Errorf("token refresh error: %v", err)
			}
		})
	}
	wg.Wait()
	if got := refreshCount.Load(); got != 1 {
		t.Fatalf("refresh count = %d", got)
	}
	if checked := dataObj(t, request("POST", providerPath+"/test", "{}")); checked["ok"] != true {
		t.Fatalf("catalog probe failed: %v", checked)
	}
	if disconnected := dataObj(t, request("POST", providerPath+"/chatgpt/sign-out", "{}")); disconnected["oauth_connected"] == true ||
		disconnected["warning"] != nil || !revoked.Load() || revokeCount.Load() != 2 {
		t.Fatal("ChatGPT session was not revoked and cleared")
	}
	session, _, err := s.chatGPT.session(ctx, id)
	if err != nil || session.ClientID != clientID || session.Access != "" || session.Refresh != "" {
		t.Fatal("sign-out did not preserve only the registration")
	}
	restart := dataObj(t, request("POST", base, fmt.Sprintf(`{"provider_id":%q}`, id)))
	restartURL, err := url.Parse(restart["authorization_url"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if q := restartURL.Query(); q.Get("client_id") != clientID || q.Get("ext_agent_host_id") != authQuery.Get("ext_agent_host_id") || q.Has("agent_name_hint") {
		t.Fatal("reconnect should reuse the issued registration and host ID")
	}
	request("DELETE", base+"/"+restart["id"].(string), "")
}
