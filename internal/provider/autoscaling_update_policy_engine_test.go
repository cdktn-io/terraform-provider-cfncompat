// Copyright (c) 2026 cdktn-io
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	astypes "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

const fakeRefreshID = "refresh-1"

// fakeASG scripts the Auto Scaling side of a roll. Statuses are returned one
// per poll of the started refresh, the last one repeating.
type fakeASG struct {
	mu sync.Mutex

	group      astypes.AutoScalingGroup
	groupErr   error
	existing   []astypes.InstanceRefresh
	statuses   []astypes.InstanceRefreshStatus
	afterRoll  []astypes.InstanceRefreshStatus
	reason     string
	startErr   error
	suspendErr error
	resumeErr  error
	pollErr    error
	// pollErrPolls > 0 limits pollErr to the first pollErrPolls polls.
	pollErrPolls int
	// pollHonoursCtx makes a poll fail with ctx.Err() once ctx is done, as an
	// HTTP call in flight during Ctrl-C does.
	pollHonoursCtx bool
	rollbackEr     error
	cancelErr      error
	onPoll         func(n int)

	calls       []string
	started     *autoscaling.StartInstanceRefreshInput
	updated     *autoscaling.UpdateAutoScalingGroupInput
	suspended   []string
	resumed     []string
	resumeCtxOK bool
	polls       int
	rolledBack  bool
}

func newFakeASG(desired int32) *fakeASG {
	return &fakeASG{group: astypes.AutoScalingGroup{
		AutoScalingGroupName: aws.String("asg"),
		DesiredCapacity:      aws.Int32(desired),
		LaunchTemplate:       &astypes.LaunchTemplateSpecification{LaunchTemplateId: aws.String("lt-1"), Version: aws.String("1")},
	}}
}

func (f *fakeASG) record(op string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, op)
}

func (f *fakeASG) did(op string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c == op {
			return true
		}
	}
	return false
}

func (f *fakeASG) DescribeAutoScalingGroups(_ context.Context, in *autoscaling.DescribeAutoScalingGroupsInput, _ ...func(*autoscaling.Options)) (*autoscaling.DescribeAutoScalingGroupsOutput, error) {
	f.record("DescribeAutoScalingGroups")
	if f.groupErr != nil {
		return nil, f.groupErr
	}
	if len(in.AutoScalingGroupNames) != 1 || in.AutoScalingGroupNames[0] != aws.ToString(f.group.AutoScalingGroupName) {
		return &autoscaling.DescribeAutoScalingGroupsOutput{}, nil
	}
	return &autoscaling.DescribeAutoScalingGroupsOutput{AutoScalingGroups: []astypes.AutoScalingGroup{f.group}}, nil
}

func (f *fakeASG) DescribeInstanceRefreshes(ctx context.Context, in *autoscaling.DescribeInstanceRefreshesInput, _ ...func(*autoscaling.Options)) (*autoscaling.DescribeInstanceRefreshesOutput, error) {
	if len(in.InstanceRefreshIds) == 0 {
		f.record("ListInstanceRefreshes")
		return &autoscaling.DescribeInstanceRefreshesOutput{InstanceRefreshes: f.existing}, nil
	}
	f.record("PollInstanceRefresh")
	f.mu.Lock()
	f.polls++
	n := f.polls
	seq := f.statuses
	if f.rolledBack && f.afterRoll != nil {
		seq = f.afterRoll
	}
	err := f.pollErr
	if f.pollErrPolls > 0 && n > f.pollErrPolls {
		err = nil
	}
	f.mu.Unlock()
	if f.onPoll != nil {
		f.onPoll(n)
	}
	if f.pollHonoursCtx && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	idx := n - 1
	if f.rolledBack {
		idx = 0
	}
	if idx >= len(seq) {
		idx = len(seq) - 1
	}
	return &autoscaling.DescribeInstanceRefreshesOutput{InstanceRefreshes: []astypes.InstanceRefresh{{
		InstanceRefreshId:  aws.String(fakeRefreshID),
		Status:             seq[idx],
		StatusReason:       aws.String(f.reason),
		PercentageComplete: aws.Int32(int32(10 * n)),
	}}}, nil
}

func (f *fakeASG) StartInstanceRefresh(_ context.Context, in *autoscaling.StartInstanceRefreshInput, _ ...func(*autoscaling.Options)) (*autoscaling.StartInstanceRefreshOutput, error) {
	f.record("StartInstanceRefresh")
	f.started = in
	if f.startErr != nil {
		return nil, f.startErr
	}
	return &autoscaling.StartInstanceRefreshOutput{InstanceRefreshId: aws.String(fakeRefreshID)}, nil
}

func (f *fakeASG) CancelInstanceRefresh(_ context.Context, _ *autoscaling.CancelInstanceRefreshInput, _ ...func(*autoscaling.Options)) (*autoscaling.CancelInstanceRefreshOutput, error) {
	f.record("CancelInstanceRefresh")
	if f.cancelErr != nil {
		return nil, f.cancelErr
	}
	return &autoscaling.CancelInstanceRefreshOutput{InstanceRefreshId: aws.String(fakeRefreshID)}, nil
}

