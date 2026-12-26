/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	policies "chainguard.dev/sdk/proto/platform/policies/v1"
	"chainguard.dev/sdk/uidp"
	"github.com/chainguard-dev/terraform-provider-chainguard/internal/validators"
)

// Ensure the implementation satisfies the expected interfaces.
var (
	_ resource.Resource                = &policyResource{}
	_ resource.ResourceWithConfigure   = &policyResource{}
	_ resource.ResourceWithImportState = &policyResource{}
)

// NewPolicyResource is a helper function to simplify the provider implementation.
func NewPolicyResource() resource.Resource {
	return &policyResource{}
}

// policyResource is the resource implementation.
type policyResource struct {
	managedResource
}

type policyResourceModel struct {
	ID                    types.String `tfsdk:"id"`
	ParentID              types.String `tfsdk:"parent_id"`
	Name                  types.String `tfsdk:"name"`
	Description           types.String `tfsdk:"description"`
	SupportedResourceType types.String `tfsdk:"supported_resource_type"`
	Expression            types.String `tfsdk:"expression"`
	ParameterSchemas      types.List   `tfsdk:"parameter_schemas"`
	PolicyType            types.String `tfsdk:"policy_type"`
}

type parameterSchemaModel struct {
	Name          types.String `tfsdk:"name"`
	Type          types.String `tfsdk:"type"`
	Description   types.String `tfsdk:"description"`
	Default       types.String `tfsdk:"default"`
	Minimum       types.Int64  `tfsdk:"minimum"`
	Maximum       types.Int64  `tfsdk:"maximum"`
	AllowedValues types.String `tfsdk:"allowed_values"`
	Required      types.Bool   `tfsdk:"required"`
	Deprecated    types.Bool   `tfsdk:"deprecated"`
	Format        types.String `tfsdk:"format"`
}

var parameterSchemaAttrTypes = map[string]attr.Type{
	"name":           types.StringType,
	"type":           types.StringType,
	"description":    types.StringType,
	"default":        types.StringType,
	"minimum":        types.Int64Type,
	"maximum":        types.Int64Type,
	"allowed_values": types.StringType,
	"required":       types.BoolType,
	"deprecated":     types.BoolType,
	"format":         types.StringType,
}

// policyResourceTypes are the resource types a policy may support when this
// was written. They document the attribute; the API is the authority.
var policyResourceTypes = []string{
	"registry.chainguard.dev/Repo@v1",
	"libraries.chainguard.dev/JavaPackage@v1",
	"libraries.chainguard.dev/NPMPackage@v1",
	"libraries.chainguard.dev/PythonPackage@v1",
	"libraries.chainguard.dev/GoPackage@v1",
	"libraries.chainguard.dev/DotNetPackage@v1",
	"libraries.chainguard.dev/RubyPackage@v1",
	"libraries.chainguard.dev/RustPackage@v1",
}

func (r *policyResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.configure(ctx, req, resp)
}

// Metadata returns the resource type name.
func (r *policyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_policy"
}

