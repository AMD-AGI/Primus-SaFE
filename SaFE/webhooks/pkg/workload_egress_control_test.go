/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"strings"
	"testing"

	"gotest.tools/assert"
	admissionv1 "k8s.io/api/admission/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// withEgressControl returns a workload that passes full create validation, with
// v1.WorkloadEgressControlAnnotation set to val, or without it when val is "".
func withEgressControl(val string) *v1.Workload {
	w := fullValidWorkload()
	v1.SetLabel(w, v1.UserIdLabel, "alice")
	if val != "" {
		v1.SetAnnotation(w, v1.WorkloadEgressControlAnnotation, val)
	}
	return w
}

// An update cannot turn egress control on or off. Keeping it, or writing "false" where it was
// unset, is admitted.
func TestEgressControlImmutable(t *testing.T) {
	v := &WorkloadValidator{Client: fullWorkloadEnvClient(t), decoder: newDecoder(t)}
	update := func(newW, oldW *v1.Workload) (bool, string) {
		resp := v.Handle(context.Background(), newRequest(t, admissionv1.Update, newW, oldW))
		msg := ""
		if resp.Result != nil {
			msg = resp.Result.Message
		}
		return resp.Allowed, msg
	}
	allowed, msg := update(withEgressControl(v1.TrueStr), withEgressControl(v1.TrueStr))
	assert.Assert(t, allowed, "an update that keeps the annotation was refused: %s", msg)
	allowed, msg = update(withEgressControl("false"), withEgressControl(""))
	assert.Assert(t, allowed, "an update to \"false\" from unset was refused: %s", msg)

	for name, c := range map[string]struct{ from, to string }{
		"removed":    {v1.TrueStr, ""},
		"turned off": {v1.TrueStr, "false"},
		"turned on":  {"", v1.TrueStr},
	} {
		allowed, msg = update(withEgressControl(c.to), withEgressControl(c.from))
		assert.Assert(t, !allowed, "%s: admitted", name)
		assert.Assert(t, strings.Contains(msg, v1.WorkloadEgressControlAnnotation) &&
			strings.Contains(msg, "immutable"), "%s: refused for another reason: %s", name, msg)
	}
}
