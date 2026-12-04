# Validator signing and transport budgets

ML-DSA-65 uses 1,952-byte public keys and 3,309-byte signatures. These budgets
include the fork's protobuf envelopes, not just signatures. Recognition of the
key type does not enable it: the default validator allowlist remains Ed25519-only.

The socket reader follows CometBFT PR 5985, commit
`1c63985b272163309312dff5fc92f85270df689d`. Its limit is
`MaxVoteExtensionSize + 2*MaxSignatureSize + 1024 = 1,056,218` bytes of protobuf,
up from 10,240. The delimited stream's length prefix is outside that limit.
The same reader bounds requests and responses. No P2P or gRPC cap is increased.

## Supported vote extensions

**Applications must limit extensions to 517,463 bytes or less** to support every
valid scalar encoding, ML-DSA signatures, the consensus channel and WAL replay.
This bound assumes the normal 40-character peer ID and a protobuf-valid timestamp.
It is an end-to-end transport budget, not a new consensus validity rule.

`types.MaxVoteExtensionSize = 1,048,576` remains the historical extended-commit
validation ceiling. Keeping it preserves historical decoding; it is **not** a
claim that a 1 MiB extension can be gossiped or written to the WAL. The current
ABCI ExtendVote path does not enforce the smaller transport budget.

**An oversized extension halts consensus on the validator that produced it.** The
node signs its precommit first and then writes it to the WAL synchronously; the
WAL encoder rejects the record and `writeInternalMsgToWAL` panics, which stops
the consensus routine (`CONSENSUS FAILURE!!!`). It is not a dropped vote. If the
application's extension size is deterministic, every validator halts at the same
height. The threshold also depends on the validator's own signature size: an
ML-DSA validator reaches it roughly 6.5 KB earlier than an Ed25519 validator
(two signatures of 3,309 rather than 64 bytes), so in a mixed set a rotation
alone can halt the rotated validators on an extension size that was fine before.

Activation gate: vote extensions must stay disabled, or the application must
hard-cap them at 517,463 bytes, before ML-DSA is added to the validator
allowlist. Neither a larger signer frame nor chunking changes that constraint.

Worst-case vote protobuf fields, excluding the extension and signatures:

- Type 2; positive int64 height 10; positive int32 round 6.
- BlockID 75: hash 34, part-set field 39 (total 3 and hash 34 inside it).
- Timestamp 19: negative seconds consume ten varint bytes; nanos consume five.
- Validator address 22; nonnegative int32 validator index 6.
- Total 140 bytes. Each 3,309-byte signature adds 3,312 bytes (tag + two-byte length).
- A large extension adds its payload plus 4 bytes (tag + three-byte length).
- Consensus Vote and Message wrappers add 4 bytes each.

Thus the consensus wire message is `extension + 6,776`. Its 524,288-byte cap
alone permits 517,512 extension bytes. The WAL adds 73 bytes: MsgInfo's message
field 4, peer ID 42, WALMessage's field 4, timed message's field 4 and timestamp 19.
The unchanged WAL protobuf bound is 524,312, so `524312 - 6849 = 517463` is the
smaller supported ceiling. At that ceiling the consensus message is 524,239,
WAL protobuf is 524,312 and WAL record is 524,320 (8-byte CRC/length header).
The tests accept this record, replay the vote, and reject one additional byte.

## Measured boundaries

All sizes below are bytes. The tests marshal real schemas and check the configured
bounds. Size-only boundary fixtures deliberately maximize scalars; separate
signing/verification tests use valid cryptographic signatures.

| Boundary | Limit after this change | Measured message | Result |
| --- | ---: | ---: | --- |
| Socket signer | 1,056,218 | Signed 1 MiB extension response 1,055,352; signed retry request with 50-byte chain ID 1,055,404 | Increased from 10,240; both fit |
| Socket GetPubKey response | Same | 1,961 protobuf / 1,963 delimited | Fits |
| Socket proposal | Same | Signed proposal response 3,441; signed retry request 3,493 | Fits |
| Socket raw signature response | Same | 3,315 protobuf / 3,317 delimited | Fits |
| Socket raw request byte boundary | Same | 1,056,218 protobuf / 1,056,221 delimited | Accepted; declared length 1,056,219 rejected before body allocation |
| gRPC receive | 4,194,304 (unchanged default) | Raw request exactly 4,194,304 | Accepted; +1 returns ResourceExhausted |
| Consensus channel | 524,288 (unchanged) | Safe extended vote 524,239; channel-only fixture exactly 524,288 | Packet reassembly accepts cap; cap +1 rejected |
| WAL protobuf | 524,312 (unchanged) | Safe extended vote record 524,312 | Accepted/replayed; cap +1 rejected by encoder and decoder |
| Propagation channel | 524,288 (unchanged) | Compact envelopes 61,496 / 75,640 / 192,056 at 8 / 21 / 128 MiB block limits | Both ML-DSA signatures and 1,000 metadata entries fit |
| Block sync response | 134,217,733 (unchanged) | 60,800,395 / 74,431,883 at 8 / 21 MiB block limits, including 100 maximum supported extensions | Fits with existing pre-decode guards |
| Block sync response at byte cap | Same | Block 81,804,739 + extended commit 52,412,979 + envelopes 15 = 134,217,733 | Exact cap; +1 exceeds it |
| Evidence gossip | 1,048,576 (unchanged) | Duplicate-vote + 100-validator conflicting-light-block list 741,466 | Fits; two such light attacks exceed the cap |
| State-sync light provider | Not a consensus-channel message | 100-validator light block 536,431; commit RPC JSON 456,371 | Protobuf/JSON round trip and light-provider verification pass |

