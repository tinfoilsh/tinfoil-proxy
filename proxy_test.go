package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/tinfoilsh/tinfoil-go"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type closeTrackingBody struct {
	io.Reader
	closed bool
}

func (b *closeTrackingBody) Close() error {
	b.closed = true
	return nil
}

func TestReverseProxyRejectsRedirectResponses(t *testing.T) {
	for _, status := range []int{300, 301, 302, 303, 304, 305, 306, 307, 308, 399} {
		for _, location := range []string{"https://attacker.example/collect", "//attacker.example/collect", "https://enclave.example/next", "/next", ""} {
			t.Run(fmt.Sprintf("%d/%s", status, location), func(t *testing.T) {
				reader := strings.NewReader("untrusted upstream body")
				body := &closeTrackingBody{Reader: reader}
				upstreamCalls := 0
				reloading := newReloadingUpstream(&upstream{
					host: "enclave.example",
					transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
						upstreamCalls++
						return &http.Response{
							StatusCode: status,
							Header: http.Header{
								"Location":   {location},
								"Refresh":    {"0;url=" + location},
								"Set-Cookie": {"untrusted=value"},
								"X-Upstream": {"untrusted"},
							},
							Body: body,
						}, nil
					}),
				}, func() (*upstream, error) {
					t.Error("redirect rejection must not trigger router reselection")
					return nil, errors.New("unexpected reload")
				})
				// Exercise the desktop app's token-tracking response wrapper too.
				proxy := newReverseProxy(reloading, newTokenCounter(nil))
				recorder := httptest.NewRecorder()
				proxy.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "http://localhost/test", nil))

				if recorder.Code != http.StatusBadGateway {
					t.Errorf("expected 502, got %d", recorder.Code)
				}
				for _, header := range []string{"Location", "Refresh", "Set-Cookie", "X-Upstream"} {
					if values := recorder.Header().Values(header); len(values) != 0 {
						t.Errorf("upstream %s header reached the client: %q", header, values)
					}
				}
				if recorder.Body.Len() != 0 || reader.Len() != len("untrusted upstream body") {
					t.Error("rejected response body was read or forwarded")
				}
				if !body.closed {
					t.Error("rejected response body was not closed")
				}
				if upstreamCalls != 1 {
					t.Errorf("expected one upstream request, got %d", upstreamCalls)
				}
			})
		}
	}
}

func TestReverseProxyPreservesNonRedirectResponses(t *testing.T) {
	for _, status := range []int{200, 201, 204, 299, 400, 401, 403, 404, 429, 500, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			wantBody := "upstream response"
			if status == http.StatusNoContent {
				wantBody = ""
			}
			reloading := newReloadingUpstream(&upstream{
				host: "enclave.example",
				transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: status,
						Header: http.Header{
							"Content-Type": {"text/plain"},
							"Location":     {"/created-resource"},
						},
						Body: io.NopCloser(strings.NewReader(wantBody)),
					}, nil
				}),
			}, nil)
			proxy := newReverseProxy(reloading, nil)
			recorder := httptest.NewRecorder()
			proxy.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "http://localhost/test", nil))

			if recorder.Code != status || recorder.Body.String() != wantBody {
				t.Errorf("response changed: got %d %q, want %d %q", recorder.Code, recorder.Body.String(), status, wantBody)
			}
			if recorder.Header().Get("Content-Type") != "text/plain" || recorder.Header().Get("Location") != "/created-resource" {
				t.Errorf("non-redirect response headers changed: %v", recorder.Header())
			}
		})
	}
}

func TestVerificationDocumentHandler(t *testing.T) {
	verification := &verificationSummary{
		Enclave:           "router.tinfoil.sh",
		Repo:              "tinfoilsh/cvmimage",
		Project:           "tinfoilsh/confidential-model-router",
		ReleaseTag:        "v1.0.0",
		ReleaseDigest:     "digest-1",
		Platform:          platformSEVSNP,
		TLSKeyFingerprint: "fingerprint-1",
		VerifiedAt:        "2026-08-04T12:30:00Z",
		ExpiresAt:         "2026-08-07T12:30:00Z",
	}
	reloading := newReloadingUpstream(&upstream{
		host:         "router.tinfoil.sh",
		verification: func() *verificationSummary { return verification },
	}, nil)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, verificationPath, nil)

	verificationDocumentHandler(reloading).ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected %d, got %d", http.StatusOK, recorder.Code)
	}
	if recorder.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("expected JSON content type, got %q", recorder.Header().Get("Content-Type"))
	}
	if recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected no-store cache policy, got %q", recorder.Header().Get("Cache-Control"))
	}
	var response map[string]string
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	expected := map[string]string{
		"enclave":             "router.tinfoil.sh",
		"repo":                "tinfoilsh/cvmimage",
		"project":             "tinfoilsh/confidential-model-router",
		"release_tag":         "v1.0.0",
		"release_digest":      "digest-1",
		"platform":            platformSEVSNP,
		"tls_key_fingerprint": "fingerprint-1",
		"verified_at":         "2026-08-04T12:30:00Z",
		"expires_at":          "2026-08-07T12:30:00Z",
	}
	if !maps.Equal(response, expected) {
		t.Fatalf("expected the active verification %v, got %v", expected, response)
	}
}

