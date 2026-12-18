package propagation

import (
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	proptypes "github.com/cometbft/cometbft/consensus/propagation/types"
	"github.com/cometbft/cometbft/crypto"
	"github.com/cometbft/cometbft/crypto/merkle"
	"github.com/cometbft/cometbft/libs/bits"
	"github.com/cometbft/cometbft/libs/trace/schema"
	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/proto/tendermint/propagation"
	"github.com/cometbft/cometbft/types"
)

var _ Propagator = (*Reactor)(nil)

const (
	// CompactBlockUID is the unique ID for signatures over the full compact
	// block sign bytes, used before app version 12.
	CompactBlockUID = "compactBlock"
	// CompactBlockDigestUID is the unique ID for signatures over the compact
	// block digest, used from app version 12. A separate ID keeps a signature
	// in one format from being valid in the other.
	CompactBlockDigestUID = "compactBlockDigest"
)

// compactBlockDigestAppVersion is the first app version at which the compact
// block signature covers the digest instead of the full sign bytes. It is
// gated so every node switches format at the same height.
const compactBlockDigestAppVersion uint64 = 12

// compactBlockSignPayload is what gets signed for a compact block.
type compactBlockSignPayload struct {
	uniqueID  string
	signBytes []byte
}

// newCompactBlockSignPayload returns the unique ID and sign bytes for the
// signature format that applies at appVersion.
func newCompactBlockSignPayload(cb *proptypes.CompactBlock, appVersion uint64) (compactBlockSignPayload, error) {
	if appVersion >= compactBlockDigestAppVersion {
		signBytes, err := cb.DigestSignBytes()
		if err != nil {
			return compactBlockSignPayload{}, err
		}
		return compactBlockSignPayload{uniqueID: CompactBlockDigestUID, signBytes: signBytes}, nil
	}

	signBytes, err := cb.SignBytes()
	if err != nil {
		return compactBlockSignPayload{}, err
	}
	return compactBlockSignPayload{uniqueID: CompactBlockUID, signBytes: signBytes}, nil
}

