/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"testing"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned/scheme"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority/authtest"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/stringutil"
	"gotest.tools/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlruntimefake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func patAuth(token string) *view.GitHubAuthRequest {
	return &view.GitHubAuthRequest{
		Type:  GitHubAuthTypePAT,
		Token: token,
	}
}

func githubAppAuth(appId, installationId, privateKey string) *view.GitHubAuthRequest {
	return &view.GitHubAuthRequest{
		Type:           GitHubAuthTypeApp,
		AppId:          appId,
		InstallationId: installationId,
		PrivateKey:     privateKey,
	}
}

// Test_createCICDSecret tests the createCICDSecret function with token encoding
func Test_createCICDSecret(t *testing.T) {
	tests := []struct {
		name          string
		token         string
		expectedToken string
	}{
		{
			name:          "create secret with valid token",
			token:         "test_github_token_123",
			expectedToken: "test_github_token_123",
		},
		{
			name:          "create secret with empty token",
			token:         "",
			expectedToken: "",
		},
		{
			name:          "create secret with special characters",
			token:         "ghp_1234567890!@#$%^&*()",
			expectedToken: "ghp_1234567890!@#$%^&*()",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Verify token encoding/decoding works correctly
			encodedToken := stringutil.Base64Encode(tt.token)
			decodedToken := stringutil.Base64Decode(encodedToken)
			assert.Equal(t, decodedToken, tt.expectedToken, "Token should be encoded and decoded correctly")
		})
	}
}

// Test_updateCICDSecret_TokenUnchanged tests the optimization when token hasn't changed
func Test_updateCICDSecret_TokenUnchanged(t *testing.T) {
	ctx := context.Background()
	clusterId := "test-cluster"
	workspaceId := "test-workspace"

	workload := genMockWorkload(clusterId, workspaceId)
	user := genMockUser()
	role := genMockRole()

	oldToken := "same_token_123"
	secretName := "old-secret-id"

	// Create old secret with token
	oldSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: common.PrimusSafeNamespace,
		},
		Data: map[string][]byte{
			GitHubToken: []byte(oldToken),
		},
	}

	// Set annotation with old secret ID
	v1.SetAnnotation(workload, v1.GithubSecretIdAnnotation, secretName)

	// Create fake controller-runtime client
	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(workload, user, role).
		WithScheme(scheme.Scheme).
		Build()

	// Create fake kubernetes clientset with the old secret
	fakeClientSet := k8sfake.NewSimpleClientset(oldSecret)

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Call updateCICDSecret with same token
	rotation, err := h.updateCICDSecret(ctx, workload, user, patAuth(oldToken), nil)

	// Should return nil without error (optimization kicks in)
	assert.NilError(t, err)
	assert.Assert(t, rotation == nil, "matching credentials should not rotate the secret")

	// Verify the annotation is still pointing to old secret (not changed)
	assert.Equal(t, v1.GetGithubSecretId(workload), secretName)

	// Verify the old secret still exists (wasn't deleted)
	_, err = fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(ctx, secretName, metav1.GetOptions{})
	assert.NilError(t, err, "Old secret should still exist")
}

// Test_updateCICDSecret_TokenChanged tests updating secret when token has changed
func Test_updateCICDSecret_TokenChanged(t *testing.T) {
	ctx := context.Background()
	clusterId := "test-cluster"
	workspaceId := "test-workspace"

	workload := genMockWorkload(clusterId, workspaceId)
	user := genMockUser()
	role := genMockRole()

	oldToken := "old_token_123"
	newToken := "new_token_456"
	oldSecretName := "old-secret-id"

	// Create old secret with old token
	oldSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      oldSecretName,
			Namespace: common.PrimusSafeNamespace,
			Labels: map[string]string{
				v1.SecretTypeLabel: string(v1.SecretGeneral),
				v1.UserIdLabel:     user.Name,
				v1.OwnerLabel:      workload.Name,
			},
		},
		Data: map[string][]byte{
			GitHubToken: []byte(oldToken),
		},
		Type: corev1.SecretTypeOpaque,
	}

	// Set annotation with old secret ID
	v1.SetAnnotation(workload, v1.GithubSecretIdAnnotation, oldSecretName)

	// Create fake controller-runtime client
	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(workload, user, role).
		WithScheme(scheme.Scheme).
		Build()

	// Create fake kubernetes clientset with the old secret
	fakeClientSet := k8sfake.NewSimpleClientset(oldSecret)

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Call updateCICDSecret with new token
	rotation, err := h.updateCICDSecret(ctx, workload, user, patAuth(newToken), nil)

	// Should succeed
	assert.NilError(t, err)
	assert.Assert(t, rotation != nil, "A changed token should produce a rotation")

	// Verify annotation is updated to new secret
	newSecretId := v1.GetGithubSecretId(workload)
	assert.Assert(t, newSecretId != "", "New secret ID should be set")
	assert.Assert(t, newSecretId != oldSecretName, "New secret ID should be different from old")
	assert.Equal(t, rotation.NewSecretId, newSecretId)
	assert.Equal(t, rotation.SupersededSecretId, oldSecretName)

	// Verify new secret was created
	newSecret, err := fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(ctx, newSecretId, metav1.GetOptions{})
	assert.NilError(t, err, "New secret should exist")
	assert.Equal(t, string(newSecret.Data[GitHubToken]), newToken, "New secret should contain new token")

	// The old secret must survive until the caller has persisted the annotation --
	// deleting it here would strand the stored workload on a missing secret if the
	// patch fails.
	_, err = fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(ctx, oldSecretName, metav1.GetOptions{})
	assert.NilError(t, err, "Old secret should survive until the caller settles the rotation")

	// Settling the rotation is what actually drops it.
	h.deleteSupersededCICDSecret(ctx, rotation, user)
	_, err = fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(ctx, oldSecretName, metav1.GetOptions{})
	assert.Assert(t, apierrors.IsNotFound(err), "Old secret should be deleted once the rotation is settled")
}

// Test_updateCICDSecret_UppercaseAuthType ensures the auth type discriminator is matched
// case-insensitively: the wire value is whatever the caller typed, and a "GITHUB_APP"
// request must build GitHub App keys rather than fall through to the PAT branch.
func Test_updateCICDSecret_UppercaseAuthType(t *testing.T) {
	ctx := context.Background()
	workload := genMockWorkload("test-cluster", "test-workspace")
	user := genMockUser()
	role := genMockRole()

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(workload, user, role).
		WithScheme(scheme.Scheme).
		Build()
	fakeClientSet := k8sfake.NewSimpleClientset()

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	auth := githubAppAuth("123456", "789012", "-----BEGIN RSA PRIVATE KEY-----\nkey\n-----END RSA PRIVATE KEY-----")
	auth.Type = " GITHUB_APP "

	rotation, err := h.updateCICDSecret(ctx, workload, user, auth, nil)
	assert.NilError(t, err)
	assert.Assert(t, rotation != nil, "Uppercase github_app should be accepted and rotate")

	secret, err := fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(
		ctx, rotation.NewSecretId, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, string(secret.Data[GitHubAppId]), "123456")
	assert.Equal(t, string(secret.Data[GitHubAppInstallationId]), "789012")
	assert.Equal(t, string(secret.Data[GitHubAppPrivateKey]),
		"-----BEGIN RSA PRIVATE KEY-----\nkey\n-----END RSA PRIVATE KEY-----")
	_, hasToken := secret.Data[GitHubToken]
	assert.Assert(t, !hasToken, "A github app secret must not carry a PAT key")

	// The same values resubmitted with different casing must be recognised as unchanged.
	sameAuth := githubAppAuth("123456", "789012",
		"-----BEGIN RSA PRIVATE KEY-----\nkey\n-----END RSA PRIVATE KEY-----")
	sameAuth.Type = "GitHub_App"
	again, err := h.updateCICDSecret(ctx, workload, user, sameAuth, nil)
	assert.NilError(t, err)
	assert.Assert(t, again == nil, "Unchanged github app credentials should not rotate")
}

