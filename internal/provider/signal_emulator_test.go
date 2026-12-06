// Copyright (c) 2026 cdktn-io
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	rtresource "github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	rtterraform "github.com/hashicorp/terraform-plugin-testing/terraform"
)

// The signal emulator test drives the S3 wire path. With CFNCOMPAT_TEST_CFN_BOOTSTRAP
// set to AWS's aws-cfn-bootstrap-py3 tarball, the real cfn-signal sends the
// signals from a container; otherwise Go sends the same bytes.
const (
	signalHelperImage = "public.ecr.aws/docker/library/python:3.13-slim"
	fakeInstanceID    = "i-0fakeimds0000001"
)

// fakeIMDSScript gives the helper container an instance id, so cfn-signal's
// default UniqueId resolves as on EC2 instead of retrying for a minute.
const fakeIMDSScript = `import fcntl, socket, struct, http.server
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
def ioctl(req, addr):
    fcntl.ioctl(s, req, struct.pack('16sH2s4s8s', b'lo:imds', socket.AF_INET, b'\0\0', socket.inet_aton(addr), b'\0' * 8))
ioctl(0x8916, '169.254.169.254')
ioctl(0x891c, '255.255.255.255')
class H(http.server.BaseHTTPRequestHandler):
    def reply(self, body):
        self.send_response(200); self.send_header('Content-Length', str(len(body))); self.end_headers(); self.wfile.write(body)
    def do_PUT(self): self.reply(b'token')
    def do_GET(self):
        if self.path == '/latest/meta-data/instance-id': self.reply(b'` + fakeInstanceID + `')
        else: self.send_error(404)
    def log_message(self, *a): pass
http.server.HTTPServer(('169.254.169.254', 80), H).serve_forever()
`

// signalSender sends one cfn-signal invocation's worth of signal.
type signalSender interface {
	send(url string, args ...string) (string, error)
	real() bool
}

type cfnSignalContainer struct{ name string }

func (c cfnSignalContainer) real() bool { return true }

func (c cfnSignalContainer) send(url string, args ...string) (string, error) {
	cmd := append([]string{"exec", "-e", "CA_OVERRIDE=/tmp/emulator-ca.pem", c.name, "cfn-signal"}, args...)
	cmd = append(cmd, url)
	out, err := exec.Command("docker", cmd...).CombinedOutput()
	return string(out), err
}

func startCfnSignalContainer(t *testing.T, em emulator, tarball string) cfnSignalContainer {
	t.Helper()
	name := em.name + "-cfn-signal"
	run := func(args ...string) {
		t.Helper()
		out, err := exec.Command("docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %v: %s", strings.Join(args, " "), err, out)
		}
	}
	run("run", "-d", "--rm", "--name", name, "--network", "container:"+em.name, "--cap-add", "NET_ADMIN", signalHelperImage, "sleep", "3600")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })

	dir := t.TempDir()
	if err := os.WriteFile(dir+"/ca.pem", em.caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/imds.py", []byte(fakeIMDSScript), 0o600); err != nil {
		t.Fatal(err)
	}
	run("cp", tarball, name+":/tmp/aws-cfn-bootstrap.tar.gz")
	run("cp", dir+"/ca.pem", name+":/tmp/emulator-ca.pem")
	run("cp", dir+"/imds.py", name+":/tmp/imds.py")
	run("exec", name, "pip", "install", "-q", "--disable-pip-version-check", "--root-user-action=ignore", "/tmp/aws-cfn-bootstrap.tar.gz")
	run("exec", "-d", name, "python3", "/tmp/imds.py")
	probe := "import urllib.request; urllib.request.urlopen('http://169.254.169.254/latest/meta-data/instance-id', timeout=1)"
	for i := 0; ; i++ {
		if exec.Command("docker", "exec", name, "python3", "-c", probe).Run() == nil {
			break
		}
		if i == 40 {
			t.Fatal("fake IMDS did not come up in the helper container")
		}
		time.Sleep(250 * time.Millisecond)
	}
	return cfnSignalContainer{name: name}
}

// rawSignalSender PUTs the body cfn-signal builds (bin/cfn-signal signal_wch:
// json.dumps of Status, Reason, Data, UniqueId with Content-Type "").
type rawSignalSender struct{ client *http.Client }

func (rawSignalSender) real() bool { return false }

