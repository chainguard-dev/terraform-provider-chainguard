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

	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/resourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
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
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	regv2 "chainguard.dev/sdk/proto/chainguard/platform/registry/v2beta1"
	"chainguard.dev/sdk/uidp"
	"github.com/chainguard-dev/terraform-provider-chainguard/internal/validators"
)

// Ensure the implementation satisfies the expected interfaces.
var (
	_ resource.Resource                     = &imageOverlayResource{}
	_ resource.ResourceWithConfigure        = &imageOverlayResource{}
	_ resource.ResourceWithConfigValidators = &imageOverlayResource{}
	_ resource.ResourceWithImportState      = &imageOverlayResource{}
)

// NewImageOverlayResource is a helper function to simplify the provider implementation.
func NewImageOverlayResource() resource.Resource {
	return &imageOverlayResource{}
}

// imageOverlayResource is the resource implementation.
type imageOverlayResource struct {
	managedResource
}

type imageOverlayResourceModel struct {
	ID       types.String `tfsdk:"id"`
	ParentID types.String `tfsdk:"parent_id"`
	Name     types.String `tfsdk:"name"`
	Packages types.List   `tfsdk:"packages"`
	Config   types.String `tfsdk:"config"`
}

func (r *imageOverlayResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.configure(ctx, req, resp)
}

// Metadata returns the resource type name.
func (r *imageOverlayResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_image_overlay"
}

// ConfigValidators enforces that exactly one of packages and config drives
// the overlay content: config is the full-fidelity superset of packages,
// so accepting both would leave one of them silently ignored.
func (r *imageOverlayResource) ConfigValidators(context.Context) []resource.ConfigValidator {
	return []resource.ConfigValidator{
		resourcevalidator.ExactlyOneOf(
			path.MatchRoot("packages"),
			path.MatchRoot("config"),
		),
	}
}

// Schema defines the schema for the resource.
func (r *imageOverlayResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A named, reusable Custom Assembly overlay, attached to image repos with chainguard_image_overlay_binding. Changes to name, packages and config apply in place, so the overlay keeps its ID and its bindings. If the API accepts an update without applying it, for example when the organization requires approval for overlay changes, the apply reports an error and the state keeps the overlay as the API returned it.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description:   "The UIDP of this overlay.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"parent_id": schema.StringAttribute{
				Description:   "The IAM group that owns the overlay.",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators: []validator.String{
					validators.UIDP(false /* allowRootSentinel */),
				},
			},
			"name": schema.StringAttribute{
				Description: "The name of this overlay, unique among the group's overlays.",
				Required:    true,
				Validators: []validator.String{
					validators.Name(),
				},
			},
			"packages": schema.ListAttribute{
				Description: "Packages to append to images the overlay is bound to. Exactly one of packages or config must be set. " +
					"Changing packages replaces the overlay's whole stored config, so other config fields set outside Terraform, such as environment or annotations, are removed. Use config to manage those.",
				Optional:    true,
				ElementType: types.StringType,
				Validators: []validator.List{
					listvalidator.SizeAtLeast(1),
				},
			},
			"config": schema.StringAttribute{
				Description: "A json-encoded Custom Assembly overlay configuration, the same CustomOverlay shape as an image repo's custom_overlay: contents (packages, runtime_repositories, runtime_keyring), environment, annotations, accounts, and certificates. Exactly one of packages or config must be set. " +
					"Content is compared semantically at apply time: reformatting the json still shows as an update in the plan, but sends nothing to the API.",
				Optional: true,
				Validators: []validator.String{
					validators.ValidateStringFuncs(validOverlayConfigValue),
				},
			},
		},
	}
}

// validOverlayConfigValue implements validators.ValidateStringFunc. The
// json decode rejects unknown fields, so a typo'd field name fails the
// plan instead of being silently dropped.
func validOverlayConfigValue(s string) error {
	if err := protojson.Unmarshal([]byte(s), &regv2.CustomOverlay{}); err != nil {
		return fmt.Errorf("config is not a valid json-encoded custom overlay: %w", err)
	}
	return nil
}

