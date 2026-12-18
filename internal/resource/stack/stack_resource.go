// ABOUTME: Implements the zenfra_stack Terraform resource with full CRUD lifecycle.
// ABOUTME: Manages stacks with nested source (raw_git/vcs), IAC config and labels.
package stack

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/zenfra/terraform-provider-zenfra/internal/labelset"
	"github.com/zenfra/terraform-provider-zenfra/internal/validate"
	"github.com/zenfra/terraform-provider-zenfra/internal/zenfraclient"
)

// Ensure the implementation satisfies the expected interfaces.
var (
	_ resource.Resource                = &StackResource{}
	_ resource.ResourceWithImportState = &StackResource{}
)

// NewStackResource is a helper function to simplify the provider implementation.
func NewStackResource() resource.Resource {
	return &StackResource{}
}

// stackClient is every API call the resource makes, so Create's mismatch and
// cleanup branches are testable without a live server. *zenfraclient.Client
// satisfies it unchanged.
type stackClient interface {
	CreateStack(ctx context.Context, req zenfraclient.CreateStackRequest) (*zenfraclient.Stack, error)
	GetStack(ctx context.Context, id string) (*zenfraclient.Stack, error)
	UpdateStack(ctx context.Context, id string, req zenfraclient.UpdateStackRequest) (*zenfraclient.Stack, error)
	SetStackSource(ctx context.Context, id string, source zenfraclient.StackSource) error
	DeleteStack(ctx context.Context, id string) error
}

// StackResource is the resource implementation.
type StackResource struct {
	client stackClient
}

// Metadata returns the resource type name.
func (r *StackResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_stack"
}

