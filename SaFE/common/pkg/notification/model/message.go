/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package model

const (
	ChannelEmail      = "email"
	ChannelEmailRelay = "email_relay"
)

const (
	TopicWorkload        = "workload"
	TopicWorkspaceAccess = "workspace-access"
	// TopicClusterClientCert is the topic of a data-plane client certificate that is not refreshed.
	TopicClusterClientCert = "cluster-client-cert"
)

type Message struct {
	Email *EmailMessage
}

// GetChannels returns the list of channels for message delivery.
func (m Message) GetChannels() []string {
	channels := []string{}
	if m.Email != nil {
		channels = append(channels, ChannelEmail)
	}
	return channels
}

// GetRelayChannels returns relay channel names when email relay is active.
func (m Message) GetRelayChannels() []string {
	channels := []string{}
	if m.Email != nil {
		channels = append(channels, ChannelEmailRelay)
	}
	return channels
}

type EmailMessage struct {
	To      []string
	Title   string
	Content string
}
