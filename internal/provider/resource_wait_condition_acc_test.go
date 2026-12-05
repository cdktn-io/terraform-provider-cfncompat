// Copyright (c) 2026 cdktn-io
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	rtresource "github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	rtterraform "github.com/hashicorp/terraform-plugin-testing/terraform"
)

// Real-AWS acceptance tests for RFC 008, us-east-1. The EC2 ones launch
// t4g.nano instances in the default VPC (public IPs reach S3 directly) and
// run cfn-signal from user data. Opt-in with TF_ACC=1 CFNCOMPAT_TEST_AWS=1.

func testAccSignalPreCheck(t *testing.T) {
	t.Helper()
	if os.Getenv("CFNCOMPAT_TEST_AWS") != "1" {
		t.Skip("set CFNCOMPAT_TEST_AWS=1 (with TF_ACC=1 and AWS credentials) to run this acceptance test; it creates S3 buckets and EC2 instances")
	}
}

var testAccSignalExternalProviders = map[string]rtresource.ExternalProvider{
	"aws": {Source: "hashicorp/aws"},
}

// testAccSignalBase is the bucket, network and AMI lookups every test uses.
// The bucket has no force_destroy, so destroy fails unless the handles
// purged every version and delete marker.
func testAccSignalBase(name string) string {
	return fmt.Sprintf(`
provider "aws" {
  region = "us-east-1"
}

provider "cfncompat" {
  region = "us-east-1"
}

resource "aws_s3_bucket" "signals" {
  bucket = %[1]q
}

resource "aws_s3_bucket_versioning" "signals" {
  bucket = aws_s3_bucket.signals.id
  versioning_configuration {
    status = "Enabled"
  }
}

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

locals {
  subnets = sort(data.aws_subnets.default.ids)
}
`, name)
}

// testAccSignalUserData runs the stock helper in its wait-condition-handle
// form, as the bridge's rewrite emits it.
func testAccSignalUserData(urlExpr, signalArgs string) string {
	return fmt.Sprintf(`<<-EOT
    #!/bin/bash
    test -x /opt/aws/bin/cfn-signal || dnf install -y aws-cfn-bootstrap
    /opt/aws/bin/cfn-signal %s '${%s}'
  EOT`, signalArgs, urlExpr)
}

type testAccInstanceConfig struct {
	Name        string
	SignalArgs  string // cfn-signal options before the URL; empty sends nothing
	SubnetIndex int
	Timeout     int
	WithWait    bool
}

func (c testAccInstanceConfig) render() string {
	userData := `"#!/bin/bash\necho no signal\n"`
	if c.SignalArgs != "" {
		userData = testAccSignalUserData("cfncompat_wait_condition_handle.web.url", c.SignalArgs)
	}
	wait := ""
	if c.WithWait {
		wait = fmt.Sprintf(`
resource "cfncompat_wait_condition" "web" {
  handle_id = cfncompat_wait_condition_handle.web.id
  timeout   = %d
  target = {
    type = "AWS::EC2::Instance"
    id   = aws_instance.web.id
  }
}
`, c.Timeout)
	}
	return testAccSignalBase(c.Name) + fmt.Sprintf(`
resource "cfncompat_wait_condition_handle" "web" {
  bucket     = aws_s3_bucket.signals.id
  key_prefix = "SignalStack/Web/"
  generation = sha256(jsonencode([data.cfncompat_ssm_parameter_value.ami.value, local.subnets[%[1]d], "t4g.nano"]))
  depends_on = [aws_s3_bucket_versioning.signals]
}

resource "aws_instance" "web" {
  ami                                  = data.cfncompat_ssm_parameter_value.ami.value
  instance_type                        = "t4g.nano"
  subnet_id                            = local.subnets[%[1]d]
  instance_initiated_shutdown_behavior = "terminate"
  user_data                            = %[2]s
  tags = { Name = %[3]q }
}
%[4]s`, c.SubnetIndex, userData, c.Name, wait)
}

func testAccSignalS3(t *testing.T) *s3.Client {
	t.Helper()
	cfg := testAccAWSConfig(t)
	cfg.Region = "us-east-1"
	return s3.NewFromConfig(cfg)
}

// testAccCheckSignalBucketGone polls, because S3 reports a deleted bucket
// eventually; it fails if the bucket still exists after two minutes.
func testAccCheckSignalBucketGone(t *testing.T, bucket string) rtresource.TestCheckFunc {
	return func(_ *rtterraform.State) error {
		client := testAccSignalS3(t)
		for i := 0; i < 24; i++ {
			_, err := client.HeadBucket(context.Background(), &s3.HeadBucketInput{Bucket: aws.String(bucket)})
			if err != nil && (signalErrorCode(err) == "NotFound" || signalErrorCode(err) == "NoSuchBucket") {
				return nil
			}
			time.Sleep(5 * time.Second)
		}
		return fmt.Errorf("bucket %s still exists after destroy", bucket)
	}
}

