/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package opensearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/robustclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

const logSearchPath = "/api/v1/namespaces/primus-safe-dataplane/services/dataplane-api:http/proxy/dataplane/v1/logs/search"

// searchCall is one log search dataplane-api received.
type searchCall struct {
	Caller string
	Req    struct {
		Kind  string          `json:"kind"`
		Start time.Time       `json:"start"`
		End   time.Time       `json:"end"`
		Body  json.RawMessage `json:"body"`
	}
}

// dataplaneServer stands in for a cluster's kube-apiserver proxying to dataplane-api: it records
// each log search and answers it with answer.
func dataplaneServer(t *testing.T, answer func(call searchCall) (int, string)) (*httptest.Server, *[]searchCall) {
	t.Helper()
	var mu sync.Mutex
	var calls []searchCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != logSearchPath || r.Method != http.MethodPost {
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			return
		}
		var call searchCall
		call.Caller = r.Header.Get(dataplaneclient.CallerHeader)
		data, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(data, &call.Req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		calls = append(calls, call)
		mu.Unlock()
		status, body := answer(call)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func found(result string) func(searchCall) (int, string) {
	return func(c searchCall) (int, string) {
		return http.StatusOK, fmt.Sprintf(`{"kind":%q,"start":"2026-12-09T06:00:00Z","end":"2026-12-09T07:00:00Z",`+
			`"indices":[],"result":%s}`, c.Req.Kind, result)
	}
}

func newDataplaneSearchClient(t *testing.T, srv *httptest.Server, caller string) *SearchClient {
	t.Helper()
	dp, err := dataplaneclient.New(kubernetes.NewForConfigOrDie(&rest.Config{Host: srv.URL}).CoreV1().RESTClient(),
		dataplaneclient.Options{Caller: caller})
	require.NoError(t, err)
	return NewDataplaneClient(SearchClientConfig{DefaultIndex: "node-"}, dp)
}

// withClusters points the package at a client manager holding a factory for each server, and at
// rc for robust-api, until the test ends.
func withClusters(t *testing.T, rc *robustclient.Client, servers map[string]*httptest.Server) {
	t.Helper()
	om := commonutils.NewObjectManager()
	for name, srv := range servers {
		om.AddOrReplace(name, commonclient.NewClientFactoryWithOnlyClient(context.Background(), name,
			kubernetes.NewForConfigOrDie(&rest.Config{Host: srv.URL})))
	}
	mu.Lock()
	oldClients, oldRobust, oldTests, oldCaller := clusterClients, robustClientRef, testClients, dataplaneCaller
	clusterClients = func() *commonutils.ObjectManager { return om }
	robustClientRef, testClients = rc, map[string]*SearchClient{}
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		clusterClients, robustClientRef, testClients, dataplaneCaller = oldClients, oldRobust, oldTests, oldCaller
	})
}

func TestLogKindOfAnIndex(t *testing.T) {
	for index, kind := range map[string]string{
		"node-": "container", "fluentbit-": "container", "": "container",
		"k8s-event-": "event", "dmesg-": "kernel", "service-": "service", "process-events-": "process",
	} {
		assert.Equal(t, kind, logKind(index), index)
	}
}

func TestDataplaneSearchSendsTheBodyForTheIndexKind(t *testing.T) {
	srv, calls := dataplaneServer(t, found(`{"hits":{"total":{"value":1},"hits":[]}}`))
	sc := newDataplaneSearchClient(t, srv, dataplaneclient.CallerAPIServer)
	since := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	until := since.Add(time.Hour)

	out, err := sc.SearchByTimeRange(since, until, "", "/_search", []byte(`{"size":5}`))
	require.NoError(t, err)
	assert.JSONEq(t, `{"hits":{"total":{"value":1},"hits":[]}}`, string(out))
	_, err = sc.SearchByTimeRangeContext(context.Background(), since, until, "k8s-event-", "_search", []byte(`{}`))
	require.NoError(t, err)

	require.Len(t, *calls, 2)
	first := (*calls)[0]
	assert.Equal(t, "container", first.Req.Kind)
	assert.True(t, first.Req.Start.Equal(since) && first.Req.End.Equal(until), "%v - %v", first.Req.Start, first.Req.End)
	assert.JSONEq(t, `{"size":5}`, string(first.Req.Body))
	assert.Equal(t, dataplaneclient.CallerAPIServer, first.Caller)
	assert.Equal(t, "event", (*calls)[1].Req.Kind)
}

