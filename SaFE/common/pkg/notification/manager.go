/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package notification

import (
	"context"
	"fmt"
	"sync"
	"time"

	"k8s.io/klog/v2"

	dbClient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/channel"
	nModel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/model"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic"
)

var (
	singleton *Manager
)

// GetNotificationManager returns the singleton notification manager instance.
func GetNotificationManager() *Manager {
	return singleton
}

// InitNotificationManager initializes the notification manager with configuration.
func InitNotificationManager(ctx context.Context, configFile string) error {
	klog.Infof("Notification manager initializing with config file: %s", configFile)
	conf, err := channel.ReadConfigFromFile(configFile)
	if err != nil {
		return err
	}
	channels, err := channel.InitChannels(ctx, conf)
	if err != nil {
		return err
	}
	topics := topic.NewTopics()
	databaseClient := dbClient.NewClient()
	singleton = &Manager{
		channels: channels,
		topics:   topics,
		dbClient: databaseClient,
	}
	singleton.Start(ctx)
	return nil
}

type Manager struct {
	channels map[string]channel.Channel
	topics   map[string]topic.Topic
	dbClient notificationStore
}

// notificationStore is the notification table.
type notificationStore interface {
	SubmitNotification(ctx context.Context, data *model.Notification) error
	ListUnprocessedNotifications(ctx context.Context) ([]*model.Notification, error)
	UpdateNotification(ctx context.Context, data *model.Notification) error
}

// SubmitNotification submits a notification to be processed and sent.
func (m *Manager) SubmitNotification(ctx context.Context, topic, uid string, data map[string]interface{}) error {
	if t, ok := m.topics[topic]; !ok {
		return nil
	} else {
		if !t.Filter(data) {
			return nil
		}
	}
	notification := &model.Notification{
		Data:      data,
		Topic:     topic,
		UID:       uid,
		CreatedAt: time.Now(),
	}
	return m.dbClient.SubmitNotification(ctx, notification)
}

// Start starts the server and begins processing requests.
func (m *Manager) Start(ctx context.Context) {
	go m.doListenNotifications(ctx)
}

func (m *Manager) doListenNotifications(ctx context.Context) {
	for {
		err := m.listenNotifications(ctx)
		if err != nil {
			klog.Errorf("failed to listen notifications: %v", err)
		}
		select {
		case <-ctx.Done():
			klog.Infof("notification manager stopping")
			return
		default:
		}
		time.Sleep(5 * time.Second)
	}
}

// deliveryWorkers bounds how many destinations are sent delivery records at once, and deliveryTimeout one delivery,
// all its attempts included.
const (
	deliveryWorkers = 4
	deliveryTimeout = time.Minute
)

// listenNotifications sends what is not sent yet. The delivery records are sent apart from the other topics, so a
// notification of another topic that keeps failing does not hold them.
func (m *Manager) listenNotifications(ctx context.Context) error {
	unprocessed, err := m.dbClient.ListUnprocessedNotifications(ctx)
	if err != nil {
		return err
	}
	var records, others []*model.Notification
	for _, n := range unprocessed {
		if _, ok := m.topics[n.Topic].(topic.Recorder); ok {
			records = append(records, n)
		} else {
			others = append(others, n)
		}
	}
	delivered := make(chan error, 1)
	go func() { delivered <- m.deliverAll(ctx, records) }()
	err = m.sendOthers(ctx, others)
	if derr := <-delivered; err == nil {
		err = derr
	}
	return err
}

// deliverAll sends delivery records, those of one destination in the order they were submitted and up to
// deliveryWorkers destinations at once, so one that does not answer delays only its own.
func (m *Manager) deliverAll(ctx context.Context, records []*model.Notification) error {
	var order []string
	byDestination := map[string][]*model.Notification{}
	for _, n := range records {
		key := destinationOf(n)
		if _, ok := byDestination[key]; !ok {
			order = append(order, key)
		}
		byDestination[key] = append(byDestination[key], n)
	}
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	slots := make(chan struct{}, deliveryWorkers)
	for _, key := range order {
		wg.Add(1)
		go func(queue []*model.Notification) {
			defer wg.Done()
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-slots }()
			for _, n := range queue {
				if err := m.deliver(ctx, m.topics[n.Topic].(topic.Recorder), n); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					return
				}
			}
		}(byDestination[key])
	}
	wg.Wait()
	return firstErr
}

