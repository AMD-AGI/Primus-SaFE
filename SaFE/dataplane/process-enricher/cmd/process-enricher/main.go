/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// process-enricher follows Tetragon's export file on a node and writes its records, with the targets of the signal
// records added, to the file fluent-bit ships into the process event indices. It saves how far it got after each
// write, and starts from there.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	runtimeapi "k8s.io/cri-api/pkg/apis/runtime/v1"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/process-enricher/pkg/enrich"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/process-enricher/pkg/follow"
	"github.com/AMD-AIG-AIMA/SAFE/dataplane/process-enricher/pkg/output"
)

// readBatch bounds the lines one step reads, and the lines held, not yet written, before more are read.
const readBatch = 1000

type config struct {
	input, output, position, procRoot, criEndpoint, idPrefix, metricsAddr string
	wait, poll                                                            time.Duration
	maxBytes                                                              int64
	maxBackups, maxLine                                                   int
	fromEnd                                                               bool
	perm                                                                  os.FileMode
}

// main reads the flags and runs the enricher until it is stopped.
func main() {
	var c config
	var perm string
	flag.StringVar(&c.input, "input", "/var/log/tetragon/tetragon.log", "Tetragon's export file")
	flag.StringVar(&c.output, "output", "/var/log/tetragon/process-events.log", "the file the records are written to")
	flag.StringVar(&c.position, "position", "/var/log/tetragon/process-enricher.pos", "where the position in the input is saved")
	flag.StringVar(&c.procRoot, "proc-root", "/host/proc", "the node's /proc")
	flag.StringVar(&c.criEndpoint, "cri-endpoint", "unix:///run/containerd/containerd.sock", "the container runtime's CRI socket; empty for none")
	flag.StringVar(&c.idPrefix, "container-id-prefix", "containerd://", "written before a container id the runtime gives")
	flag.StringVar(&c.metricsAddr, "metrics-address", ":9103", "where /metrics and /healthz are served")
	flag.DurationVar(&c.wait, "wait", time.Second, "how long a signal record whose target is gone waits for the target's exit record")
	flag.DurationVar(&c.poll, "poll", 100*time.Millisecond, "how often the input is read when nothing new was in it")
	flag.Int64Var(&c.maxBytes, "output-max-bytes", 100<<20, "the size the output is rotated at")
	flag.IntVar(&c.maxBackups, "output-max-backups", 2, "the rotated outputs kept")
	flag.IntVar(&c.maxLine, "max-line-bytes", 1<<20, "a longer input line is skipped")
	flag.BoolVar(&c.fromEnd, "from-end", true, "without a saved position, start at the input's end rather than its start")
	flag.StringVar(&perm, "output-file-perm", "600", "the octal mode of the output and its backups, as Tetragon's export-file-perm")
	flag.Parse()
	var err error
	if c.perm, err = parsePerm(perm); err != nil {
		slog.Error("process-enricher", "error", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, c, prometheus.DefaultRegisterer); err != nil {
		slog.Error("process-enricher stopped", "error", err)
		os.Exit(1)
	}
}

// parsePerm reads a file mode written in octal, as Tetragon's export-file-perm ("600").
func parsePerm(s string) (os.FileMode, error) {
	mode, err := strconv.ParseUint(s, 8, 32)
	if err != nil || mode == 0 || mode > 0o777 {
		return 0, fmt.Errorf("the file mode %q is not an octal mode such as 600", s)
	}
	return os.FileMode(mode), nil
}

// run enriches the input into the output until ctx ends, serving the metrics meanwhile.
func run(ctx context.Context, c config, reg prometheus.Registerer) error {
	node := &enrich.Node{ProcRoot: c.procRoot, IDPrefix: c.idPrefix}
	if c.criEndpoint != "" {
		conn, err := grpc.NewClient(c.criEndpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return err
		}
		defer conn.Close()
		node.Runtime = runtimeapi.NewRuntimeServiceClient(conn)
	}
	r, err := newRunner(c, node, reg)
	if err != nil {
		return err
	}
	defer r.close()
	node.Observe = func(result string) { r.m.lookups.WithLabelValues(result).Inc() }
	if c.metricsAddr != "" {
		srv := &http.Server{Addr: c.metricsAddr, Handler: handler(), ReadHeaderTimeout: 5 * time.Second}
		go func() {
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				slog.Error("serve metrics", "error", err)
			}
		}()
		defer srv.Close()
	}
	slog.Info("process-enricher started", "input", c.input, "output", c.output)
	return r.loop(ctx)
}

// handler serves /metrics and /healthz.
func handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	return mux
}

type runner struct {
	c        config
	follower *follow.Follower
	enricher *enrich.Enricher
	out      *output.File
	now      func() time.Time
	m        metrics
	counted  enrich.Stats
	skipped  int
	// unwritten are the ready lines a failed write left.
	unwritten []enrich.Out
}

