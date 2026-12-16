/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	"k8s.io/utils/pointer"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

const (
	// rookAddonTemplate is the addon template of the Rook operator that a created Ceph runs on.
	rookAddonTemplate = "rook-ceph.v1.19.5"
	rookReleaseName   = "rook-ceph"
	rookOperatorName  = "rook-ceph-operator"
	// defaultCephImage is the Ceph release a created Ceph runs.
	defaultCephImage = "quay.io/ceph/ceph:v19.2.2"
	cephDataDir      = "/var/lib/rook"

	cephBlockPoolName   = "rbd"
	cephFilesystemName  = "cephfs"
	cephDataPoolName    = "replicated"
	cephObjectStoreName = "object-store"

	blockStorageClass  = "rook-ceph-block"
	fileStorageClass   = "rook-cephfs"
	bucketStorageClass = "rook-ceph-bucket"

	cephPhaseReady     = "Ready"
	cephPhaseConnected = "Connected"
)

// rookAddonName returns the name of the addon that installs the Rook operator for a storage cluster.
func rookAddonName(sc *v1.StorageCluster) string {
	return fmt.Sprintf("%s-%s-%s", sc.Spec.Cluster, sc.CephNamespace(), rookReleaseName)
}

// provisionCeph installs the Rook operator and creates the CephCluster on blank data disks of the nodes
// of the spec.
func (r *StorageClusterReconciler) provisionCeph(ctx context.Context, factory *storageClients,
	sc *v1.StorageCluster, nodes *storageNodeIndex) (ctrlruntime.Result, error) {
	existing, err := existingRook(ctx, factory, sc)
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	if existing != "" {
		return r.report(ctx, sc, lastObservation(sc, v1.StorageClusterFailed, existing), storageSyncInterval)
	}
	message, failed, err := r.ensureRookOperator(ctx, factory, sc)
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	if message != "" {
		phase := v1.StorageClusterCreating
		if failed {
			phase = v1.StorageClusterFailed
		}
		return r.report(ctx, sc, lastObservation(sc, phase, message), storageScalingInterval)
	}
	var requests []diskRequest
	var problems []string
	for _, n := range sc.Spec.Nodes {
		node := nodes.byName[n.Name]
		switch {
		case node == nil || node.GetK8sNodeName() == "":
			problems = append(problems, fmt.Sprintf("the node %s is not found in cluster %s", n.Name, sc.Spec.Cluster))
		case n.DiskCount > 0:
			requests = append(requests, diskRequest{node: n.Name, k8sNode: node.GetK8sNodeName(), count: n.DiskCount})
		}
	}
	if retry, waiting := r.getRetry(sc); waiting {
		problems = append(problems, retry.problems...)
	}
	if len(problems) > 0 || len(requests) == 0 {
		if len(problems) == 0 {
			problems = append(problems, "no node gives data disks to the storage")
		}
		return r.report(ctx, sc, lastObservation(sc, v1.StorageClusterFailed, strings.Join(problems, "; ")), storageSyncInterval)
	}
	probing, additions, problems, err := r.selectDisks(ctx, factory, sc, defaultCephImage, requests, nil)
	if err != nil {
		return ctrlruntime.Result{}, err
	}
	if probing > 0 {
		return r.report(ctx, sc, lastObservation(sc, v1.StorageClusterCreating,
			fmt.Sprintf("probing the data disks of %d nodes", probing)), storageProbeInterval)
	}
	if len(problems) > 0 {
		r.setRetry(sc, problems)
		return r.report(ctx, sc, lastObservation(sc, v1.StorageClusterFailed, strings.Join(problems, "; ")), storageSyncInterval)
	}
	ceph := newCephCluster(sc, requests, additions)
	_, err = factory.DynamicClient().Resource(cephClusterGVR).Namespace(ceph.GetNamespace()).Create(ctx, ceph, metav1.CreateOptions{})
	if client.IgnoreAlreadyExists(err) != nil {
		return ctrlruntime.Result{}, err
	}
	klog.Infof("storage cluster %s: created ceph cluster %s/%s on cluster %s with data disks %v",
		sc.Name, ceph.GetNamespace(), ceph.GetName(), sc.Spec.Cluster, additions)
	return r.report(ctx, sc, lastObservation(sc, v1.StorageClusterCreating, "waiting for the ceph cluster to start"),
		storageScalingInterval)
}

