// Copyright (c) 2026 cdktn-io
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	astypes "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

// The emulator test checks wire shape and polling against a local AWS
// emulator, never fidelity: the emulator does not reproduce health
// percentages, batch sizing or real rollback. The image is maintainer-local
// and not distributed; without it the test skips.
const (
	emulatorImage    = "aws-emulator:1.0.1029"
	emulatorHomePort = "9297"
)

type emulator struct {
	endpoint string
	cfg      aws.Config
	name     string // container name
	caPEM    []byte
}

func startEmulator(t *testing.T) emulator {
	t.Helper()
	return startEmulatorContainer(t, false)
}

// startEmulatorContainer with samePort listens inside the container on the
// host port too, so a container sharing its network reaches the same URL
// (SigV4 signs the host and port).
func startEmulatorContainer(t *testing.T, samePort bool) emulator {
	t.Helper()
	if os.Getenv("CFNCOMPAT_TEST_EMULATOR") != "1" {
		t.Skip("set CFNCOMPAT_TEST_EMULATOR=1 (needs Docker and the local " + emulatorImage + " image) to run the emulator plumbing test")
	}
	if err := exec.Command("docker", "image", "inspect", emulatorImage).Run(); err != nil {
		t.Skipf("image %s is not present locally: %v", emulatorImage, err)
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port //nolint:forcetypeassert // a TCP listener always has a TCP address
	_ = l.Close()

	innerPort := emulatorHomePort
	args := []string{"run", "-d", "--rm", "-e", "EMULATOR_TELEMETRY=off"}
	if samePort {
		innerPort = fmt.Sprint(port)
		args = append(args, "-e", "EMULATOR_DATA_PORT="+innerPort)
	}
	stateBase := "/home/emulator/.aws/emulator/" + innerPort + "/"
	name := fmt.Sprintf("cfncompat-emu-%d", time.Now().UnixNano())
	args = append(args, "--name", name, "-p", fmt.Sprintf("127.0.0.1:%d:%s", port, innerPort), emulatorImage)
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker run: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })

	dir := t.TempDir()
	var ca []byte
	deadline := time.Now().Add(30 * time.Second)
	for {
		if err := exec.Command("docker", "cp", name+":"+stateBase+"ca.pem", dir+"/ca.pem").Run(); err == nil {
			if err := exec.Command("docker", "cp", name+":"+stateBase+"emulator_credentials", dir+"/creds").Run(); err == nil {
				ca, _ = os.ReadFile(dir + "/ca.pem")
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("emulator did not write its CA and credentials within 30s")
		}
		time.Sleep(250 * time.Millisecond)
	}
	keyID, secret := readEmulatorCredentials(t, dir+"/creds")

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		t.Fatal("could not parse the emulator CA")
	}
	client := awshttp.NewBuildableClient().WithTransportOptions(func(tr *http.Transport) {
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	})
	endpoint := fmt.Sprintf("https://127.0.0.1:%d", port)

	httpClient := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
	for {
		resp, err := httpClient.Get(endpoint + "/__admin/health")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("emulator health check did not pass: %v", err)
		}
		time.Sleep(250 * time.Millisecond)
	}

	return emulator{endpoint: endpoint, name: name, caPEM: ca, cfg: aws.Config{
		Region:      "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider(keyID, secret, ""),
		HTTPClient:  client,
	}}
}

func readEmulatorCredentials(t *testing.T, path string) (string, string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var id, secret string
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "aws_access_key_id":
			id = strings.TrimSpace(v)
		case "aws_secret_access_key":
			secret = strings.TrimSpace(v)
		}
	}
	if id == "" || secret == "" {
		t.Fatal("emulator credentials file has no key pair")
	}
	return id, secret
}

func (e emulator) clients() (*autoscaling.Client, *ec2.Client) {
	asg := autoscaling.NewFromConfig(e.cfg, func(o *autoscaling.Options) { o.BaseEndpoint = aws.String(e.endpoint) })
	ec := ec2.NewFromConfig(e.cfg, func(o *ec2.Options) { o.BaseEndpoint = aws.String(e.endpoint) })
	return asg, ec
}

