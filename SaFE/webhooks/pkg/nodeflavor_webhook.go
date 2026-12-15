/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/stringutil"
)

var (
	GpuResourceWhiteList = []string{common.NvidiaGpu, common.AmdGpu}

	// diskMountPathPattern matches an absolute path whose segments hold only letters, digits, '.', '_' and '-'.
	diskMountPathPattern = regexp.MustCompile(`^(/[A-Za-z0-9._-]+)+$`)
)

// AddNodeFlavorWebhook registers the node flavor validation and mutation webhooks.
func AddNodeFlavorWebhook(mgr ctrlruntime.Manager, server *webhook.Server, decoder admission.Decoder) {
	(*server).Register(generateMutatePath(v1.NodeFlavorKind), &webhook.Admission{Handler: &NodeFlavorMutator{
		Client:  mgr.GetClient(),
		decoder: decoder,
	}})
	(*server).Register(generateValidatePath(v1.NodeFlavorKind), &webhook.Admission{Handler: &NodeFlavorValidator{
		Client:  mgr.GetClient(),
		decoder: decoder,
	}})
}

// NodeFlavorMutator handles mutation logic for NodeFlavor resources.
type NodeFlavorMutator struct {
	client.Client
	decoder admission.Decoder
}

// Handle processes node flavor creation requests and applies normalizations.
func (m *NodeFlavorMutator) Handle(_ context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create {
		return admission.Allowed("")
	}
	nf := &v1.NodeFlavor{}
	if err := m.decoder.Decode(req, nf); err != nil {
		return handleError(v1.NodeFlavorKind, err)
	}
	m.mutateOnCreation(nf)
	data, err := json.Marshal(nf)
	if err != nil {
		return handleError(v1.NodeFlavorKind, err)
	}
	return admission.PatchResponseFromRaw(req.Object.Raw, data)
}

// mutateOnCreation applies default values and normalizations during creation.
func (m *NodeFlavorMutator) mutateOnCreation(nf *v1.NodeFlavor) {
	nf.Name = stringutil.NormalizeName(nf.Name)
	if nf.Spec.Gpu != nil && nf.Spec.Gpu.Quantity.IsZero() {
		nf.Spec.Gpu = nil
	}
}

// mutateExtendResources applies mutations to the resource.
func (m *NodeFlavorMutator) mutateExtendResources(nf *v1.NodeFlavor) {
	extendResources := make(corev1.ResourceList)
	for key, val := range nf.Spec.ExtendResources {
		strKey := string(key)
		strKey = strings.Trim(strKey, " ")
		if strKey == "" {
			continue
		}
		extendResources[corev1.ResourceName(strKey)] = val
	}
	nf.Spec.ExtendResources = extendResources
}

// NodeFlavorValidator validates NodeFlavor resources on create and update operations.
type NodeFlavorValidator struct {
	client.Client
	decoder admission.Decoder
}

// Handle validates node flavor resources on create, update, and delete operations.
func (v *NodeFlavorValidator) Handle(_ context.Context, req admission.Request) admission.Response {
	newFlavor := &v1.NodeFlavor{}
	var err error
	if err = v.decoder.Decode(req, newFlavor); err != nil {
		return handleError(v1.NodeFlavorKind, err)
	}
	if !newFlavor.GetDeletionTimestamp().IsZero() {
		return admission.Allowed("")
	}

	switch req.Operation {
	case admissionv1.Create, admissionv1.Update:
		err = v.validateCommon(newFlavor)
	default:
	}
	if err != nil {
		return handleError(v1.NodeFlavorKind, err)
	}
	return admission.Allowed("")
}

// validateCommon validates CPU, memory, GPU and disk specifications.
func (v *NodeFlavorValidator) validateCommon(nf *v1.NodeFlavor) error {
	if nf.Spec.Cpu.Quantity.Value() <= 0 {
		return fmt.Errorf("invalid cpu: %s", nf.Spec.Cpu.Quantity.String())
	}
	if nf.Spec.Memory.Value() <= 0 {
		return fmt.Errorf("invalid memory: %s", nf.Spec.Memory.String())
	}
	if nf.Spec.Gpu != nil {
		if !isValidGpuResource(nf.Spec.Gpu.ResourceName) {
			return fmt.Errorf("invalid gpu resourceName: %s", nf.Spec.Gpu.ResourceName)
		}
		if nf.Spec.Gpu.Quantity.Value() <= 0 {
			return fmt.Errorf("invalid gpu quantity: %s", nf.Spec.Gpu.Quantity.String())
		}
	}
	if nf.Spec.RootDisk != nil {
		if nf.Spec.RootDisk.Count <= 0 || nf.Spec.RootDisk.Quantity.Value() <= 0 {
			return fmt.Errorf("invalid root disk: %v", *nf.Spec.RootDisk)
		}
	}
	if nf.Spec.DataDisk != nil {
		if nf.Spec.DataDisk.Count <= 0 || nf.Spec.DataDisk.Quantity.Value() <= 0 {
			return fmt.Errorf("invalid root disk: %v", *nf.Spec.DataDisk)
		}
	}
	if err := validateSystemDisk(nf); err != nil {
		return err
	}
	ephemeralStorage, ok := nf.Spec.ExtendResources[corev1.ResourceEphemeralStorage]
	if ok && ephemeralStorage.Value() <= 0 {
		return fmt.Errorf("invalid %s: %v", corev1.ResourceEphemeralStorage, ephemeralStorage.String())
	}
	rdma, ok := nf.Spec.ExtendResources[corev1.ResourceName(commonconfig.GetRdmaName())]
	if ok && rdma.Value() <= 0 {
		return fmt.Errorf("invalid %s: %v", commonconfig.GetRdmaName(), rdma.String())
	}
	return nil
}

