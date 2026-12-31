package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestOAuthLoginPKCEFlowAndAtomicPersistence(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	authFile := filepath.Join(t.TempDir(), ".tinfoil", "proxy_auth.json")

	var (
		gotGrantType   string
		gotClientID    string
		gotCode        string
		gotRedirectURI string
		gotVerifier    string
	)
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST to token endpoint, got %s", r.Method)
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm failed: %v", err)
		}
		gotGrantType = r.Form.Get("grant_type")
		gotClientID = r.Form.Get("client_id")
		gotCode = r.Form.Get("code")
		gotRedirectURI = r.Form.Get("redirect_uri")
		gotVerifier = r.Form.Get("code_verifier")

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "eyJhbGciOiJFZERTQSJ9.eyJzdWIiOiJ1c2VyXzEifQ.sig1",
			"refresh_token": "rt_initial_1",
			"expires_in":    900,
			"token_type":    "Bearer",
			"scope":         oauthScopes,
		})
	}))
	defer tokenServer.Close()

	var (
		stderrBuf   bytes.Buffer
		authorizeQ  url.Values
		badRespCode int
		okRespCode  int
		okRespBody  string
		cbDone      = make(chan error, 1)
	)

	cfg := &oauthConfig{
		ClientID:     oauthClientID,
		AuthorizeURL: defaultOAuthAuthorizeURL,
		TokenURL:     tokenServer.URL,
		RevokeURL:    tokenServer.URL + "/revoke",
		Scopes:       oauthScopes,
		AuthFile:     authFile,
		HTTPClient:   tokenServer.Client(),
		Now:          func() time.Time { return now },
		Stderr:       &stderrBuf,
		LoginTimeout: 10 * time.Second,
		OpenBrowser: func(rawURL string) error {
			parsed, err := url.Parse(rawURL)
			if err != nil {
				return err
			}
			authorizeQ = parsed.Query()
			redirectURI := authorizeQ.Get("redirect_uri")
			state := authorizeQ.Get("state")

			go func() {
				// First send a mismatched state to verify it is rejected without breaking login.
				badURL := redirectURI + "?code=bad-code&state=wrong-state"
				badResp, err := http.Get(badURL)
				if err != nil {
					cbDone <- err
					return
				}
				badRespCode = badResp.StatusCode
				_ = badResp.Body.Close()

				// Now send the legitimate callback.
				goodURL := redirectURI + "?code=auth_code_123&state=" + url.QueryEscape(state)
				goodResp, err := http.Get(goodURL)
				if err != nil {
					cbDone <- err
					return
				}
				defer goodResp.Body.Close()
				bodyBytes, err := io.ReadAll(goodResp.Body)
				if err != nil {
					cbDone <- err
					return
				}
				okRespCode = goodResp.StatusCode
				okRespBody = string(bodyBytes)
				cbDone <- nil
			}()
			// Return a browser-open error to verify login still prints URL and completes.
			return errors.New("headless environment")
		},
	}

	if err := runOAuthLogin(context.Background(), cfg); err != nil {
		t.Fatalf("runOAuthLogin failed: %v", err)
	}
	if err := <-cbDone; err != nil {
		t.Fatalf("callback client failed: %v", err)
	}

	if badRespCode != http.StatusBadRequest {
		t.Fatalf("expected mismatched state to return 400, got %d", badRespCode)
	}
	if okRespCode != http.StatusOK {
		t.Fatalf("expected valid callback to return 200, got %d", okRespCode)
	}
	if !strings.Contains(okRespBody, oauthSignedInHTMLMessage) {
		t.Fatalf("expected confirmation HTML to contain %q, got %q", oauthSignedInHTMLMessage, okRespBody)
	}
	if !strings.Contains(stderrBuf.String(), defaultOAuthAuthorizeURL) {
		t.Fatalf("expected authorize URL printed to stderr, got %q", stderrBuf.String())
	}

	if authorizeQ.Get("billing") != "choose" {
		t.Fatal("login did not request a billing choice")
	}
	if authorizeQ.Get("response_type") != "code" {
		t.Fatalf("expected response_type=code, got %q", authorizeQ.Get("response_type"))
	}
	if authorizeQ.Get("client_id") != oauthClientID {
		t.Fatalf("expected client_id=%s, got %q", oauthClientID, authorizeQ.Get("client_id"))
	}
	if authorizeQ.Get("scope") != oauthScopes {
		t.Fatalf("expected scope=%q, got %q", oauthScopes, authorizeQ.Get("scope"))
	}
	if authorizeQ.Get("code_challenge_method") != "S256" {
		t.Fatalf("expected code_challenge_method=S256, got %q", authorizeQ.Get("code_challenge_method"))
	}

	if gotGrantType != "authorization_code" {
		t.Fatalf("expected grant_type=authorization_code, got %q", gotGrantType)
	}
	if gotClientID != oauthClientID {
		t.Fatalf("expected token client_id=%s, got %q", oauthClientID, gotClientID)
	}
	if gotCode != "auth_code_123" {
		t.Fatalf("expected code=auth_code_123, got %q", gotCode)
	}
	if gotRedirectURI != authorizeQ.Get("redirect_uri") {
		t.Fatalf("redirect_uri mismatch: authorize=%q token=%q", authorizeQ.Get("redirect_uri"), gotRedirectURI)
	}
	expectedChallenge := sha256.Sum256([]byte(gotVerifier))
	if base64.RawURLEncoding.EncodeToString(expectedChallenge[:]) != authorizeQ.Get("code_challenge") {
		t.Fatalf("PKCE code_verifier did not match code_challenge")
	}

	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(filepath.Dir(authFile))
		if err != nil {
			t.Fatal(err)
		}
		if perm := dirInfo.Mode().Perm(); perm != oauthDirPerm {
			t.Fatalf("expected auth dir perm %04o, got %04o", oauthDirPerm, perm)
		}
		fileInfo, err := os.Stat(authFile)
		if err != nil {
			t.Fatal(err)
		}
		if perm := fileInfo.Mode().Perm(); perm != oauthFilePerm {
			t.Fatalf("expected auth file perm %04o, got %04o", oauthFilePerm, perm)
		}
	}

	loaded, _, err := loadOAuthCredentials(authFile)
	if err != nil {
		t.Fatalf("loadOAuthCredentials failed: %v", err)
	}
	if loaded.AccessToken != "eyJhbGciOiJFZERTQSJ9.eyJzdWIiOiJ1c2VyXzEifQ.sig1" {
		t.Fatalf("unexpected access token %q", loaded.AccessToken)
	}
	if loaded.RefreshToken != "rt_initial_1" {
		t.Fatalf("unexpected refresh token %q", loaded.RefreshToken)
	}
	wantExpiry := now.Add(900 * time.Second)
	if !loaded.ExpiresAt.Equal(wantExpiry) {
		t.Fatalf("expected expires_at %v, got %v", wantExpiry, loaded.ExpiresAt)
	}
}

