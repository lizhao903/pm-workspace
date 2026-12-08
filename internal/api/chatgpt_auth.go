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
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/lizhao903/pm-workspace/internal/domain"
)

const (
	chatGPTAuthOrigin = "https://auth.openai.com"
	chatGPTAPI        = "https://api.openai.com/v1"
	chatGPTPlanScope  = "chatgpt.tokens.use.direct"
	chatGPTClientID   = "dynamic_agent_client"
)

type chatGPTIdentity struct {
	Subject         string          `json:"sub"`
	Issuer          string          `json:"iss"`
	Email           string          `json:"email"`
	Name            string          `json:"name"`
	Nonce           string          `json:"nonce"`
	Audience        json.RawMessage `json:"aud"`
	AuthorizedParty string          `json:"azp"`
	Expires         int64           `json:"exp"`
}

type chatGPTSession struct {
	ClientID string    `json:"client_id"`
	Subject  string    `json:"subject"`
	Account  string    `json:"account"`
	Access   string    `json:"access_token,omitempty"`
	Refresh  string    `json:"refresh_token,omitempty"`
	Scope    string    `json:"scope,omitempty"`
	Expires  time.Time `json:"expires"`
}

func (s chatGPTSession) signedOut() chatGPTSession {
	return chatGPTSession{ClientID: s.ClientID, Subject: s.Subject, Account: s.Account}
}

func oauthRandom() string {
	var value [32]byte
	_, _ = rand.Read(value[:])
	return base64.RawURLEncoding.EncodeToString(value[:])
}

func chatGPTAuthorization(host, redirect, state, nonce, verifier, clientID string, reconsent bool) string {
	challenge := sha256.Sum256([]byte(verifier))
	params := url.Values{
		"client_id":             {clientID},
		"ext_agent_host_id":     {host},
		"redirect_uri":          {redirect},
		"response_type":         {"code"},
		"scope":                 {"openid profile email offline_access resource.invoke " + chatGPTPlanScope},
		"resource":              {chatGPTAPI},
		"state":                 {state},
		"nonce":                 {nonce},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"code_challenge_method": {"S256"},
	}
	if clientID == chatGPTClientID {
		params.Set("agent_name_hint", "一人之下")
	} else if reconsent {
		params.Set("prompt", "consent")
	}
	return chatGPTAuthOrigin + "/api/accounts/authorize?" + params.Encode()
}

var errChatGPTSignIn = errors.New("请在模型服务商中登录 ChatGPT 并授权使用订阅")
var errChatGPTConsent = errors.New("该账号尚未授权使用 ChatGPT 订阅。请选择继续用 ChatGPT 登录，并在授权页允许订阅使用。")
var errChatGPTCodeExpired = errors.New("ChatGPT 授权码已失效，请重新授权")

type chatGPTTokenResponse struct {
	IDToken   string  `json:"id_token"`
	Access    string  `json:"access_token"`
	Refresh   string  `json:"refresh_token"`
	Scope     *string `json:"scope"`
	Type      string  `json:"token_type"`
	ExpiresIn int     `json:"expires_in"`
	Error     string  `json:"error"`
}

func (a *chatGPTOAuth) token(ctx context.Context, form url.Values) (chatGPTTokenResponse, error) {
	form.Set("resource", chatGPTAPI)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, chatGPTAuthOrigin+"/api/accounts/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return chatGPTTokenResponse{}, errors.New("无法发起 ChatGPT 授权请求")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := a.client.Do(req)
	if err != nil {
		return chatGPTTokenResponse{}, errors.New("无法连接 ChatGPT 授权服务，请检查网络")
	}
	defer resp.Body.Close()
	var result chatGPTTokenResponse
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result)
	if resp.StatusCode != http.StatusOK {
		if form.Get("grant_type") == "authorization_code" && result.Error == "invalid_grant" {
			return chatGPTTokenResponse{}, errChatGPTCodeExpired
		}
		if form.Get("grant_type") == "refresh_token" {
			switch result.Error {
			case "invalid_grant", "invalid_refresh_token", "token_expired", "refresh_token_expired", "refresh_token_invalidated", "refresh_token_reused":
				return chatGPTTokenResponse{}, errChatGPTSignIn
			}
		}
		return chatGPTTokenResponse{}, errors.New("ChatGPT 未完成授权，请稍后重试")
	}
	if err != nil || result.Access == "" || result.ExpiresIn <= 0 || !strings.EqualFold(result.Type, "Bearer") {
		return chatGPTTokenResponse{}, errors.New("ChatGPT 返回了不完整的登录凭据")
	}
	return result, nil
}

func (t chatGPTTokenResponse) apply(session chatGPTSession) (chatGPTSession, error) {
	if t.Scope != nil {
		session.Scope = *t.Scope
	}
	if !slices.Contains(strings.Fields(session.Scope), chatGPTPlanScope) {
		return chatGPTSession{}, errChatGPTConsent
	}
	if t.Refresh != "" {
		session.Refresh = t.Refresh
	}
	if session.Refresh == "" {
		return chatGPTSession{}, errors.New("ChatGPT 没有提供可续期的授权")
	}
	session.Access = t.Access
	session.Expires = time.Now().Add(time.Duration(t.ExpiresIn) * time.Second)
	return session, nil
}

