/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package store holds the clients of the three data plane stores dataplane-api reads: Postgres,
// OpenSearch and VictoriaMetrics. Every call runs under the store's own timeout, and every failure
// comes back as an *Error naming the store, or as a *QueryError when the store rejected the query.
package store

import (
	"context"
	"errors"
	"fmt"
	"net"
)

// Names of the stores, as they appear in error bodies, metrics and the retention report.
const (
	Postgres        = "postgres"
	OpenSearch      = "opensearch"
	VictoriaMetrics = "victoriametrics"
)

// Error is a store that could not answer: down, unreachable, misconfigured or too slow.
type Error struct {
	Store   string
	Timeout bool
	Err     error
}

func (e *Error) Error() string { return e.Store + ": " + e.Err.Error() }

func (e *Error) Unwrap() error { return e.Err }

// QueryError is a store that answered and rejected the query as malformed.
type QueryError struct {
	Store  string
	Status int
	Body   string
}

func (e *QueryError) Error() string {
	return fmt.Sprintf("%s rejected the query (HTTP %d): %s", e.Store, e.Status, e.Body)
}

// TooLargeError is a store's answer larger than the service reads back: the query asked for too much, not a store
// that is down.
type TooLargeError struct {
	Store string
	Limit int64
}

func (e *TooLargeError) Error() string {
	return fmt.Sprintf("the %s answer is larger than %d MiB", e.Store, e.Limit>>20)
}

// ErrNotConfigured is the cause of an *Error for a store the configuration leaves out.
var ErrNotConfigured = errors.New("not configured")

func wrap(store string, err error) error {
	if err == nil {
		return nil
	}
	var se *Error
	var qe *QueryError
	var te *TooLargeError
	if errors.As(err, &se) || errors.As(err, &qe) || errors.As(err, &te) {
		return err
	}
	return &Error{Store: store, Timeout: isTimeout(err), Err: err}
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
