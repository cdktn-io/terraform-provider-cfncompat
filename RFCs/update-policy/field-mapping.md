# RFC 009 details: field mapping for `cfncompat_autoscaling_update_policy`

Companion to [`../009-update-policy-rolling-update.md`](../009-update-policy-rolling-update.md).
Same tags: **[code]**, **[cited]**, **[reading]**. The code is
`internal/provider/autoscaling_refresh_preferences.go` (pure functions, table-tested in
`autoscaling_refresh_preferences_test.go`) and `autoscaling_update_policy_engine.go`.

## 1. Sources

- CloudFormation `UpdatePolicy` attribute: roll triggers, RollingUpdate and InstanceRefresh fields and
  defaults, the 36 h bound, "doesn't support the cfn-signal helper script", lifecycle-hook readiness:
  https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-attribute-updatepolicy.html
- `RefreshPreferences` (API defaults: MinHealthy 90, MaxHealthy omitted, SkipMatching false; omitting
  MaxHealthy terminates and launches at the same time; AutoRollback restrictions):
  https://docs.aws.amazon.com/autoscaling/ec2/APIReference/API_RefreshPreferences.html
- `StartInstanceRefresh` (`DesiredConfiguration` is saved on the group only on success;
  `InstanceRefreshInProgress`): https://docs.aws.amazon.com/autoscaling/ec2/APIReference/API_StartInstanceRefresh.html
- Instance refresh statuses: https://docs.aws.amazon.com/autoscaling/ec2/APIReference/API_InstanceRefresh.html
- Rollback (restores the configuration last saved before the refresh; needs a desired configuration
  and a numbered template version; no SSM-alias AMIs):
  https://docs.aws.amazon.com/autoscaling/ec2/userguide/instance-refresh-rollback.html
- Suspendable processes (`InstanceRefresh` is one):
  https://docs.aws.amazon.com/autoscaling/ec2/userguide/as-suspend-resume-processes.html
- Launch-template permissions:
  https://docs.aws.amazon.com/autoscaling/ec2/userguide/ec2-auto-scaling-launch-template-permissions.html

## 2. `AutoScalingRollingUpdate` to refresh preferences (computed at apply)

Let D be the group's desired capacity read with `DescribeAutoScalingGroups` at apply, B =
`MaxBatchSize` (default 1) and M = `MinInstancesInService` (default 0).

