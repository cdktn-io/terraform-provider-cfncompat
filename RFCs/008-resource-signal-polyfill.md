# RFC 008: Resource-Signal and Wait-Condition Polyfill (`cfncompat_wait_condition_handle`, `cfncompat_wait_condition`)

|  |  |
|---|---|
| **Status:** | Implemented (v1). Verified on the local AWS emulator with the real `cfn-signal` (2026-12-05) and through Terraform 1.17.0 and OpenTofu 1.13.2 against the emulator. Real-AWS acceptance tests are written and **not yet run** |
| **Companion:** | `005-custom-resource-polyfill.md` (presigned S3 transport, lenient Configure), `009-update-policy-rolling-update.md` (the sibling that will consume this engine, §9) |
| **Details:** | [`signals/evidence.md`](signals/evidence.md): the facts and their sources, including the `cfn-signal` source; [`signals/lifecycle.md`](signals/lifecycle.md): lifecycle against CloudFormation, and the test inventory |
| **Supersedes:** | RFC 002 §7.1's SQS blueprint (`tconsaws_signal`) and the README's planned `cfncompat_signal` |

Tags: **[code]** verified in this repository or the `cfn-signal` source, **[cited]** AWS documentation
(links in the evidence file), **[emulator]** shown on the local emulator, **[reading]** an
interpretation not yet tested on AWS.

## 1. Decision

Two ordinary resources reproduce CloudFormation's signal protocol on Terraform and OpenTofu:

1. **`cfncompat_wait_condition_handle`** (`AWS::CloudFormation::WaitConditionHandle`) presigns an S3
   PUT URL for one key, `<key_prefix>cfncompat/signals/<uuid>`, in a **versioned** bucket. A real
   handle is the same thing: "the presigned URL needed for sending signals" [cited].
2. **`cfncompat_wait_condition`** (`AWS::CloudFormation::WaitCondition`, and with `target` the
   `CreationPolicy` `ResourceSignal` of an EC2 instance or Auto Scaling group) blocks in Create,
   reading the key's object versions until enough SUCCESS signals arrive, a FAILURE makes success
   impossible, or the timeout passes.

Instances run the **unmodified `cfn-signal`** in its wait-condition-handle form,
`cfn-signal -e $? '<url>'`. In that form it PUTs `{"Status","Reason","Data","UniqueId"}` with an empty
`Content-Type` to whatever `http(s)` URL it is given, and makes **no CloudFormation call and no
credential lookup** [code: `bin/cfn-signal` `signal_wch`]. A finding from another project, that
unsigned `--stack/--resource` signals are answered only for CloudFormation's own stacks, therefore
does not touch this design: that path (`signal_resource`) is never used. Rewriting the `cfn-signal`
and `cfn-init` lines of user data is the bridge's job and not part of this RFC.

## 2. Rulings that bind this implementation

| Ruling | Where |
|---|---|
| Signals use their own versioned bucket, separate from the custom-resource bucket; the provider refuses a bucket whose versioning is not `Enabled` | `signal_bucket` provider attribute; no fallback to `custom_resource_bucket`; `CreateHandle` |
| The presigned URL is stored as Sensitive and never re-signed | handle `url`; Read and Update keep state |
| The wait compares the URL's recorded expiry with its timeout and errors **before** waiting, naming both times; the check is on the URL, not on current credentials | `handle_expires_at`; `Wait` pre-check |
| `MinSuccessfulInstancesPercent` is in v1, rounding from AWS docs, marked not verified on AWS | `target.min_successful_instances_percent`; §5 |
| cfn-init metadata hosting is not in the provider (inline only, a bridge concern) | nothing here |

## 3. Schema as implemented

```hcl
resource "cfncompat_wait_condition_handle" "web" {
  bucket     = aws_s3_bucket.signals.id  # optional; default provider signal_bucket. Replaces
  key_prefix = "MyStack/Web/"            # optional. Replaces
  generation = sha256(jsonencode([...])) # optional; any change mints a new URL. Replaces
  expires_in = 604800                    # optional, 1-604800 s, default 7 days (SigV4 maximum). Replaces
  # computed: id = "<bucket>/<key>", key, url (Sensitive), expires_at (RFC 3339)
}

resource "cfncompat_wait_condition" "web" {
  handle_id         = cfncompat_wait_condition_handle.web.id         # Replaces
  handle_expires_at = cfncompat_wait_condition_handle.web.expires_at # in place
  signal_count      = 1    # CloudFormation Count, >= 1, default 1; in place
  timeout           = 300  # seconds, 1-43200, default 300 (PT5M); in place
  target = {               # optional; added, removed, or type/id changed: Replaces
    type                             = "AWS::EC2::Instance" # or AWS::AutoScaling::AutoScalingGroup
    id                               = aws_instance.web.id
    min_successful_instances_percent = 100                  # groups only, 0-100, default 100; in place
  }
  # computed: id (= handle_id), data ({"<UniqueId>":"<Data>"}), success_count, unique_ids
}
```

