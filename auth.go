package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gofrs/flock"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
)

const (
	oauthClientID            = "oauthc_tinfoil_proxy"
	defaultOAuthAuthorizeURL = "https://dash.tinfoil.sh/oauth/authorize"
	defaultOAuthTokenURL     = "https://api.tinfoil.sh/oauth/token"
	defaultOAuthRevokeURL    = "https://api.tinfoil.sh/oauth/revoke"
	oauthScopes              = "inference:api offline_access"
	oauthBillingChoice       = "choose"
	oauthBillingCredits      = "api_credits"
	oauthCallbackPath        = "/oauth/callback"
	oauthCallbackBindAddr    = "127.0.0.1:0"

	oauthAuthorizeURLEnv = "TINFOIL_OAUTH_AUTHORIZE_URL"
	oauthTokenURLEnv     = "TINFOIL_OAUTH_TOKEN_URL"
	oauthRevokeURLEnv    = "TINFOIL_OAUTH_REVOKE_URL"
	oauthAuthFileEnv     = "TINFOIL_PROXY_AUTH_FILE"
	oauthAuthFileName    = "proxy_auth.json"
	oauthTempFilePattern = ".proxy_auth.*.tmp"
	oauthLockSuffix      = ".lock"

	oauthRefreshMargin           = 2 * time.Minute
	oauthLoginTimeout            = 5 * time.Minute
	oauthHTTPTimeout             = 30 * time.Second
	oauthCallbackShutdownTimeout = 5 * time.Second
	oauthMaxErrorBodyBytes       = 64 << 10
	oauthRandomTokenBytes        = 32
	oauthDirPerm                 = 0o700
	oauthFilePerm                = 0o600

	oauthGrantTypeAuthorizationCode = "authorization_code"
	oauthGrantTypeRefreshToken      = "refresh_token"
	oauthCodeChallengeMethodS256    = "S256"
	oauthErrorInvalidGrant          = "invalid_grant"
	oauthErrorTokenExpired          = "token_expired"

	tinfoilAPIKeyPrefixTF = "tf_"
	tinfoilAPIKeyPrefixTK = "tk_"
	jwtPrefix             = "eyJ"
	jwtDotCount           = 2

	oauthSignedInHTMLMessage = "Signed in to Tinfoil. You can close this tab and return to Tinfoil Proxy."
)

var (
	errNotSignedIn     = errors.New("not signed in to Tinfoil")
	errCreditKeyActive = errors.New("an API credit key is already connected; run `tinfoil-proxy logout` before signing in again")

	statusJSONOutput bool
)

type storedOAuthCredentials struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresAt    time.Time `json:"expires_at"`
	TokenType    string    `json:"token_type,omitempty"`
	Scope        string    `json:"scope,omitempty"`
}

