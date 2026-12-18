/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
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

// TestImportPathSpellings checks importPath on spellings gofmt would rewrite
// in a fixture file.
func TestImportPathSpellings(t *testing.T) {
	src := "package p\n\nimport (\n\t_ `unsafe`\n\t_ \"\\u0072eflect\"\n\t_ \"fmt\"\n)\n"
	f, err := parser.ParseFile(token.NewFileSet(), "p.go", src, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"unsafe", "reflect", "fmt"} {
		if got, ok := importPath(f.Imports[i]); !ok || got != want {
			t.Errorf("importPath(%s) = %q, %v; want %q", f.Imports[i].Path.Value, got, ok, want)
		}
	}
}

// importPath decodes an import's path literal, which Go accepts in raw and
// escaped spellings of the same path.
func importPath(imp *ast.ImportSpec) (string, bool) {
	p, err := strconv.Unquote(imp.Path.Value)
	if err != nil {
		return imp.Path.Value, false
	}
	return p, true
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

type paramPos struct {
	fn *types.Func
	i  int
}

type retryGuard struct {
	pkg          *packages.Package
	retryRead    *types.Func
	withRetry    map[*types.Func]bool
	decls        map[*types.Func]*ast.FuncDecl
	callees      map[*ast.Ident]bool
	rpcArgs      map[*ast.Ident]bool
	assigns      map[*types.Var][]ast.Expr
	params       map[*types.Var]bool
	paramOf      map[*types.Var]paramPos
	callSites    map[*types.Func][]*ast.CallExpr
	funcValues   map[*types.Func]bool
	fieldValues  map[*types.Var][]ast.Expr
	addrTaken    map[*types.Var]bool
	fieldOwner   map[*types.Var]*types.Named
	replaceable  map[*types.Named]bool
	trusting     map[types.Object]bool
	valuesWalked map[*types.Var]bool
	visited      map[*types.Func]bool
	findings     map[retryFinding]bool
	reads        int
}

// checkRetryBoundary reports every place in pkg that breaks the boundary
// retryRead relies on, and counts its calls.
//
// retryRead is the only function that may refer to withRetry. Every reference
// to retryRead, anywhere in the package, must be a direct call. Its rpc
// argument must be a read method of a Chainguard SDK client, taken from a
// client that trustedClient traces to an SDK constructor. That method is all a
// retry can repeat.
//
// Every Read method, and every function of pkg it can reach, must make its SDK
// calls through retryRead. The guard follows static calls into pkg, and visits
// any function of pkg used as a value, since it may run later. On those paths
// it rejects any call it can't classify: a call into a package outside
// reviewedPackages, and a call through a function value, unless every value
// assigned to it is a call into pkg, which the guard then walks.
//
// The package may not import unsafe or reflect, or use go:linkname: each can
// change a value or a call target without an assignment the guard indexes.
//
// The walk doesn't follow a method that a reviewed package calls on a value
// it is given, such as a MarshalJSON that encoding/json calls. A read made
// there would go unretried. The rules that keep a retry from repeating a write
// don't depend on the walk.
//
// The guard catches the call shapes that ordinary changes produce. Code
// written to evade it is out of its scope, and is left to code review.
func checkRetryBoundary(pkg *packages.Package) ([]retryFinding, int) {
	g := &retryGuard{
		pkg:          pkg,
		withRetry:    map[*types.Func]bool{},
		decls:        map[*types.Func]*ast.FuncDecl{},
		callees:      map[*ast.Ident]bool{},
		rpcArgs:      map[*ast.Ident]bool{},
		assigns:      map[*types.Var][]ast.Expr{},
		params:       map[*types.Var]bool{},
		paramOf:      map[*types.Var]paramPos{},
		callSites:    map[*types.Func][]*ast.CallExpr{},
		funcValues:   map[*types.Func]bool{},
		fieldValues:  map[*types.Var][]ast.Expr{},
		addrTaken:    map[*types.Var]bool{},
		fieldOwner:   map[*types.Var]*types.Named{},
		replaceable:  map[*types.Named]bool{},
		trusting:     map[types.Object]bool{},
		valuesWalked: map[*types.Var]bool{},
		visited:      map[*types.Func]bool{},
		findings:     map[retryFinding]bool{},
	}
	scope := pkg.Types.Scope()
	g.retryRead, _ = scope.Lookup("retryRead").(*types.Func)
	for _, name := range []string{"withRetry", "withRetryWithDelay"} {
		if fn, ok := scope.Lookup(name).(*types.Func); ok {
			g.withRetry[fn] = true
		}
	}
	g.index()
	g.findReplaceableStructs()

	for _, f := range pkg.Syntax {
		for _, imp := range f.Imports {
			if p, ok := importPath(imp); !ok || p == "unsafe" || p == "reflect" {
				g.report(imp, "%s imports %s, which can change values the guard can't see", filepath.Base(pkg.Fset.Position(f.Pos()).Filename), p)
			}
		}
		for _, cg := range f.Comments {
			for _, c := range cg.List {
				if strings.HasPrefix(c.Text, "//go:linkname") {
					g.report(c, "go:linkname can bind a function the guard can't see")
				}
			}
		}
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

// index records, across the package: each function declaration and the
// position of its parameters; each call of a function of pkg; each identifier
// a call names, and each function of pkg used other than as a callee; the rpc
// argument of each retryRead call; every value assigned to each variable and
// struct field; and each field whose address is taken.
func (g *retryGuard) index() {
	info := g.pkg.TypesInfo
	for _, f := range g.pkg.Syntax {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			fn, ok := info.Defs[fd.Name].(*types.Func)
			if !ok {
				continue
			}
			if fd.Body != nil {
				g.decls[fn] = fd
			}
			i := 0
			for _, field := range fd.Type.Params.List {
				for _, id := range field.Names {
					if v, ok := info.Defs[id].(*types.Var); ok {
						g.paramOf[v] = paramPos{fn, i}
					}
					i++
				}
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				if id := calleeIdent(n.Fun); id != nil {
					g.callees[id] = true
				}
				if fn, ok := typeutil.Callee(info, n).(*types.Func); ok && fn.Pkg() == g.pkg.Types {
					g.callSites[fn.Origin()] = append(g.callSites[fn.Origin()], n)
				}
				if g.isRetryReadCall(n) && len(n.Args) > 2 {
					if sel, ok := ast.Unparen(n.Args[2]).(*ast.SelectorExpr); ok {
						g.rpcArgs[sel.Sel] = true
					}
				}
			case *ast.Ident:
				if fn := g.funcOf(n); fn != nil && fn.Pkg() == g.pkg.Types && !g.callees[n] {
					g.funcValues[fn] = true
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
			case *ast.RangeStmt:
				// A range clause that assigns to existing variables or fields
				// gives them values the guard can't establish.
				if n.Tok == token.ASSIGN {
					for _, e := range []ast.Expr{n.Key, n.Value} {
						if e != nil {
							g.assign(e, unknownValue)
						}
					}
				}
			case *ast.CompositeLit:
				g.compositeFields(n)
			case *ast.UnaryExpr:
				if n.Op != token.AND {
					break
				}
				if v := g.fieldOf(n.X); v != nil {
					g.addrTaken[v] = true
				} else if id, ok := ast.Unparen(n.X).(*ast.Ident); ok {
					if v, ok := info.Uses[id].(*types.Var); ok {
						g.addrTaken[v] = true
					}
				}
			}
			return true
		})
	}
}

// findReplaceableStructs records the struct type that declares each field of
// a package-level struct type, and marks such a type replaceable when another
// value can take its place without an assignment to its fields: when an
// anonymous struct type shares its underlying struct, which makes it
// assignable, or when a conversion produces it, or a pointer to it, from
// another type.
func (g *retryGuard) findReplaceableStructs() {
	info := g.pkg.TypesInfo
	var owners []*types.Named
	scope := g.pkg.Types.Scope()
	for _, name := range scope.Names() {
		tn, ok := scope.Lookup(name).(*types.TypeName)
		if !ok || tn.IsAlias() {
			continue
		}
		named, ok := tn.Type().(*types.Named)
		if !ok {
			continue
		}
		st, ok := named.Underlying().(*types.Struct)
		if !ok {
			continue
		}
		owners = append(owners, named)
		for f := range st.Fields() {
			g.fieldOwner[f] = named
		}
	}

	// Only values can stand in. The struct type expression in a type's own
	// declaration is also anonymous, and isn't one.
	for _, tv := range info.Types {
		if !tv.IsValue() {
			continue
		}
		t := derefUnalias(tv.Type)
		if _, anonymous := t.(*types.Struct); !anonymous {
			continue
		}
		for _, owner := range owners {
			if types.Identical(t, owner.Underlying()) {
				g.replaceable[owner] = true
			}
		}
	}

	for _, f := range g.pkg.Syntax {
		ast.Inspect(f, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok || len(c.Args) != 1 {
				return true
			}
			if tv, ok := info.Types[c.Fun]; !ok || !tv.IsType() {
				return true
			}
			named, ok := derefUnalias(info.TypeOf(c)).(*types.Named)
			if !ok {
				return true
			}
			if !types.Identical(derefUnalias(info.TypeOf(c.Args[0])), named) {
				g.replaceable[named] = true
			}
			return true
		})
	}
}

// derefUnalias strips aliases from t and from the type it points to, if it is
// a pointer. A type assertion on an alias such as `type snapshot = struct{…}`
// sees a *types.Alias, not the struct it stands for.
func derefUnalias(t types.Type) types.Type {
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		return types.Unalias(p.Elem())
	}
	return t
}

