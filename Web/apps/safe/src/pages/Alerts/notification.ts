import type {
  ChannelSpec,
  ChannelType,
  NotificationChannel,
  TemplateFormat,
} from '@/services/alert/type'

export const CHANNEL_TYPES: { value: ChannelType; label: string }[] = [
  { value: 'teams', label: 'Teams' },
  { value: 'webhook', label: 'Webhook' },
  { value: 'email', label: 'E-mail' },
]

/**
 * A channel as read, without what the interface reports about it: what a PUT replaces it with.
 * The address is never read back, and a PUT without `url` keeps it.
 */
export const channelSpecOf = ({
  urlSet,
  urlUnreadable,
  references,
  creationTime,
  ...spec
}: NotificationChannel): ChannelSpec => spec

/**
 * The channel dialog's form. `url` is undefined while the address already set, or one that could
 * not be read, is kept.
 */
export interface ChannelForm {
  name: string
  type: ChannelType
  url?: string
  recipients: string[]
  defaultTemplate: string
  disabled: boolean
  default: boolean
  resourceVersion?: string
}

export const channelFormOf = (c?: NotificationChannel): ChannelForm => ({
  name: c?.name ?? '',
  type: c?.type ?? 'teams',
  url: c?.urlSet || c?.urlUnreadable ? undefined : '',
  recipients: [...(c?.recipients ?? [])],
  defaultTemplate: c?.defaultTemplate ?? '',
  disabled: c?.disabled ?? false,
  default: c?.default ?? false,
  resourceVersion: c?.resourceVersion,
})

/** An e-mail channel has recipients and no address; another sends `url` only to set or replace it. */
export const channelSpecOfForm = (f: ChannelForm): ChannelSpec => ({
  name: f.name.trim(),
  type: f.type,
  ...(f.type === 'email'
    ? { recipients: f.recipients }
    : f.url !== undefined
      ? { url: f.url.trim() }
      : {}),
  ...(f.defaultTemplate ? { defaultTemplate: f.defaultTemplate } : {}),
  disabled: f.disabled,
  default: f.default,
  ...(f.resourceVersion ? { resourceVersion: f.resourceVersion } : {}),
})

/**
 * The variables a template can use, from the interface's template variables. A notification of
 * several alerts holds its first alert's values, but where a note says otherwise.
 */
export const TEMPLATE_VARIABLES: { expr: string; note: string }[] = [
  { expr: '.Title', note: 'Headline: whether the alert is firing or resolved' },
  { expr: '.AlertName', note: 'The alert name' },
  {
    expr: '.Severity',
    note: 'critical, warning or info; the highest, in a notification of several alerts',
  },
  { expr: '.SeverityColor', note: 'Accent colour; green when resolved' },
  { expr: '.Status', note: 'firing or resolved' },
  { expr: '.Source', note: 'A metric rule, a log rule or a node check' },
  { expr: '.Cluster', note: 'The cluster name' },
  {
    expr: '.NodeName',
    note: 'The node name, empty when there is none; up to 10 names and their total, in a notification of several alerts',
  },
  {
    expr: '.WorkloadID',
    note: "The workload's SaFE id, empty when there is none; up to 10 ids and their total, in a notification of several alerts",
  },
  { expr: '.Component', note: 'The failing part, empty when there is none' },
  { expr: '.SubjectKey', note: "The subject's label, e.g. node" },
  { expr: '.SubjectTitle', note: "The subject's display name, e.g. Node" },
  {
    expr: '.SubjectValue',
    note: "The subject's value, e.g. the node name; up to 10 values and their total, in a notification of several alerts",
  },
  {
    expr: '.Message',
    note: "The alert's description; in a notification of several alerts, their count comes before it and their subjects after",
  },
  {
    expr: '.FiredAt',
    note: 'When the alert started firing; the earliest, in a notification of several alerts',
  },
  { expr: '.SentAt', note: 'When this notification was rendered' },
  {
    expr: 'index .Labels "node"',
    note: "A label of the alert; the first alert's, in a notification of several",
  },
  {
    expr: 'index .Annotations "summary"',
    note: "An annotation of the alert; the first alert's, in a notification of several",
  },
]

/** In a JSON template a value is printed with `| json`, so quotes and newlines stay valid JSON. */
export const variableSnippet = (expr: string, format: TemplateFormat) =>
  `{{ ${expr}${format === 'json' ? ' | json' : ''} }}`
