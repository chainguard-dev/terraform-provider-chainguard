/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"context"
	"fmt"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	policies "chainguard.dev/sdk/proto/platform/policies/v1"
	"chainguard.dev/sdk/uidp"
	"github.com/chainguard-dev/terraform-provider-chainguard/internal/validators"
)

// Ensure the implementation satisfies the expected interfaces.
var (
	_ resource.Resource                = &policyBindingResource{}
	_ resource.ResourceWithConfigure   = &policyBindingResource{}
	_ resource.ResourceWithImportState = &policyBindingResource{}
)

// NewPolicyBindingResource is a helper function to simplify the provider implementation.
func NewPolicyBindingResource() resource.Resource {
	return &policyBindingResource{}
}

// policyBindingResource is the resource implementation.
type policyBindingResource struct {
	managedResource
}

type policyBindingResourceModel struct {
	ID            types.String `tfsdk:"id"`
	ParentID      types.String `tfsdk:"parent_id"`
	Policy        types.String `tfsdk:"policy"`
	Mode          types.String `tfsdk:"mode"`
	ResourceTypes types.Set    `tfsdk:"resource_types"`
	Parameters    types.String `tfsdk:"parameters"`
}

func (r *policyBindingResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.configure(ctx, req, resp)
}

// Metadata returns the resource type name.
func (r *policyBindingResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_policy_binding"
}

// Schema defines the schema for the resource.
func (r *policyBindingResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Applies a policy to a group (an organization or a folder) and everything under it. " +
			"Bind Chainguard's system policies, such as `cooldown`, `malware` and `blocklist` for Chainguard Libraries, " +
			"or a custom `chainguard_policy`.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description:   "The UIDP of this binding.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"parent_id": schema.StringAttribute{
				Description:   "The id of the group to apply the policy to. The policy applies to all of its descendants.",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{validators.UIDP(false /* allowRootSentinel */)},
			},
			"policy": schema.StringAttribute{
				Description:   "The id of the policy to apply. Use the `chainguard_policy` data source to look up a system policy.",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{validators.UIDP(false /* allowRootSentinel */)},
			},
			"mode": schema.StringAttribute{
				Description: "How the policy is enforced: `ENFORCED` withholds an artifact that doesn't satisfy the policy, " +
					"`DRY_RUN` allows it and records the outcome. Defaults to `ENFORCED`.",
				Optional:   true,
				Computed:   true,
				Default:    stringdefault.StaticString("ENFORCED"),
				Validators: []validator.String{stringvalidator.OneOf("ENFORCED", "DRY_RUN")},
			},
			"resource_types": schema.SetAttribute{
				Description: "The unversioned resource types the binding applies to, such as `registry.chainguard.dev/Repo`. " +
					"Left unset, Chainguard chooses them from the policy.",
				Optional:      true,
				Computed:      true,
				ElementType:   types.StringType,
				PlanModifiers: []planmodifier.Set{setplanmodifier.UseStateForUnknown()},
			},
			"parameters": schema.StringAttribute{
				Description: "The values of the policy's parameters, as a JSON object keyed by parameter name. " +
					"Use `jsonencode`, e.g. `jsonencode({ days = 14 })`. The valid keys and value types are the policy's `parameter_schemas`, " +
					"which the `chainguard_policy` data source returns. A parameter left out takes its default.",
				Optional:   true,
				Validators: []validator.String{validJSONObject()},
			},
		},
	}
}