// unknownValue stands for an assigned value the guard can't establish. It is
// neither a call nor nil, so nothing assigned it can be trusted.
var unknownValue ast.Expr = &ast.BadExpr{}

// compositeFields records the values a struct literal gives its fields.
func (g *retryGuard) compositeFields(lit *ast.CompositeLit) {
	tv, ok := g.pkg.TypesInfo.Types[lit]
	if !ok {
		return
	}
	st, ok := tv.Type.Underlying().(*types.Struct)
	if !ok {
		return
	}
	for i, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if id, ok := kv.Key.(*ast.Ident); ok {
				if v, ok := g.pkg.TypesInfo.Uses[id].(*types.Var); ok && v.IsField() {
					g.fieldValues[v] = append(g.fieldValues[v], kv.Value)
				}
			}
		} else if i < st.NumFields() {
			g.fieldValues[st.Field(i)] = append(g.fieldValues[st.Field(i)], elt)
		}
	}
}

// fieldOf returns the struct field that e selects, if any.
func (g *retryGuard) fieldOf(e ast.Expr) *types.Var {
	sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
	if !ok {
		return nil
	}
	if s := g.pkg.TypesInfo.Selections[sel]; s != nil && s.Kind() == types.FieldVal {
		v, _ := s.Obj().(*types.Var)
		return v
	}
	return nil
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
	if v := g.fieldOf(lhs); v != nil {
		g.fieldValues[v] = append(g.fieldValues[v], value)
		return
	}
	// Go assigns through parentheses: (x) = y sets x.
	id, ok := ast.Unparen(lhs).(*ast.Ident)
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
			var client ast.Expr
			if len(n.Args) > 2 {
				client = g.sdkReadMethodClient(n.Args[2])
			}
			switch {
			case client == nil:
				g.report(n, "%s passes retryRead an rpc that isn't an SDK read method", name)
			case !g.trustedClient(client):
				g.report(n, "%s passes retryRead a method of a client that no SDK constructor made", name)
			}
		}
		return true
	})
}

