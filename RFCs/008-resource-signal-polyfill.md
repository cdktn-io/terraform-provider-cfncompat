# RFC 008: Resource-Signal and Wait-Condition Polyfill (`cfncompat_wait_condition_handle`, `cfncompat_wait_condition`)

|  |  |
|---|---|
| **Status:** | Implemented (v1). Verified on the local AWS emulator with the real `cfn-signal` (2026-12-05) and through Terraform 1.17.0 and OpenTofu 1.13.2 against the emulator. All eight real-AWS acceptance tests pass on Terraform 1.17.0, us-east-1 (2026-12-06, one at a time; not on OpenTofu) |
| **Companion:** | `005-custom-resource-polyfill.md` (presigned S3 transport, lenient Configure), `009-update-policy-rolling-update.md` (the sibling that will consume this engine, §9) |
| **Details:** | [`signals/evidence.md`](signals/evidence.md): the facts and their sources, including the `cfn-signal` source; [`signals/lifecycle.md`](signals/lifecycle.md): lifecycle against CloudFormation, the tests, the real-AWS results and what is not verified; [`signals/rolling-updates.md`](signals/rolling-updates.md): the next stage |
| **Supersedes:** | RFC 002 §7.1's SQS blueprint (`tconsaws_signal`) and the README's planned `cfncompat_signal` |

Tags: **[code]** verified in this repository or the `cfn-signal` source, **[cited]** AWS documentation
(links in the evidence file), **[emulator]** shown on the local emulator, **[aws]** asserted by a
real-AWS acceptance test, **[reading]** an interpretation not yet tested on AWS.

## 1. Decision

Two ordinary resources reproduce CloudFormation's signal protocol on Terraform and OpenTofu:

