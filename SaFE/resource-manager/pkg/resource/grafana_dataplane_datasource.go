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
	"regexp"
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
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/robustclient"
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
	// labelDatasourceCluster names the cluster of a data source or Secret.
	labelDatasourceCluster = "primus-safe.amd.com/cluster"
	// annotationGrafanaSkipVerify, "true" on a Cluster, makes its data source skip TLS verification,
	// for a cluster whose apiserver certificate Grafana cannot verify by its CA and server name.
	annotationGrafanaSkipVerify = "primus-safe.amd.com/grafana-tls-skip-verify"
	// apiserverServiceName is a name every kube-apiserver certificate carries.
	apiserverServiceName = "kubernetes.default.svc"

	dataplaneGrafanaResync     = 10 * time.Minute
	dataplaneGrafanaRetryShort = time.Minute
	// dataplaneGrafanaRetryRemoval is how soon a cluster is looked at again while grafana-operator
	// removes the robust-api data source that has its uid.
	dataplaneGrafanaRetryRemoval = 5 * time.Second
)

// robustView is what robust discovery tells of a cluster: its robust-api client, nil without one,
// and whether discovery has synced once, before which a nil client says nothing.
type robustView interface {
	ForCluster(cluster string) *robustclient.ClusterClient
	Synced() bool
}

// DataplaneGrafanaReconciler gives each data plane cluster without a robust-api address a Grafana
// Prometheus data source on its dataplane-api, uid the cluster's name as SaFE's dashboards expect:
// GET queries through the cluster's kube-apiserver service proxy, with the token of the
// dataplane-api chart's reader, copied with the cluster's CA into a Secret of the admin plane. A
// cluster has a robust-api address by the rule of the log callers: robust discovery has a client
// for it (the management cluster without the annotation included); such a cluster keeps the
// robust-api data sources the addon controller writes, as its logs keep robust-api's log proxy. A
// cluster moved off robust-api with the annotation's value "none" keeps them until its dataplane-api
// can be read, then they give way to this one. A uid any other data source holds is left to it.
type DataplaneGrafanaReconciler struct {
	client.Client
	kube      kubernetes.Interface
	dyn       dynamic.Interface
	namespace string
	factory   func(cluster string) (*commonclient.ClientFactory, error)
	// robust is robust discovery's view; nil reads the annotation alone.
	robust robustView
	// skipped holds, per cluster, why it was last left without a data source, so the reason is
	// logged at the default level when it changes, not on every requeue.
	skipped sync.Map
}

