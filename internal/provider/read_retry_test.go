/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	clientsv2 "chainguard.dev/sdk/proto/chainguard/platform/clients/v2beta1"
	iamv2 "chainguard.dev/sdk/proto/chainguard/platform/iam/v2beta1"
	registry "chainguard.dev/sdk/proto/platform/registry/v1"
)

// noRetryDelay sets retryBaseDelay to zero for the test. Tests that call it
// share the package global, so none of them may call t.Parallel().
func noRetryDelay(t *testing.T) {
	t.Helper()
	old := retryBaseDelay
	retryBaseDelay = 0
	t.Cleanup(func() { retryBaseDelay = old })
}

const (
	testRBGroup    = "0123456789abcdef0123456789abcdef01234567/0123456789abcdef"
	testRBID       = testRBGroup + "/fedcba9876543210"
	testRBIdentity = testRBGroup + "/1111111111111111"
	testRBRole     = testRBGroup + "/2222222222222222"
)

type rbResult struct {
	rb  *iamv2.RoleBinding
	err error
}

// fakeRoleBindings answers GetRoleBinding from getResults in order, repeating
// the last result once they run out. Every write fails with writeErr.
type fakeRoleBindings struct {
	iamv2.RoleBindingsServiceClient
	getResults []rbResult
	writeErr   error
	gets       int
	writes     int
}

func (f *fakeRoleBindings) GetRoleBinding(context.Context, *iamv2.GetRoleBindingRequest, ...grpc.CallOption) (*iamv2.RoleBinding, error) {
	i := min(f.gets, len(f.getResults)-1)
	f.gets++
	return f.getResults[i].rb, f.getResults[i].err
}

func (f *fakeRoleBindings) CreateRoleBinding(context.Context, *iamv2.CreateRoleBindingRequest, ...grpc.CallOption) (*iamv2.RoleBinding, error) {
	f.writes++
	return nil, f.writeErr
}

func (f *fakeRoleBindings) UpdateRoleBinding(context.Context, *iamv2.UpdateRoleBindingRequest, ...grpc.CallOption) (*iamv2.RoleBinding, error) {
	f.writes++
	return nil, f.writeErr
}

func (f *fakeRoleBindings) DeleteRoleBinding(context.Context, *iamv2.DeleteRoleBindingRequest, ...grpc.CallOption) (*emptypb.Empty, error) {
	f.writes++
	return nil, f.writeErr
}

type fakeIAMv2 struct {
	iamv2.Clients
	roleBindings iamv2.RoleBindingsServiceClient
}

func (f fakeIAMv2) RoleBindingsService() iamv2.RoleBindingsServiceClient { return f.roleBindings }

type fakeClientsV2 struct {
	clientsv2.Clients
	iam iamv2.Clients
}

func (f fakeClientsV2) IAM() iamv2.Clients { return f.iam }

// newTestRolebinding returns a rolebinding resource backed by rbs, and a
// populated state that doubles as a plan.
func newTestRolebinding(t *testing.T, rbs *fakeRoleBindings) (*rolebindingResource, tfsdk.State) {
	t.Helper()
	ctx := context.Background()

	r := &rolebindingResource{}
	r.prov = &providerData{clientV2: fakeClientsV2{iam: fakeIAMv2{roleBindings: rbs}}}

	var sresp resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &sresp)
	sch := sresp.Schema

	raw := tftypes.NewValue(sch.Type().TerraformType(ctx), map[string]tftypes.Value{
		"id":       tftypes.NewValue(tftypes.String, testRBID),
		"group":    tftypes.NewValue(tftypes.String, testRBGroup),
		"identity": tftypes.NewValue(tftypes.String, testRBIdentity),
		"role":     tftypes.NewValue(tftypes.String, testRBRole),
	})
	return r, tfsdk.State{Schema: sch, Raw: raw}
}

