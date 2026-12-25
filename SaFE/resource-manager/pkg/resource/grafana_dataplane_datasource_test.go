/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	sigsyaml "sigs.k8s.io/yaml"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/robustclient"
)

const dpTestNamespace = "primus-safe"

// dpGrafanaTest is a reconciler over fakes: the admin plane's Clusters, Secrets and data sources,
// and one data plane per cluster name.
type dpGrafanaTest struct {
	r       *DataplaneGrafanaReconciler
	kube    *k8sfake.Clientset
	dyn     *dynamicfake.FakeDynamicClient
	planes  map[string]*k8sfake.Clientset
	configs map[string]*rest.Config
}

func newDPGrafanaTest(t *testing.T, clusters []client.Object, datasources ...runtime.Object) *dpGrafanaTest {
	t.Helper()
	scheme, err := genMockScheme()
	require.NoError(t, err)
	tt := &dpGrafanaTest{
		kube: k8sfake.NewSimpleClientset(),
		dyn: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{grafanaDatasourceGVR: "GrafanaDatasourceList"}, datasources...),
		planes:  map[string]*k8sfake.Clientset{},
		configs: map[string]*rest.Config{},
	}
	tt.r = &DataplaneGrafanaReconciler{
		Client:    ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(clusters...).Build(),
		kube:      tt.kube,
		dyn:       tt.dyn,
		namespace: dpTestNamespace,
		factory: func(cluster string) (*commonclient.ClientFactory, error) {
			plane, ok := tt.planes[cluster]
			if !ok {
				return nil, errors.New("the client of cluster " + cluster + " is not found")
			}
			f := commonclient.NewClientFactoryWithOnlyClient(context.Background(), cluster, plane)
			f.AttachRestConfigForTest(tt.configs[cluster])
			return f, nil
		},
	}
	return tt
}

// withPlane gives the cluster a data plane at host whose reader token Secret holds token, or none
// when token is nil.
func (tt *dpGrafanaTest) withPlane(cluster string, cfg *rest.Config, token []byte) {
	var objs []runtime.Object
	if token != nil {
		objs = append(objs, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: dataplaneReaderTokenSecret, Namespace: "primus-safe-dataplane"},
			Type:       corev1.SecretTypeServiceAccountToken,
			Data:       map[string][]byte{"token": token, "ca.crt": []byte("secret-ca")},
		})
	}
	tt.planes[cluster] = k8sfake.NewSimpleClientset(objs...)
	tt.configs[cluster] = cfg
}

// withPlaneWithoutCA is withPlane with a token Secret that holds no ca.crt.
func (tt *dpGrafanaTest) withPlaneWithoutCA(cluster string, cfg *rest.Config, token []byte) {
	tt.planes[cluster] = k8sfake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: dataplaneReaderTokenSecret, Namespace: "primus-safe-dataplane"},
		Type:       corev1.SecretTypeServiceAccountToken,
		Data:       map[string][]byte{"token": token},
	})
	tt.configs[cluster] = cfg
}

func (tt *dpGrafanaTest) reconcile(t *testing.T, cluster string) ctrlruntime.Result {
	t.Helper()
	res, err := tt.r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: types.NamespacedName{Name: cluster}})
	require.NoError(t, err)
	return res
}

func (tt *dpGrafanaTest) datasource(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	ds, err := tt.dyn.Resource(grafanaDatasourceGVR).Namespace(dpTestNamespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	return ds
}

func (tt *dpGrafanaTest) secret(name string) *corev1.Secret {
	s, err := tt.kube.CoreV1().Secrets(dpTestNamespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	return s
}

func dpCluster(name string, annotations map[string]string) *v1.Cluster {
	return &v1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: annotations}}
}

func foreignDatasource(name, uid string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "grafana.integreatly.org/v1beta1",
		"kind":       "GrafanaDatasource",
		"metadata":   map[string]interface{}{"name": name, "namespace": dpTestNamespace},
		"spec":       map[string]interface{}{"datasource": map[string]interface{}{"uid": uid, "type": "prometheus"}},
	}}
}

var caConfig = &rest.Config{Host: "https://10.0.0.1:6443/", TLSClientConfig: rest.TLSClientConfig{CAData: []byte("cluster-ca")}}

