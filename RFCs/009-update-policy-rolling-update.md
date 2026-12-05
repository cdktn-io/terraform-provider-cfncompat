# RFC 009: Auto Scaling Rolling-Update Polyfill (`cfncompat_autoscaling_update_policy`)

|  |  |
|---|---|
| **Status:** | Implemented (v1). Verified on AWS 2026-12-03 (us-east-1, Terraform 1.17.0, awscc 1.111.0): all nine real-AWS acceptance tests pass, seven of them also on OpenTofu 1.13.2; the five tests given more assertions since passed again on 2026-12-04 (Terraform only) ([results](update-policy/live-test-results.md)) |
| **Companion:** | `005-custom-resource-polyfill.md` (lenient Configure, narrow AWS interfaces, Read no-op), `006-pseudo-parameter-polyfill.md`, `007-dynamic-reference-polyfill.md` (endpoint-override precedent) |
| **Details:** | [`update-policy/field-mapping.md`](update-policy/field-mapping.md): translation maths, defaults, validators, edge cases; [`update-policy/live-test-results.md`](update-policy/live-test-results.md): what AWS did |
| **Depends on (later):** | RFC 008, the cfn-signal design, for every signal-dependent field (§7) |

Tags: **[code]** verified in this repository or in a pinned dependency, **[cited]** AWS or Terraform
documentation linked here or in the details file, **[reading]** an interpretation not yet tested on AWS.

## 1. Decision

1. **One new resource**, `cfncompat_autoscaling_update_policy`. It sits after an Auto Scaling group
   managed by another resource (typically `awscc_autoscaling_auto_scaling_group`) and, when the
   group's CloudFormation roll triggers change, runs one EC2 Auto Scaling **instance refresh** and
   waits for it. It covers `AutoScalingRollingUpdate` (translated) and `AutoScalingInstanceRefresh`
   (passed through). It is an ordinary resource, so it works on Terraform and OpenTofu alike; no
   `action` blocks, which OpenTofu does not have.
2. **The policy resource owns the launch-template switch (mode B, the default).** The group gets
   `ignore_changes = [launch_template, mixed_instances_policy]`, and the refresh carries the new
   template as its `DesiredConfiguration` with `AutoRollback = true`. Auto Scaling saves the desired
   configuration on the group only when the refresh succeeds, and on failure rolls the replaced
   instances back to "the configuration that you last saved on the Auto Scaling group before starting
   the instance refresh" [cited]. That is a CloudFormation rollback in outcome, and it is why the
   group must not save the new template first. **Mode A** (no desired configuration, no rollback) is
   used only when neither `launch_template` nor `mixed_instances_policy_json` is set, which is the
   launch-configuration case: `DesiredConfiguration` cannot carry a launch configuration [cited].
3. **ReplacingUpdate and ScheduledAction are synthesis-side.** ReplacingUpdate maps to
   `create_before_destroy` plus `replace_triggered_by`; ScheduledAction maps to nothing, or to
   `ignore_changes` on the sizes when a scheduled action targets the group. Neither needs provider
   code, and none is in this RFC's implementation.
4. **Everything that depends on cfn-signal is out of v1**: `WaitOnResourceSignals`,
   `MinSuccessfulInstancesPercent`, the lifecycle-hook interface that would carry signals, and the
   CodeDeploy Lambda alias policy. The synthesis backend refuses those fields until RFC 008 is built.

## 2. Goals and non-goals

**Goals:** roll instances in batches whenever CloudFormation would roll, and only then; make
dependents wait for the roll; leave the old fleet and the old group configuration after a failed
roll, and retry on the next apply; never cancel someone else's refresh.

**Non-goals:** a hand-written batch loop that detaches and terminates instances itself; owning any
other group property; signal transport; Terraform actions.

## 3. Per-policy mapping

