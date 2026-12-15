/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package inference actively scrapes inference service metrics (vLLM/TGI/Triton)
// and transforms them to unified inference_* metric names with workload labels.
package inference

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-collector/pkg/performance"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"k8s.io/klog/v2"
)

// Framework identifies the inference framework.
type Framework string

const (
	FrameworkVLLM   Framework = "vllm"
	FrameworkTGI    Framework = "tgi"
	FrameworkTriton Framework = "triton"
	FrameworkSGLang Framework = "sglang"
	FrameworkTRTLLM Framework = "trtllm"
	FrameworkInfera Framework = "infera"
)

// DefaultPorts maps framework to default metrics port.
var DefaultPorts = map[Framework]int{
	FrameworkVLLM:   8000,
	FrameworkTGI:    80,
	FrameworkTriton: 8002,
	FrameworkSGLang: 8000,
	FrameworkTRTLLM: 8000,
	FrameworkInfera: 30000,
}

// Target represents an inference service to scrape. Serial tells the replicas of a workload apart in
// its training_performance rows, 1 to n by instance; 0 is taken as 1.
type Target struct {
	WorkloadUID string
	InstanceID  string
	Serial      int
	Framework   Framework
	MetricsURL  string
	MetricNames map[string]string
	Discovery   []DiscoveryCollection
	Labels      map[string]string
}

// The largest answers read from a target: any workload owner makes a pod a target with
// FrameworkAnnotation, and the pod decides what it answers, so the collector, which runs every
// workload's scrape and the ingest, reads no more than these.
const (
	maxScrapeBytes    = 8 << 20
	maxDiscoveryBytes = 1 << 20
)

// scrapeConcurrency bounds the targets scraped at once, so a few that do not answer do not hold the
// others past the interval.
const scrapeConcurrency = 8

// readLimited reads r whole when it holds at most limit bytes, and fails otherwise.
func readLimited(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("the answer is larger than %d bytes", limit)
	}
	return body, nil
}

// MetricMapping defines how to transform a source metric to a unified name.
type MetricMapping struct {
	SourcePrefix string
	UnifiedName  string
	Transform    string // "divide_by_100", "microseconds_to_seconds", etc.
}

// Scraper periodically scrapes inference service endpoints.
type Scraper struct {
	db             *sql.DB
	perfDB         *performance.DB
	scrapeInterval time.Duration
	scrapeTimeout  time.Duration
	httpClient     *http.Client

	mu      sync.RWMutex
	targets map[string]*Target

	// IntentTargets also takes the inference workloads of workload_intent, which Robust's intent analysis
	// writes, while they carry no inference annotations.
	IntentTargets bool
}

var exportedMetrics = struct {
	sync.RWMutex
	values map[string]map[string]exportedSample
}{
	values: make(map[string]map[string]exportedSample),
}

type exportedSample struct {
	target *Target
	value  float64
}

// NewScraper creates an inference metrics scraper.
func NewScraper(db *sql.DB, perfDB *performance.DB, scrapeInterval, scrapeTimeout time.Duration) *Scraper {
	return &Scraper{
		db:             db,
		perfDB:         perfDB,
		scrapeInterval: scrapeInterval,
		scrapeTimeout:  scrapeTimeout,
		httpClient:     &http.Client{Timeout: scrapeTimeout},
		targets:        make(map[string]*Target),
	}
}

// RegisterTarget adds or updates an inference service target.
func (s *Scraper) RegisterTarget(t *Target) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.targets[targetKey(t)] = t
	klog.Infof("Inference: registered target workload=%s framework=%s url=%s", t.WorkloadUID, t.Framework, t.MetricsURL)
}

// RemoveTarget removes a target when its workload ends.
func (s *Scraper) RemoveTarget(workloadUID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, target := range s.targets {
		if target.WorkloadUID == workloadUID {
			delete(s.targets, key)
		}
	}
}

