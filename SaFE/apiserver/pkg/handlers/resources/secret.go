/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonsecret "github.com/AMD-AIG-AIMA/SAFE/common/pkg/secret"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/backoff"
	jsonutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/json"
	sliceutil "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/slice"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/stringutil"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
)

// CreateSecret handles the creation of a new secret resource.
// It authorizes the request, parses the creation request, generates a secret object,
// creates it in the Kubernetes cluster, and updates associated workspace secrets.
// Returns the created secret ID on success.
func (h *Handler) CreateSecret(c *gin.Context) {
	handle(c, h.createSecret)
}

// ListSecret handles listing secret resources with filtering capabilities.
// It retrieves secrets based on query parameters, applies authorization filtering,
// and returns them in a sorted list.
func (h *Handler) ListSecret(c *gin.Context) {
	handle(c, h.listSecret)
}

// GetSecret retrieves detailed information about a specific secret.
// It authorizes the request and returns the secret's complete information.
func (h *Handler) GetSecret(c *gin.Context) {
	handle(c, h.getSecret)
}

// PatchSecret handles partial updates to a secret resource.
// It authorizes the request, parses update parameters, applies changes,
// and updates the secret along with associated cluster and workspace resources.
func (h *Handler) PatchSecret(c *gin.Context) {
	handle(c, h.patchSecret)
}

// DeleteSecret handles deletion of a secret resource.
// It authorizes the request, removes the secret from the Kubernetes cluster,
// and cleans up references in associated clusters and workspaces.
func (h *Handler) DeleteSecret(c *gin.Context) {
	handle(c, h.deleteSecret)
}

// createSecret handles the HTTP request for creating a new secret.
// It extracts the user context, parses the creation request, and delegates to createSecretImpl
// to perform the actual secret creation logic.
func (h *Handler) createSecret(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	req, err := parseCreateSecretRequest(c)
	if err != nil {
		klog.ErrorS(err, "failed to parse request")
		return nil, commonerrors.NewBadRequest(err.Error())
	}
	secret, err := h.createSecretImpl(c.Request.Context(), req, requestUser)
	if err != nil {
		return nil, err
	}
	return &view.CreateSecretResponse{
		SecretId: secret.Name,
	}, nil
}

// createSecretImpl performs the core logic for secret creation.
// It authorizes the user, generates the secret object based on request parameters,
// creates the secret in the Kubernetes cluster, and returns the created secret ID.
func (h *Handler) createSecretImpl(ctx context.Context, req *view.CreateSecretRequest, requestUser *v1.User) (*corev1.Secret, error) {
	if err := h.accessController.Authorize(authority.AccessInput{
		Context:      ctx,
		ResourceKind: authority.SecretResourceKind,
		Verb:         v1.CreateVerb,
		User:         requestUser,
		Workspaces:   req.WorkspaceIds,
	}); err != nil {
		return nil, err
	}
	// A new Secret carries no selector: the request has no annotations.
	if err := authorizeSandboxEnvSecret(requestUser, req.Name, req.WorkspaceIds, nil); err != nil {
		return nil, err
	}
	if err := refuseChannelSecret(req.Name); err != nil {
		return nil, err
	}

	secret, err := generateSecret(req, requestUser)
	if err != nil {
		klog.ErrorS(err, "failed to generate secret")
		return nil, err
	}
	if secret, err = h.clientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Create(
		ctx, secret, metav1.CreateOptions{}); err != nil {
		klog.ErrorS(err, "failed to create secret")
		return nil, err
	}
	klog.Infof("created secret %s", secret.Name)
	return secret, nil
}

