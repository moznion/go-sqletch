package devdb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/netip"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/testcontainers/testcontainers-go"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// A dev-database container holds the project's schema for as long as a
// run lasts, and Docker publishes a container port on every interface
// of the host unless told otherwise. Two rules keep it off the network
// (design 04 §2.2):
//
//   - the published ports are bound to 127.0.0.1 whenever the Docker
//     daemon publishes them on this machine (LoopbackPublish);
//   - the password is random per container (containerPassword), so a
//     port that must stay on all interfaces — a remote daemon — is not
//     open to a known credential.
//
// The password is a secret of the run: it lives in the connection
// config and in the DSN that Acquire*DSN hand to a test's subprocess,
// and must never be written to an error, a diagnostic or a file.

// containerPasswordBytes is the entropy of a container password: 128
// bits.
const containerPasswordBytes = 16

// containerPassword returns a fresh random password in lower-case hex:
// an alphabet that needs no escaping in a PostgreSQL URL, a
// go-sql-driver DSN or the image's environment.
func containerPassword() (string, error) {
	b := make([]byte, containerPasswordBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate the dev database container password: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// loopbackBindIP is the host address a local daemon publishes container
// ports on.
var loopbackBindIP = netip.AddrFrom4([4]byte{127, 0, 0, 1})

// LoopbackPublish returns the customizer that decides where the
// container's ports (given as "5432/tcp") are published. When the host
// at which testcontainers reaches published ports is this machine
// (`localhost` or a loopback address), each port is bound to 127.0.0.1
// with a host port Docker picks. Otherwise — DOCKER_HOST=tcp://…, a
// process that itself runs in a container, TESTCONTAINERS_HOST_OVERRIDE
// — a loopback binding on the daemon's host would be unreachable from
// here, so the customizer changes nothing and the ports stay on all of
// that host's interfaces.
//
// The host is asked of testcontainers itself (DockerProvider.DaemonHost,
// what Container.Host returns), so the binding and the address the
// connection later dials cannot disagree.
func LoopbackPublish(ctx context.Context, ports ...string) (testcontainers.ContainerCustomizer, error) {
	provider, err := testcontainers.NewDockerProvider()
	if err != nil {
		return nil, fmt.Errorf("find the Docker daemon: %w", err)
	}
	defer func() { _ = provider.Close() }()
	host, err := provider.DaemonHost(ctx)
	if err != nil {
		return nil, fmt.Errorf("find the Docker daemon's host: %w", err)
	}
	return publishFor(host, ports...)
}

// publishFor is LoopbackPublish for a known daemon host.
func publishFor(daemonHost string, ports ...string) (testcontainers.ContainerCustomizer, error) {
	if !isLocalDaemonHost(daemonHost) {
		return testcontainers.CustomizeRequestOption(func(*testcontainers.GenericContainerRequest) error { return nil }), nil
	}
	parsed := make([]network.Port, 0, len(ports))
	for _, p := range ports {
		port, err := network.ParsePort(p)
		if err != nil {
			return nil, fmt.Errorf("container port %q: %w", p, err)
		}
		parsed = append(parsed, port)
	}
	return testcontainers.WithHostConfigModifier(func(hc *container.HostConfig) {
		if hc.PortBindings == nil {
			hc.PortBindings = network.PortMap{}
		}
		for _, port := range parsed {
			// HostPort "0": Docker allocates a free port.
			hc.PortBindings[port] = []network.PortBinding{{HostIP: loopbackBindIP, HostPort: "0"}}
		}
	}), nil
}

// isLocalDaemonHost reports whether the host testcontainers dials for
// published ports is this machine. Anything it cannot classify (another
// name, a gateway address) is remote: a loopback binding there would
// break the connection.
func isLocalDaemonHost(host string) bool {
	if dialect.ASCIIEqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}
