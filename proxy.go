package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/tinfoilsh/tinfoil-go"
)

const (
	httpReadHeaderTimeout  = 30 * time.Second
	httpIdleTimeout        = 120 * time.Second
	httpMaxHeaderBytes     = 1 << 20
	handshakeTimeout       = 60 * time.Second
	maxTokenUsageBodySize  = 8 << 20
	maxReplayableBodySize  = maxTokenUsageBodySize
	upstreamReloadCooldown = 10 * time.Second
	shutdownGracePeriod    = 100 * time.Second
	verificationPath       = "/verification-document"
)

type readyMessage struct {
	Event        string               `json:"event"`
	Listen       string               `json:"listen"`
	Verification *verificationSummary `json:"verification"`
}

type verificationMessage struct {
	Event        string               `json:"event"`
	Verification *verificationSummary `json:"verification"`
}

type tokenStatsMessage struct {
	Event        string `json:"event"`
	Upstreamed   uint64 `json:"upstreamed"`
	Downstreamed uint64 `json:"downstreamed"`
}

type tokenStatsEmitter func(tokenStatsMessage) error

var stdoutMu sync.Mutex
var buildVersion = "unknown"

func emitJSONLine(msg any) error {
	payload, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	stdoutMu.Lock()
	defer stdoutMu.Unlock()
	if _, err := fmt.Fprintln(os.Stdout, string(payload)); err != nil {
		return err
	}
	return nil
}

func emitReady(listen string, verification *verificationSummary) error {
	return emitJSONLine(readyMessage{
		Event:        "ready",
		Listen:       listen,
		Verification: verification,
	})
}

func emitVerification(verification *verificationSummary) error {
	return emitJSONLine(verificationMessage{
		Event:        "verification",
		Verification: verification,
	})
}

func emitTokenStats(msg tokenStatsMessage) error {
	return emitJSONLine(msg)
}

func waitForGoSignal(timeout time.Duration) error {
	result := make(chan error, 1)
	go func() {
		reader := bufio.NewReader(os.Stdin)
		line, err := reader.ReadString('\n')
		if err != nil {
			result <- fmt.Errorf("handshake stdin closed: %w", err)
			return
		}
		switch strings.TrimSpace(line) {
		case "go":
			result <- nil
		case "abort":
			result <- errors.New("aborted by parent")
		default:
			result <- fmt.Errorf("unexpected handshake signal %q", strings.TrimSpace(line))
		}
	}()
	select {
	case err := <-result:
		return err
	case <-time.After(timeout):
		return fmt.Errorf("handshake signal not received within %s", timeout)
	}
}

func runProxy(cmd *cobra.Command, args []string) error {
	setupLogger()
	warnIfNonLoopbackBind()

	log.WithFields(log.Fields{
		"enclave_host": enclaveHost,
		"repo":         repo,
		"project":      project,
		"config":       configFile,
		"transport":    transportMode,
	}).Info("initializing secure client")

	mode, err := resolveTransportMode(transportMode)
	if err != nil {
		return err
	}
	cacheSecret := resolveUserCacheSecret(userCacheSecret, cmd.Flags().Changed(userCacheSecretFlag))

	requestedEnclave, requestedPin := enclaveHost, pin{Repo: repo, Project: project}
	config, err := readEnclaveConfig(configFile, cmd.Flags().Changed("config"), requestedEnclave, requestedPin)
	if err != nil {
		return err
	}
	initial, err := buildUpstream(requestedEnclave, requestedPin, config, mode, cacheSecret)
	if err != nil {
		log.WithError(err).Error("failed to create HTTP client")
		return err
	}
	enclaveHost = initial.host
	log.Debug("secure HTTP client created successfully")

	reloading := newReloadingUpstream(initial, func() (*upstream, error) {
		return buildUpstream(requestedEnclave, requestedPin, config, mode, cacheSecret)
	})

	var tokens *tokenCounter
	if handshake {
		tokens = newTokenCounter(emitTokenStats)
	}

	proxy := newReverseProxy(reloading, tokens)
	var proxyHandler http.Handler = proxy
	if isDefaultRouterTarget(requestedEnclave, config, requestedPin) {
		if authCfg, err := defaultOAuthConfig(); err != nil {
			log.WithError(err).Debug("OAuth subscription auth unavailable")
		} else {
			proxyHandler = withOAuthInjection(newOAuthManager(authCfg), proxy)
		}
	}

	addr := bindAddress()
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		log.WithError(err).Error("failed to bind listener")
		return err
	}
	listenAddr := listener.Addr().String()
	if handshake {
		reloading.onVerificationChange = func(verification *verificationSummary) {
			if err := emitVerification(verification); err != nil {
				log.WithError(err).Warn("failed to emit updated verification")
			}
		}
	}
	mux := http.NewServeMux()
	mux.Handle(verificationPath, verificationDocumentHandler(reloading))
	var draining atomic.Bool
	mux.Handle(healthzPath, healthzHandler(reloading, &draining))
	mux.Handle("/", proxyHandler)

	if handshake {
		verification := reloading.verification()
		if verification == nil {
			listener.Close()
			return errors.New("verification unavailable after successful verification")
		}
		if err := emitReady(listenAddr, verification); err != nil {
			listener.Close()
			return err
		}
		if err := waitForGoSignal(handshakeTimeout); err != nil {
			listener.Close()
			return err
		}
	}

	log.WithFields(log.Fields{
		"address":      listenAddr,
		"enclave_host": enclaveHost,
	}).Info("starting HTTP proxy server")
	server := &http.Server{
		Addr:              addr,
		Handler:           localOnlyGuard(listenerGuardAddress(addr, listenAddr), mux),
		ReadHeaderTimeout: httpReadHeaderTimeout,
		IdleTimeout:       httpIdleTimeout,
		MaxHeaderBytes:    httpMaxHeaderBytes,
	}
	return serveUntilSignaled(server, listener, &draining)
}

