/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"context"
	"testing"

	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestImageOverlayBindingResource_ValidateConfigEmptyTags(t *testing.T) {
	ctx := context.Background()
	r := &imageOverlayBindingResource{}
	var schemaResp fwresource.SchemaResponse
	r.Schema(ctx, fwresource.SchemaRequest{}, &schemaResp)
	if schemaResp.Diagnostics.HasError() {
		t.Fatalf("Schema: %v", schemaResp.Diagnostics)
	}
	s := schemaResp.Schema
	objType, ok := s.Type().TerraformType(ctx).(tftypes.Object)
	if !ok {
		t.Fatalf("schema type: got %T, want tftypes.Object", s.Type().TerraformType(ctx))
	}
	selType, ok := objType.AttributeTypes["tag_selector"].(tftypes.Object)
	if !ok {
		t.Fatalf("tag_selector type: got %T, want tftypes.Object", objType.AttributeTypes["tag_selector"])
	}
	tagsType := selType.AttributeTypes["tags"]

	for _, c := range []struct {
		kind    string
		variant any
		wantErr bool
	}{
		{kind: "ALL", wantErr: true},
		{kind: "VARIANT", variant: "DEV", wantErr: true},
		{kind: "EXACT", wantErr: true},
	} {
		t.Run(c.kind, func(t *testing.T) {
			sel := tftypes.NewValue(selType, map[string]tftypes.Value{
				"kind":         tftypes.NewValue(tftypes.String, c.kind),
				"tags":         tftypes.NewValue(tagsType, []tftypes.Value{}),
				"variant_type": tftypes.NewValue(tftypes.String, c.variant),
			})
			raw := tftypes.NewValue(objType, map[string]tftypes.Value{
				"id":           tftypes.NewValue(tftypes.String, nil),
				"repo_id":      tftypes.NewValue(tftypes.String, "0123456789abcdef0123456789abcdef01234567/0123456789abcdef"),
				"overlay_id":   tftypes.NewValue(tftypes.String, "0123456789abcdef0123456789abcdef01234567/fedcba9876543210"),
				"tag_selector": sel,
			})
			var resp fwresource.ValidateConfigResponse
			r.ValidateConfig(ctx, fwresource.ValidateConfigRequest{Config: tfsdk.Config{Schema: s, Raw: raw}}, &resp)
			if got := resp.Diagnostics.HasError(); got != c.wantErr {
				t.Errorf("ValidateConfig with tags = [] and kind=%s: got error = %t, want %t: %v", c.kind, got, c.wantErr, resp.Diagnostics)
			}
		})
	}
}
