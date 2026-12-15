/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

const (
	// dataplaneReaderTokenSecret is the token Secret of the dataplane-api chart's reader, a
	// ServiceAccount that may only GET dataplane-api's Prometheus routes through the service proxy.
	dataplaneReaderTokenSecret = "dataplane-api-reader-token"
	// dataplanePrometheusService is the Service of those routes alone, with its port name.
	dataplanePrometheusService = "dataplane-api-prometheus:http"
	// dataplaneReaderSecretSuffix names the copy of the reader's token and CA on the admin plane.
	dataplaneReaderSecretSuffix = "-dataplane-reader"
	// labelDatasourceSource marks the objects this reconciler owns.
	labelDatasourceSource = "primus-safe.amd.com/datasource-source"
	datasourceSourceDP    = "dataplane-api"

	dataplaneGrafanaResync     = 10 * time.Minute
	dataplaneGrafanaRetryShort = time.Minute
)

// DataplaneGrafanaReconciler gives each data plane cluster without a robust-api address a Grafana
// Prometheus data source on its dataplane-api, uid the cluster's name as SaFE's dashboards expect:
// GET queries through the cluster's kube-apiserver service proxy, with the token of the
// dataplane-api chart's reader, copied with the cluster's CA into a Secret of the admin plane. A
// cluster with a robust-api address keeps the robust-api data sources the addon controller writes,
// as its logs keep robust-api's log proxy; a uid another data source holds is left to it.
type DataplaneGrafanaReconciler struct {
	client.Client
	kube      kubernetes.Interface
	dyn       dynamic.Interface
	namespace string
	factory   func(cluster string) (*commonclient.ClientFactory, error)
	// skipped holds, per cluster, why it was last left without a data source, so the reason is
	// logged at the default level when it changes, not on every requeue.
	skipped sync.Map
}

// noteSkip logs, once per change of reason, why a cluster is left without a data source.
func (r *DataplaneGrafanaReconciler) noteSkip(cluster, reason string, err error) {
	if prev, ok := r.skipped.Swap(cluster, reason); ok && prev == reason {
		return
	}
	klog.InfoS("the cluster gets no dataplane-api Grafana data source", "cluster", cluster, "reason", reason, "err", err)
}

// clearSkip forgets a cluster's skip, logging when it had one.
func (r *DataplaneGrafanaReconciler) clearSkip(cluster string) {
	if _, ok := r.skipped.LoadAndDelete(cluster); ok {
		klog.InfoS("the cluster gets its dataplane-api Grafana data source again", "cluster", cluster)
	}
}

// SetupDataplaneGrafanaController registers the reconciler of the dataplane-api data sources.
func SetupDataplaneGrafanaController(mgr manager.Manager) error {
	kube, err := kubernetes.NewForConfig(mgr.GetConfig())
	if err != nil {
		return err
	}
	dyn, err := dynamic.NewForConfig(mgr.GetConfig())
	if err != nil {
		return err
	}
	clients := commonutils.NewObjectManagerSingleton()
	r := &DataplaneGrafanaReconciler{
		Client:    mgr.GetClient(),
		kube:      kube,
		dyn:       dyn,
		namespace: common.PrimusSafeNamespace,
		factory: func(cluster string) (*commonclient.ClientFactory, error) {
			return commonutils.GetK8sClientFactory(clients, cluster)
		},
	}
	err = ctrlruntime.NewControllerManagedBy(mgr).
		Named("dataplane-grafana").
		For(&v1.Cluster{}, builder.WithPredicates(dataplaneGrafanaPredicate())).
		Complete(r)
	if err != nil {
		return err
	}
	klog.Infof("Setup Dataplane Grafana Controller successfully")
	return nil
}