// ProposeBlock is called when the consensus routine has created a new proposal,
// and it needs to be gossiped to the rest of the network.
func (blockProp *Reactor) ProposeBlock(proposal *types.Proposal, block *types.PartSet, txs []proptypes.TxMetaData) error {
	// create the parity data and the compact block
	parityBlock, lastLen, err := types.Encode(block, types.BlockPartSizeBytes)
	if err != nil {
		blockProp.Logger.Error("failed to encode block", "err", err)
		return err
	}

	partHashes := extractHashes(block, parityBlock)
	proofs := extractProofs(block, parityBlock)

	cb := proptypes.CompactBlock{
		Proposal:    *proposal,
		LastLen:     uint32(lastLen),
		BpHash:      parityBlock.Hash(),
		Blobs:       txs,
		PartsHashes: partHashes,
	}

	cb.SetProofCache(proofs)

	blockProp.pmtx.Lock()
	appVersion := blockProp.appVersion
	blockProp.pmtx.Unlock()

	signPayload, err := newCompactBlockSignPayload(&cb, appVersion)
	if err != nil {
		blockProp.Logger.Error("failed to create signature for compact block", "err", err)
		return err
	}

	// NOTE: p2p message sign bytes are prepended with the chain id and UID
	sig, err := blockProp.privval.SignRawBytes(blockProp.chainID, signPayload.uniqueID, signPayload.signBytes)
	if err != nil {
		blockProp.Logger.Error("failed to sign compact block - this may indicate an incompatible KMS version that does not support compact block signing",
			"err", err,
			"height", proposal.Height,
			"round", proposal.Round,
			"chain_id", blockProp.chainID,
			"unique_id", signPayload.uniqueID,
		)
		return err
	}

	cb.Signature = sig

	// save the compact block locally
	blockProp.handleCompactBlock(&cb, blockProp.self, true)

	_, parts, _, has := blockProp.getAllState(proposal.Height, proposal.Round, false)
	if !has {
		panic(fmt.Sprintf("failed to get all state for this node's proposal %d/%d", proposal.Height, proposal.Round))
	}

	parts.SetProposalData(block, parityBlock)

	// distribute equal portions of haves to each of the proposer's peers
	peers := blockProp.getPeers()
	chunks := chunkParts(parts.Parity().BitArray(), len(peers), 1)
	// push the parts no mempool can rebuild (header, evidence, last commit)
	original := parts.Original()
	pushed := make([]*types.Part, 0, maxPushedParts)
	initialPartsMeta := make([]*propagation.PartMetaData, 0, maxPushedParts)
	uncoveredIndexes := uncoveredParts(cb.Blobs, original.Total(), types.BlockPartSizeBytes, cb.LastLen)
	for _, index := range uncoveredIndexes {
		pushed = append(pushed, original.GetPart(int(index)))
	}
	for _, index := range advertisedOriginalParts(uncoveredIndexes, original.Total()) {
		part := original.GetPart(int(index))
		initialPartsMeta = append(initialPartsMeta, &propagation.PartMetaData{Index: part.Index, Hash: part.Proof.LeafHash})
	}
	cbMsg := cb.ToProto()
	for index, peer := range peers {
		// the compact block goes first: it is what lets the peer accept the
		// pushed parts
		if !peer.peer.TrySend(p2p.Envelope{ChannelID: DataChannel, Message: cbMsg}) {
			blockProp.Logger.Debug("failed to send proposal to peer", "peer", peer.peer.ID())
			continue
		}
		schema.WriteProposal(blockProp.traceClient, proposal.Height, proposal.Round, string(peer.peer.ID()), schema.Upload)

		// the pushed parts go before the haves, so the peer already holds them
		// when it reads the haves and doesn't request them again
		for _, part := range pushed {
			e := p2p.Envelope{
				ChannelID: DataChannel,
				Message: &propagation.RecoveryPart{
					Height: proposal.Height,
					Round:  proposal.Round,
					Index:  part.Index,
					Data:   part.Bytes,
					Proof:  *part.Proof.ToProto(),
				},
			}
			if !peer.peer.TrySend(e) {
				blockProp.Logger.Error("failed to push part", "peer", peer.peer.ID(), "height", proposal.Height, "round", proposal.Round, "part", part.Index)
				continue
			}
			schema.WriteBlockPart(blockProp.traceClient, proposal.Height, proposal.Round, part.Index, false, string(peer.peer.ID()), schema.Upload)
		}

		chunkedParts := chunkToPartMetaData(chunks[index], parts.Parity())
		partsMeta := append([]*propagation.PartMetaData{}, initialPartsMeta...)
		partsMeta = append(partsMeta, chunkedParts...)

		e := p2p.Envelope{
			ChannelID: DataChannel,
			Message: &propagation.HaveParts{
				Height: proposal.Height,
				Round:  proposal.Round,
				Parts:  partsMeta,
			},
		}

		if !peer.peer.TrySend(e) {
			blockProp.Logger.Error("failed to send have part", "peer", peer, "height", proposal.Height, "round", proposal.Round)
			continue
		}

		peer.Initialize(cb.Proposal.Height, cb.Proposal.Round, int(parts.Total()))

		for _, part := range partsMeta {
			// since this node is proposing, it already has the data and
			// there's not a lot of reason to update this peer's have
			// state other than to be consistent atm.
			err := peer.SetHave(proposal.Height, proposal.Round, int(part.GetIndex()))
			if err != nil {
				blockProp.Logger.Debug("failed to set have part peer state", "peer", peer, "height", proposal.Height, "round", proposal.Round, "error", err)
				// skip saving the old routine's state if the state here
				// cannot also be saved
				continue
			}

			// this might not get set depending on when the consensus peer
			// state is getting updated. This will result in sending the
			// peer redundant parts :shrug:
			peer.consensusPeerState.SetHasProposalBlockPart(proposal.Height, proposal.Round, int(part.GetIndex()))
		}

		schema.WriteBlockPartState(blockProp.traceClient, proposal.Height, proposal.Round, chunks[index].GetTrueIndices(), true, string(peer.peer.ID()), schema.Upload, "have")
	}
	return nil
}

