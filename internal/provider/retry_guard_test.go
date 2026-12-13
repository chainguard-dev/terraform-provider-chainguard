/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/types/typeutil"
)

func TestRetryBoundary(t *testing.T) {
	findings, reads := checkRetryBoundary(loadPackage(t, "."))
	for _, f := range findings {
		t.Errorf("%s: %s", f.pos, f.msg)
	}
	if reads == 0 {
		t.Fatal("the guard found no retryRead calls, so it checked nothing")
	}
}

// TestRetryBoundaryFixture runs checkRetryBoundary over testdata/retryguard.
// Every line there that ends in `// want "text"` must draw exactly one finding
// whose message contains text, and no other line may draw one.
func TestRetryBoundaryFixture(t *testing.T) {
	pkg := loadPackage(t, "./testdata/retryguard")
	findings, _ := checkRetryBoundary(pkg)

	wantRE := regexp.MustCompile(`^// want "([^"]+)"$`)
	want := map[string]string{}
	for _, f := range pkg.Syntax {
		for _, cg := range f.Comments {
			for _, c := range cg.List {
				if m := wantRE.FindStringSubmatch(c.Text); m != nil {
					want[lineKey(pkg.Fset.Position(c.Pos()))] = m[1]
				}
			}
		}
	}

	got := map[string]string{}
	for _, f := range findings {
		key := lineKey(f.pos)
		if prev, ok := got[key]; ok {
			t.Errorf("%s: two findings: %q and %q", key, prev, f.msg)
		}
		got[key] = f.msg
		switch text, ok := want[key]; {
		case !ok:
			t.Errorf("%s: unexpected finding: %s", key, f.msg)
		case !strings.Contains(f.msg, text):
			t.Errorf("%s: finding %q does not contain %q", key, f.msg, text)
		}
	}
	for key, text := range want {
		if _, ok := got[key]; !ok {
			t.Errorf("%s: no finding, want one containing %q", key, text)
		}
	}
}

func lineKey(p token.Position) string {
	return fmt.Sprintf("%s:%d", filepath.Base(p.Filename), p.Line)
}

func loadPackage(t *testing.T, pattern string) *packages.Package {
	t.Helper()
	cfg := &packages.Config{Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo}
	pkgs, err := packages.Load(cfg, pattern)
	if err != nil {
		t.Fatalf("loading %s: %v", pattern, err)
	}
	if len(pkgs) != 1 {
		t.Fatalf("loading %s: got %d packages, want 1", pattern, len(pkgs))
	}
	if packages.PrintErrors(pkgs) > 0 {
		t.Fatalf("%s does not type-check", pattern)
	}
	return pkgs[0]
}

type retryFinding struct {
	pos token.Position
	msg string
}

type retryGuard struct {
	pkg       *packages.Package
	retryRead *types.Func
	withRetry map[*types.Func]bool
	decls     map[*types.Func]*ast.FuncDecl
	callees   map[*ast.Ident]bool
	rpcArgs   map[*ast.Ident]bool
	assigns   map[*types.Var][]ast.Expr
	params    map[*types.Var]bool
	visited   map[*types.Func]bool
	findings  map[retryFinding]bool
	reads     int
}

// checkRetryBoundary reports every place in pkg that breaks the boundary
// retryRead relies on, and counts its calls.
//
// retryRead is the only function that may refer to withRetry. Every reference
// to retryRead, anywhere in the package, must be a direct call, and its rpc
// argument must be a read method of a Chainguard SDK client. That method is
// all a retry can repeat.
//
// Every Read method, and every function of pkg it can reach, must make its SDK
// calls through retryRead. The guard follows static calls into pkg, and visits
// any function of pkg used as a value, since it may run later. On those paths
// it rejects any call it can't classify: a call through a function value other
// than one returned by a call into pkg, and a call into a package outside
// reviewedPackages.
//
// The guard trusts that a value of an SDK client interface type is the SDK's
// own client.
func checkRetryBoundary(pkg *packages.Package) ([]retryFinding, int) {
	g := &retryGuard{
		pkg:       pkg,
		withRetry: map[*types.Func]bool{},
		decls:     map[*types.Func]*ast.FuncDecl{},
		callees:   map[*ast.Ident]bool{},
		rpcArgs:   map[*ast.Ident]bool{},
		assigns:   map[*types.Var][]ast.Expr{},
		params:    map[*types.Var]bool{},
		visited:   map[*types.Func]bool{},
		findings:  map[retryFinding]bool{},
	}
	scope := pkg.Types.Scope()
	g.retryRead, _ = scope.Lookup("retryRead").(*types.Func)
	for _, name := range []string{"withRetry", "withRetryWithDelay"} {
		if fn, ok := scope.Lookup(name).(*types.Func); ok {
			g.withRetry[fn] = true
		}
	}
	g.index()

	for _, f := range pkg.Syntax {
		for _, d := range f.Decls {
			name, owner := "package scope", (*types.Func)(nil)
			if fd, ok := d.(*ast.FuncDecl); ok {
				name = funcName(fd)
				owner, _ = pkg.TypesInfo.Defs[fd.Name].(*types.Func)
			}
			g.checkRetryRefs(d, name, owner)
		}
	}
	for fn, fd := range g.decls {
		if fd.Recv != nil && fd.Name.Name == "Read" {
			g.visit(fn)
		}
	}

	findings := make([]retryFinding, 0, len(g.findings))
	for f := range g.findings {
		findings = append(findings, f)
	}
	slices.SortFunc(findings, func(a, b retryFinding) int {
		return cmp.Or(cmp.Compare(a.pos.Filename, b.pos.Filename), cmp.Compare(a.pos.Line, b.pos.Line), cmp.Compare(a.msg, b.msg))
	})
	return findings, g.reads
}

