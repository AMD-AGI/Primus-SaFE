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
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonsecret "github.com/AMD-AIG-AIMA/SAFE/common/pkg/secret"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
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

// The name of the Secret is also the name of a volume and a label value, which take 63 characters.
// It keeps the random end that tells jobs of the same name apart.
func TestEvaluation_SecretNameFits(t *testing.T) {
	for _, length := range []int{4, 51, 52, 53, commonutils.MaxGeneratedNameLength, 80} {
		base := strings.Repeat("a", length-1) + "b"
		first, second := commonutils.GenerateName(base), commonutils.GenerateName(base)
		_, secrets := runEvaluation(t, evalJobWithKeys(first))
		require.Len(t, secrets, 1)
		name := secrets[0].Name
		require.Empty(t, validation.IsDNS1123Label(name), "%s", name)
		require.Empty(t, validation.IsValidLabelValue(v1.GetDisplayName(&secrets[0])))
		require.NotEqual(t, name, evalSecretName(second))
		if length < 53 {
			require.Equal(t, first+evalSecretSuffix, name)
		}
	}
	require.Empty(t, validation.IsDNS1123Label(evalSecretName(strings.Repeat("a-", 28)+"-abcde")))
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

// The names and addresses an evaluation is given reach evalscope and curl as they are: none of
// them is read by the shell, which holds the keys.
func TestEvaluation_CommandDoesNotRunItsData(t *testing.T) {
	bin := t.TempDir()
	out := filepath.Join(bin, "args")
	leak := filepath.Join(bin, "leak")
	record := "#!/bin/bash\nprintf '%s\\0' \"$0\" \"$@\" >> " + out + "\n"
	for _, name := range []string{"evalscope", "curl"} {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(record), 0o755))
	}
	// One value for each way out of a word: substitution, backticks, both quotes and a separator.
	evil := func(name string) string {
		return name + "$(env > " + leak + ")`env > " + leak + "`\"; env > " + leak + "; \"'; env > " + leak + "; '"
	}
	benchmarks, err := json.Marshal([]BenchmarkConfig{
		{DatasetName: evil("set1"), DatasetLocalDir: "/" + evil("dir") + "/set1"}, {DatasetName: "set2", DatasetLocalDir: "/data/set2"}})
	require.NoError(t, err)
	r := &EvaluationJobReconciler{}
	command, err := r.buildEvalCommand(context.Background(), evil("http://m"), evil("model"), "key", string(benchmarks), "task1",
		evil("http://put"), evil("judge"), evil("http://j"), "", 60, 1)
	require.NoError(t, err)

	cmd := exec.Command("sh", "-c", command)
	cmd.Dir = bin
	cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), evalModelKeyEnv + "=" + testModelKey}
	_, _ = cmd.CombinedOutput() // there is no report to upload, which ends the script with an error
	_, err = os.Stat(leak)
	require.True(t, os.IsNotExist(err), "a value was run as a command")

	raw, err := os.ReadFile(out)
	require.NoError(t, err)
	args := strings.Split(string(raw), "\x00")
	for _, want := range []string{evil("http://m") + "/models", evil("model"), evil("http://m"), evil("set1"), "/" + evil("dir"),
		"/outputs/task1/" + evil("set1"), testModelKey, judgeModelArgs(evil("judge"), evil("http://j"), "")} {
		require.Contains(t, args, want)
	}

	// The upload runs when a report exists.
	reports := filepath.Join(bin, "out'put", "reports")
	require.NoError(t, os.MkdirAll(reports, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(reports, "r.json"), []byte("{}"), 0o644))
	require.NoError(t, os.Remove(out))
	cmd = exec.Command("sh", "-c", r.buildReportUploadScript(filepath.Join(bin, "out'put"), evil("http://put")))
	cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH")}
	log, err := cmd.CombinedOutput()
	require.NoError(t, err, string(log))
	_, err = os.Stat(leak)
	require.True(t, os.IsNotExist(err), "the upload address was run as a command")
	raw, err = os.ReadFile(out)
	require.NoError(t, err)
	require.Contains(t, strings.Split(string(raw), "\x00"), evil("http://put"))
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
