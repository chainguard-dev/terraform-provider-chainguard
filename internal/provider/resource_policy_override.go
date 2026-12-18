/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	policies "chainguard.dev/sdk/proto/platform/policies/v1"
	"chainguard.dev/sdk/uidp"
	"github.com/chainguard-dev/terraform-provider-chainguard/internal/validators"
)

// Ensure the implementation satisfies the expected interfaces.
var (
	_ resource.Resource                = &policyOverrideResource{}
	_ resource.ResourceWithConfigure   = &policyOverrideResource{}
	_ resource.ResourceWithImportState = &policyOverrideResource{}
)

// NewPolicyOverrideResource is a helper function to simplify the provider implementation.
func NewPolicyOverrideResource() resource.Resource {
	return &policyOverrideResource{}
}

// policyOverrideResource is the resource implementation.
type policyOverrideResource struct {
	managedResource
}

type policyOverrideResourceModel struct {
	ID         types.String `tfsdk:"id"`
	ParentID   types.String `tfsdk:"parent_id"`
	PolicyID   types.String `tfsdk:"policy_id"`
	ArtifactID types.String `tfsdk:"artifact_id"`
	Reason     types.String `tfsdk:"reason"`
	ExpiresAt  types.String `tfsdk:"expires_at"`
	CreatedBy  types.String `tfsdk:"created_by"`
	CreatedAt  types.String `tfsdk:"created_at"`
}

func (r *policyOverrideResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.configure(ctx, req, resp)
}

// Metadata returns the resource type name.
func (r *policyOverrideResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_policy_override"
}

