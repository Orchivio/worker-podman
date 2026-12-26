package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

const (
	pidsLimit   = "--pids-limit=512"
	memoryLimit = "--memory=4g"
	// proxyMemoryLimit caps the per-run proxy, which only relays traffic.
	proxyMemoryLimit = "--memory=256m"
	// removeTimeout bounds best-effort cleanup, which runs after the run context is done.
	removeTimeout = 30 * time.Second
	// waitDelay bounds how long Wait blocks on pipes after the CLI was killed.
	waitDelay = 5 * time.Second
	// defaultHealthTimeout applies when Podman.HealthTimeout is zero.
	defaultHealthTimeout = 10 * time.Second
	healthPollInterval   = 100 * time.Millisecond
)

// Podman runs sandboxes with rootless podman. It never passes
// --privileged, extra capabilities or a container-engine socket.
type Podman struct {
	Binary string
	// Command builds the podman process; nil means exec.CommandContext. Tests replace it.
	Command func(ctx context.Context, name string, args ...string) *exec.Cmd
	// HealthTimeout bounds StartProxy's wait for a healthy proxy; 0 means 10s.
	HealthTimeout time.Duration
}

// Args returns the `podman run` arguments for s.
func (p Podman) Args(s Spec) []string {
	args := []string{"run", "--rm", "-i", "--name", s.Name, "--network", s.Network,
		"--cap-drop=ALL", "--security-opt=no-new-privileges", pidsLimit, memoryLimit,
		// podman copies the host's *_proxy variables into the container by default.
		"--http-proxy=false"}
	for _, k := range slices.Sorted(maps.Keys(s.Env)) {
		args = append(args, "-e", k+"="+s.Env[k])
	}
	for _, m := range s.Mounts {
		args = append(args, "-v", mountArg(m, m.ReadOnly))
	}
	return append(args, s.Image)
}

func mountArg(m Mount, readOnly bool) string {
	v := m.HostPath + ":" + m.ContainerPath
	if readOnly {
		v += ":ro"
	}
	return v
}

// Run starts the container and waits for it. Killing the podman CLI does
// not stop the container, so timeout and cancellation remove it by name.
func (p Podman) Run(ctx context.Context, s Spec, stdout, stderr io.Writer) error {
	if s.Name == "" || s.Image == "" || s.Timeout <= 0 {
		return errors.New("sandbox: name, image and a positive timeout are required")
	}
	p.remove(ctx, s.Name) // leftover from a crashed worker
	runCtx, cancel := context.WithTimeout(ctx, s.Timeout)
	defer cancel()
	cmd := p.command(runCtx, p.Args(s)...)
	cmd.Stdin = bytes.NewReader(s.Stdin)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// Remove the container first; the CLI then exits on its own.
	cmd.Cancel = func() error {
		p.remove(ctx, s.Name)
		return cmd.Process.Kill()
	}
	cmd.WaitDelay = waitDelay
	err := cmd.Run()
	if runCtx.Err() != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrTimeout
	}
	if err != nil {
		return fmt.Errorf("sandbox: podman run %s: %w", s.Name, err)
	}
	return nil
}

// StartProxy creates the run network and starts the proxy in it.
func (p Podman) StartProxy(ctx context.Context, s ProxySpec) error {
	if s.Name == "" || s.Network == "" || s.EgressNetwork == "" || s.Image == "" {
		return errors.New("sandbox: proxy name, network, egress network and image are required")
	}
	if out, err := p.command(ctx, "network", "create", "--internal", s.Network).CombinedOutput(); err != nil {
		// podman may have created it before ctx was cancelled.
		p.cleanup(ctx, "network", "rm", "-f", s.Network)
		return fmt.Errorf("sandbox: create network %s: %w: %s", s.Network, err, bytes.TrimSpace(out))
	}
	if err := p.startProxy(ctx, s); err != nil {
		p.StopProxy(ctx, s.Name, s.Network)
		return err
	}
	return nil
}

func (p Podman) startProxy(ctx context.Context, s ProxySpec) error {
	cmd := p.command(ctx, proxyArgs(s)...)
	// Values only via the environment: `-e NAME` makes podman read them
	// from there, so secrets never show up in the process list.
	cmd.Env = os.Environ()
	for _, k := range slices.Sorted(maps.Keys(s.Env)) {
		cmd.Env = append(cmd.Env, k+"="+s.Env[k])
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("sandbox: start proxy %s: %w: %s", s.Name, err, bytes.TrimSpace(out))
	}
	return p.waitHealthy(ctx, s.Name)
}

