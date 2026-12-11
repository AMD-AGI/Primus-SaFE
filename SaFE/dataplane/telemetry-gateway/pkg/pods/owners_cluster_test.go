/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package pods

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/rest"
)

// fakeAPIServer serves discovery for one namespaced kind (kubeflow.org/v1 PyTorchJob) and one cluster-scoped kind
// (example.com/v1 Widget), and the metadata of one object of each. groups counts the reads of the group list, which
// a reset of the discovery cache repeats.
func fakeAPIServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var groups atomic.Int32
	write := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	meta := func(name, uid string) map[string]any {
		return map[string]any{"kind": "PartialObjectMetadata", "apiVersion": "meta.k8s.io/v1",
			"metadata": map[string]any{"name": name, "uid": uid}}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api":
			write(w, map[string]any{"kind": "APIVersions", "versions": []string{"v1"}})
		case "/api/v1":
			write(w, map[string]any{"kind": "APIResourceList", "groupVersion": "v1", "resources": []any{}})
		case "/apis":
			groups.Add(1)
			group := func(name string) map[string]any {
				gv := map[string]any{"groupVersion": name + "/v1", "version": "v1"}
				return map[string]any{"name": name, "versions": []any{gv}, "preferredVersion": gv}
			}
			write(w, map[string]any{"kind": "APIGroupList", "groups": []any{group("kubeflow.org"), group("example.com")}})
		case "/apis/kubeflow.org/v1":
			write(w, map[string]any{"kind": "APIResourceList", "groupVersion": "kubeflow.org/v1", "resources": []any{
				map[string]any{"name": "pytorchjobs", "singularName": "pytorchjob", "namespaced": true, "kind": "PyTorchJob", "verbs": []string{"get"}}}})
		case "/apis/example.com/v1":
			write(w, map[string]any{"kind": "APIResourceList", "groupVersion": "example.com/v1", "resources": []any{
				map[string]any{"name": "widgets", "singularName": "widget", "namespaced": false, "kind": "Widget", "verbs": []string{"get"}}}})
		case "/apis/kubeflow.org/v1/namespaces/team-a/pytorchjobs/train-abc":
			write(w, meta("train-abc", "pj-1"))
		case "/apis/example.com/v1/widgets/w1":
			write(w, meta("w1", "widget-1"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &groups
}

// The metadata getter maps a kind to its resource through discovery and reads a namespaced and a cluster-scoped
// object; a kind discovery does not know resets the discovery cache once and fails, and so does a bad apiVersion.
func TestClusterMetadataReadsObjectsThroughDiscovery(t *testing.T) {
	srv, groups := fakeAPIServer(t)
	get, err := NewMetadataGetter(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	obj, err := get.Get(ctx, "kubeflow.org/v1", "PyTorchJob", "team-a", "train-abc")
	if err != nil || obj.Name != "train-abc" || obj.UID != "pj-1" {
		t.Fatalf("namespaced: %+v, %v", obj, err)
	}
	obj, err = get.Get(ctx, "example.com/v1", "Widget", "team-a", "w1")
	if err != nil || obj.UID != "widget-1" {
		t.Fatalf("cluster-scoped: %+v, %v", obj, err)
	}
	before := groups.Load()
	if _, err := get.Get(ctx, "example.com/v1", "Gadget", "team-a", "g1"); err == nil {
		t.Error("an unknown kind was read")
	}
	if groups.Load() == before {
		t.Error("an unknown kind did not refresh discovery")
	}
	if _, err := get.Get(ctx, "a/b/c", "PyTorchJob", "team-a", "train-abc"); err == nil {
		t.Error("a bad apiVersion was read")
	}
}

func TestNewMetadataGetterFailsOnAConfigWithoutAClient(t *testing.T) {
	_, err := NewMetadataGetter(&rest.Config{Host: "https://192.0.2.1", TLSClientConfig: rest.TLSClientConfig{CAFile: "/no/such/ca.crt"}})
	if err == nil || !strings.Contains(err.Error(), "metadata client") {
		t.Fatalf("error %v", err)
	}
}

func TestNewOwnerResolverDefaultsTheTTL(t *testing.T) {
	if r := NewOwnerResolver(&fakeMetadata{}, 0); r.ttl != DefaultOwnerTTL {
		t.Errorf("ttl = %v, want %v", r.ttl, DefaultOwnerTTL)
	}
	if r := NewOwnerResolver(&fakeMetadata{}, time.Minute); r.ttl != time.Minute {
		t.Errorf("ttl = %v", r.ttl)
	}
}
