# The handle's bucket must have versioning Enabled: every cfn-signal call is a
# PUT to the same key, and only versioning keeps each one.
resource "aws_s3_bucket" "signals" {
  bucket = "my-stack-cfncompat-signals"
}

resource "aws_s3_bucket_versioning" "signals" {
  bucket = aws_s3_bucket.signals.id
  versioning_configuration {
    status = "Enabled"
  }
}

data "cfncompat_ssm_parameter_value" "ami" {
  name       = "/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-arm64"
  value_type = "AWS::EC2::Image::Id"
}

# AWS::CloudFormation::WaitConditionHandle. generation hashes the instance's
# create-only properties, so replacing the instance also mints a new URL.
resource "cfncompat_wait_condition_handle" "web" {
  bucket     = aws_s3_bucket.signals.id
  key_prefix = "MyStack/WebInstance/"
  generation = sha256(jsonencode([data.cfncompat_ssm_parameter_value.ami.value, "subnet-0123456789abcdef0", "t4g.nano"]))

  depends_on = [aws_s3_bucket_versioning.signals]
}

# The stock cfn-signal, in its wait-condition-handle form: no credentials and
# no CloudFormation call, only a route to S3.
resource "aws_instance" "web" {
  ami           = data.cfncompat_ssm_parameter_value.ami.value
  instance_type = "t4g.nano"
  subnet_id     = "subnet-0123456789abcdef0"
  user_data     = <<-EOT
    #!/bin/bash
    dnf install -y httpd && systemctl enable --now httpd
    /opt/aws/bin/cfn-signal -e $? '${cfncompat_wait_condition_handle.web.url}'
  EOT
}
