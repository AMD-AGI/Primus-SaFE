/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	mockdb "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/mock"
	dbmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
)

var alertNow = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

func fixAlertCenterClock(t *testing.T) {
	saved := alertCenterNow
	alertCenterNow = func() time.Time { return alertNow }
	t.Cleanup(func() { alertCenterNow = saved })
}

// newAlertCenterHandler is a handler of an administrator over objs, with a clientset for Secrets and, when db is
// set, the database.
func newAlertCenterHandler(t *testing.T, db dbclient.Interface, objs ...client.Object) (*Handler, *v1.User, *kubefake.Clientset) {
	t.Helper()
	fixAlertCenterClock(t)
	h, user := newAdminHandlerWithObjects(objs...)
	// The fake client gives a created object no UID, which the API server does and a channel's Secret is owned by, and
	// does not compare the version of a dry-run update, which the API server does.
	var created atomic.Int64
	h.Client = interceptor.NewClient(h.Client.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetUID() == "" {
				obj.SetUID(types.UID(fmt.Sprintf("uid-%d", created.Add(1))))
			}
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			uo := &client.UpdateOptions{}
			uo.ApplyOptions(opts)
			if len(uo.DryRun) > 0 && obj.GetResourceVersion() != "" {
				current := obj.DeepCopyObject().(client.Object)
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
					return err
				}
				if current.GetResourceVersion() != obj.GetResourceVersion() {
					return apierrors.NewConflict(schema.GroupResource{Resource: "notificationchannels"}, obj.GetName(),
						errors.New("the object has been modified"))
				}
			}
			return c.Update(ctx, obj, opts...)
		}})
	// NewAccessController is a singleton holding the client of whichever test made it first.
	h.accessController = &authority.AccessController{Client: h.Client}
	kube := kubefake.NewClientset()
	h.clientSet = kube
	if db != nil {
		h.dbClient = db
	}
	return h, user, kube
}

func member() *v1.User {
	return &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "member", Labels: map[string]string{v1.UserIdLabel: "member"}},
		Spec: v1.UserSpec{Type: v1.DefaultUserType}}
}

func decodeAs[T any](t *testing.T, body []byte) T {
	t.Helper()
	var out T
	require.NoError(t, json.Unmarshal(body, &out), string(body))
	return out
}

func errorCode(t *testing.T, body []byte) string {
	return decodeAs[map[string]interface{}](t, body)["errorCode"].(string)
}

func metricRuleRequest(name string) view.AlertRuleSpec {
	return view.AlertRuleSpec{Name: name, Type: v1.AlertRuleMetric, Severity: v1.AlertSeverityCritical,
		Clusters: v1.SuiteClusterSelector{Names: []string{"ccs300"}},
		Metric:   &view.AlertRuleMetric{Expr: `increase(kernel_error_events_total{error_type="gpu_hang"}[5m]) > 0`, For: "1m", KeepFiringFor: "5m"},
		Subject:  &v1.AlertRuleSubject{Key: "node", Title: "Node"}, Labels: map[string]string{"team": "infra"},
		Annotations:  map[string]string{"summary": "GPU hang on {{ $labels.node }}"},
		Notification: &v1.AlertNotification{Channels: []string{"teams-infra"}, Template: "gpu-card"}}
}

// Rules are written whole and read back as written, with their rendering into the clusters.
func TestAlertRuleCRUD(t *testing.T) {
	h, admin, _ := newAlertCenterHandler(t, nil)
	rsp := call(t, h.CreateAlertRule, admin, http.MethodPost, "", "", nil, metricRuleRequest("gpu-hang"))
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())

	logReq := view.AlertRuleSpec{Name: "oom", Type: v1.AlertRuleLog, Severity: v1.AlertSeverityWarning,
		Clusters: v1.SuiteClusterSelector{Names: []string{"ccs300"}},
		Log:      &view.AlertRuleLog{Source: v1.LogRuleEvent, Pattern: "OOMKilled", PatternType: v1.LogPatternContains, TargetField: "reason", Threshold: 1, Window: "5m"}}
	require.Equal(t, http.StatusOK, call(t, h.CreateAlertRule, admin, http.MethodPost, "", "", nil, logReq).Code)

	rule := &v1.AlertRule{}
	require.NoError(t, h.Get(context.Background(), client.ObjectKey{Name: "gpu-hang"}, rule))
	rule.Status.Clusters = []v1.AlertRuleClusterStatus{{Name: "ccs300", Synced: true}, {Name: "crusoe", Message: "VMRule rejected"}}
	require.NoError(t, h.Update(context.Background(), rule))

	rsp = call(t, h.GetAlertRule, admin, http.MethodGet, "gpu-hang", "", nil, nil)
	require.Equal(t, http.StatusOK, rsp.Code)
	got := decodeAs[view.AlertRuleItem](t, rsp.Body.Bytes())
	want := metricRuleRequest("gpu-hang")
	// Who is told, and the overrides, are always shown.
	want.Generation, want.Overrides = rule.Generation, &[]view.AlertRuleOverride{}
	want.Notification.Owners, want.Notification.DefaultChannels = ptr.To(true), ptr.To(true)
	assert.Equal(t, want, got.AlertRuleSpec)
	assert.Equal(t, []int{2, 1}, []int{got.ClusterCount, got.SyncedCount})

	list := decodeAs[view.ListAlertRuleResponse](t, call(t, h.ListAlertRule, admin, http.MethodGet, "", "type=log", nil, nil).Body.Bytes())
	require.Len(t, list.Items, 1)
	assert.Equal(t, "5m", list.Items[0].Log.Window)
	list = decodeAs[view.ListAlertRuleResponse](t, call(t, h.ListAlertRule, admin, http.MethodGet, "", "limit=1&offset=1&disabled=false", nil, nil).Body.Bytes())
	assert.Equal(t, 2, list.TotalCount)
	assert.Equal(t, "oom", list.Items[0].Name)

	update := metricRuleRequest("")
	update.Disabled, update.Metric.For = true, ""
	rsp = call(t, h.UpdateAlertRule, admin, http.MethodPut, "gpu-hang", "", nil, update)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	got = decodeAs[view.AlertRuleItem](t, rsp.Body.Bytes())
	assert.True(t, got.Disabled)
	assert.Empty(t, got.Metric.For)

	require.Equal(t, http.StatusOK, call(t, h.DeleteAlertRule, admin, http.MethodDelete, "gpu-hang", "", nil, nil).Code)
	rsp = call(t, h.GetAlertRule, admin, http.MethodGet, "gpu-hang", "", nil, nil)
	assert.Equal(t, http.StatusNotFound, rsp.Code)
}

func TestAlertRuleBadRequests(t *testing.T) {
	h, admin, _ := newAlertCenterHandler(t, nil)
	for name, req := range map[string]view.AlertRuleSpec{
		"no name":      {Type: v1.AlertRuleMetric},
		"bad for":      func() view.AlertRuleSpec { r := metricRuleRequest("r"); r.Metric.For = "soon"; return r }(),
		"bad window":   {Name: "r", Type: v1.AlertRuleLog, Log: &view.AlertRuleLog{Window: "a while"}},
		"bad keep for": func() view.AlertRuleSpec { r := metricRuleRequest("r"); r.Metric.KeepFiringFor = "x"; return r }(),
	} {
		rsp := call(t, h.CreateAlertRule, admin, http.MethodPost, "", "", nil, req)
		assert.Equal(t, http.StatusBadRequest, rsp.Code, name)
	}
	require.Equal(t, http.StatusOK, call(t, h.CreateAlertRule, admin, http.MethodPost, "", "", nil, metricRuleRequest("r")).Code)
	rsp := call(t, h.UpdateAlertRule, admin, http.MethodPut, "r", "", nil, metricRuleRequest("other"))
	assert.Equal(t, http.StatusBadRequest, rsp.Code)
	assert.Equal(t, http.StatusNotFound, call(t, h.UpdateAlertRule, admin, http.MethodPut, "gone", "", nil, metricRuleRequest("")).Code)
	assert.Equal(t, http.StatusNotFound, call(t, h.DeleteAlertRule, admin, http.MethodDelete, "gone", "", nil, nil).Code)
	assert.Equal(t, http.StatusBadRequest, call(t, h.ListAlertRule, admin, http.MethodGet, "", "disabled=maybe", nil, nil).Code)
	assert.Equal(t, http.StatusBadRequest, call(t, h.ListAlertRule, admin, http.MethodGet, "", "limit=0", nil, nil).Code)
	assert.Equal(t, http.StatusBadRequest, call(t, h.ListAlertRule, admin, http.MethodGet, "", "offset=-1", nil, nil).Code)
}