type oauthTokenResponse struct {
	Billing      string `json:"billing"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	TokenType    string `json:"token_type"`
	Scope        string `json:"scope"`
}

type oauthErrorResponse struct {
	Error            string `json:"error"`
	Code             string `json:"code"`
	ErrorDescription string `json:"error_description"`
	Limit            string `json:"limit"`
	ResetsAt         string `json:"resets_at"`
}

type oauthRateLimitError struct {
	ResetsAt   string
	RetryAfter string
	Limit      string
	Message    string
}

func (e *oauthRateLimitError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.ResetsAt != "" {
		return fmt.Sprintf("Tinfoil subscription usage limit reached; resets at %s", e.ResetsAt)
	}
	return "Tinfoil subscription usage limit reached"
}

type oauthInvalidGrantError struct {
	Description string
}

func (e *oauthInvalidGrantError) Error() string {
	if e.Description != "" {
		return fmt.Sprintf("OAuth grant rejected (%s)", e.Description)
	}
	return "OAuth grant rejected"
}

type oauthAuthStatus struct {
	SignedIn  bool   `json:"signed_in"`
	ExpiresAt string `json:"expires_at,omitempty"`
	AuthFile  string `json:"auth_file"`
}

type openAIErrorEnvelope struct {
	Error openAIErrorDetail `json:"error"`
}

type openAIErrorDetail struct {
	Message  string `json:"message"`
	Type     string `json:"type"`
	Code     string `json:"code,omitempty"`
	ResetsAt string `json:"resets_at,omitempty"`
}

type oauthConfig struct {
	ClientID     string
	AuthorizeURL string
	TokenURL     string
	RevokeURL    string
	Scopes       string
	AuthFile     string
	HTTPClient   *http.Client
	Now          func() time.Time
	OpenBrowser  func(string) error
	Stderr       io.Writer
	LoginTimeout time.Duration
}

func (c *oauthConfig) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *oauthConfig) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: oauthHTTPTimeout}
}

func (c *oauthConfig) httpTimeout() time.Duration {
	if c.HTTPClient != nil && c.HTTPClient.Timeout > 0 {
		return c.HTTPClient.Timeout
	}
	return oauthHTTPTimeout
}

func (c *oauthConfig) stderr() io.Writer {
	if c.Stderr != nil {
		return c.Stderr
	}
	return os.Stderr
}

func (c *oauthConfig) loginTimeout() time.Duration {
	if c.LoginTimeout > 0 {
		return c.LoginTimeout
	}
	return oauthLoginTimeout
}

func (c *oauthConfig) openBrowser(targetURL string) error {
	if c.OpenBrowser != nil {
		return c.OpenBrowser(targetURL)
	}
	return openBrowserURL(targetURL)
}

func envOrDefault(key, fallback string) string {
	if val, ok := os.LookupEnv(key); ok {
		if trimmed := strings.TrimSpace(val); trimmed != "" {
			return trimmed
		}
	}
	return fallback
}

func oauthAuthFilePath() (string, error) {
	if override, ok := os.LookupEnv(oauthAuthFileEnv); ok {
		if trimmed := strings.TrimSpace(override); trimmed != "" {
			return trimmed, nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", errors.New("could not determine home directory for auth credentials")
	}
	return filepath.Join(home, userCacheSecretDirName, oauthAuthFileName), nil
}

func defaultOAuthConfig() (*oauthConfig, error) {
	authFile, err := oauthAuthFilePath()
	if err != nil {
		return nil, err
	}
	return &oauthConfig{
		ClientID:     oauthClientID,
		AuthorizeURL: envOrDefault(oauthAuthorizeURLEnv, defaultOAuthAuthorizeURL),
		TokenURL:     envOrDefault(oauthTokenURLEnv, defaultOAuthTokenURL),
		RevokeURL:    envOrDefault(oauthRevokeURLEnv, defaultOAuthRevokeURL),
		Scopes:       oauthScopes,
		AuthFile:     authFile,
		HTTPClient:   &http.Client{Timeout: oauthHTTPTimeout},
		Now:          time.Now,
		OpenBrowser:  openBrowserURL,
		Stderr:       os.Stderr,
		LoginTimeout: oauthLoginTimeout,
	}, nil
}

func generateRandomToken() (string, error) {
	var b [oauthRandomTokenBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func pkceChallengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func saveOAuthCredentials(path string, creds *storedOAuthCredentials) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, oauthDirPerm); err != nil {
		return fmt.Errorf("creating auth directory: %w", err)
	}
	data, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding auth credentials: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, oauthTempFilePattern)
	if err != nil {
		return fmt.Errorf("creating temporary auth file: %w", err)
	}
	tmpName := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(oauthFilePerm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("setting auth file permissions: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("writing auth credentials: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("syncing auth credentials: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing temporary auth file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("saving auth credentials: %w", err)
	}
	renamed = true
	return nil
}

func loadOAuthCredentials(path string) (*storedOAuthCredentials, os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, errNotSignedIn
		}
		return nil, nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, errNotSignedIn
		}
		return nil, nil, err
	}
	var creds storedOAuthCredentials
	if err := json.Unmarshal(data, &creds); err != nil {
		return nil, nil, fmt.Errorf("parsing auth credentials: %w", err)
	}
	if creds.AccessToken == "" && creds.RefreshToken == "" {
		return nil, nil, errNotSignedIn
	}
	return &creds, info, nil
}

func removeOAuthCredentials(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func openBrowserURL(targetURL string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", targetURL)
	case "linux":
		cmd = exec.Command("xdg-open", targetURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL)
	default:
		return fmt.Errorf("unsupported operating system %q for opening browser", runtime.GOOS)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func buildAuthorizeURL(cfg *oauthConfig, redirectURI, state, challenge string) (string, error) {
	parsed, err := url.Parse(cfg.AuthorizeURL)
	if err != nil {
		return "", fmt.Errorf("invalid authorize URL: %w", err)
	}
	query := parsed.Query()
	query.Set("response_type", "code")
	query.Set("billing", oauthBillingChoice)
	query.Set("client_id", cfg.ClientID)
	query.Set("redirect_uri", redirectURI)
	query.Set("scope", cfg.Scopes)
	query.Set("state", state)
	query.Set("code_challenge", challenge)
	query.Set("code_challenge_method", oauthCodeChallengeMethodS256)
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

func renderOAuthCallbackHTML(title, message string) string {
	return fmt.Sprintf(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <title>%s</title>
  <style>
    body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif; margin: 0; padding: 48px 24px; background: #eef3f3; color: #061820; text-align: center; }
    .card { max-width: 440px; margin: 0 auto; background: #ffffff; border-radius: 12px; padding: 28px 24px; box-shadow: 0 2px 12px rgba(6, 24, 32, 0.08); }
    h1 { font-size: 18px; margin: 0 0 10px; }
    p { font-size: 14px; line-height: 1.5; margin: 0; color: rgba(6, 24, 32, 0.75); }
  </style>
</head>
<body>
  <div class="card">
    <h1>%s</h1>
    <p>%s</p>
  </div>
</body>
</html>
`, html.EscapeString(title), html.EscapeString(title), html.EscapeString(message))
}

