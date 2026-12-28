import request from '@/services/request'
import type { AxiosRequestConfig } from 'axios'
import { rootCauseRequest } from '@/services/request'
import type {
  WorkloadParams,
  SubmitWorkloadRequest,
  ResumeWorkloadRequest,
  GetLogParams,
  GetLogResponse,
  LogTableResult,
  DownloadParams,
  EditWorkloadRequest,
  RootCauseAnalysisResult,
  WorkloadPendingReason,
  GpuHourlyStat,
  GpuHourlyStatsResp,
} from './type'

const LONG_TIMEOUT = 30_000

export const getWorkloadsList = (params: WorkloadParams, config?: AxiosRequestConfig): Promise<any> => {
  // Special handling for phase parameter: convert array to comma-separated string
  const processedParams = { ...params, src: 'console' }
  if (Array.isArray(params.phase) && params.phase.length > 0) {
    // Convert phase array to comma-separated string format: "Pending, Running"
    processedParams.phase = params.phase.join(',') as any
  }
  return request.get('/workloads', { params: processedParams, timeout: LONG_TIMEOUT, ...config })
}

export const getWorkloadDetail = (id: string): Promise<any> =>
  request.get(`/workloads/${id}`, { params: { src: 'console' }, timeout: LONG_TIMEOUT })

export const getWorkloadService = (id: string, silentStatuses?: number[]): Promise<any> =>
  request.get(`/workloads/${id}/service`, { timeout: LONG_TIMEOUT, silentStatuses })

// Log download
export const downloadWlLogs = (data: DownloadParams): Promise<{ jobId: string }> =>
  request.post('/opsjobs', data)
export const getDownloadWlLogsUrl = (id: string): Promise<any> =>
  request.get(`/opsjobs/${id}`, { timeout: LONG_TIMEOUT })

export const getWorkloadLogs = (wlId: string, data: GetLogParams): Promise<LogTableResult> =>
  request
    .post<GetLogResponse>(`/workloads/${wlId}/logs`, data, {
      timeout: LONG_TIMEOUT,
      dataPlaneRead: true,
    })
    .then((res: any) => {
      const hits = res?.hits?.hits ?? []
      const rows = hits.map((h: any) => ({
        id: h._id,
        timestamp: h._source['@timestamp'],
        message: h._source.message,
        pod_name: h._source.kubernetes?.pod_name ?? '',
        host: h._source.kubernetes?.host ?? '',
      }))
      return {
        rows,
        total: res?.hits?.total?.value ?? 0,
        took: res?.took ?? 0,
      }
    })

// export type LogContextRow = { id: string; line: number; timestamp: string; message: string }
// interface GetLogContextResponse {
//   hits: { hits: Array<{ _source: LogContextRow & { '@timestamp': string } }> }
// }

interface LogContextParams {
  limit: number
  since: string
  dispatchCount?: number
  nodeNames?: string
}
export const getLogContext = (wlId: string, docId: string, data: LogContextParams): Promise<any> =>
  request
    .post<any>(`/workloads/${wlId}/logs/${docId}/context`, data, {
      timeout: LONG_TIMEOUT,
      dataPlaneRead: true,
    })
    .then((res: any) => {
      const hits = res?.hits?.hits ?? []
      return hits.map((h: any) => ({
        id: h._id,
        line: h._source.line,
        timestamp: h._source['@timestamp'],
        message: h._source.message,
      }))
    })

export const getWorkloadLogsByPod = (
  wlId: string,
  podId: string,
  params: { tailLines: number },
): Promise<any> =>
  request.get(`/workloads/${wlId}/pods/${podId}/logs`, { params, timeout: LONG_TIMEOUT })
// workloads/wlid/pods/podid/logs?tailLines=1000

export const addWorkload = (data: SubmitWorkloadRequest): Promise<any> =>
  request.post('/workloads', data, { timeout: LONG_TIMEOUT })

export const resumeWorkload = (id: string, data: ResumeWorkloadRequest): Promise<any> =>
  request.post(`/workloads/${id}/resume`, data, { timeout: LONG_TIMEOUT })

export const getNodeFlavorAvail = (id: string): Promise<any> =>
  request.get(`/nodeflavors/${id}/avail`)

export const deleteWorkload = (id: string): Promise<any> => request.delete(`/workloads/${id}`)

export const stopWorkload = (id: string): Promise<any> => request.post(`/workloads/${id}/stop`)

export const editWorkload = (id: string, data: EditWorkloadRequest): Promise<any> =>
  request.patch(`/workloads/${id}`, data, { timeout: LONG_TIMEOUT })

// Batch operations
export const batchDelWorkload = (data: { workloadIds: string[] }): Promise<any> =>
  request.post('/workloads/delete', data)
export const batchStopWorkload = (data: { workloadIds: string[] }): Promise<any> =>
  request.post('/workloads/stop', data)

// A workload's hourly GPU statistics between two RFC 3339 times, oldest hour first, read from its
// cluster's data plane. `namespace` is the workload's workspace and `workload_name` its id.
export const getWorkloadGpuHourlyStats = async (
  cluster: string,
  params: { namespace: string; workload_name: string; start_time: string; end_time: string },
): Promise<GpuHourlyStat[]> => {
  const res: GpuHourlyStatsResp = await request.get(
    `/clusters/${encodeURIComponent(cluster)}/gpu-aggregation/workload/hourly-stats`,
    { params: { ...params, order_direction: 'asc' }, timeout: LONG_TIMEOUT, dataPlaneRead: true },
  )
  return res.data.data
}

// Root Cause Analysis
export const getRootCauseAnalysis = (workloadId: string): Promise<RootCauseAnalysisResult> =>
  rootCauseRequest.get(`/api/workloads/${workloadId}`)

// Pending reason: one sentence and optional detail. The call may wait on pod events and a model summary.
export const getWorkloadPendingReason = (id: string): Promise<WorkloadPendingReason> =>
  request.get(`/workloads/${id}/pending-reason`, { timeout: 60_000, skipErrorHandler: true })
