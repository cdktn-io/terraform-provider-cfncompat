# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Purpose

`cfncompat` is a Terraform provider (built on the [Terraform Plugin Framework](https://github.com/hashicorp/terraform-plugin-framework)) that gives [CDK Terrain](https://github.com/open-constructs/cdk-terrain) a way to translate CloudFormation semantics into Terraform/OpenTofu that has no native equivalent:

- CloudFormation **intrinsic functions** (`Fn::Cidr`, `Fn::Join`, `Fn::Select`, `Fn::FindInMap`, `Fn::Base64`) → exposed as **provider-defined functions** (`provider::cfncompat::*`).
- CloudFormation **deployment-model capabilities** (`CustomResource` with pre-signed S3 URLs and Lambda-backed lifecycle polling; the `AutoScalingRollingUpdate`/`AutoScalingInstanceRefresh` update policies as EC2 Auto Scaling instance refreshes; `WaitCondition`/`CreationPolicy` signals from the stock `cfn-signal` to a pre-signed S3 URL) → exposed as **resources** (`cfncompat_custom_resource`, `cfncompat_autoscaling_update_policy`, `cfncompat_wait_condition_handle`, `cfncompat_wait_condition`).
- CloudFormation **environment values** (`AWS::*` pseudo parameters, `Fn::GetAZs`) and **deploy-time reads** (`AWS::SSM::Parameter::Value<...>`, the three `{{resolve:...}}` dynamic references) → exposed as **data sources** (`cfncompat_pseudo_parameters`, `cfncompat_availability_zones`, `cfncompat_ssm_parameter_value`, `cfncompat_ssm_parameter_list_value`, `cfncompat_ssm_secure_parameter_value`, `cfncompat_secretsmanager_secret_value`), since they need AWS API access and so cannot be provider-defined functions.

Status: early development, but every RFC'd surface is implemented. `internal/provider/provider.go` registers four resources (`cfncompat_custom_resource`; `cfncompat_autoscaling_update_policy`, verified on AWS on 2026-12-03 and 2026-12-04, though awscc cannot update an Auto Scaling group today because the Cloud Control handler refuses the patch, see `RFCs/update-policy/live-test-results.md`; and the RFC 008 pair `cfncompat_wait_condition_handle` / `cfncompat_wait_condition`, verified on the emulator with the real `cfn-signal` and on AWS on 2026-12-06 by all eight acceptance tests on Terraform, not OpenTofu, see `RFCs/signals/lifecycle.md` §3-4), six data sources (`cfncompat_pseudo_parameters`, `cfncompat_availability_zones`, and the four dynamic-reference ones), and 19 `provider::cfncompat::*` functions — the 17 intrinsics plus `parse_dynamic_reference`/`is_dynamic_reference`. `EphemeralResources()` and `Actions()` still return `nil`, and nothing is stubbed out or half-wired.

Repo lives at `github.com/cdktn-io/terraform-provider-cfncompat`. The public Terraform Registry namespace for a provider always matches the GitHub account/org that owns the repo (there's no way to decouple them), so this publishes as `registry.terraform.io/cdktn-io/cfncompat` — the `cdktn` HCP Terraform organization manages that `cdktn-io` public namespace, but does not rename it.

## Architecture

- `main.go` — plugin entrypoint. Serves the provider at address `registry.terraform.io/cdktn-io/cfncompat` via `providerserver.Serve`. Supports `-debug` for delve-based debugging.
- `internal/provider/provider.go` — the `CfncompatProvider` type and its Plugin Framework interface implementations (`Metadata`, `Schema`, `Configure`, `Resources`, `DataSources`, `Functions`, `EphemeralResources`, `Actions`). This is the wiring point: every new resource/function/data source must be registered in its corresponding method here.
- `internal/provider/function_*.go`, `resource_*.go`, `data_source_*.go` — one file per provider-defined function, resource, and data source, each with a `*_test.go` beside it, and each registered in the matching `provider.go` method. Anything that talks to AWS takes its client as a **narrow interface** declared in the same file (`callerIdentityGetter`, `availabilityZonesAPI`, `ssmParameterGetter`, the custom-resource engine's Lambda/SNS/S3 interfaces, the update policy's `asgRefreshAPI`/`launchTemplateVersionsAPI`, the signal engine's `signalStore`/`signalTargetAPI`) so the unit tests drive the logic with fakes and need no AWS.
- Shared, non-registered helper files sit beside them: `region_facts.go` (offline partition / URL-suffix table), `ssm_parameter_read.go` (the GetParameter call, CloudFormation-shaped error mapping, hand-rolled validators and `Configure` unwrapping shared by the four dynamic-reference data sources), `ssm_value_types.go` (the `AWS::SSM::Parameter::Value<...>` inner-type table and its AWS-side existence checks), `dynamic_reference.go` (the `{{resolve:...}}` grammar shared by the two dynamic-reference functions), and the update policy's `autoscaling_refresh_preferences.go` (the pure RollingUpdate translation and InstanceRefresh defaults) and `autoscaling_update_policy_engine.go` (the refresh, polling and interrupt logic), and `signal_engine.go` (handle presigning, signal counting and the version purge behind both wait-condition resources).
- `internal/provider/provider_test.go` — defines `testAccProtoV6ProviderFactories`, the shared provider factory acceptance tests use to spin up a `tfprotov6.ProviderServer` in-process.
- `tools/tools.go` (separate module, build-tag `generate`) — pins the generator binaries (`hashicorp/copywrite`, `hashicorp/terraform-plugin-docs/cmd/tfplugindocs`) used by `make generate`. `go:generate` directives here drive: copyright header insertion, `terraform fmt` on `examples/`, and `tfplugindocs` doc generation into `docs/`.
- `examples/{provider,resources,data-sources,functions}/` — example HCL used both as documentation and as the source `tfplugindocs` formats and embeds into `docs/`. Each resource/data source/function has its own directory (`examples/data-sources/cfncompat_pseudo_parameters/data-source.tf`, `examples/functions/join/function.tf`, ...); the file names are fixed by tfplugindocs' conventions.
- `templates/guides/*.md.tmpl` — the user guides; `make generate` renders them to `docs/guides/`. Every other page uses tfplugindocs' built-in templates.

## Commands

```shell
make build       # go build -v ./...
make install     # build + go install -v ./...
make fmt         # gofmt -s -w -e .
make lint        # golangci-lint run
make generate    # regenerate copyright headers, fmt examples/, regenerate docs/ (cd tools; go generate ./...)
make test        # go test -v -cover -timeout=120s -parallel=10 ./...
make testacc     # TF_ACC=1 go test -v -cover -timeout 120m ./...   (acceptance tests against real Terraform CLI)
```

Acceptance tests that call **real AWS** are opt-in on top of `TF_ACC`, so that CI (which runs the acceptance suite with `TF_ACC=1` and no credentials) skips them:

```shell
CFNCOMPAT_TEST_AWS=1                # read-only data sources: pseudo_parameters, availability_zones, ssm_parameter_value/_list_value (STS/EC2/SSM);
                                    # also TestAccAutoscalingUpdatePolicy_*, which LAUNCH t4g instances and one CloudWatch alarm (needs -timeout 3h),
                                    # and TestAccWaitCondition*, which create S3 buckets and t4g instances (needs -timeout 2h)
TF_ACC_TERRAFORM_PATH=$(which tofu) TF_ACC_PROVIDER_HOST=registry.opentofu.org  # run the acceptance tests on OpenTofu
CFNCOMPAT_TEST_SSM_SECURE_NAME=...  # TestAccSsmSecureParameterValueDataSource: an existing SecureString parameter
CFNCOMPAT_TEST_SECRET_ID=...        # TestAccSecretsManagerSecretValueDataSource: an existing JSON secret with a "password" key
CFNCOMPAT_TEST_LAMBDA_ARN=...       # TestAccCustomResource: a deployed CFN custom-resource handler
CFNCOMPAT_TEST_RESPONSE_BUCKET=...  # TestAccCustomResource: the bucket its pre-signed ResponseURL points at
```

Credentials come from the environment as usual (e.g. `aws-vault exec`). `CFNCOMPAT_TEST_EMULATOR=1` runs the update policy's emulator plumbing test (Docker and the `aws-emulator:1.0.1029` image, which is maintainer-local and not distributed, so the test skips elsewhere; wire shape and polling only, no AWS), and the signal emulator tests; `CFNCOMPAT_TEST_CFN_BOOTSTRAP=<path to aws-cfn-bootstrap-py3-latest.tar.gz>` makes `TestEmulatorWaitConditionSignals` send its signals with the real `cfn-signal` in a `python:3.13-slim` container (otherwise the same bytes are sent from Go), and `TF_ACC=1` adds a Terraform/OpenTofu CLI run against the emulator (`TestAccEmulatorWaitCondition`), whose signals always come from Go, never from the real `cfn-signal`. The terratest end-to-end suite under `integ/` has its own gate, `CFNCOMPAT_E2E_AWS=1`.

Run a single test:

```shell
go test -v -run TestName ./internal/provider/
TF_ACC=1 go test -v -run TestAccName ./internal/provider/   # acceptance test
```

`make generate` requires a `terraform` binary on `PATH` (used unwrapped, i.e. `terraform_wrapper: false` in CI) — it's needed to `terraform fmt` the `examples/` directory.

## Conventions

- `terraform-plugin-framework-validators` is deliberately not a dependency: schema validators are hand-rolled (`pseudoParametersStackNameValidator`, `stringNotEmptyValidator`, `stringOneOfValidator`, `int64AtLeastValidator`, the update policy's `int64BetweenValidator`, `asgStringOneOfValidator`, `listStringOneOfValidator`, and the wait condition's `signalHandleIDValidator`).
- `golangci-lint` (`.golangci.yml`) denies importing anything from `terraform-plugin-sdk/v2` (including its `acctest`, `resource`, `terraform` subpackages) — this provider is Plugin Framework only, never the older SDKv2.
- CI (`.github/workflows/test.yml`) has a `generate` job that fails the build if `make generate` produces a diff — always run `make generate` and commit the result after adding/changing resources, functions, or `examples/`.
- Acceptance tests are gated by `TF_ACC=1` and run against a matrix of real Terraform CLI versions in CI; unit tests (`make test`) do not require Terraform installed.
