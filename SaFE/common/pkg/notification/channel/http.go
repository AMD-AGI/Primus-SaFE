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
	"time"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/model"
)

// HTTP delivery: three attempts, the later ones only after a failure that may pass (no answer, 429 or a 5xx), as
// Robust's notifier did.
const httpMaxAttempts = 3

// httpBackoff is the wait before attempt n+1.
var httpBackoff = func(n int) time.Duration { return time.Duration(n) * 2 * time.Second }

// HTTPChannel posts a message's body to its address: a Teams or webhook NotificationChannel. It needs no
// configuration, since the address comes with each message.
type HTTPChannel struct {
	client *http.Client
}

func (h *HTTPChannel) Name() string { return model.ChannelHTTP }

func (h *HTTPChannel) Init(Config) error {
	h.client = &http.Client{Timeout: 10 * time.Second}
	return nil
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
	for msg.Attempts < httpMaxAttempts {
		if msg.Attempts > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(httpBackoff(msg.Attempts)):
			}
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
		msg.StatusCode = resp.StatusCode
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
func WithoutAddress(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s the channel's address: %w", ue.Op, ue.Err)
	}
	return err
}
