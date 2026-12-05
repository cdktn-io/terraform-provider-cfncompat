// Copyright (c) 2026 cdktn-io
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

// Import is deliberately unsupported: nothing is created, and with no roll on
// Create there is nothing to adopt.
var _ resource.Resource = &AutoscalingUpdatePolicyResource{}
var _ resource.ResourceWithConfigure = &AutoscalingUpdatePolicyResource{}
var _ resource.ResourceWithValidateConfig = &AutoscalingUpdatePolicyResource{}

const asgDefaultTimeoutSeconds = 129600

// NewAutoscalingUpdatePolicyResource returns a new
// cfncompat_autoscaling_update_policy resource.
func NewAutoscalingUpdatePolicyResource() resource.Resource {
	return &AutoscalingUpdatePolicyResource{}
}

// AutoscalingUpdatePolicyResource rolls an Auto Scaling group through an
// instance refresh whenever its CloudFormation roll triggers change.
type AutoscalingUpdatePolicyResource struct {
	// providerData is kept even when its AWS configuration failed: only a roll
	// needs AWS, so the error is reported then (lenient Configure).
	providerData *ProviderData
	engine       *asgRefreshEngine
}

type autoscalingUpdatePolicyModel struct {
	ID                       types.String `tfsdk:"id"`
	AutoScalingGroupName     types.String `tfsdk:"auto_scaling_group_name"`
	LaunchTemplate           types.Object `tfsdk:"launch_template"`
	MixedInstancesPolicyJSON types.String `tfsdk:"mixed_instances_policy_json"`
	Triggers                 types.Map    `tfsdk:"triggers"`
	RollingUpdate            types.Object `tfsdk:"rolling_update"`
	InstanceRefresh          types.Object `tfsdk:"instance_refresh"`
	Timeout                  types.Int64  `tfsdk:"timeout"`
	LastInstanceRefreshID    types.String `tfsdk:"last_instance_refresh_id"`
	LastStatus               types.String `tfsdk:"last_status"`
	LastStatusReason         types.String `tfsdk:"last_status_reason"`
}

type asgLaunchTemplateModel struct {
	LaunchTemplateID   types.String `tfsdk:"launch_template_id"`
	LaunchTemplateName types.String `tfsdk:"launch_template_name"`
	Version            types.String `tfsdk:"version"`
}

type asgRollingUpdateModel struct {
	MaxBatchSize          types.Int64  `tfsdk:"max_batch_size"`
	MinInstancesInService types.Int64  `tfsdk:"min_instances_in_service"`
	PauseTime             types.String `tfsdk:"pause_time"`
	SuspendProcesses      types.List   `tfsdk:"suspend_processes"`
}

type asgInstanceRefreshModel struct {
	Strategy    types.String `tfsdk:"strategy"`
	Preferences types.Object `tfsdk:"preferences"`
}

type asgRefreshPreferencesModel struct {
	MinHealthyPercentage      types.Int64  `tfsdk:"min_healthy_percentage"`
	MaxHealthyPercentage      types.Int64  `tfsdk:"max_healthy_percentage"`
	InstanceWarmup            types.Int64  `tfsdk:"instance_warmup"`
	SkipMatching              types.Bool   `tfsdk:"skip_matching"`
	CheckpointPercentages     types.List   `tfsdk:"checkpoint_percentages"`
	CheckpointDelay           types.Int64  `tfsdk:"checkpoint_delay"`
	BakeTime                  types.Int64  `tfsdk:"bake_time"`
	AlarmSpecification        types.Object `tfsdk:"alarm_specification"`
	ScaleInProtectedInstances types.String `tfsdk:"scale_in_protected_instances"`
	StandbyInstances          types.String `tfsdk:"standby_instances"`
}

type asgAlarmSpecificationModel struct {
	Alarms types.List `tfsdk:"alarms"`
}

func (r *AutoscalingUpdatePolicyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_autoscaling_update_policy"
}

func (r *AutoscalingUpdatePolicyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	pct := func(arg string, lo, hi int64) []validator.Int64 {
		return []validator.Int64{int64BetweenValidator{argument: arg, min: lo, max: hi}}
	}
	resp.Schema = schema.Schema{
		Description: "Polyfills CloudFormation's AutoScalingRollingUpdate and AutoScalingInstanceRefresh update " +
			"policies: when the group's roll triggers change, runs one EC2 Auto Scaling instance refresh and " +
			"waits for it to finish, rolling back on failure.",
		MarkdownDescription: "Polyfills CloudFormation's `AutoScalingRollingUpdate` and `AutoScalingInstanceRefresh` " +
			"[update policies](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-attribute-updatepolicy.html) " +
			"for an Auto Scaling group managed elsewhere (typically `awscc_autoscaling_auto_scaling_group`). When the " +
			"values in `triggers` change, an update runs one EC2 Auto Scaling **instance refresh** and waits for a " +
			"terminal status; resources that depend on this one wait for the roll, as dependents of the group do in " +
			"CloudFormation. See `RFCs/009-update-policy-rolling-update.md` for the design.\n\n" +
			"**Owning the configuration switch.** When `launch_template` or `mixed_instances_policy_json` is set, " +
			"the refresh carries it as its desired configuration with `AutoRollback` on: Auto Scaling saves it on the " +
			"group only when the refresh succeeds, and rolls replaced instances back when it fails, which is what a " +
			"CloudFormation rollback does. Add `lifecycle { ignore_changes = [launch_template, mixed_instances_policy] }` " +
			"to the group so that it does not switch the template first. Without either attribute (for example a " +
			"launch-configuration group) the refresh rolls to whatever the group already has, with no rollback.\n\n" +
			"**Lifecycle.** Create records state and never rolls (CloudFormation does not roll on create). An update " +
			"rolls only when `triggers` differ from the prior state, compared with apply-time values; a change to " +
			"the policy alone just updates state. If the roll fails the prior state is kept, so the next plan shows " +
			"the same change and the next apply retries. Ctrl-C and `timeout` roll back (or cancel, without a desired " +
			"configuration). A refresh already running on the group is an error; it is never cancelled. Read and " +
			"destroy are no-ops and import is not supported.\n\n" +
			"**Not yet supported:** `WaitOnResourceSignals` and `MinSuccessfulInstancesPercent` (they depend on a " +
			"cfn-signal equivalent, which is a separate design), and `MinActiveInstancesPercent` (no faithful " +
			"translation; see RFC 009 §7).\n\n" +
			"**IAM** for the Terraform runner: `autoscaling:DescribeAutoScalingGroups`, `DescribeInstanceRefreshes`, " +
			"`StartInstanceRefresh`, `CancelInstanceRefresh`, `RollbackInstanceRefresh`, `SuspendProcesses`, " +
			"`ResumeProcesses`, `UpdateAutoScalingGroup` (used only for a group with no instances), and " +
			"`ec2:DescribeLaunchTemplateVersions`; with a desired configuration also the launch-template usage " +
			"permissions (`ec2:RunInstances`, `ec2:CreateTags`, `iam:PassRole`). A refresh can take hours: use " +
			"credentials that refresh themselves (an `assume_role` provider block), not a fixed session.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The Auto Scaling group name.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"auto_scaling_group_name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Name of the Auto Scaling group to roll. Changing it replaces this resource (no roll).",
				Validators:          []validator.String{stringNotEmptyValidator{argument: "auto_scaling_group_name"}},
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"launch_template": schema.SingleNestedAttribute{
				Optional: true,
				MarkdownDescription: "The launch template the group should run, passed as the refresh's desired " +
					"configuration. Exactly one of `launch_template_id` and `launch_template_name`. Conflicts with " +
					"`mixed_instances_policy_json`.",
				Attributes: map[string]schema.Attribute{
					"launch_template_id": schema.StringAttribute{
						Optional:            true,
						MarkdownDescription: "Launch template id.",
					},
					"launch_template_name": schema.StringAttribute{
						Optional:            true,
						MarkdownDescription: "Launch template name.",
					},
					"version": schema.StringAttribute{
						Optional: true,
						MarkdownDescription: "Version number. Unset means the latest version number, resolved at apply " +
							"time. `$Latest` and `$Default` are refused because Auto Scaling does not allow rollback with them.",
						Validators: []validator.String{launchTemplateVersionValidator{}},
					},
				},
			},
			"mixed_instances_policy_json": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "The group's `MixedInstancesPolicy` in CloudFormation's shape, as JSON (`jsonencode`), " +
					"passed as the refresh's desired configuration. Launch template versions in it follow the same rules " +
					"as `launch_template.version`. Conflicts with `launch_template`.",
				Validators: []validator.String{mixedInstancesPolicyJSONValidator{}},
			},
			"triggers": schema.MapAttribute{
				ElementType: types.StringType,
				Required:    true,
				MarkdownDescription: "The CloudFormation roll-trigger properties of the group rendered as strings " +
					"(for RollingUpdate: launch configuration, launch template, subnets, placement group; for " +
					"InstanceRefresh also the mixed instances policy and availability zones). A change in any value rolls the group. " +
					"With `rolling_update`, skip matching is used only when `launch_template` is the sole changed key: " +
					"any other changed key replaces every instance, as CloudFormation does.",
			},
			"rolling_update": schema.SingleNestedAttribute{
				Optional: true,
				MarkdownDescription: "CloudFormation `AutoScalingRollingUpdate`, translated at apply time into instance " +
					"refresh preferences against the group's live desired capacity. Exactly one of `rolling_update` and " +
					"`instance_refresh`.",
				Attributes: map[string]schema.Attribute{
					"max_batch_size": schema.Int64Attribute{
						Optional:            true,
						MarkdownDescription: "`MaxBatchSize`: instances replaced at a time. Defaults to 1.",
						Validators:          []validator.Int64{int64AtLeastValidator{argument: "max_batch_size", min: 1}},
					},
					"min_instances_in_service": schema.Int64Attribute{
						Optional:            true,
						MarkdownDescription: "`MinInstancesInService`: instances kept in service during the roll. Defaults to 0.",
						Validators:          []validator.Int64{int64AtLeastValidator{argument: "min_instances_in_service", min: 0}},
					},
					"pause_time": schema.StringAttribute{
						Optional: true,
						MarkdownDescription: "`PauseTime`, ISO 8601 (`PT#H#M#S`, at most `PT1H`), sent as the refresh's " +
							"instance warmup. Defaults to `PT0S`.",
						Validators: []validator.String{pauseTimeValidator{}},
					},
					"suspend_processes": schema.ListAttribute{
						ElementType: types.StringType,
						Optional:    true,
						MarkdownDescription: "`SuspendProcesses`: suspended for the roll and always resumed after it. `Launch`, " +
							"`Terminate` and `InstanceRefresh` are skipped because the refresh needs them, and processes " +
							"already suspended on the group are left alone.",
						Validators: []validator.List{listStringOneOfValidator{argument: "suspend_processes", allowed: asgSuspendableProcesses}},
					},
				},
			},
			"instance_refresh": schema.SingleNestedAttribute{
				Optional: true,
				MarkdownDescription: "CloudFormation `AutoScalingInstanceRefresh`, passed through with CloudFormation's " +
					"defaults sent explicitly (they differ from the API's). Exactly one of `rolling_update` and `instance_refresh`.",
				Attributes: map[string]schema.Attribute{
					"strategy": schema.StringAttribute{
						Optional:            true,
						MarkdownDescription: "`Rolling` (default) or `ReplaceRootVolume`.",
						Validators: []validator.String{asgStringOneOfValidator{argument: "strategy",
							allowed: []string{asgStrategyRolling, asgStrategyReplaceRootVolume}}},
					},
					"preferences": schema.SingleNestedAttribute{
						Optional:            true,
						MarkdownDescription: "Refresh preferences, CloudFormation field names.",
						Attributes: map[string]schema.Attribute{
							"min_healthy_percentage": schema.Int64Attribute{
								Optional: true,
								MarkdownDescription: "0-100. When neither healthy percentage is set, both come from the group's " +
									"instance maintenance policy, else 100/110 (`Rolling`) or 90/100 (`ReplaceRootVolume`).",
								Validators: pct("min_healthy_percentage", 0, 100),
							},
							"max_healthy_percentage": schema.Int64Attribute{
								Optional:            true,
								MarkdownDescription: "100-200, at most 100 above `min_healthy_percentage`, which it requires.",
								Validators:          pct("max_healthy_percentage", 100, 200),
							},
							"instance_warmup": schema.Int64Attribute{
								Optional:            true,
								MarkdownDescription: "Seconds.",
								Validators:          []validator.Int64{int64AtLeastValidator{argument: "instance_warmup", min: 0}},
							},
							"skip_matching": schema.BoolAttribute{
								Optional:            true,
								MarkdownDescription: "Defaults to `true` (CloudFormation's default; the API's is `false`).",
							},
							"checkpoint_percentages": schema.ListAttribute{
								ElementType:         types.Int64Type,
								Optional:            true,
								MarkdownDescription: "Strictly ascending, 1-100.",
							},
							"checkpoint_delay": schema.Int64Attribute{
								Optional:            true,
								MarkdownDescription: "Seconds; requires `checkpoint_percentages`.",
								Validators:          []validator.Int64{int64AtLeastValidator{argument: "checkpoint_delay", min: 0}},
							},
							"bake_time": schema.Int64Attribute{
								Optional:            true,
								MarkdownDescription: "Seconds. Defaults to 0.",
								Validators:          []validator.Int64{int64AtLeastValidator{argument: "bake_time", min: 0}},
							},
							"alarm_specification": schema.SingleNestedAttribute{
								Optional:            true,
								MarkdownDescription: "CloudWatch alarms that fail the refresh (and so roll it back) when they go into ALARM.",
								Attributes: map[string]schema.Attribute{
									"alarms": schema.ListAttribute{
										ElementType:         types.StringType,
										Optional:            true,
										MarkdownDescription: "Alarm names, at most 10.",
									},
								},
							},
							"scale_in_protected_instances": schema.StringAttribute{
								Optional:            true,
								MarkdownDescription: "`Refresh`, `Ignore` or `Wait`.",
								Validators: []validator.String{asgStringOneOfValidator{argument: "scale_in_protected_instances",
									allowed: []string{"Refresh", "Ignore", "Wait"}}},
							},
							"standby_instances": schema.StringAttribute{
								Optional:            true,
								MarkdownDescription: "`Terminate`, `Ignore` or `Wait`.",
								Validators: []validator.String{asgStringOneOfValidator{argument: "standby_instances",
									allowed: []string{"Terminate", "Ignore", "Wait"}}},
							},
						},
					},
				},
			},
			"timeout": schema.Int64Attribute{
				Optional: true,
				Computed: true,
				Default:  int64default.StaticInt64(asgDefaultTimeoutSeconds),
				MarkdownDescription: "Seconds to wait for the refresh, 1-129600. Defaults to 129600 (36 hours, " +
					"CloudFormation's bound). On expiry the refresh is rolled back (or cancelled) and the apply fails.",
				Validators: pct("timeout", 1, asgDefaultTimeoutSeconds),
			},
			"last_instance_refresh_id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Id of the last instance refresh this resource completed. Diagnostic only.",
			},
			"last_status": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "Terminal status of that refresh, or `Skipped` when the group had no instances. " +
					"Diagnostic only.",
			},
			"last_status_reason": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Status reason of that refresh. Diagnostic only.",
			},
		},
	}
}

func (r *AutoscalingUpdatePolicyResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m autoscalingUpdatePolicyModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}

	known := func(o types.Object) bool { return !o.IsUnknown() }
	if known(m.RollingUpdate) && known(m.InstanceRefresh) && m.RollingUpdate.IsNull() == m.InstanceRefresh.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("rolling_update"), "Invalid update policy",
			"exactly one of rolling_update and instance_refresh must be set, as CloudFormation forbids both together.")
	}
	if !m.LaunchTemplate.IsNull() && !m.MixedInstancesPolicyJSON.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("mixed_instances_policy_json"), "Conflicting desired configuration",
			"launch_template and mixed_instances_policy_json are mutually exclusive.")
	}

	if !m.LaunchTemplate.IsNull() && !m.LaunchTemplate.IsUnknown() {
		var lt asgLaunchTemplateModel
		resp.Diagnostics.Append(m.LaunchTemplate.As(ctx, &lt, basetypes.ObjectAsOptions{})...)
		if !lt.LaunchTemplateID.IsUnknown() && !lt.LaunchTemplateName.IsUnknown() &&
			lt.LaunchTemplateID.IsNull() == lt.LaunchTemplateName.IsNull() {
			resp.Diagnostics.AddAttributeError(path.Root("launch_template"), "Invalid launch_template",
				"exactly one of launch_template_id and launch_template_name must be set.")
		}
	}

	if !m.InstanceRefresh.IsNull() && !m.InstanceRefresh.IsUnknown() {
		spec, allKnown, d := instanceRefreshSpecFrom(ctx, m.InstanceRefresh)
		resp.Diagnostics.Append(d...)
		if allKnown {
			for _, p := range validateRefreshPreferences(spec) {
				resp.Diagnostics.AddAttributeError(path.Root("instance_refresh").AtName("preferences"), "Invalid instance refresh preferences", p+".")
			}
		}
	}
}

func (r *AutoscalingUpdatePolicyResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	pd, ok := req.ProviderData.(*ProviderData)
	if !ok {
		resp.Diagnostics.AddError("Unexpected Resource Configure Type",
			fmt.Sprintf("Expected *provider.ProviderData, got: %T. This is a bug in the cfncompat provider; please report it.", req.ProviderData))
		return
	}
	r.providerData = pd
	if pd.ConfigErr != nil {
		return
	}
	asgClient := autoscaling.NewFromConfig(pd.AwsConfig, func(o *autoscaling.Options) {
		if pd.Endpoints.AutoScaling != "" {
			o.BaseEndpoint = aws.String(pd.Endpoints.AutoScaling)
		}
	})
	ec2Client := ec2.NewFromConfig(pd.AwsConfig, func(o *ec2.Options) {
		if pd.Endpoints.EC2 != "" {
			o.BaseEndpoint = aws.String(pd.Endpoints.EC2)
		}
	})
	r.engine = newASGRefreshEngine(asgClient, ec2Client)
}

// Read is a no-op: the policy owns no AWS object, and the group itself is
// read by whichever resource manages it.
func (r *AutoscalingUpdatePolicyResource) Read(_ context.Context, _ resource.ReadRequest, _ *resource.ReadResponse) {
}

