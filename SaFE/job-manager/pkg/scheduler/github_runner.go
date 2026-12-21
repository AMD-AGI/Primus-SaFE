/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/githubapp"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
)

var githubRunnerScope = regexp.MustCompile(`^https://github\.com/([a-z0-9-]+(?:/[a-z0-9_.-]+)?)/?$`)

// reconcileRunnerCleanup requests a bounded retry after the external StatefulSet is gone.
func (r *SchedulerReconciler) reconcileRunnerCleanup(ctx context.Context, w *v1.Workload, apiBase string) bool {
	owner := workload.ExternalRunnerOwner(w)
	if owner == "" || w.DeletionTimestamp.IsZero() || len(w.Spec.Resources) == 0 || w.Spec.Resources[0].Replica <= 0 {
		return false
	}
	match := githubRunnerScope.FindStringSubmatch(strings.ToLower(strings.TrimSpace(w.Spec.Env[common.GithubConfigUrl])))
	if match == nil || strings.HasSuffix(match[1], "/.") || strings.HasSuffix(match[1], "/..") {
		return false
	}
	scope := match[1]
	secret := config.GithubRunnerCleanupSecret(scope)
	if secret == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err := r.removeGithubRunners(ctx, w, apiBase, scope, secret, owner)
	if err == nil {
		return false
	}
	if time.Since(w.DeletionTimestamp.Time) < 5*time.Minute {
		return true
	}
	klog.ErrorS(err, "External GitHub runner cleanup incomplete", "workload", w.Name)
	return false
}

// removeGithubRunners uses only the control-plane App configured for the exact organization or repository.
func (r *SchedulerReconciler) removeGithubRunners(ctx context.Context, w *v1.Workload, apiBase, scope, secretName, owner string) error {
	var secret corev1.Secret
	if err := r.Get(ctx, client.ObjectKey{Namespace: common.PrimusSafeNamespace, Name: secretName}, &secret); err != nil {
		return err
	}
	app := githubapp.Credentials{
		AppID:          string(secret.Data["github_app_id"]),
		InstallationID: string(secret.Data["github_app_installation_id"]),
		PrivateKey:     string(secret.Data["github_app_private_key"]),
	}
	httpClient := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	token, err := app.InstallationToken(ctx, httpClient, apiBase, time.Now())
	if err != nil {
		return err
	}
	prefix := "/orgs/"
	if strings.Contains(scope, "/") {
		prefix = "/repos/"
	}
	api := runnerAPI{client: httpClient, token: token, endpoint: apiBase + prefix + scope + "/actions/runners"}
	var pending error
	for ordinal := 0; ordinal < w.Spec.Resources[0].Replica; ordinal++ {
		name := w.Name + "-" + strconv.Itoa(ordinal)
		if err = api.remove(ctx, name, owner); err != nil {
			pending = err
		}
	}
	return pending
}

type runnerAPI struct {
	client   *http.Client
	token    string
	endpoint string
}

// remove matches the exact StatefulSet pod name and workload UID before deleting by runner ID.
func (api runnerAPI) remove(ctx context.Context, name, owner string) error {
	var result struct {
		Runners []struct {
			ID     int64
			Name   string
			Busy   bool
			Status string
			Labels []struct{ Name string }
		}
	}
	if err := api.request(ctx, http.MethodGet, "?name="+url.QueryEscape(name), &result); err != nil {
		return err
	}
	for _, runner := range result.Runners {
		if runner.ID <= 0 || runner.Name != name {
			continue
		}
		for _, label := range runner.Labels {
			if label.Name != owner {
				continue
			}
			if runner.Busy || runner.Status != "offline" {
				return fmt.Errorf("runner %s is still active", name)
			}
			return api.request(ctx, http.MethodDelete, "/"+strconv.FormatInt(runner.ID, 10), nil)
		}
	}
	return nil
}

// request accepts a missing registration only on deletion, including concurrent removal.
func (api runnerAPI) request(ctx context.Context, method, suffix string, result any) error {
	req, err := http.NewRequestWithContext(ctx, method, api.endpoint+suffix, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+api.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := api.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if method == http.MethodDelete && (resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound) {
		return nil
	}
	if method == http.MethodGet && resp.StatusCode == http.StatusOK {
		return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(result)
	}
	return fmt.Errorf("GitHub runner %s returned HTTP %d", method, resp.StatusCode)
}