func (f *fakeASG) RollbackInstanceRefresh(ctx context.Context, _ *autoscaling.RollbackInstanceRefreshInput, _ ...func(*autoscaling.Options)) (*autoscaling.RollbackInstanceRefreshOutput, error) {
	f.record("RollbackInstanceRefresh")
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if f.rollbackEr != nil {
		return nil, f.rollbackEr
	}
	f.mu.Lock()
	f.rolledBack = true
	f.mu.Unlock()
	return &autoscaling.RollbackInstanceRefreshOutput{InstanceRefreshId: aws.String(fakeRefreshID)}, nil
}

func (f *fakeASG) SuspendProcesses(_ context.Context, in *autoscaling.SuspendProcessesInput, _ ...func(*autoscaling.Options)) (*autoscaling.SuspendProcessesOutput, error) {
	f.record("SuspendProcesses")
	f.suspended = in.ScalingProcesses
	return &autoscaling.SuspendProcessesOutput{}, f.suspendErr
}

func (f *fakeASG) ResumeProcesses(ctx context.Context, in *autoscaling.ResumeProcessesInput, _ ...func(*autoscaling.Options)) (*autoscaling.ResumeProcessesOutput, error) {
	f.record("ResumeProcesses")
	f.resumed = in.ScalingProcesses
	f.resumeCtxOK = ctx.Err() == nil
	return &autoscaling.ResumeProcessesOutput{}, f.resumeErr
}

func (f *fakeASG) UpdateAutoScalingGroup(_ context.Context, in *autoscaling.UpdateAutoScalingGroupInput, _ ...func(*autoscaling.Options)) (*autoscaling.UpdateAutoScalingGroupOutput, error) {
	f.record("UpdateAutoScalingGroup")
	f.updated = in
	return &autoscaling.UpdateAutoScalingGroupOutput{}, nil
}

// fakeEC2 resolves "$Latest" to latest and echoes numbered versions.
type fakeEC2 struct {
	latest  int64
	imageID string
	// images overrides imageID per resolved version number.
	images map[int64]string
	err    error
	inputs []*ec2.DescribeLaunchTemplateVersionsInput
}

func (f *fakeEC2) DescribeLaunchTemplateVersions(_ context.Context, in *ec2.DescribeLaunchTemplateVersionsInput, _ ...func(*ec2.Options)) (*ec2.DescribeLaunchTemplateVersionsOutput, error) {
	f.inputs = append(f.inputs, in)
	if f.err != nil {
		return nil, f.err
	}
	n := f.latest
	if v := in.Versions[0]; v != "$Latest" {
		parsed, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, err
		}
		n = parsed
	}
	image := f.imageID
	if v, ok := f.images[n]; ok {
		image = v
	}
	if image == "" {
		image = "ami-0123456789abcdef0"
	}
	return &ec2.DescribeLaunchTemplateVersionsOutput{LaunchTemplateVersions: []ec2types.LaunchTemplateVersion{{
		VersionNumber:      aws.Int64(n),
		LaunchTemplateData: &ec2types.ResponseLaunchTemplateData{ImageId: aws.String(image)},
	}}}, nil
}

func testEngine(f *fakeASG, e *fakeEC2) *asgRefreshEngine {
	if e == nil {
		e = &fakeEC2{latest: 5}
	}
	eng := newASGRefreshEngine(f, e)
	eng.pollMin, eng.pollMax = time.Millisecond, 2*time.Millisecond
	eng.rollbackGrace = 2 * time.Second
	eng.cleanupWait = time.Second
	eng.pollErrorBudget = 50 * time.Millisecond
	return eng
}

func modeBRolling() rollRequest {
	return rollRequest{
		GroupName:      "asg",
		LaunchTemplate: &launchTemplateInput{ID: "lt-1"},
		RollingUpdate:  &rollingUpdateSpec{MaxBatchSize: 1, SuspendProcesses: []string{"HealthCheck", "InstanceRefresh"}},
		Timeout:        time.Minute,
	}
}

func modeARolling() rollRequest {
	r := modeBRolling()
	r.LaunchTemplate = nil
	return r
}

func TestRollModeBSuccessWireShape(t *testing.T) {
	t.Parallel()
	f := newFakeASG(4)
	f.statuses = []astypes.InstanceRefreshStatus{"Pending", "InProgress", "Baking", "Successful"}
	ec := &fakeEC2{latest: 5}

	res, err := testEngine(f, ec).Roll(context.Background(), modeBRolling())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.RefreshID != fakeRefreshID || res.Status != "Successful" {
		t.Errorf("result = %+v", res)
	}
	in := f.started
	if in == nil || in.DesiredConfiguration == nil || in.DesiredConfiguration.LaunchTemplate == nil {
		t.Fatalf("StartInstanceRefresh carried no desired configuration: %+v", in)
	}
	if v := aws.ToString(in.DesiredConfiguration.LaunchTemplate.Version); v != "5" {
		t.Errorf("version not pinned to the latest number: %q", v)
	}
	if !aws.ToBool(in.Preferences.AutoRollback) {
		t.Error("mode B must request AutoRollback")
	}
	if in.Strategy != astypes.RefreshStrategyRolling {
		t.Errorf("strategy = %q", in.Strategy)
	}
	if aws.ToInt32(in.Preferences.MinHealthyPercentage) != 75 {
		t.Errorf("rolling translation not applied against live capacity: %+v", in.Preferences)
	}
	if got := ec.inputs[0].Versions; len(got) != 1 || got[0] != "$Latest" || aws.ToString(ec.inputs[0].LaunchTemplateId) != "lt-1" {
		t.Errorf("launch template resolution input = %+v", ec.inputs[0])
	}
	if len(f.suspended) != 1 || f.suspended[0] != "HealthCheck" {
		t.Errorf("suspended %v, want [HealthCheck] (InstanceRefresh stripped)", f.suspended)
	}
	if len(f.resumed) != 1 || f.resumed[0] != "HealthCheck" {
		t.Errorf("resumed %v, want [HealthCheck]", f.resumed)
	}
	if f.polls != 4 {
		t.Errorf("polled %d times, want 4 (Baking is not terminal)", f.polls)
	}
}