func (r rawSignalSender) send(url string, args ...string) (string, error) {
	status, reason, data, id := "SUCCESS", "", "", fakeInstanceID
	for i := 0; i+1 < len(args); i += 2 {
		switch args[i] {
		case "-e":
			if args[i+1] != "0" {
				status = "FAILURE"
			}
		case "-r":
			reason = args[i+1]
		case "-d":
			data = args[i+1]
		case "-i":
			id = args[i+1]
		}
	}
	if status == "FAILURE" && reason == "" {
		reason = "Configuration failed."
	}
	body := fmt.Sprintf(`{"Status": %q, "Reason": %q, "Data": %q, "UniqueId": %q}`, status, reason, data, id)
	req, err := http.NewRequest(http.MethodPut, url, bytes.NewBufferString(body))
	if err != nil {
		return "", err
	}
	req.Header["Content-Type"] = []string{""}
	resp, err := r.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return "sent " + body, nil
}

func TestEmulatorWaitConditionSignals(t *testing.T) {
	em := startEmulatorContainer(t, true)
	ctx := context.Background()
	s3c := s3.NewFromConfig(em.cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(em.endpoint)
		o.UsePathStyle = true
	})

	var sender signalSender
	if tarball := os.Getenv("CFNCOMPAT_TEST_CFN_BOOTSTRAP"); tarball != "" {
		sender = startCfnSignalContainer(t, em, tarball)
	} else {
		pool := x509.NewCertPool()
		pool.AppendCertsFromPEM(em.caPEM)
		sender = rawSignalSender{client: &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}}
		t.Log("CFNCOMPAT_TEST_CFN_BOOTSTRAP is unset: sending the bytes cfn-signal would send, not running cfn-signal")
	}
	t.Logf("real cfn-signal: %v", sender.real())

	const bucket = "rfc008-signals"
	if _, err := s3c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}
	if _, err := s3c.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(bucket),
		VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusEnabled}}); err != nil {
		t.Fatalf("PutBucketVersioning: %v", err)
	}

	engine := newSignalEngine(newS3SignalStore(s3c, em.cfg.Credentials), nil)
	engine.pollInterval = 100 * time.Millisecond
	newHandle := func(t *testing.T) handleResult {
		t.Helper()
		h, err := engine.CreateHandle(ctx, handleRequest{Bucket: bucket, KeyPrefix: "Stack/", ExpiresIn: time.Hour})
		if err != nil {
			t.Fatalf("CreateHandle: %v", err)
		}
		return h
	}
	signal := func(t *testing.T, url string, args ...string) {
		t.Helper()
		out, err := sender.send(url, args...)
		if err != nil {
			t.Fatalf("signal %v: %v\n%s", args, err, out)
		}
		t.Logf("signal %v: %s", args, lastLine(out))
	}
	wait := func(h handleResult, count int64, timeout time.Duration) (waitResult, error) {
		b, key, exp, err := parseSignalHandleID(h.ID)
		if err != nil || b != bucket || key != h.Key || !exp.Equal(h.ExpiresAt) {
			return waitResult{}, fmt.Errorf("handle id %q parses to %q %q %s (%v)", h.ID, b, key, exp, err)
		}
		return engine.Wait(ctx, waitRequest{Bucket: bucket, Key: key, ExpiresAt: exp, Count: count, Timeout: timeout})
	}

	t.Run("one success with the default UniqueId, sent while waiting", func(t *testing.T) {
		h := newHandle(t)
		type outcome struct {
			res waitResult
			err error
		}
		done := make(chan outcome, 1)
		go func() {
			res, err := wait(h, 1, 3*time.Minute)
			done <- outcome{res, err}
		}()
		time.Sleep(500 * time.Millisecond)
		signal(t, h.URL, "-e", "0", "-d", "hello")
		o := <-done
		if o.err != nil {
			t.Fatalf("Wait: %v", o.err)
		}
		if got := o.res.DataJSON(); got != fmt.Sprintf(`{%q:"hello"}`, fakeInstanceID) {
			t.Errorf("data = %s", got)
		}
	})

	t.Run("count 3 with a duplicate UniqueId on one key", func(t *testing.T) {
		h := newHandle(t)
		signal(t, h.URL, "-i", "a", "-d", "first")
		signal(t, h.URL, "-i", "b", "-d", "b")
		signal(t, h.URL, "-i", "a", "-d", "retransmitted")
		signal(t, h.URL, "-i", "c", "-d", "c")
		res, err := wait(h, 3, time.Minute)
		if err != nil {
			t.Fatalf("Wait: %v", err)
		}
		if got := res.DataJSON(); got != `{"a":"first","b":"b","c":"c"}` {
			t.Errorf("data = %s", got)
		}
		if ids := strings.Join(res.UniqueIDs(), ","); ids != "a,b,c" {
			t.Errorf("unique ids = %s", ids)
		}
		versions, err := engine.store.ListVersions(ctx, bucket, h.Key)
		if err != nil || len(versions) != 4 {
			t.Errorf("versions = %d (%v), want 4: every PUT kept", len(versions), err)
		}
	})

	t.Run("the first FAILURE ends the wait with its reason", func(t *testing.T) {
		for _, c := range []struct {
			args          []string
			want, notWant string
		}{
			{[]string{"-e", "1", "-i", "x"}, "x: Configuration failed.", "y:"},
			{[]string{"-e", "3", "-i", "y", "-r", "boom"}, "y: boom", "x:"},
		} {
			h := newHandle(t)
			signal(t, h.URL, c.args...)
			signal(t, h.URL, "-e", "0", "-i", "late")
			res, err := wait(h, 1, time.Minute)
			if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), c.notWant) || len(res.Successes) != 0 {
				t.Fatalf("Wait = %+v, error %v", res, err)
			}
		}
	})

	t.Run("delete purges versions and delete markers so the bucket empties", func(t *testing.T) {
		h := newHandle(t)
		signal(t, h.URL, "-i", "a")
		if _, err := s3c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(h.Key)}); err != nil {
			t.Fatalf("DeleteObject (adds a delete marker): %v", err)
		}
		if err := engine.DeleteHandle(ctx, bucket, h.Key); err != nil {
			t.Fatalf("DeleteHandle: %v", err)
		}
		left, err := engine.store.ListVersions(ctx, bucket, h.Key)
		if err != nil || len(left) != 0 {
			t.Errorf("left %d versions (%v)", len(left), err)
		}
	})

	t.Run("an unversioned bucket is refused", func(t *testing.T) {
		if _, err := s3c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("rfc008-plain")}); err != nil {
			t.Fatalf("CreateBucket: %v", err)
		}
		_, err := engine.CreateHandle(ctx, handleRequest{Bucket: "rfc008-plain", ExpiresIn: time.Hour})
		if err == nil || !strings.Contains(err.Error(), "versioning never enabled") {
			t.Fatalf("CreateHandle error = %v", err)
		}
	})

	t.Run("purging every handle leaves the bucket deletable", func(t *testing.T) {
		out, err := s3c.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String(bucket)})
		if err != nil {
			t.Fatal(err)
		}
		keys := map[string]bool{}
		for _, v := range out.Versions {
			keys[aws.ToString(v.Key)] = true
		}
		for k := range keys {
			if err := engine.DeleteHandle(ctx, bucket, k); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s3c.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(bucket)}); err != nil {
			t.Errorf("DeleteBucket after purging: %v", err)
		}
	})
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		return s[i+1:]
	}
	return s
}

