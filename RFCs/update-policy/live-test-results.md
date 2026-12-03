# RFC 009 details: real-AWS acceptance results

Companion to [`../009-update-policy-rolling-update.md`](../009-update-policy-rolling-update.md). What
`TestAccAutoscalingUpdatePolicy_*` (`internal/provider/resource_autoscaling_update_policy_acc_test.go`)
showed on real AWS, and where AWS behaved differently from the design.

## 1. Setup

- Run: 2026-12-03, us-east-1, default VPC, t4g.nano/t4g.micro instances, one test at a time
  (`TF_ACC=1 CFNCOMPAT_TEST_AWS=1 go test -count=1 -timeout 3h -run <name> ./internal/provider/`).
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

| Test | Result | Duration | What it showed |
|---|---|---|---|
| (1) `rollsOnTemplateChange` | pass | 21 min | One refresh (Min 50, Max omitted, `SkipMatching` true, `AutoRollback` true); group saved version 2 on success; next plan empty |
| (2) `autoRollback` | pass | 8 min | Alarm breached during the refresh: `RollbackSuccessful`, apply error "failed and was rolled back", group still on version 1, change stays planned, reverting the config rolls nothing |
| (3) `timeoutRollsBack` | pass | 12 min | 2-minute timeout, `RollbackInstanceRefresh`, `RollbackSuccessful` inside the 10-minute grace period, group on version 1 |
| (4) `suspendProcesses` | pass | 6 min | CDK's list suspended without `InstanceRefresh`, HealthCheck included; refresh `Successful`; all five resumed |
| (5) `scaleInProtected` | pass | 12 min | Every protected instance terminated "in response to an instance refresh"; version 2 saved |
| (6) `cloudControlStartsNoRefresh` | pass | 6 min | Cloud Control template switch saved version 2 and started no refresh |
| `unlaunchableTemplateRefused` | pass | 8 min | §3 item 4: refused at start, no refresh, processes resumed, version 1 kept |
| `emptyGroupSavesTemplate` | pass | 4 min | Desired 0: `last_status = Skipped`, no refresh, `UpdateAutoScalingGroup` saved version 2 |
| `subnetChangeReplaces` | pass | 12 min | Subnet-only trigger: `SkipMatching` false, both instances replaced by the refresh, version 1 kept |

OpenTofu 1.13.2, run as two batches of one `go test` each: tests (1), (2), (3), (4), (5), (6) and
`emptyGroupSavesTemplate` pass (13, 10, 12, 7, 12, 6 and 5 min). `unlaunchableTemplateRefused` and
`subnetChangeReplaces` ran on Terraform only, and the nine were never run as one batch.

## 3. AWS behaviour that differs from the design

1. **The Cloud Control Auto Scaling group handler cannot update a group created through it.** Its
   read model returns `SuspendedProcesses: []`, and its update handler refuses any model that carries
   the property: `Setting SuspendedProcesses is currently not available` (`InvalidRequest`). Cloud
   Control applies the patch to the read model, so every awscc update of any group property fails;
   awscc 1.111.0 does not model `SuspendedProcesses` and cannot send the `remove` that works around
   it. Reproduced with the AWS CLI on an empty group: a `MaxSize` patch fails, the same patch with
   `{"op":"remove","path":"/SuspendedProcesses"}` succeeds.
2. **A template change through that handler also needs the template name dropped.** The read model
   carries both `LaunchTemplateId` and `LaunchTemplateName`, and a patch changing
   `/LaunchTemplate/Version` fails with `Valid requests must contain either launchTemplateId or
   LaunchTemplateName`. Removing `/LaunchTemplate/LaunchTemplateName` in the same patch works.
   Likewise a `/VPCZoneIdentifier` patch fails with `The availability zones of the specified subnets
   and the Auto Scaling group do not match` unless it also removes the read-back
   `/AvailabilityZones` and `/AvailabilityZoneIds`. Tests (6) and `subnetChangeReplaces` send these
   patches through Cloud Control directly (`testAccCloudControlUpdateGroup`), because awscc cannot.
   Until AWS fixes the handler, a bridge that changes a group's subnets or sizes through awscc fails
   at apply; this resource is not involved, but it never sees such a change either.
3. **awscc does not re-read `latest_version_number` after a template update.** The plan keeps the old
   number (`UseStateForUnknown`) and the apply does not refresh it, so a group that references it
   (mode A) receives the new version one apply later, and the post-apply plan is not empty. Mode B is
   unaffected: the policy resolves `$Latest` with `DescribeLaunchTemplateVersions` at apply.
4. **`StartInstanceRefresh` validates the desired configuration.** A template whose AMI architecture
   does not match the instance type is refused with a `ValidationError` before anything is replaced,
   so no rollback is involved: the apply fails, the suspended processes are resumed, and the change
   stays planned.
5. **A launch failure fails the refresh only after an hour.** With `AutoRollback`, "the instance
   refresh attempts to complete all replacements for one hour before it fails and rolls back"
   [cited, instance-refresh-rollback]. Test (2) therefore fails the refresh with a CloudWatch alarm,
   which Auto Scaling acts on within about a minute. `StartInstanceRefresh` also refuses an alarm in
   `INSUFFICIENT_DATA`, so a new alarm must have evaluated once before the roll.
6. EC2 refuses `ami-00000000000000000` as malformed when a launch template version is saved, so a
   "broken AMI" fixture must be a real image.
7. Deleting a group whose instances are protected from scale-in through Cloud Control waits on
   instances that never terminate; test (5) lifts the protection before destroy.

## 4. Open questions answered

- **Does a Cloud Control group update start a refresh?** No. Test (6) switched the template from
  version 1 to 2 through `UpdateResource`; `DescribeInstanceRefreshes` listed none afterwards, so
  mode A cannot roll twice.
- **What version does `DescribeAutoScalingGroups` report on a group awscc created?** The number awscc
  sent, as a string (`"1"`), with both `LaunchTemplateId` and `LaunchTemplateName` filled in. A
  numbered version is what `AutoRollback` needs, so `checkGroupRollbackable` accepts it.
- **Empty group:** with desired capacity 0, `UpdateAutoScalingGroup` saves the pinned version and
  no refresh is started.
- **Subnet-only change:** `SkipMatching = false` replaces every instance; the group keeps its
  template version.
