/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"context"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	registry "chainguard.dev/sdk/proto/chainguard/platform/registry/v2beta1"
	registrytest "chainguard.dev/sdk/proto/chainguard/platform/registry/v2beta1/test"
	"chainguard.dev/sdk/proto/chainguard/platform/test"
	"github.com/chainguard-dev/clog/slogtest"
)

// mockOverlayBindingsUpdateClient adds UpdateOverlayBinding, which the
// SDK's MockOverlayBindingsServiceClient does not implement, matched the
// same way the SDK mock matches its other methods.
type mockOverlayBindingsUpdateClient struct {
	registrytest.MockOverlayBindingsServiceClient
	OnUpdateOverlayBinding []test.On[*registry.UpdateOverlayBindingRequest, *registry.OverlayBinding]
}

func (m mockOverlayBindingsUpdateClient) UpdateOverlayBinding(_ context.Context, given *registry.UpdateOverlayBindingRequest, _ ...grpc.CallOption) (*registry.OverlayBinding, error) {
	return test.Match(m.T, m.OnUpdateOverlayBinding, given, "update-overlay-binding", protocmp.Transform())
}

// bindingsOnlyRegistry routes OverlayBindingsService to the update-capable mock.
type bindingsOnlyRegistry struct {
	registrytest.MockClients
	bindings mockOverlayBindingsUpdateClient
}

func (m *bindingsOnlyRegistry) OverlayBindingsService() registry.OverlayBindingsServiceClient {
	return m.bindings
}

