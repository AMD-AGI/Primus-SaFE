/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package workloadsql has the SQL expressions on the workload table that the modules share.
package workloadsql

import amdv1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"

// IsSaFE is true for the row of a SaFE Workload, alias w, whose uid and name are the Workload's: one
// SaFE pushed, or one telemetry-gateway wrote from the labels of the Workload's Pods, which says so
// nowhere in the row. On a cluster SaFE does not push to, every one is the latter. The label has to be
// the row's own uid: the objects on the cluster above such a Pod are linked to it as well.
const IsSaFE = `(COALESCE(w.origin, '') = 'primus-safe' OR COALESCE(w.kind, '') = 'Workload' OR EXISTS (
	SELECT 1 FROM workload_instance_reference sr
	JOIN workload_instances si ON si.infra_type = sr.infra_type AND si.instance_id = sr.instance_id
	WHERE sr.workload_uid = w.uid AND si.labels->>'` + amdv1.WorkloadUidLabel + `' = w.uid))`
