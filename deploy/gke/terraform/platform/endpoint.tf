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

# The Private Service Connect endpoint for Google APIs: an internal address that
# serves *.googleapis.com, pkg.dev, gcr.io and gke.goog. The purpose of the
# address and the bundle target are in the beta provider.
resource "google_compute_global_address" "endpoint" {
  count    = var.create_endpoint ? 1 : 0
  provider = google-beta

  project      = local.network_project
  name         = "abfs-apis-psc"
  network      = local.network
  purpose      = "PRIVATE_SERVICE_CONNECT"
  address_type = "INTERNAL"
  address      = local.endpoint_address

  depends_on = [google_project_service.project, google_project_service.host]
}

resource "google_compute_global_forwarding_rule" "endpoint" {
  count    = var.create_endpoint ? 1 : 0
  provider = google-beta

  project = local.network_project
  # An endpoint name has 1 to 20 lower-case letters and digits.
  name                  = "abfsapis"
  network               = local.network
  ip_address            = google_compute_global_address.endpoint[0].id
  target                = "all-apis"
  load_balancing_scheme = ""

  service_directory_registrations {
    service_directory_region = var.region
  }
}

# Private zones that send the names of Google APIs to the endpoint. They apply to
# every VM and cluster of the network from the moment they exist, so the endpoint
# comes first and goes last. A zone without records answers that no name exists:
# its records follow at once, and nothing else may come between.
resource "google_dns_managed_zone" "google_apis" {
  for_each = var.dns_zones

  project     = local.network_project
  name        = "psc-${replace(each.key, ".", "-")}"
  dns_name    = "${each.key}."
  description = "Google APIs through the Private Service Connect endpoint"
  visibility  = "private"

  private_visibility_config {
    networks {
      network_url = local.network
    }
  }

  depends_on = [
    google_project_service.project,
    google_project_service.host,
    google_compute_global_forwarding_rule.endpoint,
  ]
}

resource "google_dns_record_set" "apex" {
  for_each = var.dns_zones

  project      = local.network_project
  managed_zone = google_dns_managed_zone.google_apis[each.key].name
  name         = "${each.key}."
  type         = "A"
  ttl          = 300
  rrdatas      = [local.endpoint_address]
}

resource "google_dns_record_set" "wildcard" {
  for_each = var.dns_zones

  project      = local.network_project
  managed_zone = google_dns_managed_zone.google_apis[each.key].name
  name         = "*.${each.key}."
  type         = "CNAME"
  ttl          = 300
  rrdatas      = ["${each.key}."]
}
