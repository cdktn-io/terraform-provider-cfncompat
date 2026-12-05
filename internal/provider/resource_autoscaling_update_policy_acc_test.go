// Copyright (c) 2026 cdktn-io
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	astypes "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"github.com/aws/aws-sdk-go-v2/service/cloudcontrol"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	awsbase "github.com/hashicorp/aws-sdk-go-base/v2"
	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	rtresource "github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	rtterraform "github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

// These acceptance tests create real EC2 instances (t4g.nano, Graviton) in the
// default VPC and take tens of minutes. They are opt-in on top of TF_ACC with
// CFNCOMPAT_TEST_AWS=1, like the other real-AWS acceptance tests.

func testAccAutoscalingPreCheck(t *testing.T) {
	t.Helper()
	if os.Getenv("CFNCOMPAT_TEST_AWS") != "1" {
		t.Skip("set CFNCOMPAT_TEST_AWS=1 (with TF_ACC=1 and AWS credentials) to run this acceptance test; it launches EC2 instances")
	}
}

var testAccAutoscalingExternalProviders = map[string]rtresource.ExternalProvider{
	"awscc": {Source: "hashicorp/awscc"},
	"aws":   {Source: "hashicorp/aws"},
}

// testAccASGConfig is the shape the bridge renders for a mode-B policy: an
// awscc group that ignores its template, and the policy owning the switch.
type testAccASGConfig struct {
	Name           string
	InstanceType   string
	X86Image       bool // an AL2023 x86_64 AMI, which the arm64 t4g types cannot launch
	Protected      bool
	PolicyBody     string // the rolling_update or instance_refresh block
	Timeout        int
	WithoutPolicy  bool // test (6): no policy, and the group owns its template
	DesiredInstNum int
	Empty          bool   // desired capacity 0, the empty-group path
	Subnets        string // HCL for vpc_zone_identifier; empty means every default subnet
	Extra          string // more HCL appended to the configuration
}

func (c testAccASGConfig) render() string {
	image := `data.cfncompat_ssm_parameter_value.ami.value`
	if c.X86Image {
		image = `data.cfncompat_ssm_parameter_value.ami_x86.value`
	}
	desired := c.DesiredInstNum
	if desired == 0 {
		desired = 2
	}
	if c.Empty {
		desired = 0
	}
	subnets := "data.aws_subnets.default.ids"
	if c.Subnets != "" {
		subnets = c.Subnets
	}
	lifecycle := `lifecycle { ignore_changes = [launch_template, mixed_instances_policy] }`
	if c.WithoutPolicy {
		lifecycle = ""
	}
	timeout := ""
	if c.Timeout > 0 {
		timeout = fmt.Sprintf("timeout = %d", c.Timeout)
	}
	policy := ""
	if !c.WithoutPolicy {
		policy = fmt.Sprintf(`
resource "cfncompat_autoscaling_update_policy" "asg" {
  auto_scaling_group_name = awscc_autoscaling_auto_scaling_group.asg.auto_scaling_group_name
  launch_template = { launch_template_id = awscc_ec2_launch_template.lt.launch_template_id }
  triggers = {
    launch_template     = sha256(jsonencode([awscc_ec2_launch_template.lt.launch_template_id, awscc_ec2_launch_template.lt.launch_template_data]))
    vpc_zone_identifier = join(",", awscc_autoscaling_auto_scaling_group.asg.vpc_zone_identifier)
    placement_group     = ""
  }
  %s
  %s
}
`, c.PolicyBody, timeout)
	}
	return fmt.Sprintf(`
data "aws_vpc" "default" {
  default = true
}

data "aws_subnets" "default" {
  filter {
    name   = "vpc-id"
    values = [data.aws_vpc.default.id]
  }
  filter {
    name   = "default-for-az"
    values = ["true"]
  }
}

data "cfncompat_ssm_parameter_value" "ami" {
  name       = "/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-arm64"
  value_type = "AWS::EC2::Image::Id"
}

data "cfncompat_ssm_parameter_value" "ami_x86" {
  name       = "/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-x86_64"
  value_type = "AWS::EC2::Image::Id"
}

resource "awscc_ec2_launch_template" "lt" {
  launch_template_name = %[1]q
  launch_template_data = {
    image_id      = %[2]s
    instance_type = %[3]q
  }
}

resource "awscc_autoscaling_auto_scaling_group" "asg" {
  auto_scaling_group_name = %[1]q
  min_size                = "0"
  max_size                = "4"
  desired_capacity        = "%[4]d"
  vpc_zone_identifier     = %[8]s
  new_instances_protected_from_scale_in = %[5]t
  launch_template = {
    launch_template_id = awscc_ec2_launch_template.lt.launch_template_id
    version            = awscc_ec2_launch_template.lt.latest_version_number
  }
  %[6]s
}
%[7]s
%[9]s
`, c.Name, image, c.InstanceType, desired, c.Protected, lifecycle, policy, subnets, c.Extra)
}

const testAccRollingBody = `rolling_update = {
    max_batch_size           = 1
    min_instances_in_service = 1
    pause_time               = "PT30S"
  }`

func testAccAWSConfig(t *testing.T) aws.Config {
	t.Helper()
	ctx := context.Background()
	cfg, diags := providerModelToAWSBaseConfig(ctx, emptyProviderModel(), "acctest")
	if diags.HasError() {
		t.Fatalf("aws config: %v", diags)
	}
	_, awsCfg, d := awsbase.GetAwsConfig(ctx, &cfg)
	if d.HasError() {
		t.Fatalf("aws config: %v", d)
	}
	return awsCfg
}

