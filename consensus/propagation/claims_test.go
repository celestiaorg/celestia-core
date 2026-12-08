package propagation

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	proptypes "github.com/cometbft/cometbft/consensus/propagation/types"
	"github.com/cometbft/cometbft/libs/bits"
	cmtrand "github.com/cometbft/cometbft/libs/rand"
	propproto "github.com/cometbft/cometbft/proto/tendermint/propagation"
	"github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/types"
)

// claimFixture is a catch-up entry for a real block with peers at its height and the
// retry scan stopped.
type claimFixture struct {
	r      *Reactor
	peers  []*recordingPeer
	parts  *types.PartSet
	entry  *proposalData
	height int64
}

// newClaimFixture returns a fixture with a fixed window and the given peers, holding
// every part but missing.
func newClaimFixture(t *testing.T, peers, window int, missing ...int) *claimFixture {
	setRetryWindow(t, window, window)
	reactors, switches := testBlockPropReactors(1, defaultTestP2PConf())
	stopSwitchesOnCleanup(t, switches)
	r := reactors[0]
	r.ticker.Stop()
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })
	prop, parts, _, _ := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	f := &claimFixture{r: r, parts: parts, height: prop.Height}
	f.entry = addCatchupEntry(r, prop.Height, 0, parts.Header())
	if missing != nil {
		skip := make(map[int]bool)
		for _, i := range missing {
			skip[i] = true
		}
		for i := 0; i < int(parts.Total()); i++ {
			if !skip[i] {
				_, err := f.entry.block.AddOriginalPart(parts.GetPart(i))
				require.NoError(t, err)
			}
		}
	}
	for i := 0; i < peers; i++ {
		f.addPeer(t, 10)
	}
	return f
}

func (f *claimFixture) addPeer(t *testing.T, height int64) *PeerState {
	rp := addRecordingPeer(t, f.r, 0)
	ps := f.r.getPeer(rp.ID())
	ps.SetConsensusPeerState(&MockPeerStateEditor{height: height})
	f.peers = append(f.peers, rp)
	return ps
}

func (f *claimFixture) ps(peer int) *PeerState { return f.r.getPeer(f.peers[peer].ID()) }

// asked returns the parts outstanding at the peer at height.
func (f *claimFixture) asked(peer int, height int64) []int {
	reqs, has := f.ps(peer).GetRequests(height, 0)
	if !has {
		return nil
	}
	return reqs.GetTrueIndices()
}

// deliver hands the reactor part i of the entry from the given peer.
func (f *claimFixture) deliver(peer, i int) {
	f.deliverAt(peer, f.height, i)
}

// deliverAt hands the reactor part i of the entry at height from the given peer.
func (f *claimFixture) deliverAt(peer int, height int64, i int) {
	part := f.parts.GetPart(i)
	f.r.handleRecoveryPart(f.peers[peer].ID(), &proptypes.RecoveryPart{Height: height, Round: 0, Index: part.Index, Data: part.Bytes, Proof: &part.Proof})
}

// age moves the peer's last request and requested part at height back by d.
func (f *claimFixture) age(peer int, height int64, d time.Duration) {
	ageRequests(f.ps(peer), height, 0, d)
}

// setRate makes n both the peer's rate and its held rate, see fillRate.
func setRate(ps *PeerState, n int) {
	ps.mtx.Lock()
	defer ps.mtx.Unlock()
	fillRate(ps, n, time.Now())
}

// fillRate replaces the peer's credited parts by rateSamples, or n if fewer, each 1/n s after
// the one before, the last at last, as if it had sent n. The caller must hold mtx.
func fillRate(ps *PeerState, n int, last time.Time) {
	ps.nCredits = 0
	if n == 0 {
		return
	}
	gap := time.Second / time.Duration(n)
	for i := range min(n, rateSamples) {
		ps.credits[i] = credit{at: last.Add(-time.Duration(min(n, rateSamples)-1-i) * gap), busy: gap}
	}
	ps.nCredits = n
}

// creditAt credits the peer for a part of an entry asked at askedAt, sent at at.
func creditAt(ps *PeerState, askedAt, at time.Time) {
	ps.mtx.Lock()
	defer ps.mtx.Unlock()
	ps.creditLocked(at, askedAt, time.Time{}, false, true)
}

func requireDisjoint(t *testing.T, a, b []int) {
	t.Helper()
	for _, x := range a {
		require.NotContains(t, b, x)
	}
}

// claimants returns the peers holding requests at height and every part asked of them.
func (f *claimFixture) claimants(height int64) (n int, all []int) {
	for i := range f.peers {
		if asked := f.asked(i, height); len(asked) > 0 {
			n++
			all = append(all, asked...)
		}
	}
	return n, all
}

// TestClaimWindowBoundsWant asserts that a catch-up want asks one peer for at most its
// window of the lowest missing parts.
func TestClaimWindowBoundsWant(t *testing.T) {
	f := newClaimFixture(t, 1, 4)
	require.Greater(t, int(f.parts.Total()), 4)
	f.r.retryWants()
	require.Equal(t, []int{0, 1, 2, 3}, f.asked(0, f.height))
	require.Equal(t, 1, f.peers[0].sentWants())
}

// TestClaimantsHoldDisjointSlices asserts that at most the claimant limit of peers hold
// requests at an entry, each a disjoint window.
func TestClaimantsHoldDisjointSlices(t *testing.T) {
	f := newClaimFixture(t, 6, 4)
	setRetryClaimants(t, 4)
	require.Greater(t, int(f.parts.Total()), 6*4)
	f.r.retryWants()
	n, all := f.claimants(f.height)
	require.Equal(t, 4, n)
	require.ElementsMatch(t, []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}, all)

	f.r.retryWants()
	n, all = f.claimants(f.height)
	require.Equal(t, 4, n, "full windows are not topped up")
	require.Len(t, all, 16)
}

// TestCatchupDefaults asserts the shipped catch-up bounds: adaptive windows of 32 to 256
// parts, 8 claimants and a 2 s claim timeout.
func TestCatchupDefaults(t *testing.T) {
	require.Equal(t, 32, RetryWindowMin)
	require.Equal(t, 256, RetryWindowMax)
	require.Equal(t, 8, RetryClaimants)
	require.Equal(t, 2*time.Second, CatchupRequestTimeout)
}

// TestRefillAtHalfWindow asserts that a claimant is asked for the next unclaimed parts
// once half its window arrived, up to its window.
func TestRefillAtHalfWindow(t *testing.T) {
	f := newClaimFixture(t, 1, 4)
	t.Cleanup(f.ps(0).cancel)
	go f.r.requestFromPeer(f.ps(0))
	f.r.retryWants()
	require.Equal(t, []int{0, 1, 2, 3}, f.asked(0, f.height))

	f.deliver(0, 0)
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, 1, f.peers[0].sentWants(), "three of four outstanding is above half")

	f.deliver(0, 1)
	require.Eventually(t, func() bool { return f.peers[0].sentWants() == 2 }, time.Second, 5*time.Millisecond)
	require.Equal(t, []int{2, 3, 4, 5}, f.asked(0, f.height))
}

// TestAdaptiveWindowFollowsRate asserts that the window is one second of the peer's
// credited rate, clamped to the window bounds.
func TestAdaptiveWindowFollowsRate(t *testing.T) {
	f := newClaimFixture(t, 3, 4)
	setRetryWindow(t, 4, 8)
	setRate(f.ps(0), 6)
	setRate(f.ps(1), 100)
	require.Equal(t, 6, f.r.window(f.ps(0)))
	require.Equal(t, 8, f.r.window(f.ps(1)), "capped at the maximum")
	require.Equal(t, 4, f.r.window(f.ps(2)), "an unmeasured peer starts at the minimum")

	// the rate is of the time the peer was busy: idle before an ask does not count.
	ps, asked := f.ps(2), time.Now().Add(-time.Minute)
	for i := 1; i <= 7; i++ {
		creditAt(ps, asked, asked.Add(time.Duration(i)*time.Second/7))
	}
	require.Equal(t, 7, f.r.window(ps), "7 parts over the second after the ask")
	asked = time.Now().Add(-10 * time.Second)
	creditAt(ps, asked, asked.Add(time.Second/7))
	require.Equal(t, 7, f.r.window(ps), "a part 50 s later, 1/7 s after its ask")

	setRetryClaimants(t, 1)
	f.ps(1).SetConsensusPeerState(&MockPeerStateEditor{height: 0})
	f.ps(2).SetConsensusPeerState(&MockPeerStateEditor{height: 0})
	f.r.retryWants()
	require.Len(t, f.asked(0, f.height), 6)
}

// TestSortedUnfinishedAscending asserts that the scan visits entries by ascending height,
// then round, although the cache is a map.
func TestSortedUnfinishedAscending(t *testing.T) {
	reactors, switches := testBlockPropReactors(1, defaultTestP2PConf())
	stopSwitchesOnCleanup(t, switches)
	r := reactors[0]
	r.ticker.Stop()
	for _, h := range []int64{7, 3, 5, 1, 6, 2, 4} {
		addCatchupEntry(r, h, 0, types.PartSetHeader{Total: 4, Hash: []byte{byte(h)}})
	}
	addCatchupEntry(r, 4, 2, types.PartSetHeader{Total: 4, Hash: []byte{42}})
	entries := r.sortedUnfinished()
	got := make([][2]int64, 0, len(entries))
	for _, prop := range entries {
		got = append(got, [2]int64{prop.compactBlock.Proposal.Height, int64(prop.compactBlock.Proposal.Round)})
	}
	require.Equal(t, [][2]int64{{1, 0}, {2, 0}, {3, 0}, {4, 0}, {4, 2}, {5, 0}, {6, 0}, {7, 0}}, got)
}

// TestHigherEntryWaitsForLowerClaims asserts that an entry gains claimants only once no
// lower entry has unclaimed parts.
func TestHigherEntryWaitsForLowerClaims(t *testing.T) {
	f := newClaimFixture(t, 1, 4)
	next := f.height + 1
	addCatchupEntry(f.r, next, 0, f.parts.Header())
	f.r.retryWants()
	require.Equal(t, []int{0, 1, 2, 3}, f.asked(0, f.height))
	require.Empty(t, f.asked(0, next), "the lower entry still has unclaimed parts")

	setRetryWindow(t, 64, 64)
	setRate(f.ps(0), 100) // a backlog above both entries
	f.r.retryWants()
	require.Len(t, f.asked(0, f.height), int(f.parts.Total()))
	require.Len(t, f.asked(0, next), int(f.parts.Total()), "the lower entry is fully claimed")
}

// TestClaimExpiresOnlyIfAnotherPeerDelivered asserts that a claim expires after the
// timeout only if another peer sent a requested part meanwhile, else after twice it.
func TestClaimExpiresOnlyIfAnotherPeerDelivered(t *testing.T) {
	timeout := CatchupRequestTimeout
	t.Run("another peer delivered", func(t *testing.T) {
		f := newClaimFixture(t, 2, 4)
		f.r.retryWants()
		first := f.asked(0, f.height)
		f.age(0, f.height, 3*timeout/2)
		f.r.scan()
		require.Equal(t, first, f.asked(0, f.height), "no peer delivered: the link may be stalled")

		f.deliver(1, f.asked(1, f.height)[0])
		f.r.scan()
		requireDisjoint(t, f.asked(0, f.height), first)
	})
	t.Run("global stall", func(t *testing.T) {
		f := newClaimFixture(t, 2, 4)
		f.r.retryWants()
		first := f.asked(0, f.height)
		f.age(0, f.height, 2*timeout)
		f.r.scan()
		requireDisjoint(t, f.asked(0, f.height), first)
		require.False(t, f.ps(0).Claim(f.height, 0).refused)
	})
}

// TestRefillNeverAsksDeliveredPart asserts that a refill does not ask for a part another
// claimant delivered while the refill read the claims: added, then its request cleared.
func TestRefillNeverAsksDeliveredPart(t *testing.T) {
	f := newClaimFixture(t, 2, 16, 0, 1)
	claimant, refiller, total := f.ps(0), f.ps(1), int(f.parts.Total())
	claimant.AddRequests(f.height, 0, createBitArray(2*total, []int{0}))
	refiller.AddRequests(f.height, 0, createBitArray(2*total, []int{1}))
	claimant.mtx.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.r.refill(refiller, f.height, 0)
	}()
	time.Sleep(100 * time.Millisecond) // the refill waits to read the claimant's claim
	_, err := f.entry.block.AddOriginalPart(f.parts.GetPart(0))
	require.NoError(t, err)
	claimant.state[f.height][0].requests.SetIndex(0, false)
	claimant.mtx.Unlock()
	<-done
	require.Zero(t, f.peers[1].sentWants(), "part 0 is held")
}

// TestRefusedOnlyWhenDeliveringElsewhere asserts that an expired peer is refused at an
// entry only if it sent parts at another entry meanwhile, until a late part arrives.
func TestRefusedOnlyWhenDeliveringElsewhere(t *testing.T) {
	f := newClaimFixture(t, 3, 4)
	f.r.retryWants()
	next := f.height + 1
	for _, peer := range []int{0, 1, 2} {
		f.age(peer, f.height, 3*CatchupRequestTimeout/2)
	}
	// peer 0 serves a higher entry, peer 1 delivers nothing, peer 2 delivers here.
	busy := f.ps(0)
	busy.AddRequests(next, 0, createBitArray(int(f.parts.Total())*2, []int{0}))
	busy.ReceivedPart(next, 0, 0, time.Time{}, false, true)
	f.deliver(2, f.asked(2, f.height)[0])

	silent, busyAsked := f.asked(1, f.height), f.asked(0, f.height)
	f.r.scan()
	require.Empty(t, f.asked(0, f.height))
	require.True(t, busy.Claim(f.height, 0).refused)
	require.Equal(t, 1, f.peers[0].sentWants(), "a refused peer gets no new parts while others have room")
	require.False(t, f.ps(1).Claim(f.height, 0).refused)
	require.NotEmpty(t, f.asked(1, f.height), "an expired peer is asked for other parts")
	requireDisjoint(t, f.asked(1, f.height), silent)

	// a late part clears refused.
	f.deliver(0, busyAsked[0])
	require.False(t, busy.Claim(f.height, 0).refused)
}

// TestExpiredPartsAskedOfAnotherPeer asserts that parts expired at a peer are asked of a
// different peer, and of the same peer only when it is alone.
func TestExpiredPartsAskedOfAnotherPeer(t *testing.T) {
	for range 8 {
		f := newClaimFixture(t, 1, 4, 0, 1, 2, 3)
		f.r.retryWants()
		require.Equal(t, []int{0, 1, 2, 3}, f.asked(0, f.height))
		f.addPeer(t, 10)
		f.age(0, f.height, 2*CatchupRequestTimeout)
		f.r.scan()
		require.Equal(t, []int{0, 1, 2, 3}, f.asked(1, f.height))
		require.Empty(t, f.asked(0, f.height))
		require.Equal(t, 1, f.peers[0].sentWants())
	}

	f := newClaimFixture(t, 1, 4, 0, 1, 2, 3)
	f.r.retryWants()
	f.age(0, f.height, 2*CatchupRequestTimeout)
	f.r.scan()
	require.Equal(t, []int{0, 1, 2, 3}, f.asked(0, f.height), "a lone peer is asked again")
}

// TestLowerEntryPartsHoldHigherClaim asserts that a peer still sending parts of a lower
// entry keeps its claim at a higher one, which expires once it stops.
func TestLowerEntryPartsHoldHigherClaim(t *testing.T) {
	f := newClaimFixture(t, 2, 4)
	next := f.height + 1
	addCatchupEntry(f.r, next, 0, f.parts.Header())
	ps := f.ps(0)
	ps.AddRequests(next, 0, createBitArray(int(f.parts.Total())*2, []int{0, 1, 2, 3}))
	ps.AddRequests(f.height, 0, createBitArray(int(f.parts.Total())*2, []int{0, 1, 2, 3}))
	f.age(0, next, 3*CatchupRequestTimeout)
	f.age(0, f.height, 3*CatchupRequestTimeout)
	f.deliver(0, 0) // still draining the lower entry
	f.ps(1).AddRequests(f.height, 0, createBitArray(int(f.parts.Total())*2, []int{4}))
	f.deliver(1, 4) // another peer delivers

	f.r.scan()
	require.Equal(t, []int{0, 1, 2, 3}, f.asked(0, next), "the higher claim waits behind the lower one")

	f.age(0, f.height, 2*CatchupRequestTimeout)
	f.r.scan()
	require.Empty(t, f.asked(0, next))
	require.Empty(t, f.asked(0, f.height))
}

