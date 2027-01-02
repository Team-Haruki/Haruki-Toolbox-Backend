package architecture

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestIdentityIngressDeploymentContract pins how docker-compose.yml puts
// external/identity-ingress in front of Kratos and Oathkeeper.
func TestIdentityIngressDeploymentContract(t *testing.T) {
	root := repositoryRoot(t)
	services := loadComposeServices(t, filepath.Join(root, "docker-compose.yml"))
	ingress, ok := services["identity-ingress"]
	if !ok {
		t.Fatal("compose has no identity-ingress service")
	}

	// Caddy's defaults change between versions, so the tested one is deployed.
	var workflow struct {
		Jobs struct {
			Live struct {
				Env struct {
					Version string `yaml:"CADDY_VERSION"`
				} `yaml:"env"`
			} `yaml:"live"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(readRepositoryFile(t, filepath.Join(root, ".github", "workflows", "identity-ingress.yml"))), &workflow); err != nil {
		t.Fatal(err)
	}
	if want := "caddy:" + workflow.Jobs.Live.Env.Version + "-alpine@sha256:"; !strings.HasPrefix(ingress.Image, want) {
		t.Errorf("image %q, want %q and its digest, with the version of identity-ingress.yml", ingress.Image, want)
	}
	if len(ingress.DependsOn) != 0 {
		t.Errorf("the ingress has to start whatever the state of the others, but depends on %v", ingress.DependsOn)
	}
	if want := []string{"${STACK_HOST_ROOT}/identity-ingress:/etc/caddy:ro"}; !slices.Equal(ingress.Volumes, want) {
		t.Errorf("volumes %q, want the whole directory: %q", ingress.Volumes, want)
	}

	// The two public ports belong to the ingress alone.
	const privateAddress = "${TAILSCALE_IP:?Set TAILSCALE_IP to the private address of this host}"
	for service, want := range map[string][]string{
		"identity-ingress": {
			"127.0.0.1:${KRATOS_PUBLIC_PORT}:4433", privateAddress + ":${KRATOS_PUBLIC_PORT}:4433",
			"127.0.0.1:${OATHKEEPER_PROXY_PORT}:4455", privateAddress + ":${OATHKEEPER_PROXY_PORT}:4455",
		},
		"kratos":     {"127.0.0.1:${KRATOS_ADMIN_PORT}:4434"},
		"oathkeeper": nil,
	} {
		if got := services[service].Ports; !slices.Equal(got, want) {
			t.Errorf("%s publishes %q, want %q", service, got, want)
		}
	}

	assertComposeEnv(t, "identity-ingress", ingress.Environment, map[string]string{
		"IDENTITY_INGRESS_ALLOWED_ORIGINS": "${IDENTITY_INGRESS_ALLOWED_ORIGINS:-${FRONTEND_PUBLIC_URL}}",
		// Refusing requests is a decision of its own, after a look at the log.
		"IDENTITY_INGRESS_ORIGIN_CHECK": "${IDENTITY_INGRESS_ORIGIN_CHECK:-log}",
	})
	assertFileContainsAll(t, filepath.Join(root, ".env.example"),
		"\nIDENTITY_INGRESS_ALLOWED_ORIGINS=\n", "\nIDENTITY_INGRESS_ORIGIN_CHECK=log\n")
}

// TestInternalPortsAreNotPublished: the backend's internal port is off unless
// configured, the ingress relays to it, Kratos reaches the relay without the
// outbound proxy, and nobody outside the compose network reaches either port.
func TestInternalPortsAreNotPublished(t *testing.T) {
	root := repositoryRoot(t)
	services := loadComposeServices(t, filepath.Join(root, "docker-compose.yml"))
	assertComposeEnv(t, "backend", services["backend"].Environment, map[string]string{
		"BACKEND_INTERNAL_PORT": "${BACKEND_INTERNAL_PORT:-0}",
	})
	upstream := services["identity-ingress"].Environment["IDENTITY_INGRESS_BACKEND_UPSTREAM"]
	port, ok := strings.CutPrefix(upstream, "backend:${BACKEND_INTERNAL_PORT:-")
	port, closed := strings.CutSuffix(port, "}")
	if !ok || !closed {
		t.Fatalf("the relay leads to %q, not to the port of BACKEND_INTERNAL_PORT", upstream)
	}
	caddyfile := readRepositoryFile(t, filepath.Join(root, "external", "identity-ingress", "Caddyfile"))
	relay := regexp.MustCompile(`\{\$IDENTITY_INGRESS_RELAY_PORT:(\d+)\}`).FindStringSubmatch(caddyfile)
	if relay == nil {
		t.Fatal("the Caddyfile has no relay port")
	}
	if value, ok := services["identity-ingress"].Environment["IDENTITY_INGRESS_RELAY_PORT"]; ok {
		t.Errorf("compose moves the relay port to %q", value)
	}
	if check := services["identity-ingress"].Healthcheck.Test; !slices.Contains(check, "http://127.0.0.1:"+relay[1]+"/health") {
		t.Errorf("the health check %q does not ask the relay port", check)
	}
	assertFileContainsAll(t, filepath.Join(root, ".env.example"), "\nBACKEND_INTERNAL_PORT=\n")

	for name, service := range services {
		for _, published := range service.Ports {
			target := published[strings.LastIndexByte(published, ':')+1:]
			if target == port || target == relay[1] || strings.Contains(published, "BACKEND_INTERNAL_PORT") {
				t.Errorf("%s publishes an internal port: %q", name, published)
			}
		}
	}
	direct := strings.Split(services["kratos"].Environment["NO_PROXY"], ",")
	if !slices.Contains(direct, "identity-ingress") {
		t.Errorf("Kratos asks its outbound proxy for the ingress: NO_PROXY is %q", direct)
	}
}
