-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- Matches of the container log rules, written by dataplane-api's log rule module (B.11).
--
-- Each replica sees part of the container log lines, so it counts the lines of each rule and group for a
-- few seconds and writes one row; a rule's count over its window is the sum of the rows of every replica.
-- Rows older than the longest window, a day, are deleted by the module.
CREATE TABLE IF NOT EXISTS log_rule_matches (
    id        BIGSERIAL PRIMARY KEY,
    rule_name TEXT NOT NULL,
    group_key TEXT NOT NULL,                  -- hash of labels: what the alert is about
    labels    JSONB NOT NULL DEFAULT '{}',
    bucket    TIMESTAMPTZ NOT NULL,           -- when the counts were written
    count     INT NOT NULL,
    message   TEXT                            -- the last line that matched
);

CREATE INDEX IF NOT EXISTS idx_lrm_rule_bucket ON log_rule_matches (rule_name, bucket);
CREATE INDEX IF NOT EXISTS idx_lrm_bucket ON log_rule_matches (bucket);
