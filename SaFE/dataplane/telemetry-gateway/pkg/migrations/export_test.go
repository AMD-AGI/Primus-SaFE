/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package migrations

// The database tests live in migrations_test, since dbtest imports this package.
var (
	ApplyMigrations = apply
	LoadFS          = load
)
