/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package vmclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

func serve(t *testing.T, body string) (*Client, *[]*http.Request) {
	t.Helper()
	var seen []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL), &seen
}

// TestTheQueryIsEscaped covers a difference between the clients this one replaced:
// some escaped the query parameter and some interpolated it raw. PromQL is full of
// characters that end a URL query — `+`, `&`, `#` — so an unescaped one arrives
// truncated, and a truncated query is usually still valid PromQL measuring
// something else.
func TestTheQueryIsEscaped(t *testing.T) {
	c, seen := serve(t, `{"status":"success","data":{"resultType":"matrix","result":[]}}`)

	query := `avg(gpu_utilization{node=~"^(a|b)$"}) + 1`
	if _, err := c.RangeQuery(context.Background(), query,
		time.Unix(1000, 0), time.Unix(2000, 0), 60); err != nil {
		t.Fatalf("RangeQuery: %v", err)
	}

	got := (*seen)[0].URL.Query().Get("query")
	if got != query {
		t.Errorf("query arrived as %q, want %q", got, query)
	}
}

// TestSeriesAndLabelValues reads the two metadata endpoints, whose data is a
// plain array rather than a query result.
func TestSeriesAndLabelValues(t *testing.T) {
	c, seen := serve(t, `{"status":"success","data":[{"__name__":"up","node":"a"}]}`)
	sets, err := c.Series(context.Background(), []string{`up{node="a"}`}, time.Unix(1000, 0), time.Unix(2000, 0))
	if err != nil {
		t.Fatalf("Series: %v", err)
	}
	if len(sets) != 1 || sets[0]["node"] != "a" {
		t.Errorf("series = %v", sets)
	}
	if got := (*seen)[0].URL.Query()["match[]"]; len(got) != 1 || got[0] != `up{node="a"}` {
		t.Errorf("match[] = %v", got)
	}

	c, seen = serve(t, `{"status":"success","data":["a","b"]}`)
	values, err := c.LabelValues(context.Background(), "node", nil, time.Unix(1000, 0), time.Unix(2000, 0))
	if err != nil {
		t.Fatalf("LabelValues: %v", err)
	}
	if !reflect.DeepEqual(values, []string{"a", "b"}) {
		t.Errorf("values = %v", values)
	}
	if p := (*seen)[0].URL.Path; p != "/api/v1/label/node/values" {
		t.Errorf("path = %s", p)
	}
}

// TestOptionParamsGoOnEveryRequest is how a Thanos reader asks for dedup on
// every query without each call remembering to.
func TestOptionParamsGoOnEveryRequest(t *testing.T) {
	var seen []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r)
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
	}))
	t.Cleanup(srv.Close)
	c := NewWithOptions(srv.URL, Options{Params: map[string][]string{"dedup": {"true"}}})
	if _, err := c.InstantSamples(context.Background(), "up", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if got := seen[0].URL.Query().Get("dedup"); got != "true" {
		t.Errorf("dedup = %q", got)
	}
}

// TestAnEmptyRangeIsNotAnError keeps "nothing was scraped" distinguishable from
// "the query failed", which is the distinction a stall signal rests on.
func TestAnEmptyRangeIsNotAnError(t *testing.T) {
	c, _ := serve(t, `{"status":"success","data":{"resultType":"matrix","result":[]}}`)

	points, err := c.RangeQuery(context.Background(), "up", time.Unix(1000, 0), time.Unix(2000, 0), 60)
	if err != nil {
		t.Fatalf("RangeQuery: %v", err)
	}
	if len(points) != 0 {
		t.Errorf("got %d points, want none", len(points))
	}
}

// TestInstantSamplesReportsEveryMatchedSeries is why InstantSamples exists
// alongside InstantQuery: the latter collapses to one scalar and treats an empty
// result as an error, which its existing callers depend on but a caller asking
// "was anything scraped" cannot use.
func TestInstantSamplesReportsEveryMatchedSeries(t *testing.T) {
	c, _ := serve(t, `{"status":"success","data":{"resultType":"vector","result":[
		{"metric":{"node":"a"},"value":[1000,"40"]},
		{"metric":{"node":"b"},"value":[1000,"60"]}]}}`)

	samples, err := c.InstantSamples(context.Background(), "gpu_utilization", time.Time{})
	if err != nil {
		t.Fatalf("InstantSamples: %v", err)
	}
	if len(samples) != 2 {
		t.Fatalf("got %d samples, want 2", len(samples))
	}
	if samples[0].Labels["node"] != "a" || samples[0].Value != 40 {
		t.Errorf("first sample = %+v", samples[0])
	}
}

