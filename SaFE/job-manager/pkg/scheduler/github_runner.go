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
	"regexp"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/githubapp"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/workload"
)

var githubRunnerScope = regexp.MustCompile(`^https://github\.com/([a-z0-9-]+(?:/[a-z0-9_.-]+)?)/?$`)

const runnerCleanupStartedAt = v1.WorkloadPrefix + "runner-cleanup-started-at"

// reconcileRunnerCleanup removes the runners of a deleted GithubRunner from GitHub with the
// GitHub App stored for the workload, once its StatefulSet is gone. It reports whether to
// retry, which is bounded. A workload without an App keeps its registrations, and one that was
// never dispatched has none.
func (r *SchedulerReconciler) reconcileRunnerCleanup(ctx context.Context, w *v1.Workload, apiBase string) bool {
	owner := workload.GithubRunnerOwner(w)
	if !workload.IsCICDGithubRunner(w) || w.DeletionTimestamp.IsZero() ||
		(owner == "" && v1.GetWorkloadDispatchCnt(w) == 0) {
		return false
	}
	match := githubRunnerScope.FindStringSubmatch(strings.ToLower(strings.TrimSpace(w.Spec.Env[common.GithubConfigUrl])))
	if match == nil || strings.HasSuffix(match[1], "/.") || strings.HasSuffix(match[1], "/..") {
		return false
	}
	attempt := time.Now()
	requestCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	app, err := r.githubRunnerApp(requestCtx, w)
	if err == nil {
		if app == nil {
			return false
		}
		err = removeGithubRunners(requestCtx, w.Name, owner, apiBase, match[1], app)
	}
	if err == nil {
		return false
	}
	// Persist the first attempt across reconciles without writing on successful cleanup.
	start, parseErr := time.Parse(time.RFC3339, w.Annotations[runnerCleanupStartedAt])
	if parseErr != nil || start.Before(w.DeletionTimestamp.Time) || start.After(attempt) {
		start = attempt
		updated := w.DeepCopy()
		v1.SetAnnotation(updated, runnerCleanupStartedAt, start.UTC().Format(time.RFC3339Nano))
		if patchErr := r.Patch(ctx, updated, client.MergeFrom(w)); patchErr != nil {
			// Keep finalizer retention bounded even if the timestamp cannot be saved.
			start = w.DeletionTimestamp.Time
		}
	}
	if time.Since(start) < 5*time.Minute {
		return true
	}
	klog.ErrorS(err, "GitHub runner cleanup incomplete", "workload", w.Name)
	return false
}

// githubRunnerApp returns the GitHub App the workload names, or nil without one.
func (r *SchedulerReconciler) githubRunnerApp(ctx context.Context, w *v1.Workload) (*githubapp.Credentials, error) {
	name := v1.GetAnnotation(w, v1.GithubAppSecretIdAnnotation)
	if name == "" {
		return nil, nil
	}
	secret := &corev1.Secret{}
	if err := r.apiReader.Get(ctx, client.ObjectKey{Namespace: common.PrimusSafeNamespace, Name: name}, secret); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if v1.GetLabel(secret, v1.OwnerLabel) != w.Name {
		return nil, nil
	}
	return &githubapp.Credentials{
		AppID:          string(secret.Data["github_app_id"]),
		InstallationID: string(secret.Data["github_app_installation_id"]),
		PrivateKey:     string(secret.Data["github_app_private_key"]),
	}, nil
}

// removeGithubRunners removes the runners of the named workload from an organization or repository.
func removeGithubRunners(ctx context.Context, name, owner, apiBase, scope string, app *githubapp.Credentials) error {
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
	return api.remove(ctx, name, owner)
}

type runnerLabel struct{ Name string }

// registeredOwner returns the owner label among the labels of a runner, or "" without one.
func registeredOwner(labels []runnerLabel) string {
	for _, label := range labels {
		if strings.HasPrefix(label.Name, workload.GithubRunnerOwnerPrefix) {
			return label.Name
		}
	}
	return ""
}

type runnerAPI struct {
	client   *http.Client
	token    string
	endpoint string
}

// remove deletes the runners named after the pods of the workload whose owner label is owner;
// an empty owner stands for registrations without the label. It lists all pages first so
// removals cannot shift later pages.
func (api runnerAPI) remove(ctx context.Context, name, owner string) error {
	const pageSize = 100
	podName := regexp.MustCompile(`^` + regexp.QuoteMeta(name) + `-(0|[1-9][0-9]*)$`)
	var ids []int64
	var pending error
	for page := 1; ; page++ {
		var result struct {
			Total   int `json:"total_count"`
			Runners []struct {
				ID     int64
				Name   string
				Busy   bool
				Status string
				Labels []runnerLabel
			}
		}
		query := fmt.Sprintf("?per_page=%d&page=%d", pageSize, page)
		if err := api.request(ctx, http.MethodGet, query, &result); err != nil {
			return err
		}
		for _, runner := range result.Runners {
			if runner.ID <= 0 || !podName.MatchString(runner.Name) || registeredOwner(runner.Labels) != owner {
				continue
			}
			if runner.Busy || runner.Status != "offline" {
				pending = fmt.Errorf("runner %s is still active", runner.Name)
			} else {
				ids = append(ids, runner.ID)
			}
		}
		if len(result.Runners) < pageSize || page*pageSize >= result.Total {
			break
		}
	}
	for _, id := range ids {
		if err := api.request(ctx, http.MethodDelete, "/"+strconv.FormatInt(id, 10), nil); err != nil {
			pending = err
		}
	}
	return pending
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