// dataplaneGrafanaPredicate admits a cluster's creation and deletion and a change of its robust-api
// address; the periodic requeue picks up dataplane-api installed or removed.
func dataplaneGrafanaPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return robustEndpoint(e.ObjectOld) != robustEndpoint(e.ObjectNew) ||
				e.ObjectOld.GetDeletionTimestamp().IsZero() != e.ObjectNew.GetDeletionTimestamp().IsZero()
		},
		DeleteFunc: func(event.DeleteEvent) bool { return true },
	}
}

func robustEndpoint(obj client.Object) string {
	return obj.GetAnnotations()[annotationRobustEndpoint]
}

// Reconcile writes, or removes, the dataplane-api data source of one cluster.
func (r *DataplaneGrafanaReconciler) Reconcile(ctx context.Context, req ctrlruntime.Request) (ctrlruntime.Result, error) {
	name := req.Name
	cluster := &v1.Cluster{}
	if err := r.Get(ctx, req.NamespacedName, cluster); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrlruntime.Result{}, err
		}
		r.skipped.Delete(name)
		return ctrlruntime.Result{}, r.remove(ctx, name)
	}
	if !cluster.DeletionTimestamp.IsZero() || robustEndpoint(cluster) != "" {
		r.skipped.Delete(name)
		return ctrlruntime.Result{}, r.remove(ctx, name)
	}
	reader, err := r.readReader(ctx, name)
	switch {
	case err != nil:
		r.noteSkip(name, "the dataplane-api reader cannot be read yet", err)
		return ctrlruntime.Result{RequeueAfter: dataplaneGrafanaRetryShort}, nil
	case reader == nil:
		r.skipped.Delete(name)
		return ctrlruntime.Result{RequeueAfter: dataplaneGrafanaResync}, r.remove(ctx, name)
	}
	taken, err := r.uidTaken(ctx, name)
	if err != nil {
		if isNoGrafanaCRD(err) {
			return ctrlruntime.Result{RequeueAfter: dataplaneGrafanaResync}, nil
		}
		return ctrlruntime.Result{}, err
	}
	if taken {
		// One uid, one data source: one written before the uid was taken goes.
		r.noteSkip(name, "another Grafana data source has the cluster's name as uid", nil)
		return ctrlruntime.Result{RequeueAfter: dataplaneGrafanaResync}, r.remove(ctx, name)
	}
	if err := r.applySecret(ctx, name, reader); err != nil {
		return ctrlruntime.Result{}, err
	}
	if err := r.applyDatasource(ctx, r.datasource(name, reader)); err != nil {
		return ctrlruntime.Result{}, err
	}
	r.clearSkip(name)
	return ctrlruntime.Result{RequeueAfter: dataplaneGrafanaResync}, nil
}

// dataplaneReader is how Grafana reaches a cluster's dataplane-api: the kube-apiserver address, the
// TLS server name to ask for there (the name a gateway passthrough routes on), how to trust it, and
// the reader's token.
type dataplaneReader struct {
	host       string
	serverName string
	ca         []byte
	insecure   bool
	token      []byte
}

