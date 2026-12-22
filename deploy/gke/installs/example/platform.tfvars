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

# The inputs of terraform/platform: network, cluster, accounts, image repository.
# As it is, it creates a new network. terraform/platform/variables.tf has every
# variable with its default.

# An existing network. Uncomment these, and ask the network's owner for the
# values: a wrong endpoint address takes the traffic of another host.
# network           = "example-network"
# subnetwork        = "example-subnet"
# network_connected = true          # VPC peering, Cloud VPN or Cloud Interconnect
# pod_range         = "10.4.0.0/14" # required with network_connected = true
# endpoint_address  = "10.100.0.5"
# proxy_only_range  = "172.16.0.0/23"

# What an existing network already has is not created again. endpoint_address and
# proxy_only_range then name the existing ones.
# create_nat               = false
# create_endpoint          = false
# create_proxy_only_subnet = false
# dns_zones                = ["pkg.dev", "gcr.io"] # the zones to create

# A Shared VPC also needs these, and no pod_range.
# network_project    = "example-host-project"
# pod_range_name     = "example-pods"
# service_range_name = "example-services"

# The quiet hours of your CI, in UTC, when GKE may upgrade the cluster.
# maintenance_window = {
#   start_time = "2026-01-03T00:00:00Z"
#   end_time   = "2026-01-03T08:00:00Z"
#   recurrence = "FREQ=WEEKLY;BYDAY=SA,SU"
# }

# The person or account that runs Terraform, when it is not a project owner.
# node_account_user = "user:admin@example.com"

# The accounts of the optional Google login (docs/google-login.md).
# google_login = true
