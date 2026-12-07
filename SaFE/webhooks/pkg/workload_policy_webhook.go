/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package webhooks

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonpolicy "github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy/migrate"
)

// workloadPolicyOptions selects what WorkloadPolicies and configs may use in this release.
var workloadPolicyOptions = commonpolicy.ValidateOptions{}

// AddWorkloadPolicyWebhook registers the WorkloadPolicy and WorkloadPolicyConfig webhooks.
func AddWorkloadPolicyWebhook(mgr ctrlruntime.Manager, server *webhook.Server, decoder admission.Decoder) {
	(*server).Register(generateValidatePath(v1.WorkloadPolicyKind), &webhook.Admission{Handler: &WorkloadPolicyValidator{
		Client:    mgr.GetClient(),
		apiReader: mgr.GetAPIReader(),
		decoder:   decoder,
	}})
	(*server).Register(generateMutatePath(v1.WorkloadPolicyConfigKind), &webhook.Admission{Handler: &WorkloadPolicyConfigMutator{
		Client:  mgr.GetClient(),
		decoder: decoder,
		now:     time.Now,
	}})
	(*server).Register(generateValidatePath(v1.WorkloadPolicyConfigKind), &webhook.Admission{Handler: &WorkloadPolicyConfigValidator{
		Client:    mgr.GetClient(),
		apiReader: mgr.GetAPIReader(),
		decoder:   decoder,
	}})
}

// WorkloadPolicyValidator checks policies, and keeps the configs that bind a policy valid when
// the policy is changed or deleted.
type WorkloadPolicyValidator struct {
	client.Client
	// apiReader reads without the cache, so a binding committed just before is seen.
	apiReader client.Reader
	decoder   admission.Decoder
}

// Handle validates WorkloadPolicy creations, updates and deletions.
func (v *WorkloadPolicyValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	p := &v1.WorkloadPolicy{}
	var err error
	switch req.Operation {
	case admissionv1.Create, admissionv1.Update:
		if err = v.decoder.Decode(req, p); err != nil {
			break
		}
		if !p.GetDeletionTimestamp().IsZero() {
			return admission.Allowed("")
		}
		err = v.validate(ctx, p)
	case admissionv1.Delete:
		if err = v.decoder.DecodeRaw(req.OldObject, p); err != nil {
			break
		}
		err = v.validateDelete(ctx, p)
	}
	if err != nil {
		return handleError(v1.WorkloadPolicyKind, err)
	}
	return admission.Allowed("")
}

func (v *WorkloadPolicyValidator) validate(ctx context.Context, p *v1.WorkloadPolicy) error {
	if errs := commonpolicy.ValidatePolicy(p, workloadPolicyOptions); len(errs) > 0 {
		return commonerrors.NewBadRequest(utilerrors.NewAggregate(errs).Error())
	}
	referrers, err := v.referrers(ctx, p.Name)
	if err != nil {
		return err
	}
	var errs []error
	for i := range referrers {
		for _, place := range commonpolicy.Placements(&referrers[i], p.Name) {
			errs = append(errs, commonpolicy.PlacementErrors(
				fmt.Sprintf("WorkloadPolicyConfig %s %s.%s", referrers[i].Name, place.Set, place.LevelName()),
				p, place.Set, place.Level)...)
		}
	}
	if len(errs) > 0 {
		return commonerrors.NewBadRequest(utilerrors.NewAggregate(errs).Error())
	}
	return nil
}

// validateDelete rejects deleting a policy that a config still binds.
func (v *WorkloadPolicyValidator) validateDelete(ctx context.Context, p *v1.WorkloadPolicy) error {
	referrers, err := v.referrers(ctx, p.Name)
	if err != nil {
		return err
	}
	if len(referrers) == 0 {
		return nil
	}
	names := make([]string, 0, len(referrers))
	for i := range referrers {
		names = append(names, referrers[i].Name)
	}
	return commonerrors.NewConflict(fmt.Sprintf("WorkloadPolicy %s is bound by WorkloadPolicyConfig %s; unbind it first",
		p.Name, strings.Join(names, ", ")))
}

// referrers lists the configs that bind the named policy.
func (v *WorkloadPolicyValidator) referrers(ctx context.Context, name string) ([]v1.WorkloadPolicyConfig, error) {
	configs := &v1.WorkloadPolicyConfigList{}
	if err := liveReader(v.apiReader, v.Client).List(ctx, configs); err != nil {
		return nil, err
	}
	var referrers []v1.WorkloadPolicyConfig
	for i := range configs.Items {
		if configs.Items[i].GetDeletionTimestamp().IsZero() && configs.Items[i].References(name) {
			referrers = append(referrers, configs.Items[i])
		}
	}
	return referrers, nil
}

// WorkloadPolicyConfigMutator ties a config to its target and marks a workspace config, so
// the workspace's legacy fields are no longer read.
type WorkloadPolicyConfigMutator struct {
	client.Client
	decoder admission.Decoder
	now     func() time.Time
}

// Handle mutates WorkloadPolicyConfig creations and updates.
func (m *WorkloadPolicyConfigMutator) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create && req.Operation != admissionv1.Update {
		return admission.Allowed("")
	}
	c := &v1.WorkloadPolicyConfig{}
	if err := m.decoder.Decode(req, c); err != nil {
		return handleError(v1.WorkloadPolicyConfigKind, err)
	}
	if !c.GetDeletionTimestamp().IsZero() {
		return admission.Allowed("")
	}
	var old *v1.WorkloadPolicyConfig
	if req.Operation == admissionv1.Update {
		old = &v1.WorkloadPolicyConfig{}
		if err := m.decoder.DecodeRaw(req.OldObject, old); err != nil {
			return handleError(v1.WorkloadPolicyConfigKind, err)
		}
	}
	warnings, err := m.mutate(ctx, c, old)
	if err != nil {
		return handleError(v1.WorkloadPolicyConfigKind, err)
	}
	data, err := json.Marshal(c)
	if err != nil {
		return handleError(v1.WorkloadPolicyConfigKind, err)
	}
	resp := admission.PatchResponseFromRaw(req.Object.Raw, data)
	resp.Warnings = warnings
	return resp
}

