package runner

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"

	workerv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/worker/v1"
	"github.com/orchivio/worker-podman/internal/proxy"
	"github.com/orchivio/worker-podman/internal/sandbox"
)

const (
	testProxyName   = "orchivio-proxy-" + testRunID
	testNetworkName = "orchivio-net-" + testRunID
	routeSecret     = "route-secret-4711"
)

func answer(_ context.Context, _ sandbox.Spec, stdout io.Writer, _ io.Writer) error {
	b, err := protojson.Marshal(finished("42"))
	if err != nil {
		return err
	}
	_, err = stdout.Write(append(b, '\n'))
	return err
}

func nexusRoute(hasAuth bool) *workerv1.Route {
	return &workerv1.Route{Name: "my-nexus", Url: "https://nexus.intern/repository/maven/", HasAuth: hasAuth}
}

func proxyRoutes(t *testing.T, p sandbox.ProxySpec) []proxy.Route {
	t.Helper()
	var routes []proxy.Route
	if err := json.Unmarshal([]byte(p.Env["ORCHIVIO_PROXY_ROUTES"]), &routes); err != nil {
		t.Fatalf("ORCHIVIO_PROXY_ROUTES = %q: %v", p.Env["ORCHIVIO_PROXY_ROUTES"], err)
	}
	return routes
}

func TestRunStartsProxyBeforeSandbox(t *testing.T) {
	e := newEnv(t, answer)
	e.runner.cfg.ProxyMounts = []sandbox.Mount{{HostPath: "/ca.pem", ContainerPath: "/etc/orchivio/ca.pem", ReadOnly: true}}
	a := assignment("question")
	a.SandboxImage = "custom:1"
	got := execute(t, e, a)
	if got.GetOutcome() != workerv1.CompleteRunRequest_ANSWERED {
		t.Fatalf("complete = %v", got)
	}
	if want := []string{"pull custom:1", "start-proxy", "run", "stop-proxy"}; !slices.Equal(e.sb.calls, want) {
		t.Fatalf("calls = %v, want %v", e.sb.calls, want)
	}
	if e.sb.spec.Network != testNetworkName || e.sb.spec.Image != "custom:1" {
		t.Fatalf("sandbox network %q image %q", e.sb.spec.Network, e.sb.spec.Image)
	}
	p := e.sb.proxy
	if p.Name != testProxyName || p.Network != testNetworkName || p.EgressNetwork != "orchivio-egress" || p.Image != "proxy:dev" || len(p.Mounts) != 1 {
		t.Fatalf("proxy spec = %+v", p)
	}
}

func TestRunUsesConfiguredImageWithoutAssignmentImage(t *testing.T) {
	e := newEnv(t, answer)
	execute(t, e, assignment("question"))
	if e.sb.calls[0] != "pull img:dev" || e.sb.spec.Image != "img:dev" {
		t.Fatalf("calls = %v, image = %q", e.sb.calls, e.sb.spec.Image)
	}
}

func TestRunPassesEgressAndRoutesToProxy(t *testing.T) {
	e := newEnv(t, answer)
	e.runner.cfg.AllowConnect = []string{"api.github.com:443"}
	e.runner.cfg.ProxyEnv = map[string]string{"ANTHROPIC_API_KEY": "sk-real"}
	e.srv.routeCreds = []*workerv1.RouteCredential{{Name: "my-nexus", Type: "basic", Username: "u", Secret: routeSecret}}
	a := assignment("question")
	a.Egress = []string{"nexus:443"}
	a.Routes = []*workerv1.Route{nexusRoute(true)}
	execute(t, e, a)
	env := e.sb.proxy.Env
	if env["ORCHIVIO_PROXY_ALLOW_CONNECT"] != "api.github.com:443,nexus:443" || env["ANTHROPIC_API_KEY"] != "sk-real" {
		t.Fatalf("proxy env = %v", env)
	}
	routes := proxyRoutes(t, e.sb.proxy)
	want := proxy.Route{Name: "my-nexus", URL: "https://nexus.intern/repository/maven/",
		Auth: &proxy.Auth{Type: "basic", Username: "u", Secret: routeSecret}}
	if len(routes) != 1 || routes[0].Name != want.Name || routes[0].URL != want.URL || *routes[0].Auth != *want.Auth {
		t.Fatalf("routes = %+v", routes)
	}
	if e.runner.cfg.ProxyEnv["ORCHIVIO_PROXY_ROUTES"] != "" {
		t.Fatal("config ProxyEnv was mutated")
	}
}

func TestRunSandboxEnvHasRouteURLButNoSecret(t *testing.T) {
	e := newEnv(t, answer)
	e.srv.routeCreds = []*workerv1.RouteCredential{{Name: "my-nexus", Type: "bearer", Secret: routeSecret}}
	a := assignment("question")
	a.Routes = []*workerv1.Route{nexusRoute(true)}
	execute(t, e, a)
	env := e.sb.spec.Env
	if env["ORCHIVIO_ROUTE_MY_NEXUS_URL"] != "http://orchivio-proxy:8090/routes/my-nexus/" {
		t.Fatalf("env = %v", env)
	}
	if !strings.Contains(env["NO_PROXY"], "orchivio-proxy") || env["HTTPS_PROXY"] != "http://orchivio-proxy:8090" {
		t.Fatalf("env = %v", env)
	}
	for k, v := range env {
		if strings.Contains(v, routeSecret) {
			t.Fatalf("env %s holds the route secret", k)
		}
	}
	stdin := string(e.sb.spec.Stdin)
	if strings.Contains(stdin, routeSecret) {
		t.Fatal("stdin holds the route secret")
	}
	if !strings.Contains(stdin, `- ORCHIVIO_ROUTE_MY_NEXUS_URL → https://nexus.intern/repository/maven/`) ||
		!strings.Contains(stdin, "Network routes (the proxy adds credentials; use these base URLs instead of the real hosts):") {
		t.Fatalf("instructions lack the route line: %s", stdin)
	}
}