// takeOverFixture has a victim asked 1.5 s ago for parts 0-7, the only missing ones, and a
// thief that delivered its window at the entry, with the given rates.
func takeOverFixture(t *testing.T, victimRate, thiefRate int) (*claimFixture, *PeerState, *PeerState) {
	f := newClaimFixture(t, 2, 4, 0, 1, 2, 3, 4, 5, 6, 7)
	victim, thief := f.ps(0), f.ps(1)
	victim.AddRequests(f.height, 0, createBitArray(int(f.parts.Total())*2, []int{0, 1, 2, 3, 4, 5, 6, 7}))
	f.age(0, f.height, 1500*time.Millisecond)
	thief.AddRequests(f.height, 0, createBitArray(int(f.parts.Total())*2, []int{8}))
	thief.ReceivedPart(f.height, 0, 8, time.Time{}, false, true)
	setRate(victim, victimRate)
	setRate(thief, thiefRate)
	return f, victim, thief
}

// TestTakeOverFromSlowClaimant asserts that a drained claimant takes the highest of the
// parts only a claimant at below half its rate holds, up to its window.
func TestTakeOverFromSlowClaimant(t *testing.T) {
	f, _, _ := takeOverFixture(t, 4, 20)
	f.r.scan()
	require.Equal(t, []int{4, 5, 6, 7}, f.asked(1, f.height), "the window of the thief")
	require.Len(t, f.asked(0, f.height), 8, "the victim keeps its claims")

	f.r.scan()
	require.Equal(t, []int{4, 5, 6, 7}, f.asked(1, f.height), "a thief holding parts takes no more")
	require.Equal(t, 1, f.peers[1].sentWants())

	// the next drained thief takes only parts no other peer holds.
	third := f.addPeer(t, 10)
	third.AddRequests(f.height, 0, createBitArray(int(f.parts.Total())*2, []int{8}))
	third.ReceivedPart(f.height, 0, 8, time.Time{}, false, true)
	setRate(third, 20)
	f.r.scan()
	require.Equal(t, []int{0, 1, 2, 3}, f.asked(2, f.height))
}

// TestTakeOverWaitsForVictimAsk asserts that a claimant asked less than the request timeout
// ago is no victim even at rate zero, and is one once its ask is that old.
func TestTakeOverWaitsForVictimAsk(t *testing.T) {
	f, _, _ := takeOverFixture(t, 0, 20)
	f.age(0, f.height, 0)
	f.r.scan()
	require.Empty(t, f.asked(1, f.height), "the victim was just asked")
	f.age(0, f.height, f.r.requestTimeout)
	f.r.scan()
	require.Equal(t, []int{4, 5, 6, 7}, f.asked(1, f.height))
}

// TestTakeOverSparesClaimOfThisScan asserts that a peer claimed in a scan is no victim in
// the same scan, though idle with a current rate of zero.
func TestTakeOverSparesClaimOfThisScan(t *testing.T) {
	f := newClaimFixture(t, 2, 16, 0, 1, 2, 3, 4, 5, 6, 7)
	setHeldRate(f.ps(0), 40, 2500*time.Millisecond)
	setHeldRate(f.ps(1), 30, 2500*time.Millisecond)
	require.Zero(t, f.ps(0).Rate(time.Now()))
	f.r.scan()
	require.Len(t, f.asked(0, f.height), 8, "the fastest peer claims every part")
	require.Empty(t, f.asked(1, f.height))
}

// TestRateHoldsForTwoSeconds asserts that a peer silent 1.2 s, the storm test's gap, keeps
// a rate, a trickler's single part included, and reads zero once silent 2 s.
func TestRateHoldsForTwoSeconds(t *testing.T) {
	ps, now := newTestPeerState(), time.Now()
	for _, tc := range []struct {
		rate, silentMs, want int
	}{{40, 1200, 16}, {40, 2000, 0}, {1, 1200, 1}, {1, 2000, 0}} {
		ps.mtx.Lock()
		fillRate(ps, tc.rate, now.Add(-time.Duration(tc.silentMs)*time.Millisecond))
		ps.mtx.Unlock()
		require.Equal(t, tc.want, ps.Rate(now), "%d/s silent %d ms", tc.rate, tc.silentMs)
	}
}

// TestTakeOverSparesVictimBurst asserts that a claimant whose parts just arrived together after
// a gap has their count as its rate, not zero, and keeps its claim.
func TestTakeOverSparesVictimBurst(t *testing.T) {
	f, victim, _ := takeOverFixture(t, 0, 20)
	burst := []int{10, 11, 12, 13, 14, 15, 16, 17, 18, 19}
	victim.AddRequests(f.height+1, 0, createBitArray(int(f.parts.Total())*2, burst))
	for _, i := range burst {
		victim.ReceivedPart(f.height+1, 0, uint32(i), time.Time{}, false, true)
	}
	require.Equal(t, 10, victim.Rate(time.Now()))
	f.r.scan()
	require.Empty(t, f.asked(1, f.height), "10/s is at least half of 20/s")
}

// TestStalledScanTakesNothingOver asserts that the first scan after a stall, whose rates
// predate it, takes over nothing, and the next scan does.
func TestStalledScanTakesNothingOver(t *testing.T) {
	f, _, _ := takeOverFixture(t, 4, 20)
	f.r.lastScan.Store(time.Now().Add(-5 * time.Second).UnixNano())
	f.r.scan()
	require.Empty(t, f.asked(1, f.height), "the scan after a stall")
	f.r.scan()
	require.Equal(t, []int{4, 5, 6, 7}, f.asked(1, f.height), "the next scan")
}

// TestTakeOverTakesAllSingleClaimed asserts that a take-over asks for every part only
// the victim holds when they fit the thief's window.
func TestTakeOverTakesAllSingleClaimed(t *testing.T) {
	f, _, _ := takeOverFixture(t, 4, 20)
	setRetryWindow(t, 64, 64)
	f.r.scan()
	require.Equal(t, []int{0, 1, 2, 3, 4, 5, 6, 7}, f.asked(1, f.height))
}

// TestNoTakeOverAtSimilarRates asserts that a victim sending at half the thief's rate or
// more, or a thief that sent nothing in the last second, causes no take-over.
func TestNoTakeOverAtSimilarRates(t *testing.T) {
	for _, rates := range [][2]int{{10, 20}, {15, 20}, {100, 150}, {0, 0}} {
		f, _, _ := takeOverFixture(t, rates[0], rates[1])
		f.r.scan()
		require.Empty(t, f.asked(1, f.height), "rates %v", rates)
	}
}

// TestTakeOverOncePerScan asserts that a thief drained at two entries takes over at
// only one of them per scan.
func TestTakeOverOncePerScan(t *testing.T) {
	f, victim, thief := takeOverFixture(t, 4, 20)
	next := f.height + 1
	entry := addCatchupEntry(f.r, next, 0, f.parts.Header())
	for i := 8; i < int(f.parts.Total()); i++ {
		_, err := entry.block.AddOriginalPart(f.parts.GetPart(i))
		require.NoError(t, err)
	}
	victim.AddRequests(next, 0, createBitArray(int(f.parts.Total())*2, []int{0, 1, 2, 3, 4, 5, 6, 7}))
	f.age(0, next, 1500*time.Millisecond)
	thief.AddRequests(next, 0, createBitArray(int(f.parts.Total())*2, []int{8}))
	thief.ReceivedPart(next, 0, 8, time.Time{}, false, true)
	setRate(thief, 20)

	f.r.scan()
	require.Equal(t, []int{4, 5, 6, 7}, f.asked(1, f.height))
	require.Empty(t, f.asked(1, next))
}

// newTipFixture returns a reactor whose current entry is a tip entry for a real compact
// block, with recording peers at its height and the scan stopped.
func newTipFixture(t *testing.T, peers int) (*Reactor, []*recordingPeer, *proptypes.CompactBlock, int) {
	r, rps, cb, parts := newTipFixtureParts(t, peers)
	return r, rps, cb, int(parts.Total()) * 2
}

// newTipFixtureParts is newTipFixture that returns the block's parts.
func newTipFixtureParts(t *testing.T, peers int) (*Reactor, []*recordingPeer, *proptypes.CompactBlock, *types.PartSet) {
	return newTipFixtureSized(t, peers, 1000000)
}

// newTipFixtureSized is newTipFixtureParts for a block of two txs of txSize bytes.
func newTipFixtureSized(t *testing.T, peers, txSize int) (*Reactor, []*recordingPeer, *proptypes.CompactBlock, *types.PartSet) {
	reactors, switches := testBlockPropReactors(1, defaultTestP2PConf())
	stopSwitchesOnCleanup(t, switches)
	r := reactors[0]
	r.ticker.Stop()
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })
	prop, parts, _, metaData := createTestProposal(t, sm, pv, 1, 0, 2, txSize)
	cb, _ := createCompactBlock(t, prop, parts, metaData)
	require.True(t, r.AddProposal(cb))
	rps := make([]*recordingPeer, 0, peers)
	for i := 0; i < peers; i++ {
		rp := addRecordingPeer(t, r, 0)
		r.getPeer(rp.ID()).SetConsensusPeerState(&MockPeerStateEditor{height: prop.Height})
		rps = append(rps, rp)
	}
	return r, rps, cb, parts
}

// setTipProgress starts the entry's progress window d ago.
func setTipProgress(r *Reactor, height int64, round int32, d time.Duration) {
	r.claimMtx.Lock()
	defer r.claimMtx.Unlock()
	r.proposals[height][round].windowAt = time.Now().Add(-d)
}

// TestIdleTipHandedToClaimPass asserts that a tip entry that gained no part in a window of
// the request timeout is asked for by the claim pass, with proofs, though a peer holds a
// request there, and not before the window ends.
func TestIdleTipHandedToClaimPass(t *testing.T) {
	r, peers, cb, total := newTipFixture(t, 3)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	r.getPeer(peers[0].ID()).AddRequests(h, round, createBitArray(total, []int{5}))
	others := func() (wants []*propproto.WantParts) {
		return append(peers[1].sentWantMsgs(), peers[2].sentWantMsgs()...)
	}
	for _, rp := range peers[1:] {
		setHeldRate(r.getPeer(rp.ID()), 20, time.Second) // a backlog above the missing parts
	}

	setTipProgress(r, h, round, r.requestTimeout/2)
	r.scan()
	require.Empty(t, others(), "the window has not ended")

	setTipProgress(r, h, round, r.requestTimeout)
	r.scan()
	asked := map[uint32]bool{}
	for _, want := range others() {
		require.True(t, want.Prove)
		ba := new(bits.BitArray)
		ba.FromProto(&want.Parts)
		for _, i := range ba.GetTrueIndices() {
			asked[uint32(i)] = true
		}
	}
	require.True(t, asked[5], "though a request is outstanding")
}

// handOffFixture is a mempool miss: a tip entry holding no part that nobody was asked for,
// idle for the request timeout, and three peers of held rates 20, 40 and 30, the first the
// sender of its compact block if sender.
func handOffFixture(t *testing.T, sender bool) (*Reactor, []*recordingPeer, *proptypes.CompactBlock, []int, *types.PartSet) {
	r, peers, cb, parts := newTipFixtureParts(t, 3)
	setRetryWindow(t, 32, 32) // above the missing parts
	for i, rate := range []int{20, 40, 30} {
		setHeldRate(r.getPeer(peers[i].ID()), rate, time.Second)
	}
	if sender {
		r.processValidatedCompactBlock(cb, peers[0].ID(), true)
	}
	setTipProgress(r, cb.Proposal.Height, cb.Proposal.Round, r.requestTimeout)
	all := make([]int, parts.Total())
	for i := range all {
		all[i] = i
	}
	return r, peers, cb, all, parts
}

// TestHandOffAsksSenderAndFastest asserts that an idle tip handed to the claim pass asks
// its sender, though slower, and the fastest other peer, each for every missing part, and
// no third peer; with no sender, the two fastest.
func TestHandOffAsksSenderAndFastest(t *testing.T) {
	t.Run("sender", func(t *testing.T) {
		r, peers, _, all, _ := handOffFixture(t, true)
		r.scan()
		require.Equal(t, all, askedIndices(peers[0]), "the sender")
		require.Equal(t, all, askedIndices(peers[1]), "the fastest other peer")
		r.scan()
		require.Empty(t, askedIndices(peers[2]), "no third peer")
	})
	t.Run("no sender", func(t *testing.T) {
		r, peers, _, all, _ := handOffFixture(t, false)
		r.scan()
		require.Empty(t, askedIndices(peers[0]))
		require.Equal(t, all, askedIndices(peers[1]))
		require.Equal(t, all, askedIndices(peers[2]))
	})
}

// TestHandOffIgnoresTipRequests asserts that peers holding tip requests from before the
// hand-off are not fan-out claimants: the sender and the fastest other peer are asked for
// every missing part, the others nothing.
func TestHandOffIgnoresTipRequests(t *testing.T) {
	r, peers, cb, parts := newTipFixtureParts(t, 7)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	setRetryWindow(t, 32, 32) // above the missing parts
	total := int(parts.Total())
	for i, rp := range peers {
		ps := r.getPeer(rp.ID())
		setHeldRate(ps, 20+i, time.Second) // the last peer is the fastest
		if i > 0 {
			ps.AddRequests(h, round, createBitArray(2*total, []int{i}))
		}
	}
	r.processValidatedCompactBlock(cb, peers[0].ID(), true)
	setTipProgress(r, h, round, r.requestTimeout)
	r.scan()
	entry := tipEntry(r, h, round)
	r.pmtx.Lock()
	require.True(t, entry.handedOff)
	r.pmtx.Unlock()

	all := make([]int, 0, total)
	for i := 0; i < total; i++ {
		all = append(all, i)
	}
	fastest := len(peers) - 1
	require.Equal(t, all, askedIndices(peers[0]), "the sender")
	require.Equal(t, slices.DeleteFunc(slices.Clone(all), func(i int) bool { return i == fastest }),
		askedIndices(peers[fastest]), "the fastest other peer")
	for i := 1; i < fastest; i++ {
		require.Empty(t, askedIndices(peers[i]), "peer %d: no part is unclaimed", i)
	}
}

// TestHandOffSmallWindowBoundsClaimants asserts that with a window below the missing parts,
// peers holding tip requests from before the hand-off are not asked the unclaimed rest: only
// the fan-out claimants are asked.
func TestHandOffSmallWindowBoundsClaimants(t *testing.T) {
	r, peers, cb, parts := newTipFixtureParts(t, 6)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	setRetryWindow(t, 8, 8) // below the missing parts
	total := int(parts.Total())
	require.Greater(t, total, 8*RetryHandOffPeers)
	for i, rp := range peers {
		ps := r.getPeer(rp.ID())
		setHeldRate(ps, 20+i, time.Second)
		ps.AddRequests(h, round, createBitArray(2*total, []int{i}))
	}
	r.processValidatedCompactBlock(cb, peers[0].ID(), true)
	setTipProgress(r, h, round, r.requestTimeout)
	r.scan()
	r.retryWants()
	require.True(t, handedOff(r, cb))
	asked := 0
	for _, rp := range peers {
		if len(askedIndices(rp)) > 0 {
			asked++
		}
	}
	require.LessOrEqual(t, asked, RetryHandOffPeers)
	require.Positive(t, asked)
}

// TestCatchupEntriesDoNotFanOut asserts that an entry the node is behind on, and a handed-off
// entry the node has moved past, claim each part once, fastest first, whoever sent them.
func TestCatchupEntriesDoNotFanOut(t *testing.T) {
	t.Run("behind", func(t *testing.T) {
		r, peers, cb, all, _ := handOffFixture(t, true)
		setPeerHeights(r, cb.Proposal.Height+2)
		r.scan()
		require.True(t, tipEntry(r, cb.Proposal.Height, cb.Proposal.Round).behind)
		require.Empty(t, askedIndices(peers[0]))
		require.Equal(t, all, askedIndices(peers[1]))
		require.Empty(t, askedIndices(peers[2]))
	})
	t.Run("below the current height", func(t *testing.T) {
		r, peers, cb, all, _ := handOffFixture(t, true)
		r.catchUpTip(tipEntry(r, cb.Proposal.Height, cb.Proposal.Round), false)
		r.pmtx.Lock()
		r.height++
		r.pmtx.Unlock()
		r.retryWants()
		require.Empty(t, askedIndices(peers[0]))
		require.Equal(t, all, askedIndices(peers[1]))
		require.Empty(t, askedIndices(peers[2]))
	})
}

// TestStalledScanSkipsHandOff asserts that the first scan after a stall does not hand off
// an idle tip, as its parts sent meanwhile are not read yet, but restarts its window.
func TestStalledScanSkipsHandOff(t *testing.T) {
	r, _, cb, _ := newTipFixture(t, 3)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	setTipProgress(r, h, round, time.Hour)
	r.lastScan.Store(time.Now().Add(-2 * time.Second).UnixNano())
	r.scan()
	entry := tipEntry(r, h, round)
	r.pmtx.Lock()
	require.False(t, entry.catchup || entry.handedOff, "the scan after a stall hands off nothing")
	r.pmtx.Unlock()
	r.claimMtx.Lock()
	require.Less(t, time.Since(entry.windowAt), r.requestTimeout, "the window restarts")
	r.claimMtx.Unlock()
}

