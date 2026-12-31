/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"os"
	"testing"

	"gotest.tools/assert"
	apiextensionsinternal "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/listtype"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

// faultRuleCRDValidate builds, from the CRD in the chart, the checks the API server applies to a FaultRule: the schema,
// the list types and the CEL rules. The CRD itself is checked as on its creation, the cost of its rules included.
func faultRuleCRDValidate(t *testing.T) func(string) field.ErrorList {
	t.Helper()
	raw, err := os.ReadFile("../../charts/primus-safe/crds/amd.com_faultrules.yaml")
	assert.NilError(t, err)
	crd := &apiextensionsv1.CustomResourceDefinition{}
	assert.NilError(t, yaml.Unmarshal(raw, crd))
	scheme := runtime.NewScheme()
	assert.NilError(t, apiextensionsinternal.AddToScheme(scheme))
	assert.NilError(t, apiextensionsv1.AddToScheme(scheme))
	scheme.Default(crd)
	crd.Status.StoredVersions = []string{"v1"}
	whole := &apiextensionsinternal.CustomResourceDefinition{}
	assert.NilError(t, scheme.Convert(crd, whole, nil))
	assert.NilError(t, crdvalidation.ValidateCustomResourceDefinition(context.Background(), whole).ToAggregate())

	internal := &apiextensionsinternal.CustomResourceValidation{}
	assert.NilError(t, scheme.Convert(crd.Spec.Versions[0].Schema, internal, nil))
	validator, _, err := apiservervalidation.NewSchemaValidator(internal.OpenAPIV3Schema)
	assert.NilError(t, err)
	structural, err := structuralschema.NewStructural(internal.OpenAPIV3Schema)
	assert.NilError(t, err)
	rules := cel.NewValidator(structural, true, celconfig.PerCallLimit)
	return func(doc string) field.ErrorList {
		obj := map[string]any{}
		assert.NilError(t, yaml.Unmarshal([]byte(doc), &obj))
		errs := apiservervalidation.ValidateCustomResource(nil, obj, validator)
		errs = append(errs, listtype.ValidateListSetsAndMaps(nil, structural, obj)...)
		celErrs, _ := rules.Validate(context.Background(), nil, structural, obj, nil, celconfig.RuntimeCELCostBudget)
		return append(errs, celErrs...)
	}
}

func TestFaultRuleCRD(t *testing.T) {
	validate := faultRuleCRDValidate(t)
	rule := func(name, sources string) string {
		return `
apiVersion: amd.com/v1
kind: FaultRule
metadata: {name: ` + name + `}
spec:
  severity: critical
  clusters: {selector: {}}
  subject: {kind: Node}
  sources: ` + sources
	}
	for name, tc := range map[string]struct{ doc, want string }{
		"every kind of signal": {rule("ok", `[{name: a, metric: {expr: up}, action: isolate, observe: true}, {name: b, nodeCondition: {check: "009", for: 1m}},
    {name: c, nodeCondition: {type: Ready, status: ["False", Unknown]}}, {name: d, failureCause: {causes: [node_lost, preempted]}}]`), ""},
		"no signal":                      {rule("r", `[]`), "spec.sources"},
		"a signal of two kinds":          {rule("r", `[{name: a, metric: {expr: up}, nodeCondition: {check: "009"}}]`), "exactly one of"},
		"a signal of no kind":            {rule("r", `[{name: a, action: isolate}]`), "exactly one of"},
		"two signals of a name":          {rule("r", `[{name: a, metric: {expr: up}}, {name: a, metric: {expr: up}}]`), "Duplicate value"},
		"a condition and a check in one": {rule("r", `[{name: a, nodeCondition: {check: "009", type: Ready}}]`), "either type or check"},
		"a check that is not an ID":      {rule("r", `[{name: a, nodeCondition: {check: gpu}}]`), "check"},
		"an unknown cause":               {rule("r", `[{name: a, failureCause: {causes: [bored]}}]`), "causes"},
		"another action":                 {rule("r", `[{name: a, metric: {expr: up}, action: reboot}]`), "action"},
		"a name of 46 characters":        {rule("a234567890123456789012345678901234567890123456", `[{name: a, metric: {expr: up}}]`), "at most 45 characters"},
		"a name with a dot":              {rule("a.b", `[{name: a, metric: {expr: up}}]`), "DNS label"},
	} {
		t.Run(name, func(t *testing.T) {
			errs := validate(tc.doc)
			if tc.want == "" {
				assert.NilError(t, errs.ToAggregate())
				return
			}
			assert.ErrorContains(t, errs.ToAggregate(), tc.want)
		})
	}
}