| Policy | Mechanism | Fidelity vs CloudFormation |
|---|---|---|
| `AutoScalingRollingUpdate` | this resource, `rolling_update` translated at apply against live desired capacity | Medium-high: batch size, in-service floor, pause, suspended processes and rollback are kept; batch arithmetic is approximate (details §2) |
| `AutoScalingInstanceRefresh` | this resource, `instance_refresh` passed through, CloudFormation defaults sent explicitly | High in mode B: CloudFormation drives the same API [cited] |
| `AutoScalingReplacingUpdate` | synthesis backend: `replace_triggered_by` + `create_before_destroy` | Not part of this resource |
| `AutoScalingScheduledAction` | synthesis backend: nothing, or `ignore_changes` on sizes | Not part of this resource |
| `CodeDeployLambdaAliasUpdate` | deferred to the signal work | Not part of this resource |
| `EnableVersionUpgrade`, `UseOnlineResharding` | nothing: Cloud Control updates those properties in place [reading] | Matches the `true` setting |

## 4. Resource surface

```hcl
resource "cfncompat_autoscaling_update_policy" "asg" {
  auto_scaling_group_name = awscc_autoscaling_auto_scaling_group.asg.auto_scaling_group_name # required, replaces
  launch_template = { launch_template_id = awscc_ec2_launch_template.lt.launch_template_id } # or mixed_instances_policy_json
  triggers = {                                                    # map(string), the roll triggers
    launch_template     = sha256(jsonencode([awscc_ec2_launch_template.lt.launch_template_id, awscc_ec2_launch_template.lt.launch_template_data]))
    vpc_zone_identifier = join(",", awscc_autoscaling_auto_scaling_group.asg.vpc_zone_identifier)
    placement_group     = ""
  }
  rolling_update = { max_batch_size = 2, min_instances_in_service = 1, pause_time = "PT5M",
                     suspend_processes = ["HealthCheck", "ReplaceUnhealthy"] }  # exactly one of rolling_update | instance_refresh
  timeout = 129600                                                # seconds; 36 h, CloudFormation's bound [cited]
  # computed: id, last_instance_refresh_id, last_status, last_status_reason
}
```

`instance_refresh = { strategy, preferences = { min_healthy_percentage, max_healthy_percentage,
instance_warmup, skip_matching, checkpoint_percentages, checkpoint_delay, bake_time,
alarm_specification = { alarms }, scale_in_protected_instances, standby_instances } }` uses
CloudFormation's field names. Field-by-field rules are in the details file.

**The template is hashed from `launch_template_data`, not taken from `latest_version_number`**:
awscc marks `latest_version_number` `UseStateForUnknown` and does not re-read it after the template
update, so it stays one version behind until the next apply [verified on AWS]. The provider resolves the version number at apply
(`ec2:DescribeLaunchTemplateVersions`), which keeps `AutoRollback` legal. `$Latest` and `$Default`
are refused, and so is a version whose AMI is an SSM parameter alias, because Auto Scaling refuses
rollback for both [cited].

**CRUD.** *Create* records state and never rolls (CloudFormation does not roll on create). *Update*
compares the prior and new `triggers` using apply-time values, so a plan-time unknown that resolves
to the recorded value rolls nothing. If they differ it suspends processes, calls
`StartInstanceRefresh`, polls `DescribeInstanceRefreshes` every 15-30 s with jitter while logging
progress, and stops at a terminal status; it always resumes what it suspended, on a context
detached from cancellation. A change to the policy alone only updates state. *Read* and *Delete* are
no-ops and import is unsupported, as in RFC 005. On error *Update* leaves the state alone: the
framework seeds `resp.State` with the prior state [code: `terraform-plugin-framework@v1.19.0`
`internal/fwserver/server_updateresource.go`], so the old `triggers` stay recorded and the next plan
shows the same change again.

**Provider plumbing:** a new `endpoints.autoscaling` override (launch templates use the existing
`endpoints.ec2`), clients built from the same aws-sdk-go-base configuration, and a stored
configuration error reported only when a roll actually needs AWS (lenient Configure).

## 5. Decisions taken with the project owner

