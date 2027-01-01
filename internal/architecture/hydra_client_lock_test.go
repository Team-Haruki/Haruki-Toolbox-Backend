package architecture

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// hydraClientPackage may leave the lock to its callers.
const hydraClientPackage = "internal/modules/oauth2/"

// Hydra stores the whole client with every patch, so two changes at once can take
// each other back. Every function that patches a client, by itself or through
// one of the oauth2 module, has to hold the exclusive lock of the client before.
func TestClientsArePatchedUnderTheirLock(t *testing.T) {
	root := repositoryRoot(t)
	files := token.NewFileSet()
	functions := map[string][]*ast.FuncDecl{}
	for _, directory := range []string{"api", "cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, directory), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(files, path, nil, 0)
			if err != nil {
				return err
			}
			name, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			for _, declaration := range file.Decls {
				if function, ok := declaration.(*ast.FuncDecl); ok && function.Body != nil {
					functions[filepath.ToSlash(name)] = append(functions[filepath.ToSlash(name)], function)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	patches := map[string]bool{"PatchHydraOAuthClient": true}
	for found := true; found; {
		found = false
		for name, declared := range functions {
			for _, function := range declared {
				if strings.HasPrefix(name, hydraClientPackage) && !patches[function.Name.Name] {
					if at, locked := clientChange(function, patches); at.IsValid() && !locked {
						patches[function.Name.Name], found = true, true
					}
				}
			}
		}
	}
	callers := 0
	for name, declared := range functions {
		if strings.HasPrefix(name, hydraClientPackage) {
			continue
		}
		for _, function := range declared {
			at, locked := clientChange(function, patches)
			if !at.IsValid() {
				continue
			}
			callers++
			if !locked {
				t.Errorf("%s: %s changes a client without LockClientGrants(ctx, clientID, true) before", files.Position(at), function.Name.Name)
			}
		}
	}
	if callers < 4 {
		t.Fatalf("found %d functions that change a client: is PatchHydraOAuthClient still the one that patches?", callers)
	}
}

func TestClientChange(t *testing.T) {
	for source, wanted := range map[string]bool{
		`PatchHydraOAuthClient(ctx, cfg, id, ops)`:                                                     true,
		`x.PatchHydraOAuthClient(ctx, cfg, id, ops)`:                                                   true,
		`cfg.LockClientGrants(ctx, id, true); PatchHydraOAuthClient(ctx, cfg, id, ops)`:                false,
		`cfg.LockClientGrants(ctx, id, false); PatchHydraOAuthClient(ctx, cfg, id, ops)`:               true,
		`PatchHydraOAuthClient(ctx, cfg, id, ops); cfg.LockClientGrants(ctx, id, true)`:                true,
		`return func() { cfg.LockClientGrants(ctx, id, true); x.PatchHydraOAuthClient(ctx, cfg, id) }`: false,
		`GetHydraOAuthClient(ctx, cfg, id)`:                                                            false,
	} {
		file, err := parser.ParseFile(token.NewFileSet(), "", "package p\nfunc f() { "+source+" }", 0)
		if err != nil {
			t.Fatal(err)
		}
		at, locked := clientChange(file.Decls[0].(*ast.FuncDecl), map[string]bool{"PatchHydraOAuthClient": true})
		if got := at.IsValid() && !locked; got != wanted {
			t.Errorf("%s: changes a client without its lock: %v, want %v", source, got, wanted)
		}
	}
}

// clientChange returns where function first calls one of patches, and whether it
// has taken an exclusive lock before.
func clientChange(function *ast.FuncDecl, patches map[string]bool) (at token.Pos, locked bool) {
	ast.Inspect(function, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok || at.IsValid() {
			return !at.IsValid()
		}
		switch name := calledName(call); {
		case patches[name]:
			at = call.Pos()
		case name == "LockClientGrants" && len(call.Args) == 3:
			exclusive, ok := call.Args[2].(*ast.Ident)
			locked = locked || ok && exclusive.Name == "true"
		}
		return true
	})
	return at, locked
}
