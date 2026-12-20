package proxy

import (
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

const (
	AuthBasic  = "basic"
	AuthBearer = "bearer"
	AuthHeader = "header"

	routesPrefix = "/routes/"
	healthPath   = "/healthz"
)

var routeNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// Route is a named https target the sandbox may reach via /routes/<Name>/...
// The proxy injects the credential; the sandbox never sees it.
type Route struct {
	Name string `json:"name"`
	URL  string `json:"url"`
	Auth *Auth  `json:"auth,omitempty"`
}

// Auth describes how a route's credential is attached to outgoing requests.
type Auth struct {
	Type       string `json:"type"` // basic, bearer or header
	Username   string `json:"username,omitempty"`
	HeaderName string `json:"headerName,omitempty"`
	Secret     string `json:"secret"`
}

func validateRoute(r Route) error {
	if !routeNamePattern.MatchString(r.Name) {
		return fmt.Errorf("proxy: route name %q invalid", r.Name)
	}
	u, err := url.Parse(r.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return fmt.Errorf("proxy: route %q: url must be https with host and no userinfo", r.Name)
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return fmt.Errorf("proxy: route %q: url must not contain query or fragment", r.Name)
	}
	if r.Auth == nil {
		return nil
	}
	switch {
	case r.Auth.Type == AuthBasic && r.Auth.Username != "",
		r.Auth.Type == AuthBearer,
		r.Auth.Type == AuthHeader && r.Auth.HeaderName != "":
		return nil
	}
	return fmt.Errorf("proxy: route %q: invalid auth (type %q)", r.Name, r.Auth.Type)
}

func validateRoutes(routes []Route) error {
	seen := map[string]bool{}
	for _, r := range routes {
		if err := validateRoute(r); err != nil {
			return err
		}
		if seen[r.Name] {
			return errors.New("proxy: duplicate route " + r.Name)
		}
		seen[r.Name] = true
	}
	return nil
}

func (a *Auth) apply(h http.Header) {
	h.Del("Authorization")
	h.Del("Proxy-Authorization")
	h.Del("x-api-key")
	if a == nil {
		return
	}
	switch a.Type {
	case AuthBasic:
		h.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(a.Username+":"+a.Secret)))
	case AuthBearer:
		h.Set("Authorization", "Bearer "+a.Secret)
	case AuthHeader:
		h.Set(a.HeaderName, a.Secret)
	}
}

// newRouteProxy builds the reverse proxy for one validated route.
func newRouteProxy(r Route, transport http.RoundTripper) *httputil.ReverseProxy {
	target, _ := url.Parse(r.URL) // validated
	return &httputil.ReverseProxy{
		FlushInterval: -1,
		Transport:     transport,
		ErrorLog:      ErrorLogger(),
		Rewrite:       rewriteRoute(r, target),
		ModifyResponse: func(resp *http.Response) error {
			slog.Info("route request", "route", r.Name, "method", resp.Request.Method, "status", resp.StatusCode)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			slog.Error("route request failed", "route", r.Name, "method", req.Method, "status", http.StatusBadGateway)
			w.WriteHeader(http.StatusBadGateway)
		},
	}
}

// rewriteRoute points a /routes/<name>/<rest> request at the route's target
// and swaps in the route's credential.
func rewriteRoute(r Route, target *url.URL) func(*httputil.ProxyRequest) {
	base := strings.TrimSuffix(target.Path, "/")
	rawBase := strings.TrimSuffix(target.EscapedPath(), "/")
	return func(pr *httputil.ProxyRequest) {
		// serveRoute rejected dot segments; the escaped remainder is
		// forwarded as sent, so %2F and a trailing slash survive.
		rest, _ := routeRest(pr.In.URL, r.Name)
		if rest == "" {
			rest = "/"
		}
		decoded, _ := url.PathUnescape(rest)
		out := pr.Out.URL
		out.Scheme, out.Host = target.Scheme, target.Host
		out.Path, out.RawPath = base+decoded, rawBase+rest
		out.RawQuery = pr.In.URL.RawQuery
		pr.Out.Host = target.Host
		if r.Auth != nil && r.Auth.Type == AuthHeader {
			pr.Out.Header.Del(r.Auth.HeaderName)
		}
		r.Auth.apply(pr.Out.Header)
	}
}

func newRouteHandlers(routes []Route, transport http.RoundTripper) map[string]*httputil.ReverseProxy {
	m := make(map[string]*httputil.ReverseProxy, len(routes))
	for _, r := range routes {
		m[r.Name] = newRouteProxy(r, transport)
	}
	return m
}

// serveRoute handles /routes/<name>/<rest>; name is the first path segment.
func serveRoute(w http.ResponseWriter, r *http.Request, handlers map[string]*httputil.ReverseProxy) {
	name, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, routesPrefix), "/")
	rp, ok := handlers[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if _, ok := routeRest(r.URL, name); !ok {
		http.Error(w, "bad route path", http.StatusBadRequest)
		return
	}
	rp.ServeHTTP(w, r)
}

// routeRest returns the escaped path after /routes/<name>. ok is false when
// the remainder is malformed or has a "." or ".." segment once decoded, with
// "/" and backslash as separators, so %2e, %2F and %5C cannot smuggle one through.
func routeRest(u *url.URL, name string) (string, bool) {
	rest, ok := strings.CutPrefix(u.EscapedPath(), routesPrefix+name)
	if !ok || (rest != "" && rest[0] != '/') {
		return "", false
	}
	decoded, err := url.PathUnescape(rest)
	if err != nil || hasDotSegment(decoded) {
		return "", false
	}
	// a target that decodes once more must not find one either (%252e%252e)
	if twice, err := url.PathUnescape(decoded); err == nil && hasDotSegment(twice) {
		return "", false
	}
	return rest, true
}

func hasDotSegment(path string) bool {
	segments := strings.FieldsFunc(path, func(c rune) bool { return c == '/' || c == '\\' })
	return slices.ContainsFunc(segments, isDotSegment)
}

// isDotSegment reports "." or "..", also with a ";params" suffix that
// servers like Tomcat strip before resolving the path.
func isDotSegment(seg string) bool {
	seg, _, _ = strings.Cut(seg, ";")
	return seg == "." || seg == ".."
}