// listSecret implements the secret listing logic.
// Parses query parameters, builds label selectors, retrieves secrets from the cluster,
// applies authorization filtering, sorts them, and converts to response format.
func (h *Handler) listSecret(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}

	query := &view.ListSecretRequest{}
	if err = c.ShouldBindWith(&query, binding.Query); err != nil {
		return nil, commonerrors.NewBadRequest("invalid query: " + err.Error())
	}

	// Parse labels from query parameters (format: labels[key]=value)
	labelsMap := make(map[string]string)
	for key, values := range c.Request.URL.Query() {
		if strings.HasPrefix(key, "labels[") && strings.HasSuffix(key, "]") {
			labelKey := key[7 : len(key)-1] // Extract key from "labels[key]"
			if len(values) > 0 {
				labelsMap[labelKey] = values[0]
			}
		}
	}
	if len(labelsMap) > 0 {
		query.Labels = &labelsMap
	}

	labelSelector := buildSecretLabelSelector(query)
	secretList := &corev1.SecretList{}
	if err = h.List(c.Request.Context(), secretList,
		&client.ListOptions{LabelSelector: labelSelector, Namespace: common.PrimusSafeNamespace}); err != nil {
		return nil, err
	}
	result := &view.ListSecretResponse{}
	roles := h.accessController.GetRoles(c.Request.Context(), requestUser)
	for _, item := range secretList.Items {
		if refuseChannelSecret(item.Name) != nil {
			continue
		}
		workspaceIds := commonsecret.GetSecretWorkspaces(&item)
		if query.WorkspaceId != nil {
			if *query.WorkspaceId == "" {
				if len(workspaceIds) > 0 {
					continue
				}
			} else if !sliceutil.Contains(workspaceIds, *query.WorkspaceId) {
				continue
			}
			workspaceIds = []string{*query.WorkspaceId}
		}
		if err = h.accessController.Authorize(authority.AccessInput{
			Context:      c.Request.Context(),
			Resource:     &item,
			ResourceKind: authority.SecretResourceKind,
			Verb:         v1.ListVerb,
			User:         requestUser,
			Roles:        roles,
			Workspaces:   workspaceIds,
		}); err != nil {
			continue
		}
		result.Items = append(result.Items, cvtToSecretResponseItem(&item))
	}
	sort.Slice(result.Items, func(i, j int) bool {
		return result.Items[i].SecretId < result.Items[j].SecretId
	})
	result.TotalCount = len(result.Items)
	return result, nil
}

// getSecret implements the logic for retrieving a single secret's information.
// Authorizes the request and retrieves the secret by name from the cluster.
func (h *Handler) getSecret(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	secret, err := h.getAndAuthorizeSecret(c.Request.Context(),
		c.GetString(common.Name), "", requestUser, v1.GetVerb)
	if err != nil {
		return nil, err
	}
	// Evaluation key Secrets name no owner and hold model credentials: only an unrestricted
	// system administrator may read their values.
	if isEvaluationKeySecret(secret) {
		if err = authority.RefuseLimitedCredential(c); err != nil {
			return nil, err
		}
		if err = h.accessController.AuthorizeSystemAdmin(authority.AccessInput{
			Context: c.Request.Context(), User: requestUser, UserId: c.GetString(common.UserId)}, false); err != nil {
			return nil, err
		}
	}
	return cvtToGetSecretResponse(secret), nil
}

// patchSecret implements partial update logic for a secret.
// Parses the patch request, applies specified changes, updates the secret in the cluster,
// and synchronizes changes with associated cluster and workspace resources.
func (h *Handler) patchSecret(c *gin.Context) (interface{}, error) {
	req := &view.PatchSecretRequest{}
	if _, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		klog.ErrorS(err, "failed to parse request")
		return nil, commonerrors.NewBadRequest(err.Error())
	}
	name := c.GetString(common.Name)
	secret, err := h.getAdminSecret(c.Request.Context(), name)
	if err != nil {
		return nil, err
	}
	requestUser, err := h.authSecretUpdate(c, req, secret)
	if err != nil {
		return nil, err
	}
	if err = backoff.ConflictRetry(func() error {
		var innerError error
		// Again on every attempt: a retry works on a re-read Secret whose bindings may have changed.
		if innerError = authorizeSandboxEnvSecretPatch(requestUser, secret, req); innerError != nil {
			return innerError
		}
		if innerError = applySecretPatch(secret, req); innerError != nil {
			return innerError
		}
		if innerError = h.Update(c.Request.Context(), secret); innerError == nil {
			return nil
		}
		if apierrors.IsConflict(innerError) {
			if secret, _ = h.getAdminSecret(c.Request.Context(), name); secret == nil {
				return commonerrors.NewNotFoundWithMessage(fmt.Sprintf("secret %s not found", name))
			}
		}
		return innerError
	}, defaultRetryCount, defaultRetryDelay); err != nil {
		klog.ErrorS(err, "failed to update secret", "name", name)
		return nil, err
	}
	return nil, nil
}

