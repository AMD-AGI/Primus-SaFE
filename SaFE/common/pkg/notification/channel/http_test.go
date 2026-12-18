/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package channel

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/model"
)

func noBackoff(t *testing.T) {
	saved := httpBackoff
	httpBackoff = func(int) time.Duration { return 0 }
	t.Cleanup(func() { httpBackoff = saved })
}

func newHTTPChannel(t *testing.T) *HTTPChannel {
	h := &HTTPChannel{}
	require.NoError(t, h.Init(Config{}))
	assert.Equal(t, model.ChannelHTTP, h.Name())
	return h
}

// A message is posted with its content type and body; a 5xx or 429 is tried again, up to three attempts.
func TestHTTPChannelRetriesWhatMayPass(t *testing.T) {
	noBackoff(t)
	var calls atomic.Int32
	statuses := []int{http.StatusServiceUnavailable, http.StatusTooManyRequests, http.StatusOK}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		assert.Equal(t, `{"text":"hi"}`, string(body))
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		w.WriteHeader(statuses[n-1])
	}))
	defer srv.Close()
	msg := &model.Message{HTTP: &model.HTTPMessage{URL: srv.URL, ContentType: "application/json", Body: `{"text":"hi"}`}}
	require.NoError(t, newHTTPChannel(t).Send(context.Background(), msg))
	assert.Equal(t, 3, msg.HTTP.Attempts)
	assert.Equal(t, http.StatusOK, msg.HTTP.StatusCode)
}

// A 4xx other than 429 is not tried again; three failures give up with the last one.
func TestHTTPChannelGivesUp(t *testing.T) {
	noBackoff(t)
	status := http.StatusBadRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	defer srv.Close()
	h := newHTTPChannel(t)
	msg := &model.Message{HTTP: &model.HTTPMessage{URL: srv.URL}}
	assert.EqualError(t, h.Send(context.Background(), msg), "status 400")
	assert.Equal(t, 1, msg.HTTP.Attempts)

	status = http.StatusBadGateway
	msg = &model.Message{HTTP: &model.HTTPMessage{URL: srv.URL}}
	assert.EqualError(t, h.Send(context.Background(), msg), "status 502")
	assert.Equal(t, 3, msg.HTTP.Attempts)

	msg = &model.Message{HTTP: &model.HTTPMessage{URL: "http://127.0.0.1:1"}}
	assert.Error(t, h.Send(context.Background(), msg))
	assert.Equal(t, 3, msg.HTTP.Attempts)
	assert.Zero(t, msg.HTTP.StatusCode)
}

// A redirect is not followed: the post is not replayed to the other host, and the move fails the delivery with its
// status rather than reading as sent.
func TestHTTPChannelDoesNotFollowRedirects(t *testing.T) {
	noBackoff(t)
	var moved atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { moved.Add(1) }))
	defer target.Close()
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, status)
		}))
		msg := &model.Message{HTTP: &model.HTTPMessage{URL: srv.URL, Body: "x"}}
		assert.EqualError(t, newHTTPChannel(t).Send(context.Background(), msg), fmt.Sprintf("status %d", status))
		assert.Equal(t, 1, msg.HTTP.Attempts)
		srv.Close()
	}
	assert.Zero(t, moved.Load())
}

// A 429's Retry-After sets the wait before the next attempt, up to maxRetryAfter.
func TestHTTPChannelHonoursRetryAfter(t *testing.T) {
	for header, want := range map[string]time.Duration{"3": 3 * time.Second, "600": maxRetryAfter, "": 0, "soon": 0, "-1": 0} {
		resp := &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{}}
		resp.Header.Set("Retry-After", header)
		assert.Equal(t, want, retryAfter(resp), header)
	}
	assert.Zero(t, retryAfter(&http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{"Retry-After": {"3"}}}))

	saved := httpBackoff
	httpBackoff = func(int) time.Duration { return time.Hour }
	defer func() { httpBackoff = saved }()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	defer srv.Close()
	msg := &model.Message{HTTP: &model.HTTPMessage{URL: srv.URL}}
	start := time.Now()
	require.NoError(t, newHTTPChannel(t).Send(context.Background(), msg))
	assert.Equal(t, 2, msg.HTTP.Attempts)
	assert.GreaterOrEqual(t, time.Since(start), 900*time.Millisecond)
}

func TestHTTPChannelRefusesBadMessages(t *testing.T) {
	h := newHTTPChannel(t)
	assert.Error(t, h.Send(context.Background(), nil))
	assert.Error(t, h.Send(context.Background(), &model.Message{}))
	assert.Error(t, h.Send(context.Background(), &model.Message{HTTP: &model.HTTPMessage{}}))
	assert.Error(t, h.Send(context.Background(), &model.Message{HTTP: &model.HTTPMessage{URL: "://bad"}}))

	// A context that ends stops the waits between attempts.
	saved := httpBackoff
	httpBackoff = func(int) time.Duration { return time.Hour }
	defer func() { httpBackoff = saved }()
	ctx, cancel := context.WithCancel(context.Background())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		cancel()
	}))
	defer srv.Close()
	assert.ErrorIs(t, h.Send(ctx, &model.Message{HTTP: &model.HTTPMessage{URL: srv.URL}}), context.Canceled)
}

// The address, whose path or query carries a channel's credential, is in no error a delivery records.
func TestHTTPChannelErrorsLeaveTheAddressOut(t *testing.T) {
	noBackoff(t)
	h := newHTTPChannel(t)
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.Close()
	secret := "/webhook/T0KEN-path?code=S3CRET"
	for _, address := range []string{srv.URL + secret, "http://127.0.0.1:1" + secret, "http://exa\x7fmple.com" + secret} {
		err := h.Send(context.Background(), &model.Message{HTTP: &model.HTTPMessage{URL: address}})
		require.Error(t, err, address)
		assert.NotContains(t, err.Error(), "T0KEN", address)
		assert.NotContains(t, err.Error(), "S3CRET", address)
		assert.Contains(t, err.Error(), "the channel's address", address)
	}
	assert.EqualError(t, WithoutAddress(assert.AnError), assert.AnError.Error())
	assert.Nil(t, WithoutAddress(nil))
}

// A redirect whose Location does not parse, and echoes the request, leaves no part of the address in the error.
func TestHTTPChannelErrorsLeaveOutAnEchoedLocation(t *testing.T) {
	noBackoff(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://[bad"+r.URL.String())
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()
	msg := &model.Message{HTTP: &model.HTTPMessage{URL: srv.URL + "/webhook/T0KEN?code=S3CRET"}}
	err := newHTTPChannel(t).Send(context.Background(), msg)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "T0KEN")
	assert.NotContains(t, err.Error(), "S3CRET")
	assert.Contains(t, err.Error(), "Location header does not parse")
}

func TestMessageChannelsIncludeHTTP(t *testing.T) {
	m := model.Message{HTTP: &model.HTTPMessage{}, Email: &model.EmailMessage{}}
	assert.Equal(t, []string{model.ChannelEmail, model.ChannelHTTP}, m.GetChannels())
	assert.Equal(t, []string{model.ChannelEmailRelay, model.ChannelHTTP}, m.GetRelayChannels())
}
