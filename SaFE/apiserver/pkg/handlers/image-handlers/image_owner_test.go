/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package image_handlers

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	sqrl "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority/authtest"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	mock_client "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/mock"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

// Users of the image owner tests. The names are what the image records keep as created_by.
const (
	aliceId, aliceName = "alice-id", "Alice"
	bobId, bobName     = "bob-id", "Bob"
	adminId, adminName = "admin-id", "Admin"
	readonlyId         = "readonly-id"
	agentId            = "agent-id"
	aliceSecret        = "alice-image-secret"
	sharedSecret       = "shared-image-secret"
)

// ownerHandler builds a handler with the chart's built-in roles, two default users, a system administrator, a read-only
// one, and two image secrets of the first user. The second secret is an image secret of the workspace of the second user.
func ownerHandler(t *testing.T, m *mock_client.MockInterface) *ImageHandler {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))
	user := func(id string, role v1.UserRole) *v1.User {
		u := &v1.User{ObjectMeta: metav1.ObjectMeta{Name: id},
			Spec: v1.UserSpec{Type: v1.DefaultUserType, Roles: []v1.UserRole{role}}}
		if id == bobId {
			u.Spec.Resources = map[string][]string{common.UserWorkspaces: {"gone", "team"}}
		}
		return u
	}
	objs := append(authtest.ChartRoles(t), user(aliceId, v1.DefaultRole), user(bobId, v1.DefaultRole), user(agentId, v1.IsolatedUserRole),
		user(adminId, v1.SystemAdminRole), user(readonlyId, v1.SystemAdminReadonlyRole),
		&v1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "team"},
			Spec: v1.WorkspaceSpec{ImageSecrets: []corev1.ObjectReference{{Name: sharedSecret}}}})
	for _, name := range []string{aliceSecret, sharedSecret} {
		objs = append(objs, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: common.PrimusSafeNamespace,
			Labels: map[string]string{v1.SecretTypeLabel: string(v1.SecretImage), v1.UserIdLabel: aliceId}}})
	}
	cl := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	return &ImageHandler{Client: cl, dbClient: m, clientSet: k8sfake.NewSimpleClientset(),
		accessController: &authority.AccessController{Client: cl}}
}

// ownerCtx is a request context of the given user.
func ownerCtx(t *testing.T, userId, userName, method, body string, params gin.Params) *gin.Context {
	t.Helper()
	c := ginCtx(t, method, body, params)
	c.Set(common.UserId, userId)
	c.Set(common.UserName, userName)
	return c
}

// ownerCases are the callers of an operation on something Alice created.
var ownerCases = []struct {
	id, name string
	allowed  bool
}{
	{aliceId, aliceName, true},
	{adminId, adminName, true},
	{bobId, bobName, false},
	// A user with the creator's name is another user where the record has the creator's id.
	{bobId, aliceName, false},
}

// A user imports with an image secret only when the secret can be read, as for a workload.
func TestImportImageChecksTheSecret(t *testing.T) {
	for _, tc := range ownerCases {
		m := mock_client.NewMockInterface(gomock.NewController(t))
		if tc.allowed {
			m.EXPECT().GetDefaultRegistryInfo(gomock.Any()).Return(nil, nil)
		}
		c := ownerCtx(t, tc.id, tc.name, http.MethodPost,
			`{"source":"registry.example.com/private/app:v1","secretId":"`+aliceSecret+`"}`, nil)
		_, err := ownerHandler(t, m).importImage(c)
		require.Error(t, err, "no default registry is configured")
		require.Equal(t, !tc.allowed, apierrors.IsForbidden(err), "%+v: %v", tc, err)
	}
}

// An image secret of a workspace is usable by the members of the workspace, who may use it for a workload there.
func TestImageSecretOfAWorkspace(t *testing.T) {
	h := ownerHandler(t, nil)
	secret, err := h.getAndValidateImageSecret(t.Context(), sharedSecret, bobId)
	require.NoError(t, err)
	require.Equal(t, sharedSecret, secret.Name)

	bob := &v1.User{}
	require.NoError(t, h.Get(t.Context(), ctrlclient.ObjectKey{Name: bobId}, bob))
	bob.Spec.Resources = nil
	require.NoError(t, h.Update(t.Context(), bob))
	_, err = h.getAndValidateImageSecret(t.Context(), sharedSecret, bobId)
	require.True(t, apierrors.IsForbidden(err), "not a member of the workspace: %v", err)
}

