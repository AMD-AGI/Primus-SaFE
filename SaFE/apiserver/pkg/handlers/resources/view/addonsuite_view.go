/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package view

import (
	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// AddonSuiteItem is one suite in the list.
type AddonSuiteItem struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Paused    bool   `json:"paused"`
	// Ready is true when every selected cluster is Ready.
	Ready bool `json:"ready"`
	// Services are the service names, in the order the suite defines them.
	Services     []string `json:"services"`
	ClusterCount int      `json:"clusterCount"`
	// ClusterPhases counts the clusters in each phase; with a cluster query, that cluster alone.
	ClusterPhases map[string]int `json:"clusterPhases"`
	CreationTime  string         `json:"creationTime"`
}

type ListAddonSuiteResponse struct {
	TotalCount int              `json:"totalCount"`
	Items      []AddonSuiteItem `json:"items"`
}

// AddonSuiteResponse is one suite in detail.
type AddonSuiteResponse struct {
	Name            string                  `json:"name"`
	Namespace       string                  `json:"namespace"`
	Paused          bool                    `json:"paused"`
	Ready           bool                    `json:"ready"`
	CreationTime    string                  `json:"creationTime"`
	ClusterSelector v1.SuiteClusterSelector `json:"clusterSelector"`
	Services        []AddonSuiteService     `json:"services"`
	Clusters        []AddonSuiteCluster     `json:"clusters"`
	Conditions      []AddonSuiteCondition   `json:"conditions"`
}

type AddonSuiteService struct {
	Name string `json:"name"`
	// Namespace of the service's release: its own, or the suite's.
	Namespace string          `json:"namespace"`
	Chart     AddonSuiteChart `json:"chart"`
	DependsOn []string        `json:"dependsOn"`
	Enabled   bool            `json:"enabled"`
}

type AddonSuiteChart struct {
	URL     string `json:"url"`
	Version string `json:"version"`
}

// AddonSuiteCluster is the progress of the suite on one cluster.
type AddonSuiteCluster struct {
	Name    string `json:"name"`
	Phase   string `json:"phase"`
	Message string `json:"message,omitempty"`
	// RetryPending is true from a retry until the controller picks it up.
	RetryPending bool                        `json:"retryPending"`
	Services     []AddonSuiteServiceProgress `json:"services"`
}

// AddonSuiteServiceProgress is one service on one cluster.
type AddonSuiteServiceProgress struct {
	Name    string `json:"name"`
	Phase   string `json:"phase"`
	Addon   string `json:"addon,omitempty"`
	Version string `json:"version,omitempty"`
	Healthy *bool  `json:"healthy,omitempty"`
	// Reason says why a failed service failed: NameConflict, ReleaseConflict, HelmFailed, Timeout, InvalidValues or
	// NamespaceMoved.
	// A retry acts only on Timeout.
	Reason     string `json:"reason,omitempty"`
	Message    string `json:"message,omitempty"`
	StartedAt  string `json:"startedAt,omitempty"`
	FinishedAt string `json:"finishedAt,omitempty"`
}

type AddonSuiteCondition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason"`
	Message            string `json:"message,omitempty"`
	LastTransitionTime string `json:"lastTransitionTime"`
}

type RetryAddonSuiteRequest struct {
	// Cluster whose failed services wait again.
	Cluster string `json:"cluster"`
}
