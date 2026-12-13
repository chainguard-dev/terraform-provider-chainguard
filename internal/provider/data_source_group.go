/*
Copyright 2023 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	iamv2 "chainguard.dev/sdk/proto/chainguard/platform/iam/v2beta1"
	common "chainguard.dev/sdk/proto/platform/common/v1"
	"chainguard.dev/sdk/uidp"
	"github.com/chainguard-dev/terraform-provider-chainguard/internal/validators"
)

// Ensure the implementation satisfies the expected interfaces.
var (
	_ datasource.DataSource              = &groupDataSource{}
	_ datasource.DataSourceWithConfigure = &groupDataSource{}
)

// NewGroupDataSource is a helper function to simplify the provider implementation.
func NewGroupDataSource() datasource.DataSource {
	return &groupDataSource{}
}

// groupDataSource is the data source implementation.
type groupDataSource struct {
	dataSource
}

type groupDataSourceModel struct {
	ID          types.String `tfsdk:"id"`
	Name        types.String `tfsdk:"name"`
	Description types.String `tfsdk:"description"`
	ParentID    types.String `tfsdk:"parent_id"`
}

func (d groupDataSourceModel) InputParams() string {
	return fmt.Sprintf("[id=%s, name=%s, parent_id=%s]", d.ID, d.Name, d.ParentID)
}

// Metadata returns the data source type name.
func (d *groupDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_group"
}

func (d *groupDataSource) Configure(ctx context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.configure(ctx, req, resp)
}

// Schema defines the schema for the data source.
func (d *groupDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Lookup a group with the given name.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description: "The exact UIDP of the group.",
				Optional:    true,
			},
			"name": schema.StringAttribute{
				Description: "The name of the group to lookup",
				Optional:    true,
				Validators:  []validator.String{validators.Name()},
			},
			"description": schema.StringAttribute{
				Description: "Description of the matched IAM group",
				Computed:    true,
			},
			"parent_id": schema.StringAttribute{
				Description: "The UIDP of the group in which to lookup the named group.",
				Optional:    true,
				Validators:  []validator.String{validators.UIDP(true /* allowRootSentinel */)},
			},
		},
	}
}

// Read refreshes the Terraform state with the latest data.
func (d *groupDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data groupDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Info(ctx, fmt.Sprintf("read group data-source request: name=%s, parent_id=%s", data.Name, data.ParentID))

	if data.ID.ValueString() != "" {
		g, err := withRetry(ctx, "get group", func(ctx context.Context) (*iamv2.Group, error) {
			return d.prov.clientV2.IAM().GroupsService().GetGroup(ctx, &iamv2.GetGroupRequest{
				Uid: data.ID.ValueString(),
			})
		})
		if err != nil {
			resp.Diagnostics.Append(errorToDiagnostic(err, "failed to get group"))
			return
		}
		data.ID = types.StringValue(g.GetUid())
		data.Name = types.StringValue(g.GetName())
		data.Description = types.StringValue(g.GetDescription())
		data.ParentID = types.StringValue(uidp.Parent(g.GetUid()))
		resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
		return
	}

	uf := &common.UIDPFilter{}
	if data.ParentID.ValueString() != "" && data.ParentID.ValueString() != "/" {
		uf.ChildrenOf = data.ParentID.ValueString()
	}
	groups, err := withRetry(ctx, "list groups", func(ctx context.Context) ([]*iamv2.Group, error) {
		return d.prov.clientV2.IAM().ListGroupsAll(ctx, &iamv2.ListGroupsRequest{
			Uidp: uf,
			Name: data.Name.ValueString(),
		})
	})
	if err != nil {
		resp.Diagnostics.Append(errorToDiagnostic(err, "failed to list groups"))
		return
	}

	// Remove non-organization groups if parent_id is root sentinel
	if data.ParentID.ValueString() == "/" {
		tflog.Info(ctx, "filtering by root")
		orgs := make([]*iamv2.Group, 0, len(groups))
		for _, g := range groups {
			if uidp.InRoot(g.GetUid()) {
				tflog.Info(ctx, fmt.Sprintf("found an organization: %s", g.GetUid()))
				orgs = append(orgs, g)
			}
		}
		groups = orgs
	}

	// When looking up by name, prefer verified groups. This avoids
	// "too many found" errors when multiple groups share a name but
	// only one is verified (verified names are globally unique).
	if data.Name.ValueString() != "" && len(groups) > 1 {
		verified := make([]*iamv2.Group, 0, len(groups))
		for _, g := range groups {
			if g.GetVerified() {
				verified = append(verified, g)
			}
		}
		if len(verified) > 0 {
			tflog.Info(ctx, fmt.Sprintf("narrowed %d groups to %d verified group(s)", len(groups), len(verified)))
			groups = verified
		}
	}

	switch c := len(groups); c {
	case 0:
		resp.Diagnostics.Append(dataNotFound("group", "" /* extra */, data))

	case 1:
		g := groups[0]
		data.ID = types.StringValue(g.GetUid())
		data.Name = types.StringValue(g.GetName())
		data.Description = types.StringValue(g.GetDescription())
		data.ParentID = types.StringValue(uidp.Parent(g.GetUid()))
		resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)

	default:
		tflog.Error(ctx, fmt.Sprintf("group list returned %d groups for %s", c, data.InputParams()))
		resp.Diagnostics.Append(dataTooManyFound("group", "Please provide more context to narrow query (e.g. parent_id).", data))
	}
}