// Validation runs the dry run, so the webhook's refusal is the answer, and matches the sample of a log rule.
func TestValidateAlertRule(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	h, admin, _ := newAlertCenterHandler(t, nil)
	h.Client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(genMockUser(), genMockRole()).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			rule := obj.(*v1.AlertRule)
			if rule.Spec.Metric != nil && rule.Spec.Metric.Expr == "rate(" {
				return apierrors.NewBadRequest(`admission webhook denied the request: AlertRule ` + rule.Name + `: spec.metric.expr does not parse`)
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
	h.accessController = &authority.AccessController{Client: h.Client}

	rsp := call(t, h.ValidateAlertRule, admin, http.MethodPost, "", "", nil, view.ValidateAlertRuleRequest{AlertRuleSpec: metricRuleRequest("gpu-hang")})
	assert.Equal(t, view.ValidateAlertRuleResponse{Valid: true, Errors: []string{}, FieldErrors: []apiutils.FieldError{}}, decodeAs[view.ValidateAlertRuleResponse](t, rsp.Body.Bytes()))
	list := &v1.AlertRuleList{}
	require.NoError(t, h.List(context.Background(), list))
	assert.Empty(t, list.Items, "a dry run creates nothing")

	bad := metricRuleRequest("")
	bad.Metric.Expr = "rate("
	got := decodeAs[view.ValidateAlertRuleResponse](t, call(t, h.ValidateAlertRule, admin, http.MethodPost, "", "", nil,
		view.ValidateAlertRuleRequest{AlertRuleSpec: bad}).Body.Bytes())
	assert.False(t, got.Valid)
	assert.Equal(t, []string{"admission webhook denied the request: AlertRule the rule: spec.metric.expr does not parse"}, got.Errors)
	assert.Equal(t, []apiutils.FieldError{{Field: "metric.expr", Message: got.Errors[0]}}, got.FieldErrors)

	sample := "Back-off: container was oomkilled"
	logRule := view.AlertRuleSpec{Name: "oom", Type: v1.AlertRuleLog, Severity: v1.AlertSeverityWarning,
		Log: &view.AlertRuleLog{Source: v1.LogRuleEvent, Pattern: "OOMKilled", Window: "5m"}}
	got = decodeAs[view.ValidateAlertRuleResponse](t, call(t, h.ValidateAlertRule, admin, http.MethodPost, "", "", nil,
		view.ValidateAlertRuleRequest{AlertRuleSpec: logRule, Sample: &sample}).Body.Bytes())
	require.NotNil(t, got.SampleMatched)
	assert.True(t, *got.SampleMatched)
	logRule.Log.PatternType, logRule.Log.Pattern = v1.LogPatternRegex, `^OOM`
	got = decodeAs[view.ValidateAlertRuleResponse](t, call(t, h.ValidateAlertRule, admin, http.MethodPost, "", "", nil,
		view.ValidateAlertRuleRequest{AlertRuleSpec: logRule, Sample: &sample}).Body.Bytes())
	assert.False(t, *got.SampleMatched)
	logRule.Log.Pattern, logRule.Log.Window = "(", "later"
	got = decodeAs[view.ValidateAlertRuleResponse](t, call(t, h.ValidateAlertRule, admin, http.MethodPost, "", "", nil,
		view.ValidateAlertRuleRequest{AlertRuleSpec: logRule, Sample: &sample}).Body.Bytes())
	assert.False(t, got.Valid)
	assert.Len(t, got.Errors, 2)
	assert.Equal(t, []string{"log.window", "log.pattern"}, []string{got.FieldErrors[0].Field, got.FieldErrors[1].Field})
	assert.Equal(t, "plain", apiErrorMessage(errors.New("plain")))
}

// Everything but the alerts and the list of silences is for system administrators.
func TestAlertCenterIsForAdministrators(t *testing.T) {
	h, _, _ := newAlertCenterHandler(t, nil, member())
	for name, handler := range map[string]gin.HandlerFunc{
		"rules": h.ListAlertRule, "rule": h.GetAlertRule, "create rule": h.CreateAlertRule, "update rule": h.UpdateAlertRule,
		"delete rule": h.DeleteAlertRule, "validate": h.ValidateAlertRule, "override rule": h.UpdateAlertRuleOverrides,
		"create silence": h.CreateAlertSilence, "expire": h.ExpireAlertSilence, "delete silence": h.DeleteAlertSilence,
		"channels": h.ListNotificationChannel, "channel": h.GetNotificationChannel, "create channel": h.CreateNotificationChannel,
		"update channel": h.UpdateNotificationChannel, "delete channel": h.DeleteNotificationChannel, "test": h.TestNotificationChannel,
		"templates": h.ListNotificationTemplate, "template": h.GetNotificationTemplate, "create template": h.CreateNotificationTemplate,
		"update template": h.UpdateNotificationTemplate, "delete template": h.DeleteNotificationTemplate,
		"preview": h.PreviewNotificationTemplate, "deliveries": h.ListNotificationDelivery,
	} {
		rsp := call(t, handler, member(), http.MethodGet, "x", "", nil, nil)
		assert.Equal(t, http.StatusForbidden, rsp.Code, name+" "+rsp.Body.String())
	}
}

// A read-only administrator reads the rules, channels, templates and deliveries, and changes nothing.
func TestAlertCenterReadOnlyAdministrator(t *testing.T) {
	reader := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "reader", Labels: map[string]string{v1.UserIdLabel: "reader"}},
		Spec: v1.UserSpec{Type: v1.DefaultUserType, Roles: []v1.UserRole{v1.SystemAdminReadonlyRole}}}
	h, _, _ := newAlertCenterHandler(t, nil, reader)
	for name, handler := range map[string]gin.HandlerFunc{
		"rules": h.ListAlertRule, "rule": h.GetAlertRule, "channels": h.ListNotificationChannel, "channel": h.GetNotificationChannel,
		"templates": h.ListNotificationTemplate, "template": h.GetNotificationTemplate, "deliveries": h.ListNotificationDelivery,
		"silences": h.ListAlertSilence,
	} {
		rsp := call(t, handler, reader, http.MethodGet, "x", "", nil, nil)
		assert.NotEqual(t, http.StatusForbidden, rsp.Code, name+" "+rsp.Body.String())
	}
	for name, handler := range map[string]gin.HandlerFunc{
		"create rule": h.CreateAlertRule, "update rule": h.UpdateAlertRule, "delete rule": h.DeleteAlertRule,
		"validate": h.ValidateAlertRule, "override rule": h.UpdateAlertRuleOverrides, "create silence": h.CreateAlertSilence,
		"expire": h.ExpireAlertSilence, "delete silence": h.DeleteAlertSilence, "create channel": h.CreateNotificationChannel,
		"update channel": h.UpdateNotificationChannel, "delete channel": h.DeleteNotificationChannel, "test": h.TestNotificationChannel,
		"create template": h.CreateNotificationTemplate, "update template": h.UpdateNotificationTemplate,
		"delete template": h.DeleteNotificationTemplate, "preview": h.PreviewNotificationTemplate,
	} {
		rsp := call(t, handler, reader, http.MethodGet, "x", "", nil, nil)
		assert.Equal(t, http.StatusForbidden, rsp.Code, name+" "+rsp.Body.String())
	}
}