func writeCallbackHTML(w http.ResponseWriter, statusCode int, title, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(statusCode)
	_, _ = io.WriteString(w, renderOAuthCallbackHTML(title, message))
}

// The CLI and menu-bar app share a credential file. Lock a separate inode because saves replace the file.
func lockOAuthCredentials(path string) (*flock.Flock, error) {
	if err := os.MkdirAll(filepath.Dir(path), oauthDirPerm); err != nil {
		return nil, err
	}
	lock := flock.New(path+oauthLockSuffix, flock.SetPermissions(oauthFilePerm))
	if err := lock.Lock(); err != nil {
		return nil, fmt.Errorf("locking Tinfoil credentials: %w", err)
	}
	return lock, nil
}

func checkLoginAvailable(cfg *oauthConfig) error {
	current, _, err := loadOAuthCredentials(cfg.AuthFile)
	if errors.Is(err, errNotSignedIn) {
		return nil
	}
	if err != nil {
		return err
	}
	if strings.HasPrefix(current.AccessToken, tinfoilAPIKeyPrefixTK) &&
		(current.ExpiresAt.IsZero() || cfg.now().Before(current.ExpiresAt)) {
		return errCreditKeyActive
	}
	return nil
}

func runOAuthLogin(ctx context.Context, cfg *oauthConfig) error {
	if err := checkLoginAvailable(cfg); err != nil {
		return err
	}
	verifier, err := generateRandomToken()
	if err != nil {
		return fmt.Errorf("generating PKCE verifier: %w", err)
	}
	state, err := generateRandomToken()
	if err != nil {
		return fmt.Errorf("generating OAuth state: %w", err)
	}
	challenge := pkceChallengeS256(verifier)

	listener, err := net.Listen("tcp", oauthCallbackBindAddr)
	if err != nil {
		return fmt.Errorf("starting local OAuth callback server: %w", err)
	}
	defer listener.Close()

	redirectURI := fmt.Sprintf("http://%s%s", listener.Addr().String(), oauthCallbackPath)
	authorizeURL, err := buildAuthorizeURL(cfg, redirectURI, state, challenge)
	if err != nil {
		return err
	}

	loginCtx, cancel := context.WithTimeout(ctx, cfg.loginTimeout())
	defer cancel()

	resultCh := make(chan error, 1)
	var handled atomic.Bool
	var finishOnce sync.Once
	finish := func(err error) {
		finishOnce.Do(func() {
			resultCh <- err
		})
	}

	mux := http.NewServeMux()
	mux.HandleFunc(oauthCallbackPath, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		query := r.URL.Query()
		gotState := query.Get("state")
		if len(gotState) != len(state) || subtle.ConstantTimeCompare([]byte(gotState), []byte(state)) != 1 {
			writeCallbackHTML(w, http.StatusBadRequest, "Sign-in failed", "Invalid OAuth state parameter. Return to Tinfoil Proxy and try again.")
			return
		}
		if !handled.CompareAndSwap(false, true) {
			writeCallbackHTML(w, http.StatusOK, "Signed in to Tinfoil", oauthSignedInHTMLMessage)
			return
		}
		if errCode := query.Get("error"); errCode != "" {
			desc := query.Get("error_description")
			msg := errCode
			if desc != "" {
				msg = fmt.Sprintf("%s: %s", errCode, desc)
			}
			writeCallbackHTML(w, http.StatusBadRequest, "Sign-in failed", msg)
			finish(fmt.Errorf("authorization failed: %s", msg))
			return
		}
		code := query.Get("code")
		if code == "" {
			writeCallbackHTML(w, http.StatusBadRequest, "Sign-in failed", "Missing authorization code.")
			finish(errors.New("authorization callback missing code"))
			return
		}

		lock, err := lockOAuthCredentials(cfg.AuthFile)
		if err == nil {
			defer lock.Close()
			err = checkLoginAvailable(cfg)
		}
		if err != nil {
			writeCallbackHTML(w, http.StatusConflict, "Sign-in failed", "Check your Tinfoil Proxy sign-in and try again.")
			finish(err)
			return
		}
		creds, exchangeErr := exchangeAuthorizationCode(loginCtx, cfg, code, redirectURI, verifier)
		if exchangeErr != nil {
			writeCallbackHTML(w, http.StatusBadGateway, "Sign-in failed", "Could not complete sign-in with Tinfoil. Return to Tinfoil Proxy and try again.")
			finish(exchangeErr)
			return
		}
		if saveErr := saveOAuthCredentials(cfg.AuthFile, creds); saveErr != nil {
			if strings.HasPrefix(creds.AccessToken, tinfoilAPIKeyPrefixTK) {
				if err := revokeOAuthToken(loginCtx, cfg, creds.AccessToken); err != nil {
					saveErr = fmt.Errorf("%w; revoke the new key in the Tinfoil Dashboard", saveErr)
				}
			}
			writeCallbackHTML(w, http.StatusInternalServerError, "Sign-in failed", "Could not save credentials locally.")
			finish(saveErr)
			return
		}

		writeCallbackHTML(w, http.StatusOK, "Signed in to Tinfoil", oauthSignedInHTMLMessage)
		finish(nil)
	})

	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: httpReadHeaderTimeout,
	}
	serverErrCh := make(chan error, 1)
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErrCh <- err
		}
	}()
	defer func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), oauthCallbackShutdownTimeout)
		defer shutdownCancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	stderr := cfg.stderr()
	fmt.Fprintf(stderr, "Opening browser to sign in to Tinfoil...\nIf the browser does not open automatically, visit:\n%s\n", authorizeURL)
	if err := cfg.openBrowser(authorizeURL); err != nil {
		fmt.Fprintf(stderr, "Could not open browser automatically (%v). Open the URL above to continue.\n", err)
	}

	select {
	case err := <-resultCh:
		if err == nil {
			fmt.Fprintln(stderr, "Signed in to Tinfoil.")
		}
		return err
	case err := <-serverErrCh:
		return fmt.Errorf("local OAuth callback server failed: %w", err)
	case <-loginCtx.Done():
		if errors.Is(loginCtx.Err(), context.DeadlineExceeded) {
			return errors.New("timed out waiting for Tinfoil sign-in")
		}
		return loginCtx.Err()
	}
}

