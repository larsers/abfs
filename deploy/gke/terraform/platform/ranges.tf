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

# The address ranges that Terraform knows, checked before anything is created
# (the precondition of the cluster). Ranges of peered and on-premises networks
# are not known here; network_connected asks for the values that depend on them.
locals {
  node_range       = local.new_network ? var.node_range : data.google_compute_subnetwork.existing[0].ip_cidr_range
  secondary_ranges = local.new_network ? [] : data.google_compute_subnetwork.existing[0].secondary_ip_range[*].ip_cidr_range
  fixed_pod_range  = var.pod_range_name == "" && !startswith(local.pod_range, "/") ? [local.pod_range] : []

  # With only a size, GKE picks a Pod range that is free of subnets, and an
  # endpoint is not a subnet.
  automatic_pod_range = var.pod_range_name == "" && startswith(local.pod_range, "/") ? ["10.0.0.0/8"] : []

  # GKE's own range for Services.
  service_range = var.service_range_name == "" ? ["34.118.224.0/20"] : []

  used_ranges = concat([local.node_range], local.secondary_ranges, local.fixed_pod_range, local.service_range)
  range_pairs = concat(
    [for r in concat(local.used_ranges, [local.proxy_only_range], local.automatic_pod_range) : ["${local.endpoint_address}/32", r]],
    [for r in local.used_ranges : [local.proxy_only_range, r]],
    [for p in setproduct(local.fixed_pod_range, concat([local.node_range], local.service_range)) : p],
    [for r in local.service_range : [local.node_range, r]],
  )

  # Two ranges overlap when they are equal at the shorter of the two prefixes.
  range_overlaps = [
    for p in local.range_pairs : "${p[0]} and ${p[1]}"
    if length(distinct([
      for r in p : cidrhost("${split("/", r)[0]}/${min([for q in p : tonumber(split("/", q)[1])]...)}", 0)
    ])) == 1
  ]
}
