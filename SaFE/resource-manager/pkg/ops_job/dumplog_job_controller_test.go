/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package ops_job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"testing"
	"time"

	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrlruntime "sigs.k8s.io/controller-runtime"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonctrl "github.com/AMD-AIG-AIMA/SAFE/common/pkg/controller"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonsearch "github.com/AMD-AIG-AIMA/SAFE/common/pkg/opensearch"
	commons3 "github.com/AMD-AIG-AIMA/SAFE/common/pkg/s3"
)

type commons3iface = commons3.Interface

// stubS3 implements s3.Interface; only the methods used by the dumplog
// single-upload path are functional, the rest are inherited as no-ops via
// the embedded nil interface (never called in these tests).
type stubS3 struct {
	commons3iface
}

func (stubS3) PutObject(_ context.Context, _, _ string, _ int64) (*awss3.PutObjectOutput, error) {
	return &awss3.PutObjectOutput{}, nil
}
func (stubS3) GeneratePresignedURL(_ context.Context, key string, _ int32) (string, error) {
	return "http://download/" + key, nil
}
func (stubS3) DeleteObject(_ context.Context, _ string, _ int64) error { return nil }

// keyedS3 records the keys of the objects that are written and presigned.
type keyedS3 struct {
	stubS3
	written, presigned []string
}

func (s *keyedS3) PutObject(_ context.Context, key, _ string, _ int64) (*awss3.PutObjectOutput, error) {
	s.written = append(s.written, key)
	return &awss3.PutObjectOutput{}, nil
}
func (s *keyedS3) GeneratePresignedURL(_ context.Context, key string, _ int32) (string, error) {
	s.presigned = append(s.presigned, key)
	return "http://download/" + key, nil
}

// Each dump job writes an object of its own, so that the URL of an earlier job does not lead to the log a later one of the
// same workload id writes, also when the jobs have the same name. The file is named after the workload.
func TestDumpLogObjectOfEachJob(t *testing.T) {
	cleanup := commonsearch.RegisterClientForTest("c1", commonsearch.NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
		return logPage(1, 1, 5), nil
	}))
	defer cleanup()
	job := func(uid types.UID) *v1.OpsJob {
		return &v1.OpsJob{ObjectMeta: metav1.ObjectMeta{Name: "down-wl1", UID: uid},
			Spec: v1.OpsJobSpec{Inputs: []v1.Parameter{{Name: v1.ParameterWorkload, Value: "wl1"}}}}
	}
	s3 := &keyedS3{}
	for _, uid := range []types.UID{"u1", "u2"} {
		j := job(uid)
		r := &DumpLogJobReconciler{s3Client: s3, OpsJobBaseReconciler: newBaseWithObjs(t, j,
			&v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "wl1", Labels: map[string]string{v1.ClusterIdLabel: "c1"}}})}
		_, err := r.processDumpLogJob(t.Context(), j)
		assert.NoError(t, err)
	}
	assert.Equal(t, s3.written, s3.presigned)
	assert.Len(t, s3.written, 2)
	assert.NotEqual(t, s3.written[0], s3.written[1])
	for _, key := range s3.written {
		assert.Equal(t, "wl1.log", path.Base(key))
	}
}

func TestBuildSearchBody(t *testing.T) {
	job := &v1.OpsJob{Spec: v1.OpsJobSpec{Inputs: []v1.Parameter{
		{Name: v1.ParameterNode, Value: "node1"},
	}}}
	wl := &workloadInfo{
		workloadId: "wl1",
		startTime:  time.Now().Add(-time.Hour),
		endTime:    time.Now(),
	}
	from := time.Date(2026, 12, 9, 6, 0, 0, 123e6, time.UTC)
	body := buildSearchBody(job, wl, from, from.Add(time.Minute), 500)
	assert.Contains(t, string(body), "wl1")
	assert.Contains(t, string(body), "node1")
	var req map[string]any
	assert.NoError(t, json.Unmarshal(body, &req))
	assert.EqualValues(t, 500, req["size"])
	assert.Equal(t, true, req["track_total_hits"])
	assert.Contains(t, string(body), `"gte":"2026-12-09T06:00:00.123Z","lt":"2026-12-09T06:01:00.123Z"`)
}