| CloudFormation field | Mapping | Fidelity |
|---|---|---|
| MaxBatchSize, MinInstancesInService | `MinHealthyPercentage = floor(100 * max(M, D-B) / D)`, capped at 100. If `M <= D-B`, `MaxHealthyPercentage` is omitted (terminate and launch together, like CloudFormation's terminate-then-launch). Otherwise `MaxHealthyPercentage = min(200, Min+100, 100+ceil(100*B/D))`, so the refresh launches first, as CloudFormation temporarily raises capacity in that case [reading] | Approximate: Auto Scaling sizes batches from percentages with its own rounding |
| PauseTime (no signals) | `InstanceWarmup = seconds(PauseTime)`; default `PT0S` sends 0 | Close: CloudFormation pauses per batch, warmup counts per instance |
| SuspendProcesses | `SuspendProcesses(list - {Launch, Terminate, InstanceRefresh} - already suspended)` before the refresh, `ResumeProcesses(the same set)` afterwards on every path, on a context detached from cancellation. Requested processes that were already suspended are named in a warning diagnostic, since they may be left over from a killed apply | Kept. Stripping `InstanceRefresh` matters: CDK's default list includes it, and suspending it would stall the refresh |
| (rollback) | `AutoRollback = true` with `DesiredConfiguration` (mode B); `false` in mode A | Matches a CloudFormation rollback in outcome |
| (protection, standby) | `ScaleInProtectedInstances = Refresh`, `StandbyInstances = Ignore` | [reading]: CloudFormation's rolling update ignores scale-in protection |
| (matching) | `SkipMatching = true` only when `launch_template` is the sole changed trigger key; any other changed key (`vpc_zone_identifier`, `placement_group`, `launch_configuration_name`, or a key the bridge adds later) sends `SkipMatching = false` | Skip matching compares only the launch template and instance types [cited], so with it a subnet or placement-group change would replace nothing. CloudFormation replaces the instances in that case |
| WaitOnResourceSignals, MinSuccessfulInstancesPercent | Not in v1 (RFC 009 §7) | Refused by the synthesis backend |
| MinActiveInstancesPercent | Not in v1 (RFC 009 §7) | Refused by the synthesis backend |

D = 0 (no instances): nothing to roll. Mode A returns at once; mode B saves the desired configuration
with `UpdateAutoScalingGroup`, because no refresh will save it. `last_status` is `Skipped`.

### Worked examples (from the table test)

| D | B | M | Min | Max | Why |
|---|---|---|---|---|---|
| 4 | 1 | 0 | 75 | omitted | M <= D-B |
| 4 | 2 | 1 | 50 | omitted | M <= D-B |
| 3 | 1 | 0 | 66 | omitted | floor |
| 4 | 2 | 3 | 75 | 150 | 100+ceil(50) |
| 3 | 1 | 3 | 100 | 134 | ceil(33.3) = 34 |
| 4 | 3 | 2 | 50 | 150 | capped at Min+100 |
| 1 | 1 | 1 | 100 | 200 | capped at 200 |
| 2 | 5 | 0 | 0 | 100 | B > D: D-B is negative, so M > D-B; Max 100 still terminates before launching |
| 2 | 1 | 5 | 100 | 150 | M > D clamps Min to 100 |

Every row satisfies the API's constraints: Max in 100..200 and Max - Min <= 100.

**Group maintenance policy.** An omitted `MaxHealthyPercentage` defaults to the group's
`InstanceMaintenancePolicy` value when one is set [cited, `RefreshPreferences`], which would make the
refresh launch first (or be refused when that Max minus the translated Min exceeds 100). So when the
group's policy sets a Max (not -1) and the table above omits Max, `MaxHealthyPercentage = 100` is sent
instead. Min is below 100 in that case, so Auto Scaling can honour both bounds and terminates before
it launches, as CloudFormation does.

## 3. `AutoScalingInstanceRefresh` (passed through)

Each field maps 1:1 to `RefreshPreferences`. CloudFormation's defaults differ from the API's, so they
are sent explicitly [cited]:

- `SkipMatching` defaults to `true` (API: `false`); `BakeTime` defaults to 0.
- When neither healthy percentage is set, both come from the group's `InstanceMaintenancePolicy`
  (a value of -1 means cleared and is ignored), else 100/110 for `Rolling` and 90/100 for
  `ReplaceRootVolume`. When only one is set it is passed as given.
- `AutoRollback = true` in mode B, `false` in mode A. `strategy` defaults to `Rolling`.
- `alarm_specification.alarms` is sent only when non-empty.

## 4. Desired configuration

- **`launch_template`**: exactly one of `launch_template_id` and `launch_template_name`. `version`
  unset means the latest number, read with `DescribeLaunchTemplateVersions(Versions=["$Latest"])` at
  apply; a number is used as is. One call returns both the version number and the AMI, so the SSM-alias
  check (`ImageId` starting with `resolve:ssm:`) needs no second call.
- **`mixed_instances_policy_json`**: CloudFormation's `MixedInstancesPolicy` as JSON. Its property
  names equal the API member names, so a strict decode into the SDK type (unknown fields rejected) is
  the whole translation [reading; a unit test covers distribution, overrides and instance requirements]. Every launch template specification in it, the group's and each
  override's, is pinned to a number the same way. Numbers must be JSON numbers.
- `$Latest` and `$Default` are refused at plan time when the value is known, and again at apply.
- **The group's saved configuration** is checked too in mode B, before anything is suspended: a
  rollback returns to it, and Auto Scaling refuses rollback when the group uses `$Latest` or
  `$Default` (an unset version is `$Default` [cited, `LaunchTemplateSpecification`]) or a template
  whose AMI is an SSM parameter alias [cited, `RefreshPreferences.AutoRollback`]. The saved version
  is read with one more `DescribeLaunchTemplateVersions` call per template. Without this check the
  refusal would arrive as a raw validation error from `StartInstanceRefresh`.

## 5. Validators (plan time, hand-rolled)

Copying CDK's `validateInstanceRefreshPreferences`:

- exactly one of `rolling_update` and `instance_refresh` (CloudFormation forbids both);
- `launch_template` and `mixed_instances_policy_json` mutually exclusive;
- `min_healthy_percentage` 0..100, `max_healthy_percentage` 100..200, Max requires Min, Max - Min <= 100;
- `checkpoint_percentages` strictly ascending in 1..100; `checkpoint_delay` requires them;
- at most 10 alarms; `strategy`, `scale_in_protected_instances`, `standby_instances` from their enums;
- `pause_time` of the form `PT#H#M#S`, at most `PT1H`; `suspend_processes` from the nine process names;
- `max_batch_size >= 1`, `min_instances_in_service >= 0`, `timeout` 1..129600.

Cross-field checks that involve a value still unknown at plan time wait for apply.

## 6. Interrupts and polling

- Polling: every 15-30 s with uniform jitter; progress (status, percentage, instances to update) is
  logged to tflog when it changes.
- Terminal statuses: `Successful` (success), `Failed`, `Cancelled`, `RollbackSuccessful`,
  `RollbackFailed` (errors). `Baking` and `RollbackInProgress` keep polling.
- Ctrl-C or `timeout` in mode B: `RollbackInstanceRefresh`, then poll for a terminal status for up
  to 10 minutes. If the rollback call fails because the refresh already finished, the final status is
  reported (and `Successful` counts as success). A rollback that ends in `RollbackFailed` (or any
  terminal status other than `RollbackSuccessful`) is reported with the same wording as a refresh that
  ended there, including "repair the group manually". If the grace period ends first, the error says
  the rollback continues in AWS.
- Ctrl-C or `timeout` in mode A: `CancelInstanceRefresh`, then return. If the cancel call fails
  because the refresh already finished, its final status is reported the same way.
- A polling error that is not a cancellation is logged and retried at the normal interval. The
  `timeout` still applies while polls fail. Once polls have failed without a break for 15 minutes,
  the roll is interrupted as for Ctrl-C (rollback in mode B, cancel in mode A), so a refresh that
  cannot be observed is never left running while the suspended processes are resumed.

## 7. Edge cases and risks

- **awscc `latest_version_number`** is `UseStateForUnknown` and is not re-read after a template
  update [verified on AWS]: a group that references it directly gets the new version one apply later.
  In mode B the group ignores its template, so this does not apply to it.
- **The Cloud Control group handler starts no refresh** when its update switches the template
  [verified on AWS, test (6), through a hand-built patch rather than awscc], so mode A cannot roll
  twice. The handler also refuses any update whose patched model still carries the
  `SuspendedProcesses` it reads back, so awscc 1.111.0 group updates fail (reproduced through awscc
  on 2026-12-04), and hand-built template or subnet patches needed read-back fields removed; see
  [`live-test-results.md`](live-test-results.md) §3.
- **`SkipMatching = false` on a subnet-only change** replaces every instance, each termination caused
  by the refresh [verified on AWS].
- **Partial rollback:** properties outside `DesiredConfiguration` are not reverted.
- **Credentials:** use an `assume_role` provider block for long refreshes.
