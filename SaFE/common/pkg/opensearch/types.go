/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package opensearch

import (
	"encoding/json"
	"errors"
	"fmt"
)

const (
	TimeField    = "@timestamp"
	MessageField = "message"
	// LogField is the raw text field produced by fluent-bit's `cri` parser before
	// any rename filter. We treat it as the authoritative fallback whenever the
	// preferred `message` field is missing in OpenSearch documents — for example
	// on clusters whose FluentBit pipeline has not been migrated to the
	// `Rename log message` modify filter yet. Read paths must request both
	// fields and prefer `message` when present.
	LogField        = "log"
	StreamField     = "stream"
	MaxDocsPerQuery = 10000
)

type OpenSearchField map[string]interface{}

type OpenSearchSpanNearQuery struct {
	Slop    int               `json:"slop"`
	InOrder bool              `json:"in_order,omitempty"`
	Clauses []OpenSearchField `json:"clauses,omitempty"`
}

type OpenSearchQuery struct {
	Bool struct {
		// and search
		Must   []OpenSearchField `json:"must,omitempty"`
		Filter []OpenSearchField `json:"filter,omitempty"`
	} `json:"bool,omitempty"`
}

type OpenSearchRequest struct {
	// Specify the fields to return
	Source []string          `json:"_source,omitempty"`
	Query  OpenSearchQuery   `json:"query"`
	Sort   []OpenSearchField `json:"sort,omitempty"`
	From   int               `json:"from"`
	Size   int               `json:"size"`
	// TrackTotalHits counts every hit, not only the first 10000.
	TrackTotalHits bool `json:"track_total_hits,omitempty"`
}

type OpenSearchScrollRequest struct {
	Scroll   string `json:"scroll,omitempty"`
	ScrollId string `json:"scroll_id,omitempty"`
}

type OpenSearchLogDoc struct {
	SourceFields map[string]interface{} `json:"-"`
	// unique document id
	Id     string `json:"_id"`
	Source struct {
		Timestamp string `json:"@timestamp"`
		Stream    string `json:"stream,omitempty"`
		Message   string `json:"message,omitempty"`
		// Log is the raw text field written by fluent-bit's `cri` parser when
		// the cluster's pipeline has not renamed it to `message`. Consumers
		// must read it through EffectiveMessage to handle both pipelines.
		Log string `json:"log,omitempty"`
		// for context search
		Line       int `json:"line,omitempty"`
		Kubernetes struct {
			PodName string `json:"pod_name,omitempty"`
			Labels  struct {
				DispatchCount string `json:"primus-safe_workload_dispatch_count,omitempty"`
				ReplicaIndex  string `json:"training_kubeflow_org/replica-index,omitempty"`
				ReplicaType   string `json:"training_kubeflow_org/replica-type,omitempty"`
				JobName       string `json:"training_kubeflow_org/job-name,omitempty"`
				WorkloadId    string `json:"primus-safe_workload_id,omitempty"`
			} `json:"labels,omitempty"`
			Host          string `json:"host,omitempty"`
			ContainerName string `json:"container_name,omitempty"`
		} `json:"kubernetes,omitempty"`
	} `json:"_source"`
}

