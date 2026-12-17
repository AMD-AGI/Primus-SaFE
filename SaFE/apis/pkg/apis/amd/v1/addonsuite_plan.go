/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package v1

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

// TargetNamespace is the namespace the suite installs its services into.
func (s *AddonSuiteSpec) TargetNamespace() string {
	if s.Namespace != "" {
		return s.Namespace
	}
	return DefaultDataplaneNamespace
}

// ServiceNamespace is the namespace of a service's release: its own namespace, or the suite's.
func (s *AddonSuiteSpec) ServiceNamespace(service *SuiteService) string {
	if service != nil && service.Namespace != "" {
		return service.Namespace
	}
	return s.TargetNamespace()
}

// Selects reports whether the selector selects a cluster, by its name in names or by its labels. An invalid label
// selector is an error. Whether a missing cluster or one being deleted counts is the caller's to decide.
func (s *SuiteClusterSelector) Selects(name string, clusterLabels map[string]string) (bool, error) {
	if s.Selector == nil {
		return slices.Contains(s.Names, name), nil
	}
	selector, err := metav1.LabelSelectorAsSelector(s.Selector)
	if err != nil {
		return false, err
	}
	return selector.Matches(labels.Set(clusterLabels)), nil
}

// SuiteRelease names the helm release of a service on a cluster: <cluster>/<namespace>/<release>.
func SuiteRelease(cluster, namespace, release string) string {
	return cluster + "/" + namespace + "/" + release
}

// MaxParallel is how many services of a cluster are installed or upgraded at once.
func (s *AddonSuiteSpec) MaxParallel() int {
	if s.Rollout != nil && s.Rollout.MaxParallelServices > 0 {
		return int(s.Rollout.MaxParallelServices)
	}
	return DefaultSuiteMaxParallelServices
}

// Service returns the service with the given name, or nil.
func (s *AddonSuiteSpec) Service(name string) *SuiteService {
	for i := range s.Services {
		if s.Services[i].Name == name {
			return &s.Services[i]
		}
	}
	return nil
}

// Override returns the overrides of a cluster, or nil.
func (s *AddonSuiteSpec) Override(cluster string) *SuiteClusterOverride {
	for i := range s.ClusterOverrides {
		if s.ClusterOverrides[i].Cluster == cluster {
			return &s.ClusterOverrides[i]
		}
	}
	return nil
}

// ServiceOverride returns a cluster's overrides of a service, or nil.
func (s *AddonSuiteSpec) ServiceOverride(cluster, service string) *SuiteServiceOverride {
	o := s.Override(cluster)
	if o == nil {
		return nil
	}
	for i := range o.Services {
		if o.Services[i].Name == service {
			return &o.Services[i]
		}
	}
	return nil
}

// EnabledOn reports whether a service is enabled on a cluster, after that cluster's overrides.
func (s *AddonSuiteSpec) EnabledOn(service *SuiteService, cluster string) bool {
	if so := s.ServiceOverride(cluster, service.Name); so != nil && so.Enabled != nil {
		return *so.Enabled
	}
	return service.IsEnabled()
}

// ParamsFor returns the parameters of a cluster: spec.params with the cluster's overrides on top.
func (s *AddonSuiteSpec) ParamsFor(cluster string) map[string]string {
	params := make(map[string]string, len(s.Params))
	for k, v := range s.Params {
		params[k] = v
	}
	if o := s.Override(cluster); o != nil {
		for k, v := range o.Params {
			params[k] = v
		}
	}
	return params
}

// ParseSuitePurgeData parses the value of AddonSuitePurgeDataAnnotation, a comma-separated list of
// <cluster>/<service>, into a set keyed by "<cluster>/<service>".
func ParseSuitePurgeData(value string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, entry := range strings.Split(value, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		cluster, service, ok := strings.Cut(entry, "/")
		if !ok || cluster == "" || service == "" || strings.Contains(service, "/") {
			return nil, fmt.Errorf("%s: %q is not <cluster>/<service>", AddonSuitePurgeDataAnnotation, entry)
		}
		out[cluster+"/"+service] = true
	}
	return out, nil
}

// PurgesData reports whether uninstalling a service from a cluster also deletes its persistent volume claims.
// A value that does not parse purges nothing.
func (s *AddonSuite) PurgesData(cluster, service string) bool {
	purge, err := ParseSuitePurgeData(GetAnnotation(s, AddonSuitePurgeDataAnnotation))
	return err == nil && purge[cluster+"/"+service]
}

// SuiteLayers splits services into install layers by dependsOn. A service with no dependencies is in layer 0,
// and any other service is one layer above its deepest dependency, so services of one layer never depend on
// each other. Services are sorted by name within a layer. It fails on a dependency that is not a service of
// the suite, on a service that depends on itself, and on a cycle.
func SuiteLayers(services []SuiteService) ([][]string, error) {
	deps := make(map[string][]string, len(services))
	for i := range services {
		deps[services[i].Name] = services[i].DependsOn
	}
	for name, ds := range deps {
		for _, d := range ds {
			if d == name {
				return nil, fmt.Errorf("service %s depends on itself", name)
			}
			if _, ok := deps[d]; !ok {
				return nil, fmt.Errorf("service %s depends on %s, which is not a service of the suite", name, d)
			}
		}
	}
	layer := make(map[string]int, len(deps))
	const visiting = -1
	var visit func(name string, path []string) error
	visit = func(name string, path []string) error {
		switch l, seen := layer[name]; {
		case seen && l == visiting:
			return fmt.Errorf("services depend on each other in a cycle: %s", strings.Join(append(path, name), " -> "))
		case seen:
			return nil
		}
		layer[name] = visiting
		depth := 0
		for _, d := range deps[name] {
			if err := visit(d, append(path, name)); err != nil {
				return err
			}
			if layer[d]+1 > depth {
				depth = layer[d] + 1
			}
		}
		layer[name] = depth
		return nil
	}
	names := make([]string, 0, len(deps))
	for name := range deps {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := visit(name, nil); err != nil {
			return nil, err
		}
	}
	var layers [][]string
	for _, name := range names {
		l := layer[name]
		for len(layers) <= l {
			layers = append(layers, nil)
		}
		layers[l] = append(layers[l], name)
	}
	return layers, nil
}
