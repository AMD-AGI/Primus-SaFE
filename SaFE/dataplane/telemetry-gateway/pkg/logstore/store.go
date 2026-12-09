/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package logstore receives pre-built log documents and writes them to
// OpenSearch. It serves POST /api/v1/logs/store, the path for senders that
// cannot rely on Fluent-bit (for example a puller that follows the kubelet log
// API of Autopilot nodes) and still want their lines in the node-YYYY.MM.DD
// indices that robust-api POST /api/v1/logs/raw reads.
//
// Unlike POST /api/v1/logs, this route answers after OpenSearch has accepted
// the documents. A sender that gets anything but 200 retries the batch.
//
// Request: bearer-authenticated NDJSON, one envelope per line:
//
//	{"_id":"<sender id>","doc":{...}}
//
// _id is the OpenSearch document id. It is chosen by the sender, so a retried
// batch overwrites its own documents instead of duplicating them. doc is
// stored as sent and must have the shape of SaFE's OpenSearchLogDoc:
// "@timestamp" (RFC3339), "message", optional "stream", and a "kubernetes"
// object with pod_name, namespace_name, pod_id, host, container_name and
// labels, where label keys have dots replaced by "_". The label
// primus-safe_workload_id is required. A line that does not meet this rejects
// the whole request with 400 and the line number; nothing is written.
//
// Each document goes to <prefix>-YYYY.MM.DD, the UTC day of its @timestamp.
// There is no age window, so a sender replaying a buffer after a long outage
// is not refused for good.
//
// Status codes: 200 written ({"indexed":N}), 400 invalid body, 401 bad token,
// 413 body over the cap, 422 a document refused for a non-retryable reason
// (the other documents were written), 429 too many bulks in flight (Retry-After
// set), 502 the bulk failed as a whole for a non-retryable reason (OpenSearch
// refused the request, or its answer could not be read), 503 OpenSearch
// unreachable, timed out, or answered 429/5xx. A sender may drop a batch on 422
// and must retry it on 502: nothing of it may have been written.
package logstore

import (
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/logs"
)

const (
	// Route is the path the store is served on.
	Route = "/api/v1/logs/store"

	defaultIndexPrefix  = "node"
	defaultMaxBodyBytes = 8 << 20
	defaultMaxInFlight  = 4
	defaultBulkTimeout  = 30 * time.Second

	// workloadIDLabel is SaFE's workload id label with dots replaced by "_".
	workloadIDLabel = "primus-safe_workload_id"
	maxIDBytes      = 512 // OpenSearch's limit for a document id
	retryAfter      = "5"
)

// Options configure the store. Zero values of the limits take the defaults.
type Options struct {
	Enabled      bool
	URL          string
	Username     string
	Password     string
	Token        string
	IndexPrefix  string
	MaxBodyBytes int64
	MaxInFlight  int
	BulkTimeout  time.Duration
	// InsecureSkipVerify accepts any OpenSearch certificate, for clusters
	// whose OpenSearch serves a self-signed one.
	InsecureSkipVerify bool
}

// OfferFunc receives the entries of a stored batch after the bulk succeeded.
// It must not block.
type OfferFunc func(entries []logs.LogEntry) bool

// Handler writes posted documents to OpenSearch.
type Handler struct {
	opts   Options
	client *http.Client
	sem    chan struct{}
	offer  OfferFunc
}

// New builds a handler. offer may be nil.
func New(opts Options, offer OfferFunc) *Handler {
	if opts.IndexPrefix == "" {
		opts.IndexPrefix = defaultIndexPrefix
	}
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = defaultMaxBodyBytes
	}
	if opts.MaxInFlight <= 0 {
		opts.MaxInFlight = defaultMaxInFlight
	}
	if opts.BulkTimeout <= 0 {
		opts.BulkTimeout = defaultBulkTimeout
	}
	opts.URL = strings.TrimRight(strings.TrimSpace(opts.URL), "/")
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if opts.InsecureSkipVerify {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return &Handler{
		opts:   opts,
		client: &http.Client{Transport: tr},
		sem:    make(chan struct{}, opts.MaxInFlight),
		offer:  offer,
	}
}

