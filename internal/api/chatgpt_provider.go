// powered by dsh - https://github.com/deepseek-ai/deepseek-harness

package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/lizhao903/pm-workspace/internal/agent"
	"github.com/lizhao903/pm-workspace/internal/domain"
)

const chatGPTAttemptLifetime = 8 * time.Minute

type ChatGPTStore interface {
	AgentSetting(context.Context, string) (json.RawMessage, error)
	SetAgentSetting(context.Context, string, json.RawMessage) error
	CreateChatGPTProvider(context.Context, string, string, string, *domain.ProviderLastTest) (*domain.AgentProvider, error)
	ChatGPTCredentials(context.Context, string) (string, string, error)
	ReplaceChatGPTCredentials(context.Context, string, string, string, string, bool, *domain.ProviderLastTest) error
}

type chatGPTOAuth struct {
	store  ChatGPTStore
	client *http.Client

	// Serialize credential changes so simultaneous requests cannot rotate the same refresh token.
	credentials sync.Mutex
	attemptsMu  sync.Mutex
	attempts    map[string]*chatGPTAttempt
}

type chatGPTLoginResult struct {
	Status           string                `json:"status"`
	Message          string                `json:"message,omitempty"`
	Provider         *domain.AgentProvider `json:"provider,omitempty"`
	AuthorizationURL string                `json:"authorization_url,omitempty"`
}

type chatGPTAttempt struct {
	mu            sync.Mutex
	claimed       bool
	closeListener func() error
	result        chatGPTLoginResult
}

func newChatGPTOAuth(st ChatGPTStore) *chatGPTOAuth {
	return &chatGPTOAuth{
		store: st, attempts: make(map[string]*chatGPTAttempt),
		client: &http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
}

func (a *chatGPTOAuth) hostID(ctx context.Context) (string, error) {
	const key = "chatgpt_oauth_host_id"
	a.credentials.Lock()
	defer a.credentials.Unlock()
	raw, err := a.store.AgentSetting(ctx, key)
	if err != nil {
		return "", err
	}
	var id string
	if json.Unmarshal(raw, &id) == nil && id != "" {
		return id, nil
	}
	id = "urn:uuid:" + uuid.NewString()
	raw, _ = json.Marshal(id)
	return id, a.store.SetAgentSetting(ctx, key, raw)
}

func (a *chatGPTOAuth) session(ctx context.Context, id string) (chatGPTSession, string, error) {
	if a.store == nil {
		return chatGPTSession{}, "", errChatGPTSignIn
	}
	raw, revision, err := a.store.ChatGPTCredentials(ctx, id)
	if raw == "" || err != nil {
		return chatGPTSession{}, revision, err
	}
	var session chatGPTSession
	if json.Unmarshal([]byte(raw), &session) != nil {
		return chatGPTSession{}, revision, errChatGPTSignIn
	}
	return session, revision, nil
}

func (a *chatGPTOAuth) saveSession(ctx context.Context, id, revision string, value chatGPTSession, result *domain.ProviderLastTest) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	// A successful refresh can invalidate the old token even if the caller disconnects.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer cancel()
	return a.store.ReplaceChatGPTCredentials(saveCtx, id, revision, value.Account, string(raw), value.Access != "", result)
}

func (a *chatGPTOAuth) accessToken(ctx context.Context, id, rejected string) (string, error) {
	a.credentials.Lock()
	defer a.credentials.Unlock()
	session, revision, err := a.session(ctx, id)
	if err != nil {
		return "", err
	}
	if session.Access == "" || session.Refresh == "" {
		return "", errChatGPTSignIn
	}
	if session.Access != rejected && time.Until(session.Expires) > time.Minute {
		return session.Access, nil
	}
	token, err := a.token(ctx, url.Values{
		"grant_type": {"refresh_token"}, "client_id": {session.ClientID}, "refresh_token": {session.Refresh},
	})
	if errors.Is(err, errChatGPTSignIn) {
		if saveErr := a.saveSession(ctx, id, revision, session.signedOut(), nil); saveErr != nil {
			return "", saveErr
		}
	}
	if err != nil {
		return "", err
	}
	refreshed, err := token.apply(session)
	if err != nil {
		if saveErr := a.saveSession(ctx, id, revision, session.signedOut(), nil); saveErr != nil {
			return "", saveErr
		}
		return "", err
	}
	if err := a.saveSession(ctx, id, revision, refreshed, nil); err != nil {
		return "", err
	}
	return refreshed.Access, nil
}

