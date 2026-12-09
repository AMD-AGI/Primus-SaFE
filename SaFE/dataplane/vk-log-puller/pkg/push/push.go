/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package push sends spooled log batches to the gateway store route.
//
// The bearer token is read from a file on every request and is never logged.
package push

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/vk-log-puller/pkg/metrics"
)

const (
	storePath = "/api/v1/logs/store"

	defaultMinBackoff = time.Second
	defaultMaxBackoff = 60 * time.Second
	defaultPoll       = 500 * time.Millisecond

	// bodyPrefix is how much of an error response body is logged.
	bodyPrefix = 200
)

// Queue is the batch queue the pusher drains; pkg/spool's Spool satisfies it.
type Queue interface {
	// Peek returns the oldest batch without removing it; ok is false when empty.
	Peek() (id string, data []byte, ok bool, err error)
	// Ack removes the batch with the given id.
	Ack(id string) error
}

// Pusher posts batches from a Queue to the store route.
type Pusher struct {
	url       string
	tokenFile string
	client    *http.Client
	q         Queue
	m         *metrics.Metrics

	minBackoff time.Duration
	maxBackoff time.Duration
	poll       time.Duration
	wake       chan struct{}
}

// New returns a Pusher that posts to <url>/api/v1/logs/store.
func New(url string, tokenFile string, client *http.Client, q Queue, m *metrics.Metrics) *Pusher {
	if client == nil {
		client = http.DefaultClient
	}
	return &Pusher{
		url:        strings.TrimRight(url, "/") + storePath,
		tokenFile:  tokenFile,
		client:     client,
		q:          q,
		m:          m,
		minBackoff: defaultMinBackoff,
		maxBackoff: defaultMaxBackoff,
		poll:       defaultPoll,
		wake:       make(chan struct{}, 1),
	}
}

// Notify wakes the loop when it waits on an empty queue. It never blocks.
func (p *Pusher) Notify() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// Run pushes batches until ctx is cancelled.
func (p *Pusher) Run(ctx context.Context) {
	backoff := p.minBackoff
	for ctx.Err() == nil {
		id, data, ok, err := p.q.Peek()
		if err != nil {
			klog.Errorf("log push: peek queue: %v", err)
			p.wait(ctx, jitter(backoff), false)
			backoff = p.next(backoff)
			continue
		}
		if !ok {
			p.wait(ctx, p.poll, true)
			continue
		}
		retryAfter, err := p.send(ctx, id, data)
		if err == nil {
			backoff = p.minBackoff
			continue
		}
		if ctx.Err() != nil {
			return
		}
		p.m.IncPushError()
		klog.Warningf("log push: %v", err)
		d := jitter(backoff)
		if retryAfter > d {
			d = retryAfter
		}
		p.wait(ctx, d, false)
		backoff = p.next(backoff)
	}
}

// send posts one batch. It returns nil when the batch left the queue (sent or
// dropped), and an error when it was kept for a retry. retryAfter is the
// server's Retry-After, when given.
func (p *Pusher) send(ctx context.Context, id string, data []byte) (retryAfter time.Duration, err error) {
	token, err := p.readToken()
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url, bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("post batch %s: %w", id, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, bodyPrefix))
	lines := bytes.Count(data, []byte{'\n'})

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		if err := p.q.Ack(id); err != nil {
			return 0, fmt.Errorf("ack batch %s: %w", id, err)
		}
		p.m.AddShipped(lines)
		return 0, nil
	// 422 is the store route's answer when OpenSearch rejected a doc for a
	// non-retryable reason (for example a mapping error); the body carries the
	// first error reason. A _bulk applies its items independently, so the good
	// docs of the batch were already indexed: dropping the whole batch loses only
	// the rejected doc, while a retry would stall all shipping on it. A 502, from
	// the gateway or a proxy in front of it, may mean nothing was written, so it
	// is retried like the other 5xx.
	case resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusRequestEntityTooLarge ||
		resp.StatusCode == http.StatusUnprocessableEntity:
		klog.Warningf("log push: batch %s rejected with status %d, dropping %d lines: %q",
			id, resp.StatusCode, lines, body)
		if err := p.q.Ack(id); err != nil {
			return 0, fmt.Errorf("ack batch %s: %w", id, err)
		}
		p.m.AddDropped(metrics.DropBadRequest, lines)
		return 0, nil
	}
	// 429, 502, 503 and other 5xx, 401 and anything unexpected: keep the batch and retry.
	if s := resp.Header.Get("Retry-After"); s != "" {
		if n, perr := strconv.Atoi(strings.TrimSpace(s)); perr == nil && n > 0 {
			retryAfter = time.Duration(n) * time.Second
		}
	}
	return retryAfter, errors.New("batch " + id + " got status " + strconv.Itoa(resp.StatusCode))
}

func (p *Pusher) readToken() (string, error) {
	b, err := os.ReadFile(p.tokenFile)
	if err != nil {
		return "", fmt.Errorf("read token file: %w", err)
	}
	token := strings.TrimSpace(string(b))
	if token == "" {
		return "", errors.New("token file is empty")
	}
	return token, nil
}

// next doubles the backoff up to the cap.
func (p *Pusher) next(d time.Duration) time.Duration {
	d *= 2
	if d > p.maxBackoff {
		d = p.maxBackoff
	}
	return d
}

// jitter returns a duration in [d/2, d].
func jitter(d time.Duration) time.Duration {
	if d <= 1 {
		return d
	}
	return d/2 + time.Duration(rand.Int63n(int64(d/2)+1))
}

// wait sleeps for d, or until ctx is done, or (when wakeable) Notify is called.
func (p *Pusher) wait(ctx context.Context, d time.Duration, wakeable bool) {
	t := time.NewTimer(d)
	defer t.Stop()
	var wake <-chan struct{}
	if wakeable {
		wake = p.wake
	}
	select {
	case <-ctx.Done():
	case <-wake:
	case <-t.C:
	}
}
