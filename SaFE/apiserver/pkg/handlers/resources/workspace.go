/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"context"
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
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/kustomize/kyaml/sliceutil"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonnodes "github.com/AMD-AIG-AIMA/SAFE/common/pkg/nodes"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/quantity"
	commonsecret "github.com/AMD-AIG-AIMA/SAFE/common/pkg/secret"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	commonworkload "github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/backoff"
	jsonutils "github.com/AMD-AIG-AIMA/SAFE/utils/pkg/json"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/sets"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/stringutil"
	"github.com/AMD-AIG-AIMA/SAFE/utils/pkg/timeutil"
)

// CreateWorkspace handles the creation of a new workspace resource.
// It authorizes the request, parses the creation request, generates a workspace object,
// and creates it in the system. Returns the created workspace ID on success.
func (h *Handler) CreateWorkspace(c *gin.Context) {
	handle(c, h.createWorkspace)
}

// ListWorkspace handles listing workspace resources with filtering capabilities.
// It retrieves workspaces based on query parameters, applies authorization filtering,
// and returns them in a sorted list with detailed information.
func (h *Handler) ListWorkspace(c *gin.Context) {
	handle(c, h.listWorkspace)
}

// GetWorkspace retrieves detailed information about a specific workspace.
// It authorizes the request and returns comprehensive workspace details
// including resource quotas and manager information.
func (h *Handler) GetWorkspace(c *gin.Context) {
	handle(c, h.getWorkspace)
}

// DeleteWorkspace handles deletion of a workspace resource.
// It authorizes the request and removes the specified workspace from the system.
func (h *Handler) DeleteWorkspace(c *gin.Context) {
	handle(c, h.deleteWorkspace)
}

// PatchWorkspace handles partial updates to a workspace resource.
// It authorizes the request, parses update parameters, and applies changes
// to the specified workspace.
func (h *Handler) PatchWorkspace(c *gin.Context) {
	handle(c, h.patchWorkspace)
}

// ProcessWorkspaceNodes handles adding or removing nodes from a workspace.
// It parses the node processing request and updates the workspace with the specified nodes and action.
func (h *Handler) ProcessWorkspaceNodes(c *gin.Context) {
	handle(c, h.processWorkspaceNodes)
}

// createWorkspace implements the workspace creation logic.
// Parses the request, generates a workspace object with specified parameters,
// and persists it in the system.
func (h *Handler) createWorkspace(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:      c.Request.Context(),
		ResourceKind: v1.WorkspaceKind,
		Verb:         v1.CreateVerb,
		User:         requestUser,
	}); err != nil {
		return nil, err
	}

	req := &view.CreateWorkspaceRequest{}
	body, err := apiutils.ParseRequestBody(c.Request, req)
	if err != nil {
		klog.ErrorS(err, "failed to parse request", string(body))
		return nil, err
	}
	if err = refuseDelegatedTeamsChange(c, len(req.Teams) > 0 || req.AccessPolicy != ""); err != nil {
		return nil, err
	}
	workspace, err := h.generateWorkspace(c.Request.Context(), requestUser, req)
	if err != nil {
		return nil, err
	}
	err = h.Create(c.Request.Context(), workspace)
	if err != nil {
		klog.ErrorS(err, "failed to create", "workspace", req.Name)
		return nil, err
	}
	klog.Infof("create workspace, name: %s", workspace.Name)
	return &view.CreateWorkspaceResponse{
		WorkspaceId: workspace.Name,
	}, nil
}

// listWorkspace implements the workspace listing logic.
// Parses query parameters, builds label selectors, retrieves matching workspaces,
// applies authorization filtering, sorts them, and converts to response format.
func (h *Handler) listWorkspace(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}

	query, err := parseListWorkspaceQuery(c)
	if err != nil {
		klog.ErrorS(err, "failed to parse query")
		return nil, err
	}
	labelSelector, err := buildListWorkspaceSelector(query)
	if err != nil {
		return nil, err
	}
	ctx := c.Request.Context()
	workspaceItems, err := h.listAdminWorkspaces(ctx, labelSelector)
	if err != nil {
		return nil, err
	}
	roles := h.accessController.GetRoles(ctx, requestUser)
	result := &view.ListWorkspaceResponse{}
	for _, w := range workspaceItems {
		if err = h.accessController.Authorize(authority.AccessInput{
			Context:    ctx,
			Resource:   &w,
			Verb:       v1.ListVerb,
			Workspaces: []string{w.Name},
			User:       requestUser,
			Roles:      roles,
		}); err != nil {
			continue
		}
		item := h.cvtToWorkspaceResponseItem(ctx, &w)
		result.Items = append(result.Items, item)
	}
	result.TotalCount = len(result.Items)
	return result, nil
}