func TestCreditGrantUsesAndRevokesTheDedicatedKey(t *testing.T) {
	const key = "tk_test_agent_credit_grant"
	var revoked atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if r.FormValue("grant_type") != "authorization_code" || r.FormValue("billing") != "choose" {
				t.Error("unexpected credit exchange or refresh")
			}
			_ = json.NewEncoder(w).Encode(oauthTokenResponse{AccessToken: key, TokenType: "Bearer", Billing: "api_credits"})
		case "/revoke":
			revoked.Store(r.FormValue("token") == key && r.FormValue("client_id") == oauthClientID)
		default:
			t.Error("unexpected request")
		}
	}))
	defer server.Close()
	cfg := &oauthConfig{ClientID: oauthClientID, TokenURL: server.URL + "/token", RevokeURL: server.URL + "/revoke",
		AuthFile: filepath.Join(t.TempDir(), "auth.json"), HTTPClient: server.Client()}
	grant, err := exchangeAuthorizationCode(t.Context(), cfg, "code", "http://127.0.0.1/callback", "verifier")
	if err != nil {
		t.Fatal(err)
	}
	if err := saveOAuthCredentials(cfg.AuthFile, grant); err != nil {
		t.Fatal(err)
	}
	if got, err := newOAuthManager(cfg).AccessToken(t.Context()); err != nil || got != key {
		t.Fatal("the proxy did not use the authorized API key")
	}
	if err := runOAuthLogin(t.Context(), cfg); !errors.Is(err, errCreditKeyActive) {
		t.Fatal("a second login could replace the active credit key")
	}
	if err := runOAuthLogout(t.Context(), cfg); err != nil || !revoked.Load() {
		t.Fatal("logout did not revoke the connected key")
	}
}