func TestEnclaveTrustKeepsRepoAndProjectSeparate(t *testing.T) {
	router := tinfoil.EitherPin{Repo: defaultEnclaveRepo, Project: defaultEnclaveRepo}
	cases := []struct {
		name        string
		host        string
		requested   pin
		wantEnclave bool
		wantTrust   tinfoil.Trust
	}{
		{name: "no flags", wantEnclave: false},
		{name: "router repo only", requested: pin{Repo: defaultEnclaveRepo}, wantEnclave: false},
		{name: "host only", host: "enclave.example.com", wantEnclave: true, wantTrust: router},
		{name: "repo", host: "enclave.example.com", requested: pin{Repo: "example/model"}, wantEnclave: true, wantTrust: tinfoil.RepoPin{Repo: "example/model"}},
		{name: "router repo with host", host: "enclave.example.com", requested: pin{Repo: defaultEnclaveRepo}, wantEnclave: true, wantTrust: tinfoil.RepoPin{Repo: defaultEnclaveRepo}},
		{name: "project", host: "enclave.example.com", requested: pin{Project: "example/model"}, wantEnclave: true, wantTrust: tinfoil.ProjectPin{Project: "example/model"}},
		{name: "router project without host", requested: pin{Project: defaultEnclaveRepo}, wantEnclave: true, wantTrust: tinfoil.ProjectPin{Project: defaultEnclaveRepo}},
		{name: "repo and project", host: "enclave.example.com", requested: pin{Repo: "example/model", Project: "example/registry-model"}, wantEnclave: true, wantTrust: tinfoil.EitherPin{Repo: "example/model", Project: "example/registry-model"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := selectsEnclave(tc.host, tc.requested); got != tc.wantEnclave {
				t.Fatalf("selectsEnclave = %v, want %v", got, tc.wantEnclave)
			}
			if !tc.wantEnclave {
				return
			}
			// ProjectPin holds a slice, so trusts compare with DeepEqual.
			if got := enclaveTrust(tc.requested); !reflect.DeepEqual(got, tc.wantTrust) {
				t.Fatalf("enclaveTrust = %#v, want %#v", got, tc.wantTrust)
			}
		})
	}
}

func TestListenerGuardAddressPreservesConfiguredHostAndActualPort(t *testing.T) {
	if got := listenerGuardAddress("localhost:0", "127.0.0.1:43123"); got != "localhost:43123" {
		t.Fatalf("expected configured host with actual port, got %q", got)
	}
}

func TestVerificationDocumentHandlerRejectsOtherMethods(t *testing.T) {
	reloading := newReloadingUpstream(&upstream{}, nil)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, verificationPath, nil)

	verificationDocumentHandler(reloading).ServeHTTP(recorder, request)

	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected %d, got %d", http.StatusMethodNotAllowed, recorder.Code)
	}
	if recorder.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("expected Allow header to contain GET, got %q", recorder.Header().Get("Allow"))
	}
	if recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected no-store cache policy, got %q", recorder.Header().Get("Cache-Control"))
	}
}

func TestHealthzReportsVerifiedUpstream(t *testing.T) {
	verification := &verificationSummary{ReleaseDigest: "digest-1"}
	reloading := newReloadingUpstream(&upstream{
		verification: func() *verificationSummary {
			return verification
		},
	}, nil)
	recorder := httptest.NewRecorder()

	healthzHandler(reloading, new(atomic.Bool)).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, healthzPath, nil))

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected %d with a verified upstream, got %d", http.StatusOK, recorder.Code)
	}
	if recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected no-store cache policy, got %q", recorder.Header().Get("Cache-Control"))
	}
}

func TestHealthzReportsUnavailableWithoutVerifiedUpstream(t *testing.T) {
	reloading := newReloadingUpstream(&upstream{}, nil)
	recorder := httptest.NewRecorder()

	healthzHandler(reloading, new(atomic.Bool)).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, healthzPath, nil))

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected %d without a verified upstream, got %d", http.StatusServiceUnavailable, recorder.Code)
	}
}

func TestHealthzReportsUnavailableWhileDraining(t *testing.T) {
	reloading := newReloadingUpstream(&upstream{
		verification: func() *verificationSummary {
			return &verificationSummary{ReleaseDigest: "digest-1"}
		},
	}, nil)
	var draining atomic.Bool
	draining.Store(true)
	recorder := httptest.NewRecorder()

	healthzHandler(reloading, &draining).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, healthzPath, nil))

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected %d while draining, got %d", http.StatusServiceUnavailable, recorder.Code)
	}
}

func TestHealthzRejectsOtherMethods(t *testing.T) {
	reloading := newReloadingUpstream(&upstream{}, nil)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, healthzPath, nil)

	healthzHandler(reloading, new(atomic.Bool)).ServeHTTP(recorder, request)

	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected %d, got %d", http.StatusMethodNotAllowed, recorder.Code)
	}
}

func TestVerificationDocumentHandlerUsesReloadedUpstream(t *testing.T) {
	verification := func(digest string) func() *verificationSummary {
		return func() *verificationSummary {
			return &verificationSummary{ReleaseDigest: digest}
		}
	}
	reloading := newReloadingUpstream(&upstream{verification: verification("old")}, nil)
	handler := verificationDocumentHandler(reloading)

	reloading.mu.Lock()
	reloading.current = &upstream{verification: verification("new")}
	reloading.mu.Unlock()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, verificationPath, nil))

	var response verificationSummary
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.ReleaseDigest != "new" {
		t.Fatalf("expected reloaded verification, got %q", response.ReleaseDigest)
	}
}

func TestReloadNotifiesAfterVerifiedUpstreamSwap(t *testing.T) {
	initial := &upstream{
		host: "old.example",
		verification: func() *verificationSummary {
			return &verificationSummary{VerifiedAt: "2026-08-05T00:00:00Z"}
		},
	}
	reloading := newReloadingUpstream(initial, func() (*upstream, error) {
		return &upstream{
			host: "new.example",
			verification: func() *verificationSummary {
				return &verificationSummary{VerifiedAt: "2026-08-05T00:01:00Z"}
			},
		}, nil
	})
	notifications := 0
	reloading.onVerificationChange = func(*verificationSummary) { notifications++ }

	next, err := reloading.reload(initial)
	if err != nil {
		t.Fatal(err)
	}
	if next.host != "new.example" {
		t.Fatalf("expected reloaded upstream, got %q", next.host)
	}
	if notifications != 1 {
		t.Fatalf("expected one verification update, got %d", notifications)
	}
}