func (s *Server) checkLocalChatGPT(w http.ResponseWriter, r *http.Request) bool {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(host)
	publicOrigin := strings.TrimRight(s.opt.PublicURL, "/")
	publicURL, _ := url.Parse(publicOrigin)
	configuredHost := publicURL != nil && publicURL.Host != "" && strings.EqualFold(r.Host, publicURL.Host)
	if ip != nil && ip.IsLoopback() && (configuredHost || chatGPTLoopbackHost(r.Host)) &&
		chatGPTLocalOrigin(r, publicOrigin) {
		if s.chatGPT.store != nil {
			w.Header().Set("Cache-Control", "no-store")
			return true
		}
		s.fail(w, r, validationf("此工作台实例未启用 ChatGPT 凭据存储"))
		return false
	}
	http.Error(w, "ChatGPT 登录仅支持在本机工作台发起", http.StatusForbidden)
	return false
}

func chatGPTLoopbackHost(host string) bool {
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return strings.EqualFold(host, "localhost") || ip != nil && ip.IsLoopback()
}

func chatGPTLocalOrigin(r *http.Request, publicOrigin string) bool {
	fetchSite := r.Header.Get("Sec-Fetch-Site")
	if fetchSite == "cross-site" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" || origin == publicOrigin || origin == "http://"+r.Host || origin == "https://"+r.Host {
		return true
	}
	// A local development proxy can change the request Host while preserving the browser's Origin.
	parsed, err := url.Parse(origin)
	return fetchSite == "same-origin" && err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") &&
		chatGPTLoopbackHost(parsed.Host) && chatGPTLoopbackHost(r.Host)
}

func (s *Server) handleStartChatGPT(w http.ResponseWriter, r *http.Request) {
	if !s.checkLocalChatGPT(w, r) {
		return
	}
	var input struct {
		Name       string `json:"name"`
		ProviderID string `json:"provider_id"`
	}
	if err := decodeBody(r, &input); err != nil {
		s.fail(w, r, err)
		return
	}
	input.Name = strings.TrimSpace(input.Name)
	if input.Name == "" {
		input.Name = "ChatGPT"
	}
	if len([]rune(input.Name)) > 100 {
		s.fail(w, r, validationf("服务商名称最多 100 个字符"))
		return
	}
	host, err := s.chatGPT.hostID(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var previous chatGPTSession
	if input.ProviderID != "" {
		previous, _, err = s.chatGPT.session(r.Context(), input.ProviderID)
		if err != nil {
			s.fail(w, r, err)
			return
		}
	}
	id, state, nonce, verifier := oauthRandom(), oauthRandom(), oauthRandom(), oauthRandom()
	clientID := previous.ClientID
	if clientID == "" {
		clientID = chatGPTClientID
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		s.fail(w, r, validationf("无法启动本机 ChatGPT 登录回调"))
		return
	}
	attempt := &chatGPTAttempt{result: chatGPTLoginResult{Status: "pending"}}
	s.chatGPT.attemptsMu.Lock()
	if len(s.chatGPT.attempts) >= 16 {
		s.chatGPT.attemptsMu.Unlock()
		listener.Close()
		s.fail(w, r, validationf("登录请求过多，请稍后再试"))
		return
	}
	s.chatGPT.attempts[id] = attempt
	s.chatGPT.attemptsMu.Unlock()

	redirect := "http://" + listener.Addr().String() + "/auth/callback"
	reconsent := previous.ClientID != "" && previous.Access == ""
	authorizationURL := chatGPTAuthorization(host, redirect, state, nonce, verifier, clientID, reconsent)
	retried := false
	mux := http.NewServeMux()
	callback := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	attempt.mu.Lock()
	attempt.closeListener = listener.Close
	attempt.mu.Unlock()
	auditRequest := r.Clone(context.WithoutCancel(r.Context()))
	mux.HandleFunc("GET /auth/callback", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		q := r.URL.Query()
		attempt.mu.Lock()
		if r.Host != listener.Addr().String() || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
			attempt.mu.Unlock()
			http.Error(w, "登录请求无效，请从工作台重新打开授权页面。", http.StatusBadRequest)
			return
		}
		if attempt.claimed {
			attempt.mu.Unlock()
			http.Error(w, "这次登录请求已处理，请返回工作台。", http.StatusConflict)
			return
		}
		attempt.claimed = true
		attempt.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 45*time.Second)
		defer cancel()
		provider, err := s.finishChatGPT(ctx, q, input.Name, input.ProviderID, clientID, previous.Subject, redirect, nonce, verifier)
		if errors.Is(err, errChatGPTCodeExpired) && !retried {
			attempt.mu.Lock()
			retried = true
			if clientID == chatGPTClientID {
				// finishChatGPT validated the issued client ID before exchanging the code.
				clientID = q.Get("client_id")
			}
			state, nonce, verifier = oauthRandom(), oauthRandom(), oauthRandom()
			retryURL := chatGPTAuthorization(host, redirect, state, nonce, verifier, clientID, reconsent)
			attempt.result = chatGPTLoginResult{Status: "pending", AuthorizationURL: retryURL}
			attempt.claimed = false
			attempt.mu.Unlock()
			http.Redirect(w, r, retryURL, http.StatusSeeOther)
			return
		}
		result := chatGPTLoginResult{Status: "connected", Provider: provider}
		if err != nil {
			result = chatGPTLoginResult{Status: "failed", Message: err.Error()}
		} else {
			if !provider.OAuthConnected {
				result.Status, result.Message = "needs_consent", errChatGPTConsent.Error()
			}
			s.auditConfig(auditRequest.WithContext(ctx), "oauth_connect", "agent_provider", provider.ID, "登录 ChatGPT", providerDetail(provider))
		}
		attempt.mu.Lock()
		attempt.result = result
		attempt.mu.Unlock()
		if err != nil {
			fmt.Fprintln(w, "ChatGPT 未连接，请返回工作台查看原因。")
		} else if provider.OAuthConnected {
			fmt.Fprintln(w, "ChatGPT 已连接，可以关闭此页面并返回工作台。")
		} else {
			fmt.Fprintln(w, "ChatGPT 已登录，请返回工作台查看订阅授权状态。")
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = callback.Shutdown(ctx)
		}()
	})
	go func() { _ = callback.Serve(listener) }()
	time.AfterFunc(chatGPTAttemptLifetime, func() {
		_ = callback.Close()
		s.chatGPT.attemptsMu.Lock()
		delete(s.chatGPT.attempts, id)
		s.chatGPT.attemptsMu.Unlock()
	})
	respondData(w, http.StatusOK, map[string]string{
		"id": id, "authorization_url": authorizationURL,
	})
}

