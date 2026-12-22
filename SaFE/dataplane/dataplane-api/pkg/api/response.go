/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/dataplane/dataplane-api/pkg/store"
)

// TimeLayout is how every time in a response is written: UTC, RFC 3339, milliseconds.
const TimeLayout = "2006-01-02T15:04:05.000Z07:00"

// ServerTimeHeader carries server_time on responses whose body is not ours, the Prometheus proxy's.
const ServerTimeHeader = "X-Dataplane-Server-Time"

// Error codes of the error body.
const (
	CodeInvalidArgument = "invalid_argument"
	CodeNotFound        = "not_found"
	// CodeNoRoute answers a path that is not a route, so a caller tells a dataplane-api older than the route from
	// an answer about what it asked for. An older dataplane-api answers it not_found, "no route METHOD PATH".
	CodeNoRoute          = "no_route"
	CodeOverloaded       = "overloaded"
	CodeStoreUnavailable = "store_unavailable"
	CodeStoreTimeout     = "store_timeout"
	CodeResultTooLarge   = "result_too_large"
	CodeInternal         = "internal"
)

// StatusClientClosedRequest answers a request whose caller went away before the answer; nobody reads
// it, but it labels the request metrics apart from the server's own failures.
const StatusClientClosedRequest = 499

func formatTime(t time.Time) string { return t.UTC().Format(TimeLayout) }

func formatTimePtr(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := formatTime(*t)
	return &s
}

// Meta is embedded in every response body.
type Meta struct {
	ServerTime string `json:"server_time"`
}

func (m *Meta) stamp(t string) { m.ServerTime = t }

type stamped interface{ stamp(string) }

// ErrorBody is the body of every error response.
type ErrorBody struct {
	Error ErrorDetail `json:"error"`
	Meta
}

// ErrorDetail says what failed; Store names the store that could not answer, if one did not.
type ErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Store   string `json:"store,omitempty"`
}

// apiError is an error with the status and code it is answered with.
type apiError struct {
	status int
	code   string
	msg    string
	store  string
}

func (e *apiError) Error() string { return e.msg }

func invalidArgument(format string, args ...any) error {
	return &apiError{status: http.StatusBadRequest, code: CodeInvalidArgument, msg: fmt.Sprintf(format, args...)}
}

func notFound(format string, args ...any) error {
	return &apiError{status: http.StatusNotFound, code: CodeNotFound, msg: fmt.Sprintf(format, args...)}
}

// noRoute is the answer to a path that is not a route.
func noRoute(method, path string) error {
	return &apiError{status: http.StatusNotFound, code: CodeNoRoute, msg: fmt.Sprintf("no route %s %s", method, path)}
}

func (a *API) serverTime() string { return formatTime(a.now()) }

func (a *API) writeJSON(w http.ResponseWriter, status int, body stamped) {
	body.stamp(a.serverTime())
	data, err := json.Marshal(body)
	if err != nil {
		klog.Errorf("encode response: %v", err)
		status = http.StatusInternalServerError
		data, _ = json.Marshal(&ErrorBody{Error: ErrorDetail{Code: CodeInternal, Message: "cannot encode the response"},
			Meta: Meta{ServerTime: a.serverTime()}})
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// writeError answers err: a store that could not answer is 503 naming the store, a query a store
// rejected is 400, an answer too large to read back is 413, the request's own faults keep their
// status. A caller that went away is not a store failure and is neither counted nor logged as one.
func (a *API) writeError(w http.ResponseWriter, r *http.Request, err error) {
	var (
		ae *apiError
		se *store.Error
		qe *store.QueryError
		te *store.TooLargeError
	)
	detail := ErrorDetail{Code: CodeInternal, Message: "internal error"}
	status := http.StatusInternalServerError
	switch {
	case errors.Is(r.Context().Err(), context.Canceled):
		klog.V(2).Infof("%s %s: the caller went away: %v", r.Method, r.URL.Path, err)
		status, detail = StatusClientClosedRequest, ErrorDetail{Code: CodeInternal, Message: "the caller went away"}
	case errors.As(err, &ae):
		status, detail = ae.status, ErrorDetail{Code: ae.code, Message: ae.msg, Store: ae.store}
	case errors.As(err, &se):
		status = http.StatusServiceUnavailable
		detail = ErrorDetail{Code: CodeStoreUnavailable, Message: se.Error(), Store: se.Store}
		if se.Timeout || errors.Is(r.Context().Err(), context.DeadlineExceeded) {
			detail.Code = CodeStoreTimeout
		}
		a.metrics.storeErrors.WithLabelValues(se.Store, detail.Code).Inc()
		klog.Warningf("%s %s: %v", r.Method, r.URL.Path, err)
	case errors.As(err, &qe):
		status = http.StatusBadRequest
		detail = ErrorDetail{Code: CodeInvalidArgument, Message: qe.Error(), Store: qe.Store}
	case errors.As(err, &te):
		status = http.StatusRequestEntityTooLarge
		detail = ErrorDetail{Code: CodeResultTooLarge, Store: te.Store,
			Message: te.Error() + "; ask for less: a shorter range, a smaller size or fewer fields in _source"}
	default:
		klog.Errorf("%s %s: %v", r.Method, r.URL.Path, err)
	}
	a.writeJSON(w, status, &ErrorBody{Error: detail})
}
