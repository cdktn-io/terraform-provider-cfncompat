// Copyright (c) 2026 cdktn-io
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	astypes "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
)

func TestTranslateRollingUpdate(t *testing.T) {
	t.Parallel()

	omit := int32(-1)
	cases := []struct {
		name         string
		desired      int32
		batch, minIn int64
		pause        time.Duration
		wantMin      int32
		wantMax      int32 // -1 means omitted
		wantWarmup   int32
	}{
		// M <= D-B: terminate and launch together, Max omitted.
		{name: "defaults B=1 M=0 D=4", desired: 4, batch: 1, minIn: 0, wantMin: 75, wantMax: omit},
		{name: "B=2 M=1 D=4", desired: 4, batch: 2, minIn: 1, pause: 5 * time.Minute, wantMin: 50, wantMax: omit, wantWarmup: 300},
		{name: "M equals D-B", desired: 10, batch: 3, minIn: 7, wantMin: 70, wantMax: omit},
		{name: "floor rounds down", desired: 3, batch: 1, minIn: 0, wantMin: 66, wantMax: omit},
		// M > D-B: launch first, Max = min(200, Min+100, 100+ceil(100B/D)).
		{name: "M above batch floor", desired: 4, batch: 2, minIn: 3, wantMin: 75, wantMax: 150},
		{name: "ceil on batch share", desired: 3, batch: 1, minIn: 3, wantMin: 100, wantMax: 134},
		{name: "M equals D", desired: 2, batch: 1, minIn: 2, wantMin: 100, wantMax: 150},
		{name: "M above D clamps to 100", desired: 2, batch: 1, minIn: 5, wantMin: 100, wantMax: 150},
		{name: "B covers whole group, M=0", desired: 2, batch: 5, minIn: 0, wantMin: 0, wantMax: 100},
		{name: "B covers whole group, M=1", desired: 2, batch: 5, minIn: 1, wantMin: 50, wantMax: 150},
		{name: "Max capped at 200", desired: 1, batch: 1, minIn: 1, wantMin: 100, wantMax: 200},
		{name: "Max capped at Min+100", desired: 4, batch: 3, minIn: 2, wantMin: 50, wantMax: 150},
		{name: "B equals D, M=0", desired: 4, batch: 4, minIn: 0, wantMin: 0, wantMax: omit},
		{name: "B<1 treated as 1", desired: 4, batch: 0, minIn: 0, wantMin: 75, wantMax: omit},
		{name: "pause at bound", desired: 1, batch: 1, minIn: 0, pause: time.Hour, wantMin: 0, wantMax: omit, wantWarmup: 3600},
		{name: "large group", desired: 1000, batch: 7, minIn: 999, wantMin: 99, wantMax: 101},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			prefs, skip := translateRollingUpdate(tc.desired, rollingUpdateSpec{
				MaxBatchSize: tc.batch, MinInstancesInService: tc.minIn, PauseTime: tc.pause,
			}, nil)
			if skip {
				t.Fatal("skip = true, want false")
			}
			if got := aws.ToInt32(prefs.MinHealthyPercentage); got != tc.wantMin {
				t.Errorf("MinHealthyPercentage = %d, want %d", got, tc.wantMin)
			}
			switch {
			case tc.wantMax == omit && prefs.MaxHealthyPercentage != nil:
				t.Errorf("MaxHealthyPercentage = %d, want omitted", *prefs.MaxHealthyPercentage)
			case tc.wantMax != omit && aws.ToInt32(prefs.MaxHealthyPercentage) != tc.wantMax:
				t.Errorf("MaxHealthyPercentage = %v, want %d", prefs.MaxHealthyPercentage, tc.wantMax)
			}
			if prefs.MaxHealthyPercentage != nil {
				minV, maxV := aws.ToInt32(prefs.MinHealthyPercentage), *prefs.MaxHealthyPercentage
				if maxV < 100 || maxV > 200 || maxV-minV > 100 {
					t.Errorf("Min %d / Max %d breaks the API's constraints", minV, maxV)
				}
			}
			if got := aws.ToInt32(prefs.InstanceWarmup); got != tc.wantWarmup {
				t.Errorf("InstanceWarmup = %d, want %d", got, tc.wantWarmup)
			}
			if !aws.ToBool(prefs.SkipMatching) ||
				prefs.ScaleInProtectedInstances != astypes.ScaleInProtectedInstancesRefresh ||
				prefs.StandbyInstances != astypes.StandbyInstancesIgnore {
				t.Errorf("fixed preferences = SkipMatching %v, ScaleIn %q, Standby %q; want true, Refresh, Ignore",
					prefs.SkipMatching, prefs.ScaleInProtectedInstances, prefs.StandbyInstances)
			}
			if prefs.AutoRollback != nil {
				t.Error("translation must leave AutoRollback to the caller")
			}
		})
	}
}

