/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
)

const (
	dipExternal = "ws-external"
	// dipImportant is a member of ptWorkspace and an important user there.
	dipImportant = "dip-important"
	// dipExternalMember is a member of dipExternal only.
	dipExternalMember = "dip-external-member"
)

// newDockerInPodFixture adds a workspace with external capacity, a member of it, and an important
// user of ptWorkspace to the privileged template fixture.
func newDockerInPodFixture(t *testing.T) *privilegedTemplateFixture {
	t.Helper()
	f := newPrivilegedTemplateFixture(t)
	user := func(name string, resources map[string][]string) *v1.User {
		return &v1.User{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{v1.UserIdLabel: name},
				Annotations: map[string]string{v1.UserNameAnnotation: name}},
			Spec: v1.UserSpec{Type: v1.DefaultUserType, Roles: []v1.UserRole{v1.DefaultRole}, Resources: resources},
		}
	}
	for _, obj := range []client.Object{
		&v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: dipExternal,
			Labels: map[string]string{v1.WorkspaceExternalLabel: v1.TrueStr}}},
		user(dipImportant, map[string][]string{
			common.UserWorkspaces: {ptWorkspace}, common.UserImportantWorkspaces: {ptWorkspace}}),
		user(dipExternalMember, map[string][]string{common.UserWorkspaces: {dipExternal}}),
	} {
		require.NoError(t, f.cli.Create(t.Context(), obj))
	}
	return f
}

// postDocker creates a workload through the create route with the given dockerInPod value; nil
// leaves the field out.
func postDocker(t *testing.T, f *privilegedTemplateFixture, userId, workspace, kind string,
	dockerInPod *bool) (*v1.Workload, error) {
	t.Helper()
	req := map[string]any{
		"displayName":      "dip",
		"workspaceId":      workspace,
		"images":           []string{"img"},
		"entryPoints":      []string{"sleep"},
		"groupVersionKind": map[string]string{"version": "v1", "kind": kind},
		"resources":        []map[string]any{{"replica": 1, "cpu": "1", "memory": "1Gi"}},
	}
	if dockerInPod != nil {
		req["dockerInPod"] = *dockerInPod
	}
	body, err := json.Marshal(req)
	require.NoError(t, err)
	res, err := f.h.createWorkload(f.ginContext(t, userId, http.MethodPost, string(body)))
	if err != nil {
		return nil, err
	}
	stored := &v1.Workload{}
	require.NoError(t, f.cli.Get(t.Context(), client.ObjectKey{Name: res.(*view.CreateWorkloadResponse).WorkloadId}, stored))
	return stored, nil
}

// Every member of a workspace with external capacity may turn Docker in Pod on, for every kind;
// no grant is checked and no mark is set.
func TestDockerInPodOnExternalWorkspaceNeedsNoGrant(t *testing.T) {
	f := newDockerInPodFixture(t)
	on := true
	for _, kind := range []string{common.PytorchJobKind, common.AuthoringKind, common.DeploymentKind, common.JobKind} {
		stored, err := postDocker(t, f, dipExternalMember, dipExternal, kind, &on)
		require.NoError(t, err, kind)
		require.Equal(t, v1.TrueStr, v1.GetAnnotation(stored, v1.WorkloadDockerInPodAnnotation), kind)
		require.False(t, v1.HasAnnotation(stored, v1.WorkloadDockerInPodAuthzAnnotation), kind)
	}
}