// TestStalledWantKeepsRequests asserts that a want sent after a stall does not expire the
// peer's older requests, as their parts may be read but not yet handled; once scans resume
// it does.
func TestStalledWantKeepsRequests(t *testing.T) {
	r, peers, cb, total := newTipFixture(t, 3)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	ps := r.getPeer(peers[0].ID())
	want := func(index int) *proptypes.WantParts {
		return &proptypes.WantParts{Height: h, Round: round, Parts: createBitArray(total, []int{index}), MissingPartsCount: 1}
	}
	ps.AddRequests(h, round, createBitArray(total, []int{5}))
	ageRequests(ps, h, round, 3*r.requestTimeout)

	r.lastScan.Store(time.Now().Add(-2 * time.Second).UnixNano())
	r.sendWant(ps, want(6))
	reqs, _ := ps.GetRequests(h, round)
	require.True(t, reqs.GetIndex(5), "a want after a stall keeps the older request")

	ageRequests(ps, h, round, 3*r.requestTimeout)
	r.lastScan.Store(time.Now().UnixNano())
	r.sendWant(ps, want(7))
	reqs, _ = ps.GetRequests(h, round)
	require.False(t, reqs.GetIndex(5), "without a stall the expired request is cleared")
}

// TestRemovedPeerReopensRequestLimit asserts that a part held at the request limit by a
// removed peer is requested from a fresh have.
func TestRemovedPeerReopensRequestLimit(t *testing.T) {
	r, peers, cb, total := newTipFixture(t, 3)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	r.getPeer(peers[0].ID()).AddRequests(h, round, createBitArray(total, []int{5}))
	_, _, maxRequests, _ := r.getAllState(h, round, false)
	maxRequests.SetIndex(5, true) // as a second announcer's have at the limit does

	r.RemovePeer(peers[0], nil)
	require.False(t, maxRequests.GetIndex(5))

	third := r.getPeer(peers[2].ID())
	t.Cleanup(third.cancel)
	go r.requestFromPeer(third)
	r.handleHaves(peers[2].ID(), &proptypes.HaveParts{Height: h, Round: round,
		Parts: []proptypes.PartMetaData{{Index: 5, Hash: cb.PartsHashes[5]}}})
	require.Eventually(t, func() bool { return peers[2].sentWants() == 1 }, time.Second, 5*time.Millisecond)
}

// TestTipWantFailedSendNotRecorded asserts that a tip want whose send fails leaves no request
// at the peer, so the part is asked of the next peer that announces it.
func TestTipWantFailedSendNotRecorded(t *testing.T) {
	r, peers, cb, _ := newTipFixture(t, 2)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	peers[0].refuseWants = true
	for _, rp := range peers {
		ps := r.getPeer(rp.ID())
		t.Cleanup(ps.cancel)
		go r.requestFromPeer(ps)
	}
	have := &proptypes.HaveParts{Height: h, Round: round, Parts: []proptypes.PartMetaData{{Index: 5, Hash: cb.PartsHashes[5]}}}
	r.handleHaves(peers[0].ID(), have)
	require.Eventually(t, func() bool {
		return peers[0].sentWants() == 1 && len(r.countRequests(h, round, 5)) == 0
	}, time.Second, 5*time.Millisecond, "the failed want left a request")
	require.False(t, r.getPeer(peers[0].ID()).Requested(h, round, 5))

	r.handleHaves(peers[1].ID(), have)
	require.Eventually(t, func() bool { return peers[1].sentWants() == 1 }, time.Second, 5*time.Millisecond)
	require.Equal(t, []int{5}, askedIndices(peers[1]))
}

// askedIndices returns every part index asked of rp, once per want.
func askedIndices(rp *recordingPeer) []int {
	wants := rp.sentWantMsgs()
	all := make([]int, 0, len(wants))
	for _, want := range wants {
		ba := new(bits.BitArray)
		ba.FromProto(&want.Parts)
		all = append(all, ba.GetTrueIndices()...)
	}
	return all
}

// TestHavesSkipAskedParts asserts that a have never re-asks a peer for a part asked of it,
// still asks a tip part of a second peer below ReqLimit 2, and asks no one for a part
// claimed at a catch-up entry, such as one a cached compact block made, even once the
// claim expired.
func TestHavesSkipAskedParts(t *testing.T) {
	setup := func(t *testing.T) (*Reactor, []*recordingPeer, *proptypes.CompactBlock) {
		r, peers, cb, parts := newTipFixtureSized(t, 2, 450000)
		require.Equal(t, 2, ReqLimit(int(parts.Total())*2))
		for _, rp := range peers {
			ps := r.getPeer(rp.ID())
			t.Cleanup(ps.cancel)
			go r.requestFromPeer(ps)
		}
		return r, peers, cb
	}
	have := func(r *Reactor, rp *recordingPeer, cb *proptypes.CompactBlock, indices ...int) {
		msg := &proptypes.HaveParts{Height: cb.Proposal.Height, Round: cb.Proposal.Round}
		for _, i := range indices {
			msg.Parts = append(msg.Parts, proptypes.PartMetaData{Index: uint32(i), Hash: cb.PartsHashes[i]})
		}
		r.handleHaves(rp.ID(), msg)
	}
	wait := func(t *testing.T, rp *recordingPeer, wants int) {
		require.Eventually(t, func() bool { return rp.sentWants() == wants }, time.Second, 5*time.Millisecond)
	}

	t.Run("tip", func(t *testing.T) {
		r, peers, cb := setup(t)
		h, round := cb.Proposal.Height, cb.Proposal.Round
		r.getPeer(peers[0].ID()).AddRequests(h, round, createBitArray(len(cb.PartsHashes), []int{5}))
		have(r, peers[0], cb, 5, 6)
		wait(t, peers[0], 1)
		require.Equal(t, []int{6}, askedIndices(peers[0]), "part 5 is already asked of the peer")
		have(r, peers[1], cb, 5)
		wait(t, peers[1], 1)
		require.Equal(t, []int{5}, askedIndices(peers[1]), "below ReqLimit a second peer is asked")
	})
	t.Run("cached compact block", func(t *testing.T) {
		r, peers, cb := setup(t)
		h, round := cb.Proposal.Height, cb.Proposal.Round
		setRetryClaimants(t, 1)
		setRetryWindow(t, 4, 4)
		entry := tipEntry(r, h, round)
		r.pmtx.Lock()
		entry.catchup = true
		r.pmtx.Unlock()
		r.retry(entry)
		claimant, other := peers[0], peers[1]
		if claimant.sentWants() == 0 {
			claimant, other = other, claimant
		}
		require.Equal(t, []int{0, 1, 2, 3}, askedIndices(claimant))
		have(r, claimant, cb, 0, 1, 2, 3, 4)
		wait(t, claimant, 2)
		require.Equal(t, []int{0, 1, 2, 3, 4}, askedIndices(claimant), "claimed parts are not asked again")
		have(r, other, cb, 0, 1, 2, 3, 5)
		wait(t, other, 1)
		require.Equal(t, []int{5}, askedIndices(other), "claimed parts are asked of no one else")
	})
	t.Run("expired claim", func(t *testing.T) {
		r, peers, cb := setup(t)
		h, round := cb.Proposal.Height, cb.Proposal.Round
		setRetryClaimants(t, 1)
		setRetryWindow(t, 4, 4)
		entry := tipEntry(r, h, round)
		r.pmtx.Lock()
		entry.catchup = true
		r.pmtx.Unlock()
		r.retry(entry)
		claimant, other := peers[0], peers[1]
		if claimant.sentWants() == 0 {
			claimant, other = other, claimant
		}
		require.Equal(t, []int{0, 1, 2, 3}, askedIndices(claimant))
		ps := r.getPeer(claimant.ID())
		ageRequests(ps, h, round, 2*CatchupRequestTimeout)
		r.expireRequests(ps, h, round, nil)
		require.Empty(t, r.countRequests(h, round, 0), "the claim expired")
		have(r, other, cb, 0, 1, 2, 3, 5)
		wait(t, other, 1)
		require.Equal(t, []int{5}, askedIndices(other), "parts asked before are left to the claim pass")
	})
}

// TestTipExpiryWaitsWhileNoneDeliver asserts that a silent tip request no other peer
// delivered since is kept past the timeout, for twice it.
func TestTipExpiryWaitsWhileNoneDeliver(t *testing.T) {
	r, peers, cb, total := newTipFixture(t, 2)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	ps := r.getPeer(peers[0].ID())
	ps.AddRequests(h, round, createBitArray(total, []int{5}))
	ageRequests(ps, h, round, 3*r.requestTimeout/2)
	r.scan()
	reqs, _ := ps.GetRequests(h, round)
	require.Equal(t, []int{5}, reqs.GetTrueIndices())
}

// TestRefillSkipsRemovedPeer asserts that a part event of a peer removed meanwhile
// sends it nothing.
func TestRefillSkipsRemovedPeer(t *testing.T) {
	f := newClaimFixture(t, 1, 4)
	f.r.retryWants()
	ps := f.ps(0)
	ps.ReceivedPart(f.height, 0, 0, time.Time{}, false, true)
	ps.ReceivedPart(f.height, 0, 1, time.Time{}, false, true)
	f.r.RemovePeer(f.peers[0], nil)
	f.r.refill(ps, f.height, 0)
	require.Equal(t, 1, f.peers[0].sentWants())
}

// credits returns when the peer was last credited and how many parts it was credited for.
func credits(ps *PeerState) (time.Time, int) {
	ps.mtx.RLock()
	defer ps.mtx.RUnlock()
	return ps.lastCreditAt, ps.nCredits
}

// TestBacklogCacheMatchesUncached asserts that a peer's backlog read through a claim pass's
// cache of missing parts equals the one read without it, before and after the cache fills.
func TestBacklogCacheMatchesUncached(t *testing.T) {
	f := newClaimFixture(t, 1, 16, 0, 1, 2, 3, 4, 5)
	next := f.height + 1
	addCatchupEntry(f.r, next, 0, f.parts.Header())
	ps, total := f.ps(0), int(f.parts.Total())
	ps.AddRequests(f.height, 0, createBitArray(2*total, []int{0, 1, 2, 3, 8}))
	ps.AddRequests(next, 0, createBitArray(2*total, []int{0, 1, 2}))
	want, wantLimit := f.r.backlog(ps, nil)
	require.Equal(t, 7, want, "4 missing at the first entry, 3 at the next")
	cache := make(map[*proposalData]*bits.BitArray)
	for range 2 { // filling the cache, then reading it
		live, limit := f.r.backlog(ps, cache)
		require.Equal(t, want, live)
		require.Equal(t, wantLimit, limit)
	}
	require.Len(t, cache, 2)
}

// TestPrunedPartCreditsNothing asserts that a part asked of a peer at an entry pruned since
// counts in none of its backlog, credits nothing and keeps none of its claims.
func TestPrunedPartCreditsNothing(t *testing.T) {
	f := newClaimFixture(t, 2, 4)
	next := f.height + 1
	addCatchupEntry(f.r, next, 0, f.parts.Header())
	ps, total := f.ps(0), int(f.parts.Total())
	ps.AddRequests(f.height, 0, createBitArray(2*total, []int{0, 1, 2}))
	ps.AddRequests(next, 0, createBitArray(2*total, []int{0, 1, 2, 3}))
	f.r.Prune(next)
	live, _ := f.r.backlog(ps, nil)
	require.Equal(t, 4, live, "only the asks at the tracked entry")

	f.age(0, next, 3*CatchupRequestTimeout)
	f.deliver(0, 0)
	at, n := credits(ps)
	require.True(t, at.IsZero())
	require.Zero(t, n)
	f.r.scan()
	requireDisjoint(t, []int{0, 1, 2, 3}, f.asked(0, next)) // the claim there expired
}

// TestCopyAfterExpiryCreditsOnce asserts that a copy of a held part asked of a peer
// credits it although its request expired without a strike, and only the first copy does.
func TestCopyAfterExpiryCreditsOnce(t *testing.T) {
	f := newClaimFixture(t, 2, 4, 0, 1, 2, 3)
	ps := f.ps(0)
	ps.AddRequests(f.height, 0, createBitArray(int(f.parts.Total())*2, []int{0, 1, 2, 3}))
	f.age(0, f.height, 3*CatchupRequestTimeout)
	// without a strike: a struck peer's copies credit nothing.
	require.NotNil(t, ps.ExpireClaim(f.height, 0, ps.Claim(f.height, 0).clock, true, false, false))
	f.ps(1).AddRequests(f.height, 0, createBitArray(int(f.parts.Total())*2, []int{0}))
	f.deliver(1, 0)

	f.deliver(0, 0)
	at, count := credits(ps)
	require.False(t, at.IsZero(), "the late copy credits the peer")
	require.Equal(t, 1, count)

	f.deliver(0, 0)
	again, count := credits(ps)
	require.Equal(t, at, again, "a second copy credits nothing")
	require.Equal(t, 1, count)
}

// TestCreditCopySkipsUnaskedFirst asserts that a copy of a part never asked of the peer is
// dropped before the entry's part set is read: a nil one here would panic.
func TestCreditCopySkipsUnaskedFirst(t *testing.T) {
	f := newClaimFixture(t, 1, 4)
	part := f.parts.GetPart(0)
	copyOf := &proptypes.RecoveryPart{Height: f.height, Round: 0, Index: part.Index, Data: part.Bytes}
	require.NotPanics(t, func() { f.r.creditCopy(f.ps(0), nil, nil, copyOf) })
	at, _ := credits(f.ps(0))
	require.True(t, at.IsZero())
}

// TestDeliveredPartCredits asserts that a part asked of a peer credits it and clears its
// request whenever it arrives: at an entry the node moved past but still caches, held or
// proven by the compact block, and in a race with another copy.
func TestDeliveredPartCredits(t *testing.T) {
	t.Run("tip part after the height moved on", func(t *testing.T) {
		r, peers, cb, parts := newTipFixtureParts(t, 2)
		h, round, total := cb.Proposal.Height, cb.Proposal.Round, int(parts.Total())
		parity, _, err := types.Encode(parts, types.BlockPartSizeBytes)
		require.NoError(t, err)
		held := parts.GetPart(1)
		r.getPeer(peers[1].ID()).AddRequests(h, round, createBitArray(2*total, []int{1}))
		r.handleRecoveryPart(peers[1].ID(), &proptypes.RecoveryPart{Height: h, Round: round, Index: 1, Data: held.Bytes, Proof: &held.Proof})
		require.True(t, tipEntry(r, h, round).block.HasPart(1))
		ps := r.getPeer(peers[0].ID())
		ps.AddRequests(h, round, createBitArray(2*total, []int{0, 1, total}))
		r.pmtx.Lock()
		r.setHeightAndRoundLocked(h+1, 0)
		r.pmtx.Unlock()

		for index, part := range map[int]*types.Part{0: parts.GetPart(0), 1: held, total: parity.GetPart(0)} {
			r.handleRecoveryPart(peers[0].ID(), &proptypes.RecoveryPart{Height: h, Round: round, Index: uint32(index), Data: part.Bytes})
		}
		_, count := credits(ps)
		require.Equal(t, 3, count, "a proven, a held and a proven parity part")
		reqs, _ := ps.GetRequests(h, round)
		require.Empty(t, reqs.GetTrueIndices())
	})
	t.Run("copy racing another copy", func(t *testing.T) {
		for range 50 {
			f := newClaimFixture(t, 2, 4, 0)
			for peer := range f.peers {
				f.ps(peer).AddRequests(f.height, 0, createBitArray(2*int(f.parts.Total()), []int{0}))
			}
			var wg sync.WaitGroup
			for peer := range f.peers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					f.deliver(peer, 0)
				}()
			}
			wg.Wait()
			for peer := range f.peers {
				_, count := credits(f.ps(peer))
				require.Equal(t, 1, count, "peer %d sent the part", peer)
			}
		}
	})
}

// setHeldRate makes n the peer's held rate, its last part ago old, see fillRate.
func setHeldRate(ps *PeerState, n int, ago time.Duration) {
	ps.mtx.Lock()
	defer ps.mtx.Unlock()
	fillRate(ps, n, time.Now().Add(-ago))
	ps.lastCreditAt = time.Now().Add(-ago)
}