| # | Question | Decision |
|---|---|---|
| Q1 | Who owns the template switch? | Mode B by default (`DesiredConfiguration` + `AutoRollback = true`); mode A only without a desired configuration |
| Q2 | Ctrl-C and timeout | Mode B calls `RollbackInstanceRefresh` and waits for it to settle within a bounded grace period (10 minutes); mode A calls `CancelInstanceRefresh` |
| Q3 | A refresh is already running | Fail with an error naming the active refresh id; never cancel it |
| Q4 | Signal-dependent fields | Out of v1; the synthesis backend refuses them until RFC 008 |
| Q6 | CodeDeploy Lambda alias update | Lands with the signal work, not here |
| -- | ReplacingUpdate, ScheduledAction | Synthesis-side only; no provider code |

## 6. Lifecycle and failure

| Event | CloudFormation | This resource |
|---|---|---|
| A roll trigger changes | Rolls inside the group update; dependents wait | The group resource applies its other changes; this resource rolls; dependents wait through `depends_on` |
| Only the policy changes | No roll | No roll; state updated |
| Refresh fails or an alarm fires | Stack rollback starts a new refresh back to the old configuration [cited] | Mode B: `AutoRollback` reverses the replacements, the group keeps its old configuration, the apply errors, state is unchanged and the next apply retries [verified on AWS, alarm]. Mode A: the fleet stays mixed. A launch failure fails the refresh only after an hour of retries [cited] |
| Desired configuration cannot launch (for example AMI and instance type architectures differ) | The update fails | `StartInstanceRefresh` refuses it before replacing anything; error, processes resumed, change stays planned [verified on AWS] |
| `RollbackFailed` | `UPDATE_ROLLBACK_FAILED` | Error naming the refresh id and reason; repair manually, then apply |
| Ctrl-C | Cancelling an update rolls back | Mode B: rollback, bounded wait, error. Mode A: cancel, error |
| Refresh already running | The stack update fails [reading] | Error naming its id; it is not cancelled |
| `timeout` expires | 36 h resource timeout | Same as Ctrl-C |
| Polling `DescribeInstanceRefreshes` fails | Not applicable | Retried; after 15 minutes of unbroken failures, same as Ctrl-C |
| The apply is hard-killed, or resuming fails | Not applicable | Processes it suspended stay suspended. The next roll treats them as the operator's and leaves them alone, with a warning naming them; resume them by hand. Nothing durable records what cfncompat suspended: private state is written only when the RPC returns, so it cannot survive a kill, and a marker tag on the group would show as drift on the group resource |
| Group has no instances | Nothing to roll [reading] | Mode A: nothing. Mode B: the desired configuration is saved with `UpdateAutoScalingGroup`, since no refresh will save it [verified on AWS] |
| Destroy / import / drift | Nothing to delete | No-op / unsupported / Read no-op |

A refresh can run for hours, longer than a fixed STS session in environment variables. Use an
`assume_role` provider block, whose credentials aws-sdk-go-base refreshes.

## 7. Signals: deferred, and how the schema extends

