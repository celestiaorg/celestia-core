# ADR 012: Holistic p2p resource budgets

## Changelog

- 2026-11-30: Initial draft

## Status

Proposed

## Context

celestia-core bounds peer traffic per connection and per reactor. Nothing bounds it node-wide.

- **Send side.** Each channel queue is capped by message count, not bytes. A response is loaded from disk and marshalled before the queue is checked.
- **Rate.** Each connection has its own send and receive rate. The app sets it to 200 MiB/s so that 32 MiB blocks propagate within the block time.
- **Receive side.** Each reactor has one processor goroutine and one blocking queue, shared by all peers.
- **Admission.** There are 40 inbound and 10 outbound slots. Inbound peers are never evicted, and bans are keyed by node ID.
- **Liveness.** A peer that stops reading is not detected promptly.

These properties let a peer make a node spend upload, memory and CPU far out of proportion to what the peer sends. They also let one peer slow other peers' traffic. The fixes so far are local: each closes one message path in one reactor and leaves the shape intact. Linear tracks the remaining work under PROTOCO-3970.

Two design gaps sit under all of these issues:

1. **The node spends before it checks it can afford to.** It loads, marshals, decodes and verifies first, and checks queues and validity afterwards.
2. **Fairness is keyed on something free.** Every bound is per peer ID or per connection. A node key is cheap to generate, so each such bound grows with the attacker's identity count instead of being shared.

The audit behind this ADR groups the issues into these root causes:

| # | Root cause |
| --- | --- |
| R1 | Nothing records who asked for what: anything cached or stored is served to any peer, any number of times |
| R2 | Queues are counted in messages, not bytes, and data is marshalled before the queue check |
| R3 | A peer that stops reading is not detected |
| R4 | Each reactor has one blocking queue shared by all peers |
| R5 | Every limit is per connection; there is no node-wide or per-class budget |
| R6 | Admission costs nothing and never evicts |
| R7 | Messages are decoded before they are validated |
| R8 | Per-peer state is not always freed on disconnect |

## Alternative Approaches

| Alternative | Verdict | Why |
| --- | --- | --- |
| A node-wide fair-queuing tree by class, host and peer, with per-channel byte caps and a load-dependent mode | Replaced by this ADR | It needs a scheduler across connections inside MConnection, on the path block propagation depends on. It keyed live part serving per node ID. Against many distinct hosts its hierarchy gives no better share than round-robin. It had about 30 knobs. |
| Receiver-driven credit windows (HTTP/2 or QUIC style) | Rejected | The node at risk is the *sender*, and the window is granted by the remote peer. A new packet type would disconnect every older peer. We keep the server-side half: a cap on outstanding response bytes per connection. |
| A separate pull service for bulk data, like Solana serve-repair, Ethereum req/resp or celestia-node shrex | Not now | It is a wire change with a dual serving path across releases and the largest upstream divergence. Tx, vote and live-part traffic stay in-band anyway, and separation alone does not give fairness. We take one slice: a dedicated catch-up channel. |
| Bitcoin's "one owed response" rule | Adopted as the template | Bitcoin stops reading a peer's next request while a response is owed. It also disconnects a peer whose sends stay blocked, and caps upload node-wide. Mechanisms B and C below follow this rule, with a byte window instead of one message, because block parts need pipelining. |
| A per-connection rate for bulk channels as a stopgap | Dropped | It would add a second rate monitor to MConnection only to delete it later. The node-wide bucket in `consensus/propagation` already exists and can be generalised directly. |
| Numeric peer reputation (gossipsub, Substrate, Tendermint v0.35) | Rejected | Fresh identities start neutral, so scores do not stop Sybils, and honest peers get mis-scored under load. Bitcoin replaced ban scores with disconnect plus discourage. |

## Decision

Replace per-peer and per-reactor resource limits with two abstractions: a **send ledger** and a **per-peer intake**. Both are keyed on budgets an attacker cannot mint for free.

Every response reserves its bytes before any work is done. The reservation is charged to three things: a per-connection memory cap, a node-wide upload rate split into a protected pool and an anonymous pool, and a disk-load semaphore. Every peer gets its own intake queue, drained round-robin, so no peer can block another. Small reactor checks make sure the node serves only what was asked for and could be needed.

No new packet type is added before the optional Phase 3; the catch-up channel is a new channel ID gated by NodeInfo. No scheduler is added across connections.

## Detailed Design

A request clears four cheap gates before the node does any work:

```text
Admission (E)  ->  Per-peer intake (B)  ->  Pairing rule (D)  ->  Send ledger (A)  ->  load, marshal, send
                                                                                         ^
                                                                    Stall watchdog (C) --+
```

### A. Send ledger

