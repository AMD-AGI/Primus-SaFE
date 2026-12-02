/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"fmt"
	"slices"
	"text/template"

	admissionv1 "k8s.io/api/admission/v1"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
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
func (v *AddonSuiteValidator) Handle(_ context.Context, req admission.Request) admission.Response {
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
	if err := validateAddonSuiteSpec(&suite.Spec); err != nil {
		return handleError(v1.AddonSuiteKind, commonerrors.NewBadRequest(err.Error()))
	}
	return admission.Allowed("")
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
	if _, err := template.New(name).Option("missingkey=error").Parse(values); err != nil {
		return fmt.Errorf("values of %s: %v", name, err)
	}
	return nil
}