// TestDrainedThiefTakesOverAtHeldRate asserts that a thief idle for over 2 s, whose
// rate is zero, still takes over at its held rate, however long ago it was measured, every
// part only the slow victim holds up to its window.
func TestDrainedThiefTakesOverAtHeldRate(t *testing.T) {
	for _, tc := range []struct {
		window int
		want   []int
	}{{16, []int{0, 1, 2, 3, 4, 5, 6, 7}}, {4, []int{4, 5, 6, 7}}} {
		f, _, thief := takeOverFixture(t, 2, 0)
		setRetryWindow(t, tc.window, tc.window)
		setHeldRate(thief, 20, 2500*time.Millisecond)
		require.Zero(t, thief.Rate(time.Now()))
		require.Equal(t, 20, thief.HeldRate())
		f.r.scan()
		require.Equal(t, tc.want, f.asked(1, f.height), "window %d", tc.window)
	}

	f, _, thief := takeOverFixture(t, 2, 0)
	setHeldRate(thief, 20, time.Minute)
	require.Equal(t, 20, thief.HeldRate(), "the rate has no wall-clock hold")
	f.r.scan()
	require.Equal(t, []int{4, 5, 6, 7}, f.asked(1, f.height))
}

// TestTricklerTakenOverByIdleFastPeer covers a trickler: a claimant trickles a part every 0.26 s,
// keeping its claim fresh, while a peer that was fast and then idle for 10 s holds nothing.
// The fast peer takes over once the trickler's ask is the request timeout old.
func TestTricklerTakenOverByIdleFastPeer(t *testing.T) {
	f := newClaimFixture(t, 2, 16, 0, 1, 2, 3, 4, 5, 6, 7)
	slow, fast := f.ps(0), f.ps(1)
	slow.AddRequests(f.height, 0, createBitArray(int(f.parts.Total())*2, []int{0, 1, 2, 3, 4, 5, 6, 7}))
	setHeldRate(fast, 40, 10*time.Second)
	start := time.Now()
	for i := 0; i < 8 && len(f.asked(1, f.height)) == 0; i++ {
		f.deliver(0, i)
		f.r.scan()
		if time.Since(start) < f.r.requestTimeout {
			require.Empty(t, f.asked(1, f.height), "the trickler's ask is younger than the timeout")
		}
		time.Sleep(260 * time.Millisecond)
	}
	require.NotEmpty(t, f.asked(1, f.height), "the fast peer takes over the trickler's tail")
	require.GreaterOrEqual(t, time.Since(start), f.r.requestTimeout)
}

// TestStallingThiefLosesRate asserts that a thief whose stolen parts expire unserved twice in
// a row, while the victim delivers, loses its held rate and takes over no more.
func TestStallingThiefLosesRate(t *testing.T) {
	f, _, thief := takeOverFixture(t, 2, 0)
	setHeldRate(thief, 20, 10*time.Second)
	f.r.scan()
	require.Equal(t, []int{4, 5, 6, 7}, f.asked(1, f.height))
	f.age(1, f.height, 2*catchupTimeout())
	f.deliver(0, 0)
	f.r.scan()
	require.Equal(t, 20, thief.HeldRate(), "one unserved claim keeps the held rate")
	require.NotEmpty(t, f.asked(1, f.height), "and the thief takes over again")
	f.age(1, f.height, 2*catchupTimeout())
	f.deliver(0, 1)
	f.r.scan()
	require.Zero(t, thief.HeldRate(), "a second in a row voids it")
	require.Empty(t, f.asked(1, f.height), "and with it the thief's take-overs")
}

// TestUnservedExpiriesResetRateAtTwo asserts that a peer's held rate survives one unserved
// claim expiry, is reset by a second in a row, and that a credit in between restarts the count.
func TestUnservedExpiriesResetRateAtTwo(t *testing.T) {
	setup := func(t *testing.T) (*claimFixture, *PeerState, func()) {
		f := newClaimFixture(t, 1, 16, 0, 1, 2, 3, 4, 5, 6, 7)
		ps := f.ps(0)
		setHeldRate(ps, 40, 10*time.Second)
		expire := func() {
			ps.AddRequests(f.height, 0, createBitArray(2*int(f.parts.Total()), []int{0, 1}))
			require.NotNil(t, ps.ExpireClaim(f.height, 0, ps.Claim(f.height, 0).clock, true, false, true))
		}
		return f, ps, expire
	}
	t.Run("two in a row", func(t *testing.T) {
		_, ps, expire := setup(t)
		expire()
		require.Equal(t, 40, ps.HeldRate(), "one unserved expiry keeps the rate")
		expire()
		require.Zero(t, ps.HeldRate(), "the second in a row resets it")
	})
	t.Run("a credit in between", func(t *testing.T) {
		f, ps, expire := setup(t)
		expire()
		ps.AddRequests(f.height, 0, createBitArray(2*int(f.parts.Total()), []int{7}))
		f.deliver(0, 7)
		expire()
		require.NotZero(t, ps.HeldRate(), "the credit restarted the count")
	})
}

// TestHandedOffExpiryNoStrike asserts that claims expiring at a handed-off tip, at the tip
// timeout, never count against the peer's rate.
func TestHandedOffExpiryNoStrike(t *testing.T) {
	r, peers, cb, all, _ := handOffFixture(t, true)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	r.scan()
	require.True(t, handedOff(r, cb))
	ps := r.getPeer(peers[1].ID())
	setHeldRate(ps, 40, 10*time.Second)
	r.requestTimeout = time.Millisecond
	for i := 0; i < 2; i++ {
		ps.AddRequests(h, round, createBitArray(2*len(all), all[:1]))
		time.Sleep(5 * time.Millisecond)
		r.expireRequests(ps, h, round, nil)
		require.False(t, ps.HasRequests(h, round), "expiry %d", i)
		require.Equal(t, 40, ps.HeldRate(), "expiry %d", i)
	}
}

// TestLostAskKeepsThiefRate covers a lost want: the fast peer's want for parity parts is
// lost (its store keeps only originals) and expires while the trickler delivers. The fast
// peer keeps its rate and takes over the trickler's tail once that ask is the timeout old.
func TestLostAskKeepsThiefRate(t *testing.T) {
	f := newClaimFixture(t, 2, 16, 0, 1, 2, 3, 4, 5, 6, 7)
	slow, fast := f.ps(0), f.ps(1)
	total, start := int(f.parts.Total()), time.Now()
	slow.AddRequests(f.height, 0, createBitArray(2*total, []int{0, 1, 2, 3, 4, 5, 6, 7}))
	fast.AddRequests(f.height, 0, createBitArray(2*total, []int{total, total + 1, total + 2, total + 3}))
	setHeldRate(fast, 40, 10*time.Second)
	f.age(1, f.height, 2*catchupTimeout())
	f.deliver(0, 0)
	f.r.scan()
	require.Empty(t, f.asked(1, f.height), "the lost ask expired")
	require.Equal(t, 40, fast.HeldRate(), "but the rate stays")

	for i := 1; i < 8 && len(f.asked(1, f.height)) == 0; i++ {
		time.Sleep(260 * time.Millisecond)
		f.deliver(0, i)
		f.r.scan()
	}
	require.NotEmpty(t, f.asked(1, f.height), "the fast peer takes over the trickler's tail")
	require.GreaterOrEqual(t, time.Since(start), f.r.requestTimeout)
}

// TestBacklogBoundsSlowPeer asserts that the catch-up parts outstanding at a peer across
// entries are bounded by RetryPeerBacklog of its rate, at least RetryBacklogMin, at claim
// and at refill, which binds a slow peer and not a fast one.
func TestBacklogBoundsSlowPeer(t *testing.T) {
	t.Run("claim", func(t *testing.T) {
		missing := make([]int, 20)
		for i := range missing {
			missing[i] = i
		}
		f := newClaimFixture(t, 2, 16, missing...)
		next := f.height + 1
		addCatchupEntry(f.r, next, 0, f.parts.Header())
		setRate(f.ps(0), 1)
		setRate(f.ps(1), 50)
		f.r.retryWants()
		require.Len(t, append(f.asked(0, f.height), f.asked(0, next)...), RetryBacklogMin, "max(4, 2 s x 1/s)")
		require.Len(t, f.asked(1, f.height), 16)
		require.Len(t, f.asked(1, next), 16, "the fast peer's backlog has room for both entries")
	})
	t.Run("refill", func(t *testing.T) {
		f := newClaimFixture(t, 1, 16)
		slow := f.ps(0)
		setRate(slow, 3)
		f.r.retryWants()
		require.Len(t, f.asked(0, f.height), 6, "2 s x 3/s")
		setRate(slow, 1000)
		_, limit := f.r.backlog(slow, nil)
		require.Equal(t, 32, limit, "2 s x windowMax")
		setRate(slow, 3)
		for range 3 {
			f.deliver(0, f.asked(0, f.height)[0])
		}
		setRate(slow, 3) // parts served at once read as fast
		f.r.refill(slow, f.height, 0)
		require.Len(t, f.asked(0, f.height), 6, "a refill tops up to the backlog only")
		require.Equal(t, 2, f.peers[0].sentWants())
	})
}

// TestLoneClaimExpiresAtTimeout asserts that a catch-up claim expires after the timeout
// though no peer delivered when no other peer holds requests at the entry, and waits for
// twice it when one does.
func TestLoneClaimExpiresAtTimeout(t *testing.T) {
	for _, othersWaiting := range []bool{false, true} {
		f := newClaimFixture(t, 2, 4)
		parts := createBitArray(int(f.parts.Total())*2, []int{0, 1, 2, 3})
		f.ps(0).AddRequests(f.height, 0, parts)
		if othersWaiting {
			f.ps(1).AddRequests(f.height, 0, createBitArray(int(f.parts.Total())*2, []int{4}))
			f.age(1, f.height, 3*CatchupRequestTimeout/2)
		}
		f.age(0, f.height, 3*CatchupRequestTimeout/2)
		f.r.scan()
		if othersWaiting {
			require.Equal(t, []int{0, 1, 2, 3}, f.asked(0, f.height), "a peer still waits there: the link may be stalled")
			continue
		}
		requireDisjoint(t, f.asked(0, f.height), []int{0, 1, 2, 3})
		require.Subset(t, f.asked(1, f.height), []int{0, 1, 2, 3}, "the expired parts are asked of the other peer")
	}
}

// TestRequestTimeoutDefault asserts that catch-up claims stay outstanding for two seconds
// of silence by default, and tip requests for one.
func TestRequestTimeoutDefault(t *testing.T) {
	require.Equal(t, time.Second, RequestTimeout)
	require.Equal(t, 2*time.Second, CatchupRequestTimeout)
	f := newClaimFixture(t, 2, 4)
	require.Equal(t, time.Second, f.r.requestTimeout)
	require.Equal(t, 2*time.Second, catchupTimeout())
	f.r.retryWants()
	asked := f.asked(0, f.height)
	f.deliver(1, f.asked(1, f.height)[0])
	f.age(0, f.height, 1500*time.Millisecond)
	f.r.scan()
	require.Equal(t, asked, f.asked(0, f.height), "1.5 s of silence is within the catch-up timeout")

	r, peers, cb, total := newTipFixture(t, 2)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	ps := r.getPeer(peers[0].ID())
	ps.AddRequests(h, round, createBitArray(total, []int{5}))
	ageRequests(ps, h, round, 2500*time.Millisecond)
	r.scan()
	reqs, _ := ps.GetRequests(h, round)
	require.Empty(t, reqs.GetTrueIndices(), "a silent tip request expires after twice the tip timeout")
}

// TestFastPeerTakesSlowPeersTail reproduces two claimants, one slow: the slow one holds
// only its backlog, and once the fast one drained the rest and idled past its last full
// second, a scan hands it the slow one's whole tail once that was asked a second ago.
func TestFastPeerTakesSlowPeersTail(t *testing.T) {
	f := newClaimFixture(t, 2, 16)
	slow, fast := f.ps(0), f.ps(1)
	setRate(slow, 1)
	setRate(fast, 20)
	f.r.retryWants()
	tail := f.asked(0, f.height)
	require.Len(t, tail, RetryBacklogMin)
	for asked := f.asked(1, f.height); len(asked) > 0; asked = f.asked(1, f.height) {
		for _, i := range asked {
			f.deliver(1, i)
		}
		f.r.retryWants()
	}
	require.Equal(t, tail, f.entry.block.MissingOriginal().GetTrueIndices(), "only the slow peer's tail is missing")

	setHeldRate(fast, 20, 1500*time.Millisecond)
	setRate(slow, 1)
	f.age(0, f.height, 1500*time.Millisecond)
	f.r.scan()
	require.Equal(t, tail, f.asked(1, f.height), "the fast peer takes the whole tail at once")
	require.Equal(t, tail, f.asked(0, f.height), "the slow peer's claim has not expired")
}

// pauseFixture is a reactor with recording peers one height above it that never sent a
// part, a real block at height and its parts, and the scan stopped.
type pauseFixture struct {
	r      *Reactor
	peers  []*PeerState
	block  *types.Block
	parts  *types.PartSet
	cb     *proptypes.CompactBlock
	height int64
}

func newPauseFixture(t *testing.T, peers int) *pauseFixture {
	reactors, switches := testBlockPropReactors(1, defaultTestP2PConf())
	stopSwitchesOnCleanup(t, switches)
	r := reactors[0]
	r.ticker.Stop()
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })
	prop, parts, block, metaData := createTestProposal(t, sm, pv, 1, 0, 2, 1000000)
	cb, _ := createCompactBlock(t, prop, parts, metaData)
	f := &pauseFixture{r: r, block: block, parts: parts, cb: cb, height: prop.Height}
	for i := 0; i < peers; i++ {
		rp := addRecordingPeer(t, r, 0)
		ps := r.getPeer(rp.ID())
		ps.SetConsensusPeerState(&MockPeerStateEditor{height: prop.Height + 1})
		f.peers = append(f.peers, ps)
	}
	return f
}

// commit completes and commits the entry at the fixture's height, pruning below it.
func (f *pauseFixture) commit(t *testing.T, entry *proposalData) {
	for i := 0; i < int(f.parts.Total()); i++ {
		_, err := entry.block.AddOriginalPart(f.parts.GetPart(i))
		require.NoError(t, err)
	}
	f.r.store.SaveBlock(f.block, f.parts, testCommit(f.block, f.parts))
	f.r.Prune(f.height)
}

// next adds the catch-up entry above the fixture's height, missing only part 0.
func (f *pauseFixture) next(t *testing.T) *proposalData {
	entry := addCatchupEntry(f.r, f.height+1, 0, f.parts.Header())
	for i := 1; i < int(f.parts.Total()); i++ {
		_, err := entry.block.AddOriginalPart(f.parts.GetPart(i))
		require.NoError(t, err)
	}
	return entry
}

// asked reports whether the part is outstanding at any peer at height.
func (f *pauseFixture) asked(height int64, index int) bool {
	for _, ps := range f.peers {
		if ps.HasRequests(height, 0) {
			reqs, _ := ps.GetRequests(height, 0)
			if reqs.GetIndex(index) {
				return true
			}
		}
	}
	return false
}

// TestBacklogAtRateZeroAfterPause asserts that peers holding more than the floor at rate
// zero after a pause still let an expiry or a claim through: live claims expire and are
// asked again, and requests at a committed height do not count.
func TestBacklogAtRateZeroAfterPause(t *testing.T) {
	t.Run("live claims expire", func(t *testing.T) {
		f := newClaimFixture(t, 2, 16)
		for peer := range f.peers {
			f.ps(peer).AddRequests(f.height, 0, createBitArray(int(f.parts.Total())*2, []int{8*peer + 0, 8*peer + 1, 8*peer + 2,
				8*peer + 3, 8*peer + 4, 8*peer + 5, 8*peer + 6, 8*peer + 7}))
			f.age(peer, f.height, 10*time.Second)
		}
		f.r.scan()
		n, all := f.claimants(f.height)
		require.Equal(t, 2, n, "both peers are asked again")
		require.Len(t, all, 2*RetryBacklogMin, "each up to the floor")
	})
	t.Run("committed requests", func(t *testing.T) {
		f := newPauseFixture(t, 2)
		entry := addCatchupEntry(f.r, f.height, 0, f.parts.Header())
		for i, ps := range f.peers {
			ps.AddRequests(f.height, 0, createBitArray(int(f.parts.Total())*2, []int{8*i + 0, 8*i + 1, 8*i + 2, 8*i + 3,
				8*i + 4, 8*i + 5, 8*i + 6, 8*i + 7}))
		}
		// committed but still incomplete here: Prune would fill the entry from the store, so
		// only the committed-height guard, not completeness, keeps these out of the backlog.
		f.r.store.SaveBlock(f.block, f.parts, testCommit(f.block, f.parts))
		require.False(t, entry.block.IsComplete())
		f.next(t)
		for _, ps := range f.peers {
			ageRequests(ps, f.height, 0, 10*time.Second)
		}
		f.r.scan()
		require.True(t, f.asked(f.height+1, 0), "requests at the committed height do not block the next one")
	})
	t.Run("parity requests", func(t *testing.T) {
		f := newClaimFixture(t, 1, 16)
		total := int(f.parts.Total())
		f.ps(0).AddRequests(f.height, 0, createBitArray(2*total, []int{total, total + 1, total + 2, total + 3, total + 4, total + 5}))
		f.r.retryWants()
		var originals []int
		for _, i := range f.asked(0, f.height) {
			if i < total {
				originals = append(originals, i)
			}
		}
		require.Len(t, originals, RetryBacklogMin, "parity requests leave the backlog to originals")
	})
}

