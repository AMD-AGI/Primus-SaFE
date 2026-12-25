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
	"net/http/httptest"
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
	k8stesting "k8s.io/client-go/testing"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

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
			m.EXPECT().DeleteImage(gomock.Any(), image, id).Return(true, nil)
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

// An image that another request changed after the creator was checked is neither deleted nor cleaned up.
func TestDeleteAChangedImage(t *testing.T) {
	for _, down := range []error{nil, errors.New("down")} {
		m := mock_client.NewMockInterface(gomock.NewController(t))
		image := &model.Image{ID: 7, CreatedByID: aliceId}
		m.EXPECT().GetImage(gomock.Any(), int32(7)).Return(image, nil)
		m.EXPECT().DeleteImage(gomock.Any(), image, aliceId).Return(false, down)
		_, err := ownerHandler(t, m).deleteImage(ownerCtx(t, aliceId, aliceName, http.MethodDelete, "", gin.Params{{Key: "id", Value: "7"}}))
		require.Error(t, err)
		require.Equal(t, down == nil, apierrors.IsConflict(err), "%v", err)
	}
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
		m.EXPECT().GetImportImageByImageID(gomock.Any(), int32(5)).Return(
			&model.ImageImportJob{ID: 9, ImageID: 5, SrcTag: "src:tag", DstName: "dst:tag", Os: "linux", Arch: "amd64"}, nil)
		if tc.allowed {
			m.EXPECT().UpdateImport(gomock.Any(), gomock.Any(), gomock.Any(), common.ImageImportingStatus).Return(true, nil)
		}
		_, err := ownerHandler(t, m).retryDispatchImportImageJob(
			ownerCtx(t, tc.id, tc.name, http.MethodPut, "", gin.Params{{Key: "id", Value: "5"}}))
		require.Equal(t, !tc.allowed, apierrors.IsForbidden(err), "%+v: %v", tc, err)
	}
}

// A retry stops the job it replaces. When it cannot be recorded, because another request changed the import, it stops the
// job it started. A retry that starts no job changes nothing.
func TestRetryImportLeavesOneJob(t *testing.T) {
	down := errors.New("down")
	for _, tc := range []struct {
		name          string
		dispatch, err error
		recorded      bool
		left          string
	}{
		{name: "retried", recorded: true, left: "imptimg-5-"},
		{name: "changed", left: "old-job"},
		{name: "not recorded", err: down, left: "old-job"},
		{name: "not started", dispatch: down, left: "old-job"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := mock_client.NewMockInterface(gomock.NewController(t))
			m.EXPECT().GetImage(gomock.Any(), int32(5)).
				Return(&model.Image{ID: 5, Status: common.ImageImportFailedStatus, CreatedByID: aliceId}, nil)
			job := &model.ImageImportJob{ID: 9, ImageID: 5, JobName: "old-job", SrcTag: "src:tag", DstName: "dst:tag"}
			m.EXPECT().GetImportImageByImageID(gomock.Any(), int32(5)).Return(job, nil)
			if tc.dispatch == nil {
				m.EXPECT().UpdateImport(gomock.Any(), job, gomock.Not("old-job"), common.ImageImportingStatus).Return(tc.recorded, tc.err)
			}
			h := ownerHandler(t, m)
			require.NoError(t, h.Create(t.Context(), &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "old-job", Namespace: common.PrimusSafeNamespace}}))
			h.Client = interceptor.NewClient(h.Client.(ctrlclient.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.CreateOption) error {
					if tc.dispatch != nil {
						return tc.dispatch
					}
					return c.Create(ctx, obj, opts...)
				}})
			_, err := h.retryDispatchImportImageJob(ownerCtx(t, aliceId, aliceName, http.MethodPut, "", gin.Params{{Key: "id", Value: "5"}}))
			require.Equal(t, tc.recorded, err == nil, "%v", err)
			require.Equal(t, tc.name == "changed", apierrors.IsConflict(err), "%v", err)
			jobs := &batchv1.JobList{}
			require.NoError(t, h.List(t.Context(), jobs))
			require.Len(t, jobs.Items, 1)
			require.True(t, strings.HasPrefix(jobs.Items[0].Name, tc.left), jobs.Items[0].Name)
		})
	}
}

// A job that cannot be deleted does not fail the retry that replaces it.
func TestDeleteImportJobIsBestEffort(t *testing.T) {
	h := ownerHandler(t, nil)
	deleted := []string{}
	h.Client = interceptor.NewClient(h.Client.(ctrlclient.WithWatch), interceptor.Funcs{
		Delete: func(ctx context.Context, _ ctrlclient.WithWatch, obj ctrlclient.Object, _ ...ctrlclient.DeleteOption) error {
			deleted = append(deleted, obj.GetName())
			require.NoError(t, ctx.Err(), "the end of the request does not stop it")
			return errors.New("down")
		}})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	h.deleteImportJob(ctx, "")
	h.deleteImportJob(ctx, "old-job")
	require.Equal(t, []string{"old-job"}, deleted)
}

