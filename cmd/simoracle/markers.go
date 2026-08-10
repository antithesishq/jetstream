package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/antithesishq/antithesis-sdk-go/assert"
	"github.com/antithesishq/antithesis-sdk-go/random"

	"github.com/bluesky-social/jetstream/internal/oracle"
	"github.com/bluesky-social/jetstream/internal/simulator/world"
)

// randUint draws one raw uint64 from the Antithesis platform (index
// draws that RandomChoice's slice API fits poorly). random.Source's
// rand.Rand wrapper is not goroutine-safe and this is called from
// several loops, so use the goroutine-safe primitive directly.
func randUint() uint64 {
	return random.GetRandom() //nolint:staticcheck // SA1019: the raw draw is goroutine-safe; Source() is not
}

// markerCorpus owns the two marker surfaces of the merged workload:
//
//   - seedCorpus: the one-shot live adversarial corpus behind the
//     /seed-markers control endpoint (first_seed_markers). Backfill-path
//     lies are NOT here — they must land before jetstream's bootstrap
//     can fetch a repo, so serve mode injects them pre-listener
//     (seedBackfillLies).
//   - runPump: a steady-state marker pump that keeps account-delete and
//     #sync rows flowing ABOVE the coverage window's lower bound C0.
//     Without it the mandatory anti-vacuity Sometimes ("window contained
//     an account-delete row / a sync row") could never fire: the traffic
//     mix emits neither kind, and one-shot first_ markers land during
//     bootstrap, at or below C0.
//
// COVERAGE-FP AUDIT (which generator events transit the firehose ring
// with retained kinds, and why each is safe for the expected side):
//
//   - #sync markers ride DEDICATED HIDDEN accounts (never in listRepos,
//     never drawn by traffic, only ever authored by this pump) via
//     GenerateSilentMutationThenSyncForTest. The silent mutation puts
//     the sync's rev above jetstream's chain state, so the verifier
//     resyncs INLINE on the fault-free path (atmos ResyncSyncEvent —
//     processed in ordered position with the frame preserved). Two
//     races are closed by construction:
//     (1) traffic-account suppression — a resync repairs chain state to
//     the FETCHED head, so any commit landing on the same account
//     between emission and fetch gets rev-replay-dropped later, losing
//     its delete rows: impossible on a hidden account nothing else
//     authors; (2) consecutive-marker suppression — a second sync
//     emitted before jetstream processed the first would carry a rev at
//     or below the repaired chain rev and be replay-dropped: the pump
//     gates each marker on jetstream's durable cursor having passed the
//     previous marker's seq.
//     One path stays legitimately lossy and is handled on the CHECK
//     side instead (coverSyncRows): when the inline resync's getRepo
//     FAILS (an armed fault below, or any platform fault), atmos
//     reconnects and defers the repair to its background worker; the
//     ordered stream advances past the sync's seq, and the repair
//     either lands late or is stale-dropped once a newer marker's
//     resync advances the chain. Sync rows therefore get absorption
//     semantics in the coverage check rather than strict presence —
//     which is also why arming getRepo faults on the marker DIDs below
//     is safe AND desirable: it is the only steady-state trigger for
//     jetstream's resync-failure/repair machinery (observed locally:
//     "sync: resync failed" reconnects, LiveAsyncResyncObserved, and
//     StaleAsyncResyncDropped all fired).
//   - GenerateSyncForTest (honest no-op sync) is deliberately NOT used
//     anywhere: its rev equals jetstream's chain rev, so the verifier's
//     rev-replay check silently drops the frame while the cursor
//     advances — a guaranteed expected-side false positive.
//   - GenerateAccountDeleteForTest → #account frames (retained kind
//     "account"). convertAccount archives every #account frame; the
//     only drop guard is the replay seq-ratchet, which cannot trigger
//     on a fresh seq. Deleted accounts stop authoring, so the pump caps
//     total deletions. There is deliberately NO reactivate marker: the
//     first post-reactivation commit has no PrevData, which chain-breaks
//     the verifier into a ResyncAsync repair whose chain-repair can
//     suppress concurrent traffic commits on that account — the same FP
//     class as (1) above.
//   - GenerateAccountStatusForTest → #account frames; atmos's verify
//     worker feeds them into HostingState and "doesn't suppress
//     delivery" (verify_worker.go:72), so later commits still archive.
//     SAFE.
//   - GenerateIdentityForTest / GenerateMalformedIdentityForTest →
//     #identity frames (retained kind "identity"). Archived
//     byte-faithfully (#202); the identity ratchet only drops replays.
//     SAFE.
//   - GenerateAdversarialOpForTest → #commit frames processed strictly
//     in order (no resync), create rows only (not retained kinds), and
//     the lie is ledgered; both expected-side filters exclude it. SAFE.
//   - GenerateAdversarialSyncForTest rides its own hidden account too:
//     the frame is whole-event dropped at jetstream's gate
//     ({live, invalid_rev}) and ledger-excluded, but the verifier's
//     resync still repairs chain state to the fetched head — on a
//     traffic account that would open race (1); on a hidden account it
//     cannot.
//   - GenerateVerifierRejectedCommitForTest is NOT used this stage: its
//     repair contract needs a paired honest follow-up commit and its
//     ResyncAsync repair path is exactly the drop-prone regime this
//     audit avoids.
type markerCorpus struct {
	w     *world.World
	cfg   world.Config
	arm   *armory
	eng   *coverageEngine
	trace *oracle.Trace

	mu            sync.Mutex
	corpusSeeded  bool
	corpusSummary map[string]any
	deletions     int
	pumpSyncs     int
	syncAccounts  []syncMarkerAccount
	nextSync      int
}