// existingRook describes the CephCluster or the Rook operator of another namespace that the hosting
// cluster already runs, or returns an empty string when a new Ceph can be installed.
func existingRook(ctx context.Context, factory *storageClients, sc *v1.StorageCluster) (string, error) {
	clusters, err := listCephClusters(ctx, factory.DynamicClient())
	if err != nil {
		return "", err
	}
	if len(clusters) > 0 {
		return fmt.Sprintf("the cluster %s already runs the ceph cluster %s/%s, adopt it instead of creating a new one",
			sc.Spec.Cluster, clusters[0].GetNamespace(), clusters[0].GetName()), nil
	}
	deployments, err := factory.ClientSet().AppsV1().Deployments(metav1.NamespaceAll).List(ctx,
		metav1.ListOptions{FieldSelector: "metadata.name=" + rookOperatorName})
	if err != nil {
		return "", err
	}
	for i := range deployments.Items {
		if deploy := &deployments.Items[i]; deploy.Name == rookOperatorName && deploy.Namespace != sc.CephNamespace() {
			return fmt.Sprintf("the cluster %s already runs a rook operator in namespace %s, adopt its ceph cluster instead of creating a new one",
				sc.Spec.Cluster, deploy.Namespace), nil
		}
	}
	return "", nil
}

// ensureRookOperator installs the Rook operator through an addon when the namespace of the storage has
// none. It returns what the installation is waiting for, or an empty string once the operator runs; the
// second result tells whether the installation cannot proceed.
func (r *StorageClusterReconciler) ensureRookOperator(ctx context.Context, factory *storageClients,
	sc *v1.StorageCluster) (string, bool, error) {
	deploy, err := factory.ClientSet().AppsV1().Deployments(sc.CephNamespace()).Get(ctx, rookOperatorName, metav1.GetOptions{})
	if err == nil {
		if deploy.Status.AvailableReplicas > 0 {
			return "", false, nil
		}
		return "waiting for the rook operator to start", false, nil
	}
	if !apierrors.IsNotFound(err) {
		return "", false, err
	}
	addon := &v1.Addon{}
	err = r.Get(ctx, client.ObjectKey{Name: rookAddonName(sc)}, addon)
	if err == nil {
		if phase := string(addon.Status.Phase); phase == v1.AddonError || phase == v1.AddonFailed {
			return fmt.Sprintf("the rook operator addon %s is in phase %s", addon.Name, phase), true, nil
		}
		return fmt.Sprintf("installing the rook operator with addon %s", addon.Name), false, nil
	}
	if !apierrors.IsNotFound(err) {
		return "", false, err
	}
	template := &v1.AddonTemplate{}
	if err = r.Get(ctx, client.ObjectKey{Name: rookAddonTemplate}, template); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Sprintf("the addon template %s is not found", rookAddonTemplate), true, nil
		}
		return "", false, err
	}
	addon = newRookAddon(sc, template)
	if err = r.Create(ctx, addon); client.IgnoreAlreadyExists(err) != nil {
		return "", false, err
	}
	klog.Infof("storage cluster %s: created addon %s to install the rook operator on cluster %s",
		sc.Name, addon.Name, sc.Spec.Cluster)
	return fmt.Sprintf("installing the rook operator with addon %s", addon.Name), false, nil
}

// newRookAddon builds the addon that installs the Rook operator into the namespace of the storage.
func newRookAddon(sc *v1.StorageCluster, template *v1.AddonTemplate) *v1.Addon {
	addon := &v1.Addon{
		ObjectMeta: metav1.ObjectMeta{
			Name: rookAddonName(sc),
			Labels: map[string]string{
				v1.DisplayNameLabel:        rookReleaseName,
				v1.StorageClusterNameLabel: sc.Name,
			},
		},
		Spec: v1.AddonSpec{
			Cluster: &corev1.ObjectReference{
				APIVersion: v1.SchemeGroupVersion.String(),
				Kind:       v1.ClusterKind,
				Name:       sc.Spec.Cluster,
			},
			AddonSource: v1.AddonSource{HelmRepository: &v1.HelmRepository{
				ReleaseName:  rookReleaseName,
				URL:          template.Spec.URL,
				ChartVersion: template.Spec.Version,
				Namespace:    sc.CephNamespace(),
				Values:       template.Spec.HelmDefaultValues,
				Template: &corev1.ObjectReference{
					APIVersion: v1.SchemeGroupVersion.String(),
					Kind:       v1.AddOnTemplateKind,
					Name:       template.Name,
				},
			}},
		},
	}
	v1.InheritLabels(addon, template)
	return addon
}

