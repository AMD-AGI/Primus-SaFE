/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package proto

import (
	"testing"

	"google.golang.org/protobuf/types/descriptorpb"
)

func TestDescriptorNamesThisPackage(t *testing.T) {
	const want = "github.com/AMD-AIG-AIMA/SAFE/dataplane/telemetry-gateway/pkg/proto"
	opts, ok := File_device_proto.Options().(*descriptorpb.FileOptions)
	if !ok || opts.GetGoPackage() != want {
		t.Errorf("go_package = %q, want %q", opts.GetGoPackage(), want)
	}
	if n := File_device_proto.Services().Len(); n != 1 {
		t.Errorf("services = %d, want DeviceService", n)
	}
}
