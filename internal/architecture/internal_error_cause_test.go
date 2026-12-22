package architecture

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// madeHere are the functions that may write the status 500 themselves, each
// with the place its cause comes from. Everything else uses ErrorInternal or
// InternalError of internal/platform/api, which take the cause.
var madeHere = map[string]string{
	"internal/platform/api/error_cause.go InternalError":      "takes the cause",
	"internal/platform/api/error_cause.go LogInternalErrors":  "logs the cause",
	"internal/platform/api/response_helpers.go ErrorInternal": "takes the cause",

	// The error carries the cause to the handler.
	"internal/modules/upload/inherit_job_errors.go var":       "errInternal; internalProblem adds the cause",
	"internal/platform/api/data/fetch_postgres.go readFailed": "takes the cause",

	// The answer has a body of its own.
	"internal/modules/oauth2/hydra_device_authorization.go respondDeviceServerError": "takes the cause",
	"internal/modules/sponsor/route.go handleAfdianCallback":                         "SetErrorCause",

	// The caller has the error and passes it to ErrorInternal or SetErrorCause.
	"internal/modules/admin/me_session_identity.go mapKratosSessionDeleteError":                               "handleDeleteAdminSession",
	"internal/modules/adminusers/user_integrations_email.go resolveAdminUserEmailUpdateFinalizeOutcome":       "handleUpdateUserEmail",
	"internal/modules/upload/attempt.go uploadFailure":                                                        "the upload handlers",
	"internal/modules/usergamebindings/gameaccount_verification.go mapGameAccountOwnershipVerificationError":  "handleCreateGameAccountBinding",
	"internal/modules/usergamebindings/gameaccount_verification.go mapGameAccountVerificationCodeLookupError": "handleCreateGameAccountBinding",
	"internal/modules/userprivateapi/errors.go mapPrivateAuthorizationLookupError":                            "has no caller",
	"internal/modules/userprivateapi/errors.go mapPrivateBindingOwnerError":                                   "handleGetPrivateData",
	"internal/modules/userprivateapi/errors.go mapPrivateDataQueryError":                                      "handleGetPrivateData",
	"internal/modules/userprivateapi/errors.go mapPrivateGameAccountLookupError":                              "handleGetPrivateData",

	// The result of one user in the answer to a batch, which is a 200.
	"internal/modules/adminusers/user_batch_execution.go executeBatchForceLogout": "",

	// The message says all there is: a row was loaded without its user.
	"internal/modules/admingamebindings/game_account_bindings_helpers.go ensureAdminCanManageBindingOwner": "",
	"internal/modules/admintickets/ticket_helpers.go ensureAdminCanAssignToTarget":                         "",
}

