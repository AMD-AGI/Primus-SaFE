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
	"strings"
	"time"

	"k8s.io/klog/v2"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/opensearch"
)

const (
	// DataplaneStoreAPI names dataplane-api itself, or a cluster that cannot be reached, as the store that failed.
	DataplaneStoreAPI = "dataplane-api"
	// DataplaneStoreOpenSearch names the log store, for a search it answered only in part.
	DataplaneStoreOpenSearch = "opensearch"
	// DataplaneDefaultRetryAfter is the wait, in seconds, a busy data plane is reported with when it gives none.
	DataplaneDefaultRetryAfter = 5
)

// DataplaneUnavailable says why a read of a cluster's data plane failed: Primus.00053 with the wait when its
// dataplane-api is busy, otherwise Primus.00052 with the store that did not answer: the one dataplane-api names,
// opensearch for a log search it answered only in part, or dataplane-api when the cluster cannot be reached or has
// no dataplane-api.
func DataplaneUnavailable(err error) (code, store string, retryAfter int) {
	var e *dataplaneclient.Error
	if errors.As(err, &e) {
		if e.StatusCode == http.StatusTooManyRequests {
			retryAfter = int(e.RetryAfter / time.Second)
			if retryAfter <= 0 {
				retryAfter = DataplaneDefaultRetryAfter
			}
			return commonerrors.DataplaneBusy, "", retryAfter
		}
		if e.Store != "" {
			return commonerrors.DataplaneUnavailable, e.Store, 0
		}
		return commonerrors.DataplaneUnavailable, DataplaneStoreAPI, 0
	}
	var partial *opensearch.PartialAnswerError
	if errors.As(err, &partial) {
		return commonerrors.DataplaneUnavailable, DataplaneStoreOpenSearch, 0
	}
	return commonerrors.DataplaneUnavailable, DataplaneStoreAPI, 0
}

// IsDataplaneRefusal tells whether dataplane-api refused the request itself: a 400, 404 or 413 with its error code,
// an answer about the request rather than about the data plane. Only dataplane-api's answers carry a code; the
// kube-apiserver's service proxy answers a cluster without dataplane-api with a 404 of its own, and a dataplane-api
// older than the route answers that it has no such route, which is about the data plane too.
func IsDataplaneRefusal(err error) bool {
	var e *dataplaneclient.Error
	if !errors.As(err, &e) || e.Code == "" || isUnknownRoute(e) {
		return false
	}
	switch e.StatusCode {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusRequestEntityTooLarge:
		return true
	}
	return false
}

// isUnknownRoute tells whether dataplane-api answered that the path is not a route: no_route, or, from a
// dataplane-api older than that code, not_found with "no route METHOD PATH".
func isUnknownRoute(e *dataplaneclient.Error) bool {
	if e.StatusCode != http.StatusNotFound {
		return false
	}
	return e.Code == dataplaneCodeNoRoute || e.Code == dataplaneCodeNotFound && strings.HasPrefix(e.Message, "no route ")
}

// The codes of dataplane-api's answers for a path that is not a route, and for what was asked not being found.
const (
	dataplaneCodeNoRoute  = "no_route"
	dataplaneCodeNotFound = "not_found"
)

// StatusClientClosedRequest answers a caller that went away before the data plane answered, so it is not counted
// as a data plane that cannot be read.
const StatusClientClosedRequest = 499

// DataplaneReadError is the answer to a failed read of a cluster's data plane, what naming what was read.
// dataplane-api's refusal of the request is passed on, as 404 for a 404 and 400 otherwise; a caller that went away
// is answered 499; anything else is DataplaneUnavailableError's 429 Primus.00053 or 503 Primus.00052, whose message
// names only the cluster, and the cause, which can carry the cluster's address, is logged.
func DataplaneReadError(cluster, what string, err error) error {
	var e *dataplaneclient.Error
	if IsDataplaneRefusal(err) && errors.As(err, &e) {
		if e.StatusCode == http.StatusNotFound {
			return commonerrors.NewNotFoundWithMessage(e.Message)
		}
		return commonerrors.NewBadRequest(e.Message)
	}
	if errors.Is(err, context.Canceled) {
		return ClientClosedRequest()
	}
	klog.Warningf("read %s of cluster %s: %v", what, cluster, err)
	return DataplaneUnavailableError(err, fmt.Sprintf("the data plane of cluster %s cannot be read now", cluster))
}

// ClientClosedRequest is the answer to a caller that went away before the data plane answered.
func ClientClosedRequest() *PrimusApiError {
	return &PrimusApiError{HttpCode: StatusClientClosedRequest, ErrorCode: commonerrors.BadRequest,
		ErrorMessage: "the request was cancelled"}
}

// DataplaneUnavailableError is the answer for a data plane that cannot be read now, with message: 429
// Primus.00053 with the wait when it is busy, else 503 Primus.00052 with the store, as DataplaneUnavailable says.
func DataplaneUnavailableError(err error, message string) *PrimusApiError {
	code, store, retryAfter := DataplaneUnavailable(err)
	status := http.StatusServiceUnavailable
	if code == commonerrors.DataplaneBusy {
		status = http.StatusTooManyRequests
	}
	return &PrimusApiError{HttpCode: status, ErrorCode: code, Store: store, RetryAfter: retryAfter, ErrorMessage: message}
}