// newCephCluster builds the CephCluster of a storage cluster with the given data disks per node. Its
// daemons are placed on the storage nodes only.
func newCephCluster(sc *v1.StorageCluster, requests []diskRequest, devices map[string][]string) *unstructured.Unstructured {
	var storageNodes, hosts []interface{}
	for _, req := range requests {
		var list []interface{}
		for _, device := range devices[req.k8sNode] {
			list = append(list, map[string]interface{}{"name": device})
		}
		storageNodes = append(storageNodes, map[string]interface{}{"name": req.k8sNode, "devices": list})
		hosts = append(hosts, req.k8sNode)
	}
	mons, mgrs := int64(1), int64(1)
	if len(hosts) >= 3 {
		mons = 3
	}
	if len(hosts) >= 2 {
		mgrs = 2
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": cephGroup + "/v1",
		"kind":       "CephCluster",
		"metadata": map[string]interface{}{
			"name":      sc.CephName(),
			"namespace": sc.CephNamespace(),
			"labels":    map[string]interface{}{v1.StorageClusterNameLabel: sc.Name},
		},
		"spec": map[string]interface{}{
			"cephVersion":     map[string]interface{}{"image": defaultCephImage},
			"dataDirHostPath": cephDataDir,
			"mon":             map[string]interface{}{"count": mons, "allowMultiplePerNode": false},
			"mgr":             map[string]interface{}{"count": mgrs},
			"storage": map[string]interface{}{
				"useAllNodes":   false,
				"useAllDevices": false,
				"nodes":         storageNodes,
			},
			"placement": map[string]interface{}{"all": map[string]interface{}{
				"nodeAffinity": map[string]interface{}{
					"requiredDuringSchedulingIgnoredDuringExecution": map[string]interface{}{
						"nodeSelectorTerms": []interface{}{map[string]interface{}{
							"matchExpressions": []interface{}{map[string]interface{}{
								"key":      corev1.LabelHostname,
								"operator": string(corev1.NodeSelectorOpIn),
								"values":   hosts,
							}},
						}},
					},
				},
				"tolerations": []interface{}{map[string]interface{}{"operator": string(corev1.TolerationOpExists)}},
			}},
		},
	}}
}

// isSafeCephCluster reports whether the CephCluster was created by a storage cluster.
func isSafeCephCluster(ceph *unstructured.Unstructured) bool {
	return ceph.GetLabels()[v1.StorageClusterNameLabel] != ""
}

