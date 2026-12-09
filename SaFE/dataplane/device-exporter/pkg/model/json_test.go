/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package model

import (
	"encoding/json"
	"testing"
)

func TestValueWithUnitUnmarshal(t *testing.T) {
	var v ValueWithUnit
	if err := json.Unmarshal([]byte(`{"value": 192, "unit": "GB"}`), &v); err != nil || v.MegaBytes() != 196608 {
		t.Errorf("value = %+v, %v", v, err)
	}
	if err := json.Unmarshal([]byte(`"N/A"`), &v); err != nil || v != (ValueWithUnit{}) {
		t.Errorf("N/A = %+v, %v", v, err)
	}
	if err := json.Unmarshal([]byte(`"12 GB"`), &v); err == nil {
		t.Error("a bare string was accepted")
	}
}

func TestDeviceString(t *testing.T) {
	d := Device{NodeName: "node-a", DeviceType: "gpu", Address: "0000:05:00.0"}
	if d.String() != "node-a/gpu@0000:05:00.0" {
		t.Errorf("String() = %q", d.String())
	}
}