// index records each function declaration, the identifier each call names,
// the rpc argument of each retryRead call, each parameter, and every value
// assigned to each variable.
func (g *retryGuard) index() {
	info := g.pkg.TypesInfo
	for _, f := range g.pkg.Syntax {
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
				if fn, ok := info.Defs[fd.Name].(*types.Func); ok {
					g.decls[fn] = fd
				}
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				if id := calleeIdent(n.Fun); id != nil {
					g.callees[id] = true
				}
				if g.isRetryReadCall(n) && len(n.Args) > 2 {
					if sel, ok := ast.Unparen(n.Args[2]).(*ast.SelectorExpr); ok {
						g.rpcArgs[sel.Sel] = true
					}
				}
			case *ast.FuncType:
				for _, field := range n.Params.List {
					for _, id := range field.Names {
						if v, ok := info.Defs[id].(*types.Var); ok {
							g.params[v] = true
						}
					}
				}
			case *ast.AssignStmt:
				for i, lhs := range n.Lhs {
					g.assign(lhs, valueFor(n.Rhs, i))
				}
			case *ast.ValueSpec:
				for i, id := range n.Names {
					g.assign(id, valueFor(n.Values, i))
				}
			}
			return true
		})
	}
}

// valueFor returns the expression that supplies the i'th assigned value. A
// multi-value call supplies them all, and a declaration with no values
// supplies none.
func valueFor(values []ast.Expr, i int) ast.Expr {
	switch {
	case len(values) == 0:
		return nil
	case len(values) == 1:
		return values[0]
	default:
		return values[i]
	}
}

func (g *retryGuard) assign(lhs, value ast.Expr) {
	id, ok := lhs.(*ast.Ident)
	if !ok {
		return
	}
	obj := g.pkg.TypesInfo.Defs[id]
	if obj == nil {
		obj = g.pkg.TypesInfo.Uses[id]
	}
	if v, ok := obj.(*types.Var); ok {
		g.assigns[v] = append(g.assigns[v], value)
	}
}

// checkRetryRefs checks every reference to withRetry and retryRead in the
// declaration d, which owner declares when d is a function.
func (g *retryGuard) checkRetryRefs(d ast.Decl, name string, owner *types.Func) {
	mayUseWithRetry := owner != nil && (owner == g.retryRead || g.withRetry[owner])
	ast.Inspect(d, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident:
			fn := g.funcOf(n)
			switch {
			case fn == nil:
			case g.withRetry[fn] && !mayUseWithRetry:
				g.report(n, "%s refers to %s; only retryRead may", name, fn.Name())
			case fn == g.retryRead && !g.callees[n]:
				g.report(n, "%s uses retryRead as a value; call it directly", name)
			}
		case *ast.CallExpr:
			if !g.isRetryReadCall(n) {
				break
			}
			g.reads++
			if len(n.Args) < 3 || !g.isSDKReadMethodValue(n.Args[2]) {
				g.report(n, "%s passes retryRead an rpc that isn't an SDK read method", name)
			}
		}
		return true
	})
}

func (g *retryGuard) isSDKReadMethodValue(e ast.Expr) bool {
	sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
	if !ok {
		return false
	}
	s := g.pkg.TypesInfo.Selections[sel]
	if s == nil || s.Kind() != types.MethodVal {
		return false
	}
	fn, ok := s.Obj().(*types.Func)
	return ok && isSDKClientRPC(fn) && isReadRPC(fn.Name())
}

