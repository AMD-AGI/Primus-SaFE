/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

func faultRuleRequest(name string) view.FaultRuleSpec {
	return view.FaultRuleSpec{Name: name, Description: "GPU memory", Severity: v1.AlertSeverityCritical, Clusters: v1.SuiteClusterSelector{Names: []string{"c1"}},
		Subject: v1.FaultRuleSubject{Kind: v1.FaultSubjectNode}, RecoverAfter: "24h",
		Sources: []view.FaultRuleSource{
			{Name: "deferred", Metric: &view.AlertRuleMetric{Expr: "x > 0", For: "1m"}},
			{Name: "consumed", Log: &view.AlertRuleLog{Source: v1.LogRuleContainer, Pattern: "poison", PatternType: v1.LogPatternContains, TargetField: "message", Threshold: 1, Window: "5m"},
				Action: v1.FaultActionIsolate, Observe: true},
			{Name: "check", NodeCondition: &view.FaultRuleNodeCondition{Check: "009", For: "10m"}},
		},
		Notification: &view.FaultRuleNotification{Channels: []string{}, Owners: true, After: "5m"},
		Overrides:    &[]view.FaultRuleOverride{{Clusters: []string{"c1"}, Sources: []view.FaultRuleSourceOverride{{Name: "consumed", Observe: ptr.To(false)}}}}}
}

// A rule is read back as it was written, with its open faults counted; a PUT without overrides keeps them.
func TestFaultRuleCRUD(t *testing.T) {
	fault := func(name, node, action, stopped string) *v1.Fault {
		return &v1.Fault{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1.FaultSpec{Source: v1.FaultSourceRule, Rule: "mem", Action: action, StoppedBy: stopped,
			Node: &v1.FaultNode{ClusterName: "c1", AdminName: node}}}
	}
	h, admin, _ := newAlertCenterHandler(t, nil, &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}}, &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c2"}},
		fault("a", "n1", "taint", ""), fault("b", "n2", "", ""), fault("c", "n3", "", "admin"))
	rsp := call(t, h.CreateFaultRule, admin, http.MethodPost, "", "", nil, faultRuleRequest("mem"))
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	got := decodeAs[view.FaultRuleItem](t, call(t, h.GetFaultRule, admin, http.MethodGet, "mem", "", nil, nil).Body.Bytes())
	want := faultRuleRequest("mem")
	want.Generation, want.Notification.DefaultChannels = got.Generation, ptr.To(true)
	assert.Equal(t, want, got.FaultRuleSpec)
	assert.Equal(t, []int{2, 1}, []int{got.OpenFaults, got.IsolatedNodes})
	assert.NotNil(t, got.ClusterStatus)

	for query, n := range map[string]int{"": 1, "cluster=c1": 1, "cluster=c2": 0, "severity=warning": 0, "builtin=true": 0, "disabled=false": 1} {
		list := decodeAs[view.ListFaultRuleResponse](t, call(t, h.ListFaultRule, admin, http.MethodGet, "", query, nil, nil).Body.Bytes())
		assert.Equal(t, n, list.TotalCount, query)
	}

	update := faultRuleRequest("")
	update.Overrides, update.Severity = nil, v1.AlertSeverityWarning
	rsp = call(t, h.UpdateFaultRule, admin, http.MethodPut, "mem", "", nil, update)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	got = decodeAs[view.FaultRuleItem](t, rsp.Body.Bytes())
	assert.Equal(t, v1.AlertSeverityWarning, got.Severity)
	assert.Len(t, *got.Overrides, 1)
	update.Generation = 99
	assert.Equal(t, http.StatusConflict, call(t, h.UpdateFaultRule, admin, http.MethodPut, "mem", "", nil, update).Code)

	require.Equal(t, http.StatusOK, call(t, h.DeleteFaultRule, admin, http.MethodDelete, "mem", "", nil, nil).Code)
	assert.Equal(t, http.StatusNotFound, call(t, h.GetFaultRule, admin, http.MethodGet, "mem", "", nil, nil).Code)
}

// Of a built-in rule only the overrides are changed.
func TestABuiltinFaultRule(t *testing.T) {
	rule := &v1.FaultRule{ObjectMeta: metav1.ObjectMeta{Name: "mem", Labels: map[string]string{v1.BuiltinRuleLabel: "true"}},
		Spec: v1.FaultRuleSpec{Sources: []v1.FaultSource{{Name: "a", Metric: &v1.MetricRule{Expr: "x"}}}}}
	h, admin, _ := newAlertCenterHandler(t, nil, rule)
	assert.Equal(t, http.StatusBadRequest, call(t, h.UpdateFaultRule, admin, http.MethodPut, "mem", "", nil, faultRuleRequest("")).Code)
	assert.Equal(t, http.StatusBadRequest, call(t, h.DeleteFaultRule, admin, http.MethodDelete, "mem", "", nil, nil).Code)
	put := func(o ...view.FaultRuleOverride) view.FaultRuleItem {
		rsp := call(t, h.UpdateFaultRuleOverrides, admin, http.MethodPut, "mem", "", nil, view.FaultRuleOverridesRequest{Overrides: o})
		require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
		return decodeAs[view.FaultRuleItem](t, rsp.Body.Bytes())
	}
	got := put(view.FaultRuleOverride{Clusters: []string{}, Sources: []view.FaultRuleSourceOverride{{Name: "a", For: "0s"}}})
	assert.True(t, got.Builtin)
	require.Len(t, *got.Overrides, 1)
	assert.Equal(t, "0s", (*got.Overrides)[0].Sources[0].For, "0s is not the same as no change")
	assert.Empty(t, *put().Overrides)

	rsp := call(t, h.UpdateFaultRuleOverrides, admin, http.MethodPut, "mem", "", nil,
		view.FaultRuleOverridesRequest{Overrides: []view.FaultRuleOverride{{Sources: []view.FaultRuleSourceOverride{{Name: "a", For: "soon"}}}}})
	require.Equal(t, http.StatusBadRequest, rsp.Code)
	assert.Equal(t, "overrides[0].sources[0].for", decodeAs[apiutils.PrimusApiError](t, rsp.Body.Bytes()).Errors[0].Field)
}

