// Package sandbox starts one fresh, unprivileged container per run.
package sandbox

import (
	"context"
	"errors"
	"io"
	"time"
)

// Name prefixes; RemoveOrphans relies on them.
const (
	// ContainerPrefix starts every sandbox container name.
	ContainerPrefix = "orchivio-run-"
	// ProxyPrefix starts every per-run proxy container name.
	ProxyPrefix = "orchivio-proxy-"
	// NetworkPrefix starts every per-run internal network name.
	NetworkPrefix = "orchivio-net-"
)

// ProxyAlias is the proxy's DNS name inside its run network.
const ProxyAlias = "orchivio-proxy"

// ErrTimeout is returned when a run exceeds Spec.Timeout.
var ErrTimeout = errors.New("sandbox: run exceeded timeout")

// Mount binds a host directory into the container.
type Mount struct {
	HostPath, ContainerPath string
	ReadOnly                bool
}

// Spec describes one sandbox run. Name identifies the container so it
// can be removed on timeout; Env must never hold real credentials.
type Spec struct {
	Name, Image, Network string
	Mounts               []Mount
	Env                  map[string]string
	Stdin                []byte
	Timeout              time.Duration
}

// ProxySpec describes the proxy container of one run. Network is the
// run's internal network (created by StartProxy), EgressNetwork the
// existing network with internet access. Env holds the proxy's secrets;
// they reach podman only through its environment. Mounts are always
// read-only.
type ProxySpec struct {
	Name, Network, EgressNetwork, Image string
	Env                                 map[string]string
	Mounts                              []Mount
}

// Provider runs a Spec to completion, streaming the container's stdout
// and stderr. It returns ErrTimeout on timeout and the context error on
// cancellation; in both cases the container is gone afterwards.
// RemoveOrphans also removes ProxyPrefix containers and NetworkPrefix
// networks.
type Provider interface {
	Run(ctx context.Context, s Spec, stdout, stderr io.Writer) error
	// RemoveOrphans removes every ContainerPrefix container, e.g. left
	// behind by a crashed worker. Call it only while no run is active.
	RemoveOrphans(ctx context.Context) error
	// StartProxy creates p.Network as an internal network and starts the
	// proxy in it under ProxyAlias; it returns once the proxy is healthy.
	// On error nothing is left behind.
	StartProxy(ctx context.Context, p ProxySpec) error
	// StopProxy removes the proxy container and its network, ignoring errors.
	StopProxy(ctx context.Context, name, network string)
	// Pull fetches image; a pull failure is ignored if the image exists locally.
	Pull(ctx context.Context, image string) error
}
