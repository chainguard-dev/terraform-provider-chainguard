/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"context"
	"fmt"
	"slices"
	"strings"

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

	ResolvedParameters types.String `tfsdk:"resolved_parameters"`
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
				Description: "The unversioned resource types the binding applies to, such as `libraries.chainguard.dev/NPMPackage`. " +
					"A binding applies only to its policy's resource type, so this is left unset to take that type.",
				Optional:      true,
				Computed:      true,
				ElementType:   types.StringType,
				PlanModifiers: []planmodifier.Set{setplanmodifier.UseStateForUnknown()},
			},
			"parameters": schema.StringAttribute{
				Description: "The values of the policy's parameters, as a JSON object keyed by parameter name. " +
					"Use `jsonencode`, e.g. `jsonencode({ days = 14 })`. The valid keys and value types are the policy's `parameter_schemas`, " +
					"which the `chainguard_policy` data source returns. A parameter left out takes its default. " +
					"This keeps the value as written; `resolved_parameters` has the values Chainguard applies.",
				Optional:   true,
				Validators: []validator.String{validJSONObject()},
			},
			"resolved_parameters": schema.StringAttribute{
				Description: "The parameter values Chainguard applies, as a JSON object: `parameters` with defaults filled in " +
					"and values such as PURLs in canonical form.",
				Computed: true,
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

// fromBinding sets the model from the API binding. After a create or an
// update, written is true and parameters keep the value as configured: the API
// fills in defaults and canonicalizes values, so its answer is stored in
// resolved_parameters instead. On a read, parameters change only when the
// API's answer differs from the stored resolved_parameters, which means they
// were changed outside of Terraform, or there is nothing stored, on import.
func (m *policyBindingResourceModel) fromBinding(ctx context.Context, b *policies.Binding, written bool) diag.Diagnostics {
	var diags diag.Diagnostics
	m.ID = types.StringValue(b.GetId())
	m.ParentID = types.StringValue(uidp.Parent(b.GetId()))
	m.Policy = types.StringValue(b.GetPolicy())
	m.Mode = types.StringValue(policyModeToString(b.GetMode()))

	rts, d := types.SetValueFrom(ctx, types.StringType, b.GetResourceTypes())
	diags.Append(d...)
	m.ResourceTypes = rts

	resolved, err := parametersToJSON(b.GetParameters())
	if err != nil {
		diags.AddError("failed to encode binding parameters", err.Error())
		return diags
	}
	m.Parameters = parametersState(m.Parameters, m.ResolvedParameters, resolved, written)
	m.ResolvedParameters = types.StringValue(resolved)
	return diags
}

// parametersState returns the parameters to store, given the current value,
// the stored resolved_parameters, and the API's resolved parameters.
func parametersState(current, stored types.String, resolved string, written bool) types.String {
	if written {
		return current
	}
	if !stored.IsNull() && !stored.IsUnknown() && jsonEqual(stored.ValueString(), resolved) {
		return current
	}
	// Changed outside of Terraform, or imported.
	if jsonEqual(resolved, "{}") {
		if !current.IsNull() && jsonEqual(current.ValueString(), "{}") {
			return current
		}
		return types.StringNull()
	}
	return jsonState(current, resolved)
}

// unversionedResourceType drops the "@<version>" suffix of a policy's
// supported_resource_type, which a binding's resource_types don't carry.
func unversionedResourceType(t string) string {
	unversioned, _, _ := strings.Cut(t, "@")
	return unversioned
}

// policyResourceTypes returns the resource types of a binding of policy: the
// policy's own type. The API refuses a binding of any other type, and reads an
// empty list as the image type.
func (r *policyBindingResource) policyResourceTypes(ctx context.Context, policy string) ([]string, error) {
	p, err := getPolicy(ctx, r.prov.client.Policies(), policy)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, fmt.Errorf("policy %q not found", policy)
	}
	if p.GetSupportedResourceType() == "" {
		return nil, fmt.Errorf("policy %q has no supported_resource_type", policy)
	}
	return []string{unversionedResourceType(p.GetSupportedResourceType())}, nil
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
	if len(b.ResourceTypes) == 0 {
		rts, err := r.policyResourceTypes(ctx, b.GetPolicy())
		if err != nil {
			resp.Diagnostics.Append(errorToDiagnostic(err, "failed to look up the policy's resource type"))
			return
		}
		b.ResourceTypes = rts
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

	resp.Diagnostics.Append(plan.fromBinding(ctx, created, true /* written */)...)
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

	resp.Diagnostics.Append(state.fromBinding(ctx, b, false /* written */)...)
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

	resp.Diagnostics.Append(plan.fromBinding(ctx, updated, true /* written */)...)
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