// Schema defines the schema for the resource.
func (r *policyOverrideResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "An exception to a policy for one artifact: a library package or version (by PURL), or an image (by digest). " +
			"It doesn't change the policy or its bindings. Requires a plan that includes policy exceptions.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description:   "The UIDP of this override.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"parent_id": schema.StringAttribute{
				Description:   "The id of the group the override is granted under. It applies to all of the group's descendants.",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{validators.UIDP(false /* allowRootSentinel */)},
			},
			"policy_id": schema.StringAttribute{
				Description:   "The id of the policy to make an exception to.",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{validators.UIDP(false /* allowRootSentinel */)},
			},
			"artifact_id": schema.StringAttribute{
				Description: "The artifact the exception is for. For a library policy, a PURL: with a version " +
					"(`pkg:npm/left-pad@1.3.0`) for that version, without (`pkg:npm/left-pad`) for every version. " +
					"For an image policy, a manifest digest (`sha256:...`) or `<repo>@<digest>`.",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"reason": schema.StringAttribute{
				Description: "The justification for the exception.",
				Required:    true,
				Validators:  []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"expires_at": schema.StringAttribute{
				Description: "When the exception stops applying, as an RFC 3339 timestamp. It must be in the future " +
					"and is stored to the second. Left unset, the exception never expires. An expired override can't be " +
					"changed; replace it with a new one.",
				Optional:   true,
				Validators: []validator.String{validators.ValidateStringFuncs(validateRFC3339)},
			},
			"created_by": schema.StringAttribute{
				Description:   "The identity that created the override.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"created_at": schema.StringAttribute{
				Description:   "When the override was created.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

func validateRFC3339(s string) error {
	if _, err := time.Parse(time.RFC3339, s); err != nil {
		return fmt.Errorf("%q is not an RFC 3339 timestamp: %w", s, err)
	}
	return nil
}

// ImportState imports resources by ID into the current Terraform state.
func (r *policyOverrideResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// expiresAt returns the expiry in the model, or nil when it never expires.
func (m *policyOverrideResourceModel) expiresAt() (*timestamppb.Timestamp, error) {
	if m.ExpiresAt.IsNull() || m.ExpiresAt.IsUnknown() || m.ExpiresAt.ValueString() == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, m.ExpiresAt.ValueString())
	if err != nil {
		return nil, err
	}
	return timestamppb.New(t), nil
}

// fromOverride sets the model from the API override.
func (m *policyOverrideResourceModel) fromOverride(o *policies.Override) {
	m.ID = types.StringValue(o.GetId())
	m.ParentID = types.StringValue(uidp.Parent(o.GetId()))
	m.PolicyID = types.StringValue(o.GetPolicyId())
	m.ArtifactID = artifactIDState(m.ArtifactID, o.GetArtifactId())
	m.Reason = types.StringValue(o.GetReason())
	m.ExpiresAt = timestampState(m.ExpiresAt, o.GetExpiresAt())
	m.CreatedBy = types.StringValue(o.GetCreatedBy())
	if o.GetCreatedAt() != nil {
		m.CreatedAt = types.StringValue(o.GetCreatedAt().AsTime().Format(time.RFC3339))
	} else {
		m.CreatedAt = types.StringNull()
	}
}

// artifactIDState returns the artifact_id to store. The API stores only the
// digest of "<repo>@<digest>" and may canonicalize a PURL's case, so the
// value as written is kept when it names the same artifact.
func artifactIDState(current types.String, got string) types.String {
	if current.IsNull() || current.IsUnknown() {
		return types.StringValue(got)
	}
	c := current.ValueString()
	if strings.EqualFold(c, got) || strings.HasSuffix(c, "@"+got) {
		return current
	}
	return types.StringValue(got)
}

// timestampState returns the RFC 3339 value to store for a timestamp. The
// value as written is kept when it is the same instant, so a different time
// zone or a dropped fraction of a second never shows as a diff.
func timestampState(current types.String, got *timestamppb.Timestamp) types.String {
	if got == nil {
		return types.StringNull()
	}
	g := got.AsTime()
	if !current.IsNull() && !current.IsUnknown() {
		if c, err := time.Parse(time.RFC3339, current.ValueString()); err == nil && c.Truncate(time.Second).Equal(g) {
			return current
		}
	}
	return types.StringValue(g.UTC().Format(time.RFC3339))
}

// Create creates the resource and sets the initial Terraform state.
func (r *policyOverrideResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan policyOverrideResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Info(ctx, fmt.Sprintf("create policy override request: parent_id=%s, policy_id=%s, artifact_id=%s", plan.ParentID, plan.PolicyID, plan.ArtifactID))

	exp, err := plan.expiresAt()
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("expires_at"), "invalid expires_at", err.Error())
		return
	}

	created, err := retryOnPermissionDenied(ctx, func() (*policies.Override, error) {
		return r.prov.client.Policies().Overrides().CreateOverride(ctx, &policies.CreateOverrideRequest{
			ParentId: plan.ParentID.ValueString(),
			Override: &policies.Override{
				PolicyId:   plan.PolicyID.ValueString(),
				ArtifactId: plan.ArtifactID.ValueString(),
				Reason:     plan.Reason.ValueString(),
				ExpiresAt:  exp,
			},
		})
	})
	if err != nil {
		resp.Diagnostics.Append(errorToDiagnostic(err, "failed to create policy override"))
		return
	}

	plan.fromOverride(created)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Read refreshes the Terraform state with the latest data.
func (r *policyOverrideResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state policyOverrideResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Info(ctx, fmt.Sprintf("read policy override request: id=%s", state.ID))

	o, err := getOverride(ctx, r.prov.client.Policies(), state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.Append(errorToDiagnostic(err, "failed to list policy overrides"))
		return
	}
	if o == nil {
		// The override was revoked outside of Terraform.
		resp.State.RemoveResource(ctx)
		return
	}

	state.fromOverride(o)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// updateOverrideRequest builds the request that moves an override from state
// to plan. Only the reason and the expiry can change.
func updateOverrideRequest(plan, state *policyOverrideResourceModel) (*policies.UpdateOverrideRequest, error) {
	req := &policies.UpdateOverrideRequest{Id: state.ID.ValueString()}
	if !plan.Reason.Equal(state.Reason) {
		req.Reason = plan.Reason.ValueString()
	}
	if !plan.ExpiresAt.Equal(state.ExpiresAt) {
		exp, err := plan.expiresAt()
		if err != nil {
			return nil, err
		}
		if exp == nil {
			// Removing the expiry makes the override permanent.
			req.Permanent = true
		} else {
			req.ExpiresAt = exp
		}
	}
	return req, nil
}

// Update updates the resource and sets the updated Terraform state on success.
func (r *policyOverrideResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state policyOverrideResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Info(ctx, fmt.Sprintf("update policy override request: id=%s", state.ID))

	ureq, err := updateOverrideRequest(&plan, &state)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("expires_at"), "invalid expires_at", err.Error())
		return
	}

	updated, err := r.prov.client.Policies().Overrides().UpdateOverride(ctx, ureq)
	if err != nil {
		resp.Diagnostics.Append(errorToDiagnostic(err, fmt.Sprintf("failed to update policy override %q", state.ID.ValueString())))
		return
	}

	plan.fromOverride(updated)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete revokes the override and removes the Terraform state on success.
func (r *policyOverrideResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state policyOverrideResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Info(ctx, fmt.Sprintf("delete policy override request: id=%s", state.ID))

	id := state.ID.ValueString()
	if _, err := r.prov.client.Policies().Overrides().DeleteOverride(ctx, &policies.DeleteOverrideRequest{
		Id:     id,
		Reason: "Removed by Terraform",
	}); err != nil {
		if status.Code(err) == codes.NotFound {
			return
		}
		resp.Diagnostics.Append(errorToDiagnostic(err, fmt.Sprintf("failed to delete policy override %q", id)))
	}
}