func TestOAuthLogoutRevokesAndDeletesCredentials(t *testing.T) {
	t.Run("revokes refresh token and removes file", func(t *testing.T) {
		authFile := filepath.Join(t.TempDir(), "proxy_auth.json")
		if err := saveOAuthCredentials(authFile, &storedOAuthCredentials{
			AccessToken:  "eyJhbGciOiJFZERTQSJ9.eyJzdWIiOiJ1In0.sig",
			RefreshToken: "rt_to_revoke",
			ExpiresAt:    time.Now().Add(10 * time.Minute).UTC(),
		}); err != nil {
			t.Fatal(err)
		}

		var gotClientID, gotToken string
		revokeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			gotClientID = r.Form.Get("client_id")
			gotToken = r.Form.Get("token")
			w.WriteHeader(http.StatusOK)
		}))
		defer revokeServer.Close()

		cfg := &oauthConfig{
			ClientID:   oauthClientID,
			RevokeURL:  revokeServer.URL,
			AuthFile:   authFile,
			HTTPClient: revokeServer.Client(),
		}
		if err := runOAuthLogout(context.Background(), cfg); err != nil {
			t.Fatalf("runOAuthLogout failed: %v", err)
		}
		if gotClientID != oauthClientID || gotToken != "rt_to_revoke" {
			t.Fatalf("unexpected revoke payload: client_id=%q token=%q", gotClientID, gotToken)
		}
		if _, err := os.Stat(authFile); !os.IsNotExist(err) {
			t.Fatalf("expected auth file to be deleted, stat err = %v", err)
		}
	})

	t.Run("still removes file when revoke fails", func(t *testing.T) {
		authFile := filepath.Join(t.TempDir(), "proxy_auth.json")
		if err := saveOAuthCredentials(authFile, &storedOAuthCredentials{
			AccessToken:  "eyJhbGciOiJFZERTQSJ9.eyJzdWIiOiJ1In0.sig",
			RefreshToken: "rt_fail_revoke",
			ExpiresAt:    time.Now().Add(10 * time.Minute).UTC(),
		}); err != nil {
			t.Fatal(err)
		}

		revokeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer revokeServer.Close()

		cfg := &oauthConfig{
			ClientID:   oauthClientID,
			RevokeURL:  revokeServer.URL,
			AuthFile:   authFile,
			HTTPClient: revokeServer.Client(),
		}
		if err := runOAuthLogout(context.Background(), cfg); err != nil {
			t.Fatalf("runOAuthLogout should succeed best-effort, got %v", err)
		}
		if _, err := os.Stat(authFile); !os.IsNotExist(err) {
			t.Fatalf("expected auth file to be deleted despite revoke error, stat err = %v", err)
		}
	})
}

