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
	"net/netip"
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
// its training_performance rows, 1 to n by instance; 0 is taken as 1. PodIP is the pod's address and
// RoleIPs the addresses of its workload's running pods by serving role (the first by instance), the
// only places a discovery is read from.
type Target struct {
	WorkloadUID string
	InstanceID  string
	Serial      int
	Framework   Framework
	MetricsURL  string
	MetricNames map[string]string
	Discovery   []DiscoveryCollection
	Labels      map[string]string
	PodIP       string
	RoleIPs     map[string]string
}

// The largest answers read from a target: any workload owner makes a pod a target with
// FrameworkAnnotation, and the pod decides what it answers, so the collector, which runs every
// workload's scrape and the ingest, reads no more than these. The parse takes tens of times the bytes
// of a line, so only the lines of the mapped metrics are parsed, and of those at most maxScrapeNames
// metric names and maxScrapeLines lines.
const (
	maxScrapeBytes    = 8 << 20
	maxDiscoveryBytes = 1 << 20
	maxScrapeNames    = 1000
	maxScrapeLines    = 20000
)

// scrapeConcurrency bounds the targets scraped at once, so a few that do not answer do not hold the
// others past the interval.
const scrapeConcurrency = 8

// queryTimeout bounds the target sync's queries and the retention's deletes.
const queryTimeout = 15 * time.Second

// The retention deletes the expired rows every pruneInterval, pruneBatch at a time.
const (
	pruneInterval = time.Hour
	pruneBatch    = 10000
)

// lastScrapeMetric is the time of a target's last answer read, which a target that stops answering
// keeps, so that its staleness shows.
const lastScrapeMetric = "inference_last_scrape_timestamp_seconds"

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

// MetricMapping defines how a source metric becomes a unified one: the families with SourcePrefix, their
// samples (one per label set: per model, per GPU) added up, or the largest taken with Max, then scaled by
// Transform. A histogram or summary gives its mean over the interval since the last answer; a counter with
// Per gives its increase over the increase of the counter Per names (Triton's cumulative durations over
// its requests).
type MetricMapping struct {
	SourcePrefix string
	UnifiedName  string
	Transform    string // "divide_by_100", "microseconds_to_seconds", etc.
	Max          bool
	Per          string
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

	// stateMu guards cumulative: by target, the sums and counts of its last answer that an interval's
	// mean is taken against.
	stateMu    sync.Mutex
	cumulative map[string]map[string]cumulativePair

	// IntentTargets also takes the inference workloads of workload_intent, which Robust's intent analysis
	// writes, while they carry no inference annotations.
	IntentTargets bool
	// Retention is the age past which RunRetention deletes the stored rows.
	Retention time.Duration
}

// cumulativePair is a cumulative sum and count: a histogram's or summary's, or a counter and the counter
// it is divided by.
type cumulativePair struct{ sum, count float64 }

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

