# RFC 008 details: lifecycle and tests

Companion to [`../008-resource-signal-polyfill.md`](../008-resource-signal-polyfill.md).

## 1. Lifecycle against CloudFormation

| Event | CloudFormation | cfncompat |
|---|---|---|
| N successes before the timeout | resource `CREATE_COMPLETE`, dependents proceed | wait Create succeeds; dependents proceed through `depends_on` on the wait |
| FAILURE signal | `CREATE_FAILED`; the stack rolls back and deletes the instance | wait Create errors, no wait state; the target **stays** (Terraform has no rollback); the error names it and suggests `-replace` |
| FAILURE in a group with a percentage below 100 | not documented for the percentage; the `Count` text and `SignalResource` say a failure signal fails creation [cited] | the wait fails only once `failures > signal_count - required` (the binding design's rule, not the docs'; open question, §4) |
| FAILURE stored before the last needed SUCCESS | fails at the FAILURE | fails: signals are judged one at a time in arrival order, even within one poll |
| Timeout | as FAILURE | as FAILURE; the error says "received s of N required success signals" and to check the route to S3, and lists ignored signals |
| Re-apply after a failure | new stack, new instance | the wait is created again; signals since the target's launch count, so a late success passes and a recorded FAILURE fails again until the target is replaced |
| Target replaced | new physical resource; the creation policy applies again | the target id is unknown at plan, so the wait is replaced; the bridge's `generation` hash replaces the handle too, so the new instance gets a new URL |
| Target updated in place | no wait | no wait |
| `Count`, `Timeout` or percentage changed alone | nothing (creation policy) | state-only update |
| Handle URL expires before the wait would end | not applicable (CloudFormation's own URLs) | the wait errors before polling, naming the URL's expiry and the timeout's end |
| Destroy | deletes | wait: no-op; target; handle: deletes every version and delete marker under its key; then the bucket can be deleted |
| Later scale-out or health replacement in a group | signals ignored (no stack operation) | signals ignored; the URL may have expired, and `cfn-signal` then fails inside the user data's own error handling |
| Plan | — | first plan: `url` and `user_data` known after apply; later plans: stable, because the URL is stored and never re-signed |
| Drift, import | — | Read no-ops (the handle warns after expiry); import unsupported |

Secrets in state: `url` is a bearer credential for PUT to one key until `expires_at`. It is
Sensitive, and the instance's `user_data` holds it too. CloudFormation shows its handle URL as the
handle's physical id, so this is parity rather than a new exposure (ruled 2026-11-13).

## 2. Unit and local tests

`go test ./internal/provider/` runs the unit tests without AWS. The signal-related ones:

| File | Tests |
|---|---|
| `signal_engine_test.go` | 25 tests: `requiredSuccesses` table (11 cases); single success; first-wins dedupe with a retransmitted FAILURE; same-second ordering; FAILURE short-circuit; an earlier FAILURE beating the last needed SUCCESS within one poll (count 1, count 2, group at 100%) and a later FAILURE not undoing success; `UniqueId` outside 1-64 characters ignored; FAILURE naming the target; percentage (tolerated failures, impossible success, 0%, ignored for instances); timeout; signal arriving while polling (each version read once); instance `not_before` with not-found retries; group `not_before`; target never found; oversize, malformed and unknown-status bodies; oversize body after GET; timeout listing ignored signals; URL-expiry pre-check text; transient and fatal S3 errors; cancellation; handle creation (versioned, credentials capping expiry, `Suspended`, never enabled, no bucket); Delete of versions and markers; Delete with a missing bucket; handle id parsing, the expiry in the key included |
| `resource_wait_condition_test.go` | 14 tests: both schemas pass the framework's implementation checks (no `count`, no `handle_expires_at`), in-place attributes, `url` Sensitive, and `bucket`, `key_prefix`, `generation` and `expires_in` replacing the handle (each plan modifier run on a change); Read and Update keep the URL; the wait takes the expiry from `handle_id`; validators (timeout 1-43200, `signal_count` ≥ 1, percent 0-100, `expires_in` 1-604800, handle id); percent only for groups; Create writes results; no state on FAILURE, timeout or URL expiry; Update state-only with no S3 call; target replacement rules (8 cases); missing AWS configuration; handle Create and Delete; unversioned bucket refused; Read warning after expiry |
| `signal_emulator_test.go` | `TestEmulatorWaitConditionSignals` (`CFNCOMPAT_TEST_EMULATOR=1`), `TestAccEmulatorWaitCondition` (adds `TF_ACC=1`), `TestAccWaitConditionValidation` (`TF_ACC=1`, no AWS, no emulator) |

Results on 2026-12-05: unit tests pass; `TestEmulatorWaitConditionSignals` passes with the real
`cfn-signal` (11 s) and with the byte-for-byte fallback; `TestAccEmulatorWaitCondition` and
`TestAccWaitConditionValidation` pass on Terraform 1.17.0 and OpenTofu 1.13.2. After the review
fixes (same day) the fallback mode, both CLI tests on Terraform 1.17.0 and OpenTofu 1.13.2 and the
unit tests passed again; the real-`cfn-signal` mode was not re-run (no tarball on the machine).
`TestAccEmulatorWaitCondition` checks that the CLI runs before starting the emulator, because
terraform-plugin-testing exits the process (skipping `t.Cleanup`) when it cannot.

## 3. Real-AWS acceptance tests (written, not run)

Gate: `TF_ACC=1 CFNCOMPAT_TEST_AWS=1`, us-east-1, default VPC with default subnets in at least two
zones. Run one at a time with `-timeout 60m -run '^<name>$'`; for OpenTofu add
`TF_ACC_TERRAFORM_PATH=<tofu> TF_ACC_PROVIDER_HOST=registry.opentofu.org`. External provider:
`hashicorp/aws`. Every test's bucket has no `force_destroy`, so destroy fails if a handle left a
version behind, and `CheckDestroy` then polls until the bucket is gone. Durations are estimates.

| Test | Creates | Asserts | Estimate |
|---|---|---|---|
| `TestAccWaitCondition_instanceSignalsSuccess` | 1 bucket, 1 handle, 1 t4g.nano (AL2023 arm64), 1 wait | `success_count` 1; first `unique_ids` entry is the instance id (cfn-signal's default); `data` is `{"i-…":"ready"}`; empty re-plan | 6-8 min |
| `TestAccWaitCondition_instanceSignalsFailure` | same, user data sends `-e 1 -r 'install failed'` | apply fails with the reason and "left in place"; the second plan creates the wait (none in state) and leaves the instance alone, and the apply fails again on the recorded FAILURE; removing the wait leaves the instance unchanged (plan no-op) | 7-9 min |
| `TestAccWaitCondition_timeout` | same, user data sends nothing; timeout 120 s | apply fails with "received 0 of 1"; the next plan creates the wait again (nothing in state, not even tainted) and leaves the instance alone, and times out again | 8-10 min |
| `TestAccWaitCondition_plainWaitConditionData` | 1 bucket, 1 handle, 1 wait (no EC2) | Count 2 signalled from the runner with cfn-signal's bytes, including a retransmission; `data` and an output read back; empty re-plan | 1-2 min |
| `TestAccWaitConditionHandle_destroyEmptiesBucket` | 1 bucket, 1 handle (no EC2) | two signals and a delete marker exist before destroy; destroy deletes the bucket | 1-2 min |
| `TestAccWaitCondition_targetReplacementRenewsHandle` | 1 bucket; 1 handle, 1 t4g.nano and 1 wait, each replaced once (subnet change) | plan replaces handle, instance and wait; the handle id changes; the new wait counts the new instance's signal | 12-15 min |
| `TestAccWaitCondition_autoScalingGroupPercent` | 1 bucket, 1 handle, 1 launch template, 1 group (desired 2 over two zones), 1 wait at 50% | the first zone's instance sends FAILURE, the other SUCCESS 90 s later; the wait succeeds with `success_count` 1; reading the key shows exactly one FAILURE stored before one SUCCESS, so the FAILURE was tolerated, not missed | 10-14 min |
| `TestAccWaitCondition_autoScalingGroupFullPercentFails` | same at the default 100% | apply fails with the FAILURE's reason (`zone …`) | 8-12 min |

Total: about 50-70 minutes on Terraform, run serially; cost is a few t4g.nano instance-hours and
negligible S3. Assumptions to watch on the first run: AL2023 installs `aws-cfn-bootstrap` with `dnf`
when `/opt/aws/bin/cfn-signal` is missing; default subnets give instances a public IP that reaches S3;
Auto Scaling places one instance per zone for desired 2 over two zones.

The tests follow RFC 009's lessons (`../update-policy/live-test-results.md`): no `Check` on `PlanOnly`
or `ExpectError` steps; no `t` use off the test goroutine (`PreConfig` and checks run on it);
eventually consistent reads (bucket deletion) are polled; no instance has scale-in or termination
protection, and the group has `force_delete`, so a failed step leaves a destroy that completes.

## 4. Not verified

Nothing here has run on real AWS (by rule for this stage). Open until the acceptance tests run:

- Whether CloudFormation tolerates FAILURE signals under `MinSuccessfulInstancesPercent` (the docs
  say a failure signal fails creation; the design tolerates them, RFC 008 §5); whether the
  percentage applies to `Count` or to the group's live instance count; whether 0% completes with no
  signal; the tenth-of-a-percent rounding.
- S3 accepting `cfn-signal`'s empty `Content-Type` on these presigned URLs; `ListObjectVersions`
  listing the newest first when several PUTs land in the same second (the same-key first-wins
  ordering depends on it); `LastModified` precision.
- AL2023 installing `aws-cfn-bootstrap` with `dnf`; t4g.nano launching in the zones of the first two
  sorted default subnets (an AZ without Graviton fails the instance tests and loses the group tests'
  one-FAILURE-one-SUCCESS split); Auto Scaling placing one instance per zone.
- Whether the SDK's credential cache reports an earlier `Expires` than the session's (which would
  make `expires_at` conservative, so safe).
- The `cfn-signal` source claims in `evidence.md` (`-e 0` falling through to `-s`, the retry policy,
  the IMDS lookup) were not re-read against the tarball during the review round.