// A silence records its creator, reads its state from the clock, and ends early by moving its end to now.
func TestAlertSilences(t *testing.T) {
	h, admin, _ := newAlertCenterHandler(t, nil)
	create := func(name, start, end string) int {
		req := view.AlertSilenceRequest{Name: name, Matchers: []v1.AlertMatcher{{Name: "node", Value: "gpu942b"}}, StartsAt: start,
			EndsAt: end, Comment: "maintenance"}
		c := call
		return c(t, func(ctx *gin.Context) { ctx.Set(common.UserName, "alice"); h.CreateAlertSilence(ctx) }, admin, http.MethodPost, "", "", nil, req).Code
	}
	require.Equal(t, http.StatusOK, create("active", "2026-12-20T00:00:00", "2026-12-21T00:00:00Z"))
	require.Equal(t, http.StatusOK, create("pending", "2026-12-22T00:00:00", "2026-12-23T00:00:00"))
	require.Equal(t, http.StatusOK, create("expired", "2026-12-18T00:00:00+08:00", "2026-12-19T00:00:00"))
	assert.Equal(t, http.StatusBadRequest, create("", "2026-12-20T00:00:00", "2026-12-21T00:00:00"))
	assert.Equal(t, http.StatusBadRequest, create("bad", "tomorrow", "2026-12-21T00:00:00"))
	assert.Equal(t, http.StatusBadRequest, create("bad", "2026-12-20T00:00:00", "never"))

	list := decodeAs[view.ListAlertSilenceResponse](t, call(t, h.ListAlertSilence, admin, http.MethodGet, "", "", nil, nil).Body.Bytes())
	require.Equal(t, 3, list.TotalCount)
	assert.Equal(t, []string{"pending", "active", "expired"}, []string{list.Items[0].Name, list.Items[1].Name, list.Items[2].Name})
	assert.Equal(t, view.AlertSilenceItem{Name: "active", Matchers: []v1.AlertMatcher{{Name: "node", Value: "gpu942b"}},
		StartsAt: "2026-12-20T00:00:00", EndsAt: "2026-12-21T00:00:00", Comment: "maintenance", State: "active", CreatedBy: "alice",
		CreationTime: list.Items[1].CreationTime}, list.Items[1])
	assert.Equal(t, "2026-12-17T16:00:00", list.Items[2].StartsAt, "a time with a zone is kept in UTC")
	active := decodeAs[view.ListAlertSilenceResponse](t, call(t, h.ListAlertSilence, admin, http.MethodGet, "", "state=active", nil, nil).Body.Bytes())
	assert.Equal(t, 1, active.TotalCount)
	assert.Equal(t, http.StatusBadRequest, call(t, h.ListAlertSilence, admin, http.MethodGet, "", "state=gone", nil, nil).Code)
	assert.Equal(t, http.StatusBadRequest, call(t, h.ListAlertSilence, admin, http.MethodGet, "", "limit=x", nil, nil).Code)

	expired := decodeAs[view.AlertSilenceItem](t, call(t, h.ExpireAlertSilence, admin, http.MethodPost, "pending", "", nil, nil).Body.Bytes())
	assert.Equal(t, []string{"expired", "2026-12-20T12:00:00", "2026-12-20T12:00:00"}, []string{expired.State, expired.StartsAt, expired.EndsAt})
	expired = decodeAs[view.AlertSilenceItem](t, call(t, h.ExpireAlertSilence, admin, http.MethodPost, "active", "", nil, nil).Body.Bytes())
	assert.Equal(t, []string{"expired", "2026-12-20T00:00:00", "2026-12-20T12:00:00"}, []string{expired.State, expired.StartsAt, expired.EndsAt})
	assert.Equal(t, http.StatusOK, call(t, h.ExpireAlertSilence, admin, http.MethodPost, "expired", "", nil, nil).Code)
	assert.Equal(t, http.StatusNotFound, call(t, h.ExpireAlertSilence, admin, http.MethodPost, "gone", "", nil, nil).Code)

	require.Equal(t, http.StatusOK, call(t, h.DeleteAlertSilence, admin, http.MethodDelete, "expired", "", nil, nil).Code)
	assert.Equal(t, http.StatusNotFound, call(t, h.DeleteAlertSilence, admin, http.MethodDelete, "expired", "", nil, nil).Code)
}

