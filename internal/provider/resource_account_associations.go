/*
Copyright 2023 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package provider

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	iamv2 "chainguard.dev/sdk/proto/chainguard/platform/iam/v2beta1"
	"chainguard.dev/sdk/validation"
	"github.com/chainguard-dev/terraform-provider-chainguard/internal/validators"
	"github.com/hashicorp/terraform-plugin-framework-validators/objectvalidator"
)

// Ensure the implementation satisfies the expected interfaces.
var (
	_ resource.Resource                = &accountAssociationsResource{}
	_ resource.ResourceWithConfigure   = &accountAssociationsResource{}
	_ resource.ResourceWithImportState = &accountAssociationsResource{}
)

// NewAccountAssociationsResource is a helper function to simplify the provider implementation.
func NewAccountAssociationsResource() resource.Resource {
	return &accountAssociationsResource{}
}

// accountAssociationsResource is the resource implementation.
type accountAssociationsResource struct {
	managedResource
}

type accountAssociationsResourceModel struct {
	ID                 types.String               `tfsdk:"id"`
	Name               types.String               `tfsdk:"name"`
	Description        types.String               `tfsdk:"description"`
	Group              types.String               `tfsdk:"group"`
	Amazon             types.Object               `tfsdk:"amazon"`
	Google             types.Object               `tfsdk:"google"`
	Azure              types.Object               `tfsdk:"azure"`
	Chainguard         types.Object               `tfsdk:"chainguard"`
	Github             types.Object               `tfsdk:"github"`
	GithubInstallation []*githubInstallationModel `tfsdk:"github_installation"`
}

type amazonAccountModel struct {
	Account types.String `tfsdk:"account"`
}

type chainguardAccountModel struct {
	ServiceBindings types.Map `tfsdk:"service_bindings"`
}

type googleAccountModel struct {
	ProjectID     types.String `tfsdk:"project_id"`
	ProjectNumber types.String `tfsdk:"project_number"`
}

type azureAccountModel struct {
	TenantID  types.String `tfsdk:"tenant_id"`
	ClientIDs types.Map    `tfsdk:"client_ids"`
}

type githubAccountModel struct {
	Host           types.String `tfsdk:"host"`
	AppID          types.Int64  `tfsdk:"app_id"`
	InstallationID types.Int64  `tfsdk:"installation_id"`
	Name           types.String `tfsdk:"name"`
}

type githubInstallationModel struct {
	AppID          types.Int64  `tfsdk:"app_id"`
	InstallationID types.Int64  `tfsdk:"installation_id"`
	Name           types.String `tfsdk:"name"`
}

func (r *accountAssociationsResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.configure(ctx, req, resp)
}

// Metadata returns the resource type name.
func (r *accountAssociationsResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_account_associations"
}

// Schema defines the schema for the resource.
func (r *accountAssociationsResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Account associations for a Chainguard group.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description:   "The id of the account association.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				Description: "Name of the account association.",
				Required:    true,
				Validators:  []validator.String{validators.Name()},
			},
			"description": schema.StringAttribute{
				Description: "Description of the account association.",
				Optional:    true,
			},
			"group": schema.StringAttribute{
				Description:   "The UIDP of the IAM group to associate to cloud accounts.",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{validators.UIDP(false /* allowRootSentinel */)},
			},
		},
		Blocks: map[string]schema.Block{
			"amazon": schema.SingleNestedBlock{
				Description: "Amazon account configuration",
				Validators: []validator.Object{
					objectvalidator.AlsoRequires(
						path.Root("amazon").AtName("account").Expression(),
					),

					// At least one cloud provider block must be defined.
					// However, they are not mutually exclusive.
					objectvalidator.AtLeastOneOf(
						path.MatchRoot("amazon"),
						path.MatchRoot("google"),
						path.MatchRoot("azure"),
						path.MatchRoot("chainguard"),
						path.MatchRoot("github"),
						path.MatchRoot("github_installation"),
					),
				},
				Attributes: map[string]schema.Attribute{
					"account": schema.StringAttribute{
						Description: "AWS account ID",
						Optional:    true, // This attribute is required, but only if the block is defined. See Validators.
						Validators: []validator.String{
							validators.ValidateStringFuncs(validation.ValidateAWSAccount),
						},
					},
				},
			},
			"google": schema.SingleNestedBlock{
				Description: "Google Cloud Platform account association configuration",
				Validators: []validator.Object{
					objectvalidator.AlsoRequires(
						path.Root("google").AtName("project_id").Expression(),
						path.Root("google").AtName("project_number").Expression(),
					),
				},
				Attributes: map[string]schema.Attribute{
					"project_id": schema.StringAttribute{
						Description: "GCP project id",
						Optional:    true,
					},
					"project_number": schema.StringAttribute{
						Description: "GCP project number",
						Optional:    true,
					},
				},
			},
			"chainguard": schema.SingleNestedBlock{
				Description: "Association of Chainguard services to the service principals they should assume when talking to Chainguard APIs.",
				Validators: []validator.Object{
					objectvalidator.AlsoRequires(
						path.Root("chainguard").AtName("service_bindings").Expression(),
					),
				},
				Attributes: map[string]schema.Attribute{
					"service_bindings": schema.MapAttribute{
						Description: "A map of service bindings where the key is the service name and the value is the Id of the service principal identity.",
						ElementType: types.StringType,
						Optional:    true, // This attribute is required, but only if the block is defined. See block level Validators.
						Validators: []validator.Map{
							mapvalidator.ValueStringsAre(validators.UIDP(false /* allowRootSentinel */)),
						},
					},
				},
			},
			"azure": schema.SingleNestedBlock{
				Description: "Azure account association configuration",
				Validators: []validator.Object{
					objectvalidator.AlsoRequires(
						path.Root("azure").AtName("tenant_id").Expression(),
						path.Root("azure").AtName("client_ids").Expression(),
					),
				},
				Attributes: map[string]schema.Attribute{
					"tenant_id": schema.StringAttribute{
						Description: "Azure tenant id",
						Optional:    true,
					},
					"client_ids": schema.MapAttribute{
						ElementType: types.StringType,
						Description: "Azure compoment name to client id mapping",
						Optional:    true,
					},
				},
			},
			"github": schema.SingleNestedBlock{
				DeprecationMessage: "Use github_installation blocks instead. This block supports only a single installation.",
				Description:        "GitHub App installation configuration (deprecated: use github_installation instead).",
				Validators: []validator.Object{
					objectvalidator.AlsoRequires(
						path.Root("github").AtName("app_id").Expression(),
						path.Root("github").AtName("installation_id").Expression(),
					),
					objectvalidator.ConflictsWith(
						path.MatchRoot("github_installation"),
					),
				},
				Attributes: map[string]schema.Attribute{
					"host": schema.StringAttribute{
						Description:        "Deprecated: no longer populated by the API.",
						DeprecationMessage: "This field is no longer populated and will be removed in a future version.",
						Computed:           true,
						PlanModifiers:      []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
					},
					"app_id": schema.Int64Attribute{
						Description:   "GitHub App ID.",
						Optional:      true,
						Computed:      true,
						PlanModifiers: []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
					},
					"installation_id": schema.Int64Attribute{
						Description: "GitHub App Installation ID.",
						Optional:    true,
					},
					"name": schema.StringAttribute{
						Description: "GitHub user/org name the installation is installed on.",
						Optional:    true,
					},
				},
			},
			"github_installation": schema.ListNestedBlock{
				Description: "GitHub App installation associations. Each block associates one (app_id, installation_id) pair with this group. Supports multiple installations.",
				NestedObject: schema.NestedBlockObject{
					Attributes: map[string]schema.Attribute{
						"app_id": schema.Int64Attribute{
							Description: "GitHub App ID.",
							Required:    true,
						},
						"installation_id": schema.Int64Attribute{
							Description: "GitHub App Installation ID.",
							Required:    true,
						},
						"name": schema.StringAttribute{
							Description: "GitHub user/org name the installation is installed on.",
							Optional:    true,
						},
					},
				},
			},
		},
	}
}