func extractHashes(blocks ...*types.PartSet) [][]byte {
	total := uint32(0)
	for _, block := range blocks {
		total += block.Total()
	}

	partHashes := make([][]byte, 0, total) // Preallocate capacity
	for _, block := range blocks {
		for i := uint32(0); i < block.Total(); i++ {
			partHashes = append(partHashes, block.GetPart(int(i)).Proof.LeafHash)
		}
	}
	return partHashes
}

func extractProofs(blocks ...*types.PartSet) []*merkle.Proof {
	total := uint32(0)
	for _, block := range blocks {
		total += block.Total()
	}

	proofs := make([]*merkle.Proof, 0, total) // Preallocate capacity
	for _, block := range blocks {
		for i := uint32(0); i < block.Total(); i++ {
			proofs = append(proofs, &block.GetPart(int(i)).Proof)
		}
	}
	return proofs
}

func chunkToPartMetaData(chunk *bits.BitArray, partSet *types.PartSet) []*propagation.PartMetaData {
	partMetaData := make([]*propagation.PartMetaData, 0)
	for _, partIndex := range chunk.GetTrueIndices() {
		part := partSet.GetPart(partIndex)
		if part == nil {
			continue
		}
		partMetaData = append(partMetaData, &propagation.PartMetaData{
			Index: partSet.Total() + uint32(partIndex),
			Hash:  part.Proof.LeafHash,
		})
	}
	return partMetaData
}

// handleCompactBlock adds a proposal to the data routine. This should be called any
// time a proposal is received from a peer or when a proposal is created. If the
// proposal is new, it will be stored and broadcast to the relevant peers.
func (blockProp *Reactor) handleCompactBlock(cb *proptypes.CompactBlock, peer p2p.ID, proposer bool) {
	// Proposers skip validation since they created the block
	if proposer {
		blockProp.processValidatedCompactBlock(cb, peer, proposer)
		return
	}

	// A copy of the compact block already accepted at the current height and
	// round is handled as the accepted one, without verifying it again.
	if accepted := blockProp.acceptedCompactBlock(cb); accepted != nil {
		blockProp.processValidatedCompactBlock(accepted, peer, proposer)
		return
	}

	// Try to validate the compact block
	err := blockProp.validateCompactBlock(cb)
	if errors.Is(err, errInvalidCompactBlock) {
		// It can never become valid, so it is not cached.
		blockProp.Logger.Debug("dropped invalid compact block", "height", cb.Proposal.Height,
			"round", cb.Proposal.Round, "err", err, "peer", peer)
		return
	}
	if err != nil {
		// Validation failed - cache for later if it's for current or future height.
		// We cache because:
		// 1. Future height: we don't know the proposer key yet
		// 2. Current height, wrong round: we may advance to that round later
		// 3. No proposer: proposer key may not be set yet (catchup scenario)
		blockProp.pmtx.Lock()
		currentHeight := blockProp.height
		blockProp.pmtx.Unlock()

		if cb.Proposal.Height >= currentHeight {
			if p := blockProp.getPeer(peer); p != nil {
				if p.StoreUnverifiedProposal(cb) {
					blockProp.Logger.Debug("cached compact block that failed validation",
						"height", cb.Proposal.Height,
						"round", cb.Proposal.Round,
						"currentHeight", currentHeight,
						"err", err,
						"peer", peer)
				}
			}
		}

		return
	}

	blockProp.processValidatedCompactBlock(cb, peer, proposer)
}

