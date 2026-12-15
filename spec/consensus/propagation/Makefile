# Model checking of the compact-block propagation <-> consensus hand-off.
# See README.md. Every target is non-interactive and exits non-zero on
# failure. Requires Linux x86-64 (the pinned evaluator binary), node/npm (for
# quint), java 21+, curl and sha256sum.

QUINT_VERSION      := 0.34.0
APALACHE_VERSION   := 0.62.4
EVALUATOR_VERSION  := v0.8.0
EVALUATOR_ASSET    := quint_evaluator-x86_64-unknown-linux-gnu.tar.gz
EVALUATOR_SHA256   := 774020b648a887f511d040fd564a8223c62a996b80f8dc50ea24d8630235be51
QUINT_HOME         ?= $(HOME)/.quint
EVALUATOR_DIR      := $(QUINT_HOME)/rust-evaluator-$(EVALUATOR_VERSION)

QUINT    ?= quint
MODEL    := propagation.qnt
INST     := instances.qnt
TESTS    := propagation_test.qnt
TLC_CFG  := tlc.json
TLC      := $(QUINT) verify $(INST) --backend tlc --tlc-config $(TLC_CFG) --apalache-version $(APALACHE_VERSION)
TRACES   := traces
SAMPLES  ?= 20000
STEPS    ?= 60

.PHONY: all deps typecheck test simulate verify verify-cap2 gate liveness liveness-full traces replay clean

all: typecheck test simulate verify gate liveness

# Checks the pinned quint and installs the pinned Rust evaluator that
# `quint run` / `quint test` use. quint fetches it through the GitHub API,
# which some CI networks refuse; this downloads the release asset directly
# and checks its hash. Apalache (whose jar also carries TLC) is downloaded by
# the first `quint verify`.
deps:
	@p="$$(uname -s)-$$(uname -m)"; if [ "$$p" != "Linux-x86_64" ]; then \
	  echo "these targets pin the Linux x86-64 quint evaluator; found $$p"; exit 1; fi
	@v=$$($(QUINT) --version); if [ "$$v" != "$(QUINT_VERSION)" ]; then \
	  echo "need quint $(QUINT_VERSION), found '$$v' (npm i -g @informalsystems/quint@$(QUINT_VERSION))"; exit 1; fi
	@if [ ! -x "$(EVALUATOR_DIR)/quint_evaluator" ]; then \
	  set -e; tmp=$$(mktemp -d); \
	  curl -fsSL -o "$$tmp/ev.tgz" "https://github.com/quint-co/quint/releases/download/evaluator%2F$(EVALUATOR_VERSION)/$(EVALUATOR_ASSET)"; \
	  echo "$(EVALUATOR_SHA256)  $$tmp/ev.tgz" | sha256sum -c -; \
	  mkdir -p "$(EVALUATOR_DIR)"; tar -xzf "$$tmp/ev.tgz" -C "$(EVALUATOR_DIR)"; chmod +x "$(EVALUATOR_DIR)/quint_evaluator"; \
	  rm -rf "$$tmp"; fi
	@java -version 2>&1 | head -1

typecheck: deps
	$(QUINT) typecheck $(MODEL)
	$(QUINT) typecheck $(INST)
	$(QUINT) typecheck $(TESTS)

test: deps
	$(QUINT) test --main prefixTest $(TESTS)
	$(QUINT) test --main forwardOnceOnlyTest $(TESTS)
	$(QUINT) test --main asyncOnlyTest $(TESTS)
	$(QUINT) test --main gossipUncheckedTest $(TESTS)
	$(QUINT) test --main gossipCheckedTest $(TESTS)
	$(QUINT) test --main fixedTest $(TESTS)

# random simulation of the fixed model (Rust evaluator); bounded, not a proof.
simulate: deps
	$(QUINT) run $(INST) --main fixedTraced --max-samples $(SAMPLES) --max-steps $(STEPS) \
	  --invariants $(SAFETY)

SAFETY := S1_noWaitCycle S1_noQueueCycle S2_forwardOnce S3_decision S3_gossip sanity

# S1, S2, S3 (forward decision and gossip) on the fixed model, exhaustive (TLC), on the
# two configurations the check is split into (README, "Reductions").
verify: deps
	$(TLC) --main fixedIdentity --invariants $(SAFETY)
	$(TLC) --main fixedParts --invariants $(SAFETY)

# the same with channel capacity 2 (slower; not part of `all`).
verify-cap2: deps
	$(TLC) --main fixedIdentityCap2 --invariants $(SAFETY)
	$(TLC) --main fixedPartsCap2 --invariants $(SAFETY)

# The gate: with ab6a3df reverted, TLC must find the wait-for cycle (S1) and
# a duplicate forward (S2); with 1011fdec8 reverted, a gossip of a compact
# block that conflicts with the stored entry (S3_gossip). Fails if any of
# these properties holds.
gate: deps
	@./expect_violation.sh S1_noWaitCycle $(TLC) --main prefix --invariants S1_noWaitCycle
	@./expect_violation.sh S1_noQueueCycle $(TLC) --main prefix --invariants S1_noQueueCycle
	@./expect_violation.sh S2_forwardOnce $(TLC) --main prefix --invariants S2_forwardOnce
	@./expect_violation.sh S1_noWaitCycle $(TLC) --main forwardOnceOnly --invariants S1_noWaitCycle
	@./expect_violation.sh S2_forwardOnce $(TLC) --main asyncOnly --invariants S2_forwardOnce
	@./expect_violation.sh S3_gossip $(TLC) --main gossipUnchecked --invariants S3_gossip

