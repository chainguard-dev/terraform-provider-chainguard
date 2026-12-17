/*
Copyright 2023 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/objectvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	registry "chainguard.dev/sdk/proto/platform/registry/v1"
	"chainguard.dev/sdk/uidp"
	"chainguard.dev/sdk/validation"
	"github.com/chainguard-dev/terraform-provider-chainguard/internal/protoutil"
	"github.com/chainguard-dev/terraform-provider-chainguard/internal/validators"
)

// Ensure the implementation satisfies the expected interfaces.
var (
	_ resource.Resource                = &imageRepoResource{}
	_ resource.ResourceWithConfigure   = &imageRepoResource{}
	_ resource.ResourceWithImportState = &imageRepoResource{}
	_ resource.ResourceWithModifyPlan  = &imageRepoResource{}
)

// NewImageRepoResource is a helper function to simplify the provider implementation.
func NewImageRepoResource() resource.Resource {
	return &imageRepoResource{}
}

// imageRepoResource is the resource implementation.
type imageRepoResource struct {
	managedResource
}

type imageRepoResourceModel struct {
	ID          types.String `tfsdk:"id"`
	Name        types.String `tfsdk:"name"`
	ParentID    types.String `tfsdk:"parent_id"`
	Bundles     types.List   `tfsdk:"bundles"`
	Readme      types.String `tfsdk:"readme"`
	SyncConfig  types.Object `tfsdk:"sync_config"`
	Description types.String `tfsdk:"description"`
	// Client-side deletion gate checked in Delete. The API has no such field,
	// but changing it is still an update, which re-sends the repo's settings.
	// Null is treated as true.
	DeletionProtection types.Bool `tfsdk:"deletion_protection"`
	// Image tier (e.g. APPLICATION, BASE, etc.)
	Tier       types.String `tfsdk:"tier"`
	Aliases    types.List   `tfsdk:"aliases"`
	ActiveTags types.List   `tfsdk:"active_tags"`
	CreateTime types.String `tfsdk:"create_time"`
}

type syncConfig struct {
	Source      types.String `tfsdk:"source"`
	Expiration  types.String `tfsdk:"expiration"`
	UniqueTags  types.Bool   `tfsdk:"unique_tags"`
	GracePeriod types.Bool   `tfsdk:"grace_period"`
	Google      types.String `tfsdk:"google"`
	Amazon      types.String `tfsdk:"amazon"`
	Azure       types.String `tfsdk:"azure"`
	ApkoOverlay types.String `tfsdk:"apko_overlay"`
}

func (r *imageRepoResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.configure(ctx, req, resp)
}

// Metadata returns the resource type name.
func (r *imageRepoResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_image_repo"
}

// Schema defines the schema for the resource.
func (r *imageRepoResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Image repo. Deletion is protected by default; see the deletion_protection attribute.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description:   "The UIDP of this repo.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				Description: "The name of this repo.",
				Required:    true,
			},
			"parent_id": schema.StringAttribute{
				Description:   "The group that owns the repo.",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators: []validator.String{
					validators.UIDP(false /* allowRootSentinel */),
				},
			},
			"bundles": schema.ListAttribute{
				Description: "List of bundles associated with this repo. Allowed values are enforced by the Chainguard API.",
				Optional:    true,
				ElementType: types.StringType,
			},
			"deletion_protection": schema.BoolAttribute{
				Description: "Whether Terraform is blocked from deleting this image repo. Unset is treated as true. To delete the repo, set this to false and apply before destroying it or removing it from configuration.",
				Optional:    true,
			},
			"readme": schema.StringAttribute{
				Description: "The README for this repo.",
				Optional:    true,
				Validators: []validator.String{
					validators.ValidateStringFuncs(validReadmeValue),
				},
			},
			"description": schema.StringAttribute{
				Description: "The short description of this repo.",
				Optional:    true,
				Validators: []validator.String{
					validators.ValidateStringFuncs(validDescriptionValue),
				},
			},
			"tier": schema.StringAttribute{
				Description: "Image tier associated with this repo.",
				Optional:    true,
				Validators: []validator.String{
					validators.ValidateStringFuncs(validTierValue),
				},
			},
			"aliases": schema.ListAttribute{
				Description: "Known aliases for a given image.",
				Optional:    true,
				ElementType: types.StringType,
				Validators: []validator.List{
					listvalidator.ValueStringsAre(validators.ValidateStringFuncs(validAliasesValue)),
				},
			},
			"active_tags": schema.ListAttribute{
				Description: "List of active tags for this repo.",
				Optional:    true,
				ElementType: types.StringType,
				Validators: []validator.List{
					listvalidator.ValueStringsAre(validators.ValidateStringFuncs(validTagsValue)),
				},
			},
			"create_time": schema.StringAttribute{
				Description:   "The RFC3339 encoded time this repo was created.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
		Blocks: map[string]schema.Block{
			"sync_config": schema.SingleNestedBlock{
				Description: "Configuration for catalog syncing.",
				Validators: []validator.Object{
					objectvalidator.AlsoRequires(
						path.Root("sync_config").AtName("source").Expression(),
					),
				},
				Attributes: map[string]schema.Attribute{
					"source": schema.StringAttribute{
						Description: "The source repository to sync images from.",
						Optional:    true, // This attribute is required, but only if the block is defined. See Validators.
					},
					"expiration": schema.StringAttribute{
						Description: "The RFC3339 encoded date and time at which this entitlement will expire. Computed by API if not provided.",
						Computed:    true,
						Optional:    true,
						Validators: []validator.String{
							validators.ValidateStringFuncs(checkRFC3339),
						},
					},
					"unique_tags": schema.BoolAttribute{
						Description: "Whether each synchronized tag should be suffixed with the image timestamp.",
						Computed:    true,
					},
					"grace_period": schema.BoolAttribute{
						Description: "Controls whether the image grace period functionality is enabled or not. Defaults to false if not provided.",
						Computed:    true,
						Optional:    true,
					},
					"amazon": schema.StringAttribute{
						Description: "The Amazon repository under which to create a new repository with the same name as the source repository.",
						Optional:    true, // This attribute is required, but only if the block is defined. See Validators.
					},
					"google": schema.StringAttribute{
						Description: "The Google repository under which to create a new repository with the same name as the source repository.",
						Optional:    true, // This attribute is required, but only if the block is defined. See Validators.
					},
					"azure": schema.StringAttribute{
						Description: "The Azure repository under which to create a new repository with the same name as the source repository.",
						Optional:    true, // This attribute is required, but only if the block is defined. See Validators.
					},
					"apko_overlay": schema.StringAttribute{
						Description: "A json-encoded APKO configuration to overlay on rebuilds of images being synced.",
						Optional:    true,
						// TODO: Validatore for JSON + APKO
					},
				},
			},
		},
	}
}

