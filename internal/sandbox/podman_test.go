package sandbox

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPodmanArgsQuestionMountsReadOnly(t *testing.T) {
	s := Spec{
		Name: "orchivio-run-r1", Image: "img:dev", Network: "orchivio-sandbox",
		Mounts: []Mount{{HostPath: "/h/repos/x", ContainerPath: "/work/x", ReadOnly: true}},
		Env:    map[string]string{"B": "2", "A": "1"},
	}
	got := Podman{Binary: "podman"}.Args(s)
	want := []string{"run", "--rm", "-i", "--name", "orchivio-run-r1", "--network", "orchivio-sandbox",
		"--cap-drop=ALL", "--security-opt=no-new-privileges", "--pids-limit=512", "--memory=4g",
		"--http-proxy=false", "-e", "A=1", "-e", "B=2", "-v", "/h/repos/x:/work/x:ro", "img:dev"}
	if !slices.Equal(got, want) {
		t.Fatalf("args\n got %q\nwant %q", got, want)
	}
	joined := strings.Join(got, " ")
	if strings.Contains(joined, "--privileged") || strings.Contains(joined, "podman.sock") {
		t.Fatalf("forbidden flag in %q", joined)
	}
}

func TestPodmanArgsTaskMountsWritable(t *testing.T) {
	s := Spec{Name: "n", Image: "i", Network: "net", Mounts: []Mount{{HostPath: "/h/x", ContainerPath: "/work/x"}}}
	got := Podman{}.Args(s)
	if !slices.Contains(got, "/h/x:/work/x") {
		t.Fatalf("want writable mount in %q", got)
	}
}

func TestPodmanRunRejectsMissingName(t *testing.T) {
	err := Podman{Binary: "podman"}.Run(context.Background(), Spec{Image: "i"}, io.Discard, io.Discard)
	if err == nil {
		t.Fatal("want error for empty name")
	}
}

// recorder fakes the podman binary: "run" sleeps, everything else succeeds.
type recorder struct {
	mu    sync.Mutex
	calls [][]string
}

func (r *recorder) command(ctx context.Context, name string, args ...string) *exec.Cmd {
	r.mu.Lock()
	r.calls = append(r.calls, args)
	r.mu.Unlock()
	if args[0] == "run" {
		return exec.CommandContext(ctx, "sleep", "10")
	}
	return exec.CommandContext(ctx, "true")
}

func TestExecuteTimeoutRemovesContainer(t *testing.T) {
	rec := &recorder{}
	p := Podman{Binary: "podman", Command: rec.command}
	start := time.Now()
	err := p.Run(context.Background(), Spec{Name: "orchivio-run-r1", Image: "i", Timeout: 100 * time.Millisecond}, io.Discard, io.Discard)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("run was not killed on timeout")
	}
	rm := []string{"rm", "-f", "--time=0", "orchivio-run-r1"}
	if len(rec.calls) != 3 || !slices.Equal(rec.calls[0], rm) || rec.calls[1][0] != "run" || !slices.Equal(rec.calls[2], rm) {
		t.Fatalf("calls = %q, want rm, run, rm", rec.calls)
	}
}

func TestPodmanCancelRemovesContainer(t *testing.T) {
	rec := &recorder{}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	err := Podman{Binary: "podman", Command: rec.command}.Run(ctx, Spec{Name: "orchivio-run-r2", Image: "i", Timeout: time.Minute}, io.Discard, io.Discard)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if last := rec.calls[len(rec.calls)-1]; !slices.Equal(last, []string{"rm", "-f", "--time=0", "orchivio-run-r2"}) {
		t.Fatalf("last call = %q, want rm -f", last)
	}
}

// fakePodman records every command (args and the *exec.Cmd, to inspect
// cmd.Env afterwards) and answers with the stdout and exit code of reply.
type fakePodman struct {
	mu    sync.Mutex
	calls [][]string
	cmds  []*exec.Cmd
	reply func(args []string) (stdout string, code int)
}

func (f *fakePodman) command(ctx context.Context, _ string, args ...string) *exec.Cmd {
	out, code := "", 0
	if f.reply != nil {
		out, code = f.reply(args)
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", `printf '%s' "$1"; exit "$2"`, "sh", out, strconv.Itoa(code))
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, args)
	f.cmds = append(f.cmds, cmd)
	return cmd
}

func (f *fakePodman) podman() Podman {
	return Podman{Binary: "podman", Command: f.command, HealthTimeout: 300 * time.Millisecond}
}

func proxySpec() ProxySpec {
	return ProxySpec{
		Name: "orchivio-proxy-r1", Network: "orchivio-net-r1", EgressNetwork: "orchivio-egress",
		Image: "worker:dev", Env: map[string]string{"ANTHROPIC_API_KEY": "k"},
		Mounts: []Mount{{HostPath: "/h/ca", ContainerPath: "/ca"}},
	}
}