func testAccASGClient(t *testing.T) *autoscaling.Client {
	t.Helper()
	return autoscaling.NewFromConfig(testAccAWSConfig(t))
}

// testAccCloudControlUpdateGroup sends a hand-built Cloud Control UpdateResource
// patch, not awscc's. It removes the read-back SuspendedProcesses: the handler refuses
// any update whose patched model still carries it (awscc group updates fail on it).
func testAccCloudControlUpdateGroup(t *testing.T, name string, ops []map[string]any) error {
	ctx := context.Background()
	client := cloudcontrol.NewFromConfig(testAccAWSConfig(t))
	const typeName = "AWS::AutoScaling::AutoScalingGroup"
	got, err := client.GetResource(ctx, &cloudcontrol.GetResourceInput{TypeName: aws.String(typeName), Identifier: aws.String(name)})
	if err != nil {
		return err
	}
	var model map[string]any
	if err := json.Unmarshal([]byte(aws.ToString(got.ResourceDescription.Properties)), &model); err != nil {
		return err
	}
	if _, ok := model["SuspendedProcesses"]; ok {
		ops = append([]map[string]any{{"op": "remove", "path": "/SuspendedProcesses"}}, ops...)
	}
	// The handler also reads back both the template id and name, then refuses
	// a template change carrying both ("must contain either launchTemplateId or
	// LaunchTemplateName"), so a patch touching the template drops the name.
	// Likewise it reads back the zones of the old subnets and refuses new subnets
	// beside them ("availability zones ... do not match"), so a subnet change drops them.
	for _, op := range ops {
		if op["path"] == "/VPCZoneIdentifier" {
			for _, k := range []string{"AvailabilityZones", "AvailabilityZoneIds"} {
				if _, ok := model[k]; ok {
					ops = append(ops, map[string]any{"op": "remove", "path": "/" + k})
				}
			}
			break
		}
	}
	if lt, ok := model["LaunchTemplate"].(map[string]any); ok && lt["LaunchTemplateId"] != nil && lt["LaunchTemplateName"] != nil {
		for _, op := range ops {
			if p, _ := op["path"].(string); strings.HasPrefix(p, "/LaunchTemplate/") {
				ops = append(ops, map[string]any{"op": "remove", "path": "/LaunchTemplate/LaunchTemplateName"})
				break
			}
		}
	}
	patch, err := json.Marshal(ops)
	if err != nil {
		return err
	}
	t.Logf("Cloud Control UpdateResource %s patch %s", name, patch)
	out, err := client.UpdateResource(ctx, &cloudcontrol.UpdateResourceInput{
		TypeName: aws.String(typeName), Identifier: aws.String(name), PatchDocument: aws.String(string(patch)),
	})
	if err != nil {
		return err
	}
	return cloudcontrol.NewResourceRequestSuccessWaiter(client).Wait(ctx,
		&cloudcontrol.GetResourceRequestStatusInput{RequestToken: out.ProgressEvent.RequestToken}, 10*time.Minute)
}

// testAccDefaultSubnets returns the first n default subnets in sorted order,
// matching slice(sort(data.aws_subnets.default.ids), 0, n) in the config.
func testAccDefaultSubnets(t *testing.T, n int) ([]string, error) {
	out, err := ec2.NewFromConfig(testAccAWSConfig(t)).DescribeSubnets(context.Background(), &ec2.DescribeSubnetsInput{
		Filters: []ec2types.Filter{{Name: aws.String("default-for-az"), Values: []string{"true"}}},
	})
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, s := range out.Subnets {
		ids = append(ids, aws.ToString(s.SubnetId))
	}
	sort.Strings(ids)
	if len(ids) < n {
		return nil, fmt.Errorf("only %d default subnets, need %d", len(ids), n)
	}
	return ids[:n], nil
}

// testAccCheckGroupTemplateVersion asserts the launch template version the
// group itself has saved, which in mode B only a successful refresh changes.
func testAccCheckGroupTemplateVersion(t *testing.T, name, want string) rtresource.TestCheckFunc {
	return func(_ *rtterraform.State) error {
		out, err := testAccASGClient(t).DescribeAutoScalingGroups(context.Background(), &autoscaling.DescribeAutoScalingGroupsInput{
			AutoScalingGroupNames: []string{name},
		})
		if err != nil {
			return err
		}
		if len(out.AutoScalingGroups) != 1 || out.AutoScalingGroups[0].LaunchTemplate == nil {
			return fmt.Errorf("group %s has no launch template", name)
		}
		lt := out.AutoScalingGroups[0].LaunchTemplate
		t.Logf("group %s saved launch template id=%s name=%s version=%q", name,
			aws.ToString(lt.LaunchTemplateId), aws.ToString(lt.LaunchTemplateName), aws.ToString(lt.Version))
		if got := aws.ToString(lt.Version); got != want {
			return fmt.Errorf("group %s saved launch template version %s, want %s", name, got, want)
		}
		return nil
	}
}

func testAccCheckRefreshCount(t *testing.T, name string, want int) rtresource.TestCheckFunc {
	return func(_ *rtterraform.State) error {
		out, err := testAccASGClient(t).DescribeInstanceRefreshes(context.Background(), &autoscaling.DescribeInstanceRefreshesInput{
			AutoScalingGroupName: aws.String(name),
		})
		if err != nil {
			return err
		}
		if got := len(out.InstanceRefreshes); got != want {
			return fmt.Errorf("group %s has %d instance refreshes, want %d", name, got, want)
		}
		return nil
	}
}