func channelSecret(t *testing.T, kube *kubefake.Clientset, name string) *corev1.Secret {
	s, err := kube.CoreV1().Secrets(common.PrimusSafeNamespace).Get(context.Background(), channelSecretPrefix+name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	require.NoError(t, err)
	return s
}

// A channel's address goes to a Secret of its own, which it owns, and never comes back in an answer; PUT keeps it
// unless it carries one.
func TestNotificationChannelCRUD(t *testing.T) {
	h, admin, kube := newAlertCenterHandler(t, nil, &v1.AlertRule{ObjectMeta: metav1.ObjectMeta{Name: "gpu-hang"},
		Spec: v1.AlertRuleSpec{Notification: &v1.AlertNotification{Channels: []string{"teams-infra"}}}})
	rsp := call(t, h.CreateNotificationChannel, admin, http.MethodPost, "", "", nil,
		view.NotificationChannelRequest{Name: "teams-infra", Type: v1.NotificationChannelTeams, URL: "https://teams.example/hook/1"})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.NotContains(t, rsp.Body.String(), "teams.example")
	item := decodeAs[view.NotificationChannelItem](t, rsp.Body.Bytes())
	assert.Equal(t, view.NotificationChannelItem{Name: "teams-infra", Type: v1.NotificationChannelTeams, URLSet: true,
		References: []string{"gpu-hang"}, CreationTime: item.CreationTime, ResourceVersion: item.ResourceVersion}, item)
	assert.NotEmpty(t, item.ResourceVersion)
	secret := channelSecret(t, kube, "teams-infra")
	require.NotNil(t, secret)
	assert.Equal(t, "https://teams.example/hook/1", string(secret.Data["url"]))
	assert.Equal(t, v1.NotificationChannelKind, secret.OwnerReferences[0].Kind)
	ch := &v1.NotificationChannel{}
	require.NoError(t, h.Get(context.Background(), client.ObjectKey{Name: "teams-infra"}, ch))
	assert.Equal(t, v1.SecretKeyReference{Namespace: common.PrimusSafeNamespace, Name: channelSecretPrefix + "teams-infra", Key: "url"},
		ch.Spec.Teams.URLSecretRef)

	rsp = call(t, h.UpdateNotificationChannel, admin, http.MethodPut, "teams-infra", "", nil,
		view.NotificationChannelRequest{Type: v1.NotificationChannelTeams, Disabled: true})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.True(t, decodeAs[view.NotificationChannelItem](t, rsp.Body.Bytes()).Disabled)
	assert.Equal(t, "https://teams.example/hook/1", string(channelSecret(t, kube, "teams-infra").Data["url"]))
	require.Equal(t, http.StatusOK, call(t, h.UpdateNotificationChannel, admin, http.MethodPut, "teams-infra", "", nil,
		view.NotificationChannelRequest{Type: v1.NotificationChannelTeams, URL: "https://teams.example/hook/2"}).Code)
	assert.Equal(t, "https://teams.example/hook/2", string(channelSecret(t, kube, "teams-infra").Data["url"]))

	require.Equal(t, http.StatusOK, call(t, h.CreateNotificationChannel, admin, http.MethodPost, "", "", nil,
		view.NotificationChannelRequest{Name: "mail", Type: v1.NotificationChannelEmail, Recipients: []string{"oncall@example.com"}}).Code)
	list := decodeAs[view.ListNotificationChannelResponse](t, call(t, h.ListNotificationChannel, admin, http.MethodGet, "", "", nil, nil).Body.Bytes())
	require.Equal(t, 2, list.TotalCount)
	assert.Equal(t, []string{"oncall@example.com"}, list.Items[0].Recipients)
	assert.False(t, list.Items[0].URLSet)
	got := decodeAs[view.NotificationChannelItem](t, call(t, h.GetNotificationChannel, admin, http.MethodGet, "mail", "", nil, nil).Body.Bytes())
	assert.Equal(t, "mail", got.Name)

	rsp = call(t, h.DeleteNotificationChannel, admin, http.MethodDelete, "teams-infra", "", nil, nil)
	assert.Equal(t, http.StatusConflict, rsp.Code)
	assert.Equal(t, []interface{}{"gpu-hang"}, decodeAs[map[string]interface{}](t, rsp.Body.Bytes())["references"])
	require.Equal(t, http.StatusOK, call(t, h.DeleteNotificationChannel, admin, http.MethodDelete, "mail", "", nil, nil).Code)
	assert.Equal(t, http.StatusNotFound, call(t, h.DeleteNotificationChannel, admin, http.MethodDelete, "mail", "", nil, nil).Code)
	assert.Equal(t, http.StatusNotFound, call(t, h.GetNotificationChannel, admin, http.MethodGet, "mail", "", nil, nil).Code)
}

func TestNotificationChannelBadRequests(t *testing.T) {
	h, admin, kube := newAlertCenterHandler(t, nil)
	for name, req := range map[string]view.NotificationChannelRequest{
		"no name":            {Type: v1.NotificationChannelTeams, URL: "https://x"},
		"no url":             {Name: "a", Type: v1.NotificationChannelTeams},
		"bad url":            {Name: "a", Type: v1.NotificationChannelWebhook, URL: "ftp://x"},
		"teams recipients":   {Name: "a", Type: v1.NotificationChannelTeams, URL: "https://x", Recipients: []string{"a@b"}},
		"email url":          {Name: "a", Type: v1.NotificationChannelEmail, URL: "https://x"},
		"email no recipient": {Name: "a", Type: v1.NotificationChannelEmail},
		"type":               {Name: "a", Type: "sms"},
	} {
		assert.Equal(t, http.StatusBadRequest, call(t, h.CreateNotificationChannel, admin, http.MethodPost, "", "", nil, req).Code, name)
	}
	require.Equal(t, http.StatusOK, call(t, h.CreateNotificationChannel, admin, http.MethodPost, "", "", nil,
		view.NotificationChannelRequest{Name: "hook", Type: v1.NotificationChannelWebhook, URL: "https://x"}).Code)
	assert.Equal(t, http.StatusBadRequest, call(t, h.UpdateNotificationChannel, admin, http.MethodPut, "hook", "", nil,
		view.NotificationChannelRequest{Type: v1.NotificationChannelTeams}).Code)
	assert.Equal(t, http.StatusBadRequest, call(t, h.UpdateNotificationChannel, admin, http.MethodPut, "hook", "", nil,
		view.NotificationChannelRequest{Name: "other", Type: v1.NotificationChannelWebhook}).Code)
	assert.Equal(t, http.StatusNotFound, call(t, h.UpdateNotificationChannel, admin, http.MethodPut, "gone", "", nil,
		view.NotificationChannelRequest{Type: v1.NotificationChannelWebhook}).Code)
	assert.Equal(t, http.StatusBadRequest, call(t, h.UpdateNotificationChannel, admin, http.MethodPut, "hook", "", nil,
		view.NotificationChannelRequest{Type: v1.NotificationChannelWebhook, URL: "nope"}).Code)
	assert.Equal(t, http.StatusBadRequest, call(t, h.ListNotificationChannel, admin, http.MethodGet, "", "limit=0", nil, nil).Code)

	// A Secret that cannot be written takes the new channel back.
	kube.PrependReactor("create", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	rsp := call(t, h.CreateNotificationChannel, admin, http.MethodPost, "", "", nil,
		view.NotificationChannelRequest{Name: "lost", Type: v1.NotificationChannelTeams, URL: "https://x"})
	assert.Equal(t, http.StatusInternalServerError, rsp.Code)
	assert.True(t, apierrors.IsNotFound(h.Get(context.Background(), client.ObjectKey{Name: "lost"}, &v1.NotificationChannel{})))
	kube.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	// A Secret that cannot be read marks the item, and fails no read.
	rsp = call(t, h.GetNotificationChannel, admin, http.MethodGet, "hook", "", nil, nil)
	require.Equal(t, http.StatusOK, rsp.Code)
	assert.True(t, decodeAs[view.NotificationChannelItem](t, rsp.Body.Bytes()).URLUnreadable)
	list := decodeAs[view.ListNotificationChannelResponse](t, call(t, h.ListNotificationChannel, admin, http.MethodGet, "", "", nil, nil).Body.Bytes())
	assert.Equal(t, 1, list.TotalCount)
	assert.Equal(t, http.StatusInternalServerError, call(t, h.UpdateNotificationChannel, admin, http.MethodPut, "hook", "", nil,
		view.NotificationChannelRequest{Type: v1.NotificationChannelWebhook, URL: "https://y"}).Code)
	_ = schema.GroupResource{}
}

// A channel never adopts a Secret it does not own: one made first under its name, as a workspace member could
// through the secrets API before that was refused, fails the channel's creation with 409 and is left as it was, and
// one put in place of the channel's own fails its PUT before the channel changes. The secrets API refuses the names.
func TestAChannelNeverAdoptsASecret(t *testing.T) {
	h, admin, kube := newAlertCenterHandler(t, nil)
	ctx := context.Background()
	planted := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: channelSecretPrefix + "ops", Namespace: common.PrimusSafeNamespace,
		Labels: map[string]string{v1.UserIdLabel: "member"}}, Data: map[string][]byte{"url": []byte("https://member.example/")}}
	_, err := kube.CoreV1().Secrets(common.PrimusSafeNamespace).Create(ctx, planted, metav1.CreateOptions{})
	require.NoError(t, err)
	rsp := call(t, h.CreateNotificationChannel, admin, http.MethodPost, "", "", nil,
		view.NotificationChannelRequest{Name: "ops", Type: v1.NotificationChannelTeams, URL: "https://hooks.example/ops"})
	assert.Equal(t, http.StatusConflict, rsp.Code, rsp.Body.String())
	assert.True(t, apierrors.IsNotFound(h.Get(ctx, client.ObjectKey{Name: "ops"}, &v1.NotificationChannel{})))
	kept := channelSecret(t, kube, "ops")
	assert.Equal(t, "https://member.example/", string(kept.Data["url"]))
	assert.Empty(t, kept.OwnerReferences)

	require.Equal(t, http.StatusOK, call(t, h.CreateNotificationChannel, admin, http.MethodPost, "", "", nil,
		view.NotificationChannelRequest{Name: "infra", Type: v1.NotificationChannelTeams, URL: "https://hooks.example/infra"}).Code)
	require.NoError(t, kube.CoreV1().Secrets(common.PrimusSafeNamespace).Delete(ctx, channelSecretPrefix+"infra", metav1.DeleteOptions{}))
	planted.Name = channelSecretPrefix + "infra"
	_, err = kube.CoreV1().Secrets(common.PrimusSafeNamespace).Create(ctx, planted, metav1.CreateOptions{})
	require.NoError(t, err)
	rsp = call(t, h.UpdateNotificationChannel, admin, http.MethodPut, "infra", "", nil,
		view.NotificationChannelRequest{Type: v1.NotificationChannelTeams, URL: "https://hooks.example/infra-2", Disabled: true})
	assert.Equal(t, http.StatusConflict, rsp.Code, rsp.Body.String())
	ch := &v1.NotificationChannel{}
	require.NoError(t, h.Get(ctx, client.ObjectKey{Name: "infra"}, ch))
	assert.False(t, ch.Spec.Disabled, "the channel changed although its address was not written")

	for _, name := range []string{channelSecretPrefix + "infra", channelSecretPrefix + "new"} {
		_, err = h.createSecretImpl(ctx, &view.CreateSecretRequest{Name: name, Type: v1.SecretGeneral}, admin)
		assert.True(t, apierrors.IsForbidden(err), "create %s: %v", name, err)
		assert.True(t, apierrors.IsForbidden(h.deleteSecretImpl(ctx, name, admin)), "delete %s", name)
	}
	assert.NoError(t, refuseChannelSecret("notification-other"))
}