func TestTranslateRollingUpdateEmptyGroup(t *testing.T) {
	t.Parallel()
	prefs, skip := translateRollingUpdate(0, rollingUpdateSpec{MaxBatchSize: 1}, nil)
	if !skip || prefs != nil {
		t.Errorf("D=0: got prefs %v skip %v, want nil, true", prefs, skip)
	}
}

func TestTranslateRollingUpdateReplaceMatching(t *testing.T) {
	t.Parallel()
	prefs, _ := translateRollingUpdate(4, rollingUpdateSpec{MaxBatchSize: 1, ReplaceMatching: true}, nil)
	if prefs.SkipMatching == nil || *prefs.SkipMatching {
		t.Errorf("SkipMatching = %v, want an explicit false so instances matching the template are replaced too", prefs.SkipMatching)
	}
}

func TestTranslateRollingUpdateMaintenancePolicy(t *testing.T) {
	t.Parallel()
	policy := &astypes.InstanceMaintenancePolicy{MinHealthyPercentage: aws.Int32(90), MaxHealthyPercentage: aws.Int32(150)}
	cases := []struct {
		name         string
		desired      int32
		batch, minIn int64
		policy       *astypes.InstanceMaintenancePolicy
		wantMax      int32 // -1 means omitted
	}{
		{name: "policy Max would apply to an omitted Max: send 100", desired: 4, batch: 1, policy: policy, wantMax: 100},
		{name: "B >= D, M=0: Min 0, Max 100", desired: 2, batch: 4, policy: policy, wantMax: 100},
		{name: "computed Max is kept", desired: 4, batch: 2, minIn: 3, policy: policy, wantMax: 150},
		{name: "cleared policy Max (-1) keeps the omission", desired: 4, batch: 1,
			policy: &astypes.InstanceMaintenancePolicy{MinHealthyPercentage: aws.Int32(-1), MaxHealthyPercentage: aws.Int32(-1)}, wantMax: -1},
		{name: "policy without Max keeps the omission", desired: 4, batch: 1, policy: &astypes.InstanceMaintenancePolicy{}, wantMax: -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			prefs, _ := translateRollingUpdate(tc.desired, rollingUpdateSpec{MaxBatchSize: tc.batch, MinInstancesInService: tc.minIn}, tc.policy)
			switch {
			case tc.wantMax == -1 && prefs.MaxHealthyPercentage != nil:
				t.Errorf("MaxHealthyPercentage = %d, want omitted", *prefs.MaxHealthyPercentage)
			case tc.wantMax != -1 && aws.ToInt32(prefs.MaxHealthyPercentage) != tc.wantMax:
				t.Errorf("MaxHealthyPercentage = %v, want %d", prefs.MaxHealthyPercentage, tc.wantMax)
			}
			if prefs.MaxHealthyPercentage != nil && *prefs.MaxHealthyPercentage-aws.ToInt32(prefs.MinHealthyPercentage) > 100 {
				t.Errorf("Min %d / Max %d breaks the API's constraints", aws.ToInt32(prefs.MinHealthyPercentage), *prefs.MaxHealthyPercentage)
			}
		})
	}
}

func TestProcessesLeftSuspended(t *testing.T) {
	t.Parallel()
	got := processesLeftSuspended([]string{"HealthCheck", "InstanceRefresh", "AZRebalance", "HealthCheck"},
		[]string{"HealthCheck", "InstanceRefresh", "Launch"})
	if !reflect.DeepEqual(got, []string{"HealthCheck"}) {
		t.Errorf("got %v, want [HealthCheck] (InstanceRefresh is stripped anyway, duplicates once)", got)
	}
	if got := processesLeftSuspended([]string{"HealthCheck"}, nil); got != nil {
		t.Errorf("got %v, want none", got)
	}
}