func proxyArgs(s ProxySpec) []string {
	args := []string{"run", "-d", "--name", s.Name,
		"--network", s.Network + ":alias=" + ProxyAlias, "--network", s.EgressNetwork,
		"--cap-drop=ALL", "--security-opt=no-new-privileges", pidsLimit, proxyMemoryLimit, "--http-proxy=false"}
	for _, k := range slices.Sorted(maps.Keys(s.Env)) {
		args = append(args, "-e", k)
	}
	for _, m := range s.Mounts {
		args = append(args, "-v", mountArg(m, true))
	}
	return append(args, s.Image, "proxy")
}

// waitHealthy polls the proxy's healthcheck until it passes or HealthTimeout expires.
func (p Podman) waitHealthy(ctx context.Context, name string) error {
	timeout := p.HealthTimeout
	if timeout == 0 {
		timeout = defaultHealthTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tick := time.NewTicker(healthPollInterval)
	defer tick.Stop()
	for {
		if p.command(ctx, "exec", name, "orchivio-worker", "healthcheck").Run() == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("sandbox: proxy %s not healthy within %s: %w", name, timeout, ctx.Err())
		case <-tick.C:
		}
	}
}

// StopProxy removes the proxy container, then its network.
func (p Podman) StopProxy(ctx context.Context, name, network string) {
	p.remove(ctx, name)
	p.cleanup(ctx, "network", "rm", "-f", network)
}

// Pull fetches image, accepting a local copy (e.g. a locally built image) when the pull fails.
func (p Podman) Pull(ctx context.Context, image string) error {
	out, err := p.command(ctx, "pull", "--quiet", image).CombinedOutput()
	if err == nil {
		return nil
	}
	if p.command(ctx, "image", "exists", image).Run() == nil {
		return nil
	}
	return fmt.Errorf("sandbox: pull %s: %w: %s", image, err, bytes.TrimSpace(out))
}

// RemoveOrphans removes all run and proxy containers, then all run networks.
func (p Podman) RemoveOrphans(ctx context.Context) error {
	for _, prefix := range []string{ContainerPrefix, ProxyPrefix} {
		names, err := p.list(ctx, prefix, "ps", "-a", "--filter", "name=^"+prefix, "--format", "{{.Names}}")
		if err != nil {
			return fmt.Errorf("sandbox: list containers: %w", err)
		}
		for _, name := range names {
			p.remove(ctx, name)
		}
	}
	networks, err := p.list(ctx, NetworkPrefix, "network", "ls", "--filter", "name=^"+NetworkPrefix, "--format", "{{.Name}}")
	if err != nil {
		return fmt.Errorf("sandbox: list networks: %w", err)
	}
	for _, network := range networks {
		p.cleanup(ctx, "network", "rm", "-f", network)
	}
	return nil
}

// list runs a podman listing and returns the names starting with prefix.
func (p Podman) list(ctx context.Context, prefix string, args ...string) ([]string, error) {
	out, err := p.command(ctx, args...).Output()
	if err != nil {
		return nil, err
	}
	var names []string
	for name := range strings.FieldsSeq(string(out)) {
		if strings.HasPrefix(name, prefix) { // the filter is a regex; check again
			names = append(names, name)
		}
	}
	return names, nil
}

func (p Podman) remove(ctx context.Context, name string) {
	// Errors are expected when no such container exists; a real failure
	// surfaces on the next `run` as a name conflict.
	p.cleanup(ctx, "rm", "-f", "--time=0", name)
}

// cleanup runs a best-effort podman command that must outlive ctx's cancellation.
func (p Podman) cleanup(ctx context.Context, args ...string) {
	rmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), removeTimeout)
	defer cancel()
	_ = p.command(rmCtx, args...).Run()
}

func (p Podman) command(ctx context.Context, args ...string) *exec.Cmd {
	if p.Command != nil {
		return p.Command(ctx, p.Binary, args...)
	}
	return exec.CommandContext(ctx, p.Binary, args...)
}