func TestRoundTripNotifiesWhenInnerTransportReverifiesThenFails(t *testing.T) {
	document := &verificationSummary{VerifiedAt: "2026-08-05T00:00:00Z"}
	initial := &upstream{
		host: "router.example",
		transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			document = &verificationSummary{VerifiedAt: "2026-08-05T00:01:00Z"}
			return nil, errors.New("request failed after re-verification")
		}),
		verification: func() *verificationSummary { return document },
	}
	reloading := newReloadingUpstream(initial, func() (*upstream, error) {
		return nil, errors.New("reload failed")
	})
	var notifiedAt string
	reloading.onVerificationChange = func(document *verificationSummary) {
		notifiedAt = document.VerifiedAt
	}

	request := httptest.NewRequest(http.MethodGet, "https://router.example/test", nil)
	if _, err := reloading.RoundTrip(request); err == nil {
		t.Fatal("expected request failure")
	}
	if notifiedAt != "2026-08-05T00:01:00Z" {
		t.Fatalf("expected updated verification notification, got %q", notifiedAt)
	}
}

func TestVerificationNotificationsAllowClockRegressionOnCurrentUpstream(t *testing.T) {
	document := &verificationSummary{VerifiedAt: "2026-08-05T00:00:00Z"}
	current := &upstream{
		verification: func() *verificationSummary {
			return document
		},
	}
	reloading := newReloadingUpstream(current, nil)
	var notifications []string
	reloading.onVerificationChange = func(document *verificationSummary) {
		notifications = append(notifications, document.VerifiedAt)
	}
	_, generation := reloading.snapshot()

	document = &verificationSummary{VerifiedAt: "2026-08-05T00:02:00Z", Enclave: "router-a.example"}
	reloading.notifyVerificationChange(current, generation)
	document = &verificationSummary{VerifiedAt: "2026-08-05T00:01:00Z", Enclave: "router-a.example"}
	reloading.notifyVerificationChange(current, generation)
	document = &verificationSummary{VerifiedAt: "2026-08-05T00:01:00Z", Enclave: "router-b.example"}
	reloading.notifyVerificationChange(current, generation)

	if len(notifications) != 3 || notifications[2] != "2026-08-05T00:01:00Z" {
		t.Fatalf("expected clock regression and same-time router change, got %v", notifications)
	}
}

func TestVerificationNotificationsIgnoreReplacedUpstream(t *testing.T) {
	current := &upstream{
		verification: func() *verificationSummary {
			return &verificationSummary{VerifiedAt: "2026-08-05T00:00:00Z"}
		},
	}
	reloading := newReloadingUpstream(current, nil)
	reloading.onVerificationChange = func(*verificationSummary) {
		t.Fatal("stale upstream emitted a verification update")
	}
	_, generation := reloading.snapshot()
	reloading.notifyVerificationChange(&upstream{
		verification: func() *verificationSummary {
			return &verificationSummary{VerifiedAt: "2026-08-05T00:01:00Z"}
		},
	}, generation)
}

func TestVerificationNotificationsDetectKeyRotation(t *testing.T) {
	verified := &verificationSummary{VerifiedAt: "2026-10-19T00:00:00Z", TLSKeyFingerprint: "ab"}
	current := &upstream{verification: func() *verificationSummary { return verified }}
	reloading := newReloadingUpstream(current, nil)
	notifications := 0
	reloading.onVerificationChange = func(*verificationSummary) { notifications++ }
	_, generation := reloading.snapshot()
	reloading.notifyVerificationChange(current, generation)
	verified = &verificationSummary{VerifiedAt: "2026-10-19T00:00:00Z", TLSKeyFingerprint: "cd"}
	reloading.notifyVerificationChange(current, generation)
	reloading.notifyVerificationChange(current, generation)
	if notifications != 1 {
		t.Fatalf("expected one notification for the rotated key, got %d", notifications)
	}
}

func TestExtractTokenUsageSupportsChatUsage(t *testing.T) {
	upstreamed, downstreamed, ok := extractTokenUsage([]byte(`{"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}`))
	if !ok {
		t.Fatal("expected usage to be detected")
	}
	if upstreamed != 11 || downstreamed != 7 {
		t.Fatalf("expected 11 upstreamed and 7 downstreamed, got %d and %d", upstreamed, downstreamed)
	}
}

func TestExtractTokenUsageSupportsResponsesUsage(t *testing.T) {
	upstreamed, downstreamed, ok := extractTokenUsage([]byte(`{"usage":{"input_tokens":13,"output_tokens":5}}`))
	if !ok {
		t.Fatal("expected usage to be detected")
	}
	if upstreamed != 13 || downstreamed != 5 {
		t.Fatalf("expected 13 upstreamed and 5 downstreamed, got %d and %d", upstreamed, downstreamed)
	}
}