// authSecretUpdate validates user authorization for updating a secret.
// Checks both update permission on the secret and create permission if workspace IDs are being modified.
// It returns the user it resolved, so the caller does not resolve it again.
func (h *Handler) authSecretUpdate(c *gin.Context, req *view.PatchSecretRequest, secret *corev1.Secret) (*v1.User, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}

	roles := h.accessController.GetRoles(c.Request.Context(), requestUser)
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:      c.Request.Context(),
		Resource:     secret,
		ResourceKind: authority.SecretResourceKind,
		Verb:         v1.UpdateVerb,
		Workspaces:   commonsecret.GetSecretWorkspaces(secret),
		User:         requestUser,
		Roles:        roles,
	}); err != nil {
		return nil, redactSandboxEnvForbidden(secret.Name, requestUser, v1.UpdateVerb, err)
	}

	if req.WorkspaceIds != nil {
		currentWorkspaceIds := commonsecret.GetSecretWorkspaces(secret)
		workspaceIdsToAdd := sliceutil.Difference(*req.WorkspaceIds, currentWorkspaceIds)
		if len(workspaceIdsToAdd) > 0 {
			if err = h.accessController.Authorize(authority.AccessInput{
				Context:      c.Request.Context(),
				ResourceKind: authority.SecretResourceKind,
				Verb:         v1.CreateVerb,
				Workspaces:   workspaceIdsToAdd,
				User:         requestUser,
				Roles:        roles,
			}); err != nil {
				return nil, redactSandboxEnvForbidden(secret.Name, requestUser, v1.UpdateVerb, err)
			}
		}
	}
	return requestUser, nil
}

// applySecretPatch applies updates to a secret based on the patch request.
func applySecretPatch(secret *corev1.Secret, req *view.PatchSecretRequest) error {
	if req.Params != nil {
		reqType := v1.SecretType(v1.GetSecretType(secret))
		if err := buildSecretData(reqType, *req.Params, secret); err != nil {
			return commonerrors.NewBadRequest(err.Error())
		}
	}
	if req.WorkspaceIds != nil {
		v1.SetAnnotation(secret, v1.WorkspaceIdsAnnotation, string(jsonutils.MarshalSilently(*req.WorkspaceIds)))
	}
	return nil
}

// deleteSecret delete secret from admin plane
// It also will remove the secret from the data plane and cleans up references
// in associated clusters and workspaces.
func (h *Handler) deleteSecret(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	name := c.GetString(common.Name)
	return nil, h.deleteSecretImpl(c.Request.Context(), name, requestUser)
}

// refuseChannelSecret refuses a Secret named as a notification channel's address is: the channel handlers own those,
// reading them directly, and every other path that resolves a Secret (this API, workload references, ops jobs,
// workspace image secrets) goes through getAdminSecret, which refuses them. One made first under such a name would
// block the channel's creation. A CI/CD workload whose Secret is named after its display name cannot use a name with
// this prefix either; that is accepted.
func refuseChannelSecret(name string) error {
	if strings.HasPrefix(name, channelSecretPrefix) {
		return commonerrors.NewForbidden(fmt.Sprintf("secret %s holds a notification channel's address; manage it through "+
			"/notification-channels", name))
	}
	return nil
}

// deleteSecretImpl implements secret deletion logic.
func (h *Handler) deleteSecretImpl(ctx context.Context, name string, requestUser *v1.User) error {
	if name == commonsecret.SandboxEnvSecretName {
		return h.deleteSandboxEnvSecret(ctx, requestUser)
	}
	secret, err := h.getAdminSecret(ctx, name)
	if err != nil {
		return err
	}
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:      ctx,
		Resource:     secret,
		ResourceKind: authority.SecretResourceKind,
		Verb:         v1.DeleteVerb,
		User:         requestUser,
		Workspaces:   commonsecret.GetSecretWorkspaces(secret),
	}); err != nil {
		return err
	}
	if err = h.clientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Delete(
		ctx, name, metav1.DeleteOptions{}); err != nil {
		return client.IgnoreNotFound(err)
	}
	klog.Infof("delete secret %s", name)
	return nil
}