func testAccStateAttr(s *rtterraform.State, addr, attr string) (string, error) {
	rs, ok := s.RootModule().Resources[addr]
	if !ok {
		return "", fmt.Errorf("%s not in state", addr)
	}
	return rs.Primary.Attributes[attr], nil
}

// testAccCheckFirstUniqueIDIsInstance asserts cfn-signal's default UniqueId,
// the instance id it reads from IMDS.
func testAccCheckFirstUniqueIDIsInstance(wait, instance string) rtresource.TestCheckFunc {
	return func(s *rtterraform.State) error {
		id, err := testAccStateAttr(s, instance, "id")
		if err != nil {
			return err
		}
		got, err := testAccStateAttr(s, wait, "unique_ids.0")
		if err != nil {
			return err
		}
		if got != id {
			return fmt.Errorf("first unique id %q, want the instance id %q", got, id)
		}
		data, _ := testAccStateAttr(s, wait, "data")
		var m map[string]string
		if err := json.Unmarshal([]byte(data), &m); err != nil {
			return fmt.Errorf("data %q is not a JSON object: %w", data, err)
		}
		if _, ok := m[id]; !ok {
			return fmt.Errorf("data %s has no entry for %s", data, id)
		}
		return nil
	}
}

// (1) An instance signals success from user data.
func TestAccWaitCondition_instanceSignalsSuccess(t *testing.T) {
	testAccSignalPreCheck(t)
	name := acctest.RandomWithPrefix("cfncompat-rfc008")
	cfg := testAccInstanceConfig{Name: name, SignalArgs: "-e 0 -d ready", Timeout: 900, WithWait: true}
	rtresource.Test(t, rtresource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		ExternalProviders:        testAccSignalExternalProviders,
		CheckDestroy:             testAccCheckSignalBucketGone(t, name),
		Steps: []rtresource.TestStep{
			{
				Config: cfg.render(),
				Check: rtresource.ComposeAggregateTestCheckFunc(
					rtresource.TestCheckResourceAttr("cfncompat_wait_condition.web", "success_count", "1"),
					testAccCheckFirstUniqueIDIsInstance("cfncompat_wait_condition.web", "aws_instance.web"),
					rtresource.TestMatchResourceAttr("cfncompat_wait_condition.web", "data", regexp.MustCompile(`^\{"i-[0-9a-f]+":"ready"\}$`)),
				),
			},
			{Config: cfg.render(), PlanOnly: true},
		},
	})
}

// (2) An instance signals failure: the apply fails, the instance stays, and
// a re-apply fails again on the recorded FAILURE until the target is replaced.
func TestAccWaitCondition_instanceSignalsFailure(t *testing.T) {
	testAccSignalPreCheck(t)
	name := acctest.RandomWithPrefix("cfncompat-rfc008")
	cfg := testAccInstanceConfig{Name: name, SignalArgs: "-e 1 -r 'install failed'", Timeout: 900, WithWait: true}
	without := cfg
	without.WithWait = false
	failure := regexp.MustCompile(`(?s)FAILURE.*install failed.*left in place`)
	rtresource.Test(t, rtresource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		ExternalProviders:        testAccSignalExternalProviders,
		CheckDestroy:             testAccCheckSignalBucketGone(t, name),
		Steps: []rtresource.TestStep{
			{Config: cfg.render(), ExpectError: failure},
			{
				// No wait in state (a create, not a replace) and the instance
				// kept as it is (no-op): checked on the plan, as an erroring
				// step runs no Check.
				Config: cfg.render(),
				ConfigPlanChecks: rtresource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("cfncompat_wait_condition.web", plancheck.ResourceActionCreate),
					plancheck.ExpectResourceAction("aws_instance.web", plancheck.ResourceActionNoop),
				}},
				ExpectError: failure,
			},
			{
				Config: without.render(),
				ConfigPlanChecks: rtresource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("aws_instance.web", plancheck.ResourceActionNoop),
				}},
				Check: rtresource.TestCheckResourceAttrSet("aws_instance.web", "id"),
			},
		},
	})
}