func TestImageOverlayBindingResource_update(t *testing.T) {
	const (
		repoID    = "0123456789abcdef0123456789abcdef01234567/0123456789abcdef"
		overlayID = "0123456789abcdef0123456789abcdef01234567/fedcba9876543210"
		bindingID = repoID + "/0011223344556677"
	)
	model := func(kind string, tags []string, variant string) imageOverlayBindingResourceModel {
		sel := tagSelectorModel{
			Kind:        types.StringValue(kind),
			Tags:        types.ListNull(types.StringType),
			VariantType: types.StringNull(),
		}
		if tags != nil {
			elems := make([]attr.Value, 0, len(tags))
			for _, tag := range tags {
				elems = append(elems, types.StringValue(tag))
			}
			sel.Tags = types.ListValueMust(types.StringType, elems)
		}
		if variant != "" {
			sel.VariantType = types.StringValue(variant)
		}
		obj, diags := types.ObjectValueFrom(context.Background(), tagSelectorAttrTypes(), sel)
		if diags.HasError() {
			t.Fatalf("tag selector object: %v", diags)
		}
		return imageOverlayBindingResourceModel{
			ID:          types.StringValue(bindingID),
			RepoID:      types.StringValue(repoID),
			OverlayID:   types.StringValue(overlayID),
			TagSelector: obj,
		}
	}
	exact := func(tags ...string) *registry.TagSelector {
		return &registry.TagSelector{Kind: registry.TagSelector_KIND_EXACT, Tags: tags}
	}
	variantDev := &registry.TagSelector{
		Kind:        registry.TagSelector_KIND_VARIANT,
		VariantType: registry.TagSelector_VARIANT_TYPE_DEV,
	}

	for _, c := range []struct {
		name     string
		state    imageOverlayBindingResourceModel
		plan     imageOverlayBindingResourceModel
		onUpdate []test.On[*registry.UpdateOverlayBindingRequest, *registry.OverlayBinding]
		want     imageOverlayBindingResourceModel
		wantErr  bool
	}{{
		name:  "tag list change sends the new selector",
		state: model("EXACT", []string{"latest"}, ""),
		plan:  model("EXACT", []string{"latest", "1.2"}, ""),
		onUpdate: []test.On[*registry.UpdateOverlayBindingRequest, *registry.OverlayBinding]{{
			Given: &registry.UpdateOverlayBindingRequest{
				OverlayBinding: &registry.OverlayBinding{Uid: bindingID, TagSelector: exact("latest", "1.2")},
				UpdateMask:     &fieldmaskpb.FieldMask{Paths: []string{"tag_selector"}},
			},
			Result: &registry.OverlayBinding{Uid: bindingID, TagSelector: exact("latest", "1.2")},
		}},
		want: model("EXACT", []string{"latest", "1.2"}, ""),
	}, {
		name:  "kind change sends the new selector",
		state: model("EXACT", []string{"latest"}, ""),
		plan:  model("VARIANT", nil, "DEV"),
		onUpdate: []test.On[*registry.UpdateOverlayBindingRequest, *registry.OverlayBinding]{{
			Given: &registry.UpdateOverlayBindingRequest{
				OverlayBinding: &registry.OverlayBinding{Uid: bindingID, TagSelector: variantDev},
				UpdateMask:     &fieldmaskpb.FieldMask{Paths: []string{"tag_selector"}},
			},
			Result: &registry.OverlayBinding{Uid: bindingID, TagSelector: variantDev},
		}},
		want: model("VARIANT", nil, "DEV"),
	}, {
		// No onUpdate: the mock fails the test if UpdateOverlayBinding is called.
		name:  "equal selector sends nothing",
		state: model("ALL", nil, ""),
		plan:  model("ALL", nil, ""),
		want:  model("ALL", nil, ""),
	}, {
		name:  "API error keeps prior state",
		state: model("EXACT", []string{"latest"}, ""),
		plan:  model("ALL", nil, ""),
		onUpdate: []test.On[*registry.UpdateOverlayBindingRequest, *registry.OverlayBinding]{{
			Given: &registry.UpdateOverlayBindingRequest{
				OverlayBinding: &registry.OverlayBinding{Uid: bindingID, TagSelector: &registry.TagSelector{Kind: registry.TagSelector_KIND_ALL}},
				UpdateMask:     &fieldmaskpb.FieldMask{Paths: []string{"tag_selector"}},
			},
			Error: status.Error(codes.FailedPrecondition, "binding conflict"),
		}},
		want:    model("EXACT", []string{"latest"}, ""),
		wantErr: true,
	}, {
		// A successful call that returns a different selector did not
		// apply the change: record what the API returned and fail.
		name:  "unapplied selector records the returned one and fails",
		state: model("EXACT", []string{"latest"}, ""),
		plan:  model("EXACT", []string{"latest", "1.2"}, ""),
		onUpdate: []test.On[*registry.UpdateOverlayBindingRequest, *registry.OverlayBinding]{{
			Given: &registry.UpdateOverlayBindingRequest{
				OverlayBinding: &registry.OverlayBinding{Uid: bindingID, TagSelector: exact("latest", "1.2")},
				UpdateMask:     &fieldmaskpb.FieldMask{Paths: []string{"tag_selector"}},
			},
			Result: &registry.OverlayBinding{Uid: bindingID, TagSelector: exact("latest")},
		}},
		want:    model("EXACT", []string{"latest"}, ""),
		wantErr: true,
	}} {
		t.Run(c.name, func(t *testing.T) {
			ctx := slogtest.Context(t)
			r := &imageOverlayBindingResource{managedResource{prov: &providerData{
				clientV2: &overlayUpdateClients{registry: &bindingsOnlyRegistry{
					bindings: mockOverlayBindingsUpdateClient{
						MockOverlayBindingsServiceClient: registrytest.MockOverlayBindingsServiceClient{T: t},
						OnUpdateOverlayBinding:           c.onUpdate,
					},
				}},
			}}}

			got, diags := r.update(ctx, c.plan, c.state)
			if gotErr := diags.HasError(); gotErr != c.wantErr {
				t.Fatalf("update: got error = %t, want %t: %v", gotErr, c.wantErr, diags)
			}
			if diff := cmp.Diff(c.want, got); diff != "" {
				t.Errorf("update recorded state (-want +got):\n%s", diff)
			}
		})
	}
}