`peer.Reserve(ch, class, maxBytes)` runs before any disk read or marshal. If it fails, the node refuses (for example with `NoBlockResponse`) or parks the request. It never loads first and drops later. Response sizes are known up front: `BlockMeta.BlockSize`, the tx length in the pool, the part size, and the maximum chunk size.

A reservation draws on three accounts:

1. **Connection bytes**: at most `W_conn` across all channels, with a small slice reserved for consensus channels. This is the memory bound. It replaces per-channel message counts as the safety limit.
2. **Node-wide rate**: a token bucket `R_bulk` containing a nested anonymous bucket `R_anon`. Trusted and outbound peers draw only on the outer bucket and can borrow idle anonymous tokens. Anonymous peers draw on both, so extra identities split `R_anon` instead of multiplying it.
3. **Load semaphore**: limits concurrent block, chunk and stored-part reads, to about 2 per core and at most half per peer.

**Live block parts go through the ledger too.**

- For trusted and outbound peers the ledger only counts. It never refuses, so propagation on configured links cannot be slowed by it.
- Anonymous peers get about one block per (host, height), and at most `K_live` blocks per height node-wide. `K_live` is derived so that it binds only when the NIC is already full.

### B. Per-peer intake

`BaseReactor` gets one bounded queue per peer, limited in both bytes and count. The existing single processor drains these queues round-robin.

- The receive loop never blocks. When a peer's queue is full, that peer's newest message is dropped before it is decoded.
- Every envelope carries its receive time. Envelopes from a removed peer are discarded.
- In the bulk reactors (blocksync, statesync), the processor skips a peer whose reservations are full. This applies Bitcoin's rule without pausing the socket.
- Consensus's shared message queue gets the same per-peer shape.

### C. Stall close

A connection whose oldest queued message is older than `T` is closed with a neutral reason. `W_conn` already bounds memory, so `T` only reclaims slots and can be minutes long, which no honest slow link trips. A watchdog outside the send loop owns this check.

### D. Pairing rule

Serve no more than the peer asked for and could need, and accept only responses to our own requests. These are small reactor-side checks. An inventory test makes every message type declare its request/response pairing and its maximum size, so a new message type cannot skip the rule.

### E. Admission

- Caps are keyed by host: an exact IPv4 address, or an IPv6 /64.
- A host-keyed ledger limits the accept rate.
- When inbound is full, one random anonymous inbound peer older than 10 minutes is dropped periodically, as geth does.
- A *fault* discourages the host rather than the node ID: the host is preferred for eviction and never dialled.

### Peer classes and faults

- **Trusted** peers are the persistent, unconditional and private peers listed in config. **Outbound** peers are the ones we dialled. **Anonymous** peers are everyone else. Phase 3 can add validator-attested peers to the trusted class.
- A **fault** is a named rule that no honest peer of any supported version can break. A fault disconnects the peer and discourages its host. Everything else is dropped and traced.

### Knobs

There are about eight knobs: `W_conn`, `R_bulk`, `R_anon`, `K_live`, the load semaphore, `T`, the intake size per peer, and the host cap. Each is derived at startup from consensus params (block size, block time, validator count) plus one operator input, the upload bandwidth. A config that the memory budget cannot fund refuses to start.

### MConnection changes

All changes are additive hooks:

- each queued message gets a size, an enqueue time and a release callback;
- `CanSend(ch, size)` checks real byte capacity;
- the stall watchdog;
- a catch-up channel, so that catch-up parts no longer share a channel with live parts. It is gated by NodeInfo.

The per-connection rate monitor stays.

### Phases

