# RFC 008 details: facts and sources

Companion to [`../008-resource-signal-polyfill.md`](../008-resource-signal-polyfill.md). Every fact
the implementation relies on, with its source. Collected 2026-12-05.

## 1. `cfn-signal` (wait-condition-handle mode)

Source: AWS's public distribution `https://s3.amazonaws.com/cloudformation-examples/aws-cfn-bootstrap-py3-latest.tar.gz`,
downloaded 2026-12-05, SHA-256 `42a794377bedba5bbd222e3934bdfd3a52c0f27709e16dbe0d203f4aa47cea5b`,
unpacking to `aws-cfn-bootstrap-2.0` (newest `CHANGELOG.txt` entry: 2.0-42, 2026-10-02). Line
numbers are of `bin/cfn-signal` unless another file is named.

| Fact | Source |
|---|---|
| A positional argument selects wait-condition-handle mode; giving it together with `--resource` is an error ("Cannot specify both ...") | lines 189-198 |
| Method `PUT`, body `json.dumps({"Status", "Reason", "Data", "UniqueId"})` (Python's default separators, so `{"Status": "SUCCESS", "Reason": "", ...}`), header `Content-Type: ""`, TLS verification on, 60 s request timeout | `send()` lines 118-126, `signal_wch()` 133-136; `cfnbootstrap/util.py:44` |
| `-e N`: any non-zero N is FAILURE. `-e 0` does **not** force SUCCESS: the code then falls through to `-s`, so `-e 0 -s false` is FAILURE. The AWS page says `--success` is ignored when `-e` is given; the source disagrees for exit code 0 | lines 68-73; [cfn-signal options](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/cfn-signal.html) |
| `-s true|false` (default `true`) | lines 39-41 |
| `-r`: default `""`; a FAILURE with no reason sends `"Configuration failed."` | lines 48-49, 130-131 |
| `-d`: default `""`, sent as the `Data` string | lines 50-51 |
| `-i`: default the EC2 instance id from IMDS (IMDSv2 token, 10 tries with backoff), else `socket.getfqdn()`. The default is computed when the script loads, even when `-i` is given, so off EC2 the helper spends about a minute retrying IMDS before it signals (observed: 85 s in a container with no IMDS) | lines 31-33, 42-43; `util.py:335-347`, `util.py:179-242` |
| URL check: the argument must match `https?://.*`, otherwise it is base64-decoded and must match then. **No host check, no CloudFormation-specific check**: any HTTP(S) URL is accepted, so a presigned URL for any bucket works | lines 138-152 |
| Retries: up to 5 tries with exponential backoff (random up to min(20 s, 2^i − 1)); HTTP 503 retried indefinitely; other 4xx except 404/408 are terminal; 5xx, 404, 408, connection, TLS and timeout errors retried; each try also has a 60 s watchdog thread | `util.py:55-71`, `util.py:179-270` |
| **No CloudFormation call, no credentials** in this mode: `signal_wch` calls neither `get_creds_or_die` nor `CloudFormationClient`; only `signal_resource` (the `--stack/--resource` path) does | lines 129-160 vs 163-186 |
| HTTP stack since 2.0-40: `cfnbootstrap.http` over the OS's TLS; trust from `CA_OVERRIDE` or `/etc/cfn/ca-override.pem`, then the system bundle (the emulator test uses `CA_OVERRIDE`) | `CHANGELOG.txt` 2.0-40; `cfnbootstrap/http/_certs.py` |
| No proxy from the environment: proxies come only from `--http-proxy`/`--https-proxy` | `cfnbootstrap/http/_proxy.py:select_proxy_url` |

The other project's finding (unsigned `--stack/--resource` signals are answered only for
CloudFormation's own stacks) matches the AWS note that "if no credentials are specified,
CloudFormation checks for stack membership" ([cfn-signal](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/cfn-signal.html)).
It concerns only the path above that this design never uses.

## 2. Amazon S3

| Fact | Source |
|---|---|
| SDK and CLI presigned URLs last at most 7 days | [Presigned URLs, expiration](https://docs.aws.amazon.com/AmazonS3/latest/userguide/using-presigned-url.html#PresignedUrl-Expiration) |
| "If you created a presigned URL by using a temporary token, then the URL expires when the token expires ... even if the URL was created with a later expiration time." Role sessions: when the session ends; instance profiles: about 6 hours; STS: the credentials' lifetime | same page, "Who can create a presigned URL" and FAQ |
| A presigned URL acts with the signer's permissions, checked at request time; it is a bearer token | same page, "Limiting presigned URL capabilities" |
| A presigned URL can be used repeatedly until it expires; a PUT to an existing key replaces the object (with versioning, adds a version) | same page, introduction |
| `ListObjectVersions` lists versions "in the order that they were stored, returning the most recently stored object first", up to 1000 keys per page, continued with `NextKeyMarker`/`NextVersionIdMarker`; delete markers are listed as `DeleteMarker` entries; `Prefix` matches every key that starts with it | [ListObjectVersions](https://docs.aws.amazon.com/AmazonS3/latest/API/API_ListObjectVersions.html) |
| `GetBucketVersioning` returns `Enabled`, `Suspended`, or no status for a bucket that never had versioning | [GetBucketVersioning](https://docs.aws.amazon.com/AmazonS3/latest/API/API_GetBucketVersioning.html) |
| A presign without `Content-Type` leaves it unsigned, so the empty `Content-Type` that `cfn-signal` sends is accepted | [emulator]; same presign shape as `cfncompat_custom_resource`'s `ResponseURL`, which CDK handlers PUT with an empty `Content-Type` |
| Four PUTs to one key kept four versions, listed newest first; delete-by-version removed versions and a delete marker, and the bucket then deleted | [emulator], `TestEmulatorWaitConditionSignals` |

## 3. CloudFormation semantics reproduced

| Fact | Source |
|---|---|
| `Count`: success signals required; default 1 | [CreationPolicy](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-attribute-creationpolicy.html); [WaitCondition](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-cloudformation-waitcondition.html) |
| WaitCondition `Timeout`: seconds, at most 43200 (12 h), "minimum-bound": it fires no sooner than specified | [WaitCondition](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-cloudformation-waitcondition.html) |
| CreationPolicy `Timeout`: ISO 8601, default `PT5M`, at most 12 hours; it starts after the resource stabilizes | [CreationPolicy](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-attribute-creationpolicy.html) |
| A creation policy applies only when CloudFormation creates the resource | same page |
| Signals with a repeated `UniqueId` are "a retransmission of the previously sent signal ... and ignore[d]" | [Wait conditions](https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/using-cfn-waitcondition.html) |
| "A failure signal causes CloudFormation to immediately fail the stack creation or update"; `UniqueId` is 1-64 characters, the instance id for EC2 and Auto Scaling | [SignalResource](https://docs.aws.amazon.com/AWSCloudFormation/latest/APIReference/API_SignalResource.html) |
| Signal body: `Status` (`SUCCESS`/`FAILURE`), `UniqueId`, `Data`, `Reason`; sent with `PUT` and an empty or absent `Content-Type` | [Wait conditions](https://docs.aws.amazon.com/AWSCloudFormation/latest/UserGuide/using-cfn-waitcondition.html) |
| `Fn::GetAtt <WaitCondition>.Data` returns `{"Signal1":"Application has completed configuration."}`: `UniqueId` → `Data` | same page, "Accessing signal data" |
| The handle's URL is shown as the handle's physical id | same page |
| `MinSuccessfulInstancesPercent`: 0-100, default 100, "rounds to the nearest tenth of a percent"; 5 instances at 50 need 3; an instance that does not signal within `Timeout` counts as not created | [CreationPolicy](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-attribute-creationpolicy.html) |
| WaitCondition `Count`, `Handle`, `Timeout`: "Updates aren't supported", update behaviour "No interruption" | [WaitCondition](https://docs.aws.amazon.com/AWSCloudFormation/latest/TemplateReference/aws-resource-cloudformation-waitcondition.html) |
| Not documented anywhere found: a size limit for signals, and what CloudFormation does with a malformed one | searched the pages above |

## 4. What the emulator can and cannot show

`aws-emulator:1.0.1029` (maintainer-local) checks SigV4 signatures, so the presigned URL must reach
it at the host and port it was signed for. The emulator listens inside the container on the same
port it publishes (`EMULATOR_DATA_PORT`), and the helper container shares its network namespace, so
`https://127.0.0.1:<port>` means the same thing on the host and in the helper. The helper is given
`NET_ADMIN` only to add `169.254.169.254` to its loopback for a fake IMDS. Everything the emulator
shows is wire shape: S3's real versioning, expiry enforcement and eventual consistency are not
tested by it.