// testAccCheckLatestRefreshStatus asserts the status of the group's newest
// instance refresh (the API lists the newest first).
func testAccCheckLatestRefreshStatus(t *testing.T, name string, want astypes.InstanceRefreshStatus) rtresource.TestCheckFunc {
	return func(_ *rtterraform.State) error {
		out, err := testAccASGClient(t).DescribeInstanceRefreshes(context.Background(), &autoscaling.DescribeInstanceRefreshesInput{
			AutoScalingGroupName: aws.String(name),
		})
		if err != nil {
			return err
		}
		if len(out.InstanceRefreshes) == 0 {
			return fmt.Errorf("group %s has no instance refresh", name)
		}
		r := out.InstanceRefreshes[0]
		if r.Status != want {
			return fmt.Errorf("group %s: newest instance refresh %s is %s (%s), want %s",
				name, aws.ToString(r.InstanceRefreshId), r.Status, aws.ToString(r.StatusReason), want)
		}
		return nil
	}
}

// testAccCheckLatestRefreshSkipMatching asserts the SkipMatching preference of
// the group's newest instance refresh.
func testAccCheckLatestRefreshSkipMatching(t *testing.T, name string, want bool) rtresource.TestCheckFunc {
	return func(_ *rtterraform.State) error {
		out, err := testAccASGClient(t).DescribeInstanceRefreshes(context.Background(), &autoscaling.DescribeInstanceRefreshesInput{
			AutoScalingGroupName: aws.String(name),
		})
		if err != nil {
			return err
		}
		if len(out.InstanceRefreshes) == 0 || out.InstanceRefreshes[0].Preferences == nil {
			return fmt.Errorf("group %s has no instance refresh with preferences", name)
		}
		if got := aws.ToBool(out.InstanceRefreshes[0].Preferences.SkipMatching); got != want {
			return fmt.Errorf("group %s: newest instance refresh has SkipMatching %t, want %t", name, got, want)
		}
		return nil
	}
}

func testAccCheckNoSuspendedProcesses(t *testing.T, name string) rtresource.TestCheckFunc {
	return func(_ *rtterraform.State) error {
		out, err := testAccASGClient(t).DescribeAutoScalingGroups(context.Background(), &autoscaling.DescribeAutoScalingGroupsInput{
			AutoScalingGroupNames: []string{name},
		})
		if err != nil {
			return err
		}
		var names []string
		for _, p := range out.AutoScalingGroups[0].SuspendedProcesses {
			names = append(names, aws.ToString(p.ProcessName))
		}
		if len(names) > 0 {
			return fmt.Errorf("group %s still has suspended processes %s", name, strings.Join(names, ","))
		}
		return nil
	}
}

// Test (1): a template change rolls once; the next apply is a no-op.
func TestAccAutoscalingUpdatePolicy_rollsOnTemplateChange(t *testing.T) {
	testAccAutoscalingPreCheck(t)
	name := acctest.RandomWithPrefix("cfncompat-rfc009")
	base := testAccASGConfig{Name: name, InstanceType: "t4g.nano", PolicyBody: testAccRollingBody}
	changed := base
	changed.InstanceType = "t4g.micro"

	rtresource.Test(t, rtresource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		ExternalProviders:        testAccAutoscalingExternalProviders,
		Steps: []rtresource.TestStep{
			{
				Config: base.render(),
				Check: rtresource.ComposeAggregateTestCheckFunc(
					rtresource.TestCheckNoResourceAttr("cfncompat_autoscaling_update_policy.asg", "last_instance_refresh_id"),
					testAccCheckRefreshCount(t, name, 0),
					// awscc saves latest_version_number, a version number the rollback can return to.
					testAccCheckGroupTemplateVersion(t, name, "1"),
				),
			},
			{
				Config: changed.render(),
				Check: rtresource.ComposeAggregateTestCheckFunc(
					rtresource.TestCheckResourceAttr("cfncompat_autoscaling_update_policy.asg", "last_status", "Successful"),
					rtresource.TestCheckResourceAttrSet("cfncompat_autoscaling_update_policy.asg", "last_instance_refresh_id"),
					testAccCheckGroupTemplateVersion(t, name, "2"),
					// Test (6) in mode B: the only refresh is ours.
					testAccCheckRefreshCount(t, name, 1),
					testAccCheckRollingRefreshSent(t, name, "2"),
				),
			},
			{
				Config:   changed.render(),
				PlanOnly: true,
			},
		},
	})
}

