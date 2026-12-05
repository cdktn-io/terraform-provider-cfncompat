// Copyright (c) 2026 cdktn-io
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	astypes "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
)

// The pure parts of cfncompat_autoscaling_update_policy: the RollingUpdate
// translation, the InstanceRefresh defaults and the input parsers. Nothing here
// talks to AWS, so all of it is table-tested.

// asgSuspendableProcesses is every process type SuspendProcesses accepts.
var asgSuspendableProcesses = []string{
	"Launch", "Terminate", "AddToLoadBalancer", "AlarmNotification", "AZRebalance",
	"HealthCheck", "InstanceRefresh", "ReplaceUnhealthy", "ScheduledActions",
}

// asgNeverSuspendDuringRefresh are the processes an instance refresh itself
// needs: suspending any of them stalls the refresh. CDK's default
// SuspendProcesses list includes InstanceRefresh, so stripping it matters.
var asgNeverSuspendDuringRefresh = map[string]bool{
	"Launch": true, "Terminate": true, "InstanceRefresh": true,
}

const (
	asgStrategyRolling           = "Rolling"
	asgStrategyReplaceRootVolume = "ReplaceRootVolume"

	// asgMaxPauseTime is CloudFormation's upper bound on RollingUpdate PauseTime.
	asgMaxPauseTime = time.Hour
)

// rollingUpdateSpec is a validated, apply-time AutoScalingRollingUpdate.
type rollingUpdateSpec struct {
	MaxBatchSize          int64
	MinInstancesInService int64
	PauseTime             time.Duration
	SuspendProcesses      []string
	// ReplaceMatching turns skip matching off, for a roll that skip matching
	// cannot see (see skipMatchingSeesTriggers).
	ReplaceMatching bool
}

// asgSkipMatchingTriggers are the trigger keys skip matching can judge: it
// compares only the launch template and instance types, so a subnet or
// placement group change would replace nothing.
var asgSkipMatchingTriggers = map[string]bool{"launch_template": true}

// skipMatchingSeesTriggers reports whether skip matching would still replace
// every instance a change of these trigger keys makes stale. Unknown keys count
// as unseen, so the roll errs towards replacing, as CloudFormation does.
func skipMatchingSeesTriggers(changed []string) bool {
	for _, k := range changed {
		if !asgSkipMatchingTriggers[k] {
			return false
		}
	}
	return true
}

// translateRollingUpdate maps a RollingUpdate onto refresh preferences against
// the live desired capacity (RFCs/update-policy/field-mapping.md has the
// maths); skip is true when the group has no instances.
func translateRollingUpdate(desired int32, spec rollingUpdateSpec, groupPolicy *astypes.InstanceMaintenancePolicy) (prefs *astypes.RefreshPreferences, skip bool) {
	if desired <= 0 {
		return nil, true
	}
	d := int64(desired)
	b := spec.MaxBatchSize
	if b < 1 {
		b = 1
	}
	m := spec.MinInstancesInService
	if m < 0 {
		m = 0
	}

	floor := max(m, d-b)
	// Clamping to D keeps the arithmetic in range; a floor at or above D is
	// 100% either way.
	minHealthy := 100 * min(floor, d) / d

	prefs = &astypes.RefreshPreferences{
		MinHealthyPercentage:      aws.Int32(int32(minHealthy)),
		InstanceWarmup:            aws.Int32(int32(spec.PauseTime / time.Second)),
		SkipMatching:              aws.Bool(!spec.ReplaceMatching),
		ScaleInProtectedInstances: astypes.ScaleInProtectedInstancesRefresh,
		StandbyInstances:          astypes.StandbyInstancesIgnore,
	}

	// Above the batch floor CloudFormation launches before terminating, so
	// MaxHealthyPercentage is set; otherwise it is omitted (terminate and launch together).
	if m > d-b {
		batchPct := 100 + (100*min(b, d)+d-1)/d
		maxHealthy := min(int64(200), minHealthy+100, batchPct)
		prefs.MaxHealthyPercentage = aws.Int32(int32(maxHealthy))
	} else if groupPolicy != nil && groupPolicy.MaxHealthyPercentage != nil && *groupPolicy.MaxHealthyPercentage >= 0 {
		// An omitted Max would take the maintenance policy's and launch first;
		// 100 keeps terminate-then-launch, and Min is below 100 here.
		prefs.MaxHealthyPercentage = aws.Int32(100)
	}

	return prefs, false
}

// processesToSuspend drops the processes a refresh needs and those already
// suspended, so resuming exactly this set afterwards never resumes something
// the operator had suspended.
func processesToSuspend(requested, alreadySuspended []string) []string {
	skip := make(map[string]bool, len(alreadySuspended))
	for _, p := range alreadySuspended {
		skip[p] = true
	}
	var out []string
	for _, p := range requested {
		if asgNeverSuspendDuringRefresh[p] || skip[p] {
			continue
		}
		skip[p] = true
		out = append(out, p)
	}
	return out
}

