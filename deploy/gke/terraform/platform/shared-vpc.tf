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

# Shared VPC only: what the cluster needs in the host project. The host project's
# owner attaches the service project first, creates the secondary ranges, and
# after the chart install the firewall rule for health checks and proxies, which
# the Gateway controller creates only in a plain VPC.
locals {
  host_setup = local.shared_vpc && var.configure_host_project
}

resource "google_project_service" "host" {
  for_each = toset(local.host_setup ? [
    "compute.googleapis.com",
    # Creates the host project's GKE service agent, which the service project's
    # agent acts through.
    "container.googleapis.com",
    "dns.googleapis.com",
    "servicedirectory.googleapis.com",
  ] : [])

  project            = local.network_project
  service            = each.key
  disable_on_destroy = false
}

resource "google_project_service_identity" "gke" {
  count    = local.host_setup ? 1 : 0
  provider = google-beta

  project = var.project
  service = "container.googleapis.com"

  depends_on = [google_project_service.project]
}

locals {
  # service-<number>@container-engine-robot.iam.gserviceaccount.com. The project
  # number comes from here and not from a data source, which would be read again,
  # and would replace the grants, whenever an API is added.
  gke_agent = one(google_project_service_identity.gke[*].email)
  host_network_users = local.host_setup ? {
    gke         = "serviceAccount:${local.gke_agent}"
    google_apis = "serviceAccount:${regex("^service-([0-9]+)@", local.gke_agent)[0]}@cloudservices.gserviceaccount.com"
  } : {}
}

resource "google_project_iam_member" "host_service_agent_user" {
  count = local.host_setup ? 1 : 0

  project = local.network_project
  role    = "roles/container.hostServiceAgentUser"
  member  = "serviceAccount:${local.gke_agent}"

  depends_on = [google_project_service.host]
}

resource "google_compute_subnetwork_iam_member" "network_user" {
  for_each = local.host_network_users

  project    = local.network_project
  region     = var.region
  subnetwork = var.subnetwork
  role       = "roles/compute.networkUser"
  member     = each.value

  depends_on = [google_project_service.host]
}