// readReader returns the reader of the cluster's dataplane-api, nil when the cluster has none, and
// an error while the cluster's client or the token is not ready.
func (r *DataplaneGrafanaReconciler) readReader(ctx context.Context, cluster string) (*dataplaneReader, error) {
	factory, err := r.factory(cluster)
	if err != nil {
		return nil, err
	}
	secret, err := factory.ClientSet().CoreV1().Secrets(dataplaneclient.DefaultNamespace).
		Get(ctx, dataplaneReaderTokenSecret, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(secret.Data[corev1.ServiceAccountTokenKey]) == 0 {
		return nil, fmt.Errorf("the token of %s/%s is not issued yet", dataplaneclient.DefaultNamespace, dataplaneReaderTokenSecret)
	}
	cfg := factory.RestConfig()
	if cfg == nil || cfg.Host == "" {
		return nil, fmt.Errorf("the client of cluster %s has no address", cluster)
	}
	reader := &dataplaneReader{
		host:       strings.TrimRight(cfg.Host, "/"),
		serverName: cfg.TLSClientConfig.ServerName,
		ca:         cfg.TLSClientConfig.CAData,
		insecure:   cfg.TLSClientConfig.Insecure,
		token:      secret.Data[corev1.ServiceAccountTokenKey],
	}
	if len(reader.ca) == 0 {
		reader.ca = secret.Data[corev1.ServiceAccountRootCAKey]
	}
	return reader, nil
}

// uidTaken tells whether a data source this reconciler does not own has the cluster's name as uid.
func (r *DataplaneGrafanaReconciler) uidTaken(ctx context.Context, cluster string) (bool, error) {
	list, err := r.dyn.Resource(grafanaDatasourceGVR).Namespace(r.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, err
	}
	for _, item := range list.Items {
		uid, _, _ := unstructured.NestedString(item.Object, "spec", "datasource", "uid")
		if uid == cluster && item.GetLabels()[labelDatasourceSource] != datasourceSourceDP {
			return true, nil
		}
	}
	return false, nil
}

func dataplaneLabels(cluster string) map[string]string {
	return map[string]string{
		"app":                          "primus-safe",
		"primus-safe.amd.com/cluster":  cluster,
		"app.kubernetes.io/managed-by": "resource-manager",
		labelDatasourceSource:          datasourceSourceDP,
	}
}

// applySecret writes the reader's token and the CA Grafana trusts the cluster with.
func (r *DataplaneGrafanaReconciler) applySecret(ctx context.Context, cluster string, reader *dataplaneReader) error {
	want := map[string][]byte{"token": reader.token}
	if len(reader.ca) > 0 {
		want["ca"] = reader.ca
	}
	secrets := r.kube.CoreV1().Secrets(r.namespace)
	name := cluster + dataplaneReaderSecretSuffix
	existing, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = secrets.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: r.namespace, Labels: dataplaneLabels(cluster)},
			Type:       corev1.SecretTypeOpaque,
			Data:       want,
		}, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	if existing.Labels[labelDatasourceSource] != datasourceSourceDP {
		return fmt.Errorf("secret %s/%s exists and is not the dataplane-api reader's", r.namespace, name)
	}
	if sameData(existing.Data, want) {
		return nil
	}
	existing.Data = want
	_, err = secrets.Update(ctx, existing, metav1.UpdateOptions{})
	return err
}

func sameData(a, b map[string][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range b {
		if !bytes.Equal(a[k], v) {
			return false
		}
	}
	return true
}

// datasource builds the Prometheus data source of the cluster's dataplane-api. The reader may only
// GET, so the queries are sent with GET; the token and the CA come from the Secret through the
// operator's valuesFrom, so neither is in the object. The connection is verified as the cluster's
// own client is: SaFE builds every cluster client insecure, so in practice Grafana skips
// verification too (tlsSkipVerify), and a client with a CA, and not insecure, gets that CA. A
// server name the client asks for, as a cluster behind the gateway passthrough has, goes to
// Grafana's serverName.
func (r *DataplaneGrafanaReconciler) datasource(cluster string, reader *dataplaneReader) *unstructured.Unstructured {
	secret := cluster + dataplaneReaderSecretSuffix
	jsonData := map[string]interface{}{
		"httpMethod":      "GET",
		"timeInterval":    "30s",
		"httpHeaderName1": "Authorization",
	}
	secureJSONData := map[string]interface{}{"httpHeaderValue1": "Bearer ${token}"}
	valuesFrom := []interface{}{valueFromSecret("secureJsonData.httpHeaderValue1", secret, "token")}
	if reader.serverName != "" {
		jsonData["serverName"] = reader.serverName
	}
	switch {
	case reader.insecure:
		jsonData["tlsSkipVerify"] = true
	case len(reader.ca) > 0:
		jsonData["tlsAuthWithCACert"] = true
		secureJSONData["tlsCACert"] = "${ca}"
		valuesFrom = append(valuesFrom, valueFromSecret("secureJsonData.tlsCACert", secret, "ca"))
	}
	labels := map[string]interface{}{}
	for k, v := range dataplaneLabels(cluster) {
		labels[k] = v
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "grafana.integreatly.org/v1beta1",
		"kind":       "GrafanaDatasource",
		"metadata": map[string]interface{}{
			"name":      cluster,
			"namespace": r.namespace,
			"labels":    labels,
		},
		"spec": map[string]interface{}{
			"allowCrossNamespaceImport": true,
			"instanceSelector": map[string]interface{}{
				"matchLabels": map[string]interface{}{"system": "primus-safe"},
			},
			"datasource": map[string]interface{}{
				"name":   cluster,
				"type":   "prometheus",
				"uid":    cluster,
				"access": "proxy",
				"url": fmt.Sprintf("%s/api/v1/namespaces/%s/services/%s/proxy%s/prometheus", reader.host,
					dataplaneclient.DefaultNamespace, dataplanePrometheusService, dataplaneclient.APIPrefix),
				"jsonData":       jsonData,
				"secureJsonData": secureJSONData,
			},
			"valuesFrom":   valuesFrom,
			"resyncPeriod": "10m0s",
		},
	}}
}

