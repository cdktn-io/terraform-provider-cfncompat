# CreationPolicy.ResourceSignal { Count = 1, Timeout = PT10M } on an instance
# whose user data runs cfn-signal against cfncompat_wait_condition_handle.web.
resource "cfncompat_wait_condition" "web" {
  handle_id         = cfncompat_wait_condition_handle.web.id
  handle_expires_at = cfncompat_wait_condition_handle.web.expires_at
  signal_count      = 1
  timeout           = 600

  target = {
    type = "AWS::EC2::Instance"
    id   = aws_instance.web.id
  }
}

# Resources that must wait for the instance depend on the wait condition.
resource "aws_lb_target_group_attachment" "web" {
  target_group_arn = "arn:aws:elasticloadbalancing:us-east-1:123456789012:targetgroup/web/0123456789abcdef"
  target_id        = aws_instance.web.id
  depends_on       = [cfncompat_wait_condition.web]
}

# An Auto Scaling group: AutoScalingCreationPolicy.MinSuccessfulInstancesPercent.
resource "cfncompat_wait_condition" "fleet" {
  handle_id         = cfncompat_wait_condition_handle.fleet.id
  handle_expires_at = cfncompat_wait_condition_handle.fleet.expires_at
  signal_count      = 4 # the group's desired capacity
  timeout           = 900

  target = {
    type                             = "AWS::AutoScaling::AutoScalingGroup"
    id                               = aws_autoscaling_group.fleet.name
    min_successful_instances_percent = 75
  }
}

# A plain AWS::CloudFormation::WaitCondition, Count 2, with its Data attribute.
resource "cfncompat_wait_condition" "setup" {
  handle_id         = cfncompat_wait_condition_handle.setup.id
  handle_expires_at = cfncompat_wait_condition_handle.setup.expires_at
  signal_count      = 2
  timeout           = 1800
}

output "setup_data" {
  # {"<UniqueId>":"<Data>", ...}, as Fn::GetAtt <WaitCondition>.Data
  value = jsondecode(cfncompat_wait_condition.setup.data)
}
