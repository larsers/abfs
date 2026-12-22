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

mock_provider "google" {
  mock_resource "google_service_account" {
    defaults = {
      name   = "projects/example-project/serviceAccounts/account"
      member = "serviceAccount:account"
    }
  }
  mock_data "google_compute_subnetwork" {
    defaults = {
      ip_cidr_range            = "10.20.0.0/20"
      private_ip_google_access = true
      secondary_ip_range = [
        { range_name = "pods", ip_cidr_range = "10.32.0.0/14", reserved_internal_range = "" },
        { range_name = "services", ip_cidr_range = "10.36.0.0/20", reserved_internal_range = "" },
      ]
    }
  }
}
mock_provider "google-beta" {
  mock_resource "google_project_service_identity" {
    defaults = { email = "service-123456789012@container-engine-robot.iam.gserviceaccount.com" }
  }
}

variables {
  project = "example-project"
  region  = "europe-west4"
  zone    = "europe-west4-b"
}

run "new_network" {
  command = plan

  assert {
    condition = (
      length(google_compute_network.abfs) == 1 &&
      length(google_compute_router_nat.nat) == 1 &&
      length(google_compute_global_forwarding_rule.endpoint) == 1 &&
      length(google_dns_managed_zone.google_apis) == 3 &&
      length(google_compute_subnetwork.proxy_only) == 1
    )
    error_message = "A new network must get its subnet, NAT, endpoint, three zones and proxy-only subnet."
  }
  assert {
    condition     = google_container_cluster.abfs.ip_allocation_policy[0].cluster_ipv4_cidr_block == "/14"
    error_message = "GKE must pick the Pod range of a new network."
  }
  assert {
    condition     = alltrue([for r in google_dns_record_set.apex : r.rrdatas == tolist([google_compute_global_address.endpoint[0].address])])
    error_message = "The zones must point to the endpoint."
  }
}

# A new network that will be peered: the defaults may be taken elsewhere.
run "new_network_connected" {
  command = plan
  variables {
    network_connected = true
  }
  expect_failures = [var.pod_range, var.endpoint_address, var.proxy_only_range]
}

run "existing_network_asks" {
  command = plan
  variables {
    network    = "example-network"
    subnetwork = "example-subnet"
  }
  expect_failures = [var.subnetwork, var.endpoint_address, var.proxy_only_range]
}

run "existing_network_without_subnet" {
  command = plan
  variables {
    network           = "example-network"
    network_connected = false
    endpoint_address  = "192.168.0.5"
    proxy_only_range  = "172.16.0.0/23"
  }
  expect_failures = [var.subnetwork]
}

run "connected_network_needs_pod_range" {
  command = plan
  variables {
    network           = "example-network"
    subnetwork        = "example-subnet"
    network_connected = true
    pod_range         = "/14"
    endpoint_address  = "192.168.0.5"
    proxy_only_range  = "172.16.0.0/23"
  }
  expect_failures = [var.pod_range]
}

run "existing_network" {
  command = plan
  variables {
    network           = "example-network"
    subnetwork        = "example-subnet"
    network_connected = true
    pod_range         = "10.4.0.0/14"
    endpoint_address  = "10.100.0.5"
    proxy_only_range  = "172.16.0.0/23"
  }
  assert {
    condition     = length(google_compute_network.abfs) == 0 && length(google_compute_subnetwork.nodes) == 0
    error_message = "An existing network must not be created."
  }
  assert {
    condition = (
      google_container_cluster.abfs.subnetwork == "projects/example-project/regions/europe-west4/subnetworks/example-subnet" &&
      one(google_compute_router_nat.nat[0].subnetwork).name == google_container_cluster.abfs.subnetwork &&
      google_compute_address.gateway.subnetwork == google_container_cluster.abfs.subnetwork
    )
    error_message = "The cluster, the NAT gateway and the Gateway address must use the existing subnet."
  }
}

# Everything the network already has is used and not created.
run "existing_parts" {
  command = plan
  variables {
    network                  = "example-network"
    subnetwork               = "example-subnet"
    network_connected        = false
    pod_range                = "10.4.0.0/14"
    endpoint_address         = "10.100.0.5"
    proxy_only_range         = "172.16.0.0/23"
    create_nat               = false
    create_endpoint          = false
    create_proxy_only_subnet = false
    dns_zones                = ["pkg.dev"]
  }
  assert {
    condition = (
      length(google_compute_router.nat) + length(google_compute_router_nat.nat) +
      length(google_compute_global_address.endpoint) + length(google_compute_global_forwarding_rule.endpoint) +
      length(google_compute_subnetwork.proxy_only) == 0
    )
    error_message = "An existing NAT gateway, endpoint or proxy-only subnet must not be created."
  }
  assert {
    condition     = keys(google_dns_managed_zone.google_apis) == ["pkg.dev"] && google_dns_record_set.apex["pkg.dev"].rrdatas == tolist(["10.100.0.5"])
    error_message = "The missing zone must point to the existing endpoint."
  }
}

run "endpoint_in_node_subnet" {
  command = plan
  variables {
    network           = "example-network"
    subnetwork        = "example-subnet"
    network_connected = false
    pod_range         = "10.4.0.0/14"
    endpoint_address  = "10.20.15.254"
    proxy_only_range  = "172.16.0.0/23"
  }
  expect_failures = [google_container_cluster.abfs]
}

