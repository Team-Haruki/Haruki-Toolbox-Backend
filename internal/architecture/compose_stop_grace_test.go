package architecture

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/config"

	"gopkg.in/yaml.v3"
)

// Docker sends SIGKILL after stop_grace_period (10s when unset). Killing the
// backend while an inherit job holds the only copy of a transferred account's
// credential loses the account, so the container must outlive the drain.
func TestBackendStopGracePeriodCoversTheTransferDrain(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repositoryRoot(t), "docker-compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var compose struct {
		Services map[string]struct {
			StopGracePeriod string `yaml:"stop_grace_period"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &compose); err != nil {
		t.Fatal(err)
	}
	grace, err := time.ParseDuration(compose.Services["backend"].StopGracePeriod)
	if err != nil {
		t.Fatalf("backend stop_grace_period: %v", err)
	}
	empty := filepath.Join(t.TempDir(), "empty.yaml")
	if err := os.WriteFile(empty, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(empty)
	if err != nil {
		t.Fatal(err)
	}
	// The last ordinary drain starts when the transfer has ended; the rest is
	// for closing the connections.
	need := time.Duration(cfg.Backend.TransferDrainTimeout+cfg.Backend.ShutdownTimeout+15) * time.Second
	if grace < need {
		t.Fatalf("backend stop_grace_period = %s, want at least %s", grace, need)
	}
}
