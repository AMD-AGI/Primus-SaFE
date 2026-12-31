/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package faults

// NodeCheck is a check of the node-agent.
type NodeCheck struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// NodeChecks are the checks a FaultRule may name.
var NodeChecks = []NodeCheck{
	{"001", "gpu_module"},
	{"002", "gpu_ecc"},
	{"003", "gpu_bad_pages"},
	{"004", "gpu_node_count"},
	{"005", "gpu_k8s_available"},
	{"006", "gpu_temperature"},
	{"007", "gpu_driver"},
	{"008", "gpu_ras"},
	{"009", "gpu_link"},
	{"010", "gpu_xgmi_link"},
	{"011", "gpu_rocm_version"},
	{"012", "gpu_ipc"},
	{"013", "gpu_rocm_cgroup"},
	{"014", "gpu_device_plugin"},
	{"201", "net_ib_status"},
	{"202", "net_ethtool"},
	{"203", "net_ethernet_id"},
	{"204", "net_bnxt_load"},
	{"206", "net_ib_devices"},
	{"207", "net_ib_gid"},
	{"209", "net_sys_resolved_status"},
	{"210", "net_rdma_count"},
	{"211", "net_oci_qos"},
	{"212", "net_oci_dcqcn"},
	{"213", "net_resolved_kubespray_conf"},
	{"214", "net_search_domain"},
	{"215", "net_pod_route_rule"},
	{"301", "sys_timezone"},
	{"302", "sys_hostname"},
	{"303", "sys_containerd"},
	{"305", "sys_acsctl"},
	{"306", "sys_boot_args"},
	{"307", "sys_docker"},
	{"308", "sys_pcie_link"},
	{"309", "sys_csi_wekafs"},
	{"310", "sys_pcie_bus_error"},
	{"311", "sys_dmesg"},
	{"401", "disk_nfs_mount"},
	{"402", "disk_nfs_exist_check"},
	{"404", "disk_ephemeral_storage"},
	{"405", "disk_oci_bind_mount"},
	{"406", "disk_nvme_count"},
	{"407", "disk_nvme_health"},
}
