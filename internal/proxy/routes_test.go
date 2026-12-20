package proxy_test

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/orchivio/worker-podman/internal/proxy"
)

type seenRequest struct {
	header  http.Header
	path    string
	rawPath string // escaped form, as sent on the wire
	query   string
}

// routeFixture starts a TLS target and a proxy with one route "nexus".
func routeFixture(t *testing.T, base string, auth *proxy.Auth) (http.Handler, *seenRequest) {
	t.Helper()
	seen := &seenRequest{}
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.header = r.Header.Clone()
		seen.path = r.URL.Path
		seen.rawPath = r.URL.EscapedPath()
		seen.query = r.URL.RawQuery
		w.Write([]byte("target"))
	}))
	t.Cleanup(ts.Close)
	up, _ := url.Parse("https://api.example.com")
	cfg := proxy.Config{
		Upstream: up, APIKey: "k",
		Routes:    []proxy.Route{{Name: "nexus", URL: ts.URL + base, Auth: auth}},
		Transport: ts.Client().Transport,
	}
	if err := proxy.Validate(cfg); err != nil {
		t.Fatal(err)
	}
	return proxy.New(cfg), seen
}

func doRoute(h http.Handler, target string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", target, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestRouteInjectsBasic(t *testing.T) {
	h, seen := routeFixture(t, "/", &proxy.Auth{Type: "basic", Username: "u", Secret: "s"})
	doRoute(h, "/routes/nexus/a", map[string]string{"Authorization": "Bearer evil"})
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("u:s"))
	if got := seen.header.Values("Authorization"); len(got) != 1 || got[0] != want {
		t.Fatalf("Authorization = %v, want %q", got, want)
	}
}

func TestRouteInjectsBearer(t *testing.T) {
	h, seen := routeFixture(t, "/", &proxy.Auth{Type: "bearer", Secret: "tok"})
	doRoute(h, "/routes/nexus/a", map[string]string{"Authorization": "Bearer evil", "x-api-key": "evil"})
	if got := seen.header.Values("Authorization"); len(got) != 1 || got[0] != "Bearer tok" {
		t.Fatalf("Authorization = %v", got)
	}
	if seen.header.Get("x-api-key") != "" {
		t.Fatal("x-api-key leaked")
	}
}

func TestRouteInjectsHeader(t *testing.T) {
	h, seen := routeFixture(t, "/", &proxy.Auth{Type: "header", HeaderName: "X-Token", Secret: "s3"})
	doRoute(h, "/routes/nexus/a", map[string]string{"X-Token": "evil", "Authorization": "Bearer evil"})
	if got := seen.header.Values("X-Token"); len(got) != 1 || got[0] != "s3" {
		t.Fatalf("X-Token = %v", got)
	}
	if seen.header.Get("Authorization") != "" {
		t.Fatal("Authorization leaked")
	}
}

func TestRouteJoinsBasePath(t *testing.T) {
	h, seen := routeFixture(t, "/repository/maven/", nil)
	doRoute(h, "/routes/nexus/org/a.pom?x=1", nil)
	if seen.path != "/repository/maven/org/a.pom" || seen.query != "x=1" {
		t.Fatalf("path=%q query=%q", seen.path, seen.query)
	}
}

func TestRouteRejectsDotSegments(t *testing.T) {
	cases := []string{
		"/routes/nexus/../../etc",
		"/routes/nexus/%2e%2e/x",
		"/routes/nexus/%2e%2e/%2E%2e/etc",
		"/routes/nexus/a%2F..%2F..%2Fetc",
		"/routes/nexus/a/./b",
		"/routes/nexus/a/..%5C..%5Cetc",
		"/routes/nexus%2F..%2Fx",
		"/routes/nexus/..;/..;/etc",
		"/routes/nexus/a/.;x=1/b",
		"/routes/nexus/%252e%252e/etc",
		"/routes/nexus/a%252F..%252Fetc",
	}
	for _, in := range cases {
		t.Run(in, func(t *testing.T) {
			h, seen := routeFixture(t, "/repository/maven/", nil)
			rec := doRoute(h, in, nil)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}
			if seen.header != nil {
				t.Fatalf("target was hit with path %q", seen.path)
			}
		})
	}
}