// syncMarkerAccount is one dedicated hidden #sync-marker account plus
// the ordering gate for its next marker.
type syncMarkerAccount struct {
	idx int
	did string
	// lastSeq is an upper bound on the account's last emitted sync seq
	// (w.CurrentSeq() right after emission); the next marker waits until
	// jetstream's durable cursor passes it.
	lastSeq int64
}

func newMarkerCorpus(w *world.World, cfg world.Config, arm *armory, eng *coverageEngine, trace *oracle.Trace) *markerCorpus {
	return &markerCorpus{w: w, cfg: cfg, arm: arm, eng: eng, trace: trace}
}

// liveOpLies is the live per-op lie menu, covering the drop reasons the
// live op gate owns (mirrors the oracle harness's adversarial menu; the
// invalid-UTF-8 class is backfill-only and lives in backfillLies).
var liveOpLies = []struct {
	name   string
	badKey string
	reason string
}{
	{"null_byte_rkey", "app.bsky.feed.post/bad\x00key", "invalid_rkey"},
	{"dollar_collection", "$account/3lzzzzzzzzz2a", "invalid_collection"},
	{"unrepresentable_rkey_300", "app.bsky.feed.post/" + strings.Repeat("x", 300), "field_too_long"},
}

// backfillLies ride account MSTs into getRepo downloads; injected
// pre-listener so every jetstream bootstrap walk hits them.
var backfillLies = []struct {
	name   string
	badKey string
	reason string
}{
	{"invalid_utf8_rkey", "app.bsky.feed.post/bad\xff\xfekey", "invalid_rkey"},
	{"no_slash_path", "nosslashbackfill", "invalid_collection"},
	{"unrepresentable_rkey_300", "app.bsky.feed.post/" + strings.Repeat("y", 300), "field_too_long"},
}

// seedBackfillLies commits the backfill lie set into a randomly drawn
// account before the public listener binds (the generator's own
// pre-bootstrap requirement). Runs in serve mode, not in the
// first_seed_markers command, precisely because the command can only
// run after jetstream is already fetching repos.
func seedBackfillLies(ctx context.Context, w *world.World, trace *oracle.Trace) {
	idx := int(randUint() % uint64(w.AccountCount()))
	for _, lie := range backfillLies {
		if err := w.InjectAdversarialRecordForBackfill(ctx, idx, lie.badKey, lie.reason); err != nil {
			logf("backfill lie %s failed: %v", lie.name, err)
			continue
		}
		mustTrace(trace, "adversarial_seeded", map[string]any{
			"source": "backfill", "lie": lie.name, "reason": lie.reason, "account": idx,
		})
	}
	logf("backfill adversarial lies committed on account %d", idx)
}

