/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"fmt"

	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

// AddAddonWebhook registers the Addon validation webhook.
func AddAddonWebhook(mgr ctrlruntime.Manager, server *webhook.Server, decoder admission.Decoder) {
	(*server).Register(generateValidatePath(v1.AddonKind), &webhook.Admission{Handler: &AddonValidator{
		Client:  mgr.GetClient(),
		decoder: decoder,
	}})
}

// AddonValidator keeps Addons that no suite generated off the names and helm releases AddonSuites generate.
// Who may change the Addons a suite generated is checked by a ValidatingAdmissionPolicy in the chart.
type AddonValidator struct {
	client.Client
	decoder admission.Decoder
}

// Handle validates Addons on creation, on an update that moves one onto another cluster or release, and on one that
// drops the keep-release annotation a suite relies on.
func (v *AddonValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create && req.Operation != admissionv1.Update {
		return admission.Allowed("")
	}
	addon := &v1.Addon{}
	if err := v.decoder.Decode(req, addon); err != nil {
		return handleError(v1.AddonKind, err)
	}
	if v1.HasLabel(addon, v1.AddonSuiteLabel) || addon.Spec.Cluster == nil {
		return admission.Allowed("")
	}
	if req.Operation == admissionv1.Update {
		old := &v1.Addon{}
		if err := v.decoder.DecodeRaw(req.OldObject, old); err != nil {
			return handleError(v1.AddonKind, err)
		}
		if err := v.checkKeepRelease(ctx, old, addon); err != nil {
			return handleError(v1.AddonKind, err)
		}
		// Only a move matters: an Addon that already drives its release keeps it, and the status updates of
		// the Addon controller must not be refused by a suite that was written after it.
		if old.Spec.Cluster != nil && old.Spec.Cluster.Name == addon.Spec.Cluster.Name &&
			commonutils.AddonRelease(old) == commonutils.AddonRelease(addon) {
			return admission.Allowed("")
		}
	}
	if err := v.checkSuiteNames(ctx, addon); err != nil {
		return handleError(v1.AddonKind, err)
	}
	return admission.Allowed("")
}

// checkSuiteNames rejects an Addon that takes, on its cluster, the name or the helm release of a service of a suite
// that selects that cluster: two Addons on one release upgrade it back and forth, and deleting either uninstalls it.
func (v *AddonValidator) checkSuiteNames(ctx context.Context, addon *v1.Addon) error {
	cluster := addon.Spec.Cluster.Name
	release := commonutils.AddonRelease(addon)
	suites := &v1.AddonSuiteList{}
	if err := v.List(ctx, suites); err != nil {
		return err
	}
	selects := clusterSelection(v.Client, cluster)
	for i := range suites.Items {
		suite := &suites.Items[i]
		for j := range suite.Spec.Services {
			service := &suite.Spec.Services[j]
			sameName := v1.SuiteAddonName(cluster, suite.Name, service.Name) == addon.Name
			sameRelease := release != "" && release == v1.SuiteRelease(cluster, suite.Spec.ServiceNamespace(service), service.Name) &&
				suite.Spec.EnabledOn(service, cluster)
			if !sameName && !sameRelease {
				continue
			}
			selected, err := selects(ctx, &suite.Spec.Clusters)
			if err != nil {
				return err
			}
			if !selected {
				break
			}
			if sameName {
				return commonerrors.NewBadRequest(fmt.Sprintf(
					"Addon %s is the name AddonSuite %s generates for service %s on cluster %s", addon.Name, suite.Name, service.Name, cluster))
			}
			return commonerrors.NewBadRequest(fmt.Sprintf("Addon %s would drive helm release %s/%s on cluster %s, which AddonSuite %s installs",
				addon.Name, suite.Spec.ServiceNamespace(service), service.Name, cluster, suite.Name))
		}
	}
	return nil
}

// checkKeepRelease refuses to drop primus-safe.addon.keep-release from an Addon whose release a suite selecting its
// cluster waits to take over: the suite was admitted because of the annotation, and deleting the Addon without it
// would uninstall the release the suite is about to adopt.
func (v *AddonValidator) checkKeepRelease(ctx context.Context, old, addon *v1.Addon) error {
	if v1.GetAnnotation(old, v1.AddonKeepReleaseAnnotation) != v1.TrueStr ||
		v1.GetAnnotation(addon, v1.AddonKeepReleaseAnnotation) == v1.TrueStr || old.Spec.Cluster == nil {
		return nil
	}
	cluster := old.Spec.Cluster.Name
	release := commonutils.AddonRelease(old)
	suites := &v1.AddonSuiteList{}
	if err := v.List(ctx, suites); err != nil {
		return err
	}
	selects := clusterSelection(v.Client, cluster)
	owner := v1.GetLabel(old, v1.AddonSuiteLabel)
	for i := range suites.Items {
		suite := &suites.Items[i]
		// The Addon's own suite installs the release through this Addon and waits for nothing; a suite being deleted
		// takes nothing over.
		if suite.Name == owner || !suite.DeletionTimestamp.IsZero() {
			continue
		}
		for j := range suite.Spec.Services {
			service := &suite.Spec.Services[j]
			if release != v1.SuiteRelease(cluster, suite.Spec.ServiceNamespace(service), service.Name) ||
				!suite.Spec.EnabledOn(service, cluster) {
				continue
			}
			selected, err := selects(ctx, &suite.Spec.Clusters)
			if err != nil {
				return err
			}
			if selected {
				return commonerrors.NewBadRequest(fmt.Sprintf(
					"Addon %s hands helm release %s/%s over to AddonSuite %s, which waits for it; %s stays until the Addon is deleted or the suite no longer installs the release",
					old.Name, suite.Spec.ServiceNamespace(service), service.Name, suite.Name, v1.AddonKeepReleaseAnnotation))
			}
		}
	}
	return nil
}

// clusterSelection returns a function that reports whether a suite's selector selects the cluster. The cluster is
// read once, when a label selector first needs its labels; a cluster that does not exist is selected by no selector.
func clusterSelection(cli client.Client, cluster string) func(context.Context, *v1.SuiteClusterSelector) (bool, error) {
	var clusterLabels labels.Set
	var missing bool
	return func(ctx context.Context, sel *v1.SuiteClusterSelector) (bool, error) {
		if sel.Selector != nil && clusterLabels == nil && !missing {
			c := &v1.Cluster{}
			if err := cli.Get(ctx, client.ObjectKey{Name: cluster}, c); apierrors.IsNotFound(err) {
				missing = true
			} else if err != nil {
				return false, err
			}
			clusterLabels = labels.Set(c.Labels)
		}
		if sel.Selector != nil && missing {
			return false, nil
		}
		return sel.Selects(cluster, clusterLabels)
	}
}