func TestRollRollingUpdateReadsMaintenancePolicy(t *testing.T) {
	t.Parallel()
	f := newFakeASG(4)
	f.statuses = []astypes.InstanceRefreshStatus{"Successful"}
	f.group.InstanceMaintenancePolicy = &astypes.InstanceMaintenancePolicy{MinHealthyPercentage: aws.Int32(90), MaxHealthyPercentage: aws.Int32(150)}
	if _, err := testEngine(f, nil).Roll(context.Background(), modeBRolling()); err != nil {
		t.Fatal(err)
	}
	if p := f.started.Preferences; aws.ToInt32(p.MinHealthyPercentage) != 75 || aws.ToInt32(p.MaxHealthyPercentage) != 100 {
		t.Errorf("Min/Max = %v/%v, want 75/100 so the policy's Max 150 does not apply", p.MinHealthyPercentage, p.MaxHealthyPercentage)
	}
}

func TestRollModeANoDesiredConfiguration(t *testing.T) {
	t.Parallel()
	f := newFakeASG(2)
	f.statuses = []astypes.InstanceRefreshStatus{"Successful"}
	ec := &fakeEC2{latest: 5}
	if _, err := testEngine(f, ec).Roll(context.Background(), modeARolling()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if f.started.DesiredConfiguration != nil {
		t.Error("mode A must send no desired configuration")
	}
	if f.started.Preferences.AutoRollback == nil || *f.started.Preferences.AutoRollback {
		t.Error("mode A must send AutoRollback=false explicitly")
	}
	if len(ec.inputs) != 0 {
		t.Error("mode A must not resolve launch templates")
	}
}

func TestRollEveryTerminalStatus(t *testing.T) {
	t.Parallel()
	cases := map[astypes.InstanceRefreshStatus]string{
		"Successful":         "",
		"Failed":             "ended in status Failed",
		"Cancelled":          "ended in status Cancelled",
		"RollbackSuccessful": "was rolled back",
		"RollbackFailed":     "UPDATE_ROLLBACK_FAILED",
	}
	for status, want := range cases {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			f := newFakeASG(2)
			f.reason = "the reason"
			f.statuses = []astypes.InstanceRefreshStatus{"InProgress", "RollbackInProgress", status}
			res, err := testEngine(f, nil).Roll(context.Background(), modeBRolling())
			if res.Status != string(status) {
				t.Errorf("status = %q, want %q", res.Status, status)
			}
			if want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), fakeRefreshID) ||
				!strings.Contains(err.Error(), "the reason") {
				t.Errorf("error = %v, want it to contain %q, the refresh id and the reason", err, want)
			}
			if !f.did("ResumeProcesses") {
				t.Error("processes were not resumed")
			}
		})
	}
}

func TestRollModeAFailureMentionsMixedFleet(t *testing.T) {
	t.Parallel()
	f := newFakeASG(2)
	f.statuses = []astypes.InstanceRefreshStatus{"Failed"}
	_, err := testEngine(f, nil).Roll(context.Background(), modeARolling())
	if err == nil || !strings.Contains(err.Error(), "no automatic rollback") {
		t.Errorf("error = %v", err)
	}
}

