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

// ImagePull is when an instance's image pulls ran before it started: the first Pulling event and
// the last Pulled one up to the first start of the container that started last (pullBound), so the
// image of a container started after another counts and the kubelet's Pulled of every restart does
// not; while a container has not started, every one so far. StartedAt is left out when every image
// was already on the node, FinishedAt while a pull is still running.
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

// storedContainerStarts is what the starts of an instance's containers are read from: each
// container's restarts and its current and previous start.
type storedContainerStarts []struct {
	RestartCount int `json:"restart_count"`
	Current      *struct {
		StartedAt *time.Time `json:"started_at"`
	} `json:"current"`
	LastTermination *struct {
		StartedAt *time.Time `json:"started_at"`
	} `json:"last_termination"`
}

// fillStatusFields sets the instance's own reason and message, scheduling, waiting reasons, role,
// replica index, deletion and pending seconds from pod_status, and the reason from Robust's
// fail_detail where pod_status has none. For a pod telemetry-gateway never saw, gone before the
// cluster's cutover, the reason falls back to Robust's fail_reason, which is also a container's
// (OOMKilled, Error) or Robust's own; Deleted is left out, as it says only that the pod was removed,
// which the stop tells. Such a pod has no containers either: telemetry-gateway writes those of every
// pod it sees, and a pod_status only once the pod reports something of its own. Pending seconds run
// from the instance's creation to the first start of one of its containers, kept by
// telemetry-gateway, else the earliest start its containers still report; never below zero. It
// returns when the instance's image pulls before its start are over (pullBound), nil while they may
// not be.
func (in *Instance) fillStatusFields(podStatus, containers []byte, created sql.NullTime, failReason, failDetail string) *time.Time {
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
	if in.Reason == "" && len(podStatus) == 0 && len(containers) == 0 && failReason != robustFailReasonDeleted {
		in.Reason = failReason
	}
	first := s.FirstRunningAt
	if first == nil {
		first = earliestStart(containers)
	}
	if first != nil && created.Valid {
		pending := math.Max(0, math.Round(first.Sub(created.Time).Seconds()*1000)/1000)
		in.PendingSeconds = &pending
	}
	return pullBound(containers, first)
}

// pullBound is when the image pulls before an instance's start are over: the first start of the
// container that started last, since the kubelet pulls a container's image just before starting
// it, in spec order. A container's first start is its current run's when it has not restarted,
// its previous run's after one restart; a container waiting between runs has none current, and
// the kubelet keeps the run that just ended as the previous one, so that is the first only while
// the count is 0. Otherwise it is podFirst, the instance's first start, since the records no
// longer hold it. nil while a container has not started, its image perhaps still being pulled;
// podFirst when the containers are not recorded.
func pullBound(containers []byte, podFirst *time.Time) *time.Time {
	var cs storedContainerStarts
	if len(containers) == 0 || json.Unmarshal(containers, &cs) != nil || len(cs) == 0 {
		return podFirst
	}
	var bound *time.Time
	for _, c := range cs {
		var current, previous *time.Time
		if c.Current != nil && c.Current.StartedAt != nil && !c.Current.StartedAt.IsZero() {
			current = c.Current.StartedAt
		}
		if c.LastTermination != nil && c.LastTermination.StartedAt != nil && !c.LastTermination.StartedAt.IsZero() {
			previous = c.LastTermination.StartedAt
		}
		var started *time.Time
		switch {
		case current == nil && previous == nil:
			return nil
		case current != nil && c.RestartCount == 0:
			started = current
		case current != nil && c.RestartCount == 1 && previous != nil:
			started = previous
		case current == nil && c.RestartCount == 0:
			started = previous
		case podFirst != nil:
			started = podFirst
		case previous != nil:
			started = previous
		default:
			started = current
		}
		if bound == nil || started.After(*bound) {
			bound = started
		}
	}
	return bound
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

// imagePullsQuery reads the Pulling and Pulled events of each pod ($1) up to its pull bound ($2,
// empty while it has none), on the (pod_uid, last_timestamp) index. An event object counts
// from its first_timestamp: the exporter keeps one row per Event, whose last_timestamp a restart's
// Pulled moves on. Event times and container starts are both the node kubelet's, to the second. A
// Pulling later than the last Pulled is a pull still running, and then there is no end. Without a
// bound a Pulling in the same second counts as later too: the Pulled of an image on the node and
// the next container's Pulling often share their second, and the events do not name containers,
// so such a pull reads as running until a container that pulled within its second starts.
const imagePullsQuery = `WITH p AS (
  SELECT pod, NULLIF(start, '')::timestamptz AS started FROM unnest($1::text[], $2::text[]) AS u(pod, start)
), pulls AS (
  SELECT p.pod, p.started, MIN(ce.first_timestamp) FILTER (WHERE ce.reason = 'Pulling') AS pulling_first,
         MAX(CASE WHEN p.started IS NULL THEN ce.last_timestamp ELSE ce.first_timestamp END) FILTER (WHERE ce.reason = 'Pulling') AS pulling_last,
         MAX(CASE WHEN p.started IS NULL THEN ce.last_timestamp ELSE ce.first_timestamp END) FILTER (WHERE ce.reason = 'Pulled') AS pulled
  FROM p JOIN container_event ce ON ce.pod_uid = p.pod
  WHERE ce.reason IN ('Pulling', 'Pulled') AND (p.started IS NULL OR ce.first_timestamp <= p.started)
  GROUP BY p.pod, p.started
)
SELECT pod, pulling_first,
       CASE WHEN pulling_last > pulled OR (started IS NULL AND pulling_last = pulled) THEN NULL ELSE pulled END
FROM pulls`

// imagePulls returns the image pulls of the pods that have a Pulling or Pulled event up to their
// pull bound (starts[i] for pods[i], nil while it has none), by pod uid.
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
