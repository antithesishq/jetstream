package main

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/antithesishq/antithesis-sdk-go/assert"

	"github.com/bluesky-social/jetstream/internal/oracle"
	simhttp "github.com/bluesky-social/jetstream/internal/simulator/http"
	"github.com/bluesky-social/jetstream/internal/simulator/world"
)

// armory arms the simulator's application-protocol FaultPlan from a
// background loop and turns fired-counter deltas into Reachable probes.
// These faults are what packet-level platform faults can never
// synthesize: valid-but-wrong responses (truncated CARs, typed XRPC
// errors, pagination lies, DID-document lies) and wire-schedule faults
// on the live subscribeRepos connection (replay, crafted-frame inject,
// scheduled disconnect).
//
// HARD CONSTRAINT (coverage-property safety): no armed fault may cause
// silent durable loss the coverage check would blame on the SUT.
//
//   - getRepo-family faults stay within atmos's retry budget per DID
//     per arming (<= 2 retry-consuming faults; atmos allows
//     backfill.DefaultMaxRetries+1 = 4 attempts — the same margin
//     discipline as oracle.BuildSwarmFaultPlan, which arms 3). A repo
//     that still fails lands StatusFailed and is retried by the 45s
//     runner; its rows are create-kind, outside the coverage kinds.
//   - SwallowNext is NEVER armed: a swallowed firehose frame is
//     expected-side data jetstream never receives — a guaranteed
//     coverage false positive.
//   - Injected frames are never decodable as events and never carry a
//     seq: a decodable frame with a fabricated seq could advance
//     jetstream's cursor past ring frames it never received.
//   - Replay faults only re-send frames jetstream already processed;
//     the verifier's rev-replay check and the account/identity seq
//     ratchets drop them, and coverage is duplication-blind anyway.
//   - Disconnects only close the websocket; jetstream reconnects from
//     its durable cursor and the ring guard bounds replay distance.
type armory struct {
	w        *world.World
	plan     *simhttp.FaultPlan
	accounts int // base cfg.Accounts; the runtime roster account is deliberately exempt
	trace    *oracle.Trace

	mu sync.Mutex
	// Armed-target registries: fired counters are per-target and never
	// reset, so summing over these gives cumulative fired totals.
	getRepoDIDs      map[string]struct{}
	listReposCursors map[string]struct{}
	plcDIDs          map[string]struct{}
	// Retry-consuming faults ever armed per DID; the budget invariant is
	// on PENDING faults (armed minus fired), so a DID whose faults have
	// all fired can be armed again — see pendingRetryFaultsLocked.
	retryArmed map[string]int
	// Last-observed cumulative fired totals (delta detection).
	seenTrunc, seenHTTP, seenResp, seenList, seenPLC int
	// subscribeRepos schedules reset their fired counters on re-arm;
	// cum* accumulate across re-arms, seen* are the last observed values
	// since the current arming.
	cumReplay, cumInject, cumDisc    int
	seenReplay, seenInject, seenDisc int
	schedLen                         int
}

func newArmory(w *world.World, plan *simhttp.FaultPlan, cfg world.Config, trace *oracle.Trace) *armory {
	return &armory{
		w:                w,
		plan:             plan,
		accounts:         cfg.Accounts,
		trace:            trace,
		getRepoDIDs:      make(map[string]struct{}),
		listReposCursors: make(map[string]struct{}),
		plcDIDs:          make(map[string]struct{}),
		retryArmed:       make(map[string]int),
	}
}

// maxRetryConsumingPerDID caps raw-HTTP + typed-response + truncation
// faults PENDING (armed and not yet fired) per DID at any moment.
// atmos allows DefaultMaxRetries+1 = 4 attempts per engine run, and at
// most the pending faults can fire within one run, so 2 leaves two
// clean attempts of slack for concurrent platform network faults.
// Fired faults release their budget: a marker account whose faults all
// fired can be faulted again, so the resync-failure machinery keeps
// getting exercised across the whole run instead of ~2 firings per DID.
const maxRetryConsumingPerDID = 2