func TestRollResumeAlwaysRuns(t *testing.T) {
	t.Parallel()
	t.Run("start fails", func(t *testing.T) {
		t.Parallel()
		f := newFakeASG(2)
		f.startErr = errors.New("boom")
		if _, err := testEngine(f, nil).Roll(context.Background(), modeBRolling()); err == nil {
			t.Fatal("want an error")
		}
		if len(f.resumed) != 1 {
			t.Errorf("resumed %v after a failed start", f.resumed)
		}
	})
	t.Run("poll keeps failing", func(t *testing.T) {
		t.Parallel()
		f := newFakeASG(2)
		f.statuses = []astypes.InstanceRefreshStatus{"InProgress"}
		f.pollErr = errors.New("throttled for good")
		eng := testEngine(f, nil)
		eng.rollbackGrace = 30 * time.Millisecond
		_, err := eng.Roll(context.Background(), modeBRolling())
		if err == nil || !strings.Contains(err.Error(), "polling the refresh kept failing") ||
			!strings.Contains(err.Error(), "throttled for good") {
			t.Fatalf("error = %v", err)
		}
		if !f.did("RollbackInstanceRefresh") {
			t.Error("a refresh that cannot be polled was abandoned instead of rolled back")
		}
		if len(f.resumed) != 1 || !f.resumeCtxOK {
			t.Errorf("resumed %v after a failed poll", f.resumed)
		}
	})
	t.Run("resume failure is reported, not swallowed", func(t *testing.T) {
		t.Parallel()
		f := newFakeASG(2)
		f.statuses = []astypes.InstanceRefreshStatus{"Successful"}
		f.resumeErr = errors.New("denied")
		_, err := testEngine(f, nil).Roll(context.Background(), modeBRolling())
		if err == nil || !strings.Contains(err.Error(), "resume them manually") {
			t.Errorf("error = %v", err)
		}
	})
	t.Run("nothing suspended means nothing resumed", func(t *testing.T) {
		t.Parallel()
		f := newFakeASG(2)
		f.statuses = []astypes.InstanceRefreshStatus{"Successful"}
		f.group.SuspendedProcesses = []astypes.SuspendedProcess{{ProcessName: aws.String("HealthCheck")}}
		res, err := testEngine(f, nil).Roll(context.Background(), modeBRolling())
		if err != nil {
			t.Fatal(err)
		}
		if f.did("SuspendProcesses") || f.did("ResumeProcesses") {
			t.Errorf("an operator-suspended process was touched: %v", f.calls)
		}
		// It may also be a leftover from a killed apply, so the user is told.
		if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "[HealthCheck]") ||
			!strings.Contains(res.Warnings[0], "resume-processes") {
			t.Errorf("warnings = %q", res.Warnings)
		}
	})
	t.Run("suspend fails: no refresh", func(t *testing.T) {
		t.Parallel()
		f := newFakeASG(2)
		f.suspendErr = errors.New("denied")
		if _, err := testEngine(f, nil).Roll(context.Background(), modeBRolling()); err == nil {
			t.Fatal("want an error")
		}
		if f.did("StartInstanceRefresh") {
			t.Error("refresh started although suspending failed")
		}
	})
}

func TestRollPollErrors(t *testing.T) {
	t.Parallel()
	t.Run("transient errors are retried", func(t *testing.T) {
		t.Parallel()
		f := newFakeASG(2)
		f.statuses = []astypes.InstanceRefreshStatus{"InProgress", "InProgress", "InProgress", "Successful"}
		f.pollErr, f.pollErrPolls = errors.New("connection reset"), 2
		eng := testEngine(f, nil)
		eng.pollErrorBudget = time.Minute
		res, err := eng.Roll(context.Background(), modeBRolling())
		if err != nil || res.Status != "Successful" {
			t.Fatalf("got %+v, %v; want the roll to survive two failed polls", res, err)
		}
		if f.did("RollbackInstanceRefresh") || f.did("CancelInstanceRefresh") {
			t.Errorf("calls = %v", f.calls)
		}
	})
	t.Run("timeout while polls fail still rolls back", func(t *testing.T) {
		t.Parallel()
		f := newFakeASG(2)
		f.statuses = []astypes.InstanceRefreshStatus{"InProgress"}
		f.afterRoll = []astypes.InstanceRefreshStatus{"RollbackSuccessful"}
		f.pollErr = errors.New("connection reset")
		eng := testEngine(f, nil)
		eng.pollErrorBudget = time.Hour
		eng.rollbackGrace = 30 * time.Millisecond
		req := modeBRolling()
		req.Timeout = 20 * time.Millisecond
		_, err := eng.Roll(context.Background(), req)
		if err == nil || !strings.Contains(err.Error(), "timeout of 20ms was reached") {
			t.Fatalf("error = %v", err)
		}
		if !f.did("RollbackInstanceRefresh") {
			t.Errorf("calls = %v, want a rollback", f.calls)
		}
	})
	t.Run("mode A: lasting errors cancel", func(t *testing.T) {
		t.Parallel()
		f := newFakeASG(2)
		f.statuses = []astypes.InstanceRefreshStatus{"InProgress"}
		f.pollErr = errors.New("denied")
		_, err := testEngine(f, nil).Roll(context.Background(), modeARolling())
		if err == nil || !strings.Contains(err.Error(), "so it was cancelled") || !f.did("CancelInstanceRefresh") {
			t.Fatalf("error = %v, calls = %v", err, f.calls)
		}
	})
}

func TestRollContextCancelDuringPoll(t *testing.T) {
	t.Parallel()
	f := newFakeASG(2)
	f.statuses = []astypes.InstanceRefreshStatus{"InProgress"}
	f.afterRoll = []astypes.InstanceRefreshStatus{"RollbackSuccessful"}
	f.pollHonoursCtx = true
	ctx, cancel := context.WithCancel(context.Background())
	f.onPoll = func(n int) {
		if n == 2 {
			cancel()
		}
	}
	res, err := testEngine(f, nil).Roll(ctx, modeBRolling())
	if err == nil || !strings.Contains(err.Error(), "interrupted") || !strings.Contains(err.Error(), "so it was rolled back") {
		t.Fatalf("error = %v", err)
	}
	if res.Status != "RollbackSuccessful" || !f.did("RollbackInstanceRefresh") {
		t.Errorf("status = %q, calls = %v", res.Status, f.calls)
	}
	if !f.resumeCtxOK || len(f.resumed) != 1 {
		t.Error("processes not resumed on a live context")
	}
}