func TestDataplaneGrafanaWritesTheDatasourceOfAClusterWithoutRobust(t *testing.T) {
	tt := newDPGrafanaTest(t, []client.Object{dpCluster("c1", nil)})
	tt.withPlane("c1", caConfig, []byte("tok-1"))

	res := tt.reconcile(t, "c1")
	assert.Equal(t, dataplaneGrafanaResync, res.RequeueAfter)

	secret := tt.secret("c1-dataplane-reader")
	require.NotNil(t, secret)
	assert.Equal(t, "tok-1", string(secret.Data["token"]))
	assert.Equal(t, "cluster-ca", string(secret.Data["ca"]))
	assert.Equal(t, datasourceSourceDP, secret.Labels[labelDatasourceSource])

	ds := tt.datasource(t, "c1")
	require.NotNil(t, ds)
	spec := ds.Object["spec"].(map[string]interface{})
	inner := spec["datasource"].(map[string]interface{})
	assert.Equal(t, "c1", inner["uid"])
	assert.Equal(t, "prometheus", inner["type"])
	assert.Equal(t, "https://10.0.0.1:6443/api/v1/namespaces/primus-safe-dataplane/services/dataplane-api-prometheus:http/proxy/dataplane/v1/prometheus", inner["url"])
	jsonData := inner["jsonData"].(map[string]interface{})
	assert.Equal(t, "GET", jsonData["httpMethod"])
	assert.Equal(t, "Authorization", jsonData["httpHeaderName1"])
	assert.Equal(t, true, jsonData["tlsAuthWithCACert"])
	assert.Equal(t, apiserverServiceName, jsonData["serverName"], "verified by a name every apiserver certificate carries")
	assert.NotContains(t, jsonData, "tlsSkipVerify")
	secure := inner["secureJsonData"].(map[string]interface{})
	assert.Equal(t, "Bearer ${token}", secure["httpHeaderValue1"])
	assert.Equal(t, "${ca}", secure["tlsCACert"])
	assert.Len(t, spec["valuesFrom"], 2)
	serialized, err := json.Marshal(ds.Object)
	require.NoError(t, err)
	assert.NotContains(t, string(serialized), "tok-1", "the token is not in the object")
	assert.NotContains(t, string(serialized), "cluster-ca", "the CA is not in the object")

	// A second pass changes nothing; a rotated token updates the Secret only.
	tt.dyn.ClearActions()
	tt.reconcile(t, "c1")
	for _, a := range tt.dyn.Actions() {
		assert.NotEqual(t, "update", a.GetVerb(), "the unchanged data source was written again")
	}
	tt.withPlane("c1", caConfig, []byte("tok-2"))
	tt.reconcile(t, "c1")
	assert.Equal(t, "tok-2", string(tt.secret("c1-dataplane-reader").Data["token"]))
}

func TestDataplaneGrafanaFollowsTheClusterAddress(t *testing.T) {
	tt := newDPGrafanaTest(t, []client.Object{dpCluster("c1", nil)})
	tt.withPlane("c1", caConfig, []byte("t"))
	tt.reconcile(t, "c1")
	tt.withPlane("c1", &rest.Config{Host: "https://10.0.0.9:6443", TLSClientConfig: rest.TLSClientConfig{CAData: []byte("cluster-ca")}}, []byte("t"))
	tt.reconcile(t, "c1")
	url, _, _ := unstructured.NestedString(tt.datasource(t, "c1").Object, "spec", "datasource", "url")
	assert.Contains(t, url, "https://10.0.0.9:6443/api/v1/")

	tt.dyn.PrependReactor("update", "grafanadatasources", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("conflict")
	})
	tt.withPlane("c1", caConfig, []byte("t"))
	_, err := tt.r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: types.NamespacedName{Name: "c1"}})
	assert.ErrorContains(t, err, "update the data source c1")
}

// Grafana verifies the apiserver also where SaFE's own client is insecure: with the reader token
// Secret's CA and kubernetes.default.svc. A cluster annotated to skip verification skips it, and its
// Secret holds no CA; so does a cluster with no CA at all.
func TestDataplaneGrafanaVerifiesTheApiserverUnlessTheClusterOptsOut(t *testing.T) {
	inner := func(tt *dpGrafanaTest, name string) (map[string]interface{}, map[string]interface{}, []interface{}) {
		spec := tt.datasource(t, name).Object["spec"].(map[string]interface{})
		ds := spec["datasource"].(map[string]interface{})
		secure, _ := ds["secureJsonData"].(map[string]interface{})
		return ds["jsonData"].(map[string]interface{}), secure, spec["valuesFrom"].([]interface{})
	}
	skip := map[string]string{annotationGrafanaSkipVerify: "true"}
	tt := newDPGrafanaTest(t, []client.Object{dpCluster("insecure", nil), dpCluster("optout", skip), dpCluster("noca", nil)})
	insecure := &rest.Config{Host: "https://a", TLSClientConfig: rest.TLSClientConfig{Insecure: true}}
	tt.withPlane("insecure", insecure, []byte("t"))
	tt.withPlane("optout", insecure, []byte("t"))
	tt.withPlaneWithoutCA("noca", insecure, []byte("t"))
	for _, name := range []string{"insecure", "optout", "noca"} {
		tt.reconcile(t, name)
	}

	jsonData, secure, valuesFrom := inner(tt, "insecure")
	assert.Equal(t, true, jsonData["tlsAuthWithCACert"])
	assert.Equal(t, apiserverServiceName, jsonData["serverName"])
	assert.NotContains(t, jsonData, "tlsSkipVerify")
	assert.Equal(t, "${ca}", secure["tlsCACert"])
	assert.Len(t, valuesFrom, 2)
	assert.Equal(t, "secret-ca", string(tt.secret("insecure-dataplane-reader").Data["ca"]), "the CA of the reader's token Secret")

	for _, name := range []string{"optout", "noca"} {
		jsonData, secure, valuesFrom = inner(tt, name)
		assert.Equal(t, true, jsonData["tlsSkipVerify"], name)
		assert.NotContains(t, jsonData, "serverName", name)
		assert.NotContains(t, secure, "tlsCACert", name)
		assert.Len(t, valuesFrom, 1, name)
		assert.NotContains(t, tt.secret(name+"-dataplane-reader").Data, "ca", "%s: no CA copied that nothing uses", name)
	}
}

