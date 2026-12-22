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

# The Docker repository of the ABFS images, in the region of the cluster.
resource "google_artifact_registry_repository" "abfs" {
  count = var.image_repository == "" ? 1 : 0

  repository_id   = "abfs"
  location        = var.region
  format          = "DOCKER"
  description     = "ABFS images"
  deletion_policy = var.deletion_protection ? "PREVENT" : "DELETE"

  depends_on = [google_project_service.project]
}

locals {
  # projects/<project>/locations/<location>/repositories/<name>
  repository = split("/", var.image_repository == "" ? "projects/${var.project}/locations/${var.region}/repositories/${google_artifact_registry_repository.abfs[0].repository_id}" : var.image_repository)

  registry_project  = local.repository[1]
  registry_location = local.repository[3]
  registry_name     = local.repository[5]
  registry          = "${local.registry_location}-docker.pkg.dev/${local.registry_project}/${local.registry_name}"

  registry_elsewhere = local.registry_project != var.project
}

# The init Job runs on the system pool.
resource "google_artifact_registry_repository_iam_member" "system_nodes" {
  project    = local.registry_project
  location   = local.registry_location
  repository = local.registry_name
  role       = "roles/artifactregistry.reader"
  member     = google_service_account.system_nodes.member
}

# A repository in another project: the class nodes need the reader role there,
# and image streaming needs the Service Usage role in the project of the images.
resource "google_artifact_registry_repository_iam_member" "nodes" {
  count = local.registry_elsewhere ? 1 : 0

  project    = local.registry_project
  location   = local.registry_location
  repository = local.registry_name
  role       = "roles/artifactregistry.reader"
  member     = google_service_account.nodes.member
}

resource "google_project_iam_member" "registry_service_usage" {
  for_each = local.registry_elsewhere ? {
    nodes        = google_service_account.nodes.member
    system_nodes = google_service_account.system_nodes.member
  } : {}

  project = local.registry_project
  role    = "roles/serviceusage.serviceUsageConsumer"
  member  = each.value
}