func TestRollContextCancelModeBRollsBack(t *testing.T) {
	t.Parallel()
	f := newFakeASG(2)
	f.statuses = []astypes.InstanceRefreshStatus{"InProgress"}
	f.afterRoll = []astypes.InstanceRefreshStatus{"RollbackSuccessful"}
	ctx, cancel := context.WithCancel(context.Background())
	f.onPoll = func(n int) {
		if n == 2 {
			cancel()
		}
	}
	res, err := testEngine(f, nil).Roll(ctx, modeBRolling())
	if err == nil || !strings.Contains(err.Error(), "interrupted") || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("error = %v", err)
	}
	if res.Status != "RollbackSuccessful" {
		t.Errorf("status = %q", res.Status)
	}
	if !f.did("RollbackInstanceRefresh") || f.did("CancelInstanceRefresh") {
		t.Errorf("calls = %v, want a rollback and no cancel", f.calls)
	}
	if !f.resumeCtxOK {
		t.Error("resume ran on the cancelled context")
	}
}

func TestRollContextCancelModeACancels(t *testing.T) {
	t.Parallel()
	f := newFakeASG(2)
	f.statuses = []astypes.InstanceRefreshStatus{"InProgress"}
	ctx, cancel := context.WithCancel(context.Background())
	f.onPoll = func(int) { cancel() }
	_, err := testEngine(f, nil).Roll(ctx, modeARolling())
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("error = %v", err)
	}
	if !f.did("CancelInstanceRefresh") || f.did("RollbackInstanceRefresh") {
		t.Errorf("calls = %v, want a cancel and no rollback", f.calls)
	}
	if !f.resumeCtxOK || len(f.resumed) != 1 {
		t.Error("processes not resumed on a live context after Ctrl-C")
	}
}

func TestRollTimeoutRollsBack(t *testing.T) {
	t.Parallel()
	f := newFakeASG(2)
	f.statuses = []astypes.InstanceRefreshStatus{"InProgress"}
	f.afterRoll = []astypes.InstanceRefreshStatus{"RollbackInProgress"}
	eng := testEngine(f, nil)
	eng.rollbackGrace = 30 * time.Millisecond
	req := modeBRolling()
	req.Timeout = 20 * time.Millisecond
	_, err := eng.Roll(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "timeout of 20ms was reached") ||
		!strings.Contains(err.Error(), "continues in AWS") {
		t.Fatalf("error = %v, want a timeout whose bounded rollback wait expired", err)
	}
	if !f.did("RollbackInstanceRefresh") {
		t.Error("no rollback on timeout")
	}
	if len(f.resumed) != 1 || !f.resumeCtxOK {
		t.Errorf("resumed %v (live context %v) after the timeout", f.resumed, f.resumeCtxOK)
	}
}

func TestRollTimeoutModeACancels(t *testing.T) {
	t.Parallel()
	f := newFakeASG(2)
	f.statuses = []astypes.InstanceRefreshStatus{"InProgress"}
	req := modeARolling()
	req.Timeout = 10 * time.Millisecond
	_, err := testEngine(f, nil).Roll(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "timeout") || !f.did("CancelInstanceRefresh") {
		t.Fatalf("error = %v, calls = %v", err, f.calls)
	}
	if len(f.resumed) != 1 || !f.resumeCtxOK {
		t.Errorf("resumed %v (live context %v) after the timeout", f.resumed, f.resumeCtxOK)
	}
}