// processValidatedCompactBlock handles a compact block that has passed validation.
func (blockProp *Reactor) processValidatedCompactBlock(cb *proptypes.CompactBlock, peer p2p.ID, proposer bool) {
	// generate (and cache) the proofs from the partset hashes in the compact block
	_, err := cb.Proofs()
	if err != nil {
		blockProp.Logger.Error("received invalid compact block", "err", err.Error())
		blockProp.Switch.StopPeerForError(blockProp.getPeer(peer).peer, err, blockProp.String())
		return
	}

	// bind the compact block to its height and round before forwarding: a
	// compact block conflicting with the identity (block hash and part-set
	// header) already stored there must not be forwarded to consensus or
	// gossiped.
	added := blockProp.AddProposal(cb)
	if !added && blockProp.conflictsWith(cb) {
		blockProp.Logger.Info("rejecting compact block conflicting with existing proposal identity",
			"height", cb.Proposal.Height, "round", cb.Proposal.Round, "block_id", cb.Proposal.BlockID, "peer", peer)
		return
	}

	if !proposer {
		// forward each proposal to consensus only once: duplicates of an
		// already forwarded compact block must not fill proposalChan.
		if blockProp.claimForward(cb) {
			select {
			case <-blockProp.ctx.Done():
				return
			case blockProp.proposalChan <- ProposalAndSrc{
				Proposal: cb.Proposal,
				From:     peer,
			}:
			}
		}
		if p := blockProp.getPeer(peer); p != nil {
			p.consensusPeerState.SetHasProposal(&cb.Proposal)
		}
	}

	// the peer that sent the compact block may push the parts no mempool can
	// rebuild
	if p := blockProp.getPeer(peer); p != nil {
		p.GrantPushAllowance(cb)
	}

	if !added {
		return
	}

	if !proposer {
		// forward before recovering locally so peers don't wait on our rebuild.
		// The proposer sends the compact block itself from ProposeBlock,
		// followed by the parts it pushes.
		if !blockProp.broadcastCompactBlock(cb, peer) {
			// a commitment replaced the entry while the proposal waited to
			// be forwarded to consensus.
			return
		}

		// check if we have any transactions that are in the compact block
		blockProp.recoverPartsFromMempool(cb)
	}
}

// recoverPartsFromMempool queries the mempool to see if we can recover any block parts locally.
func (blockProp *Reactor) recoverPartsFromMempool(cb *proptypes.CompactBlock) {
	startTime := time.Now()
	// find the compact block transactions that exist in our mempool
	txsFound := make([]proptypes.UnmarshalledTx, 0, len(cb.Blobs))
	for _, txMetaData := range cb.Blobs {
		txKey, err := types.TxKeyFromBytes(txMetaData.Hash)
		if err != nil {
			blockProp.Logger.Error("failed to decode tx key", "err", err, "tx", txMetaData)
			continue
		}

		tx, has := blockProp.mempool.GetTxByKey(txKey)
		if !has {
			continue
		}

		// the tx is encoded in the block as an entry of Data.Txs (field 1).
		prefix := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.BytesType), uint64(len(tx.Tx)))
		txsFound = append(txsFound, proptypes.UnmarshalledTx{MetaData: txMetaData, Key: txKey, Prefix: prefix, TxBytes: tx.Tx})
	}

	if len(txsFound) == 0 {
		return
	}

	parts, err := proptypes.TxsToParts(txsFound, cb.Proposal.BlockID.PartSetHeader.Total, types.BlockPartSizeBytes, cb.LastLen)
	if err != nil {
		blockProp.Logger.Error("invalid compact block", "err", err)
		return
	}

	_, partSet, _, found := blockProp.getAllState(cb.Proposal.Height, cb.Proposal.Round, false)
	if !found {
		blockProp.Logger.Error("failed to get all state for this node's proposal", "height", cb.Proposal.Height, "round", cb.Proposal.Round)
	}

	proofs, err := cb.Proofs()
	if err != nil {
		blockProp.Logger.Error("failed to get proofs from compact block", "err", err)
		return
	}

	// todo: investigate why this could get hit, it shouldn't ever get hit
	if partSet == nil {
		blockProp.Logger.Error("unexpected nil partset while attempting to reuse transactions from the mempool")
		return
	}

	missing := make([]*types.Part, 0, len(parts))
	for _, p := range parts {
		if partSet.HasPart(int(p.Index)) {
			continue
		}
		p.Proof = *proofs[p.Index]
		missing = append(missing, p)
	}
	added, errs := partSet.AddOriginalParts(missing)

	recovered := make([]*types.Part, 0, len(missing))
	haves := proptypes.HaveParts{
		Height: cb.Proposal.Height,
		Round:  cb.Proposal.Round,
		Parts:  make([]proptypes.PartMetaData, 0),
	}
	for i, p := range missing {
		if errs[i] != nil {
			blockProp.Logger.Error("failed to add locally recovered part", "err", errs[i])
			continue
		}

		if !added[i] {
			blockProp.Logger.Error("failed to add locally recovered part", "part", p.Index)
			continue
		}

		recovered = append(recovered, p)
		haves.Parts = append(haves.Parts, proptypes.PartMetaData{Index: p.Index, Hash: p.Proof.LeafHash})
	}
	// a peer may have asked for one of these parts after a request advertised it.
	blockProp.publishLocalParts(cb.Proposal.Height, cb.Proposal.Round, recovered)
	go blockProp.buildParity(cb, partSet)

	schema.WriteMempoolRecoveredParts(blockProp.traceClient, cb.Proposal.Height, cb.Proposal.Round, len(recovered), time.Since(startTime).Nanoseconds())

	if len(haves.Parts) > 0 {
		blockProp.broadcastHaves(&haves, blockProp.self, int(partSet.Total()))
	}
}

