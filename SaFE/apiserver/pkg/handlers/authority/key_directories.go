/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package authority

import (
	"context"
	"fmt"
	"path/filepath"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/extauth"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	jsonutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/json"
)

// LimitToKeyDirectories prepares a workload that is about to be created for the directories of the API key
// ctx carries: a read-only directory is marked to be mounted read-only, the node paths of the template are
// left out, and workspace storage is off unless the workload states it. It then checks the workload
// (CheckKeyDirectories). Without such a key it only removes the marks a request may not set.
func LimitToKeyDirectories(ctx context.Context, workload *v1.Workload) error {
	v1.RemoveAnnotation(workload, v1.WorkloadHostPathReadOnlyAnnotation)
	v1.RemoveAnnotation(workload, v1.WorkloadNodeVolumesOffAnnotation)
	dirs := extauth.KeyDirectories(ctx)
	if len(dirs) == 0 {
		return nil
	}
	v1.SetAnnotation(workload, v1.WorkloadNodeVolumesOffAnnotation, v1.TrueStr)
	if !v1.HasAnnotation(workload, v1.UseWorkspaceStorageAnnotation) {
		v1.SetAnnotation(workload, v1.UseWorkspaceStorageAnnotation, "false")
	}
	var readOnly []string
	for _, hostpath := range workload.Spec.Hostpath {
		if found, writable := keyDirectoryAccess(dirs, workload.Spec.Workspace, hostpath); found && !writable {
			readOnly = append(readOnly, filepath.Clean(hostpath))
		}
	}
	if len(readOnly) > 0 {
		v1.SetAnnotation(workload, v1.WorkloadHostPathReadOnlyAnnotation, string(jsonutils.MarshalSilently(readOnly)))
	}
	return CheckKeyDirectories(ctx, workload)
}

// CheckKeyDirectories refuses a workload that reaches more than the directories of the API key ctx carries:
// one that mounts workspace storage, node paths of its template, another path (one below a directory
// included), or a read-only directory read-write, and one whose containers could mount paths themselves. It
// is the condition for creating and changing a workload and for opening a shell in it with such a key.
// Without such a key nothing is refused.
func CheckKeyDirectories(ctx context.Context, workload *v1.Workload) error {
	dirs := extauth.KeyDirectories(ctx)
	if len(dirs) == 0 {
		return nil
	}
	refuse := func(reason string) error {
		return commonerrors.NewForbidden("the API key is limited to directories: " + reason)
	}
	switch {
	case commonworkload.IsCICD(workload) || commonworkload.HasPrivilegedTemplate(workload) || commonworkload.IsOpsJob(workload):
		return refuse(fmt.Sprintf("it works with no %s workload", workload.SpecKind()))
	case v1.IsPrivileged(workload):
		return refuse("it works with no privileged workload")
	case commonworkload.DockerInPod(workload):
		return refuse("it works with no workload that has Docker in Pod")
	case v1.GetAnnotation(workload, v1.UseWorkspaceStorageAnnotation) != "false":
		return refuse("the workload must have useWorkspaceStorage false")
	case !v1.IsNodeVolumesOff(workload):
		return refuse("the workload was not created with such a key, and may mount paths of the node")
	}
	for _, hostpath := range workload.Spec.Hostpath {
		found, writable := keyDirectoryAccess(dirs, workload.Spec.Workspace, hostpath)
		if !found {
			return refuse(fmt.Sprintf("the workload may not mount %s in workspace %s", hostpath, workload.Spec.Workspace))
		}
		if !writable && !v1.IsReadOnlyHostPath(workload, hostpath) {
			return refuse(fmt.Sprintf("the workload mounts %s read-write, and the key has it read-only", hostpath))
		}
	}
	return nil
}

// keyDirectoryAccess reports whether hostpath is one of the directories for the workspace, and whether it is
// writable.
func keyDirectoryAccess(dirs []extauth.KeyDirectory, workspace, hostpath string) (found, writable bool) {
	for _, d := range dirs {
		if d.Is(workspace, hostpath) {
			found, writable = true, writable || !d.ReadOnly
		}
	}
	return found, writable
}
