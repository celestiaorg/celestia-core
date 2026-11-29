package types

import (
	"bytes"
	"io"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/cometbft/cometbft/crypto"
	"github.com/cometbft/cometbft/crypto/batch"
)

const (
	// parallelCommitVerifyMinSigs is the smallest commit verified in parallel.
	parallelCommitVerifyMinSigs = 16
	// parallelCommitVerifyMinChunk is the smallest number of signatures per goroutine.
	parallelCommitVerifyMinChunk = 8
)

// parallelCommitVerify enables the parallel pass in verifyCommitBatch. The
// node sets it at start from config and turns it off when it switches to
// consensus with [blocksync] speedups = "catchup"; it defaults to true.
var parallelCommitVerify atomic.Bool

func init() { parallelCommitVerify.Store(true) }

// SetParallelCommitVerify enables or disables parallel commit verification.
// The node calls it between blocks; results are the same either way.
func SetParallelCommitVerify(enabled bool) {
	parallelCommitVerify.Store(enabled)
}

// ParallelCommitVerifyEnabled reports whether parallel commit verification is on.
func ParallelCommitVerifyEnabled() bool { return parallelCommitVerify.Load() }

// tryParallelVerifyCommitBatch batch-verifies the commit in chunks on up to
// GOMAXPROCS goroutines. It returns true only if verifyCommitBatch (all
// signatures, by index) would return nil; a batch accepts iff all its
// signatures are valid, so all chunks accepting equals the whole batch accepting.
func tryParallelVerifyCommitBatch(
	chainID string,
	vals *ValidatorSet,
	commit *Commit,
	votingPowerNeeded int64,
	ignoreSig func(CommitSig) bool,
	countSig func(CommitSig) bool,
) bool {
	idxs, ok := parallelCommitPrePass(vals, commit, votingPowerNeeded, ignoreSig, countSig)
	if !ok {
		return false
	}

	workers := runtime.GOMAXPROCS(0)
	chunk := max((len(idxs)+workers-1)/workers, parallelCommitVerifyMinChunk)
	proposerKey := vals.GetProposer().PubKey

	var (
		wg     sync.WaitGroup
		failed atomic.Bool
	)
	for start := 0; start < len(idxs); start += chunk {
		part := idxs[start:min(start+chunk, len(idxs))]
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !verifyCommitChunk(chainID, vals, commit, proposerKey, part, &failed) {
				failed.Store(true)
			}
		}()
	}
	wg.Wait()
	return !failed.Load()
}

// parallelCommitPrePass runs the non-signature checks of verifyCommitBatch
// (by index) and returns the indices of the signatures to verify.
func parallelCommitPrePass(
	vals *ValidatorSet,
	commit *Commit,
	votingPowerNeeded int64,
	ignoreSig func(CommitSig) bool,
	countSig func(CommitSig) bool,
) ([]int, bool) {
	n := len(commit.Signatures)
	if n < parallelCommitVerifyMinSigs || len(vals.Validators) != n {
		return nil, false
	}
	idxs := make([]int, 0, n)
	var tallied int64
	for idx, commitSig := range commit.Signatures {
		if ignoreSig(commitSig) {
			continue
		}
		val := vals.Validators[idx]
		if !bytes.Equal(val.Address, commitSig.ValidatorAddress) {
			return nil, false
		}
		idxs = append(idxs, idx)
		if countSig(commitSig) {
			tallied += val.VotingPower
		}
	}
	return idxs, tallied > votingPowerNeeded && len(idxs) > 0
}

// verifyCommitChunk batch-verifies the signatures at idxs. It gives up as soon
// as another chunk has failed, and never checks signatures one by one: a
// failure is reported by the sequential code instead.
func verifyCommitChunk(
	chainID string,
	vals *ValidatorSet,
	commit *Commit,
	proposerKey crypto.PubKey,
	idxs []int,
	failed *atomic.Bool,
) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			ok = false
		}
	}()
	bv, supported := batch.CreateBatchVerifier(proposerKey)
	if !supported || failed.Load() {
		return false
	}
	for _, idx := range idxs {
		signBytes := commit.VoteSignBytes(chainID, int32(idx))
		if err := bv.Add(vals.Validators[idx].PubKey, signBytes, commit.Signatures[idx].Signature); err != nil {
			return false
		}
	}
	if failed.Load() {
		return false
	}
	// Skip the per-signature fallback of Verify when the batch fails.
	if bo, isBatchOnly := bv.(interface{ VerifyBatchOnly(io.Reader) bool }); isBatchOnly {
		return bo.VerifyBatchOnly(crypto.CReader())
	}
	ok, _ = bv.Verify()
	return ok
}