func (s *Server) finishChatGPT(ctx context.Context, q url.Values, name, id, clientID, subject, redirect, nonce, verifier string) (*domain.AgentProvider, error) {
	if q.Get("error") != "" || q.Get("code") == "" {
		return nil, errors.New("ChatGPT 授权未完成，可以重新发起登录")
	}
	issued := q.Get("client_id")
	if clientID == chatGPTClientID {
		if issued == "" || issued == chatGPTClientID || len(issued) > 256 {
			return nil, errors.New("ChatGPT 没有返回可用的应用注册")
		}
		clientID = issued
	} else if issued != "" && clientID != issued {
		return nil, errors.New("ChatGPT 登录返回了另一个应用注册")
	}
	s.chatGPT.credentials.Lock()
	defer s.chatGPT.credentials.Unlock()
	token, err := s.chatGPT.token(ctx, url.Values{
		"grant_type": {"authorization_code"}, "client_id": {clientID}, "code": {q.Get("code")},
		"code_verifier": {verifier}, "redirect_uri": {redirect},
	})
	if err != nil {
		return nil, err
	}
	identity, err := s.chatGPT.verifyIdentity(ctx, token.IDToken, clientID, nonce)
	if err != nil {
		return nil, err
	}
	if subject != "" && subject != identity.Subject {
		return nil, errors.New("请使用此服务商原来的 ChatGPT 账号登录")
	}
	account := strings.TrimSpace(identity.Email)
	if account == "" {
		account = strings.TrimSpace(identity.Name)
	}
	if account == "" {
		account = "ChatGPT"
	}
	registration := chatGPTSession{ClientID: clientID, Subject: identity.Subject, Account: account}
	value, err := token.apply(registration)
	var result *domain.ProviderLastTest
	switch {
	case errors.Is(err, errChatGPTConsent):
		value = registration
	case err != nil:
		return nil, err
	default:
		check := s.chatGPT.probe(ctx, value.Access)
		result = &check
	}

	saveError := errors.New("工作台无法保存 ChatGPT 授权，请稍后重试")
	if id == "" {
		raw, _ := json.Marshal(value)
		provider, err := s.chatGPT.store.CreateChatGPTProvider(ctx, name, account, string(raw), result)
		if err != nil {
			return nil, saveError
		}
		return provider, nil
	}
	current, revision, err := s.chatGPT.session(ctx, id)
	if err != nil || current.ClientID != "" && current.ClientID != clientID {
		return nil, saveError
	}
	if err := s.chatGPT.saveSession(ctx, id, revision, value, result); err != nil {
		return nil, saveError
	}
	provider, err := s.st.GetProvider(ctx, id)
	if err != nil {
		return nil, saveError
	}
	return provider, nil
}

