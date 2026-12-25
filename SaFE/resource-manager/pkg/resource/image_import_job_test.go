/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"context"
	"errors"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	mockclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/mock"
	dbmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
)

func newImageImportReconciler(t *testing.T, db *mockclient.MockInterface, objs ...*batchv1.Job) *ImageImportJobReconciler {
	t.Helper()
	scheme, err := genMockScheme()
	assert.NoError(t, err)
	_ = batchv1.AddToScheme(scheme)
	builder := ctrlfake.NewClientBuilder().WithScheme(scheme)
	for _, o := range objs {
		builder = builder.WithObjects(o)
	}
	return &ImageImportJobReconciler{
		ClusterBaseReconciler: &ClusterBaseReconciler{Client: builder.Build()},
		dbClient:              db,
	}
}

func TestFilterImageImportJob(t *testing.T) {
	withLabel := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"image-import": "x"}}}
	assert.True(t, filterImageImportJob(withLabel))
	assert.False(t, filterImageImportJob(&corev1.Pod{}))
}

func TestImageImportReconcileNotFound(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	db := mockclient.NewMockInterface(ctrl)
	r := newImageImportReconciler(t, db)
	res, err := r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: types.NamespacedName{Name: "missing"}})
	assert.NoError(t, err)
	assert.Equal(t, ctrlruntime.Result{}, res)
}

func TestImageImportReconcileNoImportRecord(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	db := mockclient.NewMockInterface(ctrl)
	db.EXPECT().GetImageImportJobByJobName(gomock.Any(), "j1").Return(nil, nil)

	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j1"}}
	r := newImageImportReconciler(t, db, job)
	_, err := r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: types.NamespacedName{Name: "j1"}})
	assert.NoError(t, err)
}

// The status of a job is stored for the import that has the job name. The log of a failed one is stored with it, unless
// the image is no longer imported by the job.
func TestImageImportReconcileStatus(t *testing.T) {
	down := errors.New("down")
	for _, tc := range []struct {
		name    string
		status  batchv1.JobStatus
		results []any
		want    []string
		err     error
	}{
		{name: "succeeded", status: batchv1.JobStatus{Succeeded: 1}, results: []any{true}, want: []string{"Ready "}},
		{name: "running", status: batchv1.JobStatus{Active: 1}, results: []any{true}, want: []string{"Importing "}},
		{name: "failed", status: batchv1.JobStatus{Failed: 1}, results: []any{true, true}, want: []string{"Failed ", "Failed fake logs"}},
		{name: "imported again", status: batchv1.JobStatus{Failed: 1}, results: []any{false}, want: []string{"Failed "}},
		{name: "imported again meanwhile", status: batchv1.JobStatus{Failed: 1}, results: []any{true, false}, want: []string{"Failed ", "Failed fake logs"}},
		{name: "status not stored", status: batchv1.JobStatus{Failed: 1}, results: []any{down}, want: []string{"Failed "}, err: down},
		{name: "log not stored", status: batchv1.JobStatus{Failed: 1}, results: []any{true, down}, want: []string{"Failed ", "Failed fake logs"}, err: down},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := mockclient.NewMockInterface(gomock.NewController(t))
			db.EXPECT().GetImageImportJobByJobName(gomock.Any(), "j1").Return(&dbmodel.ImageImportJob{ID: 9, ImageID: 7, JobName: "j1"}, nil)
			var got []string
			db.EXPECT().UpdateImport(gomock.Any(), gomock.Any(), "j1", gomock.Any()).Times(len(tc.results)).DoAndReturn(
				func(_ context.Context, job *dbmodel.ImageImportJob, _, status string) (bool, error) {
					got = append(got, status+" "+job.Log)
					err, _ := tc.results[len(got)-1].(error)
					return tc.results[len(got)-1] == true, err
				})
			labels := map[string]string{"job": "j1"}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1", Labels: labels}}
			r := newImageImportReconciler(t, db, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j1"},
				Spec: batchv1.JobSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}}, Status: tc.status})
			assert.NoError(t, r.Create(context.Background(), pod))
			r.clientSet = k8sfake.NewSimpleClientset(pod)
			_, err := r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: types.NamespacedName{Name: "j1"}})
			assert.ErrorIs(t, err, tc.err)
			assert.Equal(t, tc.want, got)
		})
	}
}
