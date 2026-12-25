/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/lib/pq"
	testifyassert "github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/cicdlog"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"

	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	mockdb "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/mock"
	dbutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	commonsearch "github.com/AMD-AIG-AIMA/SAFE/common/pkg/opensearch"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/robustclient"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/slice"
)

func TestParseLogQuery(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name      string
		body      string
		beginTime time.Time
		endTime   time.Time
		validate  func(*testing.T, *view.ListLogRequest, error)
	}{
		{
			name: "basic query with all fields",
			body: `{
    "since": "2006-01-02T15:04:05.000Z",
	"until": "2006-01-03T15:04:05.000Z",
    "keywords": ["key1", "key2"],
				"nodeNames": "node1,node2"
			}`,
			beginTime: time.Time{},
			endTime:   time.Time{},
			validate: func(t *testing.T, query *view.ListLogRequest, err error) {
				assert.NoError(t, err)
				assert.Equal(t, 0, query.Offset)
				assert.Equal(t, view.DefaultQueryLimit, query.Limit)
				assert.False(t, query.SinceTime.IsZero())
				assert.False(t, query.UntilTime.IsZero())
				assert.Equal(t, float64(24), query.UntilTime.Sub(query.SinceTime).Hours())
				assert.True(t, slice.EqualIgnoreOrder(query.Keywords, []string{"key1", "key2"}))
				assert.Equal(t, "node1,node2", query.NodeNames)
				assert.Equal(t, dbclient.ASC, query.Order)
				assert.Equal(t, 0, query.DispatchCount)
			},
		},
		{
			name:      "empty body uses defaults",
			body:      `{}`,
			beginTime: time.Time{},
			endTime:   time.Time{},
			validate: func(t *testing.T, query *view.ListLogRequest, err error) {
				assert.NoError(t, err)
				assert.Equal(t, 0, query.Offset)
				assert.Equal(t, view.DefaultQueryLimit, query.Limit)
				assert.Equal(t, dbclient.ASC, query.Order)
			},
		},
		{
			name: "custom offset and limit",
			body: `{
				"offset": 50,
				"limit": 200
			}`,
			beginTime: time.Time{},
			endTime:   time.Time{},
			validate: func(t *testing.T, query *view.ListLogRequest, err error) {
				assert.NoError(t, err)
				assert.Equal(t, 50, query.Offset)
				assert.Equal(t, 200, query.Limit)
			},
		},
		{
			name: "descending order",
			body: `{
				"order": "desc"
			}`,
			beginTime: time.Time{},
			endTime:   time.Time{},
			validate: func(t *testing.T, query *view.ListLogRequest, err error) {
				assert.NoError(t, err)
				assert.Equal(t, dbclient.DESC, query.Order)
			},
		},
		{
			name: "ascending order",
			body: `{
				"order": "asc"
			}`,
			beginTime: time.Time{},
			endTime:   time.Time{},
			validate: func(t *testing.T, query *view.ListLogRequest, err error) {
				assert.NoError(t, err)
				assert.Equal(t, dbclient.ASC, query.Order)
			},
		},
		{
			name: "invalid order value",
			body: `{
				"order": "invalid"
			}`,
			beginTime: time.Time{},
			endTime:   time.Time{},
			validate: func(t *testing.T, query *view.ListLogRequest, err error) {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "order parameter only supports")
			},
		},
		{
			name: "negative offset",
			body: `{
				"offset": -1
			}`,
			beginTime: time.Time{},
			endTime:   time.Time{},
			validate: func(t *testing.T, query *view.ListLogRequest, err error) {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "invalid query offset or limit")
			},
		},
		{
			name: "negative limit",
			body: `{
				"limit": -1
			}`,
			beginTime: time.Time{},
			endTime:   time.Time{},
			validate: func(t *testing.T, query *view.ListLogRequest, err error) {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "invalid query offset or limit")
			},
		},
		{
			name: "offset exceeds max",
			body: `{
				"offset": 10001
			}`,
			beginTime: time.Time{},
			endTime:   time.Time{},
			validate: func(t *testing.T, query *view.ListLogRequest, err error) {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "maximum offset")
			},
		},
		{
			name: "limit adjusted when offset plus limit exceeds max",
			body: `{
				"offset": 9000,
				"limit": 2000
			}`,
			beginTime: time.Time{},
			endTime:   time.Time{},
			validate: func(t *testing.T, query *view.ListLogRequest, err error) {
				assert.NoError(t, err)
				assert.Equal(t, 9000, query.Offset)
				assert.Equal(t, commonsearch.MaxDocsPerQuery-9000, query.Limit)
			},
		},
		{
			name: "since time after until time",
			body: `{
				"since": "2006-01-03T15:04:05.000Z",
				"until": "2006-01-02T15:04:05.000Z"
			}`,
			beginTime: time.Time{},
			endTime:   time.Time{},
			validate: func(t *testing.T, query *view.ListLogRequest, err error) {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "since time is later than until time")
			},
		},
		{
			name: "with pod names filter",
			body: `{
				"podNames": "pod1,pod2,pod3"
			}`,
			beginTime: time.Time{},
			endTime:   time.Time{},
			validate: func(t *testing.T, query *view.ListLogRequest, err error) {
				assert.NoError(t, err)
				assert.Equal(t, "pod1,pod2,pod3", query.PodNames)
			},
		},
		{
			name: "with dispatch count",
			body: `{
				"dispatchCount": 5
			}`,
			beginTime: time.Time{},
			endTime:   time.Time{},
			validate: func(t *testing.T, query *view.ListLogRequest, err error) {
				assert.NoError(t, err)
				assert.Equal(t, 5, query.DispatchCount)
			},
		},
		{
			name:      "time constrained by beginTime parameter",
			body:      `{}`,
			beginTime: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
			endTime:   time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC),
			validate: func(t *testing.T, query *view.ListLogRequest, err error) {
				assert.NoError(t, err)
				assert.Equal(t, time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), query.SinceTime)
				assert.Equal(t, time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC), query.UntilTime)
			},
		},
		{
			name: "since time before beginTime is adjusted",
			body: `{
				"since": "2023-12-31T00:00:00.000Z"
			}`,
			beginTime: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
			endTime:   time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC),
			validate: func(t *testing.T, query *view.ListLogRequest, err error) {
				assert.NoError(t, err)
				assert.Equal(t, time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), query.SinceTime)
			},
		},
		{
			name: "until time after endTime is adjusted",
			body: `{
				"until": "2024-01-10T00:00:00.000Z"
			}`,
			beginTime: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
			endTime:   time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC),
			validate: func(t *testing.T, query *view.ListLogRequest, err error) {
				assert.NoError(t, err)
				assert.Equal(t, time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC), query.UntilTime)
			},
		},
		{
			name: "invalid since time format",
			body: `{
				"since": "invalid-time"
			}`,
			beginTime: time.Time{},
			endTime:   time.Time{},
			validate: func(t *testing.T, query *view.ListLogRequest, err error) {
				assert.Error(t, err)
			},
		},
		{
			name: "invalid until time format",
			body: `{
				"until": "invalid-time"
			}`,
			beginTime: time.Time{},
			endTime:   time.Time{},
			validate: func(t *testing.T, query *view.ListLogRequest, err error) {
				assert.Error(t, err)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rsp := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rsp)
			c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/workloads/test-workload/logs", strings.NewReader(tt.body))

			query, err := parseLogQuery(c.Request, tt.beginTime, tt.endTime)
			tt.validate(t, query, err)
		})
	}
}

