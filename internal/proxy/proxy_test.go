package proxy_test

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/orchivio/worker-podman/internal/proxy"
)

// echoUpstream returns the received headers as JSON-less text lines.
func echoUpstream(t *testing.T) (*url.URL, *http.Header) {
	t.Helper()
	var seen http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		seen.Set("X-Seen-Host", r.Host)
		w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return u, &seen
}

func TestProxyReplacesAPIKey(t *testing.T) {
	up, seen := echoUpstream(t)
	h := proxy.New(proxy.Config{Upstream: up, APIKey: "real-key"})
	req := httptest.NewRequest("POST", "/v1/messages", nil)
	req.Header.Set("x-api-key", "dummy")
	req.Header.Set("Authorization", "Bearer dummy")
	req.Header.Set("Proxy-Authorization", "Basic dummy")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.String() != "ok" {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
	if got := seen.Get("x-api-key"); got != "real-key" {
		t.Errorf("x-api-key = %q", got)
	}
	if seen.Get("Authorization") != "" || seen.Get("Proxy-Authorization") != "" {
		t.Errorf("leaked auth headers: %v", *seen)
	}
	if seen.Get("X-Seen-Host") != up.Host {
		t.Errorf("host = %q, want %q", seen.Get("X-Seen-Host"), up.Host)
	}
}

func TestProxyUsesOAuthBearer(t *testing.T) {
	up, seen := echoUpstream(t)
	h := proxy.New(proxy.Config{Upstream: up, OAuthToken: "tok"})
	req := httptest.NewRequest("POST", "/v1/messages", nil)
	req.Header.Set("x-api-key", "dummy")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if got := seen.Get("Authorization"); got != "Bearer tok" {
		t.Errorf("Authorization = %q", got)
	}
	if seen.Get("x-api-key") != "" {
		t.Errorf("x-api-key leaked")
	}
	if got := seen.Get("anthropic-beta"); got != "oauth-2025-04-20" {
		t.Errorf("anthropic-beta = %q", got)
	}
}

func TestProxyAppendsOAuthBetaToExisting(t *testing.T) {
	up, seen := echoUpstream(t)
	h := proxy.New(proxy.Config{Upstream: up, OAuthToken: "tok"})
	req := httptest.NewRequest("POST", "/", nil)
	req.Header.Set("anthropic-beta", "custom, other")
	h.ServeHTTP(httptest.NewRecorder(), req)
	// semantics: comma-joined single header, oauth token appended last
	if got := seen.Get("anthropic-beta"); got != "custom,other,oauth-2025-04-20" {
		t.Errorf("anthropic-beta = %q", got)
	}
}

func TestProxyDoesNotDuplicateOAuthBeta(t *testing.T) {
	up, seen := echoUpstream(t)
	h := proxy.New(proxy.Config{Upstream: up, OAuthToken: "tok"})
	req := httptest.NewRequest("POST", "/", nil)
	req.Header.Add("anthropic-beta", "a,oauth-2025-04-20")
	req.Header.Add("anthropic-beta", "b")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if got := seen.Get("anthropic-beta"); got != "a,oauth-2025-04-20,b" {
		t.Errorf("anthropic-beta = %q", got)
	}
}

func TestProxyAPIKeyModeLeavesBetaUntouched(t *testing.T) {
	up, seen := echoUpstream(t)
	h := proxy.New(proxy.Config{Upstream: up, APIKey: "k"})
	req := httptest.NewRequest("POST", "/", nil)
	req.Header.Set("anthropic-beta", "custom")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if got := seen.Get("anthropic-beta"); got != "custom" {
		t.Errorf("anthropic-beta = %q", got)
	}
}

func TestProxyRejectsAbsoluteFormToOtherHost(t *testing.T) {
	up, seen := echoUpstream(t)
	h := proxy.New(proxy.Config{Upstream: up, APIKey: "k"})
	req := httptest.NewRequest("GET", "http://other.example/x", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("code = %d", rec.Code)
	}
	if len(*seen) != 0 {
		t.Errorf("upstream was contacted")
	}
}

func TestProxyRejectsConnectNotAllowed(t *testing.T) {
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		if c, err := target.Accept(); err == nil {
			c.Close()
			accepted <- struct{}{}
		}
	}()
	up, _ := echoUpstream(t)
	h := proxy.New(proxy.Config{Upstream: up, APIKey: "k", AllowConnect: []string{"ok.example:443"}})
	req := httptest.NewRequest("CONNECT", target.Addr().String(), nil)
	req.Host = target.Addr().String()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("code = %d", rec.Code)
	}
	select {
	case <-accepted:
		t.Fatal("proxy dialed a denied target")
	case <-time.After(200 * time.Millisecond):
	}
}

// foreignNets stands in for the proxy's interface addresses: a subnet that
// contains neither the test host's addresses nor loopback.
func foreignNets() ([]net.Addr, error) {
	_, n, _ := net.ParseCIDR("203.0.113.1/24")
	return []net.Addr{n}, nil
}

