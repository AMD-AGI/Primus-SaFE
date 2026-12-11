/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"text/template"

	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

// AddAddonSuiteWebhook registers the AddonSuite validation webhook.
func AddAddonSuiteWebhook(mgr ctrlruntime.Manager, server *webhook.Server, decoder admission.Decoder) {
	(*server).Register(generateValidatePath(v1.AddonSuiteKind), &webhook.Admission{Handler: &AddonSuiteValidator{
		Client:  mgr.GetClient(),
		decoder: decoder,
	}})
}

// AddonSuiteValidator validates AddonSuite resources on create and update operations.
type AddonSuiteValidator struct {
	client.Client
	decoder admission.Decoder
}

// Handle validates AddonSuite resources on create and update operations.
func (v *AddonSuiteValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create && req.Operation != admissionv1.Update {
		return admission.Allowed("")
	}
	suite := &v1.AddonSuite{}
	if err := v.decoder.Decode(req, suite); err != nil {
		return handleError(v1.AddonSuiteKind, err)
	}
	if !suite.GetDeletionTimestamp().IsZero() {
		return admission.Allowed("")
	}
	if err := validateAddonSuite(suite); err != nil {
		return handleError(v1.AddonSuiteKind, commonerrors.NewBadRequest(err.Error()))
	}
	if req.Operation == admissionv1.Update {
		// Collisions that appear after a suite was accepted are the controller's to handle (foreignReleases), so a
		// change of annotations, labels or finalizers alone, the controller's own included, is not checked again.
		old := &v1.AddonSuite{}
		if err := v.decoder.DecodeRaw(req.OldObject, old); err != nil {
			return handleError(v1.AddonSuiteKind, err)
		}
		if err := checkServiceNamespaces(&old.Spec, &suite.Spec); err != nil {
			return handleError(v1.AddonSuiteKind, commonerrors.NewBadRequest(err.Error()))
		}
		if equality.Semantic.DeepEqual(old.Spec, suite.Spec) {
			return admission.Allowed("")
		}
	}
	warnings, err := v.checkGeneratedNames(ctx, suite)
	if err != nil {
		return handleError(v1.AddonSuiteKind, err)
	}
	return admission.Allowed("").WithWarnings(warnings...)
}

// validateAddonSuite checks a suite on its own, without reading other objects.
func validateAddonSuite(suite *v1.AddonSuite) error {
	if errs := validation.IsDNS1123Label(suite.Name); len(errs) > 0 {
		return fmt.Errorf("the suite name is also a label value on the objects it generates: %s", strings.Join(errs, "; "))
	}
	if err := validateAddonSuiteSpec(&suite.Spec); err != nil {
		return err
	}
	purge, err := v1.ParseSuitePurgeData(v1.GetAnnotation(suite, v1.AddonSuitePurgeDataAnnotation))
	if err != nil {
		return err
	}
	for entry := range purge {
		if _, service, _ := strings.Cut(entry, "/"); suite.Spec.Service(service) == nil {
			return fmt.Errorf("%s: %s is not a service of the suite", v1.AddonSuitePurgeDataAnnotation, service)
		}
	}
	return nil
}

// checkServiceNamespaces rejects an update that moves a service to another namespace: its installed releases would
// stay where they are while the suite looked for them in the new one. A CEL transition rule on the service would say
// the same, but its estimated cost over the list of services is beyond the apiserver's budget.
func checkServiceNamespaces(old, updated *v1.AddonSuiteSpec) error {
	for i := range updated.Services {
		s := &updated.Services[i]
		before := old.Service(s.Name)
		if before == nil {
			continue
		}
		if was, is := old.ServiceNamespace(before), updated.ServiceNamespace(s); was != is {
			return fmt.Errorf("service %s is installed in namespace %s and cannot move to %s; uninstall it and install it again to move it",
				s.Name, was, is)
		}
	}
	return nil
}