CloudFormation's per-batch `WaitOnResourceSignals` has no instance-refresh equivalent; the refresh
"doesn't support the cfn-signal helper script" [cited]. The native gate is an
`autoscaling:EC2_INSTANCE_LAUNCHING` lifecycle hook, which the refresh waits on before the next batch
[cited]. When RFC 008 provides a per-instance verdict, `rolling_update` gains
`wait_on_resource_signals`, `min_successful_instances_percent` and `launch_lifecycle_hook_name`
(the hook's heartbeat timeout carrying `PauseTime`, instance warmup set to 0). These are new optional
attributes in an existing nested object, so adding them does not change existing state.

`MinActiveInstancesPercent` is also left out. The candidate mapping, a floor on
`MinHealthyPercentage`, changes the batch arithmetic instead of reproducing CloudFormation's
success criterion, so it would be a silent behaviour change rather than a translation [reading]. In
a survey of aws-cdk's integration-test snapshots, its only use sits next to `WaitOnResourceSignals`,
which the synthesis backend refuses anyway [reading].

## 8. Alternatives rejected

- **Terraform actions:** Terraform-only and unable to change state.
- **A hand-written batch loop:** re-implements Auto Scaling and is large to test. AWS recommends
  instance refresh over the rolling-update policy [cited].
- **Mode A only**, as `aws_autoscaling_group.instance_refresh` does (start after the group update,
  do not wait, cancel refreshes in flight) [reading of terraform-provider-aws `group.go`]: no real
  rollback, and later scale-outs use a bad template.
- **Batch maths at synthesis time:** desired capacity is a runtime value.
- **A generic Cloud Control or SDK-call resource to start the refresh:** no waiting, no rollback
  semantics and no typed preferences.

## 9. IAM for the Terraform runner

`autoscaling:DescribeAutoScalingGroups`, `DescribeInstanceRefreshes`, `StartInstanceRefresh`,
`CancelInstanceRefresh`, `RollbackInstanceRefresh`, `SuspendProcesses`, `ResumeProcesses`,
`UpdateAutoScalingGroup` (empty groups only), and `ec2:DescribeLaunchTemplateVersions`. Because the
desired configuration carries a launch template, the runner also needs the template-usage
permissions `ec2:RunInstances`, `ec2:CreateTags` and `iam:PassRole` for an instance profile [cited].

## 10. Testing

- **Unit** (fakes behind the narrow `asgRefreshAPI` and `launchTemplateVersionsAPI` interfaces): the
  translation table including the strip rule and D=0; CloudFormation versus API defaults; trigger
  comparison with no AWS call when equal; every terminal status; resume on every path; rollback on
  Ctrl-C and on timeout, cancel in mode A; refusing an active refresh, including one that wins the
  race to `StartInstanceRefresh`; prior state kept on error; `$Latest` and SSM-alias AMI refusal.
- **Acceptance without AWS** (`TF_ACC=1`): create, a policy-only change, an empty re-plan, the
  one-of validation, and a trigger that is unknown at plan and resolves to the recorded value run
  through the real CLI with no AWS call (passes on Terraform 1.17 and OpenTofu 1.13).
- **Emulator** (`CFNCOMPAT_TEST_EMULATOR=1`, Docker, a maintainer-local image that is not
  distributed): wire shape and polling only, never fidelity. It creates a group, rolls it to a
  resolved version, refuses a refresh started outside, and drives the timeout rollback until the
  emulator reports `RollbackSuccessful`. Emulators do not model health percentages or batch sizing,
  and their rollback is not evidence of AWS's.
- **Acceptance, real AWS** (`TF_ACC=1 CFNCOMPAT_TEST_AWS=1`, launches t4g instances): (1) a
  template change rolls once; (2) an alarm-failed refresh is undone by `AutoRollback`; (3) timeout
  rollback, standing in for Ctrl-C; (4) CDK's default `SuspendProcesses` does not stall the refresh;
  (5) protected instances are replaced; (6) a hand-built Cloud Control template switch starts no
  refresh; plus a refused template, the empty group and a subnet-only change. All pass (see the
  results file; the five tests given more assertions after the first run passed again on 2026-12-04).

## 11. Open items

- (6) is answered for the Cloud Control handler, through a hand-built `UpdateResource` patch: a
  group update that switches the template starts no refresh, so mode A cannot roll twice there.
  awscc's own group update fails in that handler before anything changes (next item).
- awscc 1.111.0 cannot update an Auto Scaling group in place (probed 2026-12-04, `max_size` and
  `cooldown`): the Cloud Control handler refuses the `SuspendedProcesses` it reads back, whatever
  the client sends, and succeeds only when the patch removes it, which awscc cannot do. Create and
  delete work. Not reported to AWS yet (results file §3.1).
- Remaining [reading] items: CloudFormation's own behaviour where marked, and fidelity of batch sizes.
- A rollback reverts only the parts carried in `DesiredConfiguration`. Other properties the group
  resource changed in the same apply (subnets, sizes) stay changed, unlike a CloudFormation rollback.
- `mixed_instances_policy_json` must use JSON numbers; CloudFormation also accepts numeric strings.
