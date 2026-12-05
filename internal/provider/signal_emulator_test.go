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
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// The signal emulator test drives the S3 wire path: a versioned bucket, a
// presigned PUT, version listing and the purge. With CFNCOMPAT_TEST_CFN_BOOTSTRAP
// pointing at AWS's aws-cfn-bootstrap-py3 tarball, the signals come from the
// real cfn-signal in a container; without it, from the same bytes sent here.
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
		return engine.Wait(ctx, waitRequest{Bucket: bucket, Key: h.Key, ExpiresAt: h.ExpiresAt, Count: count, Timeout: timeout})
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

	t.Run("a FAILURE ends the wait with its reason", func(t *testing.T) {
		h := newHandle(t)
		signal(t, h.URL, "-e", "1", "-i", "x")
		signal(t, h.URL, "-e", "3", "-i", "y", "-r", "boom")
		_, err := wait(h, 2, time.Minute)
		if err == nil || !strings.Contains(err.Error(), "x: Configuration failed.") || !strings.Contains(err.Error(), "y: boom") {
			t.Fatalf("Wait error = %v", err)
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
