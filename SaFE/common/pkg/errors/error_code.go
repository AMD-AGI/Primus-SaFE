/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package errors

import (
	"fmt"
	"net/http"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

const PrimusPrefix = "Primus."

/*
   5-digit Error Code Convention: [xx][yyy]
   [xx] Business ID (00–99), used to distinguish errors from different business interfaces.
   00: General errors
   01: Workload-related errors
   02: Workspace-related errors
   03: Node-related errors
   [yyy] Error code range (000–999)
*/

// public: 00xxxx
const (
	InternalError         = PrimusPrefix + "00001"
	BadRequest            = PrimusPrefix + "00002"
	Forbidden             = PrimusPrefix + "00003"
	AlreadyExist          = PrimusPrefix + "00004"
	NotFound              = PrimusPrefix + "00005"
	RequestEntityTooLarge = PrimusPrefix + "00006"
	NotImplemented        = PrimusPrefix + "00007"
	QuotaInsufficient     = PrimusPrefix + "00008"
	Unauthorized          = PrimusPrefix + "00009"
	ResourceProcessing    = PrimusPrefix + "00010"
	UserNotRegistered     = PrimusPrefix + "00011"
	StatusConflict        = PrimusPrefix + "00012"
	// RobustAddonNotInstalled signals that the target data cluster doesn't
	// have the primus-robust addon installed (or its Cluster CR lacks the
	// robust-api endpoint annotation), so observability endpoints that
	// depend on robust-analyzer can't be served. The frontend should treat
	// this as a benign "feature unavailable on this cluster" rather than an
	// error — typically by rendering an empty placeholder instead of a
	// red toast.
	RobustAddonNotInstalled = PrimusPrefix + "00050"
	// NoAccess is the refusal of a user whose roles grant nothing but reading the user's own
	// record, to any request for anything else (HTTP 403). It is told apart from the other
	// refusals, which say that a role does not grant one thing, so that a client can show a
	// "no access yet" page for exactly this case and not for a user who holds other access.
	NoAccess = PrimusPrefix + "00051"
	// DataplaneUnavailable is a data plane whose store, or whose dataplane-api, cannot answer.
	DataplaneUnavailable = PrimusPrefix + "00052"
	// DataplaneBusy is a data plane whose dataplane-api serves as many requests as it takes.
	DataplaneBusy = PrimusPrefix + "00053"
)

// workload: 01xxx
const (
	WorkloadNotFound         = PrimusPrefix + "01001"
	ResourceTemplateNotFound = PrimusPrefix + "01002"
)

// workspace: 02xxx
const (
	WorkspaceNotFound = PrimusPrefix + "02001"
)

// node: 03xxx
const (
	NodeNotReady = PrimusPrefix + "03001"
	NodeNotFound = PrimusPrefix + "03002"
)

// IsPrimus returns true if error is primus-error
func IsPrimus(err error) bool {
	if err == nil {
		return false
	}
	return strings.HasPrefix(string(apierrors.ReasonForError(err)), PrimusPrefix)
}

// IsAlreadyExist checks if an error indicates a resource already exists.
func IsAlreadyExist(err error) bool {
	return apierrors.ReasonForError(err) == AlreadyExist
}

// IsBadRequest checks if an error indicates an invalid request.
func IsBadRequest(err error) bool {
	return apierrors.ReasonForError(err) == BadRequest
}

// IsInternal checks if an error is an internal server error.
func IsInternal(err error) bool {
	return apierrors.ReasonForError(err) == InternalError
}

// IsForbidden checks if an error indicates a forbidden operation.
func IsForbidden(err error) bool {
	reason := apierrors.ReasonForError(err)
	return reason == Forbidden || reason == NoAccess
}

// IsNotFound checks if an error indicates a resource was not found.
func IsNotFound(err error) bool {
	reason := apierrors.ReasonForError(err)
	if reason == NotFound || reason == WorkloadNotFound || reason == WorkspaceNotFound ||
		reason == NodeNotFound || reason == ResourceTemplateNotFound {
		return true
	}
	return false
}

// IgnoreFound returns nil if the error is a not-found error, otherwise returns the error.
func IgnoreFound(err error) error {
	if err == nil || IsNotFound(err) {
		return nil
	}
	return err
}

// GetErrorCode extracts the error code from a Primus error.
func GetErrorCode(err error) string {
	if err == nil || !IsPrimus(err) {
		return ""
	}
	return string(apierrors.ReasonForError(err))
}

// NewBadRequest creates a new bad request error with the given message.
func NewBadRequest(message string) *apierrors.StatusError {
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    http.StatusBadRequest,
		Reason:  BadRequest,
		Message: fmt.Sprintf("Bad request. %s", message),
	}}
}