// testAccCheckRollingRefreshSent asserts what test (1)'s newest refresh carried.
// field-mapping.md section 2 with testAccRollingBody on D=2, B=1, M=1, PT30S:
// Min floor(100*max(1,1)/2) = 50; M <= D-B so Max omitted; warmup 30.
func testAccCheckRollingRefreshSent(t *testing.T, name, version string) rtresource.TestCheckFunc {
	return func(s *rtterraform.State) error {
		lt, ok := s.RootModule().Resources["awscc_ec2_launch_template.lt"]
		if !ok {
			return fmt.Errorf("awscc_ec2_launch_template.lt not in state")
		}
		ltID := lt.Primary.Attributes["launch_template_id"]
		out, err := testAccASGClient(t).DescribeInstanceRefreshes(context.Background(), &autoscaling.DescribeInstanceRefreshesInput{
			AutoScalingGroupName: aws.String(name),
		})
		if err != nil {
			return err
		}
		if len(out.InstanceRefreshes) == 0 {
			return fmt.Errorf("group %s has no instance refresh", name)
		}
		r := out.InstanceRefreshes[0]
		p := r.Preferences
		if p == nil {
			return fmt.Errorf("refresh %s has no preferences", aws.ToString(r.InstanceRefreshId))
		}
		var errs []string
		check := func(field string, got, want any) {
			if got != want {
				errs = append(errs, fmt.Sprintf("%s = %v, want %v", field, got, want))
			}
		}
		check("MinHealthyPercentage", aws.ToInt32(p.MinHealthyPercentage), int32(50))
		check("MaxHealthyPercentage set", p.MaxHealthyPercentage != nil, false)
		check("SkipMatching", aws.ToBool(p.SkipMatching), true)
		check("AutoRollback", aws.ToBool(p.AutoRollback), true)
		check("InstanceWarmup", aws.ToInt32(p.InstanceWarmup), int32(30))
		check("ScaleInProtectedInstances", p.ScaleInProtectedInstances, astypes.ScaleInProtectedInstancesRefresh)
		check("StandbyInstances", p.StandbyInstances, astypes.StandbyInstancesIgnore)
		d := r.DesiredConfiguration
		if d == nil || d.LaunchTemplate == nil {
			errs = append(errs, "DesiredConfiguration has no launch template")
		} else {
			check("DesiredConfiguration.LaunchTemplate.LaunchTemplateId", aws.ToString(d.LaunchTemplate.LaunchTemplateId), ltID)
			check("DesiredConfiguration.LaunchTemplate.Version", aws.ToString(d.LaunchTemplate.Version), version)
			check("DesiredConfiguration.MixedInstancesPolicy set", d.MixedInstancesPolicy != nil, false)
		}
		if len(errs) > 0 {
			return fmt.Errorf("group %s refresh %s: %s", name, aws.ToString(r.InstanceRefreshId), strings.Join(errs, "; "))
		}
		return nil
	}
}

// Terraform wraps diagnostics at 78 columns, so the expected messages match
// any whitespace between words.

// Test (2): a refresh Auto Scaling fails is undone by AutoRollback, the group keeps
// version 1 and the change stays planned. Launch failures fail a refresh only after
// an hour of retries, so a breached alarm fails it; only that rollback says "failed and was rolled back".
func TestAccAutoscalingUpdatePolicy_autoRollback(t *testing.T) {
	testAccAutoscalingPreCheck(t)
	name := acctest.RandomWithPrefix("cfncompat-rfc009")
	alarm := fmt.Sprintf(`
resource "aws_cloudwatch_metric_alarm" "rollback" {
  alarm_name          = %[1]q
  namespace           = %[2]q
  metric_name         = %[3]q
  dimensions          = { AutoScalingGroupName = %[1]q }
  statistic           = "Maximum"
  period              = 60
  evaluation_periods  = 1
  threshold           = 1
  comparison_operator = "GreaterThanOrEqualToThreshold"
  treat_missing_data  = "notBreaching"
}
`, name, testAccAlarmNamespace, testAccAlarmMetric)
	body := `instance_refresh = {
    preferences = {
      instance_warmup     = 300
      alarm_specification = { alarms = [aws_cloudwatch_metric_alarm.rollback.alarm_name] }
    }
  }`
	base := testAccASGConfig{Name: name, InstanceType: "t4g.nano", PolicyBody: body, Timeout: 3600, Extra: alarm}
	changed := base
	changed.InstanceType = "t4g.micro"

	rtresource.Test(t, rtresource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		ExternalProviders:        testAccAutoscalingExternalProviders,
		Steps: []rtresource.TestStep{
			{Config: base.render()},
			{
				PreConfig: func() {
					testAccWaitAlarmOK(t, name)
					testAccStartAlarmBreacher(t, name)
				},
				Config:      changed.render(),
				ExpectError: regexp.MustCompile(`failed\s+and\s+was\s+rolled\s+back`),
			},
			{
				Config:             changed.render(),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				// Back to the original template: the triggers match the kept
				// state, so nothing rolls and the group is still on version 1.
				Config: base.render(),
				Check: rtresource.ComposeAggregateTestCheckFunc(
					testAccCheckGroupTemplateVersion(t, name, "1"),
					testAccCheckLatestRefreshStatus(t, name, astypes.InstanceRefreshStatusRollbackSuccessful),
				),
			},
		},
	})
}

const (
	testAccAlarmNamespace = "cfncompat/acctest"
	testAccAlarmMetric    = "RollbackTrigger"
)

// testAccWaitAlarmOK reports a 0 for the alarm's metric and waits for the
// alarm to leave INSUFFICIENT_DATA: StartInstanceRefresh refuses that state.
func testAccWaitAlarmOK(t *testing.T, name string) {
	ctx := context.Background()
	cw := cloudwatch.NewFromConfig(testAccAWSConfig(t))
	for end := time.Now().Add(10 * time.Minute); time.Now().Before(end); time.Sleep(15 * time.Second) {
		if err := testAccPutAlarmMetric(ctx, cw, name, 0); err != nil {
			t.Logf("PutMetricData: %v", err)
		}
		out, err := cw.DescribeAlarms(ctx, &cloudwatch.DescribeAlarmsInput{AlarmNames: []string{name}})
		if err == nil && len(out.MetricAlarms) == 1 && out.MetricAlarms[0].StateValue == cwtypes.StateValueOk {
			return
		}
	}
	t.Fatalf("alarm %s did not reach OK within 10 minutes", name)
}

func testAccPutAlarmMetric(ctx context.Context, cw *cloudwatch.Client, name string, value float64) error {
	_, err := cw.PutMetricData(ctx, &cloudwatch.PutMetricDataInput{
		Namespace: aws.String(testAccAlarmNamespace),
		MetricData: []cwtypes.MetricDatum{{
			MetricName: aws.String(testAccAlarmMetric),
			Dimensions: []cwtypes.Dimension{{Name: aws.String("AutoScalingGroupName"), Value: aws.String(name)}},
			Value:      aws.Float64(value),
		}},
	})
	return err
}

