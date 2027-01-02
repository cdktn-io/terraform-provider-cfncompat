# RFC 008 details: lifecycle and tests

Companion to [`../008-resource-signal-polyfill.md`](../008-resource-signal-polyfill.md).

## 1. Lifecycle against CloudFormation

The **failure allowance** is the number of FAILURE signals the wait can tolerate.
Subtract the number of required successes from `signal_count`. For example, with
`signal_count = 5` at 50%, the wait needs three successes. It can tolerate two
failures, but a third failure ends the wait.

| Event | CloudFormation | cfncompat |
|---|---|---|
| N successes before the timeout | resource `CREATE_COMPLETE`, dependents proceed | wait Create succeeds; dependents proceed through `depends_on` on the wait |
| FAILURE when every signal is required | `CREATE_FAILED` for an instance, then rollback deletes it | the first FAILURE ends Create with an error and no wait state. The target **stays** (Terraform has no rollback). The error names it and suggests `-replace` |
| FAILURE in a group below 100% | at `Count = 2` and 50%, creation continued after one FAILURE and completed on SUCCESS ([§3a](#3a-cloudformation-comparison-2026-12-06)). See §4 for untested cases | the wait fails when `failures > signal_count - required`. Even below 100%, every signal may be required, as with `signal_count = 1` at 50% |
| FAILURE stored before the last needed SUCCESS | §3a tested one tolerated FAILURE first, not other orders (§4) | even within one poll, the provider processes signals in arrival order. The earlier FAILURE ends the wait only if it exceeds the failure allowance |
| Timeout | creation fails and the stack rolls back | Create errors with no wait state and the target stays. The error says "received s of N required success signals" and to check the route to S3, and lists ignored signals |
| Re-apply after a failed wait | new stack, new instance | the new wait replays signals since the target's launch in order. A late SUCCESS can satisfy a timed-out wait. With unchanged inputs, failures that already exceeded the allowance end the wait again before later successes count |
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

## 3. Real-AWS acceptance tests and results

Gate: `TF_ACC=1 CFNCOMPAT_TEST_AWS=1`, us-east-1, default VPC with default subnets in at least two
zones. Run one at a time with `-timeout 60m -run '^<name>$'`; for OpenTofu add
`TF_ACC_TERRAFORM_PATH=<tofu> TF_ACC_PROVIDER_HOST=registry.opentofu.org`. External provider:
`hashicorp/aws`. Every test's bucket has no `force_destroy`, so destroy fails if a handle left a
version behind, and `CheckDestroy` then polls until the bucket is gone.

**Run on 2026-12-06**: all eight pass, once each, one `go test -count=1` invocation per test, in
us-east-1 on Terraform 1.17.0 with Go 1.25.8 (not OpenTofu). The provider is served in-process; the
tree tested differs from the commit that records this only in an unrelated update-policy emulator
test. After each test an inventory of the account (Auto Scaling groups, launch templates, running
instances, buckets prefixed `cfncompat-rfc008`) matched the one taken before the first: nothing was
left behind. Total about 25 minutes, against the 50-70 estimated. Durations include create and
destroy.

"Asserted" is what the test checks in code. The logs were not verbose (`go test -v` without
`TF_LOG`), so they show only each test's PASS line and duration: nothing beyond the assertions was
observed in them.

| Test | Result | Duration | Creates | Asserted |
|---|---|---|---|---|
| `TestAccWaitCondition_instanceSignalsSuccess` | pass | 2m18s | 1 bucket, 1 handle, 1 t4g.nano (AL2023 arm64), 1 wait | the real `cfn-signal` (`-e 0 -d ready`) from user data reaches the presigned URL: `success_count` 1; first `unique_ids` entry is the instance id (cfn-signal's default `UniqueId`); `data` is exactly `{"i-…":"ready"}`; empty re-plan; bucket gone after destroy |
| `TestAccWaitCondition_instanceSignalsFailure` | pass | 2m42s | same, user data sends `-e 1 -r 'install failed'` | apply fails with an error matching `FAILURE…install failed…left in place`; the second plan creates the wait (none in state) and leaves the instance alone (no-op), and its apply fails the same way on the recorded FAILURE; removing the wait plans the instance as a no-op and it is still in state |
| `TestAccWaitCondition_timeout` | pass | 5m48s | same, user data sends nothing; timeout 120 s | apply fails with "received 0 of 1 required success signals"; the next plan creates the wait again (nothing in state, not even tainted), leaves the instance alone, and times out again |
| `TestAccWaitCondition_plainWaitConditionData` | pass | 2m4s | 1 bucket, 1 handle, 1 wait (no EC2) | three PUTs with cfn-signal's body and an empty `Content-Type`, sent from Go (not the real `cfn-signal`) before the wait exists, get a 2xx; with Count 2, `data` is exactly `{"Signal1":"Application has completed configuration.","Signal2":"two"}` (the retransmitted `Signal1` ignored) and the output reads `Signal1` back; empty re-plan |
| `TestAccWaitConditionHandle_destroyEmptiesBucket` | pass | 1m46s | 1 bucket, 1 handle (no EC2) | a SUCCESS and a FAILURE PUT (from Go) and a `DeleteObject` leave exactly 2 versions and 1 delete marker under the key; destroy then deletes the bucket (no `force_destroy`), gone within the 2-minute poll |
| `TestAccWaitCondition_targetReplacementRenewsHandle` | pass | 3m27s | 1 bucket; 1 handle, 1 t4g.nano and 1 wait, each replaced once (subnet change) | first wait's first `unique_ids` entry is the first instance; the subnet change plans handle, instance and wait as destroy-before-create; afterwards `success_count` 1, the first `unique_ids` entry is the new instance and the handle id changed |
| `TestAccWaitCondition_autoScalingGroupPercent` | pass | 4m22s | 1 bucket, 1 handle, 1 launch template, 1 group (desired 2 over two zones), 1 wait, Count 2 at 50% | wait succeeds with `success_count` 1 and an `i-…` first `unique_ids` entry; the key holds exactly one FAILURE version and one SUCCESS version, the FAILURE's `LastModified` strictly earlier. Not asserted: which zone sent which signal (the reason is not read) |
| `TestAccWaitCondition_autoScalingGroupFullPercentFails` | pass | 2m7s | same at the default 100% | apply fails with an error matching `FAILURE…zone ` (the FAILURE's reason). Not asserted: whether the SUCCESS had arrived by then |

Assumptions the run settled for this account and region: S3 accepts `cfn-signal`'s PUT with an
empty `Content-Type` on these presigned URLs (instance tests); AL2023 arm64 on t4g.nano gets the
helper running and reaches S3 over its default-subnet public IP; t4g.nano launches in the zones of
the first two sorted default subnets. Auto Scaling placed one instance per zone: the group test's
one-FAILURE-one-SUCCESS assertion cannot pass otherwise, since the user data sends FAILURE only
from the first subnet's zone. Not settled: whether `cfn-signal` was preinstalled or installed by
`dnf` (the user data allows both and nothing records which).

The tests follow RFC 009's lessons (`../update-policy/live-test-results.md`): no `Check` on `PlanOnly`
or `ExpectError` steps; no `t` use off the test goroutine (`PreConfig` and checks run on it);
eventually consistent reads (bucket deletion) are polled; no instance has scale-in or termination
protection, and the group has `force_delete`, so a failed step leaves a destroy that completes.

## 3a. CloudFormation comparison (2026-12-06)

Two real CloudFormation stacks in us-east-1, each an Auto Scaling group of t4g.nano instances with
`CreationPolicy` (`Timeout` PT10M). Signals were sent with the `SignalResource` API, the call
`cfn-signal --stack` makes, using instance ids as unique ids, once all instances were in service.
Times are from the stack events.

| Stack | Group | `Count` | Percent | Signals sent | CloudFormation |
|---|---|---|---|---|---|
| A | 2 | 2 | 50 | FAILURE, then SUCCESS 60 s later | "Received FAILURE signal" logged, still `CREATE_IN_PROGRESS` 60 s later; `CREATE_COMPLETE` under 1 s after the SUCCESS |
| B | 4 | 1 | 50 | one SUCCESS | `CREATE_COMPLETE` under 1 s after the SUCCESS |

So CloudFormation tolerates a FAILURE while the percentage can still be met, and does not take the
percentage of the group's size. The provider does the same for both inputs (`required` 1 of 2, and
1 of 1). One run each; both stacks were deleted afterwards.

## 4. Not verified

After the 2026-12-06 run, still open:

- **Percentage cases not compared with CloudFormation** (§3a compared two): FAILUREs that make
  success impossible below 100% (does CloudFormation fail at once?), failure order other than
  FAILURE first, a `Count` equal to a group larger than 2 with fewer successes than instances
  (complete at once, or at the timeout?), whether 0% completes with no signal, and the
  tenth-of-a-percent rounding. Unit tests only.
- OpenTofu on real AWS (the run was Terraform 1.17.0 only); the eight tests in one `go test`
  invocation; other regions, accounts, and private subnets reaching S3 through NAT or a gateway
  endpoint (the tests use default-subnet public IPs); Windows instances and the Windows `cfn-signal`.
- `ListObjectVersions` listing the newest first when several PUTs land in the same second (the
  plain test's retransmission is not asserted to share a second with the original), and
  `LastModified` precision.
- On real AWS: signals older than the target's launch being ignored, the URL-expiry pre-check, a
  credential-capped `expires_at` (the run used credentials without a session expiry), malformed or
  oversized signals, Ctrl-C during a wait, and later scale-out signals. Unit and emulator tests only.
- Whether the SDK's credential cache reports an earlier `Expires` than the session's (which would
  make `expires_at` conservative, so safe).
- The `cfn-signal` source claims in `evidence.md` (`-e 0` falling through to `-s`, the retry policy,
  the IMDS lookup) were not re-read against the tarball during the review round; the run shows only
  that the helper's default `UniqueId` is the instance id and that `-e 1 -r` sends a FAILURE with
  its reason.