// pendingRetryFaultsLocked returns armed-minus-fired retry-consuming
// getRepo faults for did. Caller must hold a.mu (for retryArmed); the
// plan accessors take their own lock.
func (a *armory) pendingRetryFaultsLocked(did string) int {
	fired := a.plan.GetRepoCARTruncationsFired(did) +
		a.plan.GetRepoHTTPFailuresFired(did) +
		a.plan.GetRepoResponseFaultsFired(did)
	return a.retryArmed[did] - fired
}

// pickBaseDID draws a random active, available base-roster account DID
// via SDK randomness (same eligibility rules as the marker corpus's
// pickActiveBase, so arming slots are never wasted on accounts whose
// getRepo is terminally unavailable). Returns "" when no eligible
// account is found in a few draws (transient; the caller skips).
func (a *armory) pickBaseDID() string {
	for range 8 {
		idx := int(randUint() % uint64(a.accounts))
		deleted, err := a.w.IsAccountDeleted(idx)
		if err != nil || deleted {
			continue
		}
		_, unavailable, err := a.w.RepoUnavailableStatus(idx)
		if err != nil || unavailable {
			continue
		}
		acct, err := a.w.LoadAccount(idx)
		if err != nil {
			continue
		}
		return string(acct.DID)
	}
	return ""
}

// ── arming ────────────────────────────────────────────────────────────

// armInitial runs once at serve start, before the :7777 listener binds:
// jetstream's bootstrap backfill fetches every repo, so getRepo-family
// faults armed here are guaranteed to fire, and the first subscribeRepos
// connection consumes the first wire-schedule entries.
func (a *armory) armInitial() {
	// Menu axis (interesting-values.md): getRepo failure statuses cover
	// the retryable family {429, 500, 503}; counts stay at 1 so the
	// budget discipline holds trivially.
	a.armGetRepoFamily("truncate", 1)
	a.armGetRepoFamily("http", 1)
	a.armGetRepoFamily("response", 1)
	a.armListReposFault()
	a.armPLCFault()
	a.armSubscribeSchedules()
	mustTrace(a.trace, "faults_initial_armed", a.statusSnapshot())
}

// armGetRepoFamily arms one getRepo-family fault of the given kind on a
// randomly drawn base DID, honoring the per-DID retry budget.
func (a *armory) armGetRepoFamily(kind string, count int) {
	did := a.pickBaseDID()
	if did == "" {
		return
	}
	a.armGetRepoFamilyOn(did, kind, count)
}

// armGetRepoFamilyOn is the DID-targeted form; the marker pump uses it
// to fault the account whose #sync resync is about to call getRepo.
func (a *armory) armGetRepoFamilyOn(did, kind string, count int) {
	a.mu.Lock()
	if a.pendingRetryFaultsLocked(did)+count > maxRetryConsumingPerDID {
		a.mu.Unlock()
		return
	}
	a.retryArmed[did] += count
	a.getRepoDIDs[did] = struct{}{}
	a.mu.Unlock()

	switch kind {
	case "truncate":
		a.plan.AddGetRepoCARTruncations(did, count)
	case "http":
		status := pick([]int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable})
		a.plan.AddGetRepoHTTPFailures(did, status, count)
	case "response":
		fault := pick([]simhttp.GetRepoResponseFault{
			{Status: http.StatusServiceUnavailable, Error: "Unavailable", Message: "temporary upstream maintenance"},
			{Status: http.StatusTooManyRequests, Error: "RateLimitExceeded", Message: "slow down", Headers: map[string]string{"Retry-After": "1"}},
			{Status: http.StatusBadGateway, Error: "UpstreamFailure", Message: "pds fetch failed"},
		})
		a.plan.AddGetRepoResponseFault(did, fault, count)
	}
	mustTrace(a.trace, "fault_armed", map[string]any{"family": "getrepo_" + kind, "did": did, "count": count})
}

