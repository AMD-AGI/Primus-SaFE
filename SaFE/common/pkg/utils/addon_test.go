/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package utils

import (
	"strings"
	"testing"
	"text/template"

	corev1 "k8s.io/api/core/v1"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

func TestAddonRelease(t *testing.T) {
	addon := &v1.Addon{Spec: v1.AddonSpec{Cluster: &corev1.ObjectReference{Name: "c1"},
		AddonSource: v1.AddonSource{HelmRepository: &v1.HelmRepository{ReleaseName: "victoriametrics"}}}}
	if got := AddonRelease(addon); got != "c1/primus-safe/victoriametrics" {
		t.Fatalf("without a namespace: %q", got)
	}
	addon.Spec.AddonSource.HelmRepository.Namespace = v1.DefaultDataplaneNamespace
	if got, want := AddonRelease(addon), v1.SuiteRelease("c1", v1.DefaultDataplaneNamespace, "victoriametrics"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	addon.Spec.Cluster = nil
	if got := AddonRelease(addon); got != "" {
		t.Fatalf("without a cluster: %q", got)
	}
	if got := AddonReleaseNamespace(&v1.Addon{}); got != "primus-safe" {
		t.Fatalf("an Addon without a helm source: %q", got)
	}
}

func TestSuiteValuesFuncs(t *testing.T) {
	funcs := SuiteValuesFuncs()
	for _, name := range []string{"quote", "toYaml", "default", "b64enc"} {
		if _, ok := funcs[name]; !ok {
			t.Errorf("%s is missing", name)
		}
	}
	for _, name := range []string{"env", "expandenv"} {
		if _, ok := funcs[name]; ok {
			t.Errorf("%s would read the environment of resource-manager", name)
		}
	}
	var out strings.Builder
	tmpl := template.Must(template.New("v").Funcs(funcs).Parse("labels:\n  {{- toYaml .labels | nindent 2 }}\n"))
	if err := tmpl.Execute(&out, map[string]interface{}{"labels": map[string]string{"tier": "store"}}); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "labels:\n  tier: store\n" {
		t.Fatalf("toYaml renders as helm's does: %q", got)
	}
	if _, err := template.New("v").Funcs(funcs).Parse(`{{ env "DB_PASSWORD" }}`); err == nil {
		t.Fatal("a template reading the environment parses")
	}
}