// An import that finds the image recorded by another request returns that image and leaves its record alone.
func TestRecordImportedImage(t *testing.T) {
	image := &model.Image{Tag: "dst:tag", CreatedByID: bobId}
	m := mock_client.NewMockInterface(gomock.NewController(t))
	m.EXPECT().UpsertImage(gomock.Any(), image).Return(nil)
	existing, err := ownerHandler(t, m).recordImportedImage(t.Context(), image)
	require.NoError(t, err)
	require.Zero(t, existing)

	m.EXPECT().UpsertImage(gomock.Any(), image).Return(commonerrors.NewAlreadyExist("dst:tag"))
	m.EXPECT().GetImageByTag(gomock.Any(), "dst:tag").Return(&model.Image{ID: 7, CreatedByID: aliceId}, nil)
	existing, err = ownerHandler(t, m).recordImportedImage(t.Context(), image)
	require.NoError(t, err)
	require.Equal(t, int32(7), existing)

	m.EXPECT().UpsertImage(gomock.Any(), image).Return(commonerrors.NewAlreadyExist("dst:tag"))
	m.EXPECT().GetImageByTag(gomock.Any(), "dst:tag").Return(nil, nil)
	_, err = ownerHandler(t, m).recordImportedImage(t.Context(), image)
	require.True(t, commonerrors.IsAlreadyExist(err), "the other record is deleted before it is read: %v", err)

	m.EXPECT().UpsertImage(gomock.Any(), image).Return(errors.New("down"))
	_, err = ownerHandler(t, m).recordImportedImage(t.Context(), image)
	require.ErrorContains(t, err, "down")
}

// An imported image is deleted by its creator or a system administrator. A record without the creator's id is
// matched by name.
func TestDeleteImageNeedsTheCreator(t *testing.T) {
	remove := func(id, name string, image *model.Image, allowed bool) error {
		m := mock_client.NewMockInterface(gomock.NewController(t))
		m.EXPECT().GetImage(gomock.Any(), int32(7)).Return(image, nil)
		if allowed {
			m.EXPECT().DeleteImage(gomock.Any(), int32(7), id).Return(nil)
			m.EXPECT().GetImportImageByImageID(gomock.Any(), int32(7)).Return(nil, nil)
		}
		_, err := ownerHandler(t, m).deleteImage(ownerCtx(t, id, name, http.MethodDelete, "", gin.Params{{Key: "id", Value: "7"}}))
		return err
	}
	for _, tc := range ownerCases {
		err := remove(tc.id, tc.name, &model.Image{ID: 7, CreatedBy: aliceName, CreatedByID: aliceId}, tc.allowed)
		require.Equal(t, !tc.allowed, apierrors.IsForbidden(err), "%+v: %v", tc, err)
	}
	old := &model.Image{ID: 7, CreatedBy: aliceName}
	require.NoError(t, remove(aliceId, aliceName, old, true))
	require.NoError(t, remove(aliceId, aliceName, &model.Image{ID: 7, CreatedBy: aliceId}, true), "a record that has the id as the name")
	require.NoError(t, remove(adminId, adminName, old, true))
	require.True(t, apierrors.IsForbidden(remove(bobId, bobName, old, false)))
	require.True(t, apierrors.IsForbidden(ownerHandler(t, nil).authorizeCreator(
		ownerCtx(t, readonlyId, "Reader", http.MethodDelete, "", nil), aliceId, aliceName)), "a read-only administrator")
	require.True(t, apierrors.IsForbidden(remove(bobId, "", &model.Image{ID: 7}, false)), "a record without a creator")
}

// A saved image is deleted by the user of its job or a system administrator.
func TestDeleteExportedImageNeedsTheCreator(t *testing.T) {
	for _, tc := range ownerCases {
		m := mock_client.NewMockInterface(gomock.NewController(t))
		m.EXPECT().GetOpsJob(gomock.Any(), "j1").Return(&dbclient.OpsJob{JobId: "j1",
			UserId:   sql.NullString{String: aliceId, Valid: true},
			UserName: sql.NullString{String: aliceName, Valid: true}}, nil)
		if tc.allowed {
			m.EXPECT().SetOpsJobDeleted(gomock.Any(), "j1").Return(nil)
		}
		_, err := ownerHandler(t, m).deleteExportedImage(
			ownerCtx(t, tc.id, tc.name, http.MethodDelete, "", gin.Params{{Key: "jobId", Value: "j1"}}))
		require.Equal(t, !tc.allowed, apierrors.IsForbidden(err), "%+v: %v", tc, err)
	}
}

// An import is retried, with the secret of its creator, by the creator or a system administrator.
func TestRetryImportNeedsTheCreator(t *testing.T) {
	for _, tc := range ownerCases {
		m := mock_client.NewMockInterface(gomock.NewController(t))
		m.EXPECT().GetImage(gomock.Any(), int32(5)).
			Return(&model.Image{ID: 5, CreatedBy: aliceName, CreatedByID: aliceId}, nil)
		if tc.allowed {
			m.EXPECT().GetImportImageByImageID(gomock.Any(), int32(5)).Return(
				&model.ImageImportJob{ID: 9, ImageID: 5, SrcTag: "src:tag", DstName: "dst:tag", Os: "linux", Arch: "amd64"}, nil)
			m.EXPECT().UpsertImage(gomock.Any(), gomock.Any()).Return(nil)
			m.EXPECT().UpsertImageImportJob(gomock.Any(), gomock.Any()).Return(nil)
		}
		_, err := ownerHandler(t, m).retryDispatchImportImageJob(
			ownerCtx(t, tc.id, tc.name, http.MethodPut, "", gin.Params{{Key: "id", Value: "5"}}))
		require.Equal(t, !tc.allowed, apierrors.IsForbidden(err), "%+v: %v", tc, err)
	}
}

