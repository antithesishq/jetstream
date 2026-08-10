package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bluesky-social/jetstream/internal/simulator/fanout"
	"github.com/bluesky-social/jetstream/internal/simulator/world"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// fakeJetstream serves the two endpoints the settling sampler reads:
// /metrics (guard scrape) and listSegments (seal snapshots). Fields are
// mutated between sampler ticks to script the scenario.
type fakeJetstream struct {
	mu       sync.Mutex
	phase    int
	cursor   int64
	gaps     int64
	drops    int64
	segments []string
}

func (f *fakeJetstream) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(rw http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		_, _ = fmt.Fprintf(rw, "process_start_time_seconds 1000\n")
		_, _ = fmt.Fprintf(rw, "jetstream_orchestrator_phase %d\n", f.phase)
		_, _ = fmt.Fprintf(rw, "jetstream_livestream_upstream_cursor %d\n", f.cursor)
		_, _ = fmt.Fprintf(rw, "jetstream_livestream_sequence_gaps_total %d\n", f.gaps)
		_, _ = fmt.Fprintf(rw, "jetstream_livestream_verify_queue_dropped_events_total %d\n", f.drops)
	})
	mux.HandleFunc("GET /xrpc/network.bsky.jetstream.listSegments", func(rw http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		rw.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(rw, `{"segments":[`)
		for i, name := range f.segments {
			if i > 0 {
				_, _ = fmt.Fprint(rw, ",")
			}
			_, _ = fmt.Fprintf(rw, `{"name":%q,"sizeBytes":1,"checksum":"x"}`, name)
		}
		_, _ = fmt.Fprint(rw, `]}`)
	})
	return mux
}

func (f *fakeJetstream) set(mutate func(*fakeJetstream)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	mutate(f)
}