// seedCorpus generates the live adversarial + DID-marker corpus. It is
// one-shot per process: first_ commands run once per timeline, but the
// client retries on transport errors, so the second attempt must not
// double the corpus.
func (m *markerCorpus) seedCorpus(ctx context.Context) map[string]any {
	m.mu.Lock()
	if m.corpusSeeded {
		summary := m.corpusSummary
		m.mu.Unlock()
		return map[string]any{"outcome": "already-seeded", "summary": summary}
	}
	m.corpusSeeded = true
	m.mu.Unlock()

	seeded := map[string]any{}
	fail := func(step string, err error) {
		logf("seed corpus %s failed (transient world state; corpus stays partial): %v", step, err)
		seeded[step] = "error: " + err.Error()
	}

	// Live op lies, each carrying a benign sibling (the survivors
	// probe). One randomly drawn active account per lie; these commits
	// are processed strictly in order, so traffic accounts are safe.
	for _, lie := range liveOpLies {
		idx, ok := m.pickActiveBase()
		if !ok {
			fail("op_lie_"+lie.name, errors.New("no active base account found"))
			continue
		}
		sibling, err := m.w.GenerateAdversarialOpForTest(ctx, idx, lie.badKey, lie.reason)
		if err != nil {
			fail("op_lie_"+lie.name, err)
			continue
		}
		seeded["op_lie_"+lie.name] = map[string]any{"account": idx, "sibling": sibling.Collection + "/" + sibling.Rkey}
	}

	// One whole-event sync lie ({live, invalid_rev}) on a dedicated
	// hidden account (see the audit: the lie's resync repairs chain
	// state to the fetched head, which must not race traffic commits).
	// The fresh DID is also a first-resolution PLC-fault window (the
	// persistent identity cache has never seen it), so sometimes arm one.
	if idx, acct, err := m.w.AddHiddenAccountForTest(ctx, 2); err != nil {
		fail("sync_lie_account", err)
	} else {
		if pick([]int{0, 1}) == 0 {
			m.arm.armPLCFaultOn(string(acct.DID))
		}
		if _, err := m.w.GenerateAdversarialSyncForTest(ctx, idx, "not-a-tid"); err != nil {
			fail("sync_lie", err)
		} else {
			seeded["sync_lie"] = map[string]any{"hidden_account": idx}
		}
	}

	// DID markers: a handle-change identity, a malformed-DID identity,
	// and a non-deleted hosting status — all archived byte-faithfully.
	if idx, ok := m.pickActiveBase(); ok {
		if _, err := m.w.GenerateIdentityForTest(ctx, idx, true); err != nil {
			fail("identity_handle_change", err)
		} else {
			seeded["identity_handle_change"] = map[string]any{"account": idx}
		}
	}
	if _, err := m.w.GenerateMalformedIdentityForTest(ctx); err != nil {
		fail("identity_malformed", err)
	} else {
		seeded["identity_malformed"] = true
	}
	if idx, ok := m.pickActiveBase(); ok {
		status := pick([]string{"suspended", "takendown"})
		if _, err := m.w.GenerateAccountStatusForTest(ctx, idx, false, status); err != nil {
			fail("account_status", err)
		} else {
			seeded["account_status"] = map[string]any{"account": idx, "status": status}
		}
	}

	ledger := m.w.AdversarialLedger().Entries()
	mustTrace(m.trace, "adversarial_corpus_seeded", map[string]any{
		"seeded": seeded, "ledger_entries": len(ledger),
	})
	assert.Reachable("the adversarial corpus was seeded at timeline start",
		map[string]any{"ledger_entries": len(ledger)})

	m.mu.Lock()
	m.corpusSummary = seeded
	m.mu.Unlock()
	return map[string]any{"outcome": "seeded", "summary": seeded, "ledger_entries": len(ledger)}
}

// pickActiveBase draws a random active, available base account index.
func (m *markerCorpus) pickActiveBase() (int, bool) {
	for range 16 {
		idx := int(randUint() % uint64(m.cfg.Accounts))
		deleted, err := m.w.IsAccountDeleted(idx)
		if err != nil || deleted {
			continue
		}
		_, unavailable, err := m.w.RepoUnavailableStatus(idx)
		if err != nil || unavailable {
			continue
		}
		return idx, true
	}
	return 0, false
}

// ── steady-state marker pump ──────────────────────────────────────────

// maxPumpDeletions caps accounts the pump may delete over the run, so
// the author pool never starves the traffic generator. Deleted accounts
// stay deleted (no reactivate marker — see the audit).
const maxPumpDeletions = 12

// syncMarkerAccounts is how many dedicated hidden #sync accounts the
// pump rotates across; more than one keeps sync markers flowing while
// one account's previous marker is still in flight.
const syncMarkerAccounts = 2

func (m *markerCorpus) runPump(ctx context.Context) error {
	for {
		// Shape axis: the cadence itself is drawn per iteration so some
		// timelines pack markers densely and others sparsely.
		if !sleepCtx(ctx, time.Duration(pick([]int{10, 20, 40}))*time.Second) {
			return nil
		}
		// Markers only matter above C0; before steady state they would
		// land in the merge-filtered region the check never asserts.
		if !m.eng.steadyStateSeen() {
			continue
		}
		m.pumpOnce(ctx)
	}
}