# L1 under the fairness assumptions in propagation.qnt (TLC, exhaustive), on
# one round; plus the vacuity check (without fairness L1 must fail).
liveness: deps
	$(TLC) --main liveOneRound --step liveStep --temporal L1_eventualCompletion
	@./expect_violation.sh L1_withoutFairness $(TLC) --main liveOneRound --step liveStep --temporal L1_withoutFairness

# L1 on rounds 0 and 1 (about 45 min on 4 cores; not part of `all`).
liveness-full: deps
	$(TLC) --main live --step liveStep --temporal L1_eventualCompletion

# rare scenarios the random runs do not reach: the shortest run quint finds
# that reaches a goal, written as a violation of the goal's negation. quint
# exits non-zero when it finds one, which is the expected outcome here.
WITNESS := ./expect_witness.sh $(QUINT) run $(INST) --main fixedTraced --max-samples 50000 --max-steps 40
REPLAY_TRACES ?= 200
REPLAY_STEPS  ?= 50
# a fresh seed per run, printed so that a failing run's traces can be
# generated again: make replay REPLAY_SEED=<seed>
ifndef REPLAY_SEED
REPLAY_SEED := 0x$(shell od -An -N6 -tx1 /dev/urandom | tr -d ' \n')
endif

# representative ITF traces: one per scenario test, plus random runs of the
# fixed model.
traces: deps
	rm -rf $(TRACES) && mkdir -p $(TRACES)
	$(QUINT) test --main prefixTest $(TESTS) --out-itf '$(TRACES)/prefix_{test}.itf.json'
	$(QUINT) test --main forwardOnceOnlyTest $(TESTS) --out-itf '$(TRACES)/forwardOnceOnly_{test}.itf.json'
	$(QUINT) test --main asyncOnlyTest $(TESTS) --out-itf '$(TRACES)/asyncOnly_{test}.itf.json'
	$(QUINT) test --main gossipUncheckedTest $(TESTS) --out-itf '$(TRACES)/gossipUnchecked_{test}.itf.json'
	$(QUINT) test --main gossipCheckedTest $(TESTS) --out-itf '$(TRACES)/gossipChecked_{test}.itf.json'
	$(QUINT) test --main fixedTest $(TESTS) --out-itf '$(TRACES)/fixed_{test}.itf.json'
	$(QUINT) run $(INST) --main fixedTraced --seed 0x1 --max-samples 3 --max-steps 40 --n-traces 3 \
	  --invariants $(SAFETY) --out-itf '$(TRACES)/fixed_random_{seq}.itf.json'
	$(WITNESS) --seed 0x7 --invariant 'not(lastAction.kind == "consApply" and not(lastAction.accepted))' \
	  --out-itf '$(TRACES)/fixed_witness_cachedConflict.itf.json'
	$(WITNESS) --seed 0x7 --invariant 'not(hist.fwd.filter(x => x._1 == 0).size() >= 2)' \
	  --out-itf '$(TRACES)/fixed_witness_secondForward.itf.json'
	$(WITNESS) --seed 0x7 --invariant 'not(lastAction.kind == "part" and lastAction.part == "parity" and lastAction.accepted and recv.pc == "sendParts")' \
	  --out-itf '$(TRACES)/fixed_witness_decodeByParity.itf.json'
	$(WITNESS) --seed 0x7 --invariant 'not(lastAction.kind == "part" and lastAction.corrupt and lastAction.proof and prop.entries.get(lastAction.round).kind == "stub")' \
	  --out-itf '$(TRACES)/fixed_witness_corruptOnStub.itf.json'
	$(WITNESS) --seed 0x3 --invariant 'not(lastAction.kind == "recvSendProp" and lastAction.block == "X")' \
	  --out-itf '$(TRACES)/fixed_witness_xViaStub.itf.json'
	@# a peer's cached compact block replaced between the pick and consApply;
	@# no invariant can target it, so take a known run of a fixed seed.
	rm -rf _witness && mkdir -p _witness
	$(QUINT) run $(INST) --main fixedTraced --seed 0x31 --max-samples 1000 --n-traces 1000 --max-steps 50 \
	  --out-itf '_witness/t_{seq}.itf.json'
	cp _witness/t_742.itf.json $(TRACES)/fixed_witness_cachedReplaced.itf.json
	rm -rf _witness

# Conformance: replay fresh random traces of the fixed model, and the
# committed traces, against the real reactor (consensus/propagation,
# TestMBT*).
replay: deps
	rm -rf _replay && mkdir -p _replay
	@echo "replay seed: $(REPLAY_SEED) (generate the same traces with: make replay REPLAY_SEED=$(REPLAY_SEED))"
	$(QUINT) run $(INST) --main fixedTraced --seed $(REPLAY_SEED) --max-samples $(REPLAY_TRACES) --n-traces $(REPLAY_TRACES) \
	  --max-steps $(REPLAY_STEPS) --out-itf '_replay/t_{seq}.itf.json'
	cd ../../.. && MBT_TRACE_DIR='$(CURDIR)/_replay' go test -count=1 -run 'TestMBT' ./consensus/propagation \
	  || { echo "replay failed with seed $(REPLAY_SEED): make replay REPLAY_SEED=$(REPLAY_SEED)"; exit 1; }

clean:
	rm -rf _apalache-out _replay