func TestDataplaneSearchRunsOnlySearch(t *testing.T) {
	srv, calls := dataplaneServer(t, found(`{}`))
	sc := newDataplaneSearchClient(t, srv, "")
	now := time.Now()
	for _, uri := range []string{"/_search?scroll=10m", "/_count", "/_search/scroll"} {
		_, err := sc.SearchByTimeRange(now, now, "", uri, []byte(`{}`))
		assert.ErrorContains(t, err, "runs _search only", uri)
	}
	assert.Empty(t, *calls)
}

func TestDataplaneSearchPassesTheErrorOn(t *testing.T) {
	srv, _ := dataplaneServer(t, func(searchCall) (int, string) {
		return http.StatusServiceUnavailable, `{"error":{"code":"store_unavailable","message":"down","store":"opensearch"}}`
	})
	sc := newDataplaneSearchClient(t, srv, "")
	_, err := sc.SearchByTimeRange(time.Now(), time.Now(), "", "/_search", []byte(`{}`))
	var dpErr *dataplaneclient.Error
	require.ErrorAs(t, err, &dpErr)
	assert.Equal(t, "store_unavailable", dpErr.Code)
	assert.Contains(t, err.Error(), "dataplane-api log search")
}

// dataplane-api's answer that OpenSearch cut at its timeout, or with failed shards, is an error for
// every caller, which says how many hits it had counted.
func TestDataplaneSearchRefusesAPartialAnswer(t *testing.T) {
	now := time.Now()
	for result, check := range map[string]func(error){
		`{"timed_out":true,"_shards":{"total":2,"successful":2},"hits":{"total":{"value":7},"hits":[{}]}}`: func(err error) {
			assert.ErrorIs(t, err, ErrSearchTimedOut)
			var partial *PartialAnswerError
			require.ErrorAs(t, err, &partial)
			assert.Equal(t, 7, partial.Total)
			assert.ErrorContains(t, err, "7 hits counted by then")
		},
		`{"timed_out":false,"_shards":{"total":4,"failed":1},"hits":{"total":{"value":7},"hits":[]}}`: func(err error) {
			assert.NotErrorIs(t, err, ErrSearchTimedOut)
			assert.ErrorContains(t, err, "1 of 4 shards failed")
		},
	} {
		srv, _ := dataplaneServer(t, found(result))
		out, err := newDataplaneSearchClient(t, srv, "").SearchByTimeRange(now, now, "", "/_search", []byte(`{}`))
		assert.Nil(t, out)
		check(err)
	}
	srv, _ := dataplaneServer(t, found(`{"timed_out":false,"_shards":{"total":2,"successful":2},"hits":{"total":{"value":1},"hits":[]}}`))
	_, err := newDataplaneSearchClient(t, srv, "").SearchByTimeRange(now, now, "", "/_search", []byte(`{}`))
	assert.NoError(t, err, "a whole answer passes")
}