func TestOAuthStatusCommandAndEnvOverride(t *testing.T) {
	authFile := filepath.Join(t.TempDir(), "custom_auth.json")
	t.Setenv(oauthAuthFileEnv, authFile)

	resolved, err := oauthAuthFilePath()
	if err != nil {
		t.Fatal(err)
	}
	if resolved != authFile {
		t.Fatalf("expected env override path %q, got %q", authFile, resolved)
	}

	cfg, err := defaultOAuthConfig()
	if err != nil {
		t.Fatal(err)
	}
	signedOut := readOAuthStatus(cfg)
	if signedOut.SignedIn || signedOut.AuthFile != authFile || signedOut.ExpiresAt != "" {
		t.Fatalf("unexpected signed-out status: %+v", signedOut)
	}

	expiresAt := time.Date(2026, 12, 25, 13, 0, 0, 0, time.UTC)
	if err := saveOAuthCredentials(authFile, &storedOAuthCredentials{
		AccessToken:  "eyJhbGciOiJFZERTQSJ9.eyJzdWIiOiJ1In0.sig",
		RefreshToken: "rt_valid",
		ExpiresAt:    expiresAt,
	}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	statusCmd.SetOut(&out)
	statusJSONOutput = true
	t.Cleanup(func() {
		statusCmd.SetOut(nil)
		statusJSONOutput = false
	})
	if err := statusCmd.RunE(statusCmd, nil); err != nil {
		t.Fatalf("statusCmd.RunE failed: %v", err)
	}
	var parsed oauthAuthStatus
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("decoding status --json output failed: %v", err)
	}
	if !parsed.SignedIn || parsed.ExpiresAt != "2026-12-25T13:00:00Z" || parsed.AuthFile != authFile {
		t.Fatalf("unexpected JSON status: %+v", parsed)
	}
}

func TestOAuthManagerProactiveRefreshRotationAndConcurrency(t *testing.T) {
	authFile := filepath.Join(t.TempDir(), "proxy_auth.json")
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	// Within 2-minute refresh margin (90 seconds left).
	if err := saveOAuthCredentials(authFile, &storedOAuthCredentials{
		AccessToken:  "eyJold.payload.sig",
		RefreshToken: "rt_1",
		ExpiresAt:    now.Add(90 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}

	var refreshCalls atomic.Int32
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls := refreshCalls.Add(1)
		_ = r.ParseForm()
		if r.Form.Get("grant_type") != "refresh_token" {
			t.Errorf("expected grant_type=refresh_token, got %q", r.Form.Get("grant_type"))
		}
		if r.Form.Get("client_id") != oauthClientID {
			t.Errorf("expected client_id=%s, got %q", oauthClientID, r.Form.Get("client_id"))
		}
		if r.Form.Get("refresh_token") != "rt_1" {
			t.Errorf("expected refresh_token=rt_1, got %q", r.Form.Get("refresh_token"))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "eyJrotated.payload.sig",
			"refresh_token": "rt_2",
			"expires_in":    900,
			"token_type":    "Bearer",
			"calls":         calls,
		})
	}))
	defer tokenServer.Close()

	mgr := newOAuthManager(&oauthConfig{
		ClientID:   oauthClientID,
		TokenURL:   tokenServer.URL,
		AuthFile:   authFile,
		HTTPClient: tokenServer.Client(),
		Now:        func() time.Time { return now },
	})

	const concurrency = 8
	managers := []*oauthManager{mgr, newOAuthManager(mgr.cfg)}
	var wg sync.WaitGroup
	tokens := make([]string, concurrency)
	errs := make([]error, concurrency)
	for i := range concurrency {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tokens[idx], errs[idx] = managers[idx%len(managers)].AccessToken(context.Background())
		}(i)
	}
	wg.Wait()

	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("expected concurrent refreshes to serialize into 1 token call, got %d", got)
	}
	for i := range concurrency {
		if errs[i] != nil {
			t.Fatalf("caller %d got error: %v", i, errs[i])
		}
		if tokens[i] != "eyJrotated.payload.sig" {
			t.Fatalf("caller %d got token %q, want rotated token", i, tokens[i])
		}
	}

	persisted, _, err := loadOAuthCredentials(authFile)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.RefreshToken != "rt_2" || persisted.AccessToken != "eyJrotated.payload.sig" {
		t.Fatalf("expected rotated credentials persisted to disk, got %+v", persisted)
	}

	// Second call while still fresh (>2m remaining) must not trigger another refresh.
	tok, err := mgr.AccessToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if tok != "eyJrotated.payload.sig" || refreshCalls.Load() != 1 {
		t.Fatalf("expected cached token without refresh, tok=%q calls=%d", tok, refreshCalls.Load())
	}
}

