import request from '@/services/request'
import type { AxiosRequestConfig } from 'axios'
import type {
  AlertDetail,
  AlertFilter,
  AlertQuery,
  AlertRule,
  AlertRuleQuery,
  AlertRuleSpec,
  AlertSummary,
  ChannelSpec,
  ChannelTestResp,
  DeliveryItem,
  DeliveryQuery,
  ListAlertsResp,
  ListParams,
  ListResp,
  ListSilencesResp,
  NotificationChannel,
  NotificationTemplate,
  PreviewTemplateReq,
  PreviewTemplateResp,
  SilenceQuery,
  SilenceSpec,
  TemplateSpec,
  ValidateRuleResp,
} from './type'

const path = (base: string, name: string) => `${base}/${encodeURIComponent(name)}`

// Alerts are read from each cluster's data plane.

// A cluster that cannot be read is reported in `unavailableClusters`, not as a failed request.
export const listAlerts = (params: AlertQuery): Promise<ListAlertsResp> =>
  request.get('/alerts', { params })

export const getAlertSummary = (
  params: AlertFilter,
  config?: AxiosRequestConfig,
): Promise<AlertSummary> => request.get('/alerts/summary', { params, ...config })

/**
 * The alert as it fired in the range. One that did not fire in it, or that the user may not see,
 * answers 404, so the detail page says "not found" in place.
 */
export const getAlert = (
  id: string,
  range: Pick<AlertFilter, 'since' | 'until'>,
): Promise<AlertDetail> =>
  request.get(path('/alerts', id), { params: range, dataPlaneRead: true, silentStatuses: [404] })

// Rules

export const listAlertRules = (params?: AlertRuleQuery): Promise<ListResp<AlertRule>> =>
  request.get('/alert-rules', { params })

export const getAlertRule = (name: string): Promise<AlertRule> =>
  request.get(path('/alert-rules', name))

export const createAlertRule = (data: AlertRuleSpec): Promise<AlertRule> =>
  request.post('/alert-rules', data)

/** Replaces the whole rule; enabling and disabling is a replace with `disabled` changed. */
export const replaceAlertRule = (data: AlertRuleSpec): Promise<AlertRule> =>
  request.put(path('/alert-rules', data.name), data)

export const deleteAlertRule = (name: string): Promise<unknown> =>
  request.delete(path('/alert-rules', name))

/** `sample` is an example log line or event field a log rule's pattern is tried on. */
export const validateAlertRule = (
  data: AlertRuleSpec & { sample?: string },
): Promise<ValidateRuleResp> => request.post('/alert-rules/validate', data)

// Silences

export const listSilences = (params?: SilenceQuery): Promise<ListSilencesResp> =>
  request.get('/alert-silences', { params })

export const createSilence = (data: SilenceSpec): Promise<unknown> =>
  request.post('/alert-silences', data)

/** Ends the silence now and keeps its record. */
export const expireSilence = (name: string): Promise<unknown> =>
  request.post(`${path('/alert-silences', name)}/expire`)

export const deleteSilence = (name: string): Promise<unknown> =>
  request.delete(path('/alert-silences', name))

// Notification channels

export const listChannels = (params?: ListParams): Promise<ListResp<NotificationChannel>> =>
  request.get('/notification-channels', { params })

export const getChannel = (name: string): Promise<NotificationChannel> =>
  request.get(path('/notification-channels', name))

export const createChannel = (data: ChannelSpec): Promise<NotificationChannel> =>
  request.post('/notification-channels', data)

export const replaceChannel = (data: ChannelSpec): Promise<NotificationChannel> =>
  request.put(path('/notification-channels', data.name), data)

/** A channel that rules still reference answers 409, which the page shows with the rules. */
export const deleteChannel = (name: string): Promise<unknown> =>
  request.delete(path('/notification-channels', name), { silentStatuses: [409] })

/** Sends a fixed test message and answers once it is sent or has failed. */
export const testChannel = (name: string): Promise<ChannelTestResp> =>
  request.post(`${path('/notification-channels', name)}/test`)

// Notification templates

export const listTemplates = (params?: ListParams): Promise<ListResp<NotificationTemplate>> =>
  request.get('/notification-templates', { params })

export const getTemplate = (name: string): Promise<NotificationTemplate> =>
  request.get(path('/notification-templates', name))

export const createTemplate = (data: TemplateSpec): Promise<NotificationTemplate> =>
  request.post('/notification-templates', data)

export const replaceTemplate = (data: TemplateSpec): Promise<NotificationTemplate> =>
  request.put(path('/notification-templates', data.name), data)

/** A template that channels or rules still reference answers 409, which the page shows with them. */
export const deleteTemplate = (name: string): Promise<unknown> =>
  request.delete(path('/notification-templates', name), { silentStatuses: [409] })

/** Renders an unsaved template. */
export const previewTemplate = (data: PreviewTemplateReq): Promise<PreviewTemplateResp> =>
  request.post('/notification-templates/preview', data)

// Sending records

export const listDeliveries = (params?: DeliveryQuery): Promise<ListResp<DeliveryItem>> =>
  request.get('/notification-deliveries', { params })