// The image list names the secret of an image only to its creator and to system administrators, the read-only ones
// included, in both formats.
func TestListImageHidesOtherUsersSecrets(t *testing.T) {
	cases := append(slices.Clone(ownerCases), struct {
		id, name string
		allowed  bool
	}{readonlyId, "Reader", true})
	for _, tc := range cases {
		want := ""
		if tc.allowed {
			want = aliceSecret
		}
		for _, query := range []string{"?flat=true", ""} {
			m := mock_client.NewMockInterface(gomock.NewController(t))
			m.EXPECT().SelectImages(gomock.Any(), gomock.Any()).Return([]*model.Image{{ID: 1, Tag: "harbor.io/proj/app:v1",
				CreatedBy: aliceName, CreatedByID: aliceId, SecretID: aliceSecret}}, 1, nil)
			c := ownerCtx(t, tc.id, tc.name, http.MethodGet, "", nil)
			c.Request.URL.RawQuery = query[min(1, len(query)):]
			res, err := ownerHandler(t, m).listImage(c)
			require.NoError(t, err)
			var got string
			if flat, ok := res.([]Image); ok {
				got = flat[0].SecretId
			} else {
				got = res.(*GetImageResponse).Items[0].Artifacts[0].SecretId
			}
			require.Equal(t, want, got, "%+v, query %q", tc, query)
		}
	}
}

// An imported image records who imported it by id and name.
func TestNewImportedImageRecordsTheCreator(t *testing.T) {
	image := newImportedImage(&ImportImageMetaInfo{SourceImageName: "src:tag", DestImageName: "dst:tag", OsArch: "linux/amd64", Size: 3},
		aliceSecret, aliceId, aliceName)
	require.Equal(t, aliceId, image.CreatedByID)
	require.Equal(t, aliceName, image.CreatedBy)
	require.Equal(t, aliceSecret, image.SecretID)
	require.Equal(t, "dst:tag", image.Tag)
	require.Equal(t, "Import from src:tag", image.Description)
	require.Equal(t, common.ImageImportPendingStatus, image.Status)
	require.Equal(t, &RelationDigest{Size: 3}, image.RelationDigest["linux/amd64"])
}

// An image saved from a container is listed with its workload and holds what the container did: a user whose roles give
// access to their own workloads only is listed the images they saved, whichever user the request names.
func TestSavedImagesOfAnIsolatedUser(t *testing.T) {
	for user, limited := range map[string]bool{agentId: true, aliceId: false, adminId: false} {
		m := mock_client.NewMockInterface(gomock.NewController(t))
		check := func(q sqrl.Sqlizer) {
			cond, args, err := q.ToSql()
			require.NoError(t, err)
			require.Equal(t, limited, strings.Contains(cond, "user_id = ") && slices.Contains(args, any(user)), "%s: %s %v", user, cond, args)
		}
		m.EXPECT().SelectJobs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, q sqrl.Sqlizer, _ []string, _, _ int) ([]*dbclient.OpsJob, error) {
				check(q)
				return nil, nil
			})
		m.EXPECT().CountJobs(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, q sqrl.Sqlizer) (int, error) { check(q); return 0, nil })
		_, err := ownerHandler(t, m).listExportedImage(ownerCtx(t, user, user, http.MethodGet, "", nil))
		require.NoError(t, err)
	}
}

// An isolated user who manages a workspace is listed the images saved in it too.
func TestSavedImagesOfAnIsolatedManager(t *testing.T) {
	m := mock_client.NewMockInterface(gomock.NewController(t))
	h := ownerHandler(t, m)
	agent := &v1.User{}
	require.NoError(t, h.Get(t.Context(), ctrlclient.ObjectKey{Name: agentId}, agent))
	agent.Spec.Resources = map[string][]string{common.UserManagedWorkspaces: {"team"}}
	require.NoError(t, h.Update(t.Context(), agent))
	check := func(q sqrl.Sqlizer) {
		cond, args, err := q.ToSql()
		require.NoError(t, err)
		require.Regexp(t, `\(user_id = \? OR workspace IN \(\?\)\)`, cond)
		require.Subset(t, args, []any{agentId, "team"})
	}
	m.EXPECT().SelectJobs(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, q sqrl.Sqlizer, _ []string, _, _ int) ([]*dbclient.OpsJob, error) {
			check(q)
			return nil, nil
		})
	m.EXPECT().CountJobs(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, q sqrl.Sqlizer) (int, error) { check(q); return 0, nil })
	_, err := h.listExportedImage(ownerCtx(t, agentId, agentId, http.MethodGet, "", nil))
	require.NoError(t, err)
}
