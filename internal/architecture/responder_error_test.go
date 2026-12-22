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

// The response helpers return nil once the answer is written. A function that
// returns a value and passes that nil on as its error tells the caller "loaded,
// no error", and the caller overwrites the written error with 200 and null
// data. A handled flag next to the error is the accepted alternative.
func TestLoadersDoNotReturnAWrittenAnswerAsTheirError(t *testing.T) {
	root := repositoryRoot(t)
	files := token.NewFileSet()
	checked := 0
	err := filepath.WalkDir(filepath.Join(root, "internal"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		file, err := parser.ParseFile(files, path, nil, 0)
		if err != nil {
			return err
		}
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Body == nil || !returnsValueAndError(function.Type) {
				continue
			}
			checked++
			ast.Inspect(function.Body, func(node ast.Node) bool {
				if _, nested := node.(*ast.FuncLit); nested {
					return false
				}
				statement, ok := node.(*ast.ReturnStmt)
				if !ok || len(statement.Results) < 2 {
					return true
				}
				if call, ok := statement.Results[len(statement.Results)-1].(*ast.CallExpr); ok && isResponder(call.Fun) {
					t.Errorf("%s: %s returns a written answer as its error; return a *fiber.Error and let the handler call RespondError", files.Position(statement.Pos()), function.Name.Name)
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked == 0 {
		t.Fatal("no function was checked")
	}
}

func returnsValueAndError(signature *ast.FuncType) bool {
	if signature.Results == nil || len(signature.Results.List) < 2 {
		return false
	}
	for _, result := range signature.Results.List {
		if name, ok := result.Type.(*ast.Ident); ok && name.Name == "bool" {
			return false
		}
	}
	last, ok := signature.Results.List[len(signature.Results.List)-1].Type.(*ast.Ident)
	return ok && last.Name == "error"
}

func isResponder(function ast.Expr) bool {
	if instance, ok := function.(*ast.IndexExpr); ok {
		function = instance.X
	}
	selector, ok := function.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	switch selector.Sel.Name {
	case "ErrorBadRequest", "ErrorUnauthorized", "ErrorForbidden", "ErrorNotFound", "ErrorInternal",
		"UpdatedDataResponse", "ResponseWithStruct", "SuccessResponse", "RespondError":
		return true
	}
	return false
}
