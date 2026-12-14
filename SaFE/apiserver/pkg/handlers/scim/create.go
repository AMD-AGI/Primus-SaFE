/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package scim

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

// createRequest is the attributes of a SCIM User that a create stores. preferredName and userType are extension
// attributes named as the identity service sends them. active is true unless the body says false.
type createRequest struct {
	ID            string `json:"id"`
	UserName      string `json:"userName"`
	DisplayName   string `json:"displayName"`
	PreferredName string `json:"preferredName"`
	UserType      string `json:"userType"`
	Active        *bool  `json:"active"`
	Emails        []struct {
		Value   string `json:"value"`
		Primary bool   `json:"primary"`
	} `json:"emails"`
}

// createUser creates the user record of an identity as its first sign-in would: the id, name, e-mail and preferred
// name are recorded, and the admission webhook adds the base roles and labels. Attributes of the SCIM User schema
// that are not stored, such as schemas, externalId, name and meta, are ignored. A reserved id is 400. An id that
// exists already is 409 and the record is left as it is.
func (s *server) createUser(c *gin.Context) {
	var req createRequest
	if err := json.NewDecoder(c.Request.Body).Decode(&req); err != nil {
		writeError(c, http.StatusBadRequest, "the body is not valid JSON")
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	if len(validation.IsDNS1123Subdomain(req.ID)) > 0 {
		writeError(c, http.StatusBadRequest, "the user id is invalid")
		return
	}
	if req.ID == common.UserSelf || req.ID == common.UserSystem {
		writeError(c, http.StatusBadRequest, "the user id is reserved")
		return
	}
	userType, ok := userTypeOf(req.UserType)
	if !ok {
		writeError(c, http.StatusBadRequest, "userType must be sso or default")
		return
	}
	name := strings.TrimSpace(req.DisplayName)
	if name == "" {
		name = strings.TrimSpace(req.UserName)
	}
	user := &v1.User{
		ObjectMeta: metav1.ObjectMeta{Name: req.ID, Annotations: map[string]string{}},
		Spec:       v1.UserSpec{Type: userType},
	}
	for key, value := range map[string]string{
		v1.UserNameAnnotation:          name,
		v1.UserEmailAnnotation:         emailOf(req),
		v1.UserPreferredNameAnnotation: strings.TrimSpace(req.PreferredName),
	} {
		if value != "" {
			user.Annotations[key] = value
		}
	}
	if req.Active != nil && !*req.Active {
		applyActive(user, false)
	}
	if err := s.h.Create(c.Request.Context(), user); err != nil {
		if apierrors.IsAlreadyExists(err) {
			writeJSON(c, http.StatusConflict, scimError{
				Schemas:  []string{schemaError},
				Status:   "409",
				ScimType: "uniqueness",
				Detail:   "the user exists already",
			})
			return
		}
		klog.ErrorS(err, "scim create user failed", "user", req.ID)
		writeAPIError(c, err, "failed to create the user")
		return
	}
	klog.Infof("scim create user %s, type %s", req.ID, userType)
	writeJSON(c, http.StatusCreated, toSCIMUser(user))
}

// userTypeOf maps the userType of a create to a user type; empty is sso.
func userTypeOf(raw string) (v1.UserType, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(v1.SSOUserType):
		return v1.SSOUserType, true
	case string(v1.DefaultUserType):
		return v1.DefaultUserType, true
	}
	return "", false
}

// emailOf returns the primary e-mail of a create, else the first one, else the userName when it is an address.
func emailOf(req createRequest) string {
	for _, e := range req.Emails {
		if e.Primary && strings.TrimSpace(e.Value) != "" {
			return strings.TrimSpace(e.Value)
		}
	}
	for _, e := range req.Emails {
		if strings.TrimSpace(e.Value) != "" {
			return strings.TrimSpace(e.Value)
		}
	}
	if userName := strings.TrimSpace(req.UserName); strings.Contains(userName, "@") {
		return userName
	}
	return ""
}
