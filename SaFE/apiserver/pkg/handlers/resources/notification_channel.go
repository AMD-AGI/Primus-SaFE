/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	apiutils "github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/alerting"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/common"
	dbmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	nchannel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/channel"
	nmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/model"
	alerttopic "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic/alert"
)

const (
	// channelSecretPrefix starts the name of the Secret, in the platform's namespace, that holds a channel's address.
	channelSecretPrefix = "notification-channel-"
	channelSecretKey    = "url"
	// testMessageTimeout keeps a test message within the 10 seconds the console waits, and recordTimeout bounds
	// recording it, on a context of its own, since the test's may have run out.
	testMessageTimeout = 8 * time.Second
	recordTimeout      = 2 * time.Second
)

// testClient posts the test messages; it does not follow redirects, as the channels' deliveries do not.
var testClient = nchannel.NewHTTPClient(testMessageTimeout)

// postTest posts a test message once.
var postTest = func(ctx context.Context, address, contentType, body string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader([]byte(body)))
	if err != nil {
		return 0, nchannel.WithoutAddress(err)
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := testClient.Do(req)
	if err != nil {
		return 0, nchannel.WithoutAddress(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("status %d", resp.StatusCode)
	}
	return resp.StatusCode, nil
}

// ListNotificationChannel lists the channels, without their addresses.
func (h *Handler) ListNotificationChannel(c *gin.Context) { handle(c, h.listNotificationChannel) }

// GetNotificationChannel returns one channel, without its address.
func (h *Handler) GetNotificationChannel(c *gin.Context) { handle(c, h.getNotificationChannel) }

// CreateNotificationChannel creates a channel, writing its address to a Secret of its own.
func (h *Handler) CreateNotificationChannel(c *gin.Context) { handle(c, h.createNotificationChannel) }

// UpdateNotificationChannel replaces a channel; its address is replaced only when the body carries one.
func (h *Handler) UpdateNotificationChannel(c *gin.Context) { handle(c, h.updateNotificationChannel) }

// DeleteNotificationChannel deletes a channel no rule sends to.
func (h *Handler) DeleteNotificationChannel(c *gin.Context) { handle(c, h.deleteNotificationChannel) }

// TestNotificationChannel sends a test message through a channel and waits for it.
func (h *Handler) TestNotificationChannel(c *gin.Context) { handle(c, h.testNotificationChannel) }

// channelSecretName is the name of the Secret that holds a channel's address.
func channelSecretName(channel string) string { return channelSecretPrefix + channel }

// channelReferences are the alert and fault rules that send to a channel, on some cluster at least.
func (h *Handler) channelReferences(ctx context.Context, name string) ([]string, error) {
	rules, faultRules := &v1.AlertRuleList{}, &v1.FaultRuleList{}
	if err := errors.Join(h.List(ctx, rules), h.List(ctx, faultRules)); err != nil {
		return nil, err
	}
	refs := []string{}
	for i := range rules.Items {
		if rules.Items[i].SendsTo(name) {
			refs = append(refs, rules.Items[i].Name)
		}
	}
	for i := range faultRules.Items {
		if faultRules.Items[i].SendsTo(name) {
			refs = append(refs, faultRules.Items[i].Name)
		}
	}
	sort.Strings(refs)
	return refs, nil
}

// channelAddress reads a channel's address; "" when it has none. The Secret is read from the API server, not a
// cache, so the apiserver does not watch every Secret.
func (h *Handler) channelAddress(ctx context.Context, ch *v1.NotificationChannel) (string, error) {
	ref := ch.Spec.URLSecretRef()
	if ref == nil {
		return "", nil
	}
	secret, err := h.clientSet.CoreV1().Secrets(ref.Namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(secret.Data[ref.Key])), nil
}

// listNotificationChannel pages the channels by name, without their addresses.
func (h *Handler) listNotificationChannel(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdminRead(c); err != nil {
		return nil, err
	}
	limit, offset, err := page(c)
	if err != nil {
		return nil, err
	}
	ctx := c.Request.Context()
	channels := &v1.NotificationChannelList{}
	if err := h.List(ctx, channels); err != nil {
		return nil, err
	}
	sort.Slice(channels.Items, func(i, j int) bool { return channels.Items[i].Name < channels.Items[j].Name })
	start, end := pageOf(len(channels.Items), limit, offset)
	items := []view.NotificationChannelItem{}
	for i := start; i < end; i++ {
		item, err := h.cvtToNotificationChannelItem(ctx, &channels.Items[i])
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return view.ListNotificationChannelResponse{TotalCount: len(channels.Items), Items: items}, nil
}

// getNotificationChannel returns one channel, without its address.
func (h *Handler) getNotificationChannel(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdminRead(c); err != nil {
		return nil, err
	}
	ch, err := h.notificationChannel(c)
	if err != nil {
		return nil, err
	}
	return h.cvtToNotificationChannelItem(c.Request.Context(), ch)
}

// notificationChannel is the channel the path names.
func (h *Handler) notificationChannel(c *gin.Context) (*v1.NotificationChannel, error) {
	name := c.GetString(common.Name)
	ch := &v1.NotificationChannel{}
	if err := h.Get(c.Request.Context(), client.ObjectKey{Name: name}, ch); err != nil {
		return nil, notFound(err, v1.NotificationChannelKind, name)
	}
	return ch, nil
}

// parseChannelRequest reads a channel request and checks that its url, when set, is an http or https address.
func parseChannelRequest(c *gin.Context) (*view.NotificationChannelRequest, error) {
	req := &view.NotificationChannelRequest{}
	// The body holds the address, which is not logged.
	if _, err := apiutils.ParseRequestBody(c.Request, req); err != nil {
		klog.ErrorS(err, "failed to parse a notification channel request")
		return nil, err
	}
	if req.URL != "" {
		u, err := url.Parse(req.URL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return nil, commonerrors.NewBadRequest("url is not an http or https address")
		}
	}
	return req, nil
}

// channelSpec is the spec a request asks for. A Teams or webhook channel refers to the Secret named after it,
// unless it already refers to one and keeps its address.
func channelSpec(req *view.NotificationChannelRequest, name string, current *v1.SecretKeyReference) (v1.NotificationChannelSpec, error) {
	spec := v1.NotificationChannelSpec{Type: req.Type, DefaultTemplate: req.DefaultTemplate, Disabled: req.Disabled}
	switch req.Type {
	case v1.NotificationChannelTeams, v1.NotificationChannelWebhook:
		if len(req.Recipients) > 0 {
			return spec, commonerrors.NewBadRequest(fmt.Sprintf("a %s channel has a url, not recipients", req.Type))
		}
		ref := v1.SecretKeyReference{Namespace: common.PrimusSafeNamespace, Name: channelSecretName(name), Key: channelSecretKey}
		if current != nil && req.URL == "" {
			ref = *current
		} else if current == nil && req.URL == "" {
			return spec, commonerrors.NewBadRequest(fmt.Sprintf("a %s channel needs a url", req.Type))
		}
		if req.Type == v1.NotificationChannelTeams {
			spec.Teams = &v1.URLChannel{URLSecretRef: ref}
		} else {
			spec.Webhook = &v1.URLChannel{URLSecretRef: ref}
		}
	case v1.NotificationChannelEmail:
		if req.URL != "" {
			return spec, commonerrors.NewBadRequest("an email channel has recipients, not a url")
		}
		if len(req.Recipients) == 0 {
			return spec, commonerrors.NewBadRequest("an email channel needs recipients")
		}
		spec.Email = &v1.EmailChannel{Recipients: req.Recipients}
	default:
		return spec, commonerrors.NewBadRequest(fmt.Sprintf("type %q is not teams, webhook or email", req.Type))
	}
	return spec, nil
}

// writeChannelSecret writes a channel's address to the Secret named after it, which the channel owns, so it goes
// when the channel does. It never adopts a Secret: one that exists and is not owned by this channel, by its UID, is
// refused, since whoever made it could read and replace the address through it.
func (h *Handler) writeChannelSecret(ctx context.Context, ch *v1.NotificationChannel, address string) error {
	secrets := h.clientSet.CoreV1().Secrets(common.PrimusSafeNamespace)
	name := channelSecretName(ch.Name)
	owner := metav1.OwnerReference{APIVersion: v1.SchemeGroupVersion.String(), Kind: v1.NotificationChannelKind, Name: ch.Name, UID: ch.UID}
	secret, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = secrets.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: common.PrimusSafeNamespace, OwnerReferences: []metav1.OwnerReference{owner}},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{channelSecretKey: []byte(address)},
		}, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			return channelSecretTaken(name)
		}
		return err
	}
	if err != nil {
		return err
	}
	if !ownedBy(secret, ch.UID) {
		return channelSecretTaken(name)
	}
	secret.Data = map[string][]byte{channelSecretKey: []byte(address)}
	_, err = secrets.Update(ctx, secret, metav1.UpdateOptions{})
	return err
}

