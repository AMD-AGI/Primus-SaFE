-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- The order dataplane-api pages a workload's training points in, by iteration and id, both ways. It
-- reads each workload uid on its own (a LATERAL per uid), so a page is a range of this index instead
-- of a sort of every point of the workload. idx_tp_workload (workload_id) is a prefix of it and goes.

-- Building the index blocks writes to training_performance while it runs. Waiting for the lock behind
-- a long transaction would queue the collector's writes behind it, so the migration gives up instead,
-- and the gateway tries again when it restarts. The gateway migrates before /healthz answers; the
-- chart's startup probe gives a build on a large table its time.
SET LOCAL lock_timeout = '5s';
CREATE INDEX IF NOT EXISTS idx_tp_workload_iteration ON training_performance (workload_id, iteration, id);
DROP INDEX IF EXISTS idx_tp_workload;
