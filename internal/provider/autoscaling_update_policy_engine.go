// Copyright (c) 2026 cdktn-io
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	astypes "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

// asgRefreshAPI is the slice of the Auto Scaling client the update policy
// uses, narrow so the unit tests drive every path with a fake.
type asgRefreshAPI interface {
	DescribeAutoScalingGroups(ctx context.Context, in *autoscaling.DescribeAutoScalingGroupsInput, optFns ...func(*autoscaling.Options)) (*autoscaling.DescribeAutoScalingGroupsOutput, error)
	DescribeInstanceRefreshes(ctx context.Context, in *autoscaling.DescribeInstanceRefreshesInput, optFns ...func(*autoscaling.Options)) (*autoscaling.DescribeInstanceRefreshesOutput, error)
	StartInstanceRefresh(ctx context.Context, in *autoscaling.StartInstanceRefreshInput, optFns ...func(*autoscaling.Options)) (*autoscaling.StartInstanceRefreshOutput, error)
	CancelInstanceRefresh(ctx context.Context, in *autoscaling.CancelInstanceRefreshInput, optFns ...func(*autoscaling.Options)) (*autoscaling.CancelInstanceRefreshOutput, error)
	RollbackInstanceRefresh(ctx context.Context, in *autoscaling.RollbackInstanceRefreshInput, optFns ...func(*autoscaling.Options)) (*autoscaling.RollbackInstanceRefreshOutput, error)
	SuspendProcesses(ctx context.Context, in *autoscaling.SuspendProcessesInput, optFns ...func(*autoscaling.Options)) (*autoscaling.SuspendProcessesOutput, error)
	ResumeProcesses(ctx context.Context, in *autoscaling.ResumeProcessesInput, optFns ...func(*autoscaling.Options)) (*autoscaling.ResumeProcessesOutput, error)
	UpdateAutoScalingGroup(ctx context.Context, in *autoscaling.UpdateAutoScalingGroupInput, optFns ...func(*autoscaling.Options)) (*autoscaling.UpdateAutoScalingGroupOutput, error)
}

// launchTemplateVersionsAPI resolves a launch template version to its number
// and reads its AMI, in one call.
type launchTemplateVersionsAPI interface {
	DescribeLaunchTemplateVersions(ctx context.Context, in *ec2.DescribeLaunchTemplateVersionsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeLaunchTemplateVersionsOutput, error)
}

const (
	asgDefaultPollMin       = 15 * time.Second
	asgDefaultPollMax       = 30 * time.Second
	asgDefaultRollbackGrace = 10 * time.Minute
	asgDefaultCleanupWait   = 2 * time.Minute
	// asgDefaultPollErrorBudget outlasts a throttling burst or a short network
	// outage, after the SDK's own retries.
	asgDefaultPollErrorBudget = 15 * time.Minute

	// asgRefreshStatusSkipped is recorded in last_status when the group had no
	// instances, so no refresh was started.
	asgRefreshStatusSkipped = "Skipped"
)

// asgRefreshEngine runs one CloudFormation-style roll of an Auto Scaling group
// through an instance refresh.
type asgRefreshEngine struct {
	asg asgRefreshAPI
	ec2 launchTemplateVersionsAPI

	pollMin, pollMax time.Duration
	// rollbackGrace bounds the wait for a rollback to settle after Ctrl-C or
	// a timeout; cleanupWait bounds resume and cancel calls made after ctx ended.
	rollbackGrace time.Duration
	cleanupWait   time.Duration
	// pollErrorBudget is how long polls may keep failing before the roll is
	// interrupted (rolled back or cancelled) instead of abandoned.
	pollErrorBudget time.Duration
}

func newASGRefreshEngine(asg asgRefreshAPI, ec2Client launchTemplateVersionsAPI) *asgRefreshEngine {
	return &asgRefreshEngine{
		asg:             asg,
		ec2:             ec2Client,
		pollMin:         asgDefaultPollMin,
		pollMax:         asgDefaultPollMax,
		rollbackGrace:   asgDefaultRollbackGrace,
		cleanupWait:     asgDefaultCleanupWait,
		pollErrorBudget: asgDefaultPollErrorBudget,
	}
}