// SearchWindows splits a window whose search came back as a timed-out PartialAnswerError, as the
// dataplane path returns it, and reads every document once.
func TestSearchWindowsSplitsAWindowThatTimedOutAsAnError(t *testing.T) {
	start := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	times, want := evenTimes(start, 40, 25*time.Millisecond)
	s := &windowStore{times: times}
	searches := 0
	sc := NewTestSearchClient(func(since, until time.Time, index, uri string, body []byte) ([]byte, error) {
		searches++
		if until.Sub(since) > 200*time.Millisecond {
			return nil, fmt.Errorf("dataplane-api log search: %w", &PartialAnswerError{TimedOut: true, Total: 3})
		}
		return s.search(since, until, index, uri, body)
	})
	var got []string
	require.NoError(t, sc.SearchWindows(context.Background(), start, start.Add(time.Second), "", 100, 0,
		func(time.Time, time.Time, int) []byte { return []byte(`{"size":100}`) },
		func(resp *OpenSearchLogResponse) error {
			for _, h := range resp.Hits.Hits {
				got = append(got, h.Source.Timestamp)
			}
			return nil
		}))
	assert.Equal(t, want, got)
	assert.Greater(t, searches, 5)
}

func TestAClusterWithARobustAddressKeepsTheLogProxy(t *testing.T) {
	dp, calls := dataplaneServer(t, found(`{"from":"dataplane"}`))
	robust := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"meta":{"code":2000},"data":{"status_code":200,"body":{"from":"robust"}}}`))
	}))
	defer robust.Close()
	rc := robustclient.NewClient(robustclient.DefaultClientConfig())
	rc.RegisterCluster("old", robust.URL)
	withClusters(t, rc, map[string]*httptest.Server{"old": dp, "new": dp})
	InitDataplaneCaller(dataplaneclient.CallerResourceManager)

	// Until discovery has synced once, a cluster without an address may only not be registered yet.
	assert.Nil(t, GetOpensearchClient("new"), "before the first sync")
	assert.NotNil(t, GetOpensearchClient("old"), "a registered address is used at once")
	rc.MarkSynced()

	now := time.Now()
	out, err := GetOpensearchClient("old").SearchByTimeRange(now, now, "", "/_search", []byte(`{}`))
	require.NoError(t, err)
	assert.JSONEq(t, `{"from":"robust"}`, string(out))
	assert.Empty(t, *calls)

	out, err = GetOpensearchClient("new").SearchByTimeRange(now, now, "", "/_search", []byte(`{}`))
	require.NoError(t, err)
	assert.JSONEq(t, `{"from":"dataplane"}`, string(out))
	require.Len(t, *calls, 1)
	assert.Equal(t, dataplaneclient.CallerResourceManager, (*calls)[0].Caller)

	assert.Nil(t, GetOpensearchClient("unknown"))
	assert.Nil(t, GetOpensearchClient(""))
}

func TestAnyClusterFallsBackToTheDataplaneClusters(t *testing.T) {
	dp, calls := dataplaneServer(t, found(`{}`))
	rc := robustclient.NewClient(robustclient.DefaultClientConfig())
	withClusters(t, rc, map[string]*httptest.Server{"b": dp, "a": dp})
	assert.Nil(t, GetAnyOpensearchClient(), "before the first sync")
	rc.MarkSynced()
	sc := GetAnyOpensearchClient()
	require.NotNil(t, sc)
	_, err := sc.SearchByTimeRange(time.Now(), time.Now(), "", "/_search", []byte(`{}`))
	require.NoError(t, err)
	assert.Len(t, *calls, 1)

	withClusters(t, nil, nil)
	assert.Nil(t, GetAnyOpensearchClient())
}

func TestRegisteredClientsComeFirst(t *testing.T) {
	withClusters(t, nil, nil)
	sc := NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) { return nil, nil })
	cleanup := RegisterClientForTest("c1", sc)
	assert.Same(t, sc, GetOpensearchClient("c1"))
	assert.Same(t, sc, GetAnyOpensearchClient())
	cleanup()
	assert.Nil(t, GetOpensearchClient("c1"))
}

// windowStore answers window searches from a set of document times: each window gets its count
// and, when it fits, its documents; tooLarge refuses windows holding more than that many, a window
// wider than timeoutWider is answered timed_out with its first documents, and failedShards fails
// that many shards of every answer.
type windowStore struct {
	times        []time.Time
	tooLarge     int
	timeoutWider time.Duration
	failedShards int
	windows      [][2]time.Time
}

func (s *windowStore) search(since, until time.Time, _, _ string, body []byte) ([]byte, error) {
	var req struct {
		Size int `json:"size"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	s.windows = append(s.windows, [2]time.Time{since, until})
	var in []time.Time
	for _, at := range s.times {
		if !at.Before(since) && at.Before(until) {
			in = append(in, at)
		}
	}
	if s.tooLarge > 0 && len(in) > s.tooLarge {
		return nil, fmt.Errorf("search: %w", &dataplaneclient.Error{StatusCode: http.StatusRequestEntityTooLarge})
	}
	resp := OpenSearchLogResponse{Shards: &OpenSearchShards{Total: 2, Failed: s.failedShards}}
	resp.Hits.Total.Value = len(in)
	if s.timeoutWider > 0 && until.Sub(since) > s.timeoutWider {
		resp.TimedOut, in = true, in[:min(len(in), 1)]
	}
	for i, at := range in {
		if i == req.Size {
			break
		}
		doc := OpenSearchLogDoc{}
		doc.Source.Timestamp = at.Format(time.RFC3339Nano)
		resp.Hits.Hits = append(resp.Hits.Hits, doc)
	}
	return json.Marshal(resp)
}