// In a workspace without external capacity Docker in Pod takes workload/privileged: a plain member
// is refused, an important user, a workspace manager and a system administrator are marked.
func TestDockerInPodOnNativeWorkspaceNeedsPrivilegedGrant(t *testing.T) {
	f := newDockerInPodFixture(t)
	on := true
	_, err := postDocker(t, f, ptMember, ptWorkspace, common.PytorchJobKind, &on)
	require.Error(t, err)
	require.True(t, apierrors.IsForbidden(err), err)
	require.ErrorContains(t, err, "workload/privileged")

	// A manager of another workspace holds the grant only there.
	_, err = postDocker(t, f, ptOtherManager, ptWorkspace, common.PytorchJobKind, &on)
	require.True(t, apierrors.IsForbidden(err), err)

	for _, userId := range []string{dipImportant, ptManager, ptAdmin} {
		stored, err := postDocker(t, f, userId, ptWorkspace, common.PytorchJobKind, &on)
		require.NoError(t, err, userId)
		require.Equal(t, v1.TrueStr, v1.GetAnnotation(stored, v1.WorkloadDockerInPodAnnotation), userId)
		require.Equal(t, v1.TrueStr, v1.GetAnnotation(stored, v1.WorkloadDockerInPodAuthzAnnotation), userId)
	}
}

// A request that leaves the field out, or sets it false, records Docker in Pod as off and asks
// for no grant.
func TestDockerInPodDefaultsToOff(t *testing.T) {
	f := newDockerInPodFixture(t)
	off := false
	for _, value := range []*bool{nil, &off} {
		stored, err := postDocker(t, f, ptMember, ptWorkspace, common.PytorchJobKind, value)
		require.NoError(t, err)
		require.Equal(t, "false", v1.GetAnnotation(stored, v1.WorkloadDockerInPodAnnotation))
		require.False(t, v1.HasAnnotation(stored, v1.WorkloadDockerInPodAuthzAnnotation))
	}
}

// A CI/CD kind is authorized by workload/cicd-privileged, which every member holds, so a member
// turns Docker in Pod on without workload/privileged. An EphemeralRunner or UnifiedJob created
// without the field carries no value: it takes the value of its scale set at admission.
func TestDockerInPodOnCICDKinds(t *testing.T) {
	f := newDockerInPodFixture(t)
	on := true
	for _, kind := range []string{common.CICDEphemeralRunnerKind, common.UnifiedJobKind} {
		stored, err := postDocker(t, f, ptMember, ptWorkspace, kind, &on)
		require.NoError(t, err, kind)
		require.Equal(t, v1.TrueStr, v1.GetAnnotation(stored, v1.WorkloadDockerInPodAnnotation), kind)
		require.False(t, v1.HasAnnotation(stored, v1.WorkloadDockerInPodAuthzAnnotation), kind)

		stored, err = postDocker(t, f, ptMember, ptWorkspace, kind, nil)
		require.NoError(t, err, kind)
		require.False(t, v1.HasAnnotation(stored, v1.WorkloadDockerInPodAnnotation), kind)
	}
}

// The detail response reports what the workload was created with.
func TestGetResponseReportsDockerInPod(t *testing.T) {
	f := newDockerInPodFixture(t)
	for _, on := range []bool{true, false} {
		for _, kind := range []string{common.PytorchJobKind, common.CICDScaleRunnerSetKind} {
			result := f.h.cvtDBWorkloadToGetResponse(t.Context(), nil, nil, &dbclient.Workload{
				WorkloadId: "w", GVK: `{"version":"v1","kind":"` + kind + `"}`,
				DockerInPod: sql.NullBool{Bool: on, Valid: true},
			})
			require.Equal(t, on, result.DockerInPod, kind)
		}
	}
}

// A record that stores no value reports what a workload of its kind without the annotation runs
// with, so resuming it from the response keeps its Docker.
func TestGetResponseReportsDockerInPodOfRecordWithoutValue(t *testing.T) {
	f := newDockerInPodFixture(t)
	for kind, want := range map[string]bool{
		common.CICDScaleRunnerSetKind:  true,
		common.CICDEphemeralRunnerKind: true,
		common.UnifiedJobKind:          true,
		common.CICDGithubRunnerKind:    false,
		common.PytorchJobKind:          false,
	} {
		result := f.h.cvtDBWorkloadToGetResponse(t.Context(), nil, nil, &dbclient.Workload{
			WorkloadId: "w", GVK: `{"version":"v1","kind":"` + kind + `"}`,
		})
		require.Equal(t, want, result.DockerInPod, kind)
	}
}
