// Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
// See LICENSE for license information.

package workload

import (
	"testing"

	"gotest.tools/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/stringutil"
)

func TestRedactEvaluationKeys(t *testing.T) {
	const old = `timeout 60 evalscope eval --model m1 --api-key first --second SECRET --datasets d ` +
		`--judge-model-args '{"api_key":"$SECRET","api_url":"http://j"}'`
	for _, tc := range []struct{ name, in, want string; embeds bool }{
		{"spaced", old, `timeout 60 evalscope eval --model m1 --api-key [REDACTED]`, true},
		{"quoted", `evalscope eval --api-key "sk VALUE" --datasets d`,
			`evalscope eval --api-key "[REDACTED]"`, true},
		{"empty-glued", `evalscope eval --api-key ""sk-example --datasets d`,
			`evalscope eval --api-key "[REDACTED]"`, true},
		{"quoted-then-flag", `evalscope eval --api-key "part" --extra SECRET`,
			`evalscope eval --api-key "[REDACTED]"`, true},
		{"glued", `evalscope eval --api-key "first"SECRET --datasets d`,
			`evalscope eval --api-key "[REDACTED]"`, true},
		{"quoted-tail", `evalscope eval --api-key "first" SECRET-TAIL --datasets d`,
			`evalscope eval --api-key "[REDACTED]"`, true},
		{"env", `evalscope eval --api-key "$EVAL_MODEL_API_KEY" --judge-model-args "$EVAL_JUDGE_MODEL_ARGS"`,
			`evalscope eval --api-key "$EVAL_MODEL_API_KEY" --judge-model-args "$EVAL_JUDGE_MODEL_ARGS"`, false},
		{"user-env", `evalscope eval --api-key $OPENAI_API_KEY --datasets d`,
			`evalscope eval --api-key $OPENAI_API_KEY --datasets d`, false},
		{"brace-env", `evalscope eval --api-key ${OPENAI_API_KEY} && echo ok`,
			`evalscope eval --api-key ${OPENAI_API_KEY} && echo ok`, false},
		{"dollar-suffix", `evalscope eval --api-key $TOKEN SECRET --datasets d`,
			`evalscope eval --api-key [REDACTED]`, true},
		{"single-dollar", `evalscope eval --api-key '$TOKEN' --datasets d`,
			`evalscope eval --api-key '[REDACTED]'`, true},
		{"glued-env", `evalscope eval --api-key "$TOKEN"SECRET --datasets d`,
			`evalscope eval --api-key "[REDACTED]"`, true},
		{"judge-dollar", `evalscope eval --judge-model-args '{"api_key":"$SECRET"}'`,
			`evalscope eval --judge-model-args '{"api_key":"[REDACTED]"}'`, true},
		{"pip-install", `pip install evalscope && tool --api-key sk-VALUE`,
			`pip install evalscope && tool --api-key sk-VALUE`, false},
		{"other", `myjob --api-key sk-VALUE`, `myjob --api-key sk-VALUE`, false},
	} {
		assert.Equal(t, tc.want, RedactEvaluationKeys(tc.in), tc.name)
		assert.Equal(t, tc.embeds, EmbedsEvaluationKeys(tc.in), tc.name)
	}
}

func TestHoldsEvaluationKeys_LegacyEntrypoint(t *testing.T) {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
		v1.OpsJobIdLabel: "e1", v1.OpsJobTypeLabel: string(v1.OpsJobEvaluationType)}}}
	assert.Assert(t, !HoldsEvaluationKeys(w))
	w.Spec.EntryPoints = []string{`timeout 60 evalscope eval --api-key sk-VALUE --datasets d`}
	assert.Assert(t, HoldsEvaluationKeys(w))
	encoded := stringutil.Base64Encode(`timeout 60 evalscope eval --api-key sk-VALUE --datasets d`)
	w.Spec.EntryPoints = []string{encoded}
	assert.Assert(t, HoldsEvaluationKeys(w), "a base64 entrypoint still embeds keys")
	w.Spec.EntryPoints = []string{`timeout 60 evalscope eval --api-key "$EVAL_MODEL_API_KEY"`}
	assert.Assert(t, !HoldsEvaluationKeys(w))
	w.Spec.Secrets = []v1.SecretEntity{{Id: "e1-keys", AsEnv: true}}
	assert.Assert(t, HoldsEvaluationKeys(w))
}