// A PUT writes the address before the channel, so a Secret that cannot be written leaves the channel as it was.
// A PUT that carries the version it read is refused once the channel changed since; one without it is not. A
// channel can be made a default one, and a PUT that leaves default out keeps it.
func TestNotificationChannelPutOrderVersionAndDefault(t *testing.T) {
	h, admin, kube := newAlertCenterHandler(t, nil)
	isTrue, isFalse := true, false
	rsp := call(t, h.CreateNotificationChannel, admin, http.MethodPost, "", "", nil,
		view.NotificationChannelRequest{Name: "hook", Type: v1.NotificationChannelWebhook, URL: "https://x", Default: &isTrue})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	read := decodeAs[view.NotificationChannelItem](t, rsp.Body.Bytes())
	assert.True(t, read.Default)

	rsp = call(t, h.UpdateNotificationChannel, admin, http.MethodPut, "hook", "", nil,
		view.NotificationChannelRequest{Type: v1.NotificationChannelWebhook, ResourceVersion: read.ResourceVersion})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.True(t, decodeAs[view.NotificationChannelItem](t, rsp.Body.Bytes()).Default, "a PUT without default keeps it")
	rsp = call(t, h.UpdateNotificationChannel, admin, http.MethodPut, "hook", "", nil,
		view.NotificationChannelRequest{Type: v1.NotificationChannelWebhook, Disabled: true, ResourceVersion: read.ResourceVersion})
	assert.Equal(t, http.StatusConflict, rsp.Code, "a stale version: %s", rsp.Body.String())
	rsp = call(t, h.UpdateNotificationChannel, admin, http.MethodPut, "hook", "", nil,
		view.NotificationChannelRequest{Type: v1.NotificationChannelWebhook, Default: &isFalse})
	require.Equal(t, http.StatusOK, rsp.Code)
	assert.False(t, decodeAs[view.NotificationChannelItem](t, rsp.Body.Bytes()).Default)

	kube.PrependReactor("update", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	rsp = call(t, h.UpdateNotificationChannel, admin, http.MethodPut, "hook", "", nil,
		view.NotificationChannelRequest{Type: v1.NotificationChannelWebhook, URL: "https://y", Disabled: true})
	assert.Equal(t, http.StatusInternalServerError, rsp.Code)
	ch := &v1.NotificationChannel{}
	require.NoError(t, h.Get(context.Background(), client.ObjectKey{Name: "hook"}, ch))
	assert.False(t, ch.Spec.Disabled)
}

// A PUT refused for a stale version, or by admission, leaves the Secret as it was: both are checked before the address
// is written, the latter by a dry run of the update.
func TestNotificationChannelRefusedPutWritesNoAddress(t *testing.T) {
	h, admin, kube := newAlertCenterHandler(t, nil)
	rsp := call(t, h.CreateNotificationChannel, admin, http.MethodPost, "", "", nil,
		view.NotificationChannelRequest{Name: "hook", Type: v1.NotificationChannelWebhook, URL: "https://hooks.example/1"})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	stale := decodeAs[view.NotificationChannelItem](t, rsp.Body.Bytes()).ResourceVersion
	require.Equal(t, http.StatusOK, call(t, h.UpdateNotificationChannel, admin, http.MethodPut, "hook", "", nil,
		view.NotificationChannelRequest{Type: v1.NotificationChannelWebhook, Disabled: true}).Code)

	rsp = call(t, h.UpdateNotificationChannel, admin, http.MethodPut, "hook", "", nil,
		view.NotificationChannelRequest{Type: v1.NotificationChannelWebhook, URL: "https://hooks.example/2", ResourceVersion: stale})
	assert.Equal(t, http.StatusConflict, rsp.Code)
	assert.Equal(t, "https://hooks.example/1", string(channelSecret(t, kube, "hook").Data["url"]), "a stale PUT wrote the address")

	h.Client = interceptor.NewClient(h.Client.(client.WithWatch), interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			uo := &client.UpdateOptions{}
			uo.ApplyOptions(opts)
			if len(uo.DryRun) > 0 {
				return apierrors.NewBadRequest("spec.defaultTemplate: NotificationTemplate missing does not exist")
			}
			return c.Update(ctx, obj, opts...)
		}})
	rsp = call(t, h.UpdateNotificationChannel, admin, http.MethodPut, "hook", "", nil,
		view.NotificationChannelRequest{Type: v1.NotificationChannelWebhook, URL: "https://hooks.example/3", DefaultTemplate: "missing"})
	assert.Equal(t, http.StatusBadRequest, rsp.Code)
	assert.Equal(t, "https://hooks.example/1", string(channelSecret(t, kube, "hook").Data["url"]), "a refused PUT wrote the address")
}

// The version a PUT carries is compared by the API server, not against the handler's read: a read one write behind,
// as a cache can be, does not refuse the version the last PUT answered.
func TestNotificationChannelVersionIsComparedByTheServer(t *testing.T) {
	h, admin, _ := newAlertCenterHandler(t, nil)
	rsp := call(t, h.CreateNotificationChannel, admin, http.MethodPost, "", "", nil,
		view.NotificationChannelRequest{Name: "hook", Type: v1.NotificationChannelWebhook, URL: "https://hooks.example/1"})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	behind := &v1.NotificationChannel{}
	require.NoError(t, h.Get(context.Background(), client.ObjectKey{Name: "hook"}, behind))
	rsp = call(t, h.UpdateNotificationChannel, admin, http.MethodPut, "hook", "", nil,
		view.NotificationChannelRequest{Type: v1.NotificationChannelWebhook, Disabled: true})
	require.Equal(t, http.StatusOK, rsp.Code)
	latest := decodeAs[view.NotificationChannelItem](t, rsp.Body.Bytes()).ResourceVersion

	h.Client = interceptor.NewClient(h.Client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if ch, ok := obj.(*v1.NotificationChannel); ok {
				behind.DeepCopyInto(ch)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		}})
	rsp = call(t, h.UpdateNotificationChannel, admin, http.MethodPut, "hook", "", nil,
		view.NotificationChannelRequest{Type: v1.NotificationChannelWebhook, ResourceVersion: latest})
	assert.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
}

