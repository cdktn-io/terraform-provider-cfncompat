---
page_title: "Waiting for instances with cfn-signal"
subcategory: ""
description: |-
  How to make Terraform wait until an instance reports success with cfn-signal, as CreationPolicy and WaitCondition do.
---

# Waiting for instances with cfn-signal

Terraform sees an instance as created when EC2 reports it as running, not when its user data has finished. In CloudFormation, `CreationPolicy` and `AWS::CloudFormation::WaitCondition` close this gap. This guide shows how to do the same with the unmodified `cfn-signal` helper.

It applies to `cfncompat` 0.4.0 and later.

## How it works

1. `cfncompat_wait_condition_handle` creates a presigned S3 URL.
2. The instance runs `cfn-signal` with that URL. It needs no IAM permissions, only a network route to S3.
3. `cfncompat_wait_condition` waits until enough success signals have arrived. It fails on a failure signal or at the timeout.

## Create the bucket

Every signal is written to the same S3 key, so the bucket must have versioning enabled. Use a separate bucket, not the response bucket of custom resources.

```terraform
terraform {
  required_providers {
    aws = {
      source = "hashicorp/aws"
    }
    cfncompat = {
      source  = "cdktn-io/cfncompat"
      version = "~> 0.4"
    }
  }
}

provider "aws" {
  region = "us-east-1"
}

provider "cfncompat" {
  region = "us-east-1"
}

resource "aws_s3_bucket" "signals" {
  bucket = "my-app-signals"
}

resource "aws_s3_bucket_versioning" "signals" {
  bucket = aws_s3_bucket.signals.id
  versioning_configuration {
    status = "Enabled"
  }
}
```

A destroy of the handle deletes all its signals, so Terraform can delete the bucket afterwards.

## Signal from user data and wait

```terraform
variable "subnet_id" {
  type = string
}

data "cfncompat_ssm_parameter_value" "ami" {
  name       = "/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-arm64"
  value_type = "AWS::EC2::Image::Id"
}

resource "cfncompat_wait_condition_handle" "web" {
  bucket     = aws_s3_bucket.signals.id
  key_prefix = "my-app/web/"

  # Everything that replaces the instance also creates a new URL.
  generation = sha256(jsonencode([
    data.cfncompat_ssm_parameter_value.ami.value,
    var.subnet_id,
  ]))

  depends_on = [aws_s3_bucket_versioning.signals]
}

resource "aws_instance" "web" {
  ami           = data.cfncompat_ssm_parameter_value.ami.value
  instance_type = "t4g.small"
  subnet_id     = var.subnet_id
  user_data     = <<-EOT
    #!/bin/bash
    test -x /opt/aws/bin/cfn-signal || dnf install -y aws-cfn-bootstrap
    dnf install -y httpd && systemctl enable --now httpd
    /opt/aws/bin/cfn-signal -e $? '${cfncompat_wait_condition_handle.web.url}'
  EOT
}

resource "cfncompat_wait_condition" "web" {
  handle_id    = cfncompat_wait_condition_handle.web.id
  signal_count = 1
  timeout      = 900

  target = {
    type = "AWS::EC2::Instance"
    id   = aws_instance.web.id
  }
}
```

Set `generation` to a hash of the arguments that replace the instance. Do not include `user_data`: it contains the URL, so that would be a cycle.

With `target`, the wait counts only signals that are newer than the launch of the instance. For an Auto Scaling group, set `type = "AWS::AutoScaling::AutoScalingGroup"` and the group name as `id`. For a plain wait condition, leave `target` out.

## Make other resources wait

A reference to the instance does not wait for the signal. Add `depends_on` on the wait condition to everything that needs a finished instance:

```terraform
variable "target_group_arn" {
  type = string
}

resource "aws_lb_target_group_attachment" "web" {
  target_group_arn = var.target_group_arn
  target_id        = aws_instance.web.id
  depends_on       = [cfncompat_wait_condition.web]
}
```

## When the wait fails

Terraform has no rollback. The apply fails, but the instance keeps running, so you can look for the cause there. The signals that it already sent still count at the next apply. After a failure signal, the wait therefore fails again until you replace the instance and its URL:

```shell
terraform apply -replace=aws_instance.web -replace=cfncompat_wait_condition_handle.web
```

If the error says that no signal arrived, check that the instance has a route to S3.

## Limits of the URL

- **It expires after at most 7 days.** An Auto Scaling group that launches an instance later passes an expired URL to it, and `cfn-signal` fails there. Do not let the user data stop on that failure.
- **It expires with the credentials that signed it.** If you run Terraform with temporary credentials, the URL ends with that session. The wait condition refuses to start if the URL would expire before the timeout. Use a session that is longer than your `timeout`.
- **It is a secret.** Anyone who has it can send a signal until it expires. It is in the Terraform state and in the user data of the instance.

The [`cfncompat_wait_condition_handle`](https://registry.terraform.io/providers/cdktn-io/cfncompat/latest/docs/resources/wait_condition_handle) and [`cfncompat_wait_condition`](https://registry.terraform.io/providers/cdktn-io/cfncompat/latest/docs/resources/wait_condition) pages list the IAM permissions that Terraform needs.