// launchTemplateInput is the policy's launch_template, before resolution.
type launchTemplateInput struct {
	ID, Name, Version string
}

// rollRequest is everything one roll needs, already validated.
type rollRequest struct {
	GroupName string
	// LaunchTemplate or MixedInstancesPolicy set means mode B: the refresh
	// carries the desired configuration and AutoRollback.
	LaunchTemplate       *launchTemplateInput
	MixedInstancesPolicy *astypes.MixedInstancesPolicy
	RollingUpdate        *rollingUpdateSpec
	InstanceRefresh      *instanceRefreshSpec
	Timeout              time.Duration
}

func (r rollRequest) ownsConfiguration() bool {
	return r.LaunchTemplate != nil || r.MixedInstancesPolicy != nil
}

// rollResult is what the resource records in its computed attributes.
type rollResult struct {
	RefreshID    string
	Status       string
	StatusReason string
	// Warnings are surfaced as warning diagnostics, on success and failure.
	Warnings []string
}

func asgRefreshTerminal(s astypes.InstanceRefreshStatus) bool {
	switch s {
	case astypes.InstanceRefreshStatusSuccessful, astypes.InstanceRefreshStatusFailed,
		astypes.InstanceRefreshStatusCancelled, astypes.InstanceRefreshStatusRollbackSuccessful,
		astypes.InstanceRefreshStatusRollbackFailed:
		return true
	}
	return false
}

// Roll resolves the desired configuration, refuses to run beside another
// refresh, then starts one refresh and waits for a terminal status. It always
// resumes the processes it suspended.
func (e *asgRefreshEngine) Roll(ctx context.Context, req rollRequest) (result rollResult, err error) {
	desired, err := e.resolveDesiredConfiguration(ctx, req)
	if err != nil {
		return rollResult{}, err
	}

	group, err := e.describeGroup(ctx, req.GroupName)
	if err != nil {
		return rollResult{}, err
	}
	if err := e.refuseActiveRefresh(ctx, req.GroupName); err != nil {
		return rollResult{}, err
	}

	capacity := aws.ToInt32(group.DesiredCapacity)
	if capacity == 0 {
		return e.applyWithoutInstances(ctx, req, desired)
	}
	if req.ownsConfiguration() {
		if err := e.checkGroupRollbackable(ctx, group); err != nil {
			return rollResult{}, err
		}
	}

	var prefs *astypes.RefreshPreferences
	var suspend []string
	strategy := astypes.RefreshStrategyRolling
	if req.RollingUpdate != nil {
		prefs, _ = translateRollingUpdate(capacity, *req.RollingUpdate, group.InstanceMaintenancePolicy)
		var already []string
		for _, p := range group.SuspendedProcesses {
			already = append(already, aws.ToString(p.ProcessName))
		}
		suspend = processesToSuspend(req.RollingUpdate.SuspendProcesses, already)
		if left := processesLeftSuspended(req.RollingUpdate.SuspendProcesses, already); len(left) > 0 {
			warning := fmt.Sprintf("processes %v listed in suspend_processes were already suspended on Auto Scaling group "+
				"%q, so this roll leaves them suspended afterwards. If an earlier apply was killed before it could resume "+
				"them, resume them yourself (aws autoscaling resume-processes)", left, req.GroupName)
			tflog.Warn(ctx, warning)
			defer func() { result.Warnings = append(result.Warnings, warning) }()
		}
	} else {
		spec := *req.InstanceRefresh
		prefs = instanceRefreshPreferences(spec, group.InstanceMaintenancePolicy)
		if spec.Strategy != "" {
			strategy = astypes.RefreshStrategy(spec.Strategy)
		}
	}
	prefs.AutoRollback = aws.Bool(req.ownsConfiguration())

	if len(suspend) > 0 {
		if _, err := e.asg.SuspendProcesses(ctx, &autoscaling.SuspendProcessesInput{
			AutoScalingGroupName: aws.String(req.GroupName),
			ScalingProcesses:     suspend,
		}); err != nil {
			return rollResult{}, fmt.Errorf("suspending processes %v on Auto Scaling group %q: %w", suspend, req.GroupName, err)
		}
		tflog.Info(ctx, "suspended Auto Scaling processes for the roll", map[string]any{"group": req.GroupName, "processes": suspend})
		defer func() {
			if rerr := e.resume(ctx, req.GroupName, suspend); rerr != nil {
				err = errors.Join(err, rerr)
			}
		}()
	}

	start, err := e.asg.StartInstanceRefresh(ctx, &autoscaling.StartInstanceRefreshInput{
		AutoScalingGroupName: aws.String(req.GroupName),
		DesiredConfiguration: desired,
		Preferences:          prefs,
		Strategy:             strategy,
	})
	if err != nil {
		var inProgress *astypes.InstanceRefreshInProgressFault
		if errors.As(err, &inProgress) {
			if aerr := e.refuseActiveRefresh(ctx, req.GroupName); aerr != nil {
				return rollResult{}, aerr
			}
		}
		return rollResult{}, fmt.Errorf("starting an instance refresh on Auto Scaling group %q: %w", req.GroupName, err)
	}
	id := aws.ToString(start.InstanceRefreshId)
	tflog.Info(ctx, "started instance refresh", map[string]any{"group": req.GroupName, "instance_refresh_id": id, "auto_rollback": req.ownsConfiguration()})

	return e.wait(ctx, req, id)
}