type metrics struct {
	records, invalid, skipped prometheus.Counter
	signals                   *prometheus.CounterVec
	errors                    *prometheus.CounterVec
	lookups                   *prometheus.CounterVec
}

// newRunner opens the input at the saved position and registers the metrics.
func newRunner(c config, r enrich.Resolver, reg prometheus.Registerer) (*runner, error) {
	pos, err := follow.LoadPosition(c.position)
	if err != nil {
		slog.Warn("the saved position is not read; starting afresh", "error", err)
		pos = nil
	}
	f := &follow.Follower{Path: c.input, MaxLine: c.maxLine}
	if err := f.Open(pos, c.fromEnd); err != nil {
		return nil, err
	}
	m := metrics{
		records: prometheus.NewCounter(prometheus.CounterOpts{Name: "process_enricher_records_total", Help: "Records read from Tetragon's export file."}),
		invalid: prometheus.NewCounter(prometheus.CounterOpts{Name: "process_enricher_invalid_records_total", Help: "Lines that are not JSON, written as they came."}),
		skipped: prometheus.NewCounter(prometheus.CounterOpts{Name: "process_enricher_skipped_lines_total", Help: "Lines longer than the limit, not written."}),
		signals: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "process_enricher_signals_total",
			Help: "Signal records by the way their target was found."}, []string{"resolved_by"}),
		errors: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "process_enricher_errors_total",
			Help: "Failed reads, writes and saves of the position."}, []string{"op"}),
		lookups: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "process_enricher_runtime_lookups_total",
			Help: "Containers asked of the container runtime, by whether it knew them or the call failed."}, []string{"result"}),
	}
	for _, col := range []prometheus.Collector{m.records, m.invalid, m.skipped, m.signals, m.errors, m.lookups} {
		if err := reg.Register(col); err != nil {
			f.Close()
			return nil, err
		}
	}
	return &runner{c: c, follower: f, enricher: enrich.New(r, c.wait), now: time.Now, m: m,
		out:     &output.File{Path: c.output, MaxBytes: c.maxBytes, MaxBackups: c.maxBackups, Perm: c.perm},
		counted: enrich.Stats{Signals: map[string]int{}}}, nil
}

// close closes the input and the output.
func (r *runner) close() {
	_ = r.follower.Close()
	_ = r.out.Close()
}

// loop steps until ctx ends, waiting a poll between steps that found nothing new or failed.
func (r *runner) loop(ctx context.Context) error {
	for {
		n, err := r.step()
		if err != nil {
			slog.Warn("process-enricher", "error", err)
		}
		wait := time.Duration(0)
		if n == 0 || err != nil {
			wait = r.c.poll
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

// step reads what is new, as much as the lines held behind a waiting signal record leave room for, and writes the
// records that are ready; the position is saved after them. Nothing is read while lines a failed write left wait.
func (r *runner) step() (int, error) {
	var lines []follow.Line
	var err error
	if room := readBatch - r.enricher.Held(); len(r.unwritten) == 0 && room > 0 {
		if lines, err = r.follower.Read(room); err != nil {
			r.m.errors.WithLabelValues("read").Inc()
		}
	}
	now := r.now()
	for _, l := range lines {
		r.enricher.Add(l, now)
	}
	ready := append(r.unwritten, r.enricher.Ready(now)...)
	r.unwritten = nil
	defer r.count()
	for i, o := range ready {
		if werr := r.out.Write(append(o.Data, '\n')); werr != nil {
			r.m.errors.WithLabelValues("write").Inc()
			// The lines not written are written first next time; the position stays before them.
			r.unwritten = ready[i:]
			if i > 0 {
				r.save(ready[i-1].Next)
			}
			return len(lines), errors.Join(err, werr)
		}
	}
	if len(ready) > 0 {
		r.save(ready[len(ready)-1].Next)
	}
	return len(lines), err
}

// save saves pos, counting and logging a failure.
func (r *runner) save(pos follow.Position) {
	if err := follow.SavePosition(r.c.position, pos); err != nil {
		r.m.errors.WithLabelValues("position").Inc()
		slog.Warn("save the position", "error", err)
	}
}

// count moves what the enricher counted to the metrics.
func (r *runner) count() {
	s := r.enricher.Stats
	r.m.records.Add(float64(s.Records - r.counted.Records))
	r.m.invalid.Add(float64(s.Invalid - r.counted.Invalid))
	for k, v := range s.Signals {
		r.m.signals.WithLabelValues(k).Add(float64(v - r.counted.Signals[k]))
		r.counted.Signals[k] = v
	}
	r.counted.Records, r.counted.Invalid = s.Records, s.Invalid
	r.m.skipped.Add(float64(r.follower.Skipped - r.skipped))
	r.skipped = r.follower.Skipped
}