// overlayConfigFromModel builds the overlay config sent to the API from
// the plan: the json-encoded config when set, otherwise the packages list.
func overlayConfigFromModel(ctx context.Context, plan imageOverlayResourceModel) (*regv2.CustomOverlay, diag.Diagnostics) {
	var diags diag.Diagnostics
	if !plan.Config.IsNull() {
		config := &regv2.CustomOverlay{}
		if err := protojson.Unmarshal([]byte(plan.Config.ValueString()), config); err != nil {
			diags.AddAttributeError(path.Root("config"), "invalid overlay config", err.Error())
			return nil, diags
		}
		return config, diags
	}

	packages := make([]string, 0, len(plan.Packages.Elements()))
	diags.Append(plan.Packages.ElementsAs(ctx, &packages, false /* allowUnhandled */)...)
	if diags.HasError() {
		return nil, diags
	}
	return &regv2.CustomOverlay{
		Contents: &regv2.CustomOverlay_ImageContents{
			Packages: packages,
		},
	}, diags
}

// ImportState imports resources by ID into the current Terraform state.
func (r *imageOverlayResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// Create creates the resource and sets the initial Terraform state.
func (r *imageOverlayResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	// Read the plan data into the resource model.
	var plan imageOverlayResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Info(ctx, fmt.Sprintf("create image overlay request: parent_id=%s, name=%s", plan.ParentID, plan.Name))

	config, diags := overlayConfigFromModel(ctx, plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Retry on PermissionDenied to handle eventual consistency when the
	// parent group was just created in the same apply.
	overlay, err := retryOnPermissionDenied(ctx, func() (*regv2.Overlay, error) {
		return r.prov.clientV2.Registry().OverlaysService().CreateOverlay(ctx, &regv2.CreateOverlayRequest{
			Parent: plan.ParentID.ValueString(),
			Overlay: &regv2.Overlay{
				Name:   plan.Name.ValueString(),
				Config: config,
			},
		})
	})
	if err != nil {
		resp.Diagnostics.Append(errorToDiagnostic(err, "failed to create image overlay"))
		return
	}

	// Save overlay details in the state.
	plan.ID = types.StringValue(overlay.GetUid())
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Read refreshes the Terraform state with the latest data.
func (r *imageOverlayResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	// Read the current state into the resource model.
	var state imageOverlayResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Info(ctx, fmt.Sprintf("read image overlay request: %s", state.ID))

	overlay, err := retryRead(ctx, "get image overlay", r.prov.clientV2.Registry().OverlaysService().GetOverlay, &regv2.GetOverlayRequest{
		Uid: state.ID.ValueString(),
	})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			// Overlay was deleted outside TF, remove from state.
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.Append(errorToDiagnostic(err, "failed to get image overlay"))
		return
	}

	resp.Diagnostics.Append(overlayToModel(ctx, overlay, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// overlayToModel refreshes m from the server's overlay. The content
// attribute m already uses (packages or config) decides which one is
// refreshed.
func overlayToModel(ctx context.Context, overlay *regv2.Overlay, m *imageOverlayResourceModel) diag.Diagnostics {
	var diags diag.Diagnostics
	m.ID = types.StringValue(overlay.GetUid())
	m.ParentID = types.StringValue(uidp.Parent(overlay.GetUid()))
	m.Name = types.StringValue(overlay.GetName())

	if m.Config.IsNull() {
		// packages-managed (or freshly imported): mirror the server's
		// package list, the only content packages can express.
		packages, d := types.ListValueFrom(ctx, types.StringType, overlay.GetConfig().GetContents().GetPackages())
		diags.Append(d...)
		if diags.HasError() {
			return diags
		}
		m.Packages = packages
		return diags
	}

	// config-managed: refresh the json only when the server config
	// diverges semantically. protojson output is not byte-stable, so
	// a textual refresh would produce perpetual diffs.
	current := &regv2.CustomOverlay{}
	if err := protojson.Unmarshal([]byte(m.Config.ValueString()), current); err != nil || !proto.Equal(current, overlay.GetConfig()) {
		rendered, err := protojson.Marshal(overlay.GetConfig())
		if err != nil {
			diags.AddError("rendering overlay config", err.Error())
			return diags
		}
		m.Config = types.StringValue(string(rendered))
	}
	return diags
}

// Update updates the resource and sets the updated Terraform state on success.
func (r *imageOverlayResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state imageOverlayResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Info(ctx, fmt.Sprintf("update image overlay request: %s", state.ID))

	// update returns the state to record even when it fails, so a
	// change the API did not apply is not recorded as applied.
	next, diags := r.update(ctx, plan, state)
	resp.Diagnostics.Append(diags...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &next)...)
}

// update applies the difference between state and plan in place and
// returns the model to record: plan when the change went live, the
// server's overlay when the API accepted it without applying it, and
// state when the call failed.
func (r *imageOverlayResource) update(ctx context.Context, plan, state imageOverlayResourceModel) (imageOverlayResourceModel, diag.Diagnostics) {
	var diags diag.Diagnostics
	config, d := overlayConfigFromModel(ctx, plan)
	diags.Append(d...)
	if diags.HasError() {
		return state, diags
	}

	var paths []string
	if plan.Name.ValueString() != state.Name.ValueString() {
		paths = append(paths, "name")
	}
	// Compare content semantically: reformatting the json, or moving
	// from config to equivalent packages, changes nothing on the server
	// and should not cut a new overlay revision. Moving from packages to
	// config always sends the config: in packages mode state holds only
	// the package list, so the live config may have other fields that
	// the new config drops.
	switchToConfig := state.Config.IsNull() && !plan.Config.IsNull()
	if prior, d := overlayConfigFromModel(ctx, state); switchToConfig || d.HasError() || !proto.Equal(prior, config) {
		paths = append(paths, "config")
	}
	if len(paths) == 0 {
		return plan, diags
	}

	// A masked config replaces the stored config wholesale, so sending
	// the full plan content is what makes removals take effect.
	overlay, err := r.prov.clientV2.Registry().OverlaysService().UpdateOverlay(ctx, &regv2.UpdateOverlayRequest{
		Overlay: &regv2.Overlay{
			Uid:    state.ID.ValueString(),
			Name:   plan.Name.ValueString(),
			Config: config,
		},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: paths},
	})
	if err != nil {
		diags.Append(errorToDiagnostic(err, fmt.Sprintf("failed to update image overlay %q", state.ID.ValueString())))
		return state, diags
	}

	// The call can succeed without applying the change, for example
	// when the organization requires approval for overlay changes: the
	// response is then the live overlay. Check only the masked fields,
	// in the form the user manages them. A rename leaves the stored
	// config alone, and in packages mode only the package list is
	// managed, so comparing the whole returned config would report a
	// rename that went live as not applied.
	// TODO: use the proposed revision once a released SDK exposes it.
	if missing := unappliedOverlayFields(overlay, plan, config, paths); len(missing) > 0 {
		live := state
		diags.Append(overlayToModel(ctx, overlay, &live)...)
		diags.AddError("image overlay update not applied",
			fmt.Sprintf("The API accepted the update to image overlay %q but returned it without the requested change to %s. "+
				"If the organization requires approval for overlay changes, the change may be waiting for approval. "+
				"Otherwise another client may have changed the overlay at the same time. "+
				"The Terraform state records the overlay as the API returned it, so the next plan shows the change again.",
				state.ID.ValueString(), strings.Join(missing, " and ")))
		return live, diags
	}
	return plan, diags
}

// unappliedOverlayFields returns the masked attributes that the returned
// overlay does not carry as planned.
func unappliedOverlayFields(overlay *regv2.Overlay, plan imageOverlayResourceModel, config *regv2.CustomOverlay, paths []string) []string {
	var missing []string
	if slices.Contains(paths, "name") && overlay.GetName() != plan.Name.ValueString() {
		missing = append(missing, "name")
	}
	if !slices.Contains(paths, "config") {
		return missing
	}
	if plan.Config.IsNull() {
		// packages mode manages only the package list.
		if !slices.Equal(overlay.GetConfig().GetContents().GetPackages(), config.GetContents().GetPackages()) {
			missing = append(missing, "packages")
		}
	} else if !proto.Equal(overlay.GetConfig(), config) {
		missing = append(missing, "config")
	}
	return missing
}

// Delete deletes the resource and removes the Terraform state on success.
func (r *imageOverlayResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	// Read the current state into the resource model.
	var state imageOverlayResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Info(ctx, fmt.Sprintf("delete image overlay request: %s", state.ID))

	id := state.ID.ValueString()
	if _, err := r.prov.clientV2.Registry().OverlaysService().DeleteOverlay(ctx, &regv2.DeleteOverlayRequest{
		Uid: id,
	}); err != nil {
		// Deleting an overlay still referenced by bindings fails with
		// FailedPrecondition; surface the API error as-is.
		resp.Diagnostics.Append(errorToDiagnostic(err, fmt.Sprintf("failed to delete image overlay %q", id)))
	}
}