// testAccEmulatorProvider points the provider's S3 client at the emulator
// with its static keys; insecure skips verifying the emulator's own CA.
func testAccEmulatorProvider(em emulator, bucket string) string {
	creds, _ := em.cfg.Credentials.Retrieve(context.Background())
	return fmt.Sprintf(`
provider "cfncompat" {
  region                  = "us-east-1"
  access_key              = %q
  secret_key              = %q
  insecure                = true
  skip_metadata_api_check = true
  signal_bucket           = %q
  endpoints = { s3 = %q }
}
`, creds.AccessKeyID, creds.SecretAccessKey, bucket, em.endpoint)
}

// requireTerraformCLI fails before any container starts when the CLI cannot
// run: terraform-plugin-testing then exits the process and skips t.Cleanup.
func requireTerraformCLI(t *testing.T) {
	t.Helper()
	bin := os.Getenv("TF_ACC_TERRAFORM_PATH")
	if bin == "" {
		if os.Getenv("TF_ACC_TERRAFORM_VERSION") != "" {
			return // plugin-testing downloads that version itself
		}
		var err error
		if bin, err = exec.LookPath("terraform"); err != nil {
			t.Fatalf("no terraform on PATH and TF_ACC_TERRAFORM_PATH is unset: %v", err)
		}
	}
	if out, err := exec.Command(bin, "version").CombinedOutput(); err != nil {
		t.Fatalf("%s version: %v: %s", bin, err, out)
	}
}