func (m *markerCorpus) pumpOnce(ctx context.Context) {
	switch pick([]string{"sync", "sync", "sync", "account-delete", "account-status", "identity"}) {
	case "sync":
		m.pumpSync(ctx)

	case "account-delete":
		m.mu.Lock()
		room := m.deletions < maxPumpDeletions
		m.mu.Unlock()
		if !room {
			return
		}
		idx, ok := m.pickActiveBase()
		if !ok {
			return
		}
		if _, err := m.w.GenerateAccountDeleteForTest(ctx, idx); err != nil {
			logf("marker pump account-delete on %d failed (transient): %v", idx, err)
			return
		}
		m.mu.Lock()
		m.deletions++
		n := m.deletions
		m.mu.Unlock()
		mustTrace(m.trace, "marker_account_delete", map[string]any{"account": idx, "total": n})

	case "account-status":
		idx, ok := m.pickActiveBase()
		if !ok {
			return
		}
		// Menu: the non-tombstone hosting shapes (#203). Only
		// Active:false/status:"deleted" is a tombstone; these are not,
		// and atmos's verify worker does not suppress later commits for
		// inactive hosting.
		type statusShape struct {
			active bool
			status string
		}
		shape := pick([]statusShape{
			{false, "suspended"},
			{false, "takendown"},
			{true, ""},
		})
		if _, err := m.w.GenerateAccountStatusForTest(ctx, idx, shape.active, shape.status); err != nil {
			logf("marker pump account-status on %d failed (transient): %v", idx, err)
			return
		}
		mustTrace(m.trace, "marker_account_status", map[string]any{"account": idx, "active": shape.active, "status": shape.status})

	case "identity":
		if pick([]int{0, 1, 2, 3, 4, 5, 6, 7}) == 0 {
			if _, err := m.w.GenerateMalformedIdentityForTest(ctx); err != nil {
				logf("marker pump malformed identity failed (transient): %v", err)
			}
			return
		}
		idx, ok := m.pickActiveBase()
		if !ok {
			return
		}
		if _, err := m.w.GenerateIdentityForTest(ctx, idx, pick([]bool{true, false})); err != nil {
			logf("marker pump identity on %d failed (transient): %v", idx, err)
		}
	}
}

// pumpSync emits one #sync marker on the next dedicated hidden account
// whose previous marker jetstream has already processed (the durable
// cursor gate from the audit).
func (m *markerCorpus) pumpSync(ctx context.Context) {
	m.mu.Lock()
	if len(m.syncAccounts) < syncMarkerAccounts {
		m.mu.Unlock()
		idx, acct, err := m.w.AddHiddenAccountForTest(ctx, 2)
		if err != nil {
			logf("marker pump sync-account creation failed (transient): %v", err)
			return
		}
		// The one moment a PLC fault on this DID can fire: jetstream has
		// never resolved it, and the first resync's lookup misses the
		// 24h persistent identity cache (see armPLCFaultOn).
		if pick([]int{0, 1}) == 0 {
			m.arm.armPLCFaultOn(string(acct.DID))
		}
		m.mu.Lock()
		m.syncAccounts = append(m.syncAccounts, syncMarkerAccount{idx: idx, did: string(acct.DID)})
		m.mu.Unlock()
		mustTrace(m.trace, "marker_sync_account_created", map[string]any{"index": idx, "did": string(acct.DID)})
		return // emit on a later tick; creation this tick is enough work
	}
	durable := m.eng.durableCursor()
	slot := -1
	for i := range m.syncAccounts {
		j := (m.nextSync + i) % len(m.syncAccounts)
		if m.syncAccounts[j].lastSeq == 0 || durable > m.syncAccounts[j].lastSeq {
			slot = j
			break
		}
	}
	if slot < 0 {
		m.mu.Unlock()
		logf("marker pump sync skipped: previous markers not yet durable (cursor=%d)", durable)
		return
	}
	acct := m.syncAccounts[slot]
	m.nextSync = slot + 1
	m.mu.Unlock()

	// Sometimes fault the account's getRepo first: the sync's inline
	// resync is the only steady-state getRepo trigger this workload
	// controls, so this is what makes the getRepo fault families fire
	// outside bootstrap. Budget-capped inside the armory (pending-based,
	// so the resync always retains clean retries). The resync also
	// resolves the DID document, which makes marker DIDs the only
	// steady-state PLC traffic — arm a PLC fault here sometimes too.
	if pick([]int{0, 1}) == 0 {
		m.arm.armGetRepoFamilyOn(acct.did, pick([]string{"truncate", "http", "response"}), 1)
	}
	if pick([]int{0, 1, 2, 3}) == 0 {
		m.arm.armPLCFaultOn(acct.did)
	}
	if _, err := m.w.GenerateSilentMutationThenSyncForTest(ctx, acct.idx); err != nil {
		logf("marker pump sync on %d failed (transient): %v", acct.idx, err)
		return
	}
	seqUpper := m.w.CurrentSeq() // >= the sync's seq: a conservative durability gate
	m.mu.Lock()
	m.syncAccounts[slot].lastSeq = seqUpper
	m.pumpSyncs++
	n := m.pumpSyncs
	m.mu.Unlock()
	mustTrace(m.trace, "marker_sync", map[string]any{"account": acct.idx, "did": acct.did, "seq_upper": seqUpper, "total": n})
}
