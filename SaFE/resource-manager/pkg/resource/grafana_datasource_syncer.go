/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"

	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/robustclient"
)

var grafanaDatasourceGVR = schema.GroupVersionResource{
	Group:    "grafana.integreatly.org",
	Version:  "v1beta1",
	Resource: "grafanadatasources",
}

// robustPrometheusSuffix and robustJSONSuffix name a cluster's two robust-api data sources.
const (
	robustPrometheusSuffix = "-prometheus"
	robustJSONSuffix       = "-robust-api"
)

var robustDatasourceSuffixes = []string{robustPrometheusSuffix, robustJSONSuffix}

// GrafanaDatasourceSyncer manages GrafanaDatasource CRs for data-plane clusters.
type GrafanaDatasourceSyncer struct {
	dynClient  dynamic.Interface
	namespace  string
	crdReady   bool
	crdChecked bool
	// tokenSecret is the Secret in namespace holding the global Robust service token.
	tokenSecret string
}

// NewGrafanaDatasourceSyncer creates a syncer that targets the given namespace.
func NewGrafanaDatasourceSyncer(cfg *rest.Config, namespace string) (*GrafanaDatasourceSyncer, error) {
	dc, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("create dynamic client: %w", err)
	}
	return &GrafanaDatasourceSyncer{
		dynClient:   dc,
		namespace:   namespace,
		tokenSecret: commonconfig.GetRobustServiceTokenSecret(),
	}, nil
}

func (s *GrafanaDatasourceSyncer) ensureCRD(ctx context.Context) bool {
	if s.crdChecked {
		return s.crdReady
	}
	_, err := s.dynClient.Resource(grafanaDatasourceGVR).Namespace(s.namespace).List(ctx, metav1.ListOptions{Limit: 1})
	if err != nil {
		if isNoGrafanaCRD(err) {
			klog.V(3).Infof("[grafana-syncer] GrafanaDatasource CRD not available, skipping")
		} else {
			klog.Warningf("[grafana-syncer] CRD probe failed: %v", err)
		}
		s.crdReady = false
	} else {
		s.crdReady = true
	}
	s.crdChecked = true
	return s.crdReady
}

func isNoGrafanaCRD(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "no matches for kind") ||
		strings.Contains(msg, "the server could not find the requested resource")
}

// SyncClusterDatasources creates/updates the Prometheus and JSON-API datasources
// for a data-plane cluster identified by clusterName and its robust-api endpoint.
// tokenSecretRef is the cluster's own token Secret (<namespace>/<name>), or ""
// for the global one.
func (s *GrafanaDatasourceSyncer) SyncClusterDatasources(ctx context.Context, clusterName, robustEndpoint, tokenSecretRef string) {
	if !s.ensureCRD(ctx) {
		return
	}
	tokenSecret := s.resolveTokenSecret(clusterName, tokenSecretRef)

	promName := clusterName + robustPrometheusSuffix
	promURL := strings.TrimRight(robustEndpoint, "/") + "/api/v1/vm-proxy"
	promDS := s.buildDatasource(promName, "prometheus", promURL, clusterName, clusterName, map[string]interface{}{
		"timeInterval":  "30s",
		"tlsSkipVerify": true,
	})
	withServiceToken(promDS, tokenSecret)
	if err := s.applyDatasource(ctx, promDS); err != nil {
		klog.Warningf("[grafana-syncer] sync prometheus datasource for %s: %v", clusterName, err)
	}

	jsonName := clusterName + robustJSONSuffix
	// Use the explicit name as UID for the JSON API to match future dashboard variables.
	jsonDS := s.buildDatasource(jsonName, "marcusolsson-json-datasource", robustEndpoint, clusterName, jsonName, nil)
	withServiceToken(jsonDS, tokenSecret)
	if err := s.applyDatasource(ctx, jsonDS); err != nil {
		klog.Warningf("[grafana-syncer] sync json-api datasource for %s: %v", clusterName, err)
	}
}

// resolveTokenSecret returns the name of the Secret the datasources of a
// cluster read the service token from, or "" for none. The operator resolves
// secretKeyRef in the datasource's own namespace only.
func (s *GrafanaDatasourceSyncer) resolveTokenSecret(clusterName, ref string) string {
	if ref == "" {
		if s.tokenSecret == "" {
			klog.Warningf("[grafana-syncer] no Robust service token Secret configured; "+
				"datasources of %s send no %s", clusterName, robustclient.ServiceTokenHeader)
		}
		return s.tokenSecret
	}
	namespace, name, ok := strings.Cut(ref, "/")
	if !ok || namespace != s.namespace || name == "" || strings.Contains(name, "/") {
		klog.Warningf("[grafana-syncer] cluster %s: token Secret %q is not a Secret in %s; "+
			"its datasources send no %s", clusterName, ref, s.namespace, robustclient.ServiceTokenHeader)
		return ""
	}
	return name
}

// withServiceToken makes the datasource send the service token from secretName
// as a secure custom header, so the token stays out of the CR.
func withServiceToken(ds *unstructured.Unstructured, secretName string) {
	if secretName == "" {
		return
	}
	spec := ds.Object["spec"].(map[string]interface{})
	datasource := spec["datasource"].(map[string]interface{})
	datasource["jsonData"].(map[string]interface{})["httpHeaderName1"] = robustclient.ServiceTokenHeader
	// The operator substitutes ${<key>} with the referenced Secret value.
	datasource["secureJsonData"] = map[string]interface{}{
		"httpHeaderValue1": "${" + commonconfig.RobustServiceTokenKey + "}",
	}
	spec["valuesFrom"] = []interface{}{
		map[string]interface{}{
			"targetPath": "secureJsonData.httpHeaderValue1",
			"valueFrom": map[string]interface{}{
				"secretKeyRef": map[string]interface{}{
					"name": secretName,
					"key":  commonconfig.RobustServiceTokenKey,
				},
			},
		},
	}
}

