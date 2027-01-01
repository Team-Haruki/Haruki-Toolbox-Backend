package architecture

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A client with IPv6 has a whole network of addresses, so whatever counts per
// client names it with fairslots.AddressName and not with c.IP().
func TestClientsAreCountedByNetwork(t *testing.T) {
	root := repositoryRoot(t)
	files := token.NewFileSet()
	named := 0
	for _, directory := range []string{"api", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, directory), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(files, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(file, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				if calledName(call) == "AddressName" {
					named++
				}
				name := calledName(call)
				if !slices.ContainsFunc([]string{"Key", "Keys", "Bucket"}, func(suffix string) bool { return strings.HasSuffix(name, suffix) }) {
					return true
				}
				for _, argument := range call.Args {
					if address, ok := argument.(*ast.CallExpr); ok && calledName(address) == "IP" && len(address.Args) == 0 {
						t.Errorf("%s: %s gets a single address; use fairslots.AddressName", files.Position(address.Pos()), name)
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if named == 0 {
		t.Fatal("nothing uses AddressName")
	}
}
