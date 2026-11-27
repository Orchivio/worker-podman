package proxy

import (
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"regexp"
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
	base := strings.TrimSuffix(target.Path, "/")
	return &httputil.ReverseProxy{
		FlushInterval: -1,
		Transport:     transport,
		ErrorLog:      ErrorLogger(),
		Rewrite: func(pr *httputil.ProxyRequest) {
			// The decoded path is cleaned, then Path and RawPath are set
			// together so no encoded ".." survives to the target.
			rest := path.Clean("/" + strings.TrimPrefix(pr.In.URL.Path, routesPrefix+r.Name))
			out := pr.Out.URL
			out.Scheme, out.Host = target.Scheme, target.Host
			out.Path, out.RawPath = base+rest, ""
			out.RawQuery = pr.In.URL.RawQuery
			pr.Out.Host = target.Host
			if r.Auth != nil && r.Auth.Type == AuthHeader {
				pr.Out.Header.Del(r.Auth.HeaderName)
			}
			r.Auth.apply(pr.Out.Header)
		},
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
	rp.ServeHTTP(w, r)
}