// RemoveClusterDatasources deletes the datasources this syncer created for a cluster; one of the
// same name it does not own is left.
func (s *GrafanaDatasourceSyncer) RemoveClusterDatasources(ctx context.Context, clusterName string) {
	if !s.ensureCRD(ctx) {
		return
	}
	resource := s.dynClient.Resource(grafanaDatasourceGVR).Namespace(s.namespace)
	for _, suffix := range robustDatasourceSuffixes {
		name := clusterName + suffix
		existing, err := resource.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if !errors.IsNotFound(err) {
				klog.Warningf("[grafana-syncer] get datasource %s: %v", name, err)
			}
			continue
		}
		if !syncerOwns(existing) {
			klog.Warningf("[grafana-syncer] datasource %s is not the syncer's; not deleting it", name)
			continue
		}
		err = resource.Delete(ctx, name, metav1.DeleteOptions{})
		if err != nil && !errors.IsNotFound(err) {
			klog.Warningf("[grafana-syncer] delete datasource %s: %v", name, err)
		} else if err == nil {
			klog.Infof("[grafana-syncer] deleted datasource %s", name)
		}
	}
}

// syncerOwns tells whether resource-manager's robust-api syncer wrote the data source: it carries
// the managed-by label the syncer sets, and is not the dataplane-api controller's.
func syncerOwns(obj *unstructured.Unstructured) bool {
	labels := obj.GetLabels()
	return labels["app.kubernetes.io/managed-by"] == "resource-manager" && labels[labelDatasourceSource] != datasourceSourceDP
}

func (s *GrafanaDatasourceSyncer) buildDatasource(name, dsType, url, clusterName, uid string, jsonData map[string]interface{}) *unstructured.Unstructured {
	if jsonData == nil {
		jsonData = map[string]interface{}{}
	}

	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "grafana.integreatly.org/v1beta1",
			"kind":       "GrafanaDatasource",
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": s.namespace,
				"labels": map[string]interface{}{
					"app":                          "primus-safe",
					"primus-safe.amd.com/cluster":  clusterName,
					"app.kubernetes.io/managed-by": "resource-manager",
				},
			},
			"spec": withSpecUID(map[string]interface{}{
				"allowCrossNamespaceImport": true,
				"instanceSelector": map[string]interface{}{
					"matchLabels": map[string]interface{}{
						"system": "primus-safe",
					},
				},
				"datasource": map[string]interface{}{
					"name":     name,
					"type":     dsType,
					"uid":      uid,
					"access":   "proxy",
					"url":      url,
					"jsonData": jsonData,
				},
				"resyncPeriod": "10m0s",
			}, uid),
		},
	}
}

// applyDatasource creates ds, or updates the syncer's own data source of that name when its spec or
// labels differ, writing them onto the existing object so other metadata is kept. It writes nothing
// when another data source has the uid, such as the chart's vmselect-<cluster> of
// grafana.dataClusters, or when a data source of that name is not the syncer's.
func (s *GrafanaDatasourceSyncer) applyDatasource(ctx context.Context, ds *unstructured.Unstructured) error {
	name := ds.GetName()
	uid := datasourceUID(ds)
	holder, err := s.uidHolder(ctx, uid, name)
	if err != nil {
		return fmt.Errorf("list the data sources: %w", err)
	}
	if holder != "" {
		klog.Warningf("[grafana-syncer] datasource %s has uid %s already; not writing %s", holder, uid, name)
		return nil
	}
	resource := s.dynClient.Resource(grafanaDatasourceGVR).Namespace(s.namespace)
	existing, err := resource.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if errors.IsNotFound(err) {
			if _, err = resource.Create(ctx, ds, metav1.CreateOptions{}); err != nil {
				return fmt.Errorf("create %s: %w", name, err)
			}
			klog.Infof("[grafana-syncer] created datasource %s", name)
			return nil
		}
		return fmt.Errorf("get %s: %w", name, err)
	}
	if !syncerOwns(existing) {
		klog.Warningf("[grafana-syncer] datasource %s exists and is not the syncer's; not writing it", name)
		return nil
	}
	labels := existing.GetLabels()
	labelsKept := true
	for k, v := range ds.GetLabels() {
		if labels[k] != v {
			labels[k], labelsKept = v, false
		}
	}
	spec := keepSpecUID(ds.Object["spec"].(map[string]interface{}), existing)
	if labelsKept && reflect.DeepEqual(existing.Object["spec"], spec) {
		return nil
	}
	existing.SetLabels(labels)
	existing.Object["spec"] = spec
	if _, err = resource.Update(ctx, existing, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("update %s: %w", name, err)
	}
	klog.Infof("[grafana-syncer] updated datasource %s", name)
	return nil
}

// uidHolder returns the name of a data source other than name whose uid is uid, "" when none. The
// dataplane-api data source does not count: a cluster the syncer writes for has a robust-api
// address, so the dataplane-api controller removes its own, and leaving it the uid would leave the
// cluster with no data source until another addon reconcile.
func (s *GrafanaDatasourceSyncer) uidHolder(ctx context.Context, uid, name string) (string, error) {
	if uid == "" {
		return "", nil
	}
	list, err := s.dynClient.Resource(grafanaDatasourceGVR).Namespace(s.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", err
	}
	for i := range list.Items {
		item := &list.Items[i]
		if datasourceUID(item) == uid && item.GetName() != name && item.GetLabels()[labelDatasourceSource] != datasourceSourceDP {
			return item.GetName(), nil
		}
	}
	return "", nil
}