// (3) No signal: the wait times out with no state written.
func TestAccWaitCondition_timeout(t *testing.T) {
	testAccSignalPreCheck(t)
	name := acctest.RandomWithPrefix("cfncompat-rfc008")
	cfg := testAccInstanceConfig{Name: name, Timeout: 120, WithWait: true}
	timedOut := regexp.MustCompile(`received\s+0\s+of\s+1\s+required\s+success\s+signals`)
	rtresource.Test(t, rtresource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		ExternalProviders:        testAccSignalExternalProviders,
		CheckDestroy:             testAccCheckSignalBucketGone(t, name),
		Steps: []rtresource.TestStep{
			{Config: cfg.render(), ExpectError: timedOut},
			{
				// A wait left in state (even tainted) would plan a replace.
				Config: cfg.render(),
				ConfigPlanChecks: rtresource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("cfncompat_wait_condition.web", plancheck.ResourceActionCreate),
					plancheck.ExpectResourceAction("aws_instance.web", plancheck.ResourceActionNoop),
				}},
				ExpectError: timedOut,
			},
		},
	})
}

// testAccPutSignal sends the bytes cfn-signal sends (bin/cfn-signal: PUT,
// Content-Type "", json.dumps of Status, Reason, Data, UniqueId).
func testAccPutSignal(url, status, id, data string) error {
	body := fmt.Sprintf(`{"Status": %q, "Reason": "", "Data": %q, "UniqueId": %q}`, status, data, id)
	req, err := http.NewRequest(http.MethodPut, url, bytes.NewBufferString(body))
	if err != nil {
		return err
	}
	req.Header["Content-Type"] = []string{""}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("PUT to the signal URL: HTTP %d", resp.StatusCode)
	}
	return nil
}

func testAccPlainHandleConfig(name, wait string) string {
	return testAccSignalBase(name) + `
resource "cfncompat_wait_condition_handle" "plain" {
  bucket     = aws_s3_bucket.signals.id
  depends_on = [aws_s3_bucket_versioning.signals]
}
` + wait
}

// (4) An L1 WaitCondition, Count 2, signalled from outside (as a script or
// Lambda would), with GetAtt Data read back through an output.
func TestAccWaitCondition_plainWaitConditionData(t *testing.T) {
	testAccSignalPreCheck(t)
	name := acctest.RandomWithPrefix("cfncompat-rfc008")
	wait := `
resource "cfncompat_wait_condition" "plain" {
  handle_id    = cfncompat_wait_condition_handle.plain.id
  signal_count = 2
  timeout      = 120
}

output "signal1" {
  value = jsondecode(cfncompat_wait_condition.plain.data)["Signal1"]
}
`
	var url string
	rtresource.Test(t, rtresource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		ExternalProviders:        testAccSignalExternalProviders,
		CheckDestroy:             testAccCheckSignalBucketGone(t, name),
		Steps: []rtresource.TestStep{
			{
				Config: testAccPlainHandleConfig(name, ""),
				Check: func(s *rtterraform.State) error {
					var err error
					url, err = testAccStateAttr(s, "cfncompat_wait_condition_handle.plain", "url")
					return err
				},
			},
			{
				PreConfig: func() {
					for _, sig := range [][3]string{
						{"SUCCESS", "Signal1", "Application has completed configuration."},
						{"SUCCESS", "Signal1", "a retransmission, ignored"},
						{"SUCCESS", "Signal2", "two"},
					} {
						if err := testAccPutSignal(url, sig[0], sig[1], sig[2]); err != nil {
							t.Fatal(err)
						}
					}
				},
				Config: testAccPlainHandleConfig(name, wait),
				Check: rtresource.ComposeAggregateTestCheckFunc(
					rtresource.TestCheckResourceAttr("cfncompat_wait_condition.plain", "data",
						`{"Signal1":"Application has completed configuration.","Signal2":"two"}`),
					rtresource.TestCheckOutput("signal1", "Application has completed configuration."),
				),
			},
			{Config: testAccPlainHandleConfig(name, wait), PlanOnly: true},
		},
	})
}

