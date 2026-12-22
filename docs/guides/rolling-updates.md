---
page_title: "Rolling updates of Auto Scaling groups"
subcategory: ""
description: |-
  How to replace the instances of an Auto Scaling group when its launch template changes, with rollback.
---

# Rolling updates of Auto Scaling groups

When a launch template changes, the instances of an Auto Scaling group keep running with the old version. CloudFormation replaces them with the `AutoScalingRollingUpdate` policy. `cfncompat_autoscaling_update_policy` does this in Terraform: it runs one instance refresh, waits for the result, and rolls back if the refresh fails.

It applies to `cfncompat` 0.4.0 and later. If you manage the group with `awscc`, use `cdktn-io/awscc` 1.112.0 or later. With `hashicorp/awscc` (seen with 1.111.0), changes to the group itself, such as `max_size`, fail with `Setting SuspendedProcesses is currently not available`.

## Set up the group and the policy

```terraform
terraform {
  required_providers {
    awscc = {
      source  = "cdktn-io/awscc"
      version = "~> 1.112"
    }
    cfncompat = {
      source  = "cdktn-io/cfncompat"
      version = "~> 0.4"
    }
  }
}

provider "awscc" {
  region = "us-east-1"
}

provider "cfncompat" {
  region = "us-east-1"
}

variable "subnet_ids" {
  type = list(string)
}

data "cfncompat_ssm_parameter_value" "ami" {
  name       = "/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-arm64"
  value_type = "AWS::EC2::Image::Id"
}

resource "awscc_ec2_launch_template" "web" {
  launch_template_data = {
    image_id      = data.cfncompat_ssm_parameter_value.ami.value
    instance_type = "t4g.small"
  }
}

resource "awscc_autoscaling_auto_scaling_group" "web" {
  min_size            = "2"
  max_size            = "6"
  vpc_zone_identifier = var.subnet_ids
  launch_template = {
    launch_template_id = awscc_ec2_launch_template.web.launch_template_id
    version            = awscc_ec2_launch_template.web.latest_version_number
  }

  lifecycle {
    ignore_changes = [launch_template, mixed_instances_policy]
  }
}

resource "cfncompat_autoscaling_update_policy" "web" {
  auto_scaling_group_name = awscc_autoscaling_auto_scaling_group.web.auto_scaling_group_name

  launch_template = {
    launch_template_id = awscc_ec2_launch_template.web.launch_template_id
  }

  triggers = {
    launch_template = sha256(jsonencode([
      awscc_ec2_launch_template.web.launch_template_id,
      awscc_ec2_launch_template.web.launch_template_data,
    ]))
    vpc_zone_identifier = join(",", awscc_autoscaling_auto_scaling_group.web.vpc_zone_identifier)
  }

  rolling_update = {
    max_batch_size           = 1
    min_instances_in_service = 1
    pause_time               = "PT5M"
  }

  timeout = 7200
}
```

Three parts of this example matter:

- **`ignore_changes` on the group.** The policy switches the launch template, and only when the refresh succeeds. Without `ignore_changes`, the group switches first, and there is nothing to roll back to.
- **`triggers` with a hash of the template data.** A refresh runs only when a value in `triggers` changes. `latest_version_number` does not work here, because the plan still shows its old value.
- **No `version` in the policy's `launch_template`.** The provider then uses the latest version number at apply time. `$Latest` and `$Default` are refused, because Auto Scaling cannot roll back with them.

~> **NOTE:** Creating the policy never rolls the group. If the group already exists, apply the policy first and change the launch template in a later apply. If you do both in one apply, the group stays on the old template until the next change.

## Make other resources wait for the roll

```terraform
output "group_name" {
  value      = awscc_autoscaling_auto_scaling_group.web.auto_scaling_group_name
  depends_on = [cfncompat_autoscaling_update_policy.web]
}
```

A reference to the group alone does not wait. Add the same `depends_on` to every resource that needs the new instances.

## What a failed roll does

The apply fails, Auto Scaling puts the old launch template back, and the next plan shows the same change again. Fix the template, or revert it, and apply again.

- **Launch failures are slow to show.** Auto Scaling [tries for one hour](https://docs.aws.amazon.com/autoscaling/ec2/userguide/instance-refresh-rollback.html) before it fails a refresh whose instances do not start. A CloudWatch alarm fails it faster. Use `instance_refresh` with `preferences.alarm_specification` in place of `rolling_update` for that.
- **`timeout` and Ctrl-C also roll back.** The default timeout is 36 hours. Set a lower one.
- **A refresh that is already running is an error.** The provider does not cancel it.
- **Credentials must last.** A refresh can take longer than a temporary session. Use an `assume_role` block in the provider, so that the credentials renew themselves.

## AMI ids from Parameter Store

Read the AMI id with `cfncompat_ssm_parameter_value`, as above. Do not write `resolve:ssm:...` into the launch template: Auto Scaling [cannot roll back](https://docs.aws.amazon.com/autoscaling/ec2/userguide/instance-refresh-rollback.html) to such a template.

## Mixed instances policies

Pass the policy as JSON in `mixed_instances_policy_json` instead of `launch_template`, and add its text to `triggers`. Write numbers and booleans as JSON numbers and booleans, not as strings.

## Not supported yet

`WaitOnResourceSignals`, `MinSuccessfulInstancesPercent` and `MinActiveInstancesPercent` have no counterpart in 0.4.0.
