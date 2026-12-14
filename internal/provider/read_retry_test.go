/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"context"
	"slices"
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
	regv2 "chainguard.dev/sdk/proto/chainguard/platform/registry/v2beta1"
	registry "chainguard.dev/sdk/proto/platform/registry/v1"
)

// isolateRetries sets retryBaseDelay to zero and gives the test unspent
// readBudgets. Tests that call it share those package globals, so none of them
// may call t.Parallel().
func isolateRetries(t *testing.T) {
	t.Helper()
	old := retryBaseDelay
	retryBaseDelay = 0
	clearReadBudgets()
	t.Cleanup(func() {
		retryBaseDelay = old
		clearReadBudgets()
	})
}

func clearReadBudgets() {
	readBudgets.mu.Lock()
	defer readBudgets.mu.Unlock()
	readBudgets.budgets = nil
}

const (
	testRBGroup    = "0123456789abcdef0123456789abcdef01234567/0123456789abcdef"
	testRBID       = testRBGroup + "/fedcba9876543210"
	testRBIdentity = testRBGroup + "/1111111111111111"
	testRBRole     = testRBGroup + "/2222222222222222"
	testRBNewRole  = testRBGroup + "/3333333333333333"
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
	isolateRetries(t)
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
			{rb: &iamv2.RoleBinding{Uid: testRBID, IdentityUid: testRBIdentity, RoleUid: testRBNewRole}},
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
		if got.Role.ValueString() != testRBNewRole {
			t.Fatalf("state role = %q, want %q from the successful read", got.Role.ValueString(), testRBNewRole)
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

	t.Run("makes one attempt while the IAM budget is spent, until an IAM read succeeds", func(t *testing.T) {
		readBudgets.get(budgetKey(&iamv2.GetRoleBindingRequest{})).failures.Store(retryBudgetFailures)

		failing := &fakeRoleBindings{getResults: []rbResult{
			{err: status.Error(codes.Internal, "Internal server error")},
		}}
		if resp := read(t, failing); !resp.Diagnostics.HasError() {
			t.Fatal("expected an error diagnostic")
		}
		if failing.gets != 1 {
			t.Fatalf("GetRoleBinding calls while spent = %d, want 1", failing.gets)
		}

		repos := &pagedRepos{results: map[string][]pageResult{
			"": {{resp: &regv2.ListReposResponse{}}},
		}}
		if _, err := listRepos(ctx, fakeRegistryV2{repos: repos}, &regv2.ListReposRequest{}); err != nil {
			t.Fatalf("listRepos: %v", err)
		}
		failing = &fakeRoleBindings{getResults: []rbResult{
			{err: status.Error(codes.Internal, "Internal server error")},
		}}
		read(t, failing)
		if failing.gets != 1 {
			t.Fatalf("GetRoleBinding calls after a registry read succeeded = %d, want 1", failing.gets)
		}

		ok := &fakeRoleBindings{getResults: []rbResult{
			{rb: &iamv2.RoleBinding{Uid: testRBID, IdentityUid: testRBIdentity, RoleUid: testRBRole}},
		}}
		if resp := read(t, ok); resp.Diagnostics.HasError() {
			t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics.Errors())
		}

		failing = &fakeRoleBindings{getResults: []rbResult{
			{err: status.Error(codes.Internal, "Internal server error")},
		}}
		read(t, failing)
		if failing.gets != retryMaxAttempts {
			t.Fatalf("GetRoleBinding calls after an IAM read succeeded = %d, want %d", failing.gets, retryMaxAttempts)
		}
	})
}

func TestRolebindingWrites_NoRetry(t *testing.T) {
	isolateRetries(t)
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
	isolateRetries(t)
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

type pageResult struct {
	resp *regv2.ListReposResponse
	err  error
}

// pagedRepos answers ListRepos for a page token from results[token] in order,
// repeating the last result once they run out. It records every token it is
// asked for.
type pagedRepos struct {
	regv2.ReposServiceClient
	results map[string][]pageResult
	tokens  []string
}

func (p *pagedRepos) ListRepos(_ context.Context, req *regv2.ListReposRequest, _ ...grpc.CallOption) (*regv2.ListReposResponse, error) {
	tok := req.GetPageToken()
	rs := p.results[tok]
	r := rs[min(countOf(p.tokens, tok), len(rs)-1)]
	p.tokens = append(p.tokens, tok)
	return r.resp, r.err
}

func countOf(s []string, v string) (n int) {
	for _, x := range s {
		if x == v {
			n++
		}
	}
	return n
}

type fakeRegistryV2 struct {
	regv2.Clients
	repos regv2.ReposServiceClient
}

func (f fakeRegistryV2) ReposService() regv2.ReposServiceClient { return f.repos }

func TestListRepos_RetriesEachPage(t *testing.T) {
	isolateRetries(t)

	repos := &pagedRepos{results: map[string][]pageResult{
		"": {
			{resp: &regv2.ListReposResponse{Repos: []*regv2.Repo{{Uid: "a"}}, NextPageToken: "p2"}},
		},
		"p2": {
			{err: status.Error(codes.Internal, "Internal server error")},
			{resp: &regv2.ListReposResponse{Repos: []*regv2.Repo{{Uid: "b"}}}},
		},
	}}
	got, err := listRepos(context.Background(), fakeRegistryV2{repos: repos}, &regv2.ListReposRequest{})
	if err != nil {
		t.Fatalf("listRepos: %v", err)
	}

	if want := []string{"", "p2", "p2"}; !slices.Equal(repos.tokens, want) {
		t.Fatalf("page tokens requested = %q, want %q", repos.tokens, want)
	}
	var uids []string
	for _, r := range got {
		uids = append(uids, r.GetUid())
	}
	if want := []string{"a", "b"}; !slices.Equal(uids, want) {
		t.Fatalf("repos = %q, want %q", uids, want)
	}
}
