// Copyright (c) 2026 cdktn-io
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	astypes "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	fwschema "github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
)

func asgPolicySchema(t *testing.T) fwschema.Schema {
	t.Helper()
	resp := &resource.SchemaResponse{}
	NewAutoscalingUpdatePolicyResource().Schema(context.Background(), resource.SchemaRequest{}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("schema diagnostics: %v", resp.Diagnostics)
	}
	return resp.Schema
}

func asgAttrTypes(t *testing.T, s fwschema.Schema, name string) map[string]attr.Type {
	t.Helper()
	ot, ok := s.Attributes[name].GetType().(basetypes.ObjectType)
	if !ok {
		t.Fatalf("%s is not an object", name)
	}
	return ot.AttrTypes
}

func asgObject(t *testing.T, types_ map[string]attr.Type, v any) types.Object {
	t.Helper()
	o, d := types.ObjectValueFrom(context.Background(), types_, v)
	if d.HasError() {
		t.Fatalf("object: %v", d)
	}
	return o
}

func asgTriggers(t *testing.T, kv map[string]string) types.Map {
	t.Helper()
	m, d := types.MapValueFrom(context.Background(), types.StringType, kv)
	if d.HasError() {
		t.Fatal(d)
	}
	return m
}

// asgBaseModel is a mode-B rolling-update policy as the bridge renders it.
func asgBaseModel(t *testing.T, s fwschema.Schema) autoscalingUpdatePolicyModel {
	t.Helper()
	ruTypes := asgAttrTypes(t, s, "rolling_update")
	suspend, _ := types.ListValueFrom(context.Background(), types.StringType, []string{"HealthCheck"})
	return autoscalingUpdatePolicyModel{
		ID:                   types.StringValue("asg"),
		AutoScalingGroupName: types.StringValue("asg"),
		LaunchTemplate: asgObject(t, asgAttrTypes(t, s, "launch_template"), asgLaunchTemplateModel{
			LaunchTemplateID: types.StringValue("lt-1"), LaunchTemplateName: types.StringNull(), Version: types.StringNull(),
		}),
		MixedInstancesPolicyJSON: types.StringNull(),
		Triggers:                 asgTriggers(t, map[string]string{"launch_template": "h1", "vpc_zone_identifier": "subnet-a"}),
		RollingUpdate: asgObject(t, ruTypes, asgRollingUpdateModel{
			MaxBatchSize: types.Int64Value(1), MinInstancesInService: types.Int64Value(1),
			PauseTime: types.StringValue("PT1M"), SuspendProcesses: suspend,
		}),
		InstanceRefresh:       types.ObjectNull(asgAttrTypes(t, s, "instance_refresh")),
		Timeout:               types.Int64Value(60),
		LastInstanceRefreshID: types.StringValue("refresh-0"),
		LastStatus:            types.StringValue("Successful"),
		LastStatusReason:      types.StringNull(),
	}
}

func asgPlan(t *testing.T, s fwschema.Schema, m autoscalingUpdatePolicyModel) tfsdk.Plan {
	t.Helper()
	p := tfsdk.Plan{Schema: s}
	if d := p.Set(context.Background(), &m); d.HasError() {
		t.Fatalf("plan: %v", d)
	}
	return p
}

func asgState(t *testing.T, s fwschema.Schema, m autoscalingUpdatePolicyModel) tfsdk.State {
	t.Helper()
	st := tfsdk.State{Schema: s}
	if d := st.Set(context.Background(), &m); d.HasError() {
		t.Fatalf("state: %v", d)
	}
	return st
}