func TestAnEmptyInstantIsNoSamplesNotAnError(t *testing.T) {
	c, _ := serve(t, `{"status":"success","data":{"resultType":"vector","result":[]}}`)

	samples, err := c.InstantSamples(context.Background(), "up", time.Time{})
	if err != nil {
		t.Fatalf("InstantSamples: %v", err)
	}
	if len(samples) != 0 {
		t.Errorf("got %d samples, want none", len(samples))
	}

	// InstantQuery keeps its older contract, because its callers read the error
	// as "no data".
	if _, err := c.InstantQuery(context.Background(), "up", time.Time{}); err == nil {
		t.Error("InstantQuery returned no error for an empty result")
	}
}

// TestAQueryErrorIsReported covers the envelope: VictoriaMetrics answers a bad
// query with HTTP 200 and status "error", so the status code alone is not enough.
func TestAQueryErrorIsReported(t *testing.T) {
	c, _ := serve(t, `{"status":"error","errorType":"bad_data","error":"unexpected }"}`)

	if _, err := c.RangeQuery(context.Background(), "}", time.Unix(1000, 0), time.Unix(2000, 0), 60); err == nil {
		t.Fatal("a query error was reported as success")
	}
}

// TestNonFiniteSamplesAreDroppedNotKept is the sharpest edge in this file.
//
// Prometheus renders gaps as the string "NaN", and strconv parses it happily. A
// single NaN kept in the series makes every average computed from it NaN, and
// because NaN compares false against any threshold, a caller asking "is
// utilization below 5%" reads a monitoring gap as an idle GPU — the exact false
// diagnosis the metrics capability was shaped to prevent. The rest of the series
// survives, because one bad sample is not a reason to lose a long window.
func TestNonFiniteSamplesAreDroppedNotKept(t *testing.T) {
	c, _ := serve(t, `{"status":"success","data":{"resultType":"matrix","result":[
		{"metric":{},"values":[[1000,"40"],[1060,"NaN"],[1120,"+Inf"],[1180,"-Inf"],[1240,"60"]]}]}}`)

	points, err := c.RangeQuery(context.Background(), "up", time.Unix(1000, 0), time.Unix(2000, 0), 60)
	if err != nil {
		t.Fatalf("RangeQuery: %v", err)
	}
	if len(points) != 2 {
		t.Fatalf("got %d points, want only the two finite ones: %+v", len(points), points)
	}
	if points[0].Value != 40 || points[1].Value != 60 {
		t.Errorf("points = %+v", points)
	}

	// The same rule on the instant path, where a NaN would otherwise be written
	// into a statistics table as if it had been measured.
	c2, _ := serve(t, `{"status":"success","data":{"resultType":"vector","result":[
		{"metric":{"node":"a"},"value":[1000,"NaN"]},
		{"metric":{"node":"b"},"value":[1000,"60"]}]}}`)
	samples, err := c2.InstantSamples(context.Background(), "up", time.Time{})
	if err != nil {
		t.Fatalf("InstantSamples: %v", err)
	}
	if len(samples) != 1 || samples[0].Labels["node"] != "b" {
		t.Errorf("samples = %+v, want only the finite one", samples)
	}
}

// TestANonPositiveTimeoutIsNotUnbounded guards the one behaviour that differed
// across the clients this replaced: one of them used http.DefaultClient, which has
// no timeout at all, so a slow scrape became a stuck caller.
func TestANonPositiveTimeoutIsNotUnbounded(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second} {
		c := NewWithTimeout("http://example.invalid", d)
		if c.client.Timeout != defaultTimeout {
			t.Errorf("timeout %s gave %s, want the default %s", d, c.client.Timeout, defaultTimeout)
		}
	}
}