// processesLeftSuspended lists the requested processes that are already
// suspended: the roll neither suspends nor resumes them, so they stay
// suspended, which may be a leftover from an apply that was killed.
func processesLeftSuspended(requested, alreadySuspended []string) []string {
	suspended := make(map[string]bool, len(alreadySuspended))
	for _, p := range alreadySuspended {
		suspended[p] = true
	}
	var out []string
	for _, p := range requested {
		if suspended[p] && !asgNeverSuspendDuringRefresh[p] {
			suspended[p] = false
			out = append(out, p)
		}
	}
	return out
}

// instanceRefreshSpec is a validated, apply-time AutoScalingInstanceRefresh.
// Nil pointers and empty strings mean "not set in the configuration".
type instanceRefreshSpec struct {
	Strategy                  string
	MinHealthyPercentage      *int32
	MaxHealthyPercentage      *int32
	InstanceWarmup            *int32
	SkipMatching              *bool
	CheckpointPercentages     []int32
	CheckpointDelay           *int32
	BakeTime                  *int32
	Alarms                    []string
	ScaleInProtectedInstances string
	StandbyInstances          string
}

// instanceRefreshPreferences sends CloudFormation's defaults explicitly because
// they differ from the API's: SkipMatching true, BakeTime 0, and Min/Max from
// the group's maintenance policy, else 100/110 (Rolling) or 90/100.
func instanceRefreshPreferences(spec instanceRefreshSpec, groupPolicy *astypes.InstanceMaintenancePolicy) *astypes.RefreshPreferences {
	prefs := &astypes.RefreshPreferences{
		MinHealthyPercentage:      spec.MinHealthyPercentage,
		MaxHealthyPercentage:      spec.MaxHealthyPercentage,
		InstanceWarmup:            spec.InstanceWarmup,
		SkipMatching:              spec.SkipMatching,
		CheckpointPercentages:     spec.CheckpointPercentages,
		CheckpointDelay:           spec.CheckpointDelay,
		BakeTime:                  spec.BakeTime,
		ScaleInProtectedInstances: astypes.ScaleInProtectedInstances(spec.ScaleInProtectedInstances),
		StandbyInstances:          astypes.StandbyInstances(spec.StandbyInstances),
	}
	if prefs.SkipMatching == nil {
		prefs.SkipMatching = aws.Bool(true)
	}
	if prefs.BakeTime == nil {
		prefs.BakeTime = aws.Int32(0)
	}
	if len(spec.Alarms) > 0 {
		prefs.AlarmSpecification = &astypes.AlarmSpecification{Alarms: spec.Alarms}
	}

	if spec.MinHealthyPercentage == nil && spec.MaxHealthyPercentage == nil {
		// -1 is how the API reports a cleared maintenance policy value.
		if groupPolicy != nil && groupPolicy.MinHealthyPercentage != nil && *groupPolicy.MinHealthyPercentage >= 0 {
			prefs.MinHealthyPercentage = aws.Int32(*groupPolicy.MinHealthyPercentage)
			if groupPolicy.MaxHealthyPercentage != nil && *groupPolicy.MaxHealthyPercentage >= 0 {
				prefs.MaxHealthyPercentage = aws.Int32(*groupPolicy.MaxHealthyPercentage)
			}
		} else if spec.Strategy == asgStrategyReplaceRootVolume {
			prefs.MinHealthyPercentage, prefs.MaxHealthyPercentage = aws.Int32(90), aws.Int32(100)
		} else {
			prefs.MinHealthyPercentage, prefs.MaxHealthyPercentage = aws.Int32(100), aws.Int32(110)
		}
	}
	return prefs
}

// validateRefreshPreferences applies the checks CDK's
// validateInstanceRefreshPreferences makes, so a bad combination fails at
// plan time instead of at StartInstanceRefresh.
func validateRefreshPreferences(spec instanceRefreshSpec) []string {
	var problems []string
	if spec.MinHealthyPercentage != nil && (*spec.MinHealthyPercentage < 0 || *spec.MinHealthyPercentage > 100) {
		problems = append(problems, fmt.Sprintf("min_healthy_percentage must be between 0 and 100, got %d", *spec.MinHealthyPercentage))
	}
	if spec.MaxHealthyPercentage != nil {
		if *spec.MaxHealthyPercentage < 100 || *spec.MaxHealthyPercentage > 200 {
			problems = append(problems, fmt.Sprintf("max_healthy_percentage must be between 100 and 200, got %d", *spec.MaxHealthyPercentage))
		}
		if spec.MinHealthyPercentage == nil {
			problems = append(problems, "max_healthy_percentage requires min_healthy_percentage")
		} else if *spec.MaxHealthyPercentage-*spec.MinHealthyPercentage > 100 {
			problems = append(problems, fmt.Sprintf("max_healthy_percentage (%d) minus min_healthy_percentage (%d) must be at most 100",
				*spec.MaxHealthyPercentage, *spec.MinHealthyPercentage))
		}
	}
	prev := int32(0)
	for i, c := range spec.CheckpointPercentages {
		if c < 1 || c > 100 {
			problems = append(problems, fmt.Sprintf("checkpoint_percentages[%d] must be between 1 and 100, got %d", i, c))
		}
		if i > 0 && c <= prev {
			problems = append(problems, fmt.Sprintf("checkpoint_percentages must be strictly ascending and unique, got %d after %d", c, prev))
		}
		prev = c
	}
	if spec.CheckpointDelay != nil && len(spec.CheckpointPercentages) == 0 {
		problems = append(problems, "checkpoint_delay requires checkpoint_percentages")
	}
	if len(spec.Alarms) > 10 {
		problems = append(problems, fmt.Sprintf("alarm_specification.alarms accepts at most 10 alarms, got %d", len(spec.Alarms)))
	}
	return problems
}