func TestBuildSearchBody(t *testing.T) {
	baseTime := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name       string
		query      *view.ListLogRequest
		workloadId string
		validate   func(*testing.T, []byte)
	}{
		{
			name: "basic search body",
			query: &view.ListLogRequest{
				ListLogInput: view.ListLogInput{
					Offset: 0,
					Limit:  100,
					Order:  dbclient.ASC,
				},
				SinceTime: baseTime,
				UntilTime: baseTime.Add(time.Hour),
			},
			workloadId: "workload-001",
			validate: func(t *testing.T, body []byte) {
				var req commonsearch.OpenSearchRequest
				err := json.Unmarshal(body, &req)
				assert.NoError(t, err)
				assert.Equal(t, 0, req.From)
				assert.Equal(t, 100, req.Size)
				assert.NotEmpty(t, req.Sort)
			},
		},
		{
			name: "search with pagination",
			query: &view.ListLogRequest{
				ListLogInput: view.ListLogInput{
					Offset: 50,
					Limit:  200,
					Order:  dbclient.DESC,
				},
				SinceTime: baseTime,
				UntilTime: baseTime.Add(time.Hour),
			},
			workloadId: "workload-002",
			validate: func(t *testing.T, body []byte) {
				var req commonsearch.OpenSearchRequest
				err := json.Unmarshal(body, &req)
				assert.NoError(t, err)
				assert.Equal(t, 50, req.From)
				assert.Equal(t, 200, req.Size)
			},
		},
		{
			name: "search with filters",
			query: &view.ListLogRequest{
				ListLogInput: view.ListLogInput{
					Offset: 0,
					Limit:  100,
					Order:  dbclient.ASC,
				},
				SinceTime: baseTime,
				UntilTime: baseTime.Add(time.Hour),
				TermFilters: map[string]string{
					"app":         "test-app",
					"workload.id": "wl-001",
				},
			},
			workloadId: "workload-003",
			validate: func(t *testing.T, body []byte) {
				var req commonsearch.OpenSearchRequest
				err := json.Unmarshal(body, &req)
				assert.NoError(t, err)
				assert.NotEmpty(t, req.Query.Bool.Filter)
			},
		},
		{
			name: "search with pod names",
			query: &view.ListLogRequest{
				ListLogInput: view.ListLogInput{
					Offset:   0,
					Limit:    100,
					Order:    dbclient.ASC,
					PodNames: "pod1,pod2",
				},
				SinceTime: baseTime,
				UntilTime: baseTime.Add(time.Hour),
			},
			workloadId: "workload-004",
			validate: func(t *testing.T, body []byte) {
				var req commonsearch.OpenSearchRequest
				err := json.Unmarshal(body, &req)
				assert.NoError(t, err)
				assert.True(t, len(req.Query.Bool.Must) >= 2)
			},
		},
		{
			name: "search with node names",
			query: &view.ListLogRequest{
				ListLogInput: view.ListLogInput{
					Offset:    0,
					Limit:     100,
					Order:     dbclient.ASC,
					NodeNames: "node1,node2",
				},
				SinceTime: baseTime,
				UntilTime: baseTime.Add(time.Hour),
			},
			workloadId: "workload-005",
			validate: func(t *testing.T, body []byte) {
				var req commonsearch.OpenSearchRequest
				err := json.Unmarshal(body, &req)
				assert.NoError(t, err)
				assert.True(t, len(req.Query.Bool.Must) >= 2)
			},
		},
		{
			name: "search with single keyword",
			query: &view.ListLogRequest{
				ListLogInput: view.ListLogInput{
					Offset:   0,
					Limit:    100,
					Order:    dbclient.ASC,
					Keywords: []string{"error"},
				},
				SinceTime: baseTime,
				UntilTime: baseTime.Add(time.Hour),
			},
			workloadId: "workload-006",
			validate: func(t *testing.T, body []byte) {
				var req commonsearch.OpenSearchRequest
				err := json.Unmarshal(body, &req)
				assert.NoError(t, err)
				assert.True(t, len(req.Query.Bool.Must) >= 2)
			},
		},
		{
			name: "search with multi-word keyword",
			query: &view.ListLogRequest{
				ListLogInput: view.ListLogInput{
					Offset:   0,
					Limit:    100,
					Order:    dbclient.ASC,
					Keywords: []string{"connection timeout"},
				},
				SinceTime: baseTime,
				UntilTime: baseTime.Add(time.Hour),
			},
			workloadId: "workload-007",
			validate: func(t *testing.T, body []byte) {
				var req commonsearch.OpenSearchRequest
				err := json.Unmarshal(body, &req)
				assert.NoError(t, err)
				assert.True(t, len(req.Query.Bool.Must) >= 2)
			},
		},
		{
			name: "search without workload id",
			query: &view.ListLogRequest{
				ListLogInput: view.ListLogInput{
					Offset: 0,
					Limit:  100,
					Order:  dbclient.ASC,
				},
				SinceTime: baseTime,
				UntilTime: baseTime.Add(time.Hour),
			},
			workloadId: "",
			validate: func(t *testing.T, body []byte) {
				var req commonsearch.OpenSearchRequest
				err := json.Unmarshal(body, &req)
				assert.NoError(t, err)
				assert.NotContains(t, string(body), commonsearch.StreamField)
			},
		},
		{
			name: "cicd query",
			query: &view.ListLogRequest{
				ListLogInput: view.ListLogInput{
					Offset:   0,
					Limit:    100,
					Order:    dbclient.ASC,
					Keywords: []string{common.CICDScaleRunnerSetKind, "project1-dev", "primus-lm-cicd-jax-m42vb"},
				},
				SinceTime:     baseTime,
				UntilTime:     baseTime.Add(time.Hour),
				TermFilters:   map[string]string{"kubernetes.namespace_name": "arc-systems"},
				PrefixFilters: map[string]string{"kubernetes.pod_name": "gha-runner-scale-set-gha-rs-controller"},
			},
			workloadId: "",
			validate: func(t *testing.T, body []byte) {
				var req commonsearch.OpenSearchRequest
				err := json.Unmarshal(body, &req)
				assert.NoError(t, err)
				fmt.Println(string(body))
				assert.True(t, len(req.Query.Bool.Must) >= 4)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := buildSearchBody(tt.query, tt.workloadId)
			assert.NotEmpty(t, body)
			tt.validate(t, body)
		})
	}
}