// collect runs SearchWindows over [start, end) and returns the times of the documents read, in order.
func collect(t *testing.T, s *windowStore, start, end time.Time, size, total int) []string {
	t.Helper()
	var got []string
	err := NewTestSearchClient(s.search).SearchWindows(context.Background(), start, end, "", size, total,
		func(from, to time.Time, size int) []byte { return []byte(fmt.Sprintf(`{"size":%d}`, size)) },
		func(resp *OpenSearchLogResponse) error {
			for _, h := range resp.Hits.Hits {
				got = append(got, h.Source.Timestamp)
			}
			return nil
		})
	require.NoError(t, err)
	return got
}

func evenTimes(start time.Time, n int, every time.Duration) ([]time.Time, []string) {
	times := make([]time.Time, n)
	want := make([]string, n)
	for i := range times {
		times[i] = start.Add(time.Duration(i) * every)
		want[i] = times[i].Format(time.RFC3339Nano)
	}
	return times, want
}

func TestSearchWindowsReadsAFittingRangeOnce(t *testing.T) {
	start := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	times, want := evenTimes(start, 7, time.Second)
	s := &windowStore{times: times}
	assert.Equal(t, want, collect(t, s, start, start.Add(time.Minute), 10, 0))
	assert.Len(t, s.windows, 1)
}

func TestSearchWindowsSplitsAFullWindowAndReadsEveryDocumentOnce(t *testing.T) {
	start := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	times, want := evenTimes(start, 95, 37*time.Millisecond)
	s := &windowStore{times: times}
	end := start.Add(4 * time.Second)
	assert.Equal(t, want, collect(t, s, start, end, 10, 0))
	// The windows read, those split included, start at start, end at end and follow each other.
	assert.True(t, s.windows[0][0].Equal(start) && s.windows[0][1].Equal(end))
	var read [][2]time.Time
	for _, w := range s.windows[1:] {
		if len(read) > 0 && w[0].Before(read[len(read)-1][1]) {
			continue // a window split again
		}
		read = append(read, w)
	}
	assert.True(t, read[0][0].Equal(start))
	assert.True(t, read[len(read)-1][1].Equal(end))
}

func TestSearchWindowsSplitsAtOnceForAKnownTotal(t *testing.T) {
	start := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	times, want := evenTimes(start, 30, 100*time.Millisecond)
	s := &windowStore{times: times}
	assert.Equal(t, want, collect(t, s, start, start.Add(3*time.Second), 10, 30))
	for _, w := range s.windows {
		assert.True(t, w[1].Sub(w[0]) < 3*time.Second, "the whole range was searched: %v", w)
	}
}

