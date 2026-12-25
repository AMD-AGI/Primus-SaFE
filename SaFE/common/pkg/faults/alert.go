/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package faults

import (
	"encoding/json"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// alertMonitorPrefix starts the monitor ID of a Fault from alerts, which goes on with its AlertRule's name. No ID of
// the node checks starts with it.
const alertMonitorPrefix = "alert-"

// AlertMonitorId is the monitor ID of the Faults an AlertRule's alerts make: one per rule and node, as the ID and the
// node name a Fault.
func AlertMonitorId(rule string) string { return alertMonitorPrefix + rule }

// RuleOfMonitorId is the AlertRule a monitor ID of a Fault from alerts names, empty for another ID.
func RuleOfMonitorId(id string) string {
	if rule, ok := strings.CutPrefix(id, alertMonitorPrefix); ok {
		return rule
	}
	return ""
}

// Detail is what the fault table keeps, as JSON, of a Fault from alerts beyond its columns; the object is deleted when
// the Fault ends.
type Detail struct {
	NotIsolatedReason string          `json:"notIsolatedReason,omitempty"`
	Alerts            []v1.FaultAlert `json:"alerts,omitempty"`
	AlertCount        int32           `json:"alertCount,omitempty"`
	RecoveredAt       *metav1.Time    `json:"recoveredAt,omitempty"`
	StoppedBy         string          `json:"stoppedBy,omitempty"`
	StoppedAt         *metav1.Time    `json:"stoppedAt,omitempty"`
}

// EncodeDetail is a Fault's detail as the table keeps it, empty for a Fault that is not from alerts.
func EncodeDetail(f *v1.Fault) string {
	if !f.IsFromAlerts() {
		return ""
	}
	raw, err := json.Marshal(Detail{NotIsolatedReason: f.Spec.NotIsolatedReason, Alerts: f.Status.Alerts, AlertCount: f.Status.AlertCount,
		RecoveredAt: f.Status.RecoveredAt, StoppedBy: f.Spec.StoppedBy, StoppedAt: f.Spec.StoppedAt})
	if err != nil {
		return ""
	}
	return string(raw)
}

// DecodeDetail reads a detail of the table; an empty or a broken one is an empty Detail.
func DecodeDetail(s string) Detail {
	var d Detail
	if s != "" && json.Unmarshal([]byte(s), &d) != nil {
		return Detail{}
	}
	return d
}