// TestAccEmulatorWaitCondition runs both resources through the real Terraform
// or OpenTofu CLI against the emulator. The signals are sent from Go, never by
// the real cfn-signal, whatever CFNCOMPAT_TEST_CFN_BOOTSTRAP says.
func TestAccEmulatorWaitCondition(t *testing.T) {
	if os.Getenv("TF_ACC") == "" {
		t.Skip("set TF_ACC=1 and CFNCOMPAT_TEST_EMULATOR=1 to run the CLI test against the emulator")
	}
	requireTerraformCLI(t)
	em := startEmulatorContainer(t, true)
	ctx := context.Background()
	s3c := s3.NewFromConfig(em.cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(em.endpoint)
		o.UsePathStyle = true
	})
	const bucket = "rfc008-cli"
	if _, err := s3c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}
	if _, err := s3c.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(bucket),
		VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusEnabled}}); err != nil {
		t.Fatalf("PutBucketVersioning: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(em.caPEM)
	sender := rawSignalSender{client: &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}}

	handle := testAccEmulatorProvider(em, bucket) + `
resource "cfncompat_wait_condition_handle" "h" {
  key_prefix = "CliStack/"
}
`
	wait := func(count, timeout int) string {
		return handle + fmt.Sprintf(`
resource "cfncompat_wait_condition" "w" {
  handle_id    = cfncompat_wait_condition_handle.h.id
  signal_count = %d
  timeout      = %d
}

output "data" {
  value = cfncompat_wait_condition.w.data
}
`, count, timeout)
	}
	// The failing wait gets a handle of its own, so its FAILURE never
	// reaches the key the passing wait counted.
	failing := func(withWait bool) string {
		cfg := wait(3, 600) + `
resource "cfncompat_wait_condition_handle" "f" {
  key_prefix = "CliStack/Failing/"
}
`
		if withWait {
			cfg += `
resource "cfncompat_wait_condition" "f" {
  handle_id = cfncompat_wait_condition_handle.f.id
  timeout   = 30
}
`
		}
		return cfg
	}
	failure := regexp.MustCompile(`(?s)FAILURE.*bad: broken`)
	var url, failURL string
	// sameURL proves the URL is never re-signed after create.
	sameURL := func(s *rtterraform.State) error {
		if got := s.RootModule().Resources["cfncompat_wait_condition_handle.h"].Primary.Attributes["url"]; got != url {
			return fmt.Errorf("the handle URL changed after create:\n%s\nwas\n%s", got, url)
		}
		return nil
	}
	rtresource.Test(t, rtresource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(*rtterraform.State) error {
			out, err := s3c.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String(bucket)})
			if err != nil {
				return err
			}
			if n := len(out.Versions) + len(out.DeleteMarkers); n != 0 {
				return fmt.Errorf("%d versions or delete markers left in the bucket after destroy", n)
			}
			return nil
		},
		Steps: []rtresource.TestStep{
			{
				Config: handle,
				Check: rtresource.ComposeAggregateTestCheckFunc(
					rtresource.TestCheckResourceAttr("cfncompat_wait_condition_handle.h", "bucket", bucket),
					rtresource.TestMatchResourceAttr("cfncompat_wait_condition_handle.h", "key", regexp.MustCompile(`^CliStack/cfncompat/signals/[0-9a-f-]{36}/until-\d{8}T\d{6}Z$`)),
					func(s *rtterraform.State) error {
						a := s.RootModule().Resources["cfncompat_wait_condition_handle.h"].Primary.Attributes
						url = a["url"]
						return nil
					},
				),
			},
			{
				PreConfig: func() {
					for _, args := range [][]string{{"-i", "one", "-d", "1"}, {"-i", "two", "-d", "2"}} {
						if _, err := sender.send(url, args...); err != nil {
							t.Fatal(err)
						}
					}
				},
				Config: wait(2, 60),
				Check: rtresource.ComposeAggregateTestCheckFunc(
					rtresource.TestCheckOutput("data", `{"one":"1","two":"2"}`),
					rtresource.TestCheckResourceAttr("cfncompat_wait_condition.w", "success_count", "2"),
					sameURL,
				),
			},
			{
				Config: wait(3, 600),
				ConfigPlanChecks: rtresource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("cfncompat_wait_condition.w", plancheck.ResourceActionUpdate),
				}},
				Check: rtresource.ComposeAggregateTestCheckFunc(
					rtresource.TestCheckResourceAttr("cfncompat_wait_condition.w", "signal_count", "3"),
					rtresource.TestCheckResourceAttr("cfncompat_wait_condition.w", "success_count", "2"),
					sameURL,
				),
			},
			{Config: wait(3, 600), PlanOnly: true},
			{RefreshState: true, Check: sameURL},
			{
				Config: failing(false),
				Check: func(s *rtterraform.State) error {
					failURL = s.RootModule().Resources["cfncompat_wait_condition_handle.f"].Primary.Attributes["url"]
					return sameURL(s)
				},
			},
			{
				PreConfig: func() {
					if _, err := sender.send(failURL, "-e", "1", "-i", "bad", "-r", "broken"); err != nil {
						t.Fatal(err)
					}
				},
				Config:      failing(true),
				ExpectError: failure,
			},
			{
				// The failed create wrote no state, so the wait is planned
				// as a create, not a replace, and fails again.
				Config: failing(true),
				ConfigPlanChecks: rtresource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("cfncompat_wait_condition.f", plancheck.ResourceActionCreate),
					plancheck.ExpectResourceAction("cfncompat_wait_condition_handle.f", plancheck.ResourceActionNoop),
					plancheck.ExpectResourceAction("cfncompat_wait_condition.w", plancheck.ResourceActionNoop),
				}},
				ExpectError: failure,
			},
		},
	})
}