// addCephPlacementHosts lets the daemons of a CephCluster created by a storage cluster run on more nodes.
func addCephPlacementHosts(ceph *unstructured.Unstructured, hosts []string) error {
	path := []string{"spec", "placement", "all", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms"}
	terms, _, _ := unstructured.NestedSlice(ceph.Object, path...)
	if len(terms) == 0 {
		return nil
	}
	term, _ := terms[0].(map[string]interface{})
	expressions, _ := term["matchExpressions"].([]interface{})
	for _, e := range expressions {
		expression, ok := e.(map[string]interface{})
		if !ok || expression["key"] != corev1.LabelHostname || expression["operator"] != string(corev1.NodeSelectorOpIn) {
			continue
		}
		values, _ := expression["values"].([]interface{})
		present := map[interface{}]struct{}{}
		for _, value := range values {
			present[value] = struct{}{}
		}
		for _, host := range hosts {
			if _, ok := present[host]; !ok {
				values = append(values, host)
			}
		}
		expression["values"] = values
		return unstructured.SetNestedSlice(ceph.Object, terms, path...)
	}
	return nil
}

// ensureCephResources creates the block pool, the filesystem, the object store and the storage classes
// of a created Ceph once its CephCluster is ready. It returns what it is waiting for, or an empty string
// once everything is set up; the second result tells whether the setup cannot proceed.
func ensureCephResources(ctx context.Context, factory *storageClients, sc *v1.StorageCluster,
	ceph *unstructured.Unstructured) (string, bool, error) {
	if phase, _, _ := unstructured.NestedString(ceph.Object, "status", "phase"); phase != cephPhaseReady {
		message, _, _ := unstructured.NestedString(ceph.Object, "status", "message")
		if message == "" {
			return "waiting for the ceph cluster to start", false, nil
		}
		return "waiting for the ceph cluster to start: " + message, false, nil
	}
	var waiting []string
	for _, object := range newCephResources(sc, ceph) {
		ready, err := ensureCephResource(ctx, factory.DynamicClient(), object)
		if err != nil {
			return "", false, err
		}
		if !ready {
			waiting = append(waiting, object.GetKind()+"/"+object.GetName())
		}
	}
	if len(waiting) > 0 {
		return fmt.Sprintf("waiting for %d ceph resources to be ready (%s)", len(waiting), listNames(waiting)), false, nil
	}
	for _, class := range newCephStorageClasses(sc) {
		owned, err := ensureStorageClass(ctx, factory.ClientSet(), sc, class)
		if err != nil {
			return "", false, err
		}
		if !owned {
			return fmt.Sprintf("the storage class %s already exists and was not created by this storage cluster",
				class.Name), true, nil
		}
	}
	return "", false, nil
}

// ensureStorageClass creates a storage class when it is missing and reports whether the storage class of
// that name was created by the storage cluster.
func ensureStorageClass(ctx context.Context, kube kubernetes.Interface, sc *v1.StorageCluster,
	class *storagev1.StorageClass) (bool, error) {
	classes := kube.StorageV1().StorageClasses()
	current, err := classes.Get(ctx, class.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if _, err = classes.Create(ctx, class, metav1.CreateOptions{}); !apierrors.IsAlreadyExists(err) {
			return err == nil, err
		}
		current, err = classes.Get(ctx, class.Name, metav1.GetOptions{})
	}
	if err != nil {
		return false, err
	}
	return current.Labels[v1.StorageClusterNameLabel] == sc.Name, nil
}

// syncCephDaemonPlacement gives the metadata servers and the gateways of a created Ceph the placement of
// the daemons of its CephCluster.
func syncCephDaemonPlacement(ctx context.Context, dyn dynamic.Interface, sc *v1.StorageCluster,
	ceph *unstructured.Unstructured) error {
	placement, _, _ := unstructured.NestedMap(ceph.Object, "spec", "placement", "all")
	if len(placement) == 0 {
		return nil
	}
	daemons := []struct{ resource, name, field string }{
		{"cephfilesystems", cephFilesystemName, "metadataServer"},
		{"cephobjectstores", cephObjectStoreName, "gateway"},
	}
	for _, daemon := range daemons {
		api := dyn.Resource(schema.GroupVersionResource{Group: cephGroup, Version: "v1", Resource: daemon.resource}).
			Namespace(sc.CephNamespace())
		object, err := api.Get(ctx, daemon.name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
				continue
			}
			return err
		}
		if object.GetLabels()[v1.StorageClusterNameLabel] != sc.Name {
			continue
		}
		current, _, _ := unstructured.NestedMap(object.Object, "spec", daemon.field, "placement")
		if apiequality.Semantic.DeepEqual(current, placement) {
			continue
		}
		if err = unstructured.SetNestedMap(object.Object, placement, "spec", daemon.field, "placement"); err != nil {
			return err
		}
		if _, err = api.Update(ctx, object, metav1.UpdateOptions{}); err != nil {
			return err
		}
		klog.Infof("storage cluster %s: updated the placement of %s/%s on cluster %s",
			sc.Name, object.GetKind(), object.GetName(), sc.Spec.Cluster)
	}
	return nil
}