func TestRollInterruptFailures(t *testing.T) {
	t.Parallel()
	cancelAtFirstPoll := func(f *fakeASG) context.Context {
		ctx, cancel := context.WithCancel(context.Background())
		f.onPoll = func(n int) {
			if n == 1 {
				cancel()
			}
		}
		return ctx
	}
	t.Run("mode A: refresh finished before the cancel", func(t *testing.T) {
		t.Parallel()
		f := newFakeASG(2)
		f.statuses = []astypes.InstanceRefreshStatus{"InProgress", "Successful"}
		f.cancelErr = &astypes.ActiveInstanceRefreshNotFoundFault{}
		res, err := testEngine(f, nil).Roll(cancelAtFirstPoll(f), modeARolling())
		if err != nil || res.Status != "Successful" {
			t.Errorf("got %+v, %v; want the refresh that finished meanwhile reported as success", res, err)
		}
	})
	t.Run("mode A: refresh failed before the cancel", func(t *testing.T) {
		t.Parallel()
		f := newFakeASG(2)
		f.reason = "launch failed"
		f.statuses = []astypes.InstanceRefreshStatus{"InProgress", "Failed"}
		f.cancelErr = &astypes.ActiveInstanceRefreshNotFoundFault{}
		res, err := testEngine(f, nil).Roll(cancelAtFirstPoll(f), modeARolling())
		if err == nil || !strings.Contains(err.Error(), "ended in status Failed") || !strings.Contains(err.Error(), "launch failed") ||
			res.Status != "Failed" {
			t.Errorf("got %+v, %v", res, err)
		}
	})
	t.Run("mode A: cancel fails while running", func(t *testing.T) {
		t.Parallel()
		f := newFakeASG(2)
		f.statuses = []astypes.InstanceRefreshStatus{"InProgress"}
		f.cancelErr = errors.New("access denied")
		_, err := testEngine(f, nil).Roll(cancelAtFirstPoll(f), modeARolling())
		if err == nil || !strings.Contains(err.Error(), "cancelling it failed") || !strings.Contains(err.Error(), "access denied") {
			t.Errorf("error = %v", err)
		}
		if !f.resumeCtxOK || len(f.resumed) != 1 {
			t.Error("processes not resumed")
		}
	})
	t.Run("mode B: rollback call fails while running", func(t *testing.T) {
		t.Parallel()
		f := newFakeASG(2)
		f.statuses = []astypes.InstanceRefreshStatus{"InProgress"}
		f.rollbackEr = errors.New("not authorized to perform autoscaling:RollbackInstanceRefresh")
		_, err := testEngine(f, nil).Roll(cancelAtFirstPoll(f), modeBRolling())
		if err == nil || !strings.Contains(err.Error(), "starting its rollback failed") || !strings.Contains(err.Error(), "not authorized") {
			t.Errorf("error = %v", err)
		}
		if !f.resumeCtxOK || len(f.resumed) != 1 {
			t.Error("processes not resumed")
		}
	})
	t.Run("mode B: rollback call fails after the refresh failed", func(t *testing.T) {
		t.Parallel()
		f := newFakeASG(2)
		f.reason = "alarm"
		f.statuses = []astypes.InstanceRefreshStatus{"InProgress", "RollbackFailed"}
		f.rollbackEr = &astypes.ActiveInstanceRefreshNotFoundFault{}
		res, err := testEngine(f, nil).Roll(cancelAtFirstPoll(f), modeBRolling())
		if err == nil || !strings.Contains(err.Error(), "repair the group manually") || res.Status != "RollbackFailed" {
			t.Errorf("got %+v, %v", res, err)
		}
	})
	t.Run("mode B: the rollback itself fails", func(t *testing.T) {
		t.Parallel()
		f := newFakeASG(2)
		f.reason = "old AMI deregistered"
		f.statuses = []astypes.InstanceRefreshStatus{"InProgress"}
		f.afterRoll = []astypes.InstanceRefreshStatus{"RollbackFailed"}
		res, err := testEngine(f, nil).Roll(cancelAtFirstPoll(f), modeBRolling())
		if err == nil || !strings.Contains(err.Error(), "interrupted") || !strings.Contains(err.Error(), "repair the group manually") ||
			strings.Contains(err.Error(), "so it was rolled back") || !strings.Contains(err.Error(), "old AMI deregistered") {
			t.Errorf("error = %v", err)
		}
		if res.Status != "RollbackFailed" {
			t.Errorf("status = %q", res.Status)
		}
	})
}

func TestRollInterruptAfterSuccessIsSuccess(t *testing.T) {
	t.Parallel()
	f := newFakeASG(2)
	f.statuses = []astypes.InstanceRefreshStatus{"InProgress", "Successful"}
	f.rollbackEr = &astypes.ActiveInstanceRefreshNotFoundFault{}
	ctx, cancel := context.WithCancel(context.Background())
	f.onPoll = func(n int) {
		if n == 1 {
			cancel()
		}
	}
	res, err := testEngine(f, nil).Roll(ctx, modeBRolling())
	if err != nil || res.Status != "Successful" {
		t.Errorf("got %+v, %v; want the refresh that finished meanwhile reported as success", res, err)
	}
}

func TestRollRefusesActiveRefresh(t *testing.T) {
	t.Parallel()
	for _, status := range []astypes.InstanceRefreshStatus{"Pending", "InProgress", "Cancelling", "RollbackInProgress", "Baking"} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			f := newFakeASG(2)
			f.existing = []astypes.InstanceRefresh{
				{InstanceRefreshId: aws.String("old"), Status: "Successful"},
				{InstanceRefreshId: aws.String("someone-elses"), Status: status},
			}
			_, err := testEngine(f, nil).Roll(context.Background(), modeBRolling())
			if err == nil || !strings.Contains(err.Error(), "someone-elses") {
				t.Fatalf("error = %v, want it to name the active refresh", err)
			}
			for _, op := range []string{"StartInstanceRefresh", "CancelInstanceRefresh", "SuspendProcesses"} {
				if f.did(op) {
					t.Errorf("%s was called beside an active refresh", op)
				}
			}
		})
	}
}

func TestRollStartRaceInstanceRefreshInProgress(t *testing.T) {
	t.Parallel()
	f := newFakeASG(2)
	f.startErr = &astypes.InstanceRefreshInProgressFault{}
	listed := 0
	eng := testEngine(f, nil)
	// The pre-check sees nothing; the refresh that won the race is listed by
	// the time StartInstanceRefresh fails.
	wrapped := &raceASG{fakeASG: f, listed: &listed}
	eng.asg = wrapped
	_, err := eng.Roll(context.Background(), modeBRolling())
	if err == nil || !strings.Contains(err.Error(), "racer") {
		t.Fatalf("error = %v, want the racing refresh named", err)
	}
	if f.did("CancelInstanceRefresh") {
		t.Error("the racing refresh was cancelled")
	}
}

type raceASG struct {
	*fakeASG
	listed *int
}