func exchangeAuthorizationCode(ctx context.Context, cfg *oauthConfig, code, redirectURI, verifier string) (*storedOAuthCredentials, error) {
	form := url.Values{}
	form.Set("grant_type", oauthGrantTypeAuthorizationCode)
	form.Set("billing", oauthBillingChoice)
	form.Set("client_id", cfg.ClientID)
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("code_verifier", verifier)
	return requestOAuthToken(ctx, cfg, form, "")
}

func refreshOAuthToken(ctx context.Context, cfg *oauthConfig, refreshToken string) (*storedOAuthCredentials, error) {
	form := url.Values{}
	form.Set("grant_type", oauthGrantTypeRefreshToken)
	form.Set("client_id", cfg.ClientID)
	form.Set("refresh_token", refreshToken)
	return requestOAuthToken(ctx, cfg, form, refreshToken)
}

func requestOAuthToken(ctx context.Context, cfg *oauthConfig, form url.Values, previousRefreshToken string) (*storedOAuthCredentials, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("building OAuth token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := cfg.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("calling OAuth token endpoint: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, oauthMaxErrorBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("reading OAuth token response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, parseOAuthTokenError(resp.StatusCode, resp.Header, body, cfg.now())
	}

	var tokenResp oauthTokenResponse
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return nil, fmt.Errorf("decoding OAuth token response: %w", err)
	}
	if tokenResp.AccessToken == "" {
		return nil, errors.New("OAuth token response missing access_token")
	}
	isKey := strings.HasPrefix(tokenResp.AccessToken, tinfoilAPIKeyPrefixTK)
	if isKey || tokenResp.Billing == oauthBillingCredits {
		if !isKey || tokenResp.Billing != oauthBillingCredits || tokenResp.RefreshToken != "" ||
			previousRefreshToken != "" || tokenResp.ExpiresIn < 0 || !strings.EqualFold(tokenResp.TokenType, "Bearer") {
			return nil, errors.New("invalid Tinfoil API credit grant")
		}
	}

	refreshToken := tokenResp.RefreshToken
	if refreshToken == "" {
		refreshToken = previousRefreshToken
	}

	var expiresAt time.Time
	if tokenResp.ExpiresIn > 0 {
		expiresAt = cfg.now().UTC().Add(time.Duration(tokenResp.ExpiresIn) * time.Second)
	}

	return &storedOAuthCredentials{
		AccessToken:  tokenResp.AccessToken,
		RefreshToken: refreshToken,
		ExpiresAt:    expiresAt,
		TokenType:    tokenResp.TokenType,
		Scope:        tokenResp.Scope,
	}, nil
}