// resume runs on a context detached from cancellation: processes suspended
// before a Ctrl-C must still be resumed.
func (e *asgRefreshEngine) resume(ctx context.Context, group string, processes []string) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.cleanupWait)
	defer cancel()
	if _, err := e.asg.ResumeProcesses(rctx, &autoscaling.ResumeProcessesInput{
		AutoScalingGroupName: aws.String(group),
		ScalingProcesses:     processes,
	}); err != nil {
		return fmt.Errorf("resuming processes %v on Auto Scaling group %q failed, resume them manually: %w", processes, group, err)
	}
	tflog.Info(ctx, "resumed Auto Scaling processes", map[string]any{"group": group, "processes": processes})
	return nil
}

// applyWithoutInstances handles a group with no instances: there is nothing
// to roll, but in mode B the group must still receive the new configuration,
// which the refresh would otherwise have saved on success.
func (e *asgRefreshEngine) applyWithoutInstances(ctx context.Context, req rollRequest, desired *astypes.DesiredConfiguration) (rollResult, error) {
	reason := "the group has no instances, so no instance refresh was started"
	if desired != nil {
		if _, err := e.asg.UpdateAutoScalingGroup(ctx, &autoscaling.UpdateAutoScalingGroupInput{
			AutoScalingGroupName: aws.String(req.GroupName),
			LaunchTemplate:       desired.LaunchTemplate,
			MixedInstancesPolicy: desired.MixedInstancesPolicy,
		}); err != nil {
			return rollResult{}, fmt.Errorf("saving the desired configuration on empty Auto Scaling group %q: %w", req.GroupName, err)
		}
		reason += "; the desired configuration was saved on the group directly"
	}
	tflog.Info(ctx, "skipped instance refresh", map[string]any{"group": req.GroupName, "reason": reason})
	return rollResult{Status: asgRefreshStatusSkipped, StatusReason: reason}, nil
}

func (e *asgRefreshEngine) describeGroup(ctx context.Context, name string) (*astypes.AutoScalingGroup, error) {
	out, err := e.asg.DescribeAutoScalingGroups(ctx, &autoscaling.DescribeAutoScalingGroupsInput{
		AutoScalingGroupNames: []string{name},
	})
	if err != nil {
		return nil, fmt.Errorf("describing Auto Scaling group %q: %w", name, err)
	}
	for i := range out.AutoScalingGroups {
		if aws.ToString(out.AutoScalingGroups[i].AutoScalingGroupName) == name {
			return &out.AutoScalingGroups[i], nil
		}
	}
	return nil, fmt.Errorf("no Auto Scaling group named %q was found", name)
}