// TestBacklogAfterTipHandoffPauseResume reproduces a wedge: tip requests expire and are
// requeued, the idle tip is handed off, claimed and committed, the node pauses, and on
// resume the one part missing at the next height must still be asked.
func TestBacklogAfterTipHandoffPauseResume(t *testing.T) {
	f := newPauseFixture(t, 2)
	h, total := f.height, int(f.parts.Total())
	require.True(t, f.r.AddProposal(f.cb))
	tipAsks := [][]int{{0, 1, 2, 3, total, total + 1, total + 2, total + 3}, {4, 5, 6, 7, total + 4, total + 5, total + 6, total + 7}}
	for i, ps := range f.peers {
		ps.AddRequests(h, 0, createBitArray(2*total, tipAsks[i]))
		ageRequests(ps, h, 0, 3*f.r.requestTimeout)
	}
	setTipProgress(f.r, h, 0, 3*f.r.requestTimeout)
	f.r.scan()
	f.r.pmtx.Lock()
	entry := f.r.proposals[h][0]
	f.r.pmtx.Unlock()
	require.True(t, entry.catchup, "the idle tip was handed off")
	for i, ps := range f.peers {
		require.True(t, ps.HasRequests(h, 0), "peer %d claimed at the handed-off entry", i)
		ps.AddRequests(h, 0, createBitArray(2*total, tipAsks[i])) // the requeued haves ask again
	}

	f.commit(t, entry)
	f.next(t)
	for _, ps := range f.peers {
		ageRequests(ps, h, 0, 10*time.Second) // paused: no part, no credit, rate 0
		require.Zero(t, ps.HeldRate())
	}
	f.r.scan()
	require.True(t, f.asked(h+1, 0), "the next height's missing part is asked on resume")
}

// TestPartExpiredAtEveryPeerIsAskedAgain reproduces a stall after a pause: both peers'
// tip requests for the one missing part expire in one scan after the height commits; the
// part is asked again of one, then of the other once that expires, whatever the timeout.
func TestPartExpiredAtEveryPeerIsAskedAgain(t *testing.T) {
	for _, timeout := range []time.Duration{time.Second, 2 * time.Second} {
		setCatchupTimeout(t, timeout)
		f := newPauseFixture(t, 2)
		h, total := f.height, int(f.parts.Total())
		require.True(t, f.r.AddProposal(f.cb))
		f.r.pmtx.Lock()
		entry := f.r.proposals[h][0]
		f.r.pmtx.Unlock()
		for i := 1; i < total; i++ {
			_, err := entry.block.AddOriginalPart(f.parts.GetPart(i))
			require.NoError(t, err)
		}
		for _, ps := range f.peers {
			ps.AddRequests(h, 0, createBitArray(2*total, []int{0}))
		}
		psh := f.parts.Header()
		f.r.AddCommitment(h, 0, &psh)
		for _, ps := range f.peers {
			ageRequests(ps, h, 0, 3*timeout)
		}
		f.r.scan()
		asked := -1
		for i, ps := range f.peers {
			if ps.HasRequests(h, 0) {
				asked = i
			}
		}
		require.NotEqual(t, -1, asked, "T=%v: the part expired at every peer is asked again", timeout)

		ageRequests(f.peers[asked], h, 0, 2*timeout)
		f.r.scan()
		require.True(t, f.peers[1-asked].HasRequests(h, 0), "T=%v: then of the other peer", timeout)
		require.False(t, f.peers[asked].HasRequests(h, 0))
	}
}

// TestTakeOverWindowAtHeldRate asserts that with adaptive windows a drained thief takes
// over up to the window of its held rate, not the minimum window.
func TestTakeOverWindowAtHeldRate(t *testing.T) {
	f, _, thief := takeOverFixture(t, 1, 0)
	setRetryWindow(t, 4, 16)
	setHeldRate(thief, 12, 1500*time.Millisecond)
	f.r.scan()
	require.Equal(t, []int{0, 1, 2, 3, 4, 5, 6, 7}, f.asked(1, f.height))
}

// TestFastPeerAskedShortfallAfterSmallAsk covers a pause: a fast peer served a small ask just
// before a pause. Its rate is of the time it was busy, not its last second's count, so on
// resume it is asked the whole shortfall, not a trickler's share.
func TestFastPeerAskedShortfallAfterSmallAsk(t *testing.T) {
	missing := make([]int, 29)
	for i := range missing {
		missing[i] = i
	}
	f := newClaimFixture(t, 2, 16, missing...)
	setRetryWindow(t, 16, 128)
	fast, trickler := f.ps(0), f.ps(1)
	asked := time.Now().Add(-12 * time.Second)
	for i := 1; i <= 32; i++ {
		creditAt(fast, asked, asked.Add(time.Duration(i)*25*time.Millisecond))
	}
	small := asked.Add(1500 * time.Millisecond)
	creditAt(fast, small, small.Add(25*time.Millisecond))
	creditAt(fast, small, small.Add(50*time.Millisecond))
	for i := 1; i <= 4; i++ {
		creditAt(trickler, asked, asked.Add(time.Duration(i)*250*time.Millisecond))
	}

	f.r.scan()
	require.Len(t, f.asked(0, f.height), len(missing), "the fast peer is asked the shortfall")
	require.Empty(t, f.asked(1, f.height), "the trickler is not")
}

// TestOwnStallNotChargedToPeer covers our own pause: a fast peer asked just before our 10 s pause
// sends its parts after the resume, read before or after the first scan. The pause is not its
// busy time, so it still outranks a trickler reading 8/s and is asked the shortfall.
func TestOwnStallNotChargedToPeer(t *testing.T) {
	for _, tc := range []struct {
		name              string
		lastScan, stalled time.Duration // ago; stalled 0: no scan since the resume
	}{
		{"read before the first scan", 10 * time.Second, 0},
		{"read after the first scan", 50 * time.Millisecond, 50 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			missing := make([]int, 29)
			for i := range missing {
				missing[i] = i
			}
			f := newClaimFixture(t, 2, 16, missing...)
			setRetryWindow(t, 16, 128)
			fast, trickler := f.ps(0), f.ps(1)
			setHeldRate(fast, 40, 10200*time.Millisecond)
			setHeldRate(trickler, 8, 100*time.Millisecond)
			fast.AddRequests(f.height, 0, createBitArray(2*len(missing), []int{0, 1, 2, 3}))
			f.age(0, f.height, 10100*time.Millisecond)
			f.r.lastScan.Store(time.Now().Add(-tc.lastScan).UnixNano())
			if tc.stalled > 0 {
				f.r.stallEnd.Store(time.Now().Add(-tc.stalled).UnixNano())
			}
			for i := range 4 {
				f.deliver(0, i)
			}
			require.Greater(t, fast.HeldRate(), 2*trickler.HeldRate())

			f.r.scan()
			require.Len(t, f.asked(0, f.height), len(missing)-4, "the fast peer is asked the shortfall")
			require.Empty(t, f.asked(1, f.height), "the trickler is not")
		})
	}
}

// TestFastPeerNotLockedOut asserts that a fast peer with no rate, never measured or voided by
// two unserved expiries, beside a slow claimant, is probed for RetryBacklogMin parts on the
// next scan, then asked twice what it has served on each scan, up to a full window.
func TestFastPeerNotLockedOut(t *testing.T) {
	f := newClaimFixture(t, 2, 16)
	slow, fast, total := f.ps(0), f.ps(1), int(f.parts.Total())
	slow.AddRequests(f.height, 0, createBitArray(2*total, []int{0, 1, 2, 3}))
	setRate(slow, 2)
	require.Zero(t, fast.HeldRate())

	f.r.scan()
	probe := f.asked(1, f.height)
	require.Len(t, probe, RetryBacklogMin, "the fast peer is probed")
	for _, i := range probe {
		f.deliver(1, i)
	}
	for _, n := range []int{8, total - 16} { // then the rest, 15, under a window
		f.r.scan()
		asked := f.asked(1, f.height)
		require.Len(t, asked, n, "then asked twice what it served, up to a window")
		for _, i := range asked {
			f.deliver(1, i)
		}
	}
}

// TestBacklogFloorAdmitsBestCandidate reproduces the post-pause wedge with every candidate
// over its backlog with live asks: the lowest entry nobody claims still asks the candidate
// with the highest held rate for RetryBacklogMin parts, and an entry above it waits.
func TestBacklogFloorAdmitsBestCandidate(t *testing.T) {
	for range 6 { // candidates are shuffled
		f := newClaimFixture(t, 3, 16)
		next := f.height + 1
		addCatchupEntry(f.r, next, 0, f.parts.Header())
		total := int(f.parts.Total())
		tip := addCatchupEntry(f.r, next+1, 0, f.parts.Header())
		f.r.pmtx.Lock()
		tip.catchup = false
		f.r.pmtx.Unlock()
		asks := make([]int, 30)
		for i := range asks {
			asks[i] = i
		}
		for i, rate := range []int{2, 9, 5} {
			ps := f.ps(i)
			setRate(ps, rate)
			ps.AddRequests(next+1, 0, createBitArray(2*total, asks)) // over max(4, 2 s x rate)
			live, limit := f.r.backlog(ps, nil)
			require.GreaterOrEqual(t, live, limit)
		}
		f.r.retryWants()
		require.Equal(t, []int{0, 1, 2, 3}, f.asked(1, f.height), "the fastest candidate gets the floor")
		require.Empty(t, f.asked(0, f.height))
		require.Empty(t, f.asked(2, f.height))
		n, _ := f.claimants(next)
		require.Zero(t, n, "the entry above waits for the lower one")

		f.r.retryWants()
		require.Equal(t, []int{0, 1, 2, 3}, f.asked(1, f.height), "a claimed entry gets no second floor")
	}
}

// TestCandidatesFastestFirst asserts that an entry with room for one claimant is asked of
// the drained peer of the highest held rate, not of a shuffled one.
func TestCandidatesFastestFirst(t *testing.T) {
	for range 20 {
		f := newClaimFixture(t, 2, 16)
		setRetryClaimants(t, 1)
		setHeldRate(f.ps(0), 5, 1500*time.Millisecond)
		setHeldRate(f.ps(1), 30, 1500*time.Millisecond)
		f.r.retryWants()
		require.Empty(t, f.asked(0, f.height), "the slow peer is not asked first")
		require.Len(t, f.asked(1, f.height), 16)
	}
}

// TestBurstDoesNotOutrankSteadyPeer asserts that parts arriving in one read count no more
// than their number: a peer sending 32 at once within a round trip of the ask holds 32, so
// a steady 45/s peer is asked first, and a 4-part probe answered at once reads 4.
func TestBurstDoesNotOutrankSteadyPeer(t *testing.T) {
	for range 20 { // candidates are shuffled
		f := newClaimFixture(t, 3, 16)
		setRetryClaimants(t, 1)
		burst, steady, probed := f.ps(0), f.ps(1), f.ps(2)
		asked := time.Now().Add(-time.Second)
		read := asked.Add(50 * time.Millisecond)
		for i := range 32 {
			creditAt(burst, asked, read.Add(time.Duration(i)*time.Millisecond))
		}
		for range 4 {
			creditAt(probed, asked, read)
		}
		setRate(steady, 45)
		require.Equal(t, 32, burst.HeldRate())
		require.Equal(t, 4, probed.HeldRate())
		require.Equal(t, 45, steady.HeldRate())
		f.r.retryWants()
		require.Empty(t, f.asked(0, f.height), "the burst is not asked first")
		require.Len(t, f.asked(1, f.height), 16)
	}
}

// deepQueue asks the victim for every part of the fixture's entry, a deep queue it serves
// slowly, and returns the height of a new entry above it missing only part 0.
func deepQueue(t *testing.T, f *claimFixture, victim *PeerState) int64 {
	total := int(f.parts.Total())
	all := make([]int, total)
	for i := range all {
		all[i] = i
	}
	victim.AddRequests(f.height, 0, createBitArray(2*total, all))
	next := addCatchupEntry(f.r, f.height+1, 0, f.parts.Header())
	for i := 1; i < total; i++ {
		_, err := next.block.AddOriginalPart(f.parts.GetPart(i))
		require.NoError(t, err)
	}
	return f.height + 1
}

// slowSinglePart is a 1-part catch-up entry asked 25 s ago of only a slow victim, whose part
// at the entry below, where it holds a deep queue, keeps its claim fresh, and a thief.
func slowSinglePart(t *testing.T) (*claimFixture, *PeerState, *PeerState, int64) {
	f := newClaimFixture(t, 2, 16)
	victim, thief := f.ps(0), f.ps(1)
	next := deepQueue(t, f, victim)
	victim.AddRequests(next, 0, createBitArray(2*int(f.parts.Total()), []int{0}))
	f.age(0, next, 25*time.Second)
	victim.ReceivedPart(f.height, 0, 0, time.Time{}, false, true)
	setRate(victim, 4)
	return f, victim, thief, next
}

// TestUnaskedThiefTakesOverSinglePart asserts that a peer never asked at an entry takes
// over its single part from a slow claimant on the next scan, however long ago it delivered.
func TestUnaskedThiefTakesOverSinglePart(t *testing.T) {
	f, _, thief, next := slowSinglePart(t)
	setHeldRate(thief, 20, 200*time.Millisecond) // delivered at another entry
	f.r.scan()
	require.Equal(t, []int{0}, f.asked(0, next), "the victim's claim is fresh")
	require.Equal(t, []int{0}, f.asked(1, next), "the thief takes the single part")

	f, _, thief, next = slowSinglePart(t)
	setHeldRate(thief, 20, time.Minute)
	f.r.scan()
	require.Equal(t, []int{0}, f.asked(1, next), "an idle thief keeps its rate")
}

// TestSlowQueueDoesNotStallSinglePart reproduces a stall behind a slow peer with a deep queue
// at the entry below whose parts there keep its claims fresh: a new 1-part height is asked of
// the fast peer, one asked of the slow peer is taken over, and either completes on the first scan.
func TestSlowQueueDoesNotStallSinglePart(t *testing.T) {
	setup := func(t *testing.T) (*claimFixture, *PeerState, *PeerState, int64) {
		f := newClaimFixture(t, 2, 16)
		slow, fast := f.ps(0), f.ps(1)
		next := deepQueue(t, f, slow)
		setRate(slow, 4)
		setHeldRate(fast, 40, 200*time.Millisecond)
		return f, slow, fast, next
	}
	// scans runs scans, the slow peer sending a part of its queue before each, until the fast
	// peer is asked for the part, which it sends at once, and returns how many it took.
	scans := func(f *claimFixture, slow, fast *PeerState, next int64) int {
		for n := 1; n <= 20; n++ {
			slow.ReceivedPart(f.height, 0, uint32(n), time.Time{}, false, true)
			setRate(slow, 4)
			setHeldRate(fast, 40, 200*time.Millisecond)
			f.r.scan()
			if slices.Contains(f.asked(1, next), 0) {
				f.deliverAt(1, next, 0)
				return n
			}
		}
		return -1
	}
	entry := func(f *claimFixture, next int64) *proposalData { return tipEntry(f.r, next, 0) }
	t.Run("new height", func(t *testing.T) {
		for range 6 { // candidates are shuffled
			f, slow, fast, next := setup(t)
			f.r.retryWants()
			n, _ := f.claimants(next)
			require.Equal(t, 1, n, "the slow peer, over its backlog, is not asked")
			require.Equal(t, 1, scans(f, slow, fast, next))
			require.True(t, entry(f, next).block.IsComplete())
		}
	})
	t.Run("asked of the slow peer", func(t *testing.T) {
		f, slow, fast, next := setup(t)
		slow.AddRequests(next, 0, createBitArray(2*int(f.parts.Total()), []int{0}))
		f.age(0, next, 1500*time.Millisecond)
		require.Equal(t, 1, scans(f, slow, fast, next))
		require.True(t, entry(f, next).block.IsComplete())
	})
}

// TestCommittedRoundAloneUnfinished asserts that once a round is committed, an incomplete
// catch-up entry for another round at that height is no longer unfinished, while a polka
// alone (AddCommitment without MarkCommitted) leaves it unfinished.
func TestCommittedRoundAloneUnfinished(t *testing.T) {
	f := newClaimFixture(t, 0, 4)
	psh := f.parts.Header()
	f.r.AddCommitment(f.height, 1, &psh)
	require.Len(t, f.r.sortedUnfinished(), 2, "a polka keeps the other rounds fetched")
	f.r.MarkCommitted(f.height, 1, &psh)
	entries := f.r.sortedUnfinished()
	require.Len(t, entries, 1)
	require.Equal(t, int32(1), entries[0].compactBlock.Proposal.Round)
}