func TestDataplaneGrafanaLeavesAClusterWithRobustToItsDatasources(t *testing.T) {
	ours := (&DataplaneGrafanaReconciler{namespace: dpTestNamespace}).datasource("c1", &dataplaneReader{host: "https://x", token: []byte("t")})
	tt := newDPGrafanaTest(t, []client.Object{dpCluster("c1", map[string]string{annotationRobustEndpoint: "http://robust"})},
		ours, foreignDatasource("c1-prometheus", "c1"))
	tt.withPlane("c1", caConfig, []byte("t"))
	_, err := tt.kube.CoreV1().Secrets(dpTestNamespace).Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "c1-dataplane-reader", Labels: dataplaneLabels("c1")}}, metav1.CreateOptions{})
	require.NoError(t, err)

	tt.reconcile(t, "c1")
	assert.Nil(t, tt.datasource(t, "c1"), "the dataplane-api data source was kept")
	assert.Nil(t, tt.secret("c1-dataplane-reader"))
	assert.NotNil(t, tt.datasource(t, "c1-prometheus"), "robust-api's data source was touched")
}

// A cluster moved off robust-api with "none" keeps the robust-api data sources until its
// dataplane-api can be read; then they give way, and one another writer holds stays.
func TestDataplaneGrafanaTakesOverAClusterKeptOffRobust(t *testing.T) {
	robustDatasource := func(cluster, name, uid string) *unstructured.Unstructured {
		return (&GrafanaDatasourceSyncer{namespace: dpTestNamespace}).buildDatasource(name, "prometheus", "http://robust", cluster, uid, nil)
	}
	none := map[string]string{annotationRobustEndpoint: "none"}
	tt := newDPGrafanaTest(t, []client.Object{dpCluster("c1", none), dpCluster("c2", none)},
		robustDatasource("c1", "c1-prometheus", "c1"), robustDatasource("c1", "c1-robust-api", "c1-robust-api"),
		foreignDatasource("vmselect-c2", "c2"), robustDatasource("c2", "c2-robust-api", "c2-robust-api"))

	// No dataplane-api yet: its reader is missing.
	tt.withPlane("c1", caConfig, nil)
	tt.reconcile(t, "c1")
	assert.NotNil(t, tt.datasource(t, "c1-prometheus"), "the cluster was left without a data source")
	assert.Nil(t, tt.datasource(t, "c1"))

	tt.withPlane("c1", caConfig, []byte("t"))
	assert.Equal(t, dataplaneGrafanaResync, tt.reconcile(t, "c1").RequeueAfter)
	assert.NotNil(t, tt.datasource(t, "c1"))
	assert.Nil(t, tt.datasource(t, "c1-prometheus"), "two data sources have uid c1")
	assert.Nil(t, tt.datasource(t, "c1-robust-api"))

	// The uid of c2 is the chart's: nothing changes.
	tt.withPlane("c2", caConfig, []byte("t"))
	tt.reconcile(t, "c2")
	assert.Nil(t, tt.datasource(t, "c2"))
	assert.NotNil(t, tt.datasource(t, "vmselect-c2"))
	assert.NotNil(t, tt.datasource(t, "c2-robust-api"))
}

// When a robust-api data source cannot be deleted, the dataplane-api one, of the same uid, is not
// written yet.
func TestDataplaneGrafanaWaitsForTheRobustDatasourceToGo(t *testing.T) {
	old := (&GrafanaDatasourceSyncer{namespace: dpTestNamespace}).buildDatasource("c1-prometheus", "prometheus", "http://robust", "c1", "c1", nil)
	tt := newDPGrafanaTest(t, []client.Object{dpCluster("c1", map[string]string{annotationRobustEndpoint: "none"})}, old)
	tt.withPlane("c1", caConfig, []byte("t"))
	tt.dyn.PrependReactor("delete", "grafanadatasources", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("down")
	})
	_, err := tt.r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: types.NamespacedName{Name: "c1"}})
	assert.ErrorContains(t, err, "delete the robust-api data source c1-prometheus")
	assert.Nil(t, tt.datasource(t, "c1"))
}

