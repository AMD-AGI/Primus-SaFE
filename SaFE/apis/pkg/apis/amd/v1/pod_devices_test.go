/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	"reflect"
	"testing"
)

func TestFormatPodDevicesIsStable(t *testing.T) {
	gpu := 3
	a := []PodDevice{
		{Type: PodDeviceRDMA, Device: "bnxt_re0", Address: "0000:41:00.0"},
		{Type: PodDeviceGPU, Index: &gpu, Address: "0000:c1:00.0", UUID: "u3"},
	}
	b := []PodDevice{a[1], a[0]}
	fa, err := FormatPodDevices(a)
	if err != nil {
		t.Fatal(err)
	}
	fb, err := FormatPodDevices(b)
	if err != nil {
		t.Fatal(err)
	}
	if fa != fb {
		t.Fatalf("same devices in a different order give different values:\n%s\n%s", fa, fb)
	}
	want := `[{"type":"gpu","address":"0000:c1:00.0","index":3,"uuid":"u3"},{"type":"rdma","address":"0000:41:00.0","device":"bnxt_re0"}]`
	if fa != want {
		t.Fatalf("got %s, want %s", fa, want)
	}
	if a[0].Type != PodDeviceRDMA {
		t.Fatal("FormatPodDevices reordered its input")
	}
}

func TestParsePodDevicesRoundTrip(t *testing.T) {
	gpu := 0
	in := []PodDevice{{Type: PodDeviceGPU, Index: &gpu, Address: "0000:05:00.0"}}
	v, err := FormatPodDevices(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := ParsePodDevices(map[string]string{PodDevicesAnnotation: v})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("got %+v, want %+v", out, in)
	}
}

func TestParsePodDevices(t *testing.T) {
	cases := []struct {
		name    string
		absent  bool
		value   string
		want    int
		wantErr bool
	}{
		{name: "absent", absent: true},
		{name: "empty list", value: `[]`},
		{name: "not json", value: `gpu=0`, wantErr: true},
		{name: "unknown type is skipped", value: `[{"type":"npu","address":"0000:05:00.0"}]`},
		{name: "unknown type next to known ones", value: `[{"type":"npu","address":"whatever"},{"type":"gpu","address":"0000:05:00.0"}]`, want: 1},
		{name: "unknown field is ignored", value: `[{"type":"gpu","address":"0000:05:00.0","numa":1}]`, want: 1},
		{name: "unknown type with fields of other JSON types", value: `[{"type":"npu","address":"0000:05:00.0","index":"n0"},{"type":"npu","address":{"x":1}},{"type":"gpu","address":"0000:06:00.0"}]`, want: 1},
		{name: "entry that is not an object", value: `["gpu"]`, wantErr: true},
		{name: "domain longer than 4 digits", value: `[{"type":"gpu","address":"10000:e1:00.0"}]`, want: 1},
		{name: "no address", value: `[{"type":"gpu","index":0}]`, wantErr: true},
		{name: "address not a BDF", value: `[{"type":"gpu","address":"c1:00.0"}]`, wantErr: true},
		{name: "uppercase address", value: `[{"type":"gpu","address":"0000:C1:00.0"}]`, wantErr: true},
		{name: "negative index", value: `[{"type":"gpu","address":"0000:05:00.0","index":-1}]`, wantErr: true},
		{name: "gpu with an rdma device", value: `[{"type":"gpu","address":"0000:05:00.0","device":"bnxt_re0"}]`, wantErr: true},
		{name: "rdma with a gpu index", value: `[{"type":"rdma","address":"0000:41:00.0","index":0}]`, wantErr: true},
		{name: "same device twice", value: `[{"type":"gpu","address":"0000:05:00.0"},{"type":"gpu","address":"0000:05:00.0"}]`, wantErr: true},
		{name: "two devices", value: `[{"type":"gpu","address":"0000:05:00.0"},{"type":"rdma","address":"0000:41:00.0","device":"bnxt_re0"}]`, want: 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ann := map[string]string{}
			if !c.absent {
				ann[PodDevicesAnnotation] = c.value
			}
			got, err := ParsePodDevices(ann)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, c.wantErr)
			}
			if len(got) != c.want {
				t.Fatalf("got %d devices, want %d", len(got), c.want)
			}
		})
	}
}

func TestFormatPodDevicesRejectsInvalid(t *testing.T) {
	if _, err := FormatPodDevices([]PodDevice{{Type: PodDeviceGPU}}); err == nil {
		t.Fatal("a device without an address was accepted")
	}
	if _, err := FormatPodDevices([]PodDevice{{Type: "npu", Address: "0000:05:00.0"}}); err == nil {
		t.Fatal("a writer could write an unknown type")
	}
	v, err := FormatPodDevices(nil)
	if err != nil || v != "[]" {
		t.Fatalf("got %q, %v; want [] for no devices", v, err)
	}
}