Provider: new optional `signal_bucket`. The `s3`, `ec2` and `autoscaling` endpoint overrides already
existed; with an `s3` override the client uses path-style addressing, as the custom-resource engine does.

**Deviations from the design** (`cfncompat-signal-design.md` §3), each forced or ruled:

1. `count` is named `signal_count`: `count` is a Terraform meta-argument, and the Plugin Framework
   rejects it as an attribute name.
2. The wait takes `handle_expires_at` beside `handle_id`, and the handle's id is `<bucket>/<key>`
   rather than a bare UUID. A resource cannot read another resource's state, and the wait needs the
   bucket, the key and the URL's expiry (the pre-check ruling).
3. No fallback to `custom_resource_bucket` (the separate-bucket ruling).
4. `target` is a nested attribute (`target = { ... }`), as RFC 009's nested objects are, not a block.
5. `min_successful_instances_percent` updates in place: it is creation policy, which CloudFormation
   applies only on create [cited]; only the target's type and id force replacement.
6. No new endpoint: `endpoints.autoscaling` landed with RFC 009.

## 4. Engine (`internal/provider/signal_engine.go`)

Narrow interfaces, `signalStore` (S3) and `signalTargetAPI` (EC2, Auto Scaling), with fakes in the
unit tests, as in the custom-resource engine.

- **Handle Create.** `GetBucketVersioning`; anything but `Enabled` is an error naming the bucket and
  its state. Presign `PutObject` with no `Content-Type`, using one retrieved credential set, so the
  recorded `expires_at` is the earlier of `now + expires_in` and those credentials' expiry; a warning
  says so when the credentials cut it short. A presigned URL is bound to its signing session [cited].
- **Handle Read** keeps state and warns once `expires_at` has passed. **Handle Delete** lists every
  version and delete marker of exactly the key and deletes each by version id; a missing bucket
  counts as done. The bucket can then be deleted [emulator].
- **Wait Create.** (1) Error if `handle_expires_at < now + timeout`, naming both times. (2)
  `not_before` = the instance's `LaunchTime` or the group's `CreatedTime`, retried for up to two minutes
  while EC2 or Auto Scaling does not list the target yet; zero without a target. (3) Every 2 s plus up
  to 20% jitter: `ListObjectVersions(Prefix=key)`, keep exactly the key, drop delete markers, already
  read versions and versions older than `not_before`; order the rest oldest first (S3 lists newest
  first [cited], so equal timestamps keep arrival order); read each new version. A body over 4096
  bytes, invalid JSON, or a `Status` other than `SUCCESS`/`FAILURE` is ignored with a warning. The
  first signal per `UniqueId` counts [cited]. (4) Succeed at `required` successes; fail when failures
  exceed `signal_count - required`; fail at the timeout with "received s of N"; on Ctrl-C return the
  context error. S3 errors back off up to 30 s; `AccessDenied`, `NoSuchBucket`, `ExpiredToken`,
  `InvalidAccessKeyId`, `SignatureDoesNotMatch` and `AllAccessDisabled` fail at once.
- **Wait Create on failure writes no state**, as a failed custom-resource Create does. **Update**
  rewrites state only and carries `data`, `success_count` and `unique_ids` over. **Read** and
  **Delete** are no-ops.

## 5. `MinSuccessfulInstancesPercent` (not verified on AWS)

The docs: "CloudFormation rounds to the nearest tenth of a percent. For example, if you create five
instances with a minimum successful percentage of 50, three instances must signal success" [cited].
Implemented reading: `required` is the smallest k whose share `k / signal_count`, rounded half up to a
tenth of a percent, is at least the percentage. That gives 3 for 5 at 50, as the docs do. A plain
ceiling of `signal_count × pct / 100` agrees except where the share falls within 0.05 points below
the target (2001 at 50: 1000 here, 1001 by the ceiling); the unit tests pin both cases.

Failure interaction, also derived: a FAILURE ends the wait only once `failures > signal_count -
required`, so success is impossible; at 100% that is the first FAILURE, as for an instance. At 0%,
`required` is 0 and the wait completes with no signal [reading]. The percentage applies to
`signal_count`, which the bridge sets from `ResourceSignal.Count`, not to the group's live size.
`TestAccWaitCondition_autoScalingGroupPercent` and `..._FullPercentFails` are the AWS checks.

## 6. Divergences from CloudFormation

1. **No rollback.** A FAILURE or timeout fails the apply and writes no wait state, but the target
   stays; CloudFormation deletes it. The error names the target and suggests `-replace`.