// grafana-operator's finalizer keeps a deleted data source until the operator has removed it from
// Grafana by uid. The dataplane-api one, of the same uid, is written only once it is gone, or a
// retried removal would delete it.
func TestDataplaneGrafanaWaitsForTheOperatorToRemoveTheRobustDatasource(t *testing.T) {
	robustDatasource := func(name, uid string) *unstructured.Unstructured {
		return (&GrafanaDatasourceSyncer{namespace: dpTestNamespace}).buildDatasource(name, "prometheus", "http://robust", "c1", uid, nil)
	}
	tt := newDPGrafanaTest(t, []client.Object{dpCluster("c1", map[string]string{annotationRobustEndpoint: "none"})},
		robustDatasource("c1-prometheus", "c1"), robustDatasource("c1-robust-api", "c1-robust-api"))
	tt.withPlane("c1", caConfig, []byte("t"))
	deletes := map[string]int{}
	tt.dyn.PrependReactor("delete", "grafanadatasources", func(action k8stesting.Action) (bool, runtime.Object, error) {
		name := action.(k8stesting.DeleteAction).GetName()
		deletes[name]++
		obj, err := tt.dyn.Tracker().Get(grafanaDatasourceGVR, dpTestNamespace, name)
		if err != nil {
			return true, nil, err
		}
		terminating := obj.(*unstructured.Unstructured).DeepCopy()
		now := metav1.Now()
		terminating.SetDeletionTimestamp(&now)
		return true, nil, tt.dyn.Tracker().Update(grafanaDatasourceGVR, terminating, dpTestNamespace)
	})

	for range 2 {
		assert.Equal(t, dataplaneGrafanaRetryRemoval, tt.reconcile(t, "c1").RequeueAfter)
		assert.Nil(t, tt.datasource(t, "c1"), "written while the old one of its uid is being removed")
	}
	assert.Equal(t, map[string]int{"c1-prometheus": 1, "c1-robust-api": 1}, deletes, "a data source being removed is deleted again")

	// The one of another uid does not hold it back.
	require.NoError(t, tt.dyn.Tracker().Delete(grafanaDatasourceGVR, dpTestNamespace, "c1-prometheus"))
	assert.Equal(t, dataplaneGrafanaResync, tt.reconcile(t, "c1").RequeueAfter)
	assert.NotNil(t, tt.datasource(t, "c1"))
	_, skipped := tt.r.skipped.Load("c1")
	assert.False(t, skipped, "the wait is still noted")
}

func TestDataplaneGrafanaRemovesOnlyItsOwnObjects(t *testing.T) {
	tt := newDPGrafanaTest(t, nil, foreignDatasource("gone", "gone"))
	_, err := tt.kube.CoreV1().Secrets(dpTestNamespace).Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "gone-dataplane-reader"}}, metav1.CreateOptions{})
	require.NoError(t, err)
	tt.reconcile(t, "gone")
	assert.NotNil(t, tt.datasource(t, "gone"))
	assert.NotNil(t, tt.secret("gone-dataplane-reader"))
}

func TestDataplaneGrafanaRemovesForADeletedClusterOrAPlaneWithoutReader(t *testing.T) {
	deleting := dpCluster("deleting", nil)
	deleting.Finalizers = []string{"keep"}
	now := metav1.NewTime(time.Now())
	deleting.DeletionTimestamp = &now
	reader := &dataplaneReader{host: "https://x", token: []byte("t")}
	r := &DataplaneGrafanaReconciler{namespace: dpTestNamespace}
	tt := newDPGrafanaTest(t, []client.Object{deleting, dpCluster("noreader", nil)},
		r.datasource("deleting", reader), r.datasource("noreader", reader), r.datasource("missing", reader))
	tt.withPlane("noreader", caConfig, nil)

	tt.reconcile(t, "deleting")
	assert.Equal(t, dataplaneGrafanaResync, tt.reconcile(t, "noreader").RequeueAfter)
	tt.reconcile(t, "missing")
	for _, name := range []string{"deleting", "noreader", "missing"} {
		assert.Nil(t, tt.datasource(t, name), name)
	}
}

func TestDataplaneGrafanaWaitsForTheClientAndTheToken(t *testing.T) {
	tt := newDPGrafanaTest(t, []client.Object{dpCluster("noclient", nil), dpCluster("notoken", nil), dpCluster("noaddr", nil)})
	tt.withPlane("notoken", caConfig, []byte{})
	tt.withPlane("noaddr", &rest.Config{}, []byte("t"))
	for _, name := range []string{"noclient", "notoken", "noaddr"} {
		assert.Equal(t, dataplaneGrafanaRetryShort, tt.reconcile(t, name).RequeueAfter, name)
		assert.Nil(t, tt.datasource(t, name), name)
	}
}

func TestDataplaneGrafanaLeavesAUidAnotherDatasourceHolds(t *testing.T) {
	tt := newDPGrafanaTest(t, []client.Object{dpCluster("c1", nil)}, foreignDatasource("vmselect-c1", "c1"))
	tt.withPlane("c1", caConfig, []byte("t"))
	assert.Equal(t, dataplaneGrafanaResync, tt.reconcile(t, "c1").RequeueAfter)
	assert.Nil(t, tt.datasource(t, "c1"))
	assert.Nil(t, tt.secret("c1-dataplane-reader"))
	reason, ok := tt.r.skipped.Load("c1")
	assert.True(t, ok, "the skip is noted")
	assert.Contains(t, reason, "uid")
}

