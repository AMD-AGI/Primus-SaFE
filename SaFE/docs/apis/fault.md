# Fault API

## Overview

Fault is the core object for recording system node failures, featuring a unique identifier (ID) and associated handling actions (e.g., tainting). It is automatically generated either by node-agent reports or Kubernetes node status changes, ensuring timely tracking and response to node issues.

An alert rule with a `fault` block makes faults too (`source` is `alert`): one per rule and node, however many alerts the rule has there. Such a fault isolates its node, unless a limit or the node's kind keeps it from doing so, and ends when its alerts have been resolved for 5 minutes.

## API List

### 1. List Faults

**Endpoint**: `GET /api/v1/faults`

**Authentication Required**: Yes

**Query Parameters**:

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| offset | int | No | Pagination offset, default 0 |
| limit | int | No | Records per page, default 100 |
| sortBy | string | No | Sort field, default creationTime |
| order | string | No | Sort order: desc/asc, default desc |
| nodeId | string | No | Filter by node ID (fuzzy match) |
| monitorId | string | No | Filter by monitor ID; multiple IDs comma-separated |
| clusterId | string | No | Filter by cluster ID |
| onlyOpen | bool | No | Only return currently open faults, without those a person stopped |
| source | string | No | `condition` (the node checks) or `alert` |
| state | string | No | `Open`, `Recovering`, `Resolved`, `Closed`; several comma-separated |
| severity | string | No | `critical`, `warning`, `info`; several comma-separated. Only faults from alerts have one |
| rule | string | No | Made by the alerts of this alert rule |

**Response Example**:
```json
{
  "totalCount": 2,
  "items": [
    {
      "id": "3c5b58e5-36e0-4b24-8ffa-6fe1b3a1c2f7",
      "nodeId": "node-001",
      "monitorId": "net-monitor-123",
      "message": "network unreachable",
      "action": "taint",
      "phase": "Failed",
      "clusterId": "prod-cluster",
      "creationTime": "2025-01-15T10:00:00",
      "deletionTime": "",
      "source": "condition",
      "rule": "",
      "severity": "",
      "state": "Open",
      "isolated": false,
      "notIsolatedReason": "",
      "alertCount": 0
    }
  ]
}
```

**Field Description**:

| Field | Type | Description                                     |
|-------|------|-------------------------------------------------|
| totalCount | int | Total number of faults, not limited by pagination |
| id | string | Unique fault ID                                 |
| nodeId | string | Related node ID                                 |
| monitorId | string | Monitor ID (from node-agent)                    |
| message | string | Fault message                                   |
| action | string | Action taken, e.g. taint                        |
| phase | string | Fault status, e.g. Succeeded/Failed             |
| clusterId | string | Cluster ID                                      |
| creationTime | string | Creation time (RFC3339Short)                    |
| deletionTime | string | Deletion time (RFC3339Short), empty if not deleted   |
| source | string | `condition` or `alert`                          |
| rule, severity | string | The alert rule and its severity, empty for `condition` |
| state | string | `Open`; `Recovering`, its alerts have resolved but not for 5 minutes yet; `Resolved`; `Closed`, stopped by a person |
| isolated | bool | Whether this fault isolates its node now        |
| notIsolatedReason | string | Why an `alert` fault does not isolate its node, see below |
| alertCount | int | The number of alerts of an `alert` fault        |

| notIsolatedReason | Description |
|---|---|
| NoAction | The rule asks to record the fault only |
| HourlyLimit | Alerts have isolated 10% of the cluster's nodes within an hour (2 at least, 10 at most) |
| ClusterLimit | 20% of the cluster's nodes are isolated |
| VirtualNode | A virtual node, which is not isolated |
| Stopped | A person stopped the fault |

A node a limit kept from being isolated is not isolated later on its own.

---

### 2. Get Fault

**Endpoint**: `GET /api/v1/faults/{FaultId}`

**Authentication Required**: Yes, a system administrator or a read-only one

**Response**: the fields of the list, and:

```json
{
  "alerts": [
    {"alertId": "prod-cluster.3f9c2a71d4e8b605", "startsAt": "2025-01-15T09:59:30", "endsAt": null}
  ],
  "autoRepair": true,
  "recoveringSince": "",
  "stoppedBy": "",
  "stoppedTime": ""
}
```

| Field | Type | Description |
|-------|------|-------------|
| alerts | array | At most 50 of its alerts, empty for `condition`. `stale: true` marks one that is over only because its source stopped reporting it, or because its object went before it resolved, which does not end the fault |
| autoRepair | bool | When false, the node stays isolated after the alerts resolve, until the fault is stopped |
| recoveringSince | string | Since when every alert has been resolved |
| stoppedBy, stoppedTime | string | Who stopped the fault, and when |

A fault can be read after it has ended.

---

### 3. Stop Fault

**Endpoint**: `POST /api/v1/faults/{FaultId}/stop`

**Authentication Required**: Yes

**Description**: Stop fault(removes it from the k8s cluster). A fault from alerts that have not resolved releases its node and becomes `Closed`; the alerts do not isolate the node again until they have resolved and fire anew.

**Response**: 200 OK with no response body

---

### 4. Delete Fault

**Endpoint**: `DELETE /api/v1/faults/{FaultId}`

**Authentication Required**: Yes

**Description**: Stop fault and delete the record from database. 409 for a fault from alerts that have not resolved: stop it instead.

**Response**: 200 OK with no response body

---

## Notes

- Fault can affect workloads on the node (if configured).
- Deleting a fault will remove the taint associated with it.