func (a *armory) armListReposFault() {
	// Cursor menu: the sim's listRepos cursors are page-start indices;
	// with the 64-entry page cap the real pages start at 0/64/128/192,
	// so the menu targets the first page ("") plus each later page
	// boundary. Mode menu covers all three pagination-lie families; each
	// arming fires once and then the cursor serves honestly, so paging
	// always makes progress.
	cursor := pick([]string{"", "64", "128", "192"})
	mode := pick([]simhttp.ListReposFaultMode{
		simhttp.ListReposFaultDuplicatePreviousPage,
		simhttp.ListReposFaultCursorLoop,
		simhttp.ListReposFaultShrinkPage,
	})
	a.plan.AddListReposFault(cursor, mode, 1)
	a.mu.Lock()
	a.listReposCursors[cursor] = struct{}{}
	a.mu.Unlock()
	mustTrace(a.trace, "fault_armed", map[string]any{"family": "listrepos", "cursor": cursor, "mode": string(mode)})
}

// armPLCFault arms one DID-document fault on a random base-roster DID
// with the FULL four-mode menu. The endpoint-corrupting modes are safe
// here: a base repo bricked by a cached bad endpoint lands StatusFailed,
// and its rows are create-kind — tolerated by the coverage check.
func (a *armory) armPLCFault() {
	did := a.pickBaseDID()
	if did == "" {
		return
	}
	mode := pick([]simhttp.PLCFaultMode{
		simhttp.PLCFaultMissingPDSEndpoint,
		simhttp.PLCFaultMalformedHandle,
		simhttp.PLCFaultMalformedPDSEndpoint,
		simhttp.PLCFaultResolutionFailure,
	})
	a.armPLCFaultMode(did, mode)
}

// armPLCFaultOn arms one DID-document fault on a MARKER DID (the pump's
// #sync accounts and the corpus's sync-lie account). Timing matters
// more than target: jetstream persists resolutions in a pebble-backed
// identity cache with a 24h TTL (internal/identity/cache.go DefaultTTL),
// so a fault armed after a DID's FIRST successful resolution never
// fires within a run — restarts included. The pump therefore arms at
// marker-account CREATION (before the first resync resolves the DID);
// the per-sync arming stays as a cheap lottery ticket for cache-expiry
// corners.
//
// The mode menu is deliberately RESTRICTED to the transient shapes.
// The endpoint-corrupting modes (missing/malformed PDS endpoint) leave
// the signing key intact, so atmos's IdentityFromDocument SUCCEEDS
// (services are optional), the crippled identity is cached into the 24h
// pebble cache, and no purge path exists for endpoint faults (Purge
// fires only on signature mismatch) — the marker DID's resyncs would
// then fail for the whole run, its deferred sync rows would never be
// absorbed, and the convergence Sometimes would go permanently
// unreachable. Resolution failures are never cached and heal on the
// next lookup; a malformed handle only degrades the handle.
func (a *armory) armPLCFaultOn(did string) {
	mode := pick([]simhttp.PLCFaultMode{
		simhttp.PLCFaultResolutionFailure,
		simhttp.PLCFaultMalformedHandle,
	})
	a.armPLCFaultMode(did, mode)
}

func (a *armory) armPLCFaultMode(did string, mode simhttp.PLCFaultMode) {
	a.plan.AddPLCFault(did, mode, 1)
	a.mu.Lock()
	a.plcDIDs[did] = struct{}{}
	a.mu.Unlock()
	mustTrace(a.trace, "fault_armed", map[string]any{"family": "plc", "did": did, "mode": string(mode)})
}