func (r *raceASG) DescribeInstanceRefreshes(ctx context.Context, in *autoscaling.DescribeInstanceRefreshesInput, o ...func(*autoscaling.Options)) (*autoscaling.DescribeInstanceRefreshesOutput, error) {
	if len(in.InstanceRefreshIds) == 0 {
		*r.listed++
		if *r.listed > 1 {
			return &autoscaling.DescribeInstanceRefreshesOutput{InstanceRefreshes: []astypes.InstanceRefresh{
				{InstanceRefreshId: aws.String("racer"), Status: "InProgress"},
			}}, nil
		}
	}
	return r.fakeASG.DescribeInstanceRefreshes(ctx, in, o...)
}

func TestRollLaunchTemplateRefusals(t *testing.T) {
	t.Parallel()
	t.Run("$Latest", func(t *testing.T) {
		t.Parallel()
		f := newFakeASG(2)
		req := modeBRolling()
		req.LaunchTemplate.Version = "$Latest"
		_, err := testEngine(f, nil).Roll(context.Background(), req)
		if err == nil || !strings.Contains(err.Error(), "AutoRollback") {
			t.Fatalf("error = %v", err)
		}
		if len(f.calls) != 0 {
			t.Errorf("AWS was called before refusing: %v", f.calls)
		}
	})
	t.Run("SSM parameter AMI", func(t *testing.T) {
		t.Parallel()
		f := newFakeASG(2)
		ec := &fakeEC2{latest: 3, imageID: "resolve:ssm:/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-x86_64"}
		_, err := testEngine(f, ec).Roll(context.Background(), modeBRolling())
		if err == nil || !strings.Contains(err.Error(), "SSM parameter") || !strings.Contains(err.Error(), "AutoRollback") {
			t.Fatalf("error = %v", err)
		}
		if f.did("StartInstanceRefresh") {
			t.Error("refresh started for an SSM-alias AMI")
		}
	})
	t.Run("explicit number kept", func(t *testing.T) {
		t.Parallel()
		f := newFakeASG(2)
		f.statuses = []astypes.InstanceRefreshStatus{"Successful"}
		ec := &fakeEC2{latest: 9}
		req := modeBRolling()
		req.LaunchTemplate = &launchTemplateInput{Name: "web", Version: "7"}
		if _, err := testEngine(f, ec).Roll(context.Background(), req); err != nil {
			t.Fatal(err)
		}
		lt := f.started.DesiredConfiguration.LaunchTemplate
		if aws.ToString(lt.Version) != "7" || aws.ToString(lt.LaunchTemplateName) != "web" || lt.LaunchTemplateId != nil {
			t.Errorf("launch template = %+v", lt)
		}
	})
	t.Run("resolution error", func(t *testing.T) {
		t.Parallel()
		f := newFakeASG(2)
		_, err := testEngine(f, &fakeEC2{err: errors.New("not found")}).Roll(context.Background(), modeBRolling())
		if err == nil || !strings.Contains(err.Error(), "resolving version $Latest") {
			t.Fatalf("error = %v", err)
		}
	})
}

