/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package authority

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/extauth"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

// A user is isolated by the stored role and by one that only a group of the identity grants. The workloads they create
// get no node paths, and one that was created before is closed to them. Another user is not affected.
func TestIsolation(t *testing.T) {
	user := func(role v1.UserRole) *v1.User {
		return &v1.User{ObjectMeta: metav1.ObjectMeta{Name: "u"}, Spec: v1.UserSpec{Roles: []v1.UserRole{role}}}
	}
	byGroup := extauth.WithOverlay(context.Background(), &extauth.Overlay{UserId: "u", Roles: []v1.UserRole{v1.IsolatedUserRole}})
	for _, tt := range []struct {
		name string
		ctx  context.Context
		user *v1.User
		want bool
	}{
		{"stored role", context.Background(), user(v1.IsolatedUserRole), true},
		{"role of a group", byGroup, user(v1.DefaultRole), true},
		{"default role", context.Background(), user(v1.DefaultRole), false},
		{"no user", context.Background(), nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, IsIsolated(tt.ctx, tt.user))
			w := dirWorkload(common.PytorchJobKind, nil)
			require.Equal(t, tt.want, commonerrors.IsForbidden(CheckIsolation(tt.ctx, tt.user, w)))
			IsolateWorkload(tt.ctx, tt.user, w)
			require.Equal(t, tt.want, v1.IsNodeVolumesOff(w))
			require.NoError(t, CheckIsolation(tt.ctx, tt.user, w))
		})
	}
}
