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
		t.Fatal("the guard found no retried reads, so it checked nothing")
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

type visitKey struct {
	fn      *types.Func
	wrapped bool
}

type retryGuard struct {
	pkg      *packages.Package
	decls    map[*types.Func]*ast.FuncDecl
	retry    map[*types.Func]bool
	callees  map[ast.Expr]bool
	assigns  map[*types.Var][]ast.Expr
	params   map[*types.Var]bool
	visited  map[visitKey]bool
	findings map[retryFinding]bool
	reads    map[token.Pos]bool
}

// checkRetryBoundary reports every call in pkg that breaks the boundary
// withRetry relies on, and counts the SDK reads it found retried.
//
// Every Chainguard SDK RPC that a Read method reaches must run inside a
// withRetry callback. Every SDK RPC that a withRetry callback reaches must be
// a read. withRetry may only be called directly, with a function literal as
// its callback. The guard follows static calls into pkg. On those paths it
// rejects any call it cannot classify: a method value of an SDK RPC, a
// context-taking call into a package outside contextPackages, and a call
// through a function value, unless every value assigned to it is the result of
// a call into pkg.
func checkRetryBoundary(pkg *packages.Package) ([]retryFinding, int) {
	g := &retryGuard{
		pkg:      pkg,
		decls:    map[*types.Func]*ast.FuncDecl{},
		retry:    map[*types.Func]bool{},
		callees:  map[ast.Expr]bool{},
		assigns:  map[*types.Var][]ast.Expr{},
		params:   map[*types.Var]bool{},
		visited:  map[visitKey]bool{},
		findings: map[retryFinding]bool{},
		reads:    map[token.Pos]bool{},
	}
	for _, name := range []string{"withRetry", "withRetryWithDelay"} {
		if fn, ok := pkg.Types.Scope().Lookup(name).(*types.Func); ok {
			g.retry[fn] = true
		}
	}
	for _, f := range pkg.Syntax {
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
				if fn, ok := pkg.TypesInfo.Defs[fd.Name].(*types.Func); ok {
					g.decls[fn] = fd
				}
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				g.callees[unwrapCallee(n.Fun)] = true
			case *ast.FuncType:
				for _, field := range n.Params.List {
					for _, id := range field.Names {
						if v, ok := pkg.TypesInfo.Defs[id].(*types.Var); ok {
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

	for fn, fd := range g.decls {
		// withRetry hands its own callback to withRetryWithDelay.
		if g.retry[fn] {
			continue
		}
		g.checkRetryUses(fd)
		if fd.Recv != nil && fd.Name.Name == "Read" {
			g.visit(fn, false)
		}
	}

	findings := make([]retryFinding, 0, len(g.findings))
	for f := range g.findings {
		findings = append(findings, f)
	}
	slices.SortFunc(findings, func(a, b retryFinding) int {
		return cmp.Or(cmp.Compare(a.pos.Filename, b.pos.Filename), cmp.Compare(a.pos.Line, b.pos.Line), cmp.Compare(a.msg, b.msg))
	})
	return findings, len(g.reads)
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

// fromLocalCalls reports whether v is a local variable whose every value comes
// from a static call into pkg. The guard walks that function, and with it the
// body of any closure it returns.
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

func (g *retryGuard) report(n ast.Node, format string, args ...any) {
	g.findings[retryFinding{pos: g.pkg.Fset.Position(n.Pos()), msg: fmt.Sprintf(format, args...)}] = true
}

// checkRetryUses checks every reference to withRetry in fd, and walks each
// callback as retried code.
func (g *retryGuard) checkRetryUses(fd *ast.FuncDecl) {
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident:
			if fn := g.retryFunc(n); fn != nil && !g.callees[n] {
				g.report(n, "%s uses %s as a value; call it directly", funcName(fd), fn.Name())
			}
		case *ast.CallExpr:
			if !g.isRetryCall(n) {
				break
			}
			if lit, ok := n.Args[len(n.Args)-1].(*ast.FuncLit); ok {
				g.walk(lit.Body, funcName(fd), true)
			} else {
				g.report(n, "%s passes withRetry a callback that is not a function literal", funcName(fd))
			}
		}
		return true
	})
}

func (g *retryGuard) visit(fn *types.Func, wrapped bool) {
	key := visitKey{fn, wrapped}
	if g.visited[key] {
		return
	}
	g.visited[key] = true
	if fd := g.decls[fn]; fd != nil {
		g.walk(fd.Body, funcName(fd), wrapped)
	}
}

// walk checks the calls in n. It skips withRetry callbacks, which
// checkRetryUses walks as retried code.
func (g *retryGuard) walk(n ast.Node, name string, wrapped bool) {
	ast.Inspect(n, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			if fn, ok := g.pkg.TypesInfo.Uses[n.Sel].(*types.Func); ok && !g.callees[n] && isSDKRPC(fn) {
				g.report(n, "%s takes a method value of %s, which the guard cannot follow", name, fn.Name())
			}
		case *ast.CallExpr:
			if g.isRetryCall(n) {
				for _, arg := range n.Args[:len(n.Args)-1] {
					g.walk(arg, name, wrapped)
				}
				return false
			}
			g.classify(n, name, wrapped)
		}
		return true
	})
}

