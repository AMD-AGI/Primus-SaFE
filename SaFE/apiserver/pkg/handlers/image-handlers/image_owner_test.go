/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package image_handlers

import (
	"database/sql"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority/authtest"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	mock_client "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/mock"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
)

// Users of the image owner tests. The names are what the image records keep as created_by.
const (
	aliceId, aliceName = "alice-id", "Alice"
	bobId, bobName     = "bob-id", "Bob"
	adminId, adminName = "admin-id", "Admin"
	aliceSecret        = "alice-image-secret"
)

// ownerHandler builds a handler with the chart's built-in roles, two default users, a system administrator and an
// image secret of the first user.
func ownerHandler(t *testing.T, m *mock_client.MockInterface) *ImageHandler {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))
	user := func(id string, role v1.UserRole) *v1.User {
		return &v1.User{ObjectMeta: metav1.ObjectMeta{Name: id},
			Spec: v1.UserSpec{Type: v1.DefaultUserType, Roles: []v1.UserRole{role}}}
	}
	objs := append(authtest.ChartRoles(t), user(aliceId, v1.DefaultRole), user(bobId, v1.DefaultRole),
		user(adminId, v1.SystemAdminRole),
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: aliceSecret, Namespace: common.PrimusSafeNamespace,
			Labels: map[string]string{v1.SecretTypeLabel: string(v1.SecretImage), v1.UserIdLabel: aliceId}}})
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
	require.NoError(t, remove(adminId, adminName, old, true))
	require.True(t, apierrors.IsForbidden(remove(bobId, bobName, old, false)))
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

// The image list names the secret of an image only to its creator and system administrators, in both formats.
func TestListImageHidesOtherUsersSecrets(t *testing.T) {
	for _, tc := range ownerCases {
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