func (g *retryGuard) visit(fn *types.Func) {
	if g.visited[fn] {
		return
	}
	g.visited[fn] = true
	if fd := g.decls[fn]; fd != nil {
		g.walk(fd.Body, funcName(fd))
	}
}

// walk checks the calls in n, which runs on a Read path, and the functions it
// refers to.
func (g *retryGuard) walk(n ast.Node, name string) {
	ast.Inspect(n, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident:
			if fn := g.funcOf(n); fn != nil && !g.callees[n] && !g.rpcArgs[n] {
				g.reference(n, fn, name)
			}
		case *ast.CallExpr:
			g.classify(n, name)
		}
		return true
	})
}

// reference checks fn, which the Read path refers to without calling it.
func (g *retryGuard) reference(id *ast.Ident, fn *types.Func, name string) {
	switch {
	case g.withRetry[fn] || fn == g.retryRead:
		// checkRetryRefs reports these.
	case fn.Pkg() == g.pkg.Types:
		g.visitLocal(id, fn, name)
	case isSDKClientRPC(fn):
		g.report(id, "%s takes a method value of %s outside retryRead", name, fn.Name())
	case !g.reviewed(fn):
		g.report(id, "%s refers to %s, which the guard can't classify", name, fn.FullName())
	}
}

func (g *retryGuard) classify(c *ast.CallExpr, name string) {
	info := g.pkg.TypesInfo
	if tv, ok := info.Types[c.Fun]; ok && tv.IsType() {
		return
	}
	switch callee := typeutil.Callee(info, c).(type) {
	case *types.Builtin:
	case *types.Func:
		callee = callee.Origin()
		switch {
		case g.withRetry[callee] || callee == g.retryRead:
			// checkRetryRefs checks these calls.
		case callee.Pkg() == g.pkg.Types:
			g.visitLocal(c, callee, name)
		case isSDKClientRPC(callee):
			g.report(c, "%s calls %s directly; call it through retryRead", name, callee.Name())
		case !g.reviewed(callee):
			g.report(c, "%s calls %s, which the guard can't classify", name, callee.FullName())
		}
	case *types.Var:
		if !g.fromLocalCalls(callee) {
			g.report(c, "%s calls a function value, which the guard can't classify", name)
		}
	default:
		g.report(c, "%s calls a function value, which the guard can't classify", name)
	}
}

// visitLocal follows fn into this package. A method of one of its interfaces
// visits every method of that name, since any of them may run.
func (g *retryGuard) visitLocal(n ast.Node, fn *types.Func, name string) {
	if g.decls[fn] != nil {
		g.visit(fn)
		return
	}
	found := false
	for m, fd := range g.decls {
		if fd.Recv != nil && m.Name() == fn.Name() {
			found = true
			g.visit(m)
		}
	}
	if !found {
		g.report(n, "%s calls %s, which the guard can't classify", name, fn.FullName())
	}
}

// fromLocalCalls reports whether v is a local variable whose every value comes
// from a static call into pkg. The guard walks that function, and with it the
// body of any closure it returns and any function of pkg it refers to.
func (g *retryGuard) fromLocalCalls(v *types.Var) bool {
	values := g.assigns[v]
	if len(values) == 0 || v.IsField() || g.params[v] {
		return false
	}
	for _, e := range values {
		c, ok := e.(*ast.CallExpr)
		if !ok {
			return false
		}
		fn, ok := typeutil.Callee(g.pkg.TypesInfo, c).(*types.Func)
		if !ok || fn.Pkg() != g.pkg.Types {
			return false
		}
	}
	return true
}

// reviewed reports whether fn, from outside this package, is known to make no
// Chainguard API call. An SDK client accessor such as IAM() qualifies because
// it only returns another client.
func (g *retryGuard) reviewed(fn *types.Func) bool {
	if fn.Pkg() == nil {
		return true
	}
	path := fn.Pkg().Path()
	if strings.HasPrefix(path, sdkProtoPrefix) {
		recv := fn.Signature().Recv()
		switch {
		case recv == nil:
			return reviewedPackages[path]
		case !types.IsInterface(recv.Type()):
			// A method of a generated message, such as GetUid.
			return true
		default:
			return returnsOnlySDKClients(fn)
		}
	}
	return reviewedPackages[path]
}

const sdkProtoPrefix = "chainguard.dev/sdk/proto/"

