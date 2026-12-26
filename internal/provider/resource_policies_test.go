/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	v2iter "chainguard.dev/sdk/proto/chainguard/platform/iter"
	common "chainguard.dev/sdk/proto/platform/common/v1"
	policies "chainguard.dev/sdk/proto/platform/policies/v1"
	policiestest "chainguard.dev/sdk/proto/platform/policies/v1/test"
	platformtest "chainguard.dev/sdk/proto/platform/test"
)

const (
	testPolicyOrg      = "ef127a7c0909329f04b43d845cf80eea4247a07b"
	testPolicyID       = testPolicyOrg + "/1111111111111111"
	testPolicyBinding  = testPolicyOrg + "/2222222222222222"
	testPolicyOverride = testPolicyOrg + "/3333333333333333"
)

func TestJSONEqual(t *testing.T) {
	if !jsonEqual(`{ "b": 1, "a": [1, 2] }`, `{"a":[1,2],"b":1}`) {
		t.Error("jsonEqual: same value in another layout is not equal")
	}
	if jsonEqual(`{"a":[1,2]}`, `{"a":[2,1]}`) {
		t.Error("jsonEqual: list order is ignored")
	}
	if jsonEqual(`not json`, `not json`) {
		t.Error("jsonEqual: invalid JSON is equal")
	}
}

func TestJSONState(t *testing.T) {
	for _, c := range []struct {
		name    string
		current types.String
		got     string
		want    types.String
	}{{
		name:    "same JSON is kept as written",
		current: types.StringValue(`{ "b": [1, 2], "a": true }`),
		got:     `{"a":true,"b":[1,2]}`,
		want:    types.StringValue(`{ "b": [1, 2], "a": true }`),
	}, {
		name:    "changed outside terraform takes the API's value",
		current: types.StringValue(`{"a":true}`),
		got:     `{"a":false}`,
		want:    types.StringValue(`{"a":false}`),
	}, {
		name:    "import has no current value",
		current: types.StringNull(),
		got:     `7`,
		want:    types.StringValue(`7`),
	}} {
		t.Run(c.name, func(t *testing.T) {
			if got := jsonState(c.current, c.got); !got.Equal(c.want) {
				t.Errorf("jsonState(%v, %q): got = %v, want = %v", c.current, c.got, got, c.want)
			}
		})
	}
}

func TestParametersRoundTrip(t *testing.T) {
	const in = `{"days":14,"purls":["pkg:npm/left-pad"],"strict":true}`
	params, err := jsonToParameters(in)
	if err != nil {
		t.Fatalf("jsonToParameters: %v", err)
	}
	want := map[string]*structpb.Value{
		"days":   structpb.NewNumberValue(14),
		"purls":  structpb.NewListValue(&structpb.ListValue{Values: []*structpb.Value{structpb.NewStringValue("pkg:npm/left-pad")}}),
		"strict": structpb.NewBoolValue(true),
	}
	if diff := cmp.Diff(want, params, protocmp.Transform()); diff != "" {
		t.Errorf("parameters (-want, +got):\n%s", diff)
	}
	out, err := parametersToJSON(params)
	if err != nil {
		t.Fatalf("parametersToJSON: %v", err)
	}
	if out != in {
		t.Errorf("parametersToJSON: got = %s, want = %s", out, in)
	}

	if _, err := jsonToParameters(`[1]`); err == nil {
		t.Error("jsonToParameters accepted a list")
	}
}