// listAdminWorkspaces lists workspaces with the given label selector and sorts them by name.
func (h *Handler) listAdminWorkspaces(ctx context.Context, labelSelector labels.Selector) ([]v1.Workspace, error) {
	workspaceList := &v1.WorkspaceList{}
	if err := h.List(ctx, workspaceList, &client.ListOptions{LabelSelector: labelSelector}); err != nil {
		return nil, err
	}
	if len(workspaceList.Items) > 1 {
		sort.Slice(workspaceList.Items, func(i, j int) bool {
			return workspaceList.Items[i].Name < workspaceList.Items[j].Name
		})
	}
	return workspaceList.Items, nil
}

// getWorkspace implements the logic for retrieving a single workspace's detailed information.
// Authorizes access to the workspace and returns comprehensive workspace details
// including resource quotas and configuration.
func (h *Handler) getWorkspace(c *gin.Context) (interface{}, error) {
	ctx := c.Request.Context()
	workspace, err := h.getAdminWorkspace(ctx, c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:    ctx,
		Resource:   workspace,
		Verb:       v1.GetVerb,
		Workspaces: []string{workspace.Name},
		UserId:     c.GetString(common.UserId),
	}); err != nil {
		return nil, err
	}

	result, err := h.cvtToGetWorkspaceResponse(ctx, workspace)
	if err != nil {
		return nil, err
	}
	return result, nil
}

// deleteWorkspace implements workspace deletion logic.
// Authorizes the request and removes the specified workspace from the system.
func (h *Handler) deleteWorkspace(c *gin.Context) (interface{}, error) {
	ctx := c.Request.Context()
	workspace, err := h.getAdminWorkspace(ctx, c.GetString(common.Name))
	if err != nil {
		return nil, err
	}
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:    ctx,
		Resource:   workspace,
		Verb:       v1.DeleteVerb,
		Workspaces: []string{workspace.Name},
		UserId:     c.GetString(common.UserId),
	}); err != nil {
		return nil, err
	}
	if err = h.Delete(ctx, workspace); err != nil {
		klog.ErrorS(err, "failed to delete workspace")
		return nil, err
	}
	klog.Infof("delete workspace %s", workspace.Name)
	return nil, nil
}

// patchWorkspace implements partial update logic for a workspace.
// Parses the patch request and applies specified changes to the workspace.
func (h *Handler) patchWorkspace(c *gin.Context) (interface{}, error) {
	requestUser, err := h.getAndSetUsername(c)
	if err != nil {
		return nil, err
	}

	ctx := c.Request.Context()
	name := c.GetString(common.Name)
	workspace, err := h.getAdminWorkspace(ctx, name)
	if err != nil {
		return nil, err
	}
	if err = h.accessController.Authorize(authority.AccessInput{
		Context:    ctx,
		Resource:   workspace,
		Verb:       v1.UpdateVerb,
		Workspaces: []string{workspace.Name},
		User:       requestUser,
	}); err != nil {
		return nil, err
	}

	req := &view.PatchWorkspaceRequest{}
	body, err := apiutils.ParseRequestBody(c.Request, req)
	if err != nil {
		klog.ErrorS(err, "failed to parse request", "body", string(body))
		return nil, err
	}
	if err = refuseDelegatedTeamsChange(c, req.Teams != nil || req.AccessPolicy != nil); err != nil {
		return nil, err
	}
	policyAudit := workspacePolicyAuditEntry(workspace, req)
	policyChanges, err := h.planWorkspacePolicy(ctx, workspace, requestUser, req)
	if err != nil {
		return nil, err
	}
	if len(policyChanges) == 0 && req.LowUtilization == nil && req.IdleTime == nil {
		policyAudit = nil
	}

	if err = backoff.ConflictRetry(func() error {
		var innerError error
		if innerError = h.applyWorkspacePatch(ctx, workspace, requestUser, req); innerError != nil {
			return innerError
		}
		if innerError = h.Update(ctx, workspace); innerError == nil {
			return nil
		} else {
			if apierrors.IsConflict(innerError) {
				if workspace, _ = h.getAdminWorkspace(ctx, name); workspace == nil {
					return commonerrors.NewNotFoundWithMessage(fmt.Sprintf("The workspace %s is not found", name))
				}
			}
			return innerError
		}
	}, defaultRetryCount, defaultRetryDelay); err != nil {
		klog.ErrorS(err, "failed to update workspace", "name", workspace.Name)
		return nil, err
	}
	if len(policyChanges) > 0 {
		if err = h.applyScopeChanges(ctx, workspace.Name, policyChanges); err != nil {
			klog.ErrorS(err, "failed to write the workspace policy changes", "name", workspace.Name)
			return nil, err
		}
	}
	klog.Infof("update workspace, name: %s, request: %s",
		workspace.Name, string(jsonutils.MarshalSilently(*req)))
	if policyAudit != nil {
		h.recordPolicyAudit(c, *policyAudit)
	}
	return nil, nil
}