func parseOAuthTokenError(statusCode int, header http.Header, body []byte, now time.Time) error {
	var errResp oauthErrorResponse
	_ = json.Unmarshal(body, &errResp)

	if statusCode == http.StatusTooManyRequests {
		retryAfter := strings.TrimSpace(header.Get("Retry-After"))
		if retryAfter == "" && errResp.ResetsAt != "" {
			if resetTime, err := parseResetTime(errResp.ResetsAt); err == nil && resetTime.After(now) {
				secs := int64(math.Ceil(resetTime.Sub(now).Seconds()))
				if secs < 1 {
					secs = 1
				}
				retryAfter = strconv.FormatInt(secs, 10)
			}
		}
		return &oauthRateLimitError{
			ResetsAt:   errResp.ResetsAt,
			RetryAfter: retryAfter,
			Limit:      errResp.Limit,
			Message:    errResp.ErrorDescription,
		}
	}

	if errResp.Error == oauthErrorInvalidGrant {
		return &oauthInvalidGrantError{Description: errResp.ErrorDescription}
	}

	if errResp.Error != "" {
		if errResp.ErrorDescription != "" {
			return fmt.Errorf("OAuth token error (%d %s): %s", statusCode, errResp.Error, errResp.ErrorDescription)
		}
		return fmt.Errorf("OAuth token error (%d %s)", statusCode, errResp.Error)
	}
	return fmt.Errorf("OAuth token endpoint returned status %d", statusCode)
}

func parseResetTime(raw string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, raw)
}

func runOAuthLogout(ctx context.Context, cfg *oauthConfig) error {
	lock, err := lockOAuthCredentials(cfg.AuthFile)
	if err != nil {
		return err
	}
	defer lock.Close()
	creds, _, err := loadOAuthCredentials(cfg.AuthFile)
	if err != nil && !errors.Is(err, errNotSignedIn) {
		log.WithError(err).Debug("could not read stored OAuth credentials before logout")
	}

	if creds != nil && cfg.RevokeURL != "" {
		token := creds.RefreshToken
		if token == "" && strings.HasPrefix(creds.AccessToken, tinfoilAPIKeyPrefixTK) {
			token = creds.AccessToken
		}
		if token != "" {
			if revokeErr := revokeOAuthToken(ctx, cfg, token); revokeErr != nil {
				log.WithError(revokeErr).Warn("best-effort OAuth token revocation failed")
			}
		}
	}

	if err := removeOAuthCredentials(cfg.AuthFile); err != nil {
		return fmt.Errorf("removing auth credentials: %w", err)
	}
	return nil
}

func revokeOAuthToken(ctx context.Context, cfg *oauthConfig, token string) error {
	form := url.Values{}
	form.Set("client_id", cfg.ClientID)
	form.Set("token", token)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.RevokeURL, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := cfg.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, oauthMaxErrorBodyBytes))
	if resp.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("revoke endpoint returned status %d", resp.StatusCode)
	}
	return nil
}