func TestSerializeSearchResponse(t *testing.T) {
	raw := `{"hits":{"total":{"value":1},"hits":[{"_id":"1","_source":{"@timestamp":"t1","message":"hello"}}]}}`
	resp := &commonsearch.OpenSearchLogResponse{}
	assert.NoError(t, json.Unmarshal([]byte(raw), resp))
	out := serializeSearchResponse(resp)
	assert.Contains(t, out, "t1")
	assert.Contains(t, out, "hello")
}

func TestDumpLogObserveFilter(t *testing.T) {
	r := &DumpLogJobReconciler{OpsJobBaseReconciler: newBaseWithObjs(t)}
	job := &v1.OpsJob{Spec: v1.OpsJobSpec{Type: v1.OpsJobDumpLogType}}
	quit, err := r.observe(context.Background(), job)
	assert.NoError(t, err)
	assert.False(t, quit)
	assert.False(t, r.filter(context.Background(), job))
	assert.True(t, r.filter(context.Background(), &v1.OpsJob{Spec: v1.OpsJobSpec{Type: v1.OpsJobRebootType}}))
}

func TestDumpLogHandlePending(t *testing.T) {
	job := &v1.OpsJob{
		ObjectMeta: metav1.ObjectMeta{Name: "j1"},
		Spec:       v1.OpsJobSpec{Type: v1.OpsJobDumpLogType},
	}
	r := &DumpLogJobReconciler{OpsJobBaseReconciler: newBaseWithObjs(t, job)}
	r.Controller = commonctrl.NewController[string](nil, 1)
	_, err := r.handle(context.Background(), job)
	assert.NoError(t, err)
	assert.Equal(t, v1.OpsJobRunning, job.Status.Phase)
}

func TestDumpLogGetInputWorkloadNoParam(t *testing.T) {
	r := &DumpLogJobReconciler{OpsJobBaseReconciler: newBaseWithObjs(t)}
	_, err := r.getInputWorkload(context.Background(), &v1.OpsJob{})
	assert.Error(t, err)
}

func TestDumpLogGetInputWorkloadFromK8s(t *testing.T) {
	wl := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "wl1", Labels: map[string]string{v1.ClusterIdLabel: "c1"}}}
	r := &DumpLogJobReconciler{OpsJobBaseReconciler: newBaseWithObjs(t, wl)}
	job := &v1.OpsJob{Spec: v1.OpsJobSpec{Inputs: []v1.Parameter{{Name: v1.ParameterWorkload, Value: "wl1"}}}}
	info, err := r.getInputWorkload(context.Background(), job)
	assert.NoError(t, err)
	assert.Equal(t, "wl1", info.workloadId)
	assert.Equal(t, "c1", info.cluster)
	assert.False(t, info.endTime.IsZero())
}

func TestDumpLogCount(t *testing.T) {
	var body map[string]any
	sc := commonsearch.NewTestSearchClient(func(_, _ time.Time, _, uri string, b []byte) ([]byte, error) {
		assert.Equal(t, "/_search", uri)
		assert.NoError(t, json.Unmarshal(b, &body))
		return []byte(`{"hits":{"total":{"value":12345},"hits":[]}}`), nil
	})
	r := &DumpLogJobReconciler{OpsJobBaseReconciler: newBaseWithObjs(t)}
	wl := &workloadInfo{workloadId: "wl1", startTime: time.Now().Add(-time.Hour), endTime: time.Now()}
	total, err := r.count(context.Background(), sc, &v1.OpsJob{}, wl)
	assert.NoError(t, err)
	assert.Equal(t, 12345, total)
	assert.EqualValues(t, 0, body["size"])
	assert.Equal(t, true, body["track_total_hits"])
}