func TestRolebindingRead_Retry(t *testing.T) {
	noRetryDelay(t)
	ctx := context.Background()

	read := func(t *testing.T, rbs *fakeRoleBindings) resource.ReadResponse {
		t.Helper()
		r, state := newTestRolebinding(t, rbs)
		resp := resource.ReadResponse{State: state}
		r.Read(ctx, resource.ReadRequest{State: state}, &resp)
		return resp
	}

	t.Run("retries a transient error, then reads", func(t *testing.T) {
		rbs := &fakeRoleBindings{getResults: []rbResult{
			{err: status.Error(codes.Unknown, "<html><title>500 Server Error</title></html>")},
			{rb: &iamv2.RoleBinding{Uid: testRBID, IdentityUid: testRBIdentity, RoleUid: testRBRole}},
		}}
		resp := read(t, rbs)

		if resp.Diagnostics.HasError() {
			t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics.Errors())
		}
		if rbs.gets != 2 {
			t.Fatalf("GetRoleBinding calls = %d, want 2", rbs.gets)
		}
		var got rolebindingResourceModel
		resp.State.Get(ctx, &got)
		if got.ID.ValueString() != testRBID || got.Role.ValueString() != testRBRole {
			t.Fatalf("state = %+v, want id %q and role %q", got, testRBID, testRBRole)
		}
	})

	t.Run("removes the resource on NotFound without retrying", func(t *testing.T) {
		rbs := &fakeRoleBindings{getResults: []rbResult{
			{err: status.Error(codes.NotFound, "no such role binding")},
		}}
		resp := read(t, rbs)

		if resp.Diagnostics.HasError() {
			t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics.Errors())
		}
		if !resp.State.Raw.IsNull() {
			t.Fatal("state was kept, want it removed")
		}
		if rbs.gets != 1 {
			t.Fatalf("GetRoleBinding calls = %d, want 1", rbs.gets)
		}
	})

	t.Run("fails after retryMaxAttempts transient errors", func(t *testing.T) {
		rbs := &fakeRoleBindings{getResults: []rbResult{
			{err: status.Error(codes.Internal, "Internal server error")},
		}}
		resp := read(t, rbs)

		if !resp.Diagnostics.HasError() {
			t.Fatal("expected an error diagnostic")
		}
		if rbs.gets != retryMaxAttempts {
			t.Fatalf("GetRoleBinding calls = %d, want %d", rbs.gets, retryMaxAttempts)
		}
	})
}

func TestRolebindingWrites_NoRetry(t *testing.T) {
	noRetryDelay(t)
	ctx := context.Background()

	writes := map[string]func(*rolebindingResource, tfsdk.State) bool{
		"create": func(r *rolebindingResource, s tfsdk.State) bool {
			resp := resource.CreateResponse{State: s}
			r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan(s)}, &resp)
			return resp.Diagnostics.HasError()
		},
		"update": func(r *rolebindingResource, s tfsdk.State) bool {
			resp := resource.UpdateResponse{State: s}
			r.Update(ctx, resource.UpdateRequest{Plan: tfsdk.Plan(s), State: s}, &resp)
			return resp.Diagnostics.HasError()
		},
		"delete": func(r *rolebindingResource, s tfsdk.State) bool {
			resp := resource.DeleteResponse{State: s}
			r.Delete(ctx, resource.DeleteRequest{State: s}, &resp)
			return resp.Diagnostics.HasError()
		},
	}

	for name, write := range writes {
		for _, code := range []codes.Code{codes.Unknown, codes.Internal, codes.DeadlineExceeded, codes.Aborted} {
			t.Run(name+"/"+code.String(), func(t *testing.T) {
				rbs := &fakeRoleBindings{writeErr: status.Error(code, "transient")}
				r, state := newTestRolebinding(t, rbs)

				if !write(r, state) {
					t.Fatal("expected an error diagnostic")
				}
				if rbs.writes != 1 {
					t.Fatalf("write calls = %d, want 1", rbs.writes)
				}
			})
		}
	}
}

type versionMetadataResult struct {
	md  *registry.PackageVersionMetadata
	err error
}

// sequenceVersionMetadata answers GetPackageVersionMetadata from results in
// order, repeating the last result once they run out.
type sequenceVersionMetadata struct {
	registry.RegistryClient
	results []versionMetadataResult
	calls   int
}

func (s *sequenceVersionMetadata) GetPackageVersionMetadata(context.Context, *registry.PackageVersionMetadataRequest, ...grpc.CallOption) (*registry.PackageVersionMetadata, error) {
	i := min(s.calls, len(s.results)-1)
	s.calls++
	return s.results[i].md, s.results[i].err
}