// reviewedPackages make no Chainguard API call of their own. The SDK's iter
// package calls only the fetch callback it is given, and the guard walks that
// callback where it is written. Add a package only after reading what the Read
// path calls in it.
var reviewedPackages = map[string]bool{
	"chainguard.dev/apko/pkg/build/types/registryconv":  true,
	"chainguard.dev/sdk/proto/capabilities":             true,
	"chainguard.dev/sdk/proto/chainguard/platform/iter": true,
	"chainguard.dev/sdk/uidp":                           true,
	"context":                                           true,
	"crypto/sha256":                                     true,
	"encoding/json":                                     true,
	"fmt":                                               true,
	"github.com/google/go-cmp/cmp":                      true,
	"github.com/hashicorp/terraform-plugin-framework/diag":            true,
	"github.com/hashicorp/terraform-plugin-framework/tfsdk":           true,
	"github.com/hashicorp/terraform-plugin-framework/types":           true,
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes": true,
	"github.com/hashicorp/terraform-plugin-log/tflog":                 true,
	"google.golang.org/grpc/internal/status":                          true,
	"google.golang.org/grpc/status":                                   true,
	"google.golang.org/protobuf/encoding/protojson":                   true,
	"google.golang.org/protobuf/proto":                                true,
	"google.golang.org/protobuf/testing/protocmp":                     true,
	"google.golang.org/protobuf/types/known/durationpb":               true,
	"google.golang.org/protobuf/types/known/timestamppb":              true,
	"gopkg.in/yaml.v2": true,
	"maps":             true,
	"slices":           true,
	"strconv":          true,
	"strings":          true,
	"sync":             true,
	"time":             true,
}

// isSDKClientRPC reports whether fn is a context-taking method of a Chainguard
// SDK client interface.
func isSDKClientRPC(fn *types.Func) bool {
	recv := fn.Signature().Recv()
	return recv != nil && types.IsInterface(recv.Type()) && fn.Pkg() != nil &&
		strings.HasPrefix(fn.Pkg().Path(), sdkProtoPrefix) && takesContext(fn)
}

func returnsOnlySDKClients(fn *types.Func) bool {
	results := fn.Signature().Results()
	if results.Len() == 0 {
		return false
	}
	for v := range results.Variables() {
		named, ok := v.Type().(*types.Named)
		if !ok || !types.IsInterface(named) || named.Obj().Pkg() == nil ||
			!strings.HasPrefix(named.Obj().Pkg().Path(), sdkProtoPrefix) {
			return false
		}
	}
	return true
}

// isReadRPC reports whether an SDK RPC only reads. ResolveConfig resolves an
// apko configuration against a repo and stores nothing.
func isReadRPC(name string) bool {
	return name == "ResolveConfig" ||
		strings.HasPrefix(name, "Get") || strings.HasPrefix(name, "List") || strings.HasPrefix(name, "Lookup")
}

func takesContext(fn *types.Func) bool {
	params := fn.Signature().Params()
	if params.Len() == 0 {
		return false
	}
	named, ok := params.At(0).Type().(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "context" && named.Obj().Name() == "Context"
}

func (g *retryGuard) isRetryReadCall(c *ast.CallExpr) bool {
	id := calleeIdent(c.Fun)
	return id != nil && g.retryRead != nil && g.funcOf(id) == g.retryRead
}

// funcOf returns the function id refers to, if any.
func (g *retryGuard) funcOf(id *ast.Ident) *types.Func {
	if fn, ok := g.pkg.TypesInfo.Uses[id].(*types.Func); ok {
		return fn.Origin()
	}
	return nil
}

// calleeIdent returns the identifier a call's function expression names, after
// parentheses, type arguments and a selector's operand.
func calleeIdent(e ast.Expr) *ast.Ident {
	for {
		switch x := e.(type) {
		case *ast.ParenExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		case *ast.SelectorExpr:
			return x.Sel
		case *ast.Ident:
			return x
		default:
			return nil
		}
	}
}

func (g *retryGuard) report(n ast.Node, format string, args ...any) {
	g.findings[retryFinding{pos: g.pkg.Fset.Position(n.Pos()), msg: fmt.Sprintf(format, args...)}] = true
}

func funcName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	t := fd.Recv.List[0].Type
	if star, ok := t.(*ast.StarExpr); ok {
		t = star.X
	}
	if ix, ok := t.(*ast.IndexExpr); ok {
		t = ix.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name + "." + fd.Name.Name
	}
	return fd.Name.Name
}