// testAccStartAlarmBreacher runs testAccBreachAlarmDuringRefresh in the
// background. Its clients are built here, on the test goroutine; cleanup
// cancels it, waits for it to exit and reports its error.
func testAccStartAlarmBreacher(t *testing.T, name string) {
	asg := testAccASGClient(t)
	cw := cloudwatch.NewFromConfig(testAccAWSConfig(t))
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- testAccBreachAlarmDuringRefresh(ctx, asg, cw, name) }()
	t.Cleanup(func() {
		cancel()
		if err := <-result; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("breaching alarm %s: %v", name, err)
		}
	})
}

// testAccBreachAlarmDuringRefresh waits for a refresh to run on the group (the
// alarm must be OK when it starts), then breaches the alarm's metric until the
// refresh ends, ctx is cancelled or 20 minutes pass. It must not touch t.
func testAccBreachAlarmDuringRefresh(ctx context.Context, asg *autoscaling.Client, cw *cloudwatch.Client, name string) error {
	started, breached := false, false
	var lastErr error
	for end := time.Now().Add(20 * time.Minute); time.Now().Before(end); {
		out, err := asg.DescribeInstanceRefreshes(ctx, &autoscaling.DescribeInstanceRefreshesInput{AutoScalingGroupName: aws.String(name)})
		if err != nil {
			lastErr = err
		} else if len(out.InstanceRefreshes) > 0 {
			running := !asgRefreshTerminal(out.InstanceRefreshes[0].Status)
			if started && !running {
				if !breached {
					return fmt.Errorf("the refresh ended before any breach was reported: %v", lastErr)
				}
				return nil
			}
			if running {
				started = true
				if err := testAccPutAlarmMetric(ctx, cw, name, 1); err != nil {
					lastErr = err
				} else {
					breached = true
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(15 * time.Second):
		}
	}
	return fmt.Errorf("no refresh ran to an end within 20 minutes (started %t): %v", started, lastErr)
}

// StartInstanceRefresh validates the desired configuration up front: an AMI that
// cannot run on the instance type is refused before any instance is touched, the
// suspended processes are resumed, and the change stays planned.
func TestAccAutoscalingUpdatePolicy_unlaunchableTemplateRefused(t *testing.T) {
	testAccAutoscalingPreCheck(t)
	name := acctest.RandomWithPrefix("cfncompat-rfc009")
	body := `rolling_update = {
    max_batch_size    = 1
    suspend_processes = ["AZRebalance", "ScheduledActions"]
  }`
	base := testAccASGConfig{Name: name, InstanceType: "t4g.nano", PolicyBody: body}
	broken := base
	broken.X86Image = true

	rtresource.Test(t, rtresource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		ExternalProviders:        testAccAutoscalingExternalProviders,
		Steps: []rtresource.TestStep{
			{Config: base.render()},
			{
				Config:      broken.render(),
				ExpectError: regexp.MustCompile(`does\s+not\s+match\s+the\s+architecture`),
			},
			{
				Config:             broken.render(),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				// The framework skips Check on PlanOnly steps, so the state left by the
				// refused apply is asserted here; returning to base rolls nothing.
				Config: base.render(),
				Check: rtresource.ComposeAggregateTestCheckFunc(
					testAccCheckRefreshCount(t, name, 0),
					testAccCheckNoSuspendedProcesses(t, name),
					testAccCheckGroupTemplateVersion(t, name, "1"),
				),
			},
		},
	})
}

// Test (3): the interrupt path. A Ctrl-C cannot be sent from the test harness,
// so the timeout, which takes the same rollback path, stands in for it. A
// PT3M warmup keeps the two-instance refresh running past the 2-minute
// timeout yet lets the rollback settle within the 10-minute grace period.
func TestAccAutoscalingUpdatePolicy_timeoutRollsBack(t *testing.T) {
	testAccAutoscalingPreCheck(t)
	name := acctest.RandomWithPrefix("cfncompat-rfc009")
	slow := `rolling_update = {
    max_batch_size = 1
    pause_time     = "PT3M"
  }`
	base := testAccASGConfig{Name: name, InstanceType: "t4g.nano", PolicyBody: slow, Timeout: 120}
	changed := base
	changed.InstanceType = "t4g.micro"

	rtresource.Test(t, rtresource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		ExternalProviders:        testAccAutoscalingExternalProviders,
		Steps: []rtresource.TestStep{
			{Config: base.render()},
			{
				Config:      changed.render(),
				ExpectError: regexp.MustCompile(`timeout\s+of\s+2m0s\s+was\s+reached[\s\S]*so\s+it\s+was\s+rolled\s+back`),
			},
			{
				Config:             changed.render(),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: base.render(),
				Check: rtresource.ComposeAggregateTestCheckFunc(
					testAccCheckGroupTemplateVersion(t, name, "1"),
					testAccCheckLatestRefreshStatus(t, name, astypes.InstanceRefreshStatusRollbackSuccessful),
				),
			},
		},
	})
}