// Schema defines the schema for the resource.
func (r *StackResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Manages a Zenfra stack with IaC configuration and source.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description: "The unique identifier of the stack.",
				Computed:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"organization_id": schema.StringAttribute{
				Description: "The organization ID this stack belongs to.",
				Computed:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"space_id": schema.StringAttribute{
				Description: "The space ID this stack belongs to.",
				Required:    true,
			},
			"name": schema.StringAttribute{
				Description: "The name of the stack.",
				Required:    true,
			},
			"worker_pool_id": schema.StringAttribute{
				Description: "Optional worker pool ID for executing runs.",
				Optional:    true,
			},
			"allow_public_pool": schema.BoolAttribute{
				Description: "Whether to allow using the public worker pool. Defaults to false.",
				Optional:    true,
				Computed:    true,
				PlanModifiers: []planmodifier.Bool{
					boolplanmodifier.UseStateForUnknown(),
				},
			},
			"state_management": schema.StringAttribute{
				Description: "Who owns this stack's Terraform state: \"managed\" (default, Zenfra " +
					"stores it) or \"external\" (your own backend block in the source). Set at " +
					"creation only; changing it is refused. Requires a worker advertising the " +
					"external-state-v1 capability.",
				Optional:   true,
				Computed:   true,
				Validators: []validator.String{stateManagementValidator{}},
				PlanModifiers: []planmodifier.String{
					// UseNonNullStateForUnknown, not UseStateForUnknown: state
					// written before this attribute existed decodes as null, and
					// UseStateForUnknown would copy that null into the plan, so an
					// apply that reads back the real mode fails as an inconsistent
					// result. Leaving it unknown lets the apply fill it in. Both
					// are no-ops on create, where there is no prior state.
					stringplanmodifier.UseNonNullStateForUnknown(),
					stateManagementGuard{},
				},
			},
			"iac": schema.SingleNestedAttribute{
				Description: "Infrastructure as Code configuration.",
				Required:    true,
				Attributes: map[string]schema.Attribute{
					"engine": schema.StringAttribute{
						Description: "IaC engine (e.g., 'terraform', 'opentofu').",
						Required:    true,
					},
					"version": schema.StringAttribute{
						Description: "IaC engine version.",
						Required:    true,
					},
				},
			},
			"source": schema.SingleNestedAttribute{
				Description: "Stack source configuration (raw_git or vcs). Changing `type` replaces the stack. " +
					"Any other source change is made in place and needs Write on the stack's space, or Admin " +
					"when `name`, `worker_pool_id`, `allow_public_pool`, `iac` or `labels` change in the same apply.",
				Required:    true,
				Attributes: map[string]schema.Attribute{
					"type": schema.StringAttribute{
						Description: "Source type: 'raw_git' or 'vcs'.",
						Required:    true,
						PlanModifiers: []planmodifier.String{
							stringplanmodifier.RequiresReplace(),
						},
					},
					"raw_git": schema.SingleNestedAttribute{
						Description: "Raw HTTPS git source configuration.",
						Optional:    true,
						Attributes: map[string]schema.Attribute{
							"url": schema.StringAttribute{
								Description: "Git repository HTTPS URL.",
								Required:    true,
							},
							"ref": schema.SingleNestedAttribute{
								Description: "Git reference (branch, tag, or commit).",
								Required:    true,
								Attributes: map[string]schema.Attribute{
									"type": schema.StringAttribute{
										Description: "Reference type: 'branch', 'tag', or 'commit'.",
										Required:    true,
									},
									"name": schema.StringAttribute{
										Description: "Reference name (branch name, tag name, or commit SHA).",
										Required:    true,
									},
								},
							},
							"path": schema.StringAttribute{
								Description: "Optional path within the repository.",
								Optional:    true,
							},
						},
					},
					"vcs": schema.SingleNestedAttribute{
						Description: "VCS integration-backed source configuration.",
						Optional:    true,
						Attributes: map[string]schema.Attribute{
							"provider": schema.StringAttribute{
								Description: "VCS provider: 'github' or 'gitlab'.",
								Required:    true,
							},
							"integration_id": schema.StringAttribute{
								Description: "VCS integration ID.",
								Required:    true,
							},
							"repository_id": schema.StringAttribute{
								Description: "Repository identifier.",
								Required:    true,
							},
							"ref": schema.SingleNestedAttribute{
								Description: "Git reference (branch, tag, or commit).",
								Required:    true,
								Attributes: map[string]schema.Attribute{
									"type": schema.StringAttribute{
										Description: "Reference type: 'branch', 'tag', or 'commit'.",
										Required:    true,
									},
									"name": schema.StringAttribute{
										Description: "Reference name (branch name, tag name, or commit SHA).",
										Required:    true,
									},
								},
							},
							"path": schema.StringAttribute{
								Description: "Optional path within the repository.",
								Optional:    true,
							},
						},
					},
				},
			},
			"labels": schema.SetAttribute{
				Description: "Labels on the stack. A configuration bundle whose auto_attach_labels share a label with the stack " +
					"attaches to it automatically. Lowercase a-z, 0-9, '.', '_' and '-', 1-63 characters starting with a letter " +
					"or digit, at most 20. Terraform owns the whole set: omitting the attribute means no labels, and labels " +
					"added outside Terraform are removed on the next apply.",
				Optional:    true,
				ElementType: types.StringType,
				Validators:  []validator.Set{validate.Labels()},
			},
			"created_at": schema.StringAttribute{
				Description: "Timestamp when the stack was created.",
				Computed:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"updated_at": schema.StringAttribute{
				Description: "Timestamp when the stack was last updated.",
				Computed:    true,
			},
			"created_by": schema.StringAttribute{
				Description: "User who created the stack.",
				Computed:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"updated_by": schema.StringAttribute{
				Description: "User who last updated the stack.",
				Computed:    true,
			},
		},
	}
}

// Configure adds the provider configured client to the resource.
func (r *StackResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}

	client, ok := req.ProviderData.(*zenfraclient.Client)
	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected Resource Configure Type",
			fmt.Sprintf("Expected *zenfraclient.Client, got: %T. Please report this issue to the provider developers.", req.ProviderData),
		)
		return
	}

	r.client = client
}