func TestPolicyBindingModel(t *testing.T) {
	ctx := t.Context()
	rts, _ := types.SetValueFrom(ctx, types.StringType, []string{"libraries.chainguard.dev/NPMPackage"})
	plan := policyBindingResourceModel{
		ID:                 types.StringNull(),
		ParentID:           types.StringValue(testPolicyOrg),
		Policy:             types.StringValue(testPolicyID),
		Mode:               types.StringValue("DRY_RUN"),
		ResourceTypes:      types.SetUnknown(types.StringType),
		Parameters:         types.StringValue(`{ "blocked_purls": ["pkg:npm/@angular/core"] }`),
		ResolvedParameters: types.StringUnknown(),
	}
	b, diags := plan.toBinding(ctx)
	if diags.HasError() {
		t.Fatalf("toBinding: %v", diags)
	}
	purls := func(p string) *structpb.Value {
		return structpb.NewListValue(&structpb.ListValue{Values: []*structpb.Value{structpb.NewStringValue(p)}})
	}
	want := &policies.Binding{
		Policy:     testPolicyID,
		Mode:       policies.PolicyMode_POLICY_MODE_DRY_RUN,
		Parameters: map[string]*structpb.Value{"blocked_purls": purls("pkg:npm/@angular/core")},
	}
	if diff := cmp.Diff(want, b, protocmp.Transform()); diff != "" {
		t.Errorf("toBinding (-want, +got):\n%s", diff)
	}

	// The API canonicalizes the PURL. After the create, parameters keep the
	// value as written, so Terraform sees the result it planned, and the
	// API's answer goes in resolved_parameters.
	got := &policies.Binding{
		Id:            testPolicyBinding,
		Policy:        testPolicyID,
		Mode:          policies.PolicyMode_POLICY_MODE_DRY_RUN,
		ResourceTypes: []string{"libraries.chainguard.dev/NPMPackage"},
		Parameters:    map[string]*structpb.Value{"blocked_purls": purls("pkg:npm/%40angular/core")},
	}
	if diags := plan.fromBinding(ctx, got, true /* written */); diags.HasError() {
		t.Fatalf("fromBinding: %v", diags)
	}
	wantModel := policyBindingResourceModel{
		ID:                 types.StringValue(testPolicyBinding),
		ParentID:           types.StringValue(testPolicyOrg),
		Policy:             types.StringValue(testPolicyID),
		Mode:               types.StringValue("DRY_RUN"),
		ResourceTypes:      rts,
		Parameters:         types.StringValue(`{ "blocked_purls": ["pkg:npm/@angular/core"] }`),
		ResolvedParameters: types.StringValue(`{"blocked_purls":["pkg:npm/%40angular/core"]}`),
	}
	if diff := cmp.Diff(wantModel, plan); diff != "" {
		t.Errorf("fromBinding after create (-want, +got):\n%s", diff)
	}

	// A refresh that reads the same answer back changes nothing.
	if diags := plan.fromBinding(ctx, got, false /* written */); diags.HasError() {
		t.Fatalf("fromBinding: %v", diags)
	}
	if diff := cmp.Diff(wantModel, plan); diff != "" {
		t.Errorf("fromBinding on refresh (-want, +got):\n%s", diff)
	}
}

func TestParametersState(t *testing.T) {
	const days7 = `{"days":7}`
	for _, c := range []struct {
		name     string
		current  types.String
		stored   types.String
		resolved string
		written  bool
		want     types.String
	}{{
		name:     "a default filled in on create is not a change",
		current:  types.StringNull(),
		stored:   types.StringUnknown(),
		resolved: days7,
		written:  true,
		want:     types.StringNull(),
	}, {
		name:     "a default filled in is kept out on refresh",
		current:  types.StringNull(),
		stored:   types.StringValue(days7),
		resolved: days7,
		want:     types.StringNull(),
	}, {
		name:     "changed outside terraform",
		current:  types.StringNull(),
		stored:   types.StringValue(days7),
		resolved: `{"days":30}`,
		want:     types.StringValue(`{"days":30}`),
	}, {
		name:     "import takes the API's parameters",
		current:  types.StringNull(),
		stored:   types.StringNull(),
		resolved: days7,
		want:     types.StringValue(days7),
	}, {
		name:     "import of a binding with no parameters",
		current:  types.StringNull(),
		stored:   types.StringNull(),
		resolved: `{}`,
		want:     types.StringNull(),
	}, {
		name:     "parameters cleared outside terraform keep an empty object as written",
		current:  types.StringValue(`{}`),
		stored:   types.StringValue(days7),
		resolved: `{}`,
		want:     types.StringValue(`{}`),
	}} {
		t.Run(c.name, func(t *testing.T) {
			got := parametersState(c.current, c.stored, c.resolved, c.written)
			if !got.Equal(c.want) {
				t.Errorf("parametersState: got = %v, want = %v", got, c.want)
			}
		})
	}
}

