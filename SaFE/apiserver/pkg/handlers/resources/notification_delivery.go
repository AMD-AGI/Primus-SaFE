/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package resources

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/AMD-AIG-AIMA/SAFE/apiserver/pkg/handlers/resources/view"
	dbclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client"
	dbmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/database/client/model"
	commonerrors "github.com/AMD-AIG-AIMA/SAFE/common/pkg/errors"
	nmodel "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/model"
	alerttopic "github.com/AMD-AIG-AIMA/SAFE/common/pkg/notification/topic/alert"
)

// deliveryWindow is how far back the delivery records go when the request does not say.
const deliveryWindow = 7 * 24 * time.Hour

// ListNotificationDelivery lists the delivery records of the alert notifications and test messages.
func (h *Handler) ListNotificationDelivery(c *gin.Context) { handle(c, h.listNotificationDelivery) }

// listNotificationDelivery pages the delivery records, newest first, filtered by alert, channel, kind, status and time.
func (h *Handler) listNotificationDelivery(c *gin.Context) (interface{}, error) {
	if err := h.requireSystemAdminRead(c); err != nil {
		return nil, err
	}
	if h.dbClient == nil {
		return nil, commonerrors.NewInternalError("the database is not enabled, so there are no delivery records")
	}
	limit, offset, err := page(c)
	if err != nil {
		return nil, err
	}
	f := dbclient.DeliveryFilter{Name: c.Query("alertId"), Channel: c.Query("channel"), Status: c.Query("status"),
		Kind: c.Query("kind"), Limit: limit, Offset: offset}
	if id := c.Query("faultId"); id != "" {
		f.Name, f.Kind = id, alerttopic.KindFault
	}
	switch f.Status {
	case "", "pending", "sent", "failed", alerttopic.StatusMerged:
	default:
		return nil, commonerrors.NewBadRequest(fmt.Sprintf("status %q is not pending, sent, failed or merged", f.Status))
	}
	if s := c.Query("since"); s != "" {
		if f.Since, err = parseTime("since", s); err != nil {
			return nil, err
		}
	} else {
		f.Since = alertCenterNow().Add(-deliveryWindow)
	}
	if s := c.Query("until"); s != "" {
		if f.Until, err = parseTime("until", s); err != nil {
			return nil, err
		}
	}
	records, total, err := h.dbClient.ListDeliveries(c.Request.Context(), nmodel.TopicAlert, f)
	if err != nil {
		return nil, err
	}
	resp := view.ListNotificationDeliveryResponse{TotalCount: int(total), Items: []view.NotificationDeliveryItem{}}
	for _, n := range records {
		resp.Items = append(resp.Items, cvtToDeliveryItem(n))
	}
	return resp, nil
}

// cvtToDeliveryItem is a delivery record as the API shows it, without the address it was sent to.
func cvtToDeliveryItem(n *dbmodel.Notification) view.NotificationDeliveryItem {
	item := view.NotificationDeliveryItem{ID: strconv.Itoa(int(n.ID)), AlertID: n.Name, Kind: n.Kind, Channel: n.Channel,
		Status: n.Status, Error: n.Error, Time: formatTime(n.CreatedAt)}
	if n.SentAt.IsZero() {
		item.Status = "pending"
	} else {
		item.Time = formatTime(n.SentAt)
	}
	item.State, _ = n.Data["state"].(string)
	item.MergedInto, _ = n.Data["mergedInto"].(string)
	item.StatusCode, item.Attempts = number(n.Data["statusCode"]), number(n.Data["attempts"])
	item.Recipient = strings.Join(stringList(n.Data["recipients"]), ", ")
	item.MergedAlerts = stringList(n.Data["alerts"])
	if n.Kind == alerttopic.KindFault {
		item.AlertID, item.FaultID = "", n.Name
		item.WorkloadID, _ = n.Data["workloadId"].(string)
		item.Notice, _ = n.Data["notice"].(string)
	}
	return item
}

// stringList reads a list of strings of a JSONB value.
func stringList(v interface{}) []string {
	list, _ := v.([]interface{})
	var out []string
	for _, r := range list {
		if s, ok := r.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// number reads a number of a JSONB value, which decodes as a float64.
func number(v interface{}) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	default:
		return 0
	}
}