// workspacePolicyAuditEntry describes the lowUtilization and idleTime fields of a workspace patch,
// or returns nil when the patch sets neither.
func workspacePolicyAuditEntry(workspace *v1.Workspace, req *view.PatchWorkspaceRequest) *policyAuditEntry {
	if req.LowUtilization == nil && req.IdleTime == nil {
		return nil
	}
	type fields struct {
		LowUtilization map[v1.WorkspaceScope]v1.LowUtilizationPolicy `json:"lowUtilization,omitempty"`
		IdleTime       map[v1.WorkspaceScope]string                  `json:"idleTime,omitempty"`
	}
	before, after := fields{}, fields{}
	if req.LowUtilization != nil {
		before.LowUtilization, after.LowUtilization = workspace.Spec.LowUtilization, *req.LowUtilization
	}
	if req.IdleTime != nil {
		before.IdleTime, after.IdleTime = workspace.Spec.IdleTime, *req.IdleTime
	}
	return &policyAuditEntry{action: auditUpdateWorkspacePolicy, kind: auditKindWorkspace, name: workspace.Name,
		cluster: workspace.Spec.Cluster, workspace: workspace.Name, before: before, after: after}
}

// applyWorkspacePatch applies updates to a workspace based on the patch request.
// Handles changes to description, flavor, replica count, queue policy, scopes,
// volumes, preemption settings, managers, default status, and image secrets.
func (h *Handler) applyWorkspacePatch(ctx context.Context,
	workspace *v1.Workspace, requestUser *v1.User, req *view.PatchWorkspaceRequest) error {
	if req.Description != nil {
		v1.SetAnnotation(workspace, v1.DescriptionAnnotation, *req.Description)
	}
	if req.FlavorId != nil {
		workspace.Spec.NodeFlavor = *req.FlavorId
	}
	if req.Replica != nil && !v1.IsExternalWorkspace(workspace) {
		workspace.Spec.Replica = *req.Replica
	}
	if v1.IsExternalWorkspace(workspace) {
		workspace.Spec.Replica = 0
	}
	if req.QueuePolicy != nil {
		workspace.Spec.QueuePolicy = *req.QueuePolicy
	}
	if req.Scopes != nil {
		workspace.Spec.Scopes = *req.Scopes
	}
	if req.Volumes != nil {
		workspace.Spec.Volumes = *req.Volumes
	}
	if req.EnablePreempt != nil {
		workspace.Spec.EnablePreempt = *req.EnablePreempt
	}
	if req.Managers != nil {
		workspace.Spec.Managers = *req.Managers
	}
	if req.IsDefault != nil {
		workspace.Spec.IsDefault = *req.IsDefault
	}
	if req.ImageSecretIds != nil {
		if err := h.updateWorkspaceImageSecrets(ctx, workspace, requestUser, *req.ImageSecretIds); err != nil {
			return err
		}
	}
	if req.IdleTime != nil {
		workspace.Spec.IdleTime = *req.IdleTime
	}
	if req.LowUtilization != nil {
		workspace.Spec.LowUtilization = *req.LowUtilization
	}
	return h.applyWorkspaceTeamsPatch(ctx, workspace, requestUser, req)
}

// applyWorkspaceTeamsPatch validates and applies the teams and accessPolicy fields of a patch. A
// change to a manager binding, and any change to the access policy, needs a system administrator.
func (h *Handler) applyWorkspaceTeamsPatch(ctx context.Context,
	workspace *v1.Workspace, requestUser *v1.User, req *view.PatchWorkspaceRequest) error {
	if req.Teams != nil {
		if err := validateWorkspaceTeams(*req.Teams); err != nil {
			return err
		}
	}
	if req.AccessPolicy != nil {
		if err := validateAccessPolicy(*req.AccessPolicy); err != nil {
			return err
		}
	}
	if req.Teams != nil {
		if err := h.authorizeTeamsChange(ctx, requestUser, workspace.Spec.Teams, *req.Teams); err != nil {
			return err
		}
		workspace.Spec.Teams = *req.Teams
	}
	if req.AccessPolicy != nil {
		if effectiveAccessPolicy(*req.AccessPolicy) != effectiveAccessPolicy(workspace.Spec.AccessPolicy) {
			if err := h.accessController.AuthorizeSystemAdmin(
				authority.AccessInput{Context: ctx, User: requestUser}, false); err != nil {
				return err
			}
			if effectiveAccessPolicy(*req.AccessPolicy) == v1.WorkspaceAccessApproval {
				if err := h.requireReachableApprover(ctx, workspace); err != nil {
					return err
				}
			}
		}
		workspace.Spec.AccessPolicy = *req.AccessPolicy
	}
	return nil
}

// effectiveAccessPolicy returns the policy, closed when it is not set.
func effectiveAccessPolicy(policy v1.WorkspaceAccessPolicy) v1.WorkspaceAccessPolicy {
	if policy == "" {
		return v1.WorkspaceAccessClosed
	}
	return policy
}