func TestBuildFilter(t *testing.T) {
	tests := []struct {
		name       string
		query      *view.ListLogRequest
		wantFilter int
		wantMust   int
	}{
		{"no filters", &view.ListLogRequest{}, 0, 0},
		{"only label filters", &view.ListLogRequest{TermFilters: map[string]string{"app": "test"}}, 1, 0},
		{"with pod names", &view.ListLogRequest{ListLogInput: view.ListLogInput{PodNames: "pod1,pod2"}}, 0, 1},
		{"with node names (no pod names)", &view.ListLogRequest{ListLogInput: view.ListLogInput{NodeNames: "node1,node2"}}, 0, 1},
		{"pod names takes precedence over node names", &view.ListLogRequest{ListLogInput: view.ListLogInput{PodNames: "pod1", NodeNames: "node1"}}, 0, 1},
		{"combined label and pod filters", &view.ListLogRequest{ListLogInput: view.ListLogInput{PodNames: "pod1"}, TermFilters: map[string]string{"app": "test"}}, 1, 1},
		{"empty filters map", &view.ListLogRequest{TermFilters: map[string]string{}}, 0, 0},
		{"filter with empty key is skipped", &view.ListLogRequest{TermFilters: map[string]string{"": "value", "app": "test"}}, 1, 0},
		{"filter with empty value is skipped", &view.ListLogRequest{TermFilters: map[string]string{"key": "", "app": "test"}}, 1, 0},
		{"filter key with dots is converted", &view.ListLogRequest{TermFilters: map[string]string{"primus.safe.workload": "test"}}, 1, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &commonsearch.OpenSearchRequest{}
			cicdlog.BuildFilter(req, tt.query)
			assert.Len(t, req.Query.Bool.Filter, tt.wantFilter)
			assert.Len(t, req.Query.Bool.Must, tt.wantMust)
		})
	}
}

func TestBuildMultiTermsFilter(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		values  string
		wantLen int
	}{
		{
			name:    "single value",
			key:     "pod_name",
			values:  "pod1",
			wantLen: 1,
		},
		{
			name:    "multiple values",
			key:     "pod_name",
			values:  "pod1,pod2,pod3",
			wantLen: 1,
		},
		{
			name:    "empty values",
			key:     "pod_name",
			values:  "",
			wantLen: 0,
		},
		{
			name:    "host filter",
			key:     "host",
			values:  "node1,node2",
			wantLen: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &commonsearch.OpenSearchRequest{}
			req.Query.Bool.Must = []commonsearch.OpenSearchField{}
			cicdlog.BuildMultiTermsFilter(req, tt.key, tt.values)
			assert.Len(t, req.Query.Bool.Must, tt.wantLen)
		})
	}
}

func TestBuildKeywords(t *testing.T) {
	tests := []struct {
		name     string
		keywords []string
		wantLen  int
	}{
		{
			name:     "no keywords",
			keywords: []string{},
			wantLen:  0,
		},
		{
			name:     "single word keyword",
			keywords: []string{"error"},
			wantLen:  1,
		},
		{
			name:     "multiple single word keywords",
			keywords: []string{"error", "warning", "fatal"},
			wantLen:  3,
		},
		{
			name:     "multi-word keyword uses match_phrase with slop",
			keywords: []string{"connection timeout"},
			wantLen:  1,
		},
		{
			name:     "mixed keywords",
			keywords: []string{"error", "connection timeout", "fatal"},
			wantLen:  3,
		},
		{
			name:     "empty keyword is skipped",
			keywords: []string{"", "error"},
			wantLen:  1,
		},
		{
			name:     "whitespace only keyword is skipped",
			keywords: []string{"   ", "error"},
			wantLen:  1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &commonsearch.OpenSearchRequest{}
			query := &view.ListLogRequest{
				ListLogInput: view.ListLogInput{
					Keywords: tt.keywords,
				},
			}
			cicdlog.BuildKeywords(req, query)
			assert.Len(t, req.Query.Bool.Must, tt.wantLen)
		})
	}
}

