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

# The variables of common.tfvars, the same in both roots.

variable "project" {
  description = "The project of the cluster and the backend."
  type        = string

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{4,28}[a-z0-9]$", var.project))
    error_message = "Set project to a project ID, such as example-project, not to a project name or number."
  }
}

variable "region" {
  description = "The region of the cluster and the backend."
  type        = string
}

variable "zone" {
  description = "The zone of the Bigtable cluster, where the servers run. Fixed after creation."
  type        = string

  validation {
    condition     = can(regex("^${var.region}-[a-z]$", var.zone))
    error_message = "Set zone to a zone of the region ${var.region}, such as ${var.region}-b."
  }
}

variable "deletion_protection" {
  description = "Refuse to delete the cluster and its system pool, the Gateway address, the image repository, the accounts of the server and the init Job, and the backend. It does not protect their access: a destroy removes that first. Only for a throwaway install: set it to false and apply before a destroy."
  type        = bool
  default     = true
}

# Network. Without a network name a new network is created.

variable "network" {
  description = "The name of an existing VPC network. Empty creates the network abfs."
  type        = string
  default     = ""
}

variable "subnetwork" {
  description = "The name of the cluster's subnet in the region. Required with network."
  type        = string
  default     = ""

  validation {
    condition     = (var.network == "") == (var.subnetwork == "")
    error_message = "Set network and subnetwork together to use an existing network, or leave both empty to create one."
  }

  # Here and not on network_connected, so that one plan reports every input that
  # an existing network needs.
  validation {
    condition     = var.subnetwork == "" || var.network_connected != null
    error_message = "Set network_connected to true when the existing network has or will have VPC peering, Cloud VPN or Cloud Interconnect, else to false."
  }
}

variable "network_project" {
  description = "The host project of a Shared VPC. Empty means project."
  type        = string
  default     = ""

  validation {
    condition     = contains(["", var.project], var.network_project) || var.network != ""
    error_message = "A Shared VPC needs an existing network: set network and subnetwork to the ones of the host project."
  }
}

variable "configure_host_project" {
  description = "Shared VPC only: enable the APIs in the host project and grant the service agents of project their roles there. With false the host project's owner has done both."
  type        = bool
  default     = true
}

variable "network_connected" {
  description = "Whether the network has, or will have, VPC peering, Cloud VPN or Cloud Interconnect. Must be answered for an existing network."
  type        = bool
  default     = null
}

variable "node_range" {
  description = "The node subnet of a new network. A /20 holds 4,092 nodes. It can grow later, not shrink."
  type        = string
  default     = "10.0.0.0/20"

  validation {
    condition     = can(regex("^[0-9.]+/[0-9]+$", var.node_range)) && try(cidrhost(var.node_range, 0) == split("/", var.node_range)[0], false)
    error_message = "Set node_range to an IPv4 range that starts at its network address, such as 10.0.0.0/20."
  }
}

variable "pod_range_name" {
  description = "The name of an existing secondary range of the subnet for Pods, in place of pod_range. Required in a Shared VPC."
  type        = string
  default     = ""

  validation {
    condition     = var.pod_range_name == "" || var.network != ""
    error_message = "pod_range_name names a range of an existing subnet: set network and subnetwork too, or use pod_range."
  }

  validation {
    condition     = var.pod_range_name != "" || contains(["", var.project], var.network_project)
    error_message = "In a Shared VPC, set pod_range_name and service_range_name to secondary ranges of the subnet. This lists them: gcloud container subnets list-usable --project ${var.project} --network-project ${var.network_project}"
  }
}

variable "service_range_name" {
  description = "The name of an existing secondary range of the subnet for Services. Empty uses GKE's own range 34.118.224.0/20. Required in a Shared VPC."
  type        = string
  default     = ""

  validation {
    condition     = var.service_range_name == "" || var.pod_range_name != ""
    error_message = "Set pod_range_name together with service_range_name."
  }

  validation {
    condition     = var.service_range_name != "" || contains(["", var.project], var.network_project)
    error_message = "In a Shared VPC, set service_range_name to a secondary range of the subnet for Services."
  }
}