// An import whose job record cannot be read is not retried.
func TestRetryImportWithoutItsJobRecord(t *testing.T) {
	m := mock_client.NewMockInterface(gomock.NewController(t))
	m.EXPECT().GetImportImageByImageID(gomock.Any(), int32(5)).Return(nil, errors.New("down"))
	_, err := ownerHandler(t, m).retryDispatchImportImageJob(
		ownerCtx(t, aliceId, aliceName, http.MethodPut, "", gin.Params{{Key: "id", Value: "5"}}))
	require.ErrorContains(t, err, "down")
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

// imageRegistry serves the manifest of one image under every name, and returns its host.
func imageRegistry(t *testing.T) string {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/manifests/") {
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			_, _ = w.Write([]byte(`{"schemaVersion":2,"config":{"size":1},"layers":[{"size":2}]}`))
		}
	}))
	t.Cleanup(server.Close)
	return server.Listener.Addr().String()
}

// An import that failed for good is taken over by the import of another user, with the secret of that user only. One whose
// job may still start a pod, or that did not fail, is reported as existing.
func TestImportOverAFailedImport(t *testing.T) {
	host := imageRegistry(t)
	failed := batchv1.JobStatus{Failed: 7, Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}}
	for _, tc := range []struct {
		name      string
		status    string
		job       *batchv1.JobStatus
		raced     bool
		reserved  bool
		takenOver bool
	}{
		{name: "the job is gone", status: common.ImageImportFailedStatus, takenOver: true},
		{name: "the job failed", status: common.ImageImportFailedStatus, job: &failed, takenOver: true},
		{name: "the job retries", status: common.ImageImportFailedStatus, job: &batchv1.JobStatus{Failed: 1}},
		{name: "another import was first", status: common.ImageImportFailedStatus, raced: true},
		{name: "another import has the record", status: common.ImageImportFailedStatus, reserved: true},
		{name: "importing", status: common.ImageImportingStatus},
		{name: "ready", status: common.ImageImportReadyStatus},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := mock_client.NewMockInterface(gomock.NewController(t))
			h := ownerHandler(t, m)
			if tc.job != nil {
				h.clientSet = k8sfake.NewSimpleClientset(&batchv1.Job{Status: *tc.job,
					ObjectMeta: metav1.ObjectMeta{Name: "old-job", Namespace: common.PrimusSafeNamespace}})
			}
			exist := &model.Image{ID: 7, Status: tc.status, CreatedByID: aliceId, SecretID: aliceSecret}
			m.EXPECT().GetImage(gomock.Any(), int32(7)).Return(exist, nil)
			if tc.status == common.ImageImportFailedStatus {
				job := &model.ImageImportJob{ID: 9, ImageID: 7, JobName: "old-job", Log: "denied"}
				if tc.reserved {
					job.JobName = ""
				}
				m.EXPECT().GetImportImageByImageID(gomock.Any(), int32(7)).Return(job, nil)
			}
			if tc.takenOver || tc.raced {
				m.EXPECT().TakeOverFailedImport(gomock.Any(), gomock.Any(), gomock.Any(), "old-job").DoAndReturn(
					func(_ context.Context, image *model.Image, job *model.ImageImportJob, _ string) (bool, error) {
						require.Equal(t, []any{int32(7), bobId, bobName, "", common.ImageImportPendingStatus},
							[]any{image.ID, image.CreatedByID, image.CreatedBy, image.SecretID, image.Status})
						// Without a job name and a log, so that the old job no longer reports on the image.
						require.Equal(t, []any{int32(9), int32(7), host + "/team/app:v1", "", ""},
							[]any{job.ID, job.ImageID, job.SrcTag, job.JobName, job.Log})
						return !tc.raced, nil
					})
			}
			if tc.takenOver {
				m.EXPECT().UpdateImport(gomock.Any(), gomock.Any(), gomock.Not(""), common.ImageImportingStatus).Return(true, nil)
			}
			res, err := importApp(t, h, m, host, exist)
			require.NoError(t, err)
			if !tc.takenOver {
				require.Equal(t, int32(7), res.AlreadyImageID)
				return
			}
			require.Zero(t, res.AlreadyImageID)
		})
	}
}

