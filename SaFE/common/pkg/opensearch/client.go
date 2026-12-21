/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package opensearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/robustclient"
)

const (
	IndexDateFormat = "2006.01.02"
)

type SearchClientConfig struct {
	DefaultIndex string
}

// logSearcher is dataplane-api's log search, as dataplaneclient.Client sends it.
type logSearcher interface {
	SearchLogs(ctx context.Context, req dataplaneclient.LogSearchRequest) (*dataplaneclient.LogSearchResponse, error)
}

// SearchClient searches one cluster's logs: through the cluster's dataplane-api when it has one, else
// through robust-api's log proxy.
type SearchClient struct {
	SearchClientConfig
	clusterClient *robustclient.ClusterClient
	dataplane     logSearcher
	// searchFunc, when non-nil, overrides SearchByTimeRange. It is only set by
	// test hooks (see testhook.go) and is always nil in production, so it has
	// no effect on the real data-plane request path.
	searchFunc func(sinceTime, untilTime time.Time, index, uri string, body []byte) ([]byte, error)
}

func NewClient(cfg SearchClientConfig, cc *robustclient.ClusterClient) *SearchClient {
	return &SearchClient{
		SearchClientConfig: cfg,
		clusterClient:      cc,
	}
}

// NewDataplaneClient returns a client that searches through dp, a cluster's dataplane-api.
func NewDataplaneClient(cfg SearchClientConfig, dp *dataplaneclient.Client) *SearchClient {
	return &SearchClient{SearchClientConfig: cfg, dataplane: dp}
}

// ThroughDataplane tells whether the client searches through the cluster's dataplane-api, whose failures the
// console is told as the data plane being busy or unavailable, rather than through robust-api.
func (c *SearchClient) ThroughDataplane() bool {
	return c != nil && c.dataplane != nil
}

// indexKinds maps the index prefixes callers search to dataplane-api's kinds of log; any other
// prefix, the default index among them, is the container logs.
var indexKinds = map[string]string{
	"k8s-event-":      dataplaneclient.LogKindEvent,
	"dmesg-":          dataplaneclient.LogKindKernel,
	"service-":        dataplaneclient.LogKindService,
	"process-events-": dataplaneclient.LogKindProcess,
}

func logKind(index string) string {
	if kind, ok := indexKinds[index]; ok {
		return kind
	}
	return dataplaneclient.LogKindContainer
}

type logRawProxyRequest struct {
	URI    string          `json:"uri"`
	Method string          `json:"method"`
	Body   json.RawMessage `json:"body"`
}

