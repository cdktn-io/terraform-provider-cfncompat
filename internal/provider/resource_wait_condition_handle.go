// Copyright (c) 2026 cdktn-io
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var _ resource.Resource = &WaitConditionHandleResource{}
var _ resource.ResourceWithConfigure = &WaitConditionHandleResource{}

const signalDefaultExpiresInSeconds = int64(signalMaxPresign / time.Second)

// NewWaitConditionHandleResource returns a new cfncompat_wait_condition_handle.
func NewWaitConditionHandleResource() resource.Resource {
	return &WaitConditionHandleResource{}
}

// WaitConditionHandleResource mints the presigned S3 PUT URL that
// cfn-signal sends wait-condition signals to.
type WaitConditionHandleResource struct {
	providerData *ProviderData
	engine       *signalEngine
}

type waitConditionHandleModel struct {
	ID         types.String `tfsdk:"id"`
	Bucket     types.String `tfsdk:"bucket"`
	KeyPrefix  types.String `tfsdk:"key_prefix"`
	Generation types.String `tfsdk:"generation"`
	ExpiresIn  types.Int64  `tfsdk:"expires_in"`
	Key        types.String `tfsdk:"key"`
	URL        types.String `tfsdk:"url"`
	ExpiresAt  types.String `tfsdk:"expires_at"`
}

func (r *WaitConditionHandleResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_wait_condition_handle"
}

func (r *WaitConditionHandleResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	keep := []planmodifier.String{stringplanmodifier.UseStateForUnknown()}
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{
		Description: "Polyfills AWS::CloudFormation::WaitConditionHandle: a presigned S3 PUT URL that the stock " +
			"cfn-signal helper sends wait-condition signals to, for cfncompat_wait_condition to count.",
		MarkdownDescription: "Polyfills [`AWS::CloudFormation::WaitConditionHandle`](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-cloudformation-waitconditionhandle.html): " +
			"a **presigned S3 PUT URL** for one key in a versioned bucket. Pass `url` to the instance (user data) and " +
			"run the unmodified `cfn-signal` helper in its wait-condition-handle form, `cfn-signal -e $? '<url>'`, which " +
			"needs no credentials and makes no CloudFormation call. `cfncompat_wait_condition` counts the signals. See " +
			"`RFCs/008-resource-signal-polyfill.md`.\n\n" +
			"**The URL is a bearer credential**: anyone holding it can PUT to this one key until `expires_at`. It is stored " +
			"in state as sensitive and never re-signed, so user data that embeds it stays stable; CloudFormation " +
			"exposes its own handle URL as the handle's physical id in the same way. A presigned URL is bound to the " +
			"session that signed it: signed with temporary credentials it expires with them, whatever `expires_in` says, " +
			"and `expires_at` records that earlier time.\n\n" +
			"**Bucket.** Versioning must be `Enabled` (every signal is a PUT to the same key, and only versioning keeps " +
			"each one). Use a bucket of its own, not the custom-resource response bucket. Destroy deletes every version " +
			"and delete marker under the key, so the bucket can be deleted afterwards.\n\n" +
			"**IAM** for the Terraform runner: `s3:GetBucketVersioning` and `s3:ListBucketVersions` on the bucket; " +
			"`s3:PutObject` (what the URL is authorized as when the instance uses it), `s3:GetObjectVersion` and " +
			"`s3:DeleteObjectVersion` on `<key_prefix>cfncompat/signals/*`. The instance needs no IAM to signal, only a " +
			"network route to S3.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "`<bucket>/<key>`. Pass it to `cfncompat_wait_condition.handle_id`, which reads the " +
					"URL's expiry from the key.",
				PlanModifiers: keep,
			},
			"bucket": schema.StringAttribute{
				Optional: true,
				Computed: true,
				MarkdownDescription: "Versioned S3 bucket for the signals. Defaults to the provider's `signal_bucket`. " +
					"Changing it replaces the handle.",
				Validators:    []validator.String{stringNotEmptyValidator{argument: "bucket"}},
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown(), stringplanmodifier.RequiresReplace()},
			},
			"key_prefix": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Prefix for the key, which is `<key_prefix>cfncompat/signals/<uuid>/until-<expires_at>` " +
					"(`expires_at` as `20060102T150405Z`). Changing it replaces the handle.",
				PlanModifiers: replace,
			},
			"generation": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Any string; a change replaces the handle and so mints a new URL. Set it to a hash of " +
					"the target's create-only properties so that a target replacement also renews its handle.",
				PlanModifiers: replace,
			},
			"expires_in": schema.Int64Attribute{
				Optional: true,
				Computed: true,
				Default:  int64default.StaticInt64(signalDefaultExpiresInSeconds),
				MarkdownDescription: "Requested URL lifetime in seconds, 1-604800 (7 days, the SigV4 maximum, and the " +
					"default). Changing it replaces the handle.",
				Validators:    []validator.Int64{int64BetweenValidator{argument: "expires_in", min: 1, max: signalDefaultExpiresInSeconds}},
				PlanModifiers: []planmodifier.Int64{int64planmodifier.RequiresReplace()},
			},
			"key": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The S3 key signals are written to.",
				PlanModifiers:       keep,
			},
			"url": schema.StringAttribute{
				Computed:            true,
				Sensitive:           true,
				MarkdownDescription: "The presigned PUT URL (`Ref` of a WaitConditionHandle). A bearer credential for one key.",
				PlanModifiers:       keep,
			},
			"expires_at": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "When the URL stops working (RFC 3339): the earlier of the requested lifetime and the " +
					"signing credentials' expiry, rounded down to the second. The key records the same time.",
				PlanModifiers: keep,
			},
		},
	}
}