// broadcastCompactBlock gossips the compact block to all peers except from,
// and reports whether it did. This should only be called upon receiving a
// compact block for the first time. The compact block is not gossiped when
// the entry stored for its height and round no longer has its identity. pmtx
// is released before the sends: TrySend only queues the message, so holding
// it across them would make other users of pmtx wait and gain nothing.
func (blockProp *Reactor) broadcastCompactBlock(cb *proptypes.CompactBlock, from p2p.ID) bool {
	blockProp.pmtx.Lock()
	existing := blockProp.proposals[cb.Proposal.Height][cb.Proposal.Round]
	same := existing != nil && sameProposalIdentity(existing, cb)
	blockProp.pmtx.Unlock()
	if !same {
		return false
	}

	e := p2p.Envelope{
		ChannelID: DataChannel,
		Message:   cb.ToProto(),
	}

	peers := blockProp.getPeers()

	for _, peer := range peers {
		if peer.peer.ID() == from {
			continue
		}

		if !peer.peer.TrySend(e) {
			blockProp.Logger.Debug("failed to send proposal to peer", "peer", peer.peer.ID())
			// todo: we need to avoid sending this peer anything else until we can queue this message.
			continue
		}

		schema.WriteProposal(blockProp.traceClient, cb.Proposal.Height, cb.Proposal.Round, string(peer.peer.ID()), schema.Upload)
	}
	return true
}

// chunkParts takes a bit array then returns an array of chunked bit arrays.
func chunkParts(p *bits.BitArray, peerCount, redundancy int) []*bits.BitArray {
	size := p.Size()
	if peerCount == 0 {
		peerCount = 1
	}
	chunkSize := size / peerCount
	// round up to use the ceil
	if size%peerCount != 0 || chunkSize == 0 {
		chunkSize++
	}

	// Create empty bit arrays for each peer
	parts := make([]*bits.BitArray, peerCount)
	for i := 0; i < peerCount; i++ {
		parts[i] = bits.NewBitArray(size)
	}

	chunks := chunkIndexes(size, chunkSize)
	cursor := 0
	for p := 0; p < peerCount; p++ {
		for r := 0; r < redundancy; r++ {
			start, end := chunks[cursor][0], chunks[cursor][1]
			for i := start; i < end; i++ {
				parts[p].SetIndex(i, true)
			}
			cursor++
			if cursor >= len(chunks) {
				cursor = 0
			}
		}
	}

	return parts
}

// chunkIndexes creates a nested slice of starting and ending indexes for each
// chunk. totalSize indicates the number of chunks. chunkSize indicates the size
// of each chunk.
func chunkIndexes(totalSize, chunkSize int) [][2]int {
	if totalSize <= 0 || chunkSize <= 0 {
		panic(fmt.Sprintf("invalid input: totalSize=%d, chunkSize=%d \n", totalSize, chunkSize))
		// return nil // Handle invalid input gracefully
	}

	var chunks [][2]int
	for start := 0; start < totalSize; start += chunkSize {
		end := start + chunkSize
		if end > totalSize {
			end = totalSize // Ensure the last chunk doesn't exceed the total size
		}
		chunks = append(chunks, [2]int{start, end})
	}

	return chunks
}

