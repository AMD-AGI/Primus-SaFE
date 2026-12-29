import request from '@/services/request'
import type { AxiosRequestConfig } from 'axios'
import type { FaultParams, FaultsItemResp } from './type'

export const getFaultsList = (
  params: FaultParams,
  config?: AxiosRequestConfig,
): Promise<FaultsItemResp> => request.get(`/faults`, { params, ...config })

export const deleteFault = (id: string) => request.delete(`/faults/${id}`)

export const stopFault = (id: string) => request.post(`/faults/${id}/stop`)