func readOAuthStatus(cfg *oauthConfig) oauthAuthStatus {
	status := oauthAuthStatus{
		AuthFile: cfg.AuthFile,
	}
	creds, _, err := loadOAuthCredentials(cfg.AuthFile)
	if err != nil {
		return status
	}
	if creds.RefreshToken == "" && !creds.ExpiresAt.IsZero() && !cfg.now().Before(creds.ExpiresAt) {
		return status
	}
	status.SignedIn = true
	if !creds.ExpiresAt.IsZero() {
		status.ExpiresAt = creds.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return status
}

type oauthManager struct {
	cfg *oauthConfig

	mu        sync.Mutex
	cached    *storedOAuthCredentials
	lastInfo  os.FileInfo
	hasCached bool
}

func newOAuthManager(cfg *oauthConfig) *oauthManager {
	return &oauthManager{cfg: cfg}
}

func (c *storedOAuthCredentials) usableWithoutRefresh(now time.Time) bool {
	if c.AccessToken == "" {
		return false
	}
	if c.RefreshToken == "" {
		return c.ExpiresAt.IsZero() || now.Before(c.ExpiresAt)
	}
	return now.Add(oauthRefreshMargin).Before(c.ExpiresAt)
}

func (m *oauthManager) AccessToken(_ context.Context) (string, error) {
	return m.accessToken("")
}

func (m *oauthManager) RefreshRejectedToken(rejected string) (string, error) {
	return m.accessToken(rejected)
}

func (m *oauthManager) accessToken(rejected string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	usable := func(now time.Time) bool {
		return m.cached.usableWithoutRefresh(now) && (rejected == "" || m.cached.AccessToken != rejected)
	}

	if err := m.syncFromDiskLocked(); err != nil {
		return "", err
	}
	if usable(m.cfg.now()) {
		return m.cached.AccessToken, nil
	}
	lock, err := lockOAuthCredentials(m.cfg.AuthFile)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if err := m.syncFromDiskLocked(); err != nil {
		return "", err
	}
	now := m.cfg.now()
	if usable(now) {
		return m.cached.AccessToken, nil
	}
	if m.cached.RefreshToken == "" {
		m.clearLocked()
		return "", &oauthInvalidGrantError{Description: "stored access token expired without refresh token"}
	}

	// Use a detached timeout context so a caller canceling its HTTP request
	// cannot drop a rotated refresh token returned by controlplane.
	refreshCtx, cancel := context.WithTimeout(context.Background(), m.cfg.httpTimeout())
	defer cancel()

	refreshed, err := refreshOAuthToken(refreshCtx, m.cfg, m.cached.RefreshToken)
	if err != nil {
		var invalidGrant *oauthInvalidGrantError
		if errors.As(err, &invalidGrant) {
			m.clearLocked()
			return "", err
		}
		var rateLimited *oauthRateLimitError
		if errors.As(err, &rateLimited) {
			return "", err
		}
		if rejected == "" && m.cached.AccessToken != "" && !m.cached.ExpiresAt.IsZero() && now.Before(m.cached.ExpiresAt) {
			log.WithError(err).Warn("proactive OAuth refresh failed; reusing unexpired access token")
			return m.cached.AccessToken, nil
		}
		return "", err
	}

	if err := saveOAuthCredentials(m.cfg.AuthFile, refreshed); err != nil {
		log.WithError(err).Warn("could not persist refreshed OAuth credentials")
		m.cached = refreshed
		m.lastInfo = nil
		m.hasCached = true
		return refreshed.AccessToken, nil
	}
	info, _ := os.Stat(m.cfg.AuthFile)
	m.cached = refreshed
	m.lastInfo = info
	m.hasCached = true
	return refreshed.AccessToken, nil
}

func (m *oauthManager) syncFromDiskLocked() error {
	info, err := os.Stat(m.cfg.AuthFile)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			m.cached = nil
			m.lastInfo = nil
			m.hasCached = false
			return errNotSignedIn
		}
		return err
	}
	if m.hasCached && m.lastInfo != nil &&
		os.SameFile(m.lastInfo, info) &&
		info.ModTime().Equal(m.lastInfo.ModTime()) &&
		info.Size() == m.lastInfo.Size() {
		return nil
	}
	creds, loadedInfo, err := loadOAuthCredentials(m.cfg.AuthFile)
	if err != nil {
		m.cached = nil
		m.lastInfo = nil
		m.hasCached = false
		return err
	}
	m.cached = creds
	m.lastInfo = loadedInfo
	m.hasCached = true
	return nil
}

func (m *oauthManager) clearLocked() {
	_ = removeOAuthCredentials(m.cfg.AuthFile)
	m.cached = nil
	m.lastInfo = nil
	m.hasCached = false
}

func extractBearerToken(authHeader string) (string, bool) {
	trimmed := strings.TrimSpace(authHeader)
	const prefix = "Bearer"
	if len(trimmed) <= len(prefix) || !strings.EqualFold(trimmed[:len(prefix)], prefix) {
		return "", false
	}
	rest := trimmed[len(prefix):]
	if rest[0] != ' ' && rest[0] != '\t' {
		return "", false
	}
	token := strings.TrimSpace(rest)
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", false
	}
	return token, true
}

func isThreeSegmentJWT(token string) bool {
	if !strings.HasPrefix(token, jwtPrefix) || strings.Count(token, ".") != jwtDotCount {
		return false
	}
	parts := strings.Split(token, ".")
	return len(parts) == 3 && parts[0] != "" && parts[1] != "" && parts[2] != ""
}

