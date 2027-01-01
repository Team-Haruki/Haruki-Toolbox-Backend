package architecture

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The rule at the top of docker-compose.yml: a port without a host address is
// open on every interface, past the firewall of the host.
func TestPublishedPortsNameAPrivateAddress(t *testing.T) {
	published := 0
	for name, service := range loadComposeServices(t, filepath.Join(repositoryRoot(t), "docker-compose.yml")) {
		for _, port := range service.Ports {
			published++
			// An empty variable counts as no address, so it has to be refused.
			if !strings.HasPrefix(port, "127.0.0.1:") && !strings.HasPrefix(port, "${TAILSCALE_IP:?") {
				t.Errorf("%s publishes %q; it needs 127.0.0.1 or ${TAILSCALE_IP:?...} in front", name, port)
			}
		}
	}
	if published == 0 {
		t.Fatal("no published port was checked")
	}
}

// The services that face the network run without any capability.
func TestExampleServicesRunUnprivileged(t *testing.T) {
	services := loadComposeServices(t, filepath.Join(repositoryRoot(t), "docker-compose.yml"))
	for _, name := range []string{"backend", "kratos", "hydra", "oathkeeper"} {
		service := services[name]
		if !slices.Equal(service.CapDrop, []string{"ALL"}) || !slices.Contains(service.SecurityOpt, "no-new-privileges:true") {
			t.Errorf("%s: cap_drop %v, security_opt %v", name, service.CapDrop, service.SecurityOpt)
		}
	}
}
