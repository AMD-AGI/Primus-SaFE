/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package topic

import (
	"context"

	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/model"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic/alert"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic/clustercert"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic/workload"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic/workspaceaccess"
)

type Topic interface {
	Name() string
	BuildMessage(ctx context.Context, data map[string]interface{}) ([]*model.Message, error)
	Filter(data map[string]interface{}) bool
}

// Recorder is a topic whose notifications are delivery records: each is sent once and its outcome, sent or failed,
// is recorded on it, rather than the manager trying it again until it is sent.
type Recorder interface {
	Topic
	RecordsDelivery()
}

// NewTopics creates and returns all supported notification topics.
func NewTopics() map[string]Topic {
	topics := make(map[string]Topic)
	workloadTopic := &workload.Topic{}
	topics[workloadTopic.Name()] = workloadTopic
	workspaceAccessTopic := &workspaceaccess.Topic{}
	topics[workspaceAccessTopic.Name()] = workspaceAccessTopic
	clusterCertTopic := &clustercert.Topic{}
	topics[clusterCertTopic.Name()] = clusterCertTopic
	alertTopic := &alert.Topic{}
	topics[alertTopic.Name()] = alertTopic

	return topics
}