// trustedClient reports whether e evaluates to a client that an SDK
// constructor made, so that its methods dispatch to the SDK's gRPC client: a
// chain of SDK client accessors such as IAM() rooted at a trusted field or a
// trusted parameter.
func (g *retryGuard) trustedClient(e ast.Expr) bool {
	info := g.pkg.TypesInfo
	switch e := ast.Unparen(e).(type) {
	case *ast.CallExpr:
		fn, ok := typeutil.Callee(info, e).(*types.Func)
		sel, isSel := ast.Unparen(e.Fun).(*ast.SelectorExpr)
		return ok && isSel && len(e.Args) == 0 && isSDKAccessor(fn) && g.trustedClient(sel.X)
	case *ast.SelectorExpr:
		v := g.fieldOf(e)
		return v != nil && g.trustedField(v)
	case *ast.Ident:
		v, ok := info.Uses[e].(*types.Var)
		return ok && g.trustedParam(v)
	}
	return false
}

// trustedField reports whether every value the package gives the unexported
// field v is nil or an SDK constructor's result, and nothing takes its address.
// Code outside the package can't set an unexported field.
//
// v must belong to a struct type declared at package scope that no other type
// in the package can stand in for. A value of a different type with the same
// underlying struct, such as an anonymous struct literal, is assignable to it
// and would replace v without an assignment to v.
func (g *retryGuard) trustedField(v *types.Var) bool {
	owner := g.fieldOwner[v]
	if owner == nil || g.replaceable[owner] || v.Exported() || g.addrTaken[v] || g.trusting[v] {
		return false
	}
	g.trusting[v] = true
	defer delete(g.trusting, v)
	for _, e := range g.fieldValues[v] {
		if !g.constructed(e) {
			return false
		}
	}
	return true
}