// deleteSandboxEnvSecret deletes the sandbox environment Secret (commonsecret.SandboxEnvSecretName).
// The delete is pinned to the version whose bindings were checked, and on a lost precondition
// the Secret is read and checked again: a retry deletes the re-read Secret, whose bindings may
// have changed. A Secret already gone on a retry was deleted concurrently, which is success.
func (h *Handler) deleteSandboxEnvSecret(ctx context.Context, requestUser *v1.User) error {
	name := commonsecret.SandboxEnvSecretName
	attempt := 0
	err := backoff.ConflictRetry(func() error {
		attempt++
		secret, innerError := h.getAdminSecret(ctx, name)
		if innerError != nil {
			if attempt > 1 && apierrors.IsNotFound(innerError) {
				return nil
			}
			return innerError
		}
		if innerError = h.accessController.Authorize(authority.AccessInput{
			Context:      ctx,
			Resource:     secret,
			ResourceKind: authority.SecretResourceKind,
			Verb:         v1.DeleteVerb,
			User:         requestUser,
			Workspaces:   commonsecret.GetSecretWorkspaces(secret),
		}); innerError != nil {
			return redactSandboxEnvForbidden(name, requestUser, v1.DeleteVerb, innerError)
		}
		if innerError = authorizeSandboxEnvSecret(requestUser, name, commonsecret.GetSecretWorkspaces(secret), secret); innerError != nil {
			return innerError
		}
		options := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{ResourceVersion: &secret.ResourceVersion}}
		return client.IgnoreNotFound(h.clientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Delete(ctx, name, options))
	}, defaultRetryCount, defaultRetryDelay)
	if err != nil {
		if apierrors.IsConflict(err) {
			return commonerrors.NewConflict(fmt.Sprintf("the secret %s kept changing while it was being deleted; "+
				"try again", name))
		}
		return err
	}
	klog.Infof("delete secret %s", name)
	return nil
}

// authorizeSandboxEnvSecret refuses a write to the Secret whose keys sandboxes receive as
// environment variables (commonsecret.SandboxEnvSecretName) unless the user is a system admin or administers
// every workspace in workspaces. Every key of that Secret reaches every sandbox of the workspaces
// it is bound to, so a member able to write it could set LD_PRELOAD or similar in a colleague's
// sandbox; the ordinary role lets any member create a Secret bound to their workspace.
// existing is the Secret as it is now (nil on create). One that carries a workspace selector, or
// a record of copies a selector made, reaches workspaces the ids list does not name, so only a
// system admin may change it.
// The refusal does not name the workspaces: the caller may have no access to some of them. They
// are logged instead.
func authorizeSandboxEnvSecret(user *v1.User, name string, workspaces []string, existing *corev1.Secret) error {
	// Reserved whether or not the chart turns the feature on, so turning it on never opens a
	// window in which an apiserver pod would let a member take the name.
	if name != commonsecret.SandboxEnvSecretName {
		return nil
	}
	// No user (an internal caller) is not an admin.
	if user != nil && user.IsSystemAdmin() {
		return nil
	}
	userName := ""
	if user != nil {
		userName = user.Name
	}
	if hasWorkspaceSelector(existing) {
		klog.InfoS("refused a change to the sandbox env secret mirrored by a workspace selector",
			"user", userName, "selector", v1.GetAnnotation(existing, v1.WorkspaceSelectorAnnotation))
		return commonerrors.NewForbidden(fmt.Sprintf("the secret %s is read by sandboxes as environment "+
			"variables and is mirrored by a workspace selector; only a system admin may change it", name))
	}
	if user != nil && len(workspaces) > 0 && commonuser.HasWorkspaceManagedRight(user, workspaces...) {
		return nil
	}
	klog.InfoS("refused a change to the sandbox env secret", "user", userName, "workspaces", workspaces)
	return commonerrors.NewForbidden(fmt.Sprintf("the secret %s is read by sandboxes as environment "+
		"variables; only a system admin or an admin of every workspace it is bound to may change it", name))
}

// redactSandboxEnvForbidden replaces the ordinary role check's 403 for the sandbox environment
// Secret (commonsecret.SandboxEnvSecretName) with one that does not name its workspaces: the name is
// known to everyone, so the ordinary message would tell any user which workspaces it is bound
// to. The role check has already logged them. Any other error, or any other name, is returned
// as it is.
func redactSandboxEnvForbidden(name string, user *v1.User, verb v1.RoleVerb, err error) error {
	if name != commonsecret.SandboxEnvSecretName || !commonerrors.IsForbidden(err) {
		return err
	}
	userName := ""
	if user != nil {
		userName = user.Name
	}
	return commonerrors.NewForbidden(fmt.Sprintf("The user(%s) is not allowed to %s the secret %s", userName, verb, name))
}

