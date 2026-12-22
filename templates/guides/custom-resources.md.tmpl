---
page_title: "Running CloudFormation custom resources"
subcategory: ""
description: |-
  How to run an existing CloudFormation custom resource handler from Terraform with cfncompat_custom_resource.
---

# Running CloudFormation custom resources

`cfncompat_custom_resource` calls an existing CloudFormation custom resource handler, a Lambda function or an SNS topic, without changes to the handler. In CloudFormation, the service prepares everything around that call. In Terraform, you do. This guide shows the full setup: the response bucket, the stack id, the property values, the order of the first call, and the cleanup.

It applies to `cfncompat` 0.3.0 and later. The examples use `cdktn-io/awscc` for the AWS resources; `hashicorp/aws` works in the same way.

## Create a response bucket

The handler sends its answer to a presigned S3 URL. The provider needs a bucket for it, either `response_bucket` on the resource or `custom_resource_bucket` on the provider. Without one, the apply fails.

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

# Both providers read the region from AWS_REGION.
provider "awscc" {}
provider "cfncompat" {}

resource "awscc_s3_bucket" "responses" {
  lifecycle_configuration = {
    rules = [{
      id                 = "expire-responses"
      status             = "Enabled"
      expiration_in_days = 1
    }]
  }
}
```

The provider deletes each response after it has read it. A response that arrives after the timeout stays in the bucket, and the lifecycle rule removes it. One bucket can serve many custom resources and many configurations.

~> **NOTE:** `awscc_s3_bucket` has no `force_destroy`. If a response is left in the bucket, empty the bucket before you destroy it.

## Call the handler

```terraform
variable "handler_package" {
  type = object({ bucket = string, key = string })
}

resource "awscc_iam_role" "handler" {
  assume_role_policy_document = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRole"
      Principal = { Service = "lambda.amazonaws.com" }
    }]
  })
  managed_policy_arns = ["arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole"]
}

resource "awscc_iam_role_policy" "handler" {
  role_name   = awscc_iam_role.handler.role_name
  policy_name = "handler"
  policy_document = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = "s3:PutBucketNotification"
      Resource = "*"
    }]
  })
}

resource "awscc_lambda_function" "handler" {
  role    = awscc_iam_role.handler.arn
  runtime = "python3.13"
  handler = "index.handler"
  timeout = 300
  code = {
    s3_bucket = var.handler_package.bucket
    s3_key    = var.handler_package.key
  }
}

data "cfncompat_pseudo_parameters" "current" {
  stack_name = "my-app-prod"
}

resource "cfncompat_custom_resource" "notifications" {
  service_token       = awscc_lambda_function.handler.arn
  stack_id            = data.cfncompat_pseudo_parameters.current.stack_id
  logical_resource_id = "Notifications"
  response_bucket     = awscc_s3_bucket.responses.bucket_name
  service_timeout     = 300

  resource_properties = {
    BucketName = "my-app-uploads"
    Managed    = "false"
  }

  depends_on = [awscc_iam_role_policy.handler]
}
```

### Set `stack_id`

Some handlers use the `StackId` of the request to mark what they own, and delete only that. If you leave `stack_id` out, every custom resource sends the same default value, and two configurations can delete each other's objects. The provider warns about it.

`cfncompat_pseudo_parameters` builds a stable id from the partition, region, account and `stack_name`. Use a different `stack_name` for each configuration in the same account and region. Do not change it later: the handler would no longer recognize what it created.

### Write numbers and booleans as strings

CloudFormation sends numbers and booleans in custom resource properties as strings, and many handlers compare with `"false"` or `"3"`. This provider sends the types that you write. A handler that gets `false` instead of `"false"` does not report an error, it only takes the wrong branch. Quote the values, as `Managed = "false"` above.

### Lower `service_timeout`

The provider waits for the answer of the handler for up to 3600 seconds by default. A handler that crashes before it answers blocks the apply for that long. Set `service_timeout` to a little more than the handler needs.

## Wait for IAM before the first call

`depends_on` makes Terraform create the role policy before it calls the handler. It does not wait until the policy is in effect: IAM changes [take time to become visible](https://docs.aws.amazon.com/IAM/latest/UserGuide/troubleshoot.html#troubleshoot_general_eventual-consistency) everywhere, and the provider does not wait or retry. If the first apply fails because the handler has no access yet, apply again. A failed create leaves nothing in the state, so the next apply sends a new `Create` request.

If this happens often, put a pause between the policy and the first call with [`time_sleep`](https://registry.terraform.io/providers/hashicorp/time/latest/docs/resources/sleep) from the `hashicorp/time` provider, and use it in `depends_on` in place of the policy:

```terraform
resource "time_sleep" "iam" {
  create_duration = "15s"
  depends_on      = [awscc_iam_role_policy.handler]
}
```

## Clean up the log groups

Lambda creates the log group `/aws/lambda/<function name>` when the function first runs. It is not in the Terraform state, and Lambda [does not delete it](https://docs.aws.amazon.com/lambda/latest/dg/python-logging.html) with the function. After a destroy, the group is still there and holds the log of the last `Delete` request. Delete it yourself:

```shell
aws logs delete-log-group --log-group-name /aws/lambda/<function name>
```

## Limits

- The custom resource protocol cannot read an existing resource. `terraform import` is not supported, and changes made outside Terraform do not show in the plan.
- `data` is stored in the state in plain text, also when the handler sets `NoEcho`.