// TestRequeueExpiredSurvivesDeletedRound asserts that requeueing expired parts does not
// panic when an announcer's round is deleted meanwhile, as by a prune.
func TestRequeueExpiredSurvivesDeletedRound(t *testing.T) {
	r, peers, cb, total := newTipFixture(t, 2)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	expired, announcer := r.getPeer(peers[0].ID()), r.getPeer(peers[1].ID())
	parts := createBitArray(total, []int{0, 1, 2})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 20000; i++ {
			announcer.AddHaves(h, round, parts)
			announcer.DeleteRound(h, round)
		}
	}()
	require.NotPanics(t, func() {
		for {
			select {
			case <-done:
				return
			default:
				r.requeueExpired(expired, h, round, parts)
				for len(announcer.receivedHaves) > 0 {
					<-announcer.receivedHaves
				}
			}
		}
	})
}

// newRoundsFixture is a claim fixture whose round 0 entry is a never served catch-up entry
// of 100 parts, as for a cached compact block, with the fixture's block as round 1.
func newRoundsFixture(t *testing.T) *claimFixture {
	f := newClaimFixture(t, 2, 4)
	setRetryClaimants(t, 1)
	addCatchupEntry(f.r, f.height, 0, types.PartSetHeader{Total: 100, Hash: cmtrand.Bytes(32)})
	f.r.retryWants()
	n, _ := f.claimants(f.height)
	require.Equal(t, 1, n, "round 0 has its claimant")
	return f
}

// roundWants returns how many wants were sent for round.
func (f *claimFixture) roundWants(round int32) int {
	n := 0
	for _, rp := range f.peers {
		for _, want := range rp.sentWantMsgs() {
			if want.Round == round {
				n++
			}
		}
	}
	return n
}

// fillRound delivers every part asked at round until its entry completes.
func (f *claimFixture) fillRound(t *testing.T, entry *proposalData, round int32) {
	require.Eventually(t, func() bool {
		for i, rp := range f.peers {
			reqs, ok := f.ps(i).GetRequests(f.height, round)
			if !ok {
				continue
			}
			for _, index := range reqs.GetTrueIndices() {
				part := f.parts.GetPart(index)
				f.r.handleRecoveryPart(rp.ID(), &proptypes.RecoveryPart{Height: f.height, Round: round, Index: part.Index, Data: part.Bytes, Proof: &part.Proof})
			}
		}
		f.r.retryWants()
		return entry.block.IsComplete()
	}, 5*time.Second, 10*time.Millisecond)
}

// TestOtherRoundDoesNotHoldClaims asserts that a round with unclaimed parts does not keep
// another round of its height from gaining claimants, and that once a round is committed
// no other round of its height is asked for.
func TestOtherRoundDoesNotHoldClaims(t *testing.T) {
	t.Run("uncommitted", func(t *testing.T) {
		f := newRoundsFixture(t)
		entry := addCatchupEntry(f.r, f.height, 1, f.parts.Header())
		f.r.retryWants()
		require.Positive(t, f.roundWants(1), "round 1 gains a claimant on the first pass")
		f.fillRound(t, entry, 1)
	})
	t.Run("committed", func(t *testing.T) {
		f := newRoundsFixture(t)
		before := f.roundWants(0)
		psh := f.parts.Header()
		f.r.AddCommitment(f.height, 1, &psh)
		f.r.MarkCommitted(f.height, 1, &psh)
		f.r.retryWants()
		require.Positive(t, f.roundWants(1), "round 1 gains a claimant on the first pass")
		f.fillRound(t, tipEntry(f.r, f.height, 1), 1)
		aged := 0
		for i := range f.peers { // round 0's claim expires, so only the commit keeps it from being asked again
			if _, ok := f.ps(i).GetRequests(f.height, 0); ok {
				ageRequests(f.ps(i), f.height, 0, 2*CatchupRequestTimeout)
				aged++
			}
		}
		require.Equal(t, 1, aged, "round 0 has one claimant")
		f.r.scan()
		require.Equal(t, before, f.roundWants(0), "no want goes to round 0 after the commit")
	})
}

// TestHandedOffTipRequeuesExpiredClaim reproduces a withheld proposal: the idle tip's
// hand-off claim goes to a silent peer, then another peer announces every part. The
// silent claim expires at the tip timeout, its parts are asked of the announcer, and the
// block completes.
func TestHandedOffTipRequeuesExpiredClaim(t *testing.T) {
	r, peers, cb, parts := newTipFixtureParts(t, 1)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	silent := r.getPeer(peers[0].ID())
	setTipProgress(r, h, round, r.requestTimeout)
	r.scan()
	claimed, ok := silent.GetRequests(h, round)
	require.True(t, ok)
	require.NotEmpty(t, claimed.GetTrueIndices(), "the hand-off claim goes to the silent peer")
	claimed = claimed.Copy()

	rp := addRecordingPeer(t, r, 0)
	announcer := r.getPeer(rp.ID())
	announcer.SetConsensusPeerState(&MockPeerStateEditor{height: h})
	t.Cleanup(announcer.cancel)
	go r.requestFromPeer(announcer)
	deliver := func() {
		reqs, ok := announcer.GetRequests(h, round)
		if !ok {
			return
		}
		for _, index := range reqs.GetTrueIndices() {
			part := parts.GetPart(index)
			r.handleRecoveryPart(rp.ID(), &proptypes.RecoveryPart{Height: h, Round: round, Index: part.Index, Data: part.Bytes, Proof: &part.Proof})
		}
	}
	// it announces only the claimed parts, so nothing else spends its request budget.
	all := &proptypes.HaveParts{Height: h, Round: round}
	for _, i := range claimed.GetTrueIndices() {
		all.Parts = append(all.Parts, proptypes.PartMetaData{Index: uint32(i), Hash: cb.PartsHashes[i]})
	}
	r.handleHaves(rp.ID(), all)
	time.Sleep(100 * time.Millisecond)
	for _, index := range claimed.GetTrueIndices() {
		require.False(t, askedIndex(rp, index), "part %d is held by the silent claim", index)
	}

	// expiry alone, without a claim pass that could ask the announcer: only the requeue can.
	ageRequests(silent, h, round, 2*r.requestTimeout)
	r.expireRequests(silent, h, round, nil)
	require.False(t, silent.HasRequests(h, round), "the silent claim expired")
	require.Eventually(t, func() bool {
		deliver() // the announcer's request budget refills as it serves
		for _, index := range claimed.GetTrueIndices() {
			if !askedIndex(rp, index) {
				return false
			}
		}
		return true
	}, time.Second, 5*time.Millisecond, "the expired claim is asked of the announcer")

	entry := tipEntry(r, h, round)
	require.Eventually(t, func() bool {
		deliver()
		if silent.HasRequests(h, round) {
			ageRequests(silent, h, round, r.requestTimeout)
		}
		r.scan()
		return entry.block.IsComplete()
	}, 5*time.Second, 20*time.Millisecond)
}

// TestRefusedPeerAskedOnceOthersExpired asserts that a peer refused at an entry is a
// candidate again once every other peer there expired, and that the scan then asks it.
func TestRefusedPeerAskedOnceOthersExpired(t *testing.T) {
	t.Run("candidates", func(t *testing.T) {
		f := newClaimFixture(t, 2, 4)
		refused, other := f.ps(0), f.ps(1)
		expired := createBitArray(2*int(f.parts.Total()), []int{0})
		ec := &entryClaims{height: f.height, claims: map[*PeerState]claim{
			refused: {refused: true, expired: expired},
			other:   {expired: expired},
		}}
		require.Contains(t, ec.candidates(f.r.getPeers()), refused, "the other peer expired")
		ec.claims[other] = claim{}
		require.NotContains(t, ec.candidates(f.r.getPeers()), refused, "the other peer is fresh")
	})
	t.Run("scan", func(t *testing.T) {
		f := newClaimFixture(t, 2, 4)
		f.r.retryWants()
		next := f.height + 1
		addCatchupEntry(f.r, next, 0, f.parts.Header())
		f.age(0, f.height, 2*CatchupRequestTimeout)
		f.age(1, f.height, 3*CatchupRequestTimeout/2)
		// peer 0 serves a higher entry, peer 1 delivers nothing.
		busy := f.ps(0)
		busy.AddRequests(next, 0, createBitArray(int(f.parts.Total())*2, []int{0}))
		busy.ReceivedPart(next, 0, 0, time.Time{}, false, true)
		f.r.scan()
		require.True(t, busy.Claim(f.height, 0).refused)
		require.NotEmpty(t, f.asked(0, f.height), "the refused peer is asked once the other expired")
	})
}

// TestRefillSkipsTipAndEmptiedClaim asserts that a part event at a tip entry does not wait
// for the claim lock, and that a refill sends nothing to a peer whose requests expired
// while it waited for the lock.
func TestRefillSkipsTipAndEmptiedClaim(t *testing.T) {
	t.Run("tip", func(t *testing.T) {
		r, peers, cb, total := newTipFixture(t, 1)
		h, round := cb.Proposal.Height, cb.Proposal.Round
		ps := r.getPeer(peers[0].ID())
		ps.AddRequests(h, round, createBitArray(total, []int{0, 1}))
		r.claimMtx.Lock()
		defer r.claimMtx.Unlock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.refill(ps, h, round)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("a tip part event waited for the claim lock")
		}
	})
	t.Run("emptied claim", func(t *testing.T) {
		f := newClaimFixture(t, 1, 4)
		ps := f.ps(0)
		ps.AddRequests(f.height, 0, createBitArray(2*int(f.parts.Total()), []int{0}))
		f.r.claimMtx.Lock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.r.refill(ps, f.height, 0)
		}()
		time.Sleep(100 * time.Millisecond) // the refill waits for the claim lock
		f.age(0, f.height, 3*CatchupRequestTimeout)
		require.NotNil(t, ps.ExpireClaim(f.height, 0, ps.Claim(f.height, 0).clock, true, false, true))
		f.r.claimMtx.Unlock()
		<-done
		require.Zero(t, f.peers[0].sentWants(), "a peer with no request left is no claimant")
	})
}

// TestPartEventAfterRequestCleared asserts that a part event reaches the peer's request
// loop only once the part's request is cleared, so a refill counts it as arrived.
func TestPartEventAfterRequestCleared(t *testing.T) {
	f := newClaimFixture(t, 1, 4)
	f.r.retryWants()
	ps := f.ps(0)
	ps.mtx.RLock() // holds back the request clearing, not the reads before it
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.deliver(0, 0)
	}()
	time.Sleep(100 * time.Millisecond)
	events := len(ps.receivedParts)
	ps.mtx.RUnlock()
	<-done
	require.Zero(t, events, "no part event before the request is cleared")
	require.Len(t, ps.receivedParts, 1)
}

// TestTakeOverSkipsHeldParts asserts that a take-over and the victim's backlog count only
// the victim's parts still missing: another peer sent 0-4, so the thief is asked 5-9, and
// the next scan asks no one for a held part.
func TestTakeOverSkipsHeldParts(t *testing.T) {
	f := newClaimFixture(t, 3, 16, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9)
	victim, thief, other := f.ps(0), f.ps(1), f.ps(2)
	total := 2 * int(f.parts.Total())
	victim.AddRequests(f.height, 0, createBitArray(total, []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}))
	f.age(0, f.height, 1500*time.Millisecond)
	setRate(victim, 2)
	other.AddRequests(f.height, 0, createBitArray(total, []int{0, 1, 2, 3, 4}))
	for i := range 5 {
		f.deliver(2, i)
	}
	setHeldRate(thief, 20, time.Second)
	live, _ := f.r.backlog(victim, nil)
	require.Equal(t, 5, live, "held parts are no backlog")

	f.r.scan()
	require.Equal(t, []int{5, 6, 7, 8, 9}, f.asked(1, f.height), "only the missing parts")
	f.r.scan()
	for i := range f.peers {
		for _, index := range askedIndices(f.peers[i]) {
			require.GreaterOrEqual(t, index, 5, "peer %d asked for held part %d", i, index)
		}
	}
}

// TestBusySinceFirstOutstandingAsk asserts that a part's busy time starts at the first ask
// still outstanding at its entry, not the latest: a later ask does not shorten it.
func TestBusySinceFirstOutstandingAsk(t *testing.T) {
	ps := newTestPeerState()
	ps.AddRequests(1, 0, createBitArray(8, []int{0}))
	time.Sleep(50 * time.Millisecond)
	ps.AddRequests(1, 0, createBitArray(8, []int{1}))
	ps.ReceivedPart(1, 0, 0, time.Time{}, false, true)
	ps.mtx.RLock()
	busy := ps.credits[0].busy
	ps.mtx.RUnlock()
	require.GreaterOrEqual(t, busy, 50*time.Millisecond)
	require.LessOrEqual(t, ps.HeldRate(), 20)
}

// TestPausedCreditKeepsHeldRate asserts that parts read while we were paused, whose busy
// time the pause hides, keep the peer's held rate, still count toward its current rate, and
// add no sample to a peer with none.
func TestPausedCreditKeepsHeldRate(t *testing.T) {
	f := newClaimFixture(t, 2, 16, 0, 1, 2, 3, 4, 5, 6, 7)
	measured, fresh := f.ps(0), f.ps(1)
	all := createBitArray(2*int(f.parts.Total()), []int{0, 1, 2, 3, 4, 5, 6, 7})
	measured.AddRequests(f.height, 0, all)
	fresh.AddRequests(f.height, 0, all)
	setRate(measured, 10)
	f.r.lastScan.Store(time.Now().Add(-2 * time.Second).UnixNano())
	for i := range 8 {
		f.deliver(0, i)
	}
	require.InDelta(t, 10, measured.HeldRate(), 1)
	require.GreaterOrEqual(t, measured.Rate(time.Now()), 8)

	fresh.ReceivedPart(f.height, 0, 0, time.Now(), true, true)
	require.Zero(t, fresh.HeldRate())
	require.WithinDuration(t, time.Now(), fresh.LastCredit(), time.Second)
}

// TestUnservedStrikeOncePerAsk asserts that claims at two entries expiring unserved in one
// scan count as one unserved expiry, and that a claim asked after it is a second.
func TestUnservedStrikeOncePerAsk(t *testing.T) {
	f := newClaimFixture(t, 1, 16, 0, 1, 2, 3)
	next := f.height + 1
	addCatchupEntry(f.r, next, 0, f.parts.Header())
	ps, total := f.ps(0), 2*int(f.parts.Total())
	ps.AddRequests(f.height, 0, createBitArray(total, []int{0, 1}))
	ps.AddRequests(next, 0, createBitArray(total, []int{0, 1}))
	setHeldRate(ps, 40, 10*time.Second)
	f.age(0, f.height, 3*catchupTimeout())
	f.age(0, next, 3*catchupTimeout())
	f.r.scan()
	require.False(t, ps.Claim(f.height, 0).expired.IsEmpty(), "both claims expired")
	require.False(t, ps.Claim(next, 0).expired.IsEmpty())
	require.Equal(t, 40, ps.HeldRate(), "one scan's expiries are one strike")

	ps.AddRequests(next, 0, createBitArray(total, []int{2}))
	f.age(0, next, 3*catchupTimeout())
	f.r.scan()
	require.Zero(t, ps.HeldRate(), "a claim asked after it is a second")
}

// TestPartlyServedExpiryNoStrike asserts that a claim the peer answered in part before going
// quiet expires without a strike: only a claim with no part since its oldest ask counts.
func TestPartlyServedExpiryNoStrike(t *testing.T) {
	f := newClaimFixture(t, 1, 16, 0, 1, 2, 3)
	ps, total := f.ps(0), 2*int(f.parts.Total())
	ps.AddRequests(f.height, 0, createBitArray(total, []int{0, 1, 2}))
	setHeldRate(ps, 40, 10*time.Second)
	ps.ReceivedPart(f.height, 0, 0, time.Time{}, false, true)
	// the ask, then its one answer, both past the catch-up timeout
	asked := time.Now().Add(-3 * catchupTimeout())
	ps.mtx.Lock()
	rdata := ps.state[f.height][0]
	rdata.requestedAt, rdata.busySince = asked, asked
	rdata.lastPartAt, ps.lastCreditAt = asked.Add(time.Millisecond), asked.Add(time.Millisecond)
	ps.mtx.Unlock()

	f.r.scan()
	require.False(t, ps.Claim(f.height, 0).expired.IsEmpty(), "the claim expired")
	ps.mtx.RLock()
	defer ps.mtx.RUnlock()
	require.Zero(t, ps.unserved, "a partly served claim is no strike")
}

