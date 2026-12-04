/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package utils

import (
	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

// AddonReleaseNamespace is the namespace of an Addon's helm release: the one its helm source names, or primus-safe.
func AddonReleaseNamespace(addon *v1.Addon) string {
	if h := addon.Spec.AddonSource.HelmRepository; h != nil && h.Namespace != "" {
		return h.Namespace
	}
	return common.PrimusSafeNamespace
}

// AddonRelease names the helm release an Addon drives, in the form of v1.SuiteRelease. It is "" for an Addon without
// a cluster or a helm source.
func AddonRelease(addon *v1.Addon) string {
	h := addon.Spec.AddonSource.HelmRepository
	if addon.Spec.Cluster == nil || h == nil || h.ReleaseName == "" {
		return ""
	}
	return v1.SuiteRelease(addon.Spec.Cluster.Name, AddonReleaseNamespace(addon), h.ReleaseName)
}
