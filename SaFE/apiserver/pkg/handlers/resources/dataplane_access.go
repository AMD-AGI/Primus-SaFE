/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/time/rate"

	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
)

// The codes of the errors the apiserver itself answers a data plane read with, in dataplane-api's
// error form.
const (
	dataplaneCodeRateLimited        = "rate_limited"
	dataplaneCodeClusterUnreachable = "cluster_unreachable"
	dataplaneCodeNotFound           = "not_found"
)

// isDebugAgentUser reports whether the user reads the data planes as the Debug Agent
// (dataplane.debug_agent.users).
func isDebugAgentUser(userID string) bool {
	return userID != "" && slices.Contains(commonconfig.GetDataplaneDebugAgentUsers(), userID)
}

// dataplaneLimiter holds a token bucket for each user and cluster, at the rate and burst
// configured for the Debug Agent, rebuilt when they change. It lives in the process, so the limit
// holds per apiserver replica.
type dataplaneLimiter struct {
	mu      sync.Mutex
	buckets map[string]*rate.Limiter
}

var debugAgentLimits = &dataplaneLimiter{buckets: map[string]*rate.Limiter{}}

// reserve takes a request of user to cluster at now; it returns 0 when the request may go, else
// how long to wait before the next one would. A rate of 0 or less lets nothing through.
func (l *dataplaneLimiter) reserve(user, cluster string, limit rate.Limit, burst int, now time.Time) time.Duration {
	if limit <= 0 {
		return time.Second
	}
	if burst < 1 {
		burst = 1
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	key := user + "/" + cluster
	b := l.buckets[key]
	if b == nil || b.Limit() != limit || b.Burst() != burst {
		b = rate.NewLimiter(limit, burst)
		l.buckets[key] = b
	}
	r := b.ReserveN(now, 1)
	if !r.OK() {
		return time.Second
	}
	if d := r.DelayFrom(now); d > 0 {
		r.CancelAt(now)
		return d
	}
	return 0
}

// dataplaneOwnError sets status, and Retry-After when retryAfter is set, and returns a body in
// dataplane-api's error form.
func dataplaneOwnError(c *gin.Context, status int, code, message string, retryAfter time.Duration) []byte {
	if retryAfter > 0 {
		c.Header("Retry-After", strconv.Itoa(int(math.Ceil(retryAfter.Seconds()))))
	}
	c.Status(status)
	data, _ := json.Marshal(map[string]any{"error": map[string]string{"code": code, "message": message}})
	return data
}