func TestDumpLogCountEmptyIsNotFound(t *testing.T) {
	sc := commonsearch.NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
		return []byte(`{"hits":{"total":{"value":0},"hits":[]}}`), nil
	})
	r := &DumpLogJobReconciler{OpsJobBaseReconciler: newBaseWithObjs(t)}
	_, err := r.count(context.Background(), sc, &v1.OpsJob{}, &workloadInfo{workloadId: "wl1"})
	assert.True(t, commonerrors.IsNotFound(err), "err = %v", err)
}

func TestDumpLogCountFailures(t *testing.T) {
	r := &DumpLogJobReconciler{OpsJobBaseReconciler: newBaseWithObjs(t)}
	wl := &workloadInfo{workloadId: "wl1"}
	down := commonsearch.NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
		return nil, errors.New("down")
	})
	_, err := r.count(context.Background(), down, &v1.OpsJob{}, wl)
	assert.ErrorContains(t, err, "down")
	garbled := commonsearch.NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
		return []byte(`not json`), nil
	})
	_, err = r.count(context.Background(), garbled, &v1.OpsJob{}, wl)
	assert.Error(t, err)
	// A count with failed shards, or one cut at its timeout before it found anything, is not a count.
	for answer, want := range map[string]string{
		`{"timed_out":true,"hits":{"total":{"value":0},"hits":[]}}`:                                   "timed out",
		`{"timed_out":false,"_shards":{"total":5,"failed":2},"hits":{"total":{"value":2},"hits":[]}}`: "2 of 5 shards failed",
	} {
		partial := commonsearch.NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
			return []byte(answer), nil
		})
		_, err = r.count(context.Background(), partial, &v1.OpsJob{}, wl)
		assert.ErrorContains(t, err, want)
		assert.True(t, commonerrors.IsInternal(err), "err = %v", err)
	}
}

// A count cut at its timeout after finding documents goes on with no total, whether the answer
// came back as it was or as the dataplane path's error, so the windows of the upload size
// themselves instead of the job failing.
func TestDumpLogCountThatTimedOutAfterFindingDocumentsGoesOn(t *testing.T) {
	r := &DumpLogJobReconciler{OpsJobBaseReconciler: newBaseWithObjs(t)}
	wl := &workloadInfo{workloadId: "wl1"}
	for name, search := range map[string]func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error){
		"answer": func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
			return []byte(`{"timed_out":true,"hits":{"total":{"value":2},"hits":[]}}`), nil
		},
		"error": func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
			return nil, fmt.Errorf("dataplane-api log search: %w", &commonsearch.PartialAnswerError{TimedOut: true, Total: 9})
		},
	} {
		total, err := r.count(context.Background(), commonsearch.NewTestSearchClient(search), &v1.OpsJob{}, wl)
		assert.NoError(t, err, name)
		assert.Zero(t, total, name)
	}
}

// The searches of an upload end with the job: windows that keep timing out stop at the job's
// deadline instead of running on until the smallest window.
func TestDumpLogUploadSearchesEndWithTheJob(t *testing.T) {
	searches := 0
	sc := commonsearch.NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
		searches++
		time.Sleep(300 * time.Millisecond)
		return []byte(`{"timed_out":true,"hits":{"total":{"value":2},"hits":[]}}`), nil
	})
	s3 := &recordingS3{}
	r := &DumpLogJobReconciler{OpsJobBaseReconciler: newBaseWithObjs(t), s3Client: s3}
	now := time.Now()
	wl := &workloadInfo{workloadId: "wl1", startTime: now.Add(-24 * time.Hour), endTime: now}
	job := &v1.OpsJob{Spec: v1.OpsJobSpec{TimeoutSecond: 2}}
	job.CreationTimestamp = metav1.NewTime(now)
	err := r.upload(context.Background(), sc, job, wl, 0)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, searches, 10, "a 24 h range would take 27 searches to give up on its own")
	assert.Empty(t, s3.put)

	// A job whose timeout passed already, during the count, searches no more.
	searches = 0
	late := &v1.OpsJob{Spec: v1.OpsJobSpec{TimeoutSecond: 2}}
	late.CreationTimestamp = metav1.NewTime(now.Add(-time.Minute))
	assert.ErrorIs(t, r.upload(context.Background(), sc, late, wl, 0), context.DeadlineExceeded)
	assert.Zero(t, searches)
}

