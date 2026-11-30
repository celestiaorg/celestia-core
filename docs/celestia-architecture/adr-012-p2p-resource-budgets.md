# ADR 012: Holistic p2p resource budgets

## Changelog

- 2026-11-30: Initial draft

## Status

Proposed

## Context

Today, celestia-core limits peer traffic one connection at a time and one reactor at a time. Nothing limits the node as a whole.

- **Sending.** Each channel's send queue is capped by the number of messages. A few channels also have a byte cap (#3836), but every cap is local to one channel on one connection. The node still reads a response from disk and encodes it before it checks whether the queue has room.
- **Rate.** Each connection has its own send and receive rate. The app sets this rate to 200 MiB/s so that 32 MiB blocks spread within the block time.
- **Receiving.** Each reactor has one queue, shared by all peers. When the queue is full, every peer waits.
- **Admission.** There are 40 inbound and 10 outbound slots. Inbound peers are never evicted. Bans are tied to node IDs.
- **Liveness.** A peer that stops reading is not detected quickly.

Because of this, a peer can make a node spend far more upload, memory and CPU than the peer itself sends. It can also slow down other peers. Past fixes each closed one message type in one reactor. They did not change the overall shape. Linear tracks the remaining work under PROTOCO-3970.

Two gaps explain most of the issues:

1. **The node does the work first and checks later.** It reads, encodes, decodes and verifies data before it checks queues or whether the request makes sense.
2. **Limits are tied to things that are free to create.** Every limit applies per node ID or per connection. A new node ID is cheap, so an attacker gets one more full limit with each identity.

The issues group into these root causes:

| # | Root cause |
| --- | --- |
| R1 | The node does not track who asked for what, so it serves stored data to anyone, any number of times |
| R2 | Queues count messages, not bytes, and data is encoded before the queue is checked |
| R3 | A peer that stops reading is not detected |
| R4 | Each reactor has one queue shared by all peers |
| R5 | Every limit is per connection; there is no limit for the node as a whole |
| R6 | Connecting costs nothing, and inbound peers are never evicted |
| R7 | Messages are decoded before they are checked |
| R8 | Some per-peer state is not freed when a peer disconnects |

## Alternative Approaches

| Option | Decision | Why |
| --- | --- | --- |
| A node-wide scheduler that shares bandwidth fairly by peer class, host and peer | Not chosen | It needs a scheduler that spans all connections inside MConnection, on the path that block propagation depends on. It also had about 30 settings, and against many distinct hosts it is no fairer than plain round-robin. |
| Receiver-controlled flow control, as in HTTP/2 or QUIC | Not chosen | The node at risk is the one *sending*, and the other side would control the window. A new packet type would also disconnect every older node. We keep one part of the idea: a cap on how many response bytes can be waiting per connection. |
| A separate service for bulk data (like Solana's repair service or celestia-node's shrex) | Not now | It changes the wire protocol, needs two serving paths for several releases, and moves us far from upstream. Txs, votes and live block parts would stay on the existing connections anyway. We take one small piece: a separate channel for catch-up block parts. |
| Bitcoin's "one pending response per peer" rule | Used as the model | Bitcoin does not read a peer's next request until it has answered the last one. It also disconnects a peer whose sends stay stuck, and caps total upload. Parts B and C below follow the same idea. They allow a small byte budget of pending responses instead of exactly one, because block parts need to be sent back to back. |
| A temporary per-connection rate for bulk channels | Not chosen | It would add code to MConnection only to remove it later. The node-wide limiter that already exists in `consensus/propagation` can be reused directly. |
| Peer reputation scores (gossipsub, Substrate, Tendermint v0.35) | Not chosen | New identities start with a neutral score, so scores do not stop an attacker who keeps making new ones. Honest peers also get scored badly under load. Bitcoin dropped ban scores for the same reasons. |

## Decision

Replace the many per-peer and per-reactor limits with two building blocks:

1. a **send ledger**: before doing any work for a response, the node reserves the bytes it will send;
2. a **per-peer intake**: each peer gets its own small receive queue, so no peer can block another.