func (a *chatGPTOAuth) verifyIdentity(ctx context.Context, token, clientID, nonce string) (chatGPTIdentity, error) {
	invalid := errors.New("无法验证 ChatGPT 登录身份")
	var identity chatGPTIdentity
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return identity, invalid
	}
	var header struct {
		Alg string
		Kid string
	}
	decoded, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || json.Unmarshal(decoded, &header) != nil || header.Alg != "RS256" || header.Kid == "" {
		return identity, invalid
	}
	var keys struct {
		Keys []struct{ Kid, Kty, Use, Alg, N, E string }
	}
	if err := a.getJSON(ctx, chatGPTAuthOrigin+"/.well-known/jwks.json", "", &keys); err != nil {
		return identity, invalid
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return identity, invalid
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	verified := false
	for _, key := range keys.Keys {
		if key.Kid != header.Kid || key.Kty != "RSA" || key.Use != "" && key.Use != "sig" || key.Alg != "" && key.Alg != header.Alg {
			continue
		}
		n, nErr := base64.RawURLEncoding.DecodeString(key.N)
		e, eErr := base64.RawURLEncoding.DecodeString(key.E)
		if nErr != nil || eErr != nil || len(e) == 0 || len(e) > 4 {
			continue
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Uint64())}
		if pub.N.BitLen() >= 2048 && pub.E >= 3 && rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], signature) == nil {
			verified = true
			break
		}
	}
	decoded, err = base64.RawURLEncoding.DecodeString(parts[1])
	if !verified || err != nil || json.Unmarshal(decoded, &identity) != nil ||
		identity.Issuer != chatGPTAuthOrigin || identity.Subject == "" ||
		identity.Expires <= time.Now().Unix() || identity.Nonce != nonce ||
		!chatGPTAudience(identity.Audience, identity.AuthorizedParty, clientID) {
		return chatGPTIdentity{}, invalid
	}
	return identity, nil
}

func chatGPTAudience(raw json.RawMessage, party, clientID string) bool {
	var single string
	if json.Unmarshal(raw, &single) == nil {
		return single == clientID && (party == "" || party == clientID)
	}
	var audience []string
	return json.Unmarshal(raw, &audience) == nil && slices.Contains(audience, clientID) &&
		(party == clientID || len(audience) == 1 && party == "")
}

func (a *chatGPTOAuth) getJSON(ctx context.Context, endpoint, token string, value any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return errors.New("ChatGPT 请求地址无效")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return errors.New("无法连接 ChatGPT，请检查网络")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return errChatGPTSignIn
	}
	if resp.StatusCode == http.StatusForbidden {
		return errors.New("ChatGPT 账号或工作区未开放此权限")
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(value) != nil {
		return errors.New("无法获取 ChatGPT 服务信息，请稍后重试")
	}
	return nil
}

func (a *chatGPTOAuth) models(ctx context.Context, token string) ([]string, error) {
	var catalog struct {
		Models []struct{ Slug, Visibility string }
	}
	if err := a.getJSON(ctx, chatGPTAPI+"/models", token, &catalog); err != nil {
		return nil, err
	}
	var models []string
	for _, item := range catalog.Models {
		if item.Visibility == "list" && item.Slug != "" && !slices.Contains(models, item.Slug) {
			models = append(models, item.Slug)
		}
	}
	if len(models) == 0 {
		return nil, errors.New("该 ChatGPT 账号或工作区没有可用模型")
	}
	return models, nil
}

func (a *chatGPTOAuth) probe(ctx context.Context, token string) domain.ProviderLastTest {
	start := time.Now()
	models, err := a.models(ctx, token)
	result := domain.ProviderLastTest{OK: err == nil, Models: models, Latency: time.Since(start).Milliseconds(), At: time.Now().UTC(), Message: "连接成功"}
	if err != nil {
		result.Message = err.Error()
	}
	return result
}

func (a *chatGPTOAuth) revoke(ctx context.Context, session chatGPTSession) bool {
	if session.Refresh == "" {
		return true
	}
	var config struct {
		Revocation string `json:"revocation_endpoint"`
	}
	if a.getJSON(ctx, chatGPTAuthOrigin+"/.well-known/openid-configuration", "", &config) != nil {
		return false
	}
	endpoint, err := url.Parse(config.Revocation)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host != "auth.openai.com" || endpoint.User != nil {
		return false
	}
	body := url.Values{"token": {session.Refresh}, "token_type_hint": {"refresh_token"}, "client_id": {session.ClientID}}
	encoded := body.Encode()
	for _, delay := range []time.Duration{0, 200 * time.Millisecond, 400 * time.Millisecond} {
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return false
			case <-timer.C:
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), strings.NewReader(encoded))
		if err != nil {
			return false
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := a.client.Do(req)
		if err != nil {
			continue
		}
		resp.Body.Close()
		if resp.StatusCode < http.StatusInternalServerError {
			return resp.StatusCode == http.StatusOK
		}
	}
	return false
}