// Register serves the store on router when it is enabled, has a token and has
// an OpenSearch url, and reports whether it did. It logs one line either way.
func Register(router gin.IRouter, opts Options, offer OfferFunc) bool {
	hasToken := opts.Token != ""
	hasURL := strings.TrimSpace(opts.URL) != ""
	if !opts.Enabled || !hasToken || !hasURL {
		klog.Infof("Logs store route off: enabled=%t token_set=%t opensearch_url_set=%t", opts.Enabled, hasToken, hasURL)
		return false
	}
	h := New(opts, offer)
	router.POST(Route, gin.WrapF(h.HandleStore))
	klog.Infof("Logs store route on: %s index_prefix=%s max_in_flight=%d offer_to_sinks=%t insecure_skip_verify=%t",
		Route, h.opts.IndexPrefix, h.opts.MaxInFlight, offer != nil, h.opts.InsecureSkipVerify)
	return true
}

// envelope is one request line.
type envelope struct {
	ID  string          `json:"_id"`
	Doc json.RawMessage `json:"doc"`
}

// docFields are the parts of a doc the store reads; the doc is written as sent.
type docFields struct {
	Timestamp  string `json:"@timestamp"`
	Message    string `json:"message"`
	Stream     string `json:"stream"`
	Kubernetes struct {
		PodName       string            `json:"pod_name"`
		NamespaceName string            `json:"namespace_name"`
		PodID         string            `json:"pod_id"`
		Host          string            `json:"host"`
		ContainerName string            `json:"container_name"`
		Labels        map[string]string `json:"labels"`
	} `json:"kubernetes"`
}

type bulkAction struct {
	Index struct {
		Index string `json:"_index"`
		ID    string `json:"_id"`
	} `json:"index"`
}

// parse builds the _bulk body and the entries to offer; errors name the line.
func (h *Handler) parse(body []byte) (*bytes.Buffer, []logs.LogEntry, error) {
	var bulk bytes.Buffer
	enc := json.NewEncoder(&bulk)
	var entries []logs.LogEntry
	for i, line := range bytes.Split(body, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		n := i + 1
		var env envelope
		if err := json.Unmarshal(line, &env); err != nil {
			return nil, nil, fmt.Errorf("line %d: %v", n, err)
		}
		if env.ID == "" || len(env.ID) > maxIDBytes {
			return nil, nil, fmt.Errorf("line %d: _id must be 1 to %d bytes", n, maxIDBytes)
		}
		var d docFields
		if err := json.Unmarshal(env.Doc, &d); err != nil {
			return nil, nil, fmt.Errorf("line %d: doc: %v", n, err)
		}
		ts, err := time.Parse(time.RFC3339, d.Timestamp)
		if err != nil {
			return nil, nil, fmt.Errorf("line %d: @timestamp is not RFC3339", n)
		}
		if d.Message == "" {
			return nil, nil, fmt.Errorf("line %d: message is missing", n)
		}
		if d.Kubernetes.Labels[workloadIDLabel] == "" {
			return nil, nil, fmt.Errorf("line %d: kubernetes.labels.%s is missing", n, workloadIDLabel)
		}

		var act bulkAction
		act.Index.Index = h.opts.IndexPrefix + "-" + ts.UTC().Format("2006.01.02")
		act.Index.ID = env.ID
		_ = enc.Encode(act) // cannot fail for two strings
		bulk.Write(env.Doc)
		bulk.WriteByte('\n')

		if h.offer != nil {
			entries = append(entries, logs.LogEntry{
				Time:    ts,
				Stream:  d.Stream,
				Message: d.Message,
				Kubernetes: &logs.K8sLogFields{
					PodName:       d.Kubernetes.PodName,
					NamespaceName: d.Kubernetes.NamespaceName,
					PodID:         d.Kubernetes.PodID,
					Host:          d.Kubernetes.Host,
					ContainerName: d.Kubernetes.ContainerName,
				},
			})
		}
	}
	if bulk.Len() == 0 {
		return nil, nil, errors.New("no documents in body")
	}
	return &bulk, entries, nil
}

