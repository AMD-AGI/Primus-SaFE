/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package ops_job

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonsecret "github.com/AMD-AIG-AIMA/SAFE/common/pkg/secret"
)

// The keys hold characters a shell or JSON would read as their own.
const (
	testModelKey = `sk-m"o'd$HOME\e l`
	testJudgeKey = `sk-j"u'd$HOME\g e`
)

// evalJobWithKeys is an evaluation of a remote model with a remote judge, ready to run.
func evalJobWithKeys(name string) *v1.OpsJob {
	job := evalJob(name)
	job.UID = "job-uid"
	job.Labels = map[string]string{v1.UserIdLabel: "user-1"}
	job.Status.Phase = v1.OpsJobPending
	job.Spec.Inputs = append(job.Spec.Inputs,
		v1.Parameter{Name: v1.ParameterWorkspace, Value: "ws1"},
		v1.Parameter{Name: v1.ParameterModelApiKey, Value: testModelKey},
		v1.Parameter{Name: v1.ParameterJudgeModel, Value: "judge"},
		v1.Parameter{Name: v1.ParameterJudgeEndpoint, Value: "http://j"},
		v1.Parameter{Name: v1.ParameterJudgeApiKey, Value: testJudgeKey})
	return job
}

// runEvaluation handles the job and returns the workload it creates and the Secrets there are.
func runEvaluation(t *testing.T, job *v1.OpsJob) (*v1.Workload, []corev1.Secret) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(job).WithStatusSubresource(&v1.OpsJob{}).Build()
	r := &EvaluationJobReconciler{OpsJobBaseReconciler: &OpsJobBaseReconciler{Client: cl}}
	_, err := r.handle(context.Background(), job)
	require.NoError(t, err)
	workload := &v1.Workload{}
	require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Name: job.Name}, workload))
	secrets := &corev1.SecretList{}
	require.NoError(t, cl.List(context.Background(), secrets))
	return workload, secrets.Items
}

// An evaluation takes its keys from a Secret of the job: neither key is in its workload, and
// the Secret belongs to no user.
func TestEvaluation_TakesTheKeysFromASecret(t *testing.T) {
	job := evalJobWithKeys("eval-1")
	workload, secrets := runEvaluation(t, job)

	spec, err := json.Marshal(workload)
	require.NoError(t, err)
	command, err := base64.StdEncoding.DecodeString(workload.Spec.EntryPoints[0])
	require.NoError(t, err)
	for _, text := range []string{string(spec), string(command)} {
		require.NotContains(t, text, "sk-m")
		require.NotContains(t, text, "sk-j")
	}

	require.Len(t, secrets, 1)
	secret := secrets[0]
	require.Equal(t, []v1.SecretEntity{{Id: secret.Name, Type: v1.SecretGeneral, AsEnv: true}}, workload.Spec.Secrets)
	require.NotEqual(t, workload.Name, secret.Name, "a secret named as its workload is not passed to the main container")
	require.Equal(t, common.PrimusSafeNamespace, secret.Namespace)
	require.Equal(t, string(v1.SecretGeneral), v1.GetSecretType(&secret))
	require.Equal(t, []string{"ws1"}, commonsecret.GetSecretWorkspaces(&secret))
	require.Empty(t, v1.GetUserId(&secret), "the owner of a secret may read its values")
	require.Len(t, secret.OwnerReferences, 1)
	require.Equal(t, job.UID, secret.OwnerReferences[0].UID)
	require.Contains(t, secret.Finalizers, v1.SecretFinalizer, "its copies in the data plane are deleted with it")
}

// The command passes the keys on as they are, whatever characters they hold.
func TestEvaluation_CommandPassesTheKeysOn(t *testing.T) {
	workload, secrets := runEvaluation(t, evalJobWithKeys("eval-1"))
	command, err := base64.StdEncoding.DecodeString(workload.Spec.EntryPoints[0])
	require.NoError(t, err)

	bin := t.TempDir()
	out := filepath.Join(bin, "args")
	require.NoError(t, os.WriteFile(filepath.Join(bin, "evalscope"), []byte("#!/bin/bash\nprintf '%s\\0' \"$@\" > "+out+"\n"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "curl"), []byte("#!/bin/bash\n"), 0o755))
	cmd := exec.Command("bash", "-c", string(command))
	cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=/wrong"}
	for _, s := range secrets {
		for k, v := range s.Data {
			cmd.Env = append(cmd.Env, k+"="+string(v))
		}
	}
	log, err := cmd.CombinedOutput()
	require.NoError(t, err, string(log))

	raw, err := os.ReadFile(out)
	require.NoError(t, err)
	args := strings.Split(string(raw), "\x00")
	after := func(name string) string {
		for i, a := range args[:len(args)-1] {
			if a == name {
				return args[i+1]
			}
		}
		t.Fatalf("%s is not passed: %q", name, args)
		return ""
	}
	require.Equal(t, testModelKey, after("--api-key"))
	var judge map[string]string
	require.NoError(t, json.Unmarshal([]byte(after("--judge-model-args")), &judge))
	require.Equal(t, map[string]string{"model_id": "judge", "api_url": "http://j", "api_key": testJudgeKey}, judge)
}

// A Secret that has the name already is used when it is the job's own, as after a pass that ended
// before it made the workload. Any other fails the job.
func TestEvaluation_UsesOnlyItsOwnSecret(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	job := evalJobWithKeys("eval-1")
	own, err := (&EvaluationJobReconciler{OpsJobBaseReconciler: &OpsJobBaseReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).Build()}}).generateEvaluationSecret(job, "ws1")
	require.NoError(t, err)

	foreign := own.DeepCopy()
	foreign.OwnerReferences = nil
	stale := own.DeepCopy()
	stale.Data = map[string][]byte{evalModelKeyEnv: []byte("old")}
	for name, tc := range map[string]struct {
		existing *corev1.Secret
		wantErr  bool
	}{
		"own": {own, false}, "of someone else": {foreign, true}, "own with other keys": {stale, false},
	} {
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(job.DeepCopy(), tc.existing.DeepCopy()).WithStatusSubresource(&v1.OpsJob{}).Build()
		r := &EvaluationJobReconciler{OpsJobBaseReconciler: &OpsJobBaseReconciler{Client: cl}}
		_, err := r.handle(context.Background(), job.DeepCopy())
		workload := &v1.Workload{}
		found := cl.Get(context.Background(), client.ObjectKey{Name: job.Name}, workload) == nil
		if tc.wantErr {
			require.True(t, commonerrors.IsNonRetryableError(err), "%s: the job must fail, got %v", name, err)
			require.False(t, found, "%s: no workload may take the Secret", name)
			continue
		}
		require.NoError(t, err, name)
		require.True(t, found, name)
		got := &corev1.Secret{}
		require.NoError(t, cl.Get(context.Background(), client.ObjectKeyFromObject(own), got))
		require.Equal(t, own.Data, got.Data, name)
	}
}

// An evaluation without keys makes no Secret.
func TestEvaluation_WithoutKeysMakesNoSecret(t *testing.T) {
	job := evalJob("eval-1")
	job.Status.Phase = v1.OpsJobPending
	workload, secrets := runEvaluation(t, job)
	require.Empty(t, secrets)
	require.Empty(t, workload.Spec.Secrets)
	command, _ := base64.StdEncoding.DecodeString(workload.Spec.EntryPoints[0])
	require.NotContains(t, string(command), "--api-key")
}