func newTestEngine(t *testing.T) (*coverageEngine, *world.World, *fakeJetstream) {
	t.Helper()
	cfg := world.Config{
		DataDir:         t.TempDir() + "/world",
		Seed:            7,
		Accounts:        2,
		InitialRecords:  1,
		CommitsPerSec:   1,
		RateMultiplier:  1,
		FirehoseHistory: 1000,
	}
	w, err := world.New(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	_, err = w.EnsureSeed()
	require.NoError(t, err)
	require.NoError(t, w.Bootstrap(context.Background(), testLogger()))
	require.NoError(t, w.AttachRuntime(rand.New(rand.NewPCG(1, 2)), fanout.New(4)))

	fj := &fakeJetstream{phase: 1, segments: []string{"seg_a"}}
	srv := httptest.NewServer(fj.handler())
	t.Cleanup(srv.Close)
	return newCoverageEngine(w, cfg, srv.URL, srv.URL, nil), w, fj
}

// advanceTip publishes n live frames so w.CurrentSeq() moves.
func advanceTip(t *testing.T, w *world.World, n int) int64 {
	t.Helper()
	for range n {
		_, err := w.GenerateOneForTest(context.Background())
		require.NoError(t, err)
	}
	return w.CurrentSeq()
}

// TestSampler_RebaselineLogic scripts the settling sampler through the
// three designed-loss arms the adversarial review pinned down:
// bootstrap-era increments must not initialize C0 (phase gate), C0
// initializes to the SIM TIP (not the durable cursor) at first phase 3,
// and steady-state gap/verify-shed increments re-baseline C0 to the tip
// while discarding pending samples.
func TestSampler_RebaselineLogic(t *testing.T) {
	t.Parallel()
	eng, w, fj := newTestEngine(t)
	ctx := context.Background()

	// Bootstrap-era gap + shed: phase != 3, so no C0, no samples, and
	// crucially no baselining that would eat the later phase-3 deltas.
	fj.set(func(f *fakeJetstream) { f.phase = 1; f.cursor = 3; f.gaps = 5; f.drops = 2 })
	advanceTip(t, w, 4)
	eng.sampleOnce(ctx)
	require.Equal(t, int64(-1), eng.c0, "bootstrap-era loss must not initialize C0")
	require.Empty(t, eng.samples)

	// First phase-3 observation: C0 = tip (10 > cursor 6), bases adopt
	// the current counters, and one settling sample is taken.
	tip := advanceTip(t, w, 6)
	require.Equal(t, int64(10), tip)
	fj.set(func(f *fakeJetstream) { f.phase = 3; f.cursor = 6 })
	eng.sampleOnce(ctx)
	require.Equal(t, tip, eng.c0, "C0 initializes to the sim tip, not the durable cursor")
	require.Len(t, eng.samples, 1)
	require.Equal(t, int64(6), eng.samples[0].c)

	// A new seal (seg_b) promotes the pending sample to settledU.
	fj.set(func(f *fakeJetstream) { f.cursor = 8; f.segments = []string{"seg_a", "seg_b"} })
	eng.sampleOnce(ctx)
	require.Equal(t, int64(6), eng.settledU, "post-sample seal promotes the sample's cursor")

	// Steady-state verify-queue shed: C0 jumps to the current tip and
	// every pending sample is discarded (the shed seq can be above the
	// durable cursor, so the cursor is not a safe bound).
	tip = advanceTip(t, w, 5)
	fj.set(func(f *fakeJetstream) { f.cursor = 12; f.drops = 3 })
	eng.sampleOnce(ctx)
	require.Equal(t, tip, eng.c0, "verify-shed re-baselines C0 to the tip")
	require.Len(t, eng.samples, 1, "pending samples are discarded; one fresh sample is taken")
	require.Equal(t, int64(12), eng.samples[0].c)

	// Steady-state sequence gap: same arm, same bound.
	tip = advanceTip(t, w, 3)
	fj.set(func(f *fakeJetstream) { f.cursor = 16; f.gaps = 6 })
	eng.sampleOnce(ctx)
	require.Equal(t, tip, eng.c0, "sequence gap re-baselines C0 to the tip")

	// No further increments: C0 holds still and settling resumes.
	fj.set(func(f *fakeJetstream) { f.cursor = 18; f.segments = []string{"seg_a", "seg_b", "seg_c"} })
	eng.sampleOnce(ctx)
	require.Equal(t, tip, eng.c0)
	require.NotEmpty(t, eng.samples)

	// Counter regression = a jetstream restart reset the per-process
	// Prometheus counters. A post-restart shed would otherwise hide
	// under the stale (higher) base, so the bases must re-adopt from
	// the current scrape, pending samples must go, and C0 must jump
	// past everything emitted so far.
	tip = advanceTip(t, w, 2)
	fj.set(func(f *fakeJetstream) { f.cursor = 5; f.gaps = 0; f.drops = 0 })
	eng.sampleOnce(ctx)
	require.Equal(t, tip, eng.c0, "counter reset re-baselines C0 to the tip")
	require.Equal(t, float64(0), eng.gapsBase, "gaps base re-adopts the post-restart reading")
	require.Equal(t, float64(0), eng.verifyDropsBase, "drops base re-adopts the post-restart reading")
	require.Len(t, eng.samples, 1, "pending samples are discarded; one fresh sample is taken")

	// The NEXT shed after the reset is visible again against the fresh
	// base and re-baselines forward.
	tip = advanceTip(t, w, 2)
	fj.set(func(f *fakeJetstream) { f.cursor = 7; f.drops = 1 })
	eng.sampleOnce(ctx)
	require.Equal(t, tip, eng.c0, "a post-restart shed is detected against the re-adopted base")
}

// TestSampler_PhaseExitDiscardsSamples pins the restart-rollback arm:
// leaving phase 3 discards pending samples without touching C0.
func TestSampler_PhaseExitDiscardsSamples(t *testing.T) {
	t.Parallel()
	eng, w, fj := newTestEngine(t)
	ctx := context.Background()

	tip := advanceTip(t, w, 4)
	fj.set(func(f *fakeJetstream) { f.phase = 3; f.cursor = 2 })
	eng.sampleOnce(ctx)
	require.Equal(t, tip, eng.c0)
	require.Len(t, eng.samples, 1)

	fj.set(func(f *fakeJetstream) { f.phase = 2 })
	eng.sampleOnce(ctx)
	require.Empty(t, eng.samples, "phase exit discards pending samples")
	require.Equal(t, tip, eng.c0, "C0 survives a phase excursion")
}
