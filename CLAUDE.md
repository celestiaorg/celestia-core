# CLAUDE.md

## Project Overview

Celestia-core is a fork of CometBFT (formerly Tendermint) — a BFT consensus engine — with Celestia-specific modifications for data availability. The Go module path is `github.com/cometbft/cometbft`. It maintains minimal divergence from upstream CometBFT.

**Active branches:**
- `main`: Development for the next celestia-app major version (`v13.x`); will be cut as `v0.44.x`
- `v0.43.x`: Release line used by celestia-app `v12.x` (no `-celestia` suffix)
- `v0.42.x`: Used by celestia-app `v10.x` and `v11.x` (no `-celestia` suffix)
- `v0.40.x`: Used by celestia-app `v9.x` (no `-celestia` suffix)
- `v0.39.x-celestia`: Used by celestia-app `v6.x` through `v8.x`

PRs should generally target `main` first, then be backported to the release branches the fix applies to. Mergify handles this via labels: `backport-to-v0.43.x`, `backport-to-v0.42.x`, `backport-to-v0.40.x`, `backport-to-v0.39.x`, `backport-to-v0.38.x`, `backport-to-v0.34.x`. See `.github/mergify.yml` for the full list.

Note that `main`, `v0.43.x`, `v0.42.x`, and `v0.40.x` have diverged from the older release branches in ways that decide whether a backport is even possible — for example the CAT-only mempool (no `clist`) and the `RecvMessagePrecheck` p2p hook exist on `main`, `v0.43.x`, `v0.42.x`, and `v0.40.x` but not on `v0.39.x-celestia`. Check that the code path exists on the target branch before labeling.

## Build Commands

```bash
make build                # Build binary to build/cometbft
make install              # Install to GOBIN
make test                 # Run all unit tests (go test -p 1 -tags deadlock)
make test_race            # Run tests with race detector
make test_cover           # Run tests with coverage
make test_integrations    # Full integration test suite (requires Docker)
make lint                 # Run golangci-lint
make format               # Run gofmt + goimports
make vulncheck            # Run govulncheck
make lint-typo            # Run codespell for typo checking
make proto-gen            # Generate Go code from .proto files
make proto-lint           # Lint protobuf files
make proto-format         # Format protobuf files (requires clang-format)
make mockery              # Generate test mocks
make metrics              # Generate metrics code
```

**Build configuration:** CGO_ENABLED=0 by default. Build tags: `cometbft` (default), `deadlock` (tests), `race`. PebbleDB is the only supported DB backend (since cometbft-db v1.0.4, no build tag needed).

## Code Generation

Celestia-specific ADRs live in `docs/celestia-architecture/`.

**Protobuf:** Definitions live in `proto/tendermint/`. Generated code uses `gogofaster` plugin via buf. After `make proto-gen`, ABCI types are moved to `abci/types/` and gRPC types to `rpc/grpc/`.

## Code Conventions

- Follow [Uber Go Style Guide](https://github.com/uber-go/guide/blob/master/style.md) as baseline
- Import alias conventions: `cmtcfg`, `cmttypes`, `cmtbits` etc. for internal packages; `dbm` for cometbft-db
- "Save"/"Load" for persistence; "Encode"/"Decode" for parsing bytes
- Functions returning functions get `Fn` suffix

## Pull Requests

- Titles: `type(scope)!: [level] subject` ([conventional commits](https://www.conventionalcommits.org/) plus a review level tag), e.g. `fix(mempool): [high] reject oversized txs`. Levels are defined in [README.md#contributing](README.md#contributing); use the higher level when unsure. `[high]` covers consensus, mempool/CAT, p2p, ABCI, state/block execution, light client, crypto, and breaking changes.
- Don't repeat the review tag in the PR description; the title already carries it.
- Keep PR descriptions short. Add a "Note for reviewers" for consensus-affecting, breaking, or migration-required changes.

## Benchmarking

Every PR that changes non-test Go code must be benchmarked against its base branch before it is opened or marked ready, to show it does not regress performance.

- Write a benchmark that targets exactly the code path the PR changes, with realistic inputs; existing benchmarks rarely isolate the change.
- Run that same benchmark on the base commit and on the PR head, on the same machine: `go test -run '^$' -bench <Name> -benchmem -count 10 ./<pkg> > {base,head}.txt`, then `benchstat base.txt head.txt`. If the benchmark calls new APIs, write it against the behaviour both versions share.
- Keep the benchmark code out of the PR diff; put the benchstat summary (or a short before/after table) in the PR description and note that it was run out of tree.
- Fix any statistically significant regression in time, bytes, or allocs per op, or justify it in the PR description.
- Docs, CI, and test-only changes are exempt.

## Changelog

Do not create `CHANGELOG.md` or `.changelog/` entries; use the commit log and GitHub release notes. This overrides older upstream guidance in CONTRIBUTING.md or other docs. Delete changelog files encountered in a branch or PR rather than updating them.

## Security PRs

- For PRs that resolve Hacken bug bounty reports, do not include details about the bug in the PR description. Instead, link to a Linear issue that contains more details on the bug and the link to the Hacken bug bounty report.