// createEmulatorGroup creates a launch template with versions 1 and 2 and a
// two-instance group on version 1.
func createEmulatorGroup(t *testing.T, ctx context.Context, asg *autoscaling.Client, ec *ec2.Client, name string) string {
	t.Helper()
	lt, err := ec.CreateLaunchTemplate(ctx, &ec2.CreateLaunchTemplateInput{
		LaunchTemplateName: aws.String(name),
		LaunchTemplateData: &ec2types.RequestLaunchTemplateData{ImageId: aws.String("ami-12345678"), InstanceType: ec2types.InstanceTypeT3Micro},
	})
	if err != nil {
		t.Fatalf("CreateLaunchTemplate: %v", err)
	}
	id := aws.ToString(lt.LaunchTemplate.LaunchTemplateId)
	if _, err := ec.CreateLaunchTemplateVersion(ctx, &ec2.CreateLaunchTemplateVersionInput{
		LaunchTemplateId: aws.String(id), SourceVersion: aws.String("1"),
		LaunchTemplateData: &ec2types.RequestLaunchTemplateData{InstanceType: ec2types.InstanceTypeT3Small},
	}); err != nil {
		t.Fatalf("CreateLaunchTemplateVersion: %v", err)
	}
	subnets, err := ec.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{})
	if err != nil || len(subnets.Subnets) == 0 {
		t.Fatalf("DescribeSubnets: %v (%d subnets)", err, len(subnets.Subnets))
	}
	if _, err := asg.CreateAutoScalingGroup(ctx, &autoscaling.CreateAutoScalingGroupInput{
		AutoScalingGroupName: aws.String(name),
		LaunchTemplate:       &astypes.LaunchTemplateSpecification{LaunchTemplateId: aws.String(id), Version: aws.String("1")},
		MinSize:              aws.Int32(0), MaxSize: aws.Int32(4), DesiredCapacity: aws.Int32(2),
		VPCZoneIdentifier: subnets.Subnets[0].SubnetId,
	}); err != nil {
		t.Fatalf("CreateAutoScalingGroup: %v", err)
	}
	return id
}

func emulatorGroup(t *testing.T, ctx context.Context, asg *autoscaling.Client, name string) astypes.AutoScalingGroup {
	t.Helper()
	out, err := asg.DescribeAutoScalingGroups(ctx, &autoscaling.DescribeAutoScalingGroupsInput{AutoScalingGroupNames: []string{name}})
	if err != nil || len(out.AutoScalingGroups) != 1 {
		t.Fatalf("DescribeAutoScalingGroups: %v", err)
	}
	return out.AutoScalingGroups[0]
}