// armSubscribeSchedules installs fresh disconnect/replay/inject
// schedules. Set* resets each family's fired counters, so callers must
// bank the previous counts first (see rollSubscribeCounters).
func (a *armory) armSubscribeSchedules() {
	const schedLen = 4
	tip := a.w.CurrentSeq()

	disconnects := make([]int, 0, schedLen)
	replays := make([]simhttp.SubscribeReposReplayFault, 0, schedLen)
	injects := make([]simhttp.SubscribeReposInjectFault, 0, schedLen)
	for range schedLen {
		// Zero entries leave some connections clean so reconnect
		// behavior without a pending fault stays sampled too.
		disconnects = append(disconnects, pick([]int{0, 2, 16, 64, 1024}))

		// Replay menu: AfterFrames boundary family {1, 16, 256};
		// DuplicateLast burst family {1, 8, 64}; RegressToSeq re-serves
		// a whole retained window (half the current backlog, one page,
		// or nearly everything retained). Never both modes at once.
		var rf simhttp.SubscribeReposReplayFault
		switch pick([]string{"none", "dup", "dup", "regress"}) {
		case "dup":
			rf = simhttp.SubscribeReposReplayFault{
				AfterFrames:   pick([]int{1, 16, 256}),
				DuplicateLast: pick([]int{1, 8, 64}),
			}
		case "regress":
			regress := max(tip/2, 1)
			if tip > 1100 {
				regress = pick([]int64{tip / 2, tip - 1024, tip - 64})
			}
			rf = simhttp.SubscribeReposReplayFault{
				AfterFrames:  pick([]int{1, 16, 256}),
				RegressToSeq: regress,
			}
		}
		replays = append(replays, rf)

		// Inject menu: frames jetstream must DROP-not-crash. Every entry
		// is non-decodable as an event and carries no seq (a decodable
		// fabricated seq could corrupt cursor accounting — see the
		// armory doc). SwallowNext is ALWAYS false.
		var inf simhttp.SubscribeReposInjectFault
		if pick([]int{0, 1}) == 0 {
			inf = simhttp.SubscribeReposInjectFault{
				AfterFrames: pick([]int{1, 16, 256}),
				Frame:       pick(craftedFrames()),
				SwallowNext: false, // NEVER arm SwallowNext (coverage FP)
			}
		}
		injects = append(injects, inf)
	}

	a.plan.SetSubscribeReposDisconnectSchedule(disconnects)
	a.plan.SetSubscribeReposReplaySchedule(replays)
	a.plan.SetSubscribeReposInjectSchedule(injects)
	a.mu.Lock()
	a.schedLen = schedLen
	a.seenReplay, a.seenInject, a.seenDisc = 0, 0, 0
	a.mu.Unlock()
	mustTrace(a.trace, "fault_armed", map[string]any{
		"family": "subscribe_schedules", "disconnects": disconnects, "tip": tip,
	})
}

// craftedFrames returns the inject-frame menu. All entries fail frame
// decoding (or decode as a non-event error frame) without any seq
// semantics; jetstream's contract is to drop or reconnect, never crash
// and never advance state.
func craftedFrames() [][]byte {
	garbage := []byte{0xff, 0x00, 0x13, 0x37, 0xde, 0xad, 0xbe, 0xef}
	unknownType := append(encodeCBORFrameHeader(1, "#simoracle-unknown"), 0xa0) // empty map body
	errorFrame := append(encodeCBORErrorHeader(), encodeCBORErrorBody("AuthRequired", "crafted error frame")...)
	oversized := append(encodeCBORFrameHeader(1, "#simoracle-oversized"), make([]byte, 1<<20)...)
	return [][]byte{garbage, unknownType, errorFrame, oversized}
}

// encodeCBORFrameHeader hand-encodes the {"op":<op>,"t":<typ>} frame
// header (the same two-value framing the world's encoder emits; its
// helpers are unexported, and these frames are deliberately alien).
func encodeCBORFrameHeader(op int, typ string) []byte {
	out := []byte{0xa2}
	out = append(out, encodeCBORText("op")...)
	out = append(out, byte(op)) // small positive ints encode as themselves
	out = append(out, encodeCBORText("t")...)
	out = append(out, encodeCBORText(typ)...)
	return out
}