// errInvalidCompactBlock marks a compact block that fails validation for the
// current height and round, with the proposer known: it can never become
// valid.
var errInvalidCompactBlock = errors.New("invalid compact block for the current height and round")

// validateCompactBlock stateful validation of the compact block.
//
// It does not check PartsHashes, and from app version 12 the signature does
// not cover them. Callers must also call cb.Proofs() to check them against
// the signed roots.
func (blockProp *Reactor) validateCompactBlock(cb *proptypes.CompactBlock) error {
	// read the proposer, height, round, and app version under a single lock so
	// validation never observes a partially updated consensus state.
	blockProp.pmtx.Lock()
	proposer := blockProp.currentProposer
	currentHeight := blockProp.height
	currentRound := blockProp.round
	maxBytes := blockProp.blockMaxBytes
	appVersion := blockProp.appVersion
	blockProp.pmtx.Unlock()
	if proposer == nil {
		return errors.New("nil proposer key")
	}

	if cb.Proposal.Height != currentHeight || (cb.Proposal.Height == currentHeight && cb.Proposal.Round != currentRound) {
		return fmt.Errorf("proposal height %v round %v does not match state height %v round %v", cb.Proposal.Height, cb.Proposal.Round, currentHeight, currentRound)
	}

	if err := blockProp.verifyCompactBlock(cb, proposer, maxBytes, appVersion); err != nil {
		return fmt.Errorf("%w: %w", errInvalidCompactBlock, err)
	}
	return nil
}

// verifyCompactBlock checks cb against the proposer, block size limit and app
// version of the height and round it is for.
func (blockProp *Reactor) verifyCompactBlock(cb *proptypes.CompactBlock, proposer crypto.PubKey, maxBytes int64, appVersion uint64) error {
	// the last part is never empty, and decoding rejects a zero length.
	if cb.LastLen == 0 {
		return errors.New("invalid last length 0")
	}
	if cb.LastLen > types.BlockPartSizeBytes {
		return fmt.Errorf("invalid last length %d > %d", cb.LastLen, types.BlockPartSizeBytes)
	}

	// Verify POLRound, which must be -1 or in range [0, proposal.Round).
	if cb.Proposal.POLRound < -1 ||
		(cb.Proposal.POLRound >= 0 && cb.Proposal.POLRound >= cb.Proposal.Round) {
		return fmt.Errorf("error invalid proposal POL round: %v %v", cb.Proposal.POLRound, cb.Proposal.Round)
	}

	p := cb.Proposal.ToProto()
	// Verify proposal signature
	if !proposer.VerifySignature(
		types.ProposalSignBytes(blockProp.chainID, p), cb.Proposal.Signature,
	) {
		return errors.New("error invalid proposal signature")
	}

	// Validate the proposed block size, derived from its PartSetHeader
	if maxBytes == -1 {
		maxBytes = int64(types.MaxBlockSizeBytes)
	}
	// Calculate the minimum number of block parts needed to store a block of maxBytes size.
	// Each part is BlockPartSizeBytes (64KB) in size. The formula (maxBytes-1)/partSize + 1
	// ensures we round up to the next integer when maxBytes is not evenly divisible by partSize.
	maxBlockPartsCount := (maxBytes-1)/int64(types.BlockPartSizeBytes) + 1
	if int64(cb.Proposal.BlockID.PartSetHeader.Total) > maxBlockPartsCount {
		return fmt.Errorf("proposal block has too many parts: %d > %d", cb.Proposal.BlockID.PartSetHeader.Total, maxBlockPartsCount)
	}

	// validate the compact block signature
	signPayload, err := newCompactBlockSignPayload(cb, appVersion)
	if err != nil {
		return err
	}

	p2pBz, err := types.RawBytesMessageSignBytes(blockProp.chainID, signPayload.uniqueID, signPayload.signBytes)
	if err != nil {
		return err
	}

	if proposer.VerifySignature(p2pBz, cb.Signature) {
		return nil
	}

	return fmt.Errorf("invalid signature over the compact block: height %d round %d", cb.Proposal.Height, cb.Proposal.Round)
}