func TestEmulatorAutoscalingUpdatePolicyPlumbing(t *testing.T) {
	em := startEmulator(t)
	ctx := context.Background()
	asg, ec := em.clients()
	ltID := createEmulatorGroup(t, ctx, asg, ec, "rfc009-group")

	engine := newASGRefreshEngine(asg, ec)
	engine.pollMin, engine.pollMax = 200*time.Millisecond, 400*time.Millisecond
	engine.rollbackGrace = 30 * time.Second
	req := rollRequest{
		GroupName:      "rfc009-group",
		LaunchTemplate: &launchTemplateInput{ID: ltID},
		RollingUpdate:  &rollingUpdateSpec{MaxBatchSize: 1, SuspendProcesses: []string{"HealthCheck", "InstanceRefresh"}},
		Timeout:        2 * time.Minute,
	}

	// Each subtest starts from the state the previous one left, so a failure
	// stops the run instead of producing misleading follow-on failures.
	if !t.Run("mode B roll reaches Successful and saves the pinned version", func(t *testing.T) {
		res, err := engine.Roll(ctx, req)
		if err != nil {
			t.Fatalf("Roll: %v", err)
		}
		if res.Status != string(astypes.InstanceRefreshStatusSuccessful) || res.RefreshID == "" {
			t.Errorf("result = %+v", res)
		}
		g := emulatorGroup(t, ctx, asg, req.GroupName)
		if v := aws.ToString(g.LaunchTemplate.Version); v != "2" {
			t.Errorf("group saved launch template version %q, want 2 (the resolved $Latest)", v)
		}
		if len(g.SuspendedProcesses) != 0 {
			t.Errorf("processes left suspended: %+v", g.SuspendedProcesses)
		}
	}) {
		return
	}

	if !t.Run("a refresh started elsewhere is refused, not cancelled", func(t *testing.T) {
		other, err := asg.StartInstanceRefresh(ctx, &autoscaling.StartInstanceRefreshInput{AutoScalingGroupName: aws.String(req.GroupName)})
		if err != nil {
			t.Fatalf("StartInstanceRefresh: %v", err)
		}
		otherID := aws.ToString(other.InstanceRefreshId)
		_, err = engine.Roll(ctx, req)
		if err == nil || !strings.Contains(err.Error(), otherID) {
			t.Fatalf("Roll error = %v, want it to name %s", err, otherID)
		}
		out, derr := asg.DescribeInstanceRefreshes(ctx, &autoscaling.DescribeInstanceRefreshesInput{
			AutoScalingGroupName: aws.String(req.GroupName), InstanceRefreshIds: []string{otherID},
		})
		if derr != nil || len(out.InstanceRefreshes) != 1 {
			t.Fatalf("DescribeInstanceRefreshes: %v", derr)
		}
		if s := out.InstanceRefreshes[0].Status; s == astypes.InstanceRefreshStatusCancelling || s == astypes.InstanceRefreshStatusCancelled {
			t.Errorf("the other refresh was cancelled (status %s)", s)
		}
		// Let it finish so the next subtest starts clean; a refresh still
		// active here would make that subtest fail for the wrong reason.
		settled := false
		var last astypes.InstanceRefreshStatus
		for range 300 {
			out, derr = asg.DescribeInstanceRefreshes(ctx, &autoscaling.DescribeInstanceRefreshesInput{
				AutoScalingGroupName: aws.String(req.GroupName), InstanceRefreshIds: []string{otherID},
			})
			if derr == nil && len(out.InstanceRefreshes) == 1 {
				last = out.InstanceRefreshes[0].Status
				if asgRefreshTerminal(last) {
					settled = true
					break
				}
			}
			time.Sleep(200 * time.Millisecond)
		}
		if !settled {
			t.Fatalf("refresh %s did not reach a terminal status within 60s (last status %q, last error %v)", otherID, last, derr)
		}
	}) {
		return
	}

	t.Run("timeout rolls back and the rollback settles", func(t *testing.T) {
		short := req
		short.LaunchTemplate = &launchTemplateInput{ID: ltID, Version: "1"}
		short.Timeout = 300 * time.Millisecond
		res, err := engine.Roll(ctx, short)
		if err == nil || !strings.Contains(err.Error(), "timeout of 300ms was reached") ||
			!strings.Contains(err.Error(), "so it was rolled back") {
			t.Fatalf("Roll error = %v, want a timeout whose rollback settled", err)
		}
		out, derr := asg.DescribeInstanceRefreshes(ctx, &autoscaling.DescribeInstanceRefreshesInput{
			AutoScalingGroupName: aws.String(req.GroupName), InstanceRefreshIds: []string{res.RefreshID},
		})
		if derr != nil || len(out.InstanceRefreshes) != 1 {
			t.Fatalf("DescribeInstanceRefreshes: %v", derr)
		}
		if s := out.InstanceRefreshes[0].Status; s != astypes.InstanceRefreshStatusRollbackSuccessful {
			t.Errorf("refresh %s is %s, want RollbackSuccessful", res.RefreshID, s)
		}
		if v := aws.ToString(emulatorGroup(t, ctx, asg, req.GroupName).LaunchTemplate.Version); v != "2" {
			t.Errorf("group saved launch template version %q after the rollback, want 2 (unchanged)", v)
		}
		if g := emulatorGroup(t, ctx, asg, req.GroupName); len(g.SuspendedProcesses) != 0 {
			t.Errorf("processes left suspended after the timeout: %+v", g.SuspendedProcesses)
		}
	})
}
