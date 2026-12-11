-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Statistics written by dataplane-api's statistics module (B.9).

-- ALTER TABLE takes an ACCESS EXCLUSIVE lock; waiting behind a long query would block every later
-- read and write of the table, so give up instead and let the next start retry.
SET LOCAL lock_timeout = '5s';

-- An hour in which a dimension had allocated GPUs but no sample is written with no_data set and no
-- utilization, so the gap shows instead of the job moving on in silence.
ALTER TABLE gpu_hourly_stats ADD COLUMN IF NOT EXISTS no_data BOOLEAN NOT NULL DEFAULT FALSE;

-- current_utilization is the 15-minute average of a running workload, written every minute;
-- avg_utilization is the average of the whole run, written once after the workload ended. Both are
-- written by the statistics module only.
ALTER TABLE workload_statistic ADD COLUMN IF NOT EXISTS current_utilization REAL;
ALTER TABLE workload_statistic ADD COLUMN IF NOT EXISTS current_updated_at TIMESTAMPTZ;

-- One row per node, the latest values only.
CREATE TABLE IF NOT EXISTS node_statistic (
    id                  BIGSERIAL PRIMARY KEY,
    node_name           TEXT NOT NULL,
    total_gpus          INT NOT NULL DEFAULT 0,
    allocated_gpus      INT NOT NULL DEFAULT 0,
    avg_utilization_3h  REAL,                      -- percent; NULL without a sample in 3 hours
    current_utilization REAL,                      -- 15-minute average, percent
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_node_statistic UNIQUE (node_name)
);
CREATE INDEX IF NOT EXISTS idx_node_statistic_updated ON node_statistic (updated_at DESC);
