/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	dbmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	nmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/model"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic/clustercert"
)

// certNotifications keeps the notifications it is given.
type certNotifications struct {
	got []*dbmodel.Notification
}

// SubmitNotification records the notification.
func (s *certNotifications) SubmitNotification(_ context.Context, data *dbmodel.Notification) error {
	s.got = append(s.got, data)
	return nil
}

// refreshFixture is a reconciler with one ready cluster, a fake kubeconfig reader and a fake probe.
type refreshFixture struct {
	r        *ClusterReconciler
	events   *record.FakeRecorder
	mails    *certNotifications
	reads    int
	config   *rest.Config
	configs  map[string]*rest.Config
	readErr  error
	probeErr error
	storeErr error
}

// newRefreshFixture builds a ready cluster "c1" with control plane node "n1" holding certPEM.
func newRefreshFixture(t *testing.T, certPEM []byte) *refreshFixture {
	t.Helper()
	scheme, err := genMockScheme()
	require.NoError(t, err)
	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "c1"}}
	cluster.Spec.ControlPlane.Nodes = []string{"n1"}
	cluster.Status.ControlPlaneStatus = v1.ControlPlaneStatus{
		Phase:    v1.ReadyPhase,
		CertData: base64.StdEncoding.EncodeToString(certPEM),
		KeyData:  base64.StdEncoding.EncodeToString([]byte("old-key")),
		CAData:   base64.StdEncoding.EncodeToString([]byte("old-ca")),
	}
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}}
	f := &refreshFixture{events: record.NewFakeRecorder(16), mails: &certNotifications{}}
	cl := ctrlfake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1.Cluster{}).
		WithObjects(cluster, node).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResource string, obj client.Object,
				patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if f.storeErr != nil {
					return f.storeErr
				}
				return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	f.r = &ClusterReconciler{
		ClusterBaseReconciler: &ClusterBaseReconciler{Client: cl},
		recorder:              f.events,
	}
	f.r.readKubeConfig = func(_ context.Context, node *v1.Node) (*rest.Config, error) {
		f.reads++
		if config, ok := f.configs[node.Name]; ok {
			return config, nil
		}
		return f.config, f.readErr
	}
	f.r.probeCredentials = func(context.Context, *v1.Cluster, string, string, string) error {
		return f.probeErr
	}
	f.r.connectNotifier = func() clientCertNotifier { return f.mails }
	return f
}

// addUser stores a user with the given role, restriction and e-mail address.
func (f *refreshFixture) addUser(t *testing.T, name string, role v1.UserRole, restricted v1.UserRestrictedType, email string) {
	t.Helper()
	user := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: name}}
	user.Spec.Roles = []v1.UserRole{role}
	user.Spec.RestrictedType = restricted
	if email != "" {
		user.Annotations = map[string]string{v1.UserEmailAnnotation: email}
	}
	require.NoError(t, f.r.Create(context.Background(), user))
}

// addControlPlane registers one more control plane node of the cluster.
func (f *refreshFixture) addControlPlane(t *testing.T, name string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, f.r.Create(ctx, &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}))
	cluster := f.cluster(t)
	cluster.Spec.ControlPlane.Nodes = append(cluster.Spec.ControlPlane.Nodes, name)
	require.NoError(t, f.r.Update(ctx, cluster))
}

// cluster returns the stored cluster.
func (f *refreshFixture) cluster(t *testing.T) *v1.Cluster {
	t.Helper()
	cluster := &v1.Cluster{}
	require.NoError(t, f.r.Get(context.Background(), types.NamespacedName{Name: "c1"}, cluster))
	return cluster
}

// renewedConfig returns a kubeconfig whose client certificate is valid from notBefore to notAfter.
func renewedConfig(t *testing.T, notBefore, notAfter time.Time) *rest.Config {
	t.Helper()
	return &rest.Config{TLSClientConfig: rest.TLSClientConfig{
		CertData: testClientCertBetween(t, notBefore, notAfter),
		KeyData:  []byte("new-key"),
		CAData:   []byte("new-ca"),
	}}
}