// Schema defines the schema for the resource.
func (r *policyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A custom policy: a Rego rule that allows or denies an image or a library package. " +
			"A policy does nothing until a `chainguard_policy_binding` applies it.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description:   "The UIDP of this policy.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"parent_id": schema.StringAttribute{
				Description:   "The id of the group the policy is created under.",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{validators.UIDP(false /* allowRootSentinel */)},
			},
			"name": schema.StringAttribute{
				Description: "The name of the policy: up to 255 lowercase letters, digits, spaces, `.`, `_` and `-`. " +
					"Names Chainguard reserves (`blocklist`, `cooldown`, `licenses`, `malware`, `no-eol`, `support-window`, and names starting `cg-`) are refused.",
				Required:   true,
				Validators: []validator.String{stringvalidator.LengthBetween(1, 255)},
			},
			"description": schema.StringAttribute{
				Description: "A description of the policy.",
				Optional:    true,
				Computed:    true,
				Default:     stringdefault.StaticString(""),
			},
			"supported_resource_type": schema.StringAttribute{
				Description:   "The versioned resource type the policy evaluates, such as `" + strings.Join(policyResourceTypes, "`, `") + "`.",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{versionedResourceType()},
			},
			"expression": schema.StringAttribute{
				Description: "The Rego policy expression.",
				Required:    true,
				Validators:  []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"policy_type": schema.StringAttribute{
				Description:   "Always `CUSTOM` for a policy managed here.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"parameter_schemas": schema.ListNestedAttribute{
				Description: "The parameters a binding of this policy can set.",
				Optional:    true,
				Validators:  []validator.List{listvalidator.SizeAtLeast(1)},
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"name": schema.StringAttribute{
							Description: "The parameter's name, unique within the policy.",
							Required:    true,
							Validators:  []validator.String{stringvalidator.LengthAtLeast(1)},
						},
						"type": schema.StringAttribute{
							Description: "The parameter's type: `STRING`, `INTEGER`, `STRING_LIST` or `BOOLEAN`.",
							Required:    true,
							Validators:  []validator.String{stringvalidator.OneOf("STRING", "INTEGER", "STRING_LIST", "BOOLEAN")},
						},
						"description": schema.StringAttribute{
							Description: "What the parameter controls.",
							Optional:    true,
							Computed:    true,
							Default:     stringdefault.StaticString(""),
						},
						"default": schema.StringAttribute{
							Description: "The value used when a binding leaves the parameter out, JSON-encoded, e.g. `jsonencode(7)`.",
							Optional:    true,
							Validators:  []validator.String{validJSON()},
						},
						"minimum": schema.Int64Attribute{
							Description: "The inclusive lower bound of an `INTEGER` parameter.",
							Optional:    true,
						},
						"maximum": schema.Int64Attribute{
							Description: "The inclusive upper bound of an `INTEGER` parameter.",
							Optional:    true,
						},
						"allowed_values": schema.StringAttribute{
							Description: "The values a `STRING` or `INTEGER` parameter may take, as a JSON-encoded list, e.g. `jsonencode([\"a\", \"b\"])`.",
							Optional:    true,
							Validators:  []validator.String{validJSON()},
						},
						"required": schema.BoolAttribute{
							Description: "Whether a binding must set the parameter.",
							Optional:    true,
							Computed:    true,
							Default:     booldefault.StaticBool(false),
						},
						"deprecated": schema.BoolAttribute{
							Description: "Whether the parameter is deprecated.",
							Optional:    true,
							Computed:    true,
							Default:     booldefault.StaticBool(false),
						},
						"format": schema.StringAttribute{
							Description: "What a string parameter's values mean. `PURL` parses and canonicalizes them as package URLs.",
							Optional:    true,
							Validators:  []validator.String{stringvalidator.OneOf("PURL")},
						},
					},
				},
			},
		},
	}
}