func TestBuildOutput(t *testing.T) {
	tests := []struct {
		name         string
		workloadId   string
		podNames     string
		expectSource []string
	}{
		{
			name:       "with workload id includes stream field",
			workloadId: "workload-001",
			podNames:   "",
			expectSource: []string{
				commonsearch.TimeField,
				commonsearch.MessageField,
				"kubernetes.host",
				commonsearch.StreamField,
			},
		},
		{
			name:       "without workload id excludes stream field",
			workloadId: "",
			podNames:   "",
			expectSource: []string{
				commonsearch.TimeField,
				commonsearch.MessageField,
				"kubernetes.host",
				"kubernetes.pod_name",
			},
		},
		{
			name:       "single pod name excludes pod_name field",
			workloadId: "workload-001",
			podNames:   "pod1",
			expectSource: []string{
				commonsearch.TimeField,
				commonsearch.MessageField,
				"kubernetes.host",
				commonsearch.StreamField,
			},
		},
		{
			name:       "multiple pod names includes pod_name field",
			workloadId: "workload-001",
			podNames:   "pod1,pod2",
			expectSource: []string{
				commonsearch.TimeField,
				commonsearch.MessageField,
				"kubernetes.host",
				commonsearch.StreamField,
				"kubernetes.pod_name",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &commonsearch.OpenSearchRequest{}
			query := &view.ListLogRequest{
				ListLogInput: view.ListLogInput{
					PodNames: tt.podNames,
				},
				UseK8sLabel: true,
			}
			cicdlog.BuildOutput(req, query, tt.workloadId)
			for _, expected := range tt.expectSource {
				assert.Contains(t, req.Source, expected)
			}
		})
	}
}

func TestNormalize(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "lowercase conversion",
			input:    "ERROR",
			expected: "error",
		},
		{
			name:     "punctuation preserved",
			input:    ",error",
			expected: ",error",
		},
		{
			name:     "trailing period preserved",
			input:    "error.",
			expected: "error.",
		},
		{
			name:     "question mark preserved",
			input:    "error?",
			expected: "error?",
		},
		{
			name:     "exclamation preserved",
			input:    "error!",
			expected: "error!",
		},
		{
			name:     "semicolon preserved",
			input:    "error;",
			expected: "error;",
		},
		{
			name:     "colon preserved",
			input:    "error:",
			expected: "error:",
		},
		{
			name:     "slash preserved",
			input:    "/error/",
			expected: "/error/",
		},
		{
			name:     "mixed case and punctuation",
			input:    ",ERROR!",
			expected: ",error!",
		},
		{
			name:     "no changes needed",
			input:    "error",
			expected: "error",
		},
		{
			name:     "empty string",
			input:    "",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := cicdlog.Normalize(tt.input)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestAddContextDoc(t *testing.T) {
	tests := []struct {
		name      string
		query     view.ListContextLogRequest
		response  *commonsearch.OpenSearchLogResponse
		isAsc     bool
		wantErr   bool
		wantCount int
	}{
		{
			name: "doc id not found",
			query: view.ListContextLogRequest{
				DocId: "non-existent",
				Limit: 3,
			},
			response: &commonsearch.OpenSearchLogResponse{
				Hits: commonsearch.OpenSearchLogHits{
					Hits: []commonsearch.OpenSearchLogDoc{
						{Id: "doc-001", Source: struct {
							Timestamp  string `json:"@timestamp"`
							Stream     string `json:"stream,omitempty"`
							Message    string `json:"message,omitempty"`
							Log        string `json:"log,omitempty"`
							Line       int    `json:"line,omitempty"`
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
						}{Message: "message 1"}},
					},
				},
			},
			isAsc:     true,
			wantErr:   true,
			wantCount: 0,
		},
		{
			name: "skip empty messages",
			query: view.ListContextLogRequest{
				DocId: "doc-001",
				Limit: 5,
			},
			response: &commonsearch.OpenSearchLogResponse{
				Hits: commonsearch.OpenSearchLogHits{
					Hits: []commonsearch.OpenSearchLogDoc{
						{Id: "doc-001", Source: struct {
							Timestamp  string `json:"@timestamp"`
							Stream     string `json:"stream,omitempty"`
							Message    string `json:"message,omitempty"`
							Log        string `json:"log,omitempty"`
							Line       int    `json:"line,omitempty"`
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
						}{Message: "message 1"}},
						{Id: "doc-002", Source: struct {
							Timestamp  string `json:"@timestamp"`
							Stream     string `json:"stream,omitempty"`
							Message    string `json:"message,omitempty"`
							Log        string `json:"log,omitempty"`
							Line       int    `json:"line,omitempty"`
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
						}{Message: ""}},
						{Id: "doc-003", Source: struct {
							Timestamp  string `json:"@timestamp"`
							Stream     string `json:"stream,omitempty"`
							Message    string `json:"message,omitempty"`
							Log        string `json:"log,omitempty"`
							Line       int    `json:"line,omitempty"`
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
						}{Message: "message 3"}},
					},
				},
			},
			isAsc:     true,
			wantErr:   false,
			wantCount: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := &commonsearch.OpenSearchLogResponse{}
			err := addContextDoc(result, tt.query, tt.response, tt.isAsc)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.wantCount, len(result.Hits.Hits))
				assert.Equal(t, tt.wantCount, result.Hits.Total.Value)
				// Check line numbers are set correctly
				for i, hit := range result.Hits.Hits {
					if tt.isAsc {
						assert.Equal(t, i+1, hit.Source.Line)
					} else {
						assert.Equal(t, -(i + 1), hit.Source.Line)
					}
				}
			}
		})
	}
}

// --- merged from log_download_test.go ---

// withS3 enables both OpenSearch and S3 for the duration of the test.
func withS3(t *testing.T) {
	t.Helper()
	commonconfig.SetValue("opensearch.enable", "true")
	commonconfig.SetValue("s3.enable", "true")
	t.Cleanup(func() {
		commonconfig.SetValue("opensearch.enable", "false")
		commonconfig.SetValue("s3.enable", "false")
	})
}

func succeededDumpLogJob(name, endpoint string) *v1.OpsJob {
	job := &v1.OpsJob{ObjectMeta: metav1.ObjectMeta{Name: name}}
	job.Status.Phase = v1.OpsJobSucceeded
	job.Status.Outputs = []v1.Parameter{{Name: v1.ParameterEndpoint, Value: endpoint}}
	return job
}

func TestCreateDumpLogJobInternal(t *testing.T) {
	wl := newWorkloadForLog("wl-1", "c1", "ws-1")
	h, user := newAdminHandlerWithObjects(wl)

	job, err := h.createDumpLogJobInternal(context.Background(), wl, user, &view.DownloadWorkloadLogRequest{TimeoutSecond: 60})
	testifyassert.NoError(t, err)
	testifyassert.Contains(t, job.Name, "down-")

	// Idempotent: second call returns the existing job.
	job2, err := h.createDumpLogJobInternal(context.Background(), wl, user, &view.DownloadWorkloadLogRequest{TimeoutSecond: 60})
	testifyassert.NoError(t, err)
	assert.Equal(t, job.Name, job2.Name)
}