// Create creates the resource and sets the initial Terraform state.
func (r *StackResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan StackModel
	diags := req.Plan.Get(ctx, &plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Extract IAC configuration
	var iacModel IACModel
	diags = plan.IAC.As(ctx, &iacModel, basetypes.ObjectAsOptions{})
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Extract source configuration
	var sourceModel SourceModel
	diags = plan.Source.As(ctx, &sourceModel, basetypes.ObjectAsOptions{})
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	source, diags := buildSourceFromModel(ctx, &sourceModel)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// The plan value is unknown for an omitted Optional+Computed attribute on
	// create, so the configuration is the only honest source of intent.
	var config StackModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}

	stateBlock, stateDiags := stateManagementForCreate(path.Root("state_management"), config.StateManagement)
	resp.Diagnostics.Append(stateDiags...)
	if resp.Diagnostics.HasError() {
		return // refuse before the POST: nothing must be created
	}
	requested := requestedEffectiveMode(config.StateManagement)

	// Build create request
	createReq := zenfraclient.CreateStackRequest{
		SpaceID:         plan.SpaceID.ValueString(),
		Name:            plan.Name.ValueString(),
		AllowPublicPool: plan.AllowPublicPool.ValueBool(),
		IAC: zenfraclient.IACConfig{
			Engine:  iacModel.Engine.ValueString(),
			Version: iacModel.Version.ValueString(),
		},
		Source:          *source,
		StateManagement: stateBlock,
	}

	if !plan.WorkerPoolID.IsNull() {
		poolID := plan.WorkerPoolID.ValueString()
		createReq.WorkerPoolID = &poolID
	}

	labels, diags := labelset.ToAPI(ctx, plan.Labels)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if len(labels) > 0 {
		createReq.Labels = labels
	}

	// Create the stack
	stack, err := r.client.CreateStack(ctx, createReq)
	if err != nil {
		resp.Diagnostics.AddError(
			"Error Creating Stack",
			fmt.Sprintf("Could not create stack: %s", err.Error()),
		)
		return
	}

	if handleCreatedMode(ctx, r.client, stack, requested, plan.Labels, resp) {
		return
	}

	// Map response to state
	state, diags := mapStackToState(ctx, stack, plan.Labels)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	diags = resp.State.Set(ctx, state)
	resp.Diagnostics.Append(diags...)
}