func (g *retryGuard) classify(c *ast.CallExpr, name string, wrapped bool) {
	info := g.pkg.TypesInfo
	if tv, ok := info.Types[c.Fun]; ok && tv.IsType() {
		return
	}
	switch callee := typeutil.Callee(info, c).(type) {
	case *types.Builtin:
	case *types.Func:
		callee = callee.Origin()
		switch {
		case callee.Pkg() == g.pkg.Types:
			g.visitLocal(c, callee, name, wrapped)
		case isSDKRPC(callee):
			switch {
			case !wrapped:
				g.report(c, "%s calls %s outside withRetry", name, callee.Name())
			case !isReadRPC(callee.Name()):
				g.report(c, "%s retries %s, which isn't a read", name, callee.Name())
			default:
				g.reads[c.Pos()] = true
			}
		case takesContext(callee) && !slices.ContainsFunc(contextPackages, func(p string) bool {
			return callee.Pkg() != nil && strings.HasPrefix(callee.Pkg().Path(), p)
		}):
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

// visitLocal follows a call into this package. A call through one of its
// interfaces visits every method of that name, since any of them may run.
func (g *retryGuard) visitLocal(c *ast.CallExpr, fn *types.Func, name string, wrapped bool) {
	if g.decls[fn] != nil {
		g.visit(fn, wrapped)
		return
	}
	found := false
	for m, fd := range g.decls {
		if fd.Recv != nil && m.Name() == fn.Name() {
			found = true
			g.visit(m, wrapped)
		}
	}
	if !found {
		g.report(c, "%s calls %s, which the guard can't classify", name, fn.FullName())
	}
}

func (g *retryGuard) isRetryCall(c *ast.CallExpr) bool {
	id, ok := unwrapCallee(c.Fun).(*ast.Ident)
	return ok && g.retryFunc(id) != nil && len(c.Args) > 0
}

func (g *retryGuard) retryFunc(id *ast.Ident) *types.Func {
	if fn, ok := g.pkg.TypesInfo.Uses[id].(*types.Func); ok && g.retry[fn.Origin()] {
		return fn
	}
	return nil
}

func unwrapCallee(e ast.Expr) ast.Expr {
	for {
		switch x := e.(type) {
		case *ast.ParenExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		default:
			return e
		}
	}
}

// contextPackages take a context.Context without making an API call of their
// own. The SDK's iter package makes calls only through the fetch callback it is
// given, and the guard walks that callback where it is written.
var contextPackages = []string{
	"chainguard.dev/sdk/proto/chainguard/platform/iter",
	"context",
	"github.com/hashicorp/terraform-plugin-framework",
	"github.com/hashicorp/terraform-plugin-log",
}

// isSDKRPC reports whether fn is a context-taking method of a Chainguard SDK
// client, which includes the SDK's List*All helpers.
func isSDKRPC(fn *types.Func) bool {
	return fn.Signature().Recv() != nil && fn.Pkg() != nil &&
		strings.HasPrefix(fn.Pkg().Path(), "chainguard.dev/sdk/proto/") && takesContext(fn)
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

func funcName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	t := unwrapCallee(fd.Recv.List[0].Type)
	if star, ok := t.(*ast.StarExpr); ok {
		t = unwrapCallee(star.X)
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name + "." + fd.Name.Name
	}
	return fd.Name.Name
}