// refuseActiveRefresh fails when another refresh is running on the group, the
// way a CloudFormation stack update fails. It never cancels the other refresh.
func (e *asgRefreshEngine) refuseActiveRefresh(ctx context.Context, group string) error {
	out, err := e.asg.DescribeInstanceRefreshes(ctx, &autoscaling.DescribeInstanceRefreshesInput{
		AutoScalingGroupName: aws.String(group),
	})
	if err != nil {
		return fmt.Errorf("listing instance refreshes of Auto Scaling group %q: %w", group, err)
	}
	for _, r := range out.InstanceRefreshes {
		if !asgRefreshTerminal(r.Status) {
			return fmt.Errorf("instance refresh %s is already running on Auto Scaling group %q (status %s); wait "+
				"for it to finish (or cancel it yourself) and apply again. cfncompat never cancels a refresh it did not start",
				aws.ToString(r.InstanceRefreshId), group, r.Status)
		}
	}
	return nil
}

// resolveDesiredConfiguration pins every launch template version to a number,
// which AutoRollback requires, and refuses an AMI given as an SSM parameter
// alias, for which Auto Scaling also refuses rollback. Mode A returns nil.
func (e *asgRefreshEngine) resolveDesiredConfiguration(ctx context.Context, req rollRequest) (*astypes.DesiredConfiguration, error) {
	switch {
	case req.LaunchTemplate != nil:
		spec := &astypes.LaunchTemplateSpecification{}
		if req.LaunchTemplate.ID != "" {
			spec.LaunchTemplateId = aws.String(req.LaunchTemplate.ID)
		} else {
			spec.LaunchTemplateName = aws.String(req.LaunchTemplate.Name)
		}
		if req.LaunchTemplate.Version != "" {
			spec.Version = aws.String(req.LaunchTemplate.Version)
		}
		if err := e.pinLaunchTemplateVersion(ctx, spec); err != nil {
			return nil, err
		}
		return &astypes.DesiredConfiguration{LaunchTemplate: spec}, nil
	case req.MixedInstancesPolicy != nil:
		for _, spec := range mixedPolicyLaunchTemplateSpecs(req.MixedInstancesPolicy) {
			if err := e.pinLaunchTemplateVersion(ctx, spec); err != nil {
				return nil, err
			}
		}
		return &astypes.DesiredConfiguration{MixedInstancesPolicy: req.MixedInstancesPolicy}, nil
	}
	return nil, nil
}

// pinLaunchTemplateVersion sets spec.Version to the resolved number in place.
func (e *asgRefreshEngine) pinLaunchTemplateVersion(ctx context.Context, spec *astypes.LaunchTemplateSpecification) error {
	label := launchTemplateLabel(spec)
	if err := checkLaunchTemplateVersion(aws.ToString(spec.Version)); err != nil {
		return fmt.Errorf("launch template %s: %w", label, err)
	}
	version := aws.ToString(spec.Version)
	if version == "" {
		version = "$Latest"
	}
	v, err := e.describeLaunchTemplateVersion(ctx, spec, version)
	if err != nil {
		return err
	}
	if image := ssmAliasImage(v); image != "" {
		return fmt.Errorf("launch template %s version %d takes its AMI from an SSM parameter (%s); Auto Scaling "+
			"refuses AutoRollback for such templates, so the update policy cannot own this rollout. Resolve "+
			"the AMI id into the template instead", label, aws.ToInt64(v.VersionNumber), image)
	}
	spec.Version = aws.String(strconv.FormatInt(aws.ToInt64(v.VersionNumber), 10))
	return nil
}