// updateWorkspaceImageSecrets updates the image secrets associated with a workspace.
// It validates each secret ID, ensures the secret type is correct,
// updates the secret's workspace annotations if needed, and sets the image secrets in the workspace spec.
// Additionally, when a secret is bound to a workspace, the secret will be copied into the
// workspace’s Kubernetes namespace so workloads in that workspace can use it for image pulls.
func (h *Handler) updateWorkspaceImageSecrets(ctx context.Context,
	workspace *v1.Workspace, requestUser *v1.User, secretIds []string) error {
	uniqueSecretIds := sets.NewSet()
	targetSecrets := make([]*corev1.Secret, 0, len(secretIds))
	for _, id := range secretIds {
		secret, err := h.getAdminSecret(ctx, id)
		if err != nil {
			return err
		}
		if v1.GetSecretType(secret) != string(v1.SecretImage) {
			return commonerrors.NewBadRequest("the secret type is not image")
		}
		if uniqueSecretIds.Has(id) {
			continue
		}
		uniqueSecretIds.Insert(id)
		targetSecrets = append(targetSecrets, secret)
	}

	imageSecrets := make([]corev1.ObjectReference, 0, len(targetSecrets))
	for _, secret := range targetSecrets {
		if err := h.bindSecretToWorkspace(ctx, secret, workspace.Name, requestUser); err != nil {
			return err
		}
		imageSecrets = append(imageSecrets, *commonutils.GenObjectReference(secret.TypeMeta, secret.ObjectMeta))
	}
	workspace.Spec.ImageSecrets = imageSecrets
	return nil
}

// bindSecretToWorkspace adds workspaceId to the Secret's workspace ids, if it is not there yet.
// The ids are changed on a copy, and the Secret only once the write succeeded, so a failed write
// never leaves it saying it is bound. On a conflict the Secret is read again, whatever its name,
// and the retry works on the stored bindings: one added meanwhile is kept. The sandbox
// environment Secret (commonsecret.SandboxEnvSecretName) is also patched only at the version
// whose bindings were checked, and checked again on each retry, as patchSecret does, so a
// binding added meanwhile is not let through unchecked. Other Secrets are patched without a
// version, as before. A binding that keeps conflicting is a 409 that says to try again.
func (h *Handler) bindSecretToWorkspace(ctx context.Context,
	secret *corev1.Secret, workspaceId string, requestUser *v1.User) error {
	reserved := secret.Name == commonsecret.SandboxEnvSecretName
	err := backoff.ConflictRetry(func() error {
		workspaceIds := commonsecret.GetSecretWorkspaces(secret)
		if sliceutil.Contains(workspaceIds, workspaceId) {
			return nil
		}
		workspaceIds = append(workspaceIds, workspaceId)
		if err := authorizeSandboxEnvSecret(requestUser, secret.Name, workspaceIds, secret); err != nil {
			return err
		}
		patch := client.MergeFrom(secret.DeepCopy())
		if reserved {
			patch = client.MergeFromWithOptions(secret.DeepCopy(), client.MergeFromWithOptimisticLock{})
		}
		bound := secret.DeepCopy()
		v1.SetAnnotation(bound, v1.WorkspaceIdsAnnotation, string(jsonutils.MarshalSilently(workspaceIds)))
		err := h.Patch(ctx, bound, patch)
		if err == nil {
			*secret = *bound
			return nil
		}
		if apierrors.IsConflict(err) {
			reread, getErr := h.getAdminSecret(ctx, secret.Name)
			if getErr != nil {
				return getErr
			}
			*secret = *reread
		}
		return fmt.Errorf("failed to update workspace annotation for secret %s: %w", secret.Name, err)
	}, defaultRetryCount, defaultRetryDelay)
	if apierrors.IsConflict(err) {
		return commonerrors.NewConflict(fmt.Sprintf("the secret %s kept changing while it was being bound to "+
			"workspace %s; try again", secret.Name, workspaceId))
	}
	return err
}

// getAdminWorkspace retrieves a workspace resource by ID from the system.
// Returns an error if the workspace doesn't exist or the ID is empty.
func (h *Handler) getAdminWorkspace(ctx context.Context, workspaceId string) (*v1.Workspace, error) {
	if workspaceId == "" {
		return nil, commonerrors.NewBadRequest("the workspaceID is empty")
	}
	workspace := &v1.Workspace{}
	err := h.Get(ctx, client.ObjectKey{Name: workspaceId}, workspace)
	if err != nil {
		klog.ErrorS(err, "failed to get admin workspace")
		return nil, err
	}
	return workspace.DeepCopy(), nil
}