func TestOAuthManagerReloadsCredentialsUpdatedOnDisk(t *testing.T) {
	authFile := filepath.Join(t.TempDir(), "proxy_auth.json")
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	mgr := newOAuthManager(&oauthConfig{
		ClientID: oauthClientID,
		AuthFile: authFile,
		Now:      func() time.Time { return now },
	})

	// Starts signed out.
	if _, err := mgr.AccessToken(context.Background()); !errors.Is(err, errNotSignedIn) {
		t.Fatalf("expected errNotSignedIn before login, got %v", err)
	}

	// Simulate `tinfoil-proxy login` writing credentials while proxy is running.
	if err := saveOAuthCredentials(authFile, &storedOAuthCredentials{
		AccessToken:  "eyJfirst.login.token",
		RefreshToken: "rt_a",
		ExpiresAt:    now.Add(15 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	got, err := mgr.AccessToken(context.Background())
	if err != nil || got != "eyJfirst.login.token" {
		t.Fatalf("expected reloaded token after login, got %q err=%v", got, err)
	}

	// Simulate a fresh login replacing the file atomically (same size / same second).
	if err := saveOAuthCredentials(authFile, &storedOAuthCredentials{
		AccessToken:  "eyJsecnd.login.token",
		RefreshToken: "rt_b",
		ExpiresAt:    now.Add(15 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	got, err = mgr.AccessToken(context.Background())
	if err != nil || got != "eyJsecnd.login.token" {
		t.Fatalf("expected reloaded token after re-login, got %q err=%v", got, err)
	}

	// Simulate `tinfoil-proxy logout` removing the file while proxy is running.
	if err := removeOAuthCredentials(authFile); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.AccessToken(context.Background()); !errors.Is(err, errNotSignedIn) {
		t.Fatalf("expected errNotSignedIn after logout, got %v", err)
	}
}

func TestProxyOAuthRefreshRateLimit429(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	resetsAt := "2026-12-25T15:00:00Z"

	for _, tc := range []struct {
		name           string
		serverRetryHdr string
		wantRetryAfter string
	}{
		{name: "uses Retry-After header from controlplane", serverRetryHdr: "1800", wantRetryAfter: "1800"},
		{name: "derives Retry-After from resets_at when header absent", serverRetryHdr: "", wantRetryAfter: "10800"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authFile := filepath.Join(t.TempDir(), "proxy_auth.json")
			if err := saveOAuthCredentials(authFile, &storedOAuthCredentials{
				AccessToken:  "eyJexpiring.payload.sig",
				RefreshToken: "rt_capped",
				ExpiresAt:    now.Add(30 * time.Second),
			}); err != nil {
				t.Fatal(err)
			}

			tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.serverRetryHdr != "" {
					w.Header().Set("Retry-After", tc.serverRetryHdr)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":             "temporarily_unavailable",
					"code":              "HOURLY_LIMIT_REACHED",
					"error_description": "usage limit reached, please try again later",
					"resets_at":         resetsAt,
				})
			}))
			defer tokenServer.Close()

			mgr := newOAuthManager(&oauthConfig{
				ClientID:   oauthClientID,
				TokenURL:   tokenServer.URL,
				AuthFile:   authFile,
				HTTPClient: tokenServer.Client(),
				Now:        func() time.Time { return now },
			})

			upstreamCalled := false
			handler := withOAuthInjection(mgr, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				upstreamCalled = true
				w.WriteHeader(http.StatusOK)
			}))

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "http://127.0.0.1:3301/v1/chat/completions", nil))

			if upstreamCalled {
				t.Fatal("expected upstream not to be called on 429 refresh refusal")
			}
			if rec.Code != http.StatusTooManyRequests {
				t.Fatalf("expected 429, got %d", rec.Code)
			}
			if got := rec.Header().Get("Retry-After"); got != tc.wantRetryAfter {
				t.Fatalf("expected Retry-After %q, got %q", tc.wantRetryAfter, got)
			}
			var envelope openAIErrorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
				t.Fatalf("expected JSON OpenAI error body, got %q (%v)", rec.Body.String(), err)
			}
			if envelope.Error.Type != "rate_limit_error" || envelope.Error.ResetsAt != resetsAt {
				t.Fatalf("unexpected OpenAI 429 error payload: %+v", envelope)
			}
			if !strings.Contains(envelope.Error.Message, resetsAt) {
				t.Fatalf("expected error message to mention reset time %q, got %q", resetsAt, envelope.Error.Message)
			}
			// Credentials must NOT be deleted on 429.
			if _, err := os.Stat(authFile); err != nil {
				t.Fatalf("expected auth file to remain intact after 429, stat err = %v", err)
			}
		})
	}
}