Both use limits that an attacker cannot multiply by creating new identities. Small checks in the reactors make sure the node only serves what a peer asked for and could need.

No new packet type is added, and no scheduler is added across connections.

## Detailed Design

A request passes four cheap checks before the node does any real work:

```text
Admission (E)  ->  Per-peer intake (B)  ->  Request check (D)  ->  Send ledger (A)  ->  read, encode, send
                                                                                          ^
                                                                    Stall watchdog (C) ---+
```

### A. Send ledger

Before reading from disk or encoding anything, a reactor calls `peer.Reserve(ch, class, maxBytes)`. If there is no room, the node says no (for example with `NoBlockResponse`) or waits. It never does the work first and throws it away later. The size of each response is known in advance: the block size from `BlockMeta`, the tx size from the mempool, the part size, or the maximum chunk size.

Each reservation counts against three limits:

1. **Bytes per connection**: at most `W_conn` bytes can be waiting to be sent on one connection. A small share is kept free for consensus messages. This limit bounds memory, and it replaces the per-channel message counts.
2. **Upload rate for the whole node**: one rate limit, `R_bulk`, with a smaller limit, `R_anon`, inside it for unknown peers. Known peers and peers we dialled use only the outer limit and can use spare capacity from the inner one. Unknown peers use both. More identities therefore share `R_anon`; they cannot multiply it.
3. **Disk reads**: a cap on how many block, chunk and stored-part reads run at once (about two per CPU core, and at most half of them for one peer).

**Live block parts use the ledger too.**

- For known peers and peers we dialled, live parts skip the rate limits, so the ledger cannot slow down block propagation between configured nodes. They still count against `W_conn`: if such a peer's queue is full, the part waits, and a peer that stays stuck is closed by the stall check (C).
- Unknown peers get about one block's worth of parts per host and height, and at most `K_live` blocks' worth per height across the whole node. `K_live` is set so that this only kicks in when the network card is already full.

### B. Per-peer intake

`BaseReactor` gets one small queue per peer, limited by bytes and by message count. The reactor's existing worker takes messages from these queues in turn, one peer after another.

- Receiving never blocks. When a peer's queue is full, that peer's newest message is dropped before it is decoded.
- Every message records when it arrived. Messages from a peer that has left are discarded.
- In blocksync and statesync, the worker skips a peer that already has as much reserved as it is allowed. This follows Bitcoin's rule without stopping reads on the connection.
- The consensus reactor's shared queue gets the same per-peer shape, with one difference. A consensus sender marks a vote as delivered once it is queued and does not send it again in that round, so a dropped vote would be lost. Consensus messages are therefore never dropped. Their per-peer queue is sized from protocol limits (validators × rounds kept), and a peer that overflows it is disconnected with a neutral reason, which resets the gossip state on both sides.
- Other reactors already recover from a dropped message: propagation re-requests missing parts, blocksync and statesync retry on timeout, evidence is re-sent periodically, and mempool gossip is best effort.

### C. Stall close

If the oldest message waiting on a connection is older than `T`, the connection is closed. This is not treated as misbehaviour. Since `W_conn` already bounds memory, `T` only frees the slot and can be several minutes, which no honest slow link will hit. A separate watchdog runs this check.

### D. Request check

Serve no more than the peer asked for and could need. Accept only responses to requests we made. These are small checks in each reactor. A test lists every message type and requires it to declare whether it is a request or a response, and its maximum size. A new message type cannot skip the check without failing that test.

### E. Admission

- Limits are tied to the host: one IPv4 address, or one IPv6 /64.
- A per-host limit on how often new connections are accepted.
- When inbound slots are full, the node regularly drops one random unknown inbound peer that has been connected for more than 10 minutes, as geth does.
- When a peer clearly misbehaves, the node lowers trust in its host rather than its node ID: that host is evicted first and never dialled.

### Peer classes and misbehaviour

