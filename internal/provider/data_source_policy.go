/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	common "chainguard.dev/sdk/proto/platform/common/v1"
	policies "chainguard.dev/sdk/proto/platform/policies/v1"
	"github.com/chainguard-dev/terraform-provider-chainguard/internal/validators"
)

// Ensure the implementation satisfies the expected interfaces.
var (
	_ datasource.DataSource              = &policyDataSource{}
	_ datasource.DataSourceWithConfigure = &policyDataSource{}
)

// NewPolicyDataSource is a helper function to simplify the provider implementation.
func NewPolicyDataSource() datasource.DataSource {
	return &policyDataSource{}
}

// policyDataSource is the data source implementation.
type policyDataSource struct {
	dataSource
}

type policyDataSourceModel struct {
	ID                    types.String `tfsdk:"id"`
	Name                  types.String `tfsdk:"name"`
	SupportedResourceType types.String `tfsdk:"supported_resource_type"`
	ParentID              types.String `tfsdk:"parent_id"`
	PolicyType            types.String `tfsdk:"policy_type"`
	Description           types.String `tfsdk:"description"`
	Expression            types.String `tfsdk:"expression"`
	ParameterSchemas      types.List   `tfsdk:"parameter_schemas"`
}

func (d policyDataSourceModel) InputParams() string {
	return fmt.Sprintf("[name=%s, supported_resource_type=%s, parent_id=%s, policy_type=%s]",
		d.Name, d.SupportedResourceType, d.ParentID, d.PolicyType)
}

// Metadata returns the data source type name.
func (d *policyDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_policy"
}

func (d *policyDataSource) Configure(ctx context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.configure(ctx, req, resp)
}

// Schema defines the schema for the data source.
func (d *policyDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Lookup a policy by name, such as one of Chainguard's system policies " +
			"(such as `cooldown`, `malware` and `blocklist`), to bind it with `chainguard_policy_binding`. " +
			"Exactly one policy must match.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description: "The UIDP of the policy.",
				Computed:    true,
			},
			"name": schema.StringAttribute{
				Description: "The exact name of the policy.",
				Required:    true,
				Validators:  []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"supported_resource_type": schema.StringAttribute{
				Description: "The versioned resource type of the policy, such as `libraries.chainguard.dev/NPMPackage@v1`. " +
					"A system policy has one per resource type, so set this to pick one.",
				Optional:   true,
				Computed:   true,
				Validators: []validator.String{versionedResourceType()},
			},
			"parent_id": schema.StringAttribute{
				Description: "Only match a policy directly under this group.",
				Optional:    true,
				Validators:  []validator.String{validators.UIDP(false /* allowRootSentinel */)},
			},
			"policy_type": schema.StringAttribute{
				Description: "Only match a policy of this type: `SYSTEM` for Chainguard's, `CUSTOM` for your organization's.",
				Optional:    true,
				Computed:    true,
				Validators:  []validator.String{stringvalidator.OneOf("SYSTEM", "CUSTOM")},
			},
			"description": schema.StringAttribute{
				Description: "The description of the policy.",
				Computed:    true,
			},
			"expression": schema.StringAttribute{
				Description: "The policy expression.",
				Computed:    true,
			},
			"parameter_schemas": schema.ListNestedAttribute{
				Description: "The parameters a binding of the policy can set, in a binding's `parameters`.",
				Computed:    true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"name":           schema.StringAttribute{Computed: true, Description: "The parameter's name."},
						"type":           schema.StringAttribute{Computed: true, Description: "The parameter's type: `STRING`, `INTEGER`, `STRING_LIST` or `BOOLEAN`."},
						"description":    schema.StringAttribute{Computed: true, Description: "What the parameter controls."},
						"default":        schema.StringAttribute{Computed: true, Description: "The value used when a binding leaves the parameter out, JSON-encoded."},
						"minimum":        schema.Int64Attribute{Computed: true, Description: "The inclusive lower bound of an `INTEGER` parameter."},
						"maximum":        schema.Int64Attribute{Computed: true, Description: "The inclusive upper bound of an `INTEGER` parameter."},
						"allowed_values": schema.StringAttribute{Computed: true, Description: "The values the parameter may take, as a JSON-encoded list."},
						"required":       schema.BoolAttribute{Computed: true, Description: "Whether a binding must set the parameter."},
						"deprecated":     schema.BoolAttribute{Computed: true, Description: "Whether the parameter is deprecated."},
						"format":         schema.StringAttribute{Computed: true, Description: "What a string parameter's values mean, such as `PURL`."},
					},
				},
			},
		},
	}
}

// policyFilter builds the list request from the data source's inputs.
func (d policyDataSourceModel) policyFilter() *policies.PolicyFilter {
	f := &policies.PolicyFilter{
		Name:                  d.Name.ValueString(),
		SupportedResourceType: d.SupportedResourceType.ValueString(),
	}
	if v := d.ParentID.ValueString(); v != "" {
		f.Uidp = &common.UIDPFilter{ChildrenOf: v}
	}
	if v := d.PolicyType.ValueString(); v != "" {
		f.PolicyType = policies.PolicyType(policies.PolicyType_value["POLICY_TYPE_"+v])
	}
	return f
}

// Read refreshes the Terraform state with the latest data.
func (d *policyDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data policyDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Info(ctx, "read policy data-source request", map[string]any{"input-params": data.InputParams()})

	items, err := listPolicies(ctx, d.prov.client.Policies(), data.policyFilter())
	if err != nil {
		resp.Diagnostics.Append(errorToDiagnostic(err, "failed to list policies"))
		return
	}
	switch len(items) {
	case 0:
		resp.Diagnostics.Append(dataNotFound("policy", "" /* extra */, data))
		return
	case 1:
	default:
		resp.Diagnostics.Append(dataTooManyFound("policy", "set supported_resource_type or parent_id to narrow the match", data))
		return
	}

	p := items[0]
	data.ID = types.StringValue(p.GetId())
	data.Name = types.StringValue(p.GetName())
	data.SupportedResourceType = types.StringValue(p.GetSupportedResourceType())
	data.PolicyType = types.StringValue(policyTypeToString(p.GetPolicyType()))
	data.Description = types.StringValue(p.GetDescription())
	data.Expression = types.StringValue(p.GetExpression())

	schemas := make([]parameterSchemaModel, 0, len(p.GetParameterSchemas()))
	for _, ps := range p.GetParameterSchemas() {
		s, err := parameterSchemaFromProto(ps, parameterSchemaModel{})
		if err != nil {
			resp.Diagnostics.AddError("failed to encode parameter schema", err.Error())
			return
		}
		schemas = append(schemas, s)
	}
	l, diags := types.ListValueFrom(ctx, types.ObjectType{AttrTypes: parameterSchemaAttrTypes}, schemas)
	resp.Diagnostics.Append(diags...)
	data.ParameterSchemas = l

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}
