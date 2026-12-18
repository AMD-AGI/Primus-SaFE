/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package model

const (
	ChannelEmail      = "email"
	ChannelEmailRelay = "email_relay"
	// ChannelHTTP posts a body to an address: a Teams or webhook NotificationChannel.
	ChannelHTTP = "http"
)

const (
	TopicWorkload        = "workload"
	TopicWorkspaceAccess = "workspace-access"
	// TopicClusterClientCert is the topic of a data-plane client certificate that is not refreshed.
	TopicClusterClientCert = "cluster-client-cert"
	// TopicAlert is the topic of the alert center's notifications: one per alert, state and destination.
	TopicAlert = "alert"
)

type Message struct {
	Email *EmailMessage
	HTTP  *HTTPMessage
}

// GetChannels returns the list of channels for message delivery.
func (m Message) GetChannels() []string {
	channels := []string{}
	if m.Email != nil {
		channels = append(channels, ChannelEmail)
	}
	if m.HTTP != nil {
		channels = append(channels, ChannelHTTP)
	}
	return channels
}

// GetRelayChannels returns relay channel names when email relay is active.
func (m Message) GetRelayChannels() []string {
	channels := []string{}
	if m.Email != nil {
		channels = append(channels, ChannelEmailRelay)
	}
	if m.HTTP != nil {
		channels = append(channels, ChannelHTTP)
	}
	return channels
}

// HTTPMessage is a body posted to an address. StatusCode and Attempts are set by the channel that sent it.
type HTTPMessage struct {
	URL         string
	ContentType string
	Body        string

	StatusCode int
	Attempts   int
}

type EmailMessage struct {
	To      []string
	Title   string
	Content string
}