// ImportState imports resources by ID into the current Terraform state.
func (r *policyBindingResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// toBinding builds the API binding from the plan.
func (m *policyBindingResourceModel) toBinding(ctx context.Context) (*policies.Binding, diag.Diagnostics) {
	var diags diag.Diagnostics
	b := &policies.Binding{
		Id:     m.ID.ValueString(),
		Policy: m.Policy.ValueString(),
		Mode:   policyModeFromString(m.Mode.ValueString()),
	}
	if !m.ResourceTypes.IsNull() && !m.ResourceTypes.IsUnknown() {
		diags.Append(m.ResourceTypes.ElementsAs(ctx, &b.ResourceTypes, false)...)
		slices.Sort(b.ResourceTypes)
	}
	if !m.Parameters.IsNull() && !m.Parameters.IsUnknown() {
		params, err := jsonToParameters(m.Parameters.ValueString())
		if err != nil {
			diags.AddAttributeError(path.Root("parameters"), "invalid parameters", err.Error())
		}
		b.Parameters = params
	}
	return b, diags
}

// fromBinding sets the model from the API binding.
func (m *policyBindingResourceModel) fromBinding(ctx context.Context, b *policies.Binding) diag.Diagnostics {
	var diags diag.Diagnostics
	m.ID = types.StringValue(b.GetId())
	m.ParentID = types.StringValue(uidp.Parent(b.GetId()))
	m.Policy = types.StringValue(b.GetPolicy())
	m.Mode = types.StringValue(policyModeToString(b.GetMode()))

	rts, d := types.SetValueFrom(ctx, types.StringType, b.GetResourceTypes())
	diags.Append(d...)
	m.ResourceTypes = rts

	if len(b.GetParameters()) == 0 {
		// An empty object and no parameters mean the same thing: keep what was written.
		if m.Parameters.IsUnknown() || (!m.Parameters.IsNull() && !jsonEqual(m.Parameters.ValueString(), "{}")) {
			m.Parameters = types.StringNull()
		}
		return diags
	}
	js, err := parametersToJSON(b.GetParameters())
	if err != nil {
		diags.AddError("failed to encode binding parameters", err.Error())
		return diags
	}
	m.Parameters = jsonState(m.Parameters, js)
	return diags
}

// Create creates the resource and sets the initial Terraform state.
func (r *policyBindingResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan policyBindingResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Info(ctx, fmt.Sprintf("create policy binding request: parent_id=%s, policy=%s", plan.ParentID, plan.Policy))

	b, diags := plan.toBinding(ctx)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Retry on PermissionDenied to handle eventual consistency when the
	// parent group was just created in the same apply.
	created, err := retryOnPermissionDenied(ctx, func() (*policies.Binding, error) {
		return r.prov.client.Policies().Bindings().CreateBinding(ctx, &policies.CreateBindingRequest{
			ParentId: plan.ParentID.ValueString(),
			Binding:  b,
		})
	})
	if err != nil {
		resp.Diagnostics.Append(errorToDiagnostic(err, "failed to create policy binding"))
		return
	}

	resp.Diagnostics.Append(plan.fromBinding(ctx, created)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Read refreshes the Terraform state with the latest data.
func (r *policyBindingResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state policyBindingResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Info(ctx, fmt.Sprintf("read policy binding request: id=%s", state.ID))

	b, err := getBinding(ctx, r.prov.client.Policies(), state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.Append(errorToDiagnostic(err, "failed to list policy bindings"))
		return
	}
	if b == nil {
		// The binding was deleted outside of Terraform.
		resp.State.RemoveResource(ctx)
		return
	}

	resp.Diagnostics.Append(state.fromBinding(ctx, b)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update updates the resource and sets the updated Terraform state on success.
func (r *policyBindingResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state policyBindingResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.ID = state.ID
	tflog.Info(ctx, fmt.Sprintf("update policy binding request: id=%s", plan.ID))

	b, diags := plan.toBinding(ctx)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	updated, err := r.prov.client.Policies().Bindings().UpdateBinding(ctx, b)
	if err != nil {
		resp.Diagnostics.Append(errorToDiagnostic(err, fmt.Sprintf("failed to update policy binding %q", plan.ID.ValueString())))
		return
	}

	resp.Diagnostics.Append(plan.fromBinding(ctx, updated)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete deletes the resource and removes the Terraform state on success.
func (r *policyBindingResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state policyBindingResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Info(ctx, fmt.Sprintf("delete policy binding request: id=%s", state.ID))

	id := state.ID.ValueString()
	if _, err := r.prov.client.Policies().Bindings().DeleteBinding(ctx, &policies.DeleteBindingRequest{Id: id}); err != nil {
		if status.Code(err) == codes.NotFound {
			return
		}
		resp.Diagnostics.Append(errorToDiagnostic(err, fmt.Sprintf("failed to delete policy binding %q", id)))
	}
}