// hasWorkspaceSelector reports whether the Secret has a workspace selector (any value, even a
// blank or invalid one, which a later edit can make valid) or a record of copies one made.
func hasWorkspaceSelector(secret *corev1.Secret) bool {
	if secret == nil {
		return false
	}
	if v1.HasAnnotation(secret, v1.WorkspaceSelectorAnnotation) {
		return true
	}
	applied := strings.TrimSpace(v1.GetAnnotation(secret, v1.WorkspaceSelectorAppliedAnnotation))
	return applied != "" && applied != "[]"
}

// authorizeSandboxEnvSecretPatch applies authorizeSandboxEnvSecret to a patch, over the bindings
// before and after it: an admin of only the new workspaces must not change what the old ones
// receive, nor the other way round.
func authorizeSandboxEnvSecretPatch(user *v1.User, secret *corev1.Secret, req *view.PatchSecretRequest) error {
	workspaces := commonsecret.GetSecretWorkspaces(secret)
	if req.WorkspaceIds != nil {
		workspaces = append(workspaces, sliceutil.Difference(*req.WorkspaceIds, workspaces)...)
	}
	return authorizeSandboxEnvSecret(user, secret.Name, workspaces, secret)
}

// getAdminSecret retrieves a secret resource by name without authorization.
// Returns the secret object or an error if retrieval fails.
func (h *Handler) getAdminSecret(ctx context.Context, name string) (*corev1.Secret, error) {
	if name == "" {
		return nil, commonerrors.NewBadRequest("the secretId is empty")
	}
	if err := refuseChannelSecret(name); err != nil {
		return nil, err
	}
	secret, err := h.clientSet.CoreV1().Secrets(common.PrimusSafeNamespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		klog.ErrorS(err, "failed to get secret")
		return nil, err
	}
	return secret, err
}

// getAndAuthorizeSecret retrieves a secret by name and performs authorization check with specified verb
// If a workspace is set, validate permissions only on that workspace; otherwise, validate across all workspaces the secret belongs to.
func (h *Handler) getAndAuthorizeSecret(ctx context.Context,
	name, workspaceId string, requestUser *v1.User, verb v1.RoleVerb) (*corev1.Secret, error) {
	secret, err := h.getAdminSecret(ctx, name)
	if err != nil {
		return nil, err
	}
	if v1.GetSecretType(secret) == string(v1.SecretImage) && workspaceId != "" {
		workspace, err := h.getAdminWorkspace(ctx, workspaceId)
		if err == nil && len(workspace.Spec.ImageSecrets) > 0 {
			for _, imageSecret := range workspace.Spec.ImageSecrets {
				if imageSecret.Name == name {
					return secret, nil
				}
			}
		}
	}
	var workspaceIds []string
	if workspaceId != "" {
		workspaceIds = []string{workspaceId}
	} else {
		workspaceIds = commonsecret.GetSecretWorkspaces(secret)
	}
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:      ctx,
		Resource:     secret,
		ResourceKind: authority.SecretResourceKind,
		Verb:         verb,
		User:         requestUser,
		Workspaces:   workspaceIds,
	}); err != nil {
		return nil, redactSandboxEnvForbidden(name, requestUser, verb, err)
	}
	return secret, nil
}

// generateSecret creates a new secret object based on the creation request.
// Validates the request parameters and populates the secret metadata and data.
func generateSecret(req *view.CreateSecretRequest, requestUser *v1.User) (*corev1.Secret, error) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      req.Name,
			Namespace: common.PrimusSafeNamespace,
			Labels: map[string]string{
				v1.SecretTypeLabel: string(req.Type),
				v1.UserIdLabel:     requestUser.Name,
			},
			Annotations: map[string]string{
				v1.UserNameAnnotation: v1.GetUserName(requestUser),
			},
		},
	}
	if req.Owner != "" {
		v1.SetLabel(secret, v1.OwnerLabel, req.Owner)
	}
	if err := buildSecretData(req.Type, req.Params, secret); err != nil {
		return nil, commonerrors.NewBadRequest(err.Error())
	}
	if req.Name != "" {
		v1.SetLabel(secret, v1.DisplayNameLabel, req.Name)
	}
	if len(req.WorkspaceIds) > 0 && !req.ControlPlaneOnly {
		v1.SetAnnotation(secret, v1.WorkspaceIdsAnnotation, string(jsonutils.MarshalSilently(req.WorkspaceIds)))
	}
	for key, val := range req.Labels {
		if !strings.HasPrefix(key, v1.PrimusSafePrefix) {
			secret.Labels[key] = val
		}
	}
	controllerutil.AddFinalizer(secret, v1.SecretFinalizer)
	return secret, nil
}