// The job of another workload is never taken for the workload's own, whose logs its endpoint would give away: long ids
// that differ only at the end have jobs of their own.
func TestDumpLogJobIsOfTheWorkload(t *testing.T) {
	long := strings.Repeat("a", 57)
	first, second := newWorkloadForLog(long+"-bcdfg", "c1", "ws-1"), newWorkloadForLog(long+"-bzzzz", "c1", "ws-1")
	h, user := newAdminHandlerWithObjects(first, second)
	req := &view.DownloadWorkloadLogRequest{TimeoutSecond: 60}
	names := map[string]bool{}
	for _, w := range []*v1.Workload{first, second, first} {
		job, err := h.createDumpLogJobInternal(t.Context(), w, user, req)
		testifyassert.NoError(t, err)
		testifyassert.LessOrEqual(t, len(job.Name), 63)
		testifyassert.Equal(t, w.Name, job.GetParameter(v1.ParameterWorkload).Value)
		names[job.Name] = true
	}
	testifyassert.Len(t, names, 2)
	// A workload created again under the id of a deleted one, which may have been another user's, has another job.
	again := first.DeepCopy()
	again.CreationTimestamp = metav1.NewTime(time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC))
	elsewhere := first.DeepCopy()
	elsewhere.Spec.Workspace = "ws-2"
	for _, w := range []*v1.Workload{again, elsewhere} {
		job, err := h.createDumpLogJobInternal(t.Context(), w, user, req)
		testifyassert.NoError(t, err)
		testifyassert.False(t, names[job.Name], job.Name)
	}
}

func TestWaitForDumpLogJobCompletion(t *testing.T) {
	// Succeeded -> returns endpoint URL immediately.
	h, _ := newAdminHandlerWithObjects(succeededDumpLogJob("job-ok", "https://s3/log.tar.gz"))
	url, err := h.waitForDumpLogJobCompletion(context.Background(), "job-ok", 60)
	testifyassert.NoError(t, err)
	assert.Equal(t, "https://s3/log.tar.gz", url)

	// Failed -> error.
	failed := &v1.OpsJob{ObjectMeta: metav1.ObjectMeta{Name: "job-fail"}}
	failed.Status.Phase = v1.OpsJobFailed
	failed.Status.Conditions = []metav1.Condition{{Status: metav1.ConditionFalse, Message: "boom"}}
	h2, _ := newAdminHandlerWithObjects(failed)
	_, err = h2.waitForDumpLogJobCompletion(context.Background(), "job-fail", 60)
	testifyassert.Error(t, err)

	// Timeout (deadline already passed) -> error, no real sleeping.
	h3, _ := newAdminHandlerWithObjects()
	_, err = h3.waitForDumpLogJobCompletion(context.Background(), "missing", 0)
	testifyassert.Error(t, err)
}

// An ops job of the name that dumps another workload is not taken for the workload's.
func TestDumpLogJobOfAnotherWorkloadIsRefused(t *testing.T) {
	w := newWorkloadForLog("wl-1", "c1", "ws-1")
	other := &v1.OpsJob{ObjectMeta: metav1.ObjectMeta{Name: dumpLogJobId(w)}, Spec: v1.OpsJobSpec{Type: v1.OpsJobDumpLogType,
		Inputs: []v1.Parameter{{Name: v1.ParameterWorkload, Value: dumpLogJobId(w)}}}}
	h, user := newAdminHandlerWithObjects(w, other)
	_, err := h.createDumpLogJobInternal(t.Context(), w, user, &view.DownloadWorkloadLogRequest{TimeoutSecond: 60})
	testifyassert.Error(t, err)
}

// A workload created again under the id of a deleted one keeps the creation time of its record, and has a dump job of its
// own.
func TestDumpLogJobIdOfAWorkloadCreatedAgain(t *testing.T) {
	commonconfig.SetValue("db.enable", "true")
	t.Cleanup(func() { commonconfig.UnsetValue("db.enable") })
	uid := ""
	db := mockdb.NewMockInterface(gomock.NewController(t))
	db.EXPECT().GetWorkload(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, id string) (*dbclient.Workload, error) {
		return &dbclient.Workload{WorkloadId: id, Workspace: "ws-1", WorkloadUId: sql.NullString{String: uid, Valid: uid != ""},
			CreationTime: pq.NullTime{Time: time.Unix(1700000000, 0), Valid: true}}, nil
	}).AnyTimes()
	h := &Handler{dbClient: db}
	seen := map[string]string{}
	for _, uid = range []string{"", "first", "second"} {
		w, err := h.getWorkloadForAuth(t.Context(), "wl-1")
		assert.NoError(t, err)
		id := dumpLogJobId(w)
		assert.Equal(t, id, dumpLogJobId(w))
		assert.NotContains(t, seen, id, "UID %q", uid)
		seen[id] = uid
	}
}

func TestDownloadWorkloadLogHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("s3 disabled", func(t *testing.T) {
		commonconfig.SetValue("opensearch.enable", "true")
		t.Cleanup(func() { commonconfig.SetValue("opensearch.enable", "false") })
		h, user := newAdminHandlerWithObjects(newWorkloadForLog("wl-1", "c1", "ws-1"))
		rsp := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rsp)
		c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{}`)))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set(common.UserId, user.Name)
		c.Set(common.Name, "wl-1")
		_, err := h.downloadWorkloadLog(c)
		testifyassert.Error(t, err)
	})

	t.Run("success with pre-seeded succeeded job", func(t *testing.T) {
		withS3(t)
		wl := newWorkloadForLog("wl-1", "c1", "ws-1")
		// Pre-seed the dump-log job so createDumpLogJobInternal returns it and
		// waitForDumpLogJobCompletion immediately reads the endpoint output.
		dumpJob := succeededDumpLogJob(dumpLogJobId(wl), "https://s3/wl-1.tar.gz")
		dumpJob.Spec = v1.OpsJobSpec{Type: v1.OpsJobDumpLogType, Inputs: []v1.Parameter{{Name: v1.ParameterWorkload, Value: wl.Name}}}
		h, user := newAdminHandlerWithObjects(wl, dumpJob)

		rsp := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rsp)
		c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{"timeoutSecond":60}`)))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set(common.UserId, user.Name)
		c.Set(common.Name, "wl-1")
		resp, err := h.downloadWorkloadLog(c)
		testifyassert.NoError(t, err)
		assert.Equal(t, "https://s3/wl-1.tar.gz", resp.DownloadURL)
	})
}