// serveUntilSignaled serves until the listener fails or the process is asked
// to stop. On the first SIGINT or SIGTERM it stops accepting connections,
// reports unready, and lets in-flight requests finish for up to
// shutdownGracePeriod; a second signal exits immediately.
func serveUntilSignaled(server *http.Server, listener net.Listener, draining *atomic.Bool) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}
	stop()
	draining.Store(true)
	log.Info("shutting down, waiting for in-flight requests")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGracePeriod)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.WithError(err).Warn("in-flight requests did not finish before the shutdown deadline")
		return server.Close()
	}
	return nil
}

// The --transport values.
const (
	transportTLS  = "tls"
	transportEHBP = "ehbp"
)

func resolveTransportMode(value string) (tinfoil.Transport, error) {
	switch value {
	case transportTLS:
		return tinfoil.TLS{}, nil
	case transportEHBP:
		return tinfoil.EHBP{}, nil
	}
	return nil, fmt.Errorf("unknown transport %q: use %q or %q", value, transportTLS, transportEHBP)
}

func listenerGuardAddress(configuredAddr, listenAddr string) string {
	host, _, configuredErr := net.SplitHostPort(configuredAddr)
	_, port, listenErr := net.SplitHostPort(listenAddr)
	if configuredErr != nil || listenErr != nil {
		return listenAddr
	}
	return net.JoinHostPort(host, port)
}

// newReverseProxy assembles the forwarding pipeline. The logging transport
// wraps the replay buffer, which wraps the reloading upstream, so a buffered
// body survives router-reselection retries and the SDK's retry after a key
// rotation.
func newReverseProxy(reloading *reloadingUpstream, tokens *tokenCounter) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			req.URL.Scheme = "https"
			host := reloading.get().host
			req.URL.Host = host
			req.Host = host
			if _, ok := req.Header["User-Agent"]; !ok {
				// Match httputil.NewSingleHostReverseProxy: suppress the
				// default Go client User-Agent instead of advertising it.
				req.Header.Set("User-Agent", "")
			}
			// A nil entry stops ReverseProxy from appending the local
			// client's address, and drops any value the client supplied.
			req.Header["X-Forwarded-For"] = nil
		},
		Transport: withLoggingTransport(log.StandardLogger(), &replayableBodyTransport{transport: reloading}, tokens),
		ModifyResponse: func(resp *http.Response) error {
			// EHBP can pass through unauthenticated outer redirects. A local
			// client following one would leave this proxy's verified path and
			// could replay its original plaintext body (notably for 307/308).
			// Reject every 3xx before forwarding headers or reading the body;
			// ReverseProxy closes the body and returns 502 on this error.
			if resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode < http.StatusBadRequest {
				return fmt.Errorf("upstream redirects are not allowed (status %d)", resp.StatusCode)
			}
			return nil
		},
	}
}