func TestPolicyBindingResourceTypes(t *testing.T) {
	filter := func(id string) *policies.PolicyFilter {
		return &policies.PolicyFilter{
			Uidp:     &common.UIDPFilter{Ids: []string{id}},
			PageSize: v2iter.DefaultPageSize,
		}
	}
	missing := testPolicyOrg + "/9999999999999999"
	r := &policyBindingResource{managedResource{prov: &providerData{
		client: platformtest.MockPlatformClients{
			PoliciesClient: policiestest.MockPoliciesClients{
				PoliciesOnClient: policiestest.MockPoliciesClient{
					OnListPolicies: []policiestest.OnListPolicies{{
						Given: filter(testPolicyID),
						List: &policies.PolicyList{Items: []*policies.Policy{{
							Id:                    testPolicyID,
							Name:                  "cooldown",
							SupportedResourceType: "libraries.chainguard.dev/NPMPackage@v1",
						}}},
					}, {
						Given: filter(missing),
						List:  &policies.PolicyList{},
					}},
				},
			},
		},
	}}}

	got, err := r.policyResourceTypes(t.Context(), testPolicyID)
	if err != nil {
		t.Fatalf("policyResourceTypes: %v", err)
	}
	if diff := cmp.Diff([]string{"libraries.chainguard.dev/NPMPackage"}, got); diff != "" {
		t.Errorf("policyResourceTypes (-want, +got):\n%s", diff)
	}
	if _, err := r.policyResourceTypes(t.Context(), missing); err == nil {
		t.Error("policyResourceTypes of a missing policy: want an error")
	}
}

func TestGetBinding(t *testing.T) {
	mock := policiestest.MockPoliciesClients{
		BindingsOnClient: policiestest.MockBindingsClient{
			OnListBindings: []policiestest.OnListBindings{{
				Given: &policies.BindingFilter{
					Uidp:     &common.UIDPFilter{Ids: []string{testPolicyBinding}},
					PageSize: v2iter.DefaultPageSize,
				},
				List: &policies.BindingList{Items: []*policies.Binding{{Id: testPolicyBinding, Policy: testPolicyID}}},
			}, {
				Given: &policies.BindingFilter{
					Uidp:     &common.UIDPFilter{Ids: []string{testPolicyOrg + "/9999999999999999"}},
					PageSize: v2iter.DefaultPageSize,
				},
				List: &policies.BindingList{},
			}},
		},
	}
	b, err := getBinding(t.Context(), mock, testPolicyBinding)
	if err != nil {
		t.Fatalf("getBinding: %v", err)
	}
	if b.GetPolicy() != testPolicyID {
		t.Errorf("getBinding: got policy %q, want %q", b.GetPolicy(), testPolicyID)
	}
	if b, err := getBinding(t.Context(), mock, testPolicyOrg+"/9999999999999999"); err != nil || b != nil {
		t.Errorf("getBinding of a missing binding: got = %v, %v; want nil, nil", b, err)
	}
}

func TestGetOverride(t *testing.T) {
	filter := func(id string) *policies.OverrideFilter {
		return &policies.OverrideFilter{
			Uidp:           &common.UIDPFilter{Ids: []string{id}},
			IncludeExpired: true,
			PageSize:       v2iter.DefaultPageSize,
		}
	}
	revoked := testPolicyOrg + "/4444444444444444"
	expired := &policies.Override{Id: testPolicyOverride, ExpiresAt: timestamppb.New(time.Now().Add(-time.Hour))}
	mock := policiestest.MockPoliciesClients{
		OverridesOnClient: policiestest.MockOverridesClient{
			OnListOverrides: []policiestest.OnListOverrides{{
				Given: filter(testPolicyOverride),
				List:  &policies.OverrideList{Items: []*policies.Override{expired}},
			}, {
				Given: filter(revoked),
				List:  &policies.OverrideList{Items: []*policies.Override{{Id: revoked, DeletedAt: timestamppb.Now()}}},
			}},
		},
	}
	// An expired override is kept, so Terraform doesn't recreate it.
	if o, err := getOverride(t.Context(), mock, testPolicyOverride); err != nil || o.GetId() != testPolicyOverride {
		t.Errorf("getOverride of an expired override: got = %v, %v", o, err)
	}
	// A revoked one is gone.
	if o, err := getOverride(t.Context(), mock, revoked); err != nil || o != nil {
		t.Errorf("getOverride of a revoked override: got = %v, %v; want nil, nil", o, err)
	}
}