// hostEcho starts an echo server on a non-loopback IPv4 address of the test
// host and returns its address. It skips when the host cannot reach itself
// there (some endpoint filters intercept connections to the own LAN address).
func hostEcho(t *testing.T) string {
	t.Helper()
	addrs, _ := net.InterfaceAddrs()
	i := slices.IndexFunc(addrs, func(a net.Addr) bool {
		n, ok := a.(*net.IPNet)
		return ok && !n.IP.IsLoopback() && n.IP.To4() != nil
	})
	if i < 0 {
		t.Skip("no non-loopback IPv4 address")
	}
	l, err := net.Listen("tcp", net.JoinHostPort(addrs[i].(*net.IPNet).IP.String(), "0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	if !echoes(l.Addr().String()) {
		t.Skip("host cannot reach its own address " + l.Addr().String())
	}
	return l.Addr().String()
}

func echoes(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(time.Second))
	io.WriteString(c, "x")
	_, err = io.ReadFull(c, make([]byte, 1))
	return err == nil
}

func TestProxyAllowsConnectListed(t *testing.T) {
	addr := hostEcho(t)
	up, _ := echoUpstream(t)
	srv := httptest.NewServer(proxy.New(proxy.Config{Upstream: up, APIKey: "k", AllowConnect: []string{addr}, InterfaceAddrs: foreignNets}))
	defer srv.Close()

	c, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "CONNECT "+addr+" HTTP/1.1\r\nHost: "+addr+"\r\n\r\n")
	const want = "HTTP/1.1 200 Connection Established\r\n\r\n"
	buf := make([]byte, len(want))
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != want {
		t.Fatalf("handshake %q err=%v", buf, err)
	}
	io.WriteString(c, "ping")
	got := make([]byte, 4)
	if _, err := io.ReadFull(c, got); err != nil || string(got) != "ping" {
		t.Fatalf("tunnel %q err=%v", got, err)
	}
}

func TestProxyAllowsConnectHostCaseInsensitive(t *testing.T) {
	up, _ := echoUpstream(t)
	h := proxy.New(proxy.Config{Upstream: up, APIKey: "k", AllowConnect: []string{"LOCALHOST:1"}, InterfaceAddrs: foreignNets})
	req := httptest.NewRequest("CONNECT", "localhost:1", nil)
	req.Host = "localhost:1"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	// passes the allowlist, then is refused as loopback (not "not allowed")
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "local") {
		t.Fatalf("code = %d body %q", rec.Code, rec.Body.String())
	}
}

// TestProxyRefusesConnectToLocalTargets: an allowlisted entry must not reach
// loopback or a subnet the proxy itself sits in (other runs' proxies).
func TestProxyRefusesConnectToLocalTargets(t *testing.T) {
	loop, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer loop.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		if c, err := loop.Accept(); err == nil {
			c.Close()
			accepted <- struct{}{}
		}
	}()
	ownNet := func() ([]net.Addr, error) {
		_, n, _ := net.ParseCIDR("10.89.0.5/24")
		return []net.Addr{n}, nil
	}
	cases := []string{loop.Addr().String(), "10.89.0.7:8090", "0.0.0.0:8090", "[::1]:8090", "localhost:8090"}
	up, _ := echoUpstream(t)
	h := proxy.New(proxy.Config{Upstream: up, APIKey: "k", AllowConnect: cases, InterfaceAddrs: ownNet})
	for _, target := range cases {
		req := httptest.NewRequest("CONNECT", target, nil)
		req.Host = target
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: code = %d, want 403", target, rec.Code)
		}
	}
	select {
	case <-accepted:
		t.Fatal("proxy dialed a loopback target")
	case <-time.After(200 * time.Millisecond):
	}
}

func TestValidateRejectsBadConfig(t *testing.T) {
	u, _ := url.Parse("https://api.anthropic.com")
	cases := map[string]proxy.Config{
		"none":         {Upstream: u},
		"both":         {Upstream: u, APIKey: "a", OAuthToken: "b"},
		"nil upstream": {APIKey: "a"},
	}
	for name, cfg := range cases {
		if err := proxy.Validate(cfg); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	for name, raw := range map[string]string{"http remote": "http://api.example.com", "localhost lookalike": "http://localhost.evil.com", "ftp": "ftp://localhost", "no host": "https://"} {
		bad, _ := url.Parse(raw)
		if err := proxy.Validate(proxy.Config{Upstream: bad, APIKey: "a"}); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	for _, raw := range []string{"https://api.anthropic.com", "http://127.0.0.1:1", "http://localhost:1", "http://[::1]:1"} {
		ok, _ := url.Parse(raw)
		if err := proxy.Validate(proxy.Config{Upstream: ok, APIKey: "a"}); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
}