func TestStartProxyArgs(t *testing.T) {
	f := &fakePodman{}
	if err := f.podman().StartProxy(context.Background(), proxySpec()); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"network", "create", "--internal", "orchivio-net-r1"},
		{"run", "-d", "--name", "orchivio-proxy-r1", "--network", "orchivio-net-r1:alias=orchivio-proxy",
			"--network", "orchivio-egress", "--cap-drop=ALL", "--security-opt=no-new-privileges",
			"--pids-limit=512", "--memory=256m", "--http-proxy=false", "-e", "ANTHROPIC_API_KEY", "-v", "/h/ca:/ca:ro", "worker:dev", "proxy"},
		{"exec", "orchivio-proxy-r1", "orchivio-worker", "healthcheck"},
	}
	if !slices.EqualFunc(f.calls, want, slices.Equal) {
		t.Fatalf("calls\n got %q\nwant %q", f.calls, want)
	}
	if slices.Contains(f.calls[1], "k") || strings.Contains(strings.Join(f.calls[1], " "), "=k") {
		t.Fatalf("secret value in args %q", f.calls[1])
	}
	if !slices.Contains(f.cmds[1].Env, "ANTHROPIC_API_KEY=k") {
		t.Fatal("cmd.Env lacks ANTHROPIC_API_KEY=k")
	}
}

func TestStartProxyCleansUpOnHealthTimeout(t *testing.T) {
	f := &fakePodman{reply: func(args []string) (string, int) {
		if args[0] == "exec" {
			return "", 1
		}
		return "", 0
	}}
	if err := f.podman().StartProxy(context.Background(), proxySpec()); err == nil {
		t.Fatal("want error on health timeout")
	}
	n := len(f.calls)
	if !slices.Equal(f.calls[n-2], []string{"rm", "-f", "--time=0", "orchivio-proxy-r1"}) ||
		!slices.Equal(f.calls[n-1], []string{"network", "rm", "-f", "orchivio-net-r1"}) {
		t.Fatalf("last calls = %q, want rm -f and network rm -f", f.calls[n-2:])
	}
}

func TestStartProxyCleansUpWhenRunFails(t *testing.T) {
	f := &fakePodman{reply: func(args []string) (string, int) {
		if args[0] == "run" {
			return "", 125
		}
		return "", 0
	}}
	if err := f.podman().StartProxy(context.Background(), proxySpec()); err == nil {
		t.Fatal("want error when podman run fails")
	}
	if last := f.calls[len(f.calls)-1]; !slices.Equal(last, []string{"network", "rm", "-f", "orchivio-net-r1"}) {
		t.Fatalf("last call = %q, want network rm -f", last)
	}
}

func TestStartProxyStopsWhenNetworkCreateFails(t *testing.T) {
	f := &fakePodman{reply: func([]string) (string, int) { return "", 125 }}
	if err := f.podman().StartProxy(context.Background(), proxySpec()); err == nil {
		t.Fatal("want error when network create fails")
	}
	// the CLI may have created the network before ctx was cancelled
	want := [][]string{{"network", "create", "--internal", "orchivio-net-r1"}, {"network", "rm", "-f", "orchivio-net-r1"}}
	if !slices.EqualFunc(f.calls, want, slices.Equal) {
		t.Fatalf("calls = %q, want %q", f.calls, want)
	}
}

func TestPullFallsBackToLocalImage(t *testing.T) {
	f := &fakePodman{reply: func(args []string) (string, int) {
		if args[0] == "pull" {
			return "", 125
		}
		return "", 0
	}}
	if err := f.podman().Pull(context.Background(), "localhost/img:dev"); err != nil {
		t.Fatalf("err = %v, want nil for a local image", err)
	}
	want := [][]string{{"pull", "--quiet", "localhost/img:dev"}, {"image", "exists", "localhost/img:dev"}}
	if !slices.EqualFunc(f.calls, want, slices.Equal) {
		t.Fatalf("calls = %q", f.calls)
	}
}

func TestPullFails(t *testing.T) {
	f := &fakePodman{reply: func([]string) (string, int) { return "", 1 }}
	if err := f.podman().Pull(context.Background(), "img:missing"); err == nil {
		t.Fatal("want error when pull fails and no local image exists")
	}
}

func TestRemoveOrphansRemovesProxiesAndNetworks(t *testing.T) {
	f := &fakePodman{reply: func(args []string) (string, int) {
		switch {
		case args[0] == "ps" && strings.Contains(args[3], ContainerPrefix):
			return "orchivio-run-a\nother\n", 0
		case args[0] == "ps":
			return "orchivio-proxy-a\n", 0
		case args[0] == "network" && args[1] == "ls":
			return "orchivio-net-a\nbridge\n", 0
		}
		return "", 0
	}}
	if err := f.podman().RemoveOrphans(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"ps", "-a", "--filter", "name=^orchivio-run-", "--format", "{{.Names}}"},
		{"rm", "-f", "--time=0", "orchivio-run-a"},
		{"ps", "-a", "--filter", "name=^orchivio-proxy-", "--format", "{{.Names}}"},
		{"rm", "-f", "--time=0", "orchivio-proxy-a"},
		{"network", "ls", "--filter", "name=^orchivio-net-", "--format", "{{.Name}}"},
		{"network", "rm", "-f", "orchivio-net-a"},
	}
	if !slices.EqualFunc(f.calls, want, slices.Equal) {
		t.Fatalf("calls\n got %q\nwant %q", f.calls, want)
	}
}

func TestRemoveOrphansFailsWhenListingFails(t *testing.T) {
	f := &fakePodman{reply: func([]string) (string, int) { return "", 1 }}
	if err := f.podman().RemoveOrphans(context.Background()); err == nil {
		t.Fatal("want error when podman ps fails")
	}
	if len(f.calls) != 1 {
		t.Fatalf("calls = %q, want no removal after a failed listing", f.calls)
	}
}
