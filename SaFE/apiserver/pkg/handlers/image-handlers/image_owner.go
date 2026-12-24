/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package image_handlers

import (
	"context"
	"slices"

	"github.com/gin-gonic/gin"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonsecret "github.com/AMD-AIG-AIMA/SAFE/common/pkg/secret"
	commonuser "github.com/AMD-AIG-AIMA/SAFE/common/pkg/user"
)

// isCreator reports whether the caller is the user a record names as its creator: by id, or by what created_by holds,
// a name or an id, for a record that has no creator id.
func isCreator(c *gin.Context, creatorId, createdBy string) bool {
	userId := c.GetString(common.UserId)
	if creatorId != "" {
		return creatorId == userId
	}
	return createdBy != "" && (createdBy == userId || createdBy == c.GetString(common.UserName))
}

// authorizeCreator allows the user who created an image, and system administrators.
func (h *ImageHandler) authorizeCreator(c *gin.Context, creatorId, createdBy string) error {
	if isCreator(c, creatorId, createdBy) {
		return nil
	}
	err := h.authorizeSystemAdmin(c, false)
	if apierrors.IsForbidden(err) {
		return commonerrors.NewForbidden("only the user who created the image or a system administrator can do this")
	}
	return err
}

// authorizeSystemAdmin allows system administrators, and the read-only ones when readOnlyAllowed is set.
func (h *ImageHandler) authorizeSystemAdmin(c *gin.Context, readOnlyAllowed bool) error {
	return h.accessController.AuthorizeSystemAdmin(authority.AccessInput{
		Context: c.Request.Context(),
		UserId:  c.GetString(common.UserId),
	}, readOnlyAllowed)
}

// hideOtherUsersSecrets clears the secret id of the images the caller did not create, unless the caller is a system
// administrator, read-only or not.
func (h *ImageHandler) hideOtherUsersSecrets(c *gin.Context, images []*model.Image) {
	if h.authorizeSystemAdmin(c, true) == nil {
		return
	}
	for _, image := range images {
		if !isCreator(c, image.CreatedByID, image.CreatedBy) {
			image.SecretID = ""
		}
	}
}

// authorizeImageSecret allows the users who may use the secret for a workload: those who may read it, and the members
// of a workspace that has it as an image secret.
func (h *ImageHandler) authorizeImageSecret(ctx context.Context, secret *corev1.Secret, userId string) error {
	user, err := h.accessController.GetRequestUser(ctx, userId)
	if err != nil {
		return err
	}
	denied := h.accessController.Authorize(authority.AccessInput{
		Context:      ctx,
		Resource:     secret,
		ResourceKind: authority.SecretResourceKind,
		Verb:         v1.GetVerb,
		Workspaces:   commonsecret.GetSecretWorkspaces(secret),
		User:         user,
	})
	if !apierrors.IsForbidden(denied) {
		return denied
	}
	for _, id := range commonuser.GetWorkspace(user) {
		workspace := &v1.Workspace{}
		if err = h.Get(ctx, client.ObjectKey{Name: id}, workspace); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		if slices.ContainsFunc(workspace.Spec.ImageSecrets, func(ref corev1.ObjectReference) bool { return ref.Name == secret.Name }) {
			return nil
		}
	}
	return denied
}