- **Known** peers are the persistent, unconditional and private peers set in config. **Dialled** peers are the ones we connected to. **Unknown** peers are everyone else.
- **Misbehaviour** means breaking a named rule that no honest node of any supported version can break. It leads to a disconnect and lower trust in the host. Anything else is dropped and logged at trace level.

### Settings

There are about eight settings: `W_conn`, `R_bulk`, `R_anon`, `K_live`, the disk-read cap, `T`, the intake size per peer, and the per-host cap. The node computes each one from consensus parameters (block size, block time, number of validators) and one operator setting, the upload bandwidth. It computes them at startup and again whenever a committed block changes those parameters or the validator set. Limits never drop below what honest traffic needs. If a change no longer fits the memory budget, the node accepts fewer unknown inbound peers and raises an alert; it never refuses honest traffic. At startup, a config whose memory needs do not fit refuses to start.

### MConnection changes

Only additions:

- each queued message records its size, the time it was queued, and a callback that frees its reservation;
- `CanSend(ch, size)` checks real free space in bytes;
- the stall watchdog;
- a catch-up channel, so catch-up block parts no longer share a channel with live ones. Older nodes that don't advertise it keep using the old channel.

The per-connection rate limit stays as it is.

### Phases

| Phase | What ships |
| --- | --- |
| 0 | Request checks in the reactors (WantTx, WantParts, blocksync). Check queue room before encoding, and fix `canSend`. Apply `R_bulk` where blocksync, statesync and the CAT mempool serve data. Blocksync is the first user of `Reserve`. |
| 1 | The send ledger, then the stall close, then the per-peer intake, then the catch-up channel. The ledger first only counts, with no change in behaviour. Then reactors move to it one by one, live block parts last. |
| 2 | Admission: per-host limits, accept rate, peer rotation, and lower trust in misbehaving hosts. |

### Rules the work must respect

No PR under this ADR may make any of these worse. The work is done when all of them hold.

| # | Rule | How we check it | Passes when |
| --- | --- | --- | --- |
| 1 | Normal block times do not get slower | Geo-distributed 100-validator network with default settings: block time p50 and p99, proposal to commit | Within normal run-to-run variation |
| 2 | Block times hold under attack | The same network with hostile peers on every public node | Block time p99 at most 1.1× the baseline, and no extra rounds |
| 3 | Honest syncing stays fast | Blocksync and statesync from at least 4 honest peers | At least 90 % of the network card, or of today's speed if that is lower |
| 4 | Consensus messages never wait behind bulk data | Time from queueing a vote to sending it, under full bulk load | p99 no worse than today's normal p99 plus a stated margin |
| 5 | No honest peer gets disconnected | 24 h network mixing old and new versions; each misbehaviour rule is tested against old-version traffic | Zero disconnects for misbehaviour |
| 6 | Memory has a known upper bound | A memory test | Never above `slots × (W_conn + receive limits + intake) + socket buffers + reactor state` |
| 7 | The node serves no more than needed | Bytes served per host and item, and upload to unknown peers | At most what the protocol needs × k; unknown peers at most `R_anon` + `K_live` |
| 8 | New identities don't add capacity | Simulation: double the identities per host, then double the hosts | Attacker's share stays flat as identities grow; honest share falls at most in proportion to hosts |
| 9 | Limits are on by default, with computed values | A test that computes defaults from block size, block time, validators and network card | Every default covers honest needs, and the total fits the network card |
| 10 | Nothing breaks on the wire | CI against the previous release | No new packet type; new channels only used when the peer advertises them |
| 11 | Bookkeeping stays small | Test with 10,000 identities joining and leaving | Every per-host and per-peer table stays under its limit and empties when peers leave |

### How to implement it