// replayableBodyTransport buffers request bodies of a known size up to
// maxReplayableBodySize so the layers beneath can send them again: inbound
// server requests never carry GetBody. Larger and unsized bodies stream
// through unbuffered and cannot be retried.
type replayableBodyTransport struct {
	transport http.RoundTripper
}

func (t *replayableBodyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body == nil || req.Body == http.NoBody || req.GetBody != nil ||
		req.ContentLength <= 0 || req.ContentLength > maxReplayableBodySize {
		return t.transport.RoundTrip(req)
	}
	body, err := io.ReadAll(req.Body)
	req.Body.Close()
	if err != nil {
		return nil, err
	}
	out := req.Clone(req.Context())
	setReplayableBody(out, body)
	return t.transport.RoundTrip(out)
}

func setReplayableBody(req *http.Request, body []byte) {
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
}

// decodeConsumedAll reports whether dec has nothing left but trailing
// whitespace: a follow-up Token read returns io.EOF only at true end of
// input. dec.More() is not enough here — it reports "no more elements" at a
// trailing '}' or ']', so a malformed body like `{...}}` would be
// re-marshaled without its trailing bytes and a request the router rejects
// would quietly become one it accepts.
func decodeConsumedAll(dec *json.Decoder) bool {
	_, err := dec.Token()
	return err == io.EOF
}

type upstream struct {
	host         string
	transport    http.RoundTripper
	verification func() *verificationSummary
}

// buildUpstream verifies and pins a router. When no enclave host is pinned via
// flags, the SDK reselects a healthy router from the router service, which is
// what lets the proxy recover when the current router rotates or goes down.
//
// In the default TLS mode every connection is pinned to the attested TLS key,
// so the whole exchange is authenticated. In EHBP mode only request and
// response bodies are sealed to the attested HPKE key, and the SDK retries
// once after a key rotation, which relies on request bodies being replayable
// (see setReplayableBody).
func buildUpstream(requestedEnclave string, requestedPin pin, config []byte, mode tinfoil.Transport, cacheSecret string) (*upstream, error) {
	ctx := context.Background()
	if config != nil || selectsEnclave(requestedEnclave, requestedPin) {
		// The config bytes are the whole expectation; a router pin would reject them.
		var trust tinfoil.Trust = tinfoil.EmbeddedConfig{Bytes: config}
		if config == nil {
			trust = enclaveTrust(requestedPin)
		}
		client, err := tinfoil.NewEnclaveHTTPClient(ctx, requestedEnclave, trust, &tinfoil.EnclaveOptions{Transport: mode})
		if err != nil {
			return nil, err
		}
		transport := client.Transport
		if cacheSecret != "" {
			// An enclave client never adds the secret itself. The wrapper adds
			// it before the client seals the body or sends it over the pinned
			// connection. An empty secret would make the SDK pick a random one,
			// so it is left out, as it always has been.
			transport = tinfoil.NewCacheSecretTransport(transport, cacheSecret)
		}
		host := client.Enclave()
		return &upstream{
			host:      host,
			transport: upstreamTransport(transport, mode),
			verification: func() *verificationSummary {
				return newVerificationSummary(host, client.CurrentVerification())
			},
		}, nil
	}
	client, err := tinfoil.NewRouterHTTPClient(ctx, &tinfoil.RouterOptions{
		Transport:       mode,
		UserCacheSecret: cacheSecret,
	})
	if err != nil {
		return nil, err
	}
	host := client.Enclave()
	return &upstream{
		host:      host,
		transport: upstreamTransport(client.Transport, mode),
		verification: func() *verificationSummary {
			return newVerificationSummary(host, client.CurrentVerification())
		},
	}, nil
}

// readEnclaveConfig loads the JSON config file an enclave must run exactly. It names
// no enclave of its own, so it needs --host, and it is the whole expectation, so
// it excludes --repo and --project.
func readEnclaveConfig(path string, set bool, requestedEnclave string, requestedPin pin) ([]byte, error) {
	if !set {
		return nil, nil
	}
	if path == "" {
		return nil, errors.New("--config needs a file path")
	}
	if requestedEnclave == "" {
		return nil, errors.New("--config requires --host")
	}
	if requestedPin != (pin{}) {
		return nil, errors.New("--config cannot be combined with --repo or --project")
	}
	config, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading --config: %w", err)
	}
	if len(config) == 0 {
		return nil, fmt.Errorf("--config %s is empty", path)
	}
	// The SDK reads enclave configs only as JSON. Checking here reports a
	// YAML file before any network I/O instead of as a failed attestation.
	if !json.Valid(config) {
		return nil, fmt.Errorf("--config %s is not JSON: enclave configs are JSON", path)
	}
	return config, nil
}