func (s *Server) handleChatGPTStatus(w http.ResponseWriter, r *http.Request) {
	if !s.checkLocalChatGPT(w, r) {
		return
	}
	s.chatGPT.attemptsMu.Lock()
	attempt := s.chatGPT.attempts[r.PathValue("attempt")]
	s.chatGPT.attemptsMu.Unlock()
	if attempt == nil {
		respondData(w, http.StatusOK, chatGPTLoginResult{Status: "failed", Message: "登录请求已过期，请重新登录"})
		return
	}
	attempt.mu.Lock()
	result := attempt.result
	attempt.mu.Unlock()
	respondData(w, http.StatusOK, result)
}

func (s *Server) handleCancelChatGPT(w http.ResponseWriter, r *http.Request) {
	if !s.checkLocalChatGPT(w, r) {
		return
	}
	id := r.PathValue("attempt")
	s.chatGPT.attemptsMu.Lock()
	defer s.chatGPT.attemptsMu.Unlock()
	attempt := s.chatGPT.attempts[id]
	if attempt == nil {
		respondData(w, http.StatusOK, nil)
		return
	}
	attempt.mu.Lock()
	defer attempt.mu.Unlock()
	if attempt.claimed {
		s.fail(w, r, domain.ErrConflict)
		return
	}
	attempt.claimed = true
	if attempt.closeListener != nil {
		_ = attempt.closeListener()
	}
	delete(s.chatGPT.attempts, id)
	respondData(w, http.StatusOK, nil)
}

const chatGPTRevocationWarning = "工作台已清除本地凭据，但未能确认 OpenAI 已撤销远程授权。你可以在 ChatGPT 设置中断开此应用。"

func (s *Server) signOutChatGPT(ctx context.Context, id string) (string, error) {
	s.chatGPT.credentials.Lock()
	defer s.chatGPT.credentials.Unlock()
	session, revision, err := s.chatGPT.session(ctx, id)
	if err != nil || session.Access == "" && session.Refresh == "" {
		return "", err
	}
	revokeCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	revoked := s.chatGPT.revoke(revokeCtx, session)
	cancel()
	if err := s.chatGPT.saveSession(ctx, id, revision, session.signedOut(), nil); err != nil {
		return "", err
	}
	if !revoked {
		return chatGPTRevocationWarning, nil
	}
	return "", nil
}

func (s *Server) handleChatGPTSignOut(w http.ResponseWriter, r *http.Request) {
	if !s.checkLocalChatGPT(w, r) {
		return
	}
	id := r.PathValue("id")
	warning, err := s.signOutChatGPT(r.Context(), id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	provider, err := s.st.GetProvider(r.Context(), id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.auditConfig(r, "oauth_disconnect", "agent_provider", id, "断开 ChatGPT 订阅", providerDetail(provider))
	respondData(w, http.StatusOK, struct {
		*domain.AgentProvider
		Warning string `json:"warning,omitempty"`
	}{provider, warning})
}

func (s *Server) providerChat(ctx context.Context, provider *domain.AgentProvider) (agent.Chat, error) {
	if provider.Kind == domain.ProviderChatGPT {
		if provider.NeedsChatGPTLogin() {
			return nil, validationf("%s", errChatGPTSignIn.Error())
		}
		return agent.NewChatGPT(provider.ID, s.chatGPT.accessToken), nil
	}
	key, err := s.st.ProviderAPIKey(ctx, provider.ID)
	if err != nil {
		return nil, err
	}
	chat, err := agent.New(provider.Kind, provider.BaseURL, key)
	if err != nil {
		return nil, validationf("%v", err)
	}
	return chat, nil
}