// Test_discardRolledBackCICDSecret verifies the rollback path taken when the caller fails
// to persist the annotation: the unreachable replacement is deleted and the in-memory
// annotation is restored to whatever is actually stored.
func Test_discardRolledBackCICDSecret(t *testing.T) {
	ctx := context.Background()
	user := genMockUser()
	role := genMockRole()

	t.Run("restores the superseded secret", func(t *testing.T) {
		workload := genMockWorkload("test-cluster", "test-workspace")
		oldSecretName := "old-secret-id"
		oldSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      oldSecretName,
				Namespace: common.PrimusSafeNamespace,
				Labels: map[string]string{
					v1.SecretTypeLabel: string(v1.SecretGeneral),
					v1.UserIdLabel:     user.Name,
					v1.OwnerLabel:      workload.Name,
				},
			},
			Data: map[string][]byte{GitHubToken: []byte("old_token_123")},
			Type: corev1.SecretTypeOpaque,
		}
		v1.SetAnnotation(workload, v1.GithubSecretIdAnnotation, oldSecretName)

		fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
			WithObjects(workload, user, role).
			WithScheme(scheme.Scheme).
			Build()
		fakeClientSet := k8sfake.NewSimpleClientset(oldSecret)
		h := Handler{
			Client:           fakeCtrlClient,
			clientSet:        fakeClientSet,
			accessController: authority.NewAccessController(fakeCtrlClient),
		}

		rotation, err := h.updateCICDSecret(ctx, workload, user, patAuth("new_token_456"), nil)
		assert.NilError(t, err)
		assert.Assert(t, rotation != nil)

		h.discardRolledBackCICDSecret(ctx, workload, rotation, user)

		assert.Equal(t, v1.GetGithubSecretId(workload), oldSecretName,
			"Annotation should be put back to the secret that is actually stored")
		_, err = fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(
			ctx, rotation.NewSecretId, metav1.GetOptions{})
		assert.Assert(t, apierrors.IsNotFound(err), "The unreachable replacement should be deleted")
		_, err = fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(
			ctx, oldSecretName, metav1.GetOptions{})
		assert.NilError(t, err, "The superseded secret should still be usable")
	})

	t.Run("clears the annotation when there was no previous secret", func(t *testing.T) {
		workload := genMockWorkload("test-cluster", "test-workspace")
		fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
			WithObjects(workload, user, role).
			WithScheme(scheme.Scheme).
			Build()
		fakeClientSet := k8sfake.NewSimpleClientset()
		h := Handler{
			Client:           fakeCtrlClient,
			clientSet:        fakeClientSet,
			accessController: authority.NewAccessController(fakeCtrlClient),
		}

		rotation, err := h.updateCICDSecret(ctx, workload, user, patAuth("first_token"), nil)
		assert.NilError(t, err)
		assert.Assert(t, rotation != nil)
		assert.Equal(t, rotation.SupersededSecretId, "")

		h.discardRolledBackCICDSecret(ctx, workload, rotation, user)

		assert.Equal(t, v1.GetGithubSecretId(workload), "",
			"Annotation should be cleared, there is nothing to fall back to")
		_, err = fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(
			ctx, rotation.NewSecretId, metav1.GetOptions{})
		assert.Assert(t, apierrors.IsNotFound(err), "The unreachable replacement should be deleted")
	})

	t.Run("is a no-op without a rotation", func(t *testing.T) {
		workload := genMockWorkload("test-cluster", "test-workspace")
		v1.SetAnnotation(workload, v1.GithubSecretIdAnnotation, "untouched-secret")
		h := Handler{clientSet: k8sfake.NewSimpleClientset()}
		h.discardRolledBackCICDSecret(ctx, workload, nil, user)
		assert.Equal(t, v1.GetGithubSecretId(workload), "untouched-secret")
	})
}

// Test_createCICDSecret_Success tests successful creation of CICD secret
func Test_createCICDSecret_Success(t *testing.T) {
	ctx := context.Background()
	clusterId := "test-cluster"
	workspaceId := "test-workspace"

	workload := genMockWorkload(clusterId, workspaceId)
	user := genMockUser()
	role := genMockRole()
	token := "test_github_token_123"

	// Create fake controller-runtime client
	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(workload, user, role).
		WithScheme(scheme.Scheme).
		Build()

	// Create fake kubernetes clientset
	fakeClientSet := k8sfake.NewSimpleClientset()

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Call createCICDSecret
	secret, err := h.createCICDSecret(ctx, workload, user, patAuth(token), nil)

	// Should succeed
	assert.NilError(t, err)
	assert.Assert(t, secret != nil, "Secret should be created")
	assert.Assert(t, secret.Name != "", "Secret should have a name")

	// Verify secret was created in kubernetes
	createdSecret, err := fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(ctx, secret.Name, metav1.GetOptions{})
	assert.NilError(t, err, "Secret should exist in kubernetes")
	assert.Equal(t, string(createdSecret.Data[GitHubToken]), token, "Secret should contain the token")
}

// Test_updateWorkload_GithubPATHandling tests updateWorkload with GithubPAT token update
func Test_updateWorkload_GithubPATHandling(t *testing.T) {
	ctx := context.Background()
	clusterId := "test-cluster"
	workspaceId := "test-workspace"

	// Create a CICD workload
	workload := genMockWorkload(clusterId, workspaceId)
	workload.Spec.Kind = common.CICDScaleRunnerSetKind
	user := genMockUser()
	role := genMockRole()

	oldToken := "old_token_123"
	newToken := "new_token_456"
	oldSecretName := "old-secret-id"

	// Create old secret
	oldSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      oldSecretName,
			Namespace: common.PrimusSafeNamespace,
			Labels: map[string]string{
				v1.SecretTypeLabel: string(v1.SecretGeneral),
				v1.UserIdLabel:     user.Name,
				v1.OwnerLabel:      workload.Name,
			},
		},
		Data: map[string][]byte{
			GitHubToken: []byte(oldToken),
		},
		Type: corev1.SecretTypeOpaque,
	}

	// Set annotation with old secret ID
	v1.SetAnnotation(workload, v1.GithubSecretIdAnnotation, oldSecretName)
	workload.Spec.Env = map[string]string{
		"EXISTING_VAR": "existing_value",
	}

	// Create fake clients
	testScheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(testScheme))
	utilruntime.Must(scheme.AddToScheme(testScheme))

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(workload, user, role).
		WithScheme(testScheme).
		Build()

	fakeClientSet := k8sfake.NewSimpleClientset(oldSecret)

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Create patch request with new token
	reqEnv := map[string]string{
		GithubPAT:      newToken,
		"EXISTING_VAR": "new_value",
		"NEW_VAR":      "new_var_value",
	}

	req := &view.PatchWorkloadRequest{
		Env: &reqEnv,
	}

	// Call updateWorkload
	err := h.updateWorkload(ctx, workload, user, req)

	// Should succeed
	assert.NilError(t, err, "updateWorkload should succeed")

	// Verify the workload was updated in etcd
	updatedWorkload := &v1.Workload{}
	err = fakeCtrlClient.Get(ctx, client.ObjectKey{Name: workload.Name}, updatedWorkload)
	assert.NilError(t, err, "should retrieve updated workload")

	// Verify annotation is updated to new secret
	newSecretId := v1.GetGithubSecretId(updatedWorkload)
	assert.Assert(t, newSecretId != "", "New secret ID should be set")
	assert.Assert(t, newSecretId != oldSecretName, "New secret ID should be different from old")

	// Verify the new secret was created (using clientSet, not controller-runtime client)
	newSecret, err := fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(ctx, newSecretId, metav1.GetOptions{})
	assert.NilError(t, err, "new secret should be created")

	// Verify new secret contains the new token
	assert.Equal(t, string(newSecret.Data[GitHubToken]), newToken, "new secret should contain new token")

	// Verify old secret was deleted (using clientSet, not controller-runtime client)
	_, err = fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(ctx, oldSecretName, metav1.GetOptions{})
	assert.Assert(t, apierrors.IsNotFound(err), "old secret should be deleted")
}

