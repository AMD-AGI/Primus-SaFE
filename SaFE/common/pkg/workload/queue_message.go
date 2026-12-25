/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package workload

import (
	"fmt"
	"regexp"
)

// blockedBy matches what BlockedByMessage writes. The first group is the part without the name.
var blockedBy = regexp.MustCompile(`(Blocked by earlier \d+ workloads), like [^\s,]+`)

// BlockedByMessage is the part of a queue message that says how many earlier workloads hold the resources and names one.
func BlockedByMessage(count int, name string) string {
	return fmt.Sprintf(". Blocked by earlier %d workloads, like %s", count, name)
}

// WithoutBlockerName returns a queue message without the name BlockedByMessage gives, for a reader who may not read the
// workloads of others.
func WithoutBlockerName(message string) string {
	return blockedBy.ReplaceAllString(message, "$1")
}
