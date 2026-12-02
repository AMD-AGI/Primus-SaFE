/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resource

import (
	"bytes"
	"fmt"
	"text/template"

	sigsyaml "sigs.k8s.io/yaml"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
)

// renderSuiteValues returns the helm values of a service on a cluster: the service's values and the cluster's
// override values, both rendered as Go templates over .params and .cluster.name, the override merged over the
// service's. The result is YAML with sorted keys, so equal values always give the same string; no values give "".
func renderSuiteValues(spec *v1.AddonSuiteSpec, service *v1.SuiteService, cluster string) (string, error) {
	data := map[string]interface{}{
		"params":  spec.ParamsFor(cluster),
		"cluster": map[string]string{"name": cluster},
	}
	values, err := renderValuesTemplate(service.Name, service.Values, data)
	if err != nil {
		return "", err
	}
	if so := spec.ServiceOverride(cluster, service.Name); so != nil && so.Values != "" {
		override, err := renderValuesTemplate(service.Name+" override", so.Values, data)
		if err != nil {
			return "", err
		}
		values = mergeValues(values, override)
	}
	if len(values) == 0 {
		return "", nil
	}
	out, err := sigsyaml.Marshal(values)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func renderValuesTemplate(name, text string, data map[string]interface{}) (map[string]interface{}, error) {
	values := map[string]interface{}{}
	if text == "" {
		return values, nil
	}
	tmpl, err := template.New(name).Option("missingkey=error").Parse(text)
	if err != nil {
		return nil, fmt.Errorf("values of %s: %v", name, err)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return nil, fmt.Errorf("values of %s: %v", name, err)
	}
	if err := sigsyaml.Unmarshal(buf.Bytes(), &values); err != nil {
		return nil, fmt.Errorf("values of %s are not YAML after rendering: %v", name, err)
	}
	if values == nil {
		values = map[string]interface{}{}
	}
	return values, nil
}

// mergeValues merges override into base: maps are merged key by key, and any other value in override,
// lists included, replaces the one in base.
func mergeValues(base, override map[string]interface{}) map[string]interface{} {
	for k, v := range override {
		if om, ok := v.(map[string]interface{}); ok {
			if bm, ok := base[k].(map[string]interface{}); ok {
				base[k] = mergeValues(bm, om)
				continue
			}
		}
		base[k] = v
	}
	return base
}