// processWorkspaceNodes handles the processing of nodes for a workspace.
// Parses the request and updates the workspace with the specified node action.
func (h *Handler) processWorkspaceNodes(c *gin.Context) (interface{}, error) {
	req, err := parseProcessNodesRequest(c, v1.NodeActionAdd, v1.NodeActionRemove, v1.NodeActionMigrate)
	if err != nil {
		return nil, err
	}
	action := req.Action
	if req.Action == v1.NodeActionMigrate {
		// The source first, before anything is read about the target. A migration changes two
		// workspaces, and only the source is named in the route, so the target needs a check
		// of its own -- but making that check first means fetching a workspace on behalf of
		// someone who may have no business here at all, and answering 404 for a name that
		// does not exist and 403 for one that does. That difference is a list of every
		// workspace, handed out to a caller with no rights to any of them.
		source, err := h.getAdminWorkspace(c.Request.Context(), c.GetString(common.Name))
		if err != nil {
			return nil, err
		}
		if err = h.authorizeWorkspaceUpdate(c, source); err != nil {
			return nil, err
		}
		// The real object, not a stand-in carrying only the name. Authorization reads the
		// kind off the resource and the owner out of its labels, and a synthesized workspace
		// has neither: rules scoped to workspaces stop matching, and the target's own owner
		// is refused permission to be migrated into.
		target, err := h.getAdminWorkspace(c.Request.Context(), req.TargetWorkspaceId)
		if err != nil {
			return nil, err
		}
		if err = h.authorizeWorkspaceUpdate(c, target); err != nil {
			return nil, err
		}
		action = v1.BuildMigrateAction(req.TargetWorkspaceId)
	}
	return nil, h.updateWorkspaceNodesAction(c, c.GetString(common.Name), action, req.NodeIds, req.Force)
}

// authorizeWorkspaceUpdate asks whether this caller may change the given workspace.
//
// Shaped exactly like the check updateWorkspaceNodesAction makes, ResourceKind left unset and
// all. Naming the kind here would let rules scoped to workspaces match where they do not
// today, so a migration would be admitted for callers a removal of the same node is refused
// for. Making the two agree by widening the other one is a change to who may do what, and
// belongs on its own rather than inside a feature.
func (h *Handler) authorizeWorkspaceUpdate(c *gin.Context, workspace *v1.Workspace) error {
	return h.accessController.Authorize(authority.AccessInput{
		Context:    c.Request.Context(),
		Resource:   workspace,
		Verb:       v1.UpdateVerb,
		Workspaces: []string{workspace.Name},
		UserId:     c.GetString(common.UserId),
	})
}

// updateWorkspaceNodesAction converts requested nodes and action into a node action
// to update the workspace
func (h *Handler) updateWorkspaceNodesAction(c *gin.Context, workspaceId, action string, nodeIds []string, force bool) error {
	nodeAction := commonnodes.BuildAction(action, nodeIds...)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		workspace := &v1.Workspace{}
		if err := h.Get(c.Request.Context(), client.ObjectKey{Name: workspaceId}, workspace); err != nil {
			return err
		}
		if err := h.accessController.Authorize(authority.AccessInput{
			Context:    c.Request.Context(),
			Resource:   workspace,
			Verb:       v1.UpdateVerb,
			Workspaces: []string{workspaceId},
			UserId:     c.GetString(common.UserId),
		}); err != nil {
			return err
		}
		// Deliberately not locked. This handler reads through the manager's cache, so the
		// resourceVersion a lock would pin is whatever the cache last saw -- routinely behind
		// after any write to this workspace, which includes the controller clearing this very
		// annotation. Every attempt would then be refused, and the retry above cannot recover
		// because it re-reads the same cache: a request that used to succeed comes back 409.
		//
		// What stops a second request landing on top of one in flight is the admission check,
		// which judges against the object as it really is rather than as this read saw it.
		// Locking here would need an uncached read to be worth anything, and the guard it
		// would add is one that already exists.
		patch := client.MergeFrom(workspace.DeepCopy())
		v1.SetAnnotation(workspace, v1.WorkspaceNodesAction, nodeAction)
		if force {
			v1.SetAnnotation(workspace, v1.WorkspaceForcedAction, v1.TrueStr)
		}
		if err := h.Patch(c.Request.Context(), workspace, patch); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	return nil
}

// getWorkspaceDisplayName retrieves the display name of a workspace by ID.
func (h *Handler) getWorkspaceDisplayName(ctx context.Context, workspaceId string) (string, error) {
	workspace := &v1.Workspace{}
	if err := h.Get(ctx, client.ObjectKey{Name: workspaceId}, workspace); err != nil {
		return "", err
	}
	return v1.GetDisplayName(workspace), nil
}

// removeWorkspaceManager removes a user from the workspace's manager list.
// If the user is not in the manager list, no change is made.
func (h *Handler) removeWorkspaceManager(ctx context.Context, workspaceId, userId string) error {
	workspace, err := h.getAdminWorkspace(ctx, workspaceId)
	if err != nil {
		return err
	}
	newManagers := sliceutil.Remove(workspace.Spec.Managers, userId)
	if len(newManagers) == len(workspace.Spec.Managers) {
		return nil
	}

	patch := client.MergeFrom(workspace.DeepCopy())
	workspace.Spec.Managers = newManagers
	if err = h.Patch(ctx, workspace, patch); err != nil {
		return err
	}
	return nil
}