// (5) Destroy deletes every version and delete marker, so the bucket (no
// force_destroy) deletes and is gone afterwards.
func TestAccWaitConditionHandle_destroyEmptiesBucket(t *testing.T) {
	testAccSignalPreCheck(t)
	name := acctest.RandomWithPrefix("cfncompat-rfc008")
	var url, key string
	rtresource.Test(t, rtresource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		ExternalProviders:        testAccSignalExternalProviders,
		CheckDestroy:             testAccCheckSignalBucketGone(t, name),
		Steps: []rtresource.TestStep{
			{
				Config: testAccPlainHandleConfig(name, ""),
				Check: func(s *rtterraform.State) error {
					var err error
					if url, err = testAccStateAttr(s, "cfncompat_wait_condition_handle.plain", "url"); err != nil {
						return err
					}
					key, err = testAccStateAttr(s, "cfncompat_wait_condition_handle.plain", "key")
					return err
				},
			},
			{
				PreConfig: func() {
					if err := testAccPutSignal(url, "SUCCESS", "a", ""); err != nil {
						t.Fatal(err)
					}
					if err := testAccPutSignal(url, "FAILURE", "b", ""); err != nil {
						t.Fatal(err)
					}
					if _, err := testAccSignalS3(t).DeleteObject(context.Background(),
						&s3.DeleteObjectInput{Bucket: aws.String(name), Key: aws.String(key)}); err != nil {
						t.Fatal(err)
					}
				},
				Config: testAccPlainHandleConfig(name, ""),
				Check: func(*rtterraform.State) error {
					out, err := testAccSignalS3(t).ListObjectVersions(context.Background(),
						&s3.ListObjectVersionsInput{Bucket: aws.String(name), Prefix: aws.String(key)})
					if err != nil {
						return err
					}
					if len(out.Versions) != 2 || len(out.DeleteMarkers) != 1 {
						return fmt.Errorf("want 2 versions and 1 delete marker before destroy, got %d and %d",
							len(out.Versions), len(out.DeleteMarkers))
					}
					return nil
				},
			},
		},
	})
}

// (6) Replacing the target renews the handle: a new generation, a new URL in
// the new instance's user data, and a new wait that counts its signal.
func TestAccWaitCondition_targetReplacementRenewsHandle(t *testing.T) {
	testAccSignalPreCheck(t)
	name := acctest.RandomWithPrefix("cfncompat-rfc008")
	first := testAccInstanceConfig{Name: name, SignalArgs: "-e 0", Timeout: 900, WithWait: true}
	second := first
	second.SubnetIndex = 1
	var firstHandle string
	rtresource.Test(t, rtresource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		ExternalProviders:        testAccSignalExternalProviders,
		CheckDestroy:             testAccCheckSignalBucketGone(t, name),
		Steps: []rtresource.TestStep{
			{
				Config: first.render(),
				Check: rtresource.ComposeAggregateTestCheckFunc(
					testAccCheckFirstUniqueIDIsInstance("cfncompat_wait_condition.web", "aws_instance.web"),
					func(s *rtterraform.State) error {
						var err error
						firstHandle, err = testAccStateAttr(s, "cfncompat_wait_condition_handle.web", "id")
						return err
					},
				),
			},
			{
				Config: second.render(),
				ConfigPlanChecks: rtresource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("cfncompat_wait_condition_handle.web", plancheck.ResourceActionDestroyBeforeCreate),
					plancheck.ExpectResourceAction("aws_instance.web", plancheck.ResourceActionDestroyBeforeCreate),
					plancheck.ExpectResourceAction("cfncompat_wait_condition.web", plancheck.ResourceActionDestroyBeforeCreate),
				}},
				Check: rtresource.ComposeAggregateTestCheckFunc(
					testAccCheckFirstUniqueIDIsInstance("cfncompat_wait_condition.web", "aws_instance.web"),
					rtresource.TestCheckResourceAttr("cfncompat_wait_condition.web", "success_count", "1"),
					func(s *rtterraform.State) error {
						h, err := testAccStateAttr(s, "cfncompat_wait_condition_handle.web", "id")
						if err != nil {
							return err
						}
						if h == firstHandle {
							return fmt.Errorf("handle %s was not renewed when the instance was replaced", h)
						}
						return nil
					},
				),
			},
		},
	})
}