// A uid taken after the data source was written: the data source and its Secret go, so one uid has
// one data source; once the uid is free again the cluster gets it back and its skip is cleared.
func TestDataplaneGrafanaRemovesItsDatasourceWhenTheUidIsTakenLater(t *testing.T) {
	tt := newDPGrafanaTest(t, []client.Object{dpCluster("c1", nil)})
	tt.withPlane("c1", caConfig, []byte("t"))
	tt.reconcile(t, "c1")
	require.NotNil(t, tt.datasource(t, "c1"))

	foreign := foreignDatasource("vmselect-c1", "c1")
	_, err := tt.dyn.Resource(grafanaDatasourceGVR).Namespace(dpTestNamespace).Create(context.Background(), foreign, metav1.CreateOptions{})
	require.NoError(t, err)
	tt.reconcile(t, "c1")
	assert.Nil(t, tt.datasource(t, "c1"))
	assert.Nil(t, tt.secret("c1-dataplane-reader"))
	tt.reconcile(t, "c1")

	require.NoError(t, tt.dyn.Resource(grafanaDatasourceGVR).Namespace(dpTestNamespace).Delete(context.Background(), "vmselect-c1", metav1.DeleteOptions{}))
	tt.reconcile(t, "c1")
	assert.NotNil(t, tt.datasource(t, "c1"))
	_, ok := tt.r.skipped.Load("c1")
	assert.False(t, ok, "the skip is cleared")
}

// A cluster behind the gateway passthrough asks for its server name; the data source carries it.
func TestDataplaneGrafanaCarriesTheServerName(t *testing.T) {
	tt := newDPGrafanaTest(t, []client.Object{dpCluster("c1", nil), dpCluster("c2", nil)})
	tt.withPlane("c1", &rest.Config{Host: "https://203.0.113.10:443",
		TLSClientConfig: rest.TLSClientConfig{Insecure: true, ServerName: "lb-apiserver.kubernetes.local"}}, []byte("t"))
	tt.withPlane("c2", caConfig, []byte("t"))
	tt.reconcile(t, "c1")
	tt.reconcile(t, "c2")
	jsonData := func(name string) map[string]interface{} {
		return tt.datasource(t, name).Object["spec"].(map[string]interface{})["datasource"].(map[string]interface{})["jsonData"].(map[string]interface{})
	}
	assert.Equal(t, "lb-apiserver.kubernetes.local", jsonData("c1")["serverName"])
	assert.Equal(t, true, jsonData("c1")["tlsAuthWithCACert"], "verified with the name the gateway routes on")
	assert.Equal(t, apiserverServiceName, jsonData("c2")["serverName"])
}

// Whether a cluster reads through robust-api is robust discovery's view, as for the logs: a
// management cluster without the annotation that discovery serves keeps robust-api, and nothing is
// written before discovery has synced once.
func TestDataplaneGrafanaFollowsRobustDiscovery(t *testing.T) {
	rc := robustclient.NewClient(robustclient.DefaultClientConfig())
	tt := newDPGrafanaTest(t, []client.Object{dpCluster("mgmt", nil), dpCluster("c1", nil)})
	tt.r.robust = rc
	tt.withPlane("mgmt", caConfig, []byte("t"))
	tt.withPlane("c1", caConfig, []byte("t"))

	assert.Equal(t, dataplaneGrafanaRetryShort, tt.reconcile(t, "c1").RequeueAfter)
	assert.Nil(t, tt.datasource(t, "c1"), "written before robust discovery synced")
	reason, _ := tt.r.skipped.Load("c1")
	assert.Contains(t, reason, "not synced")

	rc.RegisterCluster("mgmt", "http://robust-api.primus-robust.svc:8085")
	rc.MarkSynced()
	assert.Equal(t, dataplaneGrafanaRetryShort, tt.reconcile(t, "mgmt").RequeueAfter, "served without the annotation")
	assert.Equal(t, dataplaneGrafanaResync, tt.reconcile(t, "c1").RequeueAfter)
	assert.Nil(t, tt.datasource(t, "mgmt"), "the management cluster keeps robust-api")
	assert.NotNil(t, tt.datasource(t, "c1"))
}

