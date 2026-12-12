/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/scheme"
	rmmetrics "github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/metrics"
)

// testClientCertPEM returns a PEM client certificate that expires at notAfter.
func testClientCertPEM(t *testing.T, notAfter time.Time) []byte {
	t.Helper()
	return testClientCertBetween(t, notAfter.Add(-24*time.Hour), notAfter)
}

// testClientCertBetween returns a PEM client certificate valid from notBefore to notAfter.
func testClientCertBetween(t *testing.T, notBefore, notAfter time.Time) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "client-a"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func testCertCluster(name, phase, certData string) *v1.Cluster {
	cluster := &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: name}}
	cluster.Status.ControlPlaneStatus.Phase = v1.ClusterPhase(phase)
	cluster.Status.ControlPlaneStatus.CertData = certData
	return cluster
}

func certSeries(t *testing.T, cluster string) (expiry float64, hasExpiry bool, invalid float64, hasInvalid bool) {
	t.Helper()
	expiry, hasExpiry = seriesValue(t, rmmetrics.ClusterClientCertExpiry, map[string]string{"cluster": cluster})
	invalid, hasInvalid = seriesValue(t, rmmetrics.ClusterClientCertInvalid, map[string]string{"cluster": cluster})
	return
}

func TestClientCertNotAfter(t *testing.T) {
	notAfter := time.Unix(1_900_000_000, 0).UTC()
	certPEM := testClientCertPEM(t, notAfter)
	got, err := clientCertNotAfter(base64.StdEncoding.EncodeToString(certPEM))
	require.NoError(t, err)
	require.True(t, got.Equal(notAfter), "got %v", got)

	// A block of another type ahead of the certificate is skipped; the first certificate is
	// the one read.
	other := testClientCertPEM(t, notAfter.Add(time.Hour))
	mixed := append(pem.EncodeToMemory(&pem.Block{Type: "EC PARAMETERS", Bytes: []byte{1}}), certPEM...)
	mixed = append(mixed, other...)
	got, err = clientCertNotAfter(base64.StdEncoding.EncodeToString(mixed))
	require.NoError(t, err)
	require.True(t, got.Equal(notAfter), "got %v", got)

	for name, data := range map[string]string{
		"empty":          "",
		"not base64":     "%%%",
		"not PEM":        base64.StdEncoding.EncodeToString([]byte("not a certificate")),
		"no certificate": base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte{1}})),
		"broken DER":     base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte{1, 2, 3}})),
	} {
		_, err := clientCertNotAfter(data)
		require.Error(t, err, name)
	}
}

func TestReportClusterClientCert(t *testing.T) {
	const cluster = "cluster-cert"
	t.Cleanup(func() { rmmetrics.DeleteClusterClientCertSeries(cluster) })
	notAfter := time.Unix(1_900_000_000, 0)
	valid := base64.StdEncoding.EncodeToString(testClientCertPEM(t, notAfter))

	reportClusterClientCert(testCertCluster(cluster, string(v1.ReadyPhase), valid))
	expiry, hasExpiry, invalid, hasInvalid := certSeries(t, cluster)
	require.True(t, hasExpiry && hasInvalid)
	require.Equal(t, float64(notAfter.Unix()), expiry)
	require.Equal(t, float64(0), invalid)

	// A certificate that does not parse is not a zero time: the expiry series goes and the
	// invalid one is 1.
	reportClusterClientCert(testCertCluster(cluster, string(v1.ReadyPhase), "%%%"))
	_, hasExpiry, invalid, hasInvalid = certSeries(t, cluster)
	require.False(t, hasExpiry)
	require.True(t, hasInvalid)
	require.Equal(t, float64(1), invalid)

	reportClusterClientCert(testCertCluster(cluster, string(v1.ReadyPhase), ""))
	_, hasExpiry, invalid, _ = certSeries(t, cluster)
	require.False(t, hasExpiry)
	require.Equal(t, float64(1), invalid)

	reportClusterClientCert(testCertCluster(cluster, string(v1.ReadyPhase), valid))
	expiry, _, invalid, _ = certSeries(t, cluster)
	require.Equal(t, float64(notAfter.Unix()), expiry)
	require.Equal(t, float64(0), invalid)

	// Being deleted, or not ready yet: no series.
	deleting := testCertCluster(cluster, string(v1.ReadyPhase), valid)
	deleting.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	reportClusterClientCert(deleting)
	_, hasExpiry, _, hasInvalid = certSeries(t, cluster)
	require.False(t, hasExpiry || hasInvalid)

	reportClusterClientCert(testCertCluster(cluster, string(v1.CreatingPhase), ""))
	_, hasExpiry, _, hasInvalid = certSeries(t, cluster)
	require.False(t, hasExpiry || hasInvalid)
}

func TestClusterReconcileRemovedClusterDeletesCertSeries(t *testing.T) {
	const cluster = "cluster-cert-removed"
	rmmetrics.SetClusterClientCertExpiry(cluster, time.Unix(1_900_000_000, 0))
	r := &ClusterReconciler{ClusterBaseReconciler: &ClusterBaseReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()}}

	_, err := r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: client.ObjectKey{Name: cluster}})
	require.NoError(t, err)
	_, hasExpiry, _, hasInvalid := certSeries(t, cluster)
	require.False(t, hasExpiry || hasInvalid)
}