// ImportState imports resources by ID into the current Terraform state.
func (r *policyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// toPolicy builds the API policy from the plan.
func (m *policyResourceModel) toPolicy(ctx context.Context) (*policies.Policy, diag.Diagnostics) {
	var diags diag.Diagnostics
	p := &policies.Policy{
		Id:                    m.ID.ValueString(),
		Name:                  m.Name.ValueString(),
		Description:           m.Description.ValueString(),
		SupportedResourceType: m.SupportedResourceType.ValueString(),
		Expression:            m.Expression.ValueString(),
	}
	if m.ParameterSchemas.IsNull() || m.ParameterSchemas.IsUnknown() {
		return p, diags
	}
	var schemas []parameterSchemaModel
	diags.Append(m.ParameterSchemas.ElementsAs(ctx, &schemas, false)...)
	for i, s := range schemas {
		ps, err := s.toProto()
		if err != nil {
			diags.AddAttributeError(path.Root("parameter_schemas").AtListIndex(i), "invalid parameter schema", err.Error())
			continue
		}
		p.ParameterSchemas = append(p.ParameterSchemas, ps)
	}
	return p, diags
}

func (s *parameterSchemaModel) toProto() (*policies.ParameterSchema, error) {
	ps := &policies.ParameterSchema{
		Name:        s.Name.ValueString(),
		Type:        policies.ParameterType(policies.ParameterType_value["PARAMETER_TYPE_"+s.Type.ValueString()]),
		Description: s.Description.ValueString(),
		Required:    s.Required.ValueBool(),
		Deprecated:  s.Deprecated.ValueBool(),
	}
	if v := s.Format.ValueString(); v != "" {
		ps.Format = policies.ParameterFormat(policies.ParameterFormat_value["PARAMETER_FORMAT_"+v])
	}
	if !s.Default.IsNull() {
		v, err := jsonToValue(s.Default.ValueString())
		if err != nil {
			return nil, fmt.Errorf("default: %w", err)
		}
		ps.Default = v
	}
	if !s.Minimum.IsNull() {
		ps.Minimum = structpb.NewNumberValue(float64(s.Minimum.ValueInt64()))
	}
	if !s.Maximum.IsNull() {
		ps.Maximum = structpb.NewNumberValue(float64(s.Maximum.ValueInt64()))
	}
	if !s.AllowedValues.IsNull() {
		v, err := jsonToValue(s.AllowedValues.ValueString())
		if err != nil {
			return nil, fmt.Errorf("allowed_values: %w", err)
		}
		l := v.GetListValue()
		if l == nil {
			return nil, fmt.Errorf("allowed_values must be a JSON list")
		}
		ps.AllowedValues = l.GetValues()
	}
	return ps, nil
}

// fromPolicy sets the model from the API policy.
func (m *policyResourceModel) fromPolicy(ctx context.Context, p *policies.Policy) diag.Diagnostics {
	var diags diag.Diagnostics
	m.ID = types.StringValue(p.GetId())
	m.ParentID = types.StringValue(uidp.Parent(p.GetId()))
	m.Name = types.StringValue(p.GetName())
	m.Description = types.StringValue(p.GetDescription())
	m.SupportedResourceType = types.StringValue(p.GetSupportedResourceType())
	m.Expression = types.StringValue(p.GetExpression())
	m.PolicyType = types.StringValue(policyTypeToString(p.GetPolicyType()))

	if len(p.GetParameterSchemas()) == 0 {
		m.ParameterSchemas = types.ListNull(types.ObjectType{AttrTypes: parameterSchemaAttrTypes})
		return diags
	}

	// Keep JSON as written where it hasn't changed.
	var current []parameterSchemaModel
	if !m.ParameterSchemas.IsNull() && !m.ParameterSchemas.IsUnknown() {
		diags.Append(m.ParameterSchemas.ElementsAs(ctx, &current, false)...)
	}
	schemas := make([]parameterSchemaModel, 0, len(p.GetParameterSchemas()))
	for i, ps := range p.GetParameterSchemas() {
		var cur parameterSchemaModel
		if i < len(current) {
			cur = current[i]
		}
		s, err := parameterSchemaFromProto(ps, cur)
		if err != nil {
			diags.AddError("failed to encode parameter schema", err.Error())
			return diags
		}
		schemas = append(schemas, s)
	}
	l, d := types.ListValueFrom(ctx, types.ObjectType{AttrTypes: parameterSchemaAttrTypes}, schemas)
	diags.Append(d...)
	m.ParameterSchemas = l
	return diags
}

func parameterSchemaFromProto(ps *policies.ParameterSchema, cur parameterSchemaModel) (parameterSchemaModel, error) {
	s := parameterSchemaModel{
		Name:          types.StringValue(ps.GetName()),
		Type:          types.StringValue(strings.TrimPrefix(ps.GetType().String(), "PARAMETER_TYPE_")),
		Description:   types.StringValue(ps.GetDescription()),
		Required:      types.BoolValue(ps.GetRequired()),
		Deprecated:    types.BoolValue(ps.GetDeprecated()),
		Default:       types.StringNull(),
		Minimum:       types.Int64Null(),
		Maximum:       types.Int64Null(),
		AllowedValues: types.StringNull(),
		Format:        types.StringNull(),
	}
	if f := ps.GetFormat(); f != policies.ParameterFormat_PARAMETER_FORMAT_UNSPECIFIED {
		s.Format = types.StringValue(strings.TrimPrefix(f.String(), "PARAMETER_FORMAT_"))
	}
	if ps.GetDefault() != nil {
		js, err := valueToJSON(ps.GetDefault())
		if err != nil {
			return s, err
		}
		s.Default = jsonState(cur.Default, js)
	}
	if ps.GetMinimum() != nil {
		s.Minimum = types.Int64Value(int64(ps.GetMinimum().GetNumberValue()))
	}
	if ps.GetMaximum() != nil {
		s.Maximum = types.Int64Value(int64(ps.GetMaximum().GetNumberValue()))
	}
	if len(ps.GetAllowedValues()) > 0 {
		js, err := valueToJSON(structpb.NewListValue(&structpb.ListValue{Values: ps.GetAllowedValues()}))
		if err != nil {
			return s, err
		}
		s.AllowedValues = jsonState(cur.AllowedValues, js)
	}
	return s, nil
}

// Create creates the resource and sets the initial Terraform state.
func (r *policyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan policyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Info(ctx, fmt.Sprintf("create policy request: parent_id=%s, name=%s", plan.ParentID, plan.Name))

	p, diags := plan.toPolicy(ctx)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	created, err := retryOnPermissionDenied(ctx, func() (*policies.Policy, error) {
		return r.prov.client.Policies().Policies().CreatePolicy(ctx, &policies.CreatePolicyRequest{
			ParentId: plan.ParentID.ValueString(),
			Policy:   p,
		})
	})
	if err != nil {
		resp.Diagnostics.Append(errorToDiagnostic(err, "failed to create policy"))
		return
	}

	resp.Diagnostics.Append(plan.fromPolicy(ctx, created)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Read refreshes the Terraform state with the latest data.
func (r *policyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state policyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Info(ctx, fmt.Sprintf("read policy request: id=%s", state.ID))

	p, err := getPolicy(ctx, r.prov.client.Policies(), state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.Append(errorToDiagnostic(err, "failed to list policies"))
		return
	}
	if p == nil {
		// The policy was deleted outside of Terraform.
		resp.State.RemoveResource(ctx)
		return
	}

	resp.Diagnostics.Append(state.fromPolicy(ctx, p)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update updates the resource and sets the updated Terraform state on success.
func (r *policyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state policyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.ID = state.ID
	tflog.Info(ctx, fmt.Sprintf("update policy request: id=%s", plan.ID))

	// UpdatePolicy replaces the policy: an empty description or
	// parameter_schemas clears it, so the whole plan is sent.
	p, diags := plan.toPolicy(ctx)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	updated, err := r.prov.client.Policies().Policies().UpdatePolicy(ctx, p)
	if err != nil {
		resp.Diagnostics.Append(errorToDiagnostic(err, fmt.Sprintf("failed to update policy %q", plan.ID.ValueString())))
		return
	}

	resp.Diagnostics.Append(plan.fromPolicy(ctx, updated)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete deletes the resource and removes the Terraform state on success.
func (r *policyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state policyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Info(ctx, fmt.Sprintf("delete policy request: id=%s", state.ID))

	id := state.ID.ValueString()
	if _, err := r.prov.client.Policies().Policies().DeletePolicy(ctx, &policies.DeletePolicyRequest{Id: id}); err != nil {
		if status.Code(err) == codes.NotFound {
			return
		}
		resp.Diagnostics.Append(errorToDiagnostic(err, fmt.Sprintf("failed to delete policy %q", id)))
	}
}