func Test_updateWorkload_GitHubAppAuthHandling(t *testing.T) {
	ctx := context.Background()
	clusterId := "test-cluster"
	workspaceId := "test-workspace"

	workload := genMockWorkload(clusterId, workspaceId)
	workload.Spec.Kind = common.CICDScaleRunnerSetKind
	workload.Spec.Env = map[string]string{
		"EXISTING_VAR": "existing_value",
	}
	user := genMockUser()
	role := genMockRole()

	oldSecretName := "old-secret-id"
	oldSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      oldSecretName,
			Namespace: common.PrimusSafeNamespace,
			Labels: map[string]string{
				v1.SecretTypeLabel: string(v1.SecretGeneral),
				v1.UserIdLabel:     user.Name,
				v1.OwnerLabel:      workload.Name,
			},
		},
		Data: map[string][]byte{
			GitHubToken: []byte("old_token_123"),
		},
		Type: corev1.SecretTypeOpaque,
	}
	v1.SetAnnotation(workload, v1.GithubSecretIdAnnotation, oldSecretName)

	testScheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(testScheme))
	utilruntime.Must(scheme.AddToScheme(testScheme))

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(workload, user, role).
		WithScheme(testScheme).
		Build()

	fakeClientSet := k8sfake.NewSimpleClientset(oldSecret)

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	newAuth := githubAppAuth("12345", "67890", "private-key")
	req := &view.PatchWorkloadRequest{
		GitHubAuth: newAuth,
	}

	err := h.updateWorkload(ctx, workload, user, req)

	assert.NilError(t, err, "updateWorkload should succeed")

	updatedWorkload := &v1.Workload{}
	err = fakeCtrlClient.Get(ctx, client.ObjectKey{Name: workload.Name}, updatedWorkload)
	assert.NilError(t, err, "should retrieve updated workload")

	newSecretId := v1.GetGithubSecretId(updatedWorkload)
	assert.Assert(t, newSecretId != "", "New secret ID should be set")
	assert.Assert(t, newSecretId != oldSecretName, "New secret ID should be different from old")

	newSecret, err := fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(ctx, newSecretId, metav1.GetOptions{})
	assert.NilError(t, err, "new secret should be created")
	assert.Equal(t, string(newSecret.Data[GitHubAppId]), newAuth.AppId)
	assert.Equal(t, string(newSecret.Data[GitHubAppInstallationId]), newAuth.InstallationId)
	assert.Equal(t, string(newSecret.Data[GitHubAppPrivateKey]), newAuth.PrivateKey)
	_, hasPAT := newSecret.Data[GitHubToken]
	assert.Assert(t, !hasPAT, "GitHub App update should not contain PAT key")

	_, err = fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(ctx, oldSecretName, metav1.GetOptions{})
	assert.Assert(t, apierrors.IsNotFound(err), "old secret should be deleted")
}

// Test_updateWorkload_NonCICDWorkload tests updateWorkload with non-CICD workload
func Test_updateWorkload_NonCICDWorkload(t *testing.T) {
	ctx := context.Background()
	clusterId := "test-cluster"
	workspaceId := "test-workspace"

	// Create a normal (non-CICD) workload
	workload := genMockWorkload(clusterId, workspaceId)
	workload.Spec.Kind = "PyTorchJob" // Not a CICD runner
	user := genMockUser()
	role := genMockRole()

	workload.Spec.Env = map[string]string{
		"EXISTING_VAR": "existing_value",
	}

	// Create fake clients
	testScheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(testScheme))
	utilruntime.Must(scheme.AddToScheme(testScheme))

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(workload, user, role).
		WithScheme(testScheme).
		Build()

	fakeClientSet := k8sfake.NewSimpleClientset()

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Create patch request with GithubPAT (should be ignored for non-CICD workload)
	reqEnv := map[string]string{
		GithubPAT:      "some_token",
		"EXISTING_VAR": "new_value",
		"NEW_VAR":      "new_var_value",
	}

	req := &view.PatchWorkloadRequest{
		Env: &reqEnv,
	}

	// Call updateWorkload
	err := h.updateWorkload(ctx, workload, user, req)

	// Should succeed (GithubPAT handling is skipped for non-CICD workloads)
	assert.NilError(t, err, "updateWorkload should succeed")

	// Verify the workload was updated in etcd
	updatedWorkload := &v1.Workload{}
	err = fakeCtrlClient.Get(ctx, client.ObjectKey{Name: workload.Name}, updatedWorkload)
	assert.NilError(t, err, "should retrieve updated workload")

	// Verify no GithubSecretId annotation is set (since it's not a CICD workload)
	assert.Equal(t, v1.GetGithubSecretId(updatedWorkload), "", "GithubSecretId should not be set for non-CICD workload")
}

// Test_applyWorkloadPatch_GithubPATFiltered tests that applyWorkloadPatch filters out GithubPAT
func Test_applyWorkloadPatch_GithubPATFiltered(t *testing.T) {
	clusterId := "test-cluster"
	workspaceId := "test-workspace"

	workload := genMockWorkload(clusterId, workspaceId)
	workload.Spec.Env = map[string]string{
		"EXISTING_VAR": "existing_value",
	}

	// Create patch request with GithubPAT
	reqEnv := map[string]string{
		GithubPAT:      "new_token_456",
		"EXISTING_VAR": "new_value",
		"NEW_VAR":      "new_var_value",
	}

	req := &view.PatchWorkloadRequest{
		Env: &reqEnv,
	}

	// Call applyWorkloadPatch
	err := applyWorkloadPatch(workload, req)

	// Should succeed
	assert.NilError(t, err)

	// Verify GithubPAT is filtered out from workload env
	_, hasGithubPAT := workload.Spec.Env[GithubPAT]
	assert.Equal(t, hasGithubPAT, false, "GithubPAT should be filtered out from workload env")

	// Verify other env vars are present
	assert.Equal(t, workload.Spec.Env["EXISTING_VAR"], "new_value")
	assert.Equal(t, workload.Spec.Env["NEW_VAR"], "new_var_value")
}

// Test_applyWorkloadPatch_GithubRunnerReplicaUnchanged verifies a github runner patch must keep
// the stored replica, including when the total is preserved by splitting it into several entries.
func Test_applyWorkloadPatch_GithubRunnerReplicaUnchanged(t *testing.T) {
	newRunner := func() *v1.Workload {
		w := genMockWorkload("test-cluster", "test-workspace")
		w.Spec.Kind = common.CICDGithubRunnerKind
		w.Spec.Resources = []v1.WorkloadResource{{Replica: 2, CPU: "1", Memory: "1Gi"}}
		return w
	}
	cases := []struct {
		name      string
		resources []v1.WorkloadResource
		wantErr   bool
	}{
		{"same replica", []v1.WorkloadResource{{Replica: 2, CPU: "2", Memory: "2Gi"}}, false},
		{"scale up", []v1.WorkloadResource{{Replica: 3, CPU: "1", Memory: "1Gi"}}, true},
		{"scale down", []v1.WorkloadResource{{Replica: 1, CPU: "1", Memory: "1Gi"}}, true},
		{"split keeps total", []v1.WorkloadResource{{Replica: 1, CPU: "1", Memory: "1Gi"}, {Replica: 1, CPU: "1", Memory: "1Gi"}}, true},
		{"empty", []v1.WorkloadResource{}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newRunner()
			resources := tc.resources
			err := applyWorkloadPatch(w, &view.PatchWorkloadRequest{Resources: &resources})
			if tc.wantErr {
				assert.Assert(t, err != nil)
				assert.Equal(t, w.Spec.Resources[0].Replica, 2)
				return
			}
			assert.NilError(t, err)
			assert.Equal(t, w.Spec.Resources[0].CPU, "2")
		})
	}
}

