/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/stringutil"
)

// maxCephReplicaSize is the largest number of copies the default pools of a new Ceph cluster keep.
const maxCephReplicaSize = 3

// AddStorageClusterWebhook registers the storage cluster validation and mutation webhooks.
func AddStorageClusterWebhook(mgr ctrlruntime.Manager, server *webhook.Server, decoder admission.Decoder) {
	(*server).Register(generateMutatePath(v1.StorageClusterKind), &webhook.Admission{Handler: &StorageClusterMutator{
		Client:  mgr.GetClient(),
		decoder: decoder,
	}})
	(*server).Register(generateValidatePath(v1.StorageClusterKind), &webhook.Admission{Handler: &StorageClusterValidator{
		Client:  mgr.GetClient(),
		decoder: decoder,
	}})
}

// StorageClusterMutator handles mutation logic for StorageCluster resources.
type StorageClusterMutator struct {
	client.Client
	decoder admission.Decoder
}

// Handle applies defaults, labels and the owner reference to a storage cluster.
func (m *StorageClusterMutator) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create && req.Operation != admissionv1.Update {
		return admission.Allowed("")
	}
	sc := &v1.StorageCluster{}
	if err := m.decoder.Decode(req, sc); err != nil {
		return handleError(v1.StorageClusterKind, err)
	}
	if !sc.GetDeletionTimestamp().IsZero() {
		return admission.Allowed("")
	}
	if req.Operation == admissionv1.Create {
		sc.Name = stringutil.NormalizeName(sc.Name)
	}
	m.mutateSpec(sc)
	m.mutateMeta(ctx, sc)
	data, err := json.Marshal(sc)
	if err != nil {
		return handleError(v1.StorageClusterKind, err)
	}
	return admission.PatchResponseFromRaw(req.Object.Raw, data)
}

// mutateSpec fills the deletion policy and the location of the backing Ceph cluster.
func (m *StorageClusterMutator) mutateSpec(sc *v1.StorageCluster) {
	if sc.Spec.DeletionPolicy == "" {
		sc.Spec.DeletionPolicy = v1.StorageDeletionRetain
	}
	if sc.Spec.Type != v1.StorageClusterCeph {
		return
	}
	if sc.Spec.Ceph == nil {
		sc.Spec.Ceph = &v1.CephStorageSpec{}
	}
	sc.Spec.Ceph.Namespace = sc.CephNamespace()
	sc.Spec.Ceph.Name = sc.CephName()
	if provision := sc.Spec.Ceph.Provision; provision != nil {
		if provision.ReplicaSize == 0 {
			provision.ReplicaSize = min(len(sc.Spec.Nodes), maxCephReplicaSize)
		}
		if provision.ObjectStore == nil {
			provision.ObjectStore = ptr.To(true)
		}
	}
}

// mutateMeta sets the cluster label and makes the hosting cluster the owner.
func (m *StorageClusterMutator) mutateMeta(ctx context.Context, sc *v1.StorageCluster) {
	if sc.Spec.Cluster == "" {
		return
	}
	v1.SetLabel(sc, v1.ClusterIdLabel, sc.Spec.Cluster)
	cluster, err := getCluster(ctx, m.Client, sc.Spec.Cluster)
	if err != nil || cluster == nil {
		return
	}
	if !commonutils.HasOwnerReferences(sc, cluster.Name) {
		if err = controllerutil.SetControllerReference(cluster, sc, m.Client.Scheme()); err != nil {
			klog.ErrorS(err, "failed to SetControllerReference")
		}
	}
}

// StorageClusterValidator validates StorageCluster resources on create and update operations.
type StorageClusterValidator struct {
	client.Client
	decoder admission.Decoder
}

// Handle validates storage cluster resources on create and update operations. The spec of a storage
// cluster that is being deleted cannot change.
func (v *StorageClusterValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	sc := &v1.StorageCluster{}
	var err error
	switch req.Operation {
	case admissionv1.Create:
		if err = v.decoder.Decode(req, sc); err != nil {
			break
		}
		err = v.validateOnCreation(ctx, sc)
	case admissionv1.Update:
		if err = v.decoder.Decode(req, sc); err != nil {
			break
		}
		oldSc := &v1.StorageCluster{}
		if err = v.decoder.DecodeRaw(req.OldObject, oldSc); err != nil {
			break
		}
		if !sc.GetDeletionTimestamp().IsZero() {
			if !apiequality.Semantic.DeepEqual(sc.Spec, oldSc.Spec) {
				err = field.Forbidden(field.NewPath("spec"), "immutable while the storage cluster is being deleted")
			}
			break
		}
		err = v.validateOnUpdate(ctx, sc, oldSc)
	default:
	}
	if err != nil {
		return handleError(v1.StorageClusterKind, err)
	}
	return admission.Allowed("")
}