func (d *OpenSearchLogDoc) UnmarshalJSON(data []byte) error {
	type document OpenSearchLogDoc
	var parsed document
	if err := json.Unmarshal(data, &parsed); err != nil {
		return err
	}
	var raw struct {
		Source map[string]interface{} `json:"_source"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	parsed.SourceFields = raw.Source
	*d = OpenSearchLogDoc(parsed)
	return nil
}

type OpenSearchLogHits struct {
	Total struct {
		Value int `json:"value"`
	} `json:"total"`
	Hits []OpenSearchLogDoc `json:"hits"`
}

type OpenSearchLogResponse struct {
	// Query duration, in milliseconds
	Took int64 `json:"took,omitempty"`
	// TimedOut and Shards say whether the answer is whole: a search cut at the timeout in its body
	// (dataplane-api sets one on every search), or one with failed shards, is answered 200 with the
	// hits it had.
	TimedOut bool              `json:"timed_out,omitempty"`
	Shards   *OpenSearchShards `json:"_shards,omitempty"`
	// Total number of returned documents
	Hits     OpenSearchLogHits `json:"hits"`
	ScrollId string            `json:"_scroll_id,omitempty"`
}

// OpenSearchShards is how many shards a search ran on and how many failed.
type OpenSearchShards struct {
	Total      int `json:"total"`
	Successful int `json:"successful"`
	Skipped    int `json:"skipped"`
	Failed     int `json:"failed"`
}

// ErrSearchTimedOut matches, through errors.Is, the PartialAnswerError of a search OpenSearch cut at
// its timeout with no shard failed: one a smaller search may answer whole.
var ErrSearchTimedOut = errors.New("the search timed out and its answer is partial")

// PartialAnswerError is an answer OpenSearch gave with status 200 that is not whole: cut at the
// search's timeout, or with failed shards. Total is the hit count it reported, itself partial.
type PartialAnswerError struct {
	TimedOut                  bool
	FailedShards, TotalShards int
	Total                     int
}

func (e *PartialAnswerError) Error() string {
	if e.FailedShards > 0 {
		msg := fmt.Sprintf("%d of %d shards failed and the answer is partial", e.FailedShards, e.TotalShards)
		if e.TimedOut {
			msg += ", and the search timed out"
		}
		return msg
	}
	return fmt.Sprintf("%s (%d hits counted by then)", ErrSearchTimedOut.Error(), e.Total)
}

// Is makes an answer that timed out with no shard failed match ErrSearchTimedOut; failed shards are
// not mended by a smaller search.
func (e *PartialAnswerError) Is(target error) bool {
	return target == ErrSearchTimedOut && e.TimedOut && e.FailedShards == 0
}

// Incomplete returns a *PartialAnswerError when the answer is not whole, nil otherwise.
func (r *OpenSearchLogResponse) Incomplete() error {
	failed, total := 0, 0
	if r.Shards != nil {
		failed, total = r.Shards.Failed, r.Shards.Total
	}
	if !r.TimedOut && failed == 0 {
		return nil
	}
	return &PartialAnswerError{TimedOut: r.TimedOut, FailedShards: failed, TotalShards: total, Total: r.Hits.Total.Value}
}

// checkWholeAnswer returns a *PartialAnswerError when the _search answer raw is not whole; an answer
// that does not decode is left to the caller.
func checkWholeAnswer(raw []byte) error {
	var resp OpenSearchLogResponse
	if json.Unmarshal(raw, &resp) != nil {
		return nil
	}
	return resp.Incomplete()
}

// EffectiveMessage returns the canonical message body for a hit, falling back to
// the raw `log` field when the cluster's fluent-bit pipeline did not rename it
// to `message`. Always use this instead of reading Source.Message directly so
// callers behave consistently across heterogeneous pipelines.
func (d *OpenSearchLogDoc) EffectiveMessage() string {
	if d.Source.Message != "" {
		return d.Source.Message
	}
	return d.Source.Log
}

// NormalizeMessages copies the raw `log` field into `Message` for every hit
// whose `Message` is empty. Use it whenever a typed response is returned to a
// client that expects the canonical `message` key, so heterogeneous fluent-bit
// pipelines are transparent to consumers.
func (r *OpenSearchLogResponse) NormalizeMessages() {
	if r == nil {
		return
	}
	for i := range r.Hits.Hits {
		doc := &r.Hits.Hits[i]
		if doc.Source.Message == "" && doc.Source.Log != "" {
			doc.Source.Message = doc.Source.Log
		}
	}
}

type OpenSearchEventDoc struct {
	// unique document id
	Id     string `json:"_id"`
	Source struct {
		Timestamp          string `json:"@timestamp"`
		Reason             string `json:"reason,omitempty"`
		Type               string `json:"type,omitempty"`
		Message            string `json:"message,omitempty"`
		ReportingComponent string `json:"reportingComponent,omitempty"`
		InvolvedObject     struct {
			Kind      string `json:"kind"`
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"involvedObject"`
	} `json:"_source"`
}

type OpenSearchEventHits struct {
	Total struct {
		Value int `json:"value"`
	} `json:"total"`
	Hits []OpenSearchEventDoc `json:"hits"`
}

type OpenSearchEventResponse struct {
	// Query duration, in milliseconds
	Took int64 `json:"took,omitempty"`
	// Total number of returned documents
	Hits OpenSearchEventHits `json:"hits"`
}