// sdkConstructors are the SDK functions that build a client over a gRPC
// connection. A prefix match on the SDK's packages would also trust a future
// function that takes a client and returns one, such as a wrapper.
var sdkConstructors = map[string]bool{
	"chainguard.dev/sdk/proto/platform.NewPlatformClients":                              true,
	"chainguard.dev/sdk/proto/chainguard/platform/clients/v2beta1.NewClients":           true,
	"chainguard.dev/sdk/proto/chainguard/platform/clients/v2.NewClients":                true,
	"chainguard.dev/sdk/proto/chainguard/platform/iam/v2beta1.NewClientsFromConnection": true,
}

// constructed reports whether e is nil, a call of one of sdkConstructors, or a
// variable whose address is never taken and every value of which is one of
// those.
func (g *retryGuard) constructed(e ast.Expr) bool {
	info := g.pkg.TypesInfo
	switch e := ast.Unparen(e).(type) {
	case *ast.CallExpr:
		fn, ok := typeutil.Callee(info, e).(*types.Func)
		return ok && sdkConstructors[fn.Origin().FullName()]
	case *ast.Ident:
		switch obj := info.Uses[e].(type) {
		case *types.Nil:
			return true
		case *types.Var:
			values := g.assigns[obj]
			if obj.IsField() || g.params[obj] || g.addrTaken[obj] || len(values) == 0 || g.trusting[obj] {
				return false
			}
			g.trusting[obj] = true
			defer delete(g.trusting, obj)
			for _, v := range values {
				if !g.constructed(v) {
					return false
				}
			}
			return true
		}
	}
	return false
}

// trustedParam reports whether v is a parameter of a package-level function of
// pkg that is never reassigned and never has its address taken, the function is
// only ever called directly, and every call passes a trusted client for it.
//
// A method's parameters are never trusted. A call through an interface can
// reach the method, and the guard can't tell which calls do.
func (g *retryGuard) trustedParam(v *types.Var) bool {
	pos, ok := g.paramOf[v]
	if !ok || pos.fn.Signature().Recv() != nil || len(g.assigns[v]) > 0 || g.addrTaken[v] || g.funcValues[pos.fn] || g.trusting[v] {
		return false
	}
	sites := g.callSites[pos.fn]
	if len(sites) == 0 {
		return false
	}
	g.trusting[v] = true
	defer delete(g.trusting, v)
	for _, c := range sites {
		if pos.i >= len(c.Args) || !g.trustedClient(c.Args[pos.i]) {
			return false
		}
	}
	return true
}