func TestLocalOnlyGuardHostCheckFlag(t *testing.T) {
	withAllowedHostnames(t, []string{"tinfoil"})
	for _, tc := range []struct {
		name       string
		args       []string
		wantStatus int
	}{
		{name: "default", wantStatus: http.StatusBadRequest},
		{name: "disabled", args: []string{"--" + disableHostCheckFlag}, wantStatus: http.StatusNoContent},
		{name: "explicitly enabled", args: []string{"--" + disableHostCheckFlag + "=false"}, wantStatus: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := disableHostCheck
			flag := rootCmd.Flags().Lookup(disableHostCheckFlag)
			wasChanged := flag.Changed
			t.Cleanup(func() {
				disableHostCheck = previous
				flag.Changed = wasChanged
			})
			if err := rootCmd.ParseFlags(tc.args); err != nil {
				t.Fatal(err)
			}

			for _, addr := range []string{"127.0.0.1:3301", "0.0.0.0:3301"} {
				guard := localOnlyGuard(addr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusNoContent)
				}))
				for _, host := range []string{
					"proxy.internal:8080",
					"proxy.internal",
					"localhost:3001",
					"127.2.3.4:3001",
					"[::1]:3001",
					"tinfoil:3301",
				} {
					t.Run(addr+"/"+host, func(t *testing.T) {
						req := httptest.NewRequest(http.MethodGet, "http://"+host+"/v1/models", nil)
						rec := httptest.NewRecorder()
						guard.ServeHTTP(rec, req)

						wantStatus := tc.wantStatus
						if host == "tinfoil:3301" {
							wantStatus = http.StatusNoContent
						}
						if rec.Code != wantStatus {
							t.Fatalf("expected %d, got %d: %s", wantStatus, rec.Code, rec.Body.String())
						}
					})
				}
			}
		})
	}
}

func TestLocalOnlyGuardAllowsConfiguredContainerHostOnUnspecifiedBind(t *testing.T) {
	withAllowedHostnames(t, []string{"tinfoil"})
	nextCalled := false
	guard := localOnlyGuard("0.0.0.0:3301", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "http://tinfoil:3301/v1", nil)
	req.Host = "tinfoil:3301"
	rec := httptest.NewRecorder()

	guard.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected %d, got %d", http.StatusNoContent, rec.Code)
	}
	if !nextCalled {
		t.Fatal("expected next handler to be called")
	}
}

func TestLocalOnlyGuardAllowsPortlessHostForConfiguredHostname(t *testing.T) {
	withAllowedHostnames(t, []string{"macstudio.tailnet.ts.net"})
	for _, host := range []string{"macstudio.tailnet.ts.net", "macstudio.tailnet.ts.net:3301"} {
		t.Run(host, func(t *testing.T) {
			nextCalled := false
			guard := localOnlyGuard("127.0.0.1:3301", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				nextCalled = true
				w.WriteHeader(http.StatusNoContent)
			}))
			req := httptest.NewRequest(http.MethodGet, "http://"+host+"/v1", nil)
			req.Host = host
			rec := httptest.NewRecorder()

			guard.ServeHTTP(rec, req)

			if rec.Code != http.StatusNoContent {
				t.Fatalf("expected %d, got %d", http.StatusNoContent, rec.Code)
			}
			if !nextCalled {
				t.Fatal("expected next handler to be called")
			}
		})
	}
}

func TestLocalOnlyGuardMatchesConfiguredHostnameCaseInsensitively(t *testing.T) {
	withAllowedHostnames(t, []string{"MacStudio.Tailnet.ts.net"})
	for _, host := range []string{"macstudio.tailnet.ts.net", "MACSTUDIO.TAILNET.TS.NET:3301"} {
		t.Run(host, func(t *testing.T) {
			nextCalled := false
			guard := localOnlyGuard("127.0.0.1:3301", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				nextCalled = true
				w.WriteHeader(http.StatusNoContent)
			}))
			req := httptest.NewRequest(http.MethodGet, "http://"+host+"/v1", nil)
			req.Host = host
			rec := httptest.NewRecorder()

			guard.ServeHTTP(rec, req)

			if rec.Code != http.StatusNoContent {
				t.Fatalf("expected %d, got %d", http.StatusNoContent, rec.Code)
			}
			if !nextCalled {
				t.Fatal("expected next handler to be called")
			}
		})
	}
}

func TestLocalOnlyGuardKeepsPortRequiredForConfiguredHostPort(t *testing.T) {
	withAllowedHostnames(t, []string{"macstudio.tailnet.ts.net:443"})
	guard := localOnlyGuard("127.0.0.1:3301", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("next handler should not be called")
	}))
	req := httptest.NewRequest(http.MethodGet, "http://macstudio.tailnet.ts.net/v1", nil)
	req.Host = "macstudio.tailnet.ts.net"
	rec := httptest.NewRecorder()

	guard.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected %d, got %d", http.StatusBadRequest, rec.Code)
	}
}

func TestLocalOnlyGuardRejectsPortlessHostWithoutConfiguration(t *testing.T) {
	guard := localOnlyGuard("127.0.0.1:3301", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("next handler should not be called")
	}))
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/v1", nil)
	req.Host = "127.0.0.1"
	rec := httptest.NewRecorder()

	guard.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected %d, got %d", http.StatusBadRequest, rec.Code)
	}
}

func TestLocalOnlyGuardRejectsPortlessOSHostnameOnUnspecifiedBind(t *testing.T) {
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		t.Skip("no OS hostname available")
	}
	guard := localOnlyGuard("0.0.0.0:3301", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("next handler should not be called")
	}))
	req := httptest.NewRequest(http.MethodGet, "http://"+hostname+"/v1", nil)
	req.Host = hostname
	rec := httptest.NewRecorder()

	guard.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected %d, got %d", http.StatusBadRequest, rec.Code)
	}
}