// Create records state and never rolls, because CloudFormation does not roll
// a group on create.
func (r *AutoscalingUpdatePolicyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan autoscalingUpdatePolicyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.ID = plan.AutoScalingGroupName
	plan.LastInstanceRefreshID = types.StringNull()
	plan.LastStatus = types.StringNull()
	plan.LastStatusReason = types.StringNull()
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Update rolls only when the apply-time triggers differ from the recorded
// ones. On failure resp.State keeps the prior state the framework seeded, so
// the next plan shows the same trigger change and the next apply retries.
func (r *AutoscalingUpdatePolicyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state autoscalingUpdatePolicyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.ID = plan.AutoScalingGroupName

	if plan.Triggers.Equal(state.Triggers) {
		plan.LastInstanceRefreshID = state.LastInstanceRefreshID
		plan.LastStatus = state.LastStatus
		plan.LastStatusReason = state.LastStatusReason
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		return
	}

	if !r.engineReady(&resp.Diagnostics) {
		return
	}
	rollReq, d := plan.rollRequest(ctx)
	resp.Diagnostics.Append(d...)
	if resp.Diagnostics.HasError() {
		return
	}

	changed := changedTriggerKeys(ctx, state.Triggers, plan.Triggers)
	if rollReq.RollingUpdate != nil {
		rollReq.RollingUpdate.ReplaceMatching = !skipMatchingSeesTriggers(changed)
	}
	tflog.Info(ctx, "roll triggers changed, rolling the Auto Scaling group", map[string]any{
		"group": rollReq.GroupName, "changed": changed,
	})
	result, err := r.engine.Roll(ctx, rollReq)
	for _, w := range result.Warnings {
		resp.Diagnostics.AddWarning("Auto Scaling Processes Left Suspended", w)
	}
	if err != nil {
		resp.Diagnostics.AddError("Auto Scaling Group Roll Failed", err.Error())
		return
	}

	plan.LastInstanceRefreshID = asgOptionalString(result.RefreshID)
	plan.LastStatus = asgOptionalString(result.Status)
	plan.LastStatusReason = asgOptionalString(result.StatusReason)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete is a no-op: CloudFormation has nothing to delete for an update
// policy, and the group belongs to another resource.
func (r *AutoscalingUpdatePolicyResource) Delete(_ context.Context, _ resource.DeleteRequest, _ *resource.DeleteResponse) {
}

func (r *AutoscalingUpdatePolicyResource) engineReady(diags *diag.Diagnostics) bool {
	switch {
	case r.engine != nil:
		return true
	case r.providerData != nil && r.providerData.ConfigErr != nil:
		diags.AddError("AWS Configuration Required",
			"cfncompat_autoscaling_update_policy needs resolvable AWS credentials/configuration to roll the "+
				"Auto Scaling group, but the provider could not resolve its AWS configuration: "+r.providerData.ConfigErr.Error())
	default:
		diags.AddError("cfncompat_autoscaling_update_policy Not Configured",
			"the cfncompat provider was not configured, so the Auto Scaling group cannot be rolled. "+
				"This is a bug in the cfncompat provider; please report it.")
	}
	return false
}

func asgOptionalString(s string) types.String {
	if s == "" {
		return types.StringNull()
	}
	return types.StringValue(s)
}

// changedTriggerKeys names the trigger keys whose values differ, for the log.
func changedTriggerKeys(ctx context.Context, before, after types.Map) []string {
	var b, a map[string]string
	_ = before.ElementsAs(ctx, &b, false)
	_ = after.ElementsAs(ctx, &a, false)
	var keys []string
	for k, v := range a {
		if old, ok := b[k]; !ok || old != v {
			keys = append(keys, k)
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			keys = append(keys, k)
		}
	}
	return keys
}

// rollRequest converts the apply-time plan, in which every value is known.
func (m autoscalingUpdatePolicyModel) rollRequest(ctx context.Context) (rollRequest, diag.Diagnostics) {
	var diags diag.Diagnostics
	req := rollRequest{
		GroupName: m.AutoScalingGroupName.ValueString(),
		Timeout:   time.Duration(m.Timeout.ValueInt64()) * time.Second,
	}
	if req.Timeout <= 0 {
		req.Timeout = asgDefaultTimeoutSeconds * time.Second
	}

	if !m.LaunchTemplate.IsNull() {
		var lt asgLaunchTemplateModel
		diags.Append(m.LaunchTemplate.As(ctx, &lt, basetypes.ObjectAsOptions{})...)
		req.LaunchTemplate = &launchTemplateInput{
			ID: lt.LaunchTemplateID.ValueString(), Name: lt.LaunchTemplateName.ValueString(), Version: lt.Version.ValueString(),
		}
	}
	if !m.MixedInstancesPolicyJSON.IsNull() {
		p, err := decodeMixedInstancesPolicyJSON(m.MixedInstancesPolicyJSON.ValueString())
		if err != nil {
			diags.AddAttributeError(path.Root("mixed_instances_policy_json"), "Invalid mixed_instances_policy_json", err.Error())
		}
		req.MixedInstancesPolicy = p
	}

	switch {
	case !m.RollingUpdate.IsNull():
		var ru asgRollingUpdateModel
		diags.Append(m.RollingUpdate.As(ctx, &ru, basetypes.ObjectAsOptions{})...)
		spec := rollingUpdateSpec{MaxBatchSize: 1}
		if !ru.MaxBatchSize.IsNull() {
			spec.MaxBatchSize = ru.MaxBatchSize.ValueInt64()
		}
		spec.MinInstancesInService = ru.MinInstancesInService.ValueInt64()
		if !ru.PauseTime.IsNull() {
			d, err := parseCFNPauseTime(ru.PauseTime.ValueString())
			if err != nil {
				diags.AddAttributeError(path.Root("rolling_update").AtName("pause_time"), "Invalid pause_time", err.Error())
			}
			spec.PauseTime = d
		}
		if !ru.SuspendProcesses.IsNull() {
			diags.Append(ru.SuspendProcesses.ElementsAs(ctx, &spec.SuspendProcesses, false)...)
		}
		req.RollingUpdate = &spec
	case !m.InstanceRefresh.IsNull():
		spec, _, d := instanceRefreshSpecFrom(ctx, m.InstanceRefresh)
		diags.Append(d...)
		req.InstanceRefresh = &spec
	default:
		diags.AddError("Invalid update policy", "exactly one of rolling_update and instance_refresh must be set.")
	}
	return req, diags
}

// instanceRefreshSpecFrom reads instance_refresh; allKnown is false when any
// value is still unknown, so plan-time validation can wait for apply.
func instanceRefreshSpecFrom(ctx context.Context, obj types.Object) (spec instanceRefreshSpec, allKnown bool, diags diag.Diagnostics) {
	var ir asgInstanceRefreshModel
	diags.Append(obj.As(ctx, &ir, basetypes.ObjectAsOptions{})...)
	if diags.HasError() {
		return spec, false, diags
	}
	allKnown = !ir.Strategy.IsUnknown() && !ir.Preferences.IsUnknown()
	spec.Strategy = ir.Strategy.ValueString()
	if ir.Preferences.IsNull() || ir.Preferences.IsUnknown() {
		return spec, allKnown, diags
	}

	var p asgRefreshPreferencesModel
	diags.Append(ir.Preferences.As(ctx, &p, basetypes.ObjectAsOptions{})...)
	if diags.HasError() {
		return spec, false, diags
	}
	int32Ptr := func(v types.Int64) *int32 {
		if v.IsUnknown() {
			allKnown = false
		}
		if v.IsNull() || v.IsUnknown() {
			return nil
		}
		return aws.Int32(int32(v.ValueInt64()))
	}
	spec.MinHealthyPercentage = int32Ptr(p.MinHealthyPercentage)
	spec.MaxHealthyPercentage = int32Ptr(p.MaxHealthyPercentage)
	spec.InstanceWarmup = int32Ptr(p.InstanceWarmup)
	spec.CheckpointDelay = int32Ptr(p.CheckpointDelay)
	spec.BakeTime = int32Ptr(p.BakeTime)
	if p.SkipMatching.IsUnknown() {
		allKnown = false
	} else if !p.SkipMatching.IsNull() {
		spec.SkipMatching = aws.Bool(p.SkipMatching.ValueBool())
	}
	spec.ScaleInProtectedInstances = p.ScaleInProtectedInstances.ValueString()
	spec.StandbyInstances = p.StandbyInstances.ValueString()
	if p.ScaleInProtectedInstances.IsUnknown() || p.StandbyInstances.IsUnknown() {
		allKnown = false
	}

	if !asgListKnown(p.CheckpointPercentages) {
		allKnown = false
	} else if !p.CheckpointPercentages.IsNull() {
		var cps []int64
		diags.Append(p.CheckpointPercentages.ElementsAs(ctx, &cps, false)...)
		for _, c := range cps {
			spec.CheckpointPercentages = append(spec.CheckpointPercentages, int32(c))
		}
	}

	if p.AlarmSpecification.IsUnknown() {
		allKnown = false
	} else if !p.AlarmSpecification.IsNull() {
		var a asgAlarmSpecificationModel
		diags.Append(p.AlarmSpecification.As(ctx, &a, basetypes.ObjectAsOptions{})...)
		if !asgListKnown(a.Alarms) {
			allKnown = false
		} else if !a.Alarms.IsNull() {
			diags.Append(a.Alarms.ElementsAs(ctx, &spec.Alarms, false)...)
		}
	}
	return spec, allKnown, diags
}

// asgListKnown reports whether a list and all its elements are known.
func asgListKnown(l types.List) bool {
	if l.IsUnknown() {
		return false
	}
	for _, e := range l.Elements() {
		if e.IsUnknown() {
			return false
		}
	}
	return true
}

// --- hand-rolled validators (see CLAUDE.md) ---------------------------------

// int64BetweenValidator rejects an integer outside [min, max].
type int64BetweenValidator struct {
	argument string
	min, max int64
}

func (v int64BetweenValidator) Description(_ context.Context) string {
	return fmt.Sprintf("%s must be between %d and %d", v.argument, v.min, v.max)
}

func (v int64BetweenValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v int64BetweenValidator) ValidateInt64(ctx context.Context, req validator.Int64Request, resp *validator.Int64Response) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if n := req.ConfigValue.ValueInt64(); n < v.min || n > v.max {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid "+v.argument, fmt.Sprintf("%s, got %d.", v.Description(ctx), n))
	}
}

// asgStringOneOfValidator restricts a string to fixed values. The SSM
// stringOneOfValidator's message is specific to parameter types.
type asgStringOneOfValidator struct {
	argument string
	allowed  []string
}

func (v asgStringOneOfValidator) Description(_ context.Context) string {
	return fmt.Sprintf("%s must be one of: %s", v.argument, strings.Join(v.allowed, ", "))
}

func (v asgStringOneOfValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v asgStringOneOfValidator) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	for _, a := range v.allowed {
		if a == req.ConfigValue.ValueString() {
			return
		}
	}
	resp.Diagnostics.AddAttributeError(req.Path, "Invalid "+v.argument,
		fmt.Sprintf("%s, got %q.", v.Description(ctx), req.ConfigValue.ValueString()))
}