func TestRouteKeepsEncodedPercent(t *testing.T) {
	h, seen := routeFixture(t, "/repository/maven/", nil)
	rec := doRoute(h, "/routes/nexus/100%25/a;v=1.pom", nil)
	if rec.Code == http.StatusBadRequest || seen.path != "/repository/maven/100%/a;v=1.pom" {
		t.Fatalf("status=%d path=%q", rec.Code, seen.path)
	}
}

func TestRouteKeepsTrailingSlash(t *testing.T) {
	h, seen := routeFixture(t, "/repository/maven/", nil)
	doRoute(h, "/routes/nexus/org/", nil)
	if seen.path != "/repository/maven/org/" {
		t.Fatalf("path = %q", seen.path)
	}
}

func TestRouteKeepsEscapedSlash(t *testing.T) {
	h, seen := routeFixture(t, "/repository/npm/", nil)
	doRoute(h, "/routes/nexus/@scope%2Fpkg", nil)
	if seen.rawPath != "/repository/npm/@scope%2Fpkg" {
		t.Fatalf("raw path = %q", seen.rawPath)
	}
}

func TestRouteBareNameHitsBase(t *testing.T) {
	h, seen := routeFixture(t, "/repository/maven", nil)
	doRoute(h, "/routes/nexus", nil)
	if seen.path != "/repository/maven/" {
		t.Fatalf("path = %q", seen.path)
	}
}

func TestRouteUnknownIs404(t *testing.T) {
	h, _ := routeFixture(t, "/", nil)
	if rec := doRoute(h, "/routes/nope/a", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestRouteWithoutAuthForwardsPlain(t *testing.T) {
	h, seen := routeFixture(t, "/", nil)
	rec := doRoute(h, "/routes/nexus/a", nil)
	if rec.Code != 200 || rec.Body.String() != "target" || seen.header.Get("Authorization") != "" {
		t.Fatalf("code=%d body=%q hdr=%v", rec.Code, rec.Body.String(), seen.header)
	}
}

func TestHealthz(t *testing.T) {
	h, _ := routeFixture(t, "/", nil)
	rec := doRoute(h, "/healthz", nil)
	if rec.Code != 200 || rec.Body.String() != "ok" {
		t.Fatalf("code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestValidateRejectsBadRoutes(t *testing.T) {
	up, _ := url.Parse("https://api.example.com")
	cases := map[string]proxy.Route{
		"http url":       {Name: "nexus", URL: "http://x.example/"},
		"upper name":     {Name: "Nexus", URL: "https://x.example/"},
		"basic no user":  {Name: "nexus", URL: "https://x.example/", Auth: &proxy.Auth{Type: "basic", Secret: "s"}},
		"header no name": {Name: "nexus", URL: "https://x.example/", Auth: &proxy.Auth{Type: "header", Secret: "s"}},
		"unknown auth":   {Name: "nexus", URL: "https://x.example/", Auth: &proxy.Auth{Type: "digest", Secret: "s"}},
		"userinfo":       {Name: "nexus", URL: "https://u:p@x.example/"},
		"no host":        {Name: "nexus", URL: "https:///x"},
		"query":          {Name: "nexus", URL: "https://x.example/?a=1"},
		"empty query":    {Name: "nexus", URL: "https://x.example/?"},
		"fragment":       {Name: "nexus", URL: "https://x.example/#f"},
	}
	for name, r := range cases {
		t.Run(name, func(t *testing.T) {
			if err := proxy.Validate(proxy.Config{Upstream: up, APIKey: "k", Routes: []proxy.Route{r}}); err == nil {
				t.Fatal("want error")
			}
		})
	}
}