func TestProxyOAuthRefreshInvalidGrantClearsCredentialsAndReturns401(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	authFile := filepath.Join(t.TempDir(), "proxy_auth.json")
	if err := saveOAuthCredentials(authFile, &storedOAuthCredentials{
		AccessToken:  "eyJexpired.payload.sig",
		RefreshToken: "rt_revoked",
		ExpiresAt:    now.Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	var tokenCalls atomic.Int32
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tokenCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":             "invalid_grant",
			"error_description": "refresh token has been revoked",
		})
	}))
	defer tokenServer.Close()

	mgr := newOAuthManager(&oauthConfig{
		ClientID:   oauthClientID,
		TokenURL:   tokenServer.URL,
		AuthFile:   authFile,
		HTTPClient: tokenServer.Client(),
		Now:        func() time.Time { return now },
	})

	var upstreamAuth string
	var upstreamCalls int
	handler := withOAuthInjection(mgr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls++
		upstreamAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "http://127.0.0.1:3301/v1/chat/completions", nil))

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on invalid_grant, got %d", rec.Code)
	}
	var envelope openAIErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("expected JSON OpenAI error body, got %q (%v)", rec.Body.String(), err)
	}
	if envelope.Error.Type != "authentication_error" || envelope.Error.Code != "invalid_grant" {
		t.Fatalf("unexpected 401 error payload: %+v", envelope)
	}
	if !strings.Contains(envelope.Error.Message, "tinfoil-proxy login") {
		t.Fatalf("expected error message to tell user to run tinfoil-proxy login, got %q", envelope.Error.Message)
	}
	if _, err := os.Stat(authFile); !os.IsNotExist(err) {
		t.Fatalf("expected stale auth file to be deleted on invalid_grant, stat err = %v", err)
	}
	if upstreamCalls != 0 {
		t.Fatalf("expected upstream not to be called on invalid_grant, got %d calls", upstreamCalls)
	}

	// Next request sees no credentials file and passes through untouched without hitting token endpoint again.
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:3301/v1/models", nil)
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || upstreamCalls != 1 || upstreamAuth != "" {
		t.Fatalf("expected subsequent request to pass through signed out, status=%d calls=%d auth=%q", rec2.Code, upstreamCalls, upstreamAuth)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("expected no second refresh attempt after clearing stale file, got %d", tokenCalls.Load())
	}
}