run "endpoint_in_secondary_range" {
  command = plan
  variables {
    network           = "example-network"
    subnetwork        = "example-subnet"
    network_connected = false
    pod_range         = "10.4.0.0/14"
    endpoint_address  = "10.36.15.1"
    proxy_only_range  = "172.16.0.0/23"
  }
  expect_failures = [google_container_cluster.abfs]
}

run "endpoint_in_pod_range" {
  command = plan
  variables {
    pod_range        = "10.4.0.0/14"
    endpoint_address = "10.7.255.5"
  }
  expect_failures = [google_container_cluster.abfs]
}

# Just past the Pod range.
run "endpoint_next_to_pod_range" {
  command = plan
  variables {
    pod_range        = "10.4.0.0/14"
    endpoint_address = "10.8.0.0"
  }
}

run "endpoint_where_gke_picks_pods" {
  command = plan
  variables {
    endpoint_address = "10.100.0.5"
  }
  expect_failures = [google_container_cluster.abfs]
}

run "proxy_only_range_in_pod_range" {
  command = plan
  variables {
    pod_range        = "172.16.0.0/14"
    proxy_only_range = "172.18.0.0/22"
  }
  expect_failures = [google_container_cluster.abfs]
}

run "endpoint_in_service_range" {
  command = plan
  variables {
    endpoint_address = "34.118.230.1"
  }
  expect_failures = [google_container_cluster.abfs]
}

# Host bits, IPv6, and a Pod range that is too small.
run "malformed_ranges" {
  command = plan
  variables {
    node_range       = "10.0.0.5/20"
    pod_range        = "10.4.0.0/22"
    proxy_only_range = "fd00::/26"
    endpoint_address = "fd00::5"
  }
  expect_failures = [var.node_range, var.pod_range, var.proxy_only_range, var.endpoint_address]
}

run "subnet_without_private_google_access" {
  command = plan
  variables {
    network           = "example-network"
    subnetwork        = "example-subnet"
    network_connected = false
    pod_range         = "10.4.0.0/14"
    endpoint_address  = "10.100.0.5"
    proxy_only_range  = "172.16.0.0/23"
  }
  override_data {
    target = data.google_compute_subnetwork.existing[0]
    values = { ip_cidr_range = "10.20.0.0/20", private_ip_google_access = false, secondary_ip_range = [] }
  }
  expect_failures = [google_container_cluster.abfs]
}

run "shared_vpc" {
  variables {
    network            = "example-network"
    subnetwork         = "example-subnet"
    network_project    = "example-host"
    network_connected  = true
    pod_range_name     = "pods"
    service_range_name = "services"
    endpoint_address   = "10.100.0.5"
    proxy_only_range   = "172.16.0.0/23"
  }
  assert {
    condition = alltrue([for p in concat(
      [google_compute_router.nat[0].project, google_compute_router_nat.nat[0].project, google_compute_subnetwork.proxy_only[0].project],
      [google_compute_global_address.endpoint[0].project, google_compute_global_forwarding_rule.endpoint[0].project],
      [for r in google_dns_managed_zone.google_apis : r.project], [for r in google_dns_record_set.apex : r.project],
      [for r in google_dns_record_set.wildcard : r.project],
    ) : p == "example-host"])
    error_message = "The network resources must be in the host project."
  }
  assert {
    condition = (
      google_container_cluster.abfs.network == "projects/example-host/global/networks/example-network" &&
      google_container_cluster.abfs.ip_allocation_policy[0].cluster_secondary_range_name == "pods" &&
      google_container_cluster.abfs.ip_allocation_policy[0].services_secondary_range_name == "services"
    )
    error_message = "The cluster must use the host project's network and its named ranges."
  }
  assert {
    condition = toset([for r in google_compute_subnetwork_iam_member.network_user : r.member]) == toset([
      "serviceAccount:service-123456789012@container-engine-robot.iam.gserviceaccount.com",
      "serviceAccount:123456789012@cloudservices.gserviceaccount.com",
    ]) && google_project_iam_member.host_service_agent_user[0].project == "example-host"
    error_message = "The two service agents of the service project need their roles in the host project."
  }
}

run "shared_vpc_prepared_by_its_owner" {
  command = plan
  variables {
    network                = "example-network"
    subnetwork             = "example-subnet"
    network_project        = "example-host"
    configure_host_project = false
    network_connected      = true
    pod_range_name         = "pods"
    service_range_name     = "services"
    endpoint_address       = "10.100.0.5"
    proxy_only_range       = "172.16.0.0/23"
  }
  assert {
    condition     = length(google_project_service.host) + length(google_project_iam_member.host_service_agent_user) + length(google_compute_subnetwork_iam_member.network_user) == 0
    error_message = "configure_host_project = false must leave the host project's APIs and roles alone."
  }
}

run "shared_vpc_needs_named_ranges" {
  command = plan
  variables {
    network           = "example-network"
    subnetwork        = "example-subnet"
    network_project   = "example-host"
    network_connected = false
    endpoint_address  = "10.100.0.5"
    proxy_only_range  = "172.16.0.0/23"
  }
  expect_failures = [var.pod_range_name]
}

run "shared_vpc_needs_a_service_range" {
  command = plan
  variables {
    network           = "example-network"
    subnetwork        = "example-subnet"
    network_project   = "example-host"
    network_connected = false
    pod_range_name    = "pods"
    endpoint_address  = "10.100.0.5"
    proxy_only_range  = "172.16.0.0/23"
  }
  expect_failures = [var.service_range_name]
}