variable "pod_range" {
  description = "The Pod range, fixed at creation: a size such as /14, from which GKE picks a free range, or a range such as 10.4.0.0/14. A /14 holds 4,096 nodes, a /16 1,024. The default is /14."
  type        = string
  default     = null

  validation {
    condition     = var.pod_range == null || can(regex("^[0-9.]*/(9|1[0-9]|2[01])$", var.pod_range)) && (startswith(coalesce(var.pod_range, "/"), "/") || try(cidrhost(var.pod_range, 0) == split("/", var.pod_range)[0], false))
    error_message = "Set pod_range to a size from /9 to /21, such as /14, or to an IPv4 range of such a size that starts at its network address, such as 10.4.0.0/14."
  }

  validation {
    condition     = var.pod_range == null || var.pod_range_name == ""
    error_message = "Set pod_range or pod_range_name, not both."
  }

  validation {
    condition     = can(cidrhost(var.pod_range, 0)) || var.network_connected != true || var.pod_range_name != ""
    error_message = "The network is connected to others, and GKE does not know all their ranges: set pod_range to a range that is free in all of them, such as 10.4.0.0/14."
  }
}

variable "create_nat" {
  description = "Create the Cloud Router and Cloud NAT gateway. Set it to false when a gateway already serves the subnet with all its ranges."
  type        = bool
  default     = true
}

variable "endpoint_address" {
  description = "The address of the Private Service Connect endpoint for Google APIs, outside every range of the network and of the networks connected to it. A new network uses 192.168.255.254."
  type        = string
  default     = null

  validation {
    condition     = var.endpoint_address == null || can(regex("^[0-9.]+$", var.endpoint_address)) && can(cidrhost("${var.endpoint_address}/32", 0))
    error_message = "Set endpoint_address to one IPv4 address, such as 10.100.0.5."
  }

  # The endpoint wins over every wider route, so a wrong default would silently
  # take the traffic of another host.
  validation {
    condition     = var.endpoint_address != null || (var.network == "" && var.network_connected != true)
    error_message = "Set endpoint_address to an address that is free in the network and in every network connected to it, or to the address of the endpoint the network already has."
  }
}

variable "create_endpoint" {
  description = "Create the endpoint. Set it to false when the network already has one for all-apis or vpc-sc, and endpoint_address to its address."
  type        = bool
  default     = true
}

variable "dns_zones" {
  description = "The private DNS zones to create for the endpoint. Leave out those the network already has. Add gke.goog when hosts in the network reach the control plane through the endpoint."
  type        = set(string)
  default     = ["googleapis.com", "pkg.dev", "gcr.io"]

  validation {
    condition     = length(setsubtract(var.dns_zones, ["googleapis.com", "pkg.dev", "gcr.io", "gke.goog"])) == 0
    error_message = "dns_zones can list googleapis.com, pkg.dev, gcr.io and gke.goog."
  }
}

variable "proxy_only_range" {
  description = "The range of the proxy-only subnet, which the Gateway needs. A /23 serves a small install, a /22 thousands of CI nodes; it cannot grow in place. A new network uses 172.16.0.0/22."
  type        = string
  default     = null

  validation {
    condition     = var.proxy_only_range == null || can(regex("^[0-9.]+/[0-9]+$", var.proxy_only_range)) && try(cidrhost(var.proxy_only_range, 0) == split("/", var.proxy_only_range)[0], false)
    error_message = "Set proxy_only_range to an IPv4 range that starts at its network address, such as 172.16.0.0/22."
  }

  validation {
    condition     = var.proxy_only_range != null || (var.network == "" && var.network_connected != true)
    error_message = "Set proxy_only_range to a range that is free in the network and in every network connected to it, or to the range of the proxy-only subnet the network already has in the region."
  }
}

variable "create_proxy_only_subnet" {
  description = "Create the proxy-only subnet. Set it to false when the network already has one in the region, and proxy_only_range to its range."
  type        = bool
  default     = true
}

# Cluster.

variable "cluster_name" {
  description = "The name of the cluster."
  type        = string
  default     = "abfs"
}

variable "release_channel" {
  description = "The GKE release channel. RAPID has no GKE SLA."
  type        = string
  default     = "RAPID"

  validation {
    condition     = contains(["RAPID", "REGULAR", "STABLE", "EXTENDED"], var.release_channel)
    error_message = "Set release_channel to RAPID, REGULAR, STABLE or EXTENDED."
  }
}