| Phase | Ships |
| --- | --- |
| 0 | Pairing checks in the reactors (WantTx, WantParts, blocksync). Check queue room before marshalling, and fix `canSend`. `R_bulk` at the blocksync, statesync and CAT serving sites. Blocksync is the first `Reserve` call site. |
| 1 | A, then C, then B, then the catch-up channel. The ledger first lands as pure accounting. Call sites then move over one at a time, live parts last. |
| 2 | E: host caps, accept rate, rotation, and discourage on fault. |
| 3 | Validator-signed sentry lists (NEAR's shape), *only* if telemetry shows validators starved in the anonymous class. It is a wire change. |

### Invariants

No PR under this ADR may regress any of these properties, and the work is done when all of them hold.

| # | Invariant | Measured by | Pass if |
| --- | --- | --- | --- |
| I1 | Honest pacing does not regress | Geo-distributed 100-validator network with defaults on: block interval p50/p99, propose to commit | Within run-to-run noise of the baseline |
| I2 | Pacing holds under adversarial load | The same network with adversarial peers on every public node | Block interval p99 ≤ 1.1× baseline; no extra rounds |
| I3 | Honest sync stays fast | Blocksync and statesync drain from ≥4 honest peers | ≥90 % of the NIC, or of today's rate if lower |
| I4 | Consensus never waits behind bulk | Vote enqueue-to-wire time under a saturating bulk load | p99 ≤ today's honest-load p99 plus a stated margin |
| I5 | No honest peer is disconnected | 24 h mixed-version network; each fault rule replays old-client traffic | Zero fault closes |
| I6 | Memory is bounded by a formula | Memory-envelope test | `slots × (W_conn + receive caps + intake) + socket buffers + reactor state` |
| I7 | No serving beyond need | Bytes served per (host, item), and anonymous egress | ≤ protocol need × k; anonymous ≤ `R_anon` + `K_live` |
| I8 | Sybils split budgets; they do not multiply them | Simulation: double the identities per host, then double the hosts | Attacker share flat as identities grow; honest share falls at most in proportion to hosts |
| I9 | Limits ship on, with derived defaults | Derivation test from block size, block time, validator count and NIC | Every default ≥ honest need; the sum fits the NIC |
| I10 | No wire break | CI against the previous release | No new packet type; new channels gated by NodeInfo |
| I11 | Bookkeeping is bounded | Churn test with 10k identities | Every per-host and per-peer map stays under its cap and empties when peers leave |

### Implementation guidelines

1. **Phase 0 first**, independent of everything else.
2. **The ledger comes before the stall close.** It lands in MConnection as accounting plus metrics with no behaviour change, and is benchmarked first. Call sites are then wired in this order: blocksync, statesync, CAT, stored parts, live parts.
3. **Intake changes one reactor per PR**, consensus last. Strict priority for consensus channels ships only if I4 fails, as its own PR.
4. **Benchmark before opening a PR.** Every PR carries a two-node drain or memory-harness comparison. Anything touching propagation or consensus also carries a geo-distributed run. Benchmark code stays out of the PRs.
5. **Three single-node acceptance tests:** an inventory test (D), a memory-envelope test (I6) and a derivation test (I9).
6. **Fault rules are version-invariant.** Each carries framing slack, a counted tolerance, a lock-order review of its disconnect path, and a check that no older client emits the pattern. Time checks use the envelope's receive time, never processing time.
7. **Stay close to upstream.** Target the v0.38 MConnection API, keep MConnection edits to additive hooks, and offer `CanSend(ch, size)` and the release hook upstream. Adopt upstream's `MsgBytesFilter`. Keep class policy and eviction in separate files.
8. **Ship enforcement on.** Defaults are derived with about 2× headroom and logged once at startup, with one kill switch per mechanism. Upgrade notes tell validator and sentry operators to list each other as trusted peers.
9. **Observability without per-peer-ID labels:** pool use and refusals by class and reason, queue head age, intake drops per reactor, stall and fault closes per rule.

### Changes on `main` this supersedes

**Revert once the replacement lands:**

| Change | Replaced by |
| --- | --- |
| #3517: CAT-only drop-when-full queueing function. The `TrySend` from #3519 stays | B |
| #3768 / #3813: the evidence reactor's own per-peer waiting budget. The in-list dedupe from #3812 stays | B |
| #3836: the per-channel byte cap on send queues | `W_conn` (A) |
| The `canSend()` heuristic that compares against a constant 1 | Phase 0 fix, then `CanSend(ch, size)` |
| #3358, #3360, #3361, #3362, #3365: comments documenting accepted limits | Removed as each mechanism lands |
| celestia-app#6099: a 200 MiB/s rate floor on every channel | `R_bulk`, after Phase 1 |

**Convert** (the behaviour stays and is re-expressed through the new mechanism):

| Change | Becomes |
| --- | --- |
| #3620: the stored-parts token bucket | Generalised into `R_bulk` / `R_anon` in Phase 0 |
| #3817: stop serving on a failed send | A `Reserve` before serving. The serve cap stays |
| #1657, #2689, #2257, #3543: fixed message-count queue sizes | `W_conn` on the send side; B on the receive side |
| #2636: decoding before the reactor queue | B: queue first, decode in the processor |
| #3678: count-based check before loading a chunk | `Reserve(ch, chunkSize)` |
| #3676: buffer share per peer ID | Keyed by class and host |
| #2686 / #2880: a fixed number of requests per peer ID | An earned per-peer window under a node-wide cap |
| `RecvMessagePrecheck` (#3113, #3227) | The same checks behind upstream's `MsgBytesFilter(chID, src, raw)` |
| #3743 and the PEX request interval, keyed by node ID | Keyed by host (E) |
| celestia-app#7256: the 200 MiB/s default | Kept for consensus and propagation; bulk numbers derived at startup |

**Keep as is:** the #3817 serve cap, part-count and bit-array bounds (#3343, #3344, #3138), per-peer propagation state caps (#3611, #3674), requester-side limits (#1773, #3815), the proposer push allowance (#3474), blocksync response matching (#3608), the bad-vote disconnect (#3600), the CAT out-of-order buffer cap (#3594), and flush coalescing (#3472, #3778, #3780, #3791).

### In-flight PRs

| PR | Verdict |
| --- | --- |
| #3787: per-peer share of the stored-parts bucket | Merge now as a stopgap; revert when `R_anon` and host keying land |
| #3807: backport of #3787 to v0.42.x | Stopgap for v0.42.x |

### Issues this closes

The per-issue descriptions are in Linear, under PROTOCO-3970.

| Root cause | Linear issues | Mechanism |
| --- | --- | --- |
| R1 | PROTOCO-2750, 3906, 3653, 2852, 2762, 2759 (partial), 2055, 3878, 3879 | D, A |
| R2/R3 | PROTOCO-3762, 3974, 1062, 604 | A, C |
| R4 | PROTOCO-3973, 3971, 3915, 3972, 2425 (partial) | B, D |
| R5 | PROTOCO-1749, 1291, 3033, 545–549, 504, 624 | A, B |
| R6 | PROTOCO-3868, 522, 2430, 2787 (partial) | E |
| R7 | PROTOCO-2767, 2761, 2989 (resource half only; decode bounds stay in PROTOCO-3314) | B, D |

This ADR does not close: lifecycle cleanup on disconnect (R8, PROTOCO-2775, 2798), field-level decode bounds and partial-message timeouts (PROTOCO-3314, 2760), or reap-limit work (PROTOCO-3885 family).

## Consequences

### Positive

- Extra identities split each budget instead of multiplying it.
- Memory is bounded by a formula and enforced by a test.
- One peer can no longer stall another peer's traffic.
- One small primitive (`Reserve`) replaces about ten ad-hoc local limits, with about eight derived knobs and no hand tuning.
- MConnection changes are additive, and no scheduler is added across connections.

### Negative

| Limitation | Severity | Mitigation |
| --- | --- | --- |
| Under heavy adversarial load, honest anonymous peers (syncing and full nodes) share `R_anon` with the attacker | Significant; inherent without a stake anchor | Sync from many peers, trusted lists, outbound dialling; Phase 3 |
| Trust depends on operator config: a validator and sentry that do not list each other fall into the anonymous class | Significant until Phase 3 | Upgrade notes, plus a metric for anonymous peers that deliver first-seen votes |
| Attackers with many IPs still occupy the anonymous share and some slots | Acceptable | Bounded, not prevented. Only stake prevents it |
| Anonymous full nodes lose live parts first when the NIC is full | Minor | They fall back to catch-up |
| Legitimacy checks stay per reactor | Acceptable | The inventory test forces every new message type to declare its pairing |
| Host keys and CGNAT or cloud providers | Minor | A shared host only degrades its own share |
| Divergence from upstream in BaseReactor, the switch and admission | Significant; partly inherent | Hooks only in MConnection; generic hooks offered upstream |
| Not yet benchmarked: parameters are derived on paper | Significant for now | The invariants are the benchmark plan |

### Neutral

- Phase 3, if needed, is a Celestia-only wire change.

## References

- Linear: PROTOCO-3970 (umbrella), PROTOCO-3996 (restricted details)
- [Bitcoin eviction](https://github.com/bitcoin/bitcoin/blob/4cf0f7c80cd4/src/node/eviction.cpp#L177-L235); discouragement [#14929](https://github.com/bitcoin/bitcoin/pull/14929), [#19219](https://github.com/bitcoin/bitcoin/pull/19219)
- [libp2p resource manager](https://github.com/libp2p/go-libp2p/blob/8582b880e88e/p2p/host/resource-manager/README.md)
- [Solana SWQoS](https://github.com/anza-xyz/agave/blob/ff649adbe835/streamer/src/nonblocking/swqos.rs#L142-L170) and [serve-repair](https://github.com/anza-xyz/agave/blob/ff649adbe835/core/src/repair/serve_repair.rs)
- [Lighthouse RPC quotas](https://github.com/sigp/lighthouse/blob/57c2abc13078/beacon_node/lighthouse_network/src/rpc/config.rs#L124-L155)
- [geth inbound throttle](https://github.com/ethereum/go-ethereum/blob/bbafd66b66f5/p2p/server.go#L945-L964)
- [Zakura](https://github.com/zakura-core/zakura/tree/64a785f), `docs/specs/peer-message-regulation.md`
- [CometBFT RFC-101: bad peers](https://github.com/cometbft/cometbft/blob/main/docs/references/rfc/rfc-101-p2p-bad-peers-checktx.md)
