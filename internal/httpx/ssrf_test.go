package httpx

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"monstrobook/internal/testassert"
)

func TestPublicAddress(t *testing.T) {
	for ip, want := range map[string]bool{
		"8.8.8.8": true, "127.0.0.1": false, "10.0.0.1": false, "100.64.0.1": false,
		"0.0.1.1": false, "169.254.1.1": false, "::1": false, "2606:4700::1": true,
	} {
		if got := publicAddress(netip.MustParseAddr(ip)); got != want {
			t.Errorf("publicAddress(%s) = %v, want %v", ip, got, want)
		}
	}
}

func TestSafeClientBlocksLoopbackUnlessWhitelisted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("png"))
	}))
	defer srv.Close()
	fetch := func() error {
		resp, err := NewSafeClient().Get(srv.URL)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	}
	t.Setenv("SSRF_REQUEST_FILTER_WHITELIST", "")
	if err := fetch(); err == nil {
		t.Fatal("loopback request was allowed")
	}
	t.Setenv("SSRF_REQUEST_FILTER_WHITELIST", "127.0.0.1")
	testassert.NoError(t, fetch())
	t.Setenv("SSRF_REQUEST_FILTER_WHITELIST", "")
	t.Setenv("DISABLE_SSRF_REQUEST_FILTER", "1")
	if err := fetch(); err != nil {
		t.Fatalf("filter disabled but request failed: %v", err)
	}
}

func TestSafeClientProxySupportHonorsHTTPProxy(t *testing.T) {
	var proxied atomic.Bool
	var gotHost string
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Store(true)
		gotHost = r.Host
		_, _ = w.Write([]byte("via-proxy"))
	}))
	defer proxySrv.Close()

	t.Setenv("EXP_PROXY_SUPPORT", "1")
	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("NO_PROXY", "")

	resp, err := NewSafeClient().Get("http://example.invalid/cover.jpg")
	if err != nil {
		t.Fatalf("proxied request failed: %v", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	testassert.NoError(t, readErr)
	if !proxied.Load() || gotHost != "example.invalid" || string(body) != "via-proxy" {
		t.Fatalf("proxied=%v host=%q body=%q", proxied.Load(), gotHost, body)
	}
}

func TestSafeClientBlocksRedirectToLoopback(t *testing.T) {
	var secretHit atomic.Bool
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/secret" {
			secretHit.Store(true)
			_, _ = w.Write([]byte("secret"))
			return
		}
		http.Redirect(w, r, srvURL+"/secret", http.StatusFound)
	}))
	defer srv.Close()
	srvURL = srv.URL

	// Allow initial hop via localhost while keeping 127.0.0.1 blocked.
	t.Setenv("SSRF_REQUEST_FILTER_WHITELIST", "localhost")
	t.Setenv("DISABLE_SSRF_REQUEST_FILTER", "")
	t.Setenv("EXP_PROXY_SUPPORT", "")

	startURL := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)
	resp, err := NewSafeClient().Get(startURL + "/start")
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("redirect to 127.0.0.1 succeeded, want SSRF block")
	}
	if !strings.Contains(err.Error(), "127.0.0.1") || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("unexpected error for loopback redirect: %v", err)
	}
	if secretHit.Load() {
		t.Fatal("redirect target /secret was reached despite SSRF block")
	}
}

func TestSafeClientCapsRedirectsAtFive(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/done" {
			_, _ = w.Write([]byte("ok"))
			return
		}
		rem, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/hop/"))
		if rem <= 0 {
			http.Redirect(w, r, "/done", http.StatusFound)
			return
		}
		http.Redirect(w, r, fmt.Sprintf("/hop/%d", rem-1), http.StatusFound)
	}))
	defer srv.Close()

	t.Setenv("SSRF_REQUEST_FILTER_WHITELIST", "127.0.0.1")
	t.Setenv("DISABLE_SSRF_REQUEST_FILTER", "")
	t.Setenv("EXP_PROXY_SUPPORT", "")

	client := NewSafeClient()

	// 5 redirects (/hop/4 -> /hop/3 -> /hop/2 -> /hop/1 -> /hop/0 -> /done) succeed.
	resp, err := client.Get(srv.URL + "/hop/4")
	if err != nil {
		t.Fatalf("5 redirects failed: %v", err)
	}
	_ = resp.Body.Close()

	// 6 redirects (/hop/5 -> ... -> /done) hit the 5-redirect cap.
	resp, err = client.Get(srv.URL + "/hop/5")
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("6 redirects succeeded, want 5-redirect cap error")
	}
	if !strings.Contains(err.Error(), "stopped after 5 redirects") {
		t.Fatalf("unexpected error for 6 redirects: %v", err)
	}
}

func TestSafeClientDefaultsWhitelistCaseAndProxy(t *testing.T) {
	t.Setenv("EXP_PROXY_SUPPORT", "")
	t.Setenv("DISABLE_SSRF_REQUEST_FILTER", "")
	t.Setenv("SSRF_REQUEST_FILTER_WHITELIST", "LOCALHOST")

	p := policyFromEnv()
	if !p.exempt("localhost") || !p.exempt("LocalHost") {
		t.Fatalf("expected case-insensitive whitelist match for localhost")
	}

	tr := NewSafeClient().Transport.(*http.Transport)
	if tr.Proxy != nil {
		t.Errorf("expected Proxy == nil when EXP_PROXY_SUPPORT is unset")
	}
	if tr.TLSHandshakeTimeout == 0 || tr.IdleConnTimeout == 0 || tr.MaxIdleConns == 0 || tr.ExpectContinueTimeout == 0 {
		t.Errorf("expected non-zero transport timeouts/limits, got %+v", tr)
	}

	t.Setenv("EXP_PROXY_SUPPORT", "1")
	trProxy := NewSafeClient().Transport.(*http.Transport)
	if trProxy.Proxy == nil {
		t.Errorf("expected Proxy != nil when EXP_PROXY_SUPPORT=1")
	}
}