// buildSecretData constructs the secret data based on the secret type and parameters.
// Handles different secret types (image, SSH) and formats the data appropriately.
func buildSecretData(reqType v1.SecretType, allParams []map[view.SecretParam]string, secret *corev1.Secret) error {
	if len(allParams) == 0 {
		return fmt.Errorf("the input params are empty")
	}
	var secretType corev1.SecretType
	data := make(map[string][]byte)

	switch reqType {
	case v1.SecretImage:
		keys := []view.SecretParam{view.PasswordParam, view.UserNameParam, view.ServerParam}
		secretType = corev1.SecretTypeDockerConfigJson
		dockerConf := view.DockerConfig{}
		dockerConf.Auths = make(map[string]view.DockerConfigItem)
		for _, params := range allParams {
			for _, key := range keys {
				if !existKey(params, key) {
					return fmt.Errorf("the %s is empty", key)
				}
			}
			password, err := decodeSecretParam(params, view.PasswordParam)
			if err != nil {
				return err
			}
			auth := stringutil.Base64Encode(fmt.Sprintf("%s:%s", params[view.UserNameParam], password))
			dockerConf.Auths[params[view.ServerParam]] = view.DockerConfigItem{
				UserName: params[view.UserNameParam],
				Password: password,
				Auth:     auth,
			}
		}
		data[view.DockerConfigJson] = jsonutils.MarshalSilently(dockerConf)
	case v1.SecretSSH:
		params := allParams[0]
		if !existKey(params, view.UserNameParam) {
			return fmt.Errorf("the %s is empty", view.UserNameParam)
		}
		secretType = corev1.SecretTypeOpaque
		data[string(view.UserNameParam)] = []byte(params[view.UserNameParam])
		if val, _ := params[view.PasswordParam]; val != "" {
			password, err := decodeSecretParam(params, view.PasswordParam)
			if err != nil {
				return err
			}
			data[string(view.PasswordParam)] = []byte(password)
		} else if existKey(params, view.PublicKeyParam) && existKey(params, view.PrivateKeyParam) {
			for param, key := range map[view.SecretParam]string{
				view.PrivateKeyParam: view.SSHAuthKey, view.PublicKeyParam: view.SSHAuthPubKey} {
				value, err := decodeSecretParam(params, param)
				if err != nil {
					return err
				}
				data[key] = []byte(value)
			}
		} else {
			return fmt.Errorf("the password or keypair is empty")
		}
	case v1.SecretGeneral:
		secretType = corev1.SecretTypeOpaque
		params := allParams[0]
		for k := range params {
			value, err := decodeSecretParam(params, k)
			if err != nil {
				return err
			}
			data[string(k)] = []byte(value)
		}
	default:
		return fmt.Errorf("the secret type %s is not supported", reqType)
	}
	secret.Data = data
	secret.Type = secretType
	return nil
}

// decodeSecretParam decodes a Base64 encoded parameter of a secret. The error names the parameter,
// not its value.
func decodeSecretParam(params map[view.SecretParam]string, key view.SecretParam) (string, error) {
	value, err := base64.StdEncoding.DecodeString(params[key])
	if err != nil {
		return "", fmt.Errorf("the %s is not Base64 encoded", key)
	}
	return string(value), nil
}

// existKey checks if a key exists in the parameters map and has a non-empty value.
func existKey(params map[view.SecretParam]string, key view.SecretParam) bool {
	val, _ := params[key]
	return val != ""
}