func isExplicitTinfoilAuthHeader(authHeader string) bool {
	token, ok := extractBearerToken(authHeader)
	if !ok {
		return false
	}
	if (strings.HasPrefix(token, tinfoilAPIKeyPrefixTF) && len(token) > len(tinfoilAPIKeyPrefixTF)) ||
		(strings.HasPrefix(token, tinfoilAPIKeyPrefixTK) && len(token) > len(tinfoilAPIKeyPrefixTK)) {
		return true
	}
	return isThreeSegmentJWT(token)
}

func isDefaultRouterTarget(requestedEnclave string, config []byte, requestedPin pin) bool {
	if requestedEnclave != "" || config != nil {
		return false
	}
	if requestedPin.Repo != "" && requestedPin.Repo != defaultEnclaveRepo {
		return false
	}
	if requestedPin.Project != "" && requestedPin.Project != defaultEnclaveRepo {
		return false
	}
	return true
}

type unauthorizedCaptureWriter struct {
	http.ResponseWriter
	header       http.Header
	body         bytes.Buffer
	status       int
	wroteHeader  bool
	passthrough  bool
	bodyOverflow bool
}

func newUnauthorizedCaptureWriter(w http.ResponseWriter) *unauthorizedCaptureWriter {
	return &unauthorizedCaptureWriter{ResponseWriter: w, header: make(http.Header)}
}

func (w *unauthorizedCaptureWriter) Header() http.Header {
	if w.passthrough {
		return w.ResponseWriter.Header()
	}
	return w.header
}

func (w *unauthorizedCaptureWriter) WriteHeader(statusCode int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.status = statusCode
	if statusCode == http.StatusUnauthorized {
		return
	}
	w.passthrough = true
	copyHeaders(w.ResponseWriter.Header(), w.header)
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *unauthorizedCaptureWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.passthrough {
		return w.ResponseWriter.Write(p)
	}
	if w.body.Len()+len(p) > oauthMaxErrorBodyBytes {
		w.bodyOverflow = true
		w.passthrough = true
		copyHeaders(w.ResponseWriter.Header(), w.header)
		w.ResponseWriter.WriteHeader(w.status)
		if w.body.Len() > 0 {
			if _, err := w.ResponseWriter.Write(w.body.Bytes()); err != nil {
				return 0, err
			}
			w.body.Reset()
		}
		return w.ResponseWriter.Write(p)
	}
	return w.body.Write(p)
}

func (w *unauthorizedCaptureWriter) Flush() {
	if w.passthrough {
		if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
			flusher.Flush()
		}
	}
}

func (w *unauthorizedCaptureWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijacking not supported")
	}
	w.passthrough = true
	return hijacker.Hijack()
}

func (w *unauthorizedCaptureWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *unauthorizedCaptureWriter) isTokenExpired() bool {
	if !w.wroteHeader || w.status != http.StatusUnauthorized || w.passthrough || w.bodyOverflow {
		return false
	}
	var envelope openAIErrorEnvelope
	return json.Unmarshal(w.body.Bytes(), &envelope) == nil && envelope.Error.Code == oauthErrorTokenExpired
}

func (w *unauthorizedCaptureWriter) flushCaptured() {
	if !w.wroteHeader || w.passthrough {
		return
	}
	copyHeaders(w.ResponseWriter.Header(), w.header)
	w.ResponseWriter.WriteHeader(w.status)
	_, _ = w.ResponseWriter.Write(w.body.Bytes())
}

func copyHeaders(dst, src http.Header) {
	for k, values := range src {
		dst[k] = append([]string(nil), values...)
	}
}

func prepareOAuthReplayRequest(r *http.Request) (*http.Request, bool, error) {
	out := r.Clone(r.Context())
	if r.Body == nil || r.Body == http.NoBody || r.GetBody != nil {
		return out, true, nil
	}
	if r.ContentLength < 0 || r.ContentLength > maxReplayableBodySize {
		return out, false, nil
	}
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		return nil, false, err
	}
	setReplayableBody(out, body)
	return out, true, nil
}

