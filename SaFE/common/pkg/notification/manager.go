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

	// The work of a round goes on in goroutines while the next rounds list the table again: busy are the
	// destinations being sent to, taken the notifications handed out and not yet seen sent, othersBusy whether the
	// other topics are being sent. running counts the goroutines, for tests to wait on.
	mu         sync.Mutex
	busy       map[string]bool
	taken      map[int32]bool
	othersBusy bool
	running    sync.WaitGroup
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
const deliveryWorkers = 4

var deliveryTimeout = time.Minute

// listenNotifications hands out what is not sent yet, and returns without waiting for it: a destination that does
// not answer holds only its own records, never the next listing. The delivery records go to up to deliveryWorkers
// destinations at once, those of one destination in the order they were submitted; the other topics go in one
// goroutine of their own, as before, one at a time until one fails. A notification handed out is not handed out
// again until a listing no longer shows it, so a round never sends one that another round is sending.
func (m *Manager) listenNotifications(ctx context.Context) error {
	unprocessed, err := m.dbClient.ListUnprocessedNotifications(ctx)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.busy == nil {
		m.busy, m.taken = map[string]bool{}, map[int32]bool{}
	}
	listed := make(map[int32]bool, len(unprocessed))
	for _, n := range unprocessed {
		listed[n.ID] = true
	}
	for id := range m.taken {
		if !listed[id] {
			delete(m.taken, id)
		}
	}
	var order []string
	byDestination := map[string][]*model.Notification{}
	var others []*model.Notification
	for _, n := range unprocessed {
		if m.taken[n.ID] {
			continue
		}
		if _, ok := m.topics[n.Topic].(topic.Recorder); !ok {
			others = append(others, n)
			continue
		}
		key := destinationOf(n)
		if m.busy[key] {
			continue
		}
		if _, ok := byDestination[key]; !ok {
			order = append(order, key)
		}
		byDestination[key] = append(byDestination[key], n)
	}
	for _, key := range order {
		if len(m.busy) >= deliveryWorkers {
			break
		}
		queue := byDestination[key]
		m.busy[key] = true
		for _, n := range queue {
			m.taken[n.ID] = true
		}
		m.running.Add(1)
		go func() {
			defer m.running.Done()
			done := m.deliverQueue(ctx, queue)
			m.mu.Lock()
			delete(m.busy, key)
			m.release(queue[done:])
			m.mu.Unlock()
		}()
	}
	if len(others) > 0 && !m.othersBusy {
		m.othersBusy = true
		for _, n := range others {
			m.taken[n.ID] = true
		}
		m.running.Add(1)
		go func() {
			defer m.running.Done()
			done, err := m.sendOthers(ctx, others)
			if err != nil {
				klog.Errorf("failed to send notifications: %v", err)
			}
			m.mu.Lock()
			m.othersBusy = false
			m.release(others[done:])
			m.mu.Unlock()
		}()
	}
	return nil
}

// release lets notifications that were handed out and not recorded be handed out again by the next round; those
// recorded stay taken until a listing no longer shows them, so a listing made before they were recorded cannot hand
// them out twice. The caller holds m.mu.
func (m *Manager) release(notifications []*model.Notification) {
	for _, n := range notifications {
		delete(m.taken, n.ID)
	}
}

// deliverQueue sends one destination's delivery records in order, until a record cannot be updated, and returns how
// many it recorded.
func (m *Manager) deliverQueue(ctx context.Context, queue []*model.Notification) int {
	for i, n := range queue {
		if err := m.deliver(ctx, m.topics[n.Topic].(topic.Recorder), n); err != nil {
			klog.Errorf("failed to record the delivery %s/%s: %v", n.Topic, n.Name, err)
			return i
		}
	}
	return len(queue)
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

// sendOthers sends the notifications of the topics that are not delivery records, until one fails, and returns how
// many it recorded; the caller releases the rest, which the next round hands out again.
func (m *Manager) sendOthers(ctx context.Context, notifications []*model.Notification) (int, error) {
	for i, notification := range notifications {
		if err := m.SubmitMessage(ctx, notification); err != nil {
			return i, err
		}
		notification.SentAt = time.Now()
		if err := m.dbClient.UpdateNotification(ctx, notification); err != nil {
			return i, err
		}
	}
	return len(notifications), nil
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
		finished := true
		for _, name := range m.resolveChannels(msg) {
			n.Method = name
			ch, ok := m.channels[name]
			if !ok {
				fail(fmt.Errorf("no %s channel is configured", name))
				continue
			}
			done, err := sendWithin(sendCtx, ch, msg)
			if err != nil {
				fail(err)
			}
			finished = finished && done
		}
		if msg.HTTP != nil && finished {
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

// sendWithin sends msg through ch and gives up when ctx ends, also for a channel that does not take the context, as
// a direct SMTP send does not. A send given up on goes on in the background and may still deliver; done is false
// then, and msg is not read again.
func sendWithin(ctx context.Context, ch channel.Channel, msg *nModel.Message) (done bool, err error) {
	result := make(chan error, 1)
	go func() { result <- ch.Send(ctx, msg) }()
	select {
	case err := <-result:
		return true, err
	case <-ctx.Done():
		return false, fmt.Errorf("no answer within %s; the message may still go out", deliveryTimeout)
	}
}

func (m *Manager) resolveChannels(msg *nModel.Message) []string {
	if _, hasRelay := m.channels[nModel.ChannelEmailRelay]; hasRelay {
		return msg.GetRelayChannels()
	}
	return msg.GetChannels()
}