// ImportState imports resources by ID into the current Terraform state.
func (r *accountAssociationsResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

func populateAccountAssociation(ctx context.Context, m accountAssociationsResourceModel) (*iamv2.AccountAssociation, diag.Diagnostics) {
	assoc := &iamv2.AccountAssociation{
		Name:        m.Name.ValueString(),
		Description: m.Description.ValueString(),
	}

	var diags diag.Diagnostics
	if !m.Amazon.IsNull() {
		var am amazonAccountModel
		if diags = m.Amazon.As(ctx, &am, basetypes.ObjectAsOptions{}); diags.HasError() {
			return nil, diags
		}

		assoc.Amazon = &iamv2.AccountAssociation_Amazon{
			Account: am.Account.ValueString(),
		}
	}

	if !m.Chainguard.IsNull() {
		var cm chainguardAccountModel
		if diags = m.Chainguard.As(ctx, &cm, basetypes.ObjectAsOptions{}); diags.HasError() {
			return nil, diags
		}

		sb := make(map[string]string, len(cm.ServiceBindings.Elements()))
		if diags = cm.ServiceBindings.ElementsAs(ctx, &sb, false /* allowUnhandled */); diags.HasError() {
			return nil, diags
		}

		assoc.Chainguard = &iamv2.AccountAssociation_Chainguard{
			ServiceBindings: sb,
		}
	}

	if !m.Google.IsNull() {
		var gm googleAccountModel
		if diags = m.Google.As(ctx, &gm, basetypes.ObjectAsOptions{}); diags.HasError() {
			return nil, diags
		}

		assoc.Google = &iamv2.AccountAssociation_Google{
			ProjectId:     gm.ProjectID.ValueString(),
			ProjectNumber: gm.ProjectNumber.ValueString(),
		}
	}

	if !m.Github.IsNull() {
		var gm githubAccountModel
		if diags = m.Github.As(ctx, &gm, basetypes.ObjectAsOptions{}); diags.HasError() {
			return nil, diags
		}
		if gm.AppID.IsNull() || gm.AppID.IsUnknown() {
			diags.AddError("missing app_id",
				"The github block now requires app_id. Set it to the GitHub App ID, or migrate to github_installation blocks.")
			return nil, diags
		}
		assoc.Github = &iamv2.AccountAssociation_GitHub{
			AppInstallations: map[int64]*iamv2.AccountAssociation_GitHubAppInstallations{
				gm.AppID.ValueInt64(): {
					Installations: []*iamv2.AccountAssociation_GitHubInstallation{{
						InstallationId: gm.InstallationID.ValueInt64(),
						Name:           gm.Name.ValueString(),
					}},
				},
			},
		}
	}

	if len(m.GithubInstallation) > 0 {
		appInstalls := make(map[int64]*iamv2.AccountAssociation_GitHubAppInstallations, len(m.GithubInstallation))
		for _, gh := range m.GithubInstallation {
			appID := gh.AppID.ValueInt64()
			if appInstalls[appID] == nil {
				appInstalls[appID] = &iamv2.AccountAssociation_GitHubAppInstallations{}
			}
			appInstalls[appID].Installations = append(appInstalls[appID].Installations, &iamv2.AccountAssociation_GitHubInstallation{
				InstallationId: gh.InstallationID.ValueInt64(),
				Name:           gh.Name.ValueString(),
			})
		}
		assoc.Github = &iamv2.AccountAssociation_GitHub{
			AppInstallations: appInstalls,
		}
	}

	if !m.Azure.IsNull() {
		var am azureAccountModel
		if diags = m.Azure.As(ctx, &am, basetypes.ObjectAsOptions{}); diags.HasError() {
			return nil, diags
		}
		m := map[string]string{}
		diags := am.ClientIDs.ElementsAs(ctx, &m, false)
		if diags.HasError() {
			return nil, diags
		}
		assoc.Azure = &iamv2.AccountAssociation_Azure{
			TenantId:  am.TenantID.ValueString(),
			ClientIds: m,
		}
	}

	return assoc, nil
}

// Create creates the resource and sets the initial Terraform state.
func (r *accountAssociationsResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	// Read the plan data into the resource model.
	var plan accountAssociationsResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Info(ctx, fmt.Sprintf("create account association request: group=%s, amazon=%t, google=%t, chainguard=%t", plan.Group, !plan.Google.IsNull(), !plan.Amazon.IsNull(), !plan.Chainguard.IsNull()))

	assoc, diags := populateAccountAssociation(ctx, plan)
	if diags.HasError() {
		resp.Diagnostics.Append(diags...)
		return
	}

	// Retry on PermissionDenied to handle eventual consistency when the
	// parent group was just created in the same apply.
	created, err := retryOnPermissionDenied(ctx, func() (*iamv2.AccountAssociation, error) {
		return r.prov.clientV2.IAM().AccountAssociationsService().CreateAccountAssociation(ctx, &iamv2.CreateAccountAssociationRequest{
			Parent:             plan.Group.ValueString(),
			AccountAssociation: assoc,
		})
	})
	if err != nil {
		resp.Diagnostics.Append(errorToDiagnostic(err, "failed to create account association"))
		return
	}

	// Save account association details in the state.
	plan.ID = types.StringValue(created.GetUid())
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Read refreshes the Terraform state with the latest data.
func (r *accountAssociationsResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	// Read the current state into the resource model.
	var state accountAssociationsResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Account associations don't have a UIDP since only one is allowed per group.
	// The state ID == group UIDP for this account association.
	id := state.ID.ValueString()
	tflog.Info(ctx, fmt.Sprintf("read account association request for group: %s", id))

	assoc, err := retryRead(ctx, "get account association", r.prov.clientV2.IAM().AccountAssociationsService().GetAccountAssociation, &iamv2.GetAccountAssociationRequest{
		Uid: id,
	})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			// Account association was deleted outside TF, remove from state
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.Append(errorToDiagnostic(err, "failed to get account association"))
		return
	}

	// Only update the state model if there are differences returned from the API
	// to prevent Terraform reporting extraneous drift.
	if state.Name.ValueString() != assoc.Name {
		state.Name = types.StringValue(assoc.Name)
	}
	if state.Description.ValueString() != assoc.Description {
		state.Description = types.StringValue(assoc.Description)
	}
	// In v2beta1, AccountAssociation.Uid IS the parent group UIDP
	// (one association per group, keyed by group).
	if state.Group.ValueString() != assoc.GetUid() {
		state.Group = types.StringValue(assoc.GetUid())
	}

	var diags diag.Diagnostics
	if assoc.Amazon != nil {
		var am amazonAccountModel
		update := true
		if !state.Amazon.IsNull() {
			if diags = state.Amazon.As(ctx, &am, basetypes.ObjectAsOptions{}); diags.HasError() {
				resp.Diagnostics.Append(diags...)
				return
			}
			update = am.Account.ValueString() != assoc.Amazon.Account
		}

		if update {
			am.Account = types.StringValue(assoc.Amazon.Account)
			state.Amazon, diags = types.ObjectValueFrom(ctx, state.Amazon.AttributeTypes(ctx), am)
			resp.Diagnostics.Append(diags...)
		}
	} else if !state.Amazon.IsNull() {
		state.Amazon = types.ObjectNull(state.Amazon.AttributeTypes(ctx))
	}

	if assoc.Chainguard != nil {
		var cm chainguardAccountModel
		update := true
		if !state.Chainguard.IsNull() {
			if diags = state.Chainguard.As(ctx, &cm, basetypes.ObjectAsOptions{}); diags.HasError() {
				resp.Diagnostics.Append(diags...)
				return
			}

			update = !compareMaps(assoc.Chainguard.ServiceBindings, cm.ServiceBindings)
		}

		if update {
			cm.ServiceBindings, diags = types.MapValueFrom(ctx, types.StringType, assoc.Chainguard.ServiceBindings)
			resp.Diagnostics.Append(diags...)

			state.Chainguard, diags = types.ObjectValueFrom(ctx, state.Chainguard.AttributeTypes(ctx), cm)
			resp.Diagnostics.Append(diags...)
		}
	} else if !state.Chainguard.IsNull() {
		state.Chainguard = types.ObjectNull(state.Chainguard.AttributeTypes(ctx))
	}

	if assoc.Google != nil {
		var gm googleAccountModel
		update := true
		if !state.Google.IsNull() {
			if diags = state.Google.As(ctx, &gm, basetypes.ObjectAsOptions{}); diags.HasError() {
				resp.Diagnostics.Append(diags...)
				return
			}
			update = (gm.ProjectID.ValueString() != assoc.Google.ProjectId) || (gm.ProjectNumber.ValueString() != assoc.Google.ProjectNumber)
		}

		if update {
			gm.ProjectID = types.StringValue(assoc.Google.ProjectId)
			gm.ProjectNumber = types.StringValue(assoc.Google.ProjectNumber)
			state.Google, diags = types.ObjectValueFrom(ctx, state.Google.AttributeTypes(ctx), gm)
			resp.Diagnostics.Append(diags...)
		}
	} else if !state.Google.IsNull() {
		state.Google = types.ObjectNull(state.Google.AttributeTypes(ctx))
	}

	if assoc.Azure != nil {
		var am azureAccountModel
		update := true
		if !state.Azure.IsNull() {
			if diags = state.Azure.As(ctx, &am, basetypes.ObjectAsOptions{}); diags.HasError() {
				resp.Diagnostics.Append(diags...)
				return
			}
			update = (am.TenantID.ValueString() != assoc.Azure.TenantId) || !compareMaps(assoc.Azure.ClientIds, am.ClientIDs)
		}

		if update {
			am.TenantID = types.StringValue(assoc.Azure.TenantId)
			am.ClientIDs, diags = types.MapValueFrom(ctx, types.StringType, assoc.Azure.ClientIds)
			resp.Diagnostics.Append(diags...)
			state.Azure, diags = types.ObjectValueFrom(ctx, state.Azure.AttributeTypes(ctx), am)
			resp.Diagnostics.Append(diags...)
		}
	} else if !state.Azure.IsNull() {
		state.Azure = types.ObjectNull(state.Azure.AttributeTypes(ctx))
	}

	if assoc.Github != nil {
		sortedAppIDs := slices.Sorted(maps.Keys(assoc.Github.GetAppInstallations()))
		if !state.Github.IsNull() {
			// Deprecated path: flatten to the first installation for backwards compat.
			found := false
		outer:
			for _, appID := range sortedAppIDs {
				for _, inst := range assoc.Github.GetAppInstallations()[appID].GetInstallations() {
					gm := githubAccountModel{
						Host:           types.StringValue(""),
						AppID:          types.Int64Value(appID),
						InstallationID: types.Int64Value(inst.GetInstallationId()),
						Name:           types.StringValue(inst.GetName()),
					}
					state.Github, diags = types.ObjectValueFrom(ctx, state.Github.AttributeTypes(ctx), gm)
					resp.Diagnostics.Append(diags...)
					found = true
					break outer
				}
			}
			if !found {
				state.Github = types.ObjectNull(state.Github.AttributeTypes(ctx))
			}
		} else {
			state.GithubInstallation = nil
			for _, appID := range sortedAppIDs {
				for _, inst := range assoc.Github.GetAppInstallations()[appID].GetInstallations() {
					state.GithubInstallation = append(state.GithubInstallation, &githubInstallationModel{
						AppID:          types.Int64Value(appID),
						InstallationID: types.Int64Value(inst.GetInstallationId()),
						Name:           types.StringValue(inst.GetName()),
					})
				}
			}
		}
	} else {
		if !state.Github.IsNull() {
			state.Github = types.ObjectNull(state.Github.AttributeTypes(ctx))
		}
		state.GithubInstallation = nil
	}

	if resp.Diagnostics.HasError() {
		return
	}

	// Set state
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func compareMaps(a map[string]string, b types.Map) bool {
	bmap := b.Elements()
	if len(a) != len(bmap) {
		return false
	}
	for k, v := range a {
		bVal, ok := bmap[k]
		if !ok {
			return false
		}
		s, _ := bVal.(types.String)
		if s.ValueString() != v {
			return false
		}
	}
	return true
}

// Update updates the resource and sets the updated Terraform state on success.
func (r *accountAssociationsResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state types.Object
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	var data accountAssociationsResourceModel
	resp.Diagnostics.Append(plan.As(ctx, &data, basetypes.ObjectAsOptions{})...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Only write fields changed by this plan, preserving independently managed
	// associations and changes made after Terraform refreshed the state.
	planned, previous := plan.Attributes(), state.Attributes()
	paths := make([]string, 0, 7)
	for _, field := range []string{"name", "description", "amazon", "google", "azure", "chainguard", "github", "github_installation"} {
		if planned[field].Equal(previous[field]) {
			continue
		}
		if field == "github_installation" {
			field = "github"
		}
		if !slices.Contains(paths, field) {
			paths = append(paths, field)
		}
	}
	if len(paths) == 0 {
		resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
		return
	}
	tflog.Info(ctx, fmt.Sprintf("update account association request: group=%s, amazon=%t, google=%t, chainguard=%t", data.Group, !data.Google.IsNull(), !data.Amazon.IsNull(), !data.Chainguard.IsNull()))

	assoc, diags := populateAccountAssociation(ctx, data)
	if diags.HasError() {
		resp.Diagnostics.Append(diags...)
		return
	}

	assoc.Uid = data.ID.ValueString()
	_, err := r.prov.clientV2.IAM().AccountAssociationsService().UpdateAccountAssociation(ctx, &iamv2.UpdateAccountAssociationRequest{
		AccountAssociation: assoc,
		UpdateMask:         &fieldmaskpb.FieldMask{Paths: paths},
	})
	if err != nil {
		resp.Diagnostics.Append(errorToDiagnostic(err, "failed to update account associations"))
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

// Delete deletes the resource and removes the Terraform state on success.
func (r *accountAssociationsResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	// Read the current state into the resource model.
	var state accountAssociationsResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	tflog.Info(ctx, fmt.Sprintf("delete account associations request for group: %s", id))

	_, err := r.prov.clientV2.IAM().AccountAssociationsService().DeleteAccountAssociation(ctx, &iamv2.DeleteAccountAssociationRequest{
		Uid: id,
	})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return
		}
		resp.Diagnostics.Append(errorToDiagnostic(err, fmt.Sprintf("failed to delete account associations for group %q", id)))
	}
}