// drainEvents returns the recorded events.
func (f *refreshFixture) drainEvents() []string {
	var out []string
	for {
		select {
		case e := <-f.events.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

// hasEvent reports whether an event of the given type and reason was recorded.
func hasEvent(events []string, eventType, reason string) bool {
	for _, e := range events {
		if strings.HasPrefix(e, eventType+" "+reason+" ") {
			return true
		}
	}
	return false
}

func TestClientCertDue(t *testing.T) {
	now := time.Now()
	year := 365 * 24 * time.Hour
	fresh, err := parseClientCert(base64.StdEncoding.EncodeToString(testClientCertBetween(t, now.Add(-year/2), now.Add(year/2))))
	require.NoError(t, err)
	require.False(t, clientCertDue(fresh, now))
	due, err := parseClientCert(base64.StdEncoding.EncodeToString(testClientCertBetween(t, now.Add(-year*3/4), now.Add(year/4))))
	require.NoError(t, err)
	require.True(t, clientCertDue(due, now))
}

func TestFetchKubeConfigRefreshesDueClientCert(t *testing.T) {
	now := time.Now()
	year := 365 * 24 * time.Hour
	f := newRefreshFixture(t, testClientCertBetween(t, now.Add(-300*24*time.Hour), now.Add(65*24*time.Hour)))
	f.config = renewedConfig(t, now.Add(-time.Hour), now.Add(year))

	require.NoError(t, f.r.fetchProvisionedClusterKubeConfig(context.Background(), f.cluster(t)))
	require.Equal(t, 1, f.reads)
	cps := f.cluster(t).Status.ControlPlaneStatus
	require.Equal(t, base64.StdEncoding.EncodeToString(f.config.CertData), cps.CertData)
	require.Equal(t, base64.StdEncoding.EncodeToString([]byte("new-key")), cps.KeyData)
	require.Equal(t, base64.StdEncoding.EncodeToString([]byte("new-ca")), cps.CAData)
	require.Equal(t, v1.ReadyPhase, cps.Phase)
	require.True(t, hasEvent(f.drainEvents(), "Normal", clientCertRefreshedReason))
}

func TestRefreshClientCertSkipsFreshCert(t *testing.T) {
	now := time.Now()
	f := newRefreshFixture(t, testClientCertBetween(t, now.Add(-24*time.Hour), now.Add(300*24*time.Hour)))
	f.r.refreshClientCert(context.Background(), f.cluster(t))
	require.Equal(t, 0, f.reads)
	require.Empty(t, f.drainEvents())
}

func TestRefreshClientCertKeepsCertNotRenewedOnControlPlane(t *testing.T) {
	now := time.Now()
	notAfter := now.Add(65 * 24 * time.Hour)
	f := newRefreshFixture(t, testClientCertBetween(t, now.Add(-300*24*time.Hour), notAfter))
	f.addUser(t, "admin", v1.SystemAdminRole, v1.UserNormal, "admin@example.com")
	before := f.cluster(t).Status.ControlPlaneStatus
	f.config = renewedConfig(t, now.Add(-300*24*time.Hour), notAfter)

	f.r.refreshClientCert(context.Background(), f.cluster(t))
	require.Equal(t, before, f.cluster(t).Status.ControlPlaneStatus)
	events := f.drainEvents()
	require.True(t, hasEvent(events, "Warning", clientCertRefreshFailedReason))
	require.False(t, hasEvent(events, "Warning", clientCertExpiringReason))
	require.Empty(t, f.mails.got)

	f.r.refreshClientCert(context.Background(), f.cluster(t))
	require.Equal(t, 1, f.reads, "a second attempt within the refresh interval must not read again")
}

func TestRefreshClientCertReportsExpiring(t *testing.T) {
	now := time.Now()
	f := newRefreshFixture(t, testClientCertBetween(t, now.Add(-350*24*time.Hour), now.Add(10*24*time.Hour)))
	f.readErr = errors.New("ssh refused")

	f.r.refreshClientCert(context.Background(), f.cluster(t))
	events := f.drainEvents()
	require.True(t, hasEvent(events, "Warning", clientCertRefreshFailedReason))
	require.True(t, hasEvent(events, "Warning", clientCertExpiringReason))
}

func TestRefreshClientCertKeepsCredentialsRefusedByApiserver(t *testing.T) {
	now := time.Now()
	f := newRefreshFixture(t, testClientCertBetween(t, now.Add(-300*24*time.Hour), now.Add(65*24*time.Hour)))
	before := f.cluster(t).Status.ControlPlaneStatus
	f.config = renewedConfig(t, now.Add(-time.Hour), now.Add(365*24*time.Hour))
	f.probeErr = errors.New("unauthorized")

	f.r.refreshClientCert(context.Background(), f.cluster(t))
	require.Equal(t, before, f.cluster(t).Status.ControlPlaneStatus)
	require.True(t, hasEvent(f.drainEvents(), "Warning", clientCertRefreshFailedReason))
}

func TestRefreshClientCertReplacesUnreadableCert(t *testing.T) {
	now := time.Now()
	f := newRefreshFixture(t, []byte("not a certificate"))
	f.config = renewedConfig(t, now.Add(-time.Hour), now.Add(365*24*time.Hour))

	f.r.refreshClientCert(context.Background(), f.cluster(t))
	require.Equal(t, base64.StdEncoding.EncodeToString(f.config.CertData), f.cluster(t).Status.ControlPlaneStatus.CertData)
}

func TestRefreshClientCertUsesRenewedPeerControlPlane(t *testing.T) {
	now := time.Now()
	notAfter := now.Add(65 * 24 * time.Hour)
	f := newRefreshFixture(t, testClientCertBetween(t, now.Add(-300*24*time.Hour), notAfter))
	f.addControlPlane(t, "n2")
	renewed := renewedConfig(t, now.Add(-time.Hour), now.Add(365*24*time.Hour))
	f.configs = map[string]*rest.Config{
		"n1": renewedConfig(t, now.Add(-300*24*time.Hour), notAfter),
		"n2": renewed,
	}

	f.r.refreshClientCert(context.Background(), f.cluster(t))
	require.Equal(t, 2, f.reads)
	require.Equal(t, base64.StdEncoding.EncodeToString(renewed.CertData), f.cluster(t).Status.ControlPlaneStatus.CertData)
	require.True(t, hasEvent(f.drainEvents(), "Normal", clientCertRefreshedReason))
}

func TestRefreshClientCertReportsEveryControlPlane(t *testing.T) {
	now := time.Now()
	f := newRefreshFixture(t, testClientCertBetween(t, now.Add(-300*24*time.Hour), now.Add(65*24*time.Hour)))
	f.addControlPlane(t, "n2")
	f.readErr = errors.New("ssh refused")

	f.r.refreshClientCert(context.Background(), f.cluster(t))
	require.Equal(t, 2, f.reads)
	var failed string
	for _, e := range f.drainEvents() {
		if strings.HasPrefix(e, "Warning "+clientCertRefreshFailedReason+" ") {
			failed = e
		}
	}
	require.Contains(t, failed, "n1: ssh refused")
	require.Contains(t, failed, "n2: ssh refused")
}

func TestRefreshClientCertDuringUpgrade(t *testing.T) {
	now := time.Now()
	for _, phase := range []v1.ClusterPhase{v1.UpgradingPhase, v1.UpgradeFailedPhase} {
		f := newRefreshFixture(t, testClientCertBetween(t, now.Add(-300*24*time.Hour), now.Add(65*24*time.Hour)))
		cluster := f.cluster(t)
		cluster.Status.ControlPlaneStatus.Phase = phase
		require.NoError(t, f.r.Status().Update(context.Background(), cluster))
		f.config = renewedConfig(t, now.Add(-time.Hour), now.Add(365*24*time.Hour))

		f.r.refreshClientCert(context.Background(), f.cluster(t))
		cps := f.cluster(t).Status.ControlPlaneStatus
		require.Equal(t, base64.StdEncoding.EncodeToString(f.config.CertData), cps.CertData, phase)
		require.Equal(t, phase, cps.Phase)
	}
}

func TestRefreshClientCertKeepsObjectWhenStoreFails(t *testing.T) {
	now := time.Now()
	f := newRefreshFixture(t, testClientCertBetween(t, now.Add(-300*24*time.Hour), now.Add(65*24*time.Hour)))
	f.config = renewedConfig(t, now.Add(-time.Hour), now.Add(365*24*time.Hour))
	f.storeErr = errors.New("apiserver unavailable")
	cluster := f.cluster(t)
	before := cluster.Status.ControlPlaneStatus

	f.r.refreshClientCert(context.Background(), cluster)
	require.Equal(t, before, cluster.Status.ControlPlaneStatus)
	require.Equal(t, before, f.cluster(t).Status.ControlPlaneStatus)
	require.True(t, hasEvent(f.drainEvents(), "Warning", clientCertRefreshFailedReason))
}

func TestRunBounded(t *testing.T) {
	failed := errors.New("failed")
	require.ErrorIs(t, runBounded(context.Background(), time.Minute, func() error { return failed }, func() {}), failed)

	// blocked returns a function that waits for stop, and that stop.
	blocked := func() (func() error, func()) {
		release := make(chan struct{})
		return func() error { <-release; return nil }, func() { close(release) }
	}

	// stop releases fn once the timeout passes.
	fn, stop := blocked()
	require.ErrorIs(t, runBounded(context.Background(), 10*time.Millisecond, fn, stop), errRunUnfinished)

	// stop releases fn once the context is done.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	fn, stop = blocked()
	require.ErrorIs(t, runBounded(ctx, time.Minute, fn, stop), errRunUnfinished)
}

func TestRefreshClientCertNotifiesSystemAdmins(t *testing.T) {
	viper.Set("notification.enable", true)
	t.Cleanup(viper.Reset)
	now := time.Now()
	f := newRefreshFixture(t, testClientCertBetween(t, now.Add(-350*24*time.Hour), now.Add(10*24*time.Hour)))
	f.addUser(t, "admin-b", v1.SystemAdminRole, v1.UserNormal, "b@example.com")
	f.addUser(t, "admin-a", v1.SystemAdminRole, v1.UserNormal, "a@example.com")
	f.addUser(t, "admin-dup", v1.SystemAdminRole, v1.UserNormal, "a@example.com")
	f.addUser(t, "admin-no-mail", v1.SystemAdminRole, v1.UserNormal, "")
	f.addUser(t, "admin-frozen", v1.SystemAdminRole, v1.UserFrozen, "frozen@example.com")
	f.addUser(t, "member", v1.DefaultRole, v1.UserNormal, "member@example.com")
	f.readErr = errors.New("ssh refused")

	f.r.refreshClientCert(context.Background(), f.cluster(t))
	require.Len(t, f.mails.got, 1)
	n := f.mails.got[0]
	require.Equal(t, nmodel.TopicClusterClientCert, n.Topic)
	require.True(t, strings.HasPrefix(n.UID, "cluster-client-cert-c1-"), n.UID)

	topic := &clustercert.Topic{}
	require.True(t, topic.Filter(n.Data))
	msgs, err := topic.BuildMessage(context.Background(), n.Data)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Equal(t, []string{"a@example.com", "b@example.com"}, msgs[0].Email.To)
	require.Contains(t, msgs[0].Email.Content, "c1")
	require.Contains(t, msgs[0].Email.Content, "ssh refused")
}

func TestRefreshClientCertNotifiesUnreadableCert(t *testing.T) {
	f := newRefreshFixture(t, []byte("not a certificate"))
	f.addUser(t, "admin", v1.SystemAdminRole, v1.UserNormal, "admin@example.com")
	f.readErr = errors.New("ssh refused")

	f.r.refreshClientCert(context.Background(), f.cluster(t))
	require.Len(t, f.mails.got, 1)
	require.Contains(t, f.mails.got[0].UID, "-unreadable-")
}

func TestRefreshClientCertNotificationSkipped(t *testing.T) {
	now := time.Now()
	expiring := func() *refreshFixture {
		f := newRefreshFixture(t, testClientCertBetween(t, now.Add(-350*24*time.Hour), now.Add(10*24*time.Hour)))
		f.readErr = errors.New("ssh refused")
		return f
	}

	// No system administrator has an e-mail address.
	f := expiring()
	f.addUser(t, "admin-no-mail", v1.SystemAdminRole, v1.UserNormal, "")
	f.addUser(t, "member", v1.DefaultRole, v1.UserNormal, "member@example.com")
	f.r.refreshClientCert(context.Background(), f.cluster(t))
	require.Empty(t, f.mails.got)

	// The database is not enabled.
	f = expiring()
	f.addUser(t, "admin", v1.SystemAdminRole, v1.UserNormal, "admin@example.com")
	f.r.connectNotifier = nil
	f.r.refreshClientCert(context.Background(), f.cluster(t))
	require.True(t, hasEvent(f.drainEvents(), "Warning", clientCertExpiringReason))

	// The database cannot be reached.
	f = expiring()
	f.addUser(t, "admin", v1.SystemAdminRole, v1.UserNormal, "admin@example.com")
	f.r.connectNotifier = func() clientCertNotifier { return nil }
	f.r.refreshClientCert(context.Background(), f.cluster(t))
	require.Empty(t, f.mails.got)

	// Notifications are off.
	viper.Set("notification.enable", false)
	t.Cleanup(viper.Reset)
	f = expiring()
	f.addUser(t, "admin", v1.SystemAdminRole, v1.UserNormal, "admin@example.com")
	f.r.refreshClientCert(context.Background(), f.cluster(t))
	require.Empty(t, f.mails.got)
}
