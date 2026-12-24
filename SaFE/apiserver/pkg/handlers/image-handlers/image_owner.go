/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package image_handlers

import (
	"github.com/gin-gonic/gin"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/authority"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

// isCreator reports whether the caller is the user a record names as its creator: by id, or by name for a record
// that has no id.
func isCreator(c *gin.Context, creatorId, creatorName string) bool {
	if creatorId != "" {
		return creatorId == c.GetString(common.UserId)
	}
	return creatorName != "" && creatorName == c.GetString(common.UserName)
}

// authorizeCreator allows the user who created an image, and system administrators.
func (h *ImageHandler) authorizeCreator(c *gin.Context, creatorId, creatorName string) error {
	if isCreator(c, creatorId, creatorName) {
		return nil
	}
	err := h.authorizeSystemAdmin(c)
	if apierrors.IsForbidden(err) {
		return commonerrors.NewForbidden("only the user who created the image or a system administrator can do this")
	}
	return err
}

// authorizeSystemAdmin allows system administrators.
func (h *ImageHandler) authorizeSystemAdmin(c *gin.Context) error {
	return h.accessController.AuthorizeSystemAdmin(authority.AccessInput{
		Context: c.Request.Context(),
		UserId:  c.GetString(common.UserId),
	}, false)
}

// hideOtherUsersSecrets clears the secret id of the images the caller did not create, unless the caller is a system
// administrator.
func (h *ImageHandler) hideOtherUsersSecrets(c *gin.Context, images []*model.Image) {
	if h.authorizeSystemAdmin(c) == nil {
		return
	}
	for _, image := range images {
		if !isCreator(c, image.CreatedByID, image.CreatedBy) {
			image.SecretID = ""
		}
	}
}