// selectsEnclave reports whether the flags name a specific enclave instead of
// the router the SDK discovers. Naming only the router's own repository still
// selects the discovered router.
func selectsEnclave(requestedEnclave string, requestedPin pin) bool {
	if requestedEnclave != "" || requestedPin.Project != "" {
		return true
	}
	return requestedPin.Repo != "" && requestedPin.Repo != defaultEnclaveRepo
}

// pin is what --repo and --project name: Repo a GitHub repository and Project
// a config registry project. Neither stands in for the other.
type pin struct {
	Repo    string
	Project string
}

// enclaveTrust is the trust a specific enclave is verified under: a GitHub
// release of Repo, a registry config of Project, or either one when both are
// set.
func enclaveTrust(requestedPin pin) tinfoil.Trust {
	switch {
	case requestedPin.Repo != "" && requestedPin.Project != "":
		return tinfoil.EitherPin{Repo: requestedPin.Repo, Project: requestedPin.Project}
	case requestedPin.Repo != "":
		return tinfoil.RepoPin{Repo: requestedPin.Repo}
	case requestedPin.Project != "":
		return tinfoil.ProjectPin{Project: requestedPin.Project}
	}
	// Tinfoil owns the router's name in both namespaces.
	return tinfoil.EitherPin{Repo: defaultEnclaveRepo, Project: defaultEnclaveRepo}
}

// upstreamTransport adds the proxy's own checks around the SDK transport. TLS
// mode authenticates every response on the pinned connection; EHBP mode needs
// the guard for the responses the protocol leaves unauthenticated.
func upstreamTransport(transport http.RoundTripper, mode tinfoil.Transport) http.RoundTripper {
	if _, ehbp := mode.(tinfoil.EHBP); ehbp {
		return &sealedResponseGuard{transport: transport}
	}
	return transport
}

func proxyVersion() string {
	if buildVersion != "unknown" {
		return strings.TrimPrefix(buildVersion, "v")
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return strings.TrimPrefix(info.Main.Version, "v")
	}
	return "devel"
}

func verificationDocumentHandler(reloading *reloadingUpstream) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		verification := reloading.verification()
		if verification == nil {
			http.Error(w, "verification unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(verification); err != nil {
			log.WithError(err).Warn("failed to write verification")
		}
	})
}

// healthzPath is a local-only readiness endpoint for process managers and
// Kubernetes probes. It never proxies to the enclave.
const healthzPath = "/healthz"

