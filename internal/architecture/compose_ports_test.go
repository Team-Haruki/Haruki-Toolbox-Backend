package architecture

import (
	"path/filepath"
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