// Test_updateCICDSecret_NoOldSecret tests updating when there's no old secret
func Test_updateCICDSecret_NoOldSecret(t *testing.T) {
	ctx := context.Background()
	clusterId := "test-cluster"
	workspaceId := "test-workspace"

	workload := genMockWorkload(clusterId, workspaceId)
	user := genMockUser()
	role := genMockRole()

	newToken := "new_token_123"

	// No old secret annotation set

	// Create fake clients
	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(workload, user, role).
		WithScheme(scheme.Scheme).
		Build()

	fakeClientSet := k8sfake.NewSimpleClientset()

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Call updateCICDSecret with new token
	rotation, err := h.updateCICDSecret(ctx, workload, user, patAuth(newToken), nil)

	// Should succeed
	assert.NilError(t, err)
	assert.Assert(t, rotation != nil, "A first secret should still be reported as a rotation")
	assert.Equal(t, rotation.SupersededSecretId, "", "There is no previous secret to drop")

	// Verify annotation is set to new secret
	newSecretId := v1.GetGithubSecretId(workload)
	assert.Assert(t, newSecretId != "", "New secret ID should be set")
	assert.Equal(t, rotation.NewSecretId, newSecretId)

	// Verify new secret was created
	newSecret, err := fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(ctx, newSecretId, metav1.GetOptions{})
	assert.NilError(t, err, "New secret should exist")
	assert.Equal(t, string(newSecret.Data[GitHubToken]), newToken, "New secret should contain new token")
}

func Test_updateCICDSecret_MissingAnnotatedOldSecret(t *testing.T) {
	ctx := context.Background()
	clusterId := "test-cluster"
	workspaceId := "test-workspace"

	workload := genMockWorkload(clusterId, workspaceId)
	user := genMockUser()
	role := genMockRole()
	newToken := "new_token_123"
	v1.SetAnnotation(workload, v1.GithubSecretIdAnnotation, "missing-secret")

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(workload, user, role).
		WithScheme(scheme.Scheme).
		Build()
	fakeClientSet := k8sfake.NewSimpleClientset()

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	rotation, err := h.updateCICDSecret(ctx, workload, user, patAuth(newToken), nil)
	assert.NilError(t, err)
	assert.Assert(t, rotation != nil)
	assert.Equal(t, rotation.SupersededSecretId, "",
		"A stale annotation points at nothing, so there is nothing to supersede")

	newSecretId := v1.GetGithubSecretId(workload)
	assert.Assert(t, newSecretId != "", "New secret ID should be set")
	assert.Assert(t, newSecretId != "missing-secret", "New secret ID should replace stale annotation")
	newSecret, err := fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(ctx, newSecretId, metav1.GetOptions{})
	assert.NilError(t, err, "New secret should exist")
	assert.Equal(t, string(newSecret.Data[GitHubToken]), newToken, "New secret should contain new token")
}

func Test_updateCICDSecret_OldSecretLookupError(t *testing.T) {
	ctx := context.Background()
	clusterId := "test-cluster"
	workspaceId := "test-workspace"

	workload := genMockWorkload(clusterId, workspaceId)
	user := genMockUser()
	role := genMockRole()
	v1.SetAnnotation(workload, v1.GithubSecretIdAnnotation, "old-secret-id")

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(workload, user, role).
		WithScheme(scheme.Scheme).
		Build()
	fakeClientSet := k8sfake.NewSimpleClientset()
	fakeClientSet.Fake.PrependReactor("get", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("api unavailable")
	})

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	rotation, err := h.updateCICDSecret(ctx, workload, user, patAuth("new_token_123"), nil)
	assert.ErrorContains(t, err, "failed to get existing CICD GitHub secret")
	assert.Assert(t, rotation == nil, "A failed lookup must not report a rotation to settle")
	assert.Equal(t, v1.GetGithubSecretId(workload), "old-secret-id")
}

func TestUpdateGithubRunnerSecretReplacesReferenceAndRetainsOldSecret(t *testing.T) {
	ctx := context.Background()
	workload := genMockWorkload("test-cluster", "test-workspace")
	workload.Spec.Kind = common.CICDGithubRunnerKind
	workload.Spec.Secrets = []v1.SecretEntity{
		{Id: "old-secret-id", Type: v1.SecretGeneral},
		{Id: "user-secret", Type: v1.SecretGeneral},
	}
	v1.SetAnnotation(workload, v1.GithubSecretIdAnnotation, "old-secret-id")
	v1.SetAnnotation(workload, v1.GithubPreviousSecretIdAnnotation, "older-secret-id")
	user := genMockUser()
	role := genMockRole()
	oldSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "old-secret-id",
			Namespace: common.PrimusSafeNamespace,
			Labels:    map[string]string{v1.OwnerLabel: workload.Name},
		},
		Data: map[string][]byte{GitHubToken: []byte("old-token")},
	}
	fakeClientSet := k8sfake.NewSimpleClientset(oldSecret)
	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(workload, user, role).
		WithScheme(scheme.Scheme).
		Build()
	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	rotation, err := h.updateGithubRunnerSecret(ctx, workload, user, &view.GitHubAuthRequest{
		Type:  GitHubAuthTypeRegistrationToken,
		Token: "new-token",
	}, nil)
	assert.NilError(t, err)
	assert.Assert(t, rotation != nil)
	assert.Equal(t, rotation.SupersededSecretId, "old-secret-id")
	assert.Equal(t, rotation.PriorPreviousSecretId, "older-secret-id")
	assert.Equal(t, v1.GetAnnotation(workload, v1.GithubPreviousSecretIdAnnotation), "old-secret-id")
	assert.Equal(t, len(workload.Spec.Secrets), 2)
	assert.Equal(t, workload.Spec.Secrets[0].Id, "user-secret")
	assert.Equal(t, workload.Spec.Secrets[1].Id, rotation.NewSecretId)

	_, err = fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).
		Get(ctx, "old-secret-id", metav1.GetOptions{})
	assert.NilError(t, err, "old secret must remain until workload cleanup")

	h.discardRolledBackCICDSecret(ctx, workload, rotation, user)
	assert.Equal(t, v1.GetGithubSecretId(workload), "old-secret-id")
	assert.Equal(t, v1.GetAnnotation(workload, v1.GithubPreviousSecretIdAnnotation), "older-secret-id")
}

func TestUpdateGithubRunnerProxyAuthPreservesRegistrationToken(t *testing.T) {
	commonconfig.SetValue("cicd.enable", "true")
	defer commonconfig.SetValue("cicd.enable", "")

	ctx := context.Background()
	workload := genMockWorkload("test-cluster", "test-workspace")
	workload.Spec.Kind = common.CICDGithubRunnerKind
	workload.Spec.Secrets = []v1.SecretEntity{{Id: "old-secret-id", Type: v1.SecretGeneral}}
	v1.SetAnnotation(workload, v1.GithubSecretIdAnnotation, "old-secret-id")
	user := genMockUser()
	role := genMockRole()
	oldSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "old-secret-id",
			Namespace: common.PrimusSafeNamespace,
			Labels:    map[string]string{v1.OwnerLabel: workload.Name},
		},
		Data: map[string][]byte{
			GitHubToken:                []byte("registration-token"),
			string(view.UserNameParam): []byte("github"),
			string(view.PasswordParam): []byte("old-password"),
		},
	}
	fakeClientSet := k8sfake.NewSimpleClientset(oldSecret)
	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(workload, user, role).
		WithScheme(scheme.Scheme).
		Build()
	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	rotation, err := h.updateGithubRunnerSecret(ctx, workload, user, nil, &view.ProxyAuthRequest{
		Username: "github",
		Password: "new-password",
	})
	assert.NilError(t, err)
	assert.Assert(t, rotation != nil)
	newSecret, err := fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).
		Get(ctx, rotation.NewSecretId, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, string(newSecret.Data[GitHubToken]), "registration-token")
	assert.Equal(t, string(newSecret.Data[string(view.PasswordParam)]), "new-password")
}

