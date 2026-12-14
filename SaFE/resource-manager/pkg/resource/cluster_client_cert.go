/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commoncluster "github.com/AMD-AIG-AIMA/SAFE/common/pkg/cluster"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic/clustercert"
	rmmetrics "github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/metrics"
)

const (
	// clientCertRefreshInterval spaces the attempts to re-read the kubeconfig of a cluster whose
	// client certificate is due.
	clientCertRefreshInterval = time.Hour
	// clientCertExpiringWindow is the remaining lifetime under which a client certificate that
	// could not be refreshed is reported as expiring.
	clientCertExpiringWindow = clustercert.Window
	// clientCertProbeTimeout bounds the check that renewed credentials reach the apiserver.
	clientCertProbeTimeout = 10 * time.Second
)

// clientCertNotifier stores a notification for the notification manager to send.
type clientCertNotifier interface {
	SubmitNotification(ctx context.Context, data *dbmodel.Notification) error
}

// Reasons of the events recorded on a Cluster about its client certificate.
const (
	clientCertRefreshedReason     = "ClientCertRefreshed"
	clientCertRefreshFailedReason = "ClientCertRefreshFailed"
	clientCertExpiringReason      = "ClientCertExpiring"
)

// reportClusterClientCert publishes when the client certificate in the status of a cluster
// expires: the certificate every data-plane client of SaFE is built from. A cluster that is not
// ready, or is being deleted, has no series; a ready one whose certificate is missing or does
// not parse is reported as invalid.
func reportClusterClientCert(cluster *v1.Cluster) {
	if !cluster.GetDeletionTimestamp().IsZero() || !cluster.IsReady() {
		rmmetrics.DeleteClusterClientCertSeries(cluster.Name)
		return
	}
	notAfter, err := clientCertNotAfter(cluster.Status.ControlPlaneStatus.CertData)
	if err != nil {
		klog.Warningf("cluster %s: the client certificate cannot be read: %v", cluster.Name, err)
		rmmetrics.SetClusterClientCertInvalid(cluster.Name)
		return
	}
	rmmetrics.SetClusterClientCertExpiry(cluster.Name, notAfter)
}

// clientCertNotAfter returns the NotAfter of the first certificate in base64-encoded PEM data,
// the leaf of the chain a client presents.
func clientCertNotAfter(certData string) (time.Time, error) {
	cert, err := parseClientCert(certData)
	if err != nil {
		return time.Time{}, err
	}
	return cert.NotAfter, nil
}

// parseClientCert returns the first certificate in base64-encoded PEM data.
func parseClientCert(certData string) (*x509.Certificate, error) {
	if certData == "" {
		return nil, fmt.Errorf("no client certificate")
	}
	raw, err := base64.StdEncoding.DecodeString(certData)
	if err != nil {
		return nil, fmt.Errorf("invalid base64: %w", err)
	}
	for rest := raw; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			return nil, fmt.Errorf("no PEM certificate block")
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		return x509.ParseCertificate(block.Bytes)
	}
}

// clientCertDue reports whether a certificate has less than a third of its lifetime left at now.
func clientCertDue(cert *x509.Certificate, now time.Time) bool {
	return cert.NotAfter.Sub(now) < cert.NotAfter.Sub(cert.NotBefore)/3
}