// checkGeneratedNames rejects a suite whose generated objects would take a name that is already used by an object
// the suite does not own: a template (<suite>-<service>.<version> can repeat across suites, e.g. a-b + c and
// a + b-c), or an Addon on a selected cluster that someone created by hand; and a helm release another Addon or suite
// drives (see checkReleases). When clusters are chosen by a label
// selector, it warns about overrides and rollout entries for clusters the selector does not match now; the schema
// checks those only for a list of names.
func (v *AddonSuiteValidator) checkGeneratedNames(ctx context.Context, suite *v1.AddonSuite) ([]string, error) {
	for i := range suite.Spec.Services {
		s := &suite.Spec.Services[i]
		name := v1.SuiteAddonTemplateName(suite.Name, s.Name, s.Chart.Version)
		template := &v1.AddonTemplate{}
		if taken, err := v.takenBy(ctx, template, name, suite.Name); err != nil {
			return nil, err
		} else if taken != "" {
			return nil, commonerrors.NewBadRequest(fmt.Sprintf("service %s would generate AddonTemplate %s, %s", s.Name, name, taken))
		}
		// The template name carries the version alone, so a new url under a version already installed would
		// change nothing: the Addon keeps its template name and values, and helm is never run again.
		if template.Name == name && template.Spec.URL != "" && template.Spec.URL != s.Chart.URL {
			return nil, commonerrors.NewBadRequest(fmt.Sprintf(
				"service %s is installed from %s at version %s; a new chart url needs a new version, since %s would not be upgraded",
				s.Name, template.Spec.URL, s.Chart.Version, name))
		}
	}
	clusters, matched, err := v.selectedClusters(ctx, &suite.Spec)
	if err != nil {
		return nil, err
	}
	for _, cluster := range clusters {
		for i := range suite.Spec.Services {
			s := &suite.Spec.Services[i]
			if !suite.Spec.EnabledOn(s, cluster) {
				continue
			}
			name := v1.SuiteAddonName(cluster, suite.Name, s.Name)
			addon := &v1.Addon{}
			if taken, err := v.takenBy(ctx, addon, name, suite.Name); err != nil {
				return nil, err
			} else if taken != "" {
				return nil, commonerrors.NewBadRequest(fmt.Sprintf("service %s on cluster %s would generate Addon %s, %s", s.Name, cluster, name, taken))
			}
			// The old spec may no longer name a service that was removed and added back, but its Addon can still
			// run the release in the old namespace. One being deleted is waited for.
			if h := addon.Spec.AddonSource.HelmRepository; addon.Name == name && addon.DeletionTimestamp.IsZero() && h != nil &&
				h.Namespace != "" && h.Namespace != suite.Spec.ServiceNamespace(s) {
				return nil, commonerrors.NewBadRequest(fmt.Sprintf(
					"service %s on cluster %s is installed in namespace %s by Addon %s and cannot move to %s; remove the service and add it again once the Addon is gone",
					s.Name, cluster, h.Namespace, name, suite.Spec.ServiceNamespace(s)))
			}
		}
	}
	warnings, err := v.checkReleases(ctx, suite, clusters)
	if err != nil {
		return nil, err
	}
	if matched == nil {
		return warnings, nil
	}
	for i := range suite.Spec.ClusterOverrides {
		if c := suite.Spec.ClusterOverrides[i].Cluster; !matched[c] {
			warnings = append(warnings, fmt.Sprintf("clusterOverrides: cluster %s is not matched by the selector now", c))
		}
	}
	if suite.Spec.Rollout != nil {
		for _, c := range suite.Spec.Rollout.Order {
			if !matched[c] {
				warnings = append(warnings, fmt.Sprintf("rollout.order: cluster %s is not matched by the selector now", c))
			}
		}
	}
	return warnings, nil
}

// checkReleases rejects a suite that would drive a helm release (<namespace>/<service> on a cluster) that is
// already driven by an Addon the suite does not own, or that another suite selects: two Addons on one release
// upgrade it back and forth, and uninstalling either removes the release and its data under the other. An Addon
// annotated with primus-safe.addon.keep-release is handing its release over and does not count; the service waits
// for it, and a warning says so.
func (v *AddonSuiteValidator) checkReleases(ctx context.Context, suite *v1.AddonSuite, clusters []string) ([]string, error) {
	held := map[string]string{}
	handing := map[string]string{}
	addons := &v1.AddonList{}
	if err := v.List(ctx, addons); err != nil {
		return nil, err
	}
	for i := range addons.Items {
		addon := &addons.Items[i]
		owner := v1.GetLabel(addon, v1.AddonSuiteLabel)
		release := commonutils.AddonRelease(addon)
		if owner == suite.Name || release == "" {
			continue
		}
		// An Addon handing its release over is about to go; the controller waits for it before installing.
		if v1.GetAnnotation(addon, v1.AddonKeepReleaseAnnotation) == v1.TrueStr {
			handing[release] = addon.Name
			continue
		}
		held[release] = "Addon " + addon.Name
		if owner != "" {
			held[release] += " of AddonSuite " + owner
		}
	}
	suites := &v1.AddonSuiteList{}
	if err := v.List(ctx, suites); err != nil {
		return nil, err
	}
	for i := range suites.Items {
		other := &suites.Items[i]
		if other.Name == suite.Name {
			continue
		}
		otherClusters, _, err := v.selectedClusters(ctx, &other.Spec)
		if err != nil {
			return nil, err
		}
		for _, cluster := range otherClusters {
			for j := range other.Spec.Services {
				s := &other.Spec.Services[j]
				release := v1.SuiteRelease(cluster, other.Spec.ServiceNamespace(s), s.Name)
				if _, ok := held[release]; !ok && other.Spec.EnabledOn(s, cluster) {
					held[release] = "AddonSuite " + other.Name
				}
			}
		}
	}
	var warnings []string
	for _, cluster := range clusters {
		for i := range suite.Spec.Services {
			s := &suite.Spec.Services[i]
			if !suite.Spec.EnabledOn(s, cluster) {
				continue
			}
			release := v1.SuiteRelease(cluster, suite.Spec.ServiceNamespace(s), s.Name)
			if by := held[release]; by != "" {
				return nil, commonerrors.NewBadRequest(fmt.Sprintf("service %s on cluster %s would drive helm release %s/%s, which %s drives",
					s.Name, cluster, suite.Spec.ServiceNamespace(s), s.Name, by))
			}
			if by := handing[release]; by != "" {
				warnings = append(warnings, fmt.Sprintf(
					"service %s on cluster %s waits for Addon %s, which hands its release over; delete it to complete the handover",
					s.Name, cluster, by))
			}
		}
	}
	return warnings, nil
}

