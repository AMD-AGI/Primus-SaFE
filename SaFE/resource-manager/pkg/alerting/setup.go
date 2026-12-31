/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package alerting

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apis/pkg/client/clientset/versioned"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	commonconfig "github.com/AMD-AIG-AIMA/SAFE/common/pkg/config"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	alerttopic "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic/alert"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

// SetURLResolver lets the alert topic read a channel's address from its Secret. It is set before the notification
// manager starts, so a delivery left pending by the previous leader finds it.
func SetURLResolver(mgr manager.Manager) {
	alerttopic.URLResolver = secretResolver(mgr.GetAPIReader())
}

// Start sends the alerts of the data planes until ctx ends. It runs with the notification manager, on the leader,
// and returns once the notifications gathered when ctx ended are stored, so the manager's graceful shutdown waits
// for them rather than leaving a group recorded in part.
func Start(ctx context.Context, mgr manager.Manager) {
	db := newStore()
	if db == nil {
		klog.Warning("[alert-dispatch] no database: the alerts of the data planes are not sent")
		return
	}
	d := NewDispatcher(mgr.GetClient(), db, factoryClients(commonutils.NewObjectManagerSingleton()), startConfig())
	d.Run(ctx)
}

// startConfig is the default configuration with what the resource-manager's config sets.
func startConfig() Config {
	cfg := DefaultConfig()
	cfg.WorkloadRecipients = commonconfig.IsAlertWorkloadRecipientsEnable()
	cfg.GroupWait = commonconfig.GetAlertGroupWait()
	cfg.Faults = commonconfig.IsFaultNotificationEnable()
	cfg.PlatformNotice = commonconfig.GetPlatformNoticeDefault()
	return cfg
}

// newStore is the notification table; nil without a database.
var newStore = func() store {
	if db := dbclient.NewClient(); db != nil {
		return db
	}
	return nil
}

// factoryClients builds the client of a cluster's Alert objects from the client factory ClusterReconciler keeps for
// it; the factory is the key, since a refresh replaces it.
func factoryClients(objects *commonutils.ObjectManager) clusterClients {
	return func(cluster string) (any, func() (versioned.Interface, error), error) {
		factory, err := commonutils.GetK8sClientFactory(objects, cluster)
		if err != nil {
			return nil, nil, err
		}
		return factory, func() (versioned.Interface, error) {
			cfg := factory.RestConfig()
			if cfg == nil {
				return nil, fmt.Errorf("no REST config")
			}
			return versioned.NewForConfig(cfg)
		}, nil
	}
}

// secretResolver reads a channel's address from its Secret, which must be in the platform's namespace.
func secretResolver(reader client.Reader) func(context.Context, v1.SecretKeyReference) (string, error) {
	return func(ctx context.Context, ref v1.SecretKeyReference) (string, error) {
		if ref.Namespace != common.PrimusSafeNamespace {
			return "", fmt.Errorf("the Secret of a channel must be in %s, not %s", common.PrimusSafeNamespace, ref.Namespace)
		}
		secret := &corev1.Secret{}
		if err := reader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, secret); err != nil {
			return "", err
		}
		value := strings.TrimSpace(string(secret.Data[ref.Key]))
		if value == "" {
			return "", fmt.Errorf("Secret %s has no key %s", ref.Name, ref.Key)
		}
		return value, nil
	}
}