// validAliasesValue implements validators.ValidateStringFunc.
func validAliasesValue(s string) error {
	if err := validation.ValidateAliases([]string{s}); err != nil {
		return fmt.Errorf("alias %q is invalid: %w", s, err)
	}
	return nil
}

// validTagsValue implements validators.ValidateStringFunc.
func validTagsValue(s string) error {
	if err := validation.ValidateTag(s); err != nil {
		return fmt.Errorf("tag %q is invalid: %w", s, err)
	}
	return nil
}

// validTierValue implements validators.ValidateStringFunc.
func validTierValue(s string) error {
	if _, ok := registry.CatalogTier_value[s]; !ok {
		return fmt.Errorf("tier %q is invalid", s)
	}
	return nil
}

// validReadmeValue implements validators.ValidateStringFunc.
func validReadmeValue(s string) error {
	if diff, err := validation.ValidateReadme(s); err != nil {
		return fmt.Errorf("readme is invalid: %w. diff: %s", err, diff)
	}
	return nil
}

// validDescriptionValue implements validators.ValidateStringFunc.
func validDescriptionValue(s string) error {
	if err := validation.ValidateDescription(s); err != nil {
		return fmt.Errorf("description is invalid: %w", err)
	}
	return nil
}

// ImportState imports resources by ID into the current Terraform state.
func (r *imageRepoResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// ModifyPlan warns when a plan deletes the repo, either by destroying it or by
// replacing it after a parent_id change: that the apply will fail while
// deletion_protection is true or null, or that deletion is permanent once it
// is false. Enforcement happens in Delete; warnings here are plan-time UX only.
func (r *imageRepoResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	// Creates never delete anything.
	if req.State.Raw.IsNull() {
		return
	}

	var state imageRepoResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	action := "destroys"
	reprotected := false
	if !req.Plan.Raw.IsNull() {
		var plan imageRepoResourceModel
		resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
		if resp.Diagnostics.HasError() {
			return
		}
		// parent_id is the only attribute that forces replacement. The
		// framework does not pass attribute-level RequiresReplace paths to
		// resource-level ModifyPlan, so compare the values directly. Its
		// RequiresReplace is unconditional, so an unknown planned value
		// (for example a parent group created in the same plan) also
		// replaces the repo and gets the same warning.
		if plan.ParentID.Equal(state.ParentID) {
			return
		}
		action = "replaces"
		// Delete reads the flag from state, so turning protection back on
		// in the same apply does not stop this replacement.
		reprotected = protoutil.DefaultBool(plan.DeletionProtection, true)
	}

	if protoutil.DefaultBool(state.DeletionProtection, true) {
		resp.Diagnostics.AddWarning(
			"image repo protected from deletion",
			fmt.Sprintf("This plan %s image repo %q, but deletion_protection is unset or true, so the apply will fail. To delete this repo, apply deletion_protection = false first.", action, state.ID.ValueString()),
		)
		return
	}
	detail := fmt.Sprintf("This plan %s image repo %q, which permanently deletes it and its tags from the Chainguard registry.", action, state.ID.ValueString())
	if reprotected {
		detail += " deletion_protection is read from Terraform state, so turning it back on in this same apply does not stop the deletion. To keep the repo, apply deletion_protection = true before changing parent_id."
	}
	resp.Diagnostics.AddWarning("image repo deletion is permanent", detail)
}

// repoLocks provides per-key locking so that operations on different repos
// can proceed concurrently while operations on the same repo are serialized.
var repoLocks = struct {
	sync.Mutex
	refs map[string]*repoLock
}{refs: make(map[string]*repoLock)}

type repoLock struct {
	sync.Mutex
	refCount int
}

// lockRepo acquires a per-key lock and returns an unlock function.
// Different keys can proceed concurrently; the same key serializes.
func lockRepo(key string) func() {
	repoLocks.Lock()
	rl, ok := repoLocks.refs[key]
	if !ok {
		rl = &repoLock{}
		repoLocks.refs[key] = rl
	}
	rl.refCount++
	repoLocks.Unlock()

	rl.Lock()
	return func() {
		rl.Unlock()
		repoLocks.Lock()
		rl.refCount--
		if rl.refCount == 0 {
			delete(repoLocks.refs, key)
		}
		repoLocks.Unlock()
	}
}

// Create creates the resource and sets the initial Terraform state.
func (r *imageRepoResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	// Read the plan data into the resource model.
	var plan imageRepoResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Info(ctx, fmt.Sprintf("create image repo request: name=%s, parent_id=%s", plan.Name, plan.ParentID))

	// Lock to prevent concurrent creation of the same repo.
	unlock := lockRepo(plan.ParentID.ValueString() + "/" + plan.Name.ValueString())
	defer unlock()

	var sc *registry.SyncConfig
	// Skip sync_config during acceptance tests to avoid permission issues
	if !plan.SyncConfig.IsNull() && !r.prov.testing {
		var cfg syncConfig
		resp.Diagnostics.Append(plan.SyncConfig.As(ctx, &cfg, basetypes.ObjectAsOptions{})...)
		if resp.Diagnostics.HasError() {
			return
		}
		var expiration *timestamppb.Timestamp
		if !cfg.Expiration.IsNull() && cfg.Expiration.ValueString() != "" {
			ts, err := time.Parse(time.RFC3339, cfg.Expiration.ValueString())
			if err != nil {
				resp.Diagnostics.Append(errorToDiagnostic(err, "failed to parse timestamp"))
				if resp.Diagnostics.HasError() {
					return
				}
			}
			expiration = timestamppb.New(ts)
		}
		sc = &registry.SyncConfig{
			Source:      cfg.Source.ValueString(),
			Expiration:  expiration,
			Amazon:      cfg.Amazon.ValueString(),
			Google:      cfg.Google.ValueString(),
			Azure:       cfg.Azure.ValueString(),
			ApkoOverlay: cfg.ApkoOverlay.ValueString(),
			// UniqueTags is computed (read-only), don't send to API
		}
		// Only set grace_period if provided by user
		if !cfg.GracePeriod.IsNull() {
			sc.GracePeriod = cfg.GracePeriod.ValueBool()
		}
	}

	bundles := make([]string, 0, len(plan.Bundles.Elements()))
	resp.Diagnostics.Append(plan.Bundles.ElementsAs(ctx, &bundles, false /* allowUnhandled */)...)
	if resp.Diagnostics.HasError() {
		return
	}

	aliases := make([]string, 0, len(plan.Aliases.Elements()))
	resp.Diagnostics.Append(plan.Aliases.ElementsAs(ctx, &aliases, false /* allowUnhandled */)...)
	if resp.Diagnostics.HasError() {
		return
	}

	activeTags := make([]string, 0, len(plan.ActiveTags.Elements()))
	resp.Diagnostics.Append(plan.ActiveTags.ElementsAs(ctx, &activeTags, false /* allowUnhandled */)...)
	if resp.Diagnostics.HasError() {
		return
	}

	repo, err := r.prov.client.Registry().Registry().CreateRepo(ctx, &registry.CreateRepoRequest{
		ParentId: plan.ParentID.ValueString(),
		Repo: &registry.Repo{
			Name:        plan.Name.ValueString(),
			Bundles:     bundles,
			Readme:      plan.Readme.ValueString(),
			SyncConfig:  sc,
			CatalogTier: registry.CatalogTier(registry.CatalogTier_value[plan.Tier.ValueString()]),
			Aliases:     aliases,
			ActiveTags:  activeTags,
			Description: plan.Description.ValueString(),
		},
	})
	if err != nil {
		resp.Diagnostics.Append(errorToDiagnostic(err, "failed to create image repo"))
		return
	}

	// Save repo details in the state.
	plan.ID = types.StringValue(repo.Id)
	if repo.CreateTime != nil {
		plan.CreateTime = types.StringValue(repo.CreateTime.AsTime().Format(time.RFC3339))
	} else {
		plan.CreateTime = types.StringNull()
	}

	// Populate computed sync_config fields from API response
	if repo.SyncConfig != nil && !plan.SyncConfig.IsNull() {
		var cfg syncConfig
		if diags := plan.SyncConfig.As(ctx, &cfg, basetypes.ObjectAsOptions{}); diags.HasError() {
			resp.Diagnostics.Append(diags...)
			return
		}
		// Populate computed fields from API response
		if repo.SyncConfig.Expiration != nil && !repo.SyncConfig.Expiration.AsTime().IsZero() {
			cfg.Expiration = types.StringValue(repo.SyncConfig.Expiration.AsTime().Format(time.RFC3339))
		}
		cfg.UniqueTags = types.BoolValue(repo.SyncConfig.UniqueTags)
		cfg.GracePeriod = types.BoolValue(repo.SyncConfig.GracePeriod)

		if objVal, diags := types.ObjectValueFrom(ctx, plan.SyncConfig.AttributeTypes(ctx), cfg); diags.HasError() {
			resp.Diagnostics.Append(diags...)
			return
		} else {
			plan.SyncConfig = objVal
		}
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Read refreshes the Terraform state with the latest data.
func (r *imageRepoResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	// Read the current state into the resource model.
	var state imageRepoResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Info(ctx, fmt.Sprintf("read image repo request: %s", state.ID))

	// Lock to prevent concurrent operations on the same repo.
	unlock := lockRepo(state.ID.ValueString())
	defer unlock()

	// Query for the repo to update state
	id := state.ID.ValueString()
	repoList, err := retryRead(ctx, "list image repos", r.prov.client.Registry().Registry().ListRepos, &registry.RepoFilter{
		Id: id,
	})
	if err != nil {
		resp.Diagnostics.Append(errorToDiagnostic(err, "failed to list image repos"))
		return
	}

	switch c := len(repoList.GetItems()); {
	case c == 0:
		// Repo doesn't exist or was deleted outside TF
		resp.State.RemoveResource(ctx)
		return
	case c > 1:
		resp.Diagnostics.AddError("internal error", fmt.Sprintf("fatal data corruption: id %s matched more than one image repo", id))
		return
	}

	// Update the state with values returned from the API.
	repo := repoList.GetItems()[0]
	state.ID = types.StringValue(repo.Id)
	state.ParentID = types.StringValue(uidp.Parent(repo.Id))
	state.Name = types.StringValue(repo.Name)
	if repo.CreateTime != nil {
		state.CreateTime = types.StringValue(repo.CreateTime.AsTime().Format(time.RFC3339))
	}

	// Only update the state description if it started as non-null or we get it
	// from registry
	if !state.Description.IsNull() || repo.Description != "" {
		state.Description = types.StringValue(repo.Description)
	}

	// Only update the state readme if it started as non-null or we receive a description.
	if !state.Readme.IsNull() || repo.Readme != "" {
		state.Readme = types.StringValue(repo.Readme)
	}

	if !state.Tier.IsNull() || repo.CatalogTier != registry.CatalogTier_UNKNOWN {
		state.Tier = types.StringValue(repo.CatalogTier.String())
	}

	var sc syncConfig
	var diags diag.Diagnostics
	if !state.SyncConfig.IsNull() && repo.SyncConfig != nil {
		if diags = state.SyncConfig.As(ctx, &sc, basetypes.ObjectAsOptions{}); diags.HasError() {
			resp.Diagnostics.Append(diags...)
			return
		}
		// Convert API expiration to string, treating zero time as empty
		apiExpiration := ""
		if repo.SyncConfig.Expiration != nil && !repo.SyncConfig.Expiration.AsTime().IsZero() {
			apiExpiration = repo.SyncConfig.Expiration.AsTime().Format(time.RFC3339)
		}
		update := (sc.Source.ValueString() != repo.SyncConfig.Source) ||
			(sc.Expiration.ValueString() != apiExpiration) ||
			(sc.UniqueTags.ValueBool() != repo.SyncConfig.UniqueTags) ||
			(sc.GracePeriod.ValueBool() != repo.SyncConfig.GracePeriod)

		if update {
			// Don't overwrite Source - preserve user's input (friendly names like "nginx")
			// The API accepts both friendly names and UIDPs, and we should maintain what
			// the user declared in their config, not what the API returns internally.
			if apiExpiration != "" {
				sc.Expiration = types.StringValue(apiExpiration)
			} else {
				sc.Expiration = types.StringNull()
			}
			sc.UniqueTags = types.BoolValue(repo.SyncConfig.UniqueTags)
			sc.GracePeriod = types.BoolValue(repo.SyncConfig.GracePeriod)
			state.SyncConfig, diags = types.ObjectValueFrom(ctx, state.SyncConfig.AttributeTypes(ctx), sc)
			resp.Diagnostics.Append(diags...)
		}
	}

	// Only update Bundles if it was originally set or API returns non-empty
	if !state.Bundles.IsNull() || len(repo.Bundles) > 0 {
		state.Bundles, diags = types.ListValueFrom(ctx, types.StringType, repo.Bundles)
		if diags.HasError() {
			resp.Diagnostics.Append(diags...)
			return
		}
	}

	// Only update Aliases if it was originally set or API returns non-empty
	if !state.Aliases.IsNull() || len(repo.Aliases) > 0 {
		state.Aliases, diags = types.ListValueFrom(ctx, types.StringType, repo.Aliases)
		if diags.HasError() {
			resp.Diagnostics.Append(diags...)
			return
		}
	}

	// Only update ActiveTags if it was originally set or API returns non-empty
	if !state.ActiveTags.IsNull() || len(repo.ActiveTags) > 0 {
		state.ActiveTags, diags = types.ListValueFrom(ctx, types.StringType, repo.ActiveTags)
		if diags.HasError() {
			resp.Diagnostics.Append(diags...)
			return
		}
	}

	// Set state
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update updates the resource and sets the updated Terraform state on success.
func (r *imageRepoResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	// Read the plan into the resource model.
	var data imageRepoResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Also get current state to preserve computed values user didn't change
	var state imageRepoResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Info(ctx, fmt.Sprintf("update image repo request: %s", data.ID))

	// Lock to prevent concurrent operations on the same repo.
	unlock := lockRepo(data.ID.ValueString())
	defer unlock()

	var sc *registry.SyncConfig
	if !data.SyncConfig.IsNull() {
		var cfg syncConfig
		resp.Diagnostics.Append(data.SyncConfig.As(ctx, &cfg, basetypes.ObjectAsOptions{})...)
		if resp.Diagnostics.HasError() {
			return
		}

		// Get current state values to preserve when user doesn't provide new ones
		var stateCfg syncConfig
		if !state.SyncConfig.IsNull() {
			resp.Diagnostics.Append(state.SyncConfig.As(ctx, &stateCfg, basetypes.ObjectAsOptions{})...)
			if resp.Diagnostics.HasError() {
				return
			}
		}

		var expiration *timestamppb.Timestamp
		if !cfg.Expiration.IsNull() && cfg.Expiration.ValueString() != "" {
			// User provided new expiration value
			ts, err := time.Parse(time.RFC3339, cfg.Expiration.ValueString())
			if err != nil {
				resp.Diagnostics.Append(errorToDiagnostic(err, "failed to parse timestamp"))
				if resp.Diagnostics.HasError() {
					return
				}
			}
			expiration = timestamppb.New(ts)
		} else if !stateCfg.Expiration.IsNull() && stateCfg.Expiration.ValueString() != "" {
			// User didn't provide new value, preserve existing from state
			ts, err := time.Parse(time.RFC3339, stateCfg.Expiration.ValueString())
			if err == nil {
				expiration = timestamppb.New(ts)
			}
		}
		sc = &registry.SyncConfig{
			Source:      cfg.Source.ValueString(),
			Expiration:  expiration,
			Amazon:      cfg.Amazon.ValueString(),
			Google:      cfg.Google.ValueString(),
			Azure:       cfg.Azure.ValueString(),
			ApkoOverlay: cfg.ApkoOverlay.ValueString(),
			// UniqueTags is computed (read-only), don't send to API
		}
		// Set grace_period: use user's new value if provided, else preserve from state
		if !cfg.GracePeriod.IsNull() {
			sc.GracePeriod = cfg.GracePeriod.ValueBool()
		} else if !stateCfg.GracePeriod.IsNull() {
			sc.GracePeriod = stateCfg.GracePeriod.ValueBool()
		}
	}

	bundles := make([]string, 0, len(data.Bundles.Elements()))
	resp.Diagnostics.Append(data.Bundles.ElementsAs(ctx, &bundles, false /* allowUnhandled */)...)
	if resp.Diagnostics.HasError() {
		return
	}

	aliases := make([]string, 0, len(data.Aliases.Elements()))
	resp.Diagnostics.Append(data.Aliases.ElementsAs(ctx, &aliases, false /* allowUnhandled */)...)
	if resp.Diagnostics.HasError() {
		return
	}

	activeTags := make([]string, 0, len(data.ActiveTags.Elements()))
	resp.Diagnostics.Append(data.ActiveTags.ElementsAs(ctx, &activeTags, false /* allowUnhandled */)...)
	if resp.Diagnostics.HasError() {
		return
	}

	repo, err := r.prov.client.Registry().Registry().UpdateRepo(ctx, &registry.Repo{
		Id:          data.ID.ValueString(),
		Name:        data.Name.ValueString(),
		Bundles:     bundles,
		Readme:      data.Readme.ValueString(),
		Description: data.Description.ValueString(),
		SyncConfig:  sc,
		CatalogTier: registry.CatalogTier(registry.CatalogTier_value[data.Tier.ValueString()]),
		Aliases:     aliases,
		ActiveTags:  activeTags,
	})
	if err != nil {
		resp.Diagnostics.Append(errorToDiagnostic(err, "failed to update image repo"))
		return
	}

	// Update the state with values returned from the API.
	data.ID = types.StringValue(repo.Id)
	data.Name = types.StringValue(repo.Name)

	// Preserve create_time from prior state (not returned by UpdateRepo).
	data.CreateTime = state.CreateTime

	// Only overwrite readme/tier if the API returns non-empty values.
	// The UpdateRepo response may not echo back all fields.
	if repo.Readme != "" {
		data.Readme = types.StringValue(repo.Readme)
	}
	if !data.Tier.IsNull() || repo.CatalogTier != registry.CatalogTier_UNKNOWN {
		data.Tier = types.StringValue(repo.CatalogTier.String())
	} else {
		data.Tier = types.StringNull()
	}

	// Populate computed sync_config fields from API response
	if repo.SyncConfig != nil && !data.SyncConfig.IsNull() {
		var cfg syncConfig
		if diags := data.SyncConfig.As(ctx, &cfg, basetypes.ObjectAsOptions{}); diags.HasError() {
			resp.Diagnostics.Append(diags...)
			return
		}
		// Populate all computed fields from API response (don't overwrite Source)
		if repo.SyncConfig.Expiration != nil && !repo.SyncConfig.Expiration.AsTime().IsZero() {
			cfg.Expiration = types.StringValue(repo.SyncConfig.Expiration.AsTime().Format(time.RFC3339))
		}
		cfg.UniqueTags = types.BoolValue(repo.SyncConfig.UniqueTags)
		cfg.GracePeriod = types.BoolValue(repo.SyncConfig.GracePeriod)

		if objVal, diags := types.ObjectValueFrom(ctx, data.SyncConfig.AttributeTypes(ctx), cfg); diags.HasError() {
			resp.Diagnostics.Append(diags...)
			return
		} else {
			data.SyncConfig = objVal
		}
	}

	var diags diag.Diagnostics
	// Only overwrite list fields from the API response if it returns non-empty.
	// The UpdateRepo response may not echo back all fields; preserve plan values
	// when the API returns empty to avoid perpetual drift.
	if len(repo.Bundles) > 0 {
		data.Bundles, diags = types.ListValueFrom(ctx, types.StringType, repo.Bundles)
		if diags.HasError() {
			resp.Diagnostics.Append(diags...)
			return
		}
	}

	if len(repo.Aliases) > 0 {
		data.Aliases, diags = types.ListValueFrom(ctx, types.StringType, repo.Aliases)
		if diags.HasError() {
			resp.Diagnostics.Append(diags...)
			return
		}
	}

	if len(repo.ActiveTags) > 0 {
		data.ActiveTags, diags = types.ListValueFrom(ctx, types.StringType, repo.ActiveTags)
		if diags.HasError() {
			resp.Diagnostics.Append(diags...)
			return
		}
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

// Delete deletes the resource and removes the Terraform state on success.
func (r *imageRepoResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	// Read the current state into the resource model.
	var state imageRepoResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()

	// NB: When not set, deletion_protection is treated as true.
	// Erroring here keeps the resource in state; deletion requires two steps:
	// apply deletion_protection = false, then run the destroy again.
	if protoutil.DefaultBool(state.DeletionProtection, true) {
		resp.Diagnostics.AddError(
			"image repo protected from deletion",
			fmt.Sprintf("Image repo %q cannot be deleted because deletion_protection is unset or true. Deleting an image repo permanently removes it and its tags from the Chainguard registry. To delete this repo, apply deletion_protection = false, then run the destroy again.", id),
		)
		return
	}
	tflog.Info(ctx, fmt.Sprintf("delete image repo request: %s", id))

	// Lock to prevent concurrent operations on the same repo.
	unlock := lockRepo(id)
	defer unlock()

	_, err := r.prov.client.Registry().Registry().DeleteRepo(ctx, &registry.DeleteRepoRequest{
		Id: id,
	})
	if err != nil {
		// The repo is already gone, which is the outcome the destroy wanted.
		if status.Code(err) == codes.NotFound {
			tflog.Info(ctx, fmt.Sprintf("image repo %s already deleted", id))
			return
		}
		resp.Diagnostics.Append(errorToDiagnostic(err, fmt.Sprintf("failed to delete image repo %q", id)))
		return
	}
}