// selectedClusters returns the names of the clusters a suite selects. For a label selector it also returns them
// as a set; for a list of names the set is nil.
func (v *AddonSuiteValidator) selectedClusters(ctx context.Context, spec *v1.AddonSuiteSpec) ([]string, map[string]bool, error) {
	if spec.Clusters.Selector == nil {
		return spec.Clusters.Names, nil, nil
	}
	selector, err := metav1.LabelSelectorAsSelector(spec.Clusters.Selector)
	if err != nil {
		return nil, nil, commonerrors.NewBadRequest(fmt.Sprintf("clusters.selector: %v", err))
	}
	list := &v1.ClusterList{}
	if err := v.List(ctx, list, client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, nil, err
	}
	names := make([]string, 0, len(list.Items))
	matched := make(map[string]bool, len(list.Items))
	for i := range list.Items {
		names = append(names, list.Items[i].Name)
		matched[list.Items[i].Name] = true
	}
	return names, matched, nil
}

// takenBy describes who holds a name the suite would generate, or returns "" when the name is free or the
// suite's own.
func (v *AddonSuiteValidator) takenBy(ctx context.Context, obj client.Object, name, suite string) (string, error) {
	if err := v.Get(ctx, client.ObjectKey{Name: name}, obj); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	switch owner := v1.GetLabel(obj, v1.AddonSuiteLabel); owner {
	case suite:
		return "", nil
	case "":
		return "which already exists and was not generated by a suite", nil
	default:
		return "which already belongs to AddonSuite " + owner, nil
	}
}

// validateAddonSuiteSpec checks what the CRD schema cannot: the dependency graph, the services and clusters
// that overrides name, and the values templates.
func validateAddonSuiteSpec(spec *v1.AddonSuiteSpec) error {
	if _, err := v1.SuiteLayers(spec.Services); err != nil {
		return err
	}
	for i := range spec.Services {
		s := &spec.Services[i]
		if len(s.Jobs) > 0 {
			return fmt.Errorf("service %s: jobs are not supported yet", s.Name)
		}
		if s.Checks != nil {
			return fmt.Errorf("service %s: checks are not supported yet", s.Name)
		}
		if err := parseValuesTemplate(s.Name, s.Values); err != nil {
			return err
		}
	}
	if err := checkEnabledDependencies(spec, ""); err != nil {
		return err
	}
	for i := range spec.ClusterOverrides {
		o := &spec.ClusterOverrides[i]
		if len(spec.Clusters.Names) > 0 && !slices.Contains(spec.Clusters.Names, o.Cluster) {
			return fmt.Errorf("clusterOverrides: cluster %s is not in clusters.names", o.Cluster)
		}
		for j := range o.Services {
			so := &o.Services[j]
			if spec.Service(so.Name) == nil {
				return fmt.Errorf("clusterOverrides[%s]: %s is not a service of the suite", o.Cluster, so.Name)
			}
			if err := parseValuesTemplate(so.Name+" on "+o.Cluster, so.Values); err != nil {
				return err
			}
		}
		if err := checkEnabledDependencies(spec, o.Cluster); err != nil {
			return err
		}
	}
	return nil
}

// checkEnabledDependencies rejects a service enabled on a cluster that depends on a service disabled there.
// An empty cluster stands for any cluster without overrides.
func checkEnabledDependencies(spec *v1.AddonSuiteSpec, cluster string) error {
	for i := range spec.Services {
		s := &spec.Services[i]
		if !spec.EnabledOn(s, cluster) {
			continue
		}
		for _, d := range s.DependsOn {
			if dep := spec.Service(d); dep != nil && !spec.EnabledOn(dep, cluster) {
				where := ""
				if cluster != "" {
					where = " on cluster " + cluster
				}
				return fmt.Errorf("service %s depends on %s, which is disabled%s", s.Name, d, where)
			}
		}
	}
	return nil
}

func parseValuesTemplate(name, values string) error {
	if values == "" {
		return nil
	}
	// The same functions as resource-manager renders with, so that a template using quote or toYaml is accepted.
	if _, err := template.New(name).Funcs(commonutils.SuiteValuesFuncs()).Option("missingkey=error").Parse(values); err != nil {
		return fmt.Errorf("values of %s: %v", name, err)
	}
	return nil
}