// What is wrong is told by the field, whoever finds it.
func TestValidateFaultRule(t *testing.T) {
	h, admin, _ := newAlertCenterHandler(t, nil)
	validate := func(req view.FaultRuleSpec) view.ValidateFaultRuleResponse {
		rsp := call(t, h.ValidateFaultRule, admin, http.MethodPost, "", "", nil, req)
		require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
		return decodeAs[view.ValidateFaultRuleResponse](t, rsp.Body.Bytes())
	}
	got := validate(faultRuleRequest(""))
	assert.True(t, got.Valid)
	assert.NotNil(t, got.Errors)
	rules := &v1.FaultRuleList{}
	require.NoError(t, h.List(context.Background(), rules))
	assert.Empty(t, rules.Items)

	wrong := faultRuleRequest("mem")
	wrong.Sources[0].Metric.For, wrong.Notification.After = "x", "y"
	got = validate(wrong)
	assert.False(t, got.Valid)
	require.Len(t, got.Errors, 2)
	assert.Equal(t, "sources[0].metric.for", got.Errors[0].Field)
	assert.Equal(t, "notification.after", got.Errors[1].Field)

	for message, field := range map[string]string{
		"spec.sources[2].metric.expr: does not parse: x":                                           "sources[2].metric.expr",
		"FaultRule.amd.com \"r\" is invalid: spec.sources[0]: Invalid value: \"object\": a source": "sources[0]",
		"metadata.name: AlertRule r has this name":                                                 "name",
		"something else": "",
	} {
		assert.Equal(t, apiutils.FieldError{Field: field, Message: message}, fieldOf(message))
	}
	rsp := call(t, h.CreateFaultRule, admin, http.MethodPost, "", "", nil, wrong)
	require.Equal(t, http.StatusBadRequest, rsp.Code)
	assert.Len(t, decodeAs[apiutils.PrimusApiError](t, rsp.Body.Bytes()).Errors, 2)
	assert.Equal(t, "sources[1]", withFields(commonerrors.NewBadRequest("spec.sources[1]: x")).(*apiutils.PrimusApiError).Errors[0].Field)
	conflict := commonerrors.NewConflict("x")
	assert.Equal(t, error(conflict), withFields(conflict))
}

func TestFaultRulesAreForAdministrators(t *testing.T) {
	user := member()
	h, admin, _ := newAlertCenterHandler(t, nil, user)
	for name, f := range map[string]func() int{
		"list":    func() int { return call(t, h.ListFaultRule, user, http.MethodGet, "", "", nil, nil).Code },
		"get":     func() int { return call(t, h.GetFaultRule, user, http.MethodGet, "a", "", nil, nil).Code },
		"options": func() int { return call(t, h.GetFaultRuleOptions, user, http.MethodGet, "", "", nil, nil).Code },
		"create": func() int {
			return call(t, h.CreateFaultRule, user, http.MethodPost, "", "", nil, faultRuleRequest("a")).Code
		},
		"update": func() int {
			return call(t, h.UpdateFaultRule, user, http.MethodPut, "a", "", nil, faultRuleRequest("a")).Code
		},
		"override": func() int {
			return call(t, h.UpdateFaultRuleOverrides, user, http.MethodPut, "a", "", nil, view.FaultRuleOverridesRequest{}).Code
		},
		"validate": func() int {
			return call(t, h.ValidateFaultRule, user, http.MethodPost, "", "", nil, faultRuleRequest("a")).Code
		},
		"delete": func() int { return call(t, h.DeleteFaultRule, user, http.MethodDelete, "a", "", nil, nil).Code },
	} {
		assert.Equal(t, http.StatusForbidden, f(), name)
	}
	options := decodeAs[view.FaultRuleOptions](t, call(t, h.GetFaultRuleOptions, admin, http.MethodGet, "", "", nil, nil).Body.Bytes())
	assert.Len(t, options.NodeConditions, 6)
	assert.Len(t, options.LogSources, len(v1.LogRuleFields))
	assert.Contains(t, options.WorkloadScopes, view.WorkloadScopeOption{Scope: "Sandbox", Kinds: []string{"Sandbox"}})
	assert.Greater(t, len(options.NodeChecks), 40)
	_ = client.ObjectKey{}
}