// TestRangeSeriesKeepsLabels is what makes a per-node breakdown possible without a
// second query shape.
func TestRangeSeriesKeepsLabels(t *testing.T) {
	c, _ := serve(t, `{"status":"success","data":{"resultType":"matrix","result":[
		{"metric":{"node":"a"},"values":[[1000,"40"]]},
		{"metric":{"node":"b"},"values":[[1000,"60"]]}]}}`)

	series, err := c.RangeSeries(context.Background(), "gpu_utilization",
		time.Unix(1000, 0), time.Unix(2000, 0), 60)
	if err != nil {
		t.Fatalf("RangeSeries: %v", err)
	}
	if len(series) != 2 {
		t.Fatalf("got %d series, want 2", len(series))
	}
	if series[1].Labels["node"] != "b" {
		t.Errorf("second series labels = %v", series[1].Labels)
	}
}

// TestRangeQueryMultiKeysOnALabel keeps the behaviour the hourly node aggregation
// depends on, including the fallback key for a series missing it.
func TestRangeQueryMultiKeysOnALabel(t *testing.T) {
	c, _ := serve(t, `{"status":"success","data":{"resultType":"matrix","result":[
		{"metric":{"node":"a"},"values":[[1000,"40"]]},
		{"metric":{},"values":[[1000,"60"]]}]}}`)

	byNode, err := c.RangeQueryMulti(context.Background(), "gpu_utilization",
		time.Unix(1000, 0), time.Unix(2000, 0), 60, "node")
	if err != nil {
		t.Fatalf("RangeQueryMulti: %v", err)
	}
	if len(byNode["a"]) != 1 {
		t.Errorf("node a has %d points", len(byNode["a"]))
	}
	if len(byNode["__all__"]) != 1 {
		t.Errorf("the unlabelled series was dropped: %v", byNode)
	}
}

// TestExportReturnsTheRawBodyAndItsParameters covers the native export call:
// the body must come back untouched, because callers compress and store it
// as-is, and every match plus the time range must arrive escaped, because a
// matcher full of PromQL characters ends a URL query just like a query does.
func TestExportReturnsTheRawBodyAndItsParameters(t *testing.T) {
	body := "{\"metric\":{\"node\":\"a\",\"gpu_id\":\"0\"},\"values\":[[1000,\"1\"]]}\n"
	c, seen := serve(t, body)

	got, err := c.Export(context.Background(),
		[]string{`node="a"`, `gpu_utilization{node="b",gpu_id=~"^(0|3)$"}`},
		time.Unix(1000, 0), time.Unix(2000, 0))
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if string(got) != body {
		t.Errorf("body = %q, want the raw source body %q", got, body)
	}

	q := (*seen)[0].URL.Query()
	if want := []string{`node="a"`, `gpu_utilization{node="b",gpu_id=~"^(0|3)$"}`}; !reflect.DeepEqual(q["match"], want) {
		t.Errorf("match = %q, want %q", q["match"], want)
	}
	if q.Get("start") != "1000" || q.Get("end") != "2000" {
		t.Errorf("range = %s..%s, want 1000..2000", q.Get("start"), q.Get("end"))
	}
	if p := (*seen)[0].URL.Path; p != "/api/v1/export" {
		t.Errorf("path = %s, want /api/v1/export", p)
	}
}

// TestExportErrors covers the other two export behaviours: a call with
// no match is rejected before it reaches the source, so nothing can ask for
// the whole database, and a denied request surfaces as a StatusError with
// the body, which is the difference between forbidden and failed.
func TestExportErrors(t *testing.T) {
	c, _ := serve(t, "")
	if _, err := c.Export(context.Background(), nil, time.Unix(0, 0), time.Unix(1, 0)); err == nil {
		t.Fatal("an export with no match was accepted")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("no access to this tenant"))
	}))
	t.Cleanup(srv.Close)
	_, err := New(srv.URL).Export(context.Background(), []string{`node="a"`},
		time.Unix(0, 0), time.Unix(1, 0))
	var se *StatusError
	if !errors.As(err, &se) {
		t.Fatalf("error = %v, want a StatusError", err)
	}
	if se.Code != http.StatusForbidden || se.Body != "no access to this tenant" {
		t.Errorf("status error = %+v, want 403 with the body", se)
	}
}