// Start runs the scrape loop. Blocks until ctx cancelled.
func (s *Scraper) Start(ctx context.Context) {
	klog.Infof("Inference scraper started: interval=%v", s.scrapeInterval)

	ticker := time.NewTicker(s.scrapeInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			klog.Info("Inference scraper stopped")
			return
		case <-ticker.C:
			s.scrapeAll(ctx)
		}
	}
}

// The annotations that make a workload an inference target, on the object SaFE dispatches, which the
// pods' workload_instances rows carry, or on the pod of a workload without owner: the serving framework
// (vllm, sglang, tgi, triton, trtllm, infera) and the metrics port, the framework's default when absent.
const (
	FrameworkAnnotation = "primus-safe.inference.framework"
	PortAnnotation      = "primus-safe.inference.port"
)

// targetRow is a running pod to scrape and how it serves.
type targetRow struct {
	workloadUID, workloadName, namespace                  string
	instanceID, instanceIP, instanceName, instanceCommand string
	intent                                                IntentResult
}

// SyncTargetsFromDB reconciles the targets: the running pods of the workloads that carry the inference
// annotations, and, when IntentTargets is set, those of the inference workloads in workload_intent that
// carry none. A failed query keeps the targets as they are.
func (s *Scraper) SyncTargetsFromDB(ctx context.Context) {
	rows, err := s.annotatedTargets(ctx)
	if err != nil {
		klog.V(1).Infof("Inference: annotated target query failed: %v", err)
		return
	}
	if s.IntentTargets {
		fromIntent, err := s.intentTargets(ctx)
		if err != nil {
			klog.V(1).Infof("Inference: intent target query failed: %v", err)
			return
		}
		annotated := make(map[string]bool, len(rows))
		for _, r := range rows {
			annotated[r.workloadUID] = true
		}
		for _, r := range fromIntent {
			if !annotated[r.workloadUID] {
				rows = append(rows, r)
			}
		}
	}

	next := make(map[string]*Target)
	for _, r := range rows {
		workloadUID, workloadName, namespace := r.workloadUID, r.workloadName, r.namespace
		instanceID, instanceIP, instanceName, instanceCommand := r.instanceID, r.instanceIP, r.instanceName, r.instanceCommand
		intent := r.intent
		framework := Framework(strings.ToLower(intent.Inference.ServingFramework))
		s.syncLogPatterns(ctx, framework, intent.Collection)
		collections := metricCollections(&intent, framework)
		for index, collection := range collections {
			host := collection.Host
			if host == "" {
				host = instanceIP
			}
			if host == "" || collection.Port <= 0 {
				continue
			}
			scheme := collection.Scheme
			if scheme == "" {
				scheme = "http"
			}
			path := collection.Path
			if path == "" {
				path = "/metrics"
			}
			target := &Target{
				WorkloadUID: workloadUID,
				InstanceID:  instanceID + ":" + strconv.Itoa(index),
				Framework:   framework,
				MetricsURL:  fmt.Sprintf("%s://%s%s", scheme, net.JoinHostPort(host, strconv.Itoa(collection.Port)), path),
				MetricNames: collection.Names,
				Labels: map[string]string{
					"workload_name": workloadName,
					"namespace":     namespace,
					"instance_name": instanceName,
					"role":          servingRole(instanceCommand),
				},
			}
			target.Discovery = plannedDiscovery(&intent, framework)
			next[targetKey(target)] = target
		}
	}
	assignSerials(next)
	s.mu.Lock()
	s.targets = next
	s.mu.Unlock()
	pruneExportedMetrics(next)
	klog.V(2).Infof("Inference: reconciled %d scrape targets", len(next))
}