// generateWorkspace creates a new workspace object based on the creation request.
// Validates the request parameters and populates the workspace specification.
func (h *Handler) generateWorkspace(ctx context.Context,
	requestUser *v1.User, req *view.CreateWorkspaceRequest) (*v1.Workspace, error) {
	workspace := &v1.Workspace{
		ObjectMeta: metav1.ObjectMeta{
			Name: stringutil.NormalizeName(req.ClusterId + "-" + req.Name),
			Labels: map[string]string{
				v1.DisplayNameLabel: req.Name,
				v1.UserIdLabel:      requestUser.Name,
			},
			Annotations: map[string]string{
				v1.UserNameAnnotation:    v1.GetUserName(requestUser),
				v1.DescriptionAnnotation: req.Description,
			},
		},
		Spec: v1.WorkspaceSpec{
			Cluster:        req.ClusterId,
			NodeFlavor:     req.FlavorId,
			Replica:        req.Replica,
			QueuePolicy:    v1.WorkspaceQueuePolicy(strings.ToLower(req.QueuePolicy)),
			Volumes:        req.Volumes,
			Scopes:         req.Scopes,
			EnablePreempt:  req.EnablePreempt,
			IsDefault:      req.IsDefault,
			IdleTime:       req.IdleTime,
			LowUtilization: req.LowUtilization,
		},
	}
	if len(workspace.Spec.Scopes) == 0 {
		workspace.Spec.Scopes = []v1.WorkspaceScope{v1.TrainScope, v1.InferScope, v1.AuthoringScope}
	}
	// Reserved primus-safe.* labels are stripped for normal users. System admins may set
	// any label, but keys already stamped above (for example user.id) are not overwritten.
	allowReservedLabels := requestUser != nil && requestUser.IsSystemAdmin()
	// External stamps the same reserved workspace.external label as Labels would. Only
	// system admins may set it; non-admins cannot bypass the gate via the bool field.
	if req.External && allowReservedLabels {
		v1.SetLabel(workspace, v1.WorkspaceExternalLabel, v1.TrueStr)
		workspace.Spec.Replica = 0
	}
	for key, val := range req.Labels {
		if !allowReservedLabels && strings.HasPrefix(key, v1.PrimusSafePrefix) {
			continue
		}
		if _, exists := workspace.Labels[key]; exists {
			continue
		}
		workspace.Labels[key] = val
	}
	// Keep Spec.Replica at 0 when the workspace is external, including when an admin
	// stamped the label through Labels rather than the External field.
	if v1.IsExternalWorkspace(workspace) {
		workspace.Spec.Replica = 0
	}
	if err := h.applyCreateTeams(ctx, workspace, requestUser, req); err != nil {
		return nil, err
	}
	err := h.updateWorkspaceImageSecrets(ctx, workspace, requestUser, req.ImageSecretIds)
	if err != nil {
		return nil, err
	}
	return workspace, nil
}

// applyCreateTeams validates the teams and accessPolicy of a create request and sets them on the new
// workspace. It applies the rules of the patch: a manager binding and an access policy other than
// closed need a system administrator.
func (h *Handler) applyCreateTeams(ctx context.Context,
	workspace *v1.Workspace, requestUser *v1.User, req *view.CreateWorkspaceRequest) error {
	if len(req.Teams) == 0 && req.AccessPolicy == "" {
		return nil
	}
	patch := &view.PatchWorkspaceRequest{}
	if len(req.Teams) > 0 {
		patch.Teams = &req.Teams
	}
	if req.AccessPolicy != "" {
		patch.AccessPolicy = &req.AccessPolicy
	}
	return h.applyWorkspaceTeamsPatch(ctx, workspace, requestUser, patch)
}

// parseListWorkspaceQuery parses and validates the query parameters for workspace listing.
func parseListWorkspaceQuery(c *gin.Context) (*view.ListWorkspaceRequest, error) {
	query := &view.ListWorkspaceRequest{}
	if err := c.ShouldBindWith(&query, binding.Query); err != nil {
		return nil, commonerrors.NewBadRequest("invalid query: " + err.Error())
	}
	return query, nil
}

// buildListWorkspaceSelector constructs a label selector based on workspace list query parameters.
// Used to filter workspaces by cluster ID criteria.
func buildListWorkspaceSelector(query *view.ListWorkspaceRequest) (labels.Selector, error) {
	var labelSelector = labels.NewSelector()
	if query.ClusterId != "" {
		req, _ := labels.NewRequirement(v1.ClusterIdLabel, selection.Equals, []string{query.ClusterId})
		labelSelector = labelSelector.Add(*req)
	}
	return labelSelector, nil
}