func TestGenerateGithubRunnerStoresProxyAuth(t *testing.T) {
	commonconfig.SetValue("cicd.enable", "true")
	defer commonconfig.SetValue("cicd.enable", "")

	ctx := context.Background()
	workload := genMockWorkload("test-cluster", "test-workspace")
	workload.Spec.Kind = common.CICDGithubRunnerKind
	workload.Spec.Env = map[string]string{
		common.GithubConfigUrl: "https://github.com/test/repo",
		common.ProxyUrl:        "http://github-proxy:3128",
	}
	user := genMockUser()
	role := genMockRole()
	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(workload, user, role).
		WithScheme(scheme.Scheme).
		Build()
	fakeClientSet := k8sfake.NewSimpleClientset()
	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	auth := &view.GitHubAuthRequest{
		Type:  GitHubAuthTypeRegistrationToken,
		Token: "registration-token",
	}
	err := h.generateGithubRunner(ctx, workload, user, auth, nil, &view.ProxyAuthRequest{
		Username: "github",
		Password: "proxy-password",
	})
	assert.NilError(t, err)
	secret, err := fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).
		Get(ctx, v1.GetGithubSecretId(workload), metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, string(secret.Data[GitHubToken]), auth.Token)
	assert.Equal(t, string(secret.Data[string(view.UserNameParam)]), "github")
	assert.Equal(t, string(secret.Data[string(view.PasswordParam)]), "proxy-password")
	assert.Equal(t, workload.Spec.Env[common.ProxyCredentialSecret], secret.Name)
}

// githubAppRequest is a GitHub App request with a generated private key.
func githubAppRequest(t *testing.T, appId string) *view.GitHubAppRequest {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	assert.NilError(t, err)
	return &view.GitHubAppRequest{AppId: appId, InstallationId: "456", PrivateKey: string(pem.EncodeToMemory(
		&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))}
}

// TestGithubRunnerApp stores the App apart from the Secret mounted in the runner, and replaces it on
// update, for a workspace member with the default role of the chart.
func TestGithubRunnerApp(t *testing.T) {
	commonconfig.SetValue("cicd.enable", "true")
	defer commonconfig.SetValue("cicd.enable", "")

	ctx := context.Background()
	workload := genMockWorkload("test-cluster", "test-workspace")
	workload.Spec.Kind = common.CICDGithubRunnerKind
	workload.Spec.Env = map[string]string{common.GithubConfigUrl: "https://github.com/test/repo"}
	user := genMockUser()
	user.Spec.Roles = []v1.UserRole{v1.DefaultRole}
	commonuser.AssignWorkspace(user, workload.Spec.Workspace)
	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(append(authtest.ChartRoles(t), workload, user)...).
		WithScheme(scheme.Scheme).
		Build()
	fakeClientSet := k8sfake.NewSimpleClientset()
	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: &authority.AccessController{Client: fakeCtrlClient},
	}
	secrets := func(usage string) []corev1.Secret {
		list, err := fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).List(ctx, metav1.ListOptions{
			LabelSelector: v1.OwnerLabel + "=" + workload.Name + ",secret.usage=" + usage})
		assert.NilError(t, err)
		return list.Items
	}
	auth := &view.GitHubAuthRequest{Type: GitHubAuthTypeRegistrationToken, Token: "registration-token"}

	for _, invalid := range []*view.GitHubAppRequest{
		{}, {AppId: "123", InstallationId: "456", PrivateKey: "not a key"}, {AppId: "123", InstallationId: "x", PrivateKey: "k"},
	} {
		assert.ErrorContains(t, h.generateGithubRunner(ctx, workload, user, auth, invalid, nil), "githubApp: ")
	}
	assert.Equal(t, len(secrets("github-runner")), 0)

	app := githubAppRequest(t, "123")
	assert.NilError(t, h.generateGithubRunner(ctx, workload, user, auth, app, nil))
	stored := secrets("github-runner-app")
	assert.Equal(t, len(stored), 1)
	assert.Equal(t, string(stored[0].Data[GitHubAppId]), "123")
	assert.Equal(t, string(stored[0].Data[GitHubAppPrivateKey]), strings.TrimSpace(app.PrivateKey))
	assert.Equal(t, v1.GetAnnotation(&stored[0], v1.WorkspaceIdsAnnotation), "", "the App must not be mirrored to a workspace")
	mounted := secrets("github-runner")
	assert.Equal(t, len(mounted), 1)
	assert.Equal(t, len(mounted[0].Data[GitHubAppPrivateKey]), 0)
	assert.DeepEqual(t, workload.Spec.Secrets, []v1.SecretEntity{{Id: mounted[0].Name, Type: v1.SecretGeneral}})

	assert.Equal(t, v1.GetAnnotation(workload, v1.GithubAppSecretIdAnnotation), stored[0].Name)

	// A request for an id that is taken removes the secrets it created itself, and no others.
	duplicate := workload.DeepCopy()
	duplicate.Annotations, duplicate.Spec.Secrets = nil, nil
	fakeClientSet.PrependReactor("create", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		secret := action.(k8stesting.CreateAction).GetObject().(*corev1.Secret)
		if secret.Labels["secret.usage"] == "github-runner-app" {
			return true, nil, errors.New("api unavailable")
		}
		return false, nil, nil
	})
	assert.ErrorContains(t, h.generateGithubRunner(ctx, duplicate, user, auth, app, nil), "api unavailable")
	assert.DeepEqual(t, secrets("github-runner"), mounted)
	assert.DeepEqual(t, secrets("github-runner-app"), stored)
	fakeClientSet.ReactionChain = fakeClientSet.ReactionChain[1:]
	duplicate.Annotations = nil
	assert.NilError(t, h.generateGithubRunner(ctx, duplicate, user, auth, app, nil))
	assert.Equal(t, len(secrets("github-runner-app")), 2)
	h.cleanupCICDSecrets(ctx, duplicate)
	assert.DeepEqual(t, secrets("github-runner"), mounted)
	assert.DeepEqual(t, secrets("github-runner-app"), stored)

	before := workload.DeepCopy()
	assert.NilError(t, h.updateWorkload(ctx, workload, user, &view.PatchWorkloadRequest{GitHubApp: githubAppRequest(t, "789")}))
	replaced := secrets("github-runner-app")
	assert.Equal(t, len(replaced), 1)
	assert.Equal(t, string(replaced[0].Data[GitHubAppId]), "789")
	kept := &v1.Workload{}
	assert.NilError(t, fakeCtrlClient.Get(ctx, client.ObjectKeyFromObject(workload), kept))
	assert.Equal(t, v1.GetAnnotation(kept, v1.GithubAppSecretIdAnnotation), replaced[0].Name)
	assert.DeepEqual(t, workload.Spec, before.Spec)
	assert.Equal(t, v1.GetGithubSecretId(workload), mounted[0].Name)

	workload.Spec.Kind = common.CICDScaleRunnerSetKind
	err := h.updateWorkload(ctx, workload, user, &view.PatchWorkloadRequest{GitHubApp: app})
	assert.ErrorContains(t, err, "GithubRunner only")
}

// TestGithubAppRefusedBeforeSecrets refuses githubApp on a scale set before its secret is created.
func TestGithubAppRefusedBeforeSecrets(t *testing.T) {
	h, user, workload, clientset := proxyAPIHandler(t)
	req := &view.CreateWorkloadRequest{
		DisplayName: "scale-set", GitHubAuth: patAuth("token"), GitHubApp: githubAppRequest(t, "123"),
	}
	body, err := json.Marshal(workload.Spec)
	assert.NilError(t, err)
	_, err = h.generateWorkload(context.Background(), req, body, user)
	assert.ErrorContains(t, err, "GithubRunner only")
	secrets, err := clientset.CoreV1().Secrets(common.PrimusSafeNamespace).List(context.Background(), metav1.ListOptions{})
	assert.NilError(t, err)
	assert.Equal(t, len(secrets.Items), 0)
}