// HandleStore serves POST /api/v1/logs/store.
func (h *Handler) HandleStore(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	// Taken before the body is read, so the memory a burst can hold is
	// MaxInFlight bodies and not however many senders connect.
	select {
	case h.sem <- struct{}{}:
		defer func() { <-h.sem }()
	default:
		klog.V(1).Info("logs store: too many bulks in flight")
		w.Header().Set("Retry-After", retryAfter)
		http.Error(w, "too many bulks in flight", http.StatusTooManyRequests)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, h.opts.MaxBodyBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}

	bulk, entries, err := h.parse(body)
	if err != nil {
		klog.V(1).Infof("logs store: rejected request: %v", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	count := bytes.Count(bulk.Bytes(), []byte("\n")) / 2
	if status, msg := h.writeBulk(r.Context(), bulk); status != http.StatusOK {
		klog.Warningf("logs store: bulk of %d docs failed: %s", count, msg)
		if status == http.StatusServiceUnavailable {
			w.Header().Set("Retry-After", retryAfter)
		}
		http.Error(w, msg, status)
		return
	}
	klog.V(2).Infof("logs store: indexed %d docs", count)

	// Not waited for: the offer drops and counts when the worker is busy.
	if h.offer != nil {
		h.offer(entries)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, `{"indexed":%d}`, count)
}

func (h *Handler) authorized(r *http.Request) bool {
	const prefix = "Bearer "
	auth := r.Header.Get("Authorization")
	if len(auth) < len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(strings.TrimSpace(auth[len(prefix):])), []byte(h.opts.Token)) == 1
}

// bulkResponse is the part of the _bulk answer that tells whether it worked.
type bulkResponse struct {
	Errors bool `json:"errors"`
	Items  []map[string]struct {
		Status int `json:"status"`
		Error  *struct {
			Type   string `json:"type"`
			Reason string `json:"reason"`
		} `json:"error"`
	} `json:"items"`
}

// writeBulk sends the bulk and maps what came back to a status for the
// sender. It returns 200 only when OpenSearch reported no error.
func (h *Handler) writeBulk(ctx context.Context, bulk *bytes.Buffer) (int, string) {
	ctx, cancel := context.WithTimeout(ctx, h.opts.BulkTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.opts.URL+"/_bulk", bulk)
	if err != nil {
		return http.StatusBadGateway, "build bulk request: " + err.Error()
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	if h.opts.Username != "" {
		req.SetBasicAuth(h.opts.Username, h.opts.Password)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return http.StatusServiceUnavailable, "opensearch unreachable: " + err.Error()
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return http.StatusServiceUnavailable, "read bulk response: " + err.Error()
	}
	if resp.StatusCode != http.StatusOK {
		msg := fmt.Sprintf("opensearch answered %d", resp.StatusCode)
		if retryable(resp.StatusCode) {
			return http.StatusServiceUnavailable, msg
		}
		return http.StatusBadGateway, msg
	}

	var br bulkResponse
	if err := json.Unmarshal(data, &br); err != nil {
		return http.StatusBadGateway, "parse bulk response: " + err.Error()
	}
	if !br.Errors {
		return http.StatusOK, ""
	}

	// Retryable wins over the first reason: one throttled item is worth a
	// retry of the whole batch, which the ids make safe.
	reason := ""
	for _, item := range br.Items {
		for _, res := range item {
			if res.Status < 300 {
				continue
			}
			if retryable(res.Status) {
				return http.StatusServiceUnavailable, fmt.Sprintf("opensearch item status %d", res.Status)
			}
			if reason == "" {
				reason = fmt.Sprintf("opensearch item status %d", res.Status)
				if res.Error != nil {
					reason += ": " + res.Error.Type + ": " + res.Error.Reason
				}
			}
		}
	}
	if reason == "" {
		reason = "opensearch reported bulk errors"
	}
	return http.StatusUnprocessableEntity, reason
}

func retryable(status int) bool {
	return status == http.StatusTooManyRequests || status >= 500
}