// validateImmutableFields ensures GPU and resource specifications cannot be modified.
func (v *NodeFlavorValidator) validateImmutableFields(oldFlavor, newFlavor *v1.NodeFlavor) error {
	if (newFlavor.Spec.Gpu == nil && oldFlavor.Spec.Gpu != nil) ||
		(newFlavor.Spec.Gpu != nil && oldFlavor.Spec.Gpu == nil) {
		return field.Forbidden(field.NewPath("spec").Key("gpu"), "immutable")
	}
	if newFlavor.Spec.Gpu != nil && oldFlavor.Spec.Gpu != nil {
		if newFlavor.Spec.Gpu.ResourceName != oldFlavor.Spec.Gpu.ResourceName {
			return field.Forbidden(field.NewPath("spec").Key("gpu").Key("resourceName"), "immutable")
		}
		if newFlavor.Spec.Gpu.Quantity.Value() != oldFlavor.Spec.Gpu.Quantity.Value() {
			return field.Forbidden(field.NewPath("spec").Key("gpu").Key("quantity"), "immutable")
		}
		if newFlavor.Spec.Gpu.Product != oldFlavor.Spec.Gpu.Product {
			return field.Forbidden(field.NewPath("spec").Key("gpu").Key("product"), "immutable")
		}
	}
	return nil
}

// validateSystemDisk validates the disk mount paths and the system disk selection.
func validateSystemDisk(nf *v1.NodeFlavor) error {
	if disk := nf.Spec.RootDisk; disk != nil && disk.MountPath != "" && !isValidDiskMountPath(disk.MountPath) {
		return fmt.Errorf("invalid rootDisk mountPath: %s", disk.MountPath)
	}
	if disk := nf.Spec.DataDisk; disk != nil && disk.MountPath != "" && !isValidDiskMountPath(disk.MountPath) {
		return fmt.Errorf("invalid dataDisk mountPath: %s", disk.MountPath)
	}
	switch nf.Spec.SystemDisk {
	case "", v1.SystemDiskRoot:
	case v1.SystemDiskData:
		if nf.Spec.DataDisk == nil || nf.Spec.DataDisk.MountPath == "" || nf.Spec.DataDisk.MountPath == "/" {
			return fmt.Errorf("systemDisk %s requires dataDisk.mountPath", v1.SystemDiskData)
		}
		for _, dir := range v1.SystemDiskDirs {
			if isSubPath(dir, nf.Spec.DataDisk.MountPath) {
				return fmt.Errorf("invalid dataDisk mountPath: %s is inside %s", nf.Spec.DataDisk.MountPath, dir)
			}
		}
	default:
		return fmt.Errorf("invalid systemDisk: %s", nf.Spec.SystemDisk)
	}
	return nil
}

// isValidDiskMountPath reports whether p is a clean absolute path made of plain path segments.
func isValidDiskMountPath(p string) bool {
	if p == "/" {
		return true
	}
	return diskMountPathPattern.MatchString(p) && path.Clean(p) == p
}

// isSubPath reports whether p is dir itself or a path below it.
func isSubPath(dir, p string) bool {
	return p == dir || strings.HasPrefix(p, dir+"/")
}

func isValidGpuResource(name string) bool {
	for _, n := range GpuResourceWhiteList {
		if name == n {
			return true
		}
	}
	return false
}

// getNodeFlavor retrieves the requested information.
func getNodeFlavor(ctx context.Context, cli client.Client, flavorId string) (*v1.NodeFlavor, error) {
	if flavorId == "" {
		return nil, nil
	}
	nf := &v1.NodeFlavor{}
	if err := cli.Get(ctx, client.ObjectKey{Name: flavorId}, nf); err != nil {
		return nil, err
	}
	return nf, nil
}
