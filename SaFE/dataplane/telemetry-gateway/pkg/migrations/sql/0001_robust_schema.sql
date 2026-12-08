-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- See LICENSE for license information.
--
-- The robust database schema as Primus-Robust shipped it (deploy/k8s/charts/primus-robust-stack/migrations/all.sql
-- at c8144e5). Every statement is idempotent, so it also runs against a database imported from Robust.

-- fault-manager database schema initialization

-- Fault events received from agents
CREATE TABLE IF NOT EXISTS fault_events (
    id              BIGSERIAL PRIMARY KEY,
    node_name       VARCHAR(255) NOT NULL,
    error_code      VARCHAR(50)  NOT NULL,
    category        VARCHAR(50)  NOT NULL,
    check_name      VARCHAR(255) NOT NULL,
    source          VARCHAR(50)  NOT NULL,
    exit_code       INT          NOT NULL,
    severity        VARCHAR(20)  NOT NULL,
    output          TEXT,
    duration        VARCHAR(50),
    event_time      TIMESTAMPTZ  NOT NULL,
    received_at     TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    agent_version   VARCHAR(50),
    labels          JSONB,
    resolved        BOOLEAN      NOT NULL DEFAULT FALSE,
    resolved_at     TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_fault_events_node_name ON fault_events (node_name);
CREATE INDEX IF NOT EXISTS idx_fault_events_category ON fault_events (category);
CREATE INDEX IF NOT EXISTS idx_fault_events_event_time ON fault_events (event_time DESC);
CREATE INDEX IF NOT EXISTS idx_fault_events_resolved ON fault_events (resolved) WHERE resolved = FALSE;
CREATE INDEX IF NOT EXISTS idx_fault_events_node_error ON fault_events (node_name, error_code, resolved);

-- Node registry (shared with resource-manager, metrics-manager, schedule-manager)
CREATE TABLE IF NOT EXISTS node_registry (
    node_name        VARCHAR(255) PRIMARY KEY,
    infra_type       VARCHAR(50)  NOT NULL DEFAULT 'kubernetes',
    health_status    VARCHAR(50)  NOT NULL DEFAULT 'healthy',
    manage_status    VARCHAR(50)  NOT NULL DEFAULT 'unmanaged',
    fault_count      INT          NOT NULL DEFAULT 0,
    healthy_streak   INT          NOT NULL DEFAULT 0,
    last_report_at   TIMESTAMPTZ,
    first_seen_at    TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    flavor_id        VARCHAR(255),
    template_id      VARCHAR(255),
    pool_id          VARCHAR(255),
    unschedulable    BOOLEAN      NOT NULL DEFAULT FALSE,
    resources        JSONB,
    labels           JSONB,
    taints           JSONB,
    agent_connected  BOOLEAN      NOT NULL DEFAULT FALSE,
    updated_at       TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_node_registry_health ON node_registry (health_status);
CREATE INDEX IF NOT EXISTS idx_node_registry_infra ON node_registry (infra_type);
CREATE INDEX IF NOT EXISTS idx_node_registry_manage ON node_registry (manage_status);
CREATE INDEX IF NOT EXISTS idx_node_registry_pool ON node_registry (pool_id);

-- Action log: records all isolation/recovery operations
CREATE TABLE IF NOT EXISTS action_log (
    id               BIGSERIAL PRIMARY KEY,
    node_name        VARCHAR(255) NOT NULL,
    action_type      VARCHAR(50)  NOT NULL,
    infra_type       VARCHAR(50)  NOT NULL,
    trigger_event_id BIGINT,
    detail           JSONB,
    status           VARCHAR(20)  NOT NULL DEFAULT 'pending',
    error_message    TEXT,
    dry_run          BOOLEAN      NOT NULL DEFAULT FALSE,
    created_at       TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    completed_at     TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_action_log_node ON action_log (node_name);
CREATE INDEX IF NOT EXISTS idx_action_log_status ON action_log (status);
CREATE INDEX IF NOT EXISTS idx_action_log_created ON action_log (created_at DESC);

-- Task queue: remediation tasks dispatched to agents
CREATE TABLE IF NOT EXISTS task_queue (
    id              BIGSERIAL PRIMARY KEY,
    task_id         VARCHAR(100) NOT NULL UNIQUE,
    node_name       VARCHAR(255) NOT NULL,
    action          VARCHAR(50)  NOT NULL,
    params          JSONB,
    status          VARCHAR(20)  NOT NULL DEFAULT 'pending',
    trigger_event_id BIGINT,
    result_output   TEXT,
    error_message   TEXT,
    created_at      TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    dispatched_at   TIMESTAMPTZ,
    completed_at    TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_task_queue_node ON task_queue (node_name, status);
CREATE INDEX IF NOT EXISTS idx_task_queue_status ON task_queue (status);

-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Phase B: Faults table — aggregated fault state (counterpart of SaFE Fault CRD)

CREATE TABLE IF NOT EXISTS faults (
    id                BIGSERIAL PRIMARY KEY,
    name              VARCHAR(255) NOT NULL UNIQUE,     -- counterpart of Fault CRD metadata.name
    monitor_id        VARCHAR(255) NOT NULL,            -- counterpart of spec.monitorId (maps to error_code)
    message           TEXT,                              -- counterpart of spec.message
    node_name         VARCHAR(255) NOT NULL,            -- counterpart of spec.node.k8sName
    admin_node_name   VARCHAR(255),                     -- counterpart of spec.node.adminName
    cluster_name      VARCHAR(255),                     -- counterpart of spec.node.clusterName
    action            VARCHAR(255),                     -- counterpart of spec.action
    auto_repair       BOOLEAN NOT NULL DEFAULT TRUE,    -- counterpart of spec.isAutoRepairEnabled
    phase             VARCHAR(50) NOT NULL DEFAULT '',   -- counterpart of status.phase
    trigger_event_id  BIGINT,                           -- FK to fault_events.id
    labels            JSONB,                            -- counterpart of metadata.labels
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at        TIMESTAMPTZ                       -- soft delete
);

CREATE INDEX IF NOT EXISTS idx_faults_node ON faults (node_name);
CREATE INDEX IF NOT EXISTS idx_faults_cluster ON faults (cluster_name);
CREATE INDEX IF NOT EXISTS idx_faults_monitor ON faults (monitor_id);
CREATE INDEX IF NOT EXISTS idx_faults_phase ON faults (phase);
CREATE INDEX IF NOT EXISTS idx_faults_active ON faults (deleted_at) WHERE deleted_at IS NULL;

-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- D1.1: Structured GPU/RDMA device tables + device changelog
-- Consumed by: fault-manager (device report handler), diagapi

CREATE TABLE IF NOT EXISTS gpu_device (
    id          BIGSERIAL PRIMARY KEY,
    node_name   VARCHAR(255) NOT NULL,
    gpu_id      INT NOT NULL,
    gpu_model   VARCHAR(255),
    serial      VARCHAR(255),
    vram_mb     INT,
    pcie_bdf    VARCHAR(50),
    numa_node   INT,
    status      VARCHAR(50) DEFAULT 'active',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT uq_gpu_device UNIQUE (node_name, gpu_id)
);

CREATE INDEX IF NOT EXISTS idx_gpu_device_node ON gpu_device (node_name);
CREATE INDEX IF NOT EXISTS idx_gpu_device_model ON gpu_device (gpu_model);

CREATE TABLE IF NOT EXISTS rdma_device (
    id          BIGSERIAL PRIMARY KEY,
    node_name   VARCHAR(255) NOT NULL,
    ifname      VARCHAR(255) NOT NULL,
    node_guid   VARCHAR(255),
    if_index    INT,
    fw_version  VARCHAR(100),
    node_type   VARCHAR(50),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT uq_rdma_device UNIQUE (node_name, ifname)
);

CREATE INDEX IF NOT EXISTS idx_rdma_device_node ON rdma_device (node_name);

CREATE TABLE IF NOT EXISTS node_device_changelog (
    id          BIGSERIAL PRIMARY KEY,
    node_name   VARCHAR(255) NOT NULL,
    device_type VARCHAR(50) NOT NULL,
    device_id   VARCHAR(255) NOT NULL,
    operation   VARCHAR(20) NOT NULL,
    detail      JSONB,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_ndc_node ON node_device_changelog (node_name);
CREATE INDEX IF NOT EXISTS idx_ndc_created ON node_device_changelog (created_at DESC);
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- workload-manager: Unified workload instances table (K8s + Slurm)

CREATE TABLE IF NOT EXISTS workload_instances (
    id              BIGSERIAL PRIMARY KEY,

    -- Identity (unique per infra_type)
    instance_id     VARCHAR(255) NOT NULL,            -- Slurm: job_id, K8s: pod uid
    infra_type      VARCHAR(50)  NOT NULL DEFAULT 'slurm',  -- "slurm" | "kubernetes"
    name            VARCHAR(255) NOT NULL,            -- Job/workload name
    namespace       VARCHAR(255),                     -- K8s: namespace, Slurm: partition

    -- Ownership
    kind            VARCHAR(100),                     -- K8s: Deployment/Job/StatefulSet, Slurm: "batch"/"interactive"
    parent_id       VARCHAR(255),                     -- K8s: owner uid, Slurm: array job id (if any)
    user_name       VARCHAR(255),                     -- Submitting user
    image           TEXT,                             -- K8s: container image, Slurm: singularity/docker image (if any)

    -- Status
    state           VARCHAR(50) NOT NULL,             -- PENDING/RUNNING/COMPLETED/FAILED/CANCELLED/TIMEOUT
    nodes           TEXT,                             -- Allocated node list "node-01,node-02"

    -- GPU resources
    gpu_allocated   INT DEFAULT 0,                    -- Total GPU count (integer, for easy aggregation)
    gpu_model       VARCHAR(255),                     -- GPU model "MI325X" / "MI300X"
    gres            TEXT,                             -- Raw GPU resource string "gpu:mi325x:8" (Slurm specific)

    -- Execution details
    command         TEXT,                             -- Execution command / submit line
    cpus            INT,                              -- CPU count
    memory          VARCHAR(50),                      -- Memory
    start_time      TIMESTAMPTZ,                      -- Start time
    end_time        TIMESTAMPTZ,                      -- End time
    exit_code       INT,                              -- Exit code
    time_limit      INT,                              -- Time limit (seconds)
    work_dir        TEXT,                             -- Working directory

    -- Metadata
    labels          JSONB,                            -- K8s labels / Slurm job tags
    created_at      TIMESTAMPTZ DEFAULT NOW(),
    updated_at      TIMESTAMPTZ DEFAULT NOW(),

    -- Unique constraint: one instance per (infra_type, instance_id)
    CONSTRAINT uq_workload_instance UNIQUE (infra_type, instance_id)
);

CREATE INDEX IF NOT EXISTS idx_wi_state ON workload_instances (state);
CREATE INDEX IF NOT EXISTS idx_wi_infra ON workload_instances (infra_type);
CREATE INDEX IF NOT EXISTS idx_wi_nodes ON workload_instances USING gin (to_tsvector('simple', nodes));
CREATE INDEX IF NOT EXISTS idx_wi_updated ON workload_instances (updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_wi_user ON workload_instances (user_name);
CREATE INDEX IF NOT EXISTS idx_wi_namespace ON workload_instances (namespace);

-- Workload snapshots: process tree and GPU binding snapshots captured at job start/end.
-- Enables post-mortem analysis after workloads complete.

CREATE TABLE IF NOT EXISTS workload_snapshots (
    id            BIGSERIAL PRIMARY KEY,
    instance_id   VARCHAR(100) NOT NULL,
    node_name     VARCHAR(255) NOT NULL,
    snapshot_type VARCHAR(50)  NOT NULL,  -- process_tree, gpu_binding
    trigger       VARCHAR(50)  NOT NULL DEFAULT 'job_start',  -- job_start, job_end, manual
    data          JSONB        NOT NULL,
    created_at    TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_workload_snapshots_instance ON workload_snapshots (instance_id);
CREATE INDEX IF NOT EXISTS idx_workload_snapshots_node ON workload_snapshots (node_name, created_at DESC);

-- One snapshot per instance per (type, trigger). The K8s watcher reacts to pod
-- events, and its informer resyncs every few minutes, so without this the same
-- start-of-life snapshot would be written again on every resync.
CREATE UNIQUE INDEX IF NOT EXISTS uq_workload_snapshots_instance_type_trigger
    ON workload_snapshots (instance_id, snapshot_type, trigger);
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- D2.2: Pod-level tracking for K8s workloads
-- Consumed by: workload-manager, diagapi

CREATE TABLE IF NOT EXISTS workload_pods (
    id              BIGSERIAL PRIMARY KEY,
    workload_id     VARCHAR(255) NOT NULL,
    pod_uid         VARCHAR(255) NOT NULL,
    pod_name        VARCHAR(255) NOT NULL,
    node_name       VARCHAR(255),
    namespace       VARCHAR(255),
    phase           VARCHAR(50),
    gpu_allocated   INT DEFAULT 0,
    container_image TEXT,
    start_at        TIMESTAMPTZ,
    end_at          TIMESTAMPTZ,
    labels          JSONB,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT uq_workload_pod UNIQUE (workload_id, pod_uid)
);

CREATE INDEX IF NOT EXISTS idx_wp_workload ON workload_pods (workload_id);
CREATE INDEX IF NOT EXISTS idx_wp_pod ON workload_pods (pod_uid);
CREATE INDEX IF NOT EXISTS idx_wp_node ON workload_pods (node_name);
CREATE INDEX IF NOT EXISTS idx_wp_phase ON workload_pods (phase);

CREATE TABLE IF NOT EXISTS workload_pod_devices (
    id          BIGSERIAL PRIMARY KEY,
    pod_uid     VARCHAR(255) NOT NULL,
    container_id VARCHAR(255),
    device_type VARCHAR(50) NOT NULL DEFAULT 'gpu',
    device_id   VARCHAR(255) NOT NULL,
    bound_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_wpd_pod ON workload_pod_devices (pod_uid);
CREATE INDEX IF NOT EXISTS idx_wpd_device ON workload_pod_devices (device_id);

CREATE TABLE IF NOT EXISTS pod_running_periods (
    id          BIGSERIAL PRIMARY KEY,
    pod_uid     VARCHAR(255) NOT NULL,
    gpu_count   INT DEFAULT 0,
    start_at    TIMESTAMPTZ NOT NULL,
    end_at      TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_prp_pod ON pod_running_periods (pod_uid);
CREATE INDEX IF NOT EXISTS idx_prp_range ON pod_running_periods (start_at, end_at);
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- workload_execution: Async operations attached to workloads (RCA, coredump, profiling, etc.)

CREATE TABLE IF NOT EXISTS workload_execution (
    id              BIGSERIAL PRIMARY KEY,

    -- Workload reference
    workload_id     VARCHAR(255) NOT NULL,

    -- Execution type & trigger
    exec_type       VARCHAR(50)  NOT NULL,                -- rca / coredump / profiling / health_check / ...
    trigger_type    VARCHAR(50)  NOT NULL DEFAULT 'auto', -- auto / manual

    -- Status lifecycle: pending -> running -> completed | failed
    status          VARCHAR(50)  NOT NULL DEFAULT 'pending',

    -- Results (type-specific)
    result          JSONB,           -- structured result (e.g. rca_summary.json content for RCA)
    summary         TEXT,            -- one-line human-readable conclusion
    report          TEXT,            -- detailed report (markdown)
    error_message   TEXT,            -- error details if the execution itself failed

    -- Extensible metadata per exec_type
    metadata        JSONB,           -- tokens_used, iterations, duration_sec, model_used, affected_nodes, ...

    -- Timestamps
    created_at      TIMESTAMPTZ DEFAULT NOW(),
    completed_at    TIMESTAMPTZ
);

-- Only one active (pending/running) execution per workload + type at a time.
-- Completed/failed records are not constrained, allowing re-runs.
CREATE UNIQUE INDEX IF NOT EXISTS idx_workload_exec_active
    ON workload_execution(workload_id, exec_type)
    WHERE status IN ('pending', 'running');

CREATE INDEX IF NOT EXISTS idx_workload_exec_workload ON workload_execution(workload_id);
CREATE INDEX IF NOT EXISTS idx_workload_exec_type_status ON workload_execution(exec_type, status);
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Lens data plane integration: add owner-level metadata to workload tables.
--
-- workload_instances.labels: semantics changes from pod-level to owner-level
-- workload_instances.annotations: NEW - owner-level annotations (JSONB)
-- workload_instances.details: NEW - owner spec subset (JSONB)
-- workload_pods.annotations: NEW - pod-level annotations (JSONB)

ALTER TABLE workload_instances ADD COLUMN IF NOT EXISTS annotations JSONB;
ALTER TABLE workload_instances ADD COLUMN IF NOT EXISTS details JSONB;

CREATE INDEX IF NOT EXISTS idx_wi_annotations ON workload_instances USING gin (annotations);
CREATE INDEX IF NOT EXISTS idx_wi_labels ON workload_instances USING gin (labels);

ALTER TABLE workload_pods ADD COLUMN IF NOT EXISTS annotations JSONB;
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Training performance data (unified model for log/wandb/tensorflow sources)
-- Consumed by: training-analyzer, aggregator, API

CREATE TABLE IF NOT EXISTS training_performance (
    id              BIGSERIAL PRIMARY KEY,
    workload_id     VARCHAR(255) NOT NULL,
    node_name       VARCHAR(255),
    data_source     VARCHAR(50) NOT NULL DEFAULT 'log',  -- "log" / "wandb" / "tensorflow"
    iteration       INT NOT NULL DEFAULT 0,
    serial          INT NOT NULL DEFAULT 0,              -- run serial for multi-run workloads
    performance     JSONB,                               -- dynamic metric key-value pairs
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT uq_training_perf UNIQUE (workload_id, data_source, serial, iteration)
);

CREATE INDEX IF NOT EXISTS idx_tp_workload ON training_performance (workload_id);
CREATE INDEX IF NOT EXISTS idx_tp_source ON training_performance (data_source);
CREATE INDEX IF NOT EXISTS idx_tp_created ON training_performance (created_at DESC);
CREATE INDEX IF NOT EXISTS idx_tp_workload_source ON training_performance (workload_id, data_source);

-- Training log pattern rules (DB-driven configurable regex engine)
-- Consumed by: training-analyzer logparser module

CREATE TABLE IF NOT EXISTS training_log_pattern (
    id              BIGSERIAL PRIMARY KEY,
    name            VARCHAR(255),
    pattern         TEXT NOT NULL,                        -- regex with named capture groups
    pattern_type    VARCHAR(50) NOT NULL,                 -- "performance" / "training_event" / "checkpoint_event" / "blacklist"
    event_subtype   VARCHAR(100),                         -- e.g. "start_training", "save", "load"
    framework       VARCHAR(100),                         -- informational, does not affect matching
    priority        INT NOT NULL DEFAULT 0,               -- higher = matched first
    confidence      FLOAT NOT NULL DEFAULT 1.0,
    enabled         BOOLEAN NOT NULL DEFAULT TRUE,
    hit_count       BIGINT NOT NULL DEFAULT 0,            -- runtime hit statistics
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_tlp_type ON training_log_pattern (pattern_type);
CREATE INDEX IF NOT EXISTS idx_tlp_enabled ON training_log_pattern (enabled) WHERE enabled = TRUE;

-- Training events (start/end training, checkpoint save/load)
-- Consumed by: training-analyzer

CREATE TABLE IF NOT EXISTS training_events (
    id                  BIGSERIAL PRIMARY KEY,
    workload_id         VARCHAR(255) NOT NULL,
    node_name           VARCHAR(255),
    event_type          VARCHAR(100) NOT NULL,  -- "StartTrain", "EndTrain", "CheckpointSave", "CheckpointLoad"
    serial              INT NOT NULL DEFAULT 0,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_te_workload ON training_events (workload_id);
CREATE INDEX IF NOT EXISTS idx_te_type ON training_events (event_type);
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Workload intent analysis (unified Detection + Intent from Lens ai-advisor)
-- Consumed by: training-analyzer advisor module, diagapi

CREATE TABLE IF NOT EXISTS workload_intent (
    workload_id    VARCHAR(255) PRIMARY KEY,
    evidence       JSONB NOT NULL DEFAULT '{}',
    result         JSONB,
    status         VARCHAR(50) NOT NULL DEFAULT 'pending',
    layers_used    JSONB DEFAULT '[]',
    confidence     REAL NOT NULL DEFAULT 0,
    analysis_mode  VARCHAR(50),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_wi_status ON workload_intent (status);
CREATE INDEX IF NOT EXISTS idx_wi_updated ON workload_intent (updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_wi_confidence ON workload_intent (confidence) WHERE confidence > 0;

-- Hyperparameters collected from multiple sources (TensorBoard, WandB, config, cmdline)
-- Consumed by: training-analyzer advisor module, diagapi

CREATE TABLE IF NOT EXISTS workload_hyperparameters (
    id           BIGSERIAL PRIMARY KEY,
    workload_id  VARCHAR(255) NOT NULL,
    source       VARCHAR(50) NOT NULL,
    category     VARCHAR(100),
    params       JSONB NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_whp_workload ON workload_hyperparameters (workload_id);
CREATE INDEX IF NOT EXISTS idx_whp_source ON workload_hyperparameters (workload_id, source);
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- D3.1: Workspace resource grouping
-- Consumed by: workspace sync module, diagapi

CREATE TABLE IF NOT EXISTS workspace (
    name        VARCHAR(255) PRIMARY KEY,
    gpu_model   VARCHAR(255),
    gpu_quota   INT DEFAULT 0,
    description TEXT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS workspace_node_mapping (
    id              BIGSERIAL PRIMARY KEY,
    workspace_name  VARCHAR(255) NOT NULL,
    node_name       VARCHAR(255) NOT NULL,
    assigned_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT uq_ws_node UNIQUE (workspace_name, node_name)
);

CREATE INDEX IF NOT EXISTS idx_wnm_workspace ON workspace_node_mapping (workspace_name);
CREATE INDEX IF NOT EXISTS idx_wnm_node ON workspace_node_mapping (node_name);

CREATE TABLE IF NOT EXISTS workspace_node_mapping_history (
    id              BIGSERIAL PRIMARY KEY,
    workspace_name  VARCHAR(255) NOT NULL,
    node_name       VARCHAR(255) NOT NULL,
    action          VARCHAR(20) NOT NULL,
    start_at        TIMESTAMPTZ NOT NULL,
    end_at          TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_wnmh_workspace ON workspace_node_mapping_history (workspace_name);
CREATE INDEX IF NOT EXISTS idx_wnmh_range ON workspace_node_mapping_history (start_at, end_at);
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- D4.1: GPU aggregation pre-computation tables
-- Consumed by: aggregator module, diagapi

CREATE TABLE IF NOT EXISTS gpu_hourly_stats (
    id              BIGSERIAL PRIMARY KEY,
    dimension_type  VARCHAR(50) NOT NULL,
    dimension_value VARCHAR(255) NOT NULL,
    stat_hour       TIMESTAMPTZ NOT NULL,
    total_gpus      INT DEFAULT 0,
    allocated_gpus  INT DEFAULT 0,
    allocation_rate REAL DEFAULT 0,
    avg_utilization REAL DEFAULT 0,
    p50_utilization REAL DEFAULT 0,
    p90_utilization REAL DEFAULT 0,
    p95_utilization REAL DEFAULT 0,
    total_gpu_hours REAL DEFAULT 0,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT uq_gpu_hourly UNIQUE (dimension_type, dimension_value, stat_hour)
);

CREATE INDEX IF NOT EXISTS idx_ghs_dimension ON gpu_hourly_stats (dimension_type, dimension_value);
CREATE INDEX IF NOT EXISTS idx_ghs_hour ON gpu_hourly_stats (stat_hour DESC);

CREATE TABLE IF NOT EXISTS cluster_overview_cache (
    id                BIGSERIAL PRIMARY KEY,
    total_nodes       INT DEFAULT 0,
    total_gpus        INT DEFAULT 0,
    allocated_gpus    INT DEFAULT 0,
    running_workloads INT DEFAULT 0,
    healthy_nodes     INT DEFAULT 0,
    faulted_nodes     INT DEFAULT 0,
    avg_utilization   REAL DEFAULT 0,
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS workload_statistic (
    workload_id     VARCHAR(255) PRIMARY KEY,
    avg_utilization REAL DEFAULT 0,
    p50_utilization REAL DEFAULT 0,
    p90_utilization REAL DEFAULT 0,
    p95_utilization REAL DEFAULT 0,
    gpu_hours       REAL DEFAULT 0,
    stat_start      TIMESTAMPTZ,
    stat_end        TIMESTAMPTZ,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_ws_updated ON workload_statistic (updated_at DESC);
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- D5.1: Alert system tables
-- Consumed by: telemetry-gateway (alert receiver), diagapi

CREATE TABLE IF NOT EXISTS alert_events (
    id          BIGSERIAL PRIMARY KEY,
    alert_name  VARCHAR(255) NOT NULL,
    severity    VARCHAR(20) NOT NULL DEFAULT 'warning',
    status      VARCHAR(20) NOT NULL DEFAULT 'firing',
    source      VARCHAR(50) NOT NULL DEFAULT 'metric',
    workload_id VARCHAR(255),
    node_name   VARCHAR(255),
    message     TEXT,
    labels      JSONB DEFAULT '{}',
    fired_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    resolved_at TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_ae_status ON alert_events (status);
CREATE INDEX IF NOT EXISTS idx_ae_severity ON alert_events (severity);
CREATE INDEX IF NOT EXISTS idx_ae_node ON alert_events (node_name);
CREATE INDEX IF NOT EXISTS idx_ae_workload ON alert_events (workload_id);
CREATE INDEX IF NOT EXISTS idx_ae_fired ON alert_events (fired_at DESC);
CREATE INDEX IF NOT EXISTS idx_ae_name_status ON alert_events (alert_name, status);

CREATE TABLE IF NOT EXISTS alert_rules (
    id          BIGSERIAL PRIMARY KEY,
    name        VARCHAR(255) NOT NULL UNIQUE,
    type        VARCHAR(20) NOT NULL,
    severity    VARCHAR(20) NOT NULL DEFAULT 'warning',
    enabled     BOOLEAN NOT NULL DEFAULT TRUE,
    config      JSONB NOT NULL DEFAULT '{}',
    description TEXT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_ar_type ON alert_rules (type);
CREATE INDEX IF NOT EXISTS idx_ar_enabled ON alert_rules (enabled) WHERE enabled = TRUE;

CREATE TABLE IF NOT EXISTS alert_silences (
    id          BIGSERIAL PRIMARY KEY,
    rule_name   VARCHAR(255) NOT NULL,
    reason      TEXT,
    start_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    end_at      TIMESTAMPTZ NOT NULL,
    created_by  VARCHAR(255),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_as_rule ON alert_silences (rule_name);
CREATE INDEX IF NOT EXISTS idx_as_active ON alert_silences (start_at, end_at);
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- P5 Aggregator: GPU utilization cache + aggregation state
-- Depends on: 007_gpu_aggregation.sql (gpu_hourly_stats, cluster_overview_cache, workload_statistic)

-- Four-level GPU utilization cache (realtime / 1h / 6h / 24h)
CREATE TABLE IF NOT EXISTS gpu_util_cache (
    workload_id  VARCHAR(255) NOT NULL,
    "window"     VARCHAR(10)  NOT NULL,  -- 'realtime' / '1h' / '6h' / '24h'
    utilization  FLOAT,
    updated_at   TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    PRIMARY KEY (workload_id, "window")
);

CREATE INDEX IF NOT EXISTS idx_guc_updated ON gpu_util_cache (updated_at DESC);

-- Aggregation state tracking (persists last_processed_hour across restarts)
CREATE TABLE IF NOT EXISTS aggregation_state (
    key        VARCHAR(100) PRIMARY KEY,
    value      VARCHAR(255) NOT NULL,
    updated_at TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Log pattern auto-discovery support
-- Consumed by: training-analyzer logdiscovery module

-- Track the origin of patterns (manual vs auto-discovered)
ALTER TABLE training_log_pattern ADD COLUMN IF NOT EXISTS source VARCHAR(50) NOT NULL DEFAULT 'manual';
CREATE INDEX IF NOT EXISTS idx_tlp_source ON training_log_pattern (source);

-- Scan state tracking to avoid re-processing
CREATE TABLE IF NOT EXISTS log_discovery_scan_state (
    id              BIGSERIAL PRIMARY KEY,
    workload_id     VARCHAR(255) NOT NULL,
    last_scan_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    unmatched_count INT NOT NULL DEFAULT 0,
    patterns_created INT NOT NULL DEFAULT 0,

    CONSTRAINT uq_scan_state_workload UNIQUE (workload_id)
);

CREATE INDEX IF NOT EXISTS idx_ldss_workload ON log_discovery_scan_state (workload_id);
CREATE INDEX IF NOT EXISTS idx_ldss_last_scan ON log_discovery_scan_state (last_scan_at DESC);
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Workspace node change tracking: records node added/removed events.

CREATE TABLE IF NOT EXISTS workspace_node_changelog (
    id              BIGSERIAL PRIMARY KEY,
    workspace_name  TEXT NOT NULL,
    node_name       TEXT NOT NULL,
    operation       TEXT NOT NULL,  -- 'added' / 'removed'
    detail          TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_ws_changelog_ws
    ON workspace_node_changelog (workspace_name, created_at DESC);
-- Alert system extensions for Lens data plane compatibility.

ALTER TABLE alert_events ADD COLUMN IF NOT EXISTS labels JSONB;
CREATE INDEX IF NOT EXISTS idx_ae_labels ON alert_events USING gin (labels);

CREATE TABLE IF NOT EXISTS alert_rule_templates (
    id          BIGSERIAL PRIMARY KEY,
    name        VARCHAR(255) NOT NULL UNIQUE,
    description TEXT,
    severity    VARCHAR(50) NOT NULL DEFAULT 'warning',
    config      JSONB NOT NULL DEFAULT '{}',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS alert_rule_advices (
    id          BIGSERIAL PRIMARY KEY,
    name        VARCHAR(255) NOT NULL,
    description TEXT,
    severity    VARCHAR(50) NOT NULL DEFAULT 'warning',
    type        VARCHAR(50) NOT NULL DEFAULT 'metric',
    config      JSONB NOT NULL DEFAULT '{}',
    reason      TEXT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS notification_channels (
    id          BIGSERIAL PRIMARY KEY,
    name        VARCHAR(255) NOT NULL,
    type        VARCHAR(50) NOT NULL,
    config      JSONB NOT NULL DEFAULT '{}',
    enabled     BOOLEAN NOT NULL DEFAULT true,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_nc_type ON notification_channels (type);
-- gpu_workload: stores workload CRD information synced from the management plane.
-- Previously written by Lens adapter, now received via POST /api/v1/workloads/sync.
CREATE TABLE IF NOT EXISTS gpu_workload (
    id              BIGSERIAL PRIMARY KEY,
    uid             TEXT NOT NULL UNIQUE,
    name            TEXT NOT NULL,
    workspace       TEXT NOT NULL DEFAULT '',
    kind            TEXT NOT NULL DEFAULT 'Workload',
    phase           TEXT NOT NULL DEFAULT '',
    gpu_request     INTEGER NOT NULL DEFAULT 0,
    parent_uid      TEXT,
    parent_workload_label TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ,
    end_at          TIMESTAMPTZ,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at      TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_gpu_workload_workspace ON gpu_workload (workspace);
CREATE INDEX IF NOT EXISTS idx_gpu_workload_phase ON gpu_workload (phase) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_gpu_workload_parent_uid ON gpu_workload (parent_uid) WHERE parent_uid IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_gpu_workload_parent_label ON gpu_workload (parent_workload_label) WHERE parent_workload_label != '';

-- workload_pod_reference: maps workload UIDs to pod UIDs with node placement.
-- Used for parent/child pod ref aggregation.
CREATE TABLE IF NOT EXISTS workload_pod_reference (
    id              BIGSERIAL PRIMARY KEY,
    workload_uid    TEXT NOT NULL,
    pod_uid         TEXT NOT NULL,
    pod_name        TEXT NOT NULL DEFAULT '',
    pod_namespace   TEXT NOT NULL DEFAULT '',
    node_name       TEXT NOT NULL DEFAULT '',
    gpu_count       INTEGER NOT NULL DEFAULT 0,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (workload_uid, pod_uid)
);

CREATE INDEX IF NOT EXISTS idx_workload_pod_ref_workload ON workload_pod_reference (workload_uid);

-- namespace_info: workspace metadata maintained by the node reconciler.
CREATE TABLE IF NOT EXISTS namespace_info (
    id              BIGSERIAL PRIMARY KEY,
    name            TEXT NOT NULL UNIQUE,
    gpu_model       TEXT NOT NULL DEFAULT '',
    gpu_resource    TEXT NOT NULL DEFAULT '',
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- node_namespace_mapping: tracks which nodes belong to which namespace/workspace.
CREATE TABLE IF NOT EXISTS node_namespace_mapping (
    id              BIGSERIAL PRIMARY KEY,
    node_name       TEXT NOT NULL,
    namespace_name  TEXT NOT NULL,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (node_name, namespace_name)
);

CREATE INDEX IF NOT EXISTS idx_node_ns_mapping_ns ON node_namespace_mapping (namespace_name);

-- node_namespace_mapping_history: historical record of node-namespace assignments.
CREATE TABLE IF NOT EXISTS node_namespace_mapping_history (
    id              BIGSERIAL PRIMARY KEY,
    node_name       TEXT NOT NULL,
    namespace_name  TEXT NOT NULL,
    action          TEXT NOT NULL DEFAULT 'assign',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_node_ns_history_node ON node_namespace_mapping_history (node_name);
CREATE INDEX IF NOT EXISTS idx_node_ns_history_ns ON node_namespace_mapping_history (namespace_name);

-- nodes: K8s node inventory with labels (workspace/namespace mapping source).
-- Consumed by robust-api node-reconciler to populate namespace_info and
-- node_namespace_mapping. Producer is expected to be a node-label syncer
-- (e.g. workload-manager node informer) that upserts one row per node.
CREATE TABLE IF NOT EXISTS nodes (
    id              BIGSERIAL PRIMARY KEY,
    node_name       TEXT NOT NULL UNIQUE,
    labels          JSONB,
    annotations     JSONB,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_nodes_updated ON nodes (updated_at DESC);
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.

CREATE TABLE IF NOT EXISTS intent_flywheel_task (
    id          BIGSERIAL PRIMARY KEY,
    workload_id VARCHAR(255) NOT NULL,
    task_type   VARCHAR(50) NOT NULL,
    status      VARCHAR(50) NOT NULL DEFAULT 'pending',
    payload     JSONB,
    result      JSONB,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_flywheel_status ON intent_flywheel_task (status);
CREATE INDEX IF NOT EXISTS idx_flywheel_workload ON intent_flywheel_task (workload_id);

-- =====================================================================
-- ADR 0003: GPU observability five-layer model.
-- New generic tables (device / workload_instance_device / workload /
-- workload_instance_reference). They coexist with the legacy
-- gpu_device / rdma_device / workload_pod_devices / gpu_workload /
-- workload_pod_reference tables during migration; dedup at the end.
-- Tables + indexes only (no FK / view / trigger).
-- =====================================================================

-- device: generic physical device truth (gpu | rdma | pcie | rack ...)
CREATE TABLE IF NOT EXISTS device (
    id          BIGSERIAL PRIMARY KEY,
    node_name   TEXT NOT NULL,
    device_type TEXT NOT NULL,                 -- 'gpu' | 'rdma' | 'pcie' | 'rack' ...
    address     TEXT NOT NULL,                 -- PCIe: BDF; otherwise device-class locator
    serial      TEXT,
    uuid        TEXT,
    model       TEXT,
    vendor      TEXT,
    numa_node   INT,
    attributes  JSONB,                         -- type-specific: gpu{index,vram_mb}, rdma{ifname,guid} ...
    status      TEXT NOT NULL DEFAULT 'active',
    first_seen  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_device UNIQUE (node_name, device_type, address)
);
CREATE INDEX IF NOT EXISTS idx_device_node_type ON device (node_name, device_type);

-- workload_instance_device: instance -> device association (address-anchored, no
-- device-type specialization). Named pod_device until the pod-grain tables were
-- retired; instance_id joins workload_instances.instance_id, which for Kubernetes
-- is the pod UID. Renamed in place here rather than in a later migration because
-- this file is re-applied wholesale: a CREATE TABLE IF NOT EXISTS would otherwise
-- materialize an empty new table before the rename could run.
DO $$
BEGIN
    IF to_regclass('public.pod_device') IS NOT NULL
       AND to_regclass('public.workload_instance_device') IS NULL THEN
        ALTER TABLE pod_device RENAME TO workload_instance_device;
        ALTER TABLE workload_instance_device RENAME COLUMN pod_uid TO instance_id;
        ALTER TABLE workload_instance_device RENAME CONSTRAINT uq_pod_device TO uq_wid;
        ALTER INDEX IF EXISTS idx_pod_device_node_addr RENAME TO idx_wid_node_addr;
        ALTER INDEX IF EXISTS idx_pod_device_active RENAME TO idx_wid_active;
        ALTER SEQUENCE IF EXISTS pod_device_id_seq RENAME TO workload_instance_device_id_seq;
    END IF;
END $$;

CREATE TABLE IF NOT EXISTS workload_instance_device (
    id           BIGSERIAL PRIMARY KEY,
    instance_id  TEXT NOT NULL,                -- workload_instances.instance_id (logical, no FK)
    container_id TEXT NOT NULL DEFAULT '',
    node_name    TEXT NOT NULL,
    device_id    BIGINT NOT NULL,              -- references device.id (logical, no FK)
    address      TEXT NOT NULL,                -- denormalized device.address; the metric-join anchor
    start_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    end_at       TIMESTAMPTZ,
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_wid UNIQUE (instance_id, device_id)
);
CREATE INDEX IF NOT EXISTS idx_wid_node_addr ON workload_instance_device (node_name, address);
CREATE INDEX IF NOT EXISTS idx_wid_active ON workload_instance_device (instance_id) WHERE end_at IS NULL;

-- workload: multi-level workload entities
CREATE TABLE IF NOT EXISTS workload (
    id          BIGSERIAL PRIMARY KEY,
    uid         TEXT NOT NULL,
    infra_type  TEXT NOT NULL,                 -- platform: 'kubernetes' | 'slurm'
    kind        TEXT,                          -- object type: PyTorchJob/Job/RayCluster/Deployment/Workload | batch/interactive
    name        TEXT,
    namespace   TEXT,
    parent_uid  TEXT,                          -- immediate parent ('' / NULL if root)
    root_uid    TEXT,                          -- top ancestor (convenience for roll-up)
    user_name   TEXT,
    labels      JSONB,
    annotations JSONB,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at  TIMESTAMPTZ,
    CONSTRAINT uq_workload UNIQUE (uid)
);
CREATE INDEX IF NOT EXISTS idx_workload_parent ON workload (parent_uid);
CREATE INDEX IF NOT EXISTS idx_workload_ns ON workload (namespace);

-- workload_instance_reference: instance -> every ancestor workload (flat mapping)
CREATE TABLE IF NOT EXISTS workload_instance_reference (
    id           BIGSERIAL PRIMARY KEY,
    infra_type   TEXT NOT NULL,
    -- one node's share of the work: pod UID (k8s) / "<job id>:<node>" (slurm,
    -- which writes a row per node a job occupies rather than one per job)
    instance_id  TEXT NOT NULL,
    workload_uid TEXT NOT NULL,
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_wir UNIQUE (infra_type, instance_id, workload_uid)
);
CREATE INDEX IF NOT EXISTS idx_wir_workload ON workload_instance_reference (workload_uid);
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Node GPU capacity + single active workspace association per node.
-- Producer: workload-manager k8s_watcher node informer (upserts nodes + the
-- workspace_node_mapping association via a label strategy). Capacity feeds the
-- per-workspace GPU occupancy-rate metric.

-- GPU configuration columns on the node inventory (labels/annotations already
-- present as JSONB). gpu_count is the per-node total GPU capacity.
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS gpu_count    INT  NOT NULL DEFAULT 0;
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS gpu_model    TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS gpu_resource TEXT NOT NULL DEFAULT '';

-- CPU/memory capacity columns on the node inventory, mirroring the GPU columns.
-- Populated by the workload-manager node informer; used to aggregate per-workspace
-- CPU/mem supply for the capacity report.
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS cpu_capacity   INT    NOT NULL DEFAULT 0;
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS mem_capacity_mb BIGINT NOT NULL DEFAULT 0;

-- A node belongs to at most one workspace at a time. Drop any legacy duplicate
-- rows (keep the newest) so the unique index below can be created, then enforce
-- one active association per node.
DELETE FROM workspace_node_mapping a
USING workspace_node_mapping b
WHERE a.node_name = b.node_name AND a.id < b.id;
CREATE UNIQUE INDEX IF NOT EXISTS uq_wnm_node_active ON workspace_node_mapping (node_name);

-- Notification templates: user-managed, per-rule notification card/payload
-- templates rendered as Go text/templates at notification time. Rules reference a
-- template via alert_rules.config.template_id; the per-channel-type is_default row
-- is the editable fallback (so the default layout is not hardcoded).
CREATE TABLE IF NOT EXISTS notification_templates (
    id           BIGSERIAL PRIMARY KEY,
    name         VARCHAR(255) NOT NULL UNIQUE,
    channel_type VARCHAR(50) NOT NULL DEFAULT 'teams',
    body         TEXT NOT NULL,
    description  TEXT,
    is_default   BOOLEAN NOT NULL DEFAULT FALSE,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_nt_channel_type ON notification_templates (channel_type);
CREATE UNIQUE INDEX IF NOT EXISTS idx_nt_default_per_type
    ON notification_templates (channel_type) WHERE is_default;
INSERT INTO notification_templates (name, channel_type, body, description, is_default)
VALUES (
    'default-teams-card',
    'teams',
    '{"type":"message","attachments":[{"contentType":"application/vnd.microsoft.card.adaptive","content":{"$schema":"http://adaptivecards.io/schemas/adaptive-card.json","type":"AdaptiveCard","version":"1.4","body":[{"type":"Container","bleed":true,"style":{{.SeverityColor | tojson}},"items":[{"type":"TextBlock","text":{{printf "Robust Alert: %s" .AlertName | tojson}},"weight":"Bolder","size":"Large","wrap":true}]},{"type":"FactSet","facts":[{"title":"Cluster","value":{{.Cluster | tojson}}},{"title":"Component","value":{{.Component | tojson}}},{"title":"Severity","value":{{.Severity | tojson}}},{"title":"Status","value":{{.Status | tojson}}},{"title":"Source","value":{{.Source | tojson}}},{"title":"Node","value":{{.NodeName | tojson}}},{"title":"Fired At","value":{{.FiredAt | tojson}}}]}]}}]}',
    'Default Teams adaptive card (editable). Rendered when a rule/channel has no custom template.',
    TRUE
)
ON CONFLICT (name) DO NOTHING;

-- Notification deliveries: one row per (alert, channel) delivery outcome so
-- operators can see whether a notification actually reached its channel.
CREATE TABLE IF NOT EXISTS notification_deliveries (
    id           BIGSERIAL PRIMARY KEY,
    alert_name   VARCHAR(255) NOT NULL,
    node_name    VARCHAR(255),
    channel_id   BIGINT,
    channel_name VARCHAR(255),
    channel_type VARCHAR(50),
    status       VARCHAR(20) NOT NULL,
    http_status  INT,
    attempts     INT NOT NULL DEFAULT 1,
    error        TEXT,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_nd_alert ON notification_deliveries (alert_name, node_name);
CREATE INDEX IF NOT EXISTS idx_nd_channel ON notification_deliveries (channel_id);
CREATE INDEX IF NOT EXISTS idx_nd_created ON notification_deliveries (created_at DESC);

-- =====================================================================
-- P0: DB-driven workload orchestration (intent plane).
-- Source: workload-manager/deploy/migrations/007_workload_orchestration.sql
-- Tables + indexes only (no FK / view / function / trigger).
-- =====================================================================

CREATE TABLE IF NOT EXISTS workload_spec (
    id                 BIGSERIAL PRIMARY KEY,
    uid                TEXT NOT NULL,
    name               TEXT NOT NULL,
    namespace          TEXT NOT NULL DEFAULT 'default',
    workspace          TEXT NOT NULL DEFAULT '',
    infra_type         TEXT NOT NULL,
    kind               TEXT NOT NULL DEFAULT 'batch',
    user_name          TEXT NOT NULL DEFAULT '',
    priority           INT  NOT NULL DEFAULT 0,
    replicas           INT  NOT NULL DEFAULT 1,
    gpu_per_replica    INT  NOT NULL DEFAULT 0,
    cpu_per_replica    INT  NOT NULL DEFAULT 0,
    mem_mb_per_replica INT  NOT NULL DEFAULT 0,
    gpu_model          TEXT NOT NULL DEFAULT '',
    image              TEXT NOT NULL DEFAULT '',
    command            TEXT NOT NULL DEFAULT '',
    placement          JSONB,
    template           JSONB,
    ttl_seconds        INT  NOT NULL DEFAULT 0,
    revision           INT  NOT NULL DEFAULT 1,
    labels             JSONB,
    annotations        JSONB,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_workload_spec_uid UNIQUE (uid)
);
CREATE INDEX IF NOT EXISTS idx_workload_spec_workspace ON workload_spec (workspace);
CREATE INDEX IF NOT EXISTS idx_workload_spec_infra ON workload_spec (infra_type);
CREATE INDEX IF NOT EXISTS idx_workload_spec_user ON workload_spec (user_name);

CREATE TABLE IF NOT EXISTS workload_orchestration (
    id              BIGSERIAL PRIMARY KEY,
    workload_uid    TEXT NOT NULL,
    phase           TEXT NOT NULL DEFAULT 'Pending',
    desired_state   TEXT NOT NULL DEFAULT 'Running',
    queue_position  INT  NOT NULL DEFAULT 0,
    scheduled_nodes TEXT NOT NULL DEFAULT '',
    active_attempt  INT  NOT NULL DEFAULT 0,
    dispatch_count  INT  NOT NULL DEFAULT 0,
    max_retries     INT  NOT NULL DEFAULT 3,
    observed_state  TEXT NOT NULL DEFAULT '',
    last_error      TEXT NOT NULL DEFAULT '',
    conditions      JSONB,
    version         BIGINT NOT NULL DEFAULT 0,
    reconcile_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_workload_orch_uid UNIQUE (workload_uid)
);
CREATE INDEX IF NOT EXISTS idx_workload_orch_phase ON workload_orchestration (phase);
CREATE INDEX IF NOT EXISTS idx_workload_orch_reconcile
    ON workload_orchestration (reconcile_at)
    WHERE phase NOT IN ('Succeeded', 'Failed', 'Canceled');

CREATE TABLE IF NOT EXISTS workload_dispatch (
    id              BIGSERIAL PRIMARY KEY,
    workload_uid    TEXT NOT NULL,
    attempt         INT  NOT NULL DEFAULT 1,
    infra_type      TEXT NOT NULL,
    platform_ref    TEXT NOT NULL DEFAULT '',
    platform_uid    TEXT NOT NULL DEFAULT '',
    idempotency_key TEXT NOT NULL,
    nodes           TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL DEFAULT 'pending',
    reason          TEXT NOT NULL DEFAULT 'initial',
    detail          JSONB,
    submitted_at    TIMESTAMPTZ,
    finished_at     TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_workload_dispatch_idem UNIQUE (idempotency_key)
);
CREATE INDEX IF NOT EXISTS idx_workload_dispatch_uid ON workload_dispatch (workload_uid);
CREATE INDEX IF NOT EXISTS idx_workload_dispatch_ref ON workload_dispatch (infra_type, platform_ref);
CREATE INDEX IF NOT EXISTS idx_workload_dispatch_status ON workload_dispatch (status);

-- =====================================================================
-- P1: workspace enrichment for orchestration.
-- Source: pkg/store/migrations/016_workspace_orchestration.sql
-- =====================================================================

ALTER TABLE workspace ADD COLUMN IF NOT EXISTS infra_type     TEXT NOT NULL DEFAULT 'kubernetes';
ALTER TABLE workspace ADD COLUMN IF NOT EXISTS node_flavor    TEXT NOT NULL DEFAULT '';
ALTER TABLE workspace ADD COLUMN IF NOT EXISTS queue_policy   TEXT NOT NULL DEFAULT 'fifo';
ALTER TABLE workspace ADD COLUMN IF NOT EXISTS enable_preempt BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE workspace ADD COLUMN IF NOT EXISTS cpu_quota      INT NOT NULL DEFAULT 0;
ALTER TABLE workspace ADD COLUMN IF NOT EXISTS mem_quota_gb   INT NOT NULL DEFAULT 0;
ALTER TABLE workspace ADD COLUMN IF NOT EXISTS max_replica    INT NOT NULL DEFAULT 0;
ALTER TABLE workspace ADD COLUMN IF NOT EXISTS scopes         JSONB;
ALTER TABLE workspace ADD COLUMN IF NOT EXISTS managers       JSONB;
ALTER TABLE workspace ADD COLUMN IF NOT EXISTS labels         JSONB;
ALTER TABLE workspace ADD COLUMN IF NOT EXISTS version        BIGINT NOT NULL DEFAULT 0;

ALTER TABLE workspace_node_mapping ADD COLUMN IF NOT EXISTS assigned_by TEXT NOT NULL DEFAULT 'sync';
ALTER TABLE workspace_node_mapping ADD COLUMN IF NOT EXISTS state       TEXT NOT NULL DEFAULT 'active';
ALTER TABLE workspace_node_mapping ADD COLUMN IF NOT EXISTS infra_type  TEXT NOT NULL DEFAULT '';
ALTER TABLE workspace_node_mapping ADD COLUMN IF NOT EXISTS updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW();

CREATE INDEX IF NOT EXISTS idx_wnm_assigned_by ON workspace_node_mapping (assigned_by);
CREATE INDEX IF NOT EXISTS idx_wnm_state ON workspace_node_mapping (state);

-- =====================================================================
-- P1: node<->workspace authoritative-table consolidation.
-- Source: pkg/store/migrations/017_node_workspace_authoritative.sql
-- =====================================================================

COMMENT ON TABLE workspace_node_mapping IS
    'Authoritative node<->workspace membership. assigned_by records provenance (sync=label syncer, api/safe/manual=external). A node has at most one active row (uq_wnm_node_active).';
COMMENT ON COLUMN workspace_node_mapping.assigned_by IS
    'Provenance: sync (label syncer, reclaimable) | api | safe | manual (external, never reclaimed by sync).';
COMMENT ON COLUMN workspace_node_mapping.state IS 'active | draining';
COMMENT ON TABLE node_namespace_mapping IS 'DEPRECATED (retired node reconciler); use workspace_node_mapping.';
COMMENT ON TABLE node_namespace_mapping_history IS 'DEPRECATED (retired node reconciler); use workspace_node_mapping_history.';
COMMENT ON TABLE namespace_info IS 'DEPRECATED (retired node reconciler); use workspace.';

CREATE INDEX IF NOT EXISTS idx_wnm_ws_state ON workspace_node_mapping (workspace_name, state);

-- =====================================================================
-- P2: fault -> dispatch failover linkage.
-- Source: workload-manager/deploy/migrations/008_dispatch_fault_link.sql
-- =====================================================================

ALTER TABLE workload_dispatch ADD COLUMN IF NOT EXISTS trigger_fault_id BIGINT;
CREATE INDEX IF NOT EXISTS idx_workload_dispatch_fault
    ON workload_dispatch (trigger_fault_id)
    WHERE trigger_fault_id IS NOT NULL;

-- =====================================================================
-- P3 follow-up: DB-driven workload object/script templates.
-- Source: workload-manager/deploy/migrations/009_workload_template.sql
-- =====================================================================

CREATE TABLE IF NOT EXISTS workload_template (
    id             BIGSERIAL PRIMARY KEY,
    infra_type     TEXT NOT NULL,                     -- kubernetes | slurm | spur
    kind           TEXT NOT NULL,                     -- Job | PyTorchJob | RayJob | Deployment | batch | ...
    is_default     BOOLEAN NOT NULL DEFAULT FALSE,    -- fallback template for the infra when kind is unknown
    body           TEXT NOT NULL,                     -- Go text/template producing the native object
    status_mapping JSONB,                             -- how to derive normalized state from the object status
    validation     JSONB,                             -- admission policy (declarative rules + optional script hook)
    revision       INT  NOT NULL DEFAULT 1,           -- bumped on upsert
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_workload_template_kind UNIQUE (infra_type, kind)
);
CREATE INDEX IF NOT EXISTS idx_workload_template_default
    ON workload_template (infra_type)
    WHERE is_default;

-- Source: workload-manager/deploy/migrations/016_workload_template_log_files.sql
-- Per-template log file registration for the log-link reconciler. Without this
-- column the template seed fails at startup and the manager silently falls back
-- to the embedded templates, so runtime template edits stop taking effect.
ALTER TABLE workload_template ADD COLUMN IF NOT EXISTS log_files JSONB;

-- =====================================================================
-- Identity layer: platform user accounts.
-- Source: pkg/store/migrations/018_app_user.sql
-- =====================================================================

CREATE TABLE IF NOT EXISTS app_user (
    id            BIGSERIAL PRIMARY KEY,
    username      VARCHAR(256) NOT NULL,
    email         VARCHAR(320) NOT NULL DEFAULT '',
    display_name  VARCHAR(256) NOT NULL DEFAULT '',
    source        VARCHAR(32)  NOT NULL DEFAULT 'local',   -- local | sso | safe
    roles         JSONB,                                   -- e.g. ["system-admin","default"]
    status        VARCHAR(16)  NOT NULL DEFAULT 'active',  -- active | frozen
    password_hash TEXT         NOT NULL DEFAULT '',        -- bcrypt; local accounts only
    created_at    TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_app_user_username UNIQUE (username)
);
CREATE INDEX IF NOT EXISTS idx_app_user_email  ON app_user (email);
CREATE INDEX IF NOT EXISTS idx_app_user_source ON app_user (source);

-- =====================================================================
-- Convention: every table has an auto-increment surrogate primary key `id`.
-- Promote workspace from name-PK to id-PK (name kept unique). Idempotent.
-- Source: pkg/store/migrations/019_workspace_pk_id.sql
-- =====================================================================

ALTER TABLE workspace ADD COLUMN IF NOT EXISTS id BIGSERIAL;
CREATE UNIQUE INDEX IF NOT EXISTS uq_workspace_name ON workspace (name);
ALTER TABLE workspace DROP CONSTRAINT IF EXISTS workspace_pkey;
ALTER TABLE workspace ADD CONSTRAINT workspace_pkey PRIMARY KEY (id);

-- =====================================================================
-- Convention: surrogate `id` primary keys for the remaining business-key tables.
-- Old key columns kept unique so ON CONFLICT upserts keep working. Idempotent.
-- Source: pkg/store/migrations/020_surrogate_ids.sql
--         fault-manager/deploy/migrations/004_node_registry_id.sql
-- =====================================================================

ALTER TABLE workload_intent ADD COLUMN IF NOT EXISTS id BIGSERIAL;
CREATE UNIQUE INDEX IF NOT EXISTS uq_workload_intent_workload_id ON workload_intent (workload_id);
ALTER TABLE workload_intent DROP CONSTRAINT IF EXISTS workload_intent_pkey;
ALTER TABLE workload_intent ADD CONSTRAINT workload_intent_pkey PRIMARY KEY (id);

ALTER TABLE workload_statistic ADD COLUMN IF NOT EXISTS id BIGSERIAL;
CREATE UNIQUE INDEX IF NOT EXISTS uq_workload_statistic_workload_id ON workload_statistic (workload_id);
ALTER TABLE workload_statistic DROP CONSTRAINT IF EXISTS workload_statistic_pkey;
ALTER TABLE workload_statistic ADD CONSTRAINT workload_statistic_pkey PRIMARY KEY (id);

ALTER TABLE aggregation_state ADD COLUMN IF NOT EXISTS id BIGSERIAL;
CREATE UNIQUE INDEX IF NOT EXISTS uq_aggregation_state_key ON aggregation_state (key);
ALTER TABLE aggregation_state DROP CONSTRAINT IF EXISTS aggregation_state_pkey;
ALTER TABLE aggregation_state ADD CONSTRAINT aggregation_state_pkey PRIMARY KEY (id);

ALTER TABLE gpu_util_cache ADD COLUMN IF NOT EXISTS id BIGSERIAL;
CREATE UNIQUE INDEX IF NOT EXISTS uq_gpu_util_cache_key ON gpu_util_cache (workload_id, "window");
ALTER TABLE gpu_util_cache DROP CONSTRAINT IF EXISTS gpu_util_cache_pkey;
ALTER TABLE gpu_util_cache ADD CONSTRAINT gpu_util_cache_pkey PRIMARY KEY (id);

ALTER TABLE node_registry ADD COLUMN IF NOT EXISTS id BIGSERIAL;
CREATE UNIQUE INDEX IF NOT EXISTS uq_node_registry_node_name ON node_registry (node_name);
ALTER TABLE node_registry DROP CONSTRAINT IF EXISTS node_registry_pkey;
ALTER TABLE node_registry ADD CONSTRAINT node_registry_pkey PRIMARY KEY (id);

-- =====================================================================
-- Per-user infrastructure credentials (Spur / Slurm REST tokens).
-- Source: workload-manager/deploy/migrations/010_infra_token.sql
-- =====================================================================

CREATE TABLE IF NOT EXISTS infra_token (
    id           BIGSERIAL PRIMARY KEY,
    username     VARCHAR(256) NOT NULL,               -- app_user.username (not FK-linked by design)
    infra_type   VARCHAR(32)  NOT NULL,               -- spur | slurm
    token_enc    TEXT         NOT NULL,               -- AES-GCM ciphertext, base64
    token_hint   VARCHAR(64)  NOT NULL DEFAULT '',    -- masked tail for display, e.g. "...a1b2"
    expires_at   TIMESTAMPTZ,                          -- user-provided or parsed from JWT exp; NULL = unknown
    last_used_at TIMESTAMPTZ,                          -- stamped on each successful dispatch resolve
    status       VARCHAR(16)  NOT NULL DEFAULT 'active', -- active | disabled
    created_at   TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    updated_at   TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_infra_token UNIQUE (username, infra_type)
);
CREATE INDEX IF NOT EXISTS idx_infra_token_username ON infra_token (username);
CREATE INDEX IF NOT EXISTS idx_infra_token_expires
    ON infra_token (expires_at)
    WHERE expires_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS ssh_credential (
    id VARCHAR(36) PRIMARY KEY,
    name VARCHAR(128) NOT NULL,
    username VARCHAR(128) NOT NULL,
    private_key_enc TEXT NOT NULL,
    encryption_key_id VARCHAR(128) NOT NULL,
    private_key_fingerprint VARCHAR(256) NOT NULL,
    is_default BOOLEAN NOT NULL DEFAULT FALSE,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    created_by VARCHAR(256) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_ssh_credential_name ON ssh_credential (name);
CREATE INDEX IF NOT EXISTS idx_ssh_credential_default ON ssh_credential (is_default, enabled);
CREATE UNIQUE INDEX IF NOT EXISTS idx_ssh_credential_single_default
    ON ssh_credential (is_default)
    WHERE is_default = TRUE;

CREATE TABLE IF NOT EXISTS ssh_host_config (
    hostname VARCHAR(253) PRIMARY KEY,
    credential_name VARCHAR(128) NOT NULL DEFAULT '',
    host_public_key TEXT NOT NULL,
    port INTEGER NOT NULL DEFAULT 22,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_ssh_host_config_credential ON ssh_host_config (credential_name);

CREATE TABLE IF NOT EXISTS ssh_session_audit (
    session_id VARCHAR(36) PRIMARY KEY,
    principal_id VARCHAR(256) NOT NULL,
    principal_name VARCHAR(256) NOT NULL,
    hostname VARCHAR(253) NOT NULL,
    credential_name VARCHAR(128) NOT NULL,
    source_ip VARCHAR(64) NOT NULL,
    status VARCHAR(32) NOT NULL,
    error_message TEXT NOT NULL DEFAULT '',
    bytes_in BIGINT NOT NULL DEFAULT 0,
    bytes_out BIGINT NOT NULL DEFAULT 0,
    started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ended_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_ssh_session_audit_principal_started
    ON ssh_session_audit (principal_id, started_at DESC);
CREATE INDEX IF NOT EXISTS idx_ssh_session_audit_host_started
    ON ssh_session_audit (hostname, started_at DESC);

-- ===== 017_workload_dispatch_events.sql =====
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Append-only dispatch observe event stream.
--
-- The orchestrator observe loop only persists a workload's final outcome; the
-- transient platform states that lead there (e.g. a Spur job that is repeatedly
-- requeued on JobLaunchFailure / NodeDown before being held as
-- JobHoldMaxRequeue) are lost. This table records one row per observed
-- state / state_reason transition, keyed to the dispatch attempt and the
-- platform job id, together with the node(s) the job was on at that moment.
-- It lets us attribute intermittent launch/heartbeat failures to nodes and
-- reconstruct the requeue trail after the fact. Table + index only
-- (no FK / view / function / trigger).

CREATE TABLE IF NOT EXISTS workload_dispatch_events (
    id             BIGSERIAL PRIMARY KEY,
    workload_uid   TEXT NOT NULL,
    dispatch_id    BIGINT NOT NULL DEFAULT 0,
    attempt        INTEGER NOT NULL DEFAULT 0,
    infra_type     TEXT NOT NULL DEFAULT '',
    platform_ref   TEXT NOT NULL DEFAULT '',
    observed_state TEXT NOT NULL DEFAULT '',
    state_reason   TEXT NOT NULL DEFAULT '',
    nodes          TEXT NOT NULL DEFAULT '',
    exit_code      INTEGER,
    observed_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_workload_dispatch_events_uid
    ON workload_dispatch_events (workload_uid, observed_at DESC);

CREATE INDEX IF NOT EXISTS idx_workload_dispatch_events_ref
    ON workload_dispatch_events (infra_type, platform_ref, observed_at DESC);

CREATE INDEX IF NOT EXISTS idx_workload_dispatch_events_dispatch
    ON workload_dispatch_events (dispatch_id, observed_at DESC);

CREATE INDEX IF NOT EXISTS idx_workload_dispatch_events_reason
    ON workload_dispatch_events (state_reason, observed_at DESC);

-- ===== 011_nodes_infra_type.sql =====
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Record the authoritative managing plane on each node inventory row. Written
-- by the controller watchers (kubernetes | slurm | spur) and used to correct
-- the agent-reported node_registry.infra_type and to label service-discovery
-- targets. Without it every k8s-watcher node upsert fails outright.

ALTER TABLE nodes ADD COLUMN IF NOT EXISTS infra_type VARCHAR(50);
CREATE INDEX IF NOT EXISTS idx_nodes_infra_type ON nodes (infra_type);

-- ===== 012_container.sql =====
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Slurm/Spur container reporting: device-exporter (docker mode) pushes a
-- per-node snapshot of Docker containers and the physical GPU addresses their
-- processes occupy. telemetry-gateway persists them here and correlates
-- container -> job -> workload itself (Slurm/Spur has no CRI device bindings).

CREATE TABLE IF NOT EXISTS container (
    id           BIGSERIAL PRIMARY KEY,
    container_id TEXT NOT NULL,
    node_name    TEXT NOT NULL,
    name         TEXT NOT NULL DEFAULT '',
    image        TEXT NOT NULL DEFAULT '',
    state        TEXT NOT NULL DEFAULT '',
    pid          BIGINT NOT NULL DEFAULT 0,
    job_id       TEXT NOT NULL DEFAULT '',      -- spur job id if resolvable node-side, else ''
    gpu          BOOLEAN NOT NULL DEFAULT FALSE,
    addresses    JSONB,                         -- occupied GPU addresses (BDF string array)
    start_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    end_at       TIMESTAMPTZ,
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_container UNIQUE (node_name, container_id)
);
CREATE INDEX IF NOT EXISTS idx_container_node_active ON container (node_name) WHERE end_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_container_job_active ON container (job_id) WHERE end_at IS NULL;

-- ===== 013_nodes_address.sql =====
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Reachable scrape address (IP) for a node, reported by device-exporter. The
-- spur/slurm controller does not expose node IPs and in-cluster DNS cannot
-- resolve node hostnames, so the exporter self-reports its IP; the http_sd
-- endpoint uses it to build routable scrape targets for vmagent.

ALTER TABLE nodes ADD COLUMN IF NOT EXISTS address VARCHAR(255);

-- ===== 014_instance_failure.sql =====
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- workload-manager: persist terminal failure reason and log-inspection marker.
--
-- exit_code already exists on workload_instances (001). These columns hold the
-- classified failure reason and a short log excerpt extracted from the shipped
-- Slurm job logs, plus a marker recording when the log-based outcome reconciler
-- last inspected the row so terminal instances are enriched exactly once.

ALTER TABLE workload_instances ADD COLUMN IF NOT EXISTS fail_reason     VARCHAR(64);
ALTER TABLE workload_instances ADD COLUMN IF NOT EXISTS fail_detail     TEXT;
ALTER TABLE workload_instances ADD COLUMN IF NOT EXISTS log_inspected_at TIMESTAMPTZ;

-- Drives the reconciler's claim query: terminal spur instances not yet inspected.
CREATE INDEX IF NOT EXISTS idx_wi_log_uninspected
    ON workload_instances (infra_type, end_time)
    WHERE log_inspected_at IS NULL;

-- ===== 015_nodes_gpu_allocated.sql =====
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Authoritative per-node live occupancy, sourced from the controller's own
-- accounting (Spur GetNodeMetrics GRES/TRES alloc), refreshed every sync cycle.
--
-- The capacity report used to derive per-workspace "used" from the workload
-- ledger (workload_instances). On a GRES-shared Spur partition that path is
-- wrong: with exclusive_nodes it folds whole-node capacity for any busy node,
-- and the per-node ledger drops multi-node jobs entirely. These columns let the
-- report read the controller's own alloc figures instead, which already account
-- for every user's jobs at device granularity.

ALTER TABLE nodes ADD COLUMN IF NOT EXISTS gpu_allocated    INT    NOT NULL DEFAULT 0;
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS cpu_allocated    INT    NOT NULL DEFAULT 0;
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS mem_allocated_mb BIGINT NOT NULL DEFAULT 0;

-- ===== 018_spur_job.sql =====
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Spur residual-container detection support:
--   1. container.inspect: full raw `docker inspect` JSON per container, so remote
--      rules can evaluate any field (mounts, env, attach mode, autoremove,
--      timestamps) without node-side schema churn.
--   2. spur_job: per-node snapshot of on-disk spur launch scripts
--      (/var/spool/spur/job<ID>/spur_job.sh, spur_ns.sh) pushed by the optional
--      device-exporter spur plugin, so consumers can fingerprint job -> container.
-- Ordered after 012 because it extends the container table created there.

ALTER TABLE container ADD COLUMN IF NOT EXISTS inspect JSONB;

CREATE TABLE IF NOT EXISTS spur_job (
    id           BIGSERIAL PRIMARY KEY,
    node_name    TEXT NOT NULL,
    job_id       TEXT NOT NULL,
    spur_job_sh  TEXT NOT NULL DEFAULT '',      -- contents of spur_job.sh
    spur_ns_sh   TEXT NOT NULL DEFAULT '',      -- contents of spur_ns.sh
    spool_mtime  BIGINT,                        -- unix seconds; mtime of the job spool dir
    start_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    end_at       TIMESTAMPTZ,
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_spur_job UNIQUE (node_name, job_id)
);
CREATE INDEX IF NOT EXISTS idx_spur_job_node_active ON spur_job (node_name) WHERE end_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_spur_job_job_active ON spur_job (job_id) WHERE end_at IS NULL;
-- 022_alert_fingerprint.sql: per-instance alert dedup fingerprint (see
-- pkg/store/migrations/022_alert_fingerprint.sql).
ALTER TABLE alert_events ADD COLUMN IF NOT EXISTS fingerprint VARCHAR(64);
CREATE INDEX IF NOT EXISTS idx_ae_fingerprint_status ON alert_events (fingerprint, status);

-- 023_alert_annotations.sql: persist alert annotations (see
-- pkg/store/migrations/023_alert_annotations.sql).
ALTER TABLE alert_events ADD COLUMN IF NOT EXISTS annotations JSONB;

-- Savior phase 3: alert->fault aggregation rules + evidence linkage (see
-- fault-manager/deploy/migrations/007_savior_fault_rules.sql).
CREATE TABLE IF NOT EXISTS fault_rules (
    id             BIGSERIAL PRIMARY KEY,
    name           VARCHAR(255) NOT NULL UNIQUE,
    enabled        BOOLEAN NOT NULL DEFAULT TRUE,
    alert_names    JSONB,
    min_severity   VARCHAR(20) NOT NULL DEFAULT 'warning',
    group_by       VARCHAR(50) NOT NULL DEFAULT 'node',
    window_seconds INT NOT NULL DEFAULT 300,
    min_alerts     INT NOT NULL DEFAULT 1,
    promote        BOOLEAN NOT NULL DEFAULT TRUE,
    action         VARCHAR(50),
    monitor_id     VARCHAR(255),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_fault_rules_enabled ON fault_rules (enabled) WHERE enabled = TRUE;

CREATE TABLE IF NOT EXISTS fault_alerts (
    id                BIGSERIAL PRIMARY KEY,
    fault_id          BIGINT NOT NULL,
    alert_fingerprint VARCHAR(64) NOT NULL,
    alert_id          BIGINT,
    alert_name        VARCHAR(255),
    linked_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_fault_alerts_fp ON fault_alerts (alert_fingerprint);
CREATE INDEX IF NOT EXISTS idx_fault_alerts_fault ON fault_alerts (fault_id);

-- Savior phase 4: multi-level fault scope + entity dimensions (see
-- fault-manager/deploy/migrations/008_savior_fault_scope.sql).
ALTER TABLE faults ADD COLUMN IF NOT EXISTS scope    VARCHAR(20) NOT NULL DEFAULT 'node';
ALTER TABLE faults ADD COLUMN IF NOT EXISTS gpu_id   VARCHAR(64);
ALTER TABLE faults ADD COLUMN IF NOT EXISTS rdma_dev VARCHAR(64);
ALTER TABLE faults ADD COLUMN IF NOT EXISTS workload VARCHAR(255);
CREATE INDEX IF NOT EXISTS idx_faults_scope ON faults (scope);

-- 024_seed_agent_fault_alert_rule.sql seeded 'agent-fault-check', a metric rule
-- turning amd_fault_check_status==1 into alerts. Retired by 031: agent results
-- now reach the alert layer directly over the existing gRPC channel. A fresh
-- install must not create it, because with the direct path on it would raise a
-- second alert for every agent fault.

-- 025_seed_k8s_signal_alert_rules.sql: seed metric alert rules turning k8s event
-- (CrashLoop/OOM/unschedulable) and node-condition (NotReady/down) signals into
-- unified alerts via kube-state-metrics (see
-- pkg/store/migrations/025_seed_k8s_signal_alert_rules.sql). Additive; reuses KSM
-- already in VM instead of a bespoke collector. JSON dollar-quoted ($json$).
INSERT INTO alert_rules (name, type, severity, enabled, config, description)
VALUES
    (
        'node-not-ready', 'metric', 'critical', TRUE,
        $json${
            "expr": "kube_node_status_condition{condition=\"Ready\",status=\"false\"} == 1",
            "for": "5m",
            "annotations": {
                "summary": "Node {{ $labels.node }} is NotReady",
                "description": "kube_node_status_condition Ready=false on node {{ $labels.node }} for >5m"
            }
        }$json$::jsonb,
        'Savior: node NotReady (KSM) as unified alert'
    ),
    (
        'node-unreachable', 'metric', 'critical', TRUE,
        $json${
            "expr": "kube_node_status_condition{condition=\"Ready\",status=\"unknown\"} == 1",
            "for": "5m",
            "annotations": {
                "summary": "Node {{ $labels.node }} Ready=Unknown (unreachable/down)",
                "description": "kube_node_status_condition Ready=unknown on node {{ $labels.node }} for >5m (kubelet not reporting)"
            }
        }$json$::jsonb,
        'Savior: node down/unreachable (KSM Ready=unknown) as unified alert'
    ),
    (
        'pod-crashloop', 'metric', 'warning', TRUE,
        $json${
            "expr": "kube_pod_container_status_waiting_reason{reason=\"CrashLoopBackOff\"} == 1",
            "for": "5m",
            "annotations": {
                "summary": "Pod {{ $labels.namespace }}/{{ $labels.pod }} container {{ $labels.container }} in CrashLoopBackOff",
                "description": "kube_pod_container_status_waiting_reason=CrashLoopBackOff for >5m"
            }
        }$json$::jsonb,
        'Savior: pod CrashLoopBackOff (KSM) as unified alert'
    ),
    (
        'pod-oomkilled', 'metric', 'warning', TRUE,
        $json${
            "expr": "kube_pod_container_status_last_terminated_reason{reason=\"OOMKilled\"} == 1",
            "for": "2m",
            "annotations": {
                "summary": "Pod {{ $labels.namespace }}/{{ $labels.pod }} container {{ $labels.container }} OOMKilled",
                "description": "kube_pod_container_status_last_terminated_reason=OOMKilled"
            }
        }$json$::jsonb,
        'Savior: pod OOMKilled (KSM) as unified alert'
    ),
    (
        'pod-unschedulable', 'metric', 'warning', TRUE,
        $json${
            "expr": "kube_pod_status_unschedulable == 1",
            "for": "10m",
            "annotations": {
                "summary": "Pod {{ $labels.namespace }}/{{ $labels.pod }} is unschedulable",
                "description": "kube_pod_status_unschedulable=1 for >10m (FailedScheduling)"
            }
        }$json$::jsonb,
        'Savior: pod unschedulable / FailedScheduling (KSM) as unified alert'
    )
ON CONFLICT (name) DO NOTHING;

-- 026_subject_relation.sql: minimal typed-uid dependency-graph edge table for
-- topology-aware aggregation + triage (see
-- pkg/store/migrations/026_subject_relation.sql). Edges derived deterministically
-- from gpu_device/rdma_device/workload_instance_device/workload_pods by a telemetry-gateway
-- builder. Direction from=consumer to=provider; idx_sr_to is the blast-radius
-- reverse index.
CREATE TABLE IF NOT EXISTS subject_relation (
    id            BIGSERIAL PRIMARY KEY,
    from_uid      TEXT NOT NULL,
    to_uid        TEXT NOT NULL,
    relation_type TEXT NOT NULL,
    source        TEXT NOT NULL,
    attributes    JSONB,
    observed_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_subject_relation UNIQUE (from_uid, to_uid, relation_type)
);
CREATE INDEX IF NOT EXISTS idx_sr_from ON subject_relation (from_uid);
CREATE INDEX IF NOT EXISTS idx_sr_to   ON subject_relation (to_uid);
CREATE INDEX IF NOT EXISTS idx_sr_type ON subject_relation (relation_type);

-- 027_alert_triage.sql: deterministic triage verdicts per alert instance (see
-- pkg/store/migrations/027_alert_triage.sql). real proceeds to fault aggregation;
-- false_positive/flapping short-circuit. Flapping derived from alert_events
-- episode counts (no counter column).
CREATE TABLE IF NOT EXISTS alert_triage (
    id                BIGSERIAL PRIMARY KEY,
    alert_fingerprint VARCHAR(64) NOT NULL,
    verdict           VARCHAR(20) NOT NULL,
    reason            TEXT,
    corroboration     TEXT,
    rule_name         VARCHAR(255),
    decided_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_alert_triage_fp UNIQUE (alert_fingerprint)
);
CREATE INDEX IF NOT EXISTS idx_alert_triage_verdict ON alert_triage (verdict);

-- Savior P1c: root cause / playbook / evidence on faults (see
-- fault-manager/deploy/migrations/009_fault_rootcause.sql).
ALTER TABLE faults ADD COLUMN IF NOT EXISTS root_cause   JSONB;
ALTER TABLE faults ADD COLUMN IF NOT EXISTS playbook_ref TEXT;
ALTER TABLE faults ADD COLUMN IF NOT EXISTS evidence     JSONB;

-- Savior P1c: playbook (remediation plan) table (see
-- fault-manager/deploy/migrations/010_playbook.sql).
CREATE TABLE IF NOT EXISTS playbook (
    id            BIGSERIAL PRIMARY KEY,
    name          VARCHAR(255) NOT NULL UNIQUE,
    enabled       BOOLEAN NOT NULL DEFAULT TRUE,
    match_monitor VARCHAR(255),
    match_scope   VARCHAR(20),
    min_severity  VARCHAR(20) NOT NULL DEFAULT 'warning',
    steps         JSONB NOT NULL DEFAULT '[]',
    description   TEXT,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_playbook_enabled ON playbook (enabled) WHERE enabled = TRUE;

-- Savior P1c: human-approval gate for destructive playbook steps (see
-- fault-manager/deploy/migrations/011_fault_approvals.sql).
CREATE TABLE IF NOT EXISTS fault_approvals (
    id          BIGSERIAL PRIMARY KEY,
    fault_id    BIGINT NOT NULL,
    step        VARCHAR(255) NOT NULL,
    status      VARCHAR(20) NOT NULL DEFAULT 'pending',
    approver    VARCHAR(255),
    reason      TEXT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    decided_at  TIMESTAMPTZ,
    CONSTRAINT uq_fault_approval UNIQUE (fault_id, step)
);
CREATE INDEX IF NOT EXISTS idx_fault_approvals_status ON fault_approvals (status);

-- 028_rule_tuning_suggestion.sql: triage-driven rule-tuning suggestions + G2
-- backtest gate scaffold (see pkg/store/migrations/028_rule_tuning_suggestion.sql).
CREATE TABLE IF NOT EXISTS rule_tuning_suggestion (
    id            BIGSERIAL PRIMARY KEY,
    rule_kind     VARCHAR(20) NOT NULL,
    rule_name     VARCHAR(255) NOT NULL,
    verdict       VARCHAR(20) NOT NULL,
    suggestion    TEXT,
    status        VARCHAR(20) NOT NULL DEFAULT 'proposed',
    sample_count  INT NOT NULL DEFAULT 0,
    precision     REAL,
    noise_rate    REAL,
    backtest_pass BOOLEAN NOT NULL DEFAULT FALSE,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_rule_tuning UNIQUE (rule_kind, rule_name, verdict)
);
CREATE INDEX IF NOT EXISTS idx_rule_tuning_status ON rule_tuning_suggestion (status);

-- 029_incident.sql: incident scene retention + lifecycle (backtest labeled set)
-- (see pkg/store/migrations/029_incident.sql).
CREATE TABLE IF NOT EXISTS incident (
    id          BIGSERIAL PRIMARY KEY,
    name        VARCHAR(255) NOT NULL UNIQUE,
    fault_id    BIGINT,
    scope       VARCHAR(20),
    status      VARCHAR(20) NOT NULL DEFAULT 'suspected',
    severity    VARCHAR(20),
    fault_kind  VARCHAR(100),
    summary     TEXT,
    opened_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    sealed_at   TIMESTAMPTZ,
    archived_at TIMESTAMPTZ,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_incident_status ON incident (status);
CREATE INDEX IF NOT EXISTS idx_incident_fault ON incident (fault_id);

CREATE TABLE IF NOT EXISTS incident_entity (
    id          BIGSERIAL PRIMARY KEY,
    incident_id BIGINT NOT NULL,
    entity_uid  VARCHAR(255) NOT NULL,
    role        VARCHAR(20) NOT NULL DEFAULT 'affected',
    CONSTRAINT uq_incident_entity UNIQUE (incident_id, entity_uid)
);
CREATE INDEX IF NOT EXISTS idx_incident_entity_inc ON incident_entity (incident_id);

CREATE TABLE IF NOT EXISTS incident_evidence (
    id          BIGSERIAL PRIMARY KEY,
    incident_id BIGINT NOT NULL,
    signal_type VARCHAR(30) NOT NULL,
    ref         TEXT,
    detail      JSONB,
    retained    BOOLEAN NOT NULL DEFAULT TRUE,
    captured_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_incident_evidence_inc ON incident_evidence (incident_id);

-- 030_alert_last_seen.sql: persist alert last_seen so stale auto-resolve survives
-- restarts (see pkg/store/migrations/030_alert_last_seen.sql).
ALTER TABLE alert_events ADD COLUMN IF NOT EXISTS last_seen TIMESTAMPTZ NOT NULL DEFAULT NOW();
CREATE INDEX IF NOT EXISTS idx_ae_status_last_seen ON alert_events (status, last_seen);

-- Savior action model stage 0: the controlled action set (see
-- fault-manager/deploy/migrations/012_action_catalog.sql). Closed on the
-- reference side (AI/playbook may only cite registered entries), open on the
-- registration side (operators CRUD without a release). Seeds taint/untaint;
-- the CRD and NodeCondition pairs are gone with the SaFE integration.
CREATE TABLE IF NOT EXISTS action_catalog (
    id                  BIGSERIAL PRIMARY KEY,
    name                VARCHAR(255) NOT NULL UNIQUE,
    phase               VARCHAR(20)  NOT NULL,
    scope               VARCHAR(20)  NOT NULL DEFAULT 'node',
    reverse_action      VARCHAR(255),
    is_reverse          BOOLEAN      NOT NULL DEFAULT FALSE,
    destructive         BOOLEAN      NOT NULL DEFAULT FALSE,
    requires_approval   BOOLEAN      NOT NULL DEFAULT FALSE,
    executor_type       VARCHAR(30)  NOT NULL,
    executor_ref        TEXT,
    params_schema       JSONB,
    applicable_selector JSONB,
    timeout_seconds     INT          NOT NULL DEFAULT 300,
    max_retries         INT          NOT NULL DEFAULT 0,
    enabled             BOOLEAN      NOT NULL DEFAULT TRUE,
    description         TEXT,
    created_at          TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_action_catalog_enabled ON action_catalog (enabled) WHERE enabled = TRUE;
CREATE INDEX IF NOT EXISTS idx_action_catalog_phase ON action_catalog (phase);

INSERT INTO action_catalog
    (name, phase, scope, reverse_action, is_reverse, destructive, requires_approval,
     executor_type, executor_ref, timeout_seconds, max_retries, description)
VALUES
    ('taint',                'contain', 'node', 'untaint',               FALSE, FALSE, FALSE,
     'builtin', 'faultoperator.isolate', 120, 2,
     'Isolate the node via the infra operator (k8s taint / slurm drain / baremetal unschedulable).'),
    ('untaint',              'contain', 'node', NULL,                    TRUE,  FALSE, FALSE,
     'builtin', 'faultoperator.recover', 120, 3,
     'Undo of taint. Retried; exhausting retries must block fault closure rather than silently leak isolation.')
ON CONFLICT (name) DO NOTHING;

-- Savior action model: action instances + contributing alerts (see
-- fault-manager/deploy/migrations/013_fault_action.sql). fault_action is both
-- the execution and the reclaim ledger; dedup is the (action, scope, target)
-- triple so gpu-reset gpu=3 and gpu=5 do not eat each other. Reclaim is
-- reference-counted over contributing alerts, not driven by fault closure.
CREATE TABLE IF NOT EXISTS fault_action (
    id            BIGSERIAL PRIMARY KEY,
    fault_id      BIGINT       NOT NULL,
    action        VARCHAR(255) NOT NULL,
    phase         VARCHAR(20)  NOT NULL,
    scope         VARCHAR(20)  NOT NULL DEFAULT 'node',
    target        VARCHAR(255) NOT NULL DEFAULT '',
    frozen_params JSONB,
    status        VARCHAR(30)  NOT NULL DEFAULT 'planned',
    attempts      INT          NOT NULL DEFAULT 0,
    last_error    TEXT,
    executed_at   TIMESTAMPTZ,
    reclaimed_at  TIMESTAMPTZ,
    created_at    TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_fault_action UNIQUE (fault_id, action, scope, target)
);
CREATE INDEX IF NOT EXISTS idx_fault_action_fault ON fault_action (fault_id);
CREATE INDEX IF NOT EXISTS idx_fault_action_status ON fault_action (status);

CREATE TABLE IF NOT EXISTS fault_action_source (
    id                BIGSERIAL PRIMARY KEY,
    fault_action_id   BIGINT       NOT NULL,
    alert_fingerprint VARCHAR(64)  NOT NULL,
    alert_name        VARCHAR(255),
    linked_at         TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_fault_action_source UNIQUE (fault_action_id, alert_fingerprint)
);
CREATE INDEX IF NOT EXISTS idx_fault_action_source_action ON fault_action_source (fault_action_id);
CREATE INDEX IF NOT EXISTS idx_fault_action_source_fp ON fault_action_source (alert_fingerprint);

-- ============================================================
-- fault-manager/deploy/migrations/014_faults_action_set.sql
-- ============================================================
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Savior action model: faults.action becomes a set.
--
-- The column was VARCHAR(255) holding one action name, because the legacy
-- ActionEngine only ever had one to record ('taint'). A fault now carries the
-- union of the actions planned for it, so a single value cannot represent it.
--
-- This is a denormalised projection of fault_action, not a second source of
-- truth: fault_action stays authoritative (it holds per-action status, scope,
-- target, attempts and reclaim state). The projection exists because
-- workload-manager's fault linker reads the faults table directly to decide
-- failover, and that consumer only needs "which actions are on this fault".
-- Writers must refresh it from fault_action; nothing should edit it alone.
--
-- Guarded by a type check so re-running the file cannot double-wrap an already
-- converted column into [["taint"]]. Migrations here are applied by hand.
-- Consumed by: fault-manager (fault CRUD, action planning), workload-manager
-- (fault linker).

DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_name = 'faults'
          AND column_name = 'action'
          AND data_type <> 'jsonb'
    ) THEN
        ALTER TABLE faults
            ALTER COLUMN action DROP DEFAULT,
            ALTER COLUMN action TYPE JSONB
            USING CASE
                WHEN action IS NULL OR btrim(action) = '' THEN '[]'::jsonb
                ELSE jsonb_build_array(btrim(action))
            END;
    END IF;
END $$;

-- NOT NULL + default '[]' so every reader can treat the column as an array
-- without a COALESCE, and so "no actions" is distinguishable only by emptiness.
UPDATE faults SET action = '[]'::jsonb WHERE action IS NULL;
ALTER TABLE faults ALTER COLUMN action SET DEFAULT '[]'::jsonb;
ALTER TABLE faults ALTER COLUMN action SET NOT NULL;

-- ============================================================
-- fault-manager/deploy/migrations/015_detection_scripts.sql
-- ============================================================
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Detection script repository: the scripts agents run, stored centrally.
--
-- Today the 31 detection scripts are compiled into the agent binary with
-- //go:embed, so changing one check means building and rolling out a new agent
-- across the fleet. Moving them here makes the check set data, editable and
-- versioned without a release.
--
-- severity is a column rather than something the agent derives. The agent
-- currently infers it from the first digit of the error code (metrics.go
-- getSeverity: 0xx critical, 2xx/3xx/4xx warning), which means the severity of
-- a check is a property of how someone numbered its filename. Declaring it here
-- gives severity exactly one home, and the script author is who knows how bad
-- the condition is. The seeded values reproduce the current inference exactly,
-- so this is a move, not a re-classification.
--
-- selector decides which nodes run which script, and is evaluated by the same
-- pkg/selector matcher as action_catalog.applicable_selector. One expression
-- language for both is the point; two would drift.
--
-- Deliberately absent: content_hash and signature columns. Both are derived
-- from content, and the manager computes them at sync time from the actual
-- bytes it is about to send. Storing them would create a second copy that a
-- direct UPDATE could leave stale — and a stale hash either wedges sync or
-- attests the wrong bytes, which is worse than not storing it. The signing key
-- lives in the manager, not the database, so this cannot be a trigger anyway.
-- Consumed by: fault-manager (script sync), fault-agent (execution),
-- robust-api (script CRUD).

CREATE TABLE IF NOT EXISTS detection_scripts (
    id           BIGSERIAL PRIMARY KEY,
    name         VARCHAR(255) NOT NULL UNIQUE,        -- filename, e.g. gpu_ecc_002.sh
    error_code   VARCHAR(20)  NOT NULL,               -- 002 — the join key to action bindings
    category     VARCHAR(50)  NOT NULL,               -- gpu | net | sys | nfs | custom
    check_name   VARCHAR(255) NOT NULL,               -- gpu_ecc
    severity     VARCHAR(20)  NOT NULL DEFAULT 'warning',
    content      TEXT         NOT NULL,
    -- Bumped by the writer whenever content changes. Agents sync on version
    -- mismatch, so leaving it unchanged after an edit strands the old script.
    version      INT          NOT NULL DEFAULT 1,
    selector     JSONB,                               -- NULL/empty = every node
    timeout_secs INT          NOT NULL DEFAULT 30,
    enabled      BOOLEAN      NOT NULL DEFAULT TRUE,
    description  TEXT,
    created_at   TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    updated_at   TIMESTAMPTZ  NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_detection_scripts_enabled ON detection_scripts (enabled) WHERE enabled = TRUE;
CREATE INDEX IF NOT EXISTS idx_detection_scripts_code ON detection_scripts (error_code);

-- Bump version on content change so an operator editing content in psql cannot
-- silently leave every agent running the previous script.
CREATE OR REPLACE FUNCTION detection_scripts_bump_version() RETURNS TRIGGER AS $$
BEGIN
    IF NEW.content IS DISTINCT FROM OLD.content AND NEW.version IS NOT DISTINCT FROM OLD.version THEN
        NEW.version := OLD.version + 1;
    END IF;
    NEW.updated_at := NOW();
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_detection_scripts_version ON detection_scripts;
CREATE TRIGGER trg_detection_scripts_version
    BEFORE UPDATE ON detection_scripts
    FOR EACH ROW EXECUTE FUNCTION detection_scripts_bump_version();

-- ============================================================
-- fault-manager/deploy/migrations/016_seed_detection_scripts.sql
-- ============================================================
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Seed the detection script repository from the scripts that were compiled
-- into the agent with //go:embed.
--
-- GENERATED by gen_seed_detection_scripts.py - do not hand-edit. The bodies
-- must match the embedded scripts byte-for-byte, because this migration is
-- what lets the embed be deleted without changing what any node runs.
--
-- severity reproduces the agent's old first-digit inference exactly (0xx
-- critical, 2xx/3xx/4xx warning), so this migration moves where severity is
-- declared without re-classifying a single check.
--
-- selector is NULL for every seeded row: the embedded set ran on every node,
-- and narrowing that is a deliberate later decision, not a side effect of
-- moving the scripts into the database.
--
-- ON CONFLICT DO NOTHING so re-applying cannot revert edits made through the
-- CRUD after seeding.
-- Scripts seeded: 31.

INSERT INTO detection_scripts
    (name, error_code, category, check_name, severity, content, description)
VALUES
    (
        'gpu_bad_pages_003.sh', '003', 'gpu', 'gpu_bad_pages', 'critical',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

run_cmd ls /usr/bin/amd-smi > /dev/null
if [ $? -ne 0 ]; then
  exit 2
fi

msg=$(run_cmd /usr/bin/amd-smi bad-pages | grep "Address:")
if [ $? -eq 0 ]; then
  echo "Error: amd-smi bad-pages detected. $msg"
  exit 1
fi$script$,
        'Built-in gpu check gpu_bad_pages (error code 003), seeded from the agent embed.'
    ),
    (
        'gpu_card_check_004.sh', '004', 'gpu', 'gpu_card_check', 'critical',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

if [ "$#" -lt 1 ]; then
  echo "Usage: $0 <node-info>"
  echo "Example: $0 {\"expectedGpuCount\": 8}"
  exit 2
fi

if [ ! -f "/tmp/rocm-smi" ]; then
  exit 0
fi

expectedCount=`echo "$1" |jq '.expectedGpuCount'`
if [ -z "$expectedCount" ] || [ "$expectedCount" == "null" ] || [ $expectedCount -le 0 ]; then
  echo "Error: failed to get expectedGpuCount from input: $1"
  exit 2
fi

actualCount=`cat "/tmp/rocm-smi" | grep '^[0-9]' |wc -l`
ret=$?
if [ $ret -ne 0 ]; then
  echo "Error: failed to execute rocm-smi"
  exit 2
fi

if [ $actualCount -ne $expectedCount ]; then
  echo 'Error: The actual number of GPU cards is' $actualCount, 'but the expected value is' $expectedCount
  exit 1
fi$script$,
        'Built-in gpu check gpu_card_check (error code 004), seeded from the agent embed.'
    ),
    (
        'gpu_device_plugin_005.sh', '005', 'gpu', 'gpu_device_plugin', 'critical',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

if [ "$#" -lt 1 ]; then
  echo "Usage: $0 <node-info>"
  echo "Example: $0 {\"expectedGpuCount\": 8, \"observedGpuCount\": 8}"
  exit 2
fi

expectedCount=$(echo "$1" | jq '.expectedGpuCount')
observedCount=$(echo "$1" | jq '.observedGpuCount')

if [ -z "$expectedCount" ] || [ "$expectedCount" == "null" ] || [ $expectedCount -le 0 ]; then
  echo "Error: failed to get expectedGpuCount from input: $1"
  exit 2
fi

# observedGpuCount not available (no K8s device plugin in Slurm environment)
if [ -z "$observedCount" ] || [ "$observedCount" == "null" ]; then
  echo "Info: observedGpuCount not available (no K8s device plugin), skipping"
  exit 2
fi

if [ $observedCount -ne $expectedCount ]; then
  echo 'Error: The gpu cards reported by the device plugin is' $observedCount, 'but the expected value is' $expectedCount
  exit 1
fi
$script$,
        'Built-in gpu check gpu_device_plugin (error code 005), seeded from the agent embed.'
    ),
    (
        'gpu_driver_007.sh', '007', 'gpu', 'gpu_driver', 'critical',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

if [ ! -f "/tmp/rocm-smi" ]; then
  exit 0
fi

if [ "$#" -lt 1 ]; then
  echo "Usage: $0 <driver-version>"
  echo "Example: $0 '6.12.12'"
  exit 2
fi

IFS='.' read -ra parts <<< "$1"
length=${#parts[@]}

version=$(run_cmd /usr/bin/rocm-smi --showdriverversion | grep "^Driver version:")
if [ $? -ne 0 ]; then
  echo "Error: failed to execute rocm-smi --showdriverversion"
  exit 1
fi
major_version=$(echo "$version" | cut -d ' ' -f 3 | cut -d '.' -f 1)

if [ $length -ge 1 ]; then
  if [ -n "${parts[0]}" ] && [ "$major_version" != "${parts[0]}" ]; then
    echo "current gpu driver major version is $major_version, but the expect value is ${parts[0]}"
    exit 1
  fi
fi$script$,
        'Built-in gpu check gpu_driver (error code 007), seeded from the agent embed.'
    ),
    (
        'gpu_ecc_002.sh', '002', 'gpu', 'gpu_ecc', 'critical',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

run_cmd ls /usr/bin/amd-smi > /dev/null
if [ $? -ne 0 ]; then
  exit 2
fi

data=$(run_cmd /usr/bin/amd-smi monitor -e)
total_single_ecc=0
total_double_ecc=0
total_pcie_replay=0

while read -r line; do
  if [[ "$line" =~ ^[0-9] ]]; then
    single_ecc=$(echo "$line" | awk '{print $2}')
    double_ecc=$(echo "$line" | awk '{print $3}')
    pcie_replay=$(echo "$line" | awk '{print $4}')
    total_single_ecc=$((total_single_ecc + single_ecc))
    total_double_ecc=$((total_double_ecc + double_ecc))
    total_pcie_replay=$((total_pcie_replay + pcie_replay))
    if [[ $total_single_ecc -gt 64 || $total_pcie_replay -gt 64 || $total_double_ecc -gt 1 ]]; then
      echo "ECC error threshold exceeded: total_single_ecc: $total_single_ecc, total_double_errors: $total_double_ecc, total_pcie_replay: $total_pcie_replay"
      exit 1
    fi
  fi
done <<< "$data"$script$,
        'Built-in gpu check gpu_ecc (error code 002), seeded from the agent embed.'
    ),
    (
        'gpu_ipc_012.sh', '012', 'gpu', 'gpu_ipc', 'critical',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

# Check if dmesg exists
if ! run_cmd which dmesg >/dev/null 2>&1; then
  exit 2  # Tool not found, skip check
fi

# Search for the specific error in dmesg
if run_cmd dmesg | grep -q "amdgpu: Failed to import IPC handle"; then
    echo "Error: 'amdgpu: Failed to import IPC handle' found in dmesg."
    exit 1
fi

exit 0
$script$,
        'Built-in gpu check gpu_ipc (error code 012), seeded from the agent embed.'
    ),
    (
        'gpu_link_009.sh', '009', 'gpu', 'gpu_link', 'critical',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

if [ ! -f "/tmp/rocm-smi" ]; then
  exit 0
fi

run_cmd /usr/bin/rocm-smi --showtopoaccess | grep -i false >/dev/null
if [ $? -eq 0 ]; then
  echo "Error: There is a link error between two GPUs"
  exit 1
fi$script$,
        'Built-in gpu check gpu_link (error code 009), seeded from the agent embed.'
    ),
    (
        'gpu_module_001.sh', '001', 'gpu', 'gpu_module', 'critical',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
# RUN_MODE is set by the agent: "container" or "host"
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

run_cmd lsmod | grep 'amdgpu ' > /dev/null
if [ $? -ne 0 ]; then
  echo "Error: unable to find amdgpu module"
  exit 1
fi

run_cmd ls /usr/bin/rocm-smi > /dev/null
if [ $? -ne 0 ]; then
  exit 2
fi

run_cmd /usr/bin/rocm-smi > /tmp/rocm-smi.tmp
ret=$?
if [ $ret -ne 0 ]; then
  echo "failed to execute rocm-smi. $ret"
  rm -f /tmp/rocm-smi.tmp
  exit 1
fi
mv /tmp/rocm-smi.tmp /tmp/rocm-smi
exit 0
$script$,
        'Built-in gpu check gpu_module (error code 001), seeded from the agent embed.'
    ),
    (
        'gpu_ras_008.sh', '008', 'gpu', 'gpu_ras', 'critical',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

if [ ! -f "/tmp/rocm-smi" ]; then
  exit 0
fi

data=$(run_cmd /usr/bin/rocm-smi --showrasinfo)
if [ $? -ne 0 ]; then
  echo "Error: failed to execute rocm-smi --showrasinfo"
  exit 1
fi

gpu_id=""
echo "$data" | while read -r line; do
  line=$(echo "$line" | sed 's/^ *//;s/ *$//')
  if [[ -z "$line" ]]; then
    continue
  fi
  if [[ "$line" =~ ^GPU ]]; then
    gpu_id=$(echo "$line" | awk -F":" '{print $1}')
    continue
  fi
  status=$(echo "$line" | awk '{print $2}')
  if [ "$status" != "ENABLED" ]; then
    continue
  fi
  uncorrect_error=$(echo "$line" | awk '{print $NF}')
  if [[ "$uncorrect_error" =~ ^[0-9]+$ ]] && (( uncorrect_error > 0 )); then
    block=$(echo "$line" | awk '{print $1}')
    echo "Warning: an uncorrectable error is detected in the block($block) of $gpu_id"
    exit 1
  fi
done$script$,
        'Built-in gpu check gpu_ras (error code 008), seeded from the agent embed.'
    ),
    (
        'gpu_rocm_version_011.sh', '011', 'gpu', 'gpu_rocm_version', 'critical',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

if [ "$#" -lt 1 ]; then
  echo "Usage: $0 <rocm-version>"
  echo "Example: $0 '6.4.43484'"
  exit 2
fi

expect_version=$1
current_version=$(run_cmd /usr/bin/hipconfig --version | awk -F'.' '{print $1"."$2}')
if [ $? -ne 0 ]; then
  echo "Error: failed to execute hipconfig --version"
  exit 1
fi

if [ "$expect_version" != "$current_version" ]; then
  echo "current rocm version $current_version, but the expect value is $expect_version"
  exit 1
fi$script$,
        'Built-in gpu check gpu_rocm_version (error code 011), seeded from the agent embed.'
    ),
    (
        'gpu_rocminfo_013.sh', '013', 'gpu', 'gpu_rocminfo', 'critical',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

if ! run_cmd ls /usr/bin/rocminfo >/dev/null 2>&1; then
  exit 2
fi

run_cmd /usr/bin/rocminfo > /dev/null 2>&1
if [ $? -ne 0 ]; then
  echo "Error: failed to execute rocminfo"
  exit 1
fi$script$,
        'Built-in gpu check gpu_rocminfo (error code 013), seeded from the agent embed.'
    ),
    (
        'gpu_temperature_006.sh', '006', 'gpu', 'gpu_temperature', 'critical',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

if [ ! -f "/tmp/rocm-smi" ]; then
  exit 0
fi

if [ "$#" -lt 1 ]; then
  echo "Usage: $0 <temperature>"
  echo "Example: $0 100"
  exit 2
fi

data=$(run_cmd /usr/bin/rocm-smi -t | grep Temperature | grep GPU)
if [ $? -ne 0 ]; then
  echo "Error: failed to execute rocm-smi -t"
  exit 2
fi

threshold=$1
while read -r line; do
  temp=$(echo "$line" | awk '{print $NF}')
  temp=$(echo "$temp / 1" | bc)
  if [ $temp -ge $threshold ]; then
    echo "Warning: GPU temperature is too high! Current temperature exceeds the safe threshold of $threshold°C."
  	exit 1
  fi
done <<< "$data"$script$,
        'Built-in gpu check gpu_temperature (error code 006), seeded from the agent embed.'
    ),
    (
        'gpu_xgmi_link_010.sh', '010', 'gpu', 'gpu_xgmi_link', 'critical',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

# Check if dmesg exists
if ! run_cmd which dmesg >/dev/null 2>&1; then
  exit 2  # Tool not found, skip check
fi

msg=$(run_cmd dmesg | grep -i xgmi | grep "link error")
if [ $? -eq 0 ]; then
  echo "Error: $msg"
  exit 1
fi
$script$,
        'Built-in gpu check gpu_xgmi_link (error code 010), seeded from the agent embed.'
    ),
    (
        'net_ainic_devices_208.sh', '208', 'net', 'net_ainic_devices', 'warning',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

# Check if nicctl exists
if ! run_cmd which nicctl >/dev/null 2>&1; then
  exit 2  # Tool not found, skip check
fi

if [ -z "$1" ]; then
  echo "Usage: $0 \"device1,device2,...\""
  echo "Example: $0 \"bnxt_re0,bnxt_re1,bnxt_re2\""
  exit 2
fi

NIC_COUNT=$(run_cmd /usr/sbin/nicctl show environment | grep ^NIC | wc -l)
IFS=',' read -ra DEV_ARRAY <<< "$1"
if [ "${#DEV_ARRAY[@]}" -ne "$NIC_COUNT" ]; then
  echo "Error: Device count mismatch, ${#DEV_ARRAY[@]} IB devices configured but $NIC_COUNT AI NIC cards found"
  exit 1
fi
$script$,
        'Built-in net check net_ainic_devices (error code 208), seeded from the agent embed.'
    ),
    (
        'net_bnxt_load_204.sh', '204', 'net', 'net_bnxt_load', 'warning',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

# Auto-detect NIC type and check corresponding RDMA module
HAS_IONIC=$(run_cmd lsmod | grep -c '^ionic_rdma ')
HAS_BNXT=$(run_cmd lsmod | grep -c '^bnxt_re ')

if [ "$HAS_IONIC" -gt 0 ]; then
  # Pensando cluster: ionic_rdma loaded, verify ionic base module
  run_cmd lsmod | grep '^ionic ' > /dev/null
  if [ $? -ne 0 ]; then
    echo "Error: ionic_rdma loaded but ionic base module not found"
    exit 1
  fi
  exit 0
elif [ "$HAS_BNXT" -gt 0 ]; then
  # Broadcom cluster: bnxt_re loaded, verify bnxt_en base module
  run_cmd lsmod | grep '^bnxt_en ' > /dev/null
  if [ $? -ne 0 ]; then
    echo "Error: bnxt_re loaded but bnxt_en module not found"
    exit 1
  fi
  exit 0
fi

# Neither RDMA module loaded, check which NIC hardware exists
HAS_IONIC_DEV=$(run_cmd ls /sys/class/infiniband/ 2>/dev/null | grep -c '^ionic_')
if [ "$HAS_IONIC_DEV" -gt 0 ]; then
  echo "Error: Pensando RDMA devices found but ionic_rdma module not loaded"
  exit 1
fi

HAS_BNXT_EN=$(run_cmd lsmod | grep -c '^bnxt_en ')
if [ "$HAS_BNXT_EN" -gt 0 ]; then
  echo "Error: bnxt_en loaded but bnxt_re (RDMA) module not loaded"
  exit 1
fi

# No known RDMA NIC detected, skip
exit 2
$script$,
        'Built-in net check net_bnxt_load (error code 204), seeded from the agent embed.'
    ),
    (
        'net_ethernet_id_203.sh', '203', 'net', 'net_ethernet_id', 'warning',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

if [ -z "$1" ]; then
  echo "Usage: $0 <search_id>"
  exit 2
fi

SEARCH_ID="$1"

run_cmd ls /usr/sbin/ifconfig > /dev/null
if [ $? -ne 0 ]; then
  exit 2
fi

run_cmd /usr/sbin/ifconfig | grep "$SEARCH_ID" > /dev/null
if [ $? -ne 0 ]; then
  echo "Error: No network interface found containing \"$SEARCH_ID\""
  exit 1
fi$script$,
        'Built-in net check net_ethernet_id (error code 203), seeded from the agent embed.'
    ),
    (
        'net_ethtool_202.sh', '202', 'net', 'net_ethtool', 'warning',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

# Check if rdma tool exists
if ! run_cmd which rdma >/dev/null 2>&1; then
  exit 2  # Tool not found, skip check
fi

data=$(run_cmd /usr/bin/rdma link show | grep LINK_UP | grep ACTIVE)
if [ $? -ne 0 ]; then
  echo "Error: failed to execute rdma"
  exit 2
fi

run_cmd ls /usr/sbin/ethtool > /dev/null
if [ $? -ne 0 ]; then
  exit 2
fi

# Default: skip self-test (may briefly affect network)
# Set ETHTOOL_RUN_TEST=1 to enable self-test
if [ "${ETHTOOL_RUN_TEST:-0}" != "1" ]; then
  echo "Info: ethtool self-test skipped (set ETHTOOL_RUN_TEST=1 to enable)"
  exit 0
fi

while read -r line; do
  netdev=$(echo "$line" | awk '{print $NF}')
  run_cmd /usr/sbin/ethtool -t $netdev online | grep "FAIL" > /dev/null
  if [ $? -eq 0 ]; then
      echo "Error: failed to test $netdev"
      exit 1
  fi
done <<< "$data"
$script$,
        'Built-in net check net_ethtool (error code 202), seeded from the agent embed.'
    ),
    (
        'net_ib_devices_206.sh', '206', 'net', 'net_ib_devices', 'warning',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

# check_ibv_device.sh
# Purpose: Check if comma-separated RDMA device names exist in ibv_devices output.
# Exit: 0 if all devices are valid, 1 otherwise, 2 if tool not available.

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

# Check if ibv_devices exists
if ! run_cmd which ibv_devices >/dev/null 2>&1; then
  exit 2  # Tool not found, skip check
fi

if [ -z "$1" ]; then
  echo "Usage: $0 \"device1,device2,...\""
  echo "Example: $0 \"bnxt_re0,bnxt_re1,bnxt_re2\""
  exit 2
fi

input_devices="$1"

# Get list of available RDMA devices (skip header lines)
available_devices=$(run_cmd /usr/bin/ibv_devices | awk 'NR > 2 {print $1}')
readarray -t avail_array <<< "$available_devices"

# Split input by comma
IFS=',' read -ra dev_array <<< "$input_devices"

# Check each device
for dev in "${dev_array[@]}"; do
  dev=$(echo "$dev" | xargs)  # Trim whitespace
  if [ -z "$dev" ]; then
    continue
  fi

  # Use exact line match to avoid partial/substring match
  if ! printf '%s\n' "${avail_array[@]}" | grep -qx "$dev"; then
    echo "Error: Device '$dev' is not found in ibv_devices."
    exit 1
  fi
done
$script$,
        'Built-in net check net_ib_devices (error code 206), seeded from the agent embed.'
    ),
    (
        'net_ib_gid_207.sh', '207', 'net', 'net_ib_gid', 'warning',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

# Check if ibv_devinfo exists
if ! run_cmd which ibv_devinfo >/dev/null 2>&1; then
  exit 2  # Tool not found, skip check
fi

run_cmd ibv_devinfo -vv | grep -q "RoCE v2"
if [[ $? -ne 0 ]]; then
  echo "Error: Device is not RoCE v2"
  exit 2
fi

check_gid() {
    local gid_data=$(run_cmd /usr/bin/ibv_devinfo -vv | grep GID)
    while IFS= read -r line; do
        if [[ $line =~ GID\[([0-9]+)\] ]]; then
            gid_index=${BASH_REMATCH[1]}
            if (( gid_index < 0 || gid_index > 3 )); then
                echo "Error: Invalid GID index found: $gid_index (must be 0-3), line: $line" >&2
                return 1
            fi
        fi
    done <<< "$gid_data"
    return 0
}

# Check GID - warning only, no automatic repair
if ! check_gid; then
    echo "Error: Invalid GID detected. Manual repair required:"
    echo "  rmmod bnxt_re && sleep 5 && rmmod bnxt_en && sleep 2 && modprobe bnxt_re"
    exit 1
fi
$script$,
        'Built-in net check net_ib_gid (error code 207), seeded from the agent embed.'
    ),
    (
        'net_ib_status_201.sh', '201', 'net', 'net_ib_status', 'warning',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

# Check if ibstatus exists
if ! run_cmd which ibstatus >/dev/null 2>&1; then
  exit 2  # Tool not found, skip check
fi

if [ -z "$1" ]; then
  echo "Usage: $0 \"device1,device2,...\""
  echo "Example: $0 \"bnxt_re0,bnxt_re1,bnxt_re2\""
  exit 2
fi

IFS=',' read -ra DEV_ARRAY <<< "$1"
for dev in "${DEV_ARRAY[@]}"; do
  dev=$(echo "$dev" | xargs)

  OUTPUT=$(run_cmd /usr/sbin/ibstatus "$dev" 2>&1)
  ret=$?
  if [ $ret -ne 0 ]; then
    exit 1
  fi

  STATE_LINE=$(echo "$OUTPUT" | grep "state:" | head -n1)
  if [ -z "$STATE_LINE" ]; then
    exit 1
  fi

  STATE=$(echo "$STATE_LINE" | awk -F':' '{print $3}' | xargs)
  if [ "$STATE" != "ACTIVE" ]; then
    echo "Error: Device '$dev' is DOWN!"
    exit 1
  fi
done
$script$,
        'Built-in net check net_ib_status (error code 201), seeded from the agent embed.'
    ),
    (
        'net_sys_resolved_209.sh', '209', 'net', 'net_sys_resolved', 'warning',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

# Check if systemctl exists
if ! run_cmd which systemctl >/dev/null 2>&1; then
  exit 2  # Tool not found, skip check
fi

SERVICE_NAME="systemd-resolved"

check_service() {
    run_cmd systemctl is-active "$SERVICE_NAME" 2>/dev/null
}

STATUS=$(check_service)
if [ "$STATUS" = "active" ]; then
    echo "$SERVICE_NAME Status: ✓ RUNNING"
    exit 0
elif [ "$STATUS" = "inactive" ]; then
    echo "$SERVICE_NAME Status: ✗ STOPPED"
    exit 1
elif [ "$STATUS" = "failed" ]; then
    echo "$SERVICE_NAME Status: ✗ FAILED"
    exit 1
else
    echo "$SERVICE_NAME Status: ? UNKNOWN ($STATUS)"
    exit 2
fi
$script$,
        'Built-in net check net_sys_resolved (error code 209), seeded from the agent embed.'
    ),
    (
        'nfs_check_401.sh', '401', 'nfs', 'nfs_check', 'warning',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

if [ "$#" -lt 3 ]; then
  exit 2
fi

NFS_SERVER="$1"
NFS_PATH="$2"
MOUNT_POINT=$3
if [ -z "$NFS_SERVER" ] || [ -z "$NFS_PATH" ] || [ -z "$MOUNT_POINT" ]; then
  echo "Usage: $0 <nfs_server> <nfs_path> <nfs_mount>"
  echo "Example: $0 45.76.27.91 /mnt/nvme0 /nfs"
  exit 2
fi

# Check if already mounted
run_cmd df -h | grep -q "$MOUNT_POINT" > /dev/null
if [ $? -eq 0 ]; then
  exit 0  # Already mounted, check passed
fi

# Default: check only, do not mount
# Set NFS_AUTO_MOUNT=1 to enable automatic mounting
if [ "${NFS_AUTO_MOUNT:-0}" != "1" ]; then
  echo "Error: NFS not mounted at $MOUNT_POINT"
  echo "  Expected: $NFS_SERVER:$NFS_PATH -> $MOUNT_POINT"
  echo "  To enable auto-mount, set NFS_AUTO_MOUNT=1"
  exit 1
fi

# Auto-mount logic (requires NFS_AUTO_MOUNT=1)
echo "Info: Auto-mounting NFS (NFS_AUTO_MOUNT=1)"
run_cmd mkdir -p "$MOUNT_POINT"
if [ $? -ne 0 ]; then
  echo "Failed to create directory: $MOUNT_POINT"
  exit 1
fi

run_cmd mount -t nfs4 "$NFS_SERVER:$NFS_PATH" "$MOUNT_POINT"
if [ $? -ne 0 ]; then
  echo "NFS mount failed: $NFS_SERVER:$NFS_PATH -> $MOUNT_POINT"
  exit 1
else
  echo "NFS mounted successfully: $NFS_SERVER:$NFS_PATH -> $MOUNT_POINT"
fi
$script$,
        'Built-in nfs check nfs_check (error code 401), seeded from the agent embed.'
    ),
    (
        'sys_acsctl_305.sh', '305', 'sys', 'sys_acsctl', 'warning',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

# Check if lspci exists
if ! run_cmd which lspci >/dev/null 2>&1; then
  exit 2  # Tool not found, skip check
fi

count=$(run_cmd /usr/bin/lspci -vvv | grep ACSCtl | grep "SrcValid+" | wc -l)
if [ $? -ne 0 ]; then
  echo "Error: failed to execute lspci"
  exit 2
fi

if [ $count -gt 0 ]; then
  echo 'acs is enabled'
  exit 1
fi
$script$,
        'Built-in sys check sys_acsctl (error code 305), seeded from the agent embed.'
    ),
    (
        'sys_boot_arguments_306.sh', '306', 'sys', 'sys_boot_arguments', 'warning',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

CMDLINE=$(run_cmd cat /proc/cmdline)
if [ $? -ne 0 ]; then
  exit 2
fi

# Required flags
FOUND_PCI_REALLOC=0
FOUND_IOMMU_PT=0
# Optional flags (at least one required)
FOUND_AMD_IOMMU=0
FOUND_INTEL_IOMMU=0

for cmd in `echo $CMDLINE`
do
  if [[ "$cmd" == "pci=realloc=off" ]]; then
    FOUND_PCI_REALLOC=1
  fi
  if [[ "$cmd" == "iommu=pt" ]]; then
    FOUND_IOMMU_PT=1
  fi
  if [[ "$cmd" == "amd_iommu=on" ]]; then
    FOUND_AMD_IOMMU=1
  fi
  if [[ "$cmd" == "intel_iommu=on" ]]; then
    FOUND_INTEL_IOMMU=1
  fi
done

# Check required: pci=realloc=off
if [ $FOUND_PCI_REALLOC -ne 1 ]; then
  echo "pci=realloc=off is not configured in kernel boot args" >&2
  exit 1
fi

# Check optional: amd_iommu=on OR intel_iommu=on or iommu=pt (at least one)
if [ $FOUND_AMD_IOMMU -ne 1 ] && [ $FOUND_INTEL_IOMMU -ne 1 ] && [ $FOUND_IOMMU_PT -ne 1 ]; then
  echo "Neither amd_iommu=on nor intel_iommu=on nor iommu=pt is configured in kernel boot args" >&2
  exit 1
fi
$script$,
        'Built-in sys check sys_boot_arguments (error code 306), seeded from the agent embed.'
    ),
    (
        'sys_containerd_303.sh', '303', 'sys', 'sys_containerd', 'warning',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

# Check if containerd binary exists
if ! run_cmd ls /usr/local/bin/containerd >/dev/null 2>&1; then
  echo "Info: containerd not installed, skipping"
  exit 2
fi

run_cmd ps aux | grep -q /usr/local/bin/containerd
if [ $? -ne 0 ]; then
  echo "Error: /usr/local/bin/containerd is not running"
  exit 1
fi
$script$,
        'Built-in sys check sys_containerd (error code 303), seeded from the agent embed.'
    ),
    (
        'sys_csi_wekafs_309.sh', '309', 'sys', 'sys_csi_wekafs', 'warning',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

# Check if crictl exists (K8s CRI runtime)
if ! run_cmd which crictl >/dev/null 2>&1; then
  echo "Info: crictl not found, skipping CSI check"
  exit 2
fi

CONTAINER_NAME="csi-wekafs-node"
output=$(run_cmd crictl ps 2>/dev/null | grep "$CONTAINER_NAME")

if [ -z "$output" ]; then
    echo "No $CONTAINER_NAME containers found, skipping check"
    exit 2  # Changed from exit 1 to exit 2 (skip)
fi

total=$(echo "$output" | wc -l)
if [ "$total" -ne 3 ]; then
    echo "Error: Expected 3 $CONTAINER_NAME containers, but found $total"
    exit 1
fi

running=$(echo "$output" | grep -c '\bRunning\b')

if [ "$running" -ne "$total" ]; then
    echo "Error: Not all $CONTAINER_NAME containers are running, Total: $total, Running: $running"
    exit 1
fi

echo "All $total $CONTAINER_NAME containers are running"
exit 0
$script$,
        'Built-in sys check sys_csi_wekafs (error code 309), seeded from the agent embed.'
    ),
    (
        'sys_docker_307.sh', '307', 'sys', 'sys_docker', 'warning',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

# Skip in Slurm environment - Docker is the normal runtime for Slurm jobs
if run_cmd pgrep -x slurmd >/dev/null 2>&1; then
  exit 2  # Slurm compute node, Docker containers are expected
fi

# Check if docker command exists
if ! run_cmd which docker >/dev/null 2>&1; then
  exit 2  # Docker not installed, skip check
fi

container_count=$(run_cmd docker ps --format '{{.ID}}' 2>/dev/null | wc -l)
if [ $? -ne 0 ]; then
  exit 2  # Cannot connect to Docker daemon, skip check
fi

if [ "$container_count" -le 0 ]; then
  exit 0  # No running containers, check passed
fi

# Warning only - do not perform any destructive operations
echo "Warning: $container_count Docker container(s) running on this node"
exit 1
$script$,
        'Built-in sys check sys_docker (error code 307), seeded from the agent embed.'
    ),
    (
        'sys_hostname_302.sh', '302', 'sys', 'sys_hostname', 'warning',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

run_cmd hostname > /dev/null
if [ $? -ne 0 ]; then
  echo "hostname is abnormal"
  exit 1
fi$script$,
        'Built-in sys check sys_hostname (error code 302), seeded from the agent embed.'
    ),
    (
        'sys_kernel_lock_304.sh', '304', 'sys', 'sys_kernel_lock', 'warning',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

if [ "$#" -lt 1 ]; then
  echo "Usage: $0 <interval>"
  echo "Example: $0 43200"
  exit 2
fi

current_time=$(date +%s)
previous_time=$((current_time - $1))
since1=$(date -d "@$previous_time" +'%Y-%m-%d %H:%M:%S')
since2=$(uptime -s)

timestamp1=$(date -d "$since1" +%s)
timestamp2=$(date -d "$since2" +%s)
since=$since1
if [ $timestamp1 -lt $timestamp2 ]; then
  since=$since2
fi

tmpfile=/tmp/.os_kernel
run_cmd /usr/bin/journalctl --since="$since" > $tmpfile
ret=$?
if [ $ret -ne 0 ]; then
  echo "Error: failed to exec journalctl, since=$since, ret=$ret"
  rm -f $tmpfile
  exit 2
fi

msg=`grep -i "bug: soft lockup" $tmpfile`
if [ $? -eq 0 ]; then
  echo "$msg"
  rm -f $tmpfile
  exit 1
fi

msg=`grep -i "bug: hard lockup" $tmpfile`
if [ $? -eq 0 ]; then
  echo "$msg"
  rm -f $tmpfile
  exit 1
fi
rm -f $tmpfile$script$,
        'Built-in sys check sys_kernel_lock (error code 304), seeded from the agent embed.'
    ),
    (
        'sys_pcie_link_308.sh', '308', 'sys', 'sys_pcie_link', 'warning',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

EXPECTED_SPEED="32GT/s"
EXPECTED_WIDTH="x16"
GPU_PRODUCT=$(run_cmd rocm-smi --showproductname | grep "Card Series" | head -1 | awk -F"\t" '{print $NF}')
if [ $? -ne 0 ] || [ -z "$GPU_PRODUCT" ]; then
  echo "Error: failed to get product"
  exit 2
fi

shopt -s nocasematch
model=""
if [[ "$GPU_PRODUCT" == *"mi300x"* ]]; then
  model="1002:74a1"
elif [[ "$GPU_PRODUCT" == *"mi325x"* ]]; then
  model="1002:74a5"
elif [[ "$GPU_PRODUCT" == *"mi350x"* ]]; then
  model="1002:75a0"
elif [[ "$GPU_PRODUCT" == *"mi355x"* ]]; then
  model="1002:75a3"
else
  echo "${LOG_HEADER}[$(date +'%Y-%m-%d %H:%M:%S')] [WARNING] The $GPU_PRODUCT is not supported" >&2
  exit 2
fi

PCI_OUTPUT=$(run_cmd lspci -d $model -vvv | grep -e DevSta -e LnkS)
if [ $? -ne 0 ]; then
  echo "failed to get PCI info"
  exit 1
fi

FATAL_ERR_FOUND=0
LINK_BAD=0

echo "$PCI_OUTPUT" | awk -v speed="$EXPECTED_SPEED" -v width="$EXPECTED_WIDTH" '
BEGIN {
    in_section = 0
}

/DevSta:/ {
    devsta = $0
    split(devsta, fields, ",")
    fatal_found = 0
    for (i in fields) {
        if (index(fields[i], "FatalErr+") != 0) {
            print "[ERROR] FatalErr+ found in DevSta"
            exit 1
        }
    }
}

/LnkSta:/ {
    line = $0
    if (line !~ ("Speed " speed)) {
        print "[ERROR] Expected Speed: " speed ", got different value"
        exit 1
    }
    if (line !~ ("Width " width)) {
        print "[ERROR] Expected Width: " width ", got different value"
        exit 1
    }
}
'

RESULT=$?

if [ $RESULT -eq 0 ]; then
  echo "[OK] All checks passed: No FatalErr and Link is ${EXPECTED_SPEED} ${EXPECTED_WIDTH}"
else
  echo "[FAIL] Some PCIe status check failed"
  exit 1
fi
$script$,
        'Built-in sys check sys_pcie_link (error code 308), seeded from the agent embed.'
    ),
    (
        'sys_timezone_301.sh', '301', 'sys', 'sys_timezone', 'warning',
        $script$#!/bin/bash

#
# Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
# See LICENSE for license information.
#

set -o pipefail

# Environment-aware command execution
run_cmd() {
    if [[ "${RUN_MODE:-container}" == "container" ]]; then
        nsenter --target 1 --mount --uts --ipc --net --pid -- "$@"
    else
        "$@"
    fi
}

run_cmd date | grep ' UTC ' > /dev/null
if [ $? -ne 0 ]; then
  echo "The time zone of node is not UTC zone"
  exit 1
fi$script$,
        'Built-in sys check sys_timezone (error code 301), seeded from the agent embed.'
    )
ON CONFLICT (name) DO NOTHING;

-- ============================================================
-- fault-manager/deploy/migrations/017_action_binding.sql
-- ============================================================
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Bind actions to error codes, replacing the ordered remediation policy list.
--
-- Today the mapping lives in fault-manager's YAML as remediation.policies, an
-- ordered list where the first match wins. That ordering is the problem: the
-- shipped config has "0*" -> gpu-reset ahead of "007" -> reboot, and because
-- 007 starts with 0 the earlier entry shadows the later one, so the driver-crash
-- policy has never fired. Nothing in the config makes that visible.
--
-- Here precedence is by specificity rather than row order: an exact code beats a
-- prefix, a longer prefix beats a shorter one, and "*" is the fallback. Order in
-- the table means nothing, so a binding cannot be silently shadowed by one that
-- happens to be listed above it.
--
-- Specificity resolves within a phase, not across the table. Contain and
-- remediate answer different questions ("stop the damage" vs "fix it"), so a
-- node still gets tainted while its most specific repair action is chosen. Two
-- bindings of equal specificity in the same phase are both kept: equal
-- specificity is co-selection, only a more specific binding is an override.
--
-- error_code is the key because it is the stable identity of what went wrong.
-- Alerts that come from an alert_rules rule rather than a detection script have
-- no error code and keep their existing binding in alert_rules.config.actions.
-- Consumed by: fault-manager (action planning), robust-api (binding CRUD).

CREATE TABLE IF NOT EXISTS action_binding (
    id          BIGSERIAL PRIMARY KEY,
    -- Exact code ("007"), prefix glob ("0*"), or catch-all ("*"). Same dialect
    -- as the remediation policies this replaces, so existing patterns port over
    -- unchanged.
    error_code  VARCHAR(20)  NOT NULL,
    action      VARCHAR(255) NOT NULL,               -- -> action_catalog.name
    -- Minimum severity for the binding to apply; NULL = any. Replaces the old
    -- policy's severities list. Now that severity is declared per script rather
    -- than inferred from the error code, this is a real gate again.
    min_severity VARCHAR(20),
    enabled     BOOLEAN      NOT NULL DEFAULT TRUE,
    description TEXT,
    created_at  TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_action_binding UNIQUE (error_code, action)
);
CREATE INDEX IF NOT EXISTS idx_action_binding_enabled ON action_binding (enabled) WHERE enabled = TRUE;

-- The actions the bindings below refer to. gpu-reset and reboot are dispatched
-- to the agent, which already implements both as built-in task handlers.
--
-- Both are remediate, which by the phase contract never runs unattended
-- (ActionCatalogRow.AutoExecutable). The old engine dispatched them
-- automatically; that gate closing is a deliberate change, not an oversight —
-- an irreversible repair waits for a human. What this migration replicates is
-- which action a code maps to, not whether it fires by itself.
INSERT INTO action_catalog
    (name, phase, scope, reverse_action, is_reverse, destructive, requires_approval,
     executor_type, executor_ref, timeout_seconds, max_retries, description)
VALUES
    ('gpu-reset', 'remediate', 'gpu', NULL, FALSE, TRUE, TRUE,
     'agent-script', 'gpu-reset', 300, 1,
     'Reset a GPU in place. Irreversible from the workload''s point of view: whatever was using the device dies.'),
    ('reboot',    'remediate', 'node', NULL, FALSE, TRUE, TRUE,
     'agent-script', 'reboot', 900, 0,
     'Reboot the node. No retries: a reboot that appears to fail may still be in progress, and issuing a second one is worse than waiting.')
ON CONFLICT (name) DO NOTHING;

-- Reproduces the intent of remediation.policies, with the shadowing fixed.
--
-- Deliberately absent: collect-logs. The old policies attached it to every
-- match, but it is evidence collection rather than a disposition, and the
-- contain/remediate/verify vocabulary has no honest place for it. Forcing it
-- into one would misuse the phase contract. Nothing performs it now — the
-- legacy engine that did was retired in the same change that introduced this
-- table, and dmesg capture moved to fluentbit. If on-demand evidence collection
-- comes back it needs a home of its own rather than a phase it does not fit.
INSERT INTO action_binding (error_code, action, min_severity, description)
VALUES
    ('*',   'taint',     NULL,       'Any confirmed fault isolates the node. Reversible, so it runs unattended.'),
    ('0*',  'gpu-reset', 'critical', 'GPU faults reset the device (was: the ecc-uncorrectable policy).'),
    ('007', 'reboot',    'critical', 'Driver crash needs the node restarted. More specific than 0*, so it wins for 007 instead of being shadowed by it as in the policy list.')
ON CONFLICT (error_code, action) DO NOTHING;

-- ============================================================
-- fault-manager/deploy/migrations/018_fault_action_task.sql
-- ============================================================
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Tie an agent-executed action to the task that carries it out.
--
-- Actions run by the agent are asynchronous: fault-manager hands the task to
-- the agent over the stream and the result arrives later in task_queue. Without
-- a link between the two, handing over the task was being treated as having
-- carried it out, so an action was recorded as executed before anything ran —
-- and if the delivery then failed or the agent refused the task, the action
-- still moved on into verification and reclaim instead of staying retryable.
--
-- With the task id recorded, the executor leaves the action in `executing` and
-- lets the task's own outcome decide: success promotes it to executed, failure
-- returns it for another attempt or gives up.
--
-- Nullable because most actions do not need it: builtin actions like taint are
-- applied in-process and are already finished when the call returns.
-- Consumed by: fault-manager (action executor).

ALTER TABLE fault_action ADD COLUMN IF NOT EXISTS task_id VARCHAR(64);

-- Partial: only in-flight agent tasks are ever looked up by this.
CREATE INDEX IF NOT EXISTS idx_fault_action_task ON fault_action (task_id)
    WHERE task_id IS NOT NULL;

-- ============================================================
-- fault-manager/deploy/migrations/019_failover_action.sql
-- ============================================================
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Bring workload failover into the action model.
--
-- Failover was the one disposition that stayed outside the ledger. workload-
-- manager inferred it: it read faults.action and treated the presence of any of
-- three hard-coded names (taint / drain / disable) as "this node is out of
-- service", then drained the node and moved the jobs. That inference fired too
-- early (the projection included planned actions, so jobs were evacuated from
-- nodes that were never taken out of service), had no undo of its own (a sweep
-- with no hysteresis and no reference counting, so a flapping check left the
-- taint steady and drain/restore oscillating), and welded two decisions
-- together (anything that tainted also moved the jobs, so "no new work here,
-- let the running job finish" could not be expressed).
--
-- As a catalog action all three go away: failover gets a fault_action row with
-- its own status, readmit is its reverse and inherits the hysteresis window and
-- cross-fault holder count, and the binding decides per error code whether a
-- fault taints, fails over, or both.
--
-- executor_type is workload-manager because the effect is on placement, and
-- fault-manager cannot place workloads. The ledger is shared; execution is not.
-- Consumed by: workload-manager (execution + reclaim), fault-manager (planning).

INSERT INTO action_catalog
    (name, phase, scope, reverse_action, is_reverse, destructive, requires_approval,
     executor_type, executor_ref, timeout_seconds, max_retries, description)
VALUES
    ('failover', 'contain', 'node', 'readmit', FALSE, FALSE, FALSE,
     'workload-manager', NULL, 300, 3,
     'Evacuate the node: stop placing new workloads on it and re-dispatch the ones already there. Reversible via readmit, so it runs unattended.'),
    ('readmit',  'contain', 'node', NULL,      TRUE,  FALSE, FALSE,
     'workload-manager', NULL, 120, 3,
     'Undo of failover. Returns the node to the schedulable pool once the last fault holding it has let go.')
ON CONFLICT (name) DO NOTHING;

-- Preserves the behaviour the taint/drain/disable inference had: every confirmed
-- fault both isolates the node and moves the work off it. The difference is that
-- it is now a row an operator can delete.
INSERT INTO action_binding (error_code, action, min_severity, description)
VALUES
    ('*', 'failover', NULL, 'Any confirmed fault evacuates the node''s workloads. Reversible via readmit, so it runs unattended.')
ON CONFLICT (error_code, action) DO NOTHING;

-- Hand the existing drains over to the new owner. Nodes drained by the old
-- inference have no fault_action row, and the no-hysteresis sweep that used to
-- restore them is gone, so nothing would ever release them. A node whose fault
-- is still open is drained again on the next planning cycle, this time with a
-- row recording why; the k8s taint is unaffected meanwhile. No-op on a fresh
-- install. Safe because the fault linker was the only writer of this state.
UPDATE workspace_node_mapping SET state = 'active', updated_at = NOW()
WHERE state = 'draining';

-- ============================================================
-- fault-manager/deploy/migrations/020_faults_severity.sql
-- ============================================================
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Savior: a fault carries its own severity.
--
-- Severity existed only on the alerts a fault was promoted from, and on the rule
-- that admitted them as a floor (fault_rules.min_severity). Neither answers "how
-- bad is this fault", which is what a consumer deciding whether to act on it
-- needs: the rule's floor is what was let in, not what arrived, and the alerts
-- are a join away and disagree with each other.
--
-- The stored value is the peak over the contributing alerts, not the first one's.
-- A fault aggregating a warning and a critical is a critical fault — gating it on
-- whichever alert happened to be scanned first would let the worst signal in a
-- group decide nothing.
--
-- Defaults to 'warning' rather than 'critical' so that rows predating this column
-- do not read as the most severe thing in the table, and so an unset value cannot
-- silently clear a threshold. Existing rows keep the default; they are not
-- backfilled from fault_alerts because a resolved episode's severity is not
-- recoverable in general and a wrong backfill is worse than an honest default.
--
-- Consumed by: fault-manager (promotion, disposition matching), workload-manager
-- (failover severity threshold).

ALTER TABLE faults ADD COLUMN IF NOT EXISTS severity VARCHAR(20) NOT NULL DEFAULT 'warning';

-- Partial on the active rows, because every consumer of severity is asking about
-- a fault that is still open.
CREATE INDEX IF NOT EXISTS idx_faults_severity_active
    ON faults (severity) WHERE deleted_at IS NULL;

-- ===== fault-manager/deploy/migrations/021_node_availability_derived.sql =====
-- Node availability becomes a projection of the action ledger. Four writers of
-- one fact -- workspace_node_mapping.state from workload-manager's failover,
-- node_registry.unschedulable from the bare-metal adapter, node_registry.taints
-- from nothing at all, and fault_action which knew all along -- meant whichever
-- ran last won, and none of them could see the others: two faults isolating one
-- node, the first to recover handed it back while the second was still
-- evacuating it. Both columns stay, because their populations differ and the
-- capacity queries depend on that; one predicate now derives both. Nothing may
-- write them directly. Full rationale in the migration file.

COMMENT ON COLUMN workspace_node_mapping.state IS
    'active | draining. DERIVED from fault_action by fault-manager: a node is '
    'draining while it holds a contain-phase action whose effect is still on the '
    'cluster. Do not write directly -- a lone write cannot see the other faults '
    'holding this node. See migration 021.';

COMMENT ON COLUMN node_registry.unschedulable IS
    'DERIVED from fault_action by fault-manager, same predicate as '
    'workspace_node_mapping.state. Do not write directly. See migration 021.';

COMMENT ON COLUMN node_registry.taints IS
    'DEPRECATED: declared but never written. Node isolation is recorded in '
    'fault_action and projected onto unschedulable.';

-- One-time reconcile, so the first deploy does not wait for a node to happen to
-- see a ledger transition. Anything marked unavailable with no ledger row behind
-- it was leaked isolation and is released here.
WITH closed AS (
    SELECT DISTINCT f.node_name
    FROM fault_action fa
    JOIN faults f ON f.id = fa.fault_id
    LEFT JOIN action_catalog ac ON ac.name = fa.action
    WHERE f.deleted_at IS NULL
      AND fa.phase = 'contain'
      AND COALESCE(ac.is_reverse, FALSE) = FALSE
      AND fa.status IN ('executing', 'executed', 'pinned', 'verify_failed',
                        'pending_reclaim', 'reclaiming', 'reclaim_failed')
)
UPDATE node_registry nr SET
    unschedulable = (nr.node_name IN (SELECT node_name FROM closed)),
    updated_at = NOW()
WHERE COALESCE(nr.unschedulable, FALSE)
      IS DISTINCT FROM (nr.node_name IN (SELECT node_name FROM closed));

WITH closed AS (
    SELECT DISTINCT f.node_name
    FROM fault_action fa
    JOIN faults f ON f.id = fa.fault_id
    LEFT JOIN action_catalog ac ON ac.name = fa.action
    WHERE f.deleted_at IS NULL
      AND fa.phase = 'contain'
      AND COALESCE(ac.is_reverse, FALSE) = FALSE
      AND fa.status IN ('executing', 'executed', 'pinned', 'verify_failed',
                        'pending_reclaim', 'reclaiming', 'reclaim_failed')
)
UPDATE workspace_node_mapping m SET
    state = CASE WHEN m.node_name IN (SELECT node_name FROM closed)
                 THEN 'draining' ELSE 'active' END,
    updated_at = NOW()
WHERE m.state IS DISTINCT FROM
      CASE WHEN m.node_name IN (SELECT node_name FROM closed)
           THEN 'draining' ELSE 'active' END;

-- ===== fault-manager/deploy/migrations/022_merge_node_registry.sql =====
-- One node table: node_registry folds into nodes.
--
-- Two tables described the same machines from different angles. `nodes` was
-- written by the controller watchers (k8s / slurm / spur) and carried inventory
-- and capacity; node_registry was written by fault-agent registration and
-- carried health and reachability. Neither was a superset, so answering an
-- ordinary question about a node meant joining them and knowing which side owned
-- which column -- and getting that wrong is silent, because a LEFT JOIN that
-- misses returns NULL rather than an error.
--
-- The split was already leaking in three visible ways:
--
--   * ReconcileNodeRegistryInfraType existed only to copy nodes.infra_type onto
--     node_registry.infra_type on a timer, because the agent's self-reported
--     plane is wrong (it says "slurm" for a node the spur watcher manages). One
--     fact, two homes, patched periodically.
--   * ListSDNodes hand-wrote the union of both tables, with precedence rules for
--     infra_type and address spelled out in a comment, because no single table
--     could answer "every node we know about".
--   * That same query selects node_registry.address, a column migration 005
--     added to the spur schema and never to the Helm one. The Prometheus
--     service-discovery endpoint is broken on the Helm deployment today, and has
--     been since the column was referenced.
--
-- What makes the merge safe to do rather than just desirable is that the two
-- populations are not interchangeable, and one column now says which is which.
-- agent_registered marks the rows node_registry used to hold. Every reader that
-- meant "nodes with a fault agent" -- the cluster and KPI totals, the node
-- listings, the selector facts -- gates on it, so those answers do not change.
-- Without it the totals would silently take in every watcher-observed node: on
-- the spur cluster that is 254 becoming 261.
--
-- Five columns are dropped rather than carried. labels, taints, flavor_id,
-- template_id and pool_id were declared by node_registry and never written by
-- anything -- LoadNodeFacts says so in a comment and explicitly refuses to read
-- them, and they are NULL in every row of both live deployments. Carrying an
-- always-NULL column into the merged table would preserve nothing but the
-- suggestion that something populates it. nodes.labels, which the watchers do
-- write, keeps the name.
-- Consumed by: fault-manager (registration, health, selector facts), robust-api
-- (node and cluster endpoints), workload-manager (capacity, service discovery),
-- training-analyzer (dashboard totals).

-- The agent-registration facts, on the table that already held the inventory.
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS health_status   VARCHAR(50) NOT NULL DEFAULT 'healthy';
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS manage_status   VARCHAR(50) NOT NULL DEFAULT 'unmanaged';
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS fault_count     INT         NOT NULL DEFAULT 0;
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS healthy_streak  INT         NOT NULL DEFAULT 0;
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS last_report_at  TIMESTAMPTZ;
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS first_seen_at   TIMESTAMPTZ NOT NULL DEFAULT NOW();
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS resources       JSONB;
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS agent_connected BOOLEAN     NOT NULL DEFAULT FALSE;

-- Derived from the action ledger, same contract as migration 021 set for
-- node_registry.unschedulable: nothing may write it alone.
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS unschedulable   BOOLEAN     NOT NULL DEFAULT FALSE;

-- The discriminator. FALSE means the watchers saw this machine and no agent has
-- registered on it -- a real state, not an absence of information: 7 of the 260
-- nodes on the spur cluster are in it, GPUs and workspace and all.
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS agent_registered BOOLEAN    NOT NULL DEFAULT FALSE;

CREATE INDEX IF NOT EXISTS idx_nodes_agent_registered ON nodes (agent_registered)
    WHERE agent_registered = TRUE;
CREATE INDEX IF NOT EXISTS idx_nodes_health ON nodes (health_status);
CREATE INDEX IF NOT EXISTS idx_nodes_infra ON nodes (infra_type);

COMMENT ON COLUMN nodes.agent_registered IS
    'TRUE for nodes a fault agent has registered -- the population node_registry '
    'used to hold. Readers that mean "nodes with an agent" must gate on this; the '
    'table also holds watcher-observed nodes that have no agent.';

COMMENT ON COLUMN nodes.unschedulable IS
    'DERIVED from fault_action by fault-manager. Do not write directly -- a lone '
    'write cannot see the other faults holding this node. See migration 021.';

DO $merge$
DECLARE
    registry_rows INT := 0;
    folded_rows   INT := 0;
    registered    INT := 0;
BEGIN
    -- Guarded so the file stays re-appliable: the schema blobs are re-run on
    -- every deploy, and after the table is gone there is nothing to fold in.
    --
    -- Replaying a blob does recreate it first, empty, because the migration that
    -- created it is still part of the transcript further up. Folding nothing and
    -- dropping it again is the right outcome and the reason the count below is
    -- reported: on the run that matters it names how many nodes moved, and on
    -- every run after that it says zero.
    IF to_regclass('node_registry') IS NULL THEN
        RAISE NOTICE 'node merge: node_registry already folded into nodes, nothing to do';
        RETURN;
    END IF;

    -- Resolve each registry row to the name the rest of the system knows the
    -- machine by, then keep one row per machine.
    --
    -- The two are not always the same. One agent registered a node by FQDN while
    -- every other table refers to it by its short name, so node_registry holds
    -- node-002 and node-002.cluster-a.example.com as if they were two
    -- machines. Folding that in unresolved would invent a node: a 261st row that
    -- no watcher has ever seen and no workload can land on, carrying half the
    -- real node's health. Only the suffix is dropped, and only when the short
    -- name is one the watchers already know -- an agent-only node with a dotted
    -- name keeps it, because there is nothing to say it is the same machine as
    -- anything else.
    --
    -- Where that leaves two rows for one machine, the more recent report wins
    -- whole. Merging them column by column would blend a live agent's health
    -- with a stale one's, and the older row here is exactly the sort that has
    -- been superseded: last heard from four days earlier, agent disconnected.
    CREATE TEMP TABLE registry_folded ON COMMIT DROP AS
    WITH resolved AS (
        SELECT nr.*,
               CASE
                   WHEN EXISTS (SELECT 1 FROM nodes n WHERE n.node_name = nr.node_name)
                       THEN nr.node_name
                   WHEN position('.' IN nr.node_name) > 0
                        AND EXISTS (SELECT 1 FROM nodes n
                                    WHERE n.node_name = split_part(nr.node_name, '.', 1))
                       THEN split_part(nr.node_name, '.', 1)
                   ELSE nr.node_name
               END AS canonical_name
        FROM node_registry nr
    )
    SELECT DISTINCT ON (canonical_name)
           canonical_name, infra_type, health_status, manage_status, fault_count,
           healthy_streak, last_report_at, first_seen_at, unschedulable, resources,
           agent_connected, updated_at,
           -- Read through to_jsonb rather than naming the column: migration 005
           -- added node_registry.address to the spur schema and never to the Helm
           -- one, so referencing it directly would fail on half the deployments --
           -- which is the bug this merge is partly here to end.
           to_jsonb(resolved) ->> 'address' AS address
    FROM resolved
    ORDER BY canonical_name, last_report_at DESC NULLS LAST, updated_at DESC NULLS LAST;

    SELECT count(*) INTO registry_rows FROM node_registry;
    SELECT count(*) INTO folded_rows   FROM registry_folded;
    IF registry_rows > folded_rows THEN
        RAISE NOTICE 'node merge: collapsed % duplicate registry row(s) onto a name the watchers know',
            registry_rows - folded_rows;
    END IF;

    -- Machines both sides already knew about.
    --
    -- infra_type is not taken from the registry: the watchers are the authority
    -- on which plane manages a node, which is the whole reason the reconciler
    -- this replaces existed. first_seen_at takes the earlier of the two, since it
    -- answers when the machine was first seen at all, by either half.
    UPDATE nodes n SET
        agent_registered = TRUE,
        health_status    = f.health_status,
        manage_status    = f.manage_status,
        fault_count      = f.fault_count,
        healthy_streak   = f.healthy_streak,
        last_report_at   = f.last_report_at,
        first_seen_at    = LEAST(n.created_at, f.first_seen_at),
        unschedulable    = f.unschedulable,
        resources        = COALESCE(f.resources, n.resources),
        agent_connected  = f.agent_connected,
        address          = COALESCE(NULLIF(n.address, ''), NULLIF(f.address, ''), n.address),
        updated_at       = GREATEST(n.updated_at, f.updated_at)
    FROM registry_folded f
    WHERE n.node_name = f.canonical_name;

    -- Machines only the agent knew about. They keep the plane the agent reported,
    -- since no watcher has a better answer; baremetal is the fallback, matching
    -- what ListSDNodes assumed for exactly this population.
    INSERT INTO nodes (node_name, infra_type, agent_registered, health_status,
                       manage_status, fault_count, healthy_streak, last_report_at,
                       first_seen_at, unschedulable, resources, agent_connected,
                       address, created_at, updated_at)
    SELECT f.canonical_name,
           COALESCE(NULLIF(f.infra_type, ''), 'baremetal'),
           TRUE, f.health_status, f.manage_status, f.fault_count, f.healthy_streak,
           f.last_report_at, f.first_seen_at, f.unschedulable, f.resources,
           f.agent_connected, COALESCE(f.address, ''), f.first_seen_at, f.updated_at
    FROM registry_folded f
    WHERE NOT EXISTS (SELECT 1 FROM nodes n WHERE n.node_name = f.canonical_name);

    SELECT count(*) INTO registered FROM nodes WHERE agent_registered;
    RAISE NOTICE 'node merge: % node(s) carry agent registration, % total',
        registered, (SELECT count(*) FROM nodes);

    DROP TABLE node_registry;
END
$merge$;

-- ===== fault-manager/deploy/migrations/023_drop_legacy_device_tables.sql =====
-- ADR 0003's last step: drop the device tables the generic inventory replaced.
--
-- Migration 003 created gpu_device and rdma_device. ADR 0003 replaced both with
-- `device`, one row per physical device discriminated by device_type, and said so
-- at the time: the legacy tables "coexist with ... during migration; dedup at the
-- end". The new tables landed, telemetry-gateway moved to writing them, and the
-- dedup never happened.
--
-- What that left is not harmless. LoadNodeFacts went on joining gpu_device for its
-- GPU model and count fallback, and because the table still existed the query kept
-- working -- as a LEFT JOIN against no rows, contributing a zero that reads exactly
-- like a node having no GPUs. An empty table is worse than a missing one: a missing
-- one fails loudly the first time anything asks.
--
-- Both are now unreferenced. Nothing in the codebase names either in SQL, no
-- dashboard queries them, and on the Helm deployment both hold zero rows while
-- device holds 663 across 39 nodes. The spur schema never created them at all, so
-- this also closes a difference between the two deployments.
--
-- The other three tables ADR 0003 named -- workload_pod_devices, gpu_workload and
-- workload_pod_reference -- are still read and written from several places each.
-- They are not touched here; finishing their side of the dedup means moving those
-- readers first, which is its own change. That change is 026, which retires the
-- two pod-grain ones once their readers moved to workload_instances; gpu_workload
-- stays.

DROP TABLE IF EXISTS gpu_device;
DROP TABLE IF EXISTS rdma_device;

-- ===== workload-manager/deploy/migrations/019_workspace_failover_min_severity.sql =====
-- Per-workspace floor on how bad a fault must be to evacuate one of its nodes.
--
-- Until now every confirmed fault evacuated the node it was on. The failover
-- action is seeded against every error code with min_severity NULL, so severity
-- never entered the decision; migration 020 added faults.severity as the peak over
-- a fault's contributing alerts precisely so it could.
--
-- The threshold is a workspace column and not a workload one, because the action
-- it gates is node-scoped. failover's catalog entry is (phase=contain, scope=node,
-- reverse=readmit), and the orchestrator only records it as executed once the node
-- has no workloads left -- deliberately, so a fault never claims a node was
-- cleared while a job still runs on it. A per-workload exemption would leave that
-- workload on a node the same action has already drained, unable to be placed and
-- with nothing coming back for it, while permanently blocking the action from
-- finishing, so its fault would never close and the node would never be readmitted.
--
-- A workspace is the level that does compose: a node has at most one active
-- workspace (uq_wnm_node_active), so every workload on the node shares one
-- threshold, and there is no divergence for a node-wide evacuation to resolve.
--
-- NULL means "use the global default", which is orchestrator.failover_min_severity
-- and ships as 'critical': a warning-level fault taints its node and stops new
-- placement there, but leaves the job already running alone. A workspace that
-- wants its nodes cleared on anything confirmed sets 'warning' here.
ALTER TABLE workspace ADD COLUMN IF NOT EXISTS failover_min_severity VARCHAR(20);

COMMENT ON COLUMN workspace.failover_min_severity IS
    'Minimum faults.severity that evacuates a node in this workspace. NULL defers '
    'to the global orchestrator.failover_min_severity. Compared by severity rank, '
    'not string order.';

-- ===== workload-manager/deploy/migrations/020_workload_platform_state.sql =====
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Platform state surface for escorted workloads.
--
-- This is the narrow set of fields the platform understands and that plugins
-- read from one another; it is not a general key-value scratchpad. A field only
-- belongs here if it is consumable across plugins, has a meaning the platform
-- itself can act on, and has an enumerable value set (design doc 4.2.2).
--
-- domain_phase is the plugin-declared phase of a workload's own lifecycle, e.g.
-- hyperloom's optimization loop. It is a separate layer from
-- workload_orchestration.phase, which is the platform's own dispatch lifecycle:
-- the two use different vocabularies to answer different questions, and nothing
-- maps between them.
--
-- The shape is fixed columns rather than (uid, field, value) rows on purpose.
-- Adding a field should cost a migration, because that is the review step the
-- design asks for; an EAV table would let a plugin invent a field silently and
-- the surface would drift back into a generic bag within a few releases.
--
-- Tables + indexes only (no FK / view / trigger). Idempotent (IF NOT EXISTS).

CREATE TABLE IF NOT EXISTS workload_platform_state (
    workload_uid     TEXT PRIMARY KEY,           -- -> workload_spec.uid (logical, no FK)
    domain_phase     TEXT,                       -- plugin-declared value, from a closed set
    phase_writer     TEXT,                       -- plugin that judged it; audit + single-writer check
    phase_updated_at TIMESTAMPTZ,                -- when the phase last actually changed
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- No secondary index: the only access pattern is fetching this one row by uid,
-- which the primary key already serves.

COMMENT ON TABLE workload_platform_state IS
    'Platform state surface: fields plugins publish for other plugins to read. '
    'Fixed columns so that adding one requires a reviewed migration.';

COMMENT ON COLUMN workload_platform_state.domain_phase IS
    'Domain phase declared by the plugin owning this workload kind. Distinct from '
    'workload_orchestration.phase, which is the platform dispatch lifecycle.';

COMMENT ON COLUMN workload_platform_state.phase_writer IS
    'Plugin that wrote domain_phase. A kind has exactly one authorized writer.';

-- ===== fault-manager/deploy/migrations/024_fault_events_dedupe.sql =====
-- Collapse repeated fault reports into a single open row per (node, check).
--
-- Agents re-report every standing fault on every check cycle, so a static
-- condition (e.g. a missing kernel boot arg) used to insert one row per node
-- per minute forever. On the spur cluster that was ~570k rows/day against only
-- 607 distinct (node, check) pairs.
--
-- event_time keeps meaning "most recently reported" so the existing
-- time-window and "recent events" queries are unaffected; first_seen_at
-- carries when the fault first appeared.

ALTER TABLE fault_events ADD COLUMN IF NOT EXISTS first_seen_at TIMESTAMPTZ;
ALTER TABLE fault_events ADD COLUMN IF NOT EXISTS occurrence_count INT NOT NULL DEFAULT 1;

-- Fold pre-existing repeats onto the newest open row of each pair. Required
-- before the unique index below can be built. No-op once already collapsed.
WITH agg AS (
    SELECT node_name,
           check_name,
           MIN(event_time) AS first_seen,
           COUNT(*)        AS cnt,
           (ARRAY_AGG(id ORDER BY event_time DESC, id DESC))[1] AS keep_id
    FROM fault_events
    WHERE resolved = FALSE
    GROUP BY node_name, check_name
)
UPDATE fault_events f
SET first_seen_at    = LEAST(COALESCE(f.first_seen_at, agg.first_seen), agg.first_seen),
    occurrence_count = GREATEST(f.occurrence_count, agg.cnt)
FROM agg
WHERE f.id = agg.keep_id;

DELETE FROM fault_events f
USING (
    SELECT id
    FROM (
        SELECT id,
               ROW_NUMBER() OVER (PARTITION BY node_name, check_name
                                  ORDER BY event_time DESC, id DESC) AS rn
        FROM fault_events
        WHERE resolved = FALSE
    ) ranked
    WHERE ranked.rn > 1
) dup
WHERE f.id = dup.id;

UPDATE fault_events SET first_seen_at = event_time WHERE first_seen_at IS NULL;

-- At most one open row per (node, check); InsertFaultEvent's upsert infers this
-- index to turn a repeated report into a counter bump instead of a new row.
CREATE UNIQUE INDEX IF NOT EXISTS idx_fault_events_open
    ON fault_events (node_name, check_name) WHERE resolved = FALSE;

-- Escort plugins each get their own schema and a same-named role, and must not be
-- able to create objects anywhere else. The only schema every role can reach by
-- default is public, so that default is closed here, once, for the database.
--
-- Doing it per role instead would be an endless chase -- whoever creates a role
-- next has to remember to revoke -- and would make setting one plugin up write
-- the ACL of an object no plugin owns, which is a catalog row every other plugin
-- writes too. Postgres refuses concurrent updates to a catalog tuple outright
-- rather than queueing them, so that shape turns a second schema-owning plugin
-- into a startup failure.
--
-- No-op on PG 15 and later, where PUBLIC no longer gets CREATE on public. It is
-- here so the confinement does not silently depend on the server version.
-- Requires the connecting user to own schema public (the database owner does,
-- from PG 15 on) or to be superuser; both deployment paths satisfy this.
REVOKE CREATE ON SCHEMA public FROM PUBLIC;

-- ===== workload-manager/deploy/migrations/021_escort_plugin_state.sql =====
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Durable handler state for escort plugins.
--
-- A handler is invoked as (event, state) -> (outcome, state): it holds nothing
-- itself, and the substrate decides where its state lives (design doc 6.3, 8).
-- Until now the only implementation kept it in memory, so every conclusion a
-- plugin reached was lost when the process restarted -- including the latches
-- that stop it alerting twice about the same stall, which is why a restart made
-- a workload look freshly broken.
--
-- This is deliberately opaque to the platform: a JSON document per (workload,
-- plugin), never read or filtered by the platform, unlike
-- workload_platform_state, which is a fixed set of fields plugins publish for
-- each other. The two look similar and are not: one is private memory, the other
-- is a shared surface, and giving this one columns would invite reading across
-- plugins through the back door.
--
-- JSONB rather than TEXT so a malformed document is rejected on write rather
-- than at the next load, when the handler that wrote it is long gone.
--
-- Tables + indexes only (no FK / view / trigger). Idempotent (IF NOT EXISTS).

CREATE TABLE IF NOT EXISTS escort_plugin_state (
    workload_uid TEXT        NOT NULL,          -- -> workload_spec.uid (logical, no FK)
    plugin       TEXT        NOT NULL,          -- escort plugin name
    state        JSONB       NOT NULL,          -- opaque to the platform
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (workload_uid, plugin)
);

-- No secondary index. Handlers read one row by its full key, which the primary
-- key serves, and the only scan is the retention sweep -- which runs every few
-- hours over a table bounded by live workloads times plugins, so an index on
-- updated_at would cost every write to save a sweep that is already cheap.

COMMENT ON TABLE escort_plugin_state IS
    'Durable per-plugin handler state, opaque to the platform. Private memory, '
    'unlike workload_platform_state, which is a shared surface between plugins.';

-- ===== workload-manager/deploy/migrations/022_workload_template_params.sql =====
-- Declared template parameters with per-(infra_type, kind) defaults.
--
-- params holds a JSON array of {name, default, required, describe}: every value
-- the template body needs filled in. A value is resolved as submitter-supplied
-- first, declared default second, and the resolved set is what the body, the
-- log-file globs and the workload observers all read. Declaring it here rather
-- than deriving it in the rendered body is what makes the value visible outside
-- the container: a shell fallback inside the body leaves the platform holding
-- the empty string the submitter sent. Since a row is already per infra_type,
-- this column doubles as the per-infra override map. Column only (no FK / view /
-- function / trigger).

ALTER TABLE workload_template ADD COLUMN IF NOT EXISTS params JSONB;

-- ===== workload-manager/deploy/migrations/023_workload_dispatch_resolved_params.sql =====
-- The parameter set one dispatch attempt actually resolved to.
--
-- workload_spec.template carries what the submitter sent and workload_template
-- .params carries what the template declares, but neither is what the workload
-- runs with: the resolved set is the two combined, and it only existed for the
-- duration of the Dispatch call. Recomputing it later is not equivalent -- the
-- template is versioned and its defaults can change under a running workload, so
-- a reader would see a path the workload never used.
--
-- Per attempt rather than per workload because a retry re-resolves: it may pick
-- up a template revision the first attempt did not have. Components that observe
-- a running workload (the log-link reconciler, the escort session) read the
-- latest attempt. Column only (no FK / view / function / trigger).

ALTER TABLE workload_dispatch ADD COLUMN IF NOT EXISTS resolved_params JSONB;

-- ===== fault-manager/deploy/migrations/025_faults_node_optional.sql =====
-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Let a fault say it is not about a node.
--
-- faults was node-level when it was written, so node_name is NOT NULL. Migration
-- 008 then added scope (node / gpu / rdma / workload) and the workload column,
-- which made a workload-level fault representable everywhere except in the one
-- column that says where the fault is.
--
-- The constraint never actually blocked those faults, which is the problem. NOT
-- NULL admits the empty string, so a fault aggregated from alerts that carry a
-- workload and no node inserts cleanly with node_name = '' and nothing reports a
-- difficulty. What it produces is a row claiming to be about a node whose name is
-- the empty string, and that claim then has to be un-learned by every reader:
-- the disposition queries carry `node_name <> ''` guards precisely because a
-- plain `WHERE node_name = ...` would treat '' as an identity and a plain
-- `node_name IS NOT NULL` would be satisfied by a fault that has no node at all.
-- Any reader that forgets a guard silently acts on the empty node.
--
-- NULL is the value that already means this, and unlike '' it is understood by
-- everything downstream without a convention: IS NULL selects exactly the faults
-- that are not about a node, joins on node_name drop them instead of matching an
-- empty peer, and COUNT(DISTINCT node_name) stops counting "" as a machine.
--
-- No CHECK requiring node_name or workload to be present. Alerts carrying no
-- entity label at all are deliberately kept rather than dropped (see
-- normalizeEntityLabels' entity_missing), and the fault they aggregate into is
-- how that gap stays visible; a constraint here would reject exactly the rows
-- that record the foundation being incomplete.
ALTER TABLE faults ALTER COLUMN node_name DROP NOT NULL;

-- The rows already written under the old convention. Left as '' they would keep
-- their guard requirement forever, and the two spellings of "no node" would have
-- to be handled together for as long as any of these rows survive.
UPDATE faults SET node_name = NULL WHERE node_name = '';

-- idx_faults_node (migration 002) does not index NULLs, so faults with no node
-- have no index to answer "which faults belong to this workload" — the question
-- that is now askable. Partial, because the node-level faults it would otherwise
-- cover are the ones idx_faults_node already serves.
CREATE INDEX IF NOT EXISTS idx_faults_workload ON faults (workload)
    WHERE workload IS NOT NULL;

COMMENT ON COLUMN faults.node_name IS
    'Node this fault is about, or NULL when it is not about a node (see scope). '
    'Never the empty string: that spelling was the pre-025 stand-in for NULL.';

-- ===== pkg/store/migrations/031_retire_agent_metric_detour.sql =====
-- Retire the metric detour for agent detection results.
--
-- 024 seeded 'agent-fault-check' (amd_fault_check_status == 1) because nothing
-- turned agent results into alerts: they reached the database over gRPC but
-- stopped at fault_events, so the only way into the alert layer was to scrape
-- the agent's Prometheus gauge and evaluate a vmalert rule over it.
--
-- fault-manager now publishes each detection cycle straight into the alert
-- layer (alert_sink -> telemetry-gateway /api/v1/alerts/agent), which removes a
-- scrape interval, an evaluation interval, and an operator-editable rule from
-- between a node reporting a fault and the fault being known.
--
-- The rule must go rather than simply be ignored: left enabled it would raise a
-- second alert for every agent fault, under a different name, and the two would
-- aggregate into separate faults.
--
-- amd_fault_check_status itself stays. It remains a useful dashboard signal;
-- what is retired is treating it as the transport for fault determination.
-- Consumed by: telemetry-gateway (RuleSyncer stops rendering it to vmalert).

DELETE FROM alert_rules WHERE name = 'agent-fault-check';

-- ===== pkg/store/migrations/032_alert_fingerprint_rebaseline.sql =====
-- Savior fix: close firing alert rows whose identity predates the current
-- fingerprint definition.
--
-- Two generations of rows can no longer be matched by the running gateway:
--   * rows written before 022 introduced the column at all (fingerprint IS NULL)
--   * rows whose fingerprint was hashed over every label, including the
--     scrape-side ones now excluded from it
--
-- Either way the fingerprint computed today never equals the stored one, so
-- UpsertFiringAlert inserts a parallel row while the original stays firing for
-- good — inflating the alert list and blocking the fault aggregating it from
-- ever closing.
--
-- Scoped by last_seen rather than by status alone so the statement is safe to
-- replay: a gateway on the current build refreshes last_seen on every firing
-- upsert, so anything genuinely active is well inside the window and untouched.
-- Conditions that really are still firing get re-inserted under the new
-- identity on the next evaluation, which re-establishes a clean baseline.
-- Consumed by: telemetry-gateway (alert receiver dedup / resolve path).

UPDATE alert_events
SET status = 'resolved',
    resolved_at = NOW()
WHERE status = 'firing'
  AND last_seen < NOW() - INTERVAL '10 minutes';

-- ===== pkg/store/migrations/033_fault_rules_alert_dimension.sql =====
-- Seed fault_rules so infrastructure alerts aggregate by definition, not by node.
--
-- fault_rules has been empty since it was created, so every alert has been
-- aggregated by the built-in fallback the engine synthesises when the table has
-- no rows: any alert name, min_severity critical, group_by node, min_alerts 1.
-- Grouping on the node is right for a fault that is about a node — a GPU throwing
-- ECC errors is that machine's problem — and wrong for one that is not. An
-- exporter being down on 17 machines is one problem with the exporter, but the
-- node key makes it 17 groups, 17 faults and 17 notifications, and an operator
-- has to read all of them to learn the one thing they say.
--
-- group_by 'alert:job' keys those on the alert definition plus the label naming
-- the component, which collapses the nodes without merging components:
-- robust-component-down covers both the rdma exporter and the fault agent, and a
-- fault aggregating "the exporter is down on 17 nodes" together with "the agent
-- is down on one" would describe neither.
--
-- ORDER MATTERS. The engine loads rules ORDER BY id and an alert is aggregated by
-- the FIRST rule that admits it, so the specific rule must be inserted before
-- the catch-all. Filling the table also retires the built-in fallback, so the
-- catch-all below is not optional: without it every alert outside the specific
-- rule would match nothing and stop being promoted at all. It restates the
-- fallback exactly (any name, critical, node, 1 alert, no window), which is why
-- alerts other than robust-component-down come out of this behaving as they did.
--
-- window_seconds is 0 on both rules, against the column default of 300, and the
-- default is what makes this worth spelling out. The window exists to keep a
-- stale firing alert from being correlated into a fresh burst, which presumes
-- alerts are events. These are states: an alert stays firing for as long as the
-- condition holds, and fired_at keeps pointing at when it started. A 300s window
-- therefore does not bound correlation, it expires the fault — the condition
-- outlives the window, the alert drops out of its own rule, and the rule goes
-- quiet while the thing it watches is still broken. The alerts firing when this
-- was written show it: the dns healthcheck ones had been firing for over two
-- hours, so a 300s window would have admitted none of them. 0 disables the
-- window, which is the built-in fallback's behavior and the reason it never hit
-- this.

-- 1. Infrastructure components: one fault per component, however many nodes.
--    No action: containing the individual nodes is their own node-scoped faults'
--    job, and a rule spanning nodes has no single target to act on.
INSERT INTO fault_rules
    (name, enabled, alert_names, min_severity, group_by, window_seconds, min_alerts, promote, action)
VALUES
    ('component-down-by-definition', TRUE, '["robust-component-down"]'::jsonb,
     'critical', 'alert:job', 0, 1, TRUE, NULL)
ON CONFLICT (name) DO NOTHING;

-- 2. Everything else: the built-in fallback, now that a populated table has
--    retired it. Entity-scoped faults keep behaving exactly as before.
INSERT INTO fault_rules
    (name, enabled, alert_names, min_severity, group_by, window_seconds, min_alerts, promote, action)
VALUES
    ('strong-fault-by-node', TRUE, NULL,
     'critical', 'node', 0, 1, TRUE, NULL)
ON CONFLICT (name) DO NOTHING;

-- ===== pkg/store/migrations/034_retire_node_faults_superseded_by_alert_dimension.sql =====
-- Retire the node-scoped faults that a definition-scoped rule now supersedes.
--
-- Migration 033 changed which rule owns an alert, and the evidence chain cannot
-- follow on its own. fault_alerts carries a unique index on alert_fingerprint —
-- one alert belongs to one open fault — and LinkFaultAlert is ON CONFLICT DO
-- NOTHING, so while a retired node-scoped fault still holds an alert, the
-- definition-scoped fault that now claims it links nothing.
--
-- A fault with no linked evidence is not merely incomplete, it is unstable:
-- reconcileFaults asks how many of a fault's constituent alerts are still
-- firing, reads zero, concludes every alert resolved, and closes the fault. The
-- next scan sees the alerts still firing and creates it again. That loop was
-- observed on this cluster during the rollout — 46 faults created and closed
-- inside one cycle — and each iteration is a notification, which is the very
-- behaviour the aggregation was written to stop.
--
-- So the old faults have to be closed and their evidence released, in the same
-- order reconcileFaults uses: resolve the phase, seal and archive the incident
-- scene, soft-delete, then unlink.

-- Which faults: exactly those holding evidence on an alert that an enabled
-- definition-scoped rule now admits. Not "all node-scoped faults" — grouping by
-- node stays correct for a fault that is about a node, and rule 033 leaves the
-- node-scoped catch-all in place for everything it does not claim. Scoping the
-- statement this way also makes it idempotent (a second run finds these already
-- soft-deleted) and safe to replay on a cluster where the cutover has not
-- happened yet.
UPDATE faults f
SET phase = 'resolved', deleted_at = NOW(), updated_at = NOW()
WHERE f.deleted_at IS NULL
  AND f.name LIKE 'savior-%'
  AND f.scope = 'node'
  AND EXISTS (
      SELECT 1
      FROM fault_alerts fa
      JOIN alert_events ae ON ae.fingerprint = fa.alert_fingerprint
      JOIN fault_rules r
        ON r.enabled
       AND (r.group_by = 'alert' OR r.group_by LIKE 'alert:%')
       AND (r.alert_names IS NULL OR r.alert_names @> to_jsonb(ae.alert_name))
      WHERE fa.fault_id = f.id
  );

-- Seal + archive the incident scenes of every closed fault, which is what
-- sealIncidentForFault does on the normal path. Applied to all soft-deleted
-- faults rather than only the ones above, because an incident still reading
-- "suspected" while its fault is closed is stale either way, and the rollout
-- churn described above left a batch of exactly that.
UPDATE incident
SET status      = 'archived',
    sealed_at   = COALESCE(sealed_at, NOW()),
    archived_at = COALESCE(archived_at, NOW()),
    updated_at  = NOW()
WHERE status <> 'archived'
  AND fault_id IN (SELECT id FROM faults WHERE deleted_at IS NOT NULL);

-- Release the evidence. A closed fault holding an alert fingerprint is what
-- blocks the new fault from claiming it, and on the normal path UnlinkFaultAlerts
-- runs for the same reason. Keyed on deleted_at so it only ever frees evidence
-- from faults that are no longer open.
DELETE FROM fault_alerts fa
USING faults f
WHERE fa.fault_id = f.id
  AND f.deleted_at IS NOT NULL;



-- ===== pkg/store/migrations/035_notification_sent_at.sql =====
-- Add a "Sent At" fact to notification card templates.
--
-- A card only carried Fired At, which is the alert's own start time. That is not
-- when the message was sent, and the gap is now material: notification
-- aggregation holds alerts for a tick before merging them, delivery retries
-- push it further, and a merged card reports the fire time of its first member
-- only. A reader had no way to tell a fresh batch from a redelivery of an old
-- one. TemplateContext.SentAt carries the render time to close that.
--
-- Patched in place with replace() rather than rewritten, so a template a user
-- has since customized keeps those edits and only gains the new fact. The
-- NOT LIKE guard keeps this idempotent and stops it from re-adding the fact to
-- templates that already have it.

UPDATE notification_templates
SET body = replace(
        body,
        '{"title":"Fired At","value":{{.FiredAt | tojson}}}',
        '{"title":"Fired At","value":{{.FiredAt | tojson}}},{"title":"Sent At","value":{{.SentAt | tojson}}}'
    ),
    updated_at = NOW()
WHERE channel_type = 'teams'
  AND body LIKE '%{"title":"Fired At","value":{{.FiredAt | tojson}}}%'
  AND body NOT LIKE '%Sent At%';



-- ===== pkg/store/migrations/036_notification_subject.sql =====
-- Let each alert rule declare what its notifications are about.
--
-- Cards hardcoded a "Node" fact, which is only sometimes the subject. On
-- robust-component-down the failing thing is a scrape job spanning dozens of
-- nodes; on pod-crashloop it is a container; on kube-state-metrics there is no
-- node at all and the fact rendered blank. Naming the node in every case answers
-- a question nobody asked and buries the one they did.
--
-- config.subject names the label(s) carrying the subject, and the rule syncer
-- carries it to the fired alert as the robust_subject annotation — the same
-- route as robust_template_id. It lives on the rule because only the rule knows
-- which of its labels is the subject. Rules with no subject fall back to the
-- entity scope the gateway already computes.
--
-- Only labels the rule's own expression or annotations actually produce are
-- named here; a subject naming an absent label renders nothing, which is worse
-- than the fallback.

-- The subject is a scrape job covering many nodes. Verified present on every
-- one of this rule's recorded events, unlike `node`, which is absent on well
-- over half of them.
UPDATE alert_rules SET config = config || '{"subject":"job"}'::jsonb, updated_at = NOW()
WHERE name = 'robust-component-down';

-- Genuinely node-scoped: the subject is the node, so the card's Node fact is
-- suppressed in favour of the subject fact rather than printed twice.
UPDATE alert_rules SET config = config || '{"subject":"node"}'::jsonb, updated_at = NOW()
WHERE name IN ('node-not-ready', 'node-unreachable');

-- Container-scoped. A node would be technically true and practically useless:
-- these are found and fixed by namespace/pod/container.
UPDATE alert_rules SET config = config || '{"subject":"namespace,pod,container"}'::jsonb, updated_at = NOW()
WHERE name IN ('pod-crashloop', 'pod-oomkilled');

-- Unschedulable pods have no container assigned yet, so the expression carries
-- only namespace and pod.
UPDATE alert_rules SET config = config || '{"subject":"namespace,pod"}'::jsonb, updated_at = NOW()
WHERE name = 'pod-unschedulable';

-- Which check failed, against which name. Titled explicitly because the default
-- humanisation of `name` renders "Name", which says nothing about it being the
-- lookup target.
UPDATE alert_rules
SET config = config || '{"subject":"check,name","subject_title":"Check / Target"}'::jsonb,
    updated_at = NOW()
WHERE name = 'dns-healthcheck-failed';

-- The daemon varies here: the expression matches any hold daemon that is enabled
-- but inactive, so which one it is, is the news.
UPDATE alert_rules SET config = config || '{"subject":"daemon"}'::jsonb, updated_at = NOW()
WHERE name = 'hyperloom-hold-daemon-inactive';

UPDATE alert_rules SET config = config || '{"subject":"source"}'::jsonb, updated_at = NOW()
WHERE name = 'hyperloom-hold-source-degraded';

-- Deliberately left without a subject:
--
--   dns-healthcheck-stale, hyperloom-hold-benched-accounts,
--   hyperloom-hold-exporter-stale, hyperloom-hold-holds-low,
--   hyperloom-hold-nodes-isolated-high, hyperloom-hold-onboard-brake,
--   hyperloom-hold-reservation-gone
--     Cluster-scoped conditions about a count or a single global thing. There is
--     no per-instance subject, and inventing one would imply a scope the alert
--     does not have.
--
--   hyperloom-hold-keeper-heartbeat-stale,
--   hyperloom-hold-gatekeeper-heartbeat-stale, hyperloom-hold-onboarder-idle
--     Their expressions pin daemon= to one value, so a Daemon fact would restate
--     what the alert name already says.

-- Render the subject on the default card, and stop printing facts that repeat it
-- or are empty.
--
-- The Node fact is dropped when the subject is already the node (it would appear
-- twice) and when there is no node (it rendered as an empty row, which reads as
-- missing data rather than as not-applicable). Otherwise Node is kept alongside
-- the subject, because on a merged card it carries the member list — the subject
-- says which job, Node says which nodes.
--
-- Patched with replace() so a template a user has customized keeps those edits,
-- and guarded by NOT LIKE so re-running changes nothing.
UPDATE notification_templates
SET body = replace(
        body,
        '{"title":"Node","value":{{.NodeName | tojson}}},',
        '{{if .SubjectValue}}{"title":{{.SubjectTitle | tojson}},"value":{{.SubjectValue | tojson}}},{{end}}{{if and .NodeName (ne .SubjectKey "node")}}{"title":"Node","value":{{.NodeName | tojson}}},{{end}}'
    ),
    updated_at = NOW()
WHERE channel_type = 'teams'
  AND body LIKE '%{"title":"Node","value":{{.NodeName | tojson}}},%'
  AND body NOT LIKE '%SubjectTitle%';

-- ===== pkg/store/migrations/037_unify_teams_card_template.sql =====
-- Collapse the Teams card down to one template.
--
-- The card body existed in two places: notification_templates.default-teams-card
-- and an inline copy on the channel in notification_channels.config.card_template.
-- resolveTemplateBody() prefers the channel copy, so the channel copy is the only
-- one that ever rendered and the default was dead config. The two had drifted into
-- different generations of the same card, and every template migration silently
-- edited the dead one: both the Sent At fact and the subject facts were applied to
-- default-teams-card and neither ever reached a delivered card.
--
-- The drift also defeated the patching style. The channel copy escapes with
-- `printf "%q"` where the default uses `| tojson`, so a replace() anchored on the
-- default's text matches nothing in the channel copy — it fails by changing zero
-- rows, which looks exactly like a migration that had nothing to do. Hence a whole
-- body assignment here instead of replace(): it cannot half-apply, and the result
-- does not depend on what the previous body happened to look like.
--
-- Removing the inline copy rather than updating both is what keeps this from
-- recurring. Two editable copies of one template with a silent precedence between
-- them has no upside; a channel that genuinely needs its own card can still set
-- card_template, and it will then be the only copy that exists for it.

-- The union of what the two bodies rendered, minus what became redundant:
--
--   From the channel copy: the Message text block, and the Workload fact.
--   From the default: the severity-coloured header container, the Component fact
--     promoted from a Labels lookup to the top-level field the gateway populates,
--     the conditional Subject/Node facts, and Sent At.
--
-- The channel copy's Check fact is dropped. It read `index .Labels "check_name"`,
-- but dns-healthcheck-failed labels its checks `check` and `name` — there is no
-- check_name label, so that fact has never rendered. The subject covers it now and
-- covers it correctly: that rule declares subject `check,name`, titled
-- "Check / Target".
--
-- Sent At is last and unconditional, so every fact above it can carry a trailing
-- comma and any combination of the conditionals still emits valid JSON.
UPDATE notification_templates
SET body = '{"type":"message","attachments":[{"contentType":"application/vnd.microsoft.card.adaptive","content":{"$schema":"http://adaptivecards.io/schemas/adaptive-card.json","type":"AdaptiveCard","version":"1.4","body":[{"type":"Container","bleed":true,"style":{{.SeverityColor | tojson}},"items":[{"type":"TextBlock","text":{{printf "Robust Alert: %s" .AlertName | tojson}},"weight":"Bolder","size":"Large","wrap":true}]},{{if .Message}}{"type":"TextBlock","text":{{.Message | tojson}},"wrap":true,"spacing":"Medium"},{{end}}{"type":"FactSet","facts":[{"title":"Cluster","value":{{.Cluster | tojson}}},{{if .Component}}{"title":"Component","value":{{.Component | tojson}}},{{end}}{"title":"Severity","value":{{.Severity | tojson}}},{"title":"Status","value":{{.Status | tojson}}},{"title":"Source","value":{{.Source | tojson}}},{{if .SubjectValue}}{"title":{{.SubjectTitle | tojson}},"value":{{.SubjectValue | tojson}}},{{end}}{{if and .NodeName (ne .SubjectKey "node")}}{"title":"Node","value":{{.NodeName | tojson}}},{{end}}{{if .WorkloadID}}{"title":"Workload","value":{{.WorkloadID | tojson}}},{{end}}{"title":"Fired At","value":{{.FiredAt | tojson}}},{"title":"Sent At","value":{{.SentAt | tojson}}}]}]}}]}',
    updated_at = NOW()
WHERE channel_type = 'teams';

-- Hand the Teams channels back to the template above. Scoped to bodies that still
-- hardcode an unconditional Node fact, so a card someone wrote deliberately after
-- this migration is not silently discarded by a re-run.
UPDATE notification_channels
SET config = config - 'card_template',
    updated_at = NOW()
WHERE type = 'teams'
  AND config ? 'card_template'
  AND config->>'card_template' LIKE '%"title":"Node"%'
  AND config->>'card_template' NOT LIKE '%SubjectValue%';

-- ===== pkg/store/migrations/038_crashloop_keep_firing.sql =====
-- Stop pod-crashloop resolving itself between container restarts.
--
-- kube_pod_container_status_waiting_reason does not go to 0 when a crash-looping
-- container restarts — the series disappears entirely for 45 to 105 seconds while
-- the container is not in Waiting, then comes back at 1. vmalert reads that as the
-- alert clearing, sends a resolved webhook, and restarts the `for` timer, so the
-- next firing episode has to earn its 5 minutes from scratch.
--
-- Measured over 3 hours on the three crash-looping pods in this cluster:
--
--   network-operator/network-operator   25 gaps, 45-75s   14 episodes, avg 9.1 min
--   harbor/harbor-core                  29 gaps, 75-105s   7 episodes, avg 1.3 min
--   primus-claw/primus-claw-brain        2 gaps, 45s       4 episodes, avg 69.2 min
--
-- The harbor case shows this is not only a noise problem. It gaps about every 6
-- minutes against `for: 5m`, so it almost never completes a window — the alert is
-- mostly suppressed, and the few notifications that escape are the exception. The
-- pod with hardly any gaps is the one that behaves.
--
-- 15m covers roughly three restart periods, so an alert survives the gaps but a
-- genuinely recovered pod still resolves within a quarter hour. Choosing this over
-- wrapping the expression in max_over_time keeps the change on the resolve edge:
-- the expression still means what it says, and nothing about detection moves.
UPDATE alert_rules
SET config = config || '{"keep_firing_for":"15m"}'::jsonb, updated_at = NOW()
WHERE name = 'pod-crashloop';

-- Deliberately not applied to the other rules, having checked each one:
--
--   pod-oomkilled       Its own `time() - ..._last_terminated_timestamp < 1800`
--                       makes it self-expiring by design; holding it open would
--                       fight the expression.
--   node-not-ready,     kube_node_status_condition had zero gaps across 145 series
--   node-unreachable    over 3 hours, and 1.0 firing episodes per fingerprint.
--   dns-healthcheck-*   Already bridged by last_over_time() in the expression.
--   pod-unschedulable   Disabled, and the metric produced no series to judge.
--
-- Two findings from the same audit are deliberately left alone here, because
-- neither is a keep_firing_for problem:
--
--   robust-component-down re-fires on a stable series. Its `up` stays 0 with no
--     gaps while the alert row is closed and reopened about every 30s, and its
--     fired_at never moves — 732 rows across only 70 distinct fired_at values, so
--     vmalert is not resolving it. That is downstream of the rule and needs its
--     own fix.
--   The eleven hyperloom-hold-* rules query the hyperloom_hold_* prefix, which
--     exists nowhere in the TSDB; the exporter publishes spur_autopilot_*, which
--     the spur-node-autopilot VMRule already alerts on. They cannot fire, so they
--     cannot flap, and deleting versus repointing them is a separate decision.

-- ===== pkg/store/migrations/039_strip_observer_labels.sql =====
-- Stop kube-state-metrics' own identity riding along on alerts about other objects.
--
-- kube_node_status_condition carries only `node`. Everything else on the series
-- is stamped by the scrape — so an alert about node crsuse2-m2m-177 arrives
-- labelled pod=primus-robust-kube-state-metrics-2, container=kube-state-metrics,
-- namespace=primus-robust, describing the exporter that reported the fault
-- rather than the node that has it. kube_pod_* alerts do not have this problem
-- for pod/namespace/container, because the metric supplies its own and they win;
-- kube_pod_status_unschedulable still leaks `container`, which it does not define.
--
-- This is not only cosmetic. computeFingerprint hashes pod, container and
-- namespace on purpose — under kube-state-metrics they usually are the entity —
-- so today a node alert's identity is partly the identity of whichever shard
-- happened to export it. Shard assignment is a hash of object UID over the
-- replica count, so it is stable while the count is, and changing replicas would
-- silently re-identify every node alert at once: the open rows could never be
-- matched again, would never resolve, and each node would re-notify under its
-- new fingerprint. Sharding made this reachable; before it there was one
-- exporter pod, though a Deployment rollout produced the same effect through the
-- changing pod suffix.
--
-- Aggregating with an explicit `by` allowlist rather than `without` means a label
-- added upstream later cannot quietly rejoin the identity. Verified against live
-- data: both forms return the same 21 series, and the labels drop from twelve to
-- {cluster, condition, node, status}. Every label the annotations interpolate is
-- kept.
UPDATE alert_rules
SET config = jsonb_set(config, '{expr}',
        '"max by (cluster, node, condition, status) (kube_node_status_condition{condition=\"Ready\",status=\"false\"}) == 1"'),
    updated_at = NOW()
WHERE name = 'node-not-ready';

UPDATE alert_rules
SET config = jsonb_set(config, '{expr}',
        '"max by (cluster, node, condition, status) (kube_node_status_condition{condition=\"Ready\",status=\"unknown\"}) == 1"'),
    updated_at = NOW()
WHERE name = 'node-unreachable';

-- Disabled and currently produces no series, so unlike the two above this could
-- not be checked against live data. `uid` is listed because kube_pod_* metrics
-- carry one and it belongs to the pod; if it is absent the grouping is simply by
-- the remaining three, which still identifies a pod.
UPDATE alert_rules
SET config = jsonb_set(config, '{expr}',
        '"max by (cluster, namespace, pod, uid) (kube_pod_status_unschedulable) == 1"'),
    updated_at = NOW()
WHERE name = 'pod-unschedulable';

-- Close the rows the change orphans. Their fingerprints were computed from the
-- old label set, so no incoming alert will ever match them again: they would sit
-- firing forever, hold their faults open, and be retried by the stale sweep on
-- every tick. The alerts re-fire under the new identity once `for` elapses,
-- which costs one repeat notification per affected node — a one-off, and the
-- alternative is rows that never close.
UPDATE alert_events
SET status = 'resolved', resolved_at = NOW()
WHERE status = 'firing'
  AND alert_name IN ('node-not-ready', 'node-unreachable', 'pod-unschedulable');

-- ===== pkg/store/migrations/040_safe_component_down_names_the_right_component.sql =====
-- Make safe-component-down name the component that is down.
--
-- primus-safe-resource-manager exports safe_component_up about other things:
-- one series per component it watches, each carrying that component's name. The
-- scrape on the reporting cluster stamps its target with component=
-- primus-safe-resource-manager, and a target label wins over a metric label of
-- the same name, so the metric's own value is renamed exported_component. The
-- annotation interpolates $labels.component, which by then is the reporter.
--
-- The effect on this cluster: four components are down on cluster-a — claw-minio,
-- nats-box, primus-pgo and primus-safe-node-agent — and all four notifications
-- read "SaFE component primus-safe-resource-manager down on cluster cluster-a".
-- Four different outages, one wrong name, and the one name they all print
-- belongs to a component that is up. Anyone following the message investigates
-- the reporter.
--
-- The collision is created by that scrape's honor_labels, which is on the
-- reporting cluster and not in this repository, so this repairs the label where
-- the rule can reach it. label_replace copies exported_component back over
-- component; `(.+)` cannot match a label that is absent, so where there is no
-- collision the series passes through untouched and the rule keeps working on
-- clusters that never had one. That path has no series here to check it against,
-- unlike the rest of this, which was: 13 series before and after, and the four
-- firing instances resolve to the four names above instead of one repeated one.
--
-- Prefer this to interpolating $labels.exported_component in the annotation.
-- The message is not the only consumer — the fingerprint hashes component, and
-- fault correlation reads it — so fixing the label serves all of them, while
-- fixing the text would leave every other reader still holding the reporter.
UPDATE alert_rules
SET config = jsonb_set(config, '{expr}',
        '"label_replace(safe_component_up, \"component\", \"$1\", \"exported_component\", \"(.+)\") == 0"'),
    updated_at = NOW()
WHERE name = 'safe-component-down';

-- component is hashed into the fingerprint, so changing its value re-identifies
-- every instance of this rule and no incoming alert can match the rows already
-- open. Left alone they would stay firing for good, and the stale sweep would
-- keep retrying them. They re-fire under the new identity once `for` elapses,
-- at the cost of one repeat notification each — which is the point, since this
-- time the notification names the right component.
UPDATE alert_events
SET status = 'resolved', resolved_at = NOW()
WHERE status = 'firing'
  AND alert_name = 'safe-component-down';

-- ===== pkg/store/migrations/041_safe_component_down_stable_identity_and_scale_guard.sql =====
-- Stop safe-component-down re-identifying when its reporter moves, and stop it
-- calling a deliberately scaled-down component an outage.
--
-- Two defects, one expression, one migration: both edit the same expr, and
-- component is hashed into the fingerprint, so landing them separately would
-- re-identify every instance twice and charge two rounds of repeat
-- notifications for one result.
--
-- 1. Identity. The reporter's pod was rescheduled on cluster-a at 08:43:30, moving
-- instance from 192.0.2.47:8000 to 192.0.2.204:8000 on all thirteen series.
-- vmalert reads that as one alert ending and a different one beginning, so it
-- sent a resolved for the old label set alongside the firing for the new, and
-- kept resending the stale resolved for about twelve minutes.
-- computeFingerprint deliberately ignores instance — a rescheduled exporter must
-- not mint a new alert — so both collapsed onto the same fingerprint, and every
-- batch closed the open row and reopened it. 138 notifications went out in
-- twelve minutes, 69 of them resolved notifications, for four alerts whose
-- underlying `up` never moved off 0. It self-cleared only when vmalert stopped
-- resending.
--
-- Aggregating instance away in the rule is what 039 did for the kube-state
-- alerts, for the same reason and with an explicit `by` allowlist so a label
-- added upstream later cannot quietly rejoin the identity. It is right here and
-- would be wrong on robust-component-down, which was checked and left alone:
-- that rule is over `up`, whose only per-target labels are pod and instance, and
-- kube-state-metrics runs four shards distinguished by nothing else. Grouping
-- them would make `max(...) == 0` fire only when all four shards are
-- unscrapable, so one dead shard would go unreported. Here instance identifies
-- the reporter, never the subject, and `max` reads as up if any reporter says
-- up, which is the safe direction for a component-down alert during a handover.
-- Verified against live data: 13 series before and after, labels drop from seven
-- to {cluster, component, kind}, and both labels the annotation interpolates
-- are kept.
--
-- 2. Scale. safe_component_up is 0 whenever ready replicas are short of desired,
-- and the exporter reports desired=0 ready=0 as 0 rather than as nothing to be
-- ready. Three of the four components this rule was firing on — claw-minio,
-- nats-box and primus-pgo — are scaled to zero, not broken, and primus-pgo only
-- joined them when someone scaled it down. So three of four criticals named
-- components that nobody had asked to be running, and the fourth,
-- primus-safe-node-agent at 168 of 188 ready, was the one real fault and read
-- exactly like the noise around it. This is not confined to cluster-a: hyperloom-web
-- on the global cluster is a 0/0 Deployment and would arrive as a critical the
-- moment that cluster's reporter is scraped.
--
-- Guard on the reporter's own safe_component_replicas_desired rather than
-- joining kube_deployment_spec_replicas: it comes from the same exporter with
-- the same labels, needs no name alignment, and covers DaemonSets, where it
-- means desired scheduled pods. Both sides are aggregated identically because
-- `and` matches on the full label set — aggregating only the left would match
-- nothing and silence the rule completely. Verified: 4 firing instances become
-- 1, and the 3 dropped are exactly the three with desired=0.
UPDATE alert_rules
SET config = jsonb_set(config, '{expr}',
        '"max by (cluster, component, kind) (label_replace(safe_component_up, \"component\", \"$1\", \"exported_component\", \"(.+)\")) == 0 and max by (cluster, component, kind) (label_replace(safe_component_replicas_desired, \"component\", \"$1\", \"exported_component\", \"(.+)\")) > 0"'),
    updated_at = NOW()
WHERE name = 'safe-component-down';

-- Close the rows this orphans. Dropping exported_component from the label set
-- changes every fingerprint, so no incoming alert can match what is already
-- open; left alone those rows stay firing for good and the stale sweep retries
-- them on every tick. Only primus-safe-node-agent re-fires once `for` elapses —
-- the other three are the scaled-to-zero components the guard now excludes, and
-- for them this is the last notification they send.
UPDATE alert_events
SET status = 'resolved', resolved_at = NOW()
WHERE status = 'firing'
  AND alert_name = 'safe-component-down';
-- ===== pkg/store/migrations/042_seed_node_gpu_count_low.sql =====
-- Alert when a GPU node stops offering Kubernetes its full complement of cards.
--
-- Nothing today watches GPU inventory. Five nodes sat Ready with
-- amd.com/gpu allocatable = 0 for over fifteen hours on 08-31/09-01 and no
-- alert fired: the kubelet kept renewing its lease, so node-not-ready and
-- node-unreachable both stayed quiet, while the scheduler saw a healthy node
-- with nothing to place on it. Eighteen distinct nodes entered this state in a
-- single 24h window.
--
-- Why not the literal `allocatable < 8`. It matches only the four nodes that
-- are already NotReady, because allocatable collapses to 0 once the kubelet
-- stops reporting — those are node-unreachable's alerts arriving a second time
-- under a new name, which is the derivative-alert noise the fleet already has
-- too much of. Against Ready nodes the plain threshold currently matches
-- nothing at all, and it would keep missing the two real faults below.
--
-- Why clamp_min(capacity, 8). The fleet is not uniform: 185 nodes carry 8
-- cards, one carries 16, two carry 64. A fixed 8 would never notice
-- crsuse2-m2m-287 losing half its cards (16 -> 8) or crsuse2-m2m-080 dropping
-- eight of sixty-four (64 -> 56), both of which are Ready and degraded right
-- now. Taking each node's own capacity as the expectation catches partial loss
-- on every chassis size; flooring it at 8 keeps the rule honest when capacity
-- itself falls, since allocatable then tracks the reduced capacity and a bare
-- allocatable < capacity comparison would fall silent exactly when a card
-- disappears from the machine rather than merely going unhealthy.
--
-- The Ready guard is what separates "this node lost cards" from "this node is
-- gone", and it lets the alert hand over cleanly: a degraded node that later
-- goes unreachable resolves here and reappears as node-unreachable, instead of
-- both firing about the same machine.
--
-- max by (cluster, node) for the reason given in 039 — kube_node_* series are
-- stamped with the kube-state-metrics shard that exported them, and that shard
-- identity must not reach the fingerprint. Verified: the expression returns
-- {cluster, node} only.
--
-- for: 15m is measured, not guessed. Episode lengths over 24h were 0, 1 and 3
-- minutes for transient device-plugin churn, then 29, 36, 39, 234, 236, 378,
-- 384 minutes and upward for real degradation; 15m drops all three transients
-- and keeps every genuine episode. No keep_firing_for: unlike the crashloop
-- series in 038, this one does not gap — 924 samples over 923 minutes at a 60s
-- step, unbroken.
INSERT INTO alert_rules (name, type, severity, enabled, config, description)
VALUES
    (
        'node-gpu-count-low', 'metric', 'critical', TRUE,
        $json${
            "expr": "max by (cluster, node) (kube_node_status_allocatable{resource=\"amd_com_gpu\"}) < clamp_min(max by (cluster, node) (kube_node_status_capacity{resource=\"amd_com_gpu\"}), 8) and on (cluster, node) max by (cluster, node) (kube_node_status_condition{condition=\"Ready\",status=\"true\"}) == 1",
            "for": "15m",
            "subject": "node",
            "annotations": {
                "summary": "Node {{ $labels.node }} exposes only {{ $value }} GPUs to Kubernetes",
                "description": "amd.com/gpu allocatable on node {{ $labels.node }} has been below the node's own capacity (and below the 8-card floor) for >15m while the node is still Ready, so the scheduler treats it as a healthy GPU node that cannot run the work placed on it"
            }
        }$json$::jsonb,
        'GPU node offering Kubernetes fewer cards than it has'
    )
ON CONFLICT (name) DO NOTHING;

-- ===== pkg/store/migrations/043_oomkilled_names_the_node.sql =====
-- Put the node on pod-oomkilled, so an OOM says which machine it happened on.
--
-- kube_pod_container_status_last_terminated_reason carries namespace, pod,
-- container and uid, but no node, and the only other node-ish label on the
-- series is `instance` — the kube-state-metrics pod's address, which
-- nodeNameFromInstance deliberately refuses to promote because an IP is not a
-- node. So the alert arrives with node_name empty and entity_scope=none, and
-- the card has no Node fact to render. entity.go says as much in its own
-- comment: "The real fix belongs upstream, in a scrape relabeling that puts the
-- pod's node onto the target." kube_pod_info already carries `node`, so the
-- join does that work without touching the scrape.
--
-- This matters most for DaemonSets, where the pod is pinned to a machine and
-- the machine is the identifying fact — a node-agent OOM is about the node, and
-- the pod name is just how it was spelled that day. The 24h evidence makes the
-- case better than the argument does: four different DaemonSet pods on
-- crsuse2-m2m-039 (audit-agent, device-exporter, fault-agent, network-exporter)
-- were OOMKilled in the same window. That is one node under memory pressure,
-- not four unrelated bugs, and today's cards cannot show it — the correlation
-- exists only in a label the alert does not carry.
--
-- No gateway change is needed. normalizeEntityLabels copies a `node` label into
-- NodeName, and the default card already renders its Node fact under
-- {{if and .NodeName (ne .SubjectKey "node")}}. The subject stays
-- Namespace / Pod / Container: resolveSubject prefers the rule's robust_subject
-- declaration over the entity scope, so the node appears as an additional fact
-- rather than displacing the container the alert is actually about.
--
-- The join is safe under kube-state-metrics autosharding. Shard assignment
-- hashes the object UID, so every series about one pod comes from one shard,
-- and matching `on (cluster, namespace, pod)` excludes the per-shard labels
-- anyway. Verified against live data: 47 OOMKilled series before the join, the
-- same 47 after, none dropped for want of a kube_pod_info partner.
--
-- max by (...) is the 039 treatment, applied here for its second benefit: it
-- drops the label set from eleven to six ({cluster, container, namespace, node,
-- pod, uid}), so the kube-state-metrics job, service, endpoint and instance
-- stop riding along on an alert about somebody else's container.
UPDATE alert_rules
SET config = jsonb_set(config, '{expr}',
        to_jsonb(
            'max by (cluster, namespace, pod, container, uid, node) ('
            || 'kube_pod_container_status_last_terminated_reason{reason="OOMKilled"}'
            || ' * on (cluster, namespace, pod) group_left(node) kube_pod_info'
            || ') == 1'
            || ' and on (cluster, namespace, pod, container) ('
            || 'time() - max by (cluster, namespace, pod, container) (kube_pod_container_status_last_terminated_timestamp)'
            || ') < 1800'
        )),
    updated_at = NOW()
WHERE name = 'pod-oomkilled';

-- The fingerprint moves for the reason 039 documented: computeFingerprint
-- hashes NodeName and every non-ignored label, and this change supplies a node
-- where there was none, adds the `node` label, and flips entity_scope from
-- "none" to "node" (dropping entity_missing with it). Rows carrying the old
-- identity can never be matched again, so close them here rather than leave
-- them firing forever. Only one pod-oomkilled row is currently firing, so this
-- costs at most one repeat notification.
UPDATE alert_events
SET status = 'resolved', resolved_at = NOW()
WHERE status = 'firing'
  AND alert_name = 'pod-oomkilled';

-- ===== pkg/store/migrations/044_resolved_card_reads_as_an_all_clear.sql =====
-- Make a resolved card look resolved.
--
-- Both signals a reader takes in before reading anything — the banner colour
-- and the headline — described only the alert's severity. So a recovery
-- arrived as a red card headed "Robust Alert: pod-oomkilled", identical to the
-- critical it was recovering from, and the single field that told them apart
-- was the Status fact several rows down the FactSet. In a channel that is
-- scrolled rather than read, that field is not seen.
--
-- The card now takes its headline from .Title, which the notifier builds from
-- the status ("Robust Alert Resolved: <name>" when resolved), and its banner
-- from .SeverityColor, which the notifier now resolves to "good" for a
-- resolved alert whatever its severity. Both decisions live in cardTitle and
-- cardColor rather than in template conditionals: the minimal fallback card
-- gets them too, and it is the card that ships exactly when the template is
-- missing or failed to render.
--
-- .Title replaces `printf "Robust Alert: %s" .AlertName`. A template still
-- building its own headline from .AlertName keeps working and simply keeps the
-- old behaviour, since AlertName is unchanged.
--
-- Whole-body assignment rather than replace(), for the reason 037 gives: a
-- replace() anchored on text that has since drifted fails by changing zero
-- rows, which is indistinguishable from a migration with nothing to do.
UPDATE notification_templates
SET body = '{"type":"message","attachments":[{"contentType":"application/vnd.microsoft.card.adaptive","content":{"$schema":"http://adaptivecards.io/schemas/adaptive-card.json","type":"AdaptiveCard","version":"1.4","body":[{"type":"Container","bleed":true,"style":{{.SeverityColor | tojson}},"items":[{"type":"TextBlock","text":{{.Title | tojson}},"weight":"Bolder","size":"Large","wrap":true}]},{{if .Message}}{"type":"TextBlock","text":{{.Message | tojson}},"wrap":true,"spacing":"Medium"},{{end}}{"type":"FactSet","facts":[{"title":"Cluster","value":{{.Cluster | tojson}}},{{if .Component}}{"title":"Component","value":{{.Component | tojson}}},{{end}}{"title":"Severity","value":{{.Severity | tojson}}},{"title":"Status","value":{{.Status | tojson}}},{"title":"Source","value":{{.Source | tojson}}},{{if .SubjectValue}}{"title":{{.SubjectTitle | tojson}},"value":{{.SubjectValue | tojson}}},{{end}}{{if and .NodeName (ne .SubjectKey "node")}}{"title":"Node","value":{{.NodeName | tojson}}},{{end}}{{if .WorkloadID}}{"title":"Workload","value":{{.WorkloadID | tojson}}},{{end}}{"title":"Fired At","value":{{.FiredAt | tojson}}},{"title":"Sent At","value":{{.SentAt | tojson}}}]}]}}]}',
    updated_at = NOW()
WHERE channel_type = 'teams';

-- ===== pkg/store/migrations/045_gpu_checks_only_run_where_there_are_gpus.sql =====
-- Stop the GPU checks running on nodes that have no GPUs.
--
-- gpu_module_001.sh does `lsmod | grep 'amdgpu '` and reports critical when the
-- module is absent. On the three crs-m2m-primusctl control nodes it is absent
-- because those machines have no GPUs, so the check was right about the fact
-- and wrong about it being a fault. It fired critical on all three at
-- 01:36-01:37 on 09-01 and on no other node in the fleet, which is the shape of
-- a check running somewhere it was never meant to.
--
-- What that cost: savior's strong-fault-by-node rule aggregated each alert into
-- a critical node fault with action ["taint"], so all three control nodes were
-- tainted amd.com/fault within a minute of each other. telemetry-gateway is
-- pinned by node affinity to nodes without feature.node.kubernetes.io/amd-gpu,
-- and those three are the only such nodes in the cluster — so its next rollout
-- had nowhere to go and sat Pending for over six hours while the old ReplicaSet
-- kept serving. A GPU check on a CPU node took out the ability to deploy.
--
-- The checks only began reaching this point on 09-01: every agent-check row in
-- alert_events dates from 01:36:53 onward, when the build carrying the jsonb
-- fix let agent-check alerts persist for the first time. The check had been
-- failing on these nodes all along; what changed is that the failure could
-- finally become a fault.
--
-- detection_scripts.selector exists for exactly this and was unset on all
-- thirteen. __gpu_count is a virtual key over NodeFacts, resolved by
-- LoadNodeFacts from nodes.gpu_count with the device inventory as fallback, so
-- it needs no new labelling: it already reads 8 on 188 nodes and 0 on the three
-- control nodes. Gt 0 rather than naming a model keeps it true for whatever
-- ships next.
--
-- Applied to the whole gpu category, not just 001. All thirteen are
-- GPU-specific — module, ecc, bad_pages, card_check, device_plugin,
-- temperature, driver, ras, link, xgmi_link, rocm_version, ipc, rocminfo — and
-- every one of them is meaningless on a machine with no GPU. Fixing only the
-- one that has fired so far leaves the other twelve to do the same thing.
--
-- No version bump. The selector is evaluated by fault-manager when it builds
-- each node's bundle, never by the agent, so nodes that still match keep their
-- cached copy and nothing is re-pushed to 188 agents. Nodes that stop matching
-- drop out of bundle.Desired and the agent prunes them on its next sync, which
-- runs every five minutes.
UPDATE detection_scripts
SET selector = '{"match_expressions":[{"key":"__gpu_count","operator":"Gt","values":["0"]}]}'::jsonb,
    updated_at = NOW()
WHERE category = 'gpu'
  AND (selector IS NULL OR selector::text IN ('', 'null', '{}'));

-- ===== pkg/store/migrations/046_aggregate_component_down_by_node.sql =====
-- Aggregate scrape failures at the entity they describe: one component job on
-- one node. Raw `up` retains the exporter pod and IP, so alerting directly on
-- it creates a new notification whenever a DaemonSet pod is replaced and lets
-- a stale failed IP contradict a healthy replacement. max makes a healthy
-- target authoritative; keeping node and job preserves independently useful
-- failures.
--
-- This changes alert labels and therefore fingerprints. Resolve current
-- instances before the new expression is evaluated so rows under the old
-- pod-scoped identity cannot remain firing indefinitely. Any genuine outage
-- re-fires after the rule's existing two-minute `for` period.
UPDATE alert_rules
SET config = jsonb_set(
        jsonb_set(
            config,
            '{expr}',
            '"max by (cluster, node, job, component) (up{namespace=\"primus-robust\"}) == 0"'::jsonb
        ),
        '{annotations,description}',
        '"component job {{ $labels.job }} is down on node {{ $labels.node }}"'::jsonb
    ),
    updated_at = NOW()
WHERE name = 'robust-component-down';

UPDATE alert_events
SET status = 'resolved',
    resolved_at = NOW()
WHERE alert_name = 'robust-component-down'
  AND status = 'firing';

-- ===== pkg/store/migrations/047_suppress_pod_alerts_on_notready_nodes.sql =====
-- A pod failure on a node that is already NotReady or unreachable is an
-- expected consequence of the node outage, not an independent pod incident.
-- Filter these node-bound pod alerts there and let node-not-ready /
-- node-unreachable be the single, dedicated notification for the outage.
--
-- `unless` is deliberately used instead of requiring Ready=true: an absent
-- node-condition series must not hide an otherwise actionable pod alert. The
-- expressions exclude only an observed Ready=false or Ready=unknown state.
--
-- kube_pod_info supplies the owning node to CrashLoopBackOff. OOMKilled
-- already joins it for the same reason. The added node label changes
-- pod-crashloop fingerprints, so resolve its old rows before the replacement
-- identity is evaluated. OOMKilled labels are unchanged.
UPDATE alert_rules
SET config = jsonb_set(
        config,
        '{expr}',
        '"(max by (cluster, namespace, pod, container, uid, node) (kube_pod_container_status_waiting_reason{reason=\"CrashLoopBackOff\"} * on (cluster, namespace, pod) group_left(node) kube_pod_info) == 1) unless on (cluster, node) max by (cluster, node) (kube_node_status_condition{condition=\"Ready\",status=~\"false|unknown\"}) == 1"'::jsonb
    ),
    updated_at = NOW()
WHERE name = 'pod-crashloop';

UPDATE alert_rules
SET config = jsonb_set(
        config,
        '{expr}',
        '"(max by (cluster, namespace, pod, container, uid, node) (kube_pod_container_status_last_terminated_reason{reason=\"OOMKilled\"} * on (cluster, namespace, pod) group_left(node) kube_pod_info) == 1 and on (cluster, namespace, pod, container) (time() - max by (cluster, namespace, pod, container) (kube_pod_container_status_last_terminated_timestamp)) < 1800) unless on (cluster, node) max by (cluster, node) (kube_node_status_condition{condition=\"Ready\",status=~\"false|unknown\"}) == 1"'::jsonb
    ),
    updated_at = NOW()
WHERE name = 'pod-oomkilled';

UPDATE alert_events
SET status = 'resolved',
    resolved_at = NOW()
WHERE alert_name = 'pod-crashloop'
  AND status = 'firing';

-- ===== pkg/store/migrations/048_litellm_upstream_failure_rate.sql =====
-- Alert on failures returned by an upstream model provider, including failures
-- LiteLLM retries or masks with a fallback. Each alert instance is grouped by
-- requested model and upstream error reason, so the notification identifies the
-- model, exception class and HTTP status responsible for the elevated rate.
--
-- Counters are summed across LiteLLM replicas. Failure series have two extra
-- reason labels, so group_left matches each reason to the total request rate
-- for its requested model.
INSERT INTO alert_rules (name, type, severity, enabled, config, description)
VALUES
    (
        'litellm-upstream-failure-rate-high', 'metric', 'warning', TRUE,
        $json${
            "expr": "(sum by (cluster, namespace, requested_model, api_provider, exception_class, exception_status) (rate(litellm_deployment_failure_responses_total[5m])) / on (cluster, namespace, requested_model, api_provider) group_left(exception_class, exception_status) sum by (cluster, namespace, requested_model, api_provider) (rate(litellm_deployment_total_requests_total[5m]))) > 0.05",
            "for": "5m",
            "subject": "service",
            "annotations": {
                "summary": "LiteLLM upstream failure rate exceeds 5% for {{ $labels.requested_model }}",
                "description": "Upstream provider {{ $labels.api_provider }} for {{ $labels.requested_model }} is failing with {{ $labels.exception_class }} and status {{ $labels.exception_status }}. This cause has exceeded 5% of requests for more than 5 minutes; the reported value is the 5-minute failure ratio."
            }
        }$json$::jsonb,
        'Upstream LLM failures exceed five percent of requests'
    )
ON CONFLICT (name) DO NOTHING;

-- ===== pkg/store/migrations/049_component_down_requires_ready_node.sql =====
-- An exporter target becomes unreachable as a consequence of its node going
-- NotReady. Node-unreachable is the dedicated alert for that incident, so only
-- report component-down while its owning node remains Ready.
--
-- The existing two-minute delay catches persistent scrape failures. Extending
-- it by five minutes avoids notifications for normal DaemonSet rollout and
-- exporter restart churn.
UPDATE alert_rules
SET config = jsonb_set(
        jsonb_set(
            config,
            '{expr}',
            '"(max by (cluster, node, job, component) (up{namespace=\"primus-robust\"}) == 0) and on (cluster, node) max by (cluster, node) (kube_node_status_condition{condition=\"Ready\",status=\"true\"}) == 1"'::jsonb
        ),
        '{for}',
        '"7m"'::jsonb
    ),
    updated_at = NOW()
WHERE name = 'robust-component-down';

UPDATE alert_events
SET status = 'resolved',
    resolved_at = NOW()
WHERE alert_name = 'robust-component-down'
  AND status = 'firing';

-- ===== pkg/store/migrations/051_workload_hyperparameters_dedup.sql =====
-- Make workload_hyperparameters hold one row per (workload, source, category)
-- instead of one per analysis cycle.
--
-- The advisor re-analyzes every running workload on each tick and the extractor
-- inserted unconditionally, so a single workload accumulated a fresh set of
-- rows every cycle -- 152 rows for one workload over about two hours on the
-- cluster-a cluster. Nothing read them as history: both the REST handler and the
-- MCP tool order by created_at DESC and present the newest, so the older copies
-- were pure growth. At a 60s interval that is roughly 5.7k rows per day per
-- analyzed workload, which only stayed unnoticed because process evidence
-- reached exactly one workload.
--
-- Collapse the existing duplicates to the newest row of each group first: the
-- unique index cannot be created while they are present.

DELETE FROM workload_hyperparameters a
USING workload_hyperparameters b
WHERE a.workload_id = b.workload_id
  AND a.source = b.source
  AND a.category IS NOT DISTINCT FROM b.category
  AND (a.created_at, a.id) < (b.created_at, b.id);

-- category is nullable, and NULLs are distinct to a plain unique index, which
-- would let rows with no category keep duplicating. COALESCE to an empty string
-- so those collapse too.
CREATE UNIQUE INDEX IF NOT EXISTS uq_whp_workload_source_category
    ON workload_hyperparameters (workload_id, source, COALESCE(category, ''));

-- ===== pkg/store/migrations/052_seed_training_log_patterns.sql =====
-- Seed the built-in training log patterns.
--
-- training_log_pattern drives the whole log side of training-analyzer: the
-- LogParser compiles every enabled row and matches incoming log lines against
-- them. The table was created but never populated, and the only code that
-- inserts into it is LogDiscovery, which ships disabled. So the parser has
-- always started with zero patterns, every log line has always failed to match,
-- and training_performance has never received a row from the log path.
--
-- Priority orders matching and lower wins: the registry loads rows with
-- ORDER BY priority ASC and takes the first pattern that matches. Curated
-- framework-specific patterns therefore sit below the generic fallbacks, and
-- LogDiscovery's own rows land at 100, behind everything seeded here.
--
-- Patterns are Go regexp (RE2): named groups use (?P<name>...), and there are
-- no lookarounds or backreferences. Every capture group other than iteration,
-- step, epoch and timestamp is stored as a metric, so groups are named after
-- the metric they carry.

-- Nothing enforced uniqueness here, which also made LogDiscovery's
-- "ON CONFLICT DO NOTHING" a no-op guard -- with no constraint to conflict on,
-- it re-inserted the same discovered pattern on every run. One row per
-- (pattern_type, pattern) fixes both that and the re-seeding below.
DELETE FROM training_log_pattern a
USING training_log_pattern b
WHERE a.pattern_type = b.pattern_type
  AND a.pattern = b.pattern
  AND a.id > b.id;

CREATE UNIQUE INDEX IF NOT EXISTS uq_tlp_type_pattern
    ON training_log_pattern (pattern_type, pattern);

-- DO NOTHING rather than DO UPDATE: this file runs on every helm upgrade, and
-- an operator who disabled a noisy pattern or retuned its priority must not
-- have that silently reverted.
INSERT INTO training_log_pattern (name, pattern, pattern_type, event_subtype, framework, priority, confidence, source)
VALUES
    -- Performance: framework-specific.
    --
    -- Megatron reports one line per iteration. loss scale and grad norm are
    -- only present under fp16 and gradient clipping respectively, so the
    -- pattern requires only the four fields every configuration emits.
    ('megatron-iteration',
     'iteration\s+(?P<iteration>\d+)/\s*\d+\s*\|.*?elapsed time per iteration \(ms\):\s*(?P<elapsed_ms>[0-9.]+)\s*\|.*?learning rate:\s*(?P<lr>[0-9.eE+-]+)\s*\|.*?lm loss:\s*(?P<loss>[0-9.eE+-]+)',
     'performance', NULL, 'megatron', 10, 0.95, 'builtin'),

    ('megatron-validation',
     'validation loss at iteration\s+(?P<iteration>\d+)\s*\|\s*lm loss value:\s*(?P<val_loss>[0-9.eE+-]+)',
     'performance', NULL, 'megatron', 11, 0.95, 'builtin'),

    ('deepspeed-step',
     '\bstep=(?P<iteration>\d+),\s*skipped=(?P<skipped>\d+),\s*lr=\[(?P<lr>[0-9.eE+-]+)',
     'performance', NULL, 'deepspeed', 20, 0.95, 'builtin'),

    ('pytorch-lightning-progress',
     'Epoch\s+\d+:.*?\b(?P<step>\d+)/\d+\s*\[.*?loss=(?P<loss>[0-9.eE+-]+)',
     'performance', NULL, 'pytorch', 30, 0.85, 'builtin'),

    -- Performance: generic fallbacks, for frameworks with no curated pattern.
    -- Deliberately require both a step counter and a loss: a line carrying only
    -- one of the two cannot be placed on a training curve, and matching it
    -- would shadow a better pattern behind it.
    ('generic-step-loss',
     '\bstep\s*[:=]\s*(?P<step>\d+)\b.*?\bloss\s*[:=]\s*(?P<loss>[0-9.eE+-]+)',
     'performance', NULL, NULL, 50, 0.60, 'builtin'),

    ('generic-iteration-loss',
     '\biter(?:ation)?\s*[:=]?\s*(?P<iteration>\d+)\b.*?\bloss\s*[:=]\s*(?P<loss>[0-9.eE+-]+)',
     'performance', NULL, NULL, 51, 0.60, 'builtin'),

    -- Training lifecycle events.
    ('megatron-training-start', '\[before the start of training step\]',
     'training_event', 'start_training', 'megatron', 10, 0.95, 'builtin'),

    ('generic-training-start', '(?i)\b(?:start(?:ing)?|begin(?:ning)?) training\b',
     'training_event', 'start_training', NULL, 50, 0.70, 'builtin'),

    ('megatron-training-end', '\[after training is done\]',
     'training_event', 'end_training', 'megatron', 10, 0.95, 'builtin'),

    ('generic-training-end', '(?i)\btraining (?:is )?(?:completed?|finished|done)\b',
     'training_event', 'end_training', NULL, 50, 0.70, 'builtin'),

    -- Checkpoint events.
    ('megatron-checkpoint-save', 'saving checkpoint at iteration\s+(?P<iteration>\d+)',
     'checkpoint_event', 'save', 'megatron', 10, 0.95, 'builtin'),

    ('deepspeed-checkpoint-save', '\[Torch\] Checkpoint (?P<tag>\S+) is about to be saved',
     'checkpoint_event', 'save', 'deepspeed', 20, 0.95, 'builtin'),

    ('huggingface-checkpoint-save', '(?i)saving model checkpoint to (?P<path>\S+)',
     'checkpoint_event', 'save', 'huggingface', 30, 0.90, 'builtin'),

    ('megatron-checkpoint-load', '(?i)successfully loaded checkpoint from (?P<path>\S+)',
     'checkpoint_event', 'load', 'megatron', 10, 0.95, 'builtin'),

    ('generic-checkpoint-load', '(?i)\bloading checkpoint (?:from )?(?P<path>\S+)',
     'checkpoint_event', 'load', NULL, 50, 0.70, 'builtin'),

    -- Blacklist: checked before anything else and skips the line entirely.
    -- Reserved for high-volume output that provably carries no training metric,
    -- so that it never reaches the generic performance patterns.
    ('nccl-debug', '^\S+:\d+:\d+ \[\d+\] NCCL INFO ',
     'blacklist', NULL, NULL, 10, 1.0, 'builtin'),

    ('package-download-progress', '(?i)^\s*(?:downloading|collecting|requirement already satisfied)\b',
     'blacklist', NULL, NULL, 20, 1.0, 'builtin')
ON CONFLICT (pattern_type, pattern) DO NOTHING;

-- ===== pkg/store/migrations/053_training_events_detail.sql =====
-- Give training_events enough shape to be worth writing to.
--
-- The table has existed since 003 and nothing has ever inserted into it: the
-- LogParser matched training and checkpoint event patterns, logged the match at
-- V(2) and dropped it. Persisting those matches needs two things the table did
-- not have.
--
-- details carries the pattern's named capture groups. Without them a row says
-- only that some checkpoint was saved at some point, with no iteration and no
-- path, which is not worth a row.
--
-- fingerprint exists because the same event line is delivered more than once.
-- The NFS watcher tracks its read offset in memory only, so an analyzer restart
-- re-reads every log file from the beginning, and the HTTP ingest path can
-- redeliver a batch. Neither carries the log line's own timestamp -- both stamp
-- the line at ingest -- so time cannot distinguish a replay from a new event,
-- and an unguarded insert would grow this table the way workload_hyperparameters
-- grew before 051. The fingerprint is derived from the event's identity plus the
-- text of the line that produced it, which is stable across replays and differs
-- between genuinely distinct events, since the iteration or path they report is
-- part of the line.

ALTER TABLE training_events ADD COLUMN IF NOT EXISTS details JSONB;
ALTER TABLE training_events ADD COLUMN IF NOT EXISTS fingerprint CHAR(64);

-- Rows predating the column keep a NULL fingerprint, and NULLs are distinct to
-- a unique index, so they neither conflict with each other nor block this.
CREATE UNIQUE INDEX IF NOT EXISTS uq_te_fingerprint
    ON training_events (fingerprint);

CREATE INDEX IF NOT EXISTS idx_te_workload_created
    ON training_events (workload_id, created_at DESC);

-- ===== pkg/store/migrations/050_node_memory_high.sql =====
-- Alert when a node's own memory working set passes 85% of its capacity.
--
-- Nothing watched node memory before this. The fleet's only memory series were
-- container-scoped: cAdvisor's container_memory_* (which the kubelet-cadvisor
-- job drops for every series without a container label, root cgroup included)
-- and kube-state-metrics, which reports capacity and requests but never usage.
-- So a node could fill up and the first symptom to reach anyone was the
-- consequence — pod-oomkilled on whichever container the kernel happened to
-- pick, or node-not-ready once MemoryPressure set in.
--
-- node_memory_working_set_bytes comes from kubelet's /metrics/resource, added
-- to the vmagent chart alongside this rule. Working set rather than
-- container_memory_usage_bytes summed over pods: it is the kubelet's own
-- accounting for the whole machine, so it counts system-reserved and kubelet
-- overhead that no pod's cgroup reports, and it is the number the eviction
-- manager itself acts on.
--
-- Denominator is capacity, not allocatable. The alert is about the machine
-- running out of memory, and capacity is what it physically has; allocatable
-- subtracts the reservations that working set already includes, which would
-- overstate the watermark by the reserved amount.
--
-- max by (cluster, node) for the reason given in 039: both sides carry the
-- scraper's own job and instance, and on the kube-state side the shard that
-- exported the sample. None of that identifies the node, and all of it is
-- hashed into the fingerprint. Verified: the expression returns
-- {cluster, node} only, and joins on all 189 nodes reporting.
--
-- Scaled to a percentage so the threshold and the interpolated $value both
-- read in the unit the alert is named for.
--
-- No Ready guard, unlike node-gpu-count-low and robust-component-down. There
-- the unhealthy node is the cause and the alert is a derivative, so reporting
-- it twice is noise. Memory pressure is the other way round — it is what
-- drives a node to MemoryPressure and then NotReady — so gating on Ready would
-- suppress the warning exactly as it started mattering. It needs no guard to
-- stay quiet on a dead node either: the series comes from the kubelet, so an
-- unreachable node stops reporting and the ratio goes absent.
--
-- 85% over 3m is the requested watermark and it sits well clear of how this
-- fleet actually runs: over the last 7 days no node's container working set
-- passed 70% of capacity, the busiest peaking at 69.8%, with a current fleet
-- median of 17%. Nothing is near the line, so 3m is long enough to ignore a
-- single scrape spike without delaying a real fill-up.
INSERT INTO alert_rules (name, type, severity, enabled, config, description)
VALUES
    (
        'node-memory-high', 'metric', 'warning', TRUE,
        $json${
            "expr": "max by (cluster, node) (node_memory_working_set_bytes) / max by (cluster, node) (kube_node_status_capacity{resource=\"memory\"}) * 100 > 85",
            "for": "3m",
            "subject": "node",
            "annotations": {
                "summary": "Node {{ $labels.node }} memory is at {{ $value }}% of capacity",
                "description": "The memory working set on node {{ $labels.node }} has been above 85% of the node's total capacity for more than 3m, so the kubelet is approaching eviction and any further allocation risks an OOM kill"
            }
        }$json$::jsonb,
        'Node memory working set above 85% of capacity'
    )
ON CONFLICT (name) DO NOTHING;

-- ===== workload-manager/deploy/migrations/024_workload_log_path.sql =====
-- Log files a single workload wants collected, on top of what its template declares.
--
-- workload_template.log_files is per (infra_type, kind): it can only describe
-- what every workload of a kind has in common. That is enough for a stdout path
-- the scheduler reports, and not enough for anything a workload decides at run
-- time -- a per-rank log, a framework's own log dir, a path a submitter passed
-- through. Those are per workload, so they need a row per workload, not a
-- template edit that would change collection for every other job of that kind.
--
-- Keyed by workload_uid OR (infra_type, scope_ref), because both identities exist
-- and neither covers the fleet: an orchestrated workload is known by its uid
-- before it has a job, while a job submitted straight to the scheduler has no
-- uid at all. A row carries whichever the registrant had; the reconciler looks
-- up both. The unique index makes registration idempotent, so a discoverer that
-- re-reports the same path every cycle writes one row.
--
-- Rows are reclaimed on the same rule as the symlinks they produce (the owning
-- job terminal past the reclaim grace), so registering a path cannot leak state
-- past the workload that asked for it. Table and indexes only (no FK / view /
-- function / trigger).

-- The column was called job_id before it was named for what it actually holds.
-- The rename has to happen here, ahead of this file's own CREATE INDEX: on a
-- database that predates the correction the table already exists, so the CREATE
-- TABLE below is a no-op and the indexes would be built against a scope_ref
-- column that does not exist yet. Leaving it to 025 is too late for that reason.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM information_schema.columns
               WHERE table_name = 'workload_log_path' AND column_name = 'job_id')
       AND NOT EXISTS (SELECT 1 FROM information_schema.columns
                       WHERE table_name = 'workload_log_path' AND column_name = 'scope_ref')
    THEN
        ALTER TABLE workload_log_path RENAME COLUMN job_id TO scope_ref;
    END IF;
END $$;

CREATE TABLE IF NOT EXISTS workload_log_path (
    id           BIGSERIAL PRIMARY KEY,
    infra_type   TEXT NOT NULL,
    workload_uid TEXT NOT NULL DEFAULT '',
    -- scope_ref names the unit the reconciler tracks and reclaims as a whole:
    -- a job id on Slurm/Spur, a pod uid on Kubernetes. 025 renames this column
    -- on databases created before the name was corrected.
    scope_ref    TEXT NOT NULL DEFAULT '',
    -- path is a literal path or a glob, resolved the same way a template's
    -- pattern is: it must land under a configured shared root or the collector
    -- cannot see it.
    path         TEXT NOT NULL,
    -- source classifies the stream for the downstream index, matching the
    -- template's LogFileSpec.Source ("slurm" | "internal").
    source       TEXT NOT NULL DEFAULT 'internal',
    -- origin records who asked for this path (submit | api | discovery), so a
    -- path that turns out to be wrong can be traced back to what proposed it.
    origin       TEXT NOT NULL DEFAULT 'api',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_wlp_identity
    ON workload_log_path (infra_type, workload_uid, scope_ref, path);

CREATE INDEX IF NOT EXISTS idx_wlp_job
    ON workload_log_path (infra_type, scope_ref);

CREATE INDEX IF NOT EXISTS idx_wlp_uid
    ON workload_log_path (workload_uid);

-- ===== workload-manager/deploy/migrations/025_workload_log_path_standing.sql =====
-- Standing log-path registrations: paths for work this manager does not run.
--
-- 024 assumed every registered path belongs to a workload the reconciler will
-- see go by -- that is what lets it read the paths when the job is reported and
-- drop them when the job ends. A producer whose unit of work robust has no
-- notion of breaks both halves: Hyperloom claw's sessions are never enumerated
-- here, so their paths would be read by nobody, and they have no job to end, so
-- the orphan pass would delete them a grace period after they were written.
--
-- Such a row is marked standing. It is read on its own rather than through a
-- job, it is exempt from the job-state reclaim, and it stays in effect only
-- while its registrant keeps renewing it -- which is the only liveness signal
-- available for something running outside this system.

-- kind carries the registrant's own classification of the work (claw's model,
-- for one). For a scheduler job the reconciler resolves this from the workload
-- table; a standing registrant has no row there, so it states it here or the
-- field is lost from the link name.
ALTER TABLE workload_log_path
    ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT '';

ALTER TABLE workload_log_path
    ADD COLUMN IF NOT EXISTS standing BOOLEAN NOT NULL DEFAULT FALSE;

-- renewed_at is the lease. Registering an existing path refreshes it, so a
-- registrant that re-reports what is live every cycle holds its rows open
-- without growing the table, and one that stops is reclaimed by time.
ALTER TABLE workload_log_path
    ADD COLUMN IF NOT EXISTS renewed_at TIMESTAMPTZ NOT NULL DEFAULT NOW();

-- Both passes that touch these rows scan by the flag: one lists what is in
-- effect, the other deletes what is past its lease.
CREATE INDEX IF NOT EXISTS idx_wlp_standing
    ON workload_log_path (infra_type, standing, renewed_at);

-- job_id is renamed to scope_ref, because it never held a job id on every
-- platform and the name hid that. It holds whichever unit the reconciler tracks
-- and reclaims as a whole, and the two platforms report at different levels:
-- Spur/Slurm reports a job (with its node list), so the value is a job id, while
-- Kubernetes reports a pod, so the value is a pod uid -- which is an instance,
-- one level below a job. Calling that "job_id" led to reading a k8s row as if it
-- named a job, which is also why the orphan pass looks it up in the wrong place.
--
-- Values are untouched: this is the column being named for what it already
-- carries, so nothing downstream has to be rewritten and no link is renamed.
--
-- The rename itself lives in 024, ahead of the indexes that are built on the
-- new name. Doing it here would run after them, which fails on any database
-- that still had the old column.

-- name_form selects how the links this path produces are named. Empty means the
-- matched file's basename, which is right for a path naming one file per
-- workload. 'relpath' names each link after the file's path below the pattern's
-- fixed prefix, which a registrant needs when its glob spans a directory tree
-- that repeats filenames -- one server.log per benchmark dir of a session, say,
-- where basename naming would have every one of them claim the same link.
ALTER TABLE workload_log_path
    ADD COLUMN IF NOT EXISTS name_form TEXT NOT NULL DEFAULT '';

-- ===== workload-manager/deploy/migrations/026_retire_pod_tables.sql =====
-- 026: retire the pod-grain tables that duplicated workload_instances.
--
-- workload_pods held the same grain as workload_instances -- one row per node's
-- share of the work -- and was written in parallel by the same watchers. The
-- two were never equivalent, though: pod_name had no counterpart on the
-- instance, workload_id was the root owner uid while the instance only carried
-- its immediate parent, and the phase enum diverged by case between the
-- Kubernetes and Slurm writers. Rather than keep both in sync, the instance now
-- carries its own name (the pod name on K8s, "<job name>:<node>" on
-- Slurm/Spur), and the owning workload is reached through
-- workload_instance_reference -> workload.
--
-- workload_pod_reference is superseded by workload_instance_reference, which
-- carries the same links keyed by (infra_type, instance_id).
--
-- workload_pod_devices was superseded by workload_instance_device and has had no writer since
-- that migration, so it is empty everywhere.
--
-- Backfill note: no data migration is needed. Every workload_pods row has a
-- corresponding workload_instances row (K8s pods are keyed by the same uid;
-- Slurm rows were a synthetic re-expansion of the same per-node instances), and
-- the only column without a counterpart, pod_name, is reproduced by the
-- instance name the watchers now write.
--
-- These are dropped rather than renamed aside. This schema is applied whole and
-- repeatedly, so 003 recreates the tables on every run; parking them under a
-- retired name would collide with itself on the second pass, and their index
-- names would stay taken and break 003's CREATE INDEX. Dropping is what makes
-- the migration idempotent for both a fresh install and an existing database.

DROP TABLE IF EXISTS workload_pods;
DROP TABLE IF EXISTS workload_pod_reference;
DROP TABLE IF EXISTS workload_pod_devices;

-- Two more tables go with them, neither one a casualty of this change: both
-- have been dead for their whole existence.
--
-- pod_running_periods was created alongside workload_pods in 003 and never
-- acquired a writer or a reader. It is dropped here for the same reason and by
-- the same rule as the tables above: 003 keeps recreating it, so the drop has
-- to come after it.
--
-- workload_error exists only in deployed databases -- nothing in this
-- repository creates it, reads it, or writes it. It predates the migrations
-- kept here, so there is no CREATE to remove; the drop is what retires it.
DROP TABLE IF EXISTS pod_running_periods;
DROP TABLE IF EXISTS workload_error;


-- ===== workload-manager/deploy/migrations/027_backfill_instance_references.sql =====

-- Rebuild the ancestor links that pod deletion used to throw away.
--
-- handlePodDelete removed every workload_instance_reference row for a pod once
-- the pod object disappeared, while keeping the workload_instances row as
-- history. The links were treated as live topology rather than as the record of
-- which workload the instance belonged to. The effect was that only running
-- instances had an owner: on the cluster this ran against, all 68 RUNNING
-- instances had links and 3124 of 3125 FAILED ones had none.
--
-- That was survivable while workload_instances.name held the owner's name, so
-- readers could fall back to it. It stopped being survivable once name became
-- the instance's own name (the pod name), because every completed workload
-- would then be displayed under a pod name.
--
-- The watcher no longer deletes the links. This backfills what was already
-- lost: workload_instances.parent_id still holds the immediate owner UID, and
-- workload.parent_uid chains from there to the root, so the full ancestry can
-- be walked back. Instances whose parent_id no longer resolves (bare pods, and
-- owners deleted before the workload table existed) keep no links; readers fall
-- back to the instance name, which for a bare pod is the right answer anyway.
--
-- Idempotent: ON CONFLICT DO NOTHING against uq_wir, and re-running finds the
-- rows already present.

INSERT INTO workload_instance_reference (infra_type, instance_id, workload_uid, updated_at)
WITH RECURSIVE seed AS (
    -- parent_id is varchar(255) while workload.parent_uid is text; the
    -- recursive term unions the two, so the seed has to be widened explicitly.
    SELECT wi.infra_type::text, wi.instance_id::text, wi.parent_id::text AS workload_uid
    FROM workload_instances wi
    WHERE COALESCE(wi.parent_id, '') <> ''
      AND NOT EXISTS (
          SELECT 1 FROM workload_instance_reference r
          WHERE r.infra_type = wi.infra_type AND r.instance_id = wi.instance_id
      )
),
chain AS (
    SELECT s.infra_type, s.instance_id, s.workload_uid, 0 AS depth
    FROM seed s
    JOIN workload w ON w.uid = s.workload_uid
    UNION ALL
    SELECT c.infra_type, c.instance_id, w.parent_uid, c.depth + 1
    FROM chain c
    JOIN workload w ON w.uid = c.workload_uid
    WHERE COALESCE(w.parent_uid, '') <> ''
      AND c.depth < 8
)
SELECT DISTINCT infra_type, instance_id, workload_uid, NOW()
FROM chain
WHERE COALESCE(workload_uid, '') <> ''
ON CONFLICT (infra_type, instance_id, workload_uid) DO NOTHING;

-- ===== workload-manager/deploy/migrations/028_close_orphan_device_bindings.sql =====

-- Close device bindings left open by nodes that stopped reporting.
--
-- Two things kept these open. The reconciler used to decide staleness per
-- device rather than per (instance, device), so a device still claimed by any
-- instance kept every binding it had ever carried marked active; RDMA devices
-- are shared by every pod on a node and so are never absent from a snapshot,
-- which meant their bindings were never closed at all. That is fixed in the
-- reconciler, and a reporting node now closes its own stale rows within one
-- 15s cycle. What it cannot fix is the second case: a node that has been
-- removed or has been down for weeks runs no reconcile, so nothing ever closes
-- what it left behind. On the cluster this ran against that was ~3200 rows,
-- some of them 67 days old.
--
-- Staleness is judged purely on updated_at. A reporting node refreshes every
-- binding it still holds every 15s, so an hour without a refresh means no
-- reconcile has covered the row -- the node is silent.
--
-- Note the criterion is deliberately not "the instance no longer exists".
-- workload_instances only holds pods that robust tracks as workloads, which is
-- a small fraction of the pods that hold devices (71 running instances against
-- ~49000 live bindings here), so joining against it would close bindings for
-- pods that are alive and running.
--
-- Idempotent: the rows it touches stop matching once end_at is set.

UPDATE workload_instance_device
SET end_at = updated_at,
    updated_at = NOW()
WHERE end_at IS NULL
  AND updated_at <= NOW() - INTERVAL '1 hour';

-- ===== workload-manager/deploy/migrations/029_storage_inventory.sql =====

-- Storage inventory: what storage exists, which nodes can reach it, and which
-- workload instances are using it.
--
-- This is the observed side of storage. It records what is actually mounted,
-- independently of whether anyone registered it. The declared side (an admin
-- registering a backend and binding it to a workspace) is a separate concern
-- and reconciles against these tables by computing the same identity.
--
-- The shape deliberately mirrors device / workload_instance_device: a resource
-- on a node, claimed by an instance, with a lifetime. Storage is the same kind
-- of problem, so it reuses the same pattern rather than inventing another.

-- storage_volume is one logical piece of storage, deduplicated across every
-- node that mounts it.
--
-- The identity is the whole point of this table. One NFS export mounted on 200
-- nodes is one volume, not 200: without a stable identity a capacity scan
-- counts the same 360T once per node, a file scan either repeats itself 200
-- times or picks a node arbitrarily, and a "disk full" alert fires 200 times
-- for a single condition. Identity is canonicalised per kind:
--
--   nfs://<server>/<export>          e.g. nfs://192.0.2.2/volumes/b2e6868e-...
--   csi://<driver>/<volume_handle>   e.g. csi://rbd.csi.ceph.com/0001-0024-...
--   local://<node>/<fs_uuid>         node-local disks are inherently per-node
--
-- Whether a volume is shareable follows from kind, so it is not stored: nfs,
-- lustre, gpfs, ceph and weka are reachable from many nodes; local is not.
-- Deriving it avoids a second source of truth that can disagree with the mounts.
--
-- Capacity columns are nullable on purpose. statfs blocks indefinitely on a
-- hung NFS mount, which is precisely a condition worth reporting, so the
-- collector time-boxes the call and leaves capacity unset rather than blocking
-- or inventing a zero. Absent capacity and stale capacity are different states
-- and capacity_at distinguishes them.
--
-- last_seen here is coarse and is not the way to judge whether a volume is
-- still in use. Every node that mounts a shared export contends for this one
-- row, so a reporting node only refreshes it once the stored reading has aged
-- out rather than on every cycle -- without that, 171 nodes serialise on three
-- rows and the resulting lock queue starves the ingest path. Liveness comes from
-- storage_mount.last_seen, which is per node and always current.
--
-- Only real data-bearing filesystems belong here. A node carries thousands of
-- pseudo and ephemeral mounts (proc, sysfs, cgroup, devtmpfs, overlay, the
-- tmpfs behind every secret), and on this cluster hostPath volumes are
-- dominated by /sys, /dev and /proc. The collector filters by filesystem type
-- before reporting; this table is not the place to sort that out.
CREATE TABLE IF NOT EXISTS storage_volume (
    id           BIGSERIAL PRIMARY KEY,
    identity     TEXT NOT NULL,
    kind         TEXT NOT NULL,
    fs_type      TEXT NOT NULL DEFAULT '',
    source       TEXT NOT NULL DEFAULT '',
    total_bytes  BIGINT,
    used_bytes   BIGINT,
    avail_bytes  BIGINT,
    inodes_total BIGINT,
    inodes_used  BIGINT,
    capacity_at  TIMESTAMPTZ,
    attributes   JSONB NOT NULL DEFAULT '{}'::jsonb,
    first_seen   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_storage_volume UNIQUE (identity)
);

CREATE INDEX IF NOT EXISTS idx_storage_volume_kind ON storage_volume (kind);
CREATE INDEX IF NOT EXISTS idx_storage_volume_seen ON storage_volume (last_seen);

-- storage_mount is one filesystem mounted at one path on one node. It answers
-- "which nodes can reach this volume", which is what a reader needs in order to
-- pick an agent to delegate IO to, and what a scanner needs in order to scan a
-- shared volume exactly once instead of once per node.
--
-- Liveness is last_seen rather than an explicit end_at. A mount is not a
-- relationship that a workload opens and closes; it is a fact about a node that
-- is true whenever the node says so. Closing rows would also mean deciding what
-- to do about nodes that stop reporting entirely, and that is exactly how
-- workload_instance_device accumulated tens of thousands of rows that no
-- reconcile would ever close. A reporting node refreshes last_seen every cycle,
-- so silence is self-evident and needs no sweeper.
--
-- responsive records whether statfs answered within its budget on this node.
-- It is per (node, mount) rather than per volume because an export routinely
-- hangs on one node while serving every other node normally, and that
-- asymmetry is the signal -- today nothing in the platform detects it.
CREATE TABLE IF NOT EXISTS storage_mount (
    id          BIGSERIAL PRIMARY KEY,
    node_name   TEXT NOT NULL,
    mount_point TEXT NOT NULL,
    volume_id   BIGINT NOT NULL,
    fs_type     TEXT NOT NULL DEFAULT '',
    source      TEXT NOT NULL DEFAULT '',
    options     TEXT NOT NULL DEFAULT '',
    read_only   BOOLEAN NOT NULL DEFAULT FALSE,
    responsive  BOOLEAN NOT NULL DEFAULT TRUE,
    first_seen  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_storage_mount UNIQUE (node_name, mount_point)
);

CREATE INDEX IF NOT EXISTS idx_storage_mount_volume ON storage_mount (volume_id);
CREATE INDEX IF NOT EXISTS idx_storage_mount_node   ON storage_mount (node_name);
CREATE INDEX IF NOT EXISTS idx_storage_mount_seen   ON storage_mount (last_seen);

-- workload_instance_storage attaches an instance to the storage it uses. This
-- is what turns a capacity number into an owner: "/home is at 99%" becomes
-- "these instances are writing to /home".
--
-- origin records how the workload asked for the storage -- hostpath, pvc, csi,
-- bind -- while volume_id records what it actually got. Keeping both is the
-- point: on this cluster hostPath outnumbers PVC by three orders of magnitude
-- and every one of those hostPaths lands on a shared NFS export, so the
-- declaration says nothing about the physical storage and the physical storage
-- says nothing about how it was requested.
--
-- Unlike storage_mount this does use start_at / end_at, because a claim by an
-- instance is a relationship with a real beginning and end, and forensics after
-- a filesystem fills up needs the interval, not just the current state. The
-- reconciler must therefore key staleness on the full (instance, volume,
-- mount_path) tuple rather than on the volume alone -- keying on the resource
-- is what left shared RDMA devices holding bindings from long-dead pods.
CREATE TABLE IF NOT EXISTS workload_instance_storage (
    id           BIGSERIAL PRIMARY KEY,
    instance_id  TEXT NOT NULL,
    container_id TEXT NOT NULL DEFAULT '',
    node_name    TEXT NOT NULL,
    volume_id    BIGINT NOT NULL,
    origin       TEXT NOT NULL DEFAULT '',
    host_path    TEXT NOT NULL DEFAULT '',
    mount_path   TEXT NOT NULL DEFAULT '',
    sub_path     TEXT NOT NULL DEFAULT '',
    read_only    BOOLEAN NOT NULL DEFAULT FALSE,
    start_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    end_at       TIMESTAMPTZ,
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_workload_instance_storage UNIQUE (instance_id, volume_id, mount_path)
);

CREATE INDEX IF NOT EXISTS idx_wis_volume   ON workload_instance_storage (volume_id, end_at);
CREATE INDEX IF NOT EXISTS idx_wis_instance ON workload_instance_storage (instance_id);
CREATE INDEX IF NOT EXISTS idx_wis_node     ON workload_instance_storage (node_name);
CREATE INDEX IF NOT EXISTS idx_wis_updated  ON workload_instance_storage (updated_at);

-- 054: persist reachable IP on workload_instances (pod IP for k8s, node IP for spur/slurm).
ALTER TABLE workload_instances ADD COLUMN IF NOT EXISTS ip VARCHAR(64);

CREATE INDEX IF NOT EXISTS idx_wi_ip ON workload_instances (ip)
    WHERE ip IS NOT NULL AND ip <> '';

-- 055: migrate legacy pod_ip column to ip and backfill spur/slurm from nodes.address.
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = 'public'
          AND table_name = 'workload_instances'
          AND column_name = 'pod_ip'
    ) THEN
        UPDATE workload_instances
        SET ip = pod_ip
        WHERE pod_ip IS NOT NULL
          AND pod_ip <> ''
          AND (ip IS NULL OR ip = '');
        ALTER TABLE workload_instances DROP COLUMN pod_ip;
    END IF;
END $$;

DROP INDEX IF EXISTS idx_wi_pod_ip;

UPDATE workload_instances wi
SET ip = n.address
FROM nodes n
WHERE wi.infra_type IN ('spur', 'slurm')
  AND (wi.ip IS NULL OR wi.ip = '')
  AND wi.nodes IS NOT NULL
  AND wi.nodes <> ''
  AND n.node_name = wi.nodes
  AND n.address IS NOT NULL
  AND n.address <> '';

-- 056: optional Spur QOS association table (empty on kubernetes-only deployments).
CREATE TABLE IF NOT EXISTS workload_qos_binding (
    id           BIGSERIAL PRIMARY KEY,
    workload_uid TEXT NOT NULL,
    workspace    TEXT NOT NULL DEFAULT '',
    qos          TEXT NOT NULL,
    source       TEXT NOT NULL DEFAULT 'observe',
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_workload_qos_binding_workload UNIQUE (workload_uid)
);

CREATE INDEX IF NOT EXISTS idx_workload_qos_binding_workspace_qos
    ON workload_qos_binding (workspace, qos);

-- 057: inference collection, alerting, and log signal defaults.
INSERT INTO training_log_pattern
    (name, pattern, pattern_type, event_subtype, framework, priority, confidence, source)
VALUES
    ('vllm-engine-dead',
     '(?i)(EngineDeadError|engine process (?:died|failed)|engine is dead)',
     'training_event', 'inference_engine_dead', 'vllm', 10, 0.98, 'builtin'),
    ('inference-kv-cache-exhausted',
     '(?i)(KV cache|cache blocks?).*(?:full|exhausted|no space|allocation failed)',
     'training_event', 'inference_kv_cache_exhausted', NULL, 20, 0.90, 'builtin'),
    ('inference-model-load-failed',
     '(?i)(?:failed|error).*(?:load|loading).*(?:model|weights)',
     'training_event', 'inference_model_load_failed', NULL, 25, 0.85, 'builtin')
ON CONFLICT (pattern_type, pattern) DO NOTHING;

INSERT INTO alert_rules (name, type, severity, enabled, config, description)
VALUES
    ('inference-queue-depth-high', 'metric', 'warning', TRUE,
     $json${"expr":"inference_queue_depth > 10","for":"5m","annotations":{"summary":"Inference queue is growing for {{ $labels.workload_name }}","description":"Queue depth has remained above 10 for five minutes"}}$json$::jsonb,
     'Inference serving queue saturation'),
    ('inference-request-latency-high', 'metric', 'warning', TRUE,
     $json${"expr":"inference_request_latency_seconds > 10","for":"5m","annotations":{"summary":"Inference latency is high for {{ $labels.workload_name }}","description":"Average request latency has remained above 10 seconds"}}$json$::jsonb,
     'Inference serving request latency'),
    ('inference-request-failures', 'metric', 'critical', TRUE,
     $json${"expr":"rate(inference_requests_failure_total[5m]) > 0.1","for":"3m","annotations":{"summary":"Inference requests are failing for {{ $labels.workload_name }}","description":"Request failures are increasing"}}$json$::jsonb,
     'Inference serving request failures'),
    ('inference-kv-cache-high', 'metric', 'warning', TRUE,
     $json${"expr":"inference_kv_cache_utilization > 0.90","for":"5m","annotations":{"summary":"Inference KV cache is nearly full for {{ $labels.workload_name }}","description":"KV cache utilization has remained above 90 percent"}}$json$::jsonb,
     'Inference serving KV cache pressure'),
    ('inference-metrics-stale', 'metric', 'critical', TRUE,
     $json${"expr":"time() - inference_last_scrape_timestamp_seconds > 120","for":"2m","annotations":{"summary":"Inference engine metrics are unavailable for {{ $labels.workload_name }}","description":"No successful inference metrics scrape has completed recently"}}$json$::jsonb,
     'Inference serving metrics endpoint unavailable')
ON CONFLICT (name) DO NOTHING;

-- ===== workload-manager/deploy/migrations/032_dispatch_event_preemption.sql =====
-- Who preempted a dispatch attempt, and how.
--
-- A Spur job preempted in Cancel mode ends CANCELLED with state_reason "None"
-- and exit -1, which on its own reads as an unexplained failure. The controller
-- records the provenance on the job (the preempting job id, the preempt mode and
-- the QOS that authorized it), and these columns keep it on the observe event
-- whose state_reason is "Preempted". Empty for every other event. Columns only
-- (no FK / view / function / trigger).

ALTER TABLE workload_dispatch_events ADD COLUMN IF NOT EXISTS preempted_by TEXT NOT NULL DEFAULT '';
ALTER TABLE workload_dispatch_events ADD COLUMN IF NOT EXISTS preempt_mode TEXT NOT NULL DEFAULT '';
ALTER TABLE workload_dispatch_events ADD COLUMN IF NOT EXISTS preempt_qos  TEXT NOT NULL DEFAULT '';

-- ===== workload-manager/deploy/migrations/033_safe_workload_sync.sql =====
-- SaFE workload sync state.
--
-- In SaFE mode SaFE is the only writer of the workload table; it pushes each
-- Workload through robust-api's /api/v1/workloads/sync. origin marks those rows
-- ('primus-safe'), sync_version is the Kubernetes resourceVersion of the last
-- applied push so a stale or replayed push is ignored, and phase, gpu_request
-- and end_at carry the workload state SaFE reports. The (origin, deleted_at)
-- index serves the digest SaFE reconciles against, which lists every SaFE row
-- including soft-deleted ones. Columns and an index only (no FK / view /
-- function / trigger).

ALTER TABLE workload ADD COLUMN IF NOT EXISTS origin       TEXT        NOT NULL DEFAULT '';
ALTER TABLE workload ADD COLUMN IF NOT EXISTS phase        TEXT        NOT NULL DEFAULT '';
ALTER TABLE workload ADD COLUMN IF NOT EXISTS gpu_request  INT         NOT NULL DEFAULT 0;
ALTER TABLE workload ADD COLUMN IF NOT EXISTS end_at       TIMESTAMPTZ;
ALTER TABLE workload ADD COLUMN IF NOT EXISTS sync_version BIGINT      NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS idx_workload_origin_deleted ON workload (origin, deleted_at);

-- ===== workload-manager/deploy/migrations/034_safe_node_sync.sql =====
-- SaFE node sync state.
--
-- In SaFE mode Robust runs no node watchers; SaFE pushes the nodes it manages
-- through robust-api's /api/v1/nodes/sync. origin marks those rows
-- ('primus-safe'), sync_version is the resourceVersion of the last applied
-- push, host_key is the physical host an external node runs on, lifecycle is
-- managed or external, and deleted_at soft-deletes a node SaFE removed. The
-- (origin, deleted_at) index serves the digest SaFE reconciles against.
-- Columns and an index only (no FK / view / function / trigger).

ALTER TABLE nodes ADD COLUMN IF NOT EXISTS origin       TEXT   NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS host_key     TEXT   NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS lifecycle    TEXT   NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS phase        TEXT   NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS sync_version BIGINT NOT NULL DEFAULT 0;
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS deleted_at   TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS idx_nodes_origin_deleted ON nodes (origin, deleted_at);

-- ===== workload-manager/deploy/migrations/035_spur_node_state.sql =====
-- The Spur controller's own view of each node, copied from GetNodes.
--
-- health_status / unschedulable are owned by the fault pipeline and stay
-- "healthy" for a node Spur has marked DOWN or DRAIN, so availability has to be
-- read from these columns instead. spur_state is the lower-case NodeState name
-- (idle, allocated, mixed, down, drain, ...); spur_state_since is when the node
-- entered it; spur_seen_at is the last GetNodes snapshot that listed the node,
-- which separates pool members from rows left behind by nodes that moved to
-- another plane. Columns and an index only (no FK / view / function / trigger).

ALTER TABLE nodes ADD COLUMN IF NOT EXISTS spur_state        VARCHAR(32) NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS spur_state_reason TEXT        NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS spur_state_since  TIMESTAMPTZ;
ALTER TABLE nodes ADD COLUMN IF NOT EXISTS spur_seen_at      TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_nodes_spur_state ON nodes (spur_state) WHERE spur_state <> '';

-- ===== workload-manager/deploy/migrations/037_instance_reason.sql =====
-- Typed reasons a Kubernetes pod was kept from scheduling or from starting.
--
-- The pod status only ever holds the current reason, so a pod that spent an
-- hour in ImagePullBackOff, or Pending on Insufficient amd.com/gpu, leaves no
-- trace once it starts or is deleted. The K8s watcher records each reason here,
-- one row per (instance, stage, container, reason): stage is 'scheduling'
-- (PodScheduled=False; reason_class sorts the scheduler message into
-- InsufficientGPU / InsufficientResources / Quota / Affinity / Taint / Volume /
-- Gated / Other) or 'start' (a container waiting reason such as ErrImagePull,
-- CreateContainerConfigError, RunContainerError or CrashLoopBackOff, with the
-- container name). first_seen / last_seen bound the time it was observed and
-- seen_count counts the distinct pod status versions that reported it;
-- resource_version is the last of those versions, so a resync does not count
-- twice. instance_id is workload_instances.instance_id (the pod UID).
-- Table + indexes only (no FK / view / function / trigger).

CREATE TABLE IF NOT EXISTS workload_instance_reason (
    id               BIGSERIAL PRIMARY KEY,
    infra_type       TEXT        NOT NULL,
    instance_id      TEXT        NOT NULL,
    stage            VARCHAR(16) NOT NULL,
    container        TEXT        NOT NULL DEFAULT '',
    reason           VARCHAR(64) NOT NULL,
    reason_class     VARCHAR(32) NOT NULL DEFAULT '',
    message          TEXT        NOT NULL DEFAULT '',
    first_seen       TIMESTAMPTZ NOT NULL,
    last_seen        TIMESTAMPTZ NOT NULL,
    seen_count       INTEGER     NOT NULL DEFAULT 1,
    resource_version TEXT        NOT NULL DEFAULT ''
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_workload_instance_reason
    ON workload_instance_reason (infra_type, instance_id, stage, container, reason);

CREATE INDEX IF NOT EXISTS idx_workload_instance_reason_seen
    ON workload_instance_reason (stage, reason, last_seen DESC);