// cvtToWorkspaceResponseItem converts a workspace object to a response item format.
// Includes basic workspace information like ID, name, cluster, flavor, and status.
func (h *Handler) cvtToWorkspaceResponseItem(ctx context.Context, w *v1.Workspace) view.WorkspaceResponseItem {
	result := view.WorkspaceResponseItem{
		WorkspaceId:       w.Name,
		WorkspaceName:     v1.GetDisplayName(w),
		ClusterId:         w.Spec.Cluster,
		FlavorId:          w.Spec.NodeFlavor,
		UserId:            v1.GetUserId(w),
		TargetNodeCount:   w.Spec.Replica,
		CurrentNodeCount:  w.CurrentReplica(),
		AbnormalNodeCount: w.Status.AbnormalReplica,
		Phase:             string(w.Status.Phase),
		CreationTime:      timeutil.FormatRFC3339(w.CreationTimestamp.Time),
		Description:       v1.GetDescription(w),
		QueuePolicy:       w.Spec.QueuePolicy,
		Scopes:            w.Spec.Scopes,
		Volumes:           w.Spec.Volumes,
		EnablePreempt:     w.Spec.EnablePreempt,
		IsDefault:         w.Spec.IsDefault,
		IdleTime:          w.Spec.IdleTime,
		LowUtilization:    w.Spec.LowUtilization,
		GpuProduct:        v1.GetAnnotation(w, v1.GpuProductAnnotation),
		External:          v1.IsExternalWorkspace(w),
		Teams:             w.Spec.Teams,
		AccessPolicy:      w.Spec.AccessPolicy,
	}
	if result.External {
		h.setExternalNodeCounts(ctx, w, &result)
	}
	for _, m := range w.Spec.Managers {
		user, err := h.getAdminUser(ctx, m)
		if err == nil {
			result.Managers = append(result.Managers, view.UserEntity{
				Id: m, Name: v1.GetUserName(user),
			})
		}
	}
	return result
}

// cvtToGetWorkspaceResponse converts a workspace object to a detailed response format.
// Includes comprehensive workspace information with resource quotas and secret IDs.
func (h *Handler) cvtToGetWorkspaceResponse(ctx context.Context, workspace *v1.Workspace) (*view.GetWorkspaceResponse, error) {
	result := &view.GetWorkspaceResponse{
		WorkspaceResponseItem: h.cvtToWorkspaceResponseItem(ctx, workspace),
		TotalQuota:            cvtToResourceList(workspace.Status.TotalResources),
		AbnormalQuota:         cvtToResourceList(workspace.Status.AbnormalResources),
	}

	var usedQuota corev1.ResourceList
	var usedNodeCount int
	if sourceWorkloadId := v1.GetSourceWorkloadId(workspace); sourceWorkloadId != "" {
		sourceWorkload, err := h.getAdminWorkload(ctx, sourceWorkloadId)
		if err == nil && !sourceWorkload.IsEnd() {
			usedQuota, err = commonworkload.GetTotalResourceList(sourceWorkload)
			if err != nil {
				return nil, err
			}
			usedNodeCount = commonworkload.GetInUseNodeCount(sourceWorkload)
		}
	}
	if usedNodeCount == 0 {
		var err error
		usedQuota, usedNodeCount, err = h.getWorkspaceUsedQuota(ctx, workspace)
		if err != nil {
			return nil, err
		}
	}
	result.UsedQuota = cvtToResourceList(usedQuota)
	result.UsedNodeCount = usedNodeCount
	// Available quota is summed from each node's non-negative available
	// resources (allocatable minus system reserve minus in-use) instead of
	// subtracting the aggregate used from the aggregate available. Clamping per
	// node keeps an over-committed node from contributing a negative value that
	// would cancel spare capacity on other nodes, and matches the GetNode /
	// ListNode per-node available so the two views stay consistent.
	availQuota, err := h.getWorkspaceAvailQuota(ctx, workspace)
	if err != nil {
		return nil, err
	}
	if held, ok := h.externalPoolHeld(ctx, workspace); ok {
		availQuota = availAfterPoolHeld(workspace.Status.TotalResources, held, availQuota)
		result.PoolUsedQuota = cvtToResourceList(held)
	}
	result.AvailQuota = cvtToResourceList(availQuota)
	for _, s := range workspace.Spec.ImageSecrets {
		result.ImageSecretIds = append(result.ImageSecretIds, s.Name)
	}
	return result, nil
}

// getWorkspaceUsedQuota calculates the quota that has been used by the workspace.
// Aggregates resource usage from running workloads in the workspace. The number of associated nodes are also returned.
// In an external workspace a dispatched workload that is not running yet counts its whole request, and a running
// one counts every Pod, on available nodes or not.
func (h *Handler) getWorkspaceUsedQuota(ctx context.Context, workspace *v1.Workspace) (corev1.ResourceList, int, error) {
	filterNode := func(nodeName string) bool {
		n, err := h.getAdminNode(ctx, nodeName)
		if err != nil {
			return true
		}
		if n.GetSpecWorkspace() != workspace.Name {
			return true
		}
		return !n.IsAvailable(false)
	}

	workspaceNames := []string{workspace.Name}
	workloads, err := h.getRunningWorkloads(ctx, workspace.Spec.Cluster, workspaceNames)
	if err != nil || len(workloads) == 0 {
		return nil, 0, err
	}
	var usedQuota corev1.ResourceList
	nodeSet := sets.NewSet()
	external := v1.IsExternalWorkspace(workspace)
	for _, w := range workloads {
		totalResource, availableResource, availableNodes, err := commonworkload.GetWorkloadResourceUsage(w, filterNode)
		if err != nil {
			return nil, 0, err
		}
		if external {
			if availableResource, err = externalWorkloadCharge(w, totalResource); err != nil {
				return nil, 0, err
			}
		}
		if availableResource != nil {
			usedQuota = quantity.AddResource(usedQuota, availableResource)
			for _, n := range availableNodes {
				nodeSet.Insert(n)
			}
		}
	}
	return usedQuota, len(nodeSet), nil
}