func TestUpdateGithubRunnerSecretRotatesTokenWithoutProxyAuth(t *testing.T) {
	commonconfig.SetValue("cicd.enable", "true")
	defer commonconfig.SetValue("cicd.enable", "")

	ctx := context.Background()
	workload := genMockWorkload("test-cluster", "test-workspace")
	workload.Spec.Kind = common.CICDGithubRunnerKind
	workload.Spec.Secrets = []v1.SecretEntity{{Id: "old-secret-id", Type: v1.SecretGeneral}}
	v1.SetAnnotation(workload, v1.GithubSecretIdAnnotation, "old-secret-id")
	user := genMockUser()
	role := genMockRole()
	oldSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "old-secret-id",
			Namespace: common.PrimusSafeNamespace,
			Labels:    map[string]string{v1.OwnerLabel: workload.Name},
		},
		Data: map[string][]byte{GitHubToken: []byte("old-token")},
	}
	fakeClientSet := k8sfake.NewSimpleClientset(oldSecret)
	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(workload, user, role).
		WithScheme(scheme.Scheme).
		Build()
	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}
	rotation, err := h.updateGithubRunnerSecret(ctx, workload, user, &view.GitHubAuthRequest{
		Type:  GitHubAuthTypeRegistrationToken,
		Token: "new-token",
	}, nil)
	assert.NilError(t, err)
	assert.Assert(t, rotation != nil)
	newSecret, err := fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).
		Get(ctx, rotation.NewSecretId, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, string(newSecret.Data[GitHubToken]), "new-token")
	assert.Equal(t, string(newSecret.Data[string(view.PasswordParam)]), "")
}

func TestNormalizeGithubRunnerAuthIgnoresPAT(t *testing.T) {
	auth := normalizeGithubRunnerAuth(nil, map[string]string{GithubPAT: "pat-value"})
	assert.Assert(t, auth == nil)

	auth = normalizeGithubRunnerAuth(nil, map[string]string{common.RunnerToken: "registration-token"})
	assert.Assert(t, auth != nil)
	assert.Equal(t, auth.Type, GitHubAuthTypeRegistrationToken)
	assert.Equal(t, auth.Token, "registration-token")
}

// TestGithubRunnerAuthFromPatchReadsRunnerToken verifies explicit env token rotation.
func TestGithubRunnerAuthFromPatchReadsRunnerToken(t *testing.T) {
	env := map[string]string{common.RunnerToken: "new-registration-token"}
	auth := githubRunnerAuthFromPatch(&view.PatchWorkloadRequest{Env: &env})
	assert.Assert(t, auth != nil)
	assert.Equal(t, auth.Type, GitHubAuthTypeRegistrationToken)
	assert.Equal(t, auth.Token, "new-registration-token")
}

// Test_generateCICDScaleRunnerSet tests generating CICD scale runner set configuration
func Test_generateCICDScaleRunnerSet(t *testing.T) {
	commonconfig.SetValue("cicd.enable", "true")
	defer commonconfig.SetValue("cicd.enable", "")

	ctx := context.Background()
	clusterId := "test-cluster"
	workspaceId := "test-workspace"
	githubToken := "ghp_test_token_123"

	workload := genMockWorkload(clusterId, workspaceId)
	workload.Spec.Env = map[string]string{
		GithubPAT:   githubToken,
		"OTHER_VAR": "other_value",
	}

	user := genMockUser()
	role := genMockRole()

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(workload, user, role).
		WithScheme(scheme.Scheme).
		Build()

	fakeClientSet := k8sfake.NewSimpleClientset()

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Call generateCICDScaleRunnerSet
	err := h.generateCICDScaleRunnerSet(ctx, workload, user, nil, nil)

	// Should succeed
	assert.NilError(t, err)

	// Verify GithubPAT was removed from workload.Spec.Env
	_, exists := workload.Spec.Env[GithubPAT]
	assert.Assert(t, !exists, "GithubPAT should be removed from Spec.Env")
	assert.Equal(t, workload.Spec.Env["OTHER_VAR"], "other_value", "Other env vars should remain")

	// Verify secret annotation was set
	secretId := v1.GetGithubSecretId(workload)
	assert.Assert(t, secretId != "", "Secret ID annotation should be set")

	// Verify secret was created in kubernetes
	secret, err := fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(ctx, secretId, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Assert(t, secret != nil, "Secret should be created")
}

func Test_generateCICDScaleRunnerSet_GitHubApp(t *testing.T) {
	commonconfig.SetValue("cicd.enable", "true")
	defer commonconfig.SetValue("cicd.enable", "")

	ctx := context.Background()
	clusterId := "test-cluster"
	workspaceId := "test-workspace"
	auth := githubAppAuth("12345", "67890", "private-key")

	workload := genMockWorkload(clusterId, workspaceId)
	workload.Spec.Env = map[string]string{
		"OTHER_VAR": "other_value",
	}

	user := genMockUser()
	role := genMockRole()

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(workload, user, role).
		WithScheme(scheme.Scheme).
		Build()

	fakeClientSet := k8sfake.NewSimpleClientset()

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	err := h.generateCICDScaleRunnerSet(ctx, workload, user, auth, nil)

	assert.NilError(t, err)
	assert.Equal(t, workload.Spec.Env["OTHER_VAR"], "other_value", "Other env vars should remain")

	secretId := v1.GetGithubSecretId(workload)
	assert.Assert(t, secretId != "", "Secret ID annotation should be set")

	secret, err := fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(ctx, secretId, metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, string(secret.Data[GitHubAppId]), auth.AppId)
	assert.Equal(t, string(secret.Data[GitHubAppInstallationId]), auth.InstallationId)
	assert.Equal(t, string(secret.Data[GitHubAppPrivateKey]), auth.PrivateKey)
	_, hasPAT := secret.Data[GitHubToken]
	assert.Assert(t, !hasPAT, "GitHub App secret should not contain PAT key")
}

// genMockCICDWorkload returns a workload that satisfies IsCICDScalingRunnerSet.
func genMockCICDWorkload(clusterId, workspaceId, name, displayName string) *v1.Workload {
	workload := genMockWorkload(clusterId, workspaceId)
	workload.Name = name
	v1.SetLabel(workload, v1.DisplayNameLabel, displayName)
	workload.Spec.GroupVersionKind = v1.GroupVersionKind{
		Group:   "",
		Version: "v1",
		Kind:    common.CICDScaleRunnerSetKind,
	}
	workload.Spec.Env = map[string]string{
		common.ScaleRunnerSetID: "test-runner-set",
	}
	return workload
}

// Test_cleanupCICDSecrets_CICDWorkload tests cleanup deletes the secret generated for the workload
// that was not created, and not those of a workload that already holds its id.
func Test_cleanupCICDSecrets_CICDWorkload(t *testing.T) {
	ctx := context.Background()
	workspaceId := "test-workspace"
	clusterId := "test-cluster"

	user := genMockUser()
	role := genMockRole()

	workload := genMockCICDWorkload(clusterId, workspaceId, "cicd-runner-workload", "CICD Runner")

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(user, role, workload).
		WithScheme(scheme.Scheme).
		Build()

	// A secret of the workload that already holds the id must survive the cleanup.
	otherSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "other-workload-secret",
			Namespace: common.PrimusSafeNamespace,
			Labels: map[string]string{
				v1.OwnerLabel: workload.Name,
			},
		},
		Data: map[string][]byte{GitHubToken: []byte("other-token")},
	}

	fakeClientSet := k8sfake.NewSimpleClientset(otherSecret)

	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Create the secret the same way the CICD path does, so its name carries the random
	// suffix that GenerateName adds.
	secret, err := h.createCICDSecret(ctx, workload, user, patAuth("test-token"), nil)
	assert.NilError(t, err)
	assert.Assert(t, secret.Name != v1.GetDisplayName(workload),
		"GenerateName must produce a name that differs from the display name")
	assert.Equal(t, secret.Labels[v1.OwnerLabel], workload.Name)
	v1.SetAnnotation(workload, v1.GithubSecretIdAnnotation, secret.Name)

	// A workload that was created keeps its secret.
	created := workload.DeepCopy()
	created.UID = "uid-1"
	h.cleanupCICDSecrets(ctx, created)
	_, err = fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(ctx, secret.Name, metav1.GetOptions{})
	assert.NilError(t, err)

	// Call cleanupCICDSecrets on CICD workload
	h.cleanupCICDSecrets(ctx, workload)

	// Verify the owned secret was deleted
	_, err = fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(ctx, secret.Name, metav1.GetOptions{})
	assert.Assert(t, apierrors.IsNotFound(err), "Secret should be deleted after cleanup")

	// Verify another workload's secret was left alone
	_, err = fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(
		ctx, otherSecret.Name, metav1.GetOptions{})
	assert.NilError(t, err, "Cleanup must not touch secrets owned by another workload")
}