// healthzHandler reports whether the proxy should receive traffic: 200 once
// it holds a verified upstream, 503 before that and while it is shutting
// down. It does not probe the upstream; an expired or failed verification is
// re-established by the next forwarded request.
func healthzHandler(reloading *reloadingUpstream, draining *atomic.Bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if draining.Load() {
			http.Error(w, "shutting down", http.StatusServiceUnavailable)
			return
		}
		if reloading.verification() == nil {
			http.Error(w, "verified upstream unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
}

// verification returns the current upstream's verification, or nil before one
// exists.
func (r *reloadingUpstream) verification() *verificationSummary {
	current := r.get()
	if current.verification == nil {
		return nil
	}
	return current.verification()
}

var errReloadCoolingDown = errors.New("upstream reload attempted too recently")

// reloadingUpstream routes requests to the current upstream and, when a
// request fails at the transport level, rebuilds the secure client (rerunning
// router selection and attestation) and retries the request when it is
// idempotent and its body can be replayed. This keeps the proxy working
// across router rotations and outages without a restart.
type reloadingUpstream struct {
	build func() (*upstream, error)

	mu         sync.RWMutex
	current    *upstream
	generation uint64

	reloadMu    sync.Mutex
	lastAttempt time.Time

	verificationMu       sync.Mutex
	lastVerification     verificationSummary
	onVerificationChange func(*verificationSummary)
}

func newReloadingUpstream(initial *upstream, build func() (*upstream, error)) *reloadingUpstream {
	reloading := &reloadingUpstream{build: build, current: initial}
	if initial.verification != nil {
		if verification := initial.verification(); verification != nil {
			reloading.lastVerification = *verification
		}
	}
	return reloading
}

func (r *reloadingUpstream) get() *upstream {
	current, _ := r.snapshot()
	return current
}

func (r *reloadingUpstream) snapshot() (*upstream, uint64) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.current, r.generation
}

func (r *reloadingUpstream) RoundTrip(req *http.Request) (*http.Response, error) {
	current, generation := r.snapshot()
	resp, err := current.transport.RoundTrip(requestForHost(req, current.host))
	r.notifyVerificationChange(current, generation)
	if err == nil {
		return resp, nil
	}
	if req.Context().Err() != nil {
		return resp, err
	}
	if errors.Is(err, tinfoil.ErrConfiguration) {
		// The SDK refused the request itself; another router would too.
		return nil, err
	}

	next, reloadErr := r.reload(current)
	if reloadErr != nil {
		return nil, err
	}
	retry, ok := replayableRequest(req, next.host)
	if !ok {
		return nil, err
	}
	resp, err = next.transport.RoundTrip(retry)
	_, generation = r.snapshot()
	r.notifyVerificationChange(next, generation)
	return resp, err
}

// reload swaps in a freshly verified upstream. Concurrent failing requests
// serialize here so only one rebuild runs, and a cooldown prevents hammering
// the router service and attestation endpoints when upstream stays down.
func (r *reloadingUpstream) reload(failed *upstream) (*upstream, error) {
	r.reloadMu.Lock()
	defer r.reloadMu.Unlock()

	current := r.get()
	if current != failed {
		return current, nil
	}
	if time.Since(r.lastAttempt) < upstreamReloadCooldown {
		return nil, errReloadCoolingDown
	}
	r.lastAttempt = time.Now()

	log.WithField("enclave_host", failed.host).Warn("upstream request failed, reselecting router")
	next, err := r.build()
	if err != nil {
		log.WithError(err).Error("router reselection failed")
		return nil, err
	}
	r.mu.Lock()
	r.current = next
	r.generation++
	generation := r.generation
	r.mu.Unlock()
	r.notifyVerificationChange(next, generation)
	log.WithField("enclave_host", next.host).Info("router reselection succeeded")
	return next, nil
}

func (r *reloadingUpstream) notifyVerificationChange(current *upstream, generation uint64) {
	r.verificationMu.Lock()
	defer r.verificationMu.Unlock()
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.current != current || r.generation != generation {
		return
	}
	if current.verification == nil {
		return
	}
	verification := current.verification()
	if verification == nil || *verification == r.lastVerification {
		return
	}
	r.lastVerification = *verification
	if r.onVerificationChange != nil {
		r.onVerificationChange(verification)
	}
}

func requestForHost(req *http.Request, host string) *http.Request {
	out := req.Clone(req.Context())
	out.URL.Host = host
	out.Host = host
	return out
}

// idempotentRequest mirrors net/http's request replayability rules. A
// transport error can surface after the router already processed the request,
// so only requests that are safe to execute twice may be retried
// automatically.
func idempotentRequest(req *http.Request) bool {
	switch req.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return true
	}
	return req.Header.Get("Idempotency-Key") != "" || req.Header.Get("X-Idempotency-Key") != ""
}

func replayableRequest(req *http.Request, host string) (*http.Request, bool) {
	if !idempotentRequest(req) {
		return nil, false
	}
	retry := requestForHost(req, host)
	if req.Body == nil || req.Body == http.NoBody {
		return retry, true
	}
	if req.GetBody == nil {
		return nil, false
	}
	body, err := req.GetBody()
	if err != nil {
		return nil, false
	}
	retry.Body = body
	return retry, true
}

// allowedHosts builds the Host header allowlist. All entries are stored
// lowercase and looked up against a lowercased Host header, since hostnames
// are case-insensitive per RFC 9110.
func allowedHosts(addr string) map[string]struct{} {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return map[string]struct{}{strings.ToLower(addr): {}}
	}
	allowed := map[string]struct{}{}
	addAllowedHost(allowed, host, port)
	if loopbackBinds[host] || isUnspecifiedBind(host) {
		for alias := range loopbackBinds {
			allowed[net.JoinHostPort(alias, port)] = struct{}{}
		}
	}
	if isUnspecifiedBind(host) {
		if hostname, err := os.Hostname(); err == nil && hostname != "" {
			addAllowedHost(allowed, hostname, port)
		}
	}
	for _, host := range allowedHostnames {
		addExplicitAllowedHost(allowed, host, port)
	}
	return allowed
}

