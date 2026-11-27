package sandbox

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	itDefaultImage = "localhost/orchivio-worker-podman:it"
	itCurlImage    = "docker.io/curlimages/curl:8.11.1"
	itEgress       = "orchivio-it-egress"
)

// TestProxyIsolationIT needs rootless podman and the worker image
// (podman build -t localhost/orchivio-worker-podman:it .).
func TestProxyIsolationIT(t *testing.T) {
	if os.Getenv("ORCHIVIO_PODMAN_IT") != "1" {
		t.Skip("set ORCHIVIO_PODMAN_IT=1 to run podman integration tests")
	}
	image := os.Getenv("ORCHIVIO_PODMAN_IT_IMAGE")
	if image == "" {
		image = itDefaultImage
	}
	ctx := context.Background()
	p := Podman{Binary: "podman"}
	mustPodman(t, "network", "create", itEgress)
	t.Cleanup(func() { _ = exec.Command("podman", "network", "rm", "-f", itEgress).Run() })
	for _, img := range []string{image, itCurlImage} {
		if err := p.Pull(ctx, img); err != nil {
			t.Fatal(err)
		}
	}
	id := strconv.FormatInt(time.Now().UnixNano(), 36)
	a := itProxy(t, p, image, "a"+id, "")
	aIP := strings.TrimSpace(mustPodman(t, "inspect", "-f",
		`{{(index .NetworkSettings.Networks "`+itEgress+`").IPAddress}}`, a.Name))
	// B's allowlist names A directly: the proxy itself must still refuse it.
	b := itProxy(t, p, image, "b"+id, a.Name+":8090,"+aIP+":8090")

	if out, err := curlIn(b.Network, "http://"+a.Name+":8090/healthz"); err == nil {
		t.Fatalf("network B reached proxy A: %s", out)
	}
	if out, err := curlIn(b.Network, "http://"+ProxyAlias+":8090/healthz"); err != nil || out != "200" {
		t.Fatalf("proxy B via alias: out %q err %v, want 200", out, err)
	}
	for _, target := range []string{a.Name, aIP} {
		if out := connectVia(b.Network, target+":8090"); out != "403" {
			t.Fatalf("CONNECT via proxy B to proxy A at %s: got %q, want 403", target, out)
		}
	}

	p.StopProxy(ctx, a.Name, a.Network)
	p.StopProxy(ctx, b.Name, b.Network)
	nets := mustPodman(t, "network", "ls", "--format", "{{.Name}}")
	if strings.Contains(nets, a.Network) || strings.Contains(nets, b.Network) {
		t.Fatalf("run networks left behind: %s", nets)
	}
}

func itProxy(t *testing.T, p Podman, image, id, allowConnect string) ProxySpec {
	t.Helper()
	s := ProxySpec{Name: ProxyPrefix + id, Network: NetworkPrefix + id, EgressNetwork: itEgress, Image: image,
		Env: map[string]string{"ANTHROPIC_API_KEY": "dummy", "ORCHIVIO_PROXY_ALLOW_CONNECT": allowConnect}}
	if err := p.StartProxy(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.StopProxy(context.Background(), s.Name, s.Network) })
	return s
}

func curlIn(network, url string) (string, error) {
	out, err := exec.Command("podman", "run", "--rm", "--network", network, itCurlImage,
		"-s", "-o", "/dev/null", "-w", "%{http_code}", "--max-time", "5", url).Output()
	return strings.TrimSpace(string(out)), err
}

// connectVia asks the run proxy in network for a CONNECT tunnel to target
// and returns the proxy's CONNECT status code.
func connectVia(network, target string) string {
	out, _ := exec.Command("podman", "run", "--rm", "--network", network, itCurlImage,
		"-s", "-o", "/dev/null", "-w", "%{http_connect}", "--max-time", "5",
		"-p", "-x", "http://"+ProxyAlias+":8090", "http://"+target+"/healthz").Output()
	return strings.TrimSpace(string(out))
}

func mustPodman(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("podman", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("podman %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return string(out)
}