// validateOnCreation validates the spec, every node and the uniqueness of the backend.
func (v *StorageClusterValidator) validateOnCreation(ctx context.Context, sc *v1.StorageCluster) error {
	if err := v.validateCommon(ctx, sc); err != nil {
		return err
	}
	if err := v.validateUnique(ctx, sc); err != nil {
		return err
	}
	if err := v.validateProvision(sc); err != nil {
		return err
	}
	return v.validateNodes(ctx, sc, nil)
}

// validateOnUpdate validates immutable fields, the spec and the nodes that changed.
func (v *StorageClusterValidator) validateOnUpdate(ctx context.Context, newSc, oldSc *v1.StorageCluster) error {
	if err := v.validateImmutableFields(newSc, oldSc); err != nil {
		return err
	}
	if err := v.validateCommon(ctx, newSc); err != nil {
		return err
	}
	if err := v.validateNodeChanges(newSc, oldSc); err != nil {
		return err
	}
	return v.validateNodes(ctx, newSc, oldSc)
}

// validateNodeChanges rejects changes of the nodes while a data disk is leaving the storage, and the
// removal of the entry of a node that still gives data disks.
func (v *StorageClusterValidator) validateNodeChanges(newSc, oldSc *v1.StorageCluster) error {
	if apiequality.Semantic.DeepEqual(newSc.Spec.Nodes, oldSc.Spec.Nodes) {
		return nil
	}
	if oldSc.HasActiveRemoval() {
		return fmt.Errorf("the nodes cannot be changed while a data disk is being removed from the storage")
	}
	for _, status := range oldSc.Status.Nodes {
		if _, ok := oldSc.GetNode(status.Name); !ok || len(status.Devices) == 0 {
			continue
		}
		if _, ok := newSc.GetNode(status.Name); !ok {
			return fmt.Errorf("the node %s gives %d data disks to the storage, set its diskCount to 0 to remove it",
				status.Name, len(status.Devices))
		}
	}
	return nil
}

// validateProvision checks the settings of a Ceph cluster installed by the storage cluster.
func (v *StorageClusterValidator) validateProvision(sc *v1.StorageCluster) error {
	if !sc.IsProvisioned() {
		return nil
	}
	if len(sc.Spec.Nodes) == 0 {
		return fmt.Errorf("a new ceph cluster needs at least one node with data disks")
	}
	replicaSize := sc.Spec.Ceph.Provision.ReplicaSize
	if replicaSize < 1 || replicaSize > maxCephReplicaSize || replicaSize > len(sc.Spec.Nodes) {
		return fmt.Errorf("invalid replicaSize %d: it is between 1 and %d and at most the number of nodes (%d)",
			replicaSize, maxCephReplicaSize, len(sc.Spec.Nodes))
	}
	return nil
}

// validateCommon validates the hosting cluster, the backend type and the deletion policy.
func (v *StorageClusterValidator) validateCommon(ctx context.Context, sc *v1.StorageCluster) error {
	if len(sc.Name) > commonutils.MaxNameLength {
		return fmt.Errorf("the name is longer than %d characters", commonutils.MaxNameLength)
	}
	if sc.Spec.Cluster == "" {
		return fmt.Errorf("the cluster of spec is empty")
	}
	if _, err := getCluster(ctx, v.Client, sc.Spec.Cluster); err != nil {
		return err
	}
	if sc.Spec.Type != v1.StorageClusterCeph {
		return fmt.Errorf("invalid storage type: %q, supported: %s", sc.Spec.Type, v1.StorageClusterCeph)
	}
	if sc.Spec.DeletionPolicy != v1.StorageDeletionRetain && sc.Spec.DeletionPolicy != v1.StorageDeletionDestroy {
		return fmt.Errorf("invalid deletionPolicy: %q, supported: %s, %s",
			sc.Spec.DeletionPolicy, v1.StorageDeletionRetain, v1.StorageDeletionDestroy)
	}
	return nil
}

// validateUnique rejects a second storage cluster backed by the same Ceph namespace of a cluster. A
// storage cluster holds its namespace until its deletion has finished.
func (v *StorageClusterValidator) validateUnique(ctx context.Context, sc *v1.StorageCluster) error {
	list := &v1.StorageClusterList{}
	if err := v.List(ctx, list, client.MatchingLabels{v1.ClusterIdLabel: sc.Spec.Cluster}); err != nil {
		return err
	}
	for i := range list.Items {
		item := &list.Items[i]
		if item.Name == sc.Name {
			continue
		}
		if item.CephNamespace() == sc.CephNamespace() {
			return fmt.Errorf("the ceph namespace %s of cluster %s is already managed by storage cluster %s",
				sc.CephNamespace(), sc.Spec.Cluster, item.Name)
		}
	}
	return nil
}