// Test_cleanupCICDSecrets_Guards covers the inputs that must make cleanup a no-op: a nil
// workload (cleanUpWorkloads calls this before its own nil check) and a non-CICD workload.
func Test_cleanupCICDSecrets_Guards(t *testing.T) {
	ctx := context.Background()
	user := genMockUser()
	role := genMockRole()

	workload := genMockWorkload("test-cluster", "test-workspace")
	workload.Name = "plain-workload"
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "plain-workload-secret",
			Namespace: common.PrimusSafeNamespace,
			Labels:    map[string]string{v1.OwnerLabel: workload.Name},
		},
	}

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(user, role, workload).
		WithScheme(scheme.Scheme).
		Build()
	fakeClientSet := k8sfake.NewSimpleClientset(secret)
	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        fakeClientSet,
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	// Must not panic.
	h.cleanupCICDSecrets(ctx, nil)

	h.cleanupCICDSecrets(ctx, workload)
	_, err := fakeClientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(ctx, secret.Name, metav1.GetOptions{})
	assert.NilError(t, err, "A non-CICD workload should not have its secrets swept")
}

func proxyAPIHandler(t *testing.T) (*Handler, *v1.User, *v1.Workload, *k8sfake.Clientset) {
	t.Helper()
	user, role := genMockUser(), genMockRole()
	workload := genMockWorkload("test-cluster", "test-workspace")
	workload.Name = "proxy-workload"
	workload.Spec.Kind = common.CICDScaleRunnerSetKind
	workload.Spec.Env = map[string]string{common.GithubConfigUrl: "https://github.com/example", "RESOURCES": `{"replica":1,"cpu":"1","memory":"1Gi"}`, "IMAGE": "example/runner:latest", "ENTRYPOINT": "sleep 1"}
	v1.SetLabel(workload, v1.UserIdLabel, user.Name)
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "example-node", Labels: map[string]string{common.KubernetesControlPlane: ""}}, Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.0.2.1"}}}}
	testScheme := runtime.NewScheme()
	assert.NilError(t, v1.AddToScheme(testScheme))
	assert.NilError(t, corev1.AddToScheme(testScheme))
	cli := ctrlruntimefake.NewClientBuilder().WithScheme(testScheme).WithObjects(user, role, node).WithStatusSubresource(workload).Build()
	assert.NilError(t, cli.Create(context.Background(), workload))
	clientset := k8sfake.NewSimpleClientset()
	h := &Handler{Client: cli, clientSet: clientset, accessController: &authority.AccessController{Client: cli}}
	commonconfig.SetValue("cicd.enable", "true")
	t.Cleanup(func() { commonconfig.SetValue("cicd.enable", "") })
	return h, user, workload, clientset
}

func createProxyAPISecret(t *testing.T, h *Handler, user *v1.User) *corev1.Secret {
	t.Helper()
	secret, err := h.createSecretImpl(context.Background(), &view.CreateSecretRequest{Name: "proxy-auth", Type: v1.SecretGeneral, WorkspaceIds: []string{"test-workspace"},
		Params: []map[view.SecretParam]string{{view.UserNameParam: "cHJveHktdXNlcg==", view.PasswordParam: "cHJveHktcGFzcw=="}}}, user)
	assert.NilError(t, err)
	return secret
}

func TestGenerateCICDScaleRunnerSet_ProxyReference(t *testing.T) {
	for _, app := range []bool{false, true} {
		t.Run(fmt.Sprint(app), func(t *testing.T) {
			h, user, w, cs := proxyAPIHandler(t)
			secret := createProxyAPISecret(t, h, user)
			w.Spec.Env[common.ProxyUrl], w.Spec.Env[common.ProxyCredentialSecret] = "http://proxy.example.com:3128", secret.Name
			w.Spec.Env[GithubPAT] = "example-auth-value"
			var auth *view.GitHubAuthRequest
			if app {
				auth = githubAppAuth("1", "2", "example-private-key")
			}
			assert.NilError(t, h.generateCICDScaleRunnerSet(context.Background(), w, user, auth, nil))
			assert.Equal(t, w.Spec.Env[common.ProxyCredentialSecret], secret.Name)
			_, present := w.Spec.Env[GithubPAT]
			assert.Assert(t, !present)
			secrets, err := cs.CoreV1().Secrets(common.PrimusSafeNamespace).List(context.Background(), metav1.ListOptions{})
			assert.NilError(t, err)
			assert.Equal(t, len(secrets.Items), 2)
			current, err := cs.CoreV1().Secrets(common.PrimusSafeNamespace).Get(context.Background(), secret.Name, metav1.GetOptions{})
			assert.NilError(t, err)
			assert.Equal(t, v1.GetLabel(current, v1.OwnerLabel), "")
			assert.Equal(t, len(current.OwnerReferences), 0)
			assert.DeepEqual(t, current.Data, secret.Data)
			assert.Assert(t, v1.GetGithubSecretId(w) != secret.Name)
			assert.Equal(t, len(w.Spec.Secrets), 0)
		})
	}
}

func TestGenerateCICDScaleRunnerSet_InvalidProxyPreflight(t *testing.T) {
	for _, mode := range []string{"invalid", "missing", "unauthorized"} {
		t.Run(mode, func(t *testing.T) {
			h, user, w, cs := proxyAPIHandler(t)
			w.Spec.Env[common.ProxyUrl] = "http://proxy.example.com:3128"
			if mode == "invalid" {
				w.Spec.Env[common.ProxyUrl] = "http://sample@example.com"
			} else {
				w.Spec.Env[common.ProxyCredentialSecret] = "proxy-auth"
			}
			if mode == "unauthorized" {
				createProxyAPISecret(t, h, user)
				user.Spec.Roles = nil
			}
			before, err := cs.CoreV1().Secrets(common.PrimusSafeNamespace).List(context.Background(), metav1.ListOptions{})
			assert.NilError(t, err)
			err = h.generateCICDScaleRunnerSet(context.Background(), w, user, patAuth("example-auth-value"), nil)
			assert.Assert(t, err != nil)
			assert.ErrorContains(t, err, "env.PROXY_")
			after, err := cs.CoreV1().Secrets(common.PrimusSafeNamespace).List(context.Background(), metav1.ListOptions{})
			assert.NilError(t, err)
			assert.Equal(t, len(after.Items), len(before.Items))
			assert.Equal(t, v1.GetGithubSecretId(w), "")
		})
	}
}

