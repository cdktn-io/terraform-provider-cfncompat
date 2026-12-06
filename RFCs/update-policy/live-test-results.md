# RFC 009 details: real-AWS acceptance results

Companion to [`../009-update-policy-rolling-update.md`](../009-update-policy-rolling-update.md). What
`TestAccAutoscalingUpdatePolicy_*` (`internal/provider/resource_autoscaling_update_policy_acc_test.go`)
showed on real AWS, and where AWS behaved differently from the design.

## 1. Setup

- Runs: 2026-12-03 (all nine) and 2026-12-04 (re-run of five, see below), us-east-1, default VPC,
  t4g.nano/t4g.micro instances, one test at a time
  (`TF_ACC=1 CFNCOMPAT_TEST_AWS=1 go test -count=1 -timeout 3h -run <name> ./internal/provider/`;
  the re-run used `-timeout 90m -run '^TestAccAutoscalingUpdatePolicy_<name>$'`).
- Tools: Go 1.25.8, Terraform 1.17.0, hashicorp/awscc 1.111.0, hashicorp/aws 6.74.0.
- The provider under test is this checkout, served in-process by `testAccProtoV6ProviderFactories`
  (`providerserver.NewProtocol6WithError(New("test")())`); only awscc and aws come from the registry
  (`ExternalProviders`). OpenTofu needs `TF_ACC_TERRAFORM_PATH=<tofu>` and
  `TF_ACC_PROVIDER_HOST=registry.opentofu.org`, otherwise the in-process provider's address does not
  parse.
- The fixtures create launch templates, Auto Scaling groups (at most 4 instances each) and, for
  test (2), one CloudWatch metric alarm. No IAM, security groups or load balancers.

## 2. Results

Durations include create and destroy; Auto Scaling group deletion dominates. Terraform 1.17.0.
"Asserted" lists what the test checks as it stands now; anything else is labelled "observed in
logs, not asserted". Assertions marked *(new)* were added after the 2026-12-03 run and passed on the
2026-12-04 re-run; for those five tests the duration is the re-run's, the 2026-12-03 one in brackets.