// --- merged from log_handlers_test.go ---

// withOpenSearch enables OpenSearch and registers a stub client for the given
// cluster that returns the provided canned `_search` response body.
func withOpenSearch(t *testing.T, clusterId string, respBody string) {
	t.Helper()
	commonconfig.SetValue("opensearch.enable", "true")
	sc := commonsearch.NewTestSearchClient(
		func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
			return []byte(respBody), nil
		},
	)
	cleanup := commonsearch.RegisterClientForTest(clusterId, sc)
	t.Cleanup(func() {
		cleanup()
		commonconfig.SetValue("opensearch.enable", "false")
	})
}

const emptyHits = `{"hits":{"total":{"value":0},"hits":[]}}`

func newWorkloadForLog(name, cluster, workspace string) *v1.Workload {
	wl := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{v1.ClusterIdLabel: cluster},
		},
		Spec: v1.WorkloadSpec{Workspace: workspace},
	}
	return wl
}

func TestGetWorkloadLogHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("opensearch disabled", func(t *testing.T) {
		h, user := newAdminHandlerWithObjects(newWorkloadForLog("wl-1", "c1", "ws-1"))
		rsp := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rsp)
		c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{}`)))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set(common.UserId, user.Name)
		c.Set(common.Name, "wl-1")
		h.GetWorkloadLog(c)
		testifyassert.NotEqual(t, http.StatusOK, rsp.Code)
	})

	t.Run("success", func(t *testing.T) {
		withOpenSearch(t, "c1", emptyHits)
		h, user := newAdminHandlerWithObjects(newWorkloadForLog("wl-1", "c1", "ws-1"))
		rsp := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rsp)
		c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{}`)))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set(common.UserId, user.Name)
		c.Set(common.Name, "wl-1")
		h.GetWorkloadLog(c)
		assert.Equal(t, http.StatusOK, rsp.Code)
	})
}

