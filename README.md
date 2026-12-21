# celestia-core

celestia-core is a fork of [cometbft/cometbft](https://github.com/cometbft/cometbft), an implementation of the Tendermint protocol, with changes for Celestia's data availability layer.

## Relationship to upstream

**Upstream base:** [`cometbft/cometbft` v0.38.17](https://github.com/cometbft/cometbft/releases/tag/v0.38.17). Upstream fixes from later v0.38.x releases are ported one by one. They are not merged. The v0.34-based line (tags `v1.x.y-tm-v0.34.z`) is kept so that celestia-app's multiplexer can run old app versions.

> **Note on version numbers:** Celestia's tags `v0.39.x`, `v0.40.x`, `v0.43.x` and `v0.44.x` are Celestia releases based on upstream v0.38.x (`main` is on v0.38.17). They are **not** upstream CometBFT v0.39 or v0.40. The ABCI, P2P and block protocol versions are the same as upstream: ABCI 2.0.0, P2P 8, Block 11.

**Main changes compared to upstream:**

| Area | Change | Wire or consensus impact |
|---|---|---|
| Data availability | `Header.DataHash` is the root of the data square, not a Merkle root of the txs (see [ADR 008](https://github.com/celestiaorg/celestia-core/blob/v0.34.x-celestia/docs/celestia-architecture/adr-008-updating-to-tendermint-v0.35.x.md?plain=1#L20)). `Data` has `square_size` and `hash`. `PrepareProposal` returns the square size and the data root. Adds `BlobTx` and `IndexWrapper` handling, and share and row proofs. | Consensus |
| Block propagation | A compact-block propagation reactor (`consensus/propagation`) gossips compact blocks, tracks which proposal parts peers have or want, and recovers missing parts. | P2P wire, consensus |
| Mempool | Adds the CAT (content-addressable) mempool with sequence-aware gossip. The clist and priority mempools are removed. | P2P wire |
| ABCI extensions | `QuerySequence`. Extra `CheckTx` fields (address, priority, sequence, execution group). `TimeoutInfo`, `BlockLimits` and `TxUsage`. Snapshot `app_hash` and `app_version`. | ABCI wire |
| Consensus timing | The app sets the timeouts. Precommits can be delayed. Blocks are built ahead of time. Lock info is written to the WAL. | Consensus |
| App-version gates | Some upstream consensus fixes (WeightedMedian, MedianTime skips nil votes) and Celestia rules only start at a set app version, so that old blocks replay the same way. | Consensus |
| Crypto | ML-DSA-65 validator keys, backported from upstream v0.40, with commit size limits for larger signatures. | Consensus |
| RPC and gRPC | `tx_status` and `tx_status_batch`. gRPC `BlockAPI` and `BlobstreamAPI`. gRPC privval with TLS. | No |
| Storage and sync | PebbleDB is the default backend; GoLevelDB is still supported. Compaction. Roll back to a height. Changes to blocksync and statesync. | No |
| Observability | Tracing in `libs/trace`. | No |

To see every change: `git log --no-merges v0.38.17..main`.

See [./docs/celestia-architecture](./docs/celestia-architecture/) for architecture decision records (ADRs) on Celestia modifications.

## Diagram

```ascii
                ^  +-------------------------------+  ^
                |  |                               |  |
                |  |  State-machine = Application  |  |
                |  |                               |  |   celestia-app (built with Cosmos SDK)
                |  |            ^      +           |  |
                |  +----------- | ABCI | ----------+  v
Celestia        |  |            +      v           |  ^
validator or    |  |                               |  |
full consensus  |  |           Consensus           |  |
node            |  |                               |  |
                |  +-------------------------------+  |   celestia-core (fork of CometBFT)
                |  |                               |  |
                |  |           Networking          |  |
                |  |                               |  |
                v  +-------------------------------+  v
```

## Install

See <https://github.com/celestiaorg/celestia-app#install>

## Usage

See <https://github.com/celestiaorg/celestia-app#usage>

## Contributing

This repo intends on preserving the minimal possible diff with [cometbft/cometbft](https://github.com/cometbft/cometbft) to make fetching upstream changes easy. If the proposed contribution is

- **specific to Celestia**: consider if [celestia-app](https://github.com/celestiaorg/celestia-app) is a better target
- **not specific to Celestia**: consider making the contribution upstream in CometBFT

1. [Install Go](https://go.dev/doc/install) 1.23.6+
2. Fork this repo
3. Clone your fork
4. Find an issue to work on (see [good first issues](https://github.com/celestiaorg/celestia-core/issues?q=is%3Aopen+is%3Aissue+label%3A%22good+first+issue%22))
5. Work on a change in a branch on your fork
6. When your change is ready, push your branch and create a PR that targets this repo

PR titles follow [conventional commits](https://www.conventionalcommits.org/en/v1.0.0/) and must start the subject with `[high]`, `[medium]`, or `[low]` to indicate the review thoroughness needed. For example: `fix(mempool)!: [high] reject oversized txs` or `docs: [low] clarify setup instructions`. Don't repeat the tag in the PR description; the title already carries it.

- `[high]`: Deep review for consensus, state transitions, security, or other changes with significant risk. Examples: consensus, mempool/CAT, p2p, ABCI, state and block execution, light client, crypto, and breaking changes.
- `[medium]`: Standard review for code changes with limited impact and well-understood behavior.
- `[low]`: Focused review for straightforward docs, tests, or tooling changes with low risk.

Choose the higher level when unsure. A small diff can still need deep review. CI checks the title format; reviewers should confirm the chosen level. Dependabot uses `[high]` for Go module updates and `[medium]` for GitHub Actions updates. Mergify backport PRs reuse the original PR's title, so they keep its tag. The [required review policy](.github/review-policy.md) documents how the tier sets the number of independent approvals.

### Helpful Commands

```sh
# Build a new CometBFT binary and output to build/comet
make build

# Install CometBFT binary
make install

# Run tests
make test

# If you modified any protobuf definitions in a `*.proto` file then
# you may need to lint, format, and generate updated `*.pb.go` files
make proto-lint
make proto-format
make proto-gen
```

## Branches

`main` is the canonical branch for development. Most PRs should target `main` and optionally be backported to a release branch.

`main` is the development line for the next celestia-app major version. The next `v0.X.x` release branch is cut from `main` for it, so `main` will become `v0.44.x` for celestia-app `v13.x`. Changes intended only for an upcoming celestia-app version, such as behavior gated on a new app version, belong on `main`. Release branches only take backports of fixes that also apply to the celestia-app versions they serve.

| Branch             | Based on CometBFT | Release format          | Used by celestia-app  |
| ------------------ | ----------------- | ----------------------- | --------------------- |
| `main`             | `v0.38.x`         | `v0.44.0` (unreleased)  | `v13.x` (`main`)      |
| `v0.43.x`          | `v0.38.x`         | `v0.43.0`               | `v12.x`               |
| `v0.42.x`          | `v0.38.x`         | `v0.42.0`               | `v10.x` and `v11.x`   |
| `v0.40.x`          | `v0.38.x`         | `v0.40.0`               | `v9.x`                |
| `v0.39.x-celestia` | `v0.38.x`         | `v0.39.0`               | `v6.x` through `v8.x` |
| `v0.38.x-celestia` | `v0.38.x`         | `v1.54.1-tm-v0.38.17`   | `v4.x` and `v5.x`     |
| `v0.34.x-celestia` | `v0.34.x`         | `v1.52.1-tm-v0.34.35`   | `v1.x` through `v3.x` |

Branches cut from `main` after `v0.39.x-celestia` have no `-celestia` suffix. Newer celestia-app versions still depend on `v0.34.x-celestia` to multiplex ABCI v1 requests, via a `github.com/tendermint/tendermint` replace directive.

Until the next release branch is cut, celestia-app `main` may temporarily pin a release from the previous branch (for example a `v0.43.x` release).

The `replace` directives in [celestia-app's `go.mod`](https://github.com/celestiaorg/celestia-app/blob/main/go.mod) are the source of truth for which celestia-core version a given celestia-app branch consumes.

## Releases

Previous releases were formatted: `v<CELESTIA_CORE_VERSION>-tm-v<COMETBFT_VERSION>`.
For example: [`v1.4.0-tm-v0.34.20`](https://github.com/celestiaorg/celestia-core/releases/tag/v1.4.0-tm-v0.34.20) is celestia-core version `1.4.0` based on CometBFT `0.34.20`. `CELESTIA_CORE_VERSION` strives to adhere to [Semantic Versioning](http://semver.org/).

Recent releases after `v0.39.0` do not include the CometBFT version.