// TestTakeOverVictimByRate asserts that a take-over needs the victim slow now and held: a
// peer as fast as the thief whose current rate dips is spared once it served the claim, a
// formerly fast one that trickles is not, and of two slow claimants the slower now is the
// victim, not the larger.
func TestTakeOverVictimByRate(t *testing.T) {
	t.Run("equal share, jittery rate", func(t *testing.T) {
		f, victim, thief := takeOverFixture(t, 0, 0)
		setRetryWindow(t, retryWindowMin(), 64) // above the held rates
		victim.AddRequests(f.height, 0, createBitArray(int(f.parts.Total())*2, []int{8}))
		f.age(0, f.height, 1500*time.Millisecond)
		victim.ReceivedPart(f.height, 0, 8, time.Time{}, false, true) // a part since the ask
		setHeldRate(victim, 20, 1500*time.Millisecond)
		setHeldRate(thief, 20, 1500*time.Millisecond)
		require.Less(t, 2*victim.Rate(time.Now()), thief.HeldRate())
		f.r.scan()
		require.Empty(t, f.asked(1, f.height))
	})
	t.Run("formerly fast, trickling", func(t *testing.T) {
		f, victim, thief := takeOverFixture(t, 0, 0)
		setRetryWindow(t, retryWindowMin(), 64)
		now := time.Now()
		// its last trickled part answered the claim, so only its held rate, not an unserved
		// claim, exposes it.
		victim.mtx.Lock()
		victim.state[f.height][0].lastPartAt = now.Add(-time.Second)
		victim.mtx.Unlock()
		c := victim.Claim(f.height, 0)
		require.True(t, c.lastPartAt.After(c.askedAt), "the victim served its claim")
		setHeldRate(victim, 40, 3*time.Second)
		creditAt(victim, now.Add(-3*time.Second), now.Add(-2*time.Second))
		creditAt(victim, now.Add(-2*time.Second), now.Add(-time.Second))
		setHeldRate(thief, 40, time.Second)
		require.Less(t, 3*victim.HeldRate(), 40)
		f.r.scan()
		require.Equal(t, []int{0, 1, 2, 3, 4, 5, 6, 7}, f.asked(1, f.height))
	})
	t.Run("slower, not larger", func(t *testing.T) {
		f := newClaimFixture(t, 3, 16, 0, 1, 2, 3, 4, 5, 6, 7)
		large, small, thief := f.ps(0), f.ps(1), f.ps(2)
		total := 2 * int(f.parts.Total())
		large.AddRequests(f.height, 0, createBitArray(total, []int{0, 1, 2, 3, 4, 5}))
		small.AddRequests(f.height, 0, createBitArray(total, []int{6, 7}))
		f.age(0, f.height, 1500*time.Millisecond)
		f.age(1, f.height, 1500*time.Millisecond)
		setRate(large, 6)
		setRate(small, 1)
		setHeldRate(thief, 40, time.Second)
		f.r.scan()
		require.Equal(t, []int{6, 7}, f.asked(2, f.height))
	})
}

// TestUnservedClaimTakenOverDespiteHeldRate asserts that a held rate does not shield a claim
// that got no part since its ask: the victim's past speed says nothing of this claim.
func TestUnservedClaimTakenOverDespiteHeldRate(t *testing.T) {
	f, victim, thief := takeOverFixture(t, 0, 0)
	setRetryWindow(t, retryWindowMin(), 64) // above the held rates
	setHeldRate(victim, 40, 1500*time.Millisecond)
	setHeldRate(thief, 30, time.Second)
	require.Less(t, 2*victim.Rate(time.Now()), thief.HeldRate(), "slow now")
	require.GreaterOrEqual(t, 3*f.r.cappedRate(victim), thief.HeldRate(), "a held rate that would shield a served claim")
	f.r.scan()
	require.Equal(t, []int{0, 1, 2, 3, 4, 5, 6, 7}, f.asked(1, f.height))
}

// TestVictimFor asserts that a claim slow now is taken over unless it was served since its
// ask at a held rate near the thief's, and a claim idle past idleBy is taken whatever the rates.
func TestVictimFor(t *testing.T) {
	now := time.Now()
	idleBy := now.Add(-time.Second)
	parts := createBitArray(16, []int{0, 1, 2})
	for _, tc := range []struct {
		name   string
		claim  singleClaim
		victim bool
	}{
		{"unserved, high held, low rate", singleClaim{rate: 1, held: 40, active: now}, true},
		{"served, high held, low rate", singleClaim{rate: 1, held: 40, active: now, served: true}, false},
		{"served, low held, low rate", singleClaim{rate: 1, held: 5, active: now, served: true}, true},
		{"unserved, high rate", singleClaim{rate: 15, held: 40, active: now}, false},
		{"idle, served, high rate", singleClaim{rate: 40, held: 40, active: now.Add(-2 * time.Second), served: true}, true},
	} {
		tc.claim.parts = parts
		got := victimFor([]singleClaim{tc.claim}, 30, idleBy, nil)
		require.Equal(t, tc.victim, got != nil, tc.name)
	}
}

// TestCandidatesAboveHeightFirst asserts that a drained peer above the entry's height is
// asked before a faster one at it, which may still be fetching the entry itself.
func TestCandidatesAboveHeightFirst(t *testing.T) {
	for range 20 { // candidates are shuffled
		f := newClaimFixture(t, 2, 16)
		f.commit() // heights rank peers only once a commit verified the entry
		setRetryClaimants(t, 1)
		same, above := f.ps(0), f.ps(1)
		same.SetConsensusPeerState(&MockPeerStateEditor{height: f.height})
		setHeldRate(same, 40, 1500*time.Millisecond)
		setHeldRate(above, 10, 1500*time.Millisecond)
		f.r.retryWants()
		require.Empty(t, f.asked(0, f.height), "the peer at the entry's height")
		require.Len(t, f.asked(1, f.height), 16)
	}
}

// TestUnverifiedBehindTipDoesNotPreferPeersAbove asserts that at a behind tip no commit
// verified, peers reporting a higher height are not ordered first, as those heights made it
// behind: a peer at the tip with a held rate comes before them, until a commit verifies it.
func TestUnverifiedBehindTipDoesNotPreferPeersAbove(t *testing.T) {
	for _, committed := range []bool{false, true} {
		for range 10 { // candidates are shuffled
			r, peers, cb, _ := newTipFixture(t, 3)
			h, round := cb.Proposal.Height, cb.Proposal.Round
			for _, rp := range peers[:2] {
				r.getPeer(rp.ID()).SetConsensusPeerState(&MockPeerStateEditor{height: h + 2})
			}
			honest := r.getPeer(peers[2].ID())
			honest.SetConsensusPeerState(&MockPeerStateEditor{height: h})
			setHeldRate(honest, 40, 1500*time.Millisecond)
			r.catchUpBehindTip(r.sortedUnfinished(), r.getPeers())
			if committed {
				commit(r, h, round)
			}
			entry := tipEntry(r, h, round)
			r.claimMtx.Lock()
			cands := r.loadClaims(entry, r.getPeers()).candidates(r.getPeers())
			r.claimMtx.Unlock()
			require.Len(t, cands, 3)
			require.Equal(t, !committed, cands[0] == honest, "committed %v", committed)
		}
	}
}

// candidates returns the candidates of the fixture's entry, in claim order.
// commit marks the fixture's entry committed, as the commit path does.
func (f *claimFixture) commit() {
	psh := f.parts.Header()
	f.r.MarkCommitted(f.height, 0, &psh)
}

func (f *claimFixture) candidates() []*PeerState {
	f.r.claimMtx.Lock()
	defer f.r.claimMtx.Unlock()
	peers := f.r.getPeers()
	return f.r.loadClaims(f.entry, peers).candidates(peers)
}

// expireUnserved expires the peer's claim at the fixture's entry as unserved, if it holds one.
func (f *claimFixture) expireUnserved(t *testing.T, ps *PeerState) {
	if c := ps.Claim(f.height, 0); c.outstanding() > 0 {
		require.NotNil(t, ps.ExpireClaim(f.height, 0, c.clock, true, false, true))
	}
}

// TestCandidatesUnservedPeerLast asserts that a peer whose catch-up claim expired unserved
// comes after a peer at the entry's height, however high its own reported height, until it
// is credited a part again.
func TestCandidatesUnservedPeerLast(t *testing.T) {
	for range 10 { // candidates are shuffled
		f := newClaimFixture(t, 2, 16)
		f.commit() // heights rank peers only once a commit verified the entry
		same, above := f.ps(0), f.ps(1)
		same.SetConsensusPeerState(&MockPeerStateEditor{height: f.height})
		total := 2 * int(f.parts.Total())
		require.Equal(t, above, f.candidates()[0], "a peer above the height first")
		above.AddRequests(f.height, 0, createBitArray(total, []int{0, 1}))
		f.expireUnserved(t, above)
		require.Equal(t, same, f.candidates()[0], "a peer that left a claim unserved goes after one at the height")
		above.AddRequests(f.height, 0, createBitArray(total, []int{2}))
		f.deliver(1, 2)
		require.Equal(t, above, f.candidates()[0], "a credit lifts it")
	}
}

// TestSilentPeersAboveCannotStarveSameHeightPeer asserts that silent peers reporting a height
// above a catch-up entry, more than the claimant slots, cannot keep a peer at the entry's
// height from being asked: each loses its rank once its claim expires unserved.
func TestSilentPeersAboveCannotStarveSameHeightPeer(t *testing.T) {
	f := newClaimFixture(t, 16, 16)
	setRetryClaimants(t, 8)
	honest := f.addPeer(t, f.height)
	silent := f.r.getPeers()
	asked := func() bool { return honest.Claim(f.height, 0).outstanding() > 0 }
	for round := 0; round < 3 && !asked(); round++ {
		f.r.retryWants()
		for _, ps := range silent {
			if ps != honest {
				f.expireUnserved(t, ps)
			}
		}
	}
	require.True(t, asked(), "the peer at the entry's height is asked once every silent peer left a claim unserved")
}

// TestStalledClaimTakenOverAtAnyRate asserts that a claim with no part for the catch-up
// timeout is taken over whatever the rates: the victim sends fast at round 0, which keeps
// its untouched round 1 claim from expiring. The thief is not asked parts expired at it.
func TestStalledClaimTakenOverAtAnyRate(t *testing.T) {
	f := newClaimFixture(t, 2, 16)
	for i := 0; i < int(f.parts.Total()); i++ {
		_, err := f.entry.block.AddOriginalPart(f.parts.GetPart(i))
		require.NoError(t, err)
	}
	round1 := addCatchupEntry(f.r, f.height, 1, f.parts.Header())
	for i := 8; i < int(f.parts.Total()); i++ {
		_, err := round1.block.AddOriginalPart(f.parts.GetPart(i))
		require.NoError(t, err)
	}
	victim, thief := f.ps(0), f.ps(1)
	total := 2 * int(f.parts.Total())
	victim.AddRequests(f.height, 1, createBitArray(total, []int{0, 1, 2, 3, 4, 5, 6, 7}))
	ageRequests(victim, f.height, 1, catchupTimeout())
	victim.AddRequests(f.height, 0, createBitArray(total, []int{0, 1, 2, 3}))
	for i := range 4 {
		victim.ReceivedPart(f.height, 0, uint32(i), time.Time{}, false, true)
	}
	setRate(victim, 40)
	setHeldRate(thief, 10, time.Second)
	thief.AddRequests(f.height, 1, createBitArray(total, []int{6, 7}))
	require.NotNil(t, thief.ExpireClaim(f.height, 1, thief.Claim(f.height, 1).clock, true, false, true))

	f.r.scan()
	reqs, _ := victim.GetRequests(f.height, 1)
	require.Len(t, reqs.GetTrueIndices(), 8, "the victim's claim is fresh")
	reqs, _ = thief.GetRequests(f.height, 1)
	require.Equal(t, []int{0, 1, 2, 3, 4, 5}, reqs.GetTrueIndices())
}

// deliverTip hands the reactor part i of cb's entry from rp.
func deliverTip(r *Reactor, rp *recordingPeer, cb *proptypes.CompactBlock, parts *types.PartSet, i int) {
	part := parts.GetPart(i)
	r.handleRecoveryPart(rp.ID(), &proptypes.RecoveryPart{Height: cb.Proposal.Height, Round: cb.Proposal.Round,
		Index: part.Index, Data: part.Bytes, Proof: &part.Proof})
}

// handedOff reports whether cb's entry was handed to the claim pass.
func handedOff(r *Reactor, cb *proptypes.CompactBlock) bool {
	r.pmtx.Lock()
	defer r.pmtx.Unlock()
	return r.proposals[cb.Proposal.Height][cb.Proposal.Round].handedOff
}

// soleAnnouncer is a tip of a 4 MB block sent by peers[0], asked of it for every part.
func soleAnnouncer(t *testing.T, peers int) (*Reactor, []*recordingPeer, *proptypes.CompactBlock, *types.PartSet) {
	r, rps, cb, parts := newTipFixtureSized(t, peers, 2000000)
	r.processValidatedCompactBlock(cb, rps[0].ID(), true)
	total := parts.Total()
	r.getPeer(rps[0].ID()).AddRequests(cb.Proposal.Height, cb.Proposal.Round, createBitArray(2*int(total), allOriginal(total)))
	return r, rps, cb, parts
}

// TestSoleAnnouncerHandedOff asserts that a tip whose sole announcer trickles a part every
// 500 ms, or sends none, is handed to the claim pass within two request timeouts, though
// the announcer holds requests.
func TestSoleAnnouncerHandedOff(t *testing.T) {
	for _, trickle := range []bool{true, false} {
		r, peers, cb, parts := soleAnnouncer(t, 2)
		start, sent := time.Now(), 0
		for !handedOff(r, cb) {
			elapsed := time.Since(start)
			require.Less(t, elapsed, 2*r.requestTimeout, "trickle %v", trickle)
			for trickle && sent <= int(elapsed/(500*time.Millisecond)) {
				deliverTip(r, peers[0], cb, parts, sent)
				sent++
			}
			r.scan()
			time.Sleep(RetryScanInterval)
		}
	}
}

// TestHonestTipNotHandedOff asserts that a tip gaining RetryBacklogMin parts a second or more
// stays a tip.
func TestHonestTipNotHandedOff(t *testing.T) {
	r, peers, cb, parts := soleAnnouncer(t, 2)
	require.Greater(t, int(parts.Total()), 25)
	start, sent := time.Now(), 0
	for time.Since(start) < 3*r.requestTimeout {
		for sent <= int(time.Since(start)/(150*time.Millisecond)) {
			deliverTip(r, peers[0], cb, parts, sent)
			sent++
		}
		r.scan()
		require.False(t, handedOff(r, cb), "after %d parts", sent)
		time.Sleep(50 * time.Millisecond)
	}
}

// TestProgressFloor asserts that a window must gain a sixteenth of the parts still needed,
// from RetryBacklogMin to twice that, and RetryBacklogMin in the first window.
func TestProgressFloor(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		needed, missing, gained int
		first, slow             bool
	}{
		{name: "8 parts/s, 1024-part block", needed: 1024, missing: 1024, gained: 8},
		{name: "2 parts/s, 256-part block", needed: 256, missing: 256, gained: 2, slow: true},
		{name: "5 parts/s, 1024-part block", needed: 1024, missing: 1024, gained: 5, slow: true},
		{name: "5 parts/s, 1024-part block, first window", needed: 1024, missing: 1024, gained: 5, first: true},
		{name: "4 parts/s, 32-part block", needed: 32, missing: 32, gained: 4},
		{name: "last 2 parts", needed: 2, missing: 2, gained: 2},
	} {
		require.Equal(t, tc.slow, tc.gained < min(progressFloor(tc.needed, tc.first), tc.missing), tc.name)
	}
}

// TestTipWindowStartsAtFirstWant asserts that a tip's first window starts at its first
// want, or at its creation if none was sent, so a withheld block hands off after about
// the request timeout.
func TestTipWindowStartsAtFirstWant(t *testing.T) {
	t.Run("no want sent", func(t *testing.T) {
		r, _, cb, _ := newTipFixture(t, 3)
		h, round := cb.Proposal.Height, cb.Proposal.Round
		setTipProgress(r, h, round, r.requestTimeout/2)
		r.scan()
		require.False(t, handedOff(r, cb), "within the first window")
		setTipProgress(r, h, round, r.requestTimeout)
		r.scan()
		require.True(t, handedOff(r, cb))
	})
	t.Run("want sent late", func(t *testing.T) {
		r, peers, cb, total := newTipFixture(t, 3)
		h, round := cb.Proposal.Height, cb.Proposal.Round
		setTipProgress(r, h, round, time.Hour)
		entry := tipEntry(r, h, round)
		for i, rp := range peers[:2] {
			r.sendWant(r.getPeer(rp.ID()), &proptypes.WantParts{Height: h, Round: round, Parts: createBitArray(total, []int{i})})
		}
		first := entry.firstWant.Load()
		require.NotZero(t, first)
		r.scan()
		require.False(t, handedOff(r, cb), "the first window starts at the first want")
		require.Equal(t, first, entry.firstWant.Load(), "the first want is kept")
		entry.firstWant.Store(time.Now().Add(-r.requestTimeout).UnixNano())
		r.scan()
		require.True(t, handedOff(r, cb))
	})
}