// Test (4): suspending CDK's default process list, HealthCheck included, does
// not stall the refresh, and everything suspended is resumed.
func TestAccAutoscalingUpdatePolicy_suspendProcesses(t *testing.T) {
	testAccAutoscalingPreCheck(t)
	name := acctest.RandomWithPrefix("cfncompat-rfc009")
	body := `rolling_update = {
    max_batch_size    = 1
    suspend_processes = ["HealthCheck", "ReplaceUnhealthy", "AZRebalance", "AlarmNotification", "ScheduledActions", "InstanceRefresh"]
  }`
	base := testAccASGConfig{Name: name, InstanceType: "t4g.nano", PolicyBody: body}
	changed := base
	changed.InstanceType = "t4g.micro"

	rtresource.Test(t, rtresource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		ExternalProviders:        testAccAutoscalingExternalProviders,
		Steps: []rtresource.TestStep{
			{Config: base.render()},
			{
				Config: changed.render(),
				Check: rtresource.ComposeAggregateTestCheckFunc(
					rtresource.TestCheckResourceAttr("cfncompat_autoscaling_update_policy.asg", "last_status", "Successful"),
					testAccCheckNoSuspendedProcesses(t, name),
				),
			},
		},
	})
}

// Test (5): scale-in protected instances are replaced, as CloudFormation's
// rolling update ignores protection. ECS managed termination protection sets
// the same flag; the ECS capacity provider itself is not exercised here.
func TestAccAutoscalingUpdatePolicy_scaleInProtected(t *testing.T) {
	testAccAutoscalingPreCheck(t)
	name := acctest.RandomWithPrefix("cfncompat-rfc009")
	base := testAccASGConfig{Name: name, InstanceType: "t4g.nano", PolicyBody: testAccRollingBody, Protected: true}
	changed := base
	changed.InstanceType = "t4g.micro"
	var before []string

	rtresource.Test(t, rtresource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		ExternalProviders:        testAccAutoscalingExternalProviders,
		Steps: []rtresource.TestStep{
			{
				Config: base.render(),
				Check: rtresource.ComposeTestCheckFunc(
					testAccCaptureGroupInstances(t, name, &before),
					testAccCheckInstancesProtected(t, name),
				),
			},
			{
				Config: changed.render(),
				Check: rtresource.ComposeAggregateTestCheckFunc(
					rtresource.TestCheckResourceAttr("cfncompat_autoscaling_update_policy.asg", "last_status", "Successful"),
					testAccCheckGroupTemplateVersion(t, name, "2"),
					testAccCheckReplacedByRefresh(t, name, "template change", &before),
				),
			},
			{
				// The Cloud Control delete handler waits for protected instances
				// that never terminate, so the protection is lifted before destroy.
				PreConfig: func() { testAccUnprotectInstances(t, name) },
				Config:    changed.render(),
			},
		},
	})
}

// testAccCheckInstancesProtected asserts every instance in the group is
// protected from scale in, so the refresh has protection to override. On
// 2026-12-04 DescribeAutoScalingGroups reported a just-launched instance of a
// group created with NewInstancesProtectedFromScaleIn unprotected, then
// protected with no SetInstanceProtection call, so this polls for up to 5 min.
func testAccCheckInstancesProtected(t *testing.T, name string) rtresource.TestCheckFunc {
	return func(_ *rtterraform.State) error {
		var unprotected []string
		for end := time.Now().Add(5 * time.Minute); ; time.Sleep(10 * time.Second) {
			out, err := testAccASGClient(t).DescribeAutoScalingGroups(context.Background(), &autoscaling.DescribeAutoScalingGroupsInput{
				AutoScalingGroupNames: []string{name},
			})
			if err != nil {
				return err
			}
			if len(out.AutoScalingGroups) != 1 || len(out.AutoScalingGroups[0].Instances) == 0 {
				return fmt.Errorf("group %s has no instances", name)
			}
			unprotected = nil
			for _, i := range out.AutoScalingGroups[0].Instances {
				if !aws.ToBool(i.ProtectedFromScaleIn) {
					unprotected = append(unprotected, fmt.Sprintf("%s (%s)", aws.ToString(i.InstanceId), i.LifecycleState))
				}
			}
			if len(unprotected) == 0 {
				return nil
			}
			t.Logf("group %s: not yet protected from scale in: %v", name, unprotected)
			if time.Now().After(end) {
				return fmt.Errorf("group %s: instances not protected from scale in after 5 min: %v", name, unprotected)
			}
		}
	}
}

func testAccUnprotectInstances(t *testing.T, name string) {
	ctx := context.Background()
	client := testAccASGClient(t)
	out, err := client.DescribeAutoScalingGroups(ctx, &autoscaling.DescribeAutoScalingGroupsInput{AutoScalingGroupNames: []string{name}})
	if err != nil || len(out.AutoScalingGroups) != 1 {
		t.Fatalf("describing group %s: %v", name, err)
	}
	var ids []string
	for _, i := range out.AutoScalingGroups[0].Instances {
		ids = append(ids, aws.ToString(i.InstanceId))
	}
	if len(ids) == 0 {
		return
	}
	if _, err := client.SetInstanceProtection(ctx, &autoscaling.SetInstanceProtectionInput{
		AutoScalingGroupName: aws.String(name), InstanceIds: ids, ProtectedFromScaleIn: aws.Bool(false),
	}); err != nil {
		t.Fatalf("lifting scale-in protection in group %s: %v", name, err)
	}
}