// destinationOf is what a delivery record is sent to: its destination, else its channel, else the record alone.
func destinationOf(n *model.Notification) string {
	if d, ok := n.Data["destination"].(string); ok && d != "" {
		return d
	}
	if n.Channel != "" {
		return "channel/" + n.Channel
	}
	return fmt.Sprintf("record/%d", n.ID)
}

// sendOthers sends the notifications of the topics that are not delivery records, until one fails; that one and
// those after it are tried again in the next round.
func (m *Manager) sendOthers(ctx context.Context, notifications []*model.Notification) error {
	for _, notification := range notifications {
		if err := m.SubmitMessage(ctx, notification); err != nil {
			return err
		}
		notification.SentAt = time.Now()
		if err := m.dbClient.UpdateNotification(ctx, notification); err != nil {
			return err
		}
	}
	return nil
}

// SubmitMessage submits a pre-built notification message for delivery.
func (m *Manager) SubmitMessage(ctx context.Context, data *model.Notification) error {
	t, exists := m.topics[data.Topic]
	if !exists {
		return nil
	}
	messages, err := t.BuildMessage(ctx, data.Data)
	if err != nil {
		klog.Errorf("failed to build message for topic %s: %v", data.Topic, err)
		return err
	}
	for _, msg := range messages {
		channelNames := m.resolveChannels(msg)
		for _, chName := range channelNames {
			ch, exists := m.channels[chName]
			if !exists {
				klog.Warningf("channel %s does not exist", chName)
				continue
			}
			if err := ch.Send(ctx, msg); err != nil {
				klog.Errorf("failed to send message to channel %s: %v", chName, err)
				return err
			}
		}
	}
	return nil
}

// Outcomes of a delivery record.
const (
	DeliverySent   = "sent"
	DeliveryFailed = "failed"
)

// deliver sends a delivery record once, within deliveryTimeout, and records the outcome on it; a delivery that
// fails is not tried again. The error is the record's update only.
func (m *Manager) deliver(ctx context.Context, t topic.Recorder, n *model.Notification) error {
	n.Status, n.Error = DeliverySent, ""
	fail := func(err error) {
		n.Status, n.Error = DeliveryFailed, err.Error()
	}
	sendCtx, cancel := context.WithTimeout(ctx, deliveryTimeout)
	defer cancel()
	messages, err := t.BuildMessage(sendCtx, n.Data)
	if err != nil {
		fail(err)
	}
	for _, msg := range messages {
		for _, name := range m.resolveChannels(msg) {
			n.Method = name
			ch, ok := m.channels[name]
			if !ok {
				fail(fmt.Errorf("no %s channel is configured", name))
				continue
			}
			if err := ch.Send(sendCtx, msg); err != nil {
				fail(err)
			}
		}
		if msg.HTTP != nil {
			if n.Data == nil {
				n.Data = model.ExtType{}
			}
			n.Data["statusCode"], n.Data["attempts"] = msg.HTTP.StatusCode, msg.HTTP.Attempts
		}
	}
	if n.Status == DeliveryFailed {
		klog.Warningf("notification %s/%s to %q failed: %s", n.Topic, n.Name, n.Channel, n.Error)
	}
	n.SentAt = time.Now()
	return m.dbClient.UpdateNotification(ctx, n)
}

func (m *Manager) resolveChannels(msg *nModel.Message) []string {
	if _, hasRelay := m.channels[nModel.ChannelEmailRelay]; hasRelay {
		return msg.GetRelayChannels()
	}
	return msg.GetChannels()
}
