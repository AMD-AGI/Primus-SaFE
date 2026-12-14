/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"time"

	"github.com/lib/pq"
)

// Scheduled is an instance's PodScheduled condition: reason Scheduled once a node took the pod,
// else why not (Unschedulable); time is the condition's transition, the control plane's clock.
type Scheduled struct {
	Reason  string  `json:"reason"`
	Message string  `json:"message,omitempty"`
	Time    *string `json:"time,omitempty"`
}

// Waiting is one reason an instance waited for, with when it was first seen: Unschedulable at the
// condition's transition, a container's waiting reason (an init container's prefixed Init:) at
// telemetry-gateway's clock. Each reason is listed once, in the order first seen.
type Waiting struct {
	Reason  string  `json:"reason"`
	Message string  `json:"message,omitempty"`
	Since   *string `json:"since,omitempty"`
}

// ImagePull is when an instance's image pulls ran before its first start: the first Pulling event
// and the last Pulled one up to the first start, so the kubelet's Pulled of every restart does not
// move it; for an instance not started yet, every one so far. StartedAt is left out when every
// image was already on the node.
type ImagePull struct {
	StartedAt  *string `json:"started_at,omitempty"`
	FinishedAt *string `json:"finished_at,omitempty"`
}

// storedInstanceStatus is the part of workload_instances.pod_status the instance fields are read
// from, as telemetry-gateway's Pod informer writes it.
type storedInstanceStatus struct {
	Reason    string `json:"reason"`
	Message   string `json:"message"`
	Scheduled *struct {
		Reason  string     `json:"reason"`
		Message string     `json:"message"`
		Time    *time.Time `json:"time"`
	} `json:"scheduled"`
	Waiting []struct {
		Reason  string     `json:"reason"`
		Message string     `json:"message"`
		Since   *time.Time `json:"since"`
	} `json:"waiting"`
	Role           string     `json:"role"`
	ReplicaIndex   *int       `json:"replica_index"`
	FirstRunningAt *time.Time `json:"first_running_at"`
	Deletion       *struct {
		RequestedAt *time.Time `json:"requested_at"`
	} `json:"deletion"`
}

// storedContainerStarts is what the first start of an instance is read from when pod_status does
// not hold it: each container's current and previous start.
type storedContainerStarts []struct {
	Current *struct {
		StartedAt *time.Time `json:"started_at"`
	} `json:"current"`
	LastTermination *struct {
		StartedAt *time.Time `json:"started_at"`
	} `json:"last_termination"`
}

// fillStatusFields sets the instance's own reason and message, scheduling, waiting reasons, role,
// replica index, deletion and pending seconds from pod_status, and the reason from Robust's
// fail_detail where pod_status has none. Pending seconds run from the instance's creation to the
// first start of one of its containers, kept by telemetry-gateway, else the earliest start its
// containers still report; never below zero. It returns that first start, nil when none is known.
func (in *Instance) fillStatusFields(podStatus, containers []byte, created sql.NullTime, failDetail string) *time.Time {
	var s storedInstanceStatus
	if len(podStatus) > 0 && json.Unmarshal(podStatus, &s) == nil {
		in.Reason, in.Message = s.Reason, s.Message
		if sc := s.Scheduled; sc != nil {
			in.Scheduled = &Scheduled{Reason: sc.Reason, Message: sc.Message, Time: formatTimePtr(sc.Time)}
		}
		for _, w := range s.Waiting {
			in.Waiting = append(in.Waiting, Waiting{Reason: w.Reason, Message: w.Message, Since: formatTimePtr(w.Since)})
		}
		in.Role, in.ReplicaIndex = s.Role, s.ReplicaIndex
		if s.Deletion != nil {
			in.DeletedAt = formatTimePtr(s.Deletion.RequestedAt)
		}
	}
	if in.Reason == "" && failDetail != "" {
		var fd robustFailDetail
		if json.Unmarshal([]byte(failDetail), &fd) == nil {
			in.Reason = fd.PodReason
		}
	}
	first := s.FirstRunningAt
	if first == nil {
		first = earliestStart(containers)
	}
	if first != nil && created.Valid {
		pending := math.Max(0, math.Round(first.Sub(created.Time).Seconds()*1000)/1000)
		in.PendingSeconds = &pending
	}
	return first
}

func earliestStart(containers []byte) *time.Time {
	var cs storedContainerStarts
	if len(containers) == 0 || json.Unmarshal(containers, &cs) != nil {
		return nil
	}
	var first *time.Time
	consider := func(t *time.Time) {
		if t != nil && !t.IsZero() && (first == nil || t.Before(*first)) {
			first = t
		}
	}
	for _, c := range cs {
		if c.Current != nil {
			consider(c.Current.StartedAt)
		}
		if c.LastTermination != nil {
			consider(c.LastTermination.StartedAt)
		}
	}
	return first
}

// imagePullsQuery reads the Pulling and Pulled events of each pod ($1) up to its first start ($2,
// empty when it has not started), on the (pod_uid, last_timestamp) index. An event object counts
// from its first_timestamp: the exporter keeps one row per Event, whose last_timestamp a restart's
// Pulled moves on. Event times and container starts are both the node kubelet's, to the second.
const imagePullsQuery = `WITH p AS (
  SELECT pod, NULLIF(start, '')::timestamptz AS started FROM unnest($1::text[], $2::text[]) AS u(pod, start)
)
SELECT p.pod, MIN(ce.first_timestamp) FILTER (WHERE ce.reason = 'Pulling'),
       MAX(CASE WHEN p.started IS NULL THEN ce.last_timestamp ELSE ce.first_timestamp END) FILTER (WHERE ce.reason = 'Pulled')
FROM p JOIN container_event ce ON ce.pod_uid = p.pod
WHERE ce.reason IN ('Pulling', 'Pulled') AND (p.started IS NULL OR ce.first_timestamp <= p.started)
GROUP BY p.pod`

// imagePulls returns the image pulls of the pods that have a Pulling or Pulled event before their
// first start (starts[i] for pods[i], nil when not started), by pod uid.
func imagePulls(ctx context.Context, db *sql.DB, pods []string, starts []*time.Time) (map[string]*ImagePull, error) {
	out := map[string]*ImagePull{}
	if len(pods) == 0 {
		return out, nil
	}
	startArg := make([]string, len(pods))
	for i, s := range starts {
		if s != nil {
			startArg[i] = s.UTC().Format(time.RFC3339Nano)
		}
	}
	rows, err := db.QueryContext(ctx, imagePullsQuery, pq.Array(pods), pq.Array(startArg))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			pod             string
			started, pulled sql.NullTime
		)
		if err := rows.Scan(&pod, &started, &pulled); err != nil {
			return nil, err
		}
		out[pod] = &ImagePull{StartedAt: nullTime(started), FinishedAt: nullTime(pulled)}
	}
	return out, rows.Err()
}