// hasRobust tells whether the cluster reads through robust-api, and false for known when robust
// discovery has not synced yet.
func (r *DataplaneGrafanaReconciler) hasRobust(cluster *v1.Cluster) (has, known bool) {
	if r.robust == nil {
		return robustEndpoint(cluster) != "", true
	}
	if r.robust.ForCluster(cluster.Name) != nil {
		return true, true
	}
	return false, r.robust.Synced()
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

// SetupDataplaneGrafanaController registers the reconciler of the dataplane-api data sources, which
// reads robust discovery's view rc, and its sweep of the objects of clusters that are gone.
func SetupDataplaneGrafanaController(mgr manager.Manager, rc *robustclient.Client) error {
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
	if rc != nil {
		r.robust = rc
	}
	err = ctrlruntime.NewControllerManagedBy(mgr).
		Named("dataplane-grafana").
		For(&v1.Cluster{}, builder.WithPredicates(dataplaneGrafanaPredicate())).
		Complete(r)
	if err != nil {
		return err
	}
	if err := mgr.Add(manager.RunnableFunc(r.runSweep)); err != nil {
		return err
	}
	klog.Infof("Setup Dataplane Grafana Controller successfully")
	return nil
}

// runSweep sweeps every resync until ctx ends.
func (r *DataplaneGrafanaReconciler) runSweep(ctx context.Context) error {
	ticker := time.NewTicker(dataplaneGrafanaResync)
	defer ticker.Stop()
	for {
		if err := r.sweep(ctx); err != nil {
			klog.ErrorS(err, "failed to sweep the dataplane-api Grafana objects of clusters that are gone")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// sweep removes the data sources and Secrets this reconciler wrote for clusters that no longer
// exist, which a Cluster's deletion missed (a remove that failed, a restart in between).
func (r *DataplaneGrafanaReconciler) sweep(ctx context.Context) error {
	selector := labelDatasourceSource + "=" + datasourceSourceDP
	seen := map[string]bool{}
	secrets, err := r.kube.CoreV1().Secrets(r.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return err
	}
	for _, s := range secrets.Items {
		seen[s.Labels[labelDatasourceCluster]] = true
	}
	datasources, err := r.dyn.Resource(grafanaDatasourceGVR).Namespace(r.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil && !isNoGrafanaCRD(err) {
		return err
	}
	if datasources != nil {
		for _, d := range datasources.Items {
			seen[d.GetLabels()[labelDatasourceCluster]] = true
		}
	}
	for cluster := range seen {
		if cluster == "" {
			continue
		}
		err := r.Get(ctx, client.ObjectKey{Name: cluster}, &v1.Cluster{})
		if !apierrors.IsNotFound(err) {
			continue
		}
		klog.InfoS("removing the dataplane-api Grafana objects of a cluster that is gone", "cluster", cluster)
		if err := r.remove(ctx, cluster); err != nil {
			return err
		}
	}
	return nil
}

// dataplaneGrafanaPredicate admits a cluster's creation and deletion and a change of its robust-api
// address or of its TLS opt-out; the periodic requeue picks up dataplane-api installed or removed.
func dataplaneGrafanaPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return e.ObjectOld.GetAnnotations()[annotationRobustEndpoint] != e.ObjectNew.GetAnnotations()[annotationRobustEndpoint] ||
				e.ObjectOld.GetAnnotations()[annotationGrafanaSkipVerify] != e.ObjectNew.GetAnnotations()[annotationGrafanaSkipVerify] ||
				e.ObjectOld.GetDeletionTimestamp().IsZero() != e.ObjectNew.GetDeletionTimestamp().IsZero()
		},
		DeleteFunc: func(event.DeleteEvent) bool { return true },
	}
}

// robustEndpoint is the robust-api address of a cluster's annotation, "" when it has none or is kept
// off robust-api.
func robustEndpoint(obj client.Object) string {
	endpoint := obj.GetAnnotations()[annotationRobustEndpoint]
	if robustclient.EndpointOptsOut(endpoint) {
		return ""
	}
	return endpoint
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
	if !cluster.DeletionTimestamp.IsZero() {
		r.skipped.Delete(name)
		return ctrlruntime.Result{}, r.remove(ctx, name)
	}
	has, known := r.hasRobust(cluster)
	switch {
	case !known:
		r.noteSkip(name, "robust discovery has not synced yet", nil)
		return ctrlruntime.Result{RequeueAfter: dataplaneGrafanaRetryShort}, nil
	case has:
		r.skipped.Delete(name)
		if err := r.remove(ctx, name); err != nil {
			return ctrlruntime.Result{}, err
		}
		return ctrlruntime.Result{RequeueAfter: r.requeueAfter(cluster, has)}, nil
	}
	// The data sources are listed first: without Grafana there is nothing to read the data plane for.
	optedOut := robustclient.EndpointOptsOut(cluster.Annotations[annotationRobustEndpoint])
	taken, err := r.uidTaken(ctx, name, optedOut)
	if err != nil {
		if isNoGrafanaCRD(err) {
			return ctrlruntime.Result{RequeueAfter: dataplaneGrafanaResync}, nil
		}
		return ctrlruntime.Result{}, err
	}
	if taken {
		// One uid, one data source: one written before the uid was taken goes.
		r.noteSkip(name, "another Grafana data source has the cluster's name as uid", nil)
		if err := r.remove(ctx, name); err != nil {
			return ctrlruntime.Result{}, err
		}
		return ctrlruntime.Result{RequeueAfter: dataplaneGrafanaResync}, nil
	}
	reader, err := r.readReader(ctx, cluster)
	switch {
	case err != nil:
		r.noteSkip(name, "the dataplane-api reader cannot be read yet", err)
		return ctrlruntime.Result{RequeueAfter: dataplaneGrafanaRetryShort}, nil
	case reader == nil:
		r.skipped.Delete(name)
		if err := r.remove(ctx, name); err != nil {
			return ctrlruntime.Result{}, err
		}
		return ctrlruntime.Result{RequeueAfter: dataplaneGrafanaResync}, nil
	}
	if err := r.applySecret(ctx, name, reader); err != nil {
		return ctrlruntime.Result{}, err
	}
	if optedOut {
		gone, err := r.removeRobustDatasources(ctx, name)
		if err != nil {
			return ctrlruntime.Result{}, err
		}
		if !gone {
			r.noteSkip(name, "the robust-api data source with its uid is still being removed", nil)
			return ctrlruntime.Result{RequeueAfter: dataplaneGrafanaRetryRemoval}, nil
		}
	}
	if err := r.applyDatasource(ctx, r.datasource(name, reader)); err != nil {
		return ctrlruntime.Result{}, err
	}
	r.clearSkip(name)
	return ctrlruntime.Result{RequeueAfter: r.requeueAfter(cluster, has)}, nil
}

// requeueAfter is when a cluster is reconciled again: in a minute while robust discovery and the
// cluster's robust-api annotation disagree, since discovery re-reads the clusters on its own period
// and no Cluster event follows when it catches up (a client for a cluster whose annotation was just
// removed, or none yet for one that was just annotated), and on the resync otherwise. A management
// cluster served without the annotation disagrees for good and is looked at every minute.
func (r *DataplaneGrafanaReconciler) requeueAfter(cluster *v1.Cluster, has bool) time.Duration {
	if r.robust != nil && has != (robustEndpoint(cluster) != "") {
		return dataplaneGrafanaRetryShort
	}
	return dataplaneGrafanaResync
}

// dataplaneReader is how Grafana reaches a cluster's dataplane-api: the kube-apiserver address, the
// TLS server name to ask for there, the CA to verify it with, or skipVerify, and the reader's token.
type dataplaneReader struct {
	host       string
	serverName string
	ca         []byte
	skipVerify bool
	token      []byte
}

// readReader returns the reader of the cluster's dataplane-api, nil when the cluster has none, and
// an error while the cluster's client or the token is not ready. Grafana verifies the apiserver
// with the cluster's CA, the client's or else the reader token Secret's ca.crt, and the server name
// the client asks for (the name a gateway passthrough routes on), else kubernetes.default.svc,
// which every apiserver certificate carries, so the certificate need not cover the address dialled.
// It skips verification for a cluster annotated annotationGrafanaSkipVerify, and when there is no CA.
func (r *DataplaneGrafanaReconciler) readReader(ctx context.Context, c *v1.Cluster) (*dataplaneReader, error) {
	cluster := c.Name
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
		token:      secret.Data[corev1.ServiceAccountTokenKey],
	}
	if len(reader.ca) == 0 {
		reader.ca = secret.Data[corev1.ServiceAccountRootCAKey]
	}
	if c.Annotations[annotationGrafanaSkipVerify] == "true" || len(reader.ca) == 0 {
		reader.skipVerify, reader.ca = true, nil
	} else if reader.serverName == "" {
		reader.serverName = apiserverServiceName
	}
	return reader, nil
}

// specUIDPattern is what the GrafanaDatasource CRD the chart ships accepts in spec.uid, at most
// maxSpecUIDLength long; spec.datasource.uid has no such rule.
var specUIDPattern = regexp.MustCompile(`^[a-zA-Z0-9-_]+$`)

const maxSpecUIDLength = 40

// withSpecUID puts uid in spec.uid of a new data source's spec when the CRD accepts it there. A
// cluster's name may hold a dot and be longer than 40 characters; such a uid stays in the deprecated
// spec.datasource.uid alone, which the API server would otherwise refuse the create for.
func withSpecUID(spec map[string]interface{}, uid string) map[string]interface{} {
	if len(uid) <= maxSpecUIDLength && specUIDPattern.MatchString(uid) {
		spec["uid"] = uid
	}
	return spec
}

// keepSpecUID makes the spec written over existing carry spec.uid only when existing does. The
// writers put the uid in both fields of a new data source when it fits, spec.uid being the one the
// operator prefers, but do not add spec.uid to one created without it: the CRD refuses spec.uid
// appearing on, leaving or changing on an existing object.
func keepSpecUID(spec map[string]interface{}, existing *unstructured.Unstructured) map[string]interface{} {
	if _, has, _ := unstructured.NestedString(existing.Object, "spec", "uid"); has {
		return spec
	}
	if _, ok := spec["uid"]; !ok {
		return spec
	}
	out := make(map[string]interface{}, len(spec))
	for k, v := range spec {
		if k != "uid" {
			out[k] = v
		}
	}
	return out
}

// datasourceUID is the uid of a GrafanaDatasource: spec.uid, which the operator prefers, else the
// deprecated spec.datasource.uid.
func datasourceUID(obj *unstructured.Unstructured) string {
	if uid, _, _ := unstructured.NestedString(obj.Object, "spec", "uid"); uid != "" {
		return uid
	}
	uid, _, _ := unstructured.NestedString(obj.Object, "spec", "datasource", "uid")
	return uid
}

// uidTaken tells whether a data source this reconciler does not own has the cluster's name as uid.
// With overRobust the robust-api one of the addon controller does not count, since it gives way.
func (r *DataplaneGrafanaReconciler) uidTaken(ctx context.Context, cluster string, overRobust bool) (bool, error) {
	list, err := r.dyn.Resource(grafanaDatasourceGVR).Namespace(r.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, err
	}
	for i := range list.Items {
		item := &list.Items[i]
		if datasourceUID(item) != cluster || item.GetLabels()[labelDatasourceSource] == datasourceSourceDP {
			continue
		}
		if overRobust && syncerOwns(item) && item.GetName() == cluster+robustPrometheusSuffix {
			continue
		}
		return true, nil
	}
	return false, nil
}

// removeRobustDatasources deletes the robust-api data sources the addon controller wrote for a
// cluster; one of the same name it does not own is left. It tells whether the one with the cluster's
// uid is gone: an object with grafana-operator's finalizer stays until the operator has removed the
// data source from Grafana, which it does by uid. A data source of that uid written before then can be
// what a retried removal deletes.
func (r *DataplaneGrafanaReconciler) removeRobustDatasources(ctx context.Context, cluster string) (bool, error) {
	resource := r.dyn.Resource(grafanaDatasourceGVR).Namespace(r.namespace)
	gone := true
	for _, suffix := range robustDatasourceSuffixes {
		name := cluster + suffix
		existing, err := resource.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) || (err == nil && !syncerOwns(existing)) {
			continue
		}
		if err == nil && existing.GetDeletionTimestamp() == nil {
			if err = resource.Delete(ctx, name, metav1.DeleteOptions{}); err == nil {
				klog.InfoS("deleted the robust-api Grafana data source of a cluster kept off robust-api", "datasource", name)
				_, err = resource.Get(ctx, name, metav1.GetOptions{})
			}
		}
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("delete the robust-api data source %s: %w", name, err)
		}
		if datasourceUID(existing) == cluster {
			gone = false
		}
	}
	return gone, nil
}

func dataplaneLabels(cluster string) map[string]string {
	return map[string]string{
		"app":                          "primus-safe",
		labelDatasourceCluster:         cluster,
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
// operator's valuesFrom, so neither is in the object. The connection is verified with the CA and
// the server name readReader chose (tlsAuthWithCACert, serverName), or skips verification
// (tlsSkipVerify) where it chose that.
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
	if reader.skipVerify {
		jsonData["tlsSkipVerify"] = true
	} else {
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
		"spec": withSpecUID(map[string]interface{}{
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
		}, cluster),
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

// applyDatasource creates the data source, or updates it when its spec or labels differ. An update
// writes the labels and the spec onto the existing object, so the annotations, finalizers and other
// labels another controller set are kept.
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