// refreshClientCert re-reads the kubeconfig of a ready cluster from its control plane when the
// client certificate in its status is due or unreadable, and stores the renewed credentials once
// they reach the apiserver. Attempts are spaced by clientCertRefreshInterval. A failed attempt
// changes nothing and is recorded as a Warning event, with another one when the certificate
// expires within clientCertExpiringWindow.
func (r *ClusterReconciler) refreshClientCert(ctx context.Context, cluster *v1.Cluster) {
	if !cluster.IsReady() || !cluster.GetDeletionTimestamp().IsZero() {
		return
	}
	now := time.Now()
	current, err := parseClientCert(cluster.Status.ControlPlaneStatus.CertData)
	if err == nil && !clientCertDue(current, now) {
		return
	}
	if last, ok := r.clientCertAttempts.Load(cluster.Name); ok && now.Sub(last.(time.Time)) < clientCertRefreshInterval {
		return
	}
	r.clientCertAttempts.Store(cluster.Name, now)

	if err = r.renewClientCert(ctx, cluster, current); err == nil {
		return
	}
	klog.Warningf("cluster %s: the client certificate is not refreshed: %v", cluster.Name, err)
	r.recordClusterEvent(cluster, corev1.EventTypeWarning, clientCertRefreshFailedReason,
		fmt.Sprintf("The client certificate is not refreshed: %v", err))
	switch {
	case current == nil:
		r.recordClusterEvent(cluster, corev1.EventTypeWarning, clientCertExpiringReason,
			"The client certificate cannot be read")
	case current.NotAfter.Sub(now) < clientCertExpiringWindow:
		r.recordClusterEvent(cluster, corev1.EventTypeWarning, clientCertExpiringReason,
			fmt.Sprintf("The client certificate expires at %s", current.NotAfter.UTC().Format(time.RFC3339)))
	default:
		return
	}
	r.notifyClientCertExpiring(ctx, cluster, current, err, now)
}

// notifyClientCertExpiring submits an e-mail to the system administrators about a client
// certificate that is not refreshed and is expiring or unreadable. clustercert.UID bounds how
// often it is sent. It does nothing when notifications or the database are off; failures are only
// logged.
func (r *ClusterReconciler) notifyClientCertExpiring(ctx context.Context, cluster *v1.Cluster,
	current *x509.Certificate, reason error, now time.Time) {
	if r.connectNotifier == nil || !commonconfig.IsNotificationEnable() {
		return
	}
	store := r.connectNotifier()
	if store == nil {
		return
	}
	to, err := r.systemAdminEmails(ctx)
	if err != nil {
		klog.ErrorS(err, "failed to list the system administrators", "cluster", cluster.Name)
		return
	}
	if len(to) == 0 {
		klog.Warningf("cluster %s: no system administrator has an e-mail address to notify", cluster.Name)
		return
	}
	data := &clustercert.TopicData{Cluster: cluster.Name, Reason: reason.Error(), To: to}
	if current != nil {
		data.NotAfter = current.NotAfter
	}
	if err = clustercert.Submit(ctx, store, data, now); err != nil {
		klog.ErrorS(err, "failed to submit the client certificate notification", "cluster", cluster.Name)
	}
}

// systemAdminEmails returns the sorted e-mail addresses of the users that hold the system-admin
// role and are not restricted.
func (r *ClusterReconciler) systemAdminEmails(ctx context.Context) ([]string, error) {
	users := &v1.UserList{}
	if err := r.List(ctx, users); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var emails []string
	for i := range users.Items {
		user := &users.Items[i]
		if !user.IsSystemAdmin() || user.IsRestricted() {
			continue
		}
		if email := v1.GetUserEmail(user); email != "" && !seen[email] {
			seen[email] = true
			emails = append(emails, email)
		}
	}
	sort.Strings(emails)
	return emails, nil
}

// clientCredentials are the credentials of a kubeconfig, base64-encoded as in the cluster status.
type clientCredentials struct {
	certData, keyData, caData string
	notAfter                  time.Time
}

// renewClientCert reads the kubeconfig from the control planes in turn and stores the credentials
// of the first one whose client certificate expires later than current and reaches the apiserver.
// A nil current accepts any readable certificate.
func (r *ClusterReconciler) renewClientCert(ctx context.Context, cluster *v1.Cluster, current *x509.Certificate) error {
	nodes, err := r.getControllerPlaneNodes(ctx, cluster)
	if err != nil {
		return err
	}
	if len(nodes) == 0 {
		return fmt.Errorf("no control plane node")
	}
	reasons := make([]string, 0, len(nodes))
	for _, node := range nodes {
		creds, err := r.renewedCredentials(ctx, cluster, node, current)
		if err != nil {
			reasons = append(reasons, fmt.Sprintf("%s: %v", node.Name, err))
			continue
		}
		return r.storeClientCredentials(ctx, cluster, creds)
	}
	return fmt.Errorf("no control plane holds renewed credentials: %s", strings.Join(reasons, "; "))
}