func withOAuthInjection(auth *oauthManager, next http.Handler) http.Handler {
	if auth == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isExplicitTinfoilAuthHeader(r.Header.Get("Authorization")) {
			next.ServeHTTP(w, r)
			return
		}
		token, err := auth.AccessToken(r.Context())
		if err != nil {
			if errors.Is(err, errNotSignedIn) {
				next.ServeHTTP(w, r)
				return
			}
			writeOAuthProxyError(w, err)
			return
		}
		out, replayable, err := prepareOAuthReplayRequest(r)
		if err != nil {
			http.Error(w, "could not read request body", http.StatusBadRequest)
			return
		}
		out.Header.Set("Authorization", "Bearer "+token)
		if !replayable || isWebSocketUpgradeRequest(r) {
			next.ServeHTTP(w, out)
			return
		}
		capture := newUnauthorizedCaptureWriter(w)
		next.ServeHTTP(capture, out)
		if !capture.isTokenExpired() {
			capture.flushCaptured()
			return
		}
		refreshed, err := auth.RefreshRejectedToken(token)
		if err != nil {
			writeOAuthProxyError(w, err)
			return
		}
		retry := out.Clone(out.Context())
		if out.GetBody != nil {
			body, err := out.GetBody()
			if err != nil {
				capture.flushCaptured()
				return
			}
			retry.Body = body
		}
		retry.Header.Set("Authorization", "Bearer "+refreshed)
		next.ServeHTTP(w, retry)
	})
}

func isWebSocketUpgradeRequest(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

func writeOAuthProxyError(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")

	var rateLimited *oauthRateLimitError
	if errors.As(err, &rateLimited) {
		if rateLimited.RetryAfter != "" {
			w.Header().Set("Retry-After", rateLimited.RetryAfter)
		}
		msg := "Your Tinfoil subscription allowance has been reached. Please try again later."
		if rateLimited.ResetsAt != "" {
			msg = fmt.Sprintf("Your Tinfoil subscription allowance has been reached. It resets at %s.", rateLimited.ResetsAt)
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(openAIErrorEnvelope{
			Error: openAIErrorDetail{
				Message:  msg,
				Type:     "rate_limit_error",
				Code:     "rate_limit_exceeded",
				ResetsAt: rateLimited.ResetsAt,
			},
		})
		return
	}

	var invalidGrant *oauthInvalidGrantError
	if errors.As(err, &invalidGrant) {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(openAIErrorEnvelope{
			Error: openAIErrorDetail{
				Message: "Your Tinfoil sign-in has expired or been revoked. Run `tinfoil-proxy login` to sign in again.",
				Type:    "authentication_error",
				Code:    oauthErrorInvalidGrant,
			},
		})
		return
	}

	log.WithError(err).Warn("failed to refresh Tinfoil OAuth access token")
	w.WriteHeader(http.StatusBadGateway)
	_ = json.NewEncoder(w).Encode(openAIErrorEnvelope{
		Error: openAIErrorDetail{
			Message: "Failed to refresh Tinfoil subscription credentials. Please try again or run `tinfoil-proxy login`.",
			Type:    "api_error",
			Code:    "oauth_refresh_failed",
		},
	})
}

func commandContext(cmd *cobra.Command) context.Context {
	if ctx := cmd.Context(); ctx != nil {
		return ctx
	}
	return context.Background()
}

var loginCmd = &cobra.Command{
	Use:          "login",
	Short:        "Sign in to Tinfoil with API credits or a subscription",
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := defaultOAuthConfig()
		if err != nil {
			return err
		}
		cfg.Stderr = cmd.ErrOrStderr()
		ctx, stop := signal.NotifyContext(commandContext(cmd), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runOAuthLogin(ctx, cfg)
	},
}

var logoutCmd = &cobra.Command{
	Use:          "logout",
	Short:        "Sign out of Tinfoil and remove stored credentials",
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := defaultOAuthConfig()
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(commandContext(cmd), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := runOAuthLogout(ctx, cfg); err != nil {
			return err
		}
		fmt.Fprintln(cmd.ErrOrStderr(), "Signed out of Tinfoil.")
		return nil
	},
}

var statusCmd = &cobra.Command{
	Use:          "status",
	Short:        "Show Tinfoil sign-in status",
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := defaultOAuthConfig()
		if err != nil {
			return err
		}
		status := readOAuthStatus(cfg)
		if statusJSONOutput {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(status)
		}
		if status.SignedIn {
			if status.ExpiresAt != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "Signed in to Tinfoil (access token expires %s)\n", status.ExpiresAt)
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), "Signed in to Tinfoil")
			}
		} else {
			fmt.Fprintln(cmd.OutOrStdout(), "Not signed in to Tinfoil")
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Auth file: %s\n", status.AuthFile)
		return nil
	},
}

func registerAuthCommands(root *cobra.Command) {
	statusCmd.Flags().BoolVar(&statusJSONOutput, "json", false, "Output status as JSON")
	root.AddCommand(loginCmd, logoutCmd, statusCmd)
}
