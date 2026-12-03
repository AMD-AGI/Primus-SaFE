/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package authority

const (
	CookieToken    = "Token"
	CookieUserType = "userType"

	UserWorkspaceResource  = "user/workspace"
	UserIdentityResource   = "user/identity"
	SecretResourceKind     = "secret"
	PreflightKind          = "opsjob/preflight"
	DownloadKind           = "opsjob/download"
	DumpLogKind            = "opsjob/dumplog"
	PublicKeyKind          = "PublicKey"
	ImageImportKind        = "ImageImport"
	ImageRegisterKind      = "ImageRegister"
	ApiKeysKind            = "apikeys"
	WorkloadPrivilegedKind = "workload/privileged"
	// A CI/CD kind whose chart template runs privileged containers.
	WorkloadCICDPrivilegedKind = "workload/cicd-privileged"
	// A workload timeout above the runtime ceiling of its scope, or no timeout.
	WorkloadLongRuntimeKind = "workload/long-runtime"
	// Setting or clearing the exemption of a workload from the low utilization policy.
	WorkloadLowUtilExemptKind = "workload/low-util-exempt"
	AllResource               = "*"

	GrantedAllUser       = "*"
	GrantedOwner         = "owner"
	GrantedWorkspaceUser = "workspace-user"
)
