/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
)

func TestCheckDataplaneRequest(t *testing.T) {
	allowed := []struct{ method, path string }{
		{http.MethodGet, "/workloads"},
		{http.MethodGet, "/workloads/w1/instances"},
		{http.MethodGet, "/prometheus/api/v1/query"},
		{http.MethodPost, "/logs/search"},
		{http.MethodPost, "/prometheus/api/v1/query_range"},
		{http.MethodPost, "/prometheus/api/v1/label/job/values"},
	}
	for _, tc := range allowed {
		assert.NoError(t, checkDataplaneRequest(tc.method, tc.path), "%s %s", tc.method, tc.path)
	}
	refused := []struct{ method, path string }{
		{http.MethodGet, "/../../../../../../../api/v1/secrets"},
		{http.MethodGet, "/workloads/../../../api/v1/secrets"},
		{http.MethodGet, "/workloads/.."},
		{http.MethodGet, "/./workloads"},
		{http.MethodGet, "/workloads//w1"},
		{http.MethodGet, ""},
		{http.MethodPost, "/workloads"},
		{http.MethodPost, "/prometheus/api/v1/label/bad-name/values"},
		{http.MethodPost, "/prometheus/api/v1/../../../../api/v1/secrets"},
		{http.MethodPut, "/workloads"},
	}
	for _, tc := range refused {
		assert.Error(t, checkDataplaneRequest(tc.method, tc.path), "%s %s", tc.method, tc.path)
	}
}

func TestDataplaneErrorBodyPassesTheUpstreamBodyThrough(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	raw := []byte(`{"status":"error","errorType":"bad_data","error":"1:5: parse error: unexpected end of input"}`)
	data := dataplaneErrorBody(c, &dataplaneclient.Error{StatusCode: http.StatusUnprocessableEntity, Message: "rebuilt", Body: raw})
	assert.Equal(t, raw, data)
	assert.Equal(t, http.StatusUnprocessableEntity, c.Writer.Status())
}

func TestDataplaneErrorBodyWithoutAnUpstreamBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	data := dataplaneErrorBody(c, &dataplaneclient.Error{StatusCode: http.StatusBadGateway, Message: "no answer"})
	var out map[string]map[string]string
	require.NoError(t, json.Unmarshal(data, &out))
	assert.Equal(t, "no answer", out["error"]["message"])
	assert.Equal(t, http.StatusBadGateway, c.Writer.Status())
}

// A resumed workload keeps its id under a new uid, so a stop recorded on the current Workload
// fills only the row of that run, or a row that names no run.
func TestFillDataplaneStopsOnlyFillsTheRunOfTheRecord(t *testing.T) {
	workload := &v1.Workload{ObjectMeta: metav1.ObjectMeta{
		Name: "w1",
		UID:  types.UID("uid-new"),
		Annotations: map[string]string{
			v1.WorkloadStopReasonAnnotation: "manual",
			v1.WorkloadStoppedByAnnotation:  "user-1",
		},
	}}
	cli := fake.NewClientBuilder().WithScheme(getTestScheme()).WithObjects(workload).Build()
	h := &Handler{Client: cli}
	answer := []byte(`{"items":[` +
		`{"id":"w1","safe_uid":"uid-old","stop":null},` +
		`{"id":"w1","safe_uid":"uid-new","stop":null},` +
		`{"id":"w1","safe_uid":"","stop":null}]}`)

	var out struct {
		Items []struct {
			SafeUID string                `json:"safe_uid"`
			Stop    *dataplaneclient.Stop `json:"stop"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(h.fillDataplaneStops(context.Background(), answer, true), &out))
	require.Len(t, out.Items, 3)
	assert.Nil(t, out.Items[0].Stop, "the stop of another run")
	require.NotNil(t, out.Items[1].Stop)
	assert.Equal(t, "user:user-1", out.Items[1].Stop.Actor)
	require.NotNil(t, out.Items[2].Stop)
	assert.Equal(t, dataplaneclient.StopManual, out.Items[2].Stop.Kind)
}