The signer limit leaves 814 bytes beyond the largest measured signed vote retry.
The unsigned signing request is smaller; including signatures covers identical
retries as well. A raw request with a 50-byte chain ID and `compactBlock` UID can
carry 1,056,144 raw bytes at the socket byte cap. Raw requests have no independent
payload-size policy: their enclosing transport limits apply. The gRPC API exposes
only GetPubKey and SignRawBytes; it does not expose vote/proposal signing RPCs.
A gRPC record has a five-byte header outside its receive-message limit. A gRPC
server backed by a socket SignerClient also inherits that socket's smaller limit.

## Celestia compact blocks

App versions before 12 sign the delimited full compact payload under `compactBlock`.
From version 12 they sign the digest payload under `compactBlockDigest`. Both
include the signed proposal and retain chain-ID separation. Raw signing has no
height/round/step anti-double-sign protection; vote/proposal signing still uses
persistent FilePV state. Reconnecting or reloading that state must not reset it.

At the 128 MiB block ceiling there are 2,048 original and 2,048 parity hashes.
Each hash costs 34 bytes. A maximum in-block metadata entry costs 44 bytes plus
its two-byte repeated-field prefix. With 1,000 entries, the 3,435-byte proposal
(plus three-byte wrapper), 34-byte parity root, four-byte last-length field and
3,312-byte compact signature, the compact body is 192,052 and its oneof envelope
is 192,056. The same derivation gives the 8/21 MiB measurements above.

The full sign payload is at most 188,743 bytes for this case; the digest payload
is 3,510. The measured raw request bodies with chain ID `pq-compact` are 188,773
and 3,545 respectively (188,817 and 3,588 including maximum 50-byte chain ID and
socket envelope). This fixes the old socket limit's inability to carry a large
historical full-payload request. Current digest signing already fit 10 KiB.
Digest verification must still verify part hashes against the signed roots;
the digest intentionally omits the part-hash list.

The 1,000-transaction limit starts at app version 11. Earlier versions' much larger
type/count ceiling does not guarantee their compact metadata fits 512 KiB. That
pre-existing channel restriction is preserved and explicitly tested, not widened.
With maximum part hashes and offsets, 8,222 metadata entries give 524,268 bytes;
the next entry gives 524,314 and exceeds the cap. The pre-v11 type/count ceiling
is 2,097,153 entries, so that ceiling is not a transport promise.
The before-12 signature tests use version 11, exercising the historical signature
format with the bounded transaction count.

## Sync, storage and operational limits

Block sync's cap applies to the **whole response**, including the separately
encoded extended commit and all length prefixes. In the exact-cap fixture, the
block and extended-commit fields each have five-byte prefixes, and the response
oneof adds five more. A full 128 MiB block plus maximum extensions does not fit.
Even without extensions, the configured `MaxBlockSizeBytes + 5` cap is not a
promise that a block exactly at the type ceiling plus both wrappers fits. Active
block parameters must leave room for the entire response. The tested normal
21 MiB and reduced 8 MiB configurations have sufficient room at 100 validators.
The reduced-mode test sets the same global block-size ceiling as node startup
and reassembles the block from verified legacy block-part messages. The returned
extended commit signs the returned block, separately from its LastCommit.
Increasing block size or validator count requires recalculating the aggregate.

Existing signature-count, evidence-count, transaction and allocation guards are
unchanged. Tests preserve rejection of excessive commit and extended-commit
counts and nested evidence/validator counts. The state-sync snapshot/chunk caps
remain 4,000,000 / 16,000,000; they carry application snapshot data, not a whole
light block. Light headers and validator sets use the light/RPC provider. HTTP
client/proxy response limits and complete snapshot restoration need deployment
validation; the incoming RPC request-body cap does not bound these responses.

Secret-connection 1 KiB frames and P2P packet payloads are chunking units. A
1,055,352-byte signer response is tested through encrypted secret-connection
frames over an in-memory stream without changing the frame size or P2P identity.

In-memory socket-protocol, gRPC and packet tests complement OS TCP/Unix tests;
they do not certify TLS, OS reconnect behavior, WAN performance or multi-node
catch-up. Run the OS transport suites before merge. Rotation, key activation,
SDK integration, production allowlists and multi-node cutover remain separate gates.