2. **Re-apply counts old signals.** Signals since the target's launch count again, so a late success
   passes and a recorded FAILURE fails again until the target is replaced.
3. **The URL expires with its signing session**, so a short CI session gives a short window. The
   wait refuses to start rather than wait for signals that S3 would refuse.
4. **Signals land in your bucket.** The instance needs a route to S3 (NAT or a gateway endpoint),
   as for CloudFormation's own handle URLs; `--stack` mode would reach the CloudFormation endpoint.
5. **Malformed or oversized signals are ignored with a warning.** CloudFormation's handling is not
   documented; the 4096-byte cap is the custom-resource response limit [reading].
6. **`data` holds the counted SUCCESS signals only.** `UniqueId` length (1-64 for `SignalResource`
   [cited]) is not enforced.
7. **`not_before` uses the instance's `LaunchTime`**, which a stop and start moves forward, so
   signals from before a restart would no longer count [reading].
8. **The handle warns on every refresh after expiry**; CloudFormation has no equivalent.

The full lifecycle table is in [`signals/lifecycle.md`](signals/lifecycle.md).

## 7. IAM for the Terraform runner

`s3:GetBucketVersioning`, `s3:ListBucketVersions` on the bucket; `s3:PutObject` (what a presigned
PUT is authorized as when the instance uses it), `s3:GetObjectVersion`, `s3:DeleteObjectVersion` on
`<key_prefix>cfncompat/signals/*`; `ec2:DescribeInstances` or `autoscaling:DescribeAutoScalingGroups`
for a target. The instance needs no IAM to signal.

## 8. Testing

- **Unit** (fakes): first-wins dedupe, including a FAILURE retransmission and same-second ordering;
  FAILURE short-circuit; percentage maths and its edge cases; failures tolerated by a percentage;
  timeout; `not_before` for instances and groups; target lookup retries; oversize, malformed and
  unknown-status bodies; the URL-expiry error text with both times; versioning refusal; Delete of
  versions and markers; cancellation; transient and fatal S3 errors; state-only Update; replacement
  rules; no state on failure.
- **CLI without AWS** (`TF_ACC=1`): plan-time validation (timeout 1-43200, `signal_count` ≥ 1,
  percent 0-100 and groups only, target type, handle id, RFC 3339, `expires_in`), passing on
  Terraform 1.17.0 and OpenTofu 1.13.2.
- **Emulator** (`CFNCOMPAT_TEST_EMULATOR=1`): real `cfn-signal` 2.0 in a `python:3.13-slim`
  container (`CFNCOMPAT_TEST_CFN_BOOTSTRAP`), with a fake IMDS for its default `UniqueId`: one success
  sent while waiting, `Count` 3 with a duplicate `UniqueId` on one key (four versions kept), two
  FAILUREs, the purge and bucket deletion, the versioning refusal. With `TF_ACC=1` both resources also
  run through each CLI against the emulator. Emulator results are wire shape, not AWS fidelity.
- **Real AWS** (`TF_ACC=1 CFNCOMPAT_TEST_AWS=1`, us-east-1): eight tests, listed with cost in
  [`signals/lifecycle.md`](signals/lifecycle.md) §3. Not run.

## 9. How rolling updates will consume this engine (next stage)

`AutoScalingRollingUpdate.WaitOnResourceSignals` + `PauseTime` would reuse the handle and the counting
rules, not fork them:

- **A new handle generation per update.** The handle's URL sits in the launch template's user data,
  so a new URL is itself a template change and starts the refresh. The bridge must derive
  `generation` from the update's roll triggers *excluding* user data, or it builds a cycle (URL →
  user data → trigger hash → generation → URL).
- **`not_before` = the refresh's start**, so signals from the previous fleet do not count. Today
  `not_before` comes only from `target`; the rolling-update caller needs an explicit `NotBefore` on
  `waitRequest` (a small addition).
- **Per-instance verdicts, not one count.** The refresh gates on an `EC2_INSTANCE_LAUNCHING`
  lifecycle hook (RFC 009 §7), so the caller must react to each instance's signal
  (`CompleteLifecycleAction` with `CONTINUE` or `ABANDON`). The engine reads versions inside `Wait`
  only; exposing the per-version reader (`consume`) as an iterator is the refactor this needs.
  `UniqueId` defaults to the instance id [code], which is what a hook needs.
- **Expiry.** A refresh can outlast the URL: the handle should be signed with credentials that last
  at least `PauseTime` × batches, and the pre-check should compare against the refresh `timeout`.

Nothing in this implementation blocks that work beyond those two engine changes (explicit
`NotBefore`, an exported per-version reader). `MinActiveInstancesPercent` (open tracking item 2)
stays out of scope.
