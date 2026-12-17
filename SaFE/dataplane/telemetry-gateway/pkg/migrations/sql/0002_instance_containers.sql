-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- The containers of a Kubernetes instance and the Pod's own status, as telemetry-gateway's Pod
-- informer last saw them.
--
-- containers: a JSON array with one object per container of the Pod spec, in spec order:
--   name, image, restart_count;
--   current: the container's state now: state (waiting, running or terminated), reason, message,
--     exit_code, signal, started_at, finished_at;
--   last_termination: how the container's previous run ended (Kubernetes'
--     lastState.terminated): exit_code, signal, reason, started_at, finished_at.
-- Times are RFC 3339 in UTC, stamped by the node's kubelet. A key is left out when Kubernetes does not
-- report it; a container the Pod no longer reports keeps what was recorded of it.
--
-- pod_status: a JSON object of what the Pod says of itself, apart from its containers:
--   reason, message: the Pod's status.reason and status.message (Evicted, DeadlineExceeded, ...);
--   disruption_target: the Pod's DisruptionTarget condition, which the control plane sets on a Pod
--     it is about to terminate: type, status, reason (PreemptionByScheduler, EvictionByEvictionAPI,
--     DeletionByTaintManager, DeletionByPodGC, TerminationByKubelet, ...), message,
--     last_transition_time;
--   deletion: requested_at, when the Pod's deletion was requested (deletionTimestamp less the grace
--     period), and phase, the Pod's phase when it was first seen deleting. The first one is kept.
-- Times are RFC 3339 in UTC, the control plane's. A key is left out when the Pod does not report it,
-- and a stored key is never replaced by nothing.
--
-- details stays the owner's spec subset workload-manager writes. Both are NULL for Slurm and Spur
-- instances. Columns only.

-- Adding a column takes an exclusive lock on workload_instances, which robust-api and the push read and
-- write all the time. Waiting for it behind a long reader would queue every later query on the table, so
-- the migration gives up instead, and the gateway tries again when it restarts.
SET LOCAL lock_timeout = '5s';
ALTER TABLE workload_instances ADD COLUMN IF NOT EXISTS containers JSONB;
ALTER TABLE workload_instances ADD COLUMN IF NOT EXISTS pod_status JSONB;
