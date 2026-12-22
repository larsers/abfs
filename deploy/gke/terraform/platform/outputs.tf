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

output "helm_values" {
  description = "The platform's part of installs/<name>/values-infra.yaml, written by `make tf-values`."
  value = yamlencode({
    image = {
      registry = local.registry
    }
    gateway = {
      addressName = google_compute_address.gateway.name
      vip         = google_compute_address.gateway.address
    }
    server = {
      gcpServiceAccount = google_service_account.server.email
      init = {
        gcpServiceAccount = google_service_account.init.email
      }
    }
    computeClasses = {
      nodeServiceAccount = google_service_account.nodes.email
    }
    networkPolicy = {
      proxyOnlySubnetCidr = local.proxy_only_range
    }
    alerts = {
      clusterName = google_container_cluster.abfs.name
    }
  })
}

output "get_credentials" {
  description = "The command that points kubectl at the cluster."
  value       = "gcloud container clusters get-credentials ${google_container_cluster.abfs.name} --project ${var.project} --region ${var.region} --dns-endpoint"
}

output "pod_range" {
  description = "The Pod range of the cluster, for firewall rules and later subnets."
  value       = google_container_cluster.abfs.ip_allocation_policy[0].cluster_ipv4_cidr_block
}