// importApp imports team/app:v1 of the registry as Bob, with exist as the record of the image.
func importApp(t *testing.T, h *ImageHandler, m *mock_client.MockInterface, host string, exist *model.Image) (*ImportImageResponse, error) {
	t.Helper()
	m.EXPECT().GetDefaultRegistryInfo(gomock.Any()).Return(&model.RegistryInfo{URL: "harbor"}, nil)
	m.EXPECT().GetRegistryInfoByUrl(gomock.Any(), host).Return(nil, nil)
	m.EXPECT().GetImageByTag(gomock.Any(), "harbor/sync/team/app:v1").Return(exist, nil)
	res, err := h.importImage(ownerCtx(t, bobId, bobName, http.MethodPost, `{"source":"`+host+`/team/app:v1"}`, nil))
	if err != nil {
		return nil, err
	}
	return res.(*ImportImageResponse), nil
}

// An image without a record is recorded and imported. When another request records it first, that image is reported.
func TestImportANewImage(t *testing.T) {
	host := imageRegistry(t)
	m := mock_client.NewMockInterface(gomock.NewController(t))
	h := ownerHandler(t, m)
	record := func(jobErr error) {
		m.EXPECT().UpsertImage(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, image *model.Image) error {
			image.ID = 3
			return nil
		})
		m.EXPECT().UpsertImageImportJob(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, job *model.ImageImportJob) error {
			require.Equal(t, int32(3), job.ImageID)
			return jobErr
		})
	}
	record(errors.New("down"))
	_, err := importApp(t, h, m, host, nil)
	require.ErrorContains(t, err, "down")

	record(nil)
	m.EXPECT().UpdateImport(gomock.Any(), gomock.Any(), gomock.Not(""), common.ImageImportingStatus).Return(true, nil)
	res, err := importApp(t, h, m, host, nil)
	require.NoError(t, err)
	require.Zero(t, res.AlreadyImageID)
	jobs := &batchv1.JobList{}
	require.NoError(t, h.List(t.Context(), jobs))
	require.Len(t, jobs.Items, 1)

	record(nil)
	m.EXPECT().UpdateImport(gomock.Any(), gomock.Any(), gomock.Not(""), common.ImageImportingStatus).Return(false, nil)
	_, err = importApp(t, h, m, host, nil)
	require.True(t, apierrors.IsConflict(err), "the image is deleted meanwhile: %v", err)
	require.NoError(t, h.List(t.Context(), jobs))
	require.Len(t, jobs.Items, 1, "the job of the deleted image is stopped")

	m.EXPECT().UpsertImage(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, *model.Image) error {
		m.EXPECT().GetImageByTag(gomock.Any(), "harbor/sync/team/app:v1").Return(&model.Image{ID: 7}, nil)
		return commonerrors.NewAlreadyExist("taken")
	})
	res, err = importApp(t, h, m, host, nil)
	require.NoError(t, err)
	require.Equal(t, int32(7), res.AlreadyImageID)

	m.EXPECT().UpsertImage(gomock.Any(), gomock.Any()).Return(errors.New("down"))
	_, err = importApp(t, h, m, host, nil)
	require.ErrorContains(t, err, "down")
}

// A failed import is left alone when its job record, its job or its image record cannot be read or written.
func TestImportOverAFailedImportReportsErrors(t *testing.T) {
	host := imageRegistry(t)
	failed := &model.Image{ID: 7, Status: common.ImageImportFailedStatus, CreatedByID: aliceId}
	for name, expect := range map[string]func(h *ImageHandler, m *mock_client.MockInterface){
		"job record": func(_ *ImageHandler, m *mock_client.MockInterface) {
			m.EXPECT().GetImportImageByImageID(gomock.Any(), int32(7)).Return(nil, errors.New("down"))
		},
		"job": func(h *ImageHandler, m *mock_client.MockInterface) {
			m.EXPECT().GetImportImageByImageID(gomock.Any(), int32(7)).Return(&model.ImageImportJob{ID: 9, JobName: "old-job"}, nil)
			clientSet := k8sfake.NewSimpleClientset()
			clientSet.PrependReactor("get", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("down")
			})
			h.clientSet = clientSet
		},
		"image record": func(_ *ImageHandler, m *mock_client.MockInterface) {
			m.EXPECT().GetImportImageByImageID(gomock.Any(), int32(7)).Return(&model.ImageImportJob{ID: 9, JobName: "old-job"}, nil)
			m.EXPECT().TakeOverFailedImport(gomock.Any(), gomock.Any(), gomock.Any(), "old-job").Return(false, errors.New("down"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := mock_client.NewMockInterface(gomock.NewController(t))
			h := ownerHandler(t, m)
			m.EXPECT().GetImage(gomock.Any(), int32(7)).Return(failed, nil)
			expect(h, m)
			_, err := importApp(t, h, m, host, failed)
			require.ErrorContains(t, err, "down")
		})
	}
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