// testAccGroupConfig is a two-instance group across two zones whose user data
// signals FAILURE in the first zone and, 90 s later, SUCCESS in the second.
// Auto Scaling spreads a group evenly across its zones.
func testAccGroupConfig(name string, percent string) string {
	pct := ""
	if percent != "" {
		pct = "min_successful_instances_percent = " + percent
	}
	return testAccSignalBase(name) + fmt.Sprintf(`
data "aws_subnet" "first" {
  id = local.subnets[0]
}

resource "cfncompat_wait_condition_handle" "asg" {
  bucket     = aws_s3_bucket.signals.id
  depends_on = [aws_s3_bucket_versioning.signals]
}

resource "aws_launch_template" "asg" {
  name          = %[1]q
  image_id      = data.cfncompat_ssm_parameter_value.ami.value
  instance_type = "t4g.nano"
  user_data = base64encode(<<-EOT
    #!/bin/bash
    TOKEN=$(curl -sX PUT http://169.254.169.254/latest/api/token -H 'X-aws-ec2-metadata-token-ttl-seconds: 300')
    AZ=$(curl -sH "X-aws-ec2-metadata-token: $TOKEN" http://169.254.169.254/latest/meta-data/placement/availability-zone)
    CODE=0
    if [ "$AZ" = "${data.aws_subnet.first.availability_zone}" ]; then CODE=1; else sleep 90; fi
    test -x /opt/aws/bin/cfn-signal || dnf install -y aws-cfn-bootstrap
    /opt/aws/bin/cfn-signal -e $CODE -r "zone $AZ" '${cfncompat_wait_condition_handle.asg.url}'
  EOT
  )
}

resource "aws_autoscaling_group" "asg" {
  name                      = %[1]q
  min_size                  = 0
  max_size                  = 2
  desired_capacity          = 2
  vpc_zone_identifier       = slice(local.subnets, 0, 2)
  wait_for_capacity_timeout = "0"
  force_delete              = true
  launch_template {
    id      = aws_launch_template.asg.id
    version = aws_launch_template.asg.latest_version
  }
}

resource "cfncompat_wait_condition" "asg" {
  handle_id    = cfncompat_wait_condition_handle.asg.id
  signal_count = 2
  timeout      = 900
  target = {
    type = "AWS::AutoScaling::AutoScalingGroup"
    id   = aws_autoscaling_group.asg.name
    %[2]s
  }
}
`, name, pct)
}

// (7) Desired 2 at 50%%: one FAILURE is tolerated and one SUCCESS completes
// the wait (required = 1 of 2). The check reads the key to prove the FAILURE
// was stored before the SUCCESS. Not verified on AWS before this test.
func TestAccWaitCondition_autoScalingGroupPercent(t *testing.T) {
	testAccSignalPreCheck(t)
	name := acctest.RandomWithPrefix("cfncompat-rfc008")
	rtresource.Test(t, rtresource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		ExternalProviders:        testAccSignalExternalProviders,
		CheckDestroy:             testAccCheckSignalBucketGone(t, name),
		Steps: []rtresource.TestStep{
			{
				Config: testAccGroupConfig(name, "50"),
				Check: rtresource.ComposeAggregateTestCheckFunc(
					rtresource.TestCheckResourceAttr("cfncompat_wait_condition.asg", "success_count", "1"),
					rtresource.TestMatchResourceAttr("cfncompat_wait_condition.asg", "unique_ids.0", regexp.MustCompile(`^i-[0-9a-f]+$`)),
					testAccCheckFailureStoredBeforeSuccess(t, name, "cfncompat_wait_condition_handle.asg"),
				),
			},
		},
	})
}

// testAccCheckFailureStoredBeforeSuccess reads every version of the handle's
// key and requires exactly one FAILURE stored before the counted SUCCESS.
func testAccCheckFailureStoredBeforeSuccess(t *testing.T, bucket, handle string) rtresource.TestCheckFunc {
	return func(s *rtterraform.State) error {
		key, err := testAccStateAttr(s, handle, "key")
		if err != nil {
			return err
		}
		client := testAccSignalS3(t)
		out, err := client.ListObjectVersions(context.Background(), &s3.ListObjectVersionsInput{Bucket: aws.String(bucket), Prefix: aws.String(key)})
		if err != nil {
			return err
		}
		var failureAt, successAt []time.Time
		for _, v := range out.Versions {
			obj, err := client.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: v.Key, VersionId: v.VersionId})
			if err != nil {
				return err
			}
			var rec signalRecord
			err = json.NewDecoder(obj.Body).Decode(&rec)
			obj.Body.Close()
			if err != nil {
				return err
			}
			if rec.Status == "FAILURE" {
				failureAt = append(failureAt, aws.ToTime(v.LastModified))
			} else {
				successAt = append(successAt, aws.ToTime(v.LastModified))
			}
		}
		if len(failureAt) != 1 || len(successAt) != 1 || !failureAt[0].Before(successAt[0]) {
			return fmt.Errorf("want one FAILURE stored before one SUCCESS, got FAILURE at %v and SUCCESS at %v", failureAt, successAt)
		}
		return nil
	}
}

// (8) The same group at the default 100%%: the FAILURE fails the wait.
func TestAccWaitCondition_autoScalingGroupFullPercentFails(t *testing.T) {
	testAccSignalPreCheck(t)
	name := acctest.RandomWithPrefix("cfncompat-rfc008")
	rtresource.Test(t, rtresource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		ExternalProviders:        testAccSignalExternalProviders,
		CheckDestroy:             testAccCheckSignalBucketGone(t, name),
		Steps: []rtresource.TestStep{
			{Config: testAccGroupConfig(name, ""), ExpectError: regexp.MustCompile(`(?s)FAILURE.*zone `)},
		},
	})
}