// ownedBy reports whether obj's owners include the object with uid.
func ownedBy(obj metav1.Object, uid types.UID) bool {
	for _, o := range obj.GetOwnerReferences() {
		if uid != "" && o.UID == uid {
			return true
		}
	}
	return false
}

// channelSecretTaken is the conflict of a Secret under the channel's name that another owner holds, which only a
// platform operator can remove, as the secrets API refuses the name.
func channelSecretTaken(name string) error {
	return commonerrors.NewConflict(fmt.Sprintf("secret %s exists and does not belong to this channel; a platform operator "+
		"has to remove it", name))
}

// createNotificationChannel creates a channel, and its Secret when it has an address; a Secret that cannot be
// written takes the channel back.
func (h *Handler) createNotificationChannel(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	req, err := parseChannelRequest(c)
	if err != nil {
		return nil, err
	}
	if req.Name == "" {
		return nil, commonerrors.NewBadRequest("name is required")
	}
	spec, err := channelSpec(req, req.Name, nil)
	if err != nil {
		return nil, err
	}
	ctx := c.Request.Context()
	ch := &v1.NotificationChannel{ObjectMeta: metav1.ObjectMeta{Name: req.Name}, Spec: spec}
	setChannelDefault(ch, req.Default != nil && *req.Default)
	if err := h.Create(ctx, ch); err != nil {
		return nil, err
	}
	if req.URL != "" {
		if err := h.writeChannelSecret(ctx, ch, req.URL); err != nil {
			if derr := h.Delete(ctx, ch); derr != nil {
				klog.ErrorS(derr, "failed to delete a channel whose address could not be written", "channel", ch.Name)
			}
			return nil, fmt.Errorf("write the address of channel %s: %w", ch.Name, err)
		}
	}
	return h.cvtToNotificationChannelItem(ctx, ch)
}