1. **Phase 0 first.** It does not depend on anything else.
2. **Send ledger before stall close.** Add the ledger to MConnection as counting plus metrics, with no change in behaviour, and benchmark it. Then move reactors over in this order: blocksync, statesync, CAT, stored parts, live parts.
3. **Per-peer intake one reactor per PR**, consensus last. Give consensus channels strict priority only if rule 4 fails, in its own PR.
4. **Benchmark before opening a PR.** Every PR includes a before/after run: two nodes syncing, or the memory test. Anything that touches propagation or consensus also includes a geo-distributed run. Benchmark code is not part of the PR.
5. **Three single-node tests act as acceptance tests:** the message-type list (D), the memory bound (rule 6) and the computed defaults (rule 9).
6. **Misbehaviour rules must hold across versions.** Each one allows for framing overhead and a small tolerance. Each one gets a lock-order review of its disconnect path and a check that no older version sends that pattern. Time checks use the time a message arrived, not the time it was processed.
7. **Stay close to upstream.** Target the v0.38 MConnection API. Keep MConnection changes to additions, and offer `CanSend(ch, size)` and the release callback upstream. Use upstream's `MsgBytesFilter`. Keep peer-class and eviction logic in separate files.
8. **Turn limits on by default.** Computed defaults leave about 2× headroom and are logged once at startup. Each part can be switched off on its own. Upgrade notes tell validators and sentries to list each other as persistent or private peers.
9. **Metrics without per-peer-ID labels:** limit usage and refusals by class and reason, age of the oldest queued message, intake drops per reactor, and stall and misbehaviour disconnects per rule.

### Changes on `main` this replaces

**To remove once the replacement lands:**

| Change | Replaced by |
| --- | --- |
| #3517: the CAT-only "drop when the queue is full" function. The `TrySend` from #3519 stays | B |
| #3768 / #3813: the evidence reactor's own per-peer waiting limit. The duplicate check from #3812 stays | B |
| #3836: the per-channel byte limit on send queues | `W_conn` (A) |
| The `canSend()` check that compares against a constant 1 | Phase 0 fix, then `CanSend(ch, size)` |
| #3358, #3360, #3361, #3362, #3365: comments that accept known limits | Removed as each part lands |
| celestia-app#6099: the 200 MiB/s minimum rate on every channel | `R_bulk`, after Phase 1 |

**To rewrite using the new parts (same behaviour, new mechanism):**

