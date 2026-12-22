/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package opensearch

import (
	"fmt"
	"sort"
	"sync"

	"k8s.io/klog/v2"

	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/dataplaneclient"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/robustclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

var (
	mu sync.RWMutex
	// testClients are the clients tests register, which take precedence.
	testClients     = map[string]*SearchClient{}
	robustClientRef *robustclient.Client
	defaultIndex    = "fluentbit-"
	dataplaneCaller string
	// clusterClients returns the client factories the cluster controller keeps, by cluster name.
	clusterClients = commonutils.NewObjectManagerSingleton
)

// GetOpensearchClient returns the log search of a cluster: through robust-api's log proxy while
// the cluster has a robust-api address, so its logs from before the cutover stay readable, else
// through its own dataplane-api. It is nil for a cluster without either, and for every cluster
// without a registered address until robust discovery has synced once, since until then a missing
// address may only be one not registered yet. Clients are not kept: discovery replaces a cluster's
// robust client when its address or token changes, and dropping the address moves the cluster to
// dataplane-api.
func GetOpensearchClient(clusterName string) *SearchClient {
	sc, _ := LookupOpensearchClient(clusterName)
	return sc
}

// NoDataplaneClientError is why a cluster has no search client once robust discovery has synced: it has no
// robust-api address, and no client reaches its dataplane-api.
type NoDataplaneClientError struct {
	Cluster string
	Err     error
}

func (e *NoDataplaneClientError) Error() string {
	return fmt.Sprintf("cluster %q has no robust-api address and no client of its dataplane-api: %v", e.Cluster, e.Err)
}

func (e *NoDataplaneClientError) Unwrap() error { return e.Err }

// LookupOpensearchClient is GetOpensearchClient with the reason when there is no client: a NoDataplaneClientError
// for a cluster whose dataplane-api no client reaches, else an error for no cluster or discovery not synced yet.
func LookupOpensearchClient(clusterName string) (*SearchClient, error) {
	mu.RLock()
	sc, ok := testClients[clusterName]
	rc, index, caller := robustClientRef, defaultIndex, dataplaneCaller
	mu.RUnlock()
	if ok {
		if sc == nil {
			return nil, fmt.Errorf("no search client of cluster %q", clusterName)
		}
		return sc, nil
	}
	cfg := SearchClientConfig{DefaultIndex: index}
	if rc != nil {
		if cc := rc.ForCluster(clusterName); cc != nil {
			return NewClient(cfg, cc), nil
		}
		if !rc.Synced() {
			return nil, fmt.Errorf("robust discovery has not synced yet; cluster %q may still get a robust-api address", clusterName)
		}
	}
	if clusterName == "" {
		return nil, fmt.Errorf("no cluster")
	}
	factory, err := commonutils.GetK8sClientFactory(clusterClients(), clusterName)
	if err != nil {
		return nil, &NoDataplaneClientError{Cluster: clusterName, Err: err}
	}
	dp, err := dataplaneclient.New(factory.ClientSet().CoreV1().RESTClient(), dataplaneclient.Options{Caller: caller})
	if err != nil {
		return nil, &NoDataplaneClientError{Cluster: clusterName, Err: err}
	}
	return NewDataplaneClient(cfg, dp), nil
}

// GetAnyOpensearchClient returns the log search of some cluster: a registered one, else one with a
// robust-api address, else the first, by name, the cluster controller keeps a client for.
func GetAnyOpensearchClient() *SearchClient {
	mu.RLock()
	var names []string
	for name := range testClients {
		names = append(names, name)
	}
	rc := robustClientRef
	mu.RUnlock()
	if len(names) == 0 && rc != nil {
		names = rc.ClusterNames()
	}
	if len(names) == 0 {
		names, _ = clusterClients().GetAll()
	}
	sort.Strings(names)
	for _, name := range names {
		if sc := GetOpensearchClient(name); sc != nil {
			return sc
		}
	}
	return nil
}

func InitRobustClient(rc *robustclient.Client) {
	mu.Lock()
	defer mu.Unlock()
	robustClientRef = rc
	testClients = make(map[string]*SearchClient)
	if prefix := commonconfig.GetOpenSearchIndexPrefix(); prefix != "" {
		defaultIndex = prefix
	}
	klog.Infof("[opensearch] initialized with robust client proxy mode (index prefix: %s)", defaultIndex)
}

// InitDataplaneCaller names the component in the calls to dataplane-api, one of dataplaneclient's
// callers.
func InitDataplaneCaller(caller string) {
	mu.Lock()
	defer mu.Unlock()
	dataplaneCaller = caller
}

func StartDiscover(_ interface{}) error {
	return nil
}
