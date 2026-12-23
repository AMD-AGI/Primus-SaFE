/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"k8s.io/klog/v2"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
)

// The routes that write a secret keep its parameters out of the audit record: a general secret
// holds its values under names of the user's choice.
func TestSecretWriteRoutes_AuditWithoutTheParameters(t *testing.T) {
	guardEngine(t, false) // sets up the authentication of the real routes
	cli := sharedGuardCluster(t)
	var redacted any
	e := gin.New()
	e.Use(func(c *gin.Context) {
		c.Next()
		redacted, _ = c.Get("audit-redact-fields")
	})
	InitCustomRouters(e, &Handler{Client: cli, accessController: &authority.AccessController{Client: cli}})

	for _, r := range []guardRequest{
		{method: http.MethodPost, path: "/api/v1/secrets", body: `{}`, bearer: "idp-admin"},
		{method: http.MethodPatch, path: "/api/v1/secrets/s1", body: `[]`, bearer: "idp-admin"},
	} {
		redacted = nil
		w := r.serve(e)
		require.Equal(t, http.StatusBadRequest, w.Code, "%s must reach the handler: %s", r.method, w.Body.String())
		require.Equal(t, []string{"params"}, redacted, "%s %s", r.method, r.path)
	}
}

// A secret patch that cannot be parsed is refused without its body in the log.
func TestPatchSecret_MalformedBodyIsNotLogged(t *testing.T) {
	gin.SetMode(gin.TestMode)
	state := klog.CaptureState()
	defer state.Restore()
	var captured bytes.Buffer
	klog.LogToStderr(false)
	klog.SetOutput(&captured)

	h, user := newSecretHandlerWithCtrlSecrets(seedGeneralSecret("s1"))
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodPatch, "/", strings.NewReader(`{"params":{"config":"VkFMVUU="}}`))
	c.Set(common.UserId, user.Name)
	c.Set(common.Name, "s1")
	h.PatchSecret(c)
	klog.Flush()
	require.Equal(t, http.StatusBadRequest, rsp.Code)
	require.Contains(t, captured.String(), "failed to parse request")
	require.NotContains(t, captured.String(), "VkFMVUU=")
}

// The API keys an evaluation job carries among its inputs are neither returned nor logged.
func TestOpsJobInputs_KeepCredentialsOut(t *testing.T) {
	const key = "sk-VALUE"
	resp := cvtToGetOpsJobResponse(&dbclient.OpsJob{
		JobId:  "eval-1",
		Type:   string(v1.OpsJobEvaluationType),
		Inputs: []byte("[" + v1.ParameterModelName + ":m1," + v1.ParameterModelApiKey + ":" + key + "," + v1.ParameterJudgeApiKey + ":" + key + "]"),
	})
	want := []v1.Parameter{{Name: v1.ParameterModelName, Value: "m1"}, {Name: v1.ParameterModelApiKey, Value: "[REDACTED]"},
		{Name: v1.ParameterJudgeApiKey, Value: "[REDACTED]"}}
	require.Equal(t, want, resp.Inputs)

	inputs := []v1.Parameter{{Name: v1.ParameterModelApiKey, Value: key}}
	require.Equal(t, "[REDACTED]", withoutCredentials(inputs)[0].Value)
	require.Equal(t, key, inputs[0].Value, "the job itself keeps the key")
}

// A batch request that names nothing is refused.
func TestBatchRequests_RefuseAnEmptyList(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h, user := newAdminHandlerWithObjects()
	for name, tc := range map[string]struct {
		body string
		call func(c *gin.Context)
	}{
		"delete nodes":     {`{"nodeIds":[]}`, h.DeleteNodes},
		"delete workloads": {`{"workloadIds":[]}`, h.DeleteWorkloads},
		"stop workloads":   {`{}`, h.StopWorkloads},
	} {
		rsp := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rsp)
		c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
		c.Set(common.UserId, user.Name)
		require.NotPanics(t, func() { tc.call(c) }, name)
		require.Equal(t, http.StatusBadRequest, rsp.Code, "%s: %s", name, rsp.Body.String())
	}
}
