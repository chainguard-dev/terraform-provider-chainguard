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

// overlayUpdateClients serves the registry clients that
// mockV2PlatformClients leaves nil.
type overlayUpdateClients struct {
	mockV2PlatformClients
	registry registry.Clients
}

func (m *overlayUpdateClients) Registry() registry.Clients { return m.registry }

// mockOverlaysUpdateClient adds UpdateOverlay, which the SDK's
// MockOverlaysServiceClient does not implement, matched the same way the
// SDK mock matches its other methods.
type mockOverlaysUpdateClient struct {
	registrytest.MockOverlaysServiceClient
	OnUpdateOverlay []test.On[*registry.UpdateOverlayRequest, *registry.Overlay]
}

func (m mockOverlaysUpdateClient) UpdateOverlay(_ context.Context, given *registry.UpdateOverlayRequest, _ ...grpc.CallOption) (*registry.Overlay, error) {
	return test.Match(m.T, m.OnUpdateOverlay, given, "update-overlay", protocmp.Transform())
}

// overlaysOnlyRegistry routes OverlaysService to the update-capable mock.
type overlaysOnlyRegistry struct {
	registrytest.MockClients
	overlays mockOverlaysUpdateClient
}

func (m *overlaysOnlyRegistry) OverlaysService() registry.OverlaysServiceClient { return m.overlays }