// listStringOneOfValidator restricts every known list element to fixed values.
type listStringOneOfValidator struct {
	argument string
	allowed  []string
}

func (v listStringOneOfValidator) Description(_ context.Context) string {
	return fmt.Sprintf("every %s element must be one of: %s", v.argument, strings.Join(v.allowed, ", "))
}

func (v listStringOneOfValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v listStringOneOfValidator) ValidateList(ctx context.Context, req validator.ListRequest, resp *validator.ListResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	for i, e := range req.ConfigValue.Elements() {
		s, ok := e.(types.String)
		if !ok || s.IsNull() || s.IsUnknown() {
			continue
		}
		found := false
		for _, a := range v.allowed {
			found = found || a == s.ValueString()
		}
		if !found {
			resp.Diagnostics.AddAttributeError(req.Path.AtListIndex(i), "Invalid "+v.argument,
				fmt.Sprintf("%s, got %q.", v.Description(ctx), s.ValueString()))
		}
	}
}

type pauseTimeValidator struct{}

func (pauseTimeValidator) Description(_ context.Context) string {
	return "pause_time must be an ISO 8601 duration PT#H#M#S of at most PT1H"
}

func (v pauseTimeValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (pauseTimeValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if _, err := parseCFNPauseTime(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid pause_time", err.Error()+".")
	}
}

type launchTemplateVersionValidator struct{}

func (launchTemplateVersionValidator) Description(_ context.Context) string {
	return "version must be a launch template version number; $Latest and $Default are refused"
}

func (v launchTemplateVersionValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (launchTemplateVersionValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if err := checkLaunchTemplateVersion(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid launch template version", err.Error()+".")
	}
}

type mixedInstancesPolicyJSONValidator struct{}

func (mixedInstancesPolicyJSONValidator) Description(_ context.Context) string {
	return "mixed_instances_policy_json must be a CloudFormation MixedInstancesPolicy object as JSON"
}

func (v mixedInstancesPolicyJSONValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (mixedInstancesPolicyJSONValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if _, err := decodeMixedInstancesPolicyJSON(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid mixed_instances_policy_json", err.Error()+".")
	}
}