// sdkReadMethodClient returns the client expression of e when e is a method
// value of an SDK client's read method, and nil otherwise.
func (g *retryGuard) sdkReadMethodClient(e ast.Expr) ast.Expr {
	sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
	if !ok {
		return nil
	}
	s := g.pkg.TypesInfo.Selections[sel]
	if s == nil || s.Kind() != types.MethodVal {
		return nil
	}
	if fn, ok := s.Obj().(*types.Func); ok && isSDKClientRPC(fn) && isReadRPC(fn.Name()) {
		return sel.X
	}
	return nil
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
	case fn.Pkg() == g.pkg.Types && isInterfaceMethod(fn) && isRPCShaped(fn):
		g.report(id, "%s takes a method value of %s through a local interface outside retryRead", name, fn.Name())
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
		case callee.Pkg() == g.pkg.Types && isInterfaceMethod(callee) && isRPCShaped(callee):
			// An SDK client can satisfy the interface, so the call may be an
			// unretried RPC however the package's own types implement it.
			g.report(c, "%s calls %s through a local interface; call the SDK method through retryRead", name, callee.Name())
		case callee.Pkg() == g.pkg.Types:
			g.visitLocal(c, callee, name)
		case isSDKClientRPC(callee):
			g.report(c, "%s calls %s directly; call it through retryRead", name, callee.Name())
		case !g.reviewed(callee):
			g.report(c, "%s calls %s, which the guard can't classify", name, callee.FullName())
		}
	case *types.Var:
		if !g.fromLocalCalls(callee, name) {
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

// fromLocalCalls reports whether every value assigned to the variable v,
// local or package-level, is a static call into pkg, and nothing takes v's
// address, which would allow a store the guard can't see. It walks each of those
// calls, wherever it is written. That covers the called function, any closure
// it returns, any function of pkg it refers to, and the call's arguments.
func (g *retryGuard) fromLocalCalls(v *types.Var, name string) bool {
	values := g.assigns[v]
	if len(values) == 0 || v.IsField() || g.params[v] || g.addrTaken[v] {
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
	if !g.valuesWalked[v] {
		g.valuesWalked[v] = true
		for _, e := range values {
			g.walk(e, name)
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
			return isSDKAccessor(fn)
		}
	}
	return reviewedPackages[path]
}

// isSDKAccessor reports whether fn is a method of an SDK client interface that
// takes nothing and returns only SDK client interfaces, such as IAM().
func isSDKAccessor(fn *types.Func) bool {
	recv := fn.Signature().Recv()
	return recv != nil && types.IsInterface(recv.Type()) && fn.Pkg() != nil &&
		strings.HasPrefix(fn.Pkg().Path(), sdkProtoPrefix) &&
		fn.Signature().Params().Len() == 0 && returnsOnlySDKClients(fn)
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
	"google.golang.org/protobuf/types/known/structpb":                 true,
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
		named, ok := types.Unalias(v.Type()).(*types.Named)
		if !ok || !types.IsInterface(named) || named.Obj().Pkg() == nil ||
			!strings.HasPrefix(named.Obj().Pkg().Path(), sdkProtoPrefix) {
			return false
		}
	}
	return true
}

func isInterfaceMethod(fn *types.Func) bool {
	recv := fn.Signature().Recv()
	return recv != nil && types.IsInterface(recv.Type())
}

// isRPCShaped reports whether fn's last parameter is ...grpc.CallOption, which
// only a gRPC method or a stand-in for one needs.
func isRPCShaped(fn *types.Func) bool {
	sig := fn.Signature()
	if !sig.Variadic() {
		return false
	}
	// A local alias such as `type callOption = grpc.CallOption` still matches
	// the SDK's signature.
	last, ok := types.Unalias(sig.Params().At(sig.Params().Len() - 1).Type()).(*types.Slice)
	if !ok {
		return false
	}
	named, ok := types.Unalias(last.Elem()).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "google.golang.org/grpc" && named.Obj().Name() == "CallOption"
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
	named, ok := types.Unalias(params.At(0).Type()).(*types.Named)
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