// A window OpenSearch cut at its timeout does not end the dump as a whole log: when it still times
// out at its smallest, the upload fails and nothing is written.
func TestDumpLogUploadFailsOnAPartialAnswer(t *testing.T) {
	sc := commonsearch.NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
		return []byte(`{"timed_out":true,"hits":{"total":{"value":2},"hits":[{"_source":{"@timestamp":"t1","message":"a"}}]}}`), nil
	})
	s3 := &recordingS3{}
	r := &DumpLogJobReconciler{OpsJobBaseReconciler: newBaseWithObjs(t), s3Client: s3}
	now := time.Now()
	wl := &workloadInfo{workloadId: "wl1", startTime: now.Add(-time.Minute), endTime: now}
	assert.ErrorIs(t, r.upload(context.Background(), sc, &v1.OpsJob{}, wl, 2), commonsearch.ErrSearchTimedOut)
	assert.Empty(t, s3.put)
	assert.Zero(t, s3.completed)
}

func TestDumpLogProcessSingleUpload(t *testing.T) {
	respBody := `{"hits":{"total":{"value":1},"hits":[{"_id":"1","_source":{"@timestamp":"t1","message":"hello"}}]}}`
	sc := commonsearch.NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
		return []byte(respBody), nil
	})
	cleanup := commonsearch.RegisterClientForTest("c1", sc)
	defer cleanup()

	wl := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "wl1", Labels: map[string]string{v1.ClusterIdLabel: "c1"}}}
	job := &v1.OpsJob{ObjectMeta: metav1.ObjectMeta{Name: "j1"},
		Spec: v1.OpsJobSpec{Inputs: []v1.Parameter{{Name: v1.ParameterWorkload, Value: "wl1"}}}}
	base := newBaseWithObjs(t, wl, job)
	r := &DumpLogJobReconciler{OpsJobBaseReconciler: base, s3Client: stubS3{}}

	_, err := r.processDumpLogJob(context.Background(), job)
	assert.NoError(t, err)
}

func TestDumpLogDoFull(t *testing.T) {
	respBody := `{"hits":{"total":{"value":1},"hits":[{"_id":"1","_source":{"@timestamp":"t1","message":"hi"}}]}}`
	sc := commonsearch.NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
		return []byte(respBody), nil
	})
	cleanup := commonsearch.RegisterClientForTest("c1", sc)
	defer cleanup()

	wl := &v1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "wl1", Labels: map[string]string{v1.ClusterIdLabel: "c1"}}}
	job := &v1.OpsJob{ObjectMeta: metav1.ObjectMeta{Name: "j1"},
		Spec: v1.OpsJobSpec{Inputs: []v1.Parameter{{Name: v1.ParameterWorkload, Value: "wl1"}}}}
	base := newBaseWithObjs(t, wl, job)
	r := &DumpLogJobReconciler{OpsJobBaseReconciler: base, s3Client: stubS3{}}
	_, err := r.Do(context.Background(), "j1")
	assert.NoError(t, err)
}

// recordingS3 records what the dumplog upload writes.
type recordingS3 struct {
	commons3iface
	put       []string
	parts     []string
	created   int
	completed int
	aborted   int
	partErr   error
}

func (s *recordingS3) PutObject(_ context.Context, _, value string, _ int64) (*awss3.PutObjectOutput, error) {
	s.put = append(s.put, value)
	return &awss3.PutObjectOutput{}, nil
}
func (s *recordingS3) CreateMultiPartUpload(_ context.Context, _ string, _ int64) (string, error) {
	s.created++
	return "upload-1", nil
}
func (s *recordingS3) MultiPartUpload(_ context.Context, param *commons3.MultiUploadParam, _ int64) error {
	if s.partErr != nil {
		return s.partErr
	}
	s.parts = append(s.parts, param.Value)
	param.CompletedParts = append(param.CompletedParts, s3types.CompletedPart{PartNumber: &param.PartNumber})
	return nil
}
func (s *recordingS3) CompleteMultiPartUpload(_ context.Context, _ *commons3.MultiUploadParam, _ int64) (*awss3.CompleteMultipartUploadOutput, error) {
	s.completed++
	return &awss3.CompleteMultipartUploadOutput{}, nil
}
func (s *recordingS3) AbortMultiPartUpload(_ context.Context, _ *commons3.MultiUploadParam, _ int64) error {
	s.aborted++
	return nil
}