// Deleting a channel deletes the Secret it owns, so the name can be created again at once; a Secret of another owner
// is left, and is the only Secret the reservation leaves to a platform operator. The other paths that resolve a
// Secret by name refuse a channel's.
func TestDeletingAChannelFreesItsName(t *testing.T) {
	h, admin, kube := newAlertCenterHandler(t, nil)
	create := func() int {
		return call(t, h.CreateNotificationChannel, admin, http.MethodPost, "", "", nil,
			view.NotificationChannelRequest{Name: "ops", Type: v1.NotificationChannelTeams, URL: "https://hooks.example/ops"}).Code
	}
	require.Equal(t, http.StatusOK, create())
	require.Equal(t, http.StatusOK, call(t, h.DeleteNotificationChannel, admin, http.MethodDelete, "ops", "", nil, nil).Code)
	assert.Nil(t, channelSecret(t, kube, "ops"))
	require.Equal(t, http.StatusOK, create(), "the name is free again")

	_, err := h.getAdminSecret(context.Background(), channelSecretPrefix+"ops")
	assert.True(t, apierrors.IsForbidden(err), "getAdminSecret: %v", err)

	rsp := call(t, h.CreateNotificationChannel, admin, http.MethodPost, "", "", nil,
		view.NotificationChannelRequest{Name: "taken", Type: v1.NotificationChannelTeams, URL: "https://hooks.example/t"})
	require.Equal(t, http.StatusOK, rsp.Code)
	other := channelSecret(t, kube, "taken")
	other.OwnerReferences = nil
	_, err = kube.CoreV1().Secrets(common.PrimusSafeNamespace).Update(context.Background(), other, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, call(t, h.DeleteNotificationChannel, admin, http.MethodDelete, "taken", "", nil, nil).Code)
	assert.NotNil(t, channelSecret(t, kube, "taken"), "a Secret the channel does not own is left")
	rsp = call(t, h.CreateNotificationChannel, admin, http.MethodPost, "", "", nil,
		view.NotificationChannelRequest{Name: "taken", Type: v1.NotificationChannelTeams, URL: "https://hooks.example/t"})
	assert.Equal(t, http.StatusConflict, rsp.Code)
	assert.Contains(t, rsp.Body.String(), "a platform operator has to remove it")
}

// A rule PUT that carries the generation it read is refused once the spec changed since, and not for the
// controller's writes of the status; a template PUT that carries its version is refused once it changed.
func TestAlertCenterPutRefusesAStaleVersion(t *testing.T) {
	h, admin, _ := newAlertCenterHandler(t, nil)
	rsp := call(t, h.CreateAlertRule, admin, http.MethodPost, "", "", nil, metricRuleRequest("gpu-hang"))
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	// The fake client moves no generation; the API server moves it on a spec change.
	rule := &v1.AlertRule{}
	require.NoError(t, h.Get(context.Background(), client.ObjectKey{Name: "gpu-hang"}, rule))
	rule.Generation = 4
	require.NoError(t, h.Update(context.Background(), rule))
	// A status write, as the controller makes, moves the version and not the generation.
	rule.Status.ObservedGeneration = 4
	require.NoError(t, h.Update(context.Background(), rule))
	read := decodeAs[view.AlertRuleItem](t, call(t, h.GetAlertRule, admin, http.MethodGet, "gpu-hang", "", nil, nil).Body.Bytes())
	require.Equal(t, int64(4), read.Generation)
	first := metricRuleRequest("")
	first.Disabled, first.Generation = true, read.Generation
	require.Equal(t, http.StatusOK, call(t, h.UpdateAlertRule, admin, http.MethodPut, "gpu-hang", "", nil, first).Code,
		"a status write since the read does not refuse it")
	first.Generation = 3
	assert.Equal(t, http.StatusConflict, call(t, h.UpdateAlertRule, admin, http.MethodPut, "gpu-hang", "", nil, first).Code)

	rsp = call(t, h.CreateNotificationTemplate, admin, http.MethodPost, "", "", nil,
		view.NotificationTemplateRequest{Name: "plain", ChannelType: v1.NotificationChannelWebhook, Body: "{{.Title}}"})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	tmplVersion := decodeAs[view.NotificationTemplateItem](t, rsp.Body.Bytes()).ResourceVersion
	edit := view.NotificationTemplateRequest{ChannelType: v1.NotificationChannelWebhook, Body: "{{.AlertName}}", ResourceVersion: tmplVersion}
	require.Equal(t, http.StatusOK, call(t, h.UpdateNotificationTemplate, admin, http.MethodPut, "plain", "", nil, edit).Code)
	assert.Equal(t, http.StatusConflict, call(t, h.UpdateNotificationTemplate, admin, http.MethodPut, "plain", "", nil, edit).Code)
}

// A test message renders the sample alert with the channel's template, is posted once, and is recorded.
func TestNotificationChannelTest(t *testing.T) {
	ctrl := gomock.NewController(t)
	db := mockdb.NewMockInterface(ctrl)
	tmpl := &v1.NotificationTemplate{ObjectMeta: metav1.ObjectMeta{Name: "card"}, Spec: v1.NotificationTemplateSpec{
		ChannelType: v1.NotificationChannelWebhook, Format: v1.NotificationTemplateJSON, Body: `{"t":{{.Title | json}}}`}}
	h, admin, _ := newAlertCenterHandler(t, db, tmpl)
	var posted []string
	saved := postTest
	postTest = func(_ context.Context, address, contentType, body string) (int, error) {
		posted = append(posted, address+" "+contentType+" "+body)
		if address == "https://down" {
			return 503, errors.New("status 503")
		}
		return 200, nil
	}
	defer func() { postTest = saved }()
	var recorded []*dbmodel.Notification
	db.EXPECT().SubmitNotification(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, n *dbmodel.Notification) error {
		// Recorded on a context of its own, which the test message's timeout has not ended.
		_, bounded := ctx.Deadline()
		assert.True(t, bounded)
		assert.NoError(t, ctx.Err())
		recorded = append(recorded, n)
		return nil
	}).AnyTimes()

	require.Equal(t, http.StatusOK, call(t, h.CreateNotificationChannel, admin, http.MethodPost, "", "", nil,
		view.NotificationChannelRequest{Name: "hook", Type: v1.NotificationChannelWebhook, URL: "https://hooks.example/a", DefaultTemplate: "card"}).Code)
	rsp := call(t, h.TestNotificationChannel, admin, http.MethodPost, "hook", "", nil, nil)
	assert.Equal(t, view.TestNotificationChannelResponse{Delivered: true, StatusCode: 200}, decodeAs[view.TestNotificationChannelResponse](t, rsp.Body.Bytes()))
	assert.Equal(t, []string{`https://hooks.example/a application/json {"t":"[TEST] notification channel hook"}`}, posted)
	require.Len(t, recorded, 1)
	assert.Equal(t, []string{"alert", "test", "hook", "sent", "http"}, []string{recorded[0].Topic, recorded[0].Kind, recorded[0].Channel,
		recorded[0].Status, recorded[0].Method})
	assert.False(t, recorded[0].SentAt.IsZero())

	require.Equal(t, http.StatusOK, call(t, h.UpdateNotificationChannel, admin, http.MethodPut, "hook", "", nil,
		view.NotificationChannelRequest{Type: v1.NotificationChannelWebhook, URL: "https://down"}).Code)
	rsp = call(t, h.TestNotificationChannel, admin, http.MethodPost, "hook", "", nil, nil)
	assert.Equal(t, view.TestNotificationChannelResponse{StatusCode: 503, Error: "status 503"}, decodeAs[view.TestNotificationChannelResponse](t, rsp.Body.Bytes()))
	assert.Equal(t, "failed", recorded[1].Status)

	db.EXPECT().CreateEmailOutbox(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, o *dbmodel.EmailOutbox) error {
		assert.Equal(t, []string{"oncall@example.com"}, []string(o.Recipients))
		assert.Contains(t, o.HTMLContent, "<html>")
		return nil
	})
	require.Equal(t, http.StatusOK, call(t, h.CreateNotificationChannel, admin, http.MethodPost, "", "", nil,
		view.NotificationChannelRequest{Name: "mail", Type: v1.NotificationChannelEmail, Recipients: []string{"oncall@example.com"}}).Code)
	rsp = call(t, h.TestNotificationChannel, admin, http.MethodPost, "mail", "", nil, nil)
	assert.True(t, decodeAs[view.TestNotificationChannelResponse](t, rsp.Body.Bytes()).Delivered)
	assert.Equal(t, "email_relay", recorded[2].Method)

	// A channel whose Secret is gone has no address.
	require.NoError(t, h.clientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Delete(context.Background(), channelSecretPrefix+"hook", metav1.DeleteOptions{}))
	rsp = call(t, h.TestNotificationChannel, admin, http.MethodPost, "hook", "", nil, nil)
	assert.Equal(t, "the channel has no address", decodeAs[view.TestNotificationChannelResponse](t, rsp.Body.Bytes()).Error)
	assert.Equal(t, http.StatusNotFound, call(t, h.TestNotificationChannel, admin, http.MethodPost, "gone", "", nil, nil).Code)

	// Without a database the message is still sent, and a mail cannot be queued.
	h.dbClient = nil
	rsp = call(t, h.TestNotificationChannel, admin, http.MethodPost, "mail", "", nil, nil)
	assert.Equal(t, "no database to queue the mail in", decodeAs[view.TestNotificationChannelResponse](t, rsp.Body.Bytes()).Error)
}

