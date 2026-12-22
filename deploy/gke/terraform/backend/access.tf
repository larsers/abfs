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

# The access of the ABFS accounts, each role on its own resource. The platform
# root creates the accounts; their emails follow from the project, so that this
# root does not read the platform's state.
locals {
  server = "serviceAccount:abfs-server@${var.project}.iam.gserviceaccount.com"
  init   = "serviceAccount:abfs-init@${var.project}.iam.gserviceaccount.com"

  bucket = var.bucket == "" ? "${var.project}-abfs-blobs" : var.bucket

  # The resources of this root, so that a grant waits for them, or the existing
  # ones by name.
  spanner_instance  = var.create ? google_spanner_instance.refs[0].name : var.spanner_instance
  spanner_database  = var.create ? google_spanner_database.cas[0].name : var.spanner_database
  bigtable_instance = var.create ? google_bigtable_instance.objects[0].name : var.bigtable_instance
  blobs             = var.create ? google_storage_bucket.blobs[0].name : local.bucket
}

# The server.

resource "google_spanner_database_iam_member" "server" {
  instance = local.spanner_instance
  database = local.spanner_database
  role     = "roles/spanner.databaseUser"
  member   = local.server
}

resource "google_bigtable_instance_iam_member" "server" {
  instance = local.bigtable_instance
  role     = "roles/bigtable.user"
  member   = local.server
}

resource "google_storage_bucket_iam_member" "server_objects" {
  bucket = local.blobs
  role   = "roles/storage.objectUser"
  member = local.server
}

# storage.buckets.get, which roles/storage.objectUser lacks: the garbage
# collector's chunk step checks versioning, retention and holds of the bucket.
resource "google_storage_bucket_iam_member" "server_bucket" {
  bucket = local.blobs
  role   = "roles/storage.legacyBucketReader"
  member = local.server
}

# The init Job, which runs `abfs server gcp init`: it creates the schema, the
# tables and the column families, and lists the bucket. The predefined Bigtable
# roles that create tables can also delete the instance, hence a custom role.

resource "google_project_iam_custom_role" "init" {
  count = var.init_bigtable_role == "" ? 1 : 0

  role_id     = var.init_role_id
  title       = "ABFS init"
  description = "Creates the Bigtable tables and column families of ABFS"
  permissions = [
    "bigtable.tables.create",
    "bigtable.tables.get",
    "bigtable.tables.list",
    "bigtable.tables.update",
  ]
}

resource "google_spanner_database_iam_member" "init" {
  instance = local.spanner_instance
  database = local.spanner_database
  role     = "roles/spanner.databaseUser"
  member   = local.init
}

resource "google_bigtable_instance_iam_member" "init" {
  instance = local.bigtable_instance
  role     = var.init_bigtable_role == "" ? google_project_iam_custom_role.init[0].id : var.init_bigtable_role
  member   = local.init
}

resource "google_storage_bucket_iam_member" "init" {
  bucket = local.blobs
  role   = "roles/storage.objectViewer"
  member = local.init
}