// externalWorkloadCharge returns what a dispatched workload charges the budget of an external workspace: its
// whole request until it runs, and active from then on. Active is the resources of its Pods that have not
// terminated, on any node or on none yet.
func externalWorkloadCharge(w *v1.Workload, active corev1.ResourceList) (corev1.ResourceList, error) {
	if !w.IsRunning() {
		return commonworkload.GetTotalResourceList(w)
	}
	return active, nil
}

// setExternalNodeCounts reports the nodes an external workspace really holds. Its status
// replica counters are pinned to zero because its capacity is the budget quota, and a count
// derived from the budget divided by one flavor's GPU count would be wrong for virtual nodes
// that are sized per Pod. There is no target: capacity is supplied on demand, so the target
// equals the nodes held now. A failed read leaves the counters as the status has them.
func (h *Handler) setExternalNodeCounts(ctx context.Context, w *v1.Workspace, item *view.WorkspaceResponseItem) {
	nodes, err := commonnodes.GetNodesOfWorkspaces(ctx, h.Client, []string{w.Name},
		commonnodes.FilterUnclaimedNode(w.Name))
	if err != nil {
		return
	}
	abnormal := 0
	for i := range nodes {
		if !nodes[i].IsAvailable(false) {
			abnormal++
		}
	}
	item.CurrentNodeCount = len(nodes)
	item.AbnormalNodeCount = abnormal
	item.TargetNodeCount = len(nodes)
}

// getWorkspaceAvailQuota computes the workspace available quota as the sum of
// each available node's non-negative available resources. Each node's
// available is its allocatable with the system reserve removed (via
// GetAvailableResource, the same as the GetNode/ListNode response) minus the
// resources in use by running pods on that node, clamped to a minimum of zero.
// Clamping per node (rather than on the workspace aggregate) prevents an
// over-committed node from producing a negative value that would cancel spare
// capacity on other nodes, so the workspace available never goes negative and
// stays consistent with the per-node view.
func (h *Handler) getWorkspaceAvailQuota(ctx context.Context, workspace *v1.Workspace) (corev1.ResourceList, error) {
	workloads, err := h.getRunningWorkloads(ctx, workspace.Spec.Cluster, []string{workspace.Name})
	if err != nil {
		return nil, err
	}
	usedPerNode := make(map[string]corev1.ResourceList)
	external := v1.IsExternalWorkspace(workspace)
	// What the dispatched workloads of an external workspace charge its budget.
	var charged corev1.ResourceList
	for _, w := range workloads {
		if external {
			active, _, _, err := commonworkload.GetWorkloadResourceUsage(w, nil)
			if err != nil {
				return nil, err
			}
			charge, err := externalWorkloadCharge(w, active)
			if err != nil {
				return nil, err
			}
			charged = quantity.AddResource(charged, charge)
			continue
		}
		resourcePerNode, err := commonworkload.GetResourcesPerNode(w, "")
		if err != nil {
			return nil, err
		}
		for nodeName, resList := range resourcePerNode {
			usedPerNode[nodeName] = quantity.AddResource(usedPerNode[nodeName], resList)
		}
	}
	if external {
		// The budget is the capacity, and the nodes are sized to the Pods on them, so what
		// is left is the budget minus what runs and what is dispatched to run. Summing the
		// nodes' own leftovers would report zero for a budget nothing has used yet.
		return quantity.NonNegative(quantity.SubResource(workspace.Status.TotalResources, charged)), nil
	}
	// The claim, not the label -- see FilterUnclaimedNode. syncWorkspace counts this
	// workspace's nodes the same way, and a quota computed over a different set than the
	// replica count is computed over is a quota that disagrees with the workspace's own
	// status: a node already released to another workspace would keep contributing its
	// capacity here for as long as its label lagged behind.
	nodes, err := commonnodes.GetNodesOfWorkspaces(ctx, h.Client, []string{workspace.Name},
		commonnodes.FilterUnclaimedNode(workspace.Name))
	if err != nil {
		return nil, err
	}
	var availQuota corev1.ResourceList
	for i := range nodes {
		node := &nodes[i]
		if v1.GetNodeFlavorId(node) != workspace.Spec.NodeFlavor || !node.IsAvailable(false) {
			continue
		}
		nodeAvail := quantity.GetAvailableResource(node.Status.Resources)
		nodeAvail = quantity.SubResource(nodeAvail, usedPerNode[node.Name])
		availQuota = quantity.AddResource(availQuota, quantity.NonNegative(nodeAvail))
	}
	return availQuota, nil
}