func TestSkipMatchingSeesTriggers(t *testing.T) {
	t.Parallel()
	cases := []struct {
		changed []string
		want    bool
	}{
		{changed: []string{"launch_template"}, want: true},
		{changed: nil, want: true},
		{changed: []string{"vpc_zone_identifier"}, want: false},
		{changed: []string{"placement_group"}, want: false},
		{changed: []string{"launch_template", "vpc_zone_identifier"}, want: false},
		// Skip matching is not relied on for launch configurations.
		{changed: []string{"launch_configuration_name"}, want: false},
		{changed: []string{"something_the_bridge_adds_later"}, want: false},
	}
	for _, tc := range cases {
		if got := skipMatchingSeesTriggers(tc.changed); got != tc.want {
			t.Errorf("skipMatchingSeesTriggers(%v) = %v, want %v", tc.changed, got, tc.want)
		}
	}
}

func TestProcessesToSuspend(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name               string
		requested, already []string
		want               []string
	}{
		{name: "none", want: nil},
		{name: "CDK default list strips Launch, Terminate, InstanceRefresh",
			requested: []string{"HealthCheck", "ReplaceUnhealthy", "AZRebalance", "AlarmNotification", "ScheduledActions", "InstanceRefresh"},
			want:      []string{"HealthCheck", "ReplaceUnhealthy", "AZRebalance", "AlarmNotification", "ScheduledActions"}},
		{name: "launch and terminate never suspended", requested: []string{"Launch", "Terminate"}, want: nil},
		{name: "already suspended left alone", requested: []string{"HealthCheck", "AZRebalance"}, already: []string{"AZRebalance"},
			want: []string{"HealthCheck"}},
		{name: "duplicates dropped", requested: []string{"HealthCheck", "HealthCheck"}, want: []string{"HealthCheck"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := processesToSuspend(tc.requested, tc.already); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestInstanceRefreshPreferencesDefaults(t *testing.T) {
	t.Parallel()
	i32 := aws.Int32
	cases := []struct {
		name             string
		spec             instanceRefreshSpec
		policy           *astypes.InstanceMaintenancePolicy
		wantMin, wantMax *int32
		wantSkip         bool
		wantBake         int32
	}{
		{name: "Rolling, nothing set: CloudFormation 100/110, not the API's 90/omitted",
			spec: instanceRefreshSpec{}, wantMin: i32(100), wantMax: i32(110), wantSkip: true},
		{name: "ReplaceRootVolume, nothing set: 90/100",
			spec: instanceRefreshSpec{Strategy: asgStrategyReplaceRootVolume}, wantMin: i32(90), wantMax: i32(100), wantSkip: true},
		{name: "group maintenance policy wins over the strategy default",
			policy:  &astypes.InstanceMaintenancePolicy{MinHealthyPercentage: i32(80), MaxHealthyPercentage: i32(120)},
			wantMin: i32(80), wantMax: i32(120), wantSkip: true},
		{name: "cleared maintenance policy (-1) falls back",
			policy:  &astypes.InstanceMaintenancePolicy{MinHealthyPercentage: i32(-1), MaxHealthyPercentage: i32(-1)},
			wantMin: i32(100), wantMax: i32(110), wantSkip: true},
		{name: "explicit Min only is passed through without a Max",
			spec: instanceRefreshSpec{MinHealthyPercentage: i32(50)}, wantMin: i32(50), wantSkip: true},
		{name: "explicit values beat the group policy",
			spec:    instanceRefreshSpec{MinHealthyPercentage: i32(60), MaxHealthyPercentage: i32(150)},
			policy:  &astypes.InstanceMaintenancePolicy{MinHealthyPercentage: i32(80), MaxHealthyPercentage: i32(120)},
			wantMin: i32(60), wantMax: i32(150), wantSkip: true},
		{name: "explicit skip_matching false and bake time kept",
			spec:    instanceRefreshSpec{SkipMatching: aws.Bool(false), BakeTime: i32(120)},
			wantMin: i32(100), wantMax: i32(110), wantSkip: false, wantBake: 120},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := instanceRefreshPreferences(tc.spec, tc.policy)
			if !reflect.DeepEqual(p.MinHealthyPercentage, tc.wantMin) || !reflect.DeepEqual(p.MaxHealthyPercentage, tc.wantMax) {
				t.Errorf("Min/Max = %v/%v, want %v/%v", p.MinHealthyPercentage, p.MaxHealthyPercentage, tc.wantMin, tc.wantMax)
			}
			if aws.ToBool(p.SkipMatching) != tc.wantSkip || p.SkipMatching == nil {
				t.Errorf("SkipMatching = %v, want %v sent explicitly", p.SkipMatching, tc.wantSkip)
			}
			if p.BakeTime == nil || *p.BakeTime != tc.wantBake {
				t.Errorf("BakeTime = %v, want %d sent explicitly", p.BakeTime, tc.wantBake)
			}
		})
	}
}

func TestInstanceRefreshPreferencesPassThrough(t *testing.T) {
	t.Parallel()
	spec := instanceRefreshSpec{
		MinHealthyPercentage: aws.Int32(90), MaxHealthyPercentage: aws.Int32(100), InstanceWarmup: aws.Int32(300),
		CheckpointPercentages: []int32{50, 100}, CheckpointDelay: aws.Int32(600), Alarms: []string{"a1", "a2"},
		ScaleInProtectedInstances: "Wait", StandbyInstances: "Terminate",
	}
	p := instanceRefreshPreferences(spec, nil)
	if aws.ToInt32(p.InstanceWarmup) != 300 || !reflect.DeepEqual(p.CheckpointPercentages, []int32{50, 100}) ||
		aws.ToInt32(p.CheckpointDelay) != 600 || p.AlarmSpecification == nil ||
		!reflect.DeepEqual(p.AlarmSpecification.Alarms, []string{"a1", "a2"}) ||
		p.ScaleInProtectedInstances != "Wait" || p.StandbyInstances != "Terminate" {
		t.Errorf("preferences not passed through 1:1: %+v", p)
	}
	if p2 := instanceRefreshPreferences(instanceRefreshSpec{}, nil); p2.AlarmSpecification != nil {
		t.Error("no alarms must send no AlarmSpecification")
	}
}

func TestValidateRefreshPreferences(t *testing.T) {
	t.Parallel()
	i32 := aws.Int32
	cases := []struct {
		name string
		spec instanceRefreshSpec
		want string // substring; empty means valid
	}{
		{name: "valid", spec: instanceRefreshSpec{MinHealthyPercentage: i32(90), MaxHealthyPercentage: i32(110), CheckpointPercentages: []int32{20, 100}, CheckpointDelay: i32(1)}},
		{name: "min above 100", spec: instanceRefreshSpec{MinHealthyPercentage: i32(101)}, want: "min_healthy_percentage must be between 0 and 100"},
		{name: "max below 100", spec: instanceRefreshSpec{MinHealthyPercentage: i32(50), MaxHealthyPercentage: i32(99)}, want: "between 100 and 200"},
		{name: "max requires min", spec: instanceRefreshSpec{MaxHealthyPercentage: i32(150)}, want: "requires min_healthy_percentage"},
		{name: "spread above 100", spec: instanceRefreshSpec{MinHealthyPercentage: i32(0), MaxHealthyPercentage: i32(150)}, want: "at most 100"},
		{name: "checkpoint out of range", spec: instanceRefreshSpec{CheckpointPercentages: []int32{0}}, want: "between 1 and 100"},
		{name: "checkpoints not ascending", spec: instanceRefreshSpec{CheckpointPercentages: []int32{50, 50}}, want: "strictly ascending"},
		{name: "delay without checkpoints", spec: instanceRefreshSpec{CheckpointDelay: i32(10)}, want: "requires checkpoint_percentages"},
		{name: "eleven alarms", spec: instanceRefreshSpec{Alarms: make([]string, 11)}, want: "at most 10 alarms"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := strings.Join(validateRefreshPreferences(tc.spec), "; ")
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Errorf("problems = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseCFNPauseTime(t *testing.T) {
	t.Parallel()
	ok := map[string]time.Duration{
		"PT0S": 0, "PT5M": 5 * time.Minute, "PT1H": time.Hour, "PT1M30S": 90 * time.Second, "PT59M59S": 59*time.Minute + 59*time.Second,
		"PT3600S": time.Hour,
	}
	for in, want := range ok {
		if got, err := parseCFNPauseTime(in); err != nil || got != want {
			t.Errorf("parseCFNPauseTime(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "PT", "5M", "P1D", "PT1H1S", "PT61M", "PT1.5S", "pt5m", "PT99999999999999999999H"} {
		if _, err := parseCFNPauseTime(in); err == nil {
			t.Errorf("parseCFNPauseTime(%q) succeeded, want an error", in)
		}
	}
}

func TestCheckLaunchTemplateVersion(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"", "1", "42"} {
		if err := checkLaunchTemplateVersion(v); err != nil {
			t.Errorf("%q: unexpected error %v", v, err)
		}
	}
	for _, v := range []string{"$Latest", "$Default", "$latest"} {
		err := checkLaunchTemplateVersion(v)
		if err == nil || !strings.Contains(err.Error(), "AutoRollback") {
			t.Errorf("%q: error %v, want an AutoRollback refusal", v, err)
		}
	}
	for _, v := range []string{"0", "-1", "v1", "1.0"} {
		if err := checkLaunchTemplateVersion(v); err == nil {
			t.Errorf("%q: want an error", v)
		}
	}
}

func TestDecodeMixedInstancesPolicyJSON(t *testing.T) {
	t.Parallel()
	p, err := decodeMixedInstancesPolicyJSON(`{
		"InstancesDistribution": {"OnDemandBaseCapacity": 1, "OnDemandPercentageAboveBaseCapacity": 50, "SpotAllocationStrategy": "price-capacity-optimized"},
		"LaunchTemplate": {
			"LaunchTemplateSpecification": {"LaunchTemplateId": "lt-1", "Version": "3"},
			"Overrides": [
				{"InstanceType": "t3.micro", "WeightedCapacity": "1"},
				{"InstanceRequirements": {"VCpuCount": {"Min": 2, "Max": 4}, "MemoryMiB": {"Min": 2048}, "CpuManufacturers": ["intel"]},
				 "LaunchTemplateSpecification": {"LaunchTemplateName": "other"}}
			]
		}
	}`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if aws.ToInt32(p.InstancesDistribution.OnDemandBaseCapacity) != 1 ||
		aws.ToString(p.LaunchTemplate.Overrides[0].WeightedCapacity) != "1" ||
		aws.ToInt32(p.LaunchTemplate.Overrides[1].InstanceRequirements.VCpuCount.Max) != 4 ||
		p.LaunchTemplate.Overrides[1].InstanceRequirements.CpuManufacturers[0] != astypes.CpuManufacturerIntel {
		t.Errorf("decoded policy lost fields: %+v", p)
	}
	if specs := mixedPolicyLaunchTemplateSpecs(p); len(specs) != 2 {
		t.Errorf("found %d launch template specs, want 2", len(specs))
	}

	bad := map[string]string{
		"not json":       `{`,
		"unknown field":  `{"LaunchTemplate": {"LaunchTemplateSpecification": {"LaunchTemplateId": "lt-1"}}, "Bogus": 1}`,
		"no template":    `{"InstancesDistribution": {}}`,
		"$Latest":        `{"LaunchTemplate": {"LaunchTemplateSpecification": {"LaunchTemplateId": "lt-1", "Version": "$Latest"}}}`,
		"override $Def":  `{"LaunchTemplate": {"LaunchTemplateSpecification": {"LaunchTemplateId": "lt-1"}, "Overrides": [{"LaunchTemplateSpecification": {"LaunchTemplateId": "lt-2", "Version": "$Default"}}]}}`,
		"string number":  `{"LaunchTemplate": {"LaunchTemplateSpecification": {"LaunchTemplateId": "lt-1"}}, "InstancesDistribution": {"OnDemandBaseCapacity": "1"}}`,
		"trailing data":  `{"LaunchTemplate": {"LaunchTemplateSpecification": {"LaunchTemplateId": "lt-1"}}} {}`,
		"array not obj":  `[]`,
		"null template ": `{"LaunchTemplate": null}`,
	}
	for name, in := range bad {
		if _, err := decodeMixedInstancesPolicyJSON(in); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}