// updateNotificationChannel replaces a channel. Everything that can refuse the change is checked before the address
// is written: the version the request read, and the update itself as a dry run, admission included, so a refused
// PUT changes neither the Secret nor the channel.
func (h *Handler) updateNotificationChannel(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	ch, err := h.notificationChannel(c)
	if err != nil {
		return nil, err
	}
	req, err := parseChannelRequest(c)
	if err != nil {
		return nil, err
	}
	if req.Name != "" && req.Name != ch.Name {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("the body names channel %s, the path %s", req.Name, ch.Name))
	}
	if req.Type != ch.Spec.Type {
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("type cannot change from %s to %s; create another channel", ch.Spec.Type, req.Type))
	}
	spec, err := channelSpec(req, ch.Name, ch.Spec.URLSecretRef())
	if err != nil {
		return nil, err
	}
	ctx := c.Request.Context()
	// The version the request read is compared by the API server, in the dry run, rather than against this read,
	// which comes from a cache that may not have seen the last write yet.
	if req.ResourceVersion != "" {
		ch.ResourceVersion = req.ResourceVersion
	}
	ch.Spec = spec
	if req.Default != nil {
		setChannelDefault(ch, *req.Default)
	}
	if err := h.Update(ctx, ch.DeepCopy(), client.DryRunAll); err != nil {
		return nil, err
	}
	// The address before the channel: a Secret that cannot be written leaves the channel as it was.
	if req.URL != "" {
		if err := h.writeChannelSecret(ctx, ch, req.URL); err != nil {
			return nil, fmt.Errorf("write the address of channel %s: %w", ch.Name, err)
		}
	}
	if err := h.Update(ctx, ch); err != nil {
		return nil, err
	}
	return h.cvtToNotificationChannelItem(ctx, ch)
}

// setChannelDefault marks a channel as a default one, which the alerts of no AlertRule are sent to, or unmarks it.
func setChannelDefault(ch *v1.NotificationChannel, isDefault bool) {
	if isDefault {
		v1.SetLabel(ch, v1.NotificationChannelDefaultLabel, "true")
	} else {
		v1.RemoveLabel(ch, v1.NotificationChannelDefaultLabel)
	}
}

// deleteNotificationChannel deletes a channel no rule sends to, and the Secret of its address when the channel owns
// it, rather than leave it to the garbage collector: until it is collected, a channel created again under the name
// would find it owned by the old one and be refused.
func (h *Handler) deleteNotificationChannel(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	name := c.GetString(common.Name)
	ctx := c.Request.Context()
	refs, err := h.channelReferences(ctx, name)
	if err != nil {
		return nil, err
	}
	if len(refs) > 0 {
		return nil, referencedError(v1.NotificationChannelKind, name, refs)
	}
	ch := &v1.NotificationChannel{}
	if err := h.Get(ctx, client.ObjectKey{Name: name}, ch); err != nil {
		return nil, notFound(err, v1.NotificationChannelKind, name)
	}
	if err := h.Delete(ctx, ch); err != nil {
		return nil, notFound(err, v1.NotificationChannelKind, name)
	}
	secrets := h.clientSet.CoreV1().Secrets(common.PrimusSafeNamespace)
	if secret, err := secrets.Get(ctx, channelSecretName(name), metav1.GetOptions{}); err == nil && ownedBy(secret, ch.UID) {
		uid := secret.UID
		if err := secrets.Delete(ctx, secret.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}); err != nil &&
			!apierrors.IsNotFound(err) {
			klog.ErrorS(err, "failed to delete the Secret of a deleted channel; the garbage collector will", "channel", name)
		}
	}
	return nil, nil
}