1. **`cfncompat_wait_condition_handle`** (`AWS::CloudFormation::WaitConditionHandle`) presigns an S3
   PUT URL for one key, `<key_prefix>cfncompat/signals/<uuid>/until-<expiry>`, in a **versioned** bucket. A real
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
| The wait compares the URL's recorded expiry with its timeout and errors **before** waiting, naming both times; the check is on the URL, not on current credentials | the expiry recorded in the handle's key, read from `handle_id`; `Wait` pre-check |
| `MinSuccessfulInstancesPercent` is in v1. AWS documents rounding. The provider design defines failure tolerance | `target.min_successful_instances_percent`. See [§5](#5-minsuccessfulinstancespercent-compared-with-cloudformation-for-two-cases) for the rule and two CloudFormation comparisons |
| cfn-init metadata hosting is not in the provider (inline only, a bridge concern) | nothing here |

## 3. Schema as implemented

```hcl
resource "cfncompat_wait_condition_handle" "web" {
  bucket     = aws_s3_bucket.signals.id  # optional; default provider signal_bucket. Replaces
  key_prefix = "MyStack/Web/"            # optional. Replaces
  generation = sha256(jsonencode([...])) # optional; any change mints a new URL. Replaces
  expires_in = 604800                    # optional, 1-604800 s, default 7 days (SigV4 maximum). Replaces
  # computed: id = "<bucket>/<key>", key (ends /until-<expires_at as 20060102T150405Z>),
  #           url (Sensitive), expires_at (RFC 3339)
}

resource "cfncompat_wait_condition" "web" {
  handle_id         = cfncompat_wait_condition_handle.web.id         # Replaces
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
2. The handle's id is `<bucket>/<key>` rather than a bare UUID, and the key ends in the URL's
   expiry. A resource cannot read another resource's state, and the wait needs the bucket, the key
   and the expiry (the pre-check ruling). The URL signs the key, so a hand-edited expiry names a key
   no signal reaches and cannot skip the check.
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
  recorded `expires_at` is the earlier of `now + expires_in` (now taken before signing) and those
  credentials' expiry, rounded down to the second and written into the key; a warning says so when
  the credentials cut it short. A presigned URL is bound to its signing session [cited].
- **Handle Read** keeps state and warns once `expires_at` has passed. **Handle Delete** lists every
  version and delete marker of exactly the key and deletes each by version id; a missing bucket
  counts as done. The bucket can then be deleted [emulator] [aws].
- **Wait Create.** (1) Error if the expiry in `handle_id` is before `now + timeout`, naming both times. (2)
  `not_before` = the instance's `LaunchTime` or the group's `CreatedTime`, retried for up to two minutes
  while EC2 or Auto Scaling does not list the target yet; zero without a target. (3) Every 2 s plus up
  to 20% jitter: `ListObjectVersions(Prefix=key)`, keep exactly the key, drop delete markers, already
  read versions and versions older than `not_before`; order the rest oldest first (S3 lists newest
  first [cited], so equal timestamps keep arrival order); read each new version. A body over 4096
  bytes, invalid JSON, a `Status` other than `SUCCESS`/`FAILURE`, or a `UniqueId` outside 1-64
  characters [cited] is ignored with a warning. The first signal per `UniqueId` counts [cited]. (4)
  After **each** counted signal, in arrival order: succeed at `required` successes; fail when failures
  exceed `signal_count - required`. If a FAILURE crosses that limit, a later SUCCESS cannot rescue
  the wait even in the same poll. Fail at the timeout with "received s of N". On Ctrl-C return the
  context error. S3 errors back off up to 30 s; `AccessDenied`, `NoSuchBucket`, `ExpiredToken`,
  `InvalidAccessKeyId`, `SignatureDoesNotMatch` and `AllAccessDisabled` fail at once.
- **Wait Create on failure writes no state**, as a failed custom-resource Create does. **Update**
  rewrites state only and carries `data`, `success_count` and `unique_ids` over. **Read** and
  **Delete** are no-ops.

## 5. `MinSuccessfulInstancesPercent` (compared with CloudFormation for two cases)

The docs: "CloudFormation rounds to the nearest tenth of a percent. For example, if you create five
instances with a minimum successful percentage of 50, three instances must signal success" [cited].
Implemented reading: `required` is the smallest k whose share `k / signal_count`, rounded half up to a
tenth of a percent, is at least the percentage. That gives 3 for 5 at 50, as the docs do. A plain
ceiling of `signal_count × pct / 100` agrees except where the share falls within 0.05 points below
the target (2001 at 50: 1000 here, 1001 by the ceiling); the unit tests pin both cases.

Failure interaction, **from the binding design, not from AWS documentation**: a FAILURE ends the
wait only once `failures > signal_count - required`, so success is impossible; at 100% that is the
first FAILURE, as for an instance. The CreationPolicy page says the opposite for `Count`: "If the
resource receives a failure signal ... the resource creation fails"; its percentage paragraph does
not mention failure signals; `SignalResource` says "A failure signal causes CloudFormation to
immediately fail" [cited]. No AWS page found supports the tolerance. On real AWS the provider
behaves as designed: `TestAccWaitCondition_autoScalingGroupPercent` (Count 2 at 50%, one FAILURE
stored before one SUCCESS) succeeds and `..._FullPercentFails` (100%) fails on the FAILURE [aws].
CloudFormation did the same in two comparison stacks on 2026-12-06 (lifecycle.md §3a) [aws]: with
Count 2 at 50% on a group of 2 it logged the FAILURE, kept waiting, and completed on the SUCCESS;
with Count 1 at 50% on a group of 4 it completed on one SUCCESS, so the percentage is not taken of
the group's size. Not compared: FAILUREs beyond the tolerance, and a Count equal to a larger group
(lifecycle.md §4). At 0%, `required` is 0 and the wait completes with no signal [reading].

## 6. Divergences from CloudFormation

1. **No rollback.** Exceeding the failure allowance or timing out fails the apply and writes no wait state, but the target
   stays; CloudFormation deletes it. The error names the target and suggests `-replace`.
2. **Re-apply counts old signals.** The wait replays signals since the target's launch in order.
   A late SUCCESS can satisfy a timed-out wait. With unchanged inputs, failures that exceeded the
   allowance end the wait again before a later SUCCESS can count.
3. **The URL expires with its signing session**, so a short CI session gives a short window. The
   wait refuses to start rather than wait for signals that S3 would refuse.
4. **Signals land in your bucket.** The instance needs a route to S3 (NAT or a gateway endpoint),
   as for CloudFormation's own handle URLs; `--stack` mode would reach the CloudFormation endpoint.
5. **Malformed or oversized signals are ignored with a warning.** CloudFormation's handling is not
   documented; the 4096-byte cap is the custom-resource response limit [reading].
6. **`data` holds the counted SUCCESS signals only.** A `UniqueId` outside 1-64 characters (the
   `SignalResource` constraint [cited]) is ignored with a warning rather than refused at the PUT.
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
  FAILURE short-circuit, including a FAILURE before the last needed SUCCESS in one poll; `UniqueId`
  length; percentage maths and its edge cases; failures tolerated by a percentage;
  timeout; `not_before` for instances and groups; target lookup retries; oversize, malformed and
  unknown-status bodies; the URL-expiry error text with both times; versioning refusal; Delete of
  versions and markers; cancellation; transient and fatal S3 errors; state-only Update; replacement
  rules, checked by running each plan modifier; the URL kept by Read and Update; the expiry read
  from `handle_id`; no state on failure.
- **CLI without AWS** (`TF_ACC=1`): plan-time validation (timeout 1-43200, `signal_count` ≥ 1,
  percent 0-100 and groups only, target type, handle id with its expiry, `expires_in`), passing on
  Terraform 1.17.0 and OpenTofu 1.13.2.
- **Emulator** (`CFNCOMPAT_TEST_EMULATOR=1`): real `cfn-signal` 2.0 in a `python:3.13-slim`
  container (`CFNCOMPAT_TEST_CFN_BOOTSTRAP`), with a fake IMDS for its default `UniqueId`: one success
  sent while waiting, `Count` 3 with a duplicate `UniqueId` on one key (four versions kept), two
  the first FAILURE deciding before a later SUCCESS, the purge and bucket deletion, the versioning
  refusal. With `TF_ACC=1` both resources also run through each CLI against the emulator, with
  signals sent from Go (never the real `cfn-signal`): the URL unchanged after update and refresh, and
  a failed wait planned again as a create. Emulator results are wire shape, not AWS fidelity.
- **Real AWS** (`TF_ACC=1 CFNCOMPAT_TEST_AWS=1`, us-east-1): eight tests, all passing on 2026-12-06
  on Terraform 1.17.0, one at a time, nothing left in the account; asserts versus results and what
  stays open in [`signals/lifecycle.md`](signals/lifecycle.md) §3 and §4.

## 9. How rolling updates will consume this engine (next stage)

Moved to [`signals/rolling-updates.md`](signals/rolling-updates.md): a new handle generation per
update, `not_before` at the refresh's start, per-instance verdicts, and the expiry budget.