// Removing the robust-api annotation is reconciled before discovery drops the cluster's client, and no
// Cluster event follows when it does: the reconcile comes back in a minute and writes the data source
// then. The other way, a cluster just annotated gets its data source until discovery has its client.
func TestDataplaneGrafanaComesBackUntilDiscoveryFollowsTheAnnotation(t *testing.T) {
	rc := robustclient.NewClient(robustclient.DefaultClientConfig())
	tt := newDPGrafanaTest(t, []client.Object{dpCluster("moving", nil), dpCluster("joining", map[string]string{annotationRobustEndpoint: "http://robust"})})
	tt.r.robust = rc
	tt.withPlane("moving", caConfig, []byte("t"))
	tt.withPlane("joining", caConfig, []byte("t"))
	rc.RegisterCluster("moving", "http://robust")
	rc.MarkSynced()

	assert.Equal(t, dataplaneGrafanaRetryShort, tt.reconcile(t, "moving").RequeueAfter, "the annotation is gone, the client not yet")
	assert.Nil(t, tt.datasource(t, "moving"))
	rc.RemoveCluster("moving")
	assert.Equal(t, dataplaneGrafanaResync, tt.reconcile(t, "moving").RequeueAfter)
	assert.NotNil(t, tt.datasource(t, "moving"), "written once discovery dropped the client")

	assert.Equal(t, dataplaneGrafanaRetryShort, tt.reconcile(t, "joining").RequeueAfter, "annotated, no client yet")
	assert.NotNil(t, tt.datasource(t, "joining"))
	rc.RegisterCluster("joining", "http://robust")
	assert.Equal(t, dataplaneGrafanaResync, tt.reconcile(t, "joining").RequeueAfter)
	assert.Nil(t, tt.datasource(t, "joining"), "removed once discovery has the client")
}

// The sweep removes what was written for clusters that are gone, and nothing of a cluster that is
// there or of another writer.
func TestDataplaneGrafanaSweepsTheObjectsOfClustersThatAreGone(t *testing.T) {
	r := &DataplaneGrafanaReconciler{namespace: dpTestNamespace}
	reader := &dataplaneReader{host: "https://x", token: []byte("t")}
	tt := newDPGrafanaTest(t, []client.Object{dpCluster("here", nil)},
		r.datasource("gone", reader), r.datasource("here", reader), foreignDatasource("other", "other"))
	for _, name := range []string{"gone", "here"} {
		_, err := tt.kube.CoreV1().Secrets(dpTestNamespace).Create(context.Background(), &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-dataplane-reader", Labels: dataplaneLabels(name)}}, metav1.CreateOptions{})
		require.NoError(t, err)
	}
	require.NoError(t, tt.r.sweep(context.Background()))
	assert.Nil(t, tt.datasource(t, "gone"))
	assert.Nil(t, tt.secret("gone-dataplane-reader"))
	assert.NotNil(t, tt.datasource(t, "here"))
	assert.NotNil(t, tt.secret("here-dataplane-reader"))
	assert.NotNil(t, tt.datasource(t, "other"))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.NoError(t, tt.r.runSweep(ctx))

	tt.kube.PrependReactor("list", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("down")
	})
	assert.ErrorContains(t, tt.r.sweep(context.Background()), "down")
}

// A data source that holds the uid in spec.uid, the field the operator prefers, holds it too.
func TestDataplaneGrafanaReadsTheUidOfEitherField(t *testing.T) {
	newer := foreignDatasource("vmselect-c1", "")
	newer.Object["spec"].(map[string]interface{})["uid"] = "c1"
	tt := newDPGrafanaTest(t, []client.Object{dpCluster("c1", nil)}, newer)
	tt.withPlane("c1", caConfig, []byte("t"))
	tt.reconcile(t, "c1")
	assert.Nil(t, tt.datasource(t, "c1"))
}

// An update writes the labels and the spec onto the existing object, so what another controller
// set is kept.
func TestDataplaneGrafanaUpdateKeepsOtherMetadata(t *testing.T) {
	tt := newDPGrafanaTest(t, []client.Object{dpCluster("c1", nil)})
	tt.withPlane("c1", caConfig, []byte("t"))
	tt.reconcile(t, "c1")
	ds := tt.datasource(t, "c1")
	ds.SetAnnotations(map[string]string{"other": "kept"})
	ds.SetFinalizers([]string{"other/finalizer"})
	_, err := tt.dyn.Resource(grafanaDatasourceGVR).Namespace(dpTestNamespace).Update(context.Background(), ds, metav1.UpdateOptions{})
	require.NoError(t, err)

	tt.withPlane("c1", &rest.Config{Host: "https://10.0.0.9:6443", TLSClientConfig: rest.TLSClientConfig{CAData: []byte("cluster-ca")}}, []byte("t"))
	tt.reconcile(t, "c1")
	ds = tt.datasource(t, "c1")
	assert.Equal(t, "kept", ds.GetAnnotations()["other"])
	assert.Equal(t, []string{"other/finalizer"}, ds.GetFinalizers())
	url, _, _ := unstructured.NestedString(ds.Object, "spec", "datasource", "url")
	assert.Contains(t, url, "10.0.0.9")
}

// countUpdates counts the updates of data sources a fake dynamic client was asked for.
func countUpdates(actions []k8stesting.Action) int {
	n := 0
	for _, a := range actions {
		if a.GetVerb() == "update" && a.GetResource().Resource == "grafanadatasources" {
			n++
		}
	}
	return n
}

