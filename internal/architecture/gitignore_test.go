package architecture

import (
	"os/exec"
	"testing"
)

// Whoever keeps a deployment in a checkout must not be able to add its secrets.
func TestFilesWithSecretsAreIgnored(t *testing.T) {
	root := repositoryRoot(t)
	if err := exec.Command("git", "-C", root, "rev-parse", "--git-dir").Run(); err != nil {
		t.Skipf("not a git checkout: %v", err)
	}
	for path, ignored := range map[string]bool{
		"haruki-toolbox-configs.yaml":              true,
		"haruki-toolbox-configs.production.yaml":   true,
		"haruki-toolbox-configs.example.yaml":      false,
		".env":                                     true,
		".env.production":                          true,
		".env.example":                             false,
		"external/kratos/apple-signing.p8":         true,
		"inherit-vault-master.key":                 true,
		"certificates/private.pem":                 true,
		"internal/architecture/dependency_test.go": false,
	} {
		err := exec.Command("git", "-C", root, "check-ignore", "--quiet", "--no-index", path).Run()
		if got := err == nil; got != ignored {
			t.Errorf("%s: ignored = %v, want %v", path, got, ignored)
		}
	}
}
