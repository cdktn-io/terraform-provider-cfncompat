// Copyright (c) 2026 cdktn-io
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	astypes "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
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
	ImageID        string // empty means the current AL2023 arm64 AMI
	Protected      bool
	PolicyBody     string // the rolling_update or instance_refresh block
	Timeout        int
	WithoutPolicy  bool // test (6): no policy, and the group owns its template
	DesiredInstNum int
}

func (c testAccASGConfig) render() string {
	image := `data.cfncompat_ssm_parameter_value.ami.value`
	if c.ImageID != "" {
		image = fmt.Sprintf("%q", c.ImageID)
	}
	desired := c.DesiredInstNum
	if desired == 0 {
		desired = 2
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
  vpc_zone_identifier     = data.aws_subnets.default.ids
  new_instances_protected_from_scale_in = %[5]t
  launch_template = {
    launch_template_id = awscc_ec2_launch_template.lt.launch_template_id
    version            = awscc_ec2_launch_template.lt.latest_version_number
  }
  %[6]s
}
%[7]s
`, c.Name, image, c.InstanceType, desired, c.Protected, lifecycle, policy)
}

const testAccRollingBody = `rolling_update = {
    max_batch_size           = 1
    min_instances_in_service = 1
    pause_time               = "PT30S"
  }`

func testAccASGClient(t *testing.T) *autoscaling.Client {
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
	return autoscaling.NewFromConfig(awsCfg)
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
		if got := aws.ToString(out.AutoScalingGroups[0].LaunchTemplate.Version); got != want {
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
				),
			},
			{
				Config:   changed.render(),
				PlanOnly: true,
			},
		},
	})
}

// Terraform wraps diagnostics at 78 columns, so the expected messages match
// any whitespace between words.

// Test (2): an AMI that cannot launch fails the refresh; AutoRollback keeps
// the group on the old version, and the next plan shows the change again.
// Only Auto Scaling's own rollback says "failed and was rolled back": the
// provider's timeout rollback words it differently.
func TestAccAutoscalingUpdatePolicy_autoRollback(t *testing.T) {
	testAccAutoscalingPreCheck(t)
	name := acctest.RandomWithPrefix("cfncompat-rfc009")
	base := testAccASGConfig{Name: name, InstanceType: "t4g.nano", PolicyBody: testAccRollingBody, Timeout: 3600}
	broken := base
	broken.ImageID = "ami-00000000000000000"

	rtresource.Test(t, rtresource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		ExternalProviders:        testAccAutoscalingExternalProviders,
		Steps: []rtresource.TestStep{
			{Config: base.render()},
			{
				Config:      broken.render(),
				ExpectError: regexp.MustCompile(`failed\s+and\s+was\s+rolled\s+back`),
			},
			{
				Config:             broken.render(),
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

	rtresource.Test(t, rtresource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		ExternalProviders:        testAccAutoscalingExternalProviders,
		Steps: []rtresource.TestStep{
			{Config: base.render()},
			{
				Config: changed.render(),
				Check: rtresource.ComposeAggregateTestCheckFunc(
					rtresource.TestCheckResourceAttr("cfncompat_autoscaling_update_policy.asg", "last_status", "Successful"),
					testAccCheckGroupTemplateVersion(t, name, "2"),
				),
			},
		},
	})
}

// Test (6): an awscc (Cloud Control) group update that switches the template
// starts no instance refresh by itself, so mode A cannot double-roll.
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
			{Config: base.render()},
			{
				Config: changed.render(),
				Check: rtresource.ComposeAggregateTestCheckFunc(
					testAccCheckGroupTemplateVersion(t, name, "2"),
					testAccCheckRefreshCount(t, name, 0),
				),
			},
		},
	})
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