// dropSpecUID rewrites a stored data source without spec.uid, as one written before the writers set it.
func dropSpecUID(t *testing.T, dyn dynamic.Interface, namespace, name string) {
	t.Helper()
	res := dyn.Resource(grafanaDatasourceGVR).Namespace(namespace)
	ds, err := res.Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	unstructured.RemoveNestedField(ds.Object, "spec", "uid")
	_, err = res.Update(context.Background(), ds, metav1.UpdateOptions{})
	require.NoError(t, err)
}

// Both writers put the uid in spec.uid as well on a data source they create, and leave spec.uid off
// one created with spec.datasource.uid alone: an unchanged pass writes nothing, a changed one keeps
// it off.
func TestTheWritersSetSpecUIDOnANewDatasourceOnly(t *testing.T) {
	ctx := context.Background()
	tt := newDPGrafanaTest(t, []client.Object{dpCluster("c1", nil)})
	tt.withPlane("c1", caConfig, []byte("t"))
	tt.reconcile(t, "c1")
	uid, _, _ := unstructured.NestedString(tt.datasource(t, "c1").Object, "spec", "uid")
	assert.Equal(t, "c1", uid)

	dropSpecUID(t, tt.dyn, dpTestNamespace, "c1")
	before := countUpdates(tt.dyn.Actions())
	tt.reconcile(t, "c1")
	assert.Equal(t, before, countUpdates(tt.dyn.Actions()), "an unchanged pass over an older object wrote it")
	tt.withPlane("c1", &rest.Config{Host: "https://changed:6443", TLSClientConfig: rest.TLSClientConfig{CAData: []byte("cluster-ca")}}, []byte("t"))
	tt.reconcile(t, "c1")
	_, has, _ := unstructured.NestedString(tt.datasource(t, "c1").Object, "spec", "uid")
	assert.False(t, has, "spec.uid added to an older object")

	s := newFakeGrafanaSyncer()
	fake := s.dynClient.(*dynamicfake.FakeDynamicClient)
	require.NoError(t, s.applyDatasource(ctx, s.buildDatasource("c1-prometheus", "prometheus", "http://x", "c1", "c1", nil)))
	got, err := s.dynClient.Resource(grafanaDatasourceGVR).Namespace("monitoring").Get(ctx, "c1-prometheus", metav1.GetOptions{})
	require.NoError(t, err)
	uid, _, _ = unstructured.NestedString(got.Object, "spec", "uid")
	assert.Equal(t, "c1", uid)
	dropSpecUID(t, s.dynClient, "monitoring", "c1-prometheus")
	before = countUpdates(fake.Actions())
	require.NoError(t, s.applyDatasource(ctx, s.buildDatasource("c1-prometheus", "prometheus", "http://x", "c1", "c1", nil)))
	assert.Equal(t, before, countUpdates(fake.Actions()), "the syncer wrote an older object for spec.uid alone")
	require.NoError(t, s.applyDatasource(ctx, s.buildDatasource("c1-prometheus", "prometheus", "http://y", "c1", "c1", nil)))
	got, err = s.dynClient.Resource(grafanaDatasourceGVR).Namespace("monitoring").Get(ctx, "c1-prometheus", metav1.GetOptions{})
	require.NoError(t, err)
	_, has, _ = unstructured.NestedString(got.Object, "spec", "uid")
	assert.False(t, has, "the syncer added spec.uid to an older object")
}