// A cluster read through its dataplane-api answers a failed search as the data plane being busy or unavailable, so
// the console does not take it for an empty log; dataplane-api's refusal of the request is a bad request.
func TestWorkloadLogsThroughTheDataplane(t *testing.T) {
	gin.SetMode(gin.TestMode)
	commonconfig.SetValue("opensearch.enable", "true")
	defer commonconfig.SetValue("opensearch.enable", "false")
	var searchErr error
	sc := commonsearch.NewTestDataplaneSearchClient(func(context.Context, dataplaneclient.LogSearchRequest) (*dataplaneclient.LogSearchResponse, error) {
		if searchErr != nil {
			return nil, searchErr
		}
		return &dataplaneclient.LogSearchResponse{Result: json.RawMessage(emptyHits)}, nil
	})
	defer commonsearch.RegisterClientForTest("c1", sc)()
	cicd := newWorkloadForLog("wl-cicd", "c1", "ws-1")
	cicd.Spec.GroupVersionKind = v1.GroupVersionKind{Kind: common.CICDScaleRunnerSetKind}
	h, user := newAdminHandlerWithObjects(newWorkloadForLog("wl-1", "c1", "ws-1"), cicd)
	callAs := func(handler gin.HandlerFunc, workload string) *httptest.ResponseRecorder {
		rsp := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rsp)
		c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{"since":"2026-12-20T00:00:00.000Z"}`)))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set(common.UserId, user.Name)
		c.Set(common.Name, workload)
		c.Params = gin.Params{{Key: view.DocId, Value: "doc-1"}}
		handler(c)
		return rsp
	}
	type route struct {
		handler  gin.HandlerFunc
		workload string
	}
	handlers := map[string]route{"logs": {h.GetWorkloadLog, "wl-1"}, "events": {h.GetWorkloadEvent, "wl-1"},
		"context": {h.GetWorkloadLogContext, "wl-1"}, "cicd": {h.GetCICDArcLog, "wl-cicd"}}
	assert.Equal(t, http.StatusOK, callAs(h.GetWorkloadLog, "wl-1").Code)
	assert.Equal(t, http.StatusOK, callAs(h.GetCICDArcLog, "wl-cicd").Code)

	for name, tc := range map[string]struct {
		err    error
		status int
		body   map[string]any
	}{
		"busy": {&dataplaneclient.Error{StatusCode: http.StatusTooManyRequests, RetryAfter: 2 * time.Second}, http.StatusTooManyRequests,
			map[string]any{"errorCode": "Primus.00053", "retryAfter": 2.0}},
		"store down": {&dataplaneclient.Error{StatusCode: http.StatusServiceUnavailable, Code: "store_unavailable", Store: "opensearch"},
			http.StatusServiceUnavailable, map[string]any{"errorCode": "Primus.00052", "store": "opensearch"}},
		"no dataplane-api": {&dataplaneclient.Error{StatusCode: http.StatusNotFound, Message: `services "dataplane-api" not found`},
			http.StatusServiceUnavailable, map[string]any{"errorCode": "Primus.00052", "store": "dataplane-api"}},
		"refused": {&dataplaneclient.Error{StatusCode: http.StatusBadRequest, Code: "invalid_argument", Message: "bad sort"},
			http.StatusBadRequest, nil},
		// A dataplane-api older than the log search, before and since unknown routes have a code of their own.
		"no route, old": {&dataplaneclient.Error{StatusCode: http.StatusNotFound, Code: "not_found", Message: "no route POST /dataplane/v1/logs/search"},
			http.StatusServiceUnavailable, map[string]any{"errorCode": "Primus.00052", "store": "dataplane-api"}},
		"no route": {&dataplaneclient.Error{StatusCode: http.StatusNotFound, Code: "no_route", Message: "no route POST /dataplane/v1/logs/search"},
			http.StatusServiceUnavailable, map[string]any{"errorCode": "Primus.00052", "store": "dataplane-api"}},
		"unreachable": {errors.New("Post https://10.0.0.1:6443/api/v1/namespaces/primus-robust/services/dataplane-api:http/proxy: connection refused"),
			http.StatusServiceUnavailable, map[string]any{"errorCode": "Primus.00052", "store": "dataplane-api",
				"errorMessage": "the data plane of cluster c1 cannot be read now"}},
		"cancelled": {fmt.Errorf("search: %w", context.Canceled), 499, nil},
	} {
		searchErr = tc.err
		for which, r := range handlers {
			rsp := callAs(r.handler, r.workload)
			testifyassert.Equal(t, tc.status, rsp.Code, "%s %s %s", name, which, rsp.Body.String())
			testifyassert.NotContains(t, rsp.Body.String(), "10.0.0.1", "%s %s", name, which)
			var body map[string]any
			testifyassert.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &body))
			for k, v := range tc.body {
				testifyassert.Equal(t, v, body[k], "%s %s %s", name, which, k)
			}
		}
	}
}

// A cluster searched through robust-api keeps its errors as they were; one whose dataplane-api no client reaches is
// answered 503 Primus.00052 with store dataplane-api, as Post Train answers it, on the workload and the CI/CD log
// routes, once robust discovery has synced; before that it keeps the 500, as it may still get a robust-api address.
func TestWorkloadLogsThroughRobustAndWithoutAClient(t *testing.T) {
	gin.SetMode(gin.TestMode)
	commonconfig.SetValue("opensearch.enable", "true")
	defer commonconfig.SetValue("opensearch.enable", "false")
	robust := commonsearch.NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
		return nil, &dataplaneclient.Error{StatusCode: http.StatusServiceUnavailable, Code: "store_unavailable", Store: "opensearch"}
	})
	defer commonsearch.RegisterClientForTest("c1", robust)()
	cicd := newWorkloadForLog("wl-cicd", "c-none", "ws-1")
	cicd.Spec.GroupVersionKind = v1.GroupVersionKind{Kind: common.CICDScaleRunnerSetKind}
	h, user := newAdminHandlerWithObjects(newWorkloadForLog("wl-1", "c1", "ws-1"), newWorkloadForLog("wl-2", "c-none", "ws-1"), cicd)
	call := func(handler gin.HandlerFunc, workload string) (*httptest.ResponseRecorder, map[string]any) {
		rsp := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rsp)
		c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{"since":"2026-12-20T00:00:00.000Z"}`)))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set(common.UserId, user.Name)
		c.Set(common.Name, workload)
		handler(c)
		var body map[string]any
		testifyassert.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &body))
		return rsp, body
	}
	rsp, body := call(h.GetWorkloadLog, "wl-1")
	testifyassert.NotEqual(t, http.StatusServiceUnavailable, rsp.Code, rsp.Body.String())
	testifyassert.NotEqual(t, "Primus.00052", body["errorCode"], "robust-api's errors are not mapped")

	for name, handler := range map[string]gin.HandlerFunc{"wl-2": h.GetWorkloadLog, "wl-cicd": h.GetCICDArcLog} {
		rsp, body = call(handler, name)
		testifyassert.Equal(t, http.StatusServiceUnavailable, rsp.Code, "%s %s", name, rsp.Body.String())
		testifyassert.Equal(t, []any{"Primus.00052", "dataplane-api"}, []any{body["errorCode"], body["store"]}, name)
	}

	rc := robustclient.NewClient(robustclient.DefaultClientConfig())
	commonsearch.InitRobustClient(rc)
	defer commonsearch.InitRobustClient(nil)
	for name, handler := range map[string]gin.HandlerFunc{"wl-2": h.GetWorkloadLog, "wl-cicd": h.GetCICDArcLog} {
		rsp, body = call(handler, name)
		testifyassert.Equal(t, http.StatusInternalServerError, rsp.Code, "%s before discovery has synced: %s", name, rsp.Body.String())
		testifyassert.NotEqual(t, "Primus.00052", body["errorCode"], name)
	}
	rc.MarkSynced()
	rsp, _ = call(h.GetWorkloadLog, "wl-2")
	testifyassert.Equal(t, http.StatusServiceUnavailable, rsp.Code, "once discovery has synced")
}

func TestGetServiceLogHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withOpenSearch(t, "", emptyHits)
	h, user := newAdminHandlerWithObjects()

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{}`)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "my-svc")
	h.GetServiceLog(c)
	assert.Equal(t, http.StatusOK, rsp.Code)
}

func TestGetWorkloadEventHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withOpenSearch(t, "c1", emptyHits)
	h, user := newAdminHandlerWithObjects(newWorkloadForLog("wl-1", "c1", "ws-1"))

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{}`)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "wl-1")
	h.GetWorkloadEvent(c)
	assert.Equal(t, http.StatusOK, rsp.Code)
}

func TestGetCICDArcLogHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withOpenSearch(t, "c1", emptyHits)

	wl := newWorkloadForLog("wl-cicd", "c1", "ws-1")
	wl.Spec.GroupVersionKind = v1.GroupVersionKind{Kind: common.CICDScaleRunnerSetKind}
	h, user := newAdminHandlerWithObjects(wl)

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{}`)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "wl-cicd")
	h.GetCICDArcLog(c)
	assert.Equal(t, http.StatusOK, rsp.Code)
}

func TestGetWorkloadLogContextHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// Stub returns a hit matching the requested docId so addContextDoc succeeds.
	respWithDoc := `{"hits":{"total":{"value":1},"hits":[{"_id":"doc-1","_source":{"message":"hello"}}]}}`
	withOpenSearch(t, "c1", respWithDoc)
	h, user := newAdminHandlerWithObjects(newWorkloadForLog("wl-1", "c1", "ws-1"))

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	// parseContextQuery needs a `since` field and a docId path param.
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{"since":"2025-01-01T00:00:00.000Z"}`)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "wl-1")
	c.Params = gin.Params{{Key: "docId", Value: "doc-1"}}
	h.GetWorkloadLogContext(c)
	assert.Equal(t, http.StatusOK, rsp.Code)
}