func addAllowedHost(allowed map[string]struct{}, host, port string) {
	host = strings.ToLower(host)
	if _, _, err := net.SplitHostPort(host); err == nil {
		allowed[host] = struct{}{}
		return
	}
	allowed[net.JoinHostPort(host, port)] = struct{}{}
}

// addExplicitAllowedHost registers an operator-supplied --allowed-host value.
// A TLS-terminating reverse proxy in front of the listener forwards the
// client-facing Host header, which omits default ports (443/80) per RFC 9110.
// Portless values therefore also match the bare hostname, alongside the
// listen-port form used for direct requests. This only widens matching for
// hosts the operator explicitly opted into, so the DNS-rebinding protection
// for everything else is unchanged.
func addExplicitAllowedHost(allowed map[string]struct{}, host, port string) {
	addAllowedHost(allowed, host, port)
	if _, _, err := net.SplitHostPort(host); err != nil {
		allowed[strings.ToLower(host)] = struct{}{}
	}
}

func isUnspecifiedBind(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsUnspecified()
}

func localOnlyGuard(addr string, next http.Handler) http.Handler {
	if disableHostCheck {
		return next
	}
	hosts := allowedHosts(addr)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := hosts[strings.ToLower(r.Host)]; !ok {
			http.Error(w, "invalid Host header", http.StatusBadRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func setupLogger() {
	if trace {
		log.SetLevel(log.TraceLevel)
	} else if verbose {
		log.SetLevel(log.InfoLevel)
	}
	if logFormat == "json" {
		log.SetFormatter(&log.JSONFormatter{})
	} else {
		log.SetFormatter(&log.TextFormatter{})
	}
}

func withLoggingTransport(logger *log.Logger, base http.RoundTripper, tokens *tokenCounter) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &loggingTransport{
		wrapped: base,
		logger:  logger,
		tokens:  tokens,
	}
}

// loggingTransport implements http.RoundTripper and wraps an existing
// transport with logging functions
type loggingTransport struct {
	wrapped http.RoundTripper
	logger  *log.Logger
	tokens  *tokenCounter
}

func (lt *loggingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if lt.tokens != nil {
		if err := ensureStreamUsageIncluded(req); err != nil {
			lt.logger.WithError(err).Error("failed to request streamed token usage")
			return nil, err
		}
	}

	lt.logger.WithFields(log.Fields{
		"method": req.Method,
		"host":   req.URL.Host,
		"path":   req.URL.Path,
	}).Debug("Outgoing request to upstream")

	resp, err := lt.wrapped.RoundTrip(req)
	if err != nil {
		lt.logger.WithFields(log.Fields{
			"method": req.Method,
			"host":   req.URL.Host,
			"path":   req.URL.Path,
		}).Error("Request to upstream failed")
		return nil, err
	}

	logEntry := lt.logger.WithFields(log.Fields{
		"method": req.Method,
		"target": req.URL.Host,
		"path":   req.URL.Path,
		"status": resp.Status,
		"size":   resp.ContentLength,
	})

	switch {
	case resp.StatusCode >= 500:
		logEntry.Warn("Upstream server error")
	case resp.StatusCode >= 400:
		logEntry.Warn("Upstream client error")
	default:
		logEntry.Info("Upstream request complete")
	}

	if lt.tokens != nil && resp.Body != nil {
		resp.Body = newUsageTrackingBody(resp.Body, resp.Header.Get("Content-Type"), lt.tokens)
	}

	return resp, err
}

func ensureStreamUsageIncluded(req *http.Request) error {
	if req.Method != http.MethodPost || req.Body == nil || req.Body == http.NoBody {
		return nil
	}
	if !strings.HasSuffix(req.URL.Path, "/chat/completions") {
		return nil
	}
	if req.ContentLength <= 0 || req.ContentLength > maxTokenUsageBodySize {
		return nil
	}

	contentType := strings.ToLower(req.Header.Get("Content-Type"))
	if contentType != "" && !strings.Contains(contentType, "application/json") {
		return nil
	}

	body, readErr := io.ReadAll(req.Body)
	closeErr := req.Body.Close()
	if readErr != nil {
		return readErr
	}
	if closeErr != nil {
		return closeErr
	}
	setRequestBody(req, body)

	if !utf8.Valid(body) {
		// encoding/json would coerce invalid UTF-8 inside strings to U+FFFD
		// on re-marshal, corrupting the client's bytes: forward untouched.
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	// Preserve number precision across the re-marshal: int64-range values
	// such as seed would otherwise round-trip through float64 and corrupt.
	dec.UseNumber()
	var payload map[string]any
	if err := dec.Decode(&payload); err != nil || !decodeConsumedAll(dec) {
		return nil
	}
	stream, ok := payload["stream"].(bool)
	if !ok || !stream {
		return nil
	}

	streamOptions, ok := payload["stream_options"].(map[string]any)
	if !ok {
		if _, exists := payload["stream_options"]; exists {
			return nil
		}
		streamOptions = map[string]any{}
		payload["stream_options"] = streamOptions
	}
	if _, exists := streamOptions["include_usage"]; exists {
		return nil
	}
	streamOptions["include_usage"] = true

	updated, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	setRequestBody(req, updated)
	return nil
}

func setRequestBody(req *http.Request, body []byte) {
	setReplayableBody(req, body)
	req.ContentLength = int64(len(body))
}

type tokenCounter struct {
	mu           sync.Mutex
	upstreamed   uint64
	downstreamed uint64
	emit         tokenStatsEmitter
	emitCh       chan tokenStatsMessage
}

func newTokenCounter(emit tokenStatsEmitter) *tokenCounter {
	c := &tokenCounter{emit: emit}
	if emit != nil {
		c.emitCh = make(chan tokenStatsMessage, 1)
		go c.emitLoop()
	}
	return c
}

func (c *tokenCounter) add(upstreamed, downstreamed uint64) {
	if c == nil || (upstreamed == 0 && downstreamed == 0) {
		return
	}

	c.mu.Lock()
	c.upstreamed += upstreamed
	c.downstreamed += downstreamed
	msg := tokenStatsMessage{
		Event:        "tokens",
		Upstreamed:   c.upstreamed,
		Downstreamed: c.downstreamed,
	}
	if c.emitCh != nil {
		c.queueEmitLocked(msg)
	}
	c.mu.Unlock()
}

func (c *tokenCounter) queueEmitLocked(msg tokenStatsMessage) {
	select {
	case c.emitCh <- msg:
	default:
		select {
		case <-c.emitCh:
		default:
		}
		c.emitCh <- msg
	}
}

func (c *tokenCounter) emitLoop() {
	for msg := range c.emitCh {
		if err := c.emit(msg); err != nil {
			log.WithError(err).Warn("failed to emit token stats")
		}
	}
}

type responseTokenUsage struct {
	counter          *tokenCounter
	lastUpstreamed   uint64
	lastDownstreamed uint64
}

func (u *responseTokenUsage) applyPayload(payload []byte) {
	if u.counter == nil {
		return
	}
	upstreamed, downstreamed, ok := extractTokenUsage(payload)
	if !ok {
		return
	}

	var upstreamDelta uint64
	if upstreamed > u.lastUpstreamed {
		upstreamDelta = upstreamed - u.lastUpstreamed
	}
	var downstreamDelta uint64
	if downstreamed > u.lastDownstreamed {
		downstreamDelta = downstreamed - u.lastDownstreamed
	}
	u.lastUpstreamed = upstreamed
	u.lastDownstreamed = downstreamed
	u.counter.add(upstreamDelta, downstreamDelta)
}

type usageTrackingBody struct {
	body      io.ReadCloser
	parser    *tokenUsageParser
	finalized bool
}

func newUsageTrackingBody(body io.ReadCloser, contentType string, counter *tokenCounter) io.ReadCloser {
	return &usageTrackingBody{
		body: body,
		parser: &tokenUsageParser{
			stream: strings.Contains(strings.ToLower(contentType), "text/event-stream"),
			usage:  responseTokenUsage{counter: counter},
		},
	}
}

func (b *usageTrackingBody) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	if n > 0 {
		b.parser.write(p[:n])
	}
	if err == io.EOF {
		b.finalize()
	}
	return n, err
}

func (b *usageTrackingBody) Close() error {
	b.finalize()
	return b.body.Close()
}

func (b *usageTrackingBody) finalize() {
	if b.finalized {
		return
	}
	b.finalized = true
	b.parser.finalize()
}

type tokenUsageParser struct {
	stream      bool
	usage       responseTokenUsage
	body        []byte
	line        []byte
	lineTooBig  bool
	eventData   []string
	eventBytes  int
	eventTooBig bool
	bodyTooBig  bool
	finalized   bool
}

func (p *tokenUsageParser) write(chunk []byte) {
	if p.stream {
		p.writeStream(chunk)
		return
	}
	if p.bodyTooBig {
		return
	}
	if len(p.body)+len(chunk) > maxTokenUsageBodySize {
		p.body = nil
		p.bodyTooBig = true
		return
	}
	p.body = append(p.body, chunk...)
}

func (p *tokenUsageParser) writeStream(chunk []byte) {
	for len(chunk) > 0 {
		newline := bytes.IndexByte(chunk, '\n')
		if newline == -1 {
			p.appendStreamLine(chunk)
			return
		}
		p.appendStreamLine(chunk[:newline])
		if !p.lineTooBig {
			p.handleStreamLine(string(p.line))
		}
		p.line = p.line[:0]
		p.lineTooBig = false
		chunk = chunk[newline+1:]
	}
}

func (p *tokenUsageParser) appendStreamLine(chunk []byte) {
	if p.lineTooBig {
		return
	}
	if len(p.line)+len(chunk) > maxTokenUsageBodySize {
		p.line = nil
		p.lineTooBig = true
		p.eventTooBig = true
		p.eventData = nil
		p.eventBytes = 0
		return
	}
	p.line = append(p.line, chunk...)
}

func (p *tokenUsageParser) handleStreamLine(line string) {
	line = strings.TrimSuffix(line, "\r")
	if line == "" {
		if p.eventTooBig {
			p.eventTooBig = false
			p.eventData = nil
			p.eventBytes = 0
			return
		}
		p.flushStreamEvent()
		return
	}
	if p.eventTooBig {
		return
	}
	if strings.HasPrefix(line, "data:") {
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if p.eventBytes+len(data)+1 > maxTokenUsageBodySize {
			p.eventTooBig = true
			p.eventData = nil
			p.eventBytes = 0
			return
		}
		p.eventData = append(p.eventData, data)
		p.eventBytes += len(data) + 1
	}
}

func (p *tokenUsageParser) flushStreamEvent() {
	if len(p.eventData) == 0 {
		return
	}
	payload := strings.Join(p.eventData, "\n")
	p.eventData = p.eventData[:0]
	p.eventBytes = 0
	if payload == "[DONE]" {
		return
	}
	p.usage.applyPayload([]byte(payload))
}

func (p *tokenUsageParser) finalize() {
	if p.finalized {
		return
	}
	p.finalized = true
	if p.stream {
		if len(p.line) > 0 && !p.lineTooBig {
			p.handleStreamLine(string(p.line))
		}
		p.line = nil
		p.lineTooBig = false
		if p.eventTooBig {
			p.eventTooBig = false
			p.eventData = nil
			p.eventBytes = 0
			return
		}
		p.flushStreamEvent()
		return
	}
	if p.bodyTooBig || len(p.body) == 0 {
		return
	}
	p.usage.applyPayload(p.body)
}

type apiUsageEnvelope struct {
	Usage *apiUsage `json:"usage"`
}

type apiUsage struct {
	PromptTokens     *int64 `json:"prompt_tokens"`
	CompletionTokens *int64 `json:"completion_tokens"`
	InputTokens      *int64 `json:"input_tokens"`
	OutputTokens     *int64 `json:"output_tokens"`
}

func extractTokenUsage(payload []byte) (uint64, uint64, bool) {
	var envelope apiUsageEnvelope
	if err := json.Unmarshal(payload, &envelope); err != nil || envelope.Usage == nil {
		return 0, 0, false
	}
	upstreamed := firstTokenValue(envelope.Usage.PromptTokens, envelope.Usage.InputTokens)
	downstreamed := firstTokenValue(envelope.Usage.CompletionTokens, envelope.Usage.OutputTokens)
	return upstreamed, downstreamed, upstreamed > 0 || downstreamed > 0
}

func firstTokenValue(values ...*int64) uint64 {
	for _, value := range values {
		if value != nil && *value > 0 {
			return uint64(*value)
		}
	}
	return 0
}
