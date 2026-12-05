// Copyright (c) 2026 cdktn-io
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"fmt"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
)

var _ resource.Resource = &WaitConditionResource{}
var _ resource.ResourceWithConfigure = &WaitConditionResource{}
var _ resource.ResourceWithValidateConfig = &WaitConditionResource{}

const (
	waitDefaultTimeoutSeconds = 300
	waitMaxTimeoutSeconds     = 43200
)

// NewWaitConditionResource returns a new cfncompat_wait_condition.
func NewWaitConditionResource() resource.Resource {
	return &WaitConditionResource{}
}

// WaitConditionResource blocks in Create until a handle has received enough
// signals: AWS::CloudFormation::WaitCondition and CreationPolicy.ResourceSignal.
type WaitConditionResource struct {
	providerData *ProviderData
	engine       *signalEngine
}

type waitConditionModel struct {
	ID              types.String `tfsdk:"id"`
	HandleID        types.String `tfsdk:"handle_id"`
	HandleExpiresAt types.String `tfsdk:"handle_expires_at"`
	SignalCount     types.Int64  `tfsdk:"signal_count"`
	Timeout         types.Int64  `tfsdk:"timeout"`
	Target          types.Object `tfsdk:"target"`
	Data            types.String `tfsdk:"data"`
	SuccessCount    types.Int64  `tfsdk:"success_count"`
	UniqueIDs       types.List   `tfsdk:"unique_ids"`
}

type waitTargetModel struct {
	Type                          types.String `tfsdk:"type"`
	ID                            types.String `tfsdk:"id"`
	MinSuccessfulInstancesPercent types.Int64  `tfsdk:"min_successful_instances_percent"`
}

func (r *WaitConditionResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_wait_condition"
}

