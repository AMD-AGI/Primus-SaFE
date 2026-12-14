/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package policy

import (
	"slices"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
)

// kindScopes maps every workload kind a policy may name to its workspace scope.
var kindScopes = map[string]v1.WorkspaceScope{
	common.PytorchJobKind:          v1.TrainScope,
	common.UnifiedJobKind:          v1.TrainScope,
	common.JobKind:                 v1.TrainScope,
	common.TorchFTKind:             v1.TrainScope,
	common.MonarchJob:              v1.TrainScope,
	common.DeploymentKind:          v1.InferScope,
	common.StatefulSetKind:         v1.InferScope,
	common.DynamoDeploymentKind:    v1.InferScope,
	common.InferaDeploymentKind:    v1.InferScope,
	common.AtomKind:                v1.InferScope,
	common.SGLangRouterKind:        v1.InferScope,
	common.AuthoringKind:           v1.AuthoringScope,
	common.CICDScaleRunnerSetKind:  v1.CICDScope,
	common.CICDEphemeralRunnerKind: v1.CICDScope,
	common.CICDGithubRunnerKind:    v1.CICDScope,
	common.RayJobKind:              v1.RayScope,
	common.SandboxKind:             v1.SandboxScope,
}

// ScopeOfKind returns the workspace scope of a workload kind, or "" for a kind without one.
func ScopeOfKind(kind string) v1.WorkspaceScope {
	return kindScopes[kind]
}

// IsKnownKind reports whether a policy may name the workload kind.
func IsKnownKind(kind string) bool {
	_, ok := kindScopes[kind]
	return ok
}

// KindsOfScope returns the workload kinds of a workspace scope, sorted.
func KindsOfScope(scope v1.WorkspaceScope) []string {
	var kinds []string
	for _, kind := range Kinds() {
		if kindScopes[kind] == scope {
			kinds = append(kinds, kind)
		}
	}
	return kinds
}

// RuntimeScopes returns the workspace scopes a timeout ceiling may be keyed by, sorted.
func RuntimeScopes() []string {
	var scopes []string
	for _, scope := range kindScopes {
		if !slices.Contains(scopes, string(scope)) {
			scopes = append(scopes, string(scope))
		}
	}
	slices.Sort(scopes)
	return scopes
}

// Kinds returns every workload kind a policy may name, sorted.
func Kinds() []string {
	kinds := make([]string, 0, len(kindScopes))
	for kind := range kindScopes {
		kinds = append(kinds, kind)
	}
	slices.Sort(kinds)
	return kinds
}
