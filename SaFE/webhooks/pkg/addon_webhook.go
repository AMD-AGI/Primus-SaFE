/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"fmt"
	"slices"

	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
)

// AddAddonWebhook registers the Addon validation webhook.
func AddAddonWebhook(mgr ctrlruntime.Manager, server *webhook.Server, decoder admission.Decoder) {
	(*server).Register(generateValidatePath(v1.AddonKind), &webhook.Admission{Handler: &AddonValidator{
		Client:  mgr.GetClient(),
		decoder: decoder,
	}})
}

// AddonValidator keeps Addons that no suite generated off the names AddonSuites generate.
// Who may change the Addons a suite generated is checked by a ValidatingAdmissionPolicy in the chart.
type AddonValidator struct {
	client.Client
	decoder admission.Decoder
}

// Handle validates Addons on creation.
func (v *AddonValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create {
		return admission.Allowed("")
	}
	addon := &v1.Addon{}
	if err := v.decoder.Decode(req, addon); err != nil {
		return handleError(v1.AddonKind, err)
	}
	if v1.HasLabel(addon, v1.AddonSuiteLabel) || addon.Spec.Cluster == nil {
		return admission.Allowed("")
	}
	if err := v.checkSuiteNames(ctx, addon); err != nil {
		return handleError(v1.AddonKind, err)
	}
	return admission.Allowed("")
}

// checkSuiteNames rejects an Addon named like the Addon a suite generates for one of its services on the
// Addon's cluster, when the suite selects that cluster.
func (v *AddonValidator) checkSuiteNames(ctx context.Context, addon *v1.Addon) error {
	cluster := addon.Spec.Cluster.Name
	suites := &v1.AddonSuiteList{}
	if err := v.List(ctx, suites); err != nil {
		return err
	}
	var clusterLabels labels.Set
	for i := range suites.Items {
		suite := &suites.Items[i]
		var service string
		for j := range suite.Spec.Services {
			if v1.SuiteAddonName(cluster, suite.Name, suite.Spec.Services[j].Name) == addon.Name {
				service = suite.Spec.Services[j].Name
				break
			}
		}
		if service == "" {
			continue
		}
		selected := slices.Contains(suite.Spec.Clusters.Names, cluster)
		if s := suite.Spec.Clusters.Selector; s != nil {
			if clusterLabels == nil {
				c := &v1.Cluster{}
				if err := v.Get(ctx, client.ObjectKey{Name: cluster}, c); client.IgnoreNotFound(err) != nil {
					return err
				} else if apierrors.IsNotFound(err) {
					continue
				}
				clusterLabels = labels.Set(c.Labels)
			}
			selector, err := metav1.LabelSelectorAsSelector(s)
			if err != nil {
				return err
			}
			selected = selector.Matches(clusterLabels)
		}
		if selected {
			return commonerrors.NewBadRequest(fmt.Sprintf(
				"Addon %s is the name AddonSuite %s generates for service %s on cluster %s", addon.Name, suite.Name, service, cluster))
		}
	}
	return nil
}