// renewedCredentials reads the kubeconfig of one control plane and returns its credentials when
// the client certificate expires later than current and the apiserver accepts them.
func (r *ClusterReconciler) renewedCredentials(ctx context.Context, cluster *v1.Cluster, node *v1.Node,
	current *x509.Certificate) (*clientCredentials, error) {
	read := r.readKubeConfig
	if read == nil {
		read = r.fetchConfigFromSSH
	}
	config, err := read(ctx, node)
	if err != nil {
		return nil, err
	}
	if config == nil {
		return nil, fmt.Errorf("the kubeconfig is not readable")
	}
	creds := &clientCredentials{
		certData: base64.StdEncoding.EncodeToString(config.CertData),
		keyData:  base64.StdEncoding.EncodeToString(config.KeyData),
		caData:   base64.StdEncoding.EncodeToString(config.CAData),
	}
	next, err := parseClientCert(creds.certData)
	if err != nil {
		return nil, fmt.Errorf("the kubeconfig client certificate cannot be read: %w", err)
	}
	if current != nil && !next.NotAfter.After(current.NotAfter) {
		return nil, fmt.Errorf("the kubeconfig is not renewed: its client certificate expires at %s",
			next.NotAfter.UTC().Format(time.RFC3339))
	}
	if err = r.probeClientCredentials(ctx, cluster, creds.certData, creds.keyData, creds.caData); err != nil {
		return nil, fmt.Errorf("the renewed credentials are refused: %w", err)
	}
	creds.notAfter = next.NotAfter
	return creds, nil
}

// storeClientCredentials writes credentials to the cluster status. The given cluster is updated
// only after the write succeeds.
func (r *ClusterReconciler) storeClientCredentials(ctx context.Context, cluster *v1.Cluster, creds *clientCredentials) error {
	updated := cluster.DeepCopy()
	updated.Status.ControlPlaneStatus.CertData = creds.certData
	updated.Status.ControlPlaneStatus.KeyData = creds.keyData
	updated.Status.ControlPlaneStatus.CAData = creds.caData
	if err := r.Status().Patch(ctx, updated, client.MergeFrom(cluster)); err != nil {
		return fmt.Errorf("store the renewed credentials: %w", err)
	}
	updated.DeepCopyInto(cluster)
	msg := fmt.Sprintf("The client certificate is refreshed; it expires at %s", creds.notAfter.UTC().Format(time.RFC3339))
	klog.Infof("cluster %s: %s", cluster.Name, msg)
	r.recordClusterEvent(cluster, corev1.EventTypeNormal, clientCertRefreshedReason, msg)
	return nil
}

// probeClientCredentials checks that credentials are accepted by the apiserver of a cluster with
// an authenticated request.
func (r *ClusterReconciler) probeClientCredentials(ctx context.Context, cluster *v1.Cluster,
	certData, keyData, caData string) error {
	if r.probeCredentials != nil {
		return r.probeCredentials(ctx, cluster, certData, keyData, caData)
	}
	endpoint, err := commoncluster.GetEndpoint(ctx, r.Client, cluster)
	if err != nil {
		return err
	}
	var fallbacks []string
	if !commoncluster.UsesServiceEndpoint(ctx, r.Client, cluster) {
		if all := commoncluster.GetFallbackEndpoints(cluster); len(all) > 0 {
			endpoint, fallbacks = all[0], all[1:]
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, clientCertProbeTimeout)
	defer cancel()
	clientSet, _, _, err := commonclient.NewClientSetWithProbe(probeCtx, endpoint, fallbacks,
		certData, keyData, caData, true, commonclient.WithServerName(v1.GetApiserverServerName(cluster)))
	if err != nil {
		return err
	}
	_, err = clientSet.CoreV1().Nodes().List(probeCtx, metav1.ListOptions{Limit: 1})
	return err
}

// recordClusterEvent records an event on a cluster when the reconciler has a recorder.
func (r *ClusterReconciler) recordClusterEvent(cluster *v1.Cluster, eventType, reason, msg string) {
	if r.recorder != nil {
		r.recorder.Event(cluster, eventType, reason, msg)
	}
}
