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

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// refreshFixture is a reconciler with one ready cluster, a fake kubeconfig reader and a fake probe.
type refreshFixture struct {
	r        *ClusterReconciler
	events   *record.FakeRecorder
	reads    int
	config   *rest.Config
	readErr  error
	probeErr error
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
	cl := ctrlfake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1.Cluster{}).
		WithObjects(cluster, node).Build()
	f := &refreshFixture{events: record.NewFakeRecorder(16)}
	f.r = &ClusterReconciler{
		ClusterBaseReconciler: &ClusterBaseReconciler{Client: cl},
		recorder:              f.events,
	}
	f.r.readKubeConfig = func(context.Context, []*v1.Node) (*rest.Config, error) {
		f.reads++
		return f.config, f.readErr
	}
	f.r.probeCredentials = func(context.Context, *v1.Cluster, string, string, string) error {
		return f.probeErr
	}
	return f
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
	before := f.cluster(t).Status.ControlPlaneStatus
	f.config = renewedConfig(t, now.Add(-300*24*time.Hour), notAfter)

	f.r.refreshClientCert(context.Background(), f.cluster(t))
	require.Equal(t, before, f.cluster(t).Status.ControlPlaneStatus)
	events := f.drainEvents()
	require.True(t, hasEvent(events, "Warning", clientCertRefreshFailedReason))
	require.False(t, hasEvent(events, "Warning", clientCertExpiringReason))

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