func TestLocalOnlyGuardAllowsLoopbackHostOnUnspecifiedBind(t *testing.T) {
	nextCalled := false
	guard := localOnlyGuard("0.0.0.0:3301", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:3301/v1", nil)
	req.Host = "127.0.0.1:3301"
	rec := httptest.NewRecorder()

	guard.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected %d, got %d", http.StatusNoContent, rec.Code)
	}
	if !nextCalled {
		t.Fatal("expected next handler to be called")
	}
}

func TestLocalOnlyGuardRejectsUnexpectedHostOnUnspecifiedBind(t *testing.T) {
	host := unexpectedAllowedHost(t)
	guard := localOnlyGuard("0.0.0.0:3301", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("next handler should not be called")
	}))
	req := httptest.NewRequest(http.MethodGet, "http://"+host+":3301/v1", nil)
	req.Host = host + ":3301"
	rec := httptest.NewRecorder()

	guard.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected %d, got %d", http.StatusBadRequest, rec.Code)
	}
}

func TestLocalOnlyGuardRejectsUnexpectedHostOnLoopbackBind(t *testing.T) {
	guard := localOnlyGuard("127.0.0.1:3301", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("next handler should not be called")
	}))
	req := httptest.NewRequest(http.MethodGet, "http://tinfoil:3301/v1", nil)
	req.Host = "tinfoil:3301"
	rec := httptest.NewRecorder()

	guard.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected %d, got %d", http.StatusBadRequest, rec.Code)
	}
}

func TestLocalOnlyGuardAllowsArbitraryOrigin(t *testing.T) {
	for _, origin := range []string{"tauri://localhost", "https://evil.test"} {
		t.Run(origin, func(t *testing.T) {
			nextCalled := false
			guard := localOnlyGuard("127.0.0.1:3301", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				nextCalled = true
				w.WriteHeader(http.StatusNoContent)
			}))
			req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:3301/v1", nil)
			req.Header.Set("Origin", origin)
			rec := httptest.NewRecorder()

			guard.ServeHTTP(rec, req)

			if rec.Code != http.StatusNoContent {
				t.Fatalf("expected %d, got %d", http.StatusNoContent, rec.Code)
			}
			if !nextCalled {
				t.Fatal("expected next handler to be called")
			}
		})
	}
}

func TestAllowedOriginFlagRemainsAcceptedForCompatibility(t *testing.T) {
	flag := rootCmd.Flags().Lookup("allowed-origin")
	if flag == nil {
		t.Fatal("expected allowed-origin flag to remain registered")
	}
	if flag.Deprecated == "" {
		t.Fatal("expected allowed-origin flag to be deprecated")
	}
}

func withAllowedHostnames(t *testing.T, hosts []string) {
	t.Helper()
	previous := allowedHostnames
	allowedHostnames = hosts
	t.Cleanup(func() {
		allowedHostnames = previous
	})
}

func unexpectedAllowedHost(t *testing.T) string {
	t.Helper()
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range []string{"evil.test", "unexpected.test"} {
		if candidate != hostname {
			return candidate
		}
	}
	t.Fatal("could not choose unexpected host")
	return ""
}

func TestUsageTrackingBodyEmitsNonStreamingUsage(t *testing.T) {
	recorder := newTokenStatsRecorder()
	counter := newTokenCounter(recorder.emit)
	body := newUsageTrackingBody(
		io.NopCloser(strings.NewReader(`{"usage":{"prompt_tokens":3,"completion_tokens":2}}`)),
		"application/json",
		counter,
	)

	if _, err := io.Copy(io.Discard, body); err != nil {
		t.Fatal(err)
	}

	recorder.assertLast(t, 3, 2)
}

func TestStreamParserEmitsUsageDeltas(t *testing.T) {
	recorder := newTokenStatsRecorder()
	counter := newTokenCounter(recorder.emit)
	parser := tokenUsageParser{
		stream: true,
		usage:  responseTokenUsage{counter: counter},
	}

	parser.write([]byte("data: {\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1}}\n\n"))
	parser.write([]byte("data: {\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":4}}\n\n"))
	parser.write([]byte("data: [DONE]\n\n"))
	parser.finalize()

	recorder.assertLast(t, 3, 4)
}

