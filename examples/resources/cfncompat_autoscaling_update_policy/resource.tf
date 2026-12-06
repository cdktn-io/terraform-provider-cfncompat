terraform {
  required_providers {
    cfncompat = {
      source = "cdktn-io/cfncompat"
    }
    awscc = {
      source = "hashicorp/awscc"
    }
  }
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

# The group keeps its launch template on create; afterwards the update policy
# owns the switch, so the group must not change the template by itself.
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

# CloudFormation's AutoScalingRollingUpdate:
#   UpdatePolicy:
#     AutoScalingRollingUpdate:
#       MaxBatchSize: 2
#       MinInstancesInService: 1
#       PauseTime: PT5M
#       SuspendProcesses: [HealthCheck, ReplaceUnhealthy, AZRebalance, AlarmNotification, ScheduledActions, InstanceRefresh]
resource "cfncompat_autoscaling_update_policy" "web" {
  auto_scaling_group_name = awscc_autoscaling_auto_scaling_group.web.auto_scaling_group_name

  # The desired configuration: version unset means the latest version number,
  # resolved at apply time. AutoRollback is requested with it.
  launch_template = {
    launch_template_id = awscc_ec2_launch_template.web.launch_template_id
  }

  # CloudFormation's roll triggers. The template is hashed from its data, not
  # from latest_version_number, which awscc reports as its old value at plan.
  triggers = {
    launch_template     = sha256(jsonencode([awscc_ec2_launch_template.web.launch_template_id, awscc_ec2_launch_template.web.launch_template_data]))
    vpc_zone_identifier = join(",", awscc_autoscaling_auto_scaling_group.web.vpc_zone_identifier)
    placement_group     = ""
  }

  rolling_update = {
    max_batch_size           = 2
    min_instances_in_service = 1
    pause_time               = "PT5M"
    suspend_processes        = ["HealthCheck", "ReplaceUnhealthy", "AZRebalance", "AlarmNotification", "ScheduledActions", "InstanceRefresh"]
  }
}

# CloudFormation's AutoScalingInstanceRefresh is passed through instead:
#
#   instance_refresh = {
#     strategy = "Rolling"
#     preferences = {
#       min_healthy_percentage = 90
#       max_healthy_percentage = 110
#       checkpoint_percentages = [50, 100]
#       checkpoint_delay       = 600
#     }
#   }

# Anything that reads the group waits for the roll, as in CloudFormation.
output "group_name" {
  value      = awscc_autoscaling_auto_scaling_group.web.auto_scaling_group_name
  depends_on = [cfncompat_autoscaling_update_policy.web]
}
