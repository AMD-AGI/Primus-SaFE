/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

const hpPlainMember = "hp-plain-member"

// authDockerAs runs the Docker sidecar authorization of a GithubRunner in hpWorkspace as the user.
func authDockerAs(t *testing.T, f *hostPathFixture, userId string, verb v1.RoleVerb) error {
	t.Helper()
	user := &v1.User{}
	require.NoError(t, f.cli.Get(t.Context(), client.ObjectKey{Name: userId}, user))
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/workloads", nil)
	c.Set(common.UserId, userId)
	workload := &v1.Workload{
		ObjectMeta: metav1.ObjectMeta{Name: "runner"},
		Spec: v1.WorkloadSpec{
			Workspace:        hpWorkspace,
			GroupVersionKind: v1.GroupVersionKind{Version: "v1", Kind: common.CICDGithubRunnerKind},
		},
	}
	roles := f.h.accessController.GetRoles(t.Context(), user)
	return f.h.authWorkloadDocker(c, workload, verb, user, roles)
}

// The Docker sidecar runs privileged, so it takes workload/privileged: important members, the
// workspace manager and a system administrator hold it, a plain member does not.
func TestAuthWorkloadDocker(t *testing.T) {
	f := newHostPathFixture(t)
	plain := &v1.User{
		ObjectMeta: metav1.ObjectMeta{Name: hpPlainMember, Labels: map[string]string{v1.UserIdLabel: hpPlainMember},
			Annotations: map[string]string{v1.UserNameAnnotation: hpPlainMember}},
		Spec: v1.UserSpec{Type: v1.DefaultUserType, Roles: []v1.UserRole{v1.DefaultRole},
			Resources: map[string][]string{common.UserWorkspaces: {hpWorkspace}}},
	}
	require.NoError(t, f.cli.Create(t.Context(), plain))

	for _, who := range []string{hpMember, hpManager, hpAdmin} {
		require.NoError(t, authDockerAs(t, f, who, v1.CreateVerb), who)
	}
	err := authDockerAs(t, f, hpPlainMember, v1.CreateVerb)
	require.Error(t, err)
	require.True(t, apierrors.IsForbidden(err))
	require.Contains(t, err.Error(), "workload/privileged")
	require.Error(t, authDockerAs(t, f, hpPlainMember, v1.UpdateVerb))
}

// dockerEnabled applies only to GithubRunner workloads: any other kind is refused before anything is created.
func TestDockerEnabledRefusedForOtherKinds(t *testing.T) {
	f := newHostPathFixture(t)
	body, err := json.Marshal(map[string]any{
		"displayName":      "hp",
		"workspaceId":      hpWorkspace,
		"images":           []string{"img"},
		"entryPoints":      []string{"sleep"},
		"groupVersionKind": map[string]string{"version": "v1", "kind": common.PytorchJobKind},
		"resources":        []map[string]any{{"replica": 1, "cpu": "1", "memory": "1Gi"}},
		"dockerEnabled":    true,
	})
	require.NoError(t, err)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/workloads", strings.NewReader(string(body)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(common.UserId, hpAdmin)
	_, err = f.h.createWorkload(c)
	require.Error(t, err)
	require.True(t, apierrors.IsBadRequest(err), err.Error())
	require.Equal(t, 0, f.workloadCount(t))
}
