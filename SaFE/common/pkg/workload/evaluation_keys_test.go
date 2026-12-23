// Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
// See LICENSE for license information.

package workload

import (
	"testing"

	"gotest.tools/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

func TestRedactEvaluationKeys(t *testing.T) {
	const old = `timeout 60 evalscope eval --model m1 --api-key first SECOND --datasets d ` +
		`--judge-model-args '{"api_key":"sk\"VALUE","api_url":"http://j"}'`
	for _, tc := range []struct{ name, in, want string }{
		{"spaced", old, `timeout 60 evalscope eval --model m1 --api-key [REDACTED] --datasets d ` +
			`--judge-model-args '{"api_key":"[REDACTED]","api_url":"http://j"}'`},
		{"quoted", `evalscope eval --api-key "sk VALUE" --datasets d`,
			`evalscope eval --api-key "[REDACTED]" --datasets d`},
		{"env", `evalscope eval --api-key "$EVAL_MODEL_API_KEY" --judge-model-args "$EVAL_JUDGE_MODEL_ARGS"`,
			`evalscope eval --api-key "$EVAL_MODEL_API_KEY" --judge-model-args "$EVAL_JUDGE_MODEL_ARGS"`},
		{"user-env", `evalscope eval --api-key $OPENAI_API_KEY --datasets d`,
			`evalscope eval --api-key $OPENAI_API_KEY --datasets d`},
		{"other", `myjob --api-key sk-VALUE`, `myjob --api-key sk-VALUE`},
	} {
		assert.Equal(t, tc.want, RedactEvaluationKeys(tc.in), tc.name)
		assert.Equal(t, tc.name == "spaced" || tc.name == "quoted", EmbedsEvaluationKeys(tc.in), tc.name)
	}
}

func TestHoldsEvaluationKeys_LegacyEntrypoint(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
		v1.OpsJobIdLabel: "e1", v1.OpsJobTypeLabel: string(v1.OpsJobEvaluationType)}}}
	assert.Assert(t, !HoldsEvaluationKeys(w))
	w.Spec.EntryPoints = []string{`timeout 60 evalscope eval --api-key sk-VALUE --datasets d`}
	assert.Assert(t, HoldsEvaluationKeys(w))
	w.Spec.EntryPoints = []string{`timeout 60 evalscope eval --api-key "$EVAL_MODEL_API_KEY"`}
	assert.Assert(t, !HoldsEvaluationKeys(w))
	w.Spec.Secrets = []v1.SecretEntity{{Id: "e1-keys", AsEnv: true}}
	assert.Assert(t, HoldsEvaluationKeys(w))
}