// Test (6): a Cloud Control group update that switches the template starts no
// instance refresh by itself. The update is a hand-built patch, so this covers
// the Cloud Control handler, not awscc's update path.
func TestAccAutoscalingUpdatePolicy_cloudControlStartsNoRefresh(t *testing.T) {
	testAccAutoscalingPreCheck(t)
	name := acctest.RandomWithPrefix("cfncompat-rfc009")
	base := testAccASGConfig{Name: name, InstanceType: "t4g.nano", WithoutPolicy: true}
	changed := base
	changed.InstanceType = "t4g.micro"

	rtresource.Test(t, rtresource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		ExternalProviders:        testAccAutoscalingExternalProviders,
		Steps: []rtresource.TestStep{
			{
				Config: base.render(),
				Check:  testAccCheckGroupTemplateVersion(t, name, "1"),
			},
			{
				// awscc keeps latest_version_number from state at plan and does not
				// re-read it after the template update, so the group only sees the
				// new version on the next refresh: this apply leaves it on 1.
				Config:             changed.render(),
				ExpectNonEmptyPlan: true,
				Check:              testAccCheckGroupTemplateVersion(t, name, "1"),
			},
			{
				// The switch awscc would plan next (LaunchTemplate/Version 1 -> 2),
				// sent to Cloud Control directly (see testAccCloudControlUpdateGroup),
				// after which the awscc config matches the group again.
				PreConfig: func() {
					if err := testAccCloudControlUpdateGroup(t, name, []map[string]any{
						{"op": "replace", "path": "/LaunchTemplate/Version", "value": "2"},
					}); err != nil {
						t.Fatalf("Cloud Control update of group %s: %v", name, err)
					}
				},
				Config: changed.render(),
				Check: rtresource.ComposeAggregateTestCheckFunc(
					testAccCheckGroupTemplateVersion(t, name, "2"),
					testAccCheckRefreshCount(t, name, 0),
				),
			},
		},
	})
}

// The empty-group path: with desired capacity 0 no refresh starts, and the
// policy saves the new template on the group with UpdateAutoScalingGroup.
func TestAccAutoscalingUpdatePolicy_emptyGroupSavesTemplate(t *testing.T) {
	testAccAutoscalingPreCheck(t)
	name := acctest.RandomWithPrefix("cfncompat-rfc009")
	base := testAccASGConfig{Name: name, InstanceType: "t4g.nano", PolicyBody: testAccRollingBody, Empty: true}
	changed := base
	changed.InstanceType = "t4g.micro"

	rtresource.Test(t, rtresource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		ExternalProviders:        testAccAutoscalingExternalProviders,
		Steps: []rtresource.TestStep{
			{
				Config: base.render(),
				Check:  testAccCheckGroupTemplateVersion(t, name, "1"),
			},
			{
				Config: changed.render(),
				Check: rtresource.ComposeAggregateTestCheckFunc(
					rtresource.TestCheckResourceAttr("cfncompat_autoscaling_update_policy.asg", "last_status", "Skipped"),
					rtresource.TestCheckNoResourceAttr("cfncompat_autoscaling_update_policy.asg", "last_instance_refresh_id"),
					testAccCheckGroupTemplateVersion(t, name, "2"),
					testAccCheckRefreshCount(t, name, 0),
				),
			},
			{Config: changed.render(), PlanOnly: true},
		},
	})
}

// A subnet-only trigger change must replace every instance (SkipMatching
// false): skip matching sees an unchanged template and would replace nothing.
// Adding a subnet keeps the old instances' subnets valid, so only the refresh replaces them.
func TestAccAutoscalingUpdatePolicy_subnetChangeReplaces(t *testing.T) {
	testAccAutoscalingPreCheck(t)
	name := acctest.RandomWithPrefix("cfncompat-rfc009")
	base := testAccASGConfig{Name: name, InstanceType: "t4g.nano", PolicyBody: testAccRollingBody,
		Subnets: "slice(sort(data.aws_subnets.default.ids), 0, 2)"}
	changed := base
	changed.Subnets = "slice(sort(data.aws_subnets.default.ids), 0, 3)"
	var before []string

	rtresource.Test(t, rtresource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		ExternalProviders:        testAccAutoscalingExternalProviders,
		Steps: []rtresource.TestStep{
			{
				Config: base.render(),
				Check:  testAccCaptureGroupInstances(t, name, &before),
			},
			{
				// The subnet change goes to Cloud Control as a hand-built patch (see
				// testAccCloudControlUpdateGroup), not through awscc; the config then
				// matches and only the trigger moves.
				PreConfig: func() {
					subnets, err := testAccDefaultSubnets(t, 3)
					if err == nil {
						err = testAccCloudControlUpdateGroup(t, name, []map[string]any{
							{"op": "replace", "path": "/VPCZoneIdentifier", "value": subnets},
						})
					}
					if err != nil {
						t.Fatalf("changing the subnets of group %s: %v", name, err)
					}
				},
				Config: changed.render(),
				Check: rtresource.ComposeAggregateTestCheckFunc(
					rtresource.TestCheckResourceAttr("cfncompat_autoscaling_update_policy.asg", "last_status", "Successful"),
					testAccCheckRefreshCount(t, name, 1),
					testAccCheckGroupTemplateVersion(t, name, "1"),
					testAccCheckLatestRefreshSkipMatching(t, name, false),
					testAccCheckReplacedByRefresh(t, name, "subnet change", &before),
				),
			},
			{Config: changed.render(), PlanOnly: true},
		},
	})
}

func testAccCaptureGroupInstances(t *testing.T, name string, into *[]string) rtresource.TestCheckFunc {
	return func(_ *rtterraform.State) error {
		// The group exists before its instances launch: wait for the full count.
		for end := time.Now().Add(5 * time.Minute); ; time.Sleep(10 * time.Second) {
			out, err := testAccASGClient(t).DescribeAutoScalingGroups(context.Background(), &autoscaling.DescribeAutoScalingGroupsInput{
				AutoScalingGroupNames: []string{name},
			})
			if err != nil {
				return err
			}
			g := out.AutoScalingGroups[0]
			*into = nil
			for _, i := range g.Instances {
				*into = append(*into, aws.ToString(i.InstanceId))
			}
			if len(*into) > 0 && len(*into) == int(aws.ToInt32(g.DesiredCapacity)) {
				t.Logf("group %s instances before the change: %v", name, *into)
				return nil
			}
			if time.Now().After(end) {
				return fmt.Errorf("group %s has %d instances, want %d", name, len(*into), aws.ToInt32(g.DesiredCapacity))
			}
		}
	}
}

