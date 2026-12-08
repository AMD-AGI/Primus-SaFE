/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"time"

	"k8s.io/klog/v2"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	rmmetrics "github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/metrics"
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
	if certData == "" {
		return time.Time{}, fmt.Errorf("no client certificate")
	}
	raw, err := base64.StdEncoding.DecodeString(certData)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid base64: %w", err)
	}
	for rest := raw; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			return time.Time{}, fmt.Errorf("no PEM certificate block")
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return time.Time{}, err
		}
		return cert.NotAfter, nil
	}
}