func TestProxyOAuthAuthInjectionBehavior(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	storedToken := "eyJhbGciOiJFZERTQSJ9.eyJzdWIiOiJzdWJzY3JpYmVyIn0.proxysig"
	hermesJWT := "eyJhbGciOiJFZERTQSJ9.eyJzdWIiOiJoZXJtZXMifQ.hermessig"

	t.Run("signed in preserves explicit credentials and injects for missing or placeholders", func(t *testing.T) {
		authFile := filepath.Join(t.TempDir(), "proxy_auth.json")
		if err := saveOAuthCredentials(authFile, &storedOAuthCredentials{
			AccessToken:  storedToken,
			RefreshToken: "rt_ok",
			ExpiresAt:    now.Add(15 * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}

		mgr := newOAuthManager(&oauthConfig{
			ClientID: oauthClientID,
			AuthFile: authFile,
			Now:      func() time.Time { return now },
		})

		cases := []struct {
			name         string
			incomingAuth string
			wantAuth     string
		}{
			{name: "no header", incomingAuth: "", wantAuth: "Bearer " + storedToken},
			{name: "empty bearer", incomingAuth: "Bearer ", wantAuth: "Bearer " + storedToken},
			{name: "tinfoil placeholder", incomingAuth: "Bearer tinfoil", wantAuth: "Bearer " + storedToken},
			{name: "proxy placeholder", incomingAuth: "Bearer proxy", wantAuth: "Bearer " + storedToken},
			{name: "dummy key", incomingAuth: "Bearer sk-dummy-1234", wantAuth: "Bearer " + storedToken},
			{name: "malformed jwt with one dot", incomingAuth: "Bearer eyJfoo.bar", wantAuth: "Bearer " + storedToken},
			{name: "explicit tf_ key preserved", incomingAuth: "Bearer tf_customer_key_123", wantAuth: "Bearer tf_customer_key_123"},
			{name: "explicit tk_ key preserved", incomingAuth: "Bearer tk_customer_key_123", wantAuth: "Bearer tk_customer_key_123"},
			{name: "case-insensitive bearer tf_ key preserved", incomingAuth: "bearer tf_customer_key_123", wantAuth: "bearer tf_customer_key_123"},
			{name: "hermes 3-segment JWT preserved", incomingAuth: "Bearer " + hermesJWT, wantAuth: "Bearer " + hermesJWT},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var gotAuth string
				reloading := newReloadingUpstream(&upstream{
					host: "router.tinfoil.sh",
					transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						gotAuth = req.Header.Get("Authorization")
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{}`)),
						}, nil
					}),
				}, nil)
				handler := withOAuthInjection(mgr, newReverseProxy(reloading, nil))

				req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:3301/v1/chat/completions", strings.NewReader(`{}`))
				if tc.incomingAuth != "" {
					req.Header.Set("Authorization", tc.incomingAuth)
				}
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)

				if rec.Code != http.StatusOK {
					t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
				}
				if gotAuth != tc.wantAuth {
					t.Fatalf("upstream Authorization = %q, want %q", gotAuth, tc.wantAuth)
				}
			})
		}
	})

	t.Run("signed out passes every request through unchanged", func(t *testing.T) {
		authFile := filepath.Join(t.TempDir(), "missing_auth.json")
		mgr := newOAuthManager(&oauthConfig{
			ClientID: oauthClientID,
			AuthFile: authFile,
			Now:      func() time.Time { return now },
		})

		for _, incoming := range []string{"", "Bearer tinfoil", "Bearer tf_key", "Bearer " + hermesJWT} {
			var gotAuth string
			reloading := newReloadingUpstream(&upstream{
				host: "router.tinfoil.sh",
				transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					gotAuth = req.Header.Get("Authorization")
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{}`)),
					}, nil
				}),
			}, nil)
			handler := withOAuthInjection(mgr, newReverseProxy(reloading, nil))

			req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:3301/v1/models", nil)
			if incoming != "" {
				req.Header.Set("Authorization", incoming)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d", rec.Code)
			}
			if gotAuth != incoming {
				t.Fatalf("expected signed-out request header %q to pass through unchanged, got %q", incoming, gotAuth)
			}
		}
	})
}