// A test message is posted once with its content type; a status of 300 or above fails it.
func TestPostTest(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		w.WriteHeader(status)
	}))
	defer srv.Close()
	code, err := postTest(context.Background(), srv.URL, "application/json", "{}")
	assert.NoError(t, err)
	assert.Equal(t, http.StatusOK, code)
	status = http.StatusBadGateway
	code, err = postTest(context.Background(), srv.URL, "application/json", "{}")
	assert.EqualError(t, err, "status 502")
	assert.Equal(t, http.StatusBadGateway, code)
	_, err = postTest(context.Background(), "http://127.0.0.1:1", "text/plain", "x")
	assert.Error(t, err)
	_, err = postTest(context.Background(), "://bad", "text/plain", "x")
	assert.Error(t, err)

	// A redirect is not followed: the move is a failure, and the target is not posted to.
	moved := 0
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { moved++ }))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, http.StatusFound) }))
	defer redirect.Close()
	code, err = postTest(context.Background(), redirect.URL, "text/plain", "x")
	assert.EqualError(t, err, "status 302")
	assert.Equal(t, http.StatusFound, code)
	assert.Zero(t, moved)

	// The address, whose path or query carries the channel's credential, is not in the error.
	for _, address := range []string{"http://127.0.0.1:1/webhook/T0KEN?code=S3CRET", "http://exa\x7fmple.com/webhook/T0KEN?code=S3CRET"} {
		_, err = postTest(context.Background(), address, "text/plain", "x")
		require.Error(t, err, address)
		assert.NotContains(t, err.Error(), "T0KEN", address)
		assert.NotContains(t, err.Error(), "S3CRET", address)
	}
}

// Templates are written and read with their references; one in use cannot be deleted, and a preview renders an
// unsaved template from the sample alert.
func TestNotificationTemplates(t *testing.T) {
	h, admin, _ := newAlertCenterHandler(t, nil,
		&v1.NotificationChannel{ObjectMeta: metav1.ObjectMeta{Name: "teams-infra"}, Spec: v1.NotificationChannelSpec{Type: v1.NotificationChannelTeams, DefaultTemplate: "card"}},
		&v1.AlertRule{ObjectMeta: metav1.ObjectMeta{Name: "gpu-hang"}, Spec: v1.AlertRuleSpec{Notification: &v1.AlertNotification{Template: "card"}}},
		&v1.FaultRule{ObjectMeta: metav1.ObjectMeta{Name: "node-lost"}, Spec: v1.FaultRuleSpec{Notification: &v1.FaultNotification{Template: "card"}}})
	body := `{"t":{{.Title | json}}}`
	rsp := call(t, h.CreateNotificationTemplate, admin, http.MethodPost, "", "", nil,
		view.NotificationTemplateRequest{Name: "card", ChannelType: v1.NotificationChannelTeams, Format: v1.NotificationTemplateJSON, Body: body})
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.Equal(t, []string{"gpu-hang", "node-lost", "teams-infra"}, decodeAs[view.NotificationTemplateItem](t, rsp.Body.Bytes()).References)
	require.Equal(t, http.StatusOK, call(t, h.CreateNotificationTemplate, admin, http.MethodPost, "", "", nil,
		view.NotificationTemplateRequest{Name: "plain", ChannelType: v1.NotificationChannelWebhook, Body: "{{.Title}}"}).Code)
	assert.Equal(t, http.StatusBadRequest, call(t, h.CreateNotificationTemplate, admin, http.MethodPost, "", "", nil,
		view.NotificationTemplateRequest{ChannelType: v1.NotificationChannelWebhook, Body: "x"}).Code)

	list := decodeAs[view.ListNotificationTemplateResponse](t, call(t, h.ListNotificationTemplate, admin, http.MethodGet, "", "channelType=webhook", nil, nil).Body.Bytes())
	require.Equal(t, 1, list.TotalCount)
	assert.Equal(t, v1.NotificationTemplateText, list.Items[0].Format)
	got := decodeAs[view.NotificationTemplateItem](t, call(t, h.GetNotificationTemplate, admin, http.MethodGet, "card", "", nil, nil).Body.Bytes())
	assert.Equal(t, body, got.Body)

	rsp = call(t, h.UpdateNotificationTemplate, admin, http.MethodPut, "plain", "", nil,
		view.NotificationTemplateRequest{ChannelType: v1.NotificationChannelWebhook, Format: v1.NotificationTemplateText, Body: "{{.AlertName}}"})
	require.Equal(t, http.StatusOK, rsp.Code)
	assert.Equal(t, "{{.AlertName}}", decodeAs[view.NotificationTemplateItem](t, rsp.Body.Bytes()).Body)
	assert.Equal(t, http.StatusBadRequest, call(t, h.UpdateNotificationTemplate, admin, http.MethodPut, "plain", "", nil,
		view.NotificationTemplateRequest{ChannelType: v1.NotificationChannelTeams, Body: "x"}).Code)
	assert.Equal(t, http.StatusBadRequest, call(t, h.UpdateNotificationTemplate, admin, http.MethodPut, "plain", "", nil,
		view.NotificationTemplateRequest{Name: "card", ChannelType: v1.NotificationChannelWebhook, Body: "x"}).Code)
	assert.Equal(t, http.StatusNotFound, call(t, h.UpdateNotificationTemplate, admin, http.MethodPut, "gone", "", nil,
		view.NotificationTemplateRequest{ChannelType: v1.NotificationChannelWebhook, Body: "x"}).Code)

	rsp = call(t, h.DeleteNotificationTemplate, admin, http.MethodDelete, "card", "", nil, nil)
	assert.Equal(t, http.StatusConflict, rsp.Code)
	assert.Equal(t, "Primus.00012", errorCode(t, rsp.Body.Bytes()))
	require.Equal(t, http.StatusOK, call(t, h.DeleteNotificationTemplate, admin, http.MethodDelete, "plain", "", nil, nil).Code)
	assert.Equal(t, http.StatusNotFound, call(t, h.DeleteNotificationTemplate, admin, http.MethodDelete, "plain", "", nil, nil).Code)
	assert.Equal(t, http.StatusNotFound, call(t, h.GetNotificationTemplate, admin, http.MethodGet, "plain", "", nil, nil).Code)
	assert.Equal(t, http.StatusBadRequest, call(t, h.ListNotificationTemplate, admin, http.MethodGet, "", "limit=0", nil, nil).Code)

	preview := decodeAs[view.PreviewNotificationTemplateResponse](t, call(t, h.PreviewNotificationTemplate, admin, http.MethodPost, "", "", nil,
		view.PreviewNotificationTemplateRequest{ChannelType: v1.NotificationChannelTeams, Format: v1.NotificationTemplateJSON,
			Body: `{"t":{{.Title | json}},"c":{{.SeverityColor | json}},"m":{{.Message | json}}}`,
			Alert: map[string]string{"state": "resolved", "severity": "warning", "alertName": "disk-full", "cluster": "c2",
				"nodeName": "n1", "workloadId": "w", "component": "disk", "message": "x"}}).Body.Bytes())
	assert.Equal(t, view.PreviewNotificationTemplateResponse{Rendered: `{"t":"[RESOLVED] disk-full","c":"good","m":"x"}`, Valid: true,
		Errors: []string{}}, preview)
	preview = decodeAs[view.PreviewNotificationTemplateResponse](t, call(t, h.PreviewNotificationTemplate, admin, http.MethodPost, "", "", nil,
		view.PreviewNotificationTemplateRequest{ChannelType: v1.NotificationChannelTeams, Format: v1.NotificationTemplateJSON,
			Body: `{"m":"{{.Message}}"}`}).Body.Bytes())
	assert.False(t, preview.Valid)
	assert.Contains(t, preview.Errors[0], "not valid JSON")
	preview = decodeAs[view.PreviewNotificationTemplateResponse](t, call(t, h.PreviewNotificationTemplate, admin, http.MethodPost, "", "", nil,
		view.PreviewNotificationTemplateRequest{Body: `{{.Title}}`}).Body.Bytes())
	assert.Equal(t, "[FIRING] gpu-hang", preview.Rendered)
}

