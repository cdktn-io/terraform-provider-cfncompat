# RFC 008 details: how rolling updates will consume the signal engine

Companion to [`../008-resource-signal-polyfill.md`](../008-resource-signal-polyfill.md) §9 (next stage,
not implemented).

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