variable "gke_version" {
  description = "The GKE version of a new cluster. GKE upgrades the cluster later, and a change here has no effect on it. With ci.casfs.provider image, its COS image must ship casfs 0.1.24 or later."
  type        = string
  default     = "1.37.4-gke.1117000"

  # Both checks compare the version as a number: 1.37.4-gke.1117000 is
  # 1037004001117000.
  validation {
    condition     = try(tonumber(format("%d%03d%03d%09d", regex("^([0-9]+)\\.([0-9]+)\\.([0-9]+)-gke\\.([0-9]+)$", var.gke_version)...)), 0) >= 1036004001469000
    error_message = "Set gke_version to a full version such as 1.37.4-gke.1117000, 1.36.4-gke.1469000 or later: older versions cannot create a cluster without a default node pool."
  }

  # COS nodes of these versions can drop TCP traffic that they forward (GKE
  # release note of 2026-12-15).
  validation {
    condition = alltrue([
      for v in [try(tonumber(format("%d%03d%03d%09d", regex("^([0-9]+)\\.([0-9]+)\\.([0-9]+)-gke\\.([0-9]+)$", var.gke_version)...)), 0)] : v < 1037001003011000 || v > 1037003001214000
    ])
    error_message = "GKE versions 1.37.1-gke.3011000 to 1.37.3-gke.1214000 can drop TCP traffic between nodes. Set gke_version to 1.37.3-gke.1303000 or later."
  }
}

variable "node_locations" {
  description = "The zones of the nodes. Empty uses GKE's default zones of the region. Set it when one of them has no capacity."
  type        = list(string)
  default     = []

  validation {
    condition     = length(var.node_locations) == 0 || contains(var.node_locations, var.zone)
    error_message = "node_locations must contain ${var.zone}, the zone of the servers."
  }

  validation {
    condition     = alltrue([for z in var.node_locations : can(regex("^${var.region}-[a-z]$", z))])
    error_message = "node_locations can list only zones of the region ${var.region}."
  }
}

variable "system_machine_type" {
  description = "The machine type of the system node pool."
  type        = string
  default     = "n4-standard-4"

  validation {
    condition     = can(regex("^(n4|n4d|c4|c4d)-", var.system_machine_type))
    error_message = "Set system_machine_type to an x86 machine type of the fourth generation: n4, n4d, c4 or c4d."
  }
}

variable "system_max_nodes" {
  description = "The most system nodes. 6 holds 64 kube-dns replicas, enough for 2,000 CI nodes."
  type        = number
  default     = 6

  validation {
    condition     = var.system_max_nodes >= 3
    error_message = "Set system_max_nodes to 3 or more: the pool starts with 3 nodes."
  }
}

variable "maintenance_window" {
  description = "When GKE may upgrade the cluster, in UTC: the quiet hours of your CI. GKE needs at least 48 hours in 92 days, in windows of 4 hours or more."
  type = object({
    start_time = string
    end_time   = string
    recurrence = string
  })
  default = {
    start_time = "2026-01-03T00:00:00Z"
    end_time   = "2026-01-03T08:00:00Z"
    recurrence = "FREQ=WEEKLY;BYDAY=SA,SU"
  }
}

variable "hold_minor_upgrades" {
  description = "Keep the cluster on its minor version until the end of support. Set it to false only when the COS image of the next minor version ships casfs 0.1.24 or later."
  type        = bool
  default     = true
}

# Accounts and images.

variable "node_account_user" {
  description = "The member that runs Terraform, such as user:admin@example.com, when it is not a project owner: it needs roles/iam.serviceAccountUser on the system node account to create the node pool."
  type        = string
  default     = ""
}

variable "google_login" {
  description = "Create the accounts of the optional Google login (chart value googleLogin.enabled)."
  type        = bool
  default     = false
}

variable "links_content" {
  description = "Let the server sign Cloud Storage URLs as itself (chart value server.linksContent.enabled)."
  type        = bool
  default     = false
}

variable "image_repository" {
  description = "An existing Artifact Registry repository for the images, as projects/<project>/locations/<location>/repositories/<name>. Empty creates the repository abfs."
  type        = string
  default     = ""

  validation {
    condition     = var.image_repository == "" || can(regex("^projects/[^/]+/locations/[^/]+/repositories/[^/]+$", var.image_repository))
    error_message = "Set image_repository to projects/<project>/locations/<location>/repositories/<name>."
  }
}