func TestCalculate_Retry(t *testing.T) {
	noRetryDelay(t)
	ctx := context.Background()

	t.Run("retries a transient error, then reads", func(t *testing.T) {
		client := &sequenceVersionMetadata{results: []versionMetadataResult{
			{err: status.Error(codes.Internal, "Internal server error")},
			{md: &registry.PackageVersionMetadata{
				Versions: []*registry.PackageVersion{{Version: "1.2", Exists: true}},
			}},
		}}
		_, _, keys, diags := calculate(ctx, client, "pkg", "", nil)

		if diags.HasError() {
			t.Fatalf("unexpected diagnostics: %v", diags.Errors())
		}
		if client.calls != 2 {
			t.Fatalf("GetPackageVersionMetadata calls = %d, want 2", client.calls)
		}
		if len(keys) != 1 || keys[0] != "pkg-1.2" {
			t.Fatalf("ordered keys = %v, want [pkg-1.2]", keys)
		}
	})

	t.Run("does not retry NotFound", func(t *testing.T) {
		client := &sequenceVersionMetadata{results: []versionMetadataResult{
			{err: status.Error(codes.NotFound, "no such package")},
		}}
		_, _, _, diags := calculate(ctx, client, "pkg", "", nil)

		if diags.HasError() {
			t.Fatalf("unexpected diagnostics: %v", diags.Errors())
		}
		if client.calls != 1 {
			t.Fatalf("GetPackageVersionMetadata calls = %d, want 1", client.calls)
		}
	})
}

// readHelpers are the functions, other than Read methods, that make API reads
// for a Read.
var readHelpers = map[string]bool{
	"calculate":  true,
	"repoReadme": true,
}

// providerClients are the providerData fields that hold API clients.
var providerClients = map[string]bool{
	"client":     true,
	"clientV2":   true,
	"clientV2GA": true,
}

func isRetryCall(c *ast.CallExpr) bool {
	fun := c.Fun
	if ix, ok := fun.(*ast.IndexExpr); ok {
		fun = ix.X
	}
	id, ok := fun.(*ast.Ident)
	return ok && (id.Name == "withRetry" || id.Name == "withRetryWithDelay")
}

// isClientRPC reports whether c is an API call through one of providerData's
// clients, such as r.prov.clientV2.IAM().RolesService().GetRole(ctx, req).
// Accessors such as IAM() take no arguments and are not API calls.
func isClientRPC(c *ast.CallExpr) bool {
	sel, ok := c.Fun.(*ast.SelectorExpr)
	if !ok || len(c.Args) == 0 {
		return false
	}
	for e := sel.X; ; {
		switch x := e.(type) {
		case *ast.CallExpr:
			e = x.Fun
		case *ast.SelectorExpr:
			if p, ok := x.X.(*ast.SelectorExpr); ok && p.Sel.Name == "prov" && providerClients[x.Sel.Name] {
				return true
			}
			e = x.X
		default:
			return false
		}
	}
}

// TestWithRetryWrapsOnlyReads checks the package source. Every API call in a
// Read method or read helper must sit inside a withRetry callback. No other
// function may call withRetry: a retried write could apply twice.
func TestWithRetryWrapsOnlyReads(t *testing.T) {
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}

	fset := token.NewFileSet()
	var rpcs int
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || fn.Name.Name == "withRetry" {
				continue
			}
			isRead := (fn.Recv != nil && fn.Name.Name == "Read") || readHelpers[fn.Name.Name]

			var callbacks []*ast.FuncLit
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				c, ok := n.(*ast.CallExpr)
				if !ok || !isRetryCall(c) {
					return true
				}
				if !isRead {
					t.Errorf("%s: %s calls withRetry, which only Read methods and read helpers may call", fset.Position(c.Pos()), fn.Name.Name)
				}
				for _, arg := range c.Args {
					if lit, ok := arg.(*ast.FuncLit); ok {
						callbacks = append(callbacks, lit)
					}
				}
				return true
			})
			if !isRead {
				continue
			}

			ast.Inspect(fn.Body, func(n ast.Node) bool {
				c, ok := n.(*ast.CallExpr)
				if !ok || !isClientRPC(c) {
					return true
				}
				rpcs++
				for _, lit := range callbacks {
					if lit.Pos() <= c.Pos() && c.End() <= lit.End() {
						return true
					}
				}
				t.Errorf("%s: %s calls the API outside withRetry", fset.Position(c.Pos()), fn.Name.Name)
				return true
			})
		}
	}
	if rpcs == 0 {
		t.Fatal("found no API calls in any Read method; the source scan matched nothing")
	}
}
