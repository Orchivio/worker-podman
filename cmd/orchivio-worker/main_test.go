package main

import (
	"maps"
	"slices"
	"testing"

	"github.com/orchivio/worker-podman/internal/runner"
	"github.com/orchivio/worker-podman/internal/sandbox"
)

func TestParseRoutesEnv(t *testing.T) {
	routes, err := parseRoutes(`[{"name":"nexus","url":"https://n.example/","auth":{"type":"basic","username":"u","secret":"s"}}]`)
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 1 || routes[0].Name != "nexus" || routes[0].Auth.Username != "u" || routes[0].Auth.Secret != "s" {
		t.Fatalf("routes = %+v", routes)
	}
}

func TestParseRoutesEmptyAndBroken(t *testing.T) {
	if r, err := parseRoutes(""); err != nil || r != nil {
		t.Fatalf("empty: %v %v", r, err)
	}
	if _, err := parseRoutes("{nope"); err == nil {
		t.Fatal("want error")
	}
}

func TestSetProxyConfigFromEnv(t *testing.T) {
	for _, k := range proxyPassEnv {
		t.Setenv(k, "")
	}
	t.Setenv("ORCHIVIO_PROXY_IMAGE", "")
	t.Setenv("ORCHIVIO_EGRESS_NETWORK", "")
	t.Setenv("ORCHIVIO_PROXY_ALLOW_CONNECT", "api.github.com:443, ,nexus:443")
	t.Setenv("ORCHIVIO_PROXY_CA_FILE", "/host/ca.pem")
	t.Setenv("ANTHROPIC_API_KEY", "sk-test")
	var cfg runner.Config
	setProxyConfig(&cfg)
	if cfg.ProxyImage != "ghcr.io/orchivio/worker-podman:main" || cfg.EgressNetwork != "orchivio-egress" {
		t.Fatalf("defaults = %q %q", cfg.ProxyImage, cfg.EgressNetwork)
	}
	if !slices.Equal(cfg.AllowConnect, []string{"api.github.com:443", "nexus:443"}) {
		t.Fatalf("allow = %v", cfg.AllowConnect)
	}
	want := map[string]string{"ANTHROPIC_API_KEY": "sk-test", "SSL_CERT_FILE": "/etc/orchivio/ca.pem"}
	if !maps.Equal(cfg.ProxyEnv, want) {
		t.Fatalf("proxy env = %v", cfg.ProxyEnv)
	}
	if len(cfg.ProxyMounts) != 1 || cfg.ProxyMounts[0] != (sandbox.Mount{HostPath: "/host/ca.pem", ContainerPath: "/etc/orchivio/ca.pem", ReadOnly: true}) {
		t.Fatalf("mounts = %v", cfg.ProxyMounts)
	}
}