// validateImmutableFields ensures the hosting cluster, the type and the backend cannot be modified, and
// that tolerateNodeTaints is not turned off.
func (v *StorageClusterValidator) validateImmutableFields(newSc, oldSc *v1.StorageCluster) error {
	if newSc.Spec.Cluster != oldSc.Spec.Cluster {
		return field.Forbidden(field.NewPath("spec").Key("cluster"), "immutable")
	}
	if newSc.Spec.Type != oldSc.Spec.Type {
		return field.Forbidden(field.NewPath("spec").Key("type"), "immutable")
	}
	if newSc.CephNamespace() != oldSc.CephNamespace() || newSc.CephName() != oldSc.CephName() {
		return field.Forbidden(field.NewPath("spec").Key("ceph"), "immutable")
	}
	if newSc.IsProvisioned() != oldSc.IsProvisioned() ||
		(newSc.IsProvisioned() && !apiequality.Semantic.DeepEqual(newSc.Spec.Ceph.Provision, oldSc.Spec.Ceph.Provision)) {
		return field.Forbidden(field.NewPath("spec").Key("ceph").Key("provision"), "immutable")
	}
	if oldSc.Spec.TolerateNodeTaints && !newSc.Spec.TolerateNodeTaints {
		return field.Forbidden(field.NewPath("spec").Key("tolerateNodeTaints"), "cannot be turned off")
	}
	return nil
}

// validateNodes checks every added node and every node asked for more data disks against its cluster and
// node flavor. The disk count of a node is limited by the dataDisk count of its node flavor; a listed
// node can be lowered down to 0. A node carrying taints the storage daemons do not tolerate is given
// more data disks only with tolerateNodeTaints.
func (v *StorageClusterValidator) validateNodes(ctx context.Context, newSc, oldSc *v1.StorageCluster) error {
	seen := make(map[string]struct{}, len(newSc.Spec.Nodes))
	for _, n := range newSc.Spec.Nodes {
		if n.Name == "" {
			return fmt.Errorf("the name of a storage node is empty")
		}
		if _, ok := seen[n.Name]; ok {
			return fmt.Errorf("the storage node %s is duplicated", n.Name)
		}
		seen[n.Name] = struct{}{}
		if n.DiskCount < 0 {
			return fmt.Errorf("invalid diskCount %d of node %s", n.DiskCount, n.Name)
		}
		if oldSc != nil {
			if old, ok := oldSc.GetNode(n.Name); ok && n.DiskCount <= old.DiskCount {
				continue
			}
		}
		if err := v.validateNode(ctx, newSc, n); err != nil {
			return err
		}
		if oldSc == nil || newSc.Spec.TolerateNodeTaints {
			continue
		}
		for _, tainted := range oldSc.Status.TaintedNodes {
			if tainted.Node == n.Name {
				return fmt.Errorf("the storage daemons do not tolerate the taints %s of node %s, "+
					"set tolerateNodeTaints to add its data disks", strings.Join(tainted.Taints, ", "), n.Name)
			}
		}
	}
	return nil
}

// validateNode checks that a node belongs to the hosting cluster and that its flavor provides the disks.
func (v *StorageClusterValidator) validateNode(ctx context.Context, sc *v1.StorageCluster, n v1.StorageNode) error {
	node, err := getNode(ctx, v.Client, n.Name)
	if err != nil {
		return err
	}
	if node.GetSpecCluster() != sc.Spec.Cluster {
		return fmt.Errorf("the node %s does not belong to cluster %s", n.Name, sc.Spec.Cluster)
	}
	flavorId := v1.GetNodeFlavorId(node)
	nf, err := getNodeFlavor(ctx, v.Client, flavorId)
	if err != nil {
		return err
	}
	if nf == nil || nf.Spec.DataDisk == nil || nf.Spec.DataDisk.Count <= 0 {
		return fmt.Errorf("the node flavor %q of node %s has no dataDisk", flavorId, n.Name)
	}
	if n.DiskCount <= 0 || n.DiskCount > nf.Spec.DataDisk.Count {
		return fmt.Errorf("invalid diskCount %d of node %s: the node flavor %s provides %d data disks",
			n.DiskCount, n.Name, flavorId, nf.Spec.DataDisk.Count)
	}
	return nil
}
