/*
 * Copyright (C) 2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package clustercert

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"time"

	dbmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	"github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/model"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
)

const (
	// Window is the remaining lifetime of a client certificate under which a failed refresh is notified.
	Window = 30 * 24 * time.Hour
	// dailyWindow is the remaining lifetime under which the notification is repeated every day
	// instead of every week.
	dailyWindow = 7 * 24 * time.Hour
	day         = 24 * time.Hour
	week        = 7 * day
)

// TopicData is the notification data of a data-plane client certificate that SaFE could not
// refresh. NotAfter is zero when the certificate cannot be read. To holds the e-mail addresses of
// the recipients, resolved when the notification is submitted.
type TopicData struct {
	Cluster  string    `json:"cluster"`
	NotAfter time.Time `json:"notAfter"`
	Reason   string    `json:"reason,omitempty"`
	To       []string  `json:"to"`
}

// notificationSubmitter stores a notification for the notification manager to send.
type notificationSubmitter interface {
	SubmitNotification(ctx context.Context, data *dbmodel.Notification) error
}

// Topic builds the e-mail of a client certificate that is not refreshed.
type Topic struct{}

// Name returns the topic name.
func (t *Topic) Name() string {
	return model.TopicClusterClientCert
}

// Filter accepts data that names a cluster and at least one recipient.
func (t *Topic) Filter(data map[string]interface{}) bool {
	topicData := &TopicData{}
	if err := commonutils.TransMapToStruct(data, topicData); err != nil {
		return false
	}
	return topicData.Cluster != "" && len(topicData.To) > 0
}

// BuildMessage renders the e-mail to its recipients.
func (t *Topic) BuildMessage(_ context.Context, data map[string]interface{}) ([]*model.Message, error) {
	topicData := &TopicData{}
	if err := commonutils.TransMapToStruct(data, topicData); err != nil {
		return nil, fmt.Errorf("failed to convert data to TopicData: %w", err)
	}
	if topicData.Cluster == "" || len(topicData.To) == 0 {
		return nil, nil
	}
	content, err := renderEmail(topicData)
	if err != nil {
		return nil, fmt.Errorf("failed to render email template: %w", err)
	}
	return []*model.Message{{
		Email: &model.EmailMessage{
			To:      topicData.To,
			Title:   emailTitle(topicData),
			Content: content,
		},
	}}, nil
}

// UID returns the notification uid of a cluster's client certificate at now. It is the same within
// one notification period: a day when the certificate cannot be read or has less than seven days
// left, and otherwise a week counted from the start of Window.
func UID(cluster string, notAfter, now time.Time) string {
	if notAfter.IsZero() {
		return fmt.Sprintf("cluster-client-cert-%s-unreadable-%s", cluster, now.UTC().Format("2006-01-02"))
	}
	left := notAfter.Sub(now)
	period := ""
	if left < dailyWindow {
		days := left / day
		if left < 0 && left%day != 0 {
			days--
		}
		period = fmt.Sprintf("d%d", days)
	} else {
		elapsed := Window - left
		if elapsed < 0 {
			elapsed = 0
		}
		period = fmt.Sprintf("w%d", elapsed/week)
	}
	return fmt.Sprintf("cluster-client-cert-%s-%d-%s", cluster, notAfter.Unix(), period)
}

// Submit stores the notification for the period of now; data without recipients is not stored.
func Submit(ctx context.Context, db notificationSubmitter, data *TopicData, now time.Time) error {
	if db == nil || data == nil || data.Cluster == "" || len(data.To) == 0 {
		return nil
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	ext := dbmodel.ExtType{}
	if err = json.Unmarshal(raw, &ext); err != nil {
		return err
	}
	return db.SubmitNotification(ctx, &dbmodel.Notification{
		Topic:     model.TopicClusterClientCert,
		UID:       UID(data.Cluster, data.NotAfter, now),
		Data:      ext,
		CreatedAt: now,
	})
}

// validUntil returns the expiry of the certificate in RFC 3339, or "" when it cannot be read.
func validUntil(data *TopicData) string {
	if data.NotAfter.IsZero() {
		return ""
	}
	return data.NotAfter.UTC().Format(time.RFC3339)
}

// emailTitle returns the subject of the e-mail.
func emailTitle(data *TopicData) string {
	if until := validUntil(data); until != "" {
		return fmt.Sprintf("[Primus SaFE] Cluster %s: the client certificate is valid until %s and is not refreshed",
			data.Cluster, until)
	}
	return fmt.Sprintf("[Primus SaFE] Cluster %s: the client certificate cannot be read and is not refreshed", data.Cluster)
}

// emailData is the data of the e-mail template.
type emailData struct {
	Cluster    string
	ValidUntil string
	Reason     string
}

// renderEmail renders the HTML body of the e-mail.
func renderEmail(data *TopicData) (string, error) {
	tmpl, err := template.New("cluster_client_cert").Parse(emailTemplate)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	view := emailData{Cluster: data.Cluster, ValidUntil: validUntil(data), Reason: data.Reason}
	if err = tmpl.Execute(&buf, view); err != nil {
		return "", err
	}
	return buf.String(), nil
}
