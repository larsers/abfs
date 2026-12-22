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

locals {
  new_network     = var.network == ""
  network_project = var.network_project == "" ? var.project : var.network_project
  shared_vpc      = local.network_project != var.project

  network    = local.new_network ? google_compute_network.abfs[0].id : "projects/${local.network_project}/global/networks/${var.network}"
  subnetwork = local.new_network ? google_compute_subnetwork.nodes[0].id : "projects/${local.network_project}/regions/${var.region}/subnetworks/${var.subnetwork}"

  # Defaults of a new network. The endpoint is outside 10.0.0.0/8, where GKE
  # picks the Pod range.
  pod_range        = var.pod_range == null ? "/14" : var.pod_range
  endpoint_address = var.endpoint_address == null ? "192.168.255.254" : var.endpoint_address
  proxy_only_range = var.proxy_only_range == null ? "172.16.0.0/22" : var.proxy_only_range
}

resource "google_compute_network" "abfs" {
  count = local.new_network ? 1 : 0

  name                    = "abfs"
  auto_create_subnetworks = false

  depends_on = [google_project_service.project]
}

resource "google_compute_subnetwork" "nodes" {
  count = local.new_network ? 1 : 0

  name          = "abfs-nodes"
  region        = var.region
  network       = google_compute_network.abfs[0].id
  ip_cidr_range = var.node_range
  # Nodes without an external address reach the endpoint only from such a subnet.
  private_ip_google_access = true

  lifecycle {
    # GKE adds the Pod range.
    ignore_changes = [secondary_ip_range]
  }
}

# An existing subnet is read, not changed.
data "google_compute_subnetwork" "existing" {
  count = local.new_network ? 0 : 1

  project = local.network_project
  region  = var.region
  name    = var.subnetwork
}

# Cloud NAT carries what does not go to Google APIs, such as a Gerrit outside the
# network. It serves the cluster's subnet only, with all its ranges: without
# default SNAT the Pods send with their own addresses. Dynamic port allocation
# does not work with endpoint-independent mapping.
resource "google_compute_router" "nat" {
  count = var.create_nat ? 1 : 0

  project = local.network_project
  name    = "abfs-nat-router"
  region  = var.region
  network = local.network

  depends_on = [google_project_service.project, google_project_service.host]
}

resource "google_compute_router_nat" "nat" {
  count = var.create_nat ? 1 : 0

  project                             = local.network_project
  name                                = "abfs-nat"
  region                              = var.region
  router                              = google_compute_router.nat[0].name
  nat_ip_allocate_option              = "AUTO_ONLY"
  source_subnetwork_ip_ranges_to_nat  = "LIST_OF_SUBNETWORKS"
  enable_dynamic_port_allocation      = true
  enable_endpoint_independent_mapping = false
  min_ports_per_vm                    = 64
  max_ports_per_vm                    = 2048

  subnetwork {
    name                    = local.subnetwork
    source_ip_ranges_to_nat = ["ALL_IP_RANGES"]
  }

  log_config {
    enable = true
    filter = "ERRORS_ONLY"
  }
}

# The internal Application Load Balancer of the Gateway needs one proxy-only
# subnet per network and region. Every Envoy-based load balancer there shares it.
resource "google_compute_subnetwork" "proxy_only" {
  count = var.create_proxy_only_subnet ? 1 : 0

  project       = local.network_project
  name          = "abfs-proxy-only"
  region        = var.region
  network       = local.network
  ip_cidr_range = local.proxy_only_range
  purpose       = "REGIONAL_MANAGED_PROXY"
  role          = "ACTIVE"

  depends_on = [google_project_service.project, google_project_service.host]
}

# The internal address of the Gateway, in the cluster's subnet. It is in the
# client configs of every pusher and CI node; a new address would get another IP.
resource "google_compute_address" "gateway" {
  name            = "abfs-gateway"
  region          = var.region
  subnetwork      = local.subnetwork
  address_type    = "INTERNAL"
  purpose         = "SHARED_LOADBALANCER_VIP"
  deletion_policy = var.deletion_protection ? "PREVENT" : "DELETE"

  depends_on = [
    google_project_service.project,
    google_project_iam_member.host_service_agent_user,
    google_compute_subnetwork_iam_member.network_user,
  ]
}
