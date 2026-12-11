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
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	commonpolicy "github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/policy/migrate"
)

// policyOptions selects what Policies and configs may use in this release. The rules and levels of
// phase b are accepted so the Qos can be migrated before workload.policy_quota_enable reads them.
var policyOptions = commonpolicy.ValidateOptions{PhaseB: true}

// currentPolicyOptions is policyOptions with the switches of the config.
func currentPolicyOptions() commonpolicy.ValidateOptions {
	opts := policyOptions
	opts.MaxRuntime = opts.MaxRuntime || commonconfig.IsWorkloadPolicyMaxRuntimeEnable()
	return opts
}

// AddPolicyWebhook registers the Policy and PolicyConfig webhooks.
func AddPolicyWebhook(mgr ctrlruntime.Manager, server *webhook.Server, decoder admission.Decoder) {
	(*server).Register(generateValidatePath(v1.PolicyKind), &webhook.Admission{Handler: &PolicyValidator{
		Client:    mgr.GetClient(),
		apiReader: mgr.GetAPIReader(),
		decoder:   decoder,
	}})
	(*server).Register(generateMutatePath(v1.PolicyConfigKind), &webhook.Admission{Handler: &PolicyConfigMutator{
		Client:  mgr.GetClient(),
		decoder: decoder,
		now:     time.Now,
	}})
	(*server).Register(generateValidatePath(v1.PolicyConfigKind), &webhook.Admission{Handler: &PolicyConfigValidator{
		Client:    mgr.GetClient(),
		apiReader: mgr.GetAPIReader(),
		decoder:   decoder,
	}})
}

// PolicyValidator checks policies, and keeps the configs that bind a policy valid when
// the policy is changed or deleted.
type PolicyValidator struct {
	client.Client
	// apiReader reads without the cache, so a binding committed just before is seen.
	apiReader client.Reader
	decoder   admission.Decoder
}

// Handle validates Policy creations, updates and deletions.
func (v *PolicyValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	p := &v1.Policy{}
	var err error
	switch req.Operation {
	case admissionv1.Create, admissionv1.Update:
		if err = v.decoder.Decode(req, p); err != nil {
			break
		}
		if !p.GetDeletionTimestamp().IsZero() {
			return admission.Allowed("")
		}
		var old *v1.Policy
		if req.Operation == admissionv1.Update {
			old = &v1.Policy{}
			if err = v.decoder.DecodeRaw(req.OldObject, old); err != nil {
				break
			}
		}
		if err = validatePersonalWriter(p, req.UserInfo.Username); err != nil {
			break
		}
		err = v.validate(ctx, p, old)
	case admissionv1.Delete:
		if err = v.decoder.DecodeRaw(req.OldObject, p); err != nil {
			break
		}
		err = v.validateDelete(ctx, p)
	}
	if err != nil {
		return handleError(v1.PolicyKind, err)
	}
	return admission.Allowed("")
}

// validate checks a new or updated policy. A policy that already set maxRuntime may keep it
// after workload.policy_max_runtime_enable is turned off, so it stays editable on a rollback.
func (v *PolicyValidator) validate(ctx context.Context, p, old *v1.Policy) error {
	opts := currentPolicyOptions()
	if old != nil && old.Spec.Rules.MaxRuntime != nil {
		opts.MaxRuntime = true
	}
	errs := commonpolicy.ValidatePolicy(p, opts)
	errs = append(errs, commonpolicy.LabelErrors(p)...)
	if len(errs) > 0 {
		return commonerrors.NewBadRequest(utilerrors.NewAggregate(errs).Error())
	}
	referrers, err := v.referrers(ctx, p.Name)
	if err != nil {
		return err
	}
	for i := range referrers {
		for _, place := range commonpolicy.Placements(&referrers[i], p.Name) {
			errs = append(errs, commonpolicy.PlacementErrors(
				fmt.Sprintf("PolicyConfig %s %s.%s", referrers[i].Name, place.Set, place.LevelName()),
				p, place.Set, place.Level)...)
		}
	}
	if p.IsTier() {
		tierErrs, err := v.validateTier(ctx, p, referrers)
		if err != nil {
			return err
		}
		errs = append(errs, tierErrs...)
	}
	if len(errs) > 0 {
		return commonerrors.NewBadRequest(utilerrors.NewAggregate(errs).Error())
	}
	return nil
}

// validateTier checks that a shared tier's name is not taken by another tier offered in the same
// cluster, and that no position binding the tier holds another tier.
func (v *PolicyValidator) validateTier(ctx context.Context, p *v1.Policy, referrers []v1.PolicyConfig) ([]error, error) {
	list := &v1.PolicyList{}
	if err := liveReader(v.apiReader, v.Client).List(ctx, list); err != nil {
		return nil, err
	}
	policies := make(map[string]*v1.Policy, len(list.Items)+1)
	var errs []error
	for i := range list.Items {
		other := &list.Items[i]
		policies[other.Name] = other
		if commonpolicy.TierNameClash(p, other) {
			errs = append(errs, fmt.Errorf("spec.tier.name: %s is already the name of tier %s in the same cluster",
				p.Spec.Tier.Name, other.Name))
		}
	}
	policies[p.Name] = p
	lookup := func(name string) *v1.Policy { return policies[name] }
	for i := range referrers {
		for _, err := range commonpolicy.TierPositionErrors(&referrers[i], lookup) {
			errs = append(errs, fmt.Errorf("PolicyConfig %s %v", referrers[i].Name, err))
		}
	}
	return errs, nil
}

// platformUserPrefix is the user name prefix of the service accounts of the platform's namespace,
// which the apiserver runs as.
const platformUserPrefix = "system:serviceaccount:" + common.PrimusSafeNamespace + ":"