// runUpdate calls Update the way the framework does: resp.State starts as the
// prior state.
func runUpdate(t *testing.T, r *AutoscalingUpdatePolicyResource, s fwschema.Schema, prior, planned autoscalingUpdatePolicyModel) (*resource.UpdateResponse, autoscalingUpdatePolicyModel) {
	t.Helper()
	resp := &resource.UpdateResponse{State: asgState(t, s, prior)}
	r.Update(context.Background(), resource.UpdateRequest{
		Plan:  asgPlan(t, s, planned),
		State: asgState(t, s, prior),
	}, resp)
	var got autoscalingUpdatePolicyModel
	if d := resp.State.Get(context.Background(), &got); d.HasError() {
		t.Fatalf("reading state: %v", d)
	}
	return resp, got
}

func TestAutoscalingUpdatePolicySchema(t *testing.T) {
	t.Parallel()
	s := asgPolicySchema(t)
	for _, name := range []string{"id", "auto_scaling_group_name", "launch_template", "mixed_instances_policy_json", "triggers",
		"rolling_update", "instance_refresh", "timeout", "last_instance_refresh_id", "last_status", "last_status_reason"} {
		if _, ok := s.Attributes[name]; !ok {
			t.Errorf("attribute %s missing", name)
		}
	}
	ru, ok := s.Attributes["rolling_update"].(fwschema.SingleNestedAttribute)
	if !ok {
		t.Fatal("rolling_update is not a single nested attribute")
	}
	// Signal-dependent fields wait for the cfn-signal design.
	for _, name := range []string{"wait_on_resource_signals", "min_successful_instances_percent", "launch_lifecycle_hook_name", "min_active_instances_percent"} {
		if _, ok := ru.Attributes[name]; ok {
			t.Errorf("rolling_update.%s must not exist in this version", name)
		}
	}
	if !s.Attributes["auto_scaling_group_name"].IsRequired() || !s.Attributes["triggers"].IsRequired() {
		t.Error("auto_scaling_group_name and triggers must be required")
	}
}