// checkGroupRollbackable applies Auto Scaling's rollback restrictions to the
// configuration the group has saved, which a rollback returns to, so a bad
// one fails here and not at StartInstanceRefresh after processes were suspended.
func (e *asgRefreshEngine) checkGroupRollbackable(ctx context.Context, group *astypes.AutoScalingGroup) error {
	specs := mixedPolicyLaunchTemplateSpecs(group.MixedInstancesPolicy)
	if group.LaunchTemplate != nil {
		specs = append([]*astypes.LaunchTemplateSpecification{group.LaunchTemplate}, specs...)
	}
	name := aws.ToString(group.AutoScalingGroupName)
	for _, spec := range specs {
		label := launchTemplateLabel(spec)
		version := aws.ToString(spec.Version)
		if version == "" || strings.EqualFold(version, "$Latest") || strings.EqualFold(version, "$Default") {
			shown := version
			if shown == "" {
				shown = "unset (the API's $Default)"
			}
			return fmt.Errorf("the Auto Scaling group %q has launch template %s saved with version %s; Auto Scaling "+
				"refuses AutoRollback when the group uses $Latest or $Default, so the update policy cannot own this "+
				"rollout. Save a version number on the group (for example the template's latest_version_number) "+
				"and apply again", name, label, shown)
		}
		v, err := e.describeLaunchTemplateVersion(ctx, spec, version)
		if err != nil {
			return err
		}
		if image := ssmAliasImage(v); image != "" {
			return fmt.Errorf("the Auto Scaling group %q runs launch template %s version %s, which takes its AMI from an "+
				"SSM parameter (%s); Auto Scaling refuses AutoRollback back to such a template, so the update "+
				"policy cannot own this rollout. Save a version with a resolved AMI id on the group first",
				name, label, version, image)
		}
	}
	return nil
}

func (e *asgRefreshEngine) describeLaunchTemplateVersion(ctx context.Context, spec *astypes.LaunchTemplateSpecification, version string) (ec2types.LaunchTemplateVersion, error) {
	label := launchTemplateLabel(spec)
	in := &ec2.DescribeLaunchTemplateVersionsInput{Versions: []string{version}}
	if spec.LaunchTemplateId != nil {
		in.LaunchTemplateId = spec.LaunchTemplateId
	} else {
		in.LaunchTemplateName = spec.LaunchTemplateName
	}
	out, err := e.ec2.DescribeLaunchTemplateVersions(ctx, in)
	if err != nil {
		return ec2types.LaunchTemplateVersion{}, fmt.Errorf("resolving version %s of launch template %s: %w", version, label, err)
	}
	if len(out.LaunchTemplateVersions) != 1 || out.LaunchTemplateVersions[0].VersionNumber == nil {
		return ec2types.LaunchTemplateVersion{}, fmt.Errorf("resolving version %s of launch template %s: expected one version, got %d",
			version, label, len(out.LaunchTemplateVersions))
	}
	return out.LaunchTemplateVersions[0], nil
}

func launchTemplateLabel(spec *astypes.LaunchTemplateSpecification) string {
	if id := aws.ToString(spec.LaunchTemplateId); id != "" {
		return id
	}
	return aws.ToString(spec.LaunchTemplateName)
}

// ssmAliasImage returns the version's AMI when it is an SSM parameter alias.
func ssmAliasImage(v ec2types.LaunchTemplateVersion) string {
	if v.LaunchTemplateData != nil && strings.HasPrefix(aws.ToString(v.LaunchTemplateData.ImageId), "resolve:ssm:") {
		return aws.ToString(v.LaunchTemplateData.ImageId)
	}
	return ""
}

