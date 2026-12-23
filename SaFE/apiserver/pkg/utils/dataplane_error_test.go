/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package utils

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/opensearch"
)

// A failed read is told apart by what did not answer: a busy dataplane-api, a store it names, a log search answered in
// part, or the cluster or its dataplane-api, which the service proxy's own answers and transport errors are.
func TestDataplaneUnavailable(t *testing.T) {
	for name, tc := range map[string]struct {
		err        error
		code       string
		store      string
		retryAfter int
	}{
		"busy with a wait": {&dataplaneclient.Error{StatusCode: http.StatusTooManyRequests, Code: "busy", RetryAfter: 3 * time.Second},
			commonerrors.DataplaneBusy, "", 3},
		"busy without": {fmt.Errorf("search: %w", &dataplaneclient.Error{StatusCode: http.StatusTooManyRequests}),
			commonerrors.DataplaneBusy, "", DataplaneDefaultRetryAfter},
		"a store": {&dataplaneclient.Error{StatusCode: http.StatusServiceUnavailable, Code: "store_unavailable", Store: "postgres"},
			commonerrors.DataplaneUnavailable, "postgres", 0},
		"the proxy's 404": {&dataplaneclient.Error{StatusCode: http.StatusNotFound, Message: `services "dataplane-api" not found`},
			commonerrors.DataplaneUnavailable, DataplaneStoreAPI, 0},
		"a partial search": {fmt.Errorf("dataplane-api log search: %w", &opensearch.PartialAnswerError{TimedOut: true}),
			commonerrors.DataplaneUnavailable, DataplaneStoreOpenSearch, 0},
		"no answer": {context.DeadlineExceeded, commonerrors.DataplaneUnavailable, DataplaneStoreAPI, 0},
		"no client": {errors.New("no client for cluster c1"), commonerrors.DataplaneUnavailable, DataplaneStoreAPI, 0},
	} {
		code, store, retryAfter := DataplaneUnavailable(tc.err)
		assert.Equal(t, []any{tc.code, tc.store, tc.retryAfter}, []any{code, store, retryAfter}, name)
	}
}

// dataplane-api's refusal of the request is passed on; every other failure is 429 or 503 with the code, and a message
// that names the cluster and not the cause.
func TestDataplaneReadError(t *testing.T) {
	err := DataplaneReadError("c1", "the logs", &dataplaneclient.Error{StatusCode: http.StatusBadRequest, Code: "invalid_argument", Message: "bad sort"})
	assert.True(t, commonerrors.IsBadRequest(err), err)
	err = DataplaneReadError("c1", "the logs", &dataplaneclient.Error{StatusCode: http.StatusRequestEntityTooLarge, Code: "result_too_large", Message: "too large"})
	assert.True(t, commonerrors.IsBadRequest(err), err)
	err = DataplaneReadError("c1", "the logs", fmt.Errorf("x: %w", &dataplaneclient.Error{StatusCode: http.StatusNotFound, Code: "not_found", Message: "no kind"}))
	assert.True(t, commonerrors.IsNotFound(err), err)

	err = DataplaneReadError("c1", "the logs", &dataplaneclient.Error{StatusCode: http.StatusTooManyRequests, RetryAfter: 2 * time.Second})
	assert.Equal(t, &PrimusApiError{HttpCode: http.StatusTooManyRequests, ErrorCode: commonerrors.DataplaneBusy, RetryAfter: 2,
		ErrorMessage: "the data plane of cluster c1 cannot be read now"}, err)
	err = DataplaneReadError("c1", "the logs", errors.New("dial tcp 10.0.0.1:443: connection refused"))
	assert.Equal(t, &PrimusApiError{HttpCode: http.StatusServiceUnavailable, ErrorCode: commonerrors.DataplaneUnavailable,
		Store: DataplaneStoreAPI, ErrorMessage: "the data plane of cluster c1 cannot be read now"}, err)
	assert.False(t, IsDataplaneRefusal(&dataplaneclient.Error{StatusCode: http.StatusNotFound}), "a 404 without a code is the proxy's")
	assert.False(t, IsDataplaneRefusal(errors.New("plain")))
}

// A dataplane-api older than the route answers that it has none, with no_route or, before that code, not_found and
// "no route": the data plane cannot answer, 503, not an answer about the request. A caller that went away is 499.
func TestDataplaneReadErrorOfAnUnknownRouteAndACancelledRead(t *testing.T) {
	for name, err := range map[string]error{
		"no_route":           &dataplaneclient.Error{StatusCode: http.StatusNotFound, Code: "no_route", Message: "no route GET /dataplane/v1/x"},
		"not_found, a route": fmt.Errorf("x: %w", &dataplaneclient.Error{StatusCode: http.StatusNotFound, Code: "not_found", Message: "no route POST /dataplane/v1/logs/search"}),
	} {
		assert.False(t, IsDataplaneRefusal(err), name)
		assert.Equal(t, &PrimusApiError{HttpCode: http.StatusServiceUnavailable, ErrorCode: commonerrors.DataplaneUnavailable,
			Store: DataplaneStoreAPI, ErrorMessage: "the data plane of cluster c1 cannot be read now"}, DataplaneReadError("c1", "the logs", err), name)
	}
	assert.True(t, IsDataplaneRefusal(&dataplaneclient.Error{StatusCode: http.StatusNotFound, Code: "not_found", Message: "no workload w1"}))

	err := DataplaneReadError("c1", "the logs", fmt.Errorf("search: %w", context.Canceled))
	assert.Equal(t, ClientClosedRequest(), err)
	assert.Equal(t, StatusClientClosedRequest, err.(*PrimusApiError).HttpCode)

	assert.Equal(t, &PrimusApiError{HttpCode: http.StatusTooManyRequests, ErrorCode: commonerrors.DataplaneBusy, RetryAfter: DataplaneDefaultRetryAfter,
		ErrorMessage: "busy"}, DataplaneUnavailableError(&dataplaneclient.Error{StatusCode: http.StatusTooManyRequests}, "busy"))
}