func (r *WaitConditionResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Polyfills AWS::CloudFormation::WaitCondition and CreationPolicy.ResourceSignal: Create waits " +
			"until a cfncompat_wait_condition_handle has received enough cfn-signal SUCCESS signals.",
		MarkdownDescription: "Polyfills [`AWS::CloudFormation::WaitCondition`](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-cloudformation-waitcondition.html) " +
			"and, with `target`, the [`CreationPolicy`](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-attribute-creationpolicy.html) " +
			"`ResourceSignal` of an EC2 instance or Auto Scaling group. Create polls the handle's key until `signal_count` " +
			"SUCCESS signals with distinct `UniqueId`s have arrived, a FAILURE signal makes success impossible, or " +
			"`timeout` passes. Make resources that must wait for the instance depend on this resource. See " +
			"`RFCs/008-resource-signal-polyfill.md`.\n\n" +
			"**Rules, as in CloudFormation.** The first signal per `UniqueId` counts and later ones are retransmissions. " +
			"A FAILURE fails the wait at once, unless an Auto Scaling group's `min_successful_instances_percent` still " +
			"allows success. With a target, signals stored before the instance's launch time or the group's creation " +
			"time are ignored.\n\n" +
			"**Differences from CloudFormation.** A failed or timed-out Create writes no state and errors, but the target " +
			"stays (Terraform has no rollback); the next apply waits again and signals the target already sent still " +
			"count, so replace the target to retry it. Before polling, the wait refuses to start when the handle's URL " +
			"expires before the timeout would end. `signal_count` is CloudFormation's `Count` (`count` is a Terraform " +
			"meta-argument). Changing `signal_count`, `timeout` or the percentage only updates state, because " +
			"CloudFormation applies a creation policy only on create; destroy is a no-op.\n\n" +
			"**IAM** for the Terraform runner: `s3:ListBucketVersions` on the bucket and `s3:GetObjectVersion` on the " +
			"key; with a target also `ec2:DescribeInstances` or `autoscaling:DescribeAutoScalingGroups`.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The handle id.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"handle_id": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "`cfncompat_wait_condition_handle.<name>.id`. Changing it replaces the wait.",
				Validators:          []validator.String{signalHandleIDValidator{}},
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"handle_expires_at": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "`cfncompat_wait_condition_handle.<name>.expires_at`. Create errors before waiting " +
					"when this is earlier than the end of the timeout, and names both times.",
				Validators: []validator.String{rfc3339Validator{argument: "handle_expires_at"}},
			},
			"signal_count": schema.Int64Attribute{
				Optional:            true,
				Computed:            true,
				Default:             int64default.StaticInt64(1),
				MarkdownDescription: "CloudFormation `Count`: SUCCESS signals required, at least 1. Defaults to 1.",
				Validators:          []validator.Int64{int64AtLeastValidator{argument: "signal_count", min: 1}},
			},
			"timeout": schema.Int64Attribute{
				Optional: true,
				Computed: true,
				Default:  int64default.StaticInt64(waitDefaultTimeoutSeconds),
				MarkdownDescription: "Seconds to wait, 1-43200 (CloudFormation's 12-hour maximum). Defaults to 300 " +
					"(`PT5M`, the CreationPolicy default).",
				Validators: []validator.Int64{int64BetweenValidator{argument: "timeout", min: 1, max: waitMaxTimeoutSeconds}},
			},
			"target": schema.SingleNestedAttribute{
				Optional: true,
				MarkdownDescription: "The resource whose CreationPolicy this is. Omit for a plain WaitCondition. Adding, " +
					"removing or changing `type` or `id` replaces the wait.",
				PlanModifiers: []planmodifier.Object{objectplanmodifier.RequiresReplaceIf(waitTargetReplaceIf,
					"Replaces the wait when the target is added, removed or changes type or id.",
					"Replaces the wait when the target is added, removed or changes `type` or `id`.")},
				Attributes: map[string]schema.Attribute{
					"type": schema.StringAttribute{
						Required:            true,
						MarkdownDescription: "`AWS::EC2::Instance` or `AWS::AutoScaling::AutoScalingGroup`.",
						Validators: []validator.String{asgStringOneOfValidator{argument: "target.type",
							allowed: []string{signalTargetEC2Instance, signalTargetASG}}},
					},
					"id": schema.StringAttribute{
						Required:            true,
						MarkdownDescription: "Instance id, or Auto Scaling group name.",
						Validators:          []validator.String{stringNotEmptyValidator{argument: "target.id"}},
					},
					"min_successful_instances_percent": schema.Int64Attribute{
						Optional: true,
						MarkdownDescription: "Auto Scaling groups only: `AutoScalingCreationPolicy.MinSuccessfulInstancesPercent`, " +
							"0-100, default 100. Success needs the smallest number of signals whose share of `signal_count`, " +
							"rounded to a tenth of a percent, reaches it (5 instances at 50 need 3); FAILURE signals fail the " +
							"wait only once success is impossible. Not verified on AWS.",
						Validators: []validator.Int64{int64BetweenValidator{argument: "min_successful_instances_percent", min: 0, max: 100}},
					},
				},
			},
			"data": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "The counted signals' `Data` as JSON keyed by `UniqueId`, CloudFormation's " +
					"`Fn::GetAtt <WaitCondition>.Data` shape, for example `{\"i-0abc\":\"done\"}`.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"success_count": schema.Int64Attribute{
				Computed:            true,
				MarkdownDescription: "Number of SUCCESS signals counted.",
				PlanModifiers:       []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
			},
			"unique_ids": schema.ListAttribute{
				ElementType:         types.StringType,
				Computed:            true,
				MarkdownDescription: "`UniqueId`s of the counted SUCCESS signals, in the order received.",
				PlanModifiers:       []planmodifier.List{listplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

// waitTargetReplaceIf replaces on a target added or removed, or a type or
// id change; the percentage alone is state-only.
func waitTargetReplaceIf(_ context.Context, req planmodifier.ObjectRequest, resp *objectplanmodifier.RequiresReplaceIfFuncResponse) {
	if req.StateValue.IsNull() != req.PlanValue.IsNull() || req.PlanValue.IsUnknown() {
		resp.RequiresReplace = true
		return
	}
	if req.PlanValue.IsNull() {
		return
	}
	prior, planned := req.StateValue.Attributes(), req.PlanValue.Attributes()
	for _, k := range []string{"type", "id"} {
		if !attrEqual(prior[k], planned[k]) {
			resp.RequiresReplace = true
		}
	}
}

func attrEqual(a, b attr.Value) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(b)
}

func (r *WaitConditionResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m waitConditionModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() || m.Target.IsNull() || m.Target.IsUnknown() {
		return
	}
	var t waitTargetModel
	resp.Diagnostics.Append(m.Target.As(ctx, &t, basetypes.ObjectAsOptions{})...)
	if !t.MinSuccessfulInstancesPercent.IsNull() && !t.Type.IsUnknown() && t.Type.ValueString() != signalTargetASG {
		resp.Diagnostics.AddAttributeError(path.Root("target").AtName("min_successful_instances_percent"),
			"Invalid min_successful_instances_percent",
			"min_successful_instances_percent applies only to an AWS::AutoScaling::AutoScalingGroup target, as "+
				"AutoScalingCreationPolicy does.")
	}
}

func (r *WaitConditionResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	pd, engine, ok := configureSignalEngine(req, resp)
	if ok {
		r.providerData, r.engine = pd, engine
	}
}

// Create waits; on failure it returns before setting state, so nothing is
// recorded and the next apply waits again.
func (r *WaitConditionResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan waitConditionModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || !signalEngineReady(r.engine, r.providerData, "cfncompat_wait_condition", &resp.Diagnostics) {
		return
	}
	wreq, err := plan.waitRequest(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Invalid Wait Condition", err.Error())
		return
	}
	res, err := r.engine.Wait(ctx, wreq)
	if err != nil {
		resp.Diagnostics.AddError("Wait Condition Failed", err.Error())
		return
	}
	for _, w := range res.Warnings {
		resp.Diagnostics.AddWarning("Signal Ignored", w)
	}
	ids, d := types.ListValueFrom(ctx, types.StringType, res.UniqueIDs())
	resp.Diagnostics.Append(d...)
	plan.ID = plan.HandleID
	plan.Data = types.StringValue(res.DataJSON())
	plan.SuccessCount = types.Int64Value(int64(len(res.Successes)))
	plan.UniqueIDs = ids
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (m waitConditionModel) waitRequest(ctx context.Context) (waitRequest, error) {
	bucket, key, err := parseSignalHandleID(m.HandleID.ValueString())
	if err != nil {
		return waitRequest{}, err
	}
	exp, err := time.Parse(time.RFC3339, m.HandleExpiresAt.ValueString())
	if err != nil {
		return waitRequest{}, fmt.Errorf("handle_expires_at: %w", err)
	}
	req := waitRequest{
		Bucket: bucket, Key: key, ExpiresAt: exp,
		Count:   m.SignalCount.ValueInt64(),
		Timeout: time.Duration(m.Timeout.ValueInt64()) * time.Second,
	}
	if req.Count < 1 {
		req.Count = 1
	}
	if req.Timeout <= 0 {
		req.Timeout = waitDefaultTimeoutSeconds * time.Second
	}
	if !m.Target.IsNull() {
		var t waitTargetModel
		if d := m.Target.As(ctx, &t, basetypes.ObjectAsOptions{}); d.HasError() {
			return waitRequest{}, fmt.Errorf("reading target: %v", d)
		}
		req.Target = &signalTarget{Type: t.Type.ValueString(), ID: t.ID.ValueString(), MinSuccessPercent: 100}
		if !t.MinSuccessfulInstancesPercent.IsNull() {
			req.Target.MinSuccessPercent = t.MinSuccessfulInstancesPercent.ValueInt64()
		}
	}
	return req, nil
}

// Read is a no-op: the signals were counted at create time.
func (r *WaitConditionResource) Read(_ context.Context, _ resource.ReadRequest, _ *resource.ReadResponse) {
}

// Update rewrites state only: CloudFormation applies a creation policy on
// create alone. Computed results carry over from the prior state.
func (r *WaitConditionResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state waitConditionModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.ID, plan.Data, plan.SuccessCount, plan.UniqueIDs = state.ID, state.Data, state.SuccessCount, state.UniqueIDs
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete is a no-op: a wait condition owns nothing in AWS.
func (r *WaitConditionResource) Delete(_ context.Context, _ resource.DeleteRequest, _ *resource.DeleteResponse) {
}

// --- validators -------------------------------------------------------------

type signalHandleIDValidator struct{}

func (signalHandleIDValidator) Description(_ context.Context) string {
	return "handle_id must be a cfncompat_wait_condition_handle id (<bucket>/<key>)"
}

func (v signalHandleIDValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (signalHandleIDValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if _, _, err := parseSignalHandleID(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid handle_id", err.Error()+".")
	}
}

type rfc3339Validator struct{ argument string }

func (v rfc3339Validator) Description(_ context.Context) string {
	return v.argument + " must be an RFC 3339 timestamp"
}

func (v rfc3339Validator) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (v rfc3339Validator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if _, err := time.Parse(time.RFC3339, req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid "+v.argument, fmt.Sprintf("%s, got %q.", v.Description(context.Background()), req.ConfigValue.ValueString()))
	}
}