// iso8601DurationPattern accepts the PT#H#M#S form CloudFormation uses for
// PauseTime; days and fractional seconds are not part of that form.
var iso8601DurationPattern = regexp.MustCompile(`^PT(?:(\d+)H)?(?:(\d+)M)?(?:(\d+)S)?$`)

// parseCFNPauseTime parses a CloudFormation PauseTime and enforces its PT1H
// upper bound.
func parseCFNPauseTime(s string) (time.Duration, error) {
	m := iso8601DurationPattern.FindStringSubmatch(s)
	if m == nil || s == "PT" {
		return 0, fmt.Errorf("%q is not an ISO 8601 duration of the form PT#H#M#S (for example PT5M)", s)
	}
	var total time.Duration
	units := []time.Duration{time.Hour, time.Minute, time.Second}
	for i, unit := range units {
		if m[i+1] == "" {
			continue
		}
		n, err := strconv.ParseInt(m[i+1], 10, 64)
		if err != nil || n > int64(asgMaxPauseTime/unit) {
			return 0, fmt.Errorf("%q exceeds CloudFormation's maximum pause time of PT1H", s)
		}
		total += time.Duration(n) * unit
	}
	if total > asgMaxPauseTime {
		return 0, fmt.Errorf("%q exceeds CloudFormation's maximum pause time of PT1H", s)
	}
	return total, nil
}

// checkLaunchTemplateVersion accepts only a version number or unset (latest
// number, resolved at apply): Auto Scaling refuses AutoRollback for $Latest
// and $Default.
func checkLaunchTemplateVersion(version string) error {
	switch {
	case version == "":
		return nil
	case strings.EqualFold(version, "$Latest"), strings.EqualFold(version, "$Default"):
		return fmt.Errorf("version %q cannot be used: the update policy always requests AutoRollback, which "+
			"Auto Scaling refuses for $Latest and $Default. Leave version unset to use the latest version "+
			"number, resolved at apply time, or set a version number", version)
	}
	if n, err := strconv.ParseInt(version, 10, 64); err != nil || n < 1 {
		return fmt.Errorf("version must be a launch template version number, got %q", version)
	}
	return nil
}

// decodeMixedInstancesPolicyJSON relies on CloudFormation's property names
// matching the API member names, so a strict decode (unknown fields rejected)
// is the whole translation. Numbers must be JSON numbers.
func decodeMixedInstancesPolicyJSON(s string) (*astypes.MixedInstancesPolicy, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.DisallowUnknownFields()
	var p astypes.MixedInstancesPolicy
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("not a CloudFormation MixedInstancesPolicy object: %w", err)
	}
	if dec.More() {
		return nil, errors.New("trailing data after the MixedInstancesPolicy object")
	}
	if p.LaunchTemplate == nil || p.LaunchTemplate.LaunchTemplateSpecification == nil {
		return nil, errors.New("LaunchTemplate.LaunchTemplateSpecification is required")
	}
	for _, spec := range mixedPolicyLaunchTemplateSpecs(&p) {
		if err := checkLaunchTemplateVersion(aws.ToString(spec.Version)); err != nil {
			return nil, err
		}
	}
	return &p, nil
}

// mixedPolicyLaunchTemplateSpecs returns every launch template specification
// in a mixed instances policy: the group's, then any per-override ones.
func mixedPolicyLaunchTemplateSpecs(p *astypes.MixedInstancesPolicy) []*astypes.LaunchTemplateSpecification {
	if p == nil || p.LaunchTemplate == nil {
		return nil
	}
	var specs []*astypes.LaunchTemplateSpecification
	if p.LaunchTemplate.LaunchTemplateSpecification != nil {
		specs = append(specs, p.LaunchTemplate.LaunchTemplateSpecification)
	}
	for i := range p.LaunchTemplate.Overrides {
		if s := p.LaunchTemplate.Overrides[i].LaunchTemplateSpecification; s != nil {
			specs = append(specs, s)
		}
	}
	return specs
}