// TestAccWaitConditionValidation checks plan-time validation through the CLI.
// Static fake keys keep Configure from resolving any real credentials.
func TestAccWaitConditionValidation(t *testing.T) {
	provider := `
provider "cfncompat" {
  region                  = "us-east-1"
  access_key              = "AKIAFAKEFAKEFAKEFAKE"
  secret_key              = "fake"
  skip_metadata_api_check = true
}
`
	wait := func(body string) string {
		return provider + `
resource "cfncompat_wait_condition" "w" {
  handle_id = "bucket/Stack/cfncompat/signals/u/until-20300101T000000Z"
` + body + "\n}\n"
	}
	steps := []rtresource.TestStep{
		{Config: wait("timeout = 43201"), PlanOnly: true, ExpectError: regexp.MustCompile(`(?s)timeout\s+must\s+be\s+between\s+1\s+and\s+43200`)},
		{Config: wait("timeout = 0"), PlanOnly: true, ExpectError: regexp.MustCompile(`(?s)timeout\s+must\s+be\s+between\s+1\s+and\s+43200`)},
		{Config: wait("signal_count = 0"), PlanOnly: true, ExpectError: regexp.MustCompile(`(?s)signal_count\s+must\s+be\s+at\s+least\s+1`)},
		{Config: wait(`target = {
  type = "AWS::AutoScaling::AutoScalingGroup"
  id = "g"
  min_successful_instances_percent = 101
}`), PlanOnly: true, ExpectError: regexp.MustCompile(`(?s)between\s+0\s+and\s+100`)},
		{Config: wait(`target = {
  type = "AWS::EC2::Instance"
  id = "i-1"
  min_successful_instances_percent = 50
}`), PlanOnly: true, ExpectError: regexp.MustCompile(`(?s)applies\s+only\s+to\s+an\s+AWS::AutoScaling::AutoScalingGroup`)},
		{Config: wait(`target = {
  type = "AWS::EC2::Volume"
  id = "v"
}`), PlanOnly: true, ExpectError: regexp.MustCompile(`(?s)target.type\s+must\s+be\s+one\s+of`)},
		{Config: provider + `
resource "cfncompat_wait_condition" "w" {
  handle_id = "just-a-uuid"
}
`, PlanOnly: true, ExpectError: regexp.MustCompile(`(?s)not\s+a\s+cfncompat_wait_condition_handle\s+id`)},
		{Config: provider + `
resource "cfncompat_wait_condition" "w" {
  handle_id = "bucket/Stack/cfncompat/signals/u"
}
`, PlanOnly: true, ExpectError: regexp.MustCompile(`(?s)not\s+a\s+cfncompat_wait_condition_handle\s+id.*until-<expiry>`)},
		{Config: provider + `
resource "cfncompat_wait_condition_handle" "h" {
  bucket     = "b"
  expires_in = 604801
}
`, PlanOnly: true, ExpectError: regexp.MustCompile(`(?s)expires_in\s+must\s+be\s+between\s+1\s+and\s+604800`)},
	}
	rtresource.Test(t, rtresource.TestCase{ProtoV6ProviderFactories: testAccProtoV6ProviderFactories, Steps: steps})
}
