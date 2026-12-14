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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

func TestTheDebugAgentLimitIsPerUserAndCluster(t *testing.T) {
	l := &dataplaneLimiter{buckets: map[string]*rate.Limiter{}}
	now := time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		assert.Zero(t, l.reserve("debug-agent", "ccs300", 5, 5, now), "request %d within the burst", i)
	}
	wait := l.reserve("debug-agent", "ccs300", 5, 5, now)
	assert.InDelta(t, 200*time.Millisecond, wait, float64(time.Millisecond), "the sixth waits for a token")
	assert.Zero(t, l.reserve("debug-agent", "crusoe", 5, 5, now), "another cluster has its own bucket")
	assert.Zero(t, l.reserve("debug-agent", "ccs300", 5, 5, now.Add(wait)), "a token comes back")
	assert.Zero(t, l.reserve("debug-agent", "ccs300", 50, 5, now), "a changed rate gets a new bucket")
	assert.Equal(t, time.Second, l.reserve("debug-agent", "ccs300", 0, 0, now.Add(time.Hour)), "a rate of 0 lets nothing through")
}

// dataplaneTestHandler is a handler whose cluster c1 answers dataplane-api's service proxy with
// answer, counting the requests and keeping the last caller header.
func dataplaneTestHandler(t *testing.T, answer http.HandlerFunc) (*Handler, *atomic.Value, *atomic.Int32) {
	t.Helper()
	var caller atomic.Value
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		caller.Store(r.Header.Get(dataplaneclient.CallerHeader))
		answer(w, r)
	}))
	t.Cleanup(srv.Close)
	cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	require.NoError(t, err)
	om := commonutils.NewObjectManager()
	require.NoError(t, om.Add("c1", commonclient.NewClientFactoryWithOnlyClient(context.Background(), "c1", cs)))
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	ctrl := fake.NewClientBuilder().WithScheme(scheme).Build()
	return &Handler{Client: ctrl, accessController: authority.NewAccessController(ctrl), clientManager: om}, &caller, &calls
}

func readDataplane(h *Handler, user, cluster, path string) *httptest.ResponseRecorder {
	rsp := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rsp)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/clusters/"+cluster+"/dataplane/v1"+path, nil)
	c.Params = gin.Params{{Key: common.Name, Value: cluster}, {Key: dataplanePathParam, Value: path}}
	c.Set(common.UserId, user)
	h.ProxyDataplane(c)
	return rsp
}

func withDebugAgentLimit(t *testing.T, rps float64, burst int) {
	t.Helper()
	viper.Set("dataplane.debug_agent.rate", rps)
	viper.Set("dataplane.debug_agent.burst", burst)
	debugAgentLimits = &dataplaneLimiter{buckets: map[string]*rate.Limiter{}}
	t.Cleanup(func() {
		viper.Set("dataplane.debug_agent.rate", 5)
		viper.Set("dataplane.debug_agent.burst", 5)
		debugAgentLimits = &dataplaneLimiter{buckets: map[string]*rate.Limiter{}}
	})
}

func TestTheDebugAgentReadsAsItselfWithinItsLimit(t *testing.T) {
	withDebugAgentLimit(t, 0.001, 2)
	h, caller, calls := dataplaneTestHandler(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[],"server_time":"2026-12-14T08:00:00.000Z"}`))
	})
	for i := 0; i < 2; i++ {
		rsp := readDataplane(h, "debug-agent", "c1", "/retention")
		require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
		assert.Equal(t, dataplaneclient.CallerDebugAgent, caller.Load(), "dataplane-api sees the Debug Agent")
	}
	rsp := readDataplane(h, "debug-agent", "c1", "/retention")
	assert.Equal(t, http.StatusTooManyRequests, rsp.Code)
	assert.NotEmpty(t, rsp.Header().Get("Retry-After"))
	var body struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rsp.Body.Bytes(), &body))
	assert.Equal(t, dataplaneCodeRateLimited, body.Error.Code)
	assert.Contains(t, body.Error.Message, "cluster c1")
	assert.EqualValues(t, 2, calls.Load(), "a limited request does not reach the data plane")
}

func TestOnlyAdministratorsAndTheDebugAgentReadTheDataPlane(t *testing.T) {
	h, _, calls := dataplaneTestHandler(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	rsp := readDataplane(h, "alice", "c1", "/retention")
	assert.Equal(t, http.StatusForbidden, rsp.Code, rsp.Body.String())
	assert.Contains(t, rsp.Body.String(), "the Debug Agent")
	assert.Zero(t, calls.Load())

	viper.Set("dataplane.debug_agent.users", []string{})
	t.Cleanup(func() { viper.Set("dataplane.debug_agent.users", []string{"debug-agent"}) })
	assert.Equal(t, http.StatusForbidden, readDataplane(h, "debug-agent", "c1", "/retention").Code, "an empty list leaves it to administrators")
}

func TestAClusterThatCannotBeReachedIsABadGateway(t *testing.T) {
	withDebugAgentLimit(t, 100, 100)
	h, _, _ := dataplaneTestHandler(t, func(w http.ResponseWriter, _ *http.Request) {
		// Close the connection without an answer, as an unreachable data plane does.
		hj, _ := w.(http.Hijacker)
		conn, _, _ := hj.Hijack()
		_ = conn.Close()
	})
	for _, cluster := range []string{"c1", "unknown"} {
		rsp := readDataplane(h, "debug-agent", cluster, "/retention")
		assert.Equal(t, http.StatusBadGateway, rsp.Code, "%s: %s", cluster, rsp.Body.String())
		assert.True(t, strings.Contains(rsp.Body.String(), dataplaneCodeClusterUnreachable), "%s: %s", cluster, rsp.Body.String())
	}
}