// Read refreshes the Terraform state with the latest data.
func (r *StackResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state StackModel
	diags := req.State.Get(ctx, &state)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Get the stack from the API
	stack, err := r.client.GetStack(ctx, state.ID.ValueString())
	if err != nil {
		if zenfraclient.IsNotFound(err) {
			// Stack no longer exists, remove from state
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError(
			"Error Reading Stack",
			fmt.Sprintf("Could not read stack ID %s: %s", state.ID.ValueString(), err.Error()),
		)
		return
	}

	// Map response to state
	newState, diags := mapStackToState(ctx, stack, state.Labels)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	diags = resp.State.Set(ctx, newState)
	resp.Diagnostics.Append(diags...)
}

// Update updates the resource and sets the updated Terraform state on success.
//
//nolint:gocognit,gocyclo // Terraform CRUD with source and base field updates
func (r *StackResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state StackModel
	diags := req.Plan.Get(ctx, &plan)
	resp.Diagnostics.Append(diags...)
	diags = req.State.Get(ctx, &state)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()

	// Build every request value before the first network call, so a decode
	// error makes no write.
	var source *zenfraclient.StackSource
	sourceChanged := !plan.Source.Equal(state.Source)
	if sourceChanged {
		var sourceModel SourceModel
		diags = plan.Source.As(ctx, &sourceModel, basetypes.ObjectAsOptions{})
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}

		source, diags = buildSourceFromModel(ctx, &sourceModel)
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	// Build update request for changed base fields
	updateReq := zenfraclient.UpdateStackRequest{}
	hasChanges := false

	if !plan.Name.Equal(state.Name) {
		name := plan.Name.ValueString()
		updateReq.Name = &name
		hasChanges = true
	}

	if !plan.WorkerPoolID.Equal(state.WorkerPoolID) {
		if !plan.WorkerPoolID.IsNull() {
			poolID := plan.WorkerPoolID.ValueString()
			updateReq.WorkerPoolID = &poolID
		} else {
			// Set to nil to clear
			updateReq.WorkerPoolID = nil
		}
		hasChanges = true
	}

	if !plan.AllowPublicPool.Equal(state.AllowPublicPool) {
		allowPublic := plan.AllowPublicPool.ValueBool()
		updateReq.AllowPublicPool = &allowPublic
		hasChanges = true
	}

	if !plan.IAC.Equal(state.IAC) {
		var iacModel IACModel
		diags = plan.IAC.As(ctx, &iacModel, basetypes.ObjectAsOptions{})
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}

		iacConfig := zenfraclient.IACConfig{
			Engine:  iacModel.Engine.ValueString(),
			Version: iacModel.Version.ValueString(),
		}
		updateReq.IAC = &iacConfig
		hasChanges = true
	}

	// Labels: Terraform owns the whole set, so an unset attribute sends []
	// (clear), never an absent field (which the API reads as "unchanged").
	if !plan.Labels.Equal(state.Labels) {
		labels, diags := labelset.ToAPI(ctx, plan.Labels)
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
		updateReq.Labels = &labels
		hasChanges = true
	}

	// One logical mutation per apply, through one endpoint chosen by what
	// changed: the source alone goes to the source route (Write on the space
	// is enough); any other change goes to one general PUT, which carries the
	// source too when it changed, so the provider never leaves half of a
	// change saved. A refusal is never retried through the other route. This
	// is not exactly-once (the client retries network errors and
	// 429/502/503/504) and not isolation from a concurrent writer.
	wrote := false
	switch {
	case hasChanges:
		if sourceChanged {
			updateReq.Source = source
		}
		if _, err := r.client.UpdateStack(ctx, id, updateReq); err != nil {
			detail := fmt.Sprintf("The update of stack ID %s did not complete: %s.", id, err.Error())
			if sourceChanged && zenfraclient.IsForbidden(err) {
				detail += " A source change together with other attributes needs Admin on the stack's space; " +
					"a source change alone needs Write."
			}
			r.refreshAfterWriteError(ctx, resp, id, state.Labels, "Error Updating Stack", detail)
			return
		}
		wrote = true
	case sourceChanged:
		if err := r.client.SetStackSource(ctx, id, *source); err != nil {
			detail := fmt.Sprintf("The source update of stack ID %s did not complete: %s.", id, err.Error())
			r.refreshAfterWriteError(ctx, resp, id, state.Labels, "Error Updating Stack Source", detail)
			return
		}
		wrote = true
	}

	// Read back the updated stack
	stack, err := r.client.GetStack(ctx, id)
	if err != nil {
		if wrote {
			resp.Diagnostics.AddError(
				"Error Reading Updated Stack",
				fmt.Sprintf("The update of stack ID %s was saved, but reading it back failed: %s. "+
					"The prior state was kept; the next refresh reads the update.", id, err.Error()),
			)
		} else {
			resp.Diagnostics.AddError(
				"Error Reading Stack",
				fmt.Sprintf("Could not read stack ID %s: %s", id, err.Error()),
			)
		}
		return
	}

	// Map response to state
	newState, diags := mapStackToState(ctx, stack, plan.Labels)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	diags = resp.State.Set(ctx, newState)
	resp.Diagnostics.Append(diags...)
}

