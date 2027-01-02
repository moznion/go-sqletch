package devdb

import (
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/testcontainers/testcontainers-go"
)

// A container password carries 128 random bits in an alphabet that
// needs no escaping in a DSN or in the image's environment, and no two
// containers share one.
func TestContainerPassword(t *testing.T) {
	seen := map[string]bool{}
	for range 64 {
		p, err := containerPassword()
		if err != nil {
			t.Fatal(err)
		}
		if len(p) != 32 {
			t.Fatalf("password has %d characters, want 32 (128 bits in hex)", len(p))
		}
		for _, r := range p {
			if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
				t.Fatalf("password holds %q, want lower-case hex only", r)
			}
		}
		if seen[p] {
			t.Fatal("two passwords are equal")
		}
		seen[p] = true
	}
}

// Only a host that is certainly this machine gets the loopback binding:
// on any other the binding would make the port unreachable.
func TestIsLocalDaemonHost(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost":            true,
		"LOCALHOST":            true,
		"127.0.0.1":            true,
		"127.8.9.10":           true,
		"::1":                  true,
		"::ffff:127.0.0.1":     true,
		"":                     false,
		"localhoſt":            false, // folds to localhost only under Unicode rules
		"localhost.":           false,
		"host.docker.internal": false,
		"docker":               false, // the usual docker-in-docker service name
		"172.17.0.1":           false, // the bridge gateway a containerized process dials
		"192.168.1.20":         false,
		"0.0.0.0":              false,
		"::":                   false,
	} {
		if got := isLocalDaemonHost(host); got != want {
			t.Errorf("isLocalDaemonHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func applyPublish(t *testing.T, daemonHost string, ports ...string) *container.HostConfig {
	t.Helper()
	opt, err := publishFor(daemonHost, ports...)
	if err != nil {
		t.Fatal(err)
	}
	req := &testcontainers.GenericContainerRequest{}
	if err := opt.Customize(req); err != nil {
		t.Fatal(err)
	}
	hc := &container.HostConfig{}
	if req.HostConfigModifier != nil {
		req.HostConfigModifier(hc)
	}
	return hc
}

func TestPublishFor_LocalDaemonBindsLoopback(t *testing.T) {
	hc := applyPublish(t, "localhost", "3306/tcp", "33060/tcp")
	if len(hc.PortBindings) != 2 {
		t.Fatalf("PortBindings = %v, want both ports", hc.PortBindings)
	}
	for _, p := range []string{"3306/tcp", "33060/tcp"} {
		b := hc.PortBindings[network.MustParsePort(p)]
		if len(b) != 1 || b[0].HostIP.String() != "127.0.0.1" || b[0].HostPort != "0" {
			t.Errorf("binding of %s = %+v, want 127.0.0.1 with a port Docker picks", p, b)
		}
	}
}

func TestPublishFor_RemoteDaemonLeavesBindings(t *testing.T) {
	for _, host := range []string{"docker", "172.17.0.1", "ci-docker.example.com"} {
		if hc := applyPublish(t, host, "5432/tcp"); len(hc.PortBindings) != 0 {
			t.Errorf("daemon host %s: PortBindings = %v, want none (a loopback binding there is unreachable)", host, hc.PortBindings)
		}
	}
}

// The MySQL module exposes the X protocol port beside 3306; the
// container sqletch starts must publish 3306 alone.
func TestExposeOnly_ReplacesTheModulePorts(t *testing.T) {
	req := &testcontainers.GenericContainerRequest{}
	req.ExposedPorts = []string{"3306/tcp", "33060/tcp"}
	if err := exposeOnly("3306/tcp").Customize(req); err != nil {
		t.Fatal(err)
	}
	if len(req.ExposedPorts) != 1 || req.ExposedPorts[0] != "3306/tcp" {
		t.Errorf("ExposedPorts = %v, want [3306/tcp]", req.ExposedPorts)
	}
}

func TestPublishFor_RejectsMalformedPort(t *testing.T) {
	if _, err := publishFor("localhost", "not-a-port"); err == nil {
		t.Fatal("a malformed port must be an error, not an unbound port")
	}
}