// mutate sets the owner and the labels of the target, and marks a workspace config as migrated
// for phase a when it has no mark. A mark removed by an update is put back. Creating the config
// of a workspace whose legacy fields are set returns a warning: they stop applying.
func (m *WorkloadPolicyConfigMutator) mutate(ctx context.Context, c, old *v1.WorkloadPolicyConfig) ([]string, error) {
	if old != nil {
		if mark := v1.GetAnnotation(old, v1.WorkloadPolicyMigratedAtAnnotation); mark != "" &&
			v1.GetAnnotation(c, v1.WorkloadPolicyMigratedAtAnnotation) == "" {
			v1.SetAnnotation(c, v1.WorkloadPolicyMigratedAtAnnotation, mark)
		}
	}
	var warnings []string
	switch c.Spec.Target.Kind {
	case v1.WorkloadPolicyTargetCluster:
		cluster := &v1.Cluster{}
		if err := m.Get(ctx, client.ObjectKey{Name: c.Spec.Target.Name}, cluster); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		migrate.SetOwner(c, cluster, v1.ClusterKind)
		v1.SetLabel(c, v1.ClusterIdLabel, cluster.Name)
	case v1.WorkloadPolicyTargetWorkspace:
		ws := &v1.Workspace{}
		if err := m.Get(ctx, client.ObjectKey{Name: c.Spec.Target.Name}, ws); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		migrate.SetOwner(c, ws, v1.WorkspaceKind)
		v1.SetLabel(c, v1.WorkspaceIdLabel, ws.Name)
		v1.SetLabel(c, v1.ClusterIdLabel, ws.Spec.Cluster)
		if c.MigratedPhase() == "" {
			migrate.MarkMigrated(c, v1.WorkloadPolicyMigratedPhaseA, m.now())
		}
		if old == nil {
			if legacy, _ := migrate.PhaseA(ws); len(legacy) > 0 {
				warnings = append(warnings, fmt.Sprintf("the low utilization and idle time fields of workspace %s "+
					"no longer apply; bind policies holding them, e.g. with policy-migrate", ws.Name))
			}
		}
	}
	return warnings, nil
}

// WorkloadPolicyConfigValidator checks WorkloadPolicyConfig creations and updates.
type WorkloadPolicyConfigValidator struct {
	client.Client
	// apiReader reads without the cache, so a policy created just before is seen.
	apiReader client.Reader
	decoder   admission.Decoder
}

// liveReader returns the uncached reader when there is one.
func liveReader(apiReader client.Reader, cached client.Reader) client.Reader {
	if apiReader != nil {
		return apiReader
	}
	return cached
}

// Handle validates WorkloadPolicyConfig creations and updates.
func (v *WorkloadPolicyConfigValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create && req.Operation != admissionv1.Update {
		return admission.Allowed("")
	}
	c := &v1.WorkloadPolicyConfig{}
	if err := v.decoder.Decode(req, c); err != nil {
		return handleError(v1.WorkloadPolicyConfigKind, err)
	}
	if !c.GetDeletionTimestamp().IsZero() {
		return admission.Allowed("")
	}
	if err := v.validate(ctx, c); err != nil {
		return handleError(v1.WorkloadPolicyConfigKind, err)
	}
	return admission.Allowed("")
}

func (v *WorkloadPolicyConfigValidator) validate(ctx context.Context, c *v1.WorkloadPolicyConfig) error {
	var getErr error
	var deleting []string
	lookup := func(name string) *v1.WorkloadPolicy {
		p := &v1.WorkloadPolicy{}
		if err := liveReader(v.apiReader, v.Client).Get(ctx, client.ObjectKey{Name: name}, p); err != nil {
			if !apierrors.IsNotFound(err) && getErr == nil {
				getErr = err
			}
			return nil
		}
		// Updates of a terminating policy skip validation, so it would go while bound.
		if !p.GetDeletionTimestamp().IsZero() && !slices.Contains(deleting, name) {
			deleting = append(deleting, name)
		}
		return p
	}
	errs := commonpolicy.ValidateConfig(c, lookup, workloadPolicyOptions)
	if getErr != nil {
		return getErr
	}
	for _, name := range deleting {
		errs = append(errs, fmt.Errorf("WorkloadPolicy %s is being deleted and cannot be bound", name))
	}
	if len(errs) > 0 {
		return commonerrors.NewBadRequest(utilerrors.NewAggregate(errs).Error())
	}
	var target client.Object
	switch c.Spec.Target.Kind {
	case v1.WorkloadPolicyTargetCluster:
		target = &v1.Cluster{}
	default:
		target = &v1.Workspace{}
	}
	if err := v.Get(ctx, client.ObjectKey{Name: c.Spec.Target.Name}, target); err != nil {
		if apierrors.IsNotFound(err) {
			return commonerrors.NewBadRequest(fmt.Sprintf("spec.target: %s %s does not exist",
				c.Spec.Target.Kind, c.Spec.Target.Name))
		}
		return err
	}
	return nil
}
