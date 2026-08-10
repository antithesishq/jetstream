package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/urfave/cli/v3"
	"golang.org/x/sync/errgroup"

	"github.com/bluesky-social/jetstream/internal/obs"
	"github.com/bluesky-social/jetstream/internal/oracle"
	"github.com/bluesky-social/jetstream/internal/simulator/fanout"
	simhttp "github.com/bluesky-social/jetstream/internal/simulator/http"
	"github.com/bluesky-social/jetstream/internal/simulator/world"
)

func newApp() *cli.Command {
	return &cli.Command{
		Name:  "simoracle",
		Usage: "Merged atproto simulator + ground-truth oracle workload for the Antithesis harness",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "log-level",
				Usage:   "Log level (debug|info|warn|error)",
				Sources: cli.EnvVars("JETSTREAM_LOG_LEVEL"),
				Value:   "info",
			},
			&cli.StringFlag{
				Name:    "log-format",
				Usage:   "Log handler format (text|json)",
				Sources: cli.EnvVars("JETSTREAM_LOG_FORMAT"),
				Value:   "json",
			},
		},
		Commands: []*cli.Command{serveCommand()},
	}
}

func serveCommand() *cli.Command {
	return &cli.Command{
		Name:  "serve",
		Usage: "Run the merged simulator + oracle (PLC + PDS + relay on :7777, loopback control on :7778)",
		Flags: []cli.Flag{
			// The simulator's flag surface, verbatim, so the compose
			// service keeps its JETSTREAM_SIM_* environment.
			&cli.StringFlag{Name: "addr", Usage: "Public HTTP listener", Sources: cli.EnvVars("JETSTREAM_SIM_ADDR"), Value: ":7777"},
			&cli.StringFlag{Name: "data-dir", Usage: "Pebble db location (must not be ./data)", Sources: cli.EnvVars("JETSTREAM_SIM_DATA_DIR"), Value: "./data/simulator"},
			&cli.BoolFlag{Name: "reset", Usage: "Wipe data-dir before opening; re-bootstraps the world", Sources: cli.EnvVars("JETSTREAM_SIM_RESET")},
			&cli.Uint64Flag{Name: "seed", Usage: "Global RNG seed", Sources: cli.EnvVars("JETSTREAM_SIM_SEED"), Value: 42},
			&cli.IntFlag{Name: "accounts", Usage: "Number of simulated accounts", Sources: cli.EnvVars("JETSTREAM_SIM_ACCOUNTS"), Value: 10000},
			&cli.IntFlag{Name: "initial-records-per-account", Usage: "Records per account at bootstrap", Sources: cli.EnvVars("JETSTREAM_SIM_INITIAL_RECORDS"), Value: 5},
			&cli.FloatFlag{Name: "commits-per-sec", Usage: "Mean live event rate", Sources: cli.EnvVars("JETSTREAM_SIM_COMMITS_PER_SEC"), Value: 10},
			&cli.FloatFlag{Name: "traffic-rate-multiplier", Usage: "Scales commits-per-sec without touching distribution shape", Sources: cli.EnvVars("JETSTREAM_SIM_TRAFFIC_RATE_MULTIPLIER"), Value: 1},
			&cli.IntFlag{Name: "firehose-history", Usage: "Ring-buffered events for cursor replay", Sources: cli.EnvVars("JETSTREAM_SIM_FIREHOSE_HISTORY"), Value: 10000},
			&cli.StringFlag{Name: "public-url", Usage: "Externally-reachable base URL (advertised in DID docs); empty derives from --addr", Sources: cli.EnvVars("JETSTREAM_SIM_PUBLIC_URL"), Value: ""},
			&cli.DurationFlag{Name: "shutdown-timeout", Usage: "Maximum graceful-shutdown time", Value: 30 * time.Second},

			// The merged-workload surface.
			&cli.IntFlag{Name: "listrepos-page-limit", Usage: "Cap listRepos page size (forces bootstrap pagination so merge discovery arms; 0 disables)", Sources: cli.EnvVars("SIMORACLE_LISTREPOS_PAGE_LIMIT"), Value: 64},
			&cli.StringFlag{Name: "jetstream-url", Usage: "Jetstream public API base (archive fold)", Sources: cli.EnvVars("SIMORACLE_JETSTREAM_URL"), Value: "http://jetstream-server:8080"},
			&cli.StringFlag{Name: "jetstream-debug-url", Usage: "Jetstream debug listener base (/metrics guards)", Sources: cli.EnvVars("SIMORACLE_JETSTREAM_DEBUG_URL"), Value: "http://jetstream-server:6060"},
			&cli.StringFlag{Name: "control-addr", Usage: "Loopback control listener (never expose on the docker network)", Sources: cli.EnvVars("SIMORACLE_CONTROL_ADDR"), Value: "127.0.0.1:7778"},
		},
		Action: runServe,
	}
}

