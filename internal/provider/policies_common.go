/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"google.golang.org/protobuf/types/known/structpb"

	v2iter "chainguard.dev/sdk/proto/chainguard/platform/iter"
	common "chainguard.dev/sdk/proto/platform/common/v1"
	policies "chainguard.dev/sdk/proto/platform/policies/v1"
	"github.com/chainguard-dev/terraform-provider-chainguard/internal/validators"
)

// listPolicies returns every policy that matches req, retrying each page on
// its own.
func listPolicies(ctx context.Context, c policies.Clients, req *policies.PolicyFilter) ([]*policies.Policy, error) {
	return v2iter.All(v2iter.Paginate(ctx, req, "policies", func(ctx context.Context, r *policies.PolicyFilter) ([]*policies.Policy, string, error) {
		resp, err := retryRead(ctx, "list policies", c.Policies().ListPolicies, r)
		if err != nil {
			return nil, "", err
		}
		return resp.GetItems(), resp.GetNextPageToken(), nil
	}))
}

// getPolicy returns the policy with the given id, or nil if there is none.
// The policies API has no Get, so this lists by exact id.
func getPolicy(ctx context.Context, c policies.Clients, id string) (*policies.Policy, error) {
	items, err := listPolicies(ctx, c, &policies.PolicyFilter{Uidp: &common.UIDPFilter{Ids: []string{id}}})
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.GetId()
	}
	i, err := onlyIndex(ids, id, "policy")
	if err != nil || i < 0 {
		return nil, err
	}
	return items[i], nil
}

// getBinding returns the binding with the given id, or nil if there is none.
func getBinding(ctx context.Context, c policies.Clients, id string) (*policies.Binding, error) {
	items, err := v2iter.All(v2iter.Paginate(ctx, &policies.BindingFilter{Uidp: &common.UIDPFilter{Ids: []string{id}}}, "bindings",
		func(ctx context.Context, r *policies.BindingFilter) ([]*policies.Binding, string, error) {
			resp, err := retryRead(ctx, "list policy bindings", c.Bindings().ListBindings, r)
			if err != nil {
				return nil, "", err
			}
			return resp.GetItems(), resp.GetNextPageToken(), nil
		}))
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.GetId()
	}
	i, err := onlyIndex(ids, id, "policy binding")
	if err != nil || i < 0 {
		return nil, err
	}
	return items[i], nil
}

// getOverride returns the override with the given id, or nil if there is none
// or it has been revoked. An expired override is still returned: it is kept by
// the API, and dropping it from state would make Terraform recreate it.
func getOverride(ctx context.Context, c policies.Clients, id string) (*policies.Override, error) {
	items, err := v2iter.All(v2iter.Paginate(ctx, &policies.OverrideFilter{
		Uidp:           &common.UIDPFilter{Ids: []string{id}},
		IncludeExpired: true,
	}, "overrides", func(ctx context.Context, r *policies.OverrideFilter) ([]*policies.Override, string, error) {
		resp, err := retryRead(ctx, "list policy overrides", c.Overrides().ListOverrides, r)
		if err != nil {
			return nil, "", err
		}
		return resp.GetItems(), resp.GetNextPageToken(), nil
	}))
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.GetId()
	}
	i, err := onlyIndex(ids, id, "policy override")
	if err != nil || i < 0 || items[i].GetDeletedAt() != nil {
		return nil, err
	}
	return items[i], nil
}

// onlyIndex returns the index of id in ids, the ids of a list filtered by
// id, or -1 when it isn't there.
func onlyIndex(ids []string, id, kind string) (int, error) {
	found := -1
	for i, v := range ids {
		if v != id {
			continue
		}
		if found >= 0 {
			return -1, fmt.Errorf("fatal data corruption: id %s matched more than one %s", id, kind)
		}
		found = i
	}
	return found, nil
}

// policyModeNames maps the mode names used in configuration to the API's.
var policyModeNames = map[string]policies.PolicyMode{
	"ENFORCED": policies.PolicyMode_POLICY_MODE_ENFORCED,
	"DRY_RUN":  policies.PolicyMode_POLICY_MODE_DRY_RUN,
}

func policyModeFromString(s string) policies.PolicyMode {
	return policyModeNames[s]
}

func policyModeToString(m policies.PolicyMode) string {
	return strings.TrimPrefix(m.String(), "POLICY_MODE_")
}

func policyTypeToString(t policies.PolicyType) string {
	return strings.TrimPrefix(t.String(), "POLICY_TYPE_")
}

// jsonToValue decodes a JSON document into a protobuf Value.
func jsonToValue(s string) (*structpb.Value, error) {
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	return structpb.NewValue(v)
}

// valueToJSON encodes a protobuf Value as JSON. Unlike protojson, the output
// is stable: object keys are sorted and there is no random whitespace.
func valueToJSON(v *structpb.Value) (string, error) {
	b, err := json.Marshal(v.AsInterface())
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// jsonToParameters decodes a JSON object into a binding's parameter map.
func jsonToParameters(s string) (map[string]*structpb.Value, error) {
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil, fmt.Errorf("parameters must be a JSON object: %w", err)
	}
	out := make(map[string]*structpb.Value, len(m))
	for k, v := range m {
		pv, err := structpb.NewValue(v)
		if err != nil {
			return nil, fmt.Errorf("parameter %q: %w", k, err)
		}
		out[k] = pv
	}
	return out, nil
}

// parametersToJSON encodes a binding's parameter map as a JSON object.
func parametersToJSON(m map[string]*structpb.Value) (string, error) {
	return valueToJSON(structpb.NewStructValue(&structpb.Struct{Fields: m}))
}

// jsonEqual reports whether a and b are the same JSON value, ignoring
// formatting and key order. Invalid JSON is never equal.
func jsonEqual(a, b string) bool {
	ca, errA := canonicalJSON(a)
	cb, errB := canonicalJSON(b)
	return errA == nil && errB == nil && ca == cb
}

// canonicalJSON re-encodes s with sorted keys and no whitespace.
func canonicalJSON(s string) (string, error) {
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return "", err
	}
	b, err := json.Marshal(v)
	return string(b), err
}

// jsonState returns the JSON value to store for an attribute. When the value
// from the API is the same JSON as the current one, the current one is kept
// as written, so formatting never shows as a diff.
func jsonState(current types.String, got string) types.String {
	if !current.IsNull() && !current.IsUnknown() && jsonEqual(current.ValueString(), got) {
		return current
	}
	return types.StringValue(got)
}

// validJSON is a validator for attributes that hold a JSON document.
func validJSON() validator.String {
	return validators.ValidateStringFuncs(func(s string) error {
		if !json.Valid([]byte(s)) {
			return fmt.Errorf("%q is not valid JSON", s)
		}
		return nil
	})
}

// validJSONObject is a validator for attributes that hold a JSON object.
func validJSONObject() validator.String {
	return validators.ValidateStringFuncs(func(s string) error {
		var m map[string]any
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			return fmt.Errorf("must be a JSON object, as jsonencode({...}) produces: %w", err)
		}
		return nil
	})
}

// versionedResourceType is a validator for a versioned resource type, such as
// "libraries.chainguard.dev/NPMPackage@v1".
func versionedResourceType() validator.String {
	return stringvalidator.RegexMatches(regexp.MustCompile(`^[a-z0-9.-]+/[A-Za-z0-9]+@v[0-9]+$`),
		`must be a versioned resource type, such as "libraries.chainguard.dev/NPMPackage@v1"`)
}