func TestRollRefusesGroupThatCannotRollBack(t *testing.T) {
	t.Parallel()
	ssm := "resolve:ssm:/aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-arm64"
	cases := []struct {
		name  string
		group func(g *astypes.AutoScalingGroup)
		ec2   *fakeEC2
		want  string
	}{
		{name: "group on $Latest", want: "$Latest", group: func(g *astypes.AutoScalingGroup) {
			g.LaunchTemplate.Version = aws.String("$Latest")
		}},
		{name: "group on $Default", want: "$Default", group: func(g *astypes.AutoScalingGroup) {
			g.LaunchTemplate.Version = aws.String("$Default")
		}},
		{name: "group version unset", want: "unset", group: func(g *astypes.AutoScalingGroup) {
			g.LaunchTemplate.Version = nil
		}},
		{name: "mixed policy override on $Latest", want: "lt-9", group: func(g *astypes.AutoScalingGroup) {
			g.LaunchTemplate = nil
			g.MixedInstancesPolicy = &astypes.MixedInstancesPolicy{LaunchTemplate: &astypes.LaunchTemplate{
				LaunchTemplateSpecification: &astypes.LaunchTemplateSpecification{LaunchTemplateId: aws.String("lt-1"), Version: aws.String("2")},
				Overrides: []astypes.LaunchTemplateOverrides{{LaunchTemplateSpecification: &astypes.LaunchTemplateSpecification{
					LaunchTemplateId: aws.String("lt-9"), Version: aws.String("$Latest")}}},
			}}
		}},
		// The desired version 5 has a plain AMI; the saved version 1 has not.
		{name: "group version takes its AMI from SSM", want: "SSM parameter", group: func(*astypes.AutoScalingGroup) {},
			ec2: &fakeEC2{latest: 5, images: map[int64]string{1: ssm}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeASG(2)
			tc.group(&f.group)
			_, err := testEngine(f, tc.ec2).Roll(context.Background(), modeBRolling())
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "AutoRollback") {
				t.Fatalf("error = %v, want it to mention %q and AutoRollback", err, tc.want)
			}
			if f.did("SuspendProcesses") || f.did("StartInstanceRefresh") {
				t.Errorf("calls = %v: refused only after touching the group", f.calls)
			}
		})
	}
	t.Run("mode A has no rollback to refuse", func(t *testing.T) {
		t.Parallel()
		f := newFakeASG(2)
		f.statuses = []astypes.InstanceRefreshStatus{"Successful"}
		f.group.LaunchTemplate.Version = aws.String("$Latest")
		if _, err := testEngine(f, nil).Roll(context.Background(), modeARolling()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestRollMixedInstancesPolicyPinsEveryTemplate(t *testing.T) {
	t.Parallel()
	p, err := decodeMixedInstancesPolicyJSON(`{"LaunchTemplate": {"LaunchTemplateSpecification": {"LaunchTemplateId": "lt-1"},
		"Overrides": [{"InstanceType": "t3.micro", "LaunchTemplateSpecification": {"LaunchTemplateId": "lt-2", "Version": "7"}}]}}`)
	if err != nil {
		t.Fatal(err)
	}
	f := newFakeASG(2)
	f.statuses = []astypes.InstanceRefreshStatus{"Successful"}
	req := modeBRolling()
	req.LaunchTemplate, req.MixedInstancesPolicy = nil, p
	if _, err := testEngine(f, &fakeEC2{latest: 4}).Roll(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	mip := f.started.DesiredConfiguration.MixedInstancesPolicy
	if aws.ToString(mip.LaunchTemplate.LaunchTemplateSpecification.Version) != "4" ||
		aws.ToString(mip.LaunchTemplate.Overrides[0].LaunchTemplateSpecification.Version) != "7" {
		t.Errorf("versions not pinned: %+v", mip.LaunchTemplate)
	}
	if !aws.ToBool(f.started.Preferences.AutoRollback) {
		t.Error("a mixed instances policy is a desired configuration: AutoRollback expected")
	}
}

func TestRollEmptyGroup(t *testing.T) {
	t.Parallel()
	t.Run("mode A: nothing to roll", func(t *testing.T) {
		t.Parallel()
		f := newFakeASG(0)
		res, err := testEngine(f, nil).Roll(context.Background(), modeARolling())
		if err != nil || res.Status != asgRefreshStatusSkipped {
			t.Fatalf("got %+v, %v", res, err)
		}
		if f.did("StartInstanceRefresh") || f.did("UpdateAutoScalingGroup") || f.did("SuspendProcesses") {
			t.Errorf("calls = %v", f.calls)
		}
	})
	t.Run("mode B: configuration saved directly", func(t *testing.T) {
		t.Parallel()
		f := newFakeASG(0)
		res, err := testEngine(f, &fakeEC2{latest: 6}).Roll(context.Background(), modeBRolling())
		if err != nil || res.Status != asgRefreshStatusSkipped {
			t.Fatalf("got %+v, %v", res, err)
		}
		if f.updated == nil || aws.ToString(f.updated.LaunchTemplate.Version) != "6" {
			t.Errorf("UpdateAutoScalingGroup input = %+v", f.updated)
		}
		if f.did("StartInstanceRefresh") {
			t.Error("refresh started on an empty group")
		}
	})
}

func TestRollInstanceRefreshPolicy(t *testing.T) {
	t.Parallel()
	f := newFakeASG(3)
	f.statuses = []astypes.InstanceRefreshStatus{"Successful"}
	f.group.InstanceMaintenancePolicy = &astypes.InstanceMaintenancePolicy{MinHealthyPercentage: aws.Int32(90), MaxHealthyPercentage: aws.Int32(120)}
	req := modeBRolling()
	req.RollingUpdate = nil
	req.InstanceRefresh = &instanceRefreshSpec{Strategy: asgStrategyReplaceRootVolume, CheckpointPercentages: []int32{50, 100}}
	if _, err := testEngine(f, nil).Roll(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	p := f.started.Preferences
	if f.started.Strategy != astypes.RefreshStrategyReplaceRootVolume || aws.ToInt32(p.MinHealthyPercentage) != 90 ||
		aws.ToInt32(p.MaxHealthyPercentage) != 120 || !aws.ToBool(p.SkipMatching) || !aws.ToBool(p.AutoRollback) {
		t.Errorf("start input = %+v / %+v", f.started, p)
	}
	if f.did("SuspendProcesses") {
		t.Error("instance_refresh has no suspend_processes")
	}
}

func TestRollGroupErrors(t *testing.T) {
	t.Parallel()
	f := newFakeASG(2)
	f.group.AutoScalingGroupName = aws.String("other")
	_, err := testEngine(f, nil).Roll(context.Background(), modeBRolling())
	if err == nil || !strings.Contains(err.Error(), `no Auto Scaling group named "asg"`) {
		t.Errorf("error = %v", err)
	}
	f2 := newFakeASG(2)
	f2.groupErr = errors.New("denied")
	if _, err := testEngine(f2, nil).Roll(context.Background(), modeBRolling()); err == nil {
		t.Error("want an error")
	}
}

func TestJitterStaysInRange(t *testing.T) {
	t.Parallel()
	e := newASGRefreshEngine(nil, nil)
	for range 200 {
		if d := e.jitter(); d < asgDefaultPollMin || d >= asgDefaultPollMax {
			t.Fatalf("jitter %s outside [%s, %s)", d, asgDefaultPollMin, asgDefaultPollMax)
		}
	}
}