// testNotificationChannel renders the sample alert with the channel's template and sends it: posted once to a Teams
// or webhook channel, queued for a mail channel. The outcome is recorded as a delivery of kind test.
func (h *Handler) testNotificationChannel(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdmin(c); err != nil {
		return nil, err
	}
	ch, err := h.notificationChannel(c)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), testMessageTimeout)
	defer cancel()
	data := alerting.SampleData()
	data.Title, data.AlertName = "[TEST] notification channel "+ch.Name, "test"
	data.SentAt = alertCenterNow().UTC().Format(time.RFC3339)
	format, body := alerting.BuiltinTemplate(ch.Spec.Type)
	if name := ch.Spec.DefaultTemplate; name != "" {
		tmpl := &v1.NotificationTemplate{}
		if err := h.Get(ctx, client.ObjectKey{Name: name}, tmpl); err == nil && tmpl.Spec.ChannelType == ch.Spec.Type {
			format, body = tmpl.Spec.Format, tmpl.Spec.Body
		}
	}
	resp := &view.TestNotificationChannelResponse{}
	method := nmodel.ChannelHTTP
	rendered, err := alerting.Render(format, body, data)
	switch {
	case err != nil:
	case ch.Spec.Type == v1.NotificationChannelEmail:
		method = nmodel.ChannelEmailRelay
		if h.dbClient == nil {
			err = fmt.Errorf("no database to queue the mail in")
		} else {
			err = h.dbClient.CreateEmailOutbox(ctx, &dbmodel.EmailOutbox{Recipients: ch.Spec.Email.Recipients, Subject: data.Title,
				HTMLContent: rendered})
		}
	default:
		var address string
		if address, err = h.channelAddress(ctx, ch); err == nil && address == "" {
			err = fmt.Errorf("the channel has no address")
		}
		if err == nil {
			resp.StatusCode, err = postTest(ctx, address, alerting.ContentType(format), rendered)
		}
	}
	resp.Delivered = err == nil
	if err != nil {
		resp.Error = err.Error()
	}
	h.recordTest(ch, method, resp)
	return resp, nil
}

// recordTest records a test message as a delivery, sent already, within recordTimeout of its own, so a test that
// timed out is recorded too.
func (h *Handler) recordTest(ch *v1.NotificationChannel, method string, resp *view.TestNotificationChannelResponse) {
	if h.dbClient == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	now := alertCenterNow()
	status := "sent"
	if !resp.Delivered {
		status = "failed"
	}
	data := dbmodel.ExtType{"kind": alerttopic.KindTest, "state": v1.AlertStateFiring, "channel": ch.Name,
		"channelType": string(ch.Spec.Type), "statusCode": resp.StatusCode, "attempts": 1}
	if ch.Spec.Email != nil {
		data["recipients"] = ch.Spec.Email.Recipients
	}
	err := h.dbClient.SubmitNotification(ctx, &dbmodel.Notification{
		Topic: nmodel.TopicAlert, UID: "test-" + randomSuffix() + randomSuffix(), Data: data, CreatedAt: now, SentAt: now,
		Kind: alerttopic.KindTest, Channel: ch.Name, Status: status, Method: method, Error: resp.Error,
	})
	if err != nil {
		klog.ErrorS(err, "failed to record a test message", "channel", ch.Name)
	}
}

// cvtToNotificationChannelItem is a channel as the API shows it. A Secret that cannot be read marks the item rather
// than failing it, so one channel does not fail a list.
func (h *Handler) cvtToNotificationChannelItem(ctx context.Context, ch *v1.NotificationChannel) (view.NotificationChannelItem, error) {
	item := view.NotificationChannelItem{Name: ch.Name, Type: ch.Spec.Type, DefaultTemplate: ch.Spec.DefaultTemplate,
		Disabled: ch.Spec.Disabled, Default: v1.GetLabel(ch, v1.NotificationChannelDefaultLabel) == "true",
		CreationTime: formatTime(ch.CreationTimestamp.Time), ResourceVersion: ch.ResourceVersion}
	if ch.Spec.Email != nil {
		item.Recipients = ch.Spec.Email.Recipients
	}
	address, err := h.channelAddress(ctx, ch)
	if err != nil {
		klog.ErrorS(err, "failed to read the address of a notification channel", "channel", ch.Name)
		item.URLUnreadable = true
	}
	item.URLSet = address != ""
	if item.References, err = h.channelReferences(ctx, ch.Name); err != nil {
		return item, err
	}
	return item, nil
}