// ensureCephResource creates a Rook resource when it is missing and reports whether it is ready.
func ensureCephResource(ctx context.Context, dyn dynamic.Interface, object *unstructured.Unstructured) (bool, error) {
	gvk := object.GroupVersionKind()
	api := dyn.Resource(schema.GroupVersionResource{
		Group: gvk.Group, Version: gvk.Version, Resource: strings.ToLower(gvk.Kind) + "s"}).Namespace(object.GetNamespace())
	current, err := api.Get(ctx, object.GetName(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = api.Create(ctx, object, metav1.CreateOptions{})
		return false, client.IgnoreAlreadyExists(err)
	}
	if err != nil {
		return false, err
	}
	phase, _, _ := unstructured.NestedString(current.Object, "status", "phase")
	return phase == cephPhaseReady || phase == cephPhaseConnected, nil
}

// newCephResources builds the block pool, the filesystem with its CSI subvolume group, and the object
// store of a created Ceph. Every pool keeps the replica size of the spec on different hosts.
func newCephResources(sc *v1.StorageCluster, ceph *unstructured.Unstructured) []*unstructured.Unstructured {
	provision := sc.Spec.Ceph.Provision
	placement, _, _ := unstructured.NestedMap(ceph.Object, "spec", "placement", "all")
	pool := func() map[string]interface{} {
		return map[string]interface{}{
			"failureDomain": "host",
			"replicated": map[string]interface{}{
				"size":                   int64(provision.ReplicaSize),
				"requireSafeReplicaSize": provision.ReplicaSize > 1,
			},
		}
	}
	daemon := func(spec map[string]interface{}) map[string]interface{} {
		if len(placement) > 0 {
			spec["placement"] = placement
		}
		return spec
	}
	object := func(kind, name string, spec map[string]interface{}) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": cephGroup + "/v1",
			"kind":       kind,
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": sc.CephNamespace(),
				"labels":    map[string]interface{}{v1.StorageClusterNameLabel: sc.Name},
			},
			"spec": spec,
		}}
	}
	dataPool := pool()
	dataPool["name"] = cephDataPoolName
	resources := []*unstructured.Unstructured{
		object("CephBlockPool", cephBlockPoolName, pool()),
		object("CephFilesystem", cephFilesystemName, map[string]interface{}{
			"metadataPool":               pool(),
			"dataPools":                  []interface{}{dataPool},
			"preserveFilesystemOnDelete": false,
			"metadataServer":             daemon(map[string]interface{}{"activeCount": int64(1), "activeStandby": true}),
		}),
		object("CephFilesystemSubVolumeGroup", cephFilesystemName+"-csi", map[string]interface{}{
			"name":           "csi",
			"filesystemName": cephFilesystemName,
			"pinning":        map[string]interface{}{"distributed": int64(1)},
		}),
	}
	if provision.ObjectStore == nil || *provision.ObjectStore {
		resources = append(resources, object("CephObjectStore", cephObjectStoreName, map[string]interface{}{
			"metadataPool":          pool(),
			"dataPool":              pool(),
			"preservePoolsOnDelete": false,
			"gateway":               daemon(map[string]interface{}{"port": int64(80), "instances": int64(1)}),
		}))
	}
	return resources
}

// newCephStorageClasses builds the storage classes for block volumes, shared file volumes and buckets
// of a created Ceph.
func newCephStorageClasses(sc *v1.StorageCluster) []*storagev1.StorageClass {
	namespace := sc.CephNamespace()
	reclaim := corev1.PersistentVolumeReclaimDelete
	class := func(name, provisioner string, expandable bool, parameters map[string]string) *storagev1.StorageClass {
		item := &storagev1.StorageClass{
			ObjectMeta: metav1.ObjectMeta{
				Name:   name,
				Labels: map[string]string{v1.StorageClusterNameLabel: sc.Name},
			},
			Provisioner:   provisioner,
			Parameters:    parameters,
			ReclaimPolicy: &reclaim,
		}
		if expandable {
			item.AllowVolumeExpansion = pointer.Bool(true)
		}
		return item
	}
	secrets := func(parameters map[string]string, kind string) map[string]string {
		const prefix = "csi.storage.k8s.io/"
		for _, role := range []string{"provisioner", "controller-expand", "controller-publish"} {
			parameters[prefix+role+"-secret-name"] = "rook-csi-" + kind + "-provisioner"
			parameters[prefix+role+"-secret-namespace"] = namespace
		}
		parameters[prefix+"node-stage-secret-name"] = "rook-csi-" + kind + "-node"
		parameters[prefix+"node-stage-secret-namespace"] = namespace
		return parameters
	}
	classes := []*storagev1.StorageClass{
		class(blockStorageClass, namespace+"."+rbdDriverSuffix, true, secrets(map[string]string{
			"clusterID":                 namespace,
			"pool":                      cephBlockPoolName,
			"imageFormat":               "2",
			"imageFeatures":             "layering",
			"csi.storage.k8s.io/fstype": "ext4",
		}, "rbd")),
		class(fileStorageClass, namespace+"."+cephfsDriverSuffix, true, secrets(map[string]string{
			"clusterID": namespace,
			"fsName":    cephFilesystemName,
			"pool":      cephFilesystemName + "-" + cephDataPoolName,
		}, "cephfs")),
	}
	if provision := sc.Spec.Ceph.Provision; provision.ObjectStore == nil || *provision.ObjectStore {
		classes = append(classes, class(bucketStorageClass, namespace+"."+bucketDriverSuffix, false, map[string]string{
			"objectStoreName":      cephObjectStoreName,
			"objectStoreNamespace": namespace,
		}))
	}
	return classes
}