// logPage answers a window search with docs documents whose message has n bytes, total of them in all.
func logPage(docs, total, n int) []byte {
	resp := commonsearch.OpenSearchLogResponse{}
	resp.Hits.Total.Value = total
	for i := 0; i < docs; i++ {
		doc := commonsearch.OpenSearchLogDoc{Id: strconv.Itoa(i)}
		doc.Source.Timestamp = "t"
		doc.Source.Message = strings.Repeat("x", n)
		resp.Hits.Hits = append(resp.Hits.Hits, doc)
	}
	out, _ := json.Marshal(resp)
	return out
}

func TestDumpLogUploadSmallLogInOnePut(t *testing.T) {
	sc := commonsearch.NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
		return logPage(2, 2, 5), nil
	})
	s3 := &recordingS3{}
	r := &DumpLogJobReconciler{OpsJobBaseReconciler: newBaseWithObjs(t), s3Client: s3}
	wl := &workloadInfo{workloadId: "wl1", startTime: time.Now().Add(-time.Hour), endTime: time.Now()}
	assert.NoError(t, r.upload(context.Background(), sc, &v1.OpsJob{}, wl, 2))
	assert.Len(t, s3.put, 1)
	assert.Equal(t, 2, strings.Count(s3.put[0], "xxxxx\n"))
	assert.Zero(t, s3.created)
}

func TestDumpLogUploadLargeLogInParts(t *testing.T) {
	// Two windows of one document each, each larger than a part.
	total := commonsearch.MaxDocsPerQuery + 1
	var windows int
	sc := commonsearch.NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
		windows++
		return logPage(1, 1, minBatchSize), nil
	})
	s3 := &recordingS3{}
	r := &DumpLogJobReconciler{OpsJobBaseReconciler: newBaseWithObjs(t), s3Client: s3}
	wl := &workloadInfo{workloadId: "wl1", startTime: time.Now().Add(-time.Hour), endTime: time.Now()}
	assert.NoError(t, r.upload(context.Background(), sc, &v1.OpsJob{}, wl, total))
	assert.Equal(t, 2, windows)
	assert.Equal(t, 1, s3.created)
	assert.Len(t, s3.parts, 2)
	assert.Equal(t, 1, s3.completed)
	assert.Empty(t, s3.put)
}

func TestDumpLogUploadSendsTheRemainderAsTheLastPart(t *testing.T) {
	calls := 0
	sc := commonsearch.NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
		calls++
		if calls == 1 {
			return logPage(1, 1, minBatchSize), nil
		}
		return logPage(1, 1, 10), nil
	})
	s3 := &recordingS3{}
	r := &DumpLogJobReconciler{OpsJobBaseReconciler: newBaseWithObjs(t), s3Client: s3}
	wl := &workloadInfo{workloadId: "wl1", startTime: time.Now().Add(-time.Hour), endTime: time.Now()}
	assert.NoError(t, r.upload(context.Background(), sc, &v1.OpsJob{}, wl,
		commonsearch.MaxDocsPerQuery+1))
	assert.Len(t, s3.parts, 2)
	assert.Less(t, len(s3.parts[1]), 100)
	assert.Equal(t, 1, s3.completed)
}

func TestDumpLogUploadAbortsOnAFailedPart(t *testing.T) {
	sc := commonsearch.NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
		return logPage(1, 1, minBatchSize), nil
	})
	s3 := &recordingS3{partErr: errors.New("s3 down")}
	r := &DumpLogJobReconciler{OpsJobBaseReconciler: newBaseWithObjs(t), s3Client: s3}
	wl := &workloadInfo{workloadId: "wl1", startTime: time.Now().Add(-time.Hour), endTime: time.Now()}
	err := r.upload(context.Background(), sc, &v1.OpsJob{}, wl, 1)
	assert.ErrorContains(t, err, "s3 down")
	assert.Equal(t, 1, s3.aborted)
	assert.Zero(t, s3.completed)
}