func TestGetAndAuthWorkload(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h, user := newAdminHandlerWithObjects(newWorkloadForLog("wl-1", "c1", "ws-1"))

	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "wl-1")
	wl, err := h.getAndAuthWorkload(c)
	testifyassert.NoError(t, err)
	assert.Equal(t, "wl-1", wl.Name)

	// Empty name -> bad request.
	rsp2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(rsp2)
	c2.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c2.Set(common.UserId, user.Name)
	_, err = h.getAndAuthWorkload(c2)
	testifyassert.Error(t, err)
}

// --- merged from log_helpers_test.go ---

func TestBuildSingleTermFilter(t *testing.T) {
	// Plain term filter.
	req := &commonsearch.OpenSearchRequest{}
	cicdlog.BuildSingleTermFilter(req, map[string]string{"app": "svc"}, false, false)
	testifyassert.Len(t, req.Query.Bool.Filter, 1)

	// k8s label + prefix match.
	req2 := &commonsearch.OpenSearchRequest{}
	cicdlog.BuildSingleTermFilter(req2, map[string]string{"my.label": "v"}, true, true)
	testifyassert.Len(t, req2.Query.Bool.Filter, 1)

	// Empty key/value is skipped.
	req3 := &commonsearch.OpenSearchRequest{}
	cicdlog.BuildSingleTermFilter(req3, map[string]string{"": "v", "k": ""}, false, false)
	testifyassert.Empty(t, req3.Query.Bool.Filter)
}

func TestKeywordMatchAnyField(t *testing.T) {
	field := cicdlog.KeywordMatchAnyField("error", 0)
	testifyassert.Contains(t, field, "bool")
}

func TestGetLogQueryStartTime(t *testing.T) {
	created := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	wl := &v1.Workload{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(created)}}

	// No start time -> creation time.
	assert.Equal(t, created, getLogQueryStartTime(wl))

	// Start time set later -> start - 1h.
	start := created.Add(3 * time.Hour)
	wl.Status.StartTime = &metav1.Time{Time: start}
	assert.Equal(t, start.Add(-time.Hour), getLogQueryStartTime(wl))

	// Dispatched before it started -> earliest dispatch - 1h, not earlier than the creation.
	dispatched := created.Add(90 * time.Minute)
	wl.Status.Conditions = []metav1.Condition{
		{Type: string(v1.AdminDispatched), Reason: "run_2_times", LastTransitionTime: metav1.NewTime(start)},
		{Type: string(v1.AdminDispatched), Reason: "run_1_times", LastTransitionTime: metav1.NewTime(dispatched)},
	}
	assert.Equal(t, dispatched.Add(-time.Hour), getLogQueryStartTime(wl))
	wl.Status.Conditions[1].LastTransitionTime = metav1.NewTime(created.Add(time.Minute))
	assert.Equal(t, created, getLogQueryStartTime(wl))

	// The condition of the first dispatch is no longer kept -> creation time.
	wl.Status.Conditions = []metav1.Condition{
		{Type: string(v1.AdminDispatched), Reason: "run_3_times", LastTransitionTime: metav1.NewTime(start.Add(2 * time.Hour))},
		{Type: string(v1.AdminDispatched), Reason: "run_2_times", LastTransitionTime: metav1.NewTime(start)},
	}
	assert.Equal(t, created, getLogQueryStartTime(wl))
}

// A workload read from the database carries its conditions, so its log queries are bounded
// by its first dispatch.
func TestGetLogQueryStartTimeOfDBWorkload(t *testing.T) {
	commonconfig.SetValue("db.enable", "true")
	t.Cleanup(func() { commonconfig.SetValue("db.enable", "") })

	created := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	dispatched := created.Add(90 * time.Minute)
	conditions, err := json.Marshal([]metav1.Condition{
		{Type: string(v1.AdminDispatched), Reason: "run_1_times", LastTransitionTime: metav1.NewTime(dispatched)},
	})
	testifyassert.NoError(t, err)
	h, _ := newAdminHandlerWithObjects()
	mockDB := mockdb.NewMockInterface(gomock.NewController(t))
	mockDB.EXPECT().GetWorkload(gomock.Any(), "wl-db").Return(&dbclient.Workload{
		WorkloadId:   "wl-db",
		Workspace:    "ws",
		Cluster:      "c1",
		GVK:          `{"kind":"Deployment"}`,
		CreationTime: dbutils.NullTime(created),
		StartTime:    dbutils.NullTime(created.Add(5 * time.Hour)),
		Conditions:   dbutils.NullString(string(conditions)),
	}, nil)
	h.dbClient = mockDB

	wl, err := h.getWorkloadForAuth(context.Background(), "wl-db")
	testifyassert.NoError(t, err)
	testifyassert.True(t, dispatched.Add(-time.Hour).Equal(getLogQueryStartTime(wl)))
}

// newLogCtx builds a gin context with an empty JSON body for log query parsing.
func newLogCtx() *gin.Context {
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{}`)))
	c.Request.Header.Set("Content-Type", "application/json")
	return c
}

func TestParseWorkloadLogQuery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	wl := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "wl-1"}}
	c := newLogCtx()
	q, err := parseWorkloadLogQuery(c, wl)
	testifyassert.NoError(t, err)
	testifyassert.True(t, q.UseK8sLabel)
	assert.Equal(t, "wl-1", q.TermFilters[v1.WorkloadIdLabel])
}

func TestParseServiceLogQuery(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Missing name -> bad request.
	c0 := newLogCtx()
	_, err := parseServiceLogQuery(c0)
	testifyassert.Error(t, err)

	// With name set.
	c := newLogCtx()
	c.Set(common.Name, "my-svc")
	q, err := parseServiceLogQuery(c)
	testifyassert.NoError(t, err)
	assert.Equal(t, "my-svc", q.TermFilters["app"])
}

func TestParseEventLogQuery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	wl := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "wl-1"},
		Spec:       v1.WorkloadSpec{Workspace: "ws-1"},
	}
	c := newLogCtx()
	q, err := parseEventLogQuery(c, wl)
	testifyassert.NoError(t, err)
	testifyassert.True(t, q.DisableOutput)
	assert.Equal(t, "ws-1", q.TermFilters["involvedObject.namespace"])
	assert.Equal(t, "wl-1", q.PrefixFilters["involvedObject.name"])
}