func TestOnlyIndex(t *testing.T) {
	ids := []string{"a", "b", "b"}
	if i, err := onlyIndex(ids, "a", "policy"); err != nil || i != 0 {
		t.Errorf("onlyIndex(a): got = %d, %v", i, err)
	}
	if i, err := onlyIndex(ids, "c", "policy"); err != nil || i != -1 {
		t.Errorf("onlyIndex(c): got = %d, %v; want -1, nil", i, err)
	}
	if _, err := onlyIndex(ids, "b", "policy"); err == nil {
		t.Error("onlyIndex(b): want an error for a duplicate id")
	}
}

func TestUpdateOverrideRequest(t *testing.T) {
	const later = "2030-01-02T03:04:05Z"
	laterTime, _ := time.Parse(time.RFC3339, later)
	state := policyOverrideResourceModel{
		ID:        types.StringValue(testPolicyOverride),
		Reason:    types.StringValue("vetted"),
		ExpiresAt: types.StringValue("2029-01-01T00:00:00Z"),
	}
	for _, c := range []struct {
		name string
		plan policyOverrideResourceModel
		want *policies.UpdateOverrideRequest
	}{{
		name: "reason",
		plan: policyOverrideResourceModel{Reason: types.StringValue("re-vetted"), ExpiresAt: state.ExpiresAt},
		want: &policies.UpdateOverrideRequest{Id: testPolicyOverride, Reason: "re-vetted"},
	}, {
		name: "new expiry",
		plan: policyOverrideResourceModel{Reason: state.Reason, ExpiresAt: types.StringValue(later)},
		want: &policies.UpdateOverrideRequest{Id: testPolicyOverride, ExpiresAt: timestamppb.New(laterTime)},
	}, {
		name: "removing the expiry makes it permanent",
		plan: policyOverrideResourceModel{Reason: state.Reason, ExpiresAt: types.StringNull()},
		want: &policies.UpdateOverrideRequest{Id: testPolicyOverride, Permanent: true},
	}} {
		t.Run(c.name, func(t *testing.T) {
			got, err := updateOverrideRequest(&c.plan, &state)
			if err != nil {
				t.Fatalf("updateOverrideRequest: %v", err)
			}
			if diff := cmp.Diff(c.want, got, protocmp.Transform()); diff != "" {
				t.Errorf("updateOverrideRequest (-want, +got):\n%s", diff)
			}
		})
	}
}

func TestTimestampState(t *testing.T) {
	ts := timestamppb.New(time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC))
	for _, c := range []struct {
		name    string
		current types.String
		got     *timestamppb.Timestamp
		want    types.String
	}{
		{name: "same instant in another zone is kept", current: types.StringValue("2030-01-01T22:04:05-05:00"), got: ts, want: types.StringValue("2030-01-01T22:04:05-05:00")},
		{name: "fraction of a second dropped by the API is kept", current: types.StringValue("2030-01-02T03:04:05.5Z"), got: ts, want: types.StringValue("2030-01-02T03:04:05.5Z")},
		{name: "changed outside terraform", current: types.StringValue("2031-01-01T00:00:00Z"), got: ts, want: types.StringValue("2030-01-02T03:04:05Z")},
		{name: "never expires", current: types.StringValue("2031-01-01T00:00:00Z"), got: nil, want: types.StringNull()},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := timestampState(c.current, c.got); !got.Equal(c.want) {
				t.Errorf("timestampState: got = %v, want = %v", got, c.want)
			}
		})
	}
}