func TestDumpLogUploadStopsOnASearchFailureOrATimeout(t *testing.T) {
	wl := &workloadInfo{workloadId: "wl1", startTime: time.Now().Add(-time.Hour), endTime: time.Now()}
	down := commonsearch.NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
		return nil, errors.New("opensearch down")
	})
	s3 := &recordingS3{}
	r := &DumpLogJobReconciler{OpsJobBaseReconciler: newBaseWithObjs(t), s3Client: s3}
	assert.ErrorContains(t, r.upload(context.Background(), down, &v1.OpsJob{}, wl, 1), "opensearch down")
	assert.Empty(t, s3.put)

	ok := commonsearch.NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
		return logPage(1, 1, 5), nil
	})
	timedOut := &v1.OpsJob{Spec: v1.OpsJobSpec{TimeoutSecond: 1}}
	timedOut.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
	assert.ErrorIs(t, r.upload(context.Background(), ok, timedOut, wl, 1), context.DeadlineExceeded,
		"a job past its timeout searches no more")
	assert.Empty(t, s3.put)

	// A job still within its timeout when the search starts is stopped by fn once it runs out.
	ending := &v1.OpsJob{Spec: v1.OpsJobSpec{TimeoutSecond: 3600}}
	ending.CreationTimestamp = metav1.NewTime(time.Now())
	searches := 0
	slow := commonsearch.NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
		searches++
		ending.Spec.TimeoutSecond = 1
		ending.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
		return logPage(1, 1, 5), nil
	})
	assert.ErrorContains(t, r.upload(context.Background(), slow, ending, wl, 1), "job is timeout")
	assert.Equal(t, 1, searches)
	assert.Empty(t, s3.put)
}

func TestDumpLogUploadStopsAtTheLastPartS3Takes(t *testing.T) {
	sc := commonsearch.NewTestSearchClient(func(_, _ time.Time, _, _ string, _ []byte) ([]byte, error) {
		return logPage(1, 1, minBatchSize), nil
	})
	s3 := &recordingS3{}
	r := &DumpLogJobReconciler{OpsJobBaseReconciler: newBaseWithObjs(t), s3Client: s3}
	wl := &workloadInfo{workloadId: "wl1", startTime: time.Now().Add(-time.Hour), endTime: time.Now()}
	// Three windows, each a full part, against a limit of two parts.
	old := maxBatchNum
	maxBatchNum = 2
	defer func() { maxBatchNum = old }()
	assert.NoError(t, r.upload(context.Background(), sc, &v1.OpsJob{}, wl,
		3*commonsearch.MaxDocsPerQuery*4/5))
	assert.Len(t, s3.parts, 2)
	assert.Equal(t, 1, s3.completed)
}

func TestDumpLogReconcileEntry(t *testing.T) {
	job := &v1.OpsJob{
		ObjectMeta: metav1.ObjectMeta{Name: "j1", Finalizers: []string{v1.OpsJobFinalizer}},
		Spec:       v1.OpsJobSpec{Type: v1.OpsJobDumpLogType},
	}
	r := &DumpLogJobReconciler{OpsJobBaseReconciler: newBaseWithObjs(t, job)}
	r.Controller = commonctrl.NewController[string](nil, 1)
	_, err := r.Reconcile(context.Background(), ctrlruntime.Request{NamespacedName: types.NamespacedName{Name: "j1"}})
	assert.NoError(t, err)
}

func TestDumpLogQueueControllerStarts(t *testing.T) {
	dl := &DumpLogJobReconciler{OpsJobBaseReconciler: newBaseWithObjs(t)}
	dl.Controller = commonctrl.NewController[string](dl, 0)
	dl.start(context.Background())
}
