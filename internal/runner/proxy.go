package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	workerv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/worker/v1"
	"github.com/orchivio/worker-podman/internal/proxy"
	"github.com/orchivio/worker-podman/internal/sandbox"
)

const (
	msgProxy           = "sandbox proxy could not be started"
	envAllowConnect    = "ORCHIVIO_PROXY_ALLOW_CONNECT"
	envRoutes          = "ORCHIVIO_PROXY_ROUTES"
	routeInstructions  = "\n\nNetwork routes (the proxy adds credentials; use these base URLs instead of the real hosts):"
	featureSandboxRuns = "sandbox-runtime"
)

// startProxy pulls image and starts the run's own proxy in the run's own
// network. On success stop removes both and must always be called; on
// failure res is the run's outcome and nothing is left running.
func (r *Runner) startProxy(ctx context.Context, a *workerv1.RunAssignment, image string) (stop func(), res *workerv1.CompleteRunRequest) {
	routes, err := r.routes(ctx, a)
	if errors.Is(err, errCancelled) {
		return nil, failed(msgCancelled)
	}
	if err != nil {
		slog.Error("get route credentials", "run", a.GetRunId(), "error", err)
		return nil, failed(msgCredentials)
	}
	if err := r.sb.Pull(ctx, image); err != nil {
		slog.Error("pull sandbox image", "run", a.GetRunId(), "image", image, "error", err)
		return nil, failed(fmt.Sprintf("sandbox image %q could not be pulled", image))
	}
	p, err := r.proxySpec(a, routes)
	if err == nil {
		err = r.sb.StartProxy(ctx, p)
	}
	if err != nil {
		slog.Error("start sandbox proxy", "run", a.GetRunId(), "error", err)
		return nil, failed(msgProxy)
	}
	return func() { r.sb.StopProxy(context.WithoutCancel(ctx), p.Name, p.Network) }, nil
}

// routes joins the assignment's routes with their credentials. The
// secrets end up only in the proxy's env, never in the sandbox.
func (r *Runner) routes(ctx context.Context, a *workerv1.RunAssignment) ([]proxy.Route, error) {
	secrets := map[string]*proxy.Auth{}
	if slices.ContainsFunc(a.GetRoutes(), (*workerv1.Route).GetHasAuth) {
		resp, err := r.srv.GetRouteCredentials(ctx, &workerv1.GetRouteCredentialsRequest{RunId: a.GetRunId(), WorkerId: r.cfg.WorkerID})
		if status.Code(err) == codes.FailedPrecondition {
			return nil, errCancelled
		}
		if err != nil {
			return nil, err
		}
		for _, c := range resp.GetCredentials() {
			secrets[c.GetName()] = &proxy.Auth{Type: c.GetType(), Username: c.GetUsername(), HeaderName: c.GetHeaderName(), Secret: c.GetSecret()}
		}
	}
	var routes []proxy.Route
	for _, rt := range a.GetRoutes() {
		route := proxy.Route{Name: rt.GetName(), URL: rt.GetUrl()}
		if rt.GetHasAuth() {
			if route.Auth = secrets[rt.GetName()]; route.Auth == nil {
				return nil, fmt.Errorf("runner: no credential for route %q", rt.GetName())
			}
		}
		routes = append(routes, route)
	}
	return routes, nil
}

func (r *Runner) proxySpec(a *workerv1.RunAssignment, routes []proxy.Route) (sandbox.ProxySpec, error) {
	env := make(map[string]string, len(r.cfg.ProxyEnv)+2)
	maps.Copy(env, r.cfg.ProxyEnv)
	allow := slices.Concat(r.cfg.AllowConnect, a.GetEgress())
	slices.Sort(allow)
	env[envAllowConnect] = strings.Join(slices.Compact(allow), ",")
	if len(routes) > 0 {
		b, err := json.Marshal(routes)
		if err != nil {
			return sandbox.ProxySpec{}, err
		}
		env[envRoutes] = string(b)
	}
	return sandbox.ProxySpec{
		Name: sandbox.ProxyPrefix + a.GetRunId(), Network: sandbox.NetworkPrefix + a.GetRunId(),
		EgressNetwork: r.cfg.EgressNetwork, Image: r.cfg.ProxyImage, Env: env, Mounts: r.cfg.ProxyMounts,
	}, nil
}

// routeEnv names the sandbox env var for a route: my-nexus → ORCHIVIO_ROUTE_MY_NEXUS_URL.
func routeEnv(name string) string {
	return "ORCHIVIO_ROUTE_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_")) + "_URL"
}

// addRoutes gives the sandbox each route's proxy URL and tells the agent about them.
func (r *Runner) addRoutes(a *workerv1.RunAssignment, env map[string]string) string {
	if len(a.GetRoutes()) == 0 {
		return ""
	}
	text := routeInstructions
	for _, rt := range a.GetRoutes() {
		env[routeEnv(rt.GetName())] = strings.TrimSuffix(r.cfg.ProxyURL, "/") + "/routes/" + rt.GetName() + "/"
		text += fmt.Sprintf("\n- %s → %s", routeEnv(rt.GetName()), rt.GetUrl())
	}
	return text
}