// wait polls the refresh to a terminal status. Ctrl-C and the timeout both
// end it: mode B then rolls back and waits a bounded grace period for the
// rollback to settle, mode A cancels.
func (e *asgRefreshEngine) wait(ctx context.Context, req rollRequest, id string) (rollResult, error) {
	deadline := time.NewTimer(req.Timeout)
	defer deadline.Stop()

	lastLogged := ""
	var failingSince time.Time
	for {
		r, err := e.describeRefresh(ctx, req.GroupName, id)
		switch {
		case err != nil && ctx.Err() != nil:
			return e.interrupt(ctx, req, id, "the apply was interrupted")
		case err != nil:
			// The refresh keeps running in AWS whatever happens here, so a poll
			// error is retried; only a lasting one stops the roll, through interrupt.
			if failingSince.IsZero() {
				failingSince = time.Now()
			}
			if failed := time.Since(failingSince); failed >= e.pollErrorBudget {
				return e.interrupt(ctx, req, id, fmt.Sprintf("polling the refresh kept failing for %s (last error: %v)",
					failed.Round(time.Second), err))
			}
			tflog.Warn(ctx, "polling the instance refresh failed, retrying", map[string]any{
				"group": req.GroupName, "instance_refresh_id": id, "error": err.Error(),
			})
		default:
			failingSince = time.Time{}
			res := rollResult{RefreshID: id, Status: string(r.Status), StatusReason: aws.ToString(r.StatusReason)}
			if progress := asgRefreshProgress(r); progress != lastLogged {
				tflog.Info(ctx, "instance refresh progress", map[string]any{
					"group": req.GroupName, "instance_refresh_id": id, "status": progress,
				})
				lastLogged = progress
			}
			if asgRefreshTerminal(r.Status) {
				return res, asgRefreshOutcome(req, res)
			}
		}

		timer := time.NewTimer(e.jitter())
		select {
		case <-ctx.Done():
			timer.Stop()
			return e.interrupt(ctx, req, id, "the apply was interrupted")
		case <-deadline.C:
			timer.Stop()
			return e.interrupt(ctx, req, id, fmt.Sprintf("the timeout of %s was reached", req.Timeout))
		case <-timer.C:
		}
	}
}

func (e *asgRefreshEngine) jitter() time.Duration {
	if e.pollMax <= e.pollMin {
		return e.pollMin
	}
	return e.pollMin + rand.N(e.pollMax-e.pollMin)
}

func (e *asgRefreshEngine) describeRefresh(ctx context.Context, group, id string) (*astypes.InstanceRefresh, error) {
	out, err := e.asg.DescribeInstanceRefreshes(ctx, &autoscaling.DescribeInstanceRefreshesInput{
		AutoScalingGroupName: aws.String(group),
		InstanceRefreshIds:   []string{id},
	})
	if err != nil {
		return nil, err
	}
	for i := range out.InstanceRefreshes {
		if aws.ToString(out.InstanceRefreshes[i].InstanceRefreshId) == id {
			return &out.InstanceRefreshes[i], nil
		}
	}
	return nil, fmt.Errorf("instance refresh %s is not listed", id)
}

func asgRefreshProgress(r *astypes.InstanceRefresh) string {
	s := fmt.Sprintf("%s, %d%% complete", r.Status, aws.ToInt32(r.PercentageComplete))
	if r.InstancesToUpdate != nil {
		s += fmt.Sprintf(", %d instances to update", aws.ToInt32(r.InstancesToUpdate))
	}
	return s
}

// asgRefreshOutcome turns a terminal status into the apply's error, if any.
func asgRefreshOutcome(req rollRequest, res rollResult) error {
	switch astypes.InstanceRefreshStatus(res.Status) {
	case astypes.InstanceRefreshStatusSuccessful:
		return nil
	case astypes.InstanceRefreshStatusRollbackSuccessful:
		return fmt.Errorf("instance refresh %s of Auto Scaling group %q failed and was rolled back: the group keeps "+
			"its previous configuration and instances. Reason: %s. Fix the cause and apply again to retry",
			res.RefreshID, req.GroupName, res.StatusReason)
	case astypes.InstanceRefreshStatusRollbackFailed:
		return fmt.Errorf("instance refresh %s of Auto Scaling group %q failed and its rollback failed too "+
			"(CloudFormation's UPDATE_ROLLBACK_FAILED): repair the group manually, then apply again. Reason: %s",
			res.RefreshID, req.GroupName, res.StatusReason)
	}
	detail := ""
	if !req.ownsConfiguration() {
		detail = " Without a desired configuration there is no automatic rollback: the group may run a mix of old and new instances."
	}
	return fmt.Errorf("instance refresh %s of Auto Scaling group %q ended in status %s. Reason: %s.%s Apply again to retry",
		res.RefreshID, req.GroupName, res.Status, res.StatusReason, detail)
}