| Test | Result | Duration | Asserted | Observed in logs, not asserted |
|---|---|---|---|---|
| (1) `rollsOnTemplateChange` | pass | 14 min (21) | No refresh on create; group on version 1; after the change `last_status = Successful`, exactly one refresh, group on version 2; next plan empty. *(new)* The refresh's preferences: `MinHealthyPercentage` 50, `MaxHealthyPercentage` absent, `SkipMatching` true, `AutoRollback` true, `InstanceWarmup` 30, `ScaleInProtectedInstances` `Refresh`, `StandbyInstances` `Ignore`; desired configuration is the test's template id at version 2 | |
| (2) `autoRollback` | pass | 9 min (8) | Apply fails with "failed and was rolled back" (only a `RollbackSuccessful` refresh produces it); change stays planned; after reverting the config the group is on version 1 and the newest refresh is still the `RollbackSuccessful` one, so nothing rolled. *(new)* The alarm breacher fails the test if the refresh ends before any breach was reported | That the alarm breach, not something else, failed the refresh (the status reason is not matched) |
| (3) `timeoutRollsBack` | pass | 12 min | Apply fails with "timeout of 2m0s was reached ... so it was rolled back", which the provider reports only once the rollback reaches `RollbackSuccessful` inside its 10-minute grace period; change stays planned; group on version 1; newest refresh `RollbackSuccessful` | |
| (4) `suspendProcesses` | pass | 6 min | `last_status = Successful`; no process suspended after the apply | Which processes were suspended during the refresh (CDK's list without `InstanceRefresh`, HealthCheck included): seen in the provider's debug log during the run |
| (5) `scaleInProtected` | pass, second attempt | 12 min (12) | `last_status = Successful`; group on version 2; none of the starting instances is left, and each was terminated by an activity whose cause names an instance refresh. *(new)* Every starting instance has `ProtectedFromScaleIn` true, polled for up to 5 min | |
| (6) `cloudControlStartsNoRefresh` | pass | 6 min | Group on version 1 after create and after the awscc template change (awscc does not re-read `latest_version_number`, plan not empty); after a hand-built Cloud Control `UpdateResource` patch setting version 2, the group is on version 2 and has no refresh | |
| `unlaunchableTemplateRefused` | pass | 7 min (8) | Apply fails with "does not match the architecture"; change stays planned. *(new)* After returning to the original config: no refresh, no process suspended, group on version 1 | |
| `emptyGroupSavesTemplate` | pass | 4 min | Desired 0: `last_status = Skipped`, no `last_instance_refresh_id`, no refresh, group on version 2; next plan empty | |
| `subnetChangeReplaces` | pass | 12 min (12) | `last_status = Successful`, one refresh, group still on version 1, both starting instances replaced by the refresh; next plan empty. *(new)* The refresh has `SkipMatching` false | |

In the 2026-12-03 run, `unlaunchableTemplateRefused` did not check suspended processes at all: the
check sat on a `PlanOnly` step, where terraform-plugin-testing never runs `Check`. It now runs on the
next apply step, and did on 2026-12-04.

OpenTofu 1.13.2, run as two batches of one `go test` each: tests (1), (2), (3), (4), (5), (6) and
`emptyGroupSavesTemplate` pass (13, 10, 12, 7, 12, 6 and 5 min). `unlaunchableTemplateRefused` and
`subnetChangeReplaces` ran on Terraform only, and the nine were never run as one batch.

### Re-run on 2026-12-04 (Terraform 1.17.0)

The five tests whose assertions changed after the 2026-12-03 run were re-run on Terraform, one
`go test` invocation each, and pass: (1) `rollsOnTemplateChange` 14 min, (2) `autoRollback` 9 min,
(5) `scaleInProtected` 12 min, `unlaunchableTemplateRefused` 7 min, `subnetChangeReplaces` 12 min.
They were not re-run on OpenTofu.

- (1): AWS reports no `MaxHealthyPercentage` on the refresh when the provider sends none, as the
  assertion assumes.
- (5) failed on its first attempt (16 min including a stuck destroy): right after create,
  `DescribeAutoScalingGroups` reported one of the two new instances with `ProtectedFromScaleIn`
  false. Minutes later both read true. CloudTrail shows the group created with
  `NewInstancesProtectedFromScaleIn: true` and no `SetInstanceProtection` call in between, so the
  flag was set from launch and only reported late. The check now polls for up to 5 minutes; on the
  passing attempt both instances read protected on the first poll. The failed step also skipped the
  step that lifts the protection, so destroy waited on the protected instances (§3 item 7) until
  the protection was lifted by hand.

## 3. AWS behaviour that differs from the design

1. **awscc cannot update an Auto Scaling group: the Cloud Control handler refuses the read-back
   `SuspendedProcesses`.** Probed by hand on 2026-12-04 (us-east-1, one empty group, desired 0,
   awscc 1.111.0 on Terraform 1.17.0 and OpenTofu 1.13.2; not a committed test):
   - `terraform apply` changing only `max_size` failed with `StatusMessage: Setting SuspendedProcesses
     is currently not available.. ErrorCode: InvalidRequest`. awscc's PatchDocument was
     `[{"op":"replace","path":"/MaxSize","value":"2"}]`. Changing only `cooldown` failed the same way;
     so did the `max_size` change on OpenTofu.
   - The AWS CLI sending that same patch to `UpdateResource` failed identically. Adding
     `{"op":"remove","path":"/SuspendedProcesses"}` made it succeed.
     `autoscaling update-auto-scaling-group --max-size` succeeded.
   - `GetResource` returns `SuspendedProcesses: []`, although the type's published schema has no
     such property. The failing requests' `ResourceModel` (the read model with the patch applied)
     carried it; the successful one did not.
   - awscc builds its patch by diffing prior state against the plan, and its schema has no
     `suspended_processes`, so it cannot send or remove the property.

   The fault is in the AWS handler (or the model Cloud Control patches), not in awscc: any client
   sending a minimal patch is refused. Create and delete work. Not tested: other regions or accounts,
   groups with instances, or a non-empty suspended-process list. Not reported to AWS yet.
2. **Template and subnet patches through that handler needed read-back fields dropped.** While the
   tests were developed, a hand-built patch changing `/LaunchTemplate/Version` failed with `Valid
   requests must contain either launchTemplateId or LaunchTemplateName` (the read model carries both)
   until it also removed `/LaunchTemplate/LaunchTemplateName`, and a `/VPCZoneIdentifier` patch failed
   with `The availability zones of the specified subnets and the Auto Scaling group do not match`
   until it also removed the read-back `/AvailabilityZones` and `/AvailabilityZoneIds`. Observed, not
   asserted: tests (6) and `subnetChangeReplaces` always send the workaround patch
   (`testAccCloudControlUpdateGroup`) and never the plain one, and neither goes through awscc. This
   resource is not involved either way.
3. **awscc does not re-read `latest_version_number` after a template update.** The plan keeps the old
   number (`UseStateForUnknown`) and the apply does not refresh it, so a group that references it
   (mode A) receives the new version one apply later, and the post-apply plan is not empty (asserted
   by test (6)). Mode B is unaffected: the policy resolves `$Latest` with
   `DescribeLaunchTemplateVersions` at apply.
4. **`StartInstanceRefresh` validates the desired configuration.** A template whose AMI architecture
   does not match the instance type is refused with a `ValidationError` before anything is replaced,
   so no rollback is involved: the apply fails and the change stays planned (asserted by
   `unlaunchableTemplateRefused`, which since 2026-12-04 also asserts that no refresh exists and no
   process is left suspended afterwards).
5. **A launch failure fails the refresh only after an hour.** With `AutoRollback`, "the instance
   refresh attempts to complete all replacements for one hour before it fails and rolls back"
   [cited, instance-refresh-rollback]. Test (2) therefore fails the refresh with a CloudWatch alarm,
   which Auto Scaling acted on within about a minute in the run. `StartInstanceRefresh` also refuses
   an alarm in `INSUFFICIENT_DATA`, so a new alarm must have evaluated once before the roll.
6. EC2 refuses `ami-00000000000000000` as malformed when a launch template version is saved, so a
   "broken AMI" fixture must be a real image (observed while writing the tests, not asserted).
7. Deleting a group whose instances are protected from scale-in through Cloud Control waits on
   instances that never terminate; test (5) lifts the protection before destroy (observed while
   writing the tests, not asserted).

## 4. Open questions answered

- **Does a Cloud Control group update start a refresh?** No, for the Cloud Control handler. Test (6)
  switched the template from version 1 to 2 with a hand-built `UpdateResource` patch;
  `DescribeInstanceRefreshes` listed none afterwards. awscc's own update of a group fails in that
  handler before anything changes (§3.1), so awscc cannot switch the template at all.
- **What version does `DescribeAutoScalingGroups` report on a group awscc created?** The number awscc
  sent, as a string (`"1"`; asserted), with both `LaunchTemplateId` and `LaunchTemplateName` filled in
  (observed in the test log, not asserted). A numbered version is what `AutoRollback` needs, so
  `checkGroupRollbackable` accepts it.
- **Empty group:** with desired capacity 0, `UpdateAutoScalingGroup` saves the pinned version and
  no refresh is started.
- **Subnet-only change:** `SkipMatching = false` replaces every instance; the group keeps its
  template version (the `SkipMatching` check passed on 2026-12-04).