// NewInternalError creates a new internal server error with the given message.
func NewInternalError(message string) *apierrors.StatusError {
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    http.StatusInternalServerError,
		Reason:  InternalError,
		Message: fmt.Sprintf("Internal error. %s", message),
	}}
}

// NewAlreadyExist creates a new "already exists" error with the given message.
func NewAlreadyExist(message string) *apierrors.StatusError {
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    http.StatusConflict,
		Reason:  AlreadyExist,
		Message: message,
	}}
}

// NewForbidden creates a new forbidden error with the given message.
func NewForbidden(message string) *apierrors.StatusError {
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    http.StatusForbidden,
		Reason:  Forbidden,
		Message: message,
	}}
}

// NewNoAccess creates the error (403, reason NoAccess) for a user who holds no access yet.
func NewNoAccess(message string) *apierrors.StatusError {
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    http.StatusForbidden,
		Reason:  NoAccess,
		Message: message,
	}}
}

// NewConflict creates a new conflict error with the given message.
func NewConflict(message string) *apierrors.StatusError {
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    http.StatusConflict,
		Reason:  StatusConflict,
		Message: message,
	}}
}

// NotFoundErrorCode generates a not-found error code for the specified resource kind.
func NotFoundErrorCode(kind string) metav1.StatusReason {
	switch kind {
	case v1.WorkloadKind:
		return WorkloadNotFound
	case v1.ResourceTemplateKind:
		return ResourceTemplateNotFound
	case v1.WorkspaceKind:
		return WorkspaceNotFound
	case v1.NodeKind:
		return NodeNotFound
	default:
		return NotFound
	}
}

// NewNotFound creates a new not-found error for the specified resource.
func NewNotFound(kind, name string) *apierrors.StatusError {
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status: metav1.StatusFailure,
		Code:   http.StatusNotFound,
		Reason: NotFoundErrorCode(kind),
		Details: &metav1.StatusDetails{
			Kind: kind,
			Name: name,
		},
		Message: fmt.Sprintf("%s %s not found.", kind, name),
	}}
}

// NewNotFoundWithMessage creates a new not-found error with a custom message.
func NewNotFoundWithMessage(message string) *apierrors.StatusError {
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    http.StatusNotFound,
		Reason:  NotFound,
		Message: message,
	}}
}

// NewRequestEntityTooLargeError creates a new request entity too large error.
func NewRequestEntityTooLargeError(message string) *apierrors.StatusError {
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    http.StatusRequestEntityTooLarge,
		Reason:  RequestEntityTooLarge,
		Message: fmt.Sprintf("Request entity is too large: %s", message),
	}}
}

// NewQuotaInsufficient creates a new quota insufficient error.
func NewQuotaInsufficient(message string) *apierrors.StatusError {
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    http.StatusServiceUnavailable,
		Reason:  QuotaInsufficient,
		Message: message,
	}}
}

// NewUnauthorized creates a new unauthorized error.
func NewUnauthorized(message string) *apierrors.StatusError {
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    http.StatusUnauthorized,
		Reason:  Unauthorized,
		Message: message,
	}}
}

// NewUserNotRegistered creates a new user not registered error.
func NewUserNotRegistered(userId string) *apierrors.StatusError {
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    http.StatusUnauthorized,
		Reason:  UserNotRegistered,
		Message: fmt.Sprintf("the user(%s) is not registered or invalid userId", userId),
	}}
}

// NewResourceProcessing creates a new resource processing error.
func NewResourceProcessing(message string) *apierrors.StatusError {
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    http.StatusConflict,
		Reason:  ResourceProcessing,
		Message: message,
	}}
}

// NewNotImplemented creates a new not implemented error.
func NewNotImplemented(message string) *apierrors.StatusError {
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    http.StatusNotImplemented,
		Reason:  NotImplemented,
		Message: message,
	}}
}

// NewRobustAddonNotInstalled creates a "robust addon not installed" error.
// HTTP status is 404 so browsers / axios default to not-an-exception handling,
// and the error code is unique enough for frontend special-casing.
func NewRobustAddonNotInstalled(cluster string) *apierrors.StatusError {
	msg := "primus-robust addon is not installed on this cluster; metrics and logs endpoints are unavailable"
	if cluster != "" {
		msg = fmt.Sprintf("primus-robust addon is not installed on cluster %q; metrics and logs endpoints are unavailable", cluster)
	}
	return &apierrors.StatusError{ErrStatus: metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    http.StatusNotFound,
		Reason:  RobustAddonNotInstalled,
		Message: msg,
	}}
}

// IsNonRetryableError checks if an error is non-retryable (cannot be fixed by retrying).
func IsNonRetryableError(err error) bool {
	if err == nil {
		return false
	}
	if IsBadRequest(err) || IsInternal(err) || IsNotFound(err) {
		return true
	}
	if apierrors.IsForbidden(err) || apierrors.IsNotFound(err) {
		return true
	}
	return false
}
