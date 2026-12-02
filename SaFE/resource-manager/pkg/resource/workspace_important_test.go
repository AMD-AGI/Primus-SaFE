/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"testing"

	"gotest.tools/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/scheme"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
)

// Deleting a workspace removes it from the workspaces where users are important users only.
func TestClearImportantUsersOnWorkspaceDeletion(t *testing.T) {
	marked := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "marked"}}
	commonuser.AssignWorkspace(marked, "ws-a", "ws-b")
	commonuser.AssignImportantWorkspace(marked, "ws-a", "ws-b")
	other := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "other"}}
	commonuser.AssignImportantWorkspace(other, "ws-b")
	cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(marked, other).Build()
	r := newMockWorkspaceReconciler(cl)

	workspace := &v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws-a"}}
	assert.NilError(t, r.clearImportantUsers(context.Background(), workspace))

	got := &v1.User{}
	assert.NilError(t, cl.Get(context.Background(), client.ObjectKey{Name: "marked"}, got))
	assert.DeepEqual(t, commonuser.GetImportantWorkspace(got), []string{"ws-b"})
	assert.DeepEqual(t, commonuser.GetWorkspace(got), []string{"ws-a", "ws-b"})
	assert.NilError(t, cl.Get(context.Background(), client.ObjectKey{Name: "other"}, got))
	assert.DeepEqual(t, commonuser.GetImportantWorkspace(got), []string{"ws-b"})
}