// testAccCheckReplacedByRefresh asserts that none of the earlier instances is
// left and that each one's termination was caused by an instance refresh.
// change names what the caller changed, for the error message.
func testAccCheckReplacedByRefresh(t *testing.T, name, change string, before *[]string) rtresource.TestCheckFunc {
	return func(_ *rtterraform.State) error {
		client := testAccASGClient(t)
		out, err := client.DescribeAutoScalingGroups(context.Background(), &autoscaling.DescribeAutoScalingGroupsInput{
			AutoScalingGroupNames: []string{name},
		})
		if err != nil {
			return err
		}
		current := map[string]bool{}
		for _, i := range out.AutoScalingGroups[0].Instances {
			current[aws.ToString(i.InstanceId)] = true
		}
		acts, err := client.DescribeScalingActivities(context.Background(), &autoscaling.DescribeScalingActivitiesInput{
			AutoScalingGroupName: aws.String(name),
		})
		if err != nil {
			return err
		}
		for _, id := range *before {
			if current[id] {
				return fmt.Errorf("group %s still has instance %s after the %s", name, id, change)
			}
			byRefresh := false
			for _, a := range acts.Activities {
				if strings.Contains(aws.ToString(a.Description), "Terminating EC2 instance: "+id) {
					t.Logf("termination of %s: %s", id, aws.ToString(a.Cause))
					byRefresh = byRefresh || strings.Contains(aws.ToString(a.Cause), "instance refresh")
				}
			}
			if !byRefresh {
				return fmt.Errorf("group %s: no termination of %s was caused by an instance refresh", name, id)
			}
		}
		return nil
	}
}

// No AWS: create and a policy-only change make no AWS call, so this runs in
// the credential-less CI acceptance matrix and checks plan consistency.
func TestAccAutoscalingUpdatePolicy_lifecycleWithoutAWS(t *testing.T) {
	cfg := func(batch int) string {
		return fmt.Sprintf(`
provider "cfncompat" {
  region                  = "us-east-1"
  skip_metadata_api_check = true
}

resource "cfncompat_autoscaling_update_policy" "asg" {
  auto_scaling_group_name = "no-such-group"
  launch_template = { launch_template_id = "lt-0123456789abcdef0" }
  triggers = { launch_template = "h1" }
  rolling_update = { max_batch_size = %d }
}
`, batch)
	}
	rtresource.Test(t, rtresource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []rtresource.TestStep{
			{
				Config:      strings.Replace(cfg(3), "rolling_update = { max_batch_size = 3 }", "", 1),
				ExpectError: regexp.MustCompile(`exactly one of rolling_update and instance_refresh`),
			},
			{
				Config: cfg(1),
				Check: rtresource.ComposeAggregateTestCheckFunc(
					rtresource.TestCheckResourceAttr("cfncompat_autoscaling_update_policy.asg", "id", "no-such-group"),
					rtresource.TestCheckResourceAttr("cfncompat_autoscaling_update_policy.asg", "timeout", "129600"),
					rtresource.TestCheckNoResourceAttr("cfncompat_autoscaling_update_policy.asg", "last_status"),
				),
			},
			{
				Config: cfg(3),
				Check:  rtresource.TestCheckResourceAttr("cfncompat_autoscaling_update_policy.asg", "rolling_update.max_batch_size", "3"),
			},
			{Config: cfg(3), PlanOnly: true},
			{
				// The trigger is unknown at plan (terraform_data is created in this
				// step) and resolves to the recorded "h1": the update must roll
				// nothing. A roll would fail here, with no credentials and no group.
				Config: cfgUnknownTrigger("a"),
				ConfigPlanChecks: rtresource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("cfncompat_autoscaling_update_policy.asg", plancheck.ResourceActionUpdate),
					plancheck.ExpectUnknownValue("cfncompat_autoscaling_update_policy.asg", tfjsonpath.New("triggers").AtMapKey("launch_template")),
				}},
				Check: rtresource.ComposeAggregateTestCheckFunc(
					rtresource.TestCheckResourceAttr("cfncompat_autoscaling_update_policy.asg", "triggers.launch_template", "h1"),
					rtresource.TestCheckNoResourceAttr("cfncompat_autoscaling_update_policy.asg", "last_status"),
				),
			},
			{
				// Replacing terraform_data makes the trigger unknown again.
				Config: cfgUnknownTrigger("b"),
				ConfigPlanChecks: rtresource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectUnknownValue("cfncompat_autoscaling_update_policy.asg", tfjsonpath.New("triggers").AtMapKey("launch_template")),
				}},
				Check: rtresource.TestCheckNoResourceAttr("cfncompat_autoscaling_update_policy.asg", "last_status"),
			},
		},
	})
}

func cfgUnknownTrigger(replace string) string {
	return fmt.Sprintf(`
provider "cfncompat" {
  region                  = "us-east-1"
  skip_metadata_api_check = true
}

resource "terraform_data" "lt" {
  input            = "h1"
  triggers_replace = [%q]
}

resource "cfncompat_autoscaling_update_policy" "asg" {
  auto_scaling_group_name = "no-such-group"
  launch_template = { launch_template_id = "lt-0123456789abcdef0" }
  triggers = { launch_template = terraform_data.lt.output }
  rolling_update = { max_batch_size = 3 }
}
`, replace)
}
