-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- The containers of a Kubernetes instance, as telemetry-gateway's Pod informer last saw them.
--
-- A JSON array with one object per container of the Pod spec, in spec order:
--   name, image, restart_count;
--   current: the container's state now: state (waiting, running or terminated), reason, message,
--     exit_code, signal, started_at, finished_at;
--   last_termination: how the container's previous run ended (Kubernetes'
--     lastState.terminated): exit_code, signal, reason, started_at, finished_at.
-- Times are RFC 3339 in UTC, stamped by the node's kubelet. A key is left out when Kubernetes does not
-- report it; a container the Pod no longer reports keeps what was recorded of it. details stays the
-- owner's spec subset workload-manager writes. NULL for Slurm and Spur instances. A column only.

ALTER TABLE workload_instances ADD COLUMN IF NOT EXISTS containers JSONB;