// TestHandOffWidensWithoutProgress asserts that a handed-off tip its sender and the fastest
// peer both trickle is asked of a third peer within a window, which completes it.
func TestHandOffWidensWithoutProgress(t *testing.T) {
	r, peers, cb, all, parts := handOffFixture(t, true)
	r.scan()
	require.Equal(t, all, askedIndices(peers[0]))
	require.Equal(t, all, askedIndices(peers[1]))
	require.Empty(t, askedIndices(peers[2]))

	start, sent := time.Now(), 0
	for len(askedIndices(peers[2])) == 0 {
		elapsed := time.Since(start)
		require.Less(t, elapsed, r.requestTimeout+4*RetryScanInterval, "a third peer within a window")
		// each sends a part a second, half a second in: together under RetryBacklogMin.
		for sent <= int((elapsed-500*time.Millisecond)/time.Second) && elapsed >= 500*time.Millisecond {
			deliverTip(r, peers[0], cb, parts, all[sent])
			deliverTip(r, peers[1], cb, parts, all[len(all)-1-sent])
			sent++
		}
		time.Sleep(RetryScanInterval)
		r.scan()
	}
	entry := tipEntry(r, cb.Proposal.Height, cb.Proposal.Round)
	require.Eventually(t, func() bool {
		for _, i := range askedIndices(peers[2]) {
			deliverTip(r, peers[2], cb, parts, i)
		}
		r.scan()
		return entry.block.IsComplete()
	}, 5*time.Second, 50*time.Millisecond)
}

// TestHandOffSenderRequestsNotCounted asserts that the sender's tip requests from before the
// hand-off take no fan-out slot: the two fastest other peers are still asked.
func TestHandOffSenderRequestsNotCounted(t *testing.T) {
	r, peers, cb, parts := newTipFixtureParts(t, 4)
	setRetryWindow(t, 32, 32) // above the missing parts
	for i, rate := range []int{20, 20, 40, 30} {
		setHeldRate(r.getPeer(peers[i].ID()), rate, time.Second)
	}
	r.processValidatedCompactBlock(cb, peers[0].ID(), true)
	all := allOriginal(parts.Total())
	r.getPeer(peers[0].ID()).AddRequests(cb.Proposal.Height, cb.Proposal.Round, createBitArray(2*len(all), all))
	setTipProgress(r, cb.Proposal.Height, cb.Proposal.Round, r.requestTimeout)
	r.scan()
	require.True(t, handedOff(r, cb))
	require.Len(t, askedIndices(peers[2]), len(all))
	require.Len(t, askedIndices(peers[3]), len(all))
	require.Empty(t, askedIndices(peers[1]))
	r.scan()
	require.Empty(t, askedIndices(peers[1]), "two others fill the fan-out")
}

// TestHandOffWidenBoundedByClaimants asserts that windows without progress widen a fan-out
// to at most the claimant bound.
func TestHandOffWidenBoundedByClaimants(t *testing.T) {
	r, peers, cb, _, _ := handOffFixture(t, true)
	setRetryClaimants(t, 3)
	for range 5 {
		setTipProgress(r, cb.Proposal.Height, cb.Proposal.Round, r.requestTimeout)
		r.scan()
	}
	entry := tipEntry(r, cb.Proposal.Height, cb.Proposal.Round)
	r.pmtx.Lock()
	widen := entry.widen
	r.pmtx.Unlock()
	require.Equal(t, retryClaimants()-RetryHandOffPeers, widen)
	for _, rp := range peers {
		require.NotEmpty(t, askedIndices(rp))
	}
}

// TestFanOutIgnoresUnverifiedHeights asserts that a handed-off tip no commit verified does
// not prefer a peer reporting a higher height over a faster one: too few to make the tip
// behind, that height is unverified. Once the tip is committed, it is preferred again.
func TestFanOutIgnoresUnverifiedHeights(t *testing.T) {
	for _, committed := range []bool{false, true} {
		t.Run(fmt.Sprintf("committed=%v", committed), func(t *testing.T) {
			r, peers, cb, all, parts := handOffFixture(t, true)
			h, round := cb.Proposal.Height, cb.Proposal.Round
			ahead := r.getPeer(peers[2].ID())
			ahead.SetConsensusPeerState(&MockPeerStateEditor{height: h + 1})
			setHeldRate(ahead, 0, time.Second)
			if committed {
				psh := parts.Header()
				r.MarkCommitted(h, round, &psh)
			}
			r.scan()
			require.True(t, handedOff(r, cb))
			require.Equal(t, all, askedIndices(peers[0]), "the sender")
			if committed {
				// asked first, though its backlog without a held rate is the minimum.
				require.NotEmpty(t, askedIndices(peers[2]), "the peer above a committed tip")
				require.Empty(t, askedIndices(peers[1]))
				return
			}
			require.Equal(t, all, askedIndices(peers[1]), "the fastest other peer")
			require.Empty(t, askedIndices(peers[2]), "not the peer claiming a higher height")
		})
	}
}

// TestHandedOffTipFoundBehindStopsFanOut asserts that a handed-off tip the network moved
// past becomes a behind entry: it no longer fans out, and a slow window does not widen it.
func TestHandedOffTipFoundBehindStopsFanOut(t *testing.T) {
	r, peers, cb, _, _ := handOffFixture(t, true)
	h, round := cb.Proposal.Height, cb.Proposal.Round
	setRetryClaimants(t, 3)
	r.scan()
	require.True(t, handedOff(r, cb))
	setTipProgress(r, h, round, r.requestTimeout)
	r.scan()
	entry := tipEntry(r, h, round)
	r.pmtx.Lock()
	require.Equal(t, 1, entry.widen, "a slow window widens the hand-off")
	r.pmtx.Unlock()

	for _, rp := range peers[:2] { // two of three, see behind
		r.getPeer(rp.ID()).SetConsensusPeerState(&MockPeerStateEditor{height: h + 1})
	}
	setCreated(r, h, round, r.requestTimeout)
	r.scan()
	r.pmtx.Lock()
	require.True(t, entry.behind)
	require.False(t, entry.handedOff)
	require.Zero(t, entry.widen)
	r.pmtx.Unlock()
	r.claimMtx.Lock()
	ec := r.loadClaims(entry, r.getPeers())
	r.claimMtx.Unlock()
	require.NotNil(t, ec)
	require.False(t, ec.fanOut)

	setTipProgress(r, h, round, r.requestTimeout)
	r.scan()
	r.pmtx.Lock()
	require.Zero(t, entry.widen, "a behind entry does not widen")
	r.pmtx.Unlock()
}

// TestDroppedPushAsksSenderAndFastest asserts that a cached compact block of one part, whose
// sender's push was dropped, is asked of its sender, though slowest, and the fastest peer.
func TestDroppedPushAsksSenderAndFastest(t *testing.T) {
	r, peers, cb, parts := newTipFixtureSized(t, 10, 1000)
	require.EqualValues(t, 1, parts.Total())
	for i, rp := range peers {
		setHeldRate(r.getPeer(rp.ID()), 5+10*i, time.Second) // the sender, peers[0], slowest
	}
	require.True(t, r.handleCachedCompactBlock(cb, peers[0].ID()))
	require.Eventually(t, func() bool {
		return len(askedIndices(peers[0])) > 0 && len(askedIndices(peers[9])) > 0
	}, time.Second, 5*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	for _, rp := range peers[1:9] {
		require.Empty(t, askedIndices(rp))
	}
}

// TestFewMissingWithClaimantDoNotFanOut asserts that a 100-part entry at the current height
// missing 3 parts a peer holds requests for claims them once, while unclaimed it fans out.
func TestFewMissingWithClaimantDoNotFanOut(t *testing.T) {
	reactors, switches := testBlockPropReactors(1, defaultTestP2PConf())
	stopSwitchesOnCleanup(t, switches)
	r := reactors[0]
	r.ticker.Stop()
	cleanup, _, sm, pv := state.SetupTestCaseWithPrivVal(t)
	t.Cleanup(func() { cleanup(t) })
	prop, parts, _, _ := createTestProposal(t, sm, pv, 1, 0, 2, 3300000)
	require.GreaterOrEqual(t, int(parts.Total()), 100)
	entry := addCatchupEntry(r, prop.Height, 0, parts.Header())
	for i := 3; i < int(parts.Total()); i++ {
		_, err := entry.block.AddOriginalPart(parts.GetPart(i))
		require.NoError(t, err)
	}
	r.pmtx.Lock()
	r.height = prop.Height
	r.pmtx.Unlock()
	peers := make([]*PeerState, 0, 3)
	for range 3 {
		rp := addRecordingPeer(t, r, 0)
		ps := r.getPeer(rp.ID())
		ps.SetConsensusPeerState(&MockPeerStateEditor{height: prop.Height})
		setHeldRate(ps, 20, time.Second)
		peers = append(peers, ps)
	}
	r.claimMtx.Lock()
	require.True(t, r.loadClaims(entry, r.getPeers()).fanOut, "unclaimed")
	r.claimMtx.Unlock()

	peers[0].AddRequests(prop.Height, 0, createBitArray(2*int(parts.Total()), []int{0, 1, 2}))
	r.claimMtx.Lock()
	require.False(t, r.loadClaims(entry, r.getPeers()).fanOut, "a live claimant")
	r.claimMtx.Unlock()
	r.retryWants()
	for _, ps := range peers[1:] {
		require.False(t, ps.HasRequests(prop.Height, 0))
	}
}

// TestCopiesDoNotKeepClaimAlive asserts that a claimant sending copies of parts this node
// holds does not keep its claim on the missing parts from expiring.
func TestCopiesDoNotKeepClaimAlive(t *testing.T) {
	f := newClaimFixture(t, 2, 4, 0, 1, 2, 3)
	f.ps(0).AddRequests(f.height, 0, createBitArray(int(f.parts.Total())*2, []int{0, 1, 2, 3, 4, 5}))
	f.age(0, f.height, 3*CatchupRequestTimeout/2)
	// parts 4 and 5 are held: their copies are credited but refresh nothing.
	f.deliver(0, 4)
	f.deliver(0, 5)
	require.True(t, f.ps(0).state[f.height][0].credited.GetIndex(4), "a held copy is still credited")
	f.r.scan()
	requireDisjoint(t, f.asked(0, f.height), []int{0, 1, 2, 3})
	require.Subset(t, f.asked(1, f.height), []int{0, 1, 2, 3}, "the expired parts are asked of the other peer")
}

// TestClaimClockBorrowsOnlyFreshParts asserts that a part credited at a lower entry
// refreshes a later claim only if this node lacked it.
func TestClaimClockBorrowsOnlyFreshParts(t *testing.T) {
	ps := newTestPeerState()
	const h = int64(5)
	ps.AddRequests(h-1, 0, createBitArray(8, []int{0, 1}))
	ps.AddRequests(h, 0, createBitArray(8, []int{0}))
	ageRequests(ps, h-1, 0, time.Minute)
	ageRequests(ps, h, 0, time.Minute)
	before := ps.Claim(h, 0).clock

	ps.ReceivedPart(h-1, 0, 0, time.Time{}, false, false)
	require.Equal(t, before, ps.Claim(h, 0).clock, "a copy at a lower entry refreshes nothing")
	ps.ReceivedPart(h-1, 0, 1, time.Time{}, false, true)
	require.True(t, ps.Claim(h, 0).clock.After(before), "a part we lacked at a lower entry refreshes the claim")
}

// TestCopiesNeitherClearNorDodgeStrike asserts that a copy of a part this node holds
// neither keeps a silent claim from counting as unserved nor clears the strike.
func TestCopiesNeitherClearNorDodgeStrike(t *testing.T) {
	f := newClaimFixture(t, 1, 16, 0, 1, 2, 3, 4, 5, 6, 7)
	ps, total := f.ps(0), 2*int(f.parts.Total())
	setHeldRate(ps, 40, 10*time.Second)
	expire := func(held int) {
		ps.AddRequests(f.height, 0, createBitArray(total, []int{0, 1, held}))
		f.deliver(0, held) // held: a copy, credited but not fresh
		require.True(t, ps.state[f.height][0].credited.GetIndex(held))
		require.NotNil(t, ps.ExpireClaim(f.height, 0, ps.Claim(f.height, 0).clock, true, false, true))
	}
	expire(8)
	require.True(t, ps.Unserved(), "a copy since the ask leaves the claim unserved")
	require.NotZero(t, ps.HeldRate(), "one unserved expiry keeps the rate")
	expire(9)
	require.True(t, ps.Unserved(), "a copy does not clear the strike")
	require.Zero(t, ps.HeldRate(), "copies in between keep the strikes in a row")
	for i := 10; i < 14; i++ {
		ps.AddRequests(f.height, 0, createBitArray(total, []int{i}))
		f.deliver(0, i)
	}
	require.Zero(t, ps.HeldRate(), "copies do not rebuild a struck peer's rate")
}

// TestPartAtAbandonedRoundNotFresh asserts that a part we lacked at an entry the scan no
// longer fetches, a round other than the committed one, is credited but refreshes no claim.
func TestPartAtAbandonedRoundNotFresh(t *testing.T) {
	for _, committedElsewhere := range []bool{false, true} {
		f := newClaimFixture(t, 1, 4, 0, 1)
		if committedElsewhere {
			psh := f.parts.Header()
			addCatchupEntry(f.r, f.height, 1, psh)
			f.r.MarkCommitted(f.height, 1, &psh)
		}
		ps := f.ps(0)
		ps.AddRequests(f.height, 0, createBitArray(int(f.parts.Total())*2, []int{0, 1}))
		ageRequests(ps, f.height, 0, time.Minute)
		f.deliver(0, 0)
		rdata := ps.state[f.height][0]
		require.True(t, rdata.credited.GetIndex(0))
		require.Equal(t, !committedElsewhere, time.Since(rdata.lastPartAt) < time.Minute,
			"fresh only while the scan fetches the entry (committed elsewhere: %v)", committedElsewhere)
	}
}

// TestAskingSilentPeerDoesNotExtendClaim asserts that new requests extend a peer's older
// requests at an entry only if it sent a part we needed since they were asked.
func TestAskingSilentPeerDoesNotExtendClaim(t *testing.T) {
	ps := newTestPeerState()
	const h = int64(5)
	ps.AddRequests(h, 0, createBitArray(8, []int{0, 1}))
	ageRequests(ps, h, 0, time.Minute)
	ps.mtx.Lock()
	ps.state[h][0].lastPartAt = time.Time{} // silent since the ask
	ps.mtx.Unlock()
	before := ps.Claim(h, 0).clock

	ps.AddRequests(h, 0, createBitArray(8, []int{2}))
	require.Equal(t, before, ps.Claim(h, 0).clock, "asking a silent peer for more extends nothing")
	ps.ReceivedPart(h, 0, 0, time.Time{}, false, true)
	ps.AddRequests(h, 0, createBitArray(8, []int{3}))
	require.True(t, ps.Claim(h, 0).clock.After(before))
	require.Equal(t, []int{1, 2, 3}, ps.Claim(h, 0).requests.GetTrueIndices())
}

// TestHandedOffTipExpiryReleasesConcurrentReqs asserts that expiring a handed-off tip's
// have-path requests releases the concurrent request count they took.
func TestHandedOffTipExpiryReleasesConcurrentReqs(t *testing.T) {
	r, peers, cb, parts := newTipFixtureParts(t, 3) // a hand-off asks at most two claimants
	h, round := cb.Proposal.Height, cb.Proposal.Round
	setTipProgress(r, h, round, r.requestTimeout)
	r.scan()
	_, catchup, handedOff := r.entryAt(h, round)
	require.True(t, catchup && handedOff, "the idle tip is handed off")

	var announcer *PeerState
	for _, p := range peers {
		if ps := r.getPeer(p.ID()); !ps.HasRequests(h, round) {
			announcer = ps
		}
	}
	require.NotNil(t, announcer, "a peer without the hand-off claim")
	last := int(parts.Total()) - 1
	r.sendWant(announcer, &proptypes.WantParts{Height: h, Round: round, Parts: createBitArray(2*int(parts.Total()), []int{last}), MissingPartsCount: 1})
	require.EqualValues(t, 1, announcer.concurrentReqs.Load())
	ageRequests(announcer, h, round, 2*r.requestTimeout)
	r.expireRequests(announcer, h, round, nil)
	require.False(t, announcer.HasRequests(h, round))
	require.Zero(t, announcer.concurrentReqs.Load())
}