| Change | Becomes |
| --- | --- |
| #3620: the rate limit on serving stored parts | Part of `R_bulk` / `R_anon` in Phase 0 |
| #3817: stop serving when a send fails | A `Reserve` before serving. The limit on how often a part is served stays |
| #1657, #2689, #2257, #3543: fixed queue sizes in messages | `W_conn` for sending; B for receiving |
| #2636: decoding before the reactor queue | B: queue first, decode in the worker |
| #3678: checking the message count before reading a chunk | `Reserve(ch, chunkSize)` |
| #3676: buffer share per node ID | Per class and host |
| #2686 / #2880: a fixed number of requests per node ID | A per-peer allowance that grows with good deliveries, under a node-wide cap |
| `RecvMessagePrecheck` (#3113, #3227) | The same checks behind upstream's `MsgBytesFilter(chID, src, raw)` |
| #3743 and the PEX request interval, both per node ID | Per host (E) |
| celestia-app#7256: the 200 MiB/s default | Kept for consensus and propagation; bulk limits computed at startup |

**To keep as is:** the #3817 limit on how often a part is served, part-count and bit-array limits (#3343, #3344, #3138), per-peer propagation state limits (#3611, #3674), requester-side limits (#1773, #3815), the proposer push allowance (#3474), blocksync response matching (#3608), disconnect on bad vote signatures (#3600), the CAT out-of-order buffer limit (#3594), and flush batching (#3472, #3778, #3780, #3791).

### Open PRs

| PR | Plan |
| --- | --- |
| #3787: gives each peer a share of the stored-parts rate limit | Merge now as a stopgap; remove when `R_anon` and per-host limits land |
| #3807: backport of #3787 to v0.42.x | Stopgap for v0.42.x |

### Issues this closes

Each issue's description is in Linear, under PROTOCO-3970.

| Root cause | Linear issues | Fixed by |
| --- | --- | --- |
| R1 | PROTOCO-2750, 3906, 3653, 2852, 2762, 2759 (in part), 2055, 3878, 3879 | D, A |
| R2, R3 | PROTOCO-3762, 3974, 1062, 604 | A, C |
| R4 | PROTOCO-3973, 3971, 3915, 3972, 2425 (in part) | B, D |
| R5 | PROTOCO-1749, 1291, 3033, 545–549, 504, 624 | A, B |
| R6 | PROTOCO-3868, 522, 2430, 2787 (in part) | E |
| R7 | PROTOCO-2767, 2761, 2989 (only the resource part; decode limits stay in PROTOCO-3314) | B, D |

Not closed by this ADR: freeing per-peer state on disconnect (R8, PROTOCO-2775, 2798), decode limits and timeouts for half-received messages (PROTOCO-3314, 2760), and reap-limit work (the PROTOCO-3885 family).

## Consequences

### Positive

- New identities share the limits instead of each getting their own.
- Memory has a known upper bound, checked by a test.
- One peer can no longer slow down another peer.
- One small building block (`Reserve`) replaces about ten separate local limits. There are about eight settings, all computed, with no hand tuning.
- MConnection only gets additions, and no scheduler is added across connections.

### Negative

| Limitation | How bad | What helps |
| --- | --- | --- |
| Under heavy attack, honest unknown peers (syncing and full nodes) share `R_anon` with the attacker | Significant, and true of any design that cannot tell honest strangers from hostile ones | Syncing from many peers, configured peer lists, and dialling out |
| Protection depends on config: a validator and its sentry that don't list each other are treated as unknown | Significant | Upgrade notes, plus a metric that flags unknown peers that deliver new votes first |
| An attacker with many IP addresses still takes part of the unknown peers' share and some slots | Acceptable | Bounded, not prevented. Only identities backed by stake would prevent it, which is out of scope here |
| When the network card is full, unknown full nodes lose live block parts first | Minor | They catch up through the catch-up path |
| Request checks still live in each reactor | Acceptable | The message-type test makes every new message declare whether it is a request or a response |
| Several nodes behind one address (CGNAT, cloud) share one host's limits | Minor | They share a lower limit but are not cut off |
| More differences from upstream in BaseReactor, the switch and admission | Significant | MConnection only gets additions, and the generic parts are offered upstream |
| Not benchmarked yet: the settings are worked out on paper | Significant for now | The rules above are the benchmark plan |

### Neutral

- Validators and sentries must list each other in config to get the protected share; nothing changes for operators who already do.

## References

- Linear: PROTOCO-3970 (umbrella), PROTOCO-3996 (restricted details)
- [Bitcoin eviction](https://github.com/bitcoin/bitcoin/blob/4cf0f7c80cd4/src/node/eviction.cpp#L177-L235); discouragement [#14929](https://github.com/bitcoin/bitcoin/pull/14929), [#19219](https://github.com/bitcoin/bitcoin/pull/19219)
- [libp2p resource manager](https://github.com/libp2p/go-libp2p/blob/8582b880e88e/p2p/host/resource-manager/README.md)
- [Solana SWQoS](https://github.com/anza-xyz/agave/blob/ff649adbe835/streamer/src/nonblocking/swqos.rs#L142-L170) and [serve-repair](https://github.com/anza-xyz/agave/blob/ff649adbe835/core/src/repair/serve_repair.rs)
- [Lighthouse RPC quotas](https://github.com/sigp/lighthouse/blob/57c2abc13078/beacon_node/lighthouse_network/src/rpc/config.rs#L124-L155)
- [geth inbound throttle](https://github.com/ethereum/go-ethereum/blob/bbafd66b66f5/p2p/server.go#L945-L964)
- [Zakura](https://github.com/zakura-core/zakura/tree/64a785f), `docs/specs/peer-message-regulation.md`
- [CometBFT RFC-101: bad peers](https://github.com/cometbft/cometbft/blob/main/docs/references/rfc/rfc-101-p2p-bad-peers-checktx.md)