func (r *WaitConditionHandleResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	pd, engine, ok := configureSignalEngine(req, resp)
	if ok {
		r.providerData, r.engine = pd, engine
	}
}

// configureSignalEngine is the lenient Configure shared by both resources:
// AWS configuration errors surface only when AWS is needed.
func configureSignalEngine(req resource.ConfigureRequest, resp *resource.ConfigureResponse) (*ProviderData, *signalEngine, bool) {
	if req.ProviderData == nil {
		return nil, nil, false
	}
	pd, ok := req.ProviderData.(*ProviderData)
	if !ok {
		resp.Diagnostics.AddError("Unexpected Resource Configure Type",
			fmt.Sprintf("Expected *provider.ProviderData, got: %T. This is a bug in the cfncompat provider; please report it.", req.ProviderData))
		return nil, nil, false
	}
	if pd.ConfigErr != nil {
		return pd, nil, true
	}
	s3Client := s3.NewFromConfig(pd.AwsConfig, func(o *s3.Options) {
		if pd.Endpoints.S3 != "" {
			o.BaseEndpoint = aws.String(pd.Endpoints.S3)
			o.UsePathStyle = true
		}
	})
	ec2Client := ec2.NewFromConfig(pd.AwsConfig, func(o *ec2.Options) {
		if pd.Endpoints.EC2 != "" {
			o.BaseEndpoint = aws.String(pd.Endpoints.EC2)
		}
	})
	asgClient := autoscaling.NewFromConfig(pd.AwsConfig, func(o *autoscaling.Options) {
		if pd.Endpoints.AutoScaling != "" {
			o.BaseEndpoint = aws.String(pd.Endpoints.AutoScaling)
		}
	})
	engine := newSignalEngine(newS3SignalStore(s3Client, pd.AwsConfig.Credentials), &awsSignalTargets{ec2: ec2Client, asg: asgClient})
	return pd, engine, true
}

// signalEngineReady reports a missing engine as an error naming the cause.
func signalEngineReady(engine *signalEngine, pd *ProviderData, resourceType string, diags *diag.Diagnostics) bool {
	switch {
	case engine != nil:
		return true
	case pd != nil && pd.ConfigErr != nil:
		diags.AddError("AWS Configuration Required",
			resourceType+" needs resolvable AWS credentials/configuration, but the provider could not resolve its AWS configuration: "+
				pd.ConfigErr.Error())
	default:
		diags.AddError(resourceType+" Not Configured",
			"the cfncompat provider was not configured. This is a bug in the cfncompat provider; please report it.")
	}
	return false
}

func (r *WaitConditionHandleResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan waitConditionHandleModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() || !signalEngineReady(r.engine, r.providerData, "cfncompat_wait_condition_handle", &resp.Diagnostics) {
		return
	}
	bucket := plan.Bucket.ValueString()
	if plan.Bucket.IsNull() || plan.Bucket.IsUnknown() {
		bucket = r.providerData.SignalBucket
	}
	res, err := r.engine.CreateHandle(ctx, handleRequest{
		Bucket:    bucket,
		KeyPrefix: plan.KeyPrefix.ValueString(),
		ExpiresIn: time.Duration(plan.ExpiresIn.ValueInt64()) * time.Second,
	})
	if err != nil {
		resp.Diagnostics.AddError("Wait Condition Handle Creation Failed", err.Error())
		return
	}
	for _, w := range res.Warnings {
		resp.Diagnostics.AddWarning("Signal URL Expires Early", w)
	}
	plan.ID = types.StringValue(res.ID)
	plan.Bucket = types.StringValue(bucket)
	plan.Key = types.StringValue(res.Key)
	plan.URL = types.StringValue(res.URL)
	plan.ExpiresAt = types.StringValue(res.ExpiresAt.Format(time.RFC3339))
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Read keeps state and warns once the URL has expired: nothing remote
// describes a handle, and re-signing would change the URL.
func (r *WaitConditionHandleResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state waitConditionHandleModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if exp, err := time.Parse(time.RFC3339, state.ExpiresAt.ValueString()); err == nil && time.Now().After(exp) {
		resp.Diagnostics.AddWarning("Signal URL Expired",
			fmt.Sprintf("The signal URL of %s expired at %s. Signals sent to it now fail; a new wait on this handle "+
				"would be refused. Replace the handle (and so its target) if it must be signalled again.",
				state.ID.ValueString(), exp.Format(time.RFC3339)))
	}
}

// Update only happens for in-place attributes, of which there are none
// besides the computed ones; it keeps the prior state.
func (r *WaitConditionHandleResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var state waitConditionHandleModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *WaitConditionHandleResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state waitConditionHandleModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !signalEngineReady(r.engine, r.providerData, "cfncompat_wait_condition_handle", &resp.Diagnostics) {
		return
	}
	if err := r.engine.DeleteHandle(ctx, state.Bucket.ValueString(), state.Key.ValueString()); err != nil {
		resp.Diagnostics.AddError("Wait Condition Handle Deletion Failed", err.Error())
	}
}