// The delivery records are read from the notification table, newest first, with their outcome.
func TestNotificationDeliveries(t *testing.T) {
	ctrl := gomock.NewController(t)
	db := mockdb.NewMockInterface(ctrl)
	h, admin, _ := newAlertCenterHandler(t, db)
	sent := time.Date(2026, 12, 9, 8, 0, 5, 0, time.UTC)
	db.EXPECT().ListDeliveries(gomock.Any(), "alert", dbclient.DeliveryFilter{Name: "ccs300.3f9c2a71d4e8b605", Channel: "teams-infra",
		Status: "sent", Kind: "alert", Since: alertNow.Add(-7 * 24 * time.Hour), Limit: 10, Offset: 5}).Return([]*dbmodel.Notification{
		{ID: 8812, Name: "ccs300.3f9c2a71d4e8b605", Kind: "alert", Channel: "teams-infra", Status: "sent", SentAt: sent, CreatedAt: sent,
			Data: dbmodel.ExtType{"state": "firing", "statusCode": float64(200), "attempts": float64(1)}},
		{ID: 8813, Name: "ccs300.3f9c2a71d4e8b605", Kind: "alert", CreatedAt: sent,
			Data: dbmodel.ExtType{"state": "firing", "recipients": []interface{}{"alice@example.com"}}},
	}, int64(12), nil)
	rsp := call(t, h.ListNotificationDelivery, admin, http.MethodGet, "",
		"alertId=ccs300.3f9c2a71d4e8b605&channel=teams-infra&status=sent&kind=alert&limit=10&offset=5", nil, nil)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	assert.Equal(t, view.ListNotificationDeliveryResponse{TotalCount: 12, Items: []view.NotificationDeliveryItem{
		{ID: "8812", AlertID: "ccs300.3f9c2a71d4e8b605", Kind: "alert", Channel: "teams-infra", State: "firing", Status: "sent",
			StatusCode: 200, Attempts: 1, Time: "2026-12-09T08:00:05"},
		{ID: "8813", AlertID: "ccs300.3f9c2a71d4e8b605", Kind: "alert", Recipient: "alice@example.com", State: "firing", Status: "pending",
			Time: "2026-12-09T08:00:05"},
	}}, decodeAs[view.ListNotificationDeliveryResponse](t, rsp.Body.Bytes()))

	since, until := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	db.EXPECT().ListDeliveries(gomock.Any(), "alert", dbclient.DeliveryFilter{Since: since, Until: until, Limit: 100}).Return(nil, int64(0), nil)
	rsp = call(t, h.ListNotificationDelivery, admin, http.MethodGet, "", "since=2026-12-01T00:00:00&until=2026-12-02T00:00:00Z", nil, nil)
	assert.Equal(t, `{"totalCount":0,"items":[]}`, rsp.Body.String())

	for _, q := range []string{"status=lost", "since=yesterday", "until=x", "limit=0"} {
		assert.Equal(t, http.StatusBadRequest, call(t, h.ListNotificationDelivery, admin, http.MethodGet, "", q, nil, nil).Code, q)
	}
	db.EXPECT().ListDeliveries(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, int64(0), errors.New("down"))
	assert.Equal(t, http.StatusInternalServerError, call(t, h.ListNotificationDelivery, admin, http.MethodGet, "", "", nil, nil).Code)
	h.dbClient = nil
	assert.Equal(t, http.StatusInternalServerError, call(t, h.ListNotificationDelivery, admin, http.MethodGet, "", "", nil, nil).Code)
	assert.Equal(t, 0, number("x"))
	assert.Equal(t, 3, number(3))
}

// A merged notification lists the alerts it told of, and each other alert's delivery points at it.
func TestMergedDeliveries(t *testing.T) {
	ctrl := gomock.NewController(t)
	db := mockdb.NewMockInterface(ctrl)
	h, admin, _ := newAlertCenterHandler(t, db)
	sent := time.Date(2026, 12, 9, 8, 0, 30, 0, time.UTC)
	db.EXPECT().ListDeliveries(gomock.Any(), "alert", dbclient.DeliveryFilter{Status: "merged", Since: alertNow.Add(-7 * 24 * time.Hour),
		Limit: 100}).Return([]*dbmodel.Notification{
		{ID: 9, Name: "ccs300.1", Kind: "alert", Channel: "teams-infra", Status: "sent", SentAt: sent, CreatedAt: sent,
			Data: dbmodel.ExtType{"state": "firing", "alerts": []interface{}{"ccs300.1", "ccs300.2", 3}}},
		{ID: 10, Name: "ccs300.2", Kind: "alert", Channel: "teams-infra", Status: "merged", SentAt: sent, CreatedAt: sent,
			Data: dbmodel.ExtType{"state": "firing", "mergedInto": "ccs300.1"}},
	}, int64(2), nil)
	rsp := call(t, h.ListNotificationDelivery, admin, http.MethodGet, "", "status=merged", nil, nil)
	require.Equal(t, http.StatusOK, rsp.Code, rsp.Body.String())
	got := decodeAs[view.ListNotificationDeliveryResponse](t, rsp.Body.Bytes())
	assert.Equal(t, []string{"ccs300.1", "ccs300.2"}, got.Items[0].MergedAlerts)
	assert.Empty(t, got.Items[0].MergedInto)
	assert.Equal(t, []string{"merged", "ccs300.1"}, []string{got.Items[1].Status, got.Items[1].MergedInto})
	assert.Empty(t, got.Items[1].MergedAlerts)
	assert.NotContains(t, rsp.Body.String(), `"mergedAlerts":null`)
}