// encodeCBORErrorHeader encodes {"op":-1} (the error-frame header).
func encodeCBORErrorHeader() []byte {
	out := []byte{0xa1}
	out = append(out, encodeCBORText("op")...)
	out = append(out, 0x20) // -1
	return out
}

// encodeCBORErrorBody encodes {"error":name,"message":msg}.
func encodeCBORErrorBody(name, msg string) []byte {
	out := []byte{0xa2}
	out = append(out, encodeCBORText("error")...)
	out = append(out, encodeCBORText(name)...)
	out = append(out, encodeCBORText("message")...)
	out = append(out, encodeCBORText(msg)...)
	return out
}

func encodeCBORText(s string) []byte {
	if len(s) > 23 {
		return append([]byte{0x78, byte(len(s))}, []byte(s)...)
	}
	return append([]byte{0x60 | byte(len(s))}, []byte(s)...)
}

// ── the loop ──────────────────────────────────────────────────────────

func (a *armory) run(ctx context.Context) error {
	for {
		if !sleepCtx(ctx, 10*time.Second) {
			return nil
		}
		a.pollFired()
		a.maybeRearm()
	}
}

// pollFired converts fired-counter deltas into Reachable probes. The
// probes fire on observed delivery, never at arming time: an armed
// fault that never fires must not satisfy the reachability criterion.
func (a *armory) pollFired() {
	a.mu.Lock()
	dids := make([]string, 0, len(a.getRepoDIDs))
	for did := range a.getRepoDIDs {
		dids = append(dids, did)
	}
	cursors := make([]string, 0, len(a.listReposCursors))
	for c := range a.listReposCursors {
		cursors = append(cursors, c)
	}
	plcDIDs := make([]string, 0, len(a.plcDIDs))
	for did := range a.plcDIDs {
		plcDIDs = append(plcDIDs, did)
	}
	a.mu.Unlock()

	var trunc, httpF, resp int
	for _, did := range dids {
		trunc += a.plan.GetRepoCARTruncationsFired(did)
		httpF += a.plan.GetRepoHTTPFailuresFired(did)
		resp += a.plan.GetRepoResponseFaultsFired(did)
	}
	var list int
	for _, c := range cursors {
		list += a.plan.ListReposFaultsFired(c)
	}
	var plc int
	for _, did := range plcDIDs {
		plc += a.plan.PLCFaultsFired(did)
	}
	replay := a.plan.SubscribeReposReplaysFired()
	inject := a.plan.SubscribeReposInjectsFired()
	disc := a.plan.SubscribeReposDisconnects()

	a.mu.Lock()
	fired := map[string]int{}
	if trunc > a.seenTrunc {
		fired["getrepo_truncate"] = trunc - a.seenTrunc
		a.seenTrunc = trunc
		assert.Reachable("the simulator served a truncated getRepo CAR under an armed fault",
			map[string]any{"fired_total": trunc})
	}
	if httpF > a.seenHTTP {
		fired["getrepo_http"] = httpF - a.seenHTTP
		a.seenHTTP = httpF
		assert.Reachable("the simulator served a getRepo HTTP failure under an armed fault",
			map[string]any{"fired_total": httpF})
	}
	if resp > a.seenResp {
		fired["getrepo_response"] = resp - a.seenResp
		a.seenResp = resp
		assert.Reachable("the simulator served a crafted getRepo error response under an armed fault",
			map[string]any{"fired_total": resp})
	}
	if list > a.seenList {
		fired["listrepos"] = list - a.seenList
		a.seenList = list
		assert.Reachable("the simulator served a listRepos pagination fault under an armed fault",
			map[string]any{"fired_total": list})
	}
	if plc > a.seenPLC {
		fired["plc"] = plc - a.seenPLC
		a.seenPLC = plc
		assert.Reachable("the simulator served a PLC identity fault under an armed fault",
			map[string]any{"fired_total": plc})
	}
	if replay > a.seenReplay {
		fired["subscribe_replay"] = replay - a.seenReplay
		a.seenReplay = replay
		assert.Reachable("the simulator replayed firehose frames to a live subscriber",
			map[string]any{"fired_since_arming": replay, "replayed_frames": a.plan.SubscribeReposReplayedFrames()})
	}
	if inject > a.seenInject {
		fired["subscribe_inject"] = inject - a.seenInject
		a.seenInject = inject
		assert.Reachable("the simulator injected a crafted frame into a live subscription",
			map[string]any{"fired_since_arming": inject})
	}
	if disc > a.seenDisc {
		fired["subscribe_disconnect"] = disc - a.seenDisc
		a.seenDisc = disc
		assert.Reachable("the simulator disconnected a live subscriber on schedule",
			map[string]any{"fired_since_arming": disc})
	}
	a.mu.Unlock()

	if len(fired) > 0 {
		logf("faults fired: %v", fired)
		mustTrace(a.trace, "faults_fired", map[string]any{"deltas": fired})
	}
}