// An answer with status 500 says nothing about its cause, so the log has to:
// LogInternalErrors writes what the helpers were given.
func TestInternalErrorsHaveACause(t *testing.T) {
	root := repositoryRoot(t)
	files := token.NewFileSet()
	seen := map[string]bool{}
	causes := 0
	for _, directory := range []string{"api", "internal"} {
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
			ast.PreorderStack(file, nil, func(node ast.Node, stack []ast.Node) bool {
				if writesInternalServerError(node, stack) {
					place := filepath.ToSlash(name) + " " + enclosingFunction(stack)
					seen[place] = true
					if _, ok := madeHere[place]; !ok {
						t.Errorf("%s: %s answers 500 without a cause for the log; use ErrorInternal, or InternalError where the answer is returned", files.Position(node.Pos()), enclosingFunction(stack))
					}
				}
				if cause := causeArgument(node); cause != nil {
					causes++
					if problem := causeProblem(cause, stack); problem != "" {
						t.Errorf("%s: %s", files.Position(node.Pos()), problem)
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
	if causes == 0 {
		t.Fatal("no cause was checked")
	}
	for _, place := range slices.Sorted(maps.Keys(madeHere)) {
		if !seen[place] {
			t.Errorf("%s does not write the status 500 any more; remove it from madeHere", place)
		}
	}
}

// writesInternalServerError reports a status 500 that is not only compared
// with.
func writesInternalServerError(node ast.Node, stack []ast.Node) bool {
	parent := stack[max(len(stack)-1, 0):]
	switch node := node.(type) {
	case *ast.SelectorExpr:
		if node.Sel.Name == "ErrInternalServerError" {
			return true
		}
		if node.Sel.Name != "StatusInternalServerError" || len(parent) == 0 {
			return false
		}
		switch parent := parent[0].(type) {
		case *ast.BinaryExpr:
			return false
		case *ast.CaseClause:
			return !slices.Contains(parent.List, ast.Expr(node))
		case *ast.CallExpr:
			// http.Error: a server without Fiber, which the middleware does not
			// see.
			return calledName(parent) != "Error"
		}
		return true
	case *ast.BasicLit:
		if node.Value != "500" || len(parent) == 0 {
			return false
		}
		call, ok := parent[0].(*ast.CallExpr)
		if !ok {
			return false
		}
		switch calledName(call) {
		case "NewError", "Status", "SendStatus", "UpdatedDataResponse", "ResponseWithStruct":
			return true
		}
	}
	return false
}

// causeArgument returns the cause that node, a call of one of the helpers,
// passes on.
func causeArgument(node ast.Node) ast.Expr {
	call, ok := node.(*ast.CallExpr)
	if !ok || len(call.Args) < 2 {
		return nil
	}
	switch calledName(call) {
	case "ErrorInternal", "InternalError", "SetErrorCause", "respondDeviceServerError":
		return call.Args[1]
	}
	return nil
}

func causeProblem(cause ast.Expr, stack []ast.Node) string {
	names := map[string]bool{}
	ast.Inspect(cause, func(node ast.Node) bool {
		if name, ok := node.(*ast.Ident); ok {
			names[name.Name] = true
		}
		return true
	})
	if names["nil"] {
		return "the cause is nil; pass the error, or errors.New with what is wrong"
	}
	failed := failedErrors(stack)
	if len(failed) > 0 && !slices.ContainsFunc(failed, func(name string) bool { return names[name] }) {
		return "the cause does not contain " + strings.Join(failed, " or ") + ", the error that failed"
	}
	return ""
}

// failedErrors returns the names of the errors that the enclosing
// "if err != nil" found.
func failedErrors(stack []ast.Node) []string {
	var names []string
	for i := len(stack) - 2; i >= 0; i-- {
		switch node := stack[i].(type) {
		case *ast.FuncLit:
			return names
		case *ast.IfStmt:
			if name := nonNilError(node.Cond); name != "" && stack[i+1] == node.Body {
				names = append(names, name)
			}
		}
	}
	return names
}

func nonNilError(condition ast.Expr) string {
	binary, ok := condition.(*ast.BinaryExpr)
	if !ok {
		return ""
	}
	if binary.Op == token.LAND {
		if name := nonNilError(binary.X); name != "" {
			return name
		}
		return nonNilError(binary.Y)
	}
	left, ok := binary.X.(*ast.Ident)
	right, isName := binary.Y.(*ast.Ident)
	if ok && isName && binary.Op == token.NEQ && right.Name == "nil" && strings.HasSuffix(strings.ToLower(left.Name), "err") {
		return left.Name
	}
	return ""
}

func calledName(call *ast.CallExpr) string {
	function := call.Fun
	if instance, ok := function.(*ast.IndexExpr); ok {
		function = instance.X
	}
	switch function := function.(type) {
	case *ast.Ident:
		return function.Name
	case *ast.SelectorExpr:
		return function.Sel.Name
	}
	return ""
}

func enclosingFunction(stack []ast.Node) string {
	for _, node := range stack {
		if function, ok := node.(*ast.FuncDecl); ok {
			return function.Name.Name
		}
	}
	return "var"
}
