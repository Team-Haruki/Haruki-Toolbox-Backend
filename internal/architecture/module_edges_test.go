package architecture

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// moduleImportEdges lists the imports between the modules in internal/modules.
// It is a baseline to shrink, not a registry: a new edge ties two business
// domains together. The one addition to accept is an import of admincore or
// usercore, which hold the guards and helpers that all admin and user modules
// share. A subpackage belongs to its module. Keep one edge per line, sorted.
var moduleImportEdges = []string{
	"admin -> admincore",
	"admincontent -> admincore",
	"admingamebindings -> admincore",
	"adminoauth -> admincore",
	"adminoauth -> oauth2",
	"adminrisk -> admincore",
	"adminsponsor -> admincore",
	"adminsponsor -> sponsor",
	"adminstats -> admincore",
	"adminsyslog -> admincore",
	"admintickets -> admincore",
	"admintickets -> tickets",
	"adminusers -> admincore",
	"adminusers -> oauth2",
	"adminusers -> userauth",
	"adminwebhook -> admincore",
	"adminwebhook -> webhook",
	"botsecurity -> admincore",
	"harukibotneo -> usercore",
	"oauth2 -> usercore",
	"story -> admincore",
	"subscription -> userprivateapi",
	"tickets -> admincore",
	"upload -> usercore",
	"user -> usercore",
	"useractivity -> usercore",
	"userauth -> user",
	"userauthorizesocial -> usercore",
	"usergamebindings -> usercore",
	"userinfo -> usercore",
	"useroauth -> oauth2",
	"useroauth -> usercore",
	"userpasswordreset -> user",
	"userpasswordreset -> userauth",
	"userpasswordreset -> usercore",
	"userplaylists -> usercore",
	"userprofile -> user",
	"userprofile -> userauth",
	"userprofile -> usercore",
	"usersocial -> usercore",
	"usersocial -> useremail",
	"usersponsor -> sponsor",
	"usersponsor -> usercore",
	"usersponsor -> userprivateapi",
	"usertickets -> tickets",
	"usertickets -> usercore",
}

func TestModuleImportEdgesOnlyShrink(t *testing.T) {
	added, removed := compareModuleImportEdges(moduleImportEdgesIn(t, repositoryRoot(t)), moduleImportEdges)
	if len(added) > 0 {
		t.Errorf(`new imports between modules:
%s
A module must not import another business module. Choose one of these instead:
- keep the user and admin routes of one domain in the same module;
- declare a narrow interface in the module that needs the capability and inject
  the implementation from internal/bootstrap;
- move code that several domains share to internal/platform.
Only an import of admincore or usercore may be added to moduleImportEdges in
internal/architecture/module_edges_test.go. See section 2 of
docs/backend-architecture.zh-CN.md.`, strings.Join(added, "\n"))
	}
	if len(removed) > 0 {
		t.Errorf(`these imports between modules no longer exist:
%s
Delete the lines from moduleImportEdges in
internal/architecture/module_edges_test.go, so that the imports cannot return.`, strings.Join(removed, "\n"))
	}
}

func TestModuleImportEdgesAreSortedAndUnique(t *testing.T) {
	for i := 1; i < len(moduleImportEdges); i++ {
		if moduleImportEdges[i-1] >= moduleImportEdges[i] {
			t.Errorf("%q is repeated or out of order after %q", moduleImportEdges[i], moduleImportEdges[i-1])
		}
	}
}

func TestModuleImportEdgesInCountsProductionImportsAcrossModules(t *testing.T) {
	root := t.TempDir()
	for file, imported := range map[string]string{
		"alpha/handler.go":       "beta",
		"alpha/store/store.go":   "beta/store",
		"alpha/tagged.go":        "gamma",
		"alpha/own.go":           "alpha/store",
		"alpha/handler_test.go":  "delta",
		"alpha/testdata/data.go": "delta",
	} {
		path := filepath.Join(root, "internal", "modules", filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		source := "//go:build tagged\n\npackage p\n\nimport _ \"" + modulesImportPath + "/" + imported + "\"\n"
		if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	added, removed := compareModuleImportEdges(moduleImportEdgesIn(t, root), []string{"alpha -> gamma", "alpha -> old"})
	wantAdded := []string{"alpha -> beta (internal/modules/alpha/handler.go:5, internal/modules/alpha/store/store.go:5)"}
	if !slices.Equal(added, wantAdded) {
		t.Errorf("added = %q, want %q", added, wantAdded)
	}
	if want := []string{"alpha -> old"}; !slices.Equal(removed, want) {
		t.Errorf("removed = %q, want %q", removed, want)
	}
}

// moduleImportEdgesIn maps each edge to the places that import it. Files behind
// a build tag count too.
func moduleImportEdgesIn(t *testing.T, repositoryRoot string) map[string][]string {
	t.Helper()
	edges := make(map[string][]string)
	for _, site := range forbiddenModuleImports(t, repositoryRoot, filepath.Join(repositoryRoot, "internal", "modules")) {
		position, imported, ok := strings.Cut(site, " imports "+modulesImportPath+"/")
		if !ok {
			t.Fatalf("no module in %q", site)
		}
		from, _, _ := strings.Cut(strings.TrimPrefix(position, "internal/modules/"), "/")
		to, _, _ := strings.Cut(imported, "/")
		if from != to {
			edge := from + " -> " + to
			edges[edge] = append(edges[edge], position)
		}
	}
	return edges
}

func compareModuleImportEdges(found map[string][]string, listed []string) (added, removed []string) {
	for _, edge := range slices.Sorted(maps.Keys(found)) {
		if !slices.Contains(listed, edge) {
			added = append(added, edge+" ("+strings.Join(found[edge], ", ")+")")
		}
	}
	for _, edge := range listed {
		if _, ok := found[edge]; !ok {
			removed = append(removed, edge)
		}
	}
	return added, removed
}