// interrupt handles Ctrl-C and the timeout on a context detached from the
// cancelled one, then reports why the roll stopped.
func (e *asgRefreshEngine) interrupt(ctx context.Context, req rollRequest, id, why string) (rollResult, error) {
	detached := context.WithoutCancel(ctx)
	res := rollResult{RefreshID: id}

	if !req.ownsConfiguration() {
		cctx, cancel := context.WithTimeout(detached, e.cleanupWait)
		defer cancel()
		_, err := e.asg.CancelInstanceRefresh(cctx, &autoscaling.CancelInstanceRefreshInput{AutoScalingGroupName: aws.String(req.GroupName)})
		if err != nil {
			// Nothing is cancellable once the refresh has finished; report how it ended.
			if settled, ok := e.settledRefresh(cctx, req.GroupName, id); ok {
				return settled, asgRefreshOutcome(req, settled)
			}
			return res, fmt.Errorf("%s during instance refresh %s of Auto Scaling group %q, and cancelling it failed "+
				"(it may still be running): %w", why, id, req.GroupName, err)
		}
		res.Status = string(astypes.InstanceRefreshStatusCancelling)
		return res, fmt.Errorf("%s during instance refresh %s of Auto Scaling group %q, so it was cancelled. "+
			"Instances already replaced keep the new configuration (no rollback without a desired configuration)",
			why, id, req.GroupName)
	}

	gctx, cancel := context.WithTimeout(detached, e.rollbackGrace)
	defer cancel()
	tflog.Warn(ctx, "rolling back instance refresh", map[string]any{"group": req.GroupName, "instance_refresh_id": id, "reason": why})
	if _, err := e.asg.RollbackInstanceRefresh(gctx, &autoscaling.RollbackInstanceRefreshInput{AutoScalingGroupName: aws.String(req.GroupName)}); err != nil {
		// The refresh may have reached a terminal status meanwhile; report that.
		if settled, ok := e.settledRefresh(gctx, req.GroupName, id); ok {
			return settled, asgRefreshOutcome(req, settled)
		}
		return res, fmt.Errorf("%s during instance refresh %s of Auto Scaling group %q, and starting its rollback "+
			"failed (it may still be running): %w", why, id, req.GroupName, err)
	}

	for {
		r, err := e.describeRefresh(gctx, req.GroupName, id)
		if err == nil {
			res.Status, res.StatusReason = string(r.Status), aws.ToString(r.StatusReason)
			switch {
			case r.Status == astypes.InstanceRefreshStatusRollbackSuccessful:
				return res, fmt.Errorf("%s during instance refresh %s of Auto Scaling group %q, so it was rolled "+
					"back; it ended in status %s%s. Apply again to retry", why, id, req.GroupName, r.Status, asgReasonSuffix(res.StatusReason))
			case r.Status == astypes.InstanceRefreshStatusSuccessful:
				return res, nil
			case asgRefreshTerminal(r.Status):
				// RollbackFailed and the like need asgRefreshOutcome's wording (manual repair).
				return res, fmt.Errorf("%s during instance refresh %s of Auto Scaling group %q and a rollback was "+
					"requested, but: %w", why, id, req.GroupName, asgRefreshOutcome(req, res))
			}
		}
		timer := time.NewTimer(e.jitter())
		select {
		case <-gctx.Done():
			timer.Stop()
			return res, fmt.Errorf("%s during instance refresh %s of Auto Scaling group %q; its rollback was started "+
				"but had not finished after %s (last status %s) and continues in AWS. Check the group before applying again",
				why, id, req.GroupName, e.rollbackGrace, res.Status)
		case <-timer.C:
		}
	}
}

// settledRefresh returns the refresh when it has already reached a terminal
// status, for asgRefreshOutcome to report (Successful is no error).
func (e *asgRefreshEngine) settledRefresh(ctx context.Context, group, id string) (rollResult, bool) {
	r, err := e.describeRefresh(ctx, group, id)
	if err != nil || !asgRefreshTerminal(r.Status) {
		return rollResult{}, false
	}
	return rollResult{RefreshID: id, Status: string(r.Status), StatusReason: aws.ToString(r.StatusReason)}, true
}

func asgReasonSuffix(reason string) string {
	if reason == "" {
		return ""
	}
	return " (" + reason + ")"
}
