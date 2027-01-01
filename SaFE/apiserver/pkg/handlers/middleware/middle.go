/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package middleware

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/extauth"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

// Preprocess sets the trimmed value of the 'Name' parameter into the Gin context.
func Preprocess(_ ...string) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set(common.Name, strings.TrimSpace(c.Param(common.Name)))
	}
}

// Authorize parses the cookie and aborts the request with an API error if parsing fails.
func Authorize(_ ...string) gin.HandlerFunc {
	return func(c *gin.Context) {
		err := authority.AuthenticateRequest(c)
		if err != nil {
			apiutils.AbortWithApiError(c, err)
			return
		}
		// Writes carry the Audit middleware; reads made with a delegated token are
		// recorded here so that a party acting for a user always leaves a trace. The
		// log searches of a workload are reads that are a POST.
		if authority.IsDelegatedRequest(c) && (c.Request.Method == http.MethodGet || extauth.WorkloadLogSearch(c.Request)) {
			start, returned := time.Now(), false
			// Deferred: a proxied read whose client goes away ends in a panic (http.ErrAbortHandler).
			defer func() {
				status := c.Writer.Status()
				if !returned && !c.Writer.Written() {
					// gin.Recovery answers 500 for a panic before the first byte of the answer.
					status = http.StatusInternalServerError
				}
				auditDelegatedRead(c, start, status)
			}()
			c.Next()
			returned = true
		}
	}
}

// RequireOthersWorkloads aborts the request of a user whose roles give access to the user's own workloads only, for
// routes that answer about the workloads of every user. It follows Authorize.
func RequireOthersWorkloads() gin.HandlerFunc {
	return func(c *gin.Context) {
		if err := authority.RequireOthersWorkloads(c); err != nil {
			apiutils.AbortWithApiError(c, err)
		}
	}
}
