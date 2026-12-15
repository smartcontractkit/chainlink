# `tools/ci` - Unified CI CLI Tool

`ci` is a Go CLI designed to replace brittle inline bash scripts and complex `jq`/`sed`/`awk` pipelines across CI workflows with typed, tested, and locally reproducible Go subcommands.

## Commands

| Command | Description | Replaces |
|---|---|---|
| `ci version` | Print version information (text or `--json`) | Custom version checks |
| `ci runner spot` | Determine RunsOn runner spot setting based on GitHub events, branches, tags, and queue | Custom runner label logic |
| `ci image resolve` | Resolve Chainlink Docker image URI (ECR public or SDLC) | `.github/scripts/resolve-chainlink-image.sh` |
| `ci ccip resolve-baseline` | Resolve the CCIP release baseline image tag for mixed-version/rollout tests | `.github/scripts/resolve-ccip-release-baseline.sh` |
| `ci changeset check-tags` | Validate semver in changeset frontmatter and check release tags | `.github/scripts/check-changeset-tags.sh` |
| `ci tools matrix` | Generate test target matrix for tools directory | Inline matrix scripts |
| `ci matrix system` | Discover Go system tests and generate matrix for CRE smoke / regression | Inline `grep` + `jq` matrix scripts |
| `ci matrix in-memory` | Parse in-memory test configuration and generate matrix | Inline `jq` matrix scripts |
| `ci matrix ccip` | Generate CCIP system test matrix | Inline `jq` matrix scripts |
| `ci matrix mixed-env` | Generate CRE mixed-environment test matrix | Inline `jq` matrix scripts |
| `ci coverage pr` | Run affected-package diff coverage for any PR | `tools/coverage/patch.sh` |
| `ci coverage publish-pr` | Publish trusted PR comments with nightly artifact links | Inline `gh`/`jq` comment handling |
| `ci coverage collect` | Merge scheduled unit, integration, and E2E artifacts; keep race separate | `tools/coverage/collect.sh` |
| `ci coverage badge` / `ci coverage publish-badge` | Generate and publish the orphan-branch badge | `tools/coverage/badge.py` and inline Git shell |

## Usage

```sh
# Build locally
make ci-cli

# Run
tools/ci/.bin/ci --help
tools/ci/.bin/ci version
tools/ci/.bin/ci version --json
```

## Coverage modes

- Every PR runs the lightweight affected-package diff report. It is a fast spot check, not a substitute for full CI coverage.
- Scheduled `develop` runs collect the heavy unit, integration, and E2E profiles into a 30-day report artifact. The PR comment links the latest nightly baseline artifacts.
- The PR race pass uses `COUNT=5` without coverage. The big nightly race soak uses `COUNT=50` and stores a separate 7-day artifact; race coverage is never merged into normal coverage.
- For an on-demand full PR report, run the desired coverage-producing CI suites (including the `run-e2e-coverage` label when E2E is needed), then dispatch **Coverage Collector** with the PR head as `target_sha` and base as `base_sha`.

## Testing

```sh
go -C tools/ci test ./...
```
