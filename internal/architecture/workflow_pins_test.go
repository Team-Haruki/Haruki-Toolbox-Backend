package architecture

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

var (
	workflowUse = regexp.MustCompile(`(?m)^\s*(?:- )?uses:\s*(\S.*?)\s*$`)
	// The comment is what Dependabot keeps up to date and what people read.
	pinnedUse = regexp.MustCompile(`^\S+@[0-9a-f]{40} # v\d+(\.\d+)*$`)
)

// A tag can be moved to other code, and the workflows run what they use with the
// secrets and the write permissions of this repository.
func TestWorkflowsPinWhatTheyUse(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(repositoryRoot(t), ".github", "workflows", "*.y*ml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no workflows found: %v", err)
	}
	for _, path := range files {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, use := range workflowUse.FindAllStringSubmatch(string(content), -1) {
			if !pinnedUse.MatchString(use[1]) {
				t.Errorf("%s uses %q; pin it to a commit and name the version (@<40 hex digits> # v1.2.3)", filepath.Base(path), use[1])
			}
		}
	}
}