func TestSearchWindowsSplitsAnAnswerTooLargeForDataplaneAPI(t *testing.T) {
	start := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	times, want := evenTimes(start, 20, 50*time.Millisecond)
	s := &windowStore{times: times, tooLarge: 6}
	assert.Equal(t, want, collect(t, s, start, start.Add(time.Second), 100, 0))
	assert.Greater(t, len(s.windows), 4)
}

func TestSearchWindowsReadsTheFirstPageOfAFullMillisecond(t *testing.T) {
	start := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	times := make([]time.Time, 5)
	for i := range times {
		times[i] = start
	}
	s := &windowStore{times: times}
	assert.Len(t, collect(t, s, start, start.Add(time.Millisecond), 3, 0), 3)

	s = &windowStore{times: times, tooLarge: 2}
	err := NewTestSearchClient(s.search).SearchWindows(context.Background(), start, start.Add(time.Millisecond), "", 3, 0,
		func(time.Time, time.Time, int) []byte { return []byte(`{"size":3}`) },
		func(*OpenSearchLogResponse) error { return nil })
	assert.True(t, isTooLarge(err), "err = %v", err)
}

// A window between 1 and 1.5 milliseconds splits into itself, so it is read as one that cannot be
// split: its first page, or the 413, after one search, not a search without end.
func TestSearchWindowsEndsOnAWindowThatSplitsIntoItself(t *testing.T) {
	start := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	times := make([]time.Time, 5)
	for i := range times {
		times[i] = start
	}
	for _, width := range []time.Duration{1400 * time.Microsecond, 1100 * time.Microsecond} {
		s := &windowStore{times: times}
		assert.Len(t, collect(t, s, start, start.Add(width), 3, 0), 3, "%s", width)
		assert.Len(t, s.windows, 1, "%s", width)
		assert.Len(t, collect(t, &windowStore{times: times}, start, start.Add(width), 3, 5), 3, "%s with a known total", width)

		s = &windowStore{times: times, tooLarge: 2}
		err := NewTestSearchClient(s.search).SearchWindows(context.Background(), start, start.Add(width), "", 3, 0,
			func(time.Time, time.Time, int) []byte { return []byte(`{"size":3}`) },
			func(*OpenSearchLogResponse) error { return nil })
		assert.True(t, isTooLarge(err), "%s: err = %v", width, err)
		assert.Len(t, s.windows, 1, "%s", width)
	}
}

// An answer OpenSearch cut at its timeout is never taken as whole: its window is split until the
// windows answer in time, and every document is read once; a window that still times out at one
// millisecond, and an answer with failed shards, fail the search and reach fn no more.
func TestSearchWindowsDoesNotTakeAPartialAnswerAsWhole(t *testing.T) {
	start := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	times, want := evenTimes(start, 40, 25*time.Millisecond)
	s := &windowStore{times: times, timeoutWider: 200 * time.Millisecond}
	assert.Equal(t, want, collect(t, s, start, start.Add(time.Second), 100, 0))
	assert.Greater(t, len(s.windows), 5)

	read := 0
	count := func(resp *OpenSearchLogResponse) error { read += len(resp.Hits.Hits); return nil }
	body := func(time.Time, time.Time, int) []byte { return []byte(`{"size":100}`) }
	s = &windowStore{times: times[:3], timeoutWider: time.Nanosecond}
	err := NewTestSearchClient(s.search).SearchWindows(context.Background(), start, start.Add(time.Second), "", 100, 0, body, count)
	assert.ErrorIs(t, err, ErrSearchTimedOut)
	assert.Zero(t, read)

	s = &windowStore{times: times, failedShards: 1}
	err = NewTestSearchClient(s.search).SearchWindows(context.Background(), start, start.Add(time.Second), "", 100, 0, body, count)
	assert.ErrorContains(t, err, "1 of 2 shards failed")
	assert.Zero(t, read)
	assert.Len(t, s.windows, 1, "failed shards are not split")

	// Timed out and with failed shards: failed at once too, as the answer and as the dataplane path's error.
	s = &windowStore{times: times, failedShards: 1, timeoutWider: time.Nanosecond}
	err = NewTestSearchClient(s.search).SearchWindows(context.Background(), start, start.Add(24*time.Hour), "", 100, 0, body, count)
	assert.ErrorContains(t, err, "and the search timed out")
	assert.Len(t, s.windows, 1, "a timed-out answer with failed shards is not split")
	searches := 0
	asError := NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
		searches++
		return nil, &PartialAnswerError{TimedOut: true, FailedShards: 1, TotalShards: 2}
	})
	assert.Error(t, asError.SearchWindows(context.Background(), start, start.Add(24*time.Hour), "", 100, 0, body, count))
	assert.Equal(t, 1, searches)
}

