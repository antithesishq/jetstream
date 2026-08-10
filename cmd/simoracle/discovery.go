package main

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/antithesishq/antithesis-sdk-go/assert"

	"github.com/bluesky-social/jetstream/internal/oracle"
	"github.com/bluesky-social/jetstream/internal/simulator/world"
)

// discoveryTrigger creates ONE roster-visible account per timeline while
// the SUT's bootstrap window is provably open, so the post-merge
// listRepos resume (merge discovery) finds a DID with no repo/<did> row
// and the MergeDiscoveryDiscoveredDID probe fires.
//
// Timing: atmos's backfill engine paginates listRepos on a producer
// goroutine while workers download repos, and jetstream persists the
// LAST non-empty page cursor as bootstrap/last_listrepos_cursor. The
// account must therefore be created AFTER the final listRepos page was
// served (or it would simply be bootstrapped) and BEFORE merge
// discovery re-pages from that cursor. The precise signal is the final
// page request itself: with the page cap forcing pagination, the final
// page is the request whose start + effective limit reaches the roster
// size — this wrapper watches for it and triggers immediately after the
// response is written (so the response itself never lists the new DID).
// A timer fallback (60s after the first :7777 request) covers the
// degenerate cases: no pagination, a request shape the parser missed,
// or a bootstrap that never finishes paging.
type discoveryTrigger struct {
	w         *world.World
	cfg       world.Config
	pageLimit int
	trace     *oracle.Trace

	getRepoServed atomic.Int64
	firstReqUnix  atomic.Int64
	finalPageSeen atomic.Bool
	created       atomic.Bool
}

func newDiscoveryTrigger(w *world.World, cfg world.Config, pageLimit int, trace *oracle.Trace) *discoveryTrigger {
	return &discoveryTrigger{w: w, cfg: cfg, pageLimit: pageLimit, trace: trace}
}

func (d *discoveryTrigger) noteGetRepoServed(string) {
	d.getRepoServed.Add(1)
}

// wrap watches the public mux for the bootstrap listRepos pagination
// tail. It never alters a request or response.
func (d *discoveryTrigger) wrap(inner http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		// The fallback-timer anchor must mean "jetstream started
		// talking", not "the container healthcheck ran": the compose
		// healthcheck curls listRepos?limit=1 over loopback before
		// jetstream even starts, so loopback peers never set the anchor.
		if !loopbackPeer(r.RemoteAddr) {
			d.firstReqUnix.CompareAndSwap(0, time.Now().Unix())
		}
		inner.ServeHTTP(rw, r)
		if r.URL.Path != "/xrpc/com.atproto.sync.listRepos" {
			return
		}
		cursor := r.URL.Query().Get("cursor")
		if cursor == "" {
			return // page 1 is never the pagination tail we care about
		}
		start, err := strconv.Atoi(cursor)
		if err != nil || start < 0 {
			return
		}
		limit := 50
		if l := r.URL.Query().Get("limit"); l != "" {
			if n, lerr := strconv.Atoi(l); lerr == nil && n > 0 {
				limit = n
			}
		}
		limit = min(limit, 1000)
		if d.pageLimit > 0 {
			limit = min(limit, d.pageLimit)
		}
		if start+limit >= d.w.AccountCount() {
			d.finalPageSeen.Store(true)
		}
	})
}

// loopbackPeer reports whether an http.Request.RemoteAddr is a loopback
// address (the healthcheck and the control-plane commands; jetstream
// always arrives over the docker network).
func loopbackPeer(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (d *discoveryTrigger) run(ctx context.Context) error {
	const fallbackAfter = 60 * time.Second
	for {
		if !sleepCtx(ctx, time.Second) {
			return nil
		}
		if d.created.Load() {
			return nil
		}
		var trigger string
		switch {
		case d.finalPageSeen.Load():
			trigger = "final-listrepos-page"
		case d.firstReqUnix.Load() != 0 && time.Now().Unix()-d.firstReqUnix.Load() >= int64(fallbackAfter/time.Second):
			trigger = "timer-fallback"
		default:
			continue
		}
		d.created.Store(true)
		idx, acct, err := d.w.AddVisibleAccountForTest(ctx, 3)
		if err != nil {
			logf("runtime account creation failed: %v", err)
			mustTrace(d.trace, "runtime_account_failed", map[string]any{"err": err.Error(), "trigger": trigger})
			return nil
		}
		logf("runtime account created: idx=%d did=%s trigger=%s getrepo_served=%d",
			idx, acct.DID, trigger, d.getRepoServed.Load())
		mustTrace(d.trace, "runtime_account_created", map[string]any{
			"index": idx, "did": string(acct.DID), "trigger": trigger,
			"getrepo_served": d.getRepoServed.Load(),
		})
		assert.Reachable("a runtime account was created during the SUT bootstrap window",
			map[string]any{"did": string(acct.DID), "trigger": trigger})
		return nil
	}
}