func TestEnsureStreamUsageIncludedAddsRequestOption(t *testing.T) {
	req := httptest.NewRequest(
		http.MethodPost,
		"http://127.0.0.1:3301/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-oss-120b","stream":true,"messages":[]}`),
	)
	req.Header.Set("Content-Type", "application/json")

	if err := ensureStreamUsageIncluded(req); err != nil {
		t.Fatal(err)
	}

	var payload map[string]any
	if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	streamOptions, ok := payload["stream_options"].(map[string]any)
	if !ok {
		t.Fatal("expected stream_options to be added")
	}
	if streamOptions["include_usage"] != true {
		t.Fatalf("expected include_usage to be true, got %v", streamOptions["include_usage"])
	}
	if req.ContentLength <= 0 {
		t.Fatal("expected content length to be updated")
	}
}

func TestEnsureStreamUsageIncludedSkipsNonStreamingRequest(t *testing.T) {
	body := `{"model":"gpt-oss-120b","messages":[]}`
	req := httptest.NewRequest(
		http.MethodPost,
		"http://127.0.0.1:3301/v1/chat/completions",
		strings.NewReader(body),
	)
	req.Header.Set("Content-Type", "application/json")

	if err := ensureStreamUsageIncluded(req); err != nil {
		t.Fatal(err)
	}
	updated, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(updated) != body {
		t.Fatalf("expected body to stay unchanged, got %s", string(updated))
	}
}

func TestEnsureStreamUsageIncludedPreservesExplicitIncludeUsage(t *testing.T) {
	body := `{"model":"gpt-oss-120b","stream":true,"messages":[],"stream_options":{"include_usage":false}}`
	req := httptest.NewRequest(
		http.MethodPost,
		"http://127.0.0.1:3301/v1/chat/completions",
		strings.NewReader(body),
	)
	req.Header.Set("Content-Type", "application/json")

	if err := ensureStreamUsageIncluded(req); err != nil {
		t.Fatal(err)
	}
	updated, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(updated) != body {
		t.Fatalf("expected body to stay unchanged, got %s", string(updated))
	}
}

func TestEnsureStreamUsageIncludedPreservesNumberPrecision(t *testing.T) {
	// 2^53+1 is not representable as float64; a plain unmarshal/marshal
	// round-trip would rewrite it as 9007199254740992.
	req := httptest.NewRequest(
		http.MethodPost,
		"http://127.0.0.1:3301/v1/chat/completions",
		strings.NewReader(`{"model":"gpt-oss-120b","stream":true,"messages":[],"seed":9007199254740993}`),
	)
	req.Header.Set("Content-Type", "application/json")

	if err := ensureStreamUsageIncluded(req); err != nil {
		t.Fatal(err)
	}
	updated, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(updated), `"seed":9007199254740993`) {
		t.Fatalf("expected the seed to survive the rewrite, got %s", updated)
	}
	if !strings.Contains(string(updated), `"include_usage":true`) {
		t.Fatalf("expected include_usage to be added, got %s", updated)
	}
}

func TestEnsureStreamUsageIncludedForwardsMalformedBodiesUntouched(t *testing.T) {
	for name, body := range map[string]string{
		"trailing data": `{"model":"gpt-oss-120b","stream":true,"messages":[]} garbage`,
		"invalid UTF-8": "{\"model\":\"gpt-oss-120b\",\"stream\":true,\"content\":\"\xff\xfe\"}",
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(
				http.MethodPost,
				"http://127.0.0.1:3301/v1/chat/completions",
				strings.NewReader(body),
			)
			req.Header.Set("Content-Type", "application/json")

			if err := ensureStreamUsageIncluded(req); err != nil {
				t.Fatal(err)
			}
			updated, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatal(err)
			}
			if string(updated) != body {
				t.Fatalf("expected the body to stay byte-identical, got %s", updated)
			}
		})
	}
}

func TestLoggingTransportDoesNotProxyAfterUsageRequestReadError(t *testing.T) {
	readErr := errors.New("partial read")
	req := httptest.NewRequest(
		http.MethodPost,
		"http://127.0.0.1:3301/v1/chat/completions",
		errReaderCloser{data: []byte(`{"model":"gpt-oss-120b","stream":true`), err: readErr},
	)
	req.Header.Set("Content-Type", "application/json")
	req.ContentLength = int64(len(`{"model":"gpt-oss-120b","stream":true`))

	transport := &recordingRoundTripper{}
	lt := withLoggingTransport(log.StandardLogger(), transport, newTokenCounter(nil))
	resp, err := lt.RoundTrip(req)
	if !errors.Is(err, readErr) {
		t.Fatalf("expected read error, got response=%v error=%v", resp, err)
	}
	if transport.called {
		t.Fatal("expected upstream transport not to be called")
	}
}

func TestTokenCounterEmitsMonotonicTotals(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	secondStarted := make(chan struct{}, 1)
	firstDone := make(chan struct{})
	var emitted []tokenStatsMessage
	var emittedMu sync.Mutex

	counter := newTokenCounter(func(msg tokenStatsMessage) error {
		emittedMu.Lock()
		if len(emitted) == 0 {
			emittedMu.Unlock()
			close(firstStarted)
			<-releaseFirst
		} else {
			emittedMu.Unlock()
			secondStarted <- struct{}{}
		}
		emittedMu.Lock()
		emitted = append(emitted, msg)
		emittedMu.Unlock()
		return nil
	})

	go func() {
		counter.add(1, 0)
		close(firstDone)
	}()

	<-firstStarted
	secondDone := make(chan struct{})
	go func() {
		counter.add(2, 0)
		close(secondDone)
	}()

	select {
	case <-secondDone:
	case <-time.After(time.Second):
		t.Fatal("second token update blocked on first stdout emit")
	}

	select {
	case <-secondStarted:
		t.Fatal("second emit started before first emit completed")
	case <-time.After(25 * time.Millisecond):
	}

	close(releaseFirst)
	<-firstDone
	select {
	case <-secondStarted:
	case <-time.After(time.Second):
		t.Fatal("second emit did not start")
	}
	eventually(t, func() bool {
		emittedMu.Lock()
		defer emittedMu.Unlock()
		return len(emitted) == 2
	})

	emittedMu.Lock()
	defer emittedMu.Unlock()
	if len(emitted) != 2 {
		t.Fatalf("expected two emissions, got %d", len(emitted))
	}
	if emitted[0].Upstreamed != 1 || emitted[1].Upstreamed != 3 {
		t.Fatalf("expected monotonic upstream totals [1, 3], got [%d, %d]", emitted[0].Upstreamed, emitted[1].Upstreamed)
	}
}

func TestStreamParserCapsUnterminatedLine(t *testing.T) {
	parser := tokenUsageParser{stream: true}
	parser.write(bytes.Repeat([]byte("x"), maxTokenUsageBodySize+1))

	if len(parser.line) > maxTokenUsageBodySize {
		t.Fatalf("stream line grew beyond cap: %d", len(parser.line))
	}
	if !parser.lineTooBig {
		t.Fatal("expected oversized line to be marked")
	}
}

func TestStreamParserCapsEventDataAndRecovers(t *testing.T) {
	recorder := newTokenStatsRecorder()
	counter := newTokenCounter(recorder.emit)
	parser := tokenUsageParser{
		stream: true,
		usage:  responseTokenUsage{counter: counter},
	}

	parser.write([]byte("data: "))
	parser.write(bytes.Repeat([]byte("x"), maxTokenUsageBodySize+1))
	parser.write([]byte("\n\n"))
	if len(parser.eventData) > 0 || parser.eventBytes > 0 || parser.eventTooBig {
		t.Fatalf("expected oversized event to be discarded, got eventData=%d eventBytes=%d eventTooBig=%v", len(parser.eventData), parser.eventBytes, parser.eventTooBig)
	}

	parser.write([]byte("data: {\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":6}}\n\n"))
	parser.finalize()

	recorder.assertLast(t, 5, 6)
}

func TestReloadingUpstreamRetriesAgainstNewRouter(t *testing.T) {
	failing := &stubUpstreamTransport{err: errors.New("connection refused")}
	healthy := &stubUpstreamTransport{}
	buildCalls := 0
	ru := newReloadingUpstream(
		&upstream{host: "old.tinfoil.sh", transport: failing},
		func() (*upstream, error) {
			buildCalls++
			return &upstream{host: "new.tinfoil.sh", transport: healthy}, nil
		},
	)

	req := httptest.NewRequest(http.MethodGet, "https://old.tinfoil.sh/v1/models", nil)
	resp, err := ru.RoundTrip(req)
	if err != nil {
		t.Fatalf("expected retry to succeed, got %v", err)
	}
	resp.Body.Close()
	if buildCalls != 1 {
		t.Fatalf("expected one rebuild, got %d", buildCalls)
	}
	if len(healthy.hosts) != 1 || healthy.hosts[0] != "new.tinfoil.sh" {
		t.Fatalf("expected retry against new router, got %v", healthy.hosts)
	}
	if ru.get().host != "new.tinfoil.sh" {
		t.Fatalf("expected current upstream to be swapped, got %s", ru.get().host)
	}
}

func TestReloadingUpstreamReplaysBufferedBody(t *testing.T) {
	failing := &stubUpstreamTransport{err: errors.New("connection reset")}
	healthy := &stubUpstreamTransport{}
	ru := newReloadingUpstream(
		&upstream{host: "old.tinfoil.sh", transport: failing},
		func() (*upstream, error) {
			return &upstream{host: "new.tinfoil.sh", transport: healthy}, nil
		},
	)

	payload := `{"model":"gpt-oss-120b"}`
	req := httptest.NewRequest(http.MethodPost, "https://old.tinfoil.sh/v1/chat/completions", strings.NewReader(payload))
	req.Header.Set("Idempotency-Key", "req-1")
	setRequestBody(req, []byte(payload))

	resp, err := ru.RoundTrip(req)
	if err != nil {
		t.Fatalf("expected retry to succeed, got %v", err)
	}
	resp.Body.Close()
	if len(healthy.bodies) != 1 || healthy.bodies[0] != payload {
		t.Fatalf("expected replayed body %q, got %v", payload, healthy.bodies)
	}
}

func TestReloadingUpstreamReloadsWithoutRetryWhenBodyNotReplayable(t *testing.T) {
	failing := &stubUpstreamTransport{err: errors.New("connection reset")}
	healthy := &stubUpstreamTransport{}
	ru := newReloadingUpstream(
		&upstream{host: "old.tinfoil.sh", transport: failing},
		func() (*upstream, error) {
			return &upstream{host: "new.tinfoil.sh", transport: healthy}, nil
		},
	)

	req := httptest.NewRequest(http.MethodPost, "https://old.tinfoil.sh/v1/chat/completions", strings.NewReader("{}"))
	req.Header.Set("Idempotency-Key", "req-1")
	if _, err := ru.RoundTrip(req); err == nil {
		t.Fatal("expected original error when body cannot be replayed")
	}
	if len(healthy.hosts) != 0 {
		t.Fatalf("expected no retry, got requests to %v", healthy.hosts)
	}
	if ru.get().host != "new.tinfoil.sh" {
		t.Fatal("expected upstream to be reloaded for subsequent requests")
	}
}

func TestReloadingUpstreamDoesNotRetryNonIdempotentRequest(t *testing.T) {
	failing := &stubUpstreamTransport{err: errors.New("connection reset")}
	healthy := &stubUpstreamTransport{}
	ru := newReloadingUpstream(
		&upstream{host: "old.tinfoil.sh", transport: failing},
		func() (*upstream, error) {
			return &upstream{host: "new.tinfoil.sh", transport: healthy}, nil
		},
	)

	payload := `{"model":"gpt-oss-120b"}`
	req := httptest.NewRequest(http.MethodPost, "https://old.tinfoil.sh/v1/chat/completions", strings.NewReader(payload))
	setRequestBody(req, []byte(payload))

	if _, err := ru.RoundTrip(req); err == nil {
		t.Fatal("expected original error for non-idempotent request")
	}
	if len(healthy.hosts) != 0 {
		t.Fatalf("expected no retry, got requests to %v", healthy.hosts)
	}
	if ru.get().host != "new.tinfoil.sh" {
		t.Fatal("expected upstream to be reloaded for subsequent requests")
	}
}

func TestReloadingUpstreamCoolsDownAfterFailedReload(t *testing.T) {
	failing := &stubUpstreamTransport{err: errors.New("connection refused")}
	buildCalls := 0
	ru := newReloadingUpstream(
		&upstream{host: "old.tinfoil.sh", transport: failing},
		func() (*upstream, error) {
			buildCalls++
			return nil, errors.New("no routers available")
		},
	)

	for range 2 {
		req := httptest.NewRequest(http.MethodGet, "https://old.tinfoil.sh/v1/models", nil)
		if _, err := ru.RoundTrip(req); err == nil {
			t.Fatal("expected request to fail while upstream is down")
		}
	}
	if buildCalls != 1 {
		t.Fatalf("expected cooldown to allow one rebuild, got %d", buildCalls)
	}
}

func TestReloadingUpstreamSkipsReloadOnConfigurationError(t *testing.T) {
	failing := &stubUpstreamTransport{err: fmt.Errorf("refused: %w", tinfoil.ErrConfiguration)}
	buildCalls := 0
	ru := newReloadingUpstream(
		&upstream{host: "old.tinfoil.sh", transport: failing},
		func() (*upstream, error) {
			buildCalls++
			return nil, errors.New("unexpected reload")
		},
	)

	req := httptest.NewRequest(http.MethodGet, "https://old.tinfoil.sh/v1/realtime", nil)
	if _, err := ru.RoundTrip(req); !errors.Is(err, tinfoil.ErrConfiguration) {
		t.Fatalf("expected the configuration error, got %v", err)
	}
	if buildCalls != 0 {
		t.Fatalf("expected no router reselection, got %d rebuilds", buildCalls)
	}
}

func TestReloadingUpstreamSkipsReloadWhenClientCanceled(t *testing.T) {
	failing := &stubUpstreamTransport{err: errors.New("context canceled")}
	buildCalls := 0
	ru := newReloadingUpstream(
		&upstream{host: "old.tinfoil.sh", transport: failing},
		func() (*upstream, error) {
			buildCalls++
			return nil, errors.New("unexpected rebuild")
		},
	)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "https://old.tinfoil.sh/v1/models", nil).WithContext(ctx)
	if _, err := ru.RoundTrip(req); err == nil {
		t.Fatal("expected canceled request to fail")
	}
	if buildCalls != 0 {
		t.Fatalf("expected no rebuild for canceled request, got %d", buildCalls)
	}
}

type stubUpstreamTransport struct {
	mu     sync.Mutex
	err    error
	hosts  []string
	bodies []string
}

func (s *stubUpstreamTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hosts = append(s.hosts, req.URL.Host)
	if req.Body != nil && req.Body != http.NoBody {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		s.bodies = append(s.bodies, string(body))
	}
	if s.err != nil {
		return nil, s.err
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Body:       io.NopCloser(strings.NewReader("{}")),
		Header:     make(http.Header),
	}, nil
}

func eventually(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.After(time.Second)
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if condition() {
			return
		}
		select {
		case <-deadline:
			t.Fatal("condition was not met")
		case <-ticker.C:
		}
	}
}

type tokenStatsRecorder struct {
	mu      sync.Mutex
	emitted []tokenStatsMessage
}

func newTokenStatsRecorder() *tokenStatsRecorder {
	return &tokenStatsRecorder{}
}

func (r *tokenStatsRecorder) emit(msg tokenStatsMessage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.emitted = append(r.emitted, msg)
	return nil
}

func (r *tokenStatsRecorder) assertLast(t *testing.T, upstreamed, downstreamed uint64) {
	t.Helper()
	eventually(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		if len(r.emitted) == 0 {
			return false
		}
		last := r.emitted[len(r.emitted)-1]
		return last.Upstreamed == upstreamed && last.Downstreamed == downstreamed
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	last := r.emitted[len(r.emitted)-1]
	if last.Upstreamed != upstreamed || last.Downstreamed != downstreamed {
		t.Fatalf("expected %d upstreamed and %d downstreamed, got %d and %d", upstreamed, downstreamed, last.Upstreamed, last.Downstreamed)
	}
}

type errReaderCloser struct {
	data []byte
	err  error
}

func (r errReaderCloser) Read(p []byte) (int, error) {
	copy(p, r.data)
	return len(r.data), r.err
}

func (r errReaderCloser) Close() error {
	return nil
}

type recordingRoundTripper struct {
	called bool
}

func (r *recordingRoundTripper) RoundTrip(_ *http.Request) (*http.Response, error) {
	r.called = true
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Body:       io.NopCloser(strings.NewReader("{}")),
		Header:     make(http.Header),
	}, nil
}

func TestReadEnclaveConfigRequiresHostJSONAndNoPins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tinfoil-config.json")
	if err := os.WriteFile(path, []byte(`{"cvm-version": "test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	yaml := filepath.Join(t.TempDir(), "tinfoil-config.yml")
	if err := os.WriteFile(yaml, []byte("cvm-version: test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		path    string
		unset   bool
		host    string
		pin     pin
		want    string
		wantErr bool
	}{
		{name: "unset", unset: true, host: "enclave.example.com"},
		{name: "set but empty", host: "enclave.example.com", wantErr: true},
		{name: "with host", path: path, host: "enclave.example.com", want: `{"cvm-version": "test"}`},
		{name: "without host", path: path, wantErr: true},
		{name: "with repo", path: path, host: "enclave.example.com", pin: pin{Repo: "example/model"}, wantErr: true},
		{name: "with project", path: path, host: "enclave.example.com", pin: pin{Project: "example/model"}, wantErr: true},
		{name: "missing file", path: filepath.Join(t.TempDir(), "missing.json"), host: "enclave.example.com", wantErr: true},
		{name: "empty file", path: empty, host: "enclave.example.com", wantErr: true},
		{name: "yaml file", path: yaml, host: "enclave.example.com", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := readEnclaveConfig(tc.path, !tc.unset, tc.host, tc.pin)
			if (err != nil) != tc.wantErr {
				t.Fatalf("readEnclaveConfig error = %v, wantErr %v", err, tc.wantErr)
			}
			if string(got) != tc.want {
				t.Fatalf("readEnclaveConfig = %q, want %q", got, tc.want)
			}
		})
	}
}
