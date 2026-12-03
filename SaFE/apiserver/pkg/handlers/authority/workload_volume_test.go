/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package authority

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority/authtest"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

const pvWorkspace = "pv-ws"

// newPrivilegedVolumeController is an access controller over the built-in roles as the chart ships
// them, a member of pvWorkspace, an important user of it, its manager and a system administrator.
func newPrivilegedVolumeController(t *testing.T) *AccessController {
	t.Helper()
	user := func(name string, roles []v1.UserRole, workspaces, managed, important []string) *v1.User {
		return &v1.User{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{v1.UserIdLabel: name}},
			Spec: v1.UserSpec{Type: v1.DefaultUserType, Roles: roles, Resources: map[string][]string{
				common.UserWorkspaces: workspaces, common.UserManagedWorkspaces: managed,
				common.UserImportantWorkspaces: important}},
		}
	}
	ws := []string{pvWorkspace}
	objs := append(authtest.ChartRoles(t),
		user("pv-member", []v1.UserRole{v1.DefaultRole}, ws, nil, nil),
		user("pv-important", []v1.UserRole{v1.DefaultRole}, ws, nil, ws),
		user("pv-manager", []v1.UserRole{v1.DefaultRole}, ws, ws, nil),
		user("pv-admin", []v1.UserRole{v1.SystemAdminRole}, nil, nil, nil),
	)
	sch := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(sch))
	return &AccessController{Client: fake.NewClientBuilder().WithScheme(sch).WithObjects(objs...).Build()}
}

// privilegedVolumeWorkspace has a PFS volume for training that requires the grant and a hostpath
// volume over /shared that does not.
func privilegedVolumeWorkspace(requires bool) *v1.Workspace {
	return &v1.Workspace{
		ObjectMeta: metav1.ObjectMeta{Name: pvWorkspace},
		Spec: v1.WorkspaceSpec{Volumes: []v1.WorkspaceVolume{
			{Id: 1, Type: v1.PFS, MountPath: "/ceph", Scopes: []v1.WorkspaceScope{v1.TrainScope},
				RequiresPrivilegedGrant: requires},
			{Id: 2, Type: v1.HOSTPATH, HostPath: "/shared", MountPath: "/shared"},
			{Id: 3, Type: v1.HOSTPATH, HostPath: "/shared/admin", MountPath: "/admin", RequiresPrivilegedGrant: requires},
		}},
	}
}

// pvWorkload is a workload of the given kind in pvWorkspace that runs as owner ("" for the
// requester) and already carries a mark it must not keep unless the check sets it.
func pvWorkload(kind, owner string) *v1.Workload {
	w := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "w", Labels: map[string]string{},
		Annotations: map[string]string{v1.WorkloadPrivilegedVolumesAuthzAnnotation: v1.TrueStr}}}
	w.Spec.Workspace = pvWorkspace
	w.Spec.GroupVersionKind = v1.GroupVersionKind{Version: "v1", Kind: kind}
	if owner != "" {
		w.Labels[v1.UserIdLabel] = owner
	}
	return w
}

// The mark is set only when the workspace has a volume requiring the grant for the workload's
// scope, the requester holds workload/privileged in the workspace and, when the workload runs as
// another user, so does that user; otherwise any mark the workload carried is removed and the
// workload is not refused.
func TestAuthorizeWorkloadPrivilegedVolumes(t *testing.T) {
	a := newPrivilegedVolumeController(t)
	for _, tt := range []struct {
		name, requester, owner, kind string
		requires, want               bool
	}{
		{"member", "pv-member", "", common.PytorchJobKind, true, false},
		{"important user", "pv-important", "", common.PytorchJobKind, true, true},
		{"manager", "pv-manager", "", common.PytorchJobKind, true, true},
		{"admin", "pv-admin", "", common.PytorchJobKind, true, true},
		{"admin for itself as owner", "pv-admin", "pv-admin", common.PytorchJobKind, true, true},
		{"admin for a member", "pv-admin", "pv-member", common.PytorchJobKind, true, false},
		{"admin for an important user", "pv-admin", "pv-important", common.PytorchJobKind, true, true},
		{"admin for the manager", "pv-admin", "pv-manager", common.PytorchJobKind, true, true},
		{"admin for an unknown user", "pv-admin", "nobody", common.PytorchJobKind, true, false},
		{"manager, no such volume", "pv-manager", "", common.PytorchJobKind, false, false},
		{"manager, inference has only the hostpath one", "pv-manager", "", common.DeploymentKind, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := pvWorkload(tt.kind, tt.owner)
			err := a.AuthorizeWorkloadPrivilegedVolumes(AccessInput{Context: context.Background(), UserId: tt.requester},
				w, privilegedVolumeWorkspace(tt.requires))
			require.NoError(t, err)
			require.Equal(t, tt.want, v1.HasAnnotation(w, v1.WorkloadPrivilegedVolumesAuthzAnnotation))
		})
	}
	// Without a workspace (storage turned off) there is nothing to decide.
	w := pvWorkload(common.PytorchJobKind, "")
	require.NoError(t, a.AuthorizeWorkloadPrivilegedVolumes(AccessInput{Context: context.Background(),
		UserId: "pv-manager"}, w, nil))
	require.False(t, v1.HasAnnotation(w, v1.WorkloadPrivilegedVolumesAuthzAnnotation))
}

// A workload the apiserver marked for workload/cicd-privileged runs privileged containers, so the
// volumes requiring the grant are mounted into it when the requester and, if it runs as another
// user, that user hold workload/cicd-privileged; without that mark a member's CI/CD workload gets
// no volume mark.
func TestAuthorizeWorkloadPrivilegedVolumesForCICDPrivileged(t *testing.T) {
	a := newPrivilegedVolumeController(t)
	for _, tt := range []struct {
		name, requester, owner string
		cicdMark, want         bool
	}{
		{"member with the cicd-privileged mark", "pv-member", "", true, true},
		{"member without the cicd-privileged mark", "pv-member", "", false, false},
		{"admin for a member with the cicd-privileged mark", "pv-admin", "pv-member", true, true},
		{"admin for an unknown user with the cicd-privileged mark", "pv-admin", "nobody", true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := pvWorkload(common.CICDGithubRunnerKind, tt.owner)
			if tt.cicdMark {
				v1.SetAnnotation(w, v1.WorkloadCICDPrivilegedAuthzAnnotation, v1.TrueStr)
			}
			require.NoError(t, a.AuthorizeWorkloadPrivilegedVolumes(AccessInput{Context: context.Background(),
				UserId: tt.requester}, w, privilegedVolumeWorkspace(true)))
			require.Equal(t, tt.want, v1.HasAnnotation(w, v1.WorkloadPrivilegedVolumesAuthzAnnotation))
		})
	}
}

// An important user holds workload/privileged through the important-user role, so naming a path that
// reaches a volume requiring the grant is admitted and marked, as it is for the manager.
func TestAuthorizeWorkloadHostPathAdmitsPrivilegedVolume(t *testing.T) {
	a := newPrivilegedVolumeController(t)
	for _, who := range []string{"pv-important", "pv-manager"} {
		w := pvWorkload(common.PytorchJobKind, "")
		w.Spec.Hostpath = []string{"/shared/team", "/shared/admin/keys"}
		require.NoError(t, a.AuthorizeWorkloadHostPath(AccessInput{Context: context.Background(), UserId: who},
			w, privilegedVolumeWorkspace(true)))
		require.Equal(t, v1.TrueStr, v1.GetAnnotation(w, v1.WorkloadHostPathAuthzAnnotation), who)
	}
}