func TestRunWithoutRoutesAddsNoRouteInstructions(t *testing.T) {
	e := newEnv(t, answer)
	execute(t, e, assignment("question"))
	if strings.Contains(string(e.sb.spec.Stdin), "Network routes") {
		t.Fatalf("stdin = %s", e.sb.spec.Stdin)
	}
	if _, ok := e.sb.proxy.Env["ORCHIVIO_PROXY_ROUTES"]; ok {
		t.Fatalf("proxy env = %v", e.sb.proxy.Env)
	}
}

func TestRunFailsWhenProxyDoesNotStart(t *testing.T) {
	e := newEnv(t, answer)
	e.sb.startErr = io.ErrUnexpectedEOF
	got := execute(t, e, assignment("question"))
	if got.GetOutcome() != workerv1.CompleteRunRequest_FAILED || got.GetText() != "sandbox proxy could not be started" {
		t.Fatalf("complete = %v", got)
	}
	if slices.Contains(e.sb.calls, "run") {
		t.Fatalf("sandbox ran: %v", e.sb.calls)
	}
}

func TestRunFailsWhenImageCannotBePulled(t *testing.T) {
	e := newEnv(t, answer)
	e.sb.pullErr = io.ErrUnexpectedEOF
	a := assignment("question")
	a.SandboxImage = "x"
	got := execute(t, e, a)
	if got.GetOutcome() != workerv1.CompleteRunRequest_FAILED || got.GetText() != `sandbox image "x" could not be pulled` {
		t.Fatalf("complete = %v", got)
	}
	if want := []string{"pull x"}; !slices.Equal(e.sb.calls, want) {
		t.Fatalf("calls = %v, want %v", e.sb.calls, want)
	}
}

func TestRunStopsProxyOnCancelAndTimeout(t *testing.T) {
	block := func(ctx context.Context, _ sandbox.Spec, stdout, _ io.Writer) error {
		emit(t, stdout, started())
		<-ctx.Done()
		return ctx.Err()
	}
	tests := map[string]func(e *env, a *workerv1.RunAssignment){
		"cancel": func(e *env, _ *workerv1.RunAssignment) {
			e.srv.set(func(f *fakeServer) { f.reportErr = status.Error(codes.Canceled, "run cancelled") })
		},
		"timeout": func(_ *env, a *workerv1.RunAssignment) { a.MaxDuration = durationpb.New(100 * time.Millisecond) },
	}
	for name, arrange := range tests {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, block)
			a := assignment("task")
			arrange(e, a)
			got := execute(t, e, a)
			if got.GetOutcome() != workerv1.CompleteRunRequest_FAILED {
				t.Fatalf("complete = %v", got)
			}
			if want := [][2]string{{testProxyName, testNetworkName}}; !slices.Equal(e.sb.stops, want) {
				t.Fatalf("stops = %v, want %v", e.sb.stops, want)
			}
		})
	}
}

func TestRunWithoutAuthRoutesSkipsRouteCredentials(t *testing.T) {
	e := newEnv(t, answer)
	a := assignment("question")
	a.Routes = []*workerv1.Route{nexusRoute(false)}
	execute(t, e, a)
	if e.srv.routeCredCalls != 0 {
		t.Fatalf("route credential calls = %d, want 0", e.srv.routeCredCalls)
	}
	routes := proxyRoutes(t, e.sb.proxy)
	if len(routes) != 1 || routes[0].Name != "my-nexus" || routes[0].Auth != nil {
		t.Fatalf("routes = %+v", routes)
	}
}

func TestRunRouteCredentialErrors(t *testing.T) {
	tests := map[string]struct {
		err  error
		want string
	}{
		"cancelled":   {status.Error(codes.FailedPrecondition, "run cancelled"), "cancelled"},
		"unavailable": {status.Error(codes.Unavailable, "down"), "repository credentials unavailable"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, answer)
			e.srv.routeCredErr = tc.err
			a := assignment("question")
			a.Routes = []*workerv1.Route{nexusRoute(true)}
			got := execute(t, e, a)
			if got.GetOutcome() != workerv1.CompleteRunRequest_FAILED || got.GetText() != tc.want {
				t.Fatalf("complete = %v", got)
			}
			if len(e.sb.calls) != 0 {
				t.Fatalf("sandbox calls = %v, want none", e.sb.calls)
			}
		})
	}
}

func TestRunFailsWhenAuthRouteHasNoCredential(t *testing.T) {
	e := newEnv(t, answer)
	a := assignment("question")
	a.Routes = []*workerv1.Route{nexusRoute(true)}
	got := execute(t, e, a)
	if got.GetOutcome() != workerv1.CompleteRunRequest_FAILED || got.GetText() != "repository credentials unavailable" {
		t.Fatalf("complete = %v", got)
	}
	if len(e.sb.calls) != 0 {
		t.Fatalf("sandbox calls = %v, want none", e.sb.calls)
	}
}

func TestRegisterSendsSandboxFeature(t *testing.T) {
	e := newEnv(t, answer)
	e.srv.registered = make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.runner.Loop(ctx) }()
	select {
	case <-e.srv.registered:
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not register")
	}
	cancel()
	<-done
	if got := e.srv.registers[0].GetFeatures(); !slices.Equal(got, []string{"sandbox-runtime"}) {
		t.Fatalf("features = %v", got)
	}
}