// annotatedTargets returns the running pods of the root workloads whose objects carry FrameworkAnnotation.
func (s *Scraper) annotatedTargets(ctx context.Context) ([]targetRow, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT w.uid, COALESCE(w.name, ''), COALESCE(w.namespace, ''),
		       wi.instance_id, COALESCE(wi.ip, ''),
		       wi.annotations->>$1, COALESCE(wi.annotations->>$2, ''),
		       COALESCE(wi.name, ''), COALESCE(wi.command, '')
		FROM workload_instances wi
		JOIN workload_instance_reference ref
		  ON ref.infra_type = wi.infra_type AND ref.instance_id = wi.instance_id
		JOIN workload w ON w.uid = ref.workload_uid
		WHERE w.deleted_at IS NULL
		  AND w.uid = COALESCE(NULLIF(w.root_uid, ''), w.uid)
		  AND wi.state = 'RUNNING'
		  AND wi.annotations ? $1`, FrameworkAnnotation, PortAnnotation)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []targetRow
	for rows.Next() {
		var r targetRow
		var framework, port string
		if err := rows.Scan(&r.workloadUID, &r.workloadName, &r.namespace, &r.instanceID, &r.instanceIP,
			&framework, &port, &r.instanceName, &r.instanceCommand); err != nil {
			return nil, err
		}
		p, _ := strconv.Atoi(strings.TrimSpace(port))
		r.intent = IntentResult{Category: CategoryInference, Inference: &InferenceDetail{ServingFramework: framework, Port: p}}
		out = append(out, r)
	}
	return out, rows.Err()
}

// intentTargets returns the running pods of the inference workloads Robust's intent analysis found,
// confirmed or still analyzing.
func (s *Scraper) intentTargets(ctx context.Context) ([]targetRow, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT w.uid, COALESCE(w.name, ''), COALESCE(w.namespace, ''),
		       wi.instance_id, COALESCE(wi.ip, ''), intent.result,
		       COALESCE(wi.name, ''), COALESCE(wi.command, '')
		FROM workload w
		JOIN workload_intent intent ON intent.workload_id = w.uid
		JOIN workload_instance_reference ref ON ref.workload_uid = w.uid
		JOIN workload_instances wi
		  ON wi.infra_type = ref.infra_type AND wi.instance_id = ref.instance_id
		WHERE w.deleted_at IS NULL
		  AND wi.state = 'RUNNING'
		  AND intent.status IN ('confirmed', 'analyzing')
		  AND intent.result IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []targetRow
	for rows.Next() {
		var r targetRow
		var raw json.RawMessage
		if err := rows.Scan(&r.workloadUID, &r.workloadName, &r.namespace, &r.instanceID, &r.instanceIP, &raw,
			&r.instanceName, &r.instanceCommand); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &r.intent); err != nil || r.intent.Inference == nil {
			continue
		}
		if r.intent.Category != CategoryInference && r.intent.Category != CategoryServing {
			continue
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// assignSerials numbers the targets of each workload 1 to n by instance, so its replicas, which are
// scraped in the same second, keep a row each instead of replacing one another's.
func assignSerials(targets map[string]*Target) {
	byWorkload := map[string][]*Target{}
	for _, t := range targets {
		byWorkload[t.WorkloadUID] = append(byWorkload[t.WorkloadUID], t)
	}
	for _, ts := range byWorkload {
		sort.Slice(ts, func(i, j int) bool { return ts[i].InstanceID < ts[j].InstanceID })
		for i, t := range ts {
			t.Serial = i + 1
		}
	}
}

// scrapeAll scrapes the targets, scrapeConcurrency at a time, until ctx ends.
func (s *Scraper) scrapeAll(ctx context.Context) {
	s.mu.RLock()
	targets := make([]*Target, 0, len(s.targets))
	for _, t := range s.targets {
		targets = append(targets, t)
	}
	s.mu.RUnlock()

	slots := make(chan struct{}, scrapeConcurrency)
	var wg sync.WaitGroup
	for _, t := range targets {
		select {
		case <-ctx.Done():
		case slots <- struct{}{}:
			wg.Add(1)
			go func(t *Target) {
				defer func() { <-slots; wg.Done() }()
				s.scrapeTarget(ctx, t)
			}(t)
			continue
		}
		break
	}
	wg.Wait()
}

func (s *Scraper) scrapeTarget(ctx context.Context, t *Target) {
	scrapeCtx, cancel := context.WithTimeout(ctx, s.scrapeTimeout)
	defer cancel()

	transformed := map[string]any{}
	req, err := http.NewRequestWithContext(scrapeCtx, "GET", t.MetricsURL, nil)
	if err != nil {
		klog.V(2).Infof("Inference: scrape request for %s: %v", t.WorkloadUID, err)
	} else {
		req.Header.Set("Accept", "text/plain;version=0.0.4")
		resp, err := s.httpClient.Do(req)
		if err != nil {
			klog.V(2).Infof("Inference: scrape failed for %s (%s): %v", t.WorkloadUID, t.MetricsURL, err)
		} else {
			defer resp.Body.Close()
			if err := s.readMetrics(resp, t, transformed); err != nil {
				klog.V(2).Infof("Inference: scrape of %s (%s): %v", t.WorkloadUID, t.MetricsURL, err)
			}
		}
	}

	s.applyDiscovery(scrapeCtx, t, transformed)
	if len(transformed) == 0 {
		return
	}

	serial := max(t.Serial, 1)
	stored := make(map[string]any, len(transformed)+1)
	for name, value := range transformed {
		stored[name] = value
	}
	if instance := t.Labels["instance_name"]; instance != "" {
		stored["instance"] = instance
	}
	rec := &performance.Record{
		WorkloadID:  t.WorkloadUID,
		DataSource:  "inference",
		Iteration:   int(time.Now().Unix()),
		Serial:      serial,
		Performance: stored,
	}
	if err := s.perfDB.Upsert(ctx, rec); err != nil {
		klog.V(1).Infof("Inference: upsert failed for %s: %v", t.WorkloadUID, err)
	} else {
		exportMetrics(t, transformed)
		klog.V(2).Infof("Inference: stored %d metrics for workload=%s", len(transformed), t.WorkloadUID)
	}
}

// readMetrics puts the unified metrics of a target's answer into transformed: an answer of status
// 2xx, of at most maxScrapeBytes; a value that is not finite (NaN, ±Inf), which JSON cannot hold,
// is left out alone.
func (s *Scraper) readMetrics(resp *http.Response, t *Target, transformed map[string]any) error {
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	body, err := readLimited(resp.Body, maxScrapeBytes)
	if err != nil {
		return err
	}
	families, err := parsePrometheusMetrics(bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("parse: %w", err)
	}
	for name, value := range transformMetricsWithNames(families, t.Framework, t.MetricNames) {
		if f, ok := value.(float64); ok && (math.IsNaN(f) || math.IsInf(f, 0)) {
			continue
		}
		transformed[name] = value
	}
	return nil
}

func (s *Scraper) applyDiscovery(ctx context.Context, t *Target, transformed map[string]any) {
	for _, discovery := range t.Discovery {
		if discovery.Kind != DiscoveryKindPDWorkers {
			continue
		}
		runOnRole := discovery.RunOnRole
		if runOnRole == "" {
			runOnRole = discovery.Role
		}
		if runOnRole != "" && runOnRole != t.Labels["role"] {
			continue
		}
		body, err := s.fetchDiscovery(ctx, t, discovery)
		if err != nil {
			klog.V(2).Infof("Inference: discovery failed for %s (%s): %v", t.WorkloadUID, discovery.Path, err)
			continue
		}
		prefill, decode, err := parsePDWorkers(body)
		if err != nil {
			klog.V(2).Infof("Inference: discovery parse failed for %s: %v", t.WorkloadUID, err)
			continue
		}
		transformed["inference_pd_prefill_workers"] = float64(prefill)
		transformed["inference_pd_decode_workers"] = float64(decode)
		ready := 0.0
		if prefill > 0 && decode > 0 {
			ready = 1
		}
		transformed["inference_pd_ready"] = ready
	}
}

func (s *Scraper) fetchDiscovery(ctx context.Context, t *Target, discovery DiscoveryCollection) ([]byte, error) {
	host := discoveryHost(t, discovery)
	if host == "" || discovery.Port <= 0 {
		return nil, fmt.Errorf("discovery host or port missing")
	}
	scheme := discovery.Scheme
	if scheme == "" {
		scheme = "http"
	}
	path := discovery.Path
	if path == "" {
		path = "/v1/workers"
	}
	url := fmt.Sprintf("%s://%s%s", scheme, net.JoinHostPort(host, strconv.Itoa(discovery.Port)), path)
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	return readLimited(resp.Body, maxDiscoveryBytes)
}

func discoveryHost(t *Target, discovery DiscoveryCollection) string {
	host := discovery.Host
	if host != "" {
		host = strings.NewReplacer(
			"{workload_name}", t.Labels["workload_name"],
			"{namespace}", t.Labels["namespace"],
			"{role}", discovery.Role,
		).Replace(host)
	}
	if host == "" {
		if parsed, err := url.Parse(t.MetricsURL); err == nil {
			host = parsed.Hostname()
		}
	}
	return host
}

func targetKey(target *Target) string {
	return target.WorkloadUID + "/" + target.InstanceID
}

func plannedDiscovery(intent *IntentResult, framework Framework) []DiscoveryCollection {
	if intent.Collection != nil && len(intent.Collection.Discovery) > 0 {
		return intent.Collection.Discovery
	}
	if intent.Inference != nil && intent.Inference.Topology != "" &&
		intent.Inference.Topology != InferenceTopologyPD {
		return nil
	}
	return defaultDiscovery(framework)
}

func defaultDiscovery(fw Framework) []DiscoveryCollection {
	switch fw {
	case FrameworkInfera:
		return []DiscoveryCollection{{
			Kind:      DiscoveryKindPDWorkers,
			Role:      "router",
			RunOnRole: "prefill",
			Scheme:    "http",
			Host:      "{workload_name}-role0.{namespace}.svc",
			Port:      8000,
			Path:      "/v1/workers",
		}}
	default:
		return nil
	}
}

func metricCollections(intent *IntentResult, framework Framework) []MetricCollection {
	if intent.Collection != nil && len(intent.Collection.Metrics) > 0 {
		return intent.Collection.Metrics
	}
	port := intent.Inference.Port
	if port == 0 {
		port = DefaultPorts[framework]
	}
	if port == 0 {
		return nil
	}
	return []MetricCollection{{Scheme: "http", Port: port, Path: "/metrics"}}
}

func (s *Scraper) syncLogPatterns(ctx context.Context, framework Framework, plan *CollectionPlan) {
	if plan == nil {
		return
	}
	for _, collection := range plan.Logs {
		for _, pattern := range collection.Patterns {
			if pattern.Name == "" || pattern.Match == "" {
				continue
			}
			subtype := "inference_" + strings.ReplaceAll(strings.ToLower(pattern.Name), "-", "_")
			if _, err := s.db.ExecContext(ctx, `
				INSERT INTO training_log_pattern
					(name, pattern, pattern_type, event_subtype, framework, priority, confidence, source)
				VALUES ($1, $2, 'training_event', $3, $4, 15, 0.95, 'inference-intent')
				ON CONFLICT (pattern_type, pattern) DO UPDATE SET
					name = EXCLUDED.name,
					event_subtype = EXCLUDED.event_subtype,
					framework = EXCLUDED.framework,
					enabled = TRUE,
					updated_at = NOW()`,
				pattern.Name, pattern.Match, subtype, string(framework)); err != nil {
				klog.V(1).Infof("Inference: sync log pattern %s failed: %v", pattern.Name, err)
			}
		}
	}
}

func parsePrometheusMetrics(r io.Reader) (map[string]*dto.MetricFamily, error) {
	parser := expfmt.NewTextParser(model.UTF8Validation)
	return parser.TextToMetricFamilies(r)
}

// transformMetrics applies framework-specific metric name mapping.
func transformMetrics(families map[string]*dto.MetricFamily, fw Framework) map[string]any {
	return transformMetricsWithNames(families, fw, nil)
}

func transformMetricsWithNames(families map[string]*dto.MetricFamily, fw Framework, names map[string]string) map[string]any {
	mappings := getMappings(fw)
	for source, unified := range names {
		mappings = append([]MetricMapping{{SourcePrefix: source, UnifiedName: unified}}, mappings...)
	}
	result := make(map[string]any)

	for sourceName, family := range families {
		unifiedName, transform := findMapping(sourceName, mappings)
		if unifiedName == "" {
			continue
		}

		for _, m := range family.GetMetric() {
			var value float64
			switch family.GetType() {
			case dto.MetricType_GAUGE:
				value = m.GetGauge().GetValue()
			case dto.MetricType_COUNTER:
				value = m.GetCounter().GetValue()
			case dto.MetricType_HISTOGRAM:
				histogram := m.GetHistogram()
				if histogram.GetSampleCount() == 0 {
					continue
				}
				value = histogram.GetSampleSum() / float64(histogram.GetSampleCount())
			case dto.MetricType_SUMMARY:
				summary := m.GetSummary()
				if summary.GetSampleCount() == 0 {
					continue
				}
				value = summary.GetSampleSum() / float64(summary.GetSampleCount())
			default:
				continue
			}

			// Apply transformation
			switch transform {
			case "divide_by_100":
				value /= 100.0
			case "divide_by_1000":
				value /= 1000.0
			case "microseconds_to_seconds":
				value /= 1_000_000.0
			case "milliseconds_to_seconds":
				value /= 1000.0
			}

			result[unifiedName] = value
		}
	}
	return result
}

func exportMetrics(target *Target, values map[string]any) {
	exportedMetrics.Lock()
	defer exportedMetrics.Unlock()
	key := targetKey(target)
	for name, raw := range values {
		value, ok := raw.(float64)
		if ok {
			if exportedMetrics.values[name] == nil {
				exportedMetrics.values[name] = make(map[string]exportedSample)
			}
			exportedMetrics.values[name][key] = exportedSample{target: target, value: value}
		}
	}
	if exportedMetrics.values["inference_last_scrape_timestamp_seconds"] == nil {
		exportedMetrics.values["inference_last_scrape_timestamp_seconds"] = make(map[string]exportedSample)
	}
	exportedMetrics.values["inference_last_scrape_timestamp_seconds"][key] =
		exportedSample{target: target, value: float64(time.Now().Unix())}
}

func pruneExportedMetrics(active map[string]*Target) {
	exportedMetrics.Lock()
	defer exportedMetrics.Unlock()
	for metric, samples := range exportedMetrics.values {
		for key := range samples {
			if _, ok := active[key]; !ok {
				delete(samples, key)
			}
		}
		if len(samples) == 0 {
			delete(exportedMetrics.values, metric)
		}
	}
}

// MetricsHandler exposes normalized inference metrics in Prometheus text format.
func MetricsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		exportedMetrics.RLock()
		defer exportedMetrics.RUnlock()
		names := make([]string, 0, len(exportedMetrics.values))
		for name := range exportedMetrics.values {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			fmt.Fprintf(w, "# HELP %s Normalized inference metric collected from the serving workload.\n", name)
			fmt.Fprintf(w, "# TYPE %s gauge\n", name)
			keys := make([]string, 0, len(exportedMetrics.values[name]))
			for key := range exportedMetrics.values[name] {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				sample := exportedMetrics.values[name][key]
				target := sample.target
				fmt.Fprintf(w,
					"%s{workload_uid=%q,workload_name=%q,namespace=%q,framework=%q,instance=%q,instance_name=%q,role=%q} %g\n",
					name, target.WorkloadUID, target.Labels["workload_name"],
					target.Labels["namespace"], target.Framework, target.InstanceID,
					target.Labels["instance_name"], target.Labels["role"], sample.value)
			}
		}
	})
}

func findMapping(sourceName string, mappings []MetricMapping) (string, string) {
	for _, m := range mappings {
		if strings.HasPrefix(sourceName, m.SourcePrefix) {
			return m.UnifiedName, m.Transform
		}
	}
	return "", ""
}

func getMappings(fw Framework) []MetricMapping {
	switch fw {
	case FrameworkVLLM:
		return []MetricMapping{
			{"vllm:time_to_first_token_seconds", "inference_time_to_first_token_seconds", ""},
			{"vllm:time_per_output_token_seconds", "inference_time_per_output_token_seconds", ""},
			{"vllm:generation_tokens_total", "inference_tokens_generated_total", ""},
			{"vllm:prompt_tokens_total", "inference_prompt_tokens_total", ""},
			{"vllm:e2e_request_latency_seconds", "inference_request_latency_seconds", ""},
			{"vllm:num_requests_running", "inference_batch_size", ""},
			{"vllm:num_requests_waiting", "inference_queue_depth", ""},
			{"vllm:gpu_cache_usage_perc", "inference_kv_cache_utilization", "divide_by_100"},
		}
	case FrameworkTGI:
		return []MetricMapping{
			{"tgi_request_duration_seconds", "inference_request_latency_seconds", ""},
			{"tgi_request_count", "inference_requests_total", ""},
			{"tgi_queue_size", "inference_queue_depth", ""},
			{"tgi_batch_current_size", "inference_batch_size", ""},
			{"tgi_request_generated_tokens_total", "inference_tokens_generated_total", ""},
			{"tgi_time_per_token_seconds", "inference_time_per_output_token_seconds", ""},
		}
	case FrameworkTriton:
		return []MetricMapping{
			{"nv_inference_request_duration_us", "inference_request_latency_seconds", "microseconds_to_seconds"},
			{"nv_inference_request_success", "inference_requests_success_total", ""},
			{"nv_inference_request_failure", "inference_requests_failure_total", ""},
			{"nv_inference_queue_duration_us", "inference_queue_latency_seconds", "microseconds_to_seconds"},
			{"nv_inference_pending_request_count", "inference_queue_depth", ""},
			{"nv_gpu_memory_used_bytes", "inference_gpu_memory_bytes", ""},
		}
	case FrameworkSGLang, FrameworkInfera:
		return []MetricMapping{
			{"sglang:num_running_reqs", "inference_batch_size", ""},
			{"sglang:num_queue_reqs", "inference_queue_depth", ""},
			{"sglang:token_usage", "inference_kv_cache_utilization", ""},
			{"sglang:prompt_tokens_total", "inference_prompt_tokens_total", ""},
			{"sglang:generation_tokens_total", "inference_tokens_generated_total", ""},
			{"sglang:e2e_request_latency_seconds", "inference_request_latency_seconds", ""},
		}
	case FrameworkTRTLLM:
		return []MetricMapping{
			{"trtllm_request_queue_size", "inference_queue_depth", ""},
			{"trtllm_request_latency_seconds", "inference_request_latency_seconds", ""},
			{"trtllm_request_success_total", "inference_requests_success_total", ""},
			{"trtllm_request_failure_total", "inference_requests_failure_total", ""},
			{"trtllm_kv_cache_utilization", "inference_kv_cache_utilization", ""},
		}
	}
	return nil
}