func TestAutoscalingUpdatePolicyValidateConfig(t *testing.T) {
	t.Parallel()
	s := asgPolicySchema(t)
	irTypes := asgAttrTypes(t, s, "instance_refresh")
	prefObj, ok := irTypes["preferences"].(basetypes.ObjectType)
	if !ok {
		t.Fatal("preferences is not an object")
	}
	prefTypes := prefObj.AttrTypes
	alarmObj, ok := prefTypes["alarm_specification"].(basetypes.ObjectType)
	if !ok {
		t.Fatal("alarm_specification is not an object")
	}
	alarmTypes := alarmObj.AttrTypes
	ltTypes := asgAttrTypes(t, s, "launch_template")

	prefs := func(minV, maxV types.Int64) types.Object {
		return asgObject(t, prefTypes, asgRefreshPreferencesModel{
			MinHealthyPercentage: minV, MaxHealthyPercentage: maxV, InstanceWarmup: types.Int64Null(),
			SkipMatching: types.BoolNull(), CheckpointPercentages: types.ListNull(types.Int64Type),
			CheckpointDelay: types.Int64Null(), BakeTime: types.Int64Null(), AlarmSpecification: types.ObjectNull(alarmTypes),
			ScaleInProtectedInstances: types.StringNull(), StandbyInstances: types.StringNull(),
		})
	}
	withIR := func(m autoscalingUpdatePolicyModel, p types.Object) autoscalingUpdatePolicyModel {
		m.RollingUpdate = types.ObjectNull(asgAttrTypes(t, s, "rolling_update"))
		m.InstanceRefresh = asgObject(t, irTypes, asgInstanceRefreshModel{Strategy: types.StringNull(), Preferences: p})
		return m
	}

	cases := []struct {
		name   string
		mutate func(m autoscalingUpdatePolicyModel) autoscalingUpdatePolicyModel
		want   string
	}{
		{name: "valid rolling update", mutate: func(m autoscalingUpdatePolicyModel) autoscalingUpdatePolicyModel { return m }},
		{name: "valid instance refresh", mutate: func(m autoscalingUpdatePolicyModel) autoscalingUpdatePolicyModel {
			return withIR(m, prefs(types.Int64Value(90), types.Int64Value(110)))
		}},
		{name: "neither policy", want: "exactly one of rolling_update and instance_refresh", mutate: func(m autoscalingUpdatePolicyModel) autoscalingUpdatePolicyModel {
			m.RollingUpdate = types.ObjectNull(asgAttrTypes(t, s, "rolling_update"))
			return m
		}},
		{name: "both policies", want: "exactly one of rolling_update and instance_refresh", mutate: func(m autoscalingUpdatePolicyModel) autoscalingUpdatePolicyModel {
			ru := m.RollingUpdate
			m = withIR(m, types.ObjectNull(prefTypes))
			m.RollingUpdate = ru
			return m
		}},
		{name: "unknown policy object is not judged yet", mutate: func(m autoscalingUpdatePolicyModel) autoscalingUpdatePolicyModel {
			m.RollingUpdate = types.ObjectUnknown(asgAttrTypes(t, s, "rolling_update"))
			return m
		}},
		{name: "launch template and mixed policy", want: "mutually exclusive", mutate: func(m autoscalingUpdatePolicyModel) autoscalingUpdatePolicyModel {
			m.MixedInstancesPolicyJSON = types.StringValue(`{"LaunchTemplate":{"LaunchTemplateSpecification":{"LaunchTemplateId":"lt-1"}}}`)
			return m
		}},
		{name: "launch template id and name", want: "exactly one of launch_template_id and launch_template_name", mutate: func(m autoscalingUpdatePolicyModel) autoscalingUpdatePolicyModel {
			m.LaunchTemplate = asgObject(t, ltTypes, asgLaunchTemplateModel{LaunchTemplateID: types.StringValue("lt-1"), LaunchTemplateName: types.StringValue("x"), Version: types.StringNull()})
			return m
		}},
		{name: "launch template neither id nor name", want: "exactly one of launch_template_id", mutate: func(m autoscalingUpdatePolicyModel) autoscalingUpdatePolicyModel {
			m.LaunchTemplate = asgObject(t, ltTypes, asgLaunchTemplateModel{LaunchTemplateID: types.StringNull(), LaunchTemplateName: types.StringNull(), Version: types.StringNull()})
			return m
		}},
		{name: "unknown launch template id is fine", mutate: func(m autoscalingUpdatePolicyModel) autoscalingUpdatePolicyModel {
			m.LaunchTemplate = asgObject(t, ltTypes, asgLaunchTemplateModel{LaunchTemplateID: types.StringUnknown(), LaunchTemplateName: types.StringNull(), Version: types.StringNull()})
			return m
		}},
		{name: "max without min", want: "requires min_healthy_percentage", mutate: func(m autoscalingUpdatePolicyModel) autoscalingUpdatePolicyModel {
			return withIR(m, prefs(types.Int64Null(), types.Int64Value(150)))
		}},
		{name: "unknown min defers the max check", mutate: func(m autoscalingUpdatePolicyModel) autoscalingUpdatePolicyModel {
			return withIR(m, prefs(types.Int64Unknown(), types.Int64Value(150)))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m := tc.mutate(asgBaseModel(t, s))
			resp := &resource.ValidateConfigResponse{}
			(&AutoscalingUpdatePolicyResource{}).ValidateConfig(context.Background(),
				resource.ValidateConfigRequest{Config: tfsdk.Config{Schema: s, Raw: asgPlan(t, s, m).Raw}}, resp)
			got := ""
			for _, d := range resp.Diagnostics.Errors() {
				got += d.Detail() + "; "
			}
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Errorf("errors = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAutoscalingUpdatePolicyAttributeValidators(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	check := func(name string, ok bool, err bool) {
		if ok == err {
			t.Errorf("%s: error = %v", name, err)
		}
	}
	runS := func(v validator.String, s string) bool {
		resp := &validator.StringResponse{}
		v.ValidateString(ctx, validator.StringRequest{ConfigValue: types.StringValue(s)}, resp)
		return resp.Diagnostics.HasError()
	}
	check("pause PT5M", true, runS(pauseTimeValidator{}, "PT5M"))
	check("pause PT2H", false, runS(pauseTimeValidator{}, "PT2H"))
	check("version 3", true, runS(launchTemplateVersionValidator{}, "3"))
	check("version $Latest", false, runS(launchTemplateVersionValidator{}, "$Latest"))
	check("version $Default", false, runS(launchTemplateVersionValidator{}, "$Default"))
	check("mixed bad", false, runS(mixedInstancesPolicyJSONValidator{}, `{"nope":1}`))
	check("strategy Rolling", true, runS(asgStringOneOfValidator{argument: "strategy", allowed: []string{"Rolling"}}, "Rolling"))
	check("strategy other", false, runS(asgStringOneOfValidator{argument: "strategy", allowed: []string{"Rolling"}}, "Blue"))

	list, _ := types.ListValueFrom(ctx, types.StringType, []string{"HealthCheck", "Bogus"})
	lresp := &validator.ListResponse{}
	listStringOneOfValidator{argument: "suspend_processes", allowed: asgSuspendableProcesses}.ValidateList(ctx, validator.ListRequest{ConfigValue: list}, lresp)
	if lresp.Diagnostics.ErrorsCount() != 1 || !strings.Contains(lresp.Diagnostics.Errors()[0].Detail(), "Bogus") {
		t.Errorf("suspend_processes diagnostics = %v", lresp.Diagnostics)
	}

	iresp := &validator.Int64Response{}
	int64BetweenValidator{argument: "timeout", min: 1, max: 129600}.ValidateInt64(ctx, validator.Int64Request{ConfigValue: types.Int64Value(129601)}, iresp)
	check("timeout above 36h", false, iresp.Diagnostics.HasError())
}

func TestAutoscalingUpdatePolicyCreateNeverRolls(t *testing.T) {
	t.Parallel()
	s := asgPolicySchema(t)
	f := newFakeASG(2)
	r := &AutoscalingUpdatePolicyResource{engine: testEngine(f, nil)}
	m := asgBaseModel(t, s)
	m.ID = types.StringUnknown()
	m.LastInstanceRefreshID, m.LastStatus, m.LastStatusReason = types.StringUnknown(), types.StringUnknown(), types.StringUnknown()
	resp := &resource.CreateResponse{State: tfsdk.State{Schema: s}}
	r.Create(context.Background(), resource.CreateRequest{Plan: asgPlan(t, s, m)}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if len(f.calls) != 0 {
		t.Errorf("Create called AWS: %v", f.calls)
	}
	var got autoscalingUpdatePolicyModel
	if d := resp.State.Get(context.Background(), &got); d.HasError() {
		t.Fatal(d)
	}
	if got.ID.ValueString() != "asg" || !got.LastStatus.IsNull() {
		t.Errorf("state = %+v", got)
	}
}

func TestAutoscalingUpdatePolicyUpdateEqualTriggersNoCall(t *testing.T) {
	t.Parallel()
	s := asgPolicySchema(t)
	prior := asgBaseModel(t, s)
	// Equal triggers with a policy-only change (batch size): nothing rolls. The
	// plan-time unknown resolving to the recorded value is covered end to end
	// by TestAccAutoscalingUpdatePolicy_lifecycleWithoutAWS.
	planned := asgBaseModel(t, s)
	planned.RollingUpdate = asgObject(t, asgAttrTypes(t, s, "rolling_update"), asgRollingUpdateModel{
		MaxBatchSize: types.Int64Value(3), MinInstancesInService: types.Int64Null(),
		PauseTime: types.StringNull(), SuspendProcesses: types.ListNull(types.StringType),
	})
	planned.LastInstanceRefreshID, planned.LastStatus, planned.LastStatusReason = types.StringUnknown(), types.StringUnknown(), types.StringUnknown()

	// No engine at all: a policy-only change must not need AWS.
	r := &AutoscalingUpdatePolicyResource{}
	resp, got := runUpdate(t, r, s, prior, planned)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got.LastInstanceRefreshID.ValueString() != "refresh-0" || got.LastStatus.ValueString() != "Successful" {
		t.Errorf("diagnostic attributes not carried over: %+v", got)
	}
	if !got.RollingUpdate.Equal(planned.RollingUpdate) {
		t.Error("policy change not recorded")
	}
}

func TestAutoscalingUpdatePolicyUpdateRollsOnTriggerChange(t *testing.T) {
	t.Parallel()
	s := asgPolicySchema(t)
	f := newFakeASG(2)
	f.statuses = []astypes.InstanceRefreshStatus{"InProgress", "Successful"}
	r := &AutoscalingUpdatePolicyResource{engine: testEngine(f, nil)}
	prior := asgBaseModel(t, s)
	planned := asgBaseModel(t, s)
	planned.Triggers = asgTriggers(t, map[string]string{"launch_template": "h2", "vpc_zone_identifier": "subnet-a"})
	planned.LastInstanceRefreshID, planned.LastStatus, planned.LastStatusReason = types.StringUnknown(), types.StringUnknown(), types.StringUnknown()

	resp, got := runUpdate(t, r, s, prior, planned)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if !f.did("StartInstanceRefresh") {
		t.Fatal("no refresh started")
	}
	if aws.ToInt32(f.started.Preferences.InstanceWarmup) != 60 {
		t.Errorf("pause_time not translated: %+v", f.started.Preferences)
	}
	if !aws.ToBool(f.started.Preferences.SkipMatching) {
		t.Error("a launch-template-only change must keep skip matching on")
	}
	if got.LastInstanceRefreshID.ValueString() != fakeRefreshID || got.LastStatus.ValueString() != "Successful" ||
		!got.LastStatusReason.IsNull() || !got.Triggers.Equal(planned.Triggers) {
		t.Errorf("state = %+v", got)
	}
}

// A subnet move leaves the launch template matching, so skip matching would
// replace nothing; CloudFormation's rolling update replaces every instance.
func TestAutoscalingUpdatePolicyUpdateSubnetChangeReplacesMatching(t *testing.T) {
	t.Parallel()
	s := asgPolicySchema(t)
	f := newFakeASG(2)
	f.statuses = []astypes.InstanceRefreshStatus{"Successful"}
	r := &AutoscalingUpdatePolicyResource{engine: testEngine(f, nil)}
	prior := asgBaseModel(t, s)
	planned := asgBaseModel(t, s)
	planned.Triggers = asgTriggers(t, map[string]string{"launch_template": "h1", "vpc_zone_identifier": "subnet-b"})
	planned.LastInstanceRefreshID, planned.LastStatus, planned.LastStatusReason = types.StringUnknown(), types.StringUnknown(), types.StringUnknown()

	resp, _ := runUpdate(t, r, s, prior, planned)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if f.started == nil || f.started.Preferences.SkipMatching == nil || *f.started.Preferences.SkipMatching {
		t.Errorf("SkipMatching = %v, want false for a subnet-only change", f.started)
	}
}

func TestAutoscalingUpdatePolicyUpdateWarnsAboutSuspendedProcesses(t *testing.T) {
	t.Parallel()
	s := asgPolicySchema(t)
	f := newFakeASG(2)
	f.statuses = []astypes.InstanceRefreshStatus{"Failed"}
	f.group.SuspendedProcesses = []astypes.SuspendedProcess{{ProcessName: aws.String("HealthCheck")}}
	r := &AutoscalingUpdatePolicyResource{engine: testEngine(f, nil)}
	prior := asgBaseModel(t, s)
	planned := asgBaseModel(t, s)
	planned.Triggers = asgTriggers(t, map[string]string{"launch_template": "h2", "vpc_zone_identifier": "subnet-a"})
	planned.LastInstanceRefreshID, planned.LastStatus, planned.LastStatusReason = types.StringUnknown(), types.StringUnknown(), types.StringUnknown()

	resp, _ := runUpdate(t, r, s, prior, planned)
	if !resp.Diagnostics.HasError() {
		t.Fatal("want the failed refresh reported")
	}
	if w := resp.Diagnostics.Warnings(); len(w) != 1 || !strings.Contains(w[0].Detail(), "HealthCheck") {
		t.Errorf("warnings = %v, want the left-suspended process named even when the roll fails", w)
	}
}

func TestAutoscalingUpdatePolicyUpdateKeepsPriorStateOnError(t *testing.T) {
	t.Parallel()
	s := asgPolicySchema(t)
	f := newFakeASG(2)
	f.statuses = []astypes.InstanceRefreshStatus{"RollbackSuccessful"}
	f.reason = "alarm fired"
	r := &AutoscalingUpdatePolicyResource{engine: testEngine(f, nil)}
	prior := asgBaseModel(t, s)
	planned := asgBaseModel(t, s)
	planned.Triggers = asgTriggers(t, map[string]string{"launch_template": "h2"})
	planned.LastInstanceRefreshID, planned.LastStatus, planned.LastStatusReason = types.StringUnknown(), types.StringUnknown(), types.StringUnknown()

	resp, got := runUpdate(t, r, s, prior, planned)
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "alarm fired") {
		t.Fatalf("diagnostics = %v", resp.Diagnostics)
	}
	if !got.Triggers.Equal(prior.Triggers) || got.LastInstanceRefreshID.ValueString() != "refresh-0" {
		t.Errorf("prior state not kept: %+v", got)
	}
}

func TestAutoscalingUpdatePolicyUpdateNeedsAWSOnlyToRoll(t *testing.T) {
	t.Parallel()
	s := asgPolicySchema(t)
	prior := asgBaseModel(t, s)
	planned := asgBaseModel(t, s)
	planned.Triggers = asgTriggers(t, map[string]string{"launch_template": "h2"})
	planned.LastInstanceRefreshID, planned.LastStatus, planned.LastStatusReason = types.StringUnknown(), types.StringUnknown(), types.StringUnknown()

	r := &AutoscalingUpdatePolicyResource{}
	cfgResp := &resource.ConfigureResponse{}
	r.Configure(context.Background(), resource.ConfigureRequest{ProviderData: &ProviderData{ConfigErr: errors.New("no credentials")}}, cfgResp)
	if cfgResp.Diagnostics.HasError() {
		t.Fatalf("Configure must stay lenient: %v", cfgResp.Diagnostics)
	}
	resp, got := runUpdate(t, r, s, prior, planned)
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "no credentials") {
		t.Errorf("diagnostics = %v", resp.Diagnostics)
	}
	if !got.Triggers.Equal(prior.Triggers) {
		t.Error("prior state not kept")
	}
}

func TestAutoscalingUpdatePolicyConfigureBuildsEngine(t *testing.T) {
	t.Parallel()
	r := &AutoscalingUpdatePolicyResource{}
	resp := &resource.ConfigureResponse{}
	r.Configure(context.Background(), resource.ConfigureRequest{ProviderData: &ProviderData{
		AwsConfig: aws.Config{Region: "us-east-1"}, Endpoints: EndpointsConfig{AutoScaling: "http://localhost:1", EC2: "http://localhost:2"},
	}}, resp)
	if resp.Diagnostics.HasError() || r.engine == nil || r.engine.pollMin != 15*time.Second {
		t.Errorf("engine = %+v, diags = %v", r.engine, resp.Diagnostics)
	}
	bad := &resource.ConfigureResponse{}
	(&AutoscalingUpdatePolicyResource{}).Configure(context.Background(), resource.ConfigureRequest{ProviderData: "nope"}, bad)
	if !bad.Diagnostics.HasError() {
		t.Error("wrong provider data type must error")
	}
}

func TestAutoscalingUpdatePolicyReadDeleteNoOp(t *testing.T) {
	t.Parallel()
	s := asgPolicySchema(t)
	f := newFakeASG(2)
	r := &AutoscalingUpdatePolicyResource{engine: testEngine(f, nil)}
	st := asgState(t, s, asgBaseModel(t, s))
	r.Read(context.Background(), resource.ReadRequest{State: st}, &resource.ReadResponse{State: st})
	dresp := &resource.DeleteResponse{State: st}
	r.Delete(context.Background(), resource.DeleteRequest{State: st}, dresp)
	if dresp.Diagnostics.HasError() || len(f.calls) != 0 {
		t.Errorf("Read/Delete touched AWS: %v %v", f.calls, dresp.Diagnostics)
	}
	if _, ok := any(r).(resource.ResourceWithImportState); ok {
		t.Error("import must not be supported")
	}
}

// instance_refresh is read from the Terraform model field by field, so each
// preference gets a distinct value that a mis-wiring would show.
func TestAutoscalingUpdatePolicyUpdateInstanceRefreshPreferences(t *testing.T) {
	t.Parallel()
	s := asgPolicySchema(t)
	irTypes := asgAttrTypes(t, s, "instance_refresh")
	prefObj, ok := irTypes["preferences"].(basetypes.ObjectType)
	if !ok {
		t.Fatal("preferences is not an object")
	}
	prefTypes := prefObj.AttrTypes
	alarmObj, ok := prefTypes["alarm_specification"].(basetypes.ObjectType)
	if !ok {
		t.Fatal("alarm_specification is not an object")
	}
	alarmTypes := alarmObj.AttrTypes
	checkpoints, _ := types.ListValueFrom(context.Background(), types.Int64Type, []int64{20, 60, 100})
	alarms, _ := types.ListValueFrom(context.Background(), types.StringType, []string{"cpu-high", "5xx"})
	prefs := asgObject(t, prefTypes, asgRefreshPreferencesModel{
		MinHealthyPercentage: types.Int64Value(80), MaxHealthyPercentage: types.Int64Value(130),
		InstanceWarmup: types.Int64Value(45), SkipMatching: types.BoolValue(false),
		CheckpointPercentages: checkpoints, CheckpointDelay: types.Int64Value(600), BakeTime: types.Int64Value(900),
		AlarmSpecification:        asgObject(t, alarmTypes, asgAlarmSpecificationModel{Alarms: alarms}),
		ScaleInProtectedInstances: types.StringValue("Wait"), StandbyInstances: types.StringValue("Terminate"),
	})

	f := newFakeASG(3)
	f.statuses = []astypes.InstanceRefreshStatus{"Successful"}
	r := &AutoscalingUpdatePolicyResource{engine: testEngine(f, nil)}
	prior := asgBaseModel(t, s)
	prior.RollingUpdate = types.ObjectNull(asgAttrTypes(t, s, "rolling_update"))
	prior.InstanceRefresh = asgObject(t, irTypes, asgInstanceRefreshModel{Strategy: types.StringValue("ReplaceRootVolume"), Preferences: prefs})
	planned := prior
	planned.Triggers = asgTriggers(t, map[string]string{"launch_template": "h2", "vpc_zone_identifier": "subnet-b"})
	planned.LastInstanceRefreshID, planned.LastStatus, planned.LastStatusReason = types.StringUnknown(), types.StringUnknown(), types.StringUnknown()

	resp, _ := runUpdate(t, r, s, prior, planned)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	in := f.started
	if in == nil {
		t.Fatal("no refresh started")
	}
	if in.Strategy != astypes.RefreshStrategyReplaceRootVolume {
		t.Errorf("Strategy = %q", in.Strategy)
	}
	p := in.Preferences
	checks := []struct {
		name      string
		got, want any
	}{
		{"MinHealthyPercentage", aws.ToInt32(p.MinHealthyPercentage), int32(80)},
		{"MaxHealthyPercentage", aws.ToInt32(p.MaxHealthyPercentage), int32(130)},
		{"InstanceWarmup", aws.ToInt32(p.InstanceWarmup), int32(45)},
		{"SkipMatching set", p.SkipMatching != nil, true},
		{"SkipMatching", aws.ToBool(p.SkipMatching), false},
		{"CheckpointPercentages", p.CheckpointPercentages, []int32{20, 60, 100}},
		{"CheckpointDelay", aws.ToInt32(p.CheckpointDelay), int32(600)},
		{"BakeTime", aws.ToInt32(p.BakeTime), int32(900)},
		{"ScaleInProtectedInstances", p.ScaleInProtectedInstances, astypes.ScaleInProtectedInstancesWait},
		{"StandbyInstances", p.StandbyInstances, astypes.StandbyInstancesTerminate},
		{"AutoRollback", aws.ToBool(p.AutoRollback), true},
	}
	for _, c := range checks {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
	if p.AlarmSpecification == nil || !reflect.DeepEqual(p.AlarmSpecification.Alarms, []string{"cpu-high", "5xx"}) {
		t.Errorf("AlarmSpecification = %+v", p.AlarmSpecification)
	}
	if f.did("SuspendProcesses") {
		t.Error("instance_refresh suspends nothing")
	}
}

func TestAutoscalingUpdatePolicyUpdateMixedInstancesPolicy(t *testing.T) {
	t.Parallel()
	s := asgPolicySchema(t)
	f := newFakeASG(2)
	f.statuses = []astypes.InstanceRefreshStatus{"Successful"}
	r := &AutoscalingUpdatePolicyResource{engine: testEngine(f, &fakeEC2{latest: 8})}
	prior := asgBaseModel(t, s)
	prior.LaunchTemplate = types.ObjectNull(asgAttrTypes(t, s, "launch_template"))
	prior.MixedInstancesPolicyJSON = types.StringValue(`{"InstancesDistribution": {"OnDemandBaseCapacity": 1},
		"LaunchTemplate": {"LaunchTemplateSpecification": {"LaunchTemplateName": "web"},
		"Overrides": [{"InstanceType": "t4g.small"}, {"InstanceType": "t4g.medium"}]}}`)
	planned := prior
	planned.Triggers = asgTriggers(t, map[string]string{"launch_template": "h2", "vpc_zone_identifier": "subnet-a"})
	planned.LastInstanceRefreshID, planned.LastStatus, planned.LastStatusReason = types.StringUnknown(), types.StringUnknown(), types.StringUnknown()

	resp, _ := runUpdate(t, r, s, prior, planned)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if f.started == nil || f.started.DesiredConfiguration == nil || f.started.DesiredConfiguration.MixedInstancesPolicy == nil {
		t.Fatalf("no mixed instances policy in the desired configuration: %+v", f.started)
	}
	mip := f.started.DesiredConfiguration.MixedInstancesPolicy
	if f.started.DesiredConfiguration.LaunchTemplate != nil {
		t.Error("launch_template must not be sent beside the mixed instances policy")
	}
	spec := mip.LaunchTemplate.LaunchTemplateSpecification
	if aws.ToString(spec.LaunchTemplateName) != "web" || aws.ToString(spec.Version) != "8" {
		t.Errorf("launch template spec = %+v, want web pinned to 8", spec)
	}
	if len(mip.LaunchTemplate.Overrides) != 2 || aws.ToString(mip.LaunchTemplate.Overrides[1].InstanceType) != "t4g.medium" ||
		mip.InstancesDistribution == nil || aws.ToInt32(mip.InstancesDistribution.OnDemandBaseCapacity) != 1 {
		t.Errorf("mixed instances policy not carried as given: %+v", mip)
	}
	if !aws.ToBool(f.started.Preferences.AutoRollback) {
		t.Error("a mixed instances policy is a desired configuration: AutoRollback expected")
	}
}
