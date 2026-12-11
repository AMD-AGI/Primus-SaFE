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
	"strings"
	"testing"
	"time"
)

// TestAFailedRequestIsAStatusErrorWithTheBody tells a denied request from a failed one.
func TestAFailedRequestIsAStatusErrorWithTheBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("no access to this tenant"))
	}))
	t.Cleanup(srv.Close)
	c := New(srv.URL)
	for name, call := range map[string]func() error{
		"instant": func() error { _, err := c.InstantSamples(context.Background(), "up", time.Unix(1000, 0)); return err },
		"range": func() error {
			_, err := c.RangeQuery(context.Background(), "up", time.Unix(0, 0), time.Unix(60, 0), 60)
			return err
		},
		"multi": func() error {
			_, err := c.RangeQueryMulti(context.Background(), "up", time.Unix(0, 0), time.Unix(60, 0), 60, "node")
			return err
		},
	} {
		var se *StatusError
		if err := call(); !errors.As(err, &se) || se.Code != http.StatusForbidden || se.Body != "no access to this tenant" {
			t.Errorf("%s: error = %v, want a 403 StatusError with the body", name, err)
		} else if !strings.Contains(se.Error(), "403") {
			t.Errorf("%s: %q does not name the status", name, se.Error())
		}
	}
}

func TestTheInstantTimeIsSentInSeconds(t *testing.T) {
	c, seen := serve(t, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1000,"7"]}]}}`)
	v, err := c.InstantQuery(context.Background(), "up", time.Unix(1000, 0))
	if err != nil || v != 7 {
		t.Fatalf("InstantQuery = %v, %v", v, err)
	}
	if got := (*seen)[0].URL.Query().Get("time"); got != "1000" {
		t.Errorf("time = %q", got)
	}
}

func TestUnreadableAnswersAreErrorsOrSkipped(t *testing.T) {
	c, _ := serve(t, `not json`)
	if _, err := c.RangeQuery(context.Background(), "up", time.Unix(0, 0), time.Unix(60, 0), 60); err == nil ||
		!strings.Contains(err.Error(), "parse response") {
		t.Errorf("a body that is not JSON: %v", err)
	}

	c, _ = serve(t, `{"status":"success","data":{"resultType":"vector","result":[
		{"metric":{"node":"a"},"value":"oops"},
		{"metric":{"node":"b"},"value":[1000,"5"]}]}}`)
	samples, err := c.InstantSamples(context.Background(), "up", time.Time{})
	if err != nil || len(samples) != 1 || samples[0].Labels["node"] != "b" {
		t.Errorf("an unreadable sample is skipped: %+v, %v", samples, err)
	}

	c, _ = serve(t, `{"status":"success","data":{"resultType":"matrix","result":[
		{"metric":{"node":"a"},"values":"oops"},
		{"metric":{"node":"b"},"values":[["x","1"],[1000,5],[1060,"6"]]}]}}`)
	series, err := c.RangeSeries(context.Background(), "up", time.Unix(0, 0), time.Unix(60, 0), 60)
	if err != nil || len(series) != 1 || len(series[0].Points) != 1 || series[0].Points[0].Value != 6 {
		t.Errorf("an unreadable series is skipped, and unreadable points of a series: %+v, %v", series, err)
	}
}

func TestARequestThatCannotBeMadeOrSentFails(t *testing.T) {
	if _, err := New("http://bad host").InstantSamples(context.Background(), "up", time.Time{}); err == nil {
		t.Error("an unparseable URL was requested")
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	if _, err := New(url).InstantSamples(context.Background(), "up", time.Time{}); err == nil ||
		!strings.Contains(err.Error(), "request failed") {
		t.Errorf("a closed server: %v", err)
	}
}
