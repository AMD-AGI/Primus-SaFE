import request from '@/services/request'
import type { ListQosResp, QosBody, QosItem } from './type'

/** listQos returns every workspace ceiling. */
export const listQos = (): Promise<ListQosResp> => request.get('/qos')

/** getQos returns one workspace ceiling. */
export const getQos = (name: string): Promise<QosItem> =>
  request.get(`/qos/${encodeURIComponent(name)}`)

/** createQos creates the ceiling for one workspace. */
export const createQos = (name: string, data: QosBody): Promise<QosItem> =>
  request.post(`/qos/${encodeURIComponent(name)}`, data)

/** updateQos replaces the ceiling for one workspace. Omitted fields are cleared. */
export const updateQos = (name: string, data: QosBody): Promise<QosItem> =>
  request.put(`/qos/${encodeURIComponent(name)}`, data)

/** deleteQos removes one workspace ceiling. */
export const deleteQos = (name: string): Promise<void> =>
  request.delete(`/qos/${encodeURIComponent(name)}`)