// refreshAfterWriteError reports a write that did not complete and makes one
// best-effort GetStack: a failed write may still have been saved (a 200 whose
// body does not decode, a network error after the API committed, a retried
// request). When the API answers, the state is set from it and the write
// error is kept; otherwise the prior state stays and the next refresh
// corrects it. The write error is already in resp.Diagnostics, so the
// mapping's own diagnostics decide whether the state is set.
func (r *StackResource) refreshAfterWriteError(
	ctx context.Context, resp *resource.UpdateResponse, id string, priorLabels types.Set, summary, detail string,
) {
	stack, err := r.client.GetStack(ctx, id)
	if err != nil {
		resp.Diagnostics.AddError(summary, fmt.Sprintf(
			"%s The state could not be refreshed (%s), so the prior state was kept; the next refresh corrects it.",
			detail, err.Error()))
		return
	}
	resp.Diagnostics.AddError(summary, detail)
	newState, diags := mapStackToState(ctx, stack, priorLabels)
	resp.Diagnostics.Append(diags...)
	if diags.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, newState)...)
}

// Delete deletes the resource and removes the Terraform state on success.
func (r *StackResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state StackModel
	diags := req.State.Get(ctx, &state)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Delete the stack
	err := r.client.DeleteStack(ctx, state.ID.ValueString())
	if err != nil {
		if zenfraclient.IsNotFound(err) {
			// Stack already deleted, consider it a success
			return
		}
		resp.Diagnostics.AddError(
			"Error Deleting Stack",
			fmt.Sprintf("Could not delete stack ID %s: %s", state.ID.ValueString(), err.Error()),
		)
		return
	}
}

