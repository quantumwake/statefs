package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"strconv"
	"strings"
	"testing"
)

// seatExemptRoute is a route that never admits a tenant token. The reason
// is one line. A route absent from this map must reach seatNow.
var seatExemptRoute = map[string]string{
	"GET /health":                                       "liveness, no token",
	"GET /readyz":                                       "readiness, no token",
	"GET /api/v1/version":                               "open version, no token",
	"POST /api/v1/cluster/register":                     "machine credential only",
	"POST /api/v1/cluster/heartbeat":                    "machine credential only",
	"POST /api/v1/cluster/telemetry":                    "machine credential only",
	"POST /api/v1/cluster/instances/register":           "machine credential only",
	"POST /api/v1/cluster/instances/{id}/heartbeat":     "machine credential only",
	"POST /auth/login":                                  "mints a token",
	"POST /auth/token":                                  "mints a token",
	"POST /auth/enroll":                                 "enrollment, no acting tenant token",
	"POST /auth/oidc/code":                              "console code, no acting tenant token",
	"GET /auth/providers":                               "public provider list",
	"GET /auth/ticket/pubkey":                           "public ticket key",
	"POST /auth/introspect":                             "checks a presented credential",
	"GET /api/v1/query/endpoint":                        "query handler field, not a tenant token of this directory",
	"POST /api/v1/cluster/namespaces/move":              "console credential only",
	"POST /api/v1/cluster/namespaces/move/{id}/reverse": "console credential only",
	"GET /api/v1/cluster/namespaces/moves":              "console credential only",
	"POST /api/v1/cluster/namespaces/{ns}/transfers":    "console credential only",
	"GET /api/v1/cluster/namespaces/{ns}/transfers":     "console credential only",
	"GET /api/v1/cluster/transfers/{id}":                "console credential only",
	"POST /api/v1/cluster/transfers/{id}/cancel":        "console credential only",
	"GET /api/v1/account":                               "provider id_token, not a tenant seat",
	"POST /api/v1/account":                              "provider id_token, not a tenant seat",
	"POST /api/v1/account/tenants":                      "provider id_token, not a tenant seat",
	"DELETE /api/v1/account/tenants/{slug}":             "provider id_token, not a tenant seat",
	"POST /api/v1/account/invitations/redeem":           "provider id_token, not a tenant seat",
}

// seatRead is a call that reads the seat behind the token.
var seatRead = map[string]bool{
	"seatNow": true, "answerSeat": true, "holdSeat": true, "seatClosed": true,
}

// TestRoutesThatAdmitATenantTokenReadTheSeat reads Handler's route list
// and fails when a route that admits a tenant token never reaches seatNow.
func TestRoutesThatAdmitATenantTokenReadTheSeat(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatal(err)
	}

	pkg := pkgs["api"]
	if pkg == nil {
		t.Fatal("package api was not parsed")
	}

	methods := map[string]*ast.FuncDecl{}
	funcs := map[string]*ast.FuncDecl{}
	var handler *ast.FuncDecl
	for _, file := range pkg.Files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}

			if fn.Recv != nil && len(fn.Recv.List) == 1 && isServerType(fn.Recv.List[0].Type) {
				methods[fn.Name.Name] = fn
			}

			if serverParam(fn) != "" {
				funcs[fn.Name.Name] = fn
			}

			if fn.Name.Name == "Handler" && fn.Recv != nil {
				handler = fn
			}
		}
	}

	if handler == nil {
		t.Fatal("Handler was not found")
	}

	seen := map[string]bool{}
	ast.Inspect(handler.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) < 2 {
			return true
		}

		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || (sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle") {
			return true
		}

		x, ok := sel.X.(*ast.Ident)
		if !ok || x.Name != "mux" {
			return true
		}

		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			t.Errorf("a route pattern that is not a string literal at %s", fset.Position(call.Pos()))
			return true
		}

		pattern, _ := strconv.Unquote(lit.Value)
		seen[pattern] = true
		if _, skip := seatExemptRoute[pattern]; skip {
			return true
		}

		name, ok := calledName(call.Args[1])
		if !ok {
			t.Errorf("%s has no method to check for a seat read", pattern)
			return true
		}

		if !reachesSeat(name, methods, funcs) {
			t.Errorf("%s (%s) admits a tenant token and does not read the seat", pattern, name)
		}

		return true
	})

	if len(seen) < 50 {
		t.Fatalf("found %d routes; the parser lost them", len(seen))
	}

	for pattern := range seatExemptRoute {
		if !seen[pattern] {
			t.Errorf("exempt route %q is not registered", pattern)
		}
	}
}

func calledName(expr ast.Expr) (string, bool) {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}

	return sel.Sel.Name, true
}

func isServerType(expr ast.Expr) bool {
	star, ok := expr.(*ast.StarExpr)
	if !ok {
		return false
	}

	id, ok := star.X.(*ast.Ident)
	return ok && id.Name == "Server"
}

func serverParam(fn *ast.FuncDecl) string {
	if fn.Type.Params == nil {
		return ""
	}

	for _, field := range fn.Type.Params.List {
		if isServerType(field.Type) && len(field.Names) > 0 {
			return field.Names[0].Name
		}
	}

	return ""
}

func receiverName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) != 1 || len(fn.Recv.List[0].Names) == 0 {
		return ""
	}

	return fn.Recv.List[0].Names[0].Name
}

// reachesSeat walks methods of *Server, and package functions that take
// *Server, from name. It answers true when a call reads the seat.
func reachesSeat(name string, methods, funcs map[string]*ast.FuncDecl) bool {
	type item struct {
		fn   *ast.FuncDecl
		recv string
	}

	start := methods[name]
	if start == nil {
		start = funcs[name]
	}

	if start == nil {
		return false
	}

	recv := receiverName(start)
	if recv == "" {
		recv = serverParam(start)
	}

	queue := []item{{fn: start, recv: recv}}
	seen := map[*ast.FuncDecl]bool{}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur.fn == nil || cur.fn.Body == nil || seen[cur.fn] {
			continue
		}

		seen[cur.fn] = true
		hit := false
		ast.Inspect(cur.fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}

			switch fun := call.Fun.(type) {
			case *ast.SelectorExpr:
				if !identIs(fun.X, cur.recv) {
					return true
				}

				if seatRead[fun.Sel.Name] {
					hit = true
					return false
				}

				if next := methods[fun.Sel.Name]; next != nil {
					queue = append(queue, item{fn: next, recv: receiverName(next)})
				}

			case *ast.Ident:
				next := funcs[fun.Name]
				if next != nil && passesIdent(call.Args, cur.recv) {
					queue = append(queue, item{fn: next, recv: serverParam(next)})
				}
			}

			return true
		})
		if hit {
			return true
		}
	}

	return false
}

func identIs(expr ast.Expr, name string) bool {
	id, ok := expr.(*ast.Ident)
	return ok && name != "" && id.Name == name
}

func passesIdent(args []ast.Expr, name string) bool {
	for _, arg := range args {
		if identIs(arg, name) {
			return true
		}
	}

	return false
}