// NewScraper creates an inference metrics scraper. Its client does not follow redirects: a target answers
// for itself, and a 3xx is not 2xx.
func NewScraper(db *sql.DB, perfDB *performance.DB, scrapeInterval, scrapeTimeout time.Duration) *Scraper {
	return &Scraper{
		db:             db,
		perfDB:         perfDB,
		scrapeInterval: scrapeInterval,
		scrapeTimeout:  scrapeTimeout,
		httpClient: &http.Client{
			Timeout: scrapeTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		targets: make(map[string]*Target),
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

// RunRetention deletes the stored rows older than Retention now and every pruneInterval until ctx ends.
func (s *Scraper) RunRetention(ctx context.Context) {
	ticker := time.NewTicker(pruneInterval)
	defer ticker.Stop()
	for {
		if n, err := s.pruneRows(ctx); err != nil {
			klog.V(1).Infof("Inference: retention delete failed after %d rows: %v", n, err)
		} else if n > 0 {
			klog.Infof("Inference: deleted %d rows older than %s", n, s.Retention)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// pruneRows deletes the inference rows created before now less Retention, pruneBatch at a time, and
// returns how many it deleted.
func (s *Scraper) pruneRows(ctx context.Context) (int64, error) {
	cutoff := time.Now().Add(-s.Retention)
	var total int64
	for {
		deleteCtx, cancel := context.WithTimeout(ctx, queryTimeout)
		res, err := s.db.ExecContext(deleteCtx, `
			DELETE FROM training_performance WHERE id IN (
				SELECT id FROM training_performance
				WHERE data_source = 'inference' AND created_at < $1
				LIMIT $2)`, cutoff, pruneBatch)
		cancel()
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < pruneBatch {
			return total, nil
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
// carry none (a pod already annotated is taken once). A failed query keeps the targets as they are. A
// framework without metric mappings, unless its plan names the metrics, gives no target.
func (s *Scraper) SyncTargetsFromDB(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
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
			annotated[r.instanceID] = true
		}
		for _, r := range fromIntent {
			if !annotated[r.instanceID] {
				rows = append(rows, r)
			}
		}
	}

	sort.SliceStable(rows, func(i, j int) bool { return rows[i].instanceID < rows[j].instanceID })
	roleIPs := map[string]map[string]string{}
	for _, r := range rows {
		role := servingRole(r.instanceCommand)
		if role == "" || r.instanceIP == "" {
			continue
		}
		if roleIPs[r.workloadUID] == nil {
			roleIPs[r.workloadUID] = map[string]string{}
		}
		if _, ok := roleIPs[r.workloadUID][role]; !ok {
			roleIPs[r.workloadUID][role] = r.instanceIP
		}
	}

	var plans []frameworkPlan
	next := make(map[string]*Target)
	for _, r := range rows {
		intent := r.intent
		framework := Framework(strings.ToLower(intent.Inference.ServingFramework))
		if intent.Collection != nil {
			plans = append(plans, frameworkPlan{framework, intent.Collection})
		}
		for index, collection := range metricCollections(&intent, framework) {
			if len(getMappings(framework)) == 0 && len(collection.Names) == 0 {
				klog.V(1).Infof("Inference: workload %s serves with %q, which has no metric mappings; not scraped",
					r.workloadUID, framework)
				continue
			}
			path := collection.Path
			if path == "" {
				path = "/metrics"
			}
			metricsURL, err := collectionURL(collection.Scheme, collection.Host, collection.Port, path, r.instanceIP, nil)
			if err != nil {
				klog.V(1).Infof("Inference: workload %s, pod %s: %v; not scraped", r.workloadUID, r.instanceName, err)
				continue
			}
			target := &Target{
				WorkloadUID: r.workloadUID,
				InstanceID:  r.instanceID + ":" + strconv.Itoa(index),
				Framework:   framework,
				MetricsURL:  metricsURL,
				MetricNames: collection.Names,
				PodIP:       r.instanceIP,
				RoleIPs:     roleIPs[r.workloadUID],
				Labels: map[string]string{
					"workload_name": r.workloadName,
					"namespace":     r.namespace,
					"instance_name": r.instanceName,
					"role":          servingRole(r.instanceCommand),
				},
			}
			target.Discovery = plannedDiscovery(&intent, framework)
			next[targetKey(target)] = target
		}
	}
	s.syncLogPatterns(ctx, plans)
	assignSerials(next)
	s.mu.Lock()
	s.targets = next
	s.mu.Unlock()
	s.pruneCumulative(next)
	pruneExportedMetrics(next)
	klog.V(2).Infof("Inference: reconciled %d scrape targets", len(next))
}

// collectionURL is where a collection is read. An intent's plan is derived from what the workload's owner
// controls (its command line, its files), so the host is the pod's IP, or one of others, the addresses of
// its workload's pods, and never a name, which the owner could point anywhere (an ExternalName Service, a
// Service without selector); the scheme is http or https, and the path starts at the root.
func collectionURL(scheme, host string, port int, path, podIP string, others map[string]string) (string, error) {
	if scheme == "" {
		scheme = "http"
	}
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("scheme %q is not http or https", scheme)
	}
	if host == "" {
		host = podIP
	} else if known, ok := allowedHost(host, podIP, others); ok {
		host = known
	} else {
		return "", fmt.Errorf("host %q is not the address of a pod of the workload", host)
	}
	if host == "" || port <= 0 || port > 65535 {
		return "", fmt.Errorf("host or port missing")
	}
	if !strings.HasPrefix(path, "/") {
		return "", fmt.Errorf("path %q does not start with /", path)
	}
	u := url.URL{Scheme: scheme, Host: net.JoinHostPort(host, strconv.Itoa(port))}
	ref, err := url.Parse(path)
	if err != nil || ref.Scheme != "" || ref.Host != "" {
		return "", fmt.Errorf("path %q is not a path", path)
	}
	u.Path, u.RawQuery = ref.Path, ref.RawQuery
	return u.String(), nil
}

// allowedHost tells whether a host a plan names is the pod's address or one of others, compared as
// addresses, so an IPv6 address in brackets or not in its shortest form is the same address; it returns
// the address as the pod's record has it.
func allowedHost(host, podIP string, others map[string]string) (string, bool) {
	addr, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"))
	if err != nil {
		return "", false
	}
	candidates := make([]string, 0, len(others)+1)
	candidates = append(candidates, podIP)
	for _, ip := range others {
		candidates = append(candidates, ip)
	}
	for _, ip := range candidates {
		if known, err := netip.ParseAddr(ip); err == nil && known.Unmap() == addr.Unmap() {
			return ip, true
		}
	}
	return "", false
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

// intentTargets returns the running pods of the root inference workloads Robust's intent analysis found,
// confirmed or still analyzing; it records the intent of root workloads only. Of the result it reads the
// category, the serving detail and the collection plan.
func (s *Scraper) intentTargets(ctx context.Context) ([]targetRow, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT w.uid, COALESCE(w.name, ''), COALESCE(w.namespace, ''),
		       wi.instance_id, COALESCE(wi.ip, ''),
		       jsonb_build_object('category', intent.result->'category',
		                          'inference', intent.result->'inference',
		                          'collection', intent.result->'collection'),
		       COALESCE(wi.name, ''), COALESCE(wi.command, '')
		FROM workload w
		JOIN workload_intent intent ON intent.workload_id = w.uid
		JOIN workload_instance_reference ref ON ref.workload_uid = w.uid
		JOIN workload_instances wi
		  ON wi.infra_type = ref.infra_type AND wi.instance_id = ref.instance_id
		WHERE w.deleted_at IS NULL
		  AND w.uid = COALESCE(NULLIF(w.root_uid, ''), w.uid)
		  AND wi.state = 'RUNNING'
		  AND intent.status IN ('confirmed', 'analyzing')
		  AND intent.result->>'category' IN ($1, $2)
		  AND jsonb_typeof(intent.result->'inference') = 'object'`, string(CategoryInference), string(CategoryServing))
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

// scrapeTarget reads a target, serves what it read on /metrics whether or not the database takes it, and
// stores it.
func (s *Scraper) scrapeTarget(ctx context.Context, t *Target) {
	scrapeCtx, cancel := context.WithTimeout(ctx, s.scrapeTimeout)
	defer cancel()

	transformed := map[string]any{}
	scraped := false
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
			} else {
				scraped = true
			}
		}
	}

	s.applyDiscovery(scrapeCtx, t, transformed)
	exportMetrics(t, transformed, scraped)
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
		klog.V(2).Infof("Inference: stored %d metrics for workload=%s", len(transformed), t.WorkloadUID)
	}
}

// readMetrics puts the unified metrics of a target's answer into transformed: an answer of status
// 2xx, of at most maxScrapeBytes, of which only the mapped metrics are parsed; a value that is not finite
// (NaN, ±Inf), which JSON cannot hold, is left out alone.
func (s *Scraper) readMetrics(resp *http.Response, t *Target, transformed map[string]any) error {
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	body, err := readLimited(resp.Body, maxScrapeBytes)
	if err != nil {
		return err
	}
	mappings := targetMappings(t.Framework, t.MetricNames)
	selected, err := selectMappedLines(body, mappings)
	if err != nil {
		return err
	}
	families, err := parsePrometheusMetrics(bytes.NewReader(selected))
	if err != nil {
		return fmt.Errorf("parse: %w", err)
	}
	key := targetKey(t)
	values, next := transformFamilies(families, mappings, s.previousCumulative(key))
	s.rememberCumulative(key, next)
	for name, value := range values {
		if f, ok := value.(float64); ok && (math.IsNaN(f) || math.IsInf(f, 0)) {
			continue
		}
		transformed[name] = value
	}
	return nil
}

func (s *Scraper) previousCumulative(key string) map[string]cumulativePair {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.cumulative[key]
}

func (s *Scraper) rememberCumulative(key string, next map[string]cumulativePair) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.cumulative == nil {
		s.cumulative = make(map[string]map[string]cumulativePair)
	}
	s.cumulative[key] = next
}

func (s *Scraper) pruneCumulative(active map[string]*Target) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	for key := range s.cumulative {
		if _, ok := active[key]; !ok {
			delete(s.cumulative, key)
		}
	}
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

// fetchDiscovery reads a discovery, from the hosts collectionURL allows.
func (s *Scraper) fetchDiscovery(ctx context.Context, t *Target, discovery DiscoveryCollection) ([]byte, error) {
	path := discovery.Path
	if path == "" {
		path = "/v1/workers"
	}
	podIP := t.PodIP
	if podIP == "" {
		if parsed, err := url.Parse(t.MetricsURL); err == nil {
			podIP = parsed.Hostname()
		}
	}
	host, err := discoveryHost(t, discovery)
	if err != nil {
		return nil, err
	}
	discoveryURL, err := collectionURL(discovery.Scheme, host, discovery.Port, path, podIP, t.RoleIPs)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "GET", discoveryURL, nil)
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

// discoveryHost is where a discovery is read: the pod of its role in the workload when it names one,
// otherwise the host it gives, or the target's own pod ("" for collectionURL). A role no running pod of
// the workload has gives no host. The host a plan gives for a role (a Service name) is not used: the
// pod behind it is asked directly.
func discoveryHost(t *Target, discovery DiscoveryCollection) (string, error) {
	if discovery.Role != "" {
		if ip := t.RoleIPs[discovery.Role]; ip != "" {
			return ip, nil
		}
		return "", fmt.Errorf("no running pod of role %q in the workload", discovery.Role)
	}
	return discovery.Host, nil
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
		// The router pod is asked on 8000, the port Robust's plan gave its role0 Service; a plan's
		// discovery sets another.
		return []DiscoveryCollection{{
			Kind:      DiscoveryKindPDWorkers,
			Role:      "router",
			RunOnRole: "prefill",
			Scheme:    "http",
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

// frameworkPlan is the collection plan of an intent and the framework it serves with.
type frameworkPlan struct {
	framework Framework
	plan      *CollectionPlan
}

// syncLogPatterns adds the log patterns of the sync's plans, each once. One already in the table is left
// as it is: an operator may have disabled it, and its updated_at stays.
func (s *Scraper) syncLogPatterns(ctx context.Context, plans []frameworkPlan) {
	seen := map[string]bool{}
	for _, p := range plans {
		for _, collection := range p.plan.Logs {
			for _, pattern := range collection.Patterns {
				if pattern.Name == "" || pattern.Match == "" || seen[pattern.Match] {
					continue
				}
				seen[pattern.Match] = true
				subtype := "inference_" + strings.ReplaceAll(strings.ToLower(pattern.Name), "-", "_")
				if _, err := s.db.ExecContext(ctx, `
					INSERT INTO training_log_pattern
						(name, pattern, pattern_type, event_subtype, framework, priority, confidence, source)
					VALUES ($1, $2, 'training_event', $3, $4, 15, 0.95, 'inference-intent')
					ON CONFLICT (pattern_type, pattern) DO NOTHING`,
					pattern.Name, pattern.Match, subtype, string(p.framework)); err != nil {
					klog.V(1).Infof("Inference: sync log pattern %s failed: %v", pattern.Name, err)
				}
			}
		}
	}
}

func parsePrometheusMetrics(r io.Reader) (map[string]*dto.MetricFamily, error) {
	parser := expfmt.NewTextParser(model.UTF8Validation)
	return parser.TextToMetricFamilies(r)
}

// targetMappings are a target's mappings: the names its plan gives first, longest first so that of
// two prefixes the more specific one wins every time, then its framework's. An empty name, a prefix of
// every metric, is left out.
func targetMappings(fw Framework, names map[string]string) []MetricMapping {
	planned := make([]MetricMapping, 0, len(names))
	for source, unified := range names {
		if source == "" || unified == "" {
			continue
		}
		planned = append(planned, MetricMapping{SourcePrefix: source, UnifiedName: unified})
	}
	sort.Slice(planned, func(i, j int) bool {
		a, b := planned[i].SourcePrefix, planned[j].SourcePrefix
		if len(a) != len(b) {
			return len(a) > len(b)
		}
		return a < b
	})
	return append(planned, getMappings(fw)...)
}

// selectMappedLines keeps the lines of an answer the mappings read: the samples of the metrics whose name
// has a mapped prefix (or is a counter a mapping divides by), with their # TYPE and # HELP lines. It fails
// past maxScrapeNames names or maxScrapeLines lines.
func selectMappedLines(body []byte, mappings []MetricMapping) ([]byte, error) {
	var out bytes.Buffer
	names := map[string]struct{}{}
	lines := 0
	for len(body) > 0 {
		line := body
		if i := bytes.IndexByte(body, '\n'); i >= 0 {
			line, body = body[:i], body[i+1:]
		} else {
			body = nil
		}
		name := metricNameOf(line)
		if name == "" || !selected(name, mappings) {
			continue
		}
		if _, ok := names[name]; !ok {
			if len(names) == maxScrapeNames {
				return nil, fmt.Errorf("more than %d mapped metric names", maxScrapeNames)
			}
			names[name] = struct{}{}
		}
		if lines++; lines > maxScrapeLines {
			return nil, fmt.Errorf("more than %d mapped lines", maxScrapeLines)
		}
		out.Write(line)
		out.WriteByte('\n')
	}
	return out.Bytes(), nil
}

// metricNameOf is the metric a line of the text format is about: a sample's name, or the name a # TYPE or
// # HELP line describes; other comments and blank lines have none.
func metricNameOf(line []byte) string {
	line = bytes.TrimLeft(line, " \t")
	if len(line) == 0 {
		return ""
	}
	if line[0] == '#' {
		fields := strings.Fields(string(line[1:]))
		if len(fields) >= 2 && (fields[0] == "TYPE" || fields[0] == "HELP") {
			return fields[1]
		}
		return ""
	}
	if end := bytes.IndexAny(line, "{ \t"); end >= 0 {
		line = line[:end]
	}
	return string(line)
}

func selected(name string, mappings []MetricMapping) bool {
	for _, m := range mappings {
		if strings.HasPrefix(name, m.SourcePrefix) || (m.Per != "" && strings.HasPrefix(name, m.Per)) {
			return true
		}
	}
	return false
}

// familyTotal is a family's samples taken together: the value of gauges and counters, added up or the
// largest, or the sum and count of histograms and summaries, added up.
type familyTotal struct {
	value, sum, count float64
	distribution      bool
	samples           int
}

func addUp(family *dto.MetricFamily, largest bool) (familyTotal, bool) {
	var t familyTotal
	if family == nil {
		return t, false
	}
	finite := func(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
	for _, m := range family.GetMetric() {
		var v float64
		switch family.GetType() {
		case dto.MetricType_GAUGE:
			v = m.GetGauge().GetValue()
		case dto.MetricType_COUNTER:
			v = m.GetCounter().GetValue()
		case dto.MetricType_UNTYPED:
			v = m.GetUntyped().GetValue()
		case dto.MetricType_HISTOGRAM, dto.MetricType_SUMMARY:
			sum, count := m.GetHistogram().GetSampleSum(), float64(m.GetHistogram().GetSampleCount())
			if family.GetType() == dto.MetricType_SUMMARY {
				sum, count = m.GetSummary().GetSampleSum(), float64(m.GetSummary().GetSampleCount())
			}
			if !finite(sum) {
				continue
			}
			t.distribution = true
			t.sum += sum
			t.count += count
			t.samples++
			continue
		default:
			continue
		}
		if !finite(v) {
			continue
		}
		if largest {
			if t.samples == 0 || v > t.value {
				t.value = v
			}
		} else {
			t.value += v
		}
		t.samples++
	}
	return t, t.samples > 0
}

// intervalMean is the mean over the interval since the previous answer: the increase of the sum over that
// of the count. On the first answer, or after a counter reset (a restart), it is the mean since the start;
// with no increase of the count (nothing served) there is none.
func intervalMean(prev cumulativePair, hadPrev bool, now cumulativePair) (float64, bool) {
	if hadPrev && now.count >= prev.count && now.sum >= prev.sum {
		if now.count == prev.count {
			return 0, false
		}
		return (now.sum - prev.sum) / (now.count - prev.count), true
	}
	if now.count <= 0 {
		return 0, false
	}
	return now.sum / now.count, true
}

// transformFamilies applies the mappings to an answer's families, the first mapping with a matching prefix
// for each, in name order. It returns the unified values and the cumulative pairs the next answer's
// interval means are taken against: this answer's, and the previous ones of the families it left out or
// gave no usable value of.
func transformFamilies(families map[string]*dto.MetricFamily, mappings []MetricMapping,
	prev map[string]cumulativePair) (map[string]any, map[string]cumulativePair) {
	names := make([]string, 0, len(families))
	for name := range families {
		names = append(names, name)
	}
	sort.Strings(names)

	result := make(map[string]any)
	next := make(map[string]cumulativePair, len(prev))
	for name, pair := range prev {
		next[name] = pair
	}
	for _, name := range names {
		m := findMapping(name, mappings)
		if m == nil {
			continue
		}
		total, ok := addUp(families[name], m.Max)
		if !ok {
			continue
		}
		value := total.value
		switch {
		case total.distribution:
			now := cumulativePair{total.sum, total.count}
			next[name] = now
			p, had := prev[name]
			if value, ok = intervalMean(p, had, now); !ok {
				continue
			}
		case m.Per != "":
			per, ok := addUp(families[m.Per], false)
			if !ok {
				continue
			}
			now := cumulativePair{total.value, per.value}
			next[name] = now
			p, had := prev[name]
			if value, ok = intervalMean(p, had, now); !ok {
				continue
			}
		}

		switch m.Transform {
		case "divide_by_100":
			value /= 100.0
		case "divide_by_1000":
			value /= 1000.0
		case "microseconds_to_seconds":
			value /= 1_000_000.0
		case "milliseconds_to_seconds":
			value /= 1000.0
		}
		result[m.UnifiedName] = value
	}
	return result, next
}

// exportMetrics replaces what /metrics serves of a target with values, and moves its last-scrape timestamp
// when its metrics were read (scraped). A target whose /metrics stops answering keeps that timestamp, the
// time it last answered, and what its PD discovery still reads (the inference_pd_* values, state of the
// workload rather than of the pod), or nothing else when the discovery fails too.
func exportMetrics(target *Target, values map[string]any, scraped bool) {
	exportedMetrics.Lock()
	defer exportedMetrics.Unlock()
	key := targetKey(target)
	for name, samples := range exportedMetrics.values {
		if name == lastScrapeMetric {
			continue
		}
		delete(samples, key)
		if len(samples) == 0 {
			delete(exportedMetrics.values, name)
		}
	}
	for name, raw := range values {
		value, ok := raw.(float64)
		if ok {
			if exportedMetrics.values[name] == nil {
				exportedMetrics.values[name] = make(map[string]exportedSample)
			}
			exportedMetrics.values[name][key] = exportedSample{target: target, value: value}
		}
	}
	if !scraped {
		return
	}
	if exportedMetrics.values[lastScrapeMetric] == nil {
		exportedMetrics.values[lastScrapeMetric] = make(map[string]exportedSample)
	}
	exportedMetrics.values[lastScrapeMetric][key] = exportedSample{target: target, value: float64(time.Now().Unix())}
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

// labelEscaper escapes a label value as the text exposition format does.
var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

// MetricsHandler exposes normalized inference metrics in Prometheus text format: the *_total series as
// counters (the sums of the targets' counters), the others as gauges.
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
			kind := "gauge"
			if strings.HasSuffix(name, "_total") {
				kind = "counter"
			}
			fmt.Fprintf(w, "# HELP %s Normalized inference metric collected from the serving workload.\n", name)
			fmt.Fprintf(w, "# TYPE %s %s\n", name, kind)
			keys := make([]string, 0, len(exportedMetrics.values[name]))
			for key := range exportedMetrics.values[name] {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				sample := exportedMetrics.values[name][key]
				target := sample.target
				fmt.Fprintf(w,
					"%s{workload_uid=\"%s\",workload_name=\"%s\",namespace=\"%s\",framework=\"%s\",instance=\"%s\",instance_name=\"%s\",role=\"%s\"} %g\n",
					name, labelEscaper.Replace(target.WorkloadUID), labelEscaper.Replace(target.Labels["workload_name"]),
					labelEscaper.Replace(target.Labels["namespace"]), labelEscaper.Replace(string(target.Framework)),
					labelEscaper.Replace(target.InstanceID), labelEscaper.Replace(target.Labels["instance_name"]),
					labelEscaper.Replace(target.Labels["role"]), sample.value)
			}
		}
	})
}

func findMapping(sourceName string, mappings []MetricMapping) *MetricMapping {
	for i := range mappings {
		if strings.HasPrefix(sourceName, mappings[i].SourcePrefix) {
			return &mappings[i]
		}
	}
	return nil
}

// getMappings is a framework's mappings. The KV cache usages are fractions of 1 (vLLM's
// gpu_cache_usage_perc and kv_cache_usage_perc too, despite their names), the largest of the engines
// taken; Triton's durations are
// cumulative microseconds, divided by its successful requests over the interval.
func getMappings(fw Framework) []MetricMapping {
	switch fw {
	case FrameworkVLLM:
		return []MetricMapping{
			{SourcePrefix: "vllm:time_to_first_token_seconds", UnifiedName: "inference_time_to_first_token_seconds"},
			{SourcePrefix: "vllm:time_per_output_token_seconds", UnifiedName: "inference_time_per_output_token_seconds"},
			{SourcePrefix: "vllm:generation_tokens_total", UnifiedName: "inference_tokens_generated_total"},
			{SourcePrefix: "vllm:prompt_tokens_total", UnifiedName: "inference_prompt_tokens_total"},
			{SourcePrefix: "vllm:e2e_request_latency_seconds", UnifiedName: "inference_request_latency_seconds"},
			{SourcePrefix: "vllm:num_requests_running", UnifiedName: "inference_batch_size"},
			{SourcePrefix: "vllm:num_requests_waiting", UnifiedName: "inference_queue_depth"},
			{SourcePrefix: "vllm:gpu_cache_usage_perc", UnifiedName: "inference_kv_cache_utilization", Max: true},
			{SourcePrefix: "vllm:kv_cache_usage_perc", UnifiedName: "inference_kv_cache_utilization", Max: true},
		}
	case FrameworkTGI:
		return []MetricMapping{
			{SourcePrefix: "tgi_request_duration_seconds", UnifiedName: "inference_request_latency_seconds"},
			{SourcePrefix: "tgi_request_count", UnifiedName: "inference_requests_total"},
			{SourcePrefix: "tgi_queue_size", UnifiedName: "inference_queue_depth"},
			{SourcePrefix: "tgi_batch_current_size", UnifiedName: "inference_batch_size"},
			{SourcePrefix: "tgi_request_generated_tokens_total", UnifiedName: "inference_tokens_generated_total"},
			{SourcePrefix: "tgi_time_per_token_seconds", UnifiedName: "inference_time_per_output_token_seconds"},
		}
	case FrameworkTriton:
		return []MetricMapping{
			{SourcePrefix: "nv_inference_request_duration_us", UnifiedName: "inference_request_latency_seconds",
				Transform: "microseconds_to_seconds", Per: "nv_inference_request_success"},
			{SourcePrefix: "nv_inference_request_success", UnifiedName: "inference_requests_success_total"},
			{SourcePrefix: "nv_inference_request_failure", UnifiedName: "inference_requests_failure_total"},
			{SourcePrefix: "nv_inference_queue_duration_us", UnifiedName: "inference_queue_latency_seconds",
				Transform: "microseconds_to_seconds", Per: "nv_inference_request_success"},
			{SourcePrefix: "nv_inference_pending_request_count", UnifiedName: "inference_queue_depth"},
			{SourcePrefix: "nv_gpu_memory_used_bytes", UnifiedName: "inference_gpu_memory_bytes"},
		}
	case FrameworkSGLang, FrameworkInfera:
		return []MetricMapping{
			{SourcePrefix: "sglang:num_running_reqs", UnifiedName: "inference_batch_size"},
			{SourcePrefix: "sglang:num_queue_reqs", UnifiedName: "inference_queue_depth"},
			{SourcePrefix: "sglang:token_usage", UnifiedName: "inference_kv_cache_utilization", Max: true},
			{SourcePrefix: "sglang:prompt_tokens_total", UnifiedName: "inference_prompt_tokens_total"},
			{SourcePrefix: "sglang:generation_tokens_total", UnifiedName: "inference_tokens_generated_total"},
			{SourcePrefix: "sglang:e2e_request_latency_seconds", UnifiedName: "inference_request_latency_seconds"},
		}
	case FrameworkTRTLLM:
		return []MetricMapping{
			{SourcePrefix: "trtllm_request_queue_size", UnifiedName: "inference_queue_depth"},
			{SourcePrefix: "trtllm_request_latency_seconds", UnifiedName: "inference_request_latency_seconds"},
			{SourcePrefix: "trtllm_request_success_total", UnifiedName: "inference_requests_success_total"},
			{SourcePrefix: "trtllm_request_failure_total", UnifiedName: "inference_requests_failure_total"},
			{SourcePrefix: "trtllm_kv_cache_utilization", UnifiedName: "inference_kv_cache_utilization", Max: true},
		}
	}
	return nil
}
