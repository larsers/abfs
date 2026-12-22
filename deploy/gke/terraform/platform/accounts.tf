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

# The Google service accounts and their project roles. The roles on Spanner,
# Bigtable and the bucket are in the backend root.
#
# IAM is eventually consistent. The provider waits until it can read a new
# account, and then 10 seconds more. A grant that still fails with "does not
# exist" succeeds with the next plan and apply.

# The system node pool.
resource "google_service_account" "system_nodes" {
  account_id   = "abfs-system-nodes"
  display_name = "ABFS system node pool"

  depends_on = [google_project_service.project]
}

resource "google_project_iam_member" "system_nodes" {
  for_each = toset([
    "roles/container.defaultNodeServiceAccount",
    # Image streaming.
    "roles/serviceusage.serviceUsageConsumer",
  ])

  project = var.project
  role    = each.key
  member  = google_service_account.system_nodes.member
}

resource "google_service_account_iam_member" "system_nodes_user" {
  count = var.node_account_user == "" ? 0 : 1

  service_account_id = google_service_account.system_nodes.name
  role               = "roles/iam.serviceAccountUser"
  member             = var.node_account_user
}

# The nodes of the ComputeClasses. They pull the ABFS images and the CI build
# image, so the reader role is on the project.
resource "google_service_account" "nodes" {
  account_id   = "abfs-nodes"
  display_name = "ABFS GKE nodes"

  depends_on = [google_project_service.project]
}

resource "google_project_iam_member" "nodes" {
  for_each = toset([
    "roles/artifactregistry.reader",
    "roles/container.defaultNodeServiceAccount",
    "roles/serviceusage.serviceUsageConsumer",
  ])

  project = var.project
  role    = each.key
  member  = google_service_account.nodes.member
}

# The server, and the Job that creates the schema and the tables. The Kubernetes
# service accounts of the same names act as them.
resource "google_service_account" "server" {
  account_id      = "abfs-server"
  display_name    = "ABFS server"
  deletion_policy = var.deletion_protection ? "PREVENT" : "DELETE"

  depends_on = [google_project_service.project]
}

resource "google_service_account" "init" {
  account_id      = "abfs-init"
  display_name    = "ABFS init Job"
  deletion_policy = var.deletion_protection ? "PREVENT" : "DELETE"

  depends_on = [google_project_service.project]
}

# The workload pool <project>.svc.id.goog exists only with the first cluster of
# the project that uses it.
resource "google_service_account_iam_member" "server_workload_identity" {
  service_account_id = google_service_account.server.name
  role               = "roles/iam.workloadIdentityUser"
  member             = "serviceAccount:${var.project}.svc.id.goog[abfs/abfs-server]"

  depends_on = [google_container_cluster.abfs]
}

resource "google_service_account_iam_member" "init_workload_identity" {
  service_account_id = google_service_account.init.name
  role               = "roles/iam.workloadIdentityUser"
  member             = "serviceAccount:${var.project}.svc.id.goog[abfs/abfs-init]"

  depends_on = [google_container_cluster.abfs]
}

# iam.serviceAccounts.signBlob on itself, to sign Cloud Storage URLs.
resource "google_service_account_iam_member" "server_token_creator_self" {
  count = var.links_content ? 1 : 0

  service_account_id = google_service_account.server.name
  role               = "roles/iam.serviceAccountTokenCreator"
  member             = google_service_account.server.member
}

# The Google login: the identities of the ABFS clients. They hold no role on any
# Google Cloud resource; the roles file of the servers says what each may do.
locals {
  # Account and Kubernetes service account, with its namespace.
  login_accounts = var.google_login ? {
    abfs-cacheman  = { namespace = "abfs-ci", display_name = "ABFS cacheman on the CI nodes" }
    abfs-build     = { namespace = "abfs-ci", display_name = "ABFS build pods" }
    abfs-pusher    = { namespace = "abfs", display_name = "ABFS git-pushers" }
    abfs-bootstrap = { namespace = "abfs", display_name = "ABFS bootstrap Job" }
  } : {}
}

resource "google_service_account" "login" {
  for_each = local.login_accounts

  account_id   = each.key
  display_name = each.value.display_name

  depends_on = [google_project_service.project]
}

resource "google_service_account_iam_member" "login_workload_identity" {
  for_each = local.login_accounts

  service_account_id = google_service_account.login[each.key].name
  role               = "roles/iam.workloadIdentityUser"
  member             = "serviceAccount:${var.project}.svc.id.goog[${each.value.namespace}/${each.key}]"

  depends_on = [google_container_cluster.abfs]
}