// maybeRearm tops up the fault plan with SDK-random scheduling: roughly
// one new application-protocol fault per few loop ticks, plus fresh
// subscribeRepos schedules once the previous ones are consumed.
func (a *armory) maybeRearm() {
	// Shape axis: 1-in-3 ticks arm something (~one arming per 30s).
	if pick([]int{0, 1, 2}) == 0 {
		switch pick([]string{"truncate", "http", "response", "listrepos", "plc"}) {
		case "truncate":
			a.armGetRepoFamily("truncate", 1)
		case "http":
			a.armGetRepoFamily("http", 1)
		case "response":
			a.armGetRepoFamily("response", 1)
		case "listrepos":
			a.armListReposFault()
		case "plc":
			a.armPLCFault()
		}
	}

	// Each accepted subscribeRepos connection consumes one schedule
	// entry per family; once the connection count reaches the schedule
	// length, later connections serve clean, so bank the counters and
	// re-arm. (SetSubscribeReposDisconnectSchedule resets the shared
	// connection counter.)
	a.mu.Lock()
	exhausted := a.plan.SubscribeReposConnections() >= a.schedLen
	a.mu.Unlock()
	if exhausted {
		a.rollSubscribeCounters()
		a.armSubscribeSchedules()
	}
}

func (a *armory) rollSubscribeCounters() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cumReplay += a.plan.SubscribeReposReplaysFired()
	a.cumInject += a.plan.SubscribeReposInjectsFired()
	a.cumDisc += a.plan.SubscribeReposDisconnects()
	a.seenReplay, a.seenInject, a.seenDisc = 0, 0, 0
}

func (a *armory) statusSnapshot() map[string]any {
	a.mu.Lock()
	defer a.mu.Unlock()
	return map[string]any{
		"getrepo_dids":       len(a.getRepoDIDs),
		"listrepos_cursors":  len(a.listReposCursors),
		"plc_dids":           len(a.plcDIDs),
		"fired_truncate":     a.seenTrunc,
		"fired_http":         a.seenHTTP,
		"fired_response":     a.seenResp,
		"fired_listrepos":    a.seenList,
		"fired_plc":          a.seenPLC,
		"fired_replay_cum":   a.cumReplay + a.plan.SubscribeReposReplaysFired(),
		"fired_inject_cum":   a.cumInject + a.plan.SubscribeReposInjectsFired(),
		"fired_disc_cum":     a.cumDisc + a.plan.SubscribeReposDisconnects(),
		"subscribe_conns":    a.plan.SubscribeReposConnections(),
		"subscribe_schedule": a.schedLen,
	}
}