func valueFromSecret(targetPath, secret, key string) map[string]interface{} {
	return map[string]interface{}{
		"targetPath": targetPath,
		"valueFrom": map[string]interface{}{
			"secretKeyRef": map[string]interface{}{"name": secret, "key": key},
		},
	}
}

// applyDatasource creates the data source, or updates it when its spec or labels differ.
func (r *DataplaneGrafanaReconciler) applyDatasource(ctx context.Context, ds *unstructured.Unstructured) error {
	resource := r.dyn.Resource(grafanaDatasourceGVR).Namespace(r.namespace)
	existing, err := resource.Get(ctx, ds.GetName(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if _, err = resource.Create(ctx, ds, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("create the data source %s: %w", ds.GetName(), err)
		}
		klog.InfoS("created the dataplane-api Grafana data source", "datasource", ds.GetName())
		return nil
	}
	if err != nil {
		return err
	}
	if existing.GetLabels()[labelDatasourceSource] != datasourceSourceDP {
		return fmt.Errorf("the data source %s exists and is not the dataplane-api one", ds.GetName())
	}
	if reflect.DeepEqual(existing.Object["spec"], ds.Object["spec"]) && reflect.DeepEqual(existing.GetLabels(), ds.GetLabels()) {
		return nil
	}
	ds.SetResourceVersion(existing.GetResourceVersion())
	if _, err = resource.Update(ctx, ds, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("update the data source %s: %w", ds.GetName(), err)
	}
	klog.InfoS("updated the dataplane-api Grafana data source", "datasource", ds.GetName())
	return nil
}

// remove deletes the cluster's dataplane-api data source and Secret, when they are this
// reconciler's.
func (r *DataplaneGrafanaReconciler) remove(ctx context.Context, cluster string) error {
	resource := r.dyn.Resource(grafanaDatasourceGVR).Namespace(r.namespace)
	ds, err := resource.Get(ctx, cluster, metav1.GetOptions{})
	switch {
	case err == nil && ds.GetLabels()[labelDatasourceSource] == datasourceSourceDP:
		if err := resource.Delete(ctx, cluster, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		klog.InfoS("deleted the dataplane-api Grafana data source", "datasource", cluster)
	case err != nil && !apierrors.IsNotFound(err) && !isNoGrafanaCRD(err):
		return err
	}
	secrets := r.kube.CoreV1().Secrets(r.namespace)
	name := cluster + dataplaneReaderSecretSuffix
	secret, err := secrets.Get(ctx, name, metav1.GetOptions{})
	switch {
	case err == nil && secret.Labels[labelDatasourceSource] == datasourceSourceDP:
		if err := secrets.Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	case err != nil && !apierrors.IsNotFound(err):
		return err
	}
	return nil
}
