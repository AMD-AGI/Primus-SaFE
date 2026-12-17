/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package channel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/model"
)

// HTTP delivery: three attempts, the later ones only after a failure that may pass (no answer, 429 or a 5xx), as
// Robust's notifier did.
const httpMaxAttempts = 3

// httpBackoff is the wait before attempt n+1, and maxRetryAfter the longest wait a 429's Retry-After may ask for.
var (
	httpBackoff   = func(n int) time.Duration { return time.Duration(n) * 2 * time.Second }
	maxRetryAfter = 20 * time.Second
)

// HTTPChannel posts a message's body to its address: a Teams or webhook NotificationChannel. It needs no
// configuration, since the address comes with each message.
type HTTPChannel struct {
	client *http.Client
}

// Name is the channel's name among the framework's channels.
func (h *HTTPChannel) Name() string { return model.ChannelHTTP }

// Init builds the client. It does not follow redirects: a 307 would replay the body to another host, a 302 turn
// the post into a GET whose 200 would read as sent, and the Referer would carry the address. A moved webhook is a
// failure with its status instead.
func (h *HTTPChannel) Init(Config) error {
	h.client = NewHTTPClient(10 * time.Second)
	return nil
}

// NewHTTPClient is a client that does not follow redirects, for posting to a channel's address.
func NewHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// retryAfter is the wait a 429 asks for in seconds, at most maxRetryAfter; zero when it asks for none.
func retryAfter(resp *http.Response) time.Duration {
	if resp.StatusCode != http.StatusTooManyRequests {
		return 0
	}
	s, err := strconv.Atoi(resp.Header.Get("Retry-After"))
	if err != nil || s <= 0 {
		return 0
	}
	return min(time.Duration(s)*time.Second, maxRetryAfter)
}

// Send posts the body, and records the last status code and the attempts on the message.
func (h *HTTPChannel) Send(ctx context.Context, message *model.Message) error {
	if message == nil || message.HTTP == nil {
		return fmt.Errorf("message has no HTTP content")
	}
	msg := message.HTTP
	if msg.URL == "" {
		return fmt.Errorf("no address")
	}
	var lastErr error
	var wait time.Duration
	for msg.Attempts < httpMaxAttempts {
		if msg.Attempts > 0 {
			if wait == 0 {
				wait = httpBackoff(msg.Attempts)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
			wait = 0
		}
		msg.Attempts++
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, msg.URL, bytes.NewReader([]byte(msg.Body)))
		if err != nil {
			return WithoutAddress(err)
		}
		req.Header.Set("Content-Type", msg.ContentType)
		resp, err := h.client.Do(req)
		if err != nil {
			lastErr = WithoutAddress(err)
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		msg.StatusCode, wait = resp.StatusCode, retryAfter(resp)
		if resp.StatusCode < 300 {
			return nil
		}
		lastErr = fmt.Errorf("status %d", resp.StatusCode)
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
			break
		}
	}
	return lastErr
}

// WithoutAddress is err without the address it was for. Go's HTTP client quotes the whole URL, path and query
// included, in its errors, and a Teams or webhook address carries its credential there; the error goes into the
// delivery records and the answer of a test message, where the address is otherwise never shown.
// The text of the cause is dropped too when it could quote the address: a Location header that does not parse is
// quoted as the answer gave it, which may echo the request.
func WithoutAddress(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return err
	}
	cause := ue.Err.Error()
	switch {
	case strings.Contains(cause, "Location header"):
		return fmt.Errorf("%s the channel's address: the answer's Location header does not parse", ue.Op)
	case ue.URL != "" && strings.Contains(cause, ue.URL):
		return fmt.Errorf("%s the channel's address: %s", ue.Op, strings.ReplaceAll(cause, ue.URL, "the address"))
	}
	return fmt.Errorf("%s the channel's address: %w", ue.Op, ue.Err)
}
