# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# GKE Standard with a regional control plane. The network, the subnet, the Pod
# and Service ranges, the Pods per node and Dataplane V2 are fixed at creation: a
# change replaces the cluster, which deletion_protection refuses.
resource "google_container_cluster" "abfs" {
  name                = var.cluster_name
  location            = var.region
  node_locations      = length(var.node_locations) > 0 ? var.node_locations : null
  deletion_protection = var.deletion_protection

  min_master_version = var.gke_version
  release_channel {
    channel = var.release_channel
  }

  # Without initial_node_count GKE creates no default node pool. The system pool
  # is a resource of its own, so that it can change without the cluster.

  network         = local.network
  subnetwork      = local.subnetwork
  networking_mode = "VPC_NATIVE"
  ip_allocation_policy {
    cluster_ipv4_cidr_block       = var.pod_range_name == "" ? local.pod_range : null
    cluster_secondary_range_name  = var.pod_range_name == "" ? null : var.pod_range_name
    services_secondary_range_name = var.service_range_name == "" ? null : var.service_range_name
  }
  # A /26 per node: a CI node runs few Pods.
  default_max_pods_per_node = 32
  # The chart's NetworkPolicy has no effect without Dataplane V2.
  datapath_provider = "ADVANCED_DATAPATH"

  # Private nodes are the only supported setup. Pod traffic keeps the Pod
  # address, and Cloud NAT translates it once.
  private_cluster_config {
    enable_private_nodes = true
  }
  default_snat_status {
    disabled = true
  }

  # The DNS-based endpoint only: IAM decides who connects, from any network.
  control_plane_endpoints_config {
    dns_endpoint_config {
      allow_external_traffic = true
    }
    ip_endpoints_config {
      enabled = false
    }
  }

  workload_identity_config {
    workload_pool = "${var.project}.svc.id.goog"
  }

  gateway_api_config {
    channel = "CHANNEL_STANDARD"
  }

  # GKE's defaults, named because ABFS needs each: the Gateway class
  # gke-l7-rilb, the server's autoscaler, the pusher disks, DNS on every node.
  addons_config {
    http_load_balancing {
      disabled = false
    }
    horizontal_pod_autoscaling {
      disabled = false
    }
    gce_persistent_disk_csi_driver_config {
      enabled = true
    }
    dns_cache_config {
      enabled = true
    }
  }

  # The chart creates VerticalPodAutoscaler objects.
  vertical_pod_autoscaling {
    enabled = true
  }

  # Cluster-level node auto-provisioning stays off: the ComputeClasses create
  # their node pools without it, and its limits would count the ABFS nodes.
  cluster_autoscaling {
    enabled             = false
    autoscaling_profile = "OPTIMIZE_UTILIZATION"
  }

  # Image streaming. A later change recreates the nodes.
  node_pool_defaults {
    node_config_defaults {
      gcfs_config {
        enabled = true
      }
    }
  }

  logging_config {
    enable_components = ["SYSTEM_COMPONENTS", "WORKLOADS"]
  }
  # The chart's alerts need no more. Further components are charged as samples.
  monitoring_config {
    enable_components = ["SYSTEM_COMPONENTS"]
    managed_prometheus {
      enabled = true
    }
  }
  managed_opentelemetry_config {
    scope = "COLLECTION_AND_INSTRUMENTATION_COMPONENTS"
  }

  maintenance_policy {
    recurring_window {
      start_time = var.maintenance_window.start_time
      end_time   = var.maintenance_window.end_time
      recurrence = var.maintenance_window.recurrence
    }
    # Patch upgrades still run. The start is a fixed date in the past, because
    # the current time would change the plan on every run.
    dynamic "maintenance_exclusion" {
      for_each = var.hold_minor_upgrades ? [1] : []
      content {
        exclusion_name = "abfs-no-minor"
        start_time     = "2026-01-03T00:00:00Z"
        exclusion_options {
          scope             = "NO_MINOR_UPGRADES"
          end_time_behavior = "UNTIL_END_OF_SUPPORT"
        }
      }
    }
  }

  lifecycle {
    # The version is for the creation. GKE upgrades the cluster, and an old
    # version leaves the channel within weeks.
    ignore_changes = [min_master_version]

    precondition {
      condition     = length(local.range_overlaps) == 0
      error_message = "Address ranges overlap: ${join("; ", local.range_overlaps)}. Change endpoint_address, proxy_only_range, pod_range or node_range. 10.0.0.0/8 is where GKE can pick the Pod range; set pod_range to a range, such as 10.4.0.0/14, to use other addresses of it."
    }

    precondition {
      condition     = local.new_network || try(data.google_compute_subnetwork.existing[0].private_ip_google_access, false)
      error_message = "The subnet ${var.subnetwork} has no Private Google Access, which private nodes need. Terraform does not change an existing subnet. Its owner runs: gcloud compute networks subnets update ${var.subnetwork} --project ${local.network_project} --region ${var.region} --enable-private-ip-google-access"
    }
  }

  # Private nodes pull their images through the endpoint and Cloud NAT from their
  # first start. The proxy-only subnet comes first so that GKE does not pick its
  # range for Pods.
  depends_on = [
    google_project_service.project,
    google_compute_router_nat.nat,
    google_compute_global_forwarding_rule.endpoint,
    google_dns_record_set.apex,
    google_dns_record_set.wildcard,
    google_compute_subnetwork.proxy_only,
    google_project_iam_member.host_service_agent_user,
    google_compute_subnetwork_iam_member.network_user,
  ]
}

# One small pool for kube-dns and the other GKE system workloads, and for the init
# Job. GKE creates the pools of the ComputeClasses.
resource "google_container_node_pool" "system" {
  name    = "system"
  cluster = google_container_cluster.abfs.id
  # Terraform deletes the pool before the cluster, so a refused deletion of the
  # cluster would come too late for the pool.
  deletion_policy = var.deletion_protection ? "PREVENT" : "DELETE"

  # One node per zone at the start.
  initial_node_count = 1
  autoscaling {
    total_min_node_count = 3
    total_max_node_count = var.system_max_nodes
  }

  management {
    auto_repair  = true
    auto_upgrade = true
  }

  node_config {
    machine_type = var.system_machine_type
    # Machines of the fourth generation take Hyperdisk boot disks only.
    disk_type       = "hyperdisk-balanced"
    image_type      = "COS_CONTAINERD"
    service_account = google_service_account.system_nodes.email

    workload_metadata_config {
      mode = "GKE_METADATA"
    }
    shielded_instance_config {
      enable_secure_boot          = true
      enable_integrity_monitoring = true
    }
  }

  lifecycle {
    # A manual resize changes it, and a difference would replace the pool.
    ignore_changes = [initial_node_count]
  }

  depends_on = [
    google_project_iam_member.system_nodes,
    google_service_account_iam_member.system_nodes_user,
  ]
}