func TestUpdateCICDScaleRunnerSet_ProxyValidation(t *testing.T) {
	h, user, w, cs := proxyAPIHandler(t)
	secret := createProxyAPISecret(t, h, user)
	original := w.DeepCopy()
	replacement := map[string]string{common.ProxyUrl: "http://sample@example.com", common.ProxyCredentialSecret: secret.Name}
	req := &view.PatchWorkloadRequest{Env: &replacement, GitHubAuth: patAuth("replacement-example-auth")}
	assert.NilError(t, applyWorkloadPatch(w, req))
	assert.ErrorContains(t, h.updateWorkload(context.Background(), w, user, req), "userinfo is not allowed")
	current := &v1.Workload{}
	assert.NilError(t, h.Get(context.Background(), client.ObjectKeyFromObject(w), current))
	assert.DeepEqual(t, current.Spec.Env, original.Spec.Env)
	secrets, err := cs.CoreV1().Secrets(common.PrimusSafeNamespace).List(context.Background(), metav1.ListOptions{})
	assert.NilError(t, err)
	assert.Equal(t, len(secrets.Items), 1)
	replacement[common.ProxyUrl] = "http://proxy.example.com:3128"
	req.GitHubAuth = nil
	reads := 0
	cs.PrependReactor("get", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) { reads++; return false, nil, nil })
	for i := 0; i < 2; i++ {
		assert.NilError(t, applyWorkloadPatch(current, req))
		assert.NilError(t, h.updateWorkload(context.Background(), current, user, req))
	}
	assert.Equal(t, reads, 2)
	before := current.DeepCopy()
	assert.NilError(t, applyWorkloadPatch(current, &view.PatchWorkloadRequest{}))
	assert.DeepEqual(t, current.Spec.Env, before.Spec.Env)
}

func TestUpdateCICDScaleRunnerSet_AttachesProxyCredential(t *testing.T) {
	ctx := context.Background()
	h, user, workload, clientset := proxyAPIHandler(t)
	oldSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "old-secret-id", Namespace: common.PrimusSafeNamespace},
		Data:       map[string][]byte{GitHubToken: []byte("tok")},
	}
	_, err := clientset.CoreV1().Secrets(common.PrimusSafeNamespace).Create(ctx, oldSecret, metav1.CreateOptions{})
	assert.NilError(t, err)
	v1.SetAnnotation(workload, v1.GithubSecretIdAnnotation, oldSecret.Name)
	assert.NilError(t, h.Update(ctx, workload))

	env := workload.DeepCopy().Spec.Env
	env[common.ProxyUrl] = "http://proxy.example.com:3128"
	req := &view.PatchWorkloadRequest{
		Env:       &env,
		ProxyAuth: &view.ProxyAuthRequest{Username: "proxy-user", Password: "proxy-pass"},
	}
	assert.NilError(t, applyWorkloadPatch(workload, req))
	assert.NilError(t, h.updateWorkload(ctx, workload, user, req))

	current := &v1.Workload{}
	assert.NilError(t, h.Get(ctx, client.ObjectKeyFromObject(workload), current))
	credentialSecret := current.Spec.Env[common.ProxyCredentialSecret]
	assert.Assert(t, credentialSecret != "")
	assert.Assert(t, credentialSecret != oldSecret.Name)
	assert.Equal(t, credentialSecret, v1.GetGithubSecretId(current))
}

func TestBuildCICDSecretParamsCarriesProxyCredential(t *testing.T) {
	params := buildCICDSecretParams(patAuth("tok"), &view.ProxyAuthRequest{Username: "u", Password: "p"})

	assert.Equal(t, stringutil.Base64Decode(params[view.UserNameParam]), "u")
	assert.Equal(t, stringutil.Base64Decode(params[view.PasswordParam]), "p")
	assert.Equal(t, stringutil.Base64Decode(params[GitHubToken]), "tok")
}

func TestValidateCICDProxyAuthRejectsUnusableValues(t *testing.T) {
	assert.NilError(t, validateCICDProxyAuth(nil))
	assert.NilError(t, validateCICDProxyAuth(&view.ProxyAuthRequest{Username: "u", Password: "p"}))

	for _, auth := range []*view.ProxyAuthRequest{
		{Username: "", Password: "p"},
		{Username: "u", Password: " "},
		{Username: "u\n", Password: "p"},
		{Username: "u", Password: "p\x00"},
	} {
		assert.Assert(t, validateCICDProxyAuth(auth) != nil, "expected rejection for %+v", auth)
	}
}

func TestCarryForwardCICDAuthKeepsTheOmittedHalf(t *testing.T) {
	old := &corev1.Secret{Data: map[string][]byte{
		GitHubToken:                []byte("tok"),
		string(view.UserNameParam): []byte("u"),
		string(view.PasswordParam): []byte("p"),
	}}

	// Rotating only the proxy credential must not drop the GitHub one.
	auth, proxyAuth := carryForwardCICDAuth(old, nil, &view.ProxyAuthRequest{Username: "u2", Password: "p2"})
	assert.Assert(t, auth != nil)
	assert.Equal(t, auth.Token, "tok")
	// The carried value has to survive the same validation a submitted one does,
	// or rotating just the proxy credential is rejected for the half nobody sent.
	assert.NilError(t, validateCICDGitHubAuth(auth))
	assert.Equal(t, proxyAuth.Username, "u2")

	// And the other way round.
	auth, proxyAuth = carryForwardCICDAuth(old, patAuth("tok2"), nil)
	assert.Equal(t, auth.Token, "tok2")
	assert.NilError(t, validateCICDGitHubAuth(auth))
	assert.Assert(t, proxyAuth != nil)
	assert.Equal(t, proxyAuth.Password, "p")
}

func TestUpdateCICDSecretRejectsMissingCarriedGitHubAuth(t *testing.T) {
	ctx := context.Background()
	workload := genMockWorkload("test-cluster", "test-workspace")
	v1.SetAnnotation(workload, v1.GithubSecretIdAnnotation, "proxy-only-secret")
	oldSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "proxy-only-secret", Namespace: common.PrimusSafeNamespace},
		Data: map[string][]byte{
			string(view.UserNameParam): []byte("proxy-user"),
			string(view.PasswordParam): []byte("proxy-password"),
		},
	}
	h := Handler{clientSet: k8sfake.NewSimpleClientset(oldSecret)}

	rotation, err := h.updateCICDSecret(ctx, workload, genMockUser(), nil,
		&view.ProxyAuthRequest{Username: "new-user", Password: "new-password"})

	assert.Assert(t, err != nil)
	assert.ErrorContains(t, err, "github authentication is empty")
	assert.Assert(t, rotation == nil)
}

func TestRotationMovesBothReferencesToTheNewSecret(t *testing.T) {
	ctx := context.Background()
	workload := genMockWorkload("test-cluster", "test-workspace")
	user := genMockUser()
	role := genMockRole()

	v1.SetAnnotation(workload, v1.GithubSecretIdAnnotation, "old-secret-id")
	workload.Spec.Env = map[string]string{common.ProxyCredentialSecret: "old-secret-id"}

	oldSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "old-secret-id", Namespace: common.PrimusSafeNamespace},
		Data: map[string][]byte{
			GitHubToken:                []byte("tok"),
			string(view.UserNameParam): []byte("u"),
			string(view.PasswordParam): []byte("p"),
		},
	}

	fakeCtrlClient := ctrlruntimefake.NewClientBuilder().
		WithObjects(workload, user, role).
		WithScheme(scheme.Scheme).
		Build()
	h := Handler{
		Client:           fakeCtrlClient,
		clientSet:        k8sfake.NewSimpleClientset(oldSecret),
		accessController: authority.NewAccessController(fakeCtrlClient),
	}

	rotation, err := h.updateCICDSecret(ctx, workload, user,
		nil, &view.ProxyAuthRequest{Username: "u2", Password: "p2"})
	assert.NilError(t, err)
	assert.Assert(t, rotation != nil, "a changed proxy credential should rotate the secret")

	assert.Equal(t, v1.GetGithubSecretId(workload), rotation.NewSecretId)
	assert.Equal(t, workload.Spec.Env[common.ProxyCredentialSecret], rotation.NewSecretId,
		"the env must not keep naming the superseded secret")
}