// validatePersonalWriter refuses a personal policy written by anyone but the platform.
func validatePersonalWriter(p *v1.Policy, username string) error {
	if !p.IsPersonal() || strings.HasPrefix(username, platformUserPrefix) {
		return nil
	}
	return commonerrors.NewForbidden(fmt.Sprintf("Policy %s: personal policies are written by the platform only", p.Name))
}

// validateDelete rejects deleting a policy that a config still binds.
func (v *PolicyValidator) validateDelete(ctx context.Context, p *v1.Policy) error {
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
	return commonerrors.NewConflict(fmt.Sprintf("Policy %s is bound by PolicyConfig %s; unbind it first",
		p.Name, strings.Join(names, ", ")))
}

// referrers lists the configs that bind the named policy.
func (v *PolicyValidator) referrers(ctx context.Context, name string) ([]v1.PolicyConfig, error) {
	configs := &v1.PolicyConfigList{}
	if err := liveReader(v.apiReader, v.Client).List(ctx, configs); err != nil {
		return nil, err
	}
	var referrers []v1.PolicyConfig
	for i := range configs.Items {
		if configs.Items[i].GetDeletionTimestamp().IsZero() && configs.Items[i].References(name) {
			referrers = append(referrers, configs.Items[i])
		}
	}
	return referrers, nil
}

// PolicyConfigMutator ties a config to its target and marks a workspace config, so
// the workspace's legacy fields are no longer read.
type PolicyConfigMutator struct {
	client.Client
	decoder admission.Decoder
	now     func() time.Time
}

// Handle mutates PolicyConfig creations and updates.
func (m *PolicyConfigMutator) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create && req.Operation != admissionv1.Update {
		return admission.Allowed("")
	}
	c := &v1.PolicyConfig{}
	if err := m.decoder.Decode(req, c); err != nil {
		return handleError(v1.PolicyConfigKind, err)
	}
	if !c.GetDeletionTimestamp().IsZero() {
		return admission.Allowed("")
	}
	var old *v1.PolicyConfig
	if req.Operation == admissionv1.Update {
		old = &v1.PolicyConfig{}
		if err := m.decoder.DecodeRaw(req.OldObject, old); err != nil {
			return handleError(v1.PolicyConfigKind, err)
		}
	}
	warnings, err := m.mutate(ctx, c, old)
	if err != nil {
		return handleError(v1.PolicyConfigKind, err)
	}
	data, err := json.Marshal(c)
	if err != nil {
		return handleError(v1.PolicyConfigKind, err)
	}
	resp := admission.PatchResponseFromRaw(req.Object.Raw, data)
	resp.Warnings = warnings
	return resp
}

// mutate sets the owner and the labels of the target, and marks a workspace config as migrated
// for phase a when it has no mark. A mark removed by an update is put back. Creating the config
// of a workspace whose legacy fields are set returns a warning: they stop applying.
func (m *PolicyConfigMutator) mutate(ctx context.Context, c, old *v1.PolicyConfig) ([]string, error) {
	if old != nil {
		for _, key := range []string{v1.PolicyMigratedAtAnnotation, v1.PolicyRuntimeMigratedAtAnnotation} {
			if mark := v1.GetAnnotation(old, key); mark != "" && v1.GetAnnotation(c, key) == "" {
				v1.SetAnnotation(c, key, mark)
			}
		}
	}
	var warnings []string
	switch c.Spec.Target.Kind {
	case v1.PolicyTargetCluster:
		cluster := &v1.Cluster{}
		if err := m.Get(ctx, client.ObjectKey{Name: c.Spec.Target.Name}, cluster); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		migrate.SetOwner(c, cluster, v1.ClusterKind)
		v1.SetLabel(c, v1.ClusterIdLabel, cluster.Name)
	case v1.PolicyTargetWorkspace:
		ws := &v1.Workspace{}
		if err := m.Get(ctx, client.ObjectKey{Name: c.Spec.Target.Name}, ws); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		migrate.SetOwner(c, ws, v1.WorkspaceKind)
		v1.SetLabel(c, v1.WorkspaceIdLabel, ws.Name)
		v1.SetLabel(c, v1.ClusterIdLabel, ws.Spec.Cluster)
		if c.MigratedPhase() == "" {
			migrate.MarkMigrated(c, v1.PolicyMigratedPhaseA, m.now())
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

// PolicyConfigValidator checks PolicyConfig creations and updates.
type PolicyConfigValidator struct {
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

// Handle validates PolicyConfig creations and updates.
func (v *PolicyConfigValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create && req.Operation != admissionv1.Update {
		return admission.Allowed("")
	}
	c := &v1.PolicyConfig{}
	if err := v.decoder.Decode(req, c); err != nil {
		return handleError(v1.PolicyConfigKind, err)
	}
	if !c.GetDeletionTimestamp().IsZero() {
		return admission.Allowed("")
	}
	if err := v.validate(ctx, c); err != nil {
		return handleError(v1.PolicyConfigKind, err)
	}
	return admission.Allowed("")
}

func (v *PolicyConfigValidator) validate(ctx context.Context, c *v1.PolicyConfig) error {
	var getErr error
	var deleting []string
	lookup := func(name string) *v1.Policy {
		p := &v1.Policy{}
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
	errs := commonpolicy.ValidateConfig(c, lookup, currentPolicyOptions())
	if getErr != nil {
		return getErr
	}
	for _, name := range deleting {
		errs = append(errs, fmt.Errorf("Policy %s is being deleted and cannot be bound", name))
	}
	if len(errs) > 0 {
		return commonerrors.NewBadRequest(utilerrors.NewAggregate(errs).Error())
	}
	var target client.Object
	switch c.Spec.Target.Kind {
	case v1.PolicyTargetCluster:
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
