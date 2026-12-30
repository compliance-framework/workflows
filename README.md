# workflows

Shared CI and release automation for the compliance-framework (CCF) repos.

## Purpose

This repo is the single home for:

- **Reusable GitHub Actions workflows** (`on: workflow_call`) that every CCF repo calls for CI and
  releases, so the rules live in one place instead of being copied into each repo.
- **Go tools** that drive releases across repos: `ccf-bump` (dependency bumps), `train` (the
  release train), `plugin-probe` and `repo-settings` (see [Repo settings](#repo-settings)).
  Later tasks add the others.
- **The repo manifest** (`repos.yaml`), which lists the repos these workflows and tools act on,
  with each repo's kind and dependencies.

The plan for this work lives in `local-dev/docs/release-automation/`.

## Layout

| Path | What |
| --- | --- |
| `repos.yaml` | Manifest of the product repos: `name`, `kind`, `depends_on`, `release`, `charts`, `batch`, `skip_probe`, `private`, plus top-level `holidays`, `include_patterns` and `exclude`. |
| `internal/manifest` | Loads and validates a manifest; `Stages()` (release order) and `NextWorkingWeekday()`. |
| `internal/slackkit` | The Block Kit message kit for the Slack messages: blocks, the status bar, and a client that posts, replies and edits in place ([docs/slack.md](docs/slack.md)). |
| `internal/notify` | The CI incident rules (which runs, incident key, transitions), the incident and needs-human cards, and a plain-text Slack client on `internal/slackkit` ([docs/notify.md](docs/notify.md)). |
| `internal/ciworkflows` | Tests that run the CI workflows' shell steps locally against fixtures. |
| `internal/reposettings` | The desired repo settings and rulesets, the current-vs-desired diff, and the GitHub client [`repo-settings.yml`](#repo-settings) uses. |
| `internal/imagescan` | The image scan: the Dockerfile parser, osv-scanner and the runtime check, and the Renovate rules that fix what a newer base image fixes ([docs/image-scan.md](docs/image-scan.md)). |
| `internal/release` | The release rules: the release-please PR checks, the next release-candidate tag, the preview tags, the release tags and the chart a helm release tag is for. |
| `cmd/` | Go tools. `cmd/manifest` validates a manifest and prints its stages; `cmd/notify` is the logic behind `notify-failure.yml`; `cmd/release` runs the `internal/release` rules for the release workflows (`release build-version` also gives `ci-image.yml` its `VERSION` build arg); `cmd/repo-settings` syncs repo settings; `cmd/policy-bundle` packs a policy repo's bundle ([docs/policy-bundle.md](docs/policy-bundle.md)); `cmd/image-scan` scans the container images for `renovate.yml` (`image-scan scan`) and checks a locally built image for `ci-image.yml` (`image-scan check`, after `image-scan final-stages` picks the stages it builds without the layer cache). |
| `.github/workflows/` | This repo's own CI (`ci.yml`) and release (`self-release.yml`), and the reusable workflows (`ci-common.yml`, `notify-failure.yml`, the `ci-<kind>.yml` kind CI workflows, `ci-image.yml`, the built images' vulnerability check that the Go service, ui and action CI workflows call, and the [release workflows](#release-workflows)). |
| `release-please/defaults.json` | The release-please settings every repo's `release-please-config.json` copies. |
| `.golangci.yml`, `.regal/config.yaml` | Shared lint base configs, used by the CI workflows when the calling repo has none. |

### The manifest

```yaml
holidays: ["2026-12-25", "2027-01-01"]   # ISO dates that are not working days
active_batches: []                       # plugin/policy batches the tools act on (docs/manifest.md)
include_patterns: ["plugin-*"]           # repo name globs the org coverage check uses
exclude: [plugin-aws]                    # repo names the globs must not pick up
repos:
  - name: agent
    kind: go-service          # go-service | go-plugin | go-lib | policies | ui | helm | action | workflows
    depends_on: [api, gooci]  # repos that release before this one
    release: true             # required; whether the release tooling acts on it (repo-settings manages every active or private repo)
  - name: helm-charts
    kind: helm
    depends_on: [api, ui, agent]
    release: true
    charts: [ccf-agent, ccf-app]  # helm repos only
  - name: effector-slack-notify
    kind: go-plugin
    depends_on: [agent]
    release: true
    batch: 4
    skip_probe: true          # go-plugin and policies only: the train gate doesn't probe it (plugin-probe can't load it)
  - name: some-private-repo
    private: true             # private on GitHub: only repo-settings acts on it; no other field but release: false
    release: false
```

Loading rejects unknown fields and kinds, duplicate names, missing `release` values,
dependencies on unknown repos, cycles, and a non-helm repo depending on a helm repo. At most one
repo is of kind `workflows` (this repo, the source of the shared-workflow pins ccf-bump moves); it
needs `release: false`, has no `depends_on`, and no repo depends on it.

Every listed repo is public, unless its entry says `private: true`. A private entry has only a
`name` and `release: false`: no `kind`, `depends_on`, `batch`, `charts` or `skip_probe`, and no repo
depends on it. Only [repo-settings](#repo-settings) acts on it
([docs/manifest.md](docs/manifest.md#private-repos)).

Plugin and policy repos carry a `batch` (1 or more); the tools act on them only once their batch
is in `active_batches`, and `go run ./cmd/manifest --org compliance-framework` checks the manifest
against the organisation's repos (in an advisory CI job that doesn't gate merges). Batches,
activation and the coverage check: [docs/manifest.md](docs/manifest.md).

`Stages()` groups the active repos with `release: true` into release stages. Every repo's dependencies are in earlier stages,
and each stage is sorted by name. Repos of kind `helm` always release last, after every
non-helm repo, because the charts pin the versions of everything else. For `repos.yaml`:

```console
$ go run ./cmd/manifest
stage 1: api gooci
stage 2: agent ui
stage 3: agent-action
stage 4: helm-charts
```

`NextWorkingWeekday(date)` returns `date` if it is a working weekday, and otherwise the next day
that is neither a weekend nor a manifest holiday (2027-01-01 becomes 2027-01-04).

The workflows that read a manifest (Renovate, ccf-bump, the train, repo-settings, plugin health, the
attention digest and the vulnerability summary) read `repos.yaml`; they have no `manifest` input.
The tools take `--manifest` (default `repos.yaml`), which their tests point at fixtures such as
`internal/manifest/testdata/mock.yaml`. There is no mock test bed: changes are verified by dry runs
and unit tests.

## How repos consume the workflows

A repo calls a reusable workflow from a thin workflow of its own, pinned to the commit SHA of a
release of this repo with the version in a comment, as third-party actions are:

```yaml
# .github/workflows/ci.yml in a consuming repo
name: ci
on:
  pull_request:
    # closed: notify marks the PR's Slack cards handled; the CI jobs skip on a closed PR.
    types: [opened, edited, synchronize, reopened, labeled, unlabeled, closed]
  push:
    branches: [main]
permissions:
  contents: read
jobs:
  ci:
    uses: compliance-framework/workflows/.github/workflows/ci-go-service.yml@<sha> # vX.Y.Z (calls ci-common.yml)
    permissions:
      actions: read
      contents: read
      pull-requests: read
      security-events: write
    secrets: inherit
  notify:
    needs: [ci]
    if: always()
    uses: compliance-framework/workflows/.github/workflows/notify-failure.yml@<sha> # vX.Y.Z
    with:
      needs: ${{ toJSON(needs) }}
    permissions:
      contents: read
    secrets: inherit
```

Each `kind` gets its own CI workflow (`ci-<kind>.yml`, see [Kind CI workflows](#kind-ci-workflows)),
plus release workflows later. Consumers pin `@<sha> # vX.Y.Z`, the commit a release tag points at, never
`@main` or a tag: a SHA can't move under the caller, and each update is a reviewable
[ccf-bump](docs/ccf-bump.md) PR; this repo's tags never move.
The `permissions` above are the ones `ci-common.yml` and `notify-failure.yml` need (see
below).

## Reusable workflows

### `ci-common.yml`

The checks every repo runs, whatever its kind; the kind-specific CI workflows call it.

| Job | Events | What |
| --- | --- | --- |
| `pr-title` | `pull_request` | [`amannn/action-semantic-pull-request`](https://github.com/amannn/action-semantic-pull-request): the title is a conventional commit (`feat`, `fix`, `docs`, `style`, `refactor`, `perf`, `test`, `build`, `ci`, `chore`, `revert`). |
| `vulns` | `pull_request` | osv-scanner's reusable PR workflow, nested as a job: it scans the base branch and the PR head, and fails only on vulnerabilities the PR adds. Findings show as annotations and, except for PRs from forks, in code scanning. |
| `actionlint` | all | [actionlint](https://github.com/rhysd/actionlint) at the version pinned there, with the caller's `.github/actionlint.yaml` if any. |

No inputs or secrets. A called workflow gets only the token permissions its caller grants,
and the nested osv-scanner job asks for `security-events: write`, so the calling job must
grant `actions: read`, `contents: read`, `pull-requests: read` and `security-events: write`
(see the example). To re-check edited titles, the caller also listens for `edited`.

### `notify-failure.yml`

Keeps one Slack thread per CI incident (a pull request, or a branch for pushes) for release-bot
PRs, `renovate/` and `ccf-bump/` branches and the default branch: the first failure posts a
top-level card, later failures reply in its thread, and the first pass after them replies
`✅ passing again` and closes the incident; each reply also edits the card's status in place. On a
closed PR (callers add `closed` to their `pull_request` types) it only closes the PR's open items:
the needs-human card becomes Handled and an open incident is closed. The calling job runs `if: always()` and passes
`needs: ${{ toJSON(needs) }}`. State lives in the Actions cache; without `SLACK_BOT_TOKEN` it
does nothing. Callers still on `if: failure()` keep working but never get recoveries. Inputs,
caller snippet, state and migration: [docs/notify.md](docs/notify.md).

### Kind CI workflows

Each calls `ci-common.yml` and ends in a job named `required`, the one status check a repo
needs to require (branch protection shows it as `<caller job> / required`). `required` runs
with `if: always()`, needs every other job but `image` (below), and fails unless all of them
succeeded. On an open PR or a push none of those jobs is conditional, so a skipped job also
fails it; the `pull_request`-only jobs inside `ci-common.yml` don't count, because `common`
still succeeds when they skip. On a closed PR
(release-please relabels its release PR after the merge, and callers run CI on `labeled`) every
job is skipped, `required` too, so a merged PR gets no CI run and no red check. Within a job,
every check runs even if an earlier one failed, so one run reports every problem. Callers
grant the permissions `ci-common.yml` needs (see the example above); none takes secrets.
Tool versions are pinned in the workflows.

`ci-go-service.yml`, `ci-ui.yml` and `ci-action.yml` also run job **`image`**
([`ci-image.yml`](docs/image-scan.md#the-ci-check-ci-imageyml)): it builds each image of the
`images` input for amd64 (pushing nothing, so fork PRs work) and checks the built image with
image-scan, failing on any fixable HIGH or CRITICAL vulnerability, on PRs and on `main` alike.
It is deliberately **not** in `required`'s needs, so it never gates a merge (Renovate, ccf-bump
and the train gate on `ci / required`); a red `image` on `main` is the signal to act. Every
finding goes to its step summary. The three workflows report `required`'s outcome as the
`required-result` output, so `notify-failure.yml` posts nothing for a failure of `image` alone
on a PR, and gives it an incident of its own on `main` ([docs/notify.md](docs/notify.md#the-image-check)).

`ci-common.yml` is called as `./.github/workflows/ci-common.yml`. In a called workflow, a
local reference means this repo at the same commit as the calling workflow file, not the
top-level caller's repo, so a caller pinned to a SHA gets the matching
`ci-common.yml` ("the called workflow is from the same commit as the caller workflow",
[Reusing workflows](https://docs.github.com/en/actions/how-tos/reuse-automations/reuse-workflows)).
The shared lint configs are fetched the same way, from `job.workflow_repository` at
`job.workflow_sha` (the repo and commit of the workflow file defining the job; actionlint
v1.7.12 doesn't know these yet, so `.github/actionlint.yaml` silences that one message).

#### `ci-go-plugin.yml` (kind `go-plugin`)

Go comes from the caller's `go.mod`.

| Job | Checks |
| --- | --- |
| `golangci-lint` | golangci-lint (version pinned in the workflow) with the repo's config, or this repo's `.golangci.yml` when it has none. Then `golangci-lint config verify` checks that config against the JSON schema built into that version (no download), also when the lint found issues, so one run reports both. An invalid config fails the job. |
| `go` | `gofmt -l .` (prints the diff), `go mod tidy` leaves `go.mod`/`go.sum` unchanged, `go test ./...`. On a pull request, the `toolchain line` check fails when the base branch's `go.mod` has a `toolchain` line and the PR's has none, or one no higher than its `go` line ([docs/renovate.md](docs/renovate.md), Go toolchain). |
| `goreleaser` | GoReleaser (version pinned in the workflow): `goreleaser check` (deprecated properties only warn), `goreleaser build --snapshot --clean --single-target`. |
| `emulator` | For a repo with `emulator/`, the plugin's emulator of its vendor's API ([ccf-plugin-harness](https://github.com/compliance-framework/ccf-plugin-harness)), with the harness version in `emulator/go.mod`: tidy modules, the contract files, the emulator's tests and conformance, the tests in `integration/` when there are some, and `e2e/check.sh collect DIR` when the repo has that script (it writes its reports to `DIR`, which is `OUT` in its environment too). |
| `policies` | For a repo with `emulator/`, this plugin with the policies on the default branch of each of its policy repos ([below](#scenarios-of-policies)). |

| Input | Default | What |
| --- | --- | --- |
| `lint-new-from-merge-base` | `false` | `false` lints the whole tree, so a finding that a dependency, Go or golangci-lint bump causes on lines the change doesn't touch fails the check. `true` reports only issues the change adds: `--new-from-merge-base=origin/<base>` on PRs, `--new-from-rev=<before>` on pushes (everything when there is no such commit). |
| `lint-timeout-minutes` | `15` | The `golangci-lint` job's `timeout-minutes`. golangci-lint itself sets no `--timeout` (v2 has none by default), so this is the one limit. |

#### `ci-policies.yml` (kind `policies`)

| Job | Checks |
| --- | --- |
| `opa` | `opa fmt --list --fail` (prints the diff), `opa check --strict`, `opa test`, and the packing a release does ([docs/policy-bundle.md](docs/policy-bundle.md)), which runs `opa build`. |
| `regal` | `regal lint` with the repo's `.regal/config.yaml` (or `.regal.yaml`), or this repo's `.regal/config.yaml` when it has none. That base config ignores CCF layout rules (package/directory mismatch, tests in the policy's package, no entrypoint, line length, and `opa-fmt`, which the `opa` job checks) and makes idiomatic, performance and style findings warnings. It also ignores `prefer-string-interpolation`: a template string isn't equivalent to `sprintf` (an undefined argument renders `<undefined>` instead of leaving the rule undefined), and an older agent's OPA may not parse one. Regal reads no data files, so with the base config the job adds each top-level key of the bundle's `data.json`/`data.yaml` files (`data.<dir>.<key>` for one in a subdirectory) to `unresolved-reference`'s `except-paths`; other unresolved `data.` references still fail. |
| `plugin` | For a repo with `scenarios/`, its policies on those scenarios, with their plugin ([below](#scenarios-of-policies)). |

| Input | Default | What |
| --- | --- | --- |
| `directory` | `policies` | The directory with the policies and their data files (the bundle root). |
| `opa-version` | `1.21.3` | OPA version. |
| `regal-version` | `0.43.0` | Regal version. |

##### Scenarios of policies

`opa test` gives a policy inputs that somebody wrote by hand. A policy repo with `scenarios/` also has its policies run by the
real agent, on what the plugin makes of a state of its vendor, which the plugin's emulator plays. `harness policy test` of
[ccf-plugin-harness](https://github.com/compliance-framework/ccf-plugin-harness/blob/main/docs/policy-test.md) does it, and
fails when a policy has no scenario in which it passes, fails, or can't be given its data. It runs on both sides:

| Job | The policies | The plugin |
| --- | --- | --- |
| `plugin` of `ci-policies.yml` | Of the commit | The version in `scenarios/plugin.yaml`, a release or a full commit |
| `policies` of `ci-go-plugin.yml` | On the default branch of each policy repo with `scenarios/checks.json` | Of the commit |

- The harness is the one in the plugin's `emulator/go.mod`, so these workflows name no version of it.
- A plugin's policy repos are the entries of kind `policies` in `repos.yaml` whose name begins with the plugin's name and a `-`. When
  several plugins fit, the longest name wins.
- A change that needs both repos at once: open the plugin's pull request, name its commit in `scenarios/plugin.yaml` of the
  policies' pull request and merge that one first, then the plugin's. Name the plugin's release once it is out.

A caller is the example above with the kind's workflow in `uses:`, for example:

```yaml
  ci:
    uses: compliance-framework/workflows/.github/workflows/ci-policies.yml@<sha> # vX.Y.Z
    with:
      directory: policies  # the default; inputs are optional
    permissions:
      actions: read
      contents: read
      pull-requests: read
      security-events: write
```

The snippets below show only the `uses:` and `with:` keys of that `ci` job.

#### `ci-go-service.yml` (kind `go-service`)

| Job | Checks |
| --- | --- |
| `golangci-lint` | As in `ci-go-plugin.yml` (same job, with the `lint-new-from-merge-base` and `lint-timeout-minutes` inputs). |
| `go` | `gofmt -l .`, then the prepare command, `go vet ./...`, `go mod tidy` leaves `go.mod`/`go.sum` unchanged, `go test -race ./...`, `go build ./...`. On a pull request, the `toolchain line` check fails when the base branch's `go.mod` has a `toolchain` line and the PR's has none, or one no higher than its `go` line ([docs/renovate.md](docs/renovate.md), Go toolchain). |
| `make` | The prepare command, then each of `make-targets` (all run even if one fails). With no targets it does nothing and succeeds. A repo that defines protobuf, with `buf.yaml`, `buf.work.yaml` or `buf.gen.yaml` at its root, first gets [buf](https://github.com/bufbuild/buf) (version pinned in the workflow, installed by `bufbuild/buf-action` with `setup_only`, no BSR login), so targets such as agent's `check-proto` can run `buf generate`; any other repo skips the install. Public remote plugins need no BSR token, but unauthenticated BSR calls are rate limited per IP. |

| Input | Default | What |
| --- | --- | --- |
| `make-targets` | `""` | Extra `make` targets, space-separated. |
| `prepare-command` | `""` | Shell command run first in `go` (after gofmt) and `make`. If it fails, the later checks are skipped. |
| `images` | `[{}]` | The images the `image` job builds and checks: the same JSON list of `{"name", "dockerfile", "context"}` the repo's release and preview workflows pass to `release-go-image.yml` / `preview.yml`. |

```yaml
    uses: compliance-framework/workflows/.github/workflows/ci-go-service.yml@<sha> # vX.Y.Z
    with:  # api; agent passes make-targets: check-opa-version check-proto
      prepare-command: make swag
      make-targets: test-integration check-diff
```

agent publishes three images, so its `ci.yml` must pass the same `images` list as its
`release.yml` and `preview.yml`, or only `Dockerfile` is checked:

```yaml
    with:  # agent
      make-targets: check-opa-version check-proto
      images: >-
        [{"name": "agent", "dockerfile": "Dockerfile", "context": "."},
         {"name": "agent-ci", "dockerfile": "Dockerfile-ci", "context": "."},
         {"name": "agent-custodian", "dockerfile": "Dockerfile-custodian", "context": "."}]
```

#### `ci-go-lib.yml` (kind `go-lib`)

| Job | Checks |
| --- | --- |
| `golangci-lint` | As in `ci-go-plugin.yml` (same job, with the `lint-new-from-merge-base` and `lint-timeout-minutes` inputs). |
| `go` | `gofmt -l .`, `go test ./...`. On a pull request, the `toolchain line` check fails when the base branch's `go.mod` has a `toolchain` line and the PR's has none, or one no higher than its `go` line ([docs/renovate.md](docs/renovate.md), Go toolchain). |
| `goreleaser` | `goreleaser check` (deprecated properties only warn). |

Caller: `uses: compliance-framework/workflows/.github/workflows/ci-go-lib.yml@<sha> # vX.Y.Z`.

#### `ci-ui.yml` (kind `ui`)

One `node` job: Node from the repo's `.nvmrc` (else `node-version`), `npm ci`, then
`npm run lint` (ESLint fails on errors, not warnings, unless the script sets
`--max-warnings`), `npm run format:check`, `npm run type-check`, `npm run <test-script>`,
`npm run build` and the extra command.

| Input | Default | What |
| --- | --- | --- |
| `node-version` | `20` | Node version when the repo has no `.nvmrc`. |
| `test-script` | `test` | npm script that runs Vitest. |
| `extra-command` | `""` | Shell command run last, e.g. a drift check. |
| `images` | `[{}]` | The images the `image` job builds and checks, as for `ci-go-service.yml`. |

```yaml
    uses: compliance-framework/workflows/.github/workflows/ci-ui.yml@<sha> # vX.Y.Z
    with:  # ui
      test-script: test:unit
      extra-command: scripts/sync-agentconfig-conformance.sh --check main
```

#### `ci-helm.yml` (kind `helm`)

| Job | Checks |
| --- | --- |
| `helm` | `helm lint` on every chart; [kubeconform](https://github.com/yannh/kubeconform) `-strict` on each chart rendered with its default values; each of `make-targets` (the chart unit tests). |
| `ct` | `ct lint --all --check-version-increment=false`, plus `--config ct.yaml` when the repo has a `ct.yaml` (chart-testing-action points ct's config search at its own install dir, so ct would not find the repo's file otherwise). release-please owns chart versions, and `ccf-bump` PRs change only `appVersion` and image tags, so no version bump is required. |

| Input | Default | What |
| --- | --- | --- |
| `charts-dir` | `charts` | Directory with one subdirectory per chart. |
| `make-targets` | `""` | `make` targets that run the chart unit tests, space-separated. |

```yaml
    uses: compliance-framework/workflows/.github/workflows/ci-helm.yml@<sha> # vX.Y.Z
    with:
      make-targets: helm.test
```

#### `ci-action.yml` (kind `action`)

| Job | Checks |
| --- | --- |
| `hadolint` | [hadolint](https://github.com/hadolint/hadolint) on every tracked `Dockerfile*`, with the repo's `.hadolint.yaml` if any. |
| `docker` | `docker build --file <dockerfile> <context>`. |
| `image` | The image check ([`ci-image.yml`](docs/image-scan.md#the-ci-check-ci-imageyml)) of that Dockerfile and context: the image the runner builds on each use of the action. Not in `required`. |

actionlint runs in `ci-common.yml`. Inputs: `dockerfile` (default `Dockerfile`) and `context`
(default `.`). Caller: `uses: compliance-framework/workflows/.github/workflows/ci-action.yml@<sha> # vX.Y.Z`.

### Release workflows

Releases are driven by [release-please](https://github.com/googleapis/release-please) in
manifest mode: each repo has a `release-please-config.json` and a
`.release-please-manifest.json` (package path to current version) at its root.

#### `release-please.yml`

Runs `googleapis/release-please-action`, which opens or updates the release PR
(`release-please--branches--<branch>`) and, once it merges, tags the release and creates the
GitHub release. It runs as ccf-release-bot, so the PR and the release trigger the caller's
other workflows (GitHub doesn't start workflows for `GITHUB_TOKEN` events). The token comes
from `actions/create-github-app-token` with `owner: compliance-framework` and
`repositories: <the caller repo>`, and only `contents`, `pull-requests`, `issues` and
`workflows` write. `workflows` is for tagging the release PR's merge commit once a later commit
has changed `.github/workflows`: GitHub refuses a tag on a commit whose workflow files differ
from the branch head without it.
The bot is installed on every org repo, so the job refuses to mint a token when the repo name
is empty or `github.repository` isn't `compliance-framework/<that name>`: a token minted with
an owner and no repositories would reach the whole org.

Secrets: `RELEASE_BOT_APP_ID` and `RELEASE_BOT_PRIVATE_KEY`, from the caller's `release`
environment (the job names it; [Repo settings](#repo-settings) creates it, limited to the default
branch and release tags, and copies the secrets in). Callers keep `secrets: inherit`: the
`workflow_call` secrets are optional, and an environment secret wins over an inherited one.
Outputs: `releases-created` and `paths-released` (JSON list of package paths), from the action.

**Shared defaults.** `release-please/defaults.json` holds the settings every repo uses:
`bump-minor-pre-major: true` (breaking changes bump the minor before 1.0),
`initial-version: "0.1.0"` (a repo's first release; without it release-please proposes
1.0.0 for a repo with no release yet, which `version-guard` blocks as a major bump), and
changelog sections where `feat`, `fix`, `perf`, `revert` and `deps` are shown and `chore`, `ci`,
`docs`, `test`, `refactor` and `build` are hidden. release-please has no remote `extends`,
and it reads its config through the API from the target branch, so the workflow can't merge
the defaults in at runtime. Callers copy every key of `defaults.json` into their
`release-please-config.json` and add `packages` (and any other keys); on each run the
workflow compares the caller's config with the defaults at the same commit as the workflow
and prints a warning for each key that differs.

```json
{
  "$schema": "...", "bump-minor-pre-major": true, "initial-version": "0.1.0",
  "changelog-sections": ["... from defaults.json ..."],
  "packages": { ".": { "release-type": "go" } }
}
```

A `node` package (the ui) needs `"include-component-in-tag": false` in its package entry.
release-please takes a node package's component from the `name` in `package.json` and tags
its releases `<name>-vX.Y.Z` by default, and `release-ui.yml` and `cut-prerelease.yml` only
accept `vX.Y.Z`. The setting goes in the package, not at the top level, so the defaults
check doesn't warn about it:

```json
{
  "$schema": "...", "bump-minor-pre-major": true, "initial-version": "0.1.0",
  "changelog-sections": ["... from defaults.json ..."],
  "packages": { ".": { "release-type": "node", "include-component-in-tag": false } }
}
```

```yaml
# .github/workflows/release-please.yml in a consuming repo
name: release-please
on:
  push:
    branches: [main]
permissions:
  contents: read
concurrency:
  group: release-please
jobs:
  release-please:
    uses: compliance-framework/workflows/.github/workflows/release-please.yml@<sha> # vX.Y.Z
    permissions:
      contents: read
    secrets: inherit
```

#### `release-checks.yml`

One `release-checks` job that runs only on PRs whose head branch starts with
`release-please--`; on any other PR it is skipped, which a required status check counts as
passing, so repos can call it from their CI workflow and require it. Each check runs even if
an earlier one failed (rules in `internal/release`):

| Check | Fails when |
| --- | --- |
| `internal-deps-final` | A `github.com/compliance-framework/*` requirement in `go.mod` isn't a final semver (a pre-release or pseudo-version), or `go.mod` replaces one. |
| `version-guard` | A package's major version is higher in the PR's `.release-please-manifest.json` than at the base (0.x to 1.0 included; a new package counts from 0.0.0), and the PR lacks the `release:major-approved` label. |
| `go-module-path` | The module path's major suffix doesn't match the root package's (`.`) new version: none for v0 and v1, `/vN` for vN with N >= 2. |

Repos without a root `go.mod` skip the two Go checks. The labels come from the event, so
the caller listens for `labeled` and `unlabeled` to re-check after adding the label. The job
needs `contents: read`; no secrets. Input `module-path` (default `true`): `false` skips
`go-module-path`, for a repo whose major isn't a Go API (this one).

```yaml
# in the consuming repo's ci.yml (on: pull_request types include labeled, unlabeled)
  release-checks:
    uses: compliance-framework/workflows/.github/workflows/release-checks.yml@<sha> # vX.Y.Z
    permissions:
      contents: read
```

#### `preview.yml`

Publishes previews to `ghcr.io/compliance-framework/<name>` with `GITHUB_TOKEN` (rules in
`internal/release`, `PreviewTags`):

| Event | Tags |
| --- | --- |
| push to the default branch | `main` and `sha-<first 7 of the commit>`, unless `on-main` is `false` |
| `pull_request` with the `preview` label (not from a fork) | `pr-<number>` |
| anything else | none; the publishing job is skipped |

It never publishes `latest`, which only final releases move. What it publishes depends on
`kind`, each the same way as the kind's release workflow:

| `kind` | Kinds | Publishes |
| --- | --- | --- |
| `image` | `go-service`, `ui`, `action` | Container images, `linux/amd64` and `linux/arm64` (`publish-image.yml`). |
| `go-plugin` | `go-plugin` | `goreleaser release --snapshot --clean` (nothing is released), then `gooci upload` of `dist/` with the `org.ccf.plugin.protocol.version` annotation, once; `crane tag` points the other tags at it. |
| `policies` | `policies` | `cmd/policy-bundle` packs `directory` ([docs/policy-bundle.md](docs/policy-bundle.md)), then `gooci upload-single` of the bundle, once; `crane tag` points the other tags at it. |

A plugin or policy repo that wants PR previews only sets `on-main: false`.

| Input | Default | What |
| --- | --- | --- |
| `on-main` | `true` | Publish `:main` and `:sha-<7>` on pushes to the default branch. |
| `images` | `[{}]` | JSON list of `{"name", "dockerfile", "context"}`, one image each; `name` defaults to the repo name, `dockerfile` to `Dockerfile`, `context` to `.`. |
| `kind` | `image` | `image`, `go-plugin` or `policies`; anything else fails. |
| `protocol-version` | `2` | `go-plugin`: the agent plugin protocol the plugin implements. |
| `directory` | `policies` | `policies`: the bundle root; the image always has it as `policies/`. |
| `opa-version` | `1.21.3` | `policies`: OPA version, without the leading `v`. |

```yaml
# .github/workflows/preview.yml in a consuming repo
name: preview
on:
  push:
    branches: [main]
  pull_request:
    types: [opened, synchronize, reopened, labeled]
permissions:
  contents: read
concurrency:
  # PR number, not github.ref: a merged PR's events carry the base branch as github.ref.
  group: preview-${{ github.event.pull_request.number || github.ref }}
  cancel-in-progress: true
jobs:
  preview:
    uses: compliance-framework/workflows/.github/workflows/preview.yml@<sha> # vX.Y.Z
    with:  # agent's three images
      images: >-
        [{"name": "agent"}, {"name": "agent-ci", "dockerfile": "Dockerfile-ci"},
         {"name": "agent-custodian", "dockerfile": "Dockerfile-custodian"}]
    permissions:
      contents: read
      packages: write
```

A plugin repo calls it with `with: {kind: go-plugin, on-main: false}` (a policy repo with
`kind: policies`), and the same permissions.

The image build is a separate reusable workflow, `publish-image.yml`, that `preview.yml`
and `release-go-image.yml` call as `./.github/workflows/publish-image.yml`: inputs `images`
(as above), `tags` (space-separated tag names without the repository, each checked
against the registry's tag syntax) and `version` (the `VERSION` build arg, below),
permissions `contents: read` and `packages: write`. It
builds each image natively, `linux/amd64` on `ubuntu-latest` and `linux/arm64` on
`ubuntu-24.04-arm` (no QEMU), with the OCI `source` and `revision` labels, and pushes each
build by digest only. A `merge` job per image then creates one manifest list from the two
digests (passed between jobs as `digests-<name>-<arch>` artifacts, kept a day) and tags it
`ghcr.io/<owner>/<name>:<tag>` for every tag, with the `source` and `revision` annotations
on the index, which GHCR uses to link the package to the repo. It publishes whatever tags it
is given; the caller decides them. If any build fails, no image is tagged, and two
`images` entries with the same name (case-insensitive) fail the run before any build.

**`VERSION` build arg.** Every image build gets exactly one build arg, `VERSION`, for a
Dockerfile that stamps it into the binary (`ARG VERSION=dev`, as agent's do). The workflows
compute it, and callers can't pass build args of their own: build args are kept in the
image's history and provenance, so they are no place for anything but a plain version. A
release builds with its tag without the prefix (`v1.2.3` → `1.2.3`, `v1.2.3-rc1` →
`1.2.3-rc1`; the `version` output of `cmd/release release-tags`). A preview builds with
`main-<sha7>` on a push to the default branch and `pr-<number>-<sha7>` on a PR (`cmd/release
preview-tags`, `PreviewVersion` in `internal/release`), where `<sha7>` is the built commit's
(`GITHUB_SHA`, also the image's `revision` label); it is not a semver on purpose, so a preview
never passes for a release. `publish-image.yml` fails unless `version` matches
`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`, and passes it to `docker/build-push-action` as data, never
through a shell line. A Dockerfile without `ARG VERSION` ignores it: docker warns about the
unused build arg and the build goes on.

#### `cut-prerelease.yml`

Cuts a release candidate on demand. It reads the next version from the open release-please
PR's `.release-please-manifest.json` (package `path`, default `.`), lists the existing
`<tag-prefix><version>-rcN` tags, and creates the GitHub prerelease
`<tag-prefix><version>-rc<N+1>` (not marked latest), tagging the default branch's head. It
fails when there isn't exactly one open release-please PR, or when the final tag already
exists. It runs as ccf-release-bot with the same scoped token as `release-please.yml`
(`contents: write`, `pull-requests: read`), so the prerelease triggers the caller's release
workflows. Inputs: `path` and `tag-prefix` (default `v`). Output: `tag`. Secrets as for
`release-please.yml`.

```yaml
# .github/workflows/cut-prerelease.yml in a consuming repo
name: cut-prerelease
on:
  workflow_dispatch:
permissions:
  contents: read
jobs:
  cut:
    uses: compliance-framework/workflows/.github/workflows/cut-prerelease.yml@<sha> # vX.Y.Z
    permissions:
      contents: read
    secrets: inherit
```

#### Release workflows per kind

A repo calls its kind's release workflow when a release is published: by release-please
(`release-please.yml`) for a final release or by `cut-prerelease.yml` for a release
candidate, both as ccf-release-bot so the event starts workflows. Each one decides its tags
from the release's tag name (`github.event.release.tag_name`), never from the release's
`prerelease` flag (rules in `internal/release`, `ReleaseTags`), and ends with
[`release-finished.yml`](#release-finishedyml). Its `dispatch` job reads the release-bot secrets
from the caller's `release` environment (release tags may use it); callers keep `secrets: inherit`.

| Workflow | Kind | Publishes |
| --- | --- | --- |
| `release-go-image.yml` | `go-service` | Container images (one or more), native `linux/amd64` and `linux/arm64`, built with `VERSION=<the tag without its prefix>` ([`VERSION` build arg](#previewyml)). |
| `release-ui.yml` | `ui` | The same as `release-go-image.yml` (it calls it), with the ui's single image. |
| `release-go-plugin.yml` | `go-plugin` | `goreleaser release --clean` (the archives go on the GitHub release; the config needs `release.prerelease: auto`), then `gooci upload` of `dist/` with `--annotate="org.ccf.plugin.protocol.version=<protocol-version>"`, once; `crane tag` points `latest` at it. |
| `release-go-lib.yml` | `go-lib` | `goreleaser release --clean` of the release tag: the binaries and archives go on the GitHub release (the config needs `release.prerelease: auto`). |
| `release-policies.yml` | `policies` | `cmd/policy-bundle` packs the policies and data files of `directory` as `policies/`, checked with `opa build` at `opa-version` ([docs/policy-bundle.md](docs/policy-bundle.md)), then `gooci upload-single` of the bundle, once; `crane tag` points `latest` at it. |
| `release-helm.yml` | `helm` | `helm package` of the released chart at the tag's version, then `helm push` to `registry`. |
| `release-action.yml` | `action` | Nothing: it moves the major tag (`v0` today) to the release commit. |

Image tags, for the tag `v1.2.3` (prefix `tag-prefix`, default `v`): `1.2.3`, `1.2`, `1` and
`latest`. A tag with a pre-release part (`v1.2.3-rc1`) publishes `1.2.3-rc1` only: a release
candidate never moves `latest` or the floating `X.Y` and `X` that users follow. A tag that is
not `<prefix>X.Y.Z[-pre-release]` fails the release.

Plugin and policy (gooci) tags keep the `v`, as the agent configs reference them
(`plugin-x:v0.4.0`): `v1.2.3` and `latest` for a final tag, `v1.2.3-rc1` only for a
pre-release. gooci is built from source at the pinned version (`go install
github.com/compliance-framework/gooci@v0.0.7`) and reads the registry login from
`docker/login-action`.

All of a build's plugin or policy tags name one manifest, as the agent records the digest it
pulled (`_plugin_digest`, `_policy_digest`): each gooci upload makes a new manifest, so the
artifact is uploaded once, to the first tag (`v1.2.3`, or `main` / `pr-<number>` for a preview),
and the "Tag the rest" step points the others (`latest`, `sha-<7>`) at that digest with `crane
tag`, a registry-side tag with no re-upload, then fails unless every tag resolves to it. crane
(`go install github.com/google/go-containerregistry/cmd/crane@v0.20.7`) is from
go-containerregistry, the library gooci is built on, reads the same Docker login, and v0.20.7
needs no newer Go than gooci (1.24). `internal/ciworkflows` pins that every gooci upload is
single and followed by the one "Tag the rest" step.

| Input | Default | What |
| --- | --- | --- |
| `images` | `[{}]` | As for `preview.yml`: one entry per image (agent has three). |
| `tag-prefix` | `v` | Prefix of the release tags. |
| `protocol-version` | `2` | `release-go-plugin.yml`: the agent plugin protocol the plugin implements. |
| `directory`, `opa-version` | `policies`, `1.21.3` | `release-policies.yml`: the bundle root (`policies/` in the image, whatever its name) and OPA version. |
| `charts-dir`, `registry` | `charts`, `oci://ghcr.io/compliance-framework/helm-charts` | `release-helm.yml`: the directory holding one directory per chart, and where charts are pushed. |

`release-go-plugin.yml` and `release-go-lib.yml` need `contents: write` (goreleaser attaches
the archives to the release) and `packages: write`, `release-action.yml` `contents: write`
(the tag) and `packages: write` (the prune); the others need `contents: read` and
`packages: write`. `release-go-lib.yml` publishes no package, but `release-finished.yml`'s
prune needs `packages: write` (it finds no package and prunes nothing).

**Charts.** In a multi-chart repo release-please tags each chart's release
`<component>-vX.Y.Z` (`ccf-agent-v0.3.0`); `release-helm.yml` releases the chart whose
directory, or failing that whose `Chart.yaml` name, is the component (`ccf` finds
`charts/ccf-app`), and a repo with a single chart may use plain `vX.Y.Z` tags. Rules in
`internal/release` (`ComponentTag`, `PickChart`). The chart is packaged with `--version` set
to the tag's version, because a release candidate is tagged on the default branch, where
`Chart.yaml` still has the previous version until the release PR merges; so
`ccf-agent-v0.4.0-rc1` pushes `helm-charts/ccf-agent:0.4.0-rc1`. Charts have no `latest`.
The repo calls `cut-prerelease.yml` with the chart's `path` and `tag-prefix: <chart>-v`.

**Go libraries.** `release-go-lib.yml` (no inputs) checks out the release tag, sets up Go
from the repo's `go.mod` and runs `goreleaser release --clean` (goreleaser-action and
goreleaser at the versions `ci-go-lib.yml` pins) with `GITHUB_TOKEN` and
`GORELEASER_CURRENT_TAG` set to the release tag, so two release candidates on one commit
can't make it release the other tag. Before the build it runs the same goreleaser config
check as `release-go-plugin.yml` (see **goreleaser config** below). goreleaser also resets
the release's name to `release.name_template` (the tag by default).

**Actions.** For a final tag `vX.Y.Z`, `release-action.yml` points `vX` at the release
commit (creating it the first time) with `GITHUB_TOKEN`, so callers pinned to `@v0` get the
release; a release candidate moves nothing.

**goreleaser config.** `release-go-plugin.yml` and `release-go-lib.yml` run
`goreleaser release` after release-please (or `cut-prerelease.yml`) has created the
GitHub release, so goreleaser finds it by tag and updates it: it uploads the
archives and checksums and, with the default `release.mode` (`keep-existing`), keeps the
notes release-please wrote. It also resets the release's pre-release flag to what the config
says, `false` unless `release.prerelease` is `auto` or `true`, which would turn a release
candidate into a full release that can be marked latest. So before building, the publish job
checks the repo's goreleaser config, found the way goreleaser finds it
(`.config/goreleaser.y[a]ml`, `.goreleaser.y[a]ml`, `goreleaser.y[a]ml`):

- `release.prerelease` must be `auto`, so the flag comes from the tag (`v1.2.3-rc1` stays
  a pre-release); anything else fails the release.
- `release.mode` other than `keep-existing` warns (`append`, `prepend` and `replace` add
  goreleaser's changelog to release-please's notes or replace them).
- `release.replace_existing_artifacts` not `true` warns: without it a re-run after a
  partial upload fails on the archives already attached.

The repo must not turn on immutable releases: goreleaser can't add assets to an immutable
release, and release-please publishes the release before these workflows run.

```yaml
# .goreleaser.yaml in a plugin or library repo: the release settings these workflows expect
version: 2
release:
  prerelease: auto
  replace_existing_artifacts: true
```

```yaml
# .github/workflows/release.yml in a consuming repo
name: release
on:
  release:
    types: [published]
permissions:
  contents: read
jobs:
  release:
    uses: compliance-framework/workflows/.github/workflows/release-go-image.yml@<sha> # vX.Y.Z (or release-ui.yml)
    with:  # agent's three images
      images: >-
        [{"name": "agent"}, {"name": "agent-ci", "dockerfile": "Dockerfile-ci"},
         {"name": "agent-custodian", "dockerfile": "Dockerfile-custodian"}]
    permissions:
      contents: read
      packages: write
    secrets: inherit
```

```yaml
# the same, in a plugin repo
jobs:
  release:
    uses: compliance-framework/workflows/.github/workflows/release-go-plugin.yml@<sha> # vX.Y.Z (or release-policies.yml)
    permissions:
      contents: write  # release-policies.yml: read
      packages: write
    secrets: inherit
```

```yaml
# the same, in a library repo (gooci)
jobs:
  release:
    uses: compliance-framework/workflows/.github/workflows/release-go-lib.yml@<sha> # vX.Y.Z
    permissions:
      contents: write
      packages: write
    secrets: inherit
```

```yaml
# the same, in a chart or action repo
jobs:
  release:
    uses: compliance-framework/workflows/.github/workflows/release-helm.yml@<sha> # vX.Y.Z (or release-action.yml)
    permissions:
      contents: read  # release-action.yml: write
      packages: write
    secrets: inherit
```

#### `release-finished.yml`

The tail of every release workflow, called as a job with `needs` on every other job and
`if: always()`, so it runs whatever the release's result, cancellation included:

1. **`dispatch`** sends `repository_dispatch` with `event_type: release-finished` and
   `client_payload: {repo, tag, conclusion}` to `compliance-framework/workflows`, where the
   release train listens. `conclusion` is `failure` if any job failed, else `cancelled` if
   any was cancelled, else `success`. It runs as ccf-release-bot with a token scoped to the
   `workflows` repo only (`contents: write`, which `repository_dispatch` needs), and, like
   `release-please.yml`, refuses to mint one unless the scope is exactly one repo.
2. **`prune`** then deletes the caller's GHCR package versions whose tags are all preview
   tags (`sha-*`, `pr-*`) and that were last updated more than 30 days ago, with
   `GITHUB_TOKEN` (`packages: write`) through the packages API. A version that also carries
   `main`, a release tag or `latest` stays, and so do untagged versions (a multi-arch image's
   platform manifests). A package that doesn't exist yet is skipped.

Inputs: `needs` (the caller's `toJSON(needs)`) and `images` (the packages to prune, as for
`publish-image.yml`; only `name` is read). Secrets: `RELEASE_BOT_APP_ID` and
`RELEASE_BOT_PRIVATE_KEY`, from the caller's `release` environment (the `dispatch` job). Permissions: `packages: write`.

## Releasing workflows

This repo releases itself with release-please (`simple`; `release-please-config.json`,
`.release-please-manifest.json`, `CHANGELOG.md`): `self-release.yml` calls the local
`release-please.yml` on every push to `main`, as ccf-release-bot with a token scoped to this
repo. Merging the release PR tags `vX.Y.Z` on the merge commit and publishes the GitHub
release. It is in both manifests as `kind: workflows` with `release: false`: the train doesn't
release it, and vuln-summary leaves it out unless it is named. Renovate covers it like every
other manifest repo.

- **Tags never move.** There is no floating `v1`: callers pin a release's commit SHA, and
  `ccf-bump sync` moves the pins to the latest final release (`@<sha> # vX.Y.Z`) within a
  major, auto-merged unless a pin was `main` or a SHA of unknown version
  ([docs/ccf-bump.md](docs/ccf-bump.md#shared-workflow-pins)).
- **First release.** The package's `initial-version` is `1.0.0` and the manifest is seeded with
  `0.0.0` (no release), so the first release PR proposes `1.0.0`; `bootstrap-sha` starts its
  changelog at the manifest skeleton (#3). Neither is read again once a release exists. 0.0.0
  to 1.0.0 is a major for `version-guard`, so that PR needs the `release:major-approved` label.
- **A major (v2).** A breaking change (`feat!:` or a `BREAKING CHANGE:` footer) makes the
  release PR propose `2.0.0`. `ci.yml` calls `release-checks.yml`, so the PR needs the
  `release:major-approved` label (`module-path: false`: the module path keeps no `/v2`, the
  major is the workflows' interface, not a Go API). After it merges, ccf-bump reports each
  caller's v1 pins as conflicts: move each repo by hand, adapting the inputs the release notes
  list, to `@<v2 sha> # v2.0.0`; from then on ccf-bump keeps it current. There is no mock test
  bed: each move is checked by the caller's CI on its PR.
- **The `workflows-ref` input** of `notify-failure.yml` now defaults to the commit it is called
  at; ccf-bump deletes it from callers when it moves their pin.

## Repo settings

`repo-settings.yml` (`workflow_dispatch`, run in this repo) brings each repo's settings to one
desired state, defined in `internal/reposettings`:

- **Merges**: squash only, with the PR title and body as the commit title and message
  (`PR_TITLE`, `PR_BODY`); auto-merge allowed; head branches deleted on merge.
- **Security**: Dependabot alerts on; Dependabot security updates off (Renovate handles dependency updates).
- **Actions**: GitHub Actions can't approve pull requests (`can_approve_pull_request_reviews`
  off: otherwise a workflow of the PR author's could approve their PR and satisfy `ccf-review`);
  fork PR workflows of every outside contributor wait for a maintainer's approval
  (`all_external_contributors`). The default
  `GITHUB_TOKEN` permissions are not changed: workflows that don't declare theirs rely on them.
- **Ruleset `ccf-required`**, on the default branch, with no bypass: a pull request is required,
  the status check `ci / required` must pass (reported by GitHub Actions, app 15368), and force
  pushes and deletion are blocked.
- **Ruleset `ccf-review`**, on the default branch: one approving review, bypassed by the
  `ccf-release-bot` app only (its release and Renovate PRs). A new push dismisses earlier
  approvals, and the last push must be approved by someone other than its pusher, so a reviewed
  PR can't change before it merges.
- **Ruleset `ccf-release-tags`**, on the tags `v*.*.*` and `*-v*.*.*` (release-please's, with or
  without a prerelease suffix): only `ccf-release-bot` creates, moves or deletes them. Release
  workflows run from the tag, so nobody else can start one on an unreviewed commit. Floating major
  tags (`v1`) don't match.
- **Environment `release`**: only the default branch and the tags `v*.*.*` and `*-v*.*.*` may use
  it (custom deployment branch and tag policies; any other is deleted), and it holds the secrets
  `RELEASE_BOT_APP_ID` and `RELEASE_BOT_PRIVATE_KEY`. Every job that mints a ccf-release-bot token
  names it (`release-please.yml`, `cut-prerelease.yml`, `release-finished.yml`, and this repo's
  train, Renovate, ccf-bump, attention digest and vulnerability summary), so a workflow pushed to
  any other branch, or a PR's, is refused before it starts and never sees the key. Missing
  secrets are written (encrypted with the environment's public key); present ones are left alone
  unless `rotate-secrets` is on. Its other protection rules (reviewers, wait timer) aren't managed.

**A private repo** (`private: true` in the manifest) gets a part of this: the merge settings except
auto-merge, Dependabot alerts on, and `can_approve_pull_request_reviews` off. The rest is not read or
written, and the output has one line per skipped group:

- Auto-merge and rulesets: GitHub Free, the organisation's plan, has them for public repos only.
- Fork PR approval: a private repo has no such setting.
- The `release` environment: the ccf-release-bot key is never written to a private repo, since
  nothing there restricts who can use it.
- Dependabot security updates: left as they are, since Renovate doesn't cover a private repo.

For every repo the tool first reads its visibility from GitHub. If that differs from the manifest's,
the repo fails before anything is written to it; the other repos still run. The runs of this repo are
public, so a private repo's diff is too.

Every active public repo in the manifest (and every public repo named in `repos`) gets all of these settings, the `workflows` repo (`release: false`) too: every
caller's CI and releases run its code. Rulesets are matched by name; other rulesets are left alone.
Settings outside this list are not read or changed. A repo's required check exists once it calls
the shared CI with a `required` job (the caller job is named `ci`, so the check is `ci / required`);
until then `ccf-required` blocks its merges. This repo's own `ci.yml` has a
`required` job named `ci / required` for the same check.

Inputs:

| Input | Default | What |
| --- | --- | --- |
| `repos` | every active or private repo in the manifest | Comma-separated subset; each must be in the manifest, and may be in a batch that is not active yet ([docs/manifest.md](docs/manifest.md)). |
| `apply` | `false` | `false` prints the diff and writes nothing; `true` writes it (from `main` only). |
| `release-bot-app-id` | org variable `RELEASE_BOT_APP_ID` | `ccf-release-bot`'s app ID, the `ccf-review` bypass actor. Set the org variable (Settings, Secrets and variables, Actions, Variables) to the app's ID from its settings page, or pass the input; the run fails if both are empty. |
| `required-check` | `ci / required` | The status check context `ccf-required` requires. |
| `rotate-secrets` | `false` | Rewrite every `release` environment secret, not only missing ones: after rotating the ccf-release-bot key. |

**The `repo-admin` environment.** The job runs in this repo's `repo-admin` environment, which holds
`REPO_ADMIN_APP_ID` and `REPO_ADMIN_PRIVATE_KEY` (`ccf-repo-admin`) and the ccf-release-bot
`RELEASE_BOT_APP_ID` and `RELEASE_BOT_PRIVATE_KEY` it copies into each repo's `release`
environment (only on apply; a dry run doesn't get them). Configure it by hand once (it is the one
thing this tool doesn't manage): deployment branches `main` only, required reviewers (the org
admins), and "Prevent self-review" on. Then every run, dry runs included, waits for an admin's
approval, and no other branch or workflow can read the keys.

**ccf-repo-admin's permissions** stay set, so a run (and, later, onboarding a new repo) works with
no permission change: repository **Administration: Read and write** (settings, rulesets,
environments and their policies, Actions settings), **Environments: Read and write** (environment
secrets), **Actions: Read** (reading environments and policies) and Metadata: Read. The app is
installed on every org repo, so the job lists the selected repos first and mints a token scoped to
exactly those (`repositories:`), with only read access for a dry run (Administration and
Environments `write` when applying). It refuses an empty selection, and the tool checks the token
reaches no other repo before reading anything.

Output, per repo, is one line per differing setting, `key: current -> desired`, then a total:

```console
compliance-framework/api: 41 change(s)
  repo.allow_merge_commit: true -> false
  security.dependabot_security_updates: enabled -> disabled
  actions.can_approve_pull_request_reviews: true -> false
  ruleset[ccf-required]: missing -> create
  ruleset[ccf-review].rules.pull_request.required_approving_review_count: 0 -> 1
  ruleset[ccf-release-tags]: missing -> create
  ...
compliance-framework/ui: up to date
41 change(s) in 1 of 2 repo(s) (dry run, nothing written; re-run with apply to write)
```

GitHub leaves the merge settings out of `GET /repos/{owner}/{repo}` for a token with
Administration **read**, so a dry run can't see them. They print as
`repo.allow_merge_commit: unknown (not readable with Administration read) -> false`, count as
`N unknown` next to the changes (`<repo>: <n> change(s), 7 unknown`), and a line under the
totals says apply writes them. Apply PATCHes the full desired merge settings whenever any of them
is unknown or differs; the PATCH is idempotent. Rulesets' `bypass_actors` are hidden the same way:
each such ruleset prints one `ruleset[<name>].bypass: unknown (not readable with Administration read) -> <desired>`
line instead of a bypass diff, and apply PUTs that ruleset's full desired body (also idempotent).

Dependabot security updates are read from `GET /repos/{owner}/{repo}/automated-security-fixes`
(`enabled`); if the token can't read it, it prints as `unknown (not readable)`, never as enabled.

**Org-managed security settings.** An org code security configuration (Settings, Code security,
Configurations) that is attached with enforcement on owns the Dependabot settings it sets, and
GitHub refuses a repo-level write with a 422. The tool reads
`GET /repos/{owner}/{repo}/code-security-configuration` (404 or 403: none) and skips those
settings. If the configuration already sets the desired value it prints
`security.dependabot_security_updates: managed by org configuration "Baseline Security Profile" (disabled)`;
if it sets another value it prints a warning (`... wants disabled, org enforces enabled — change it
in the org configuration`), counted as `N warning(s)`, which doesn't fail the run. Change those in
the org configuration, not here.

Apply runs each step on its own: the merge settings, each ruleset, the Actions settings, then the security settings. A
failed step (say a 422) is printed (`<repo>: <step> failed: ...`) and doesn't stop the others; the
repo ends with `applied N step(s)` or `partly applied: F of N step(s) failed`, and the run fails at
the end if any step failed.

How to run it:

1. **Dry run**: Actions, `repo-settings`, Run workflow, with `apply` off. Or
   `gh workflow run repo-settings.yml -f repos=api,ui`. An admin approves the
   `repo-admin` deployment; the token is read-only, so a dry run can't change anything. Review
   the diff.
2. **Apply** (a human, never an agent): run it from `main` with the same inputs and `apply` on,
   and approve the deployment. Run it again with `apply` on: every repo should be `up to date` and
   nothing is written (the sync is idempotent). A dry run can't show this, since its token is
   read-only: a repo that is otherwise in sync shows `0 change(s), 10 unknown` (7 merge settings,
   3 ruleset bypass lists). There is no mock test bed: the dry run is the check.

**Moving the ccf-release-bot secrets into the environments** (once):

1. Grant `ccf-repo-admin` the permissions above (app settings, Permissions; then accept them on
   the org installation) and create the `repo-admin` environment with its four secrets. Generate a
   new ccf-release-bot private key for it (app settings, Private keys): the old one was readable
   by every workflow of every repo the org secret reached.
2. Merge this change; the jobs that mint a token now name the `release` environment. Until a
   repo's environment exists, GitHub creates an empty one on first use and the job still gets
   the org secret, so nothing breaks in between.
3. Apply `repo-settings`: each repo gets its `release` environment, its policies, then the
   secrets. Check a release on one repo (release-please on `main`, the release workflow on its
   tag).
4. Remove the repos from the org secrets `RELEASE_BOT_APP_ID`/`RELEASE_BOT_PRIVATE_KEY` (or
   delete them) and the org secrets `REPO_ADMIN_*`, then delete the old private keys from both
   apps.

Callers need nothing new: `secrets: inherit` stays (it passes `SLACK_BOT_TOKEN`, which stays an
org secret since `notify-failure.yml` runs on PRs), and the reusable workflows read the
release-bot secrets from the environment. The `workflows` repo's own scheduled tools only run
from `main` now; a dispatch from another branch is refused.

The workflow calls `go run ./cmd/repo-settings sync`. Flags it doesn't expose: `--owner`
(default `compliance-framework`), `--required-check-app-id` (default `15368`, GitHub Actions; `0`
accepts the check from any source) and `--check-token-scope` (default `true`). Locally, the tool
runs against a token in `GH_TOKEN` (a personal token isn't an installation token, so pass
`--check-token-scope=false`):

```sh
go run ./cmd/repo-settings sync --repos api --bypass-app-id <id> --check-token-scope=false
```

## Renovate

`renovate.yml` runs self-hosted Renovate hourly on the manifest's repos (a live run on one shard of at most 15; the shards take turns run by run, so a late or dropped run slows the rotation but never skips a shard), with the shared preset
`renovate/default.json` (third-party updates every day once a release is a week old, at most one new major per repo a visit and about two open, vulnerability fixes any day and never capped,
non-majors grouped, Dockerfile base images pinned by digest so upstream rebuilds come as PRs,
Go standard-library security fixes through the `go.mod` `toolchain` line (Renovate matches them only there),
and security fixes grouped per package manager, merged as `ccf-release-bot` once
the required check passes: by Renovate, and by a merge pass right after each live run, since
Renovate merges only one PR per repo per run).
Before Renovate, an `image-scan` job scans the shard's container images (osv-scanner plus a check of
the Node runtime against OSV) and adds Renovate rules that open the fixes: a newer image of the same
tag as a grouped, auto-merged security PR, an end-of-life Node, Debian or Alpine release moved to the
lowest supported one that fixes it, for a human, and OS package fixes the base image lacks patched
in the Dockerfile on an `image-scan/os-patches` PR ([docs/image-scan.md](docs/image-scan.md)).
Scheduled runs are dry runs until the repo variable `RENOVATE_LIVE` is `true`. See
[docs/renovate.md](docs/renovate.md).

## Vulnerability summary

`vuln-summary.yml` posts the open Dependabot alerts of the manifest's repos, per repo and
severity, to Slack every Monday (and on `workflow_dispatch`). See
[docs/vuln-summary.md](docs/vuln-summary.md).

## Bot PRs that need a human

Bot PRs that wait for a person (Renovate majors and api OPA bumps, ccf-bump PRs it doesn't merge) get the `needs-human` label, and `notify-failure.yml` posts each one, and each release PR
blocked by `release-checks`, once to `SLACK_CHANNEL_NEEDS_HUMAN`; `attention-digest.yml` lists
every PR still waiting there each Monday. See [docs/attention.md](docs/attention.md).

## ccf-bump

`ccf-bump` moves internal dependency pins (Go modules, `go install` pins, the action's source image,
policy OPA versions, the ui sync, helm appVersions and image tags, shared-workflow refs) to their
latest final releases, one `fix(deps)` PR per repo; `ccf-bump-sync.yml` runs it on the 8th and 22nd.
`ccf-bump merge` merges its green `ccf-bump:automerge` PRs as the release bot (after each sync, and
daily in `ccf-bump-merge.yml`). See [docs/ccf-bump.md](docs/ccf-bump.md).

## Release train

`train.yml` releases the manifest's repos once a month, stage by stage: it bumps each repo's
internal dependencies with `ccf-bump`, merges the release PRs, waits for the releases, and tracks it
all in a `Release train YYYY-MM` issue and a live Slack board with a thread; when it finishes it posts
the digest draft to #ccf-release-digests. Before helm, a gate probes the train's plugins and policy
bundles (`plugin-probe.yml`) and smoke-tests its api, ui and agent (`stack-smoke.yml`). See
[docs/train.md](docs/train.md).

## Slack messages

`internal/slackkit` builds the Slack messages as Block Kit cards (header, fields, link buttons,
context line, a colored status bar) and posts, replies to and edits them in place; the tools move
to it one by one. `slack-preview.yml` (`workflow_dispatch`) posts a sample of each card, marked
":eyes: Preview", to the real channels. See [docs/slack.md](docs/slack.md).

## Stack smoke test

`stack-smoke.yml` (reusable and `workflow_dispatch`) runs postgres, the API, the UI and one agent
from their published images at given tags and checks they work together (`smoke/run.sh`). See
[docs/stack-smoke.md](docs/stack-smoke.md).

## Plugin probe

`cmd/plugin-probe` and the reusable `plugin-probe.yml` load plugins through the agent's runner
library, report each one's protocol (v1 or v2) and agent library version, and check policy
bundles with the agent's OPA version. See [docs/plugin-probe.md](docs/plugin-probe.md).

## Plugin health

`plugin-health.yml` regenerates the pinned "Plugin health" issue (agent library and minors
behind, protocol, last ccf-bump, last release and status per kept plugin) after each ccf-bump sync
and finished train, and posts to `#ccf-releases` when the deprecation candidates change. See
[docs/plugin-health.md](docs/plugin-health.md).

## Development

CI (`.github/workflows/ci.yml`) runs `go test ./...`, `go vet ./...`, a `gofmt -l .` check,
`go run ./cmd/manifest` on both manifests, actionlint (at the version pinned in `ci.yml`), and
`release-checks.yml` on release PRs (see [Releasing workflows](#releasing-workflows)).
Third-party actions are pinned by full commit SHA, with the version in a comment.

## Legacy files

These files predate the repo's current purpose. A code search found no consumers. A later task
removes them, and until then they stay unchanged:

- `.github/workflows/build.yml`: builds the old assessment-runtime stack with Docker Compose
  (needs the `GH_DEPL_KEY_CONF_SVC` deploy-key secret).
- `docker-compose.yml`: the stack that `build.yml` starts.