type logRawProxyEnvelope struct {
	Meta struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"meta"`
	Data struct {
		StatusCode int             `json:"status_code"`
		Body       json.RawMessage `json:"body"`
	} `json:"data"`
}

func (c *SearchClient) SearchByTimeRange(sinceTime, untilTime time.Time, index, uri string, body []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	return c.SearchByTimeRangeContext(ctx, sinceTime, untilTime, index, uri, body)
}

func (c *SearchClient) SearchByTimeRangeContext(ctx context.Context, sinceTime, untilTime time.Time, index, uri string, body []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.searchFunc != nil {
		return c.searchFunc(sinceTime, untilTime, index, uri, body)
	}
	if index == "" {
		index = c.DefaultIndex
	}
	if c.dataplane != nil {
		return c.searchDataplane(ctx, sinceTime, untilTime, index, uri, body)
	}
	indexPattern, err := c.generateIndexPattern(index, sinceTime, untilTime)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(uri, "/") {
		uri = "/" + uri
	}
	// When the multi-day path enumerates indexes (e.g. node-2026.04.15,
	// node-2026.04.16,...), OpenSearch returns 404 if any one of them is
	// missing. That happens right after a PVC reset or on a fresh cluster
	// where only today's index exists yet. Telling OpenSearch to ignore
	// missing / unavailable indexes makes the query degrade to "return what
	// exists" instead of failing the whole request.
	sep := "?"
	if strings.Contains(uri, "?") {
		sep = "&"
	}
	uri = uri + sep + "ignore_unavailable=true&allow_no_indices=true"
	return c.RequestContext(ctx, indexPattern+uri, "POST", body)
}

// searchDataplane runs body through dataplane-api's log search, over the daily indices of index's
// kind from sinceTime to untilTime, and returns OpenSearch's answer. dataplane-api runs _search
// only, with no URL parameters. dataplane-api puts a timeout in every body, and OpenSearch answers a
// search cut at it, or one with failed shards, with status 200 and the hits it had; that answer is
// returned as a *PartialAnswerError, so no caller takes it for the whole log.
func (c *SearchClient) searchDataplane(ctx context.Context, sinceTime, untilTime time.Time, index, uri string,
	body []byte) ([]byte, error) {
	if path := "/" + strings.TrimPrefix(uri, "/"); path != "/_search" {
		return nil, commonerrors.NewInternalError("dataplane-api runs _search only, not " + uri)
	}
	resp, err := c.dataplane.SearchLogs(ctx, dataplaneclient.LogSearchRequest{
		Kind: logKind(index), Start: sinceTime, End: untilTime, Body: body,
	})
	if err != nil {
		return nil, fmt.Errorf("dataplane-api log search: %w", err)
	}
	if err := checkWholeAnswer(resp.Result); err != nil {
		return nil, fmt.Errorf("dataplane-api log search: %w", err)
	}
	return resp.Result, nil
}

// SearchWindows searches [start, end) one window at a time, in time order, and calls fn with each
// window's answer. body gives the search body of the window [from, to): its query must hold
// @timestamp to that range (gte from, lt to), sort by @timestamp, ask for size documents and track
// the total hits. A window holding more than size documents, whose answer dataplane-api finds too
// large, or whose search OpenSearch cut at its timeout, is split into windows aimed at 4/5 of size
// each, so no document is read twice or left out. A window that cannot be split, one millisecond or
// one whose split would give itself back, is not: fn gets its first size documents, and a too
// large or timed-out answer is an error. An answer with failed shards is an error at once, since a
// smaller window does not mend it. total is the count of [start, end) when the caller has it, else 0.
func (c *SearchClient) SearchWindows(ctx context.Context, start, end time.Time, index string, size, total int,
	body func(from, to time.Time, size int) []byte, fn func(*OpenSearchLogResponse) error) error {
	if size <= 0 || size > MaxDocsPerQuery {
		size = MaxDocsPerQuery
	}
	perWindow := max(size*4/5, 1)
	type window struct{ from, to time.Time }
	var pending []window
	// push queues the windows of [w.from, w.to) split for total documents, the earliest on top; it
	// reports false, queueing nothing, when the split would give w back whole.
	push := func(w window, total int) bool {
		if w.to.Sub(w.from) <= time.Millisecond {
			return false
		}
		parts := total/perWindow + 1
		if total <= 0 {
			parts = 2
		}
		step := (w.to.Sub(w.from) / time.Duration(parts)).Truncate(time.Millisecond)
		if step < time.Millisecond {
			step = time.Millisecond
		}
		var ws []window
		for from := w.from; from.Before(w.to); from = from.Add(step) {
			to := from.Add(step)
			if to.After(w.to) || w.to.Sub(to) < step/2 {
				to = w.to
			}
			ws = append(ws, window{from, to})
			if to.Equal(w.to) {
				break
			}
		}
		if len(ws) < 2 {
			return false
		}
		for i := len(ws) - 1; i >= 0; i-- {
			pending = append(pending, ws[i])
		}
		return true
	}
	whole := window{start, end}
	if total <= size || !push(whole, total) {
		pending = append(pending, whole)
	}
	for len(pending) > 0 {
		w := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		raw, err := c.SearchByTimeRangeContext(ctx, w.from, w.to, index, "/_search", body(w.from, w.to, size))
		if err != nil {
			if (isTooLarge(err) || errors.Is(err, ErrSearchTimedOut)) && push(w, 0) {
				continue
			}
			return err
		}
		resp := &OpenSearchLogResponse{}
		if err := json.Unmarshal(raw, resp); err != nil {
			return fmt.Errorf("decode the search answer: %w", err)
		}
		if err := resp.Incomplete(); err != nil {
			if errors.Is(err, ErrSearchTimedOut) && push(w, 0) {
				continue
			}
			return fmt.Errorf("search %s to %s: %w", w.from.Format(time.RFC3339Nano), w.to.Format(time.RFC3339Nano), err)
		}
		if resp.Hits.Total.Value > size {
			if push(w, resp.Hits.Total.Value) {
				continue
			}
			klog.Warningf("[opensearch] %d documents at %s, more than the %d read", resp.Hits.Total.Value,
				w.from.Format(time.RFC3339Nano), size)
		}
		if err := fn(resp); err != nil {
			return err
		}
	}
	return nil
}

// isTooLarge tells whether dataplane-api refused to pass an answer on for its size.
func isTooLarge(err error) bool {
	var e *dataplaneclient.Error
	return errors.As(err, &e) && e.StatusCode == http.StatusRequestEntityTooLarge
}

func (c *SearchClient) Request(uri, httpMethod string, body []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	return c.RequestContext(ctx, uri, httpMethod, body)
}

func (c *SearchClient) RequestContext(ctx context.Context, uri, httpMethod string, body []byte) ([]byte, error) {
	if c.clusterClient == nil {
		return nil, commonerrors.NewInternalError("opensearch client not initialized")
	}
	if !strings.HasPrefix(uri, "/") {
		uri = "/" + uri
	}

	klog.V(4).Infof("proxying opensearch request via robust-analyzer: %s %s", httpMethod, uri)

	proxyReq := logRawProxyRequest{
		URI:    uri,
		Method: httpMethod,
		Body:   json.RawMessage(body),
	}

	rawResp, err := c.clusterClient.RawPost(ctx, "/api/v1/logs/raw", proxyReq)
	if err != nil {
		return nil, fmt.Errorf("robust-analyzer log proxy failed: %w", err)
	}

	var envelope logRawProxyEnvelope
	if err := json.Unmarshal(rawResp, &envelope); err != nil {
		klog.Error("[opensearch] failed to parse robust-analyzer response")
		return nil, fmt.Errorf("parse robust-analyzer response: %w", err)
	}

	if envelope.Meta.Code != 0 && envelope.Meta.Code != 2000 {
		return nil, fmt.Errorf("robust-analyzer log proxy error %d: %s", envelope.Meta.Code, truncateForLog([]byte(envelope.Meta.Message), 1024))
	}

	if envelope.Data.StatusCode >= 400 {
		return nil, fmt.Errorf("opensearch returned status %d", envelope.Data.StatusCode)
	}

	return []byte(envelope.Data.Body), nil
}

func truncateForLog(b []byte, maxLen int) string {
	if len(b) <= maxLen {
		return string(b)
	}
	return string(b[:maxLen]) + "...(truncated)"
}

// NormalizeLogResponseMessage rewrites a raw `_search` response so every hit
// exposes a non-empty `message` field even when the source document only has
// the legacy `log` field (clusters whose fluent-bit pipeline did not rename
// `log` -> `message`). The function preserves all other fields and tolerates
// arbitrary unknown keys.
//
// It is intentionally tolerant: malformed input is returned as-is so callers
// can hand the original payload back to the requester for diagnosis instead
// of erroring out.
func NormalizeLogResponseMessage(raw []byte) []byte {
	if len(raw) == 0 {
		return raw
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return raw
	}
	hitsRaw, ok := envelope["hits"]
	if !ok {
		return raw
	}
	var hitsLevel map[string]json.RawMessage
	if err := json.Unmarshal(hitsRaw, &hitsLevel); err != nil {
		return raw
	}
	innerRaw, ok := hitsLevel["hits"]
	if !ok {
		return raw
	}
	var hits []map[string]json.RawMessage
	if err := json.Unmarshal(innerRaw, &hits); err != nil {
		return raw
	}

	changed := false
	for i, hit := range hits {
		sourceRaw, ok := hit["_source"]
		if !ok {
			continue
		}
		var source map[string]json.RawMessage
		if err := json.Unmarshal(sourceRaw, &source); err != nil {
			continue
		}
		if !sourceNeedsFallback(source) {
			continue
		}
		logRaw, ok := source["log"]
		if !ok || isEmptyJSONString(logRaw) {
			continue
		}
		source["message"] = logRaw
		patched, err := json.Marshal(source)
		if err != nil {
			continue
		}
		hit["_source"] = patched
		hits[i] = hit
		changed = true
	}
	if !changed {
		return raw
	}

	patchedHits, err := json.Marshal(hits)
	if err != nil {
		return raw
	}
	hitsLevel["hits"] = patchedHits
	patchedHitsLevel, err := json.Marshal(hitsLevel)
	if err != nil {
		return raw
	}
	envelope["hits"] = patchedHitsLevel
	out, err := json.Marshal(envelope)
	if err != nil {
		return raw
	}
	return out
}

func sourceNeedsFallback(source map[string]json.RawMessage) bool {
	msgRaw, ok := source["message"]
	if !ok {
		return true
	}
	return isEmptyJSONString(msgRaw)
}

func isEmptyJSONString(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return true
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return true
	}
	if bytes.Equal(trimmed, []byte(`""`)) {
		return true
	}
	return false
}

func (c *SearchClient) generateIndexPattern(index string, sinceTime, untilTime time.Time) (string, error) {
	if sinceTime.Equal(untilTime) {
		return index + sinceTime.Format(IndexDateFormat), nil
	}

	days := int(untilTime.Sub(sinceTime).Hours() / 24)
	if days >= 30 {
		return index + "*", nil
	}

	sinceTime = sinceTime.Truncate(time.Hour * 24)
	untilTime = untilTime.Truncate(time.Hour * 24)
	result := ""
	currentDate := sinceTime
	for !currentDate.After(untilTime) {
		if result != "" {
			result += ","
		}
		result += index + currentDate.Format(IndexDateFormat)
		currentDate = currentDate.AddDate(0, 0, 1)
	}
	return result, nil
}
