/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

const (
	WebhookPathPrefix = "amd-primus-safe-v1-"
	DisplayNameRule   = "^[a-z][-a-z0-9\\.]{0,%d}[a-z0-9]$"
	DNSNameRule       = "^[a-z][-a-z0-9]{0,%d}[a-z0-9]$"
	LabelKeyRule      = "^[a-z0-9]([a-zA-Z0-9._-]{0,%d}[a-z0-9])?$"
	DisplayNamePrompt = "the name(%s) must consist of 1 to %d lower case alphanumeric characters or '-' or '.', " +
		"start with an alphabetic character, and end with an alphanumeric character"
	DNSNamePrompt = "the name(%s) must consist of 1 to %d lower case alphanumeric characters or '-', " +
		"start with an alphabetic character, and end with an alphanumeric character"
	LabelKeyPrompt = "the name(%s) must consist of 1 to %d alphanumeric characters or '-' or '.' or '_', " +
		"start and end with an alphanumeric character."
	MinPort = 1
	MaxPort = 65535
)

var (
	LabelKeyRegRule = fmt.Sprintf(LabelKeyRule, commonutils.MaxNameLength-1)
	LabelKeyRegexp  = regexp.MustCompile(LabelKeyRegRule)
)

// generateMutatePath generates the mutation webhook path for a given resource kind.
func generateMutatePath(kind string) string {
	return "/mutate-" + WebhookPathPrefix + strings.ToLower(kind)
}

// generateValidatePath generates the validation webhook path for a given resource kind.
func generateValidatePath(kind string) string {
	return "/validate-" + WebhookPathPrefix + strings.ToLower(kind)
}

// handleError processes and logs errors, returning an appropriate response.
// A nil error is allowed. An error that is or wraps a StatusError is answered with that status,
// whatever else it wraps. Of the errors that carry no StatusError, an infrastructure error is
// answered as an internal error (500) and any other error as a bad request (400).
func handleError(name string, err error) admission.Response {
	if err == nil {
		return admission.Allowed("")
	}
	klog.ErrorS(err, fmt.Sprintf("failed to handle %s webhook", name))
	var apiError *apierrors.StatusError
	if !errors.As(err, &apiError) {
		if isInfrastructureError(err) {
			apiError = commonerrors.NewInternalError(err.Error())
		} else {
			apiError = commonerrors.NewBadRequest(err.Error())
		}
	}
	return admission.Response{
		AdmissionResponse: admissionv1.AdmissionResponse{
			Allowed: false,
			Result:  &apiError.ErrStatus,
		},
	}
}

// isInfrastructureError reports whether err, or an error it wraps, comes from reading the cluster
// rather than from the request: a context deadline or cancellation, a network error,
// a cache that is not started or does not hold the resource, or a kind that cannot be matched
// or is not registered. It does not look at StatusErrors; handleError checks those first.
func isInfrastructureError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var notStarted *cache.ErrCacheNotStarted
	var notCached *cache.ErrResourceNotCached
	if errors.As(err, &notStarted) || errors.As(err, &notCached) {
		return true
	}
	return meta.IsNoMatchError(err) || isNotRegisteredError(err)
}

// isNotRegisteredError reports whether err, or an error it wraps, is a scheme not-registered error.
func isNotRegisteredError(err error) bool {
	if runtime.IsNotRegisteredError(err) {
		return true
	}
	switch wrapped := err.(type) {
	case interface{ Unwrap() error }:
		return isNotRegisteredError(wrapped.Unwrap())
	case interface{ Unwrap() []error }:
		for _, e := range wrapped.Unwrap() {
			if isNotRegisteredError(e) {
				return true
			}
		}
	}
	return false
}

// validateDisplayName validates a display name against the naming rules.
func validateDisplayName(name, workloadKind string) error {
	if name == "" {
		return nil
	}
	maxNameLen := getMaxNameLength(workloadKind)
	displayNameRegexp := regexp.MustCompile(fmt.Sprintf(DisplayNameRule, maxNameLen))
	if !displayNameRegexp.MatchString(name) {
		return commonerrors.NewBadRequest(fmt.Sprintf(DisplayNamePrompt, name, maxNameLen))
	}
	return nil
}

// validateDNSName validates a DNS name against the naming rules.
func validateDNSName(name, workloadKind string) error {
	if name == "" {
		return nil
	}
	maxNameLen := getMaxNameLength(workloadKind)
	dnsNameRegexp := regexp.MustCompile(fmt.Sprintf(DNSNameRule, maxNameLen))
	if !dnsNameRegexp.MatchString(name) {
		return commonerrors.NewBadRequest(fmt.Sprintf(DNSNamePrompt, name, maxNameLen))
	}
	return nil
}

// getMaxNameLength returns the maximum allowed name length based on the workload kind.
func getMaxNameLength(workloadKind string) int {
	switch workloadKind {
	case common.PytorchJobKind, common.UnifiedJobKind, common.AuthoringKind:
		return commonutils.MaxPytorchJobNameLen
	case common.DeploymentKind, common.StatefulSetKind, common.DynamoDeploymentKind, common.CICDGithubRunnerKind:
		return commonutils.MaxDeploymentNameLen
	case common.TorchFTKind:
		return commonutils.MaxTorchFTNameLen
	case common.CICDScaleRunnerSetKind:
		return commonutils.MaxCICDScaleSetNameLen
	case common.RayJobKind:
		return commonutils.MaxRayJobNameLen
	case common.MonarchJob:
		return commonutils.MaxMonarchJobNameLen
	case common.AtomKind, common.SGLangRouterKind:
		return commonutils.MaxAtomNameLen
	default:
		return commonutils.MaxGeneratedNameLength
	}
}

// validateLabels ensures labels are valid.
func validateLabels(labels map[string]string) error {
	for key := range labels {
		if err := validateLabelKey(key); err != nil {
			return err
		}
	}
	return nil
}

// validateLabel ensures label are valid. For keys containing '/', splits by '/' and validates each part separately.
func validateLabelKey(key string) error {
	if key == "" {
		return commonerrors.NewBadRequest("The label key cannot be empty")
	}
	// If key contains '/', split it and validate each part
	parts := strings.Split(key, "/")
	// Only allow one '/' - exactly 2 parts
	if len(parts) > 2 {
		return commonerrors.NewBadRequest(fmt.Sprintf("The label key(%s) contains more than one '/'", key))
	}
	for _, part := range parts {
		LabelKeyRegexp = regexp.MustCompile(LabelKeyRegRule)
		if !LabelKeyRegexp.MatchString(part) {
			return commonerrors.NewBadRequest(fmt.Sprintf(LabelKeyPrompt, part, commonutils.MaxNameLength))
		}
	}
	return nil
}

// validatePort validates that a port number is within the valid range (1-65535).
func validatePort(name string, port int) error {
	if port < MinPort || port > MaxPort {
		return commonerrors.NewBadRequest(
			fmt.Sprintf("The %s port(%d) is invalid and needs to be between %d and %d",
				name, port, MinPort, MaxPort))
	}
	return nil
}