func TestImageOverlayResource_update(t *testing.T) {
	const (
		parentID  = "0123456789abcdef0123456789abcdef01234567"
		overlayID = parentID + "/0123456789abcdef"
	)
	packages := func(pkgs ...string) types.List {
		elems := make([]attr.Value, 0, len(pkgs))
		for _, p := range pkgs {
			elems = append(elems, types.StringValue(p))
		}
		return types.ListValueMust(types.StringType, elems)
	}
	contents := func(pkgs ...string) *registry.CustomOverlay {
		return &registry.CustomOverlay{Contents: &registry.CustomOverlay_ImageContents{Packages: pkgs}}
	}
	packagesModel := func(name string, pkgs ...string) imageOverlayResourceModel {
		return imageOverlayResourceModel{
			ID:       types.StringValue(overlayID),
			ParentID: types.StringValue(parentID),
			Name:     types.StringValue(name),
			Packages: packages(pkgs...),
			Config:   types.StringNull(),
		}
	}
	configModel := func(name, config string) imageOverlayResourceModel {
		return imageOverlayResourceModel{
			ID:       types.StringValue(overlayID),
			ParentID: types.StringValue(parentID),
			Name:     types.StringValue(name),
			Packages: types.ListNull(types.StringType),
			Config:   types.StringValue(config),
		}
	}

	for _, c := range []struct {
		name     string
		state    imageOverlayResourceModel
		plan     imageOverlayResourceModel
		onUpdate []test.On[*registry.UpdateOverlayRequest, *registry.Overlay]
		want     imageOverlayResourceModel
		wantErr  bool
	}{{
		name:  "packages change masks config only",
		state: packagesModel("base", "curl"),
		plan:  packagesModel("base", "curl", "jq"),
		onUpdate: []test.On[*registry.UpdateOverlayRequest, *registry.Overlay]{{
			Given: &registry.UpdateOverlayRequest{
				Overlay:    &registry.Overlay{Uid: overlayID, Name: "base", Config: contents("curl", "jq")},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"config"}},
			},
			Result: &registry.Overlay{Uid: overlayID, Name: "base", Config: contents("curl", "jq")},
		}},
		want: packagesModel("base", "curl", "jq"),
	}, {
		name:  "rename masks name only",
		state: packagesModel("base", "curl"),
		plan:  packagesModel("renamed", "curl"),
		onUpdate: []test.On[*registry.UpdateOverlayRequest, *registry.Overlay]{{
			Given: &registry.UpdateOverlayRequest{
				Overlay:    &registry.Overlay{Uid: overlayID, Name: "renamed", Config: contents("curl")},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"name"}},
			},
			Result: &registry.Overlay{Uid: overlayID, Name: "renamed", Config: contents("curl")},
		}},
		want: packagesModel("renamed", "curl"),
	}, {
		name:  "config change with rename masks both",
		state: configModel("base", `{"environment":{"TZ":"UTC"}}`),
		plan:  configModel("renamed", `{"environment":{"TZ":"Europe/Paris"}}`),
		onUpdate: []test.On[*registry.UpdateOverlayRequest, *registry.Overlay]{{
			Given: &registry.UpdateOverlayRequest{
				Overlay: &registry.Overlay{
					Uid:    overlayID,
					Name:   "renamed",
					Config: &registry.CustomOverlay{Environment: map[string]string{"TZ": "Europe/Paris"}},
				},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"name", "config"}},
			},
			Result: &registry.Overlay{
				Uid:    overlayID,
				Name:   "renamed",
				Config: &registry.CustomOverlay{Environment: map[string]string{"TZ": "Europe/Paris"}},
			},
		}},
		want: configModel("renamed", `{"environment":{"TZ":"Europe/Paris"}}`),
	}, {
		// In packages mode state holds only the package list, so the
		// live config may have more; switching to config always sends it.
		name:  "packages to equivalent config still sends the config",
		state: packagesModel("base", "curl"),
		plan:  configModel("base", `{"contents": {"packages": ["curl"]}}`),
		onUpdate: []test.On[*registry.UpdateOverlayRequest, *registry.Overlay]{{
			Given: &registry.UpdateOverlayRequest{
				Overlay:    &registry.Overlay{Uid: overlayID, Name: "base", Config: contents("curl")},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"config"}},
			},
			Result: &registry.Overlay{Uid: overlayID, Name: "base", Config: contents("curl")},
		}},
		want: configModel("base", `{"contents": {"packages": ["curl"]}}`),
	}, {
		// No onUpdate: the mock fails the test if UpdateOverlay is called.
		name:  "config to equivalent packages sends nothing",
		state: configModel("base", `{"contents": {"packages": ["curl"]}}`),
		plan:  packagesModel("base", "curl"),
		want:  packagesModel("base", "curl"),
	}, {
		// No onUpdate: the mock fails the test if UpdateOverlay is called.
		name:  "reformatted config sends nothing",
		state: configModel("base", `{"environment":{"TZ":"UTC","LANG":"C"}}`),
		plan:  configModel("base", "{\n  \"environment\": {\"LANG\": \"C\", \"TZ\": \"UTC\"}\n}"),
		want:  configModel("base", "{\n  \"environment\": {\"LANG\": \"C\", \"TZ\": \"UTC\"}\n}"),
	}, {
		// No onUpdate: an invalid config never reaches the API.
		name:    "invalid plan config keeps prior state",
		state:   configModel("base", `{"environment":{"TZ":"UTC"}}`),
		plan:    configModel("base", `{"environment":`),
		want:    configModel("base", `{"environment":{"TZ":"UTC"}}`),
		wantErr: true,
	}, {
		// Only the masked name is checked: the stored config having
		// fields packages can't express is not a failed rename.
		name:  "rename of packages overlay with richer live config succeeds",
		state: packagesModel("base", "curl"),
		plan:  packagesModel("renamed", "curl"),
		onUpdate: []test.On[*registry.UpdateOverlayRequest, *registry.Overlay]{{
			Given: &registry.UpdateOverlayRequest{
				Overlay:    &registry.Overlay{Uid: overlayID, Name: "renamed", Config: contents("curl")},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"name"}},
			},
			Result: &registry.Overlay{Uid: overlayID, Name: "renamed", Config: &registry.CustomOverlay{
				Contents:    &registry.CustomOverlay_ImageContents{Packages: []string{"curl"}},
				Environment: map[string]string{"TZ": "UTC"},
			}},
		}},
		want: packagesModel("renamed", "curl"),
	}, {
		// packages mode compares only the package list in the response.
		name:  "packages change with extra fields in the response succeeds",
		state: packagesModel("base", "curl"),
		plan:  packagesModel("base", "curl", "jq"),
		onUpdate: []test.On[*registry.UpdateOverlayRequest, *registry.Overlay]{{
			Given: &registry.UpdateOverlayRequest{
				Overlay:    &registry.Overlay{Uid: overlayID, Name: "base", Config: contents("curl", "jq")},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"config"}},
			},
			Result: &registry.Overlay{Uid: overlayID, Name: "base", Config: &registry.CustomOverlay{
				Contents:    &registry.CustomOverlay_ImageContents{Packages: []string{"curl", "jq"}},
				Annotations: map[string]string{"owner": "team"},
			}},
		}},
		want: packagesModel("base", "curl", "jq"),
	}, {
		name:  "API error keeps prior state",
		state: packagesModel("base", "curl"),
		plan:  packagesModel("base", "curl", "jq"),
		onUpdate: []test.On[*registry.UpdateOverlayRequest, *registry.Overlay]{{
			Given: &registry.UpdateOverlayRequest{
				Overlay:    &registry.Overlay{Uid: overlayID, Name: "base", Config: contents("curl", "jq")},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"config"}},
			},
			Error: status.Error(codes.FailedPrecondition, "OVERLAY_BINDING_CONFLICT"),
		}},
		want:    packagesModel("base", "curl"),
		wantErr: true,
	}, {
		// An approval-gated org returns the overlay with its live
		// content unchanged: the apply must fail and keep the live
		// content, not record the proposal as applied.
		name:  "proposal records live overlay and fails",
		state: packagesModel("base", "curl"),
		plan:  packagesModel("base", "curl", "jq"),
		onUpdate: []test.On[*registry.UpdateOverlayRequest, *registry.Overlay]{{
			Given: &registry.UpdateOverlayRequest{
				Overlay:    &registry.Overlay{Uid: overlayID, Name: "base", Config: contents("curl", "jq")},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"config"}},
			},
			Result: &registry.Overlay{Uid: overlayID, Name: "base", Config: contents("curl")},
		}},
		want:    packagesModel("base", "curl"),
		wantErr: true,
	}, {
		name:  "proposed rename records live name and fails",
		state: configModel("base", `{"environment":{"TZ":"UTC"}}`),
		plan:  configModel("renamed", `{"environment":{"TZ":"UTC"}}`),
		onUpdate: []test.On[*registry.UpdateOverlayRequest, *registry.Overlay]{{
			Given: &registry.UpdateOverlayRequest{
				Overlay: &registry.Overlay{
					Uid:    overlayID,
					Name:   "renamed",
					Config: &registry.CustomOverlay{Environment: map[string]string{"TZ": "UTC"}},
				},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"name"}},
			},
			Result: &registry.Overlay{
				Uid:    overlayID,
				Name:   "base",
				Config: &registry.CustomOverlay{Environment: map[string]string{"TZ": "UTC"}},
			},
		}},
		want:    configModel("base", `{"environment":{"TZ":"UTC"}}`),
		wantErr: true,
	}} {
		t.Run(c.name, func(t *testing.T) {
			ctx := slogtest.Context(t)
			r := &imageOverlayResource{managedResource{prov: &providerData{
				clientV2: &overlayUpdateClients{registry: &overlaysOnlyRegistry{
					overlays: mockOverlaysUpdateClient{
						MockOverlaysServiceClient: registrytest.MockOverlaysServiceClient{T: t},
						OnUpdateOverlay:           c.onUpdate,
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