func TestProxyOAuthRefreshesAndReplaysOnTokenExpired401(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	authFile := filepath.Join(t.TempDir(), "proxy_auth.json")
	if err := saveOAuthCredentials(authFile, &storedOAuthCredentials{
		AccessToken:  "eyJstale.payload.sig",
		RefreshToken: "rt_active",
		ExpiresAt:    now.Add(10 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	var refreshCalls atomic.Int32
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		if got := r.Form.Get("refresh_token"); got != "rt_active" {
			t.Errorf("refresh_token = %q, want rt_active", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "eyJfresh.payload.sig",
			"refresh_token": "rt_next",
			"expires_in":    900,
			"token_type":    "Bearer",
		})
	}))
	defer tokenServer.Close()

	mgr := newOAuthManager(&oauthConfig{
		ClientID:   oauthClientID,
		TokenURL:   tokenServer.URL,
		AuthFile:   authFile,
		HTTPClient: tokenServer.Client(),
		Now:        func() time.Time { return now },
	})

	const payload = `{"model":"gpt-oss-120b","messages":[{"role":"user","content":"hi"}]}`
	var seenAuth, seenBodies []string
	reloading := newReloadingUpstream(&upstream{
		host: "router.tinfoil.sh",
		transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			raw, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			seenAuth = append(seenAuth, req.Header.Get("Authorization"))
			seenBodies = append(seenBodies, string(raw))
			if len(seenAuth) == 1 {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": {"application/json"}, "X-Stale-Attempt": {"1"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"Access token expired. Refresh your session and retry.","type":"authentication_error","code":"token_expired"}}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"ok"}`)),
			}, nil
		}),
	}, nil)
	handler := withOAuthInjection(mgr, newReverseProxy(reloading, nil))

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:3301/v1/chat/completions", strings.NewReader(payload))
	req.Header.Set("Authorization", "Bearer tinfoil")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK || rec.Body.String() != `{"id":"ok"}` {
		t.Fatalf("expected replayed 200 ok, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Stale-Attempt") != "" {
		t.Fatalf("stale 401 header leaked into replayed response: %v", rec.Header())
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("refreshCalls = %d, want 1", refreshCalls.Load())
	}
	if len(seenAuth) != 2 || seenAuth[0] != "Bearer eyJstale.payload.sig" || seenAuth[1] != "Bearer eyJfresh.payload.sig" {
		t.Fatalf("seenAuth = %v", seenAuth)
	}
	if len(seenBodies) != 2 || seenBodies[0] != payload || seenBodies[1] != payload {
		t.Fatalf("seenBodies = %v", seenBodies)
	}
}

func TestIsDefaultRouterTarget(t *testing.T) {
	cases := []struct {
		name   string
		host   string
		config []byte
		pin    pin
		want   bool
	}{
		{name: "default flags", want: true},
		{name: "explicit router repo", pin: pin{Repo: defaultEnclaveRepo}, want: true},
		{name: "explicit router project", pin: pin{Project: defaultEnclaveRepo}, want: true},
		{name: "custom host disables oauth", host: "custom-enclave.example.com", want: false},
		{name: "custom config disables oauth", config: []byte(`{"cvm-version":"1"}`), want: false},
		{name: "custom repo disables oauth", pin: pin{Repo: "example/other"}, want: false},
		{name: "custom project disables oauth", pin: pin{Project: "example/other"}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDefaultRouterTarget(tc.host, tc.config, tc.pin); got != tc.want {
				t.Fatalf("isDefaultRouterTarget = %v, want %v", got, tc.want)
			}
		})
	}
}