func TestArtifactIDState(t *testing.T) {
	for _, c := range []struct {
		name    string
		current types.String
		got     string
		want    string
	}{
		{name: "scoped npm package", current: types.StringValue("pkg:npm/@angular/core@1.0.0"), got: "pkg:npm/%40angular/core@1.0.0", want: "pkg:npm/@angular/core@1.0.0"},
		{name: "PyPI name", current: types.StringValue("pkg:pypi/Django"), got: "pkg:pypi/django", want: "pkg:pypi/Django"},
		{name: "repo and digest", current: types.StringValue("cgr.dev/acme/python@sha256:abc"), got: "sha256:abc", want: "cgr.dev/acme/python@sha256:abc"},
		{name: "import", current: types.StringNull(), got: "pkg:npm/%40angular/core@1.0.0", want: "pkg:npm/%40angular/core@1.0.0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := artifactIDState(c.current, c.got); got.ValueString() != c.want {
				t.Errorf("artifactIDState(%v, %q): got = %v, want = %q", c.current, c.got, got, c.want)
			}
		})
	}
}

func TestParameterSchemaRoundTrip(t *testing.T) {
	in := parameterSchemaModel{
		Name:          types.StringValue("days"),
		Type:          types.StringValue("INTEGER"),
		Description:   types.StringValue("Days to wait"),
		Default:       types.StringValue(`7`),
		Minimum:       types.Int64Value(0),
		Maximum:       types.Int64Value(30),
		AllowedValues: types.StringValue(`[ 0, 7, 14 ]`),
		Required:      types.BoolValue(false),
		Deprecated:    types.BoolValue(false),
		Format:        types.StringNull(),
	}
	ps, err := in.toProto()
	if err != nil {
		t.Fatalf("toProto: %v", err)
	}
	want := &policies.ParameterSchema{
		Name:        "days",
		Type:        policies.ParameterType_PARAMETER_TYPE_INTEGER,
		Description: "Days to wait",
		Default:     structpb.NewNumberValue(7),
		Minimum:     structpb.NewNumberValue(0),
		Maximum:     structpb.NewNumberValue(30),
		AllowedValues: []*structpb.Value{
			structpb.NewNumberValue(0), structpb.NewNumberValue(7), structpb.NewNumberValue(14),
		},
	}
	if diff := cmp.Diff(want, ps, protocmp.Transform()); diff != "" {
		t.Errorf("toProto (-want, +got):\n%s", diff)
	}

	out, err := parameterSchemaFromProto(ps, in)
	if err != nil {
		t.Fatalf("parameterSchemaFromProto: %v", err)
	}
	if diff := cmp.Diff(in, out); diff != "" {
		t.Errorf("round trip (-want, +got):\n%s", diff)
	}

	purl := parameterSchemaModel{
		Name:          types.StringValue("purls"),
		Type:          types.StringValue("STRING_LIST"),
		Format:        types.StringValue("PURL"),
		AllowedValues: types.StringValue(`"not a list"`),
	}
	if _, err := purl.toProto(); err == nil {
		t.Error("toProto accepted allowed_values that isn't a list")
	}
	purl.AllowedValues = types.StringNull()
	ps, err = purl.toProto()
	if err != nil {
		t.Fatalf("toProto: %v", err)
	}
	if ps.GetFormat() != policies.ParameterFormat_PARAMETER_FORMAT_PURL {
		t.Errorf("toProto format: got = %v, want PURL", ps.GetFormat())
	}
}

func TestPolicyDataSourceFilter(t *testing.T) {
	m := policyDataSourceModel{
		Name:                  types.StringValue("cooldown"),
		SupportedResourceType: types.StringValue("libraries.chainguard.dev/NPMPackage@v1"),
		ParentID:              types.StringNull(),
		PolicyType:            types.StringValue("SYSTEM"),
	}
	want := &policies.PolicyFilter{
		Name:                  "cooldown",
		SupportedResourceType: "libraries.chainguard.dev/NPMPackage@v1",
		PolicyType:            policies.PolicyType_POLICY_TYPE_SYSTEM,
	}
	if diff := cmp.Diff(want, m.policyFilter(), protocmp.Transform()); diff != "" {
		t.Errorf("policyFilter (-want, +got):\n%s", diff)
	}
}