func TestIncompleteAnswers(t *testing.T) {
	assert.NoError(t, (&OpenSearchLogResponse{}).Incomplete())
	assert.NoError(t, (&OpenSearchLogResponse{Shards: &OpenSearchShards{Total: 3, Successful: 3}}).Incomplete())
	assert.ErrorIs(t, (&OpenSearchLogResponse{TimedOut: true}).Incomplete(), ErrSearchTimedOut)
	var resp OpenSearchLogResponse
	require.NoError(t, json.Unmarshal([]byte(`{"timed_out":false,"_shards":{"total":5,"successful":3,"failed":2},"hits":{"total":{"value":2}}}`), &resp))
	err := resp.Incomplete()
	assert.ErrorContains(t, err, "2 of 5 shards failed")
	assert.NotErrorIs(t, err, ErrSearchTimedOut)
	both := (&OpenSearchLogResponse{TimedOut: true, Shards: &OpenSearchShards{Total: 5, Failed: 1}}).Incomplete()
	assert.NotErrorIs(t, both, ErrSearchTimedOut, "failed shards are not mended by a smaller search")
	assert.EqualError(t, both, "1 of 5 shards failed and the answer is partial, and the search timed out")
	assert.NoError(t, checkWholeAnswer([]byte(`not json`)), "an answer that does not decode is left to the caller")
}

func TestSearchWindowsStopsOnAFailure(t *testing.T) {
	start := time.Now()
	body := func(time.Time, time.Time, int) []byte { return []byte(`{}`) }
	failing := NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
		return nil, errors.New("down")
	})
	assert.ErrorContains(t, failing.SearchWindows(context.Background(), start, start.Add(time.Hour), "", 0, 0, body,
		func(*OpenSearchLogResponse) error { return nil }), "down")

	garbled := NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
		return []byte(`not json`), nil
	})
	assert.ErrorContains(t, garbled.SearchWindows(context.Background(), start, start.Add(time.Hour), "", 0, 0, body,
		func(*OpenSearchLogResponse) error { return nil }), "decode")

	ok := NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
		return []byte(`{"hits":{"total":{"value":1},"hits":[{}]}}`), nil
	})
	assert.ErrorContains(t, ok.SearchWindows(context.Background(), start, start.Add(time.Hour), "", 0, 0, body,
		func(*OpenSearchLogResponse) error { return errors.New("full") }), "full")
}

func TestSearchWindowsAsksForAtMostOnePage(t *testing.T) {
	var sizes []string
	sc := NewTestSearchClient(func(_, _ time.Time, _, _ string, b []byte) ([]byte, error) {
		sizes = append(sizes, string(b))
		return []byte(`{"hits":{"total":{"value":0},"hits":[]}}`), nil
	})
	start := time.Now()
	for _, size := range []int{0, -1, MaxDocsPerQuery + 1} {
		require.NoError(t, sc.SearchWindows(context.Background(), start, start.Add(time.Hour), "", size, 0,
			func(_, _ time.Time, size int) []byte { return []byte(fmt.Sprint(size)) },
			func(*OpenSearchLogResponse) error { return nil }))
	}
	assert.Equal(t, strings.Repeat(fmt.Sprint(MaxDocsPerQuery), 3), strings.Join(sizes, ""))
}