// The writers put a uid in spec.uid only where the GrafanaDatasource CRD the chart ships accepts it, and
// in spec.datasource.uid always: a cluster's name may hold a dot or be longer than spec.uid's limit.
func TestTheWritersKeepSpecUIDWithinTheCRDsRule(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "charts", "grafana-operator", "crds", "grafana.integreatly.org_grafanadatasources.yaml"))
	require.NoError(t, err)
	var crd struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema struct {
						Properties struct {
							Spec struct {
								Properties struct {
									UID struct {
										MaxLength int    `json:"maxLength"`
										Pattern   string `json:"pattern"`
									} `json:"uid"`
								} `json:"properties"`
							} `json:"spec"`
						} `json:"properties"`
					} `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	require.NoError(t, sigsyaml.Unmarshal(raw, &crd))
	require.NotEmpty(t, crd.Spec.Versions)
	rule := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties.Spec.Properties.UID
	require.NotEmpty(t, rule.Pattern)
	accepts := func(uid string) bool {
		return len(uid) <= rule.MaxLength && regexp.MustCompile(rule.Pattern).MatchString(uid)
	}

	r := &DataplaneGrafanaReconciler{namespace: dpTestNamespace}
	s := &GrafanaDatasourceSyncer{namespace: "monitoring"}
	reader := &dataplaneReader{host: "https://x", token: []byte("t")}
	for _, cluster := range []string{"c1", "prod.us-west", strings.Repeat("a", 30), strings.Repeat("a", 41)} {
		for _, ds := range []*unstructured.Unstructured{
			r.datasource(cluster, reader),
			s.buildDatasource(cluster+"-prometheus", "prometheus", "http://x", cluster, cluster, nil),
			s.buildDatasource(cluster+"-robust-api", "marcusolsson-json-datasource", "http://x", cluster, cluster+"-robust-api", nil),
		} {
			want, _, _ := unstructured.NestedString(ds.Object, "spec", "datasource", "uid")
			got, has, _ := unstructured.NestedString(ds.Object, "spec", "uid")
			assert.Equal(t, accepts(want), has, "%s: spec.uid set %v for %q", ds.GetName(), has, want)
			if has {
				assert.Equal(t, want, got, ds.GetName())
			}
			assert.Equal(t, want, datasourceUID(ds), ds.GetName())
		}
	}
}

// A failed remove for a cluster that keeps robust-api returns the error alone, so controller-runtime's
// backoff is not mixed with a requeue.
func TestDataplaneGrafanaReturnsTheErrorAloneWhenTheRemoveFails(t *testing.T) {
	ours := (&DataplaneGrafanaReconciler{namespace: dpTestNamespace}).datasource("c1", &dataplaneReader{host: "https://x", token: []byte("t")})
	tt := newDPGrafanaTest(t, []client.Object{dpCluster("c1", map[string]string{annotationRobustEndpoint: "http://robust"})}, ours)
	tt.dyn.PrependReactor("delete", "grafanadatasources", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("down")
	})
	res, err := tt.r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: types.NamespacedName{Name: "c1"}})
	assert.ErrorContains(t, err, "down")
	assert.Equal(t, ctrlruntime.Result{}, res)
}

func TestDataplaneGrafanaRefusesObjectsItDoesNotOwn(t *testing.T) {
	tt := newDPGrafanaTest(t, []client.Object{dpCluster("c1", nil), dpCluster("c2", nil)}, foreignDatasource("c2", "other"))
	tt.withPlane("c1", caConfig, []byte("t"))
	tt.withPlane("c2", caConfig, []byte("t"))
	_, err := tt.kube.CoreV1().Secrets(dpTestNamespace).Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "c1-dataplane-reader"}}, metav1.CreateOptions{})
	require.NoError(t, err)

	_, err = tt.r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: types.NamespacedName{Name: "c1"}})
	assert.ErrorContains(t, err, "is not the dataplane-api reader's")
	_, err = tt.r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: types.NamespacedName{Name: "c2"}})
	assert.ErrorContains(t, err, "is not the dataplane-api one")
}

func TestDataplaneGrafanaWithoutTheGrafanaCRD(t *testing.T) {
	tt := newDPGrafanaTest(t, []client.Object{dpCluster("c1", nil)})
	tt.withPlane("c1", caConfig, []byte("t"))
	tt.dyn.PrependReactor("*", "grafanadatasources", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("the server could not find the requested resource")
	})
	assert.Equal(t, dataplaneGrafanaResync, tt.reconcile(t, "c1").RequeueAfter)
	assert.Nil(t, tt.secret("c1-dataplane-reader"))

	// A cluster that is gone needs no CRD either.
	tt.reconcile(t, "gone")

	tt.dyn.PrependReactor("list", "grafanadatasources", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	_, err := tt.r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: types.NamespacedName{Name: "c1"}})
	assert.ErrorContains(t, err, "forbidden")
}

func TestDataplaneGrafanaPredicate(t *testing.T) {
	p := dataplaneGrafanaPredicate()
	plain := dpCluster("c1", nil)
	robust := dpCluster("c1", map[string]string{annotationRobustEndpoint: "http://robust"})
	other := dpCluster("c1", map[string]string{"x": "y"})
	deleting := dpCluster("c1", nil)
	now := metav1.NewTime(time.Now())
	deleting.DeletionTimestamp = &now

	assert.True(t, p.Create(event.CreateEvent{Object: plain}))
	assert.True(t, p.Delete(event.DeleteEvent{Object: plain}))
	assert.True(t, p.Update(event.UpdateEvent{ObjectOld: plain, ObjectNew: robust}))
	assert.True(t, p.Update(event.UpdateEvent{ObjectOld: robust, ObjectNew: plain}))
	none := dpCluster("c1", map[string]string{annotationRobustEndpoint: "none"})
	assert.True(t, p.Update(event.UpdateEvent{ObjectOld: robust, ObjectNew: none}))
	assert.True(t, p.Update(event.UpdateEvent{ObjectOld: plain, ObjectNew: none}), "the management cluster, served without the annotation")
	assert.True(t, p.Update(event.UpdateEvent{ObjectOld: plain, ObjectNew: deleting}))
	skip := dpCluster("c1", map[string]string{annotationGrafanaSkipVerify: "true"})
	assert.True(t, p.Update(event.UpdateEvent{ObjectOld: plain, ObjectNew: skip}), "the TLS opt-out set")
	assert.True(t, p.Update(event.UpdateEvent{ObjectOld: skip, ObjectNew: plain}), "the TLS opt-out cleared")
	assert.False(t, p.Update(event.UpdateEvent{ObjectOld: plain, ObjectNew: other}))
}