// ImportState imports the resource into Terraform state.
func (r *StackResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	// Use the ID from the import to set the state
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// mapStackToState converts an API Stack response to a StackModel for Terraform state.
// priorLabels is the plan (after a write) or the state being refreshed; it only
// decides whether "no labels" reads back as null or as an empty set.
func mapStackToState(ctx context.Context, stack *zenfraclient.Stack, priorLabels types.Set) (*StackModel, diag.Diagnostics) {
	var diags diag.Diagnostics

	// Map IAC config
	iacObj, d := types.ObjectValueFrom(ctx, IACModelAttrTypes, &IACModel{
		Engine:  types.StringValue(stack.IAC.Engine),
		Version: types.StringValue(stack.IAC.Version),
	})
	diags.Append(d...)

	// Map source reference helper
	mapRef := func(ref zenfraclient.StackSourceRef) (types.Object, diag.Diagnostics) {
		return types.ObjectValueFrom(ctx, RefModelAttrTypes, &RefModel{
			Type: types.StringValue(ref.Type),
			Name: types.StringValue(ref.Name),
		})
	}

	// Map source
	var sourceObj types.Object
	if stack.Source.Type == "raw_git" && stack.Source.RawGit != nil {
		refObj, d := mapRef(stack.Source.RawGit.Ref)
		diags.Append(d...)

		rawGitObj, d := types.ObjectValueFrom(ctx, RawGitModelAttrTypes, &RawGitModel{
			URL:  types.StringValue(stack.Source.RawGit.URL),
			Ref:  refObj,
			Path: types.StringValue(stack.Source.RawGit.Path),
		})
		diags.Append(d...)

		sourceObj, d = types.ObjectValueFrom(ctx, SourceModelAttrTypes, &SourceModel{
			Type:   types.StringValue("raw_git"),
			RawGit: rawGitObj,
			VCS:    types.ObjectNull(VCSModelAttrTypes),
		})
		diags.Append(d...)
	} else if stack.Source.Type == "vcs" && stack.Source.VCS != nil {
		refObj, d := mapRef(stack.Source.VCS.Ref)
		diags.Append(d...)

		vcsObj, d := types.ObjectValueFrom(ctx, VCSModelAttrTypes, &VCSModel{
			Provider:      types.StringValue(stack.Source.VCS.Provider),
			IntegrationID: types.StringValue(stack.Source.VCS.IntegrationID),
			RepositoryID:  types.StringValue(stack.Source.VCS.RepositoryID),
			Ref:           refObj,
			Path:          types.StringValue(stack.Source.VCS.Path),
		})
		diags.Append(d...)

		sourceObj, d = types.ObjectValueFrom(ctx, SourceModelAttrTypes, &SourceModel{
			Type:   types.StringValue("vcs"),
			RawGit: types.ObjectNull(RawGitModelAttrTypes),
			VCS:    vcsObj,
		})
		diags.Append(d...)
	}

	model := &StackModel{
		ID:              types.StringValue(stack.ID),
		OrganizationID:  types.StringValue(stack.OrganizationID),
		SpaceID:         types.StringValue(stack.SpaceID),
		Name:            types.StringValue(stack.Name),
		AllowPublicPool: types.BoolValue(stack.AllowPublicPool),
		StateManagement: types.StringValue(zenfraclient.EffectiveStateMode(stack.StateManagement)),
		IAC:             iacObj,
		Source:          sourceObj,
		CreatedAt:       types.StringValue(stack.CreatedAt.Format("2006-01-02T15:04:05Z07:00")),
		UpdatedAt:       types.StringValue(stack.UpdatedAt.Format("2006-01-02T15:04:05Z07:00")),
		CreatedBy:       types.StringValue(stack.CreatedBy),
		UpdatedBy:       types.StringValue(stack.UpdatedBy),
	}

	if stack.WorkerPoolID != nil {
		model.WorkerPoolID = types.StringValue(*stack.WorkerPoolID)
	} else {
		model.WorkerPoolID = types.StringNull()
	}

	labels, d := labelset.FromAPI(stack.Labels, priorLabels)
	diags.Append(d...)
	model.Labels = labels

	return model, diags
}

// buildSourceFromModel extracts source configuration from Terraform model.
func buildSourceFromModel(ctx context.Context, model *SourceModel) (*zenfraclient.StackSource, diag.Diagnostics) {
	var diags diag.Diagnostics

	source := &zenfraclient.StackSource{
		Type: model.Type.ValueString(),
	}

	if model.Type.ValueString() == "raw_git" && !model.RawGit.IsNull() {
		var rawGitModel RawGitModel
		d := model.RawGit.As(ctx, &rawGitModel, basetypes.ObjectAsOptions{})
		diags.Append(d...)
		if diags.HasError() {
			return nil, diags
		}

		var refModel RefModel
		d = rawGitModel.Ref.As(ctx, &refModel, basetypes.ObjectAsOptions{})
		diags.Append(d...)
		if diags.HasError() {
			return nil, diags
		}

		source.RawGit = &zenfraclient.StackSourceRawGit{
			URL: rawGitModel.URL.ValueString(),
			Ref: zenfraclient.StackSourceRef{
				Type: refModel.Type.ValueString(),
				Name: refModel.Name.ValueString(),
			},
			Path: rawGitModel.Path.ValueString(),
		}
	} else if model.Type.ValueString() == "vcs" && !model.VCS.IsNull() {
		var vcsModel VCSModel
		d := model.VCS.As(ctx, &vcsModel, basetypes.ObjectAsOptions{})
		diags.Append(d...)
		if diags.HasError() {
			return nil, diags
		}

		var refModel RefModel
		d = vcsModel.Ref.As(ctx, &refModel, basetypes.ObjectAsOptions{})
		diags.Append(d...)
		if diags.HasError() {
			return nil, diags
		}

		source.VCS = &zenfraclient.StackSourceVCS{
			Provider:      vcsModel.Provider.ValueString(),
			IntegrationID: vcsModel.IntegrationID.ValueString(),
			RepositoryID:  vcsModel.RepositoryID.ValueString(),
			Ref: zenfraclient.StackSourceRef{
				Type: refModel.Type.ValueString(),
				Name: refModel.Name.ValueString(),
			},
			Path: vcsModel.Path.ValueString(),
		}
	}

	return source, diags
}