func runServe(ctx context.Context, cmd *cli.Command) error {
	processLogger, err := obs.BuildLoggerFromStrings(os.Stderr, cmd.String("log-level"), cmd.String("log-format"))
	if err != nil {
		return err
	}
	logger := processLogger.With(slog.String("component", "simoracle/main"))
	slog.SetDefault(logger)

	cfg := world.Config{
		DataDir:         cmd.String("data-dir"),
		Reset:           cmd.Bool("reset"),
		Seed:            cmd.Uint64("seed"),
		Accounts:        cmd.Int("accounts"),
		InitialRecords:  cmd.Int("initial-records-per-account"),
		CommitsPerSec:   cmd.Float("commits-per-sec"),
		RateMultiplier:  cmd.Float("traffic-rate-multiplier"),
		FirehoseHistory: cmd.Int("firehose-history"),
	}

	w, err := world.New(ctx, cfg)
	if err != nil {
		return fmt.Errorf("simoracle: %w", err)
	}
	defer func() {
		if cerr := w.Close(); cerr != nil {
			logger.Error("world close failed", "err", cerr)
		}
	}()

	wantBootstrap, err := w.EnsureSeed()
	if err != nil {
		return err
	}
	if wantBootstrap {
		if err := w.Bootstrap(ctx, processLogger); err != nil {
			return err
		}
	}

	// Same live-RNG namespacing as cmd/simulator, so world content for a
	// given seed matches the standalone simulator byte for byte.
	rng := rand.New(rand.NewPCG(cfg.Seed^0xfeedf00d, cfg.Seed^0xc0ffee))
	fan := fanout.New(1024)
	if err := w.AttachRuntime(rng, fan); err != nil {
		return err
	}

	trace := openOracleTrace(logger)

	// Backfill-path adversarial lies must be committed BEFORE jetstream
	// can fetch any repo (InjectAdversarialRecordForBackfill's own
	// contract), and jetstream cannot connect until :7777 binds below —
	// so this is the one guaranteed pre-bootstrap point.
	seedBackfillLies(ctx, w, trace)

	plan := simhttp.NewFaultPlan()
	arm := newArmory(w, plan, cfg, trace)
	arm.armInitial()

	eng := newCoverageEngine(w, cfg, cmd.String("jetstream-url"), cmd.String("jetstream-debug-url"), trace)
	disc := newDiscoveryTrigger(w, cfg, cmd.Int("listrepos-page-limit"), trace)
	markers := newMarkerCorpus(w, cfg, arm, eng, trace)

	publicURL := cmd.String("public-url")
	if publicURL == "" {
		publicURL = "http://" + bindHost(cmd.String("addr"))
	}

	inner := simhttp.NewHandlerWithOptions(w, publicURL, simhttp.HandlerOptions{
		Faults:             plan,
		ListReposPageLimit: cmd.Int("listrepos-page-limit"),
		OnGetRepoServed:    disc.noteGetRepoServed,
		// EnableFirehoseTip stays false, matching cmd/simulator: the tip
		// is a direct w.CurrentSeq() call in this process.
	})
	mux := disc.wrap(inner)

	httpSrv := &http.Server{
		Addr:              cmd.String("addr"),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	runCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	controlSrv := &http.Server{
		Addr:              cmd.String("control-addr"),
		Handler:           newControlMux(runCtx, eng, markers, arm),
		ReadHeaderTimeout: 10 * time.Second,
	}

	g, gctx := errgroup.WithContext(runCtx)

	g.Go(func() error {
		logger.InfoContext(gctx, "http listening", "addr", cmd.String("addr"))
		err := httpSrv.ListenAndServe()
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	})
	g.Go(func() error {
		logger.InfoContext(gctx, "control listening", "addr", cmd.String("control-addr"))
		err := controlSrv.ListenAndServe()
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	})
	g.Go(func() error {
		<-gctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cmd.Duration("shutdown-timeout"))
		defer cancel()
		err1 := httpSrv.Shutdown(shutdownCtx)
		err2 := controlSrv.Shutdown(shutdownCtx)
		return errors.Join(err1, err2)
	})
	g.Go(func() error { return w.RunTraffic(gctx, processLogger) })
	g.Go(func() error { return eng.runDrain(gctx) })
	g.Go(func() error { return eng.runSampler(gctx) })
	g.Go(func() error { return arm.run(gctx) })
	g.Go(func() error { return markers.runPump(gctx) })
	g.Go(func() error { return disc.run(gctx) })

	if err := g.Wait(); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// openOracleTrace opens $ANTITHESIS_OUTPUT_DIR/oracle-trace.jsonl for
// append and wraps it in an oracle.Trace. Returns nil (a valid no-op
// Trace receiver) when the env var is unset — the same local/platform
// split setup-complete.sh uses for sdk.jsonl. The file handle lives for
// the process lifetime; the privileged container is never killed, and
// the OS closes it at exit.
func openOracleTrace(logger *slog.Logger) *oracle.Trace {
	dir := os.Getenv("ANTITHESIS_OUTPUT_DIR")
	if dir == "" {
		logger.Info("ANTITHESIS_OUTPUT_DIR unset; oracle trace disabled")
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		logger.Error("oracle trace dir create failed; trace disabled", "err", err)
		return nil
	}
	path := filepath.Join(dir, "oracle-trace.jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		logger.Error("oracle trace open failed; trace disabled", "err", err, "path", path)
		return nil
	}
	logger.Info("oracle trace enabled", "path", path)
	return oracle.NewTrace(f)
}

// mustTrace records one trace line, downgrading errors to a log — a
// trace write failure must never disturb the workload.
func mustTrace(t *oracle.Trace, kind string, data map[string]any) {
	if err := t.Record(kind, data); err != nil {
		logf("trace %s failed: %v", kind, err)
	}
}

// newControlMux builds the loopback-only control surface the test
// commands call. It must never be exposed on the docker network: it can
// mutate the world. serveCtx bounds every request-driven operation to
// the serve lifetime: controlSrv.Shutdown does not cancel in-flight
// request contexts, and a fold still running at teardown would touch
// pebble after w.Close (a nonzero-exit risk), so each handler context
// is cancelled by whichever of the request or the serve context ends
// first.
func newControlMux(serveCtx context.Context, eng *coverageEngine, markers *markerCorpus, arm *armory) http.Handler {
	bound := func(r *http.Request) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(r.Context())
		stopf := context.AfterFunc(serveCtx, cancel)
		return ctx, func() { stopf(); cancel() }
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = rw.Write([]byte("ok"))
	})
	mux.HandleFunc("POST /run-ground-truth-check", func(rw http.ResponseWriter, r *http.Request) {
		ctx, cancel := bound(r)
		defer cancel()
		writeControlJSON(rw, eng.runCheck(ctx))
	})
	mux.HandleFunc("POST /seed-markers", func(rw http.ResponseWriter, r *http.Request) {
		ctx, cancel := bound(r)
		defer cancel()
		writeControlJSON(rw, markers.seedCorpus(ctx))
	})
	mux.HandleFunc("GET /status", func(rw http.ResponseWriter, _ *http.Request) {
		writeControlJSON(rw, map[string]any{
			"coverage": eng.statusSnapshot(),
			"faults":   arm.statusSnapshot(),
		})
	})
	return mux
}

func writeControlJSON(rw http.ResponseWriter, v any) {
	rw.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(rw).Encode(v); err != nil {
		logf("control response encode failed: %v", err)
	}
}

// bindHost converts a Go listen address (":7777", "host:port") into a
// hostname:port pair to advertise in DID documents (cmd/simulator's
// helper, copied — bare ":port" maps to localhost for same-machine peers).
func bindHost(addr string) string {
	if addr == "" {
		return "localhost:7777"
	}
	if addr[0] == ':' {
		return "localhost" + addr
	}
	return addr
}