// buildSecretLabelSelector constructs a label selector based on query parameters.
// Used to filter secrets by type criteria.
func buildSecretLabelSelector(query *view.ListSecretRequest) labels.Selector {
	var labelSelector = labels.NewSelector()
	if query.Type != "" {
		typeList := strings.Split(query.Type, ",")
		req, _ := labels.NewRequirement(v1.SecretTypeLabel, selection.In, typeList)
		labelSelector = labelSelector.Add(*req)
	}
	if query.Labels != nil {
		for key, val := range *query.Labels {
			if !strings.HasPrefix(key, v1.PrimusSafePrefix) {
				req, _ := labels.NewRequirement(key, selection.Equals, []string{val})
				labelSelector = labelSelector.Add(*req)
			}
		}
	}
	return labelSelector
}

// cvtToSecretResponseItem converts a secret object to a response item format.
func cvtToSecretResponseItem(secret *corev1.Secret) view.SecretResponseItem {
	result := view.SecretResponseItem{
		SecretId:     secret.Name,
		SecretName:   v1.GetDisplayName(secret),
		WorkspaceIds: commonsecret.GetSecretWorkspaces(secret),
		Type:         v1.GetSecretType(secret),
		CreationTime: timeutil.FormatRFC3339(secret.CreationTimestamp.Time),
		UserId:       v1.GetUserId(secret),
		UserName:     v1.GetUserName(secret),
	}
	return result
}

// cvtToGetSecretResponse converts a secret object to a response format.
// Maps the secret data to the appropriate response structure with proper value handling.
func cvtToGetSecretResponse(secret *corev1.Secret) view.GetSecretResponse {
	result := view.GetSecretResponse{
		SecretResponseItem: cvtToSecretResponseItem(secret),
	}
	for key, val := range secret.Labels {
		if !strings.HasPrefix(key, v1.PrimusSafePrefix) {
			if len(result.Labels) == 0 {
				result.Labels = make(map[string]string)
			}
			result.Labels[key] = val
		}
	}
	switch result.Type {
	case string(v1.SecretImage):
		dockerConf := &view.DockerConfig{}
		if json.Unmarshal(secret.Data[view.DockerConfigJson], dockerConf) == nil {
			result.Params = make([]map[view.SecretParam]string, 0, len(dockerConf.Auths))
			for k, v := range dockerConf.Auths {
				params := make(map[view.SecretParam]string)
				params[view.ServerParam] = k
				params[view.UserNameParam] = v.UserName
				params[view.PasswordParam] = stringutil.Base64Encode(v.Password)
				result.Params = append(result.Params, params)
			}
		}
	case string(v1.SecretSSH):
		result.Params = make([]map[view.SecretParam]string, 0, 1)
		params := make(map[view.SecretParam]string)
		params[view.UserNameParam] = string(secret.Data[string(view.UserNameParam)])
		if pwd, ok := secret.Data[string(view.PasswordParam)]; ok && len(pwd) > 0 {
			params[view.PasswordParam] = stringutil.Base64Encode(string(pwd))
		} else {
			if auth := secret.Data[view.SSHAuthKey]; len(auth) > 0 {
				params[view.PrivateKeyParam] = stringutil.Base64Encode(string(auth))
			}
			if authPub := secret.Data[view.SSHAuthPubKey]; len(authPub) > 0 {
				params[view.PublicKeyParam] = stringutil.Base64Encode(string(authPub))
			}
		}
		result.Params = append(result.Params, params)
	case string(v1.SecretGeneral):
		result.Params = make([]map[view.SecretParam]string, 0, len(secret.Data))
		params := make(map[view.SecretParam]string)
		for k, v := range secret.Data {
			params[view.SecretParam(k)] = stringutil.Base64Encode(string(v))
		}
		result.Params = append(result.Params, params)
	}
	return result
}

// parseCreateSecretRequest parses and validates the request for creating a secret.
// It ensures required fields like name, type, and inputs are provided.
func parseCreateSecretRequest(c *gin.Context) (*view.CreateSecretRequest, error) {
	req := &view.CreateSecretRequest{}
	_, err := apiutils.ParseRequestBody(c.Request, req)
	if err != nil {
		return nil, commonerrors.NewBadRequest(err.Error())
	}
	if req.Name == "" || req.Type == "" || len(req.Params) == 0 {
		return nil, commonerrors.NewBadRequest("the name, type and params of request are required")
	}
	return req, nil
}
