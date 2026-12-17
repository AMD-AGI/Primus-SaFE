-- Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
-- The alerts dataplane-api keeps an Alert object for: the firing ones and those resolved within a day.
-- Every replica asks for them each sweep, and this index answers the resolved ones by resolved_at,
-- instead of the rows of 180 days.

-- Building the index blocks writes to alert_events while it runs; as in 0004, the migration gives up
-- behind a long transaction rather than queue the alert writes, and the gateway tries again.
SET LOCAL lock_timeout = '5s';
CREATE INDEX IF NOT EXISTS idx_ae_status_resolved ON alert_events (status, resolved_at);
