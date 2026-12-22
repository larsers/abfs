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
  mock_resource "google_project_iam_custom_role" {
    defaults = { id = "projects/example-project/roles/abfsInit" }
  }
}

variables {
  project = "example-project"
  region  = "europe-west4"
  zone    = "europe-west4-b"
}

run "new_backend" {
  assert {
    condition = toset([for r in [
      google_spanner_database_iam_member.server, google_spanner_database_iam_member.init,
      google_bigtable_instance_iam_member.server, google_bigtable_instance_iam_member.init,
      google_storage_bucket_iam_member.server_objects, google_storage_bucket_iam_member.server_bucket,
      google_storage_bucket_iam_member.init,
      ] : "${try(r.bucket, "${r.instance}/${r.database}", r.instance)} ${trimsuffix(trimprefix(r.member, "serviceAccount:"), "@example-project.iam.gserviceaccount.com")} ${r.role}"]) == toset([
      "abfs/cas abfs-server roles/spanner.databaseUser",
      "abfs/cas abfs-init roles/spanner.databaseUser",
      "abfs-objects abfs-server roles/bigtable.user",
      "abfs-objects abfs-init projects/example-project/roles/abfsInit",
      "example-project-abfs-blobs abfs-server roles/storage.objectUser",
      "example-project-abfs-blobs abfs-server roles/storage.legacyBucketReader",
      "example-project-abfs-blobs abfs-init roles/storage.objectViewer",
    ])
    error_message = "The server and the init Job must hold exactly these roles on the backend."
  }
  assert {
    condition     = google_project_iam_custom_role.init[0].permissions == toset(["bigtable.tables.create", "bigtable.tables.get", "bigtable.tables.list", "bigtable.tables.update"])
    error_message = "The custom role must hold exactly the four table permissions, and none that deletes."
  }
  assert {
    condition = yamldecode(output.helm_values) == {
      backend = {
        project          = "example-project"
        zone             = "europe-west4-b"
        spannerInstance  = "abfs"
        spannerDatabase  = "cas"
        bigtableInstance = "abfs-objects"
        bucket           = "example-project-abfs-blobs"
      }
    }
    error_message = "values-infra.yaml must have exactly these backend values."
  }
}

# After new_backend, whose state holds the first cluster and zone.
run "moved_bigtable_cluster" {
  command = plan
  variables {
    bigtable_cluster = "abfs-objects-c2"
    zone             = "europe-west4-a"
  }
  expect_failures = [terraform_data.bigtable_location]
}

run "protection" {
  command = plan
  assert {
    condition = (
      google_spanner_instance.refs[0].deletion_policy == "PREVENT" &&
      google_spanner_database.cas[0].deletion_protection &&
      google_bigtable_instance.objects[0].deletion_protection &&
      google_storage_bucket.blobs[0].deletion_policy == "PREVENT"
    )
    error_message = "The backend must be protected by default."
  }
}

run "throwaway" {
  command = plan
  variables {
    deletion_protection = false
  }
  assert {
    condition = (
      google_spanner_instance.refs[0].deletion_policy == "DELETE" &&
      !google_spanner_database.cas[0].deletion_protection &&
      !google_bigtable_instance.objects[0].deletion_protection &&
      google_storage_bucket.blobs[0].deletion_policy == "DELETE"
    )
    error_message = "deletion_protection = false must lift every protection."
  }
}

run "existing_backend" {
  variables {
    create            = false
    spanner_instance  = "refs"
    spanner_database  = "db"
    bigtable_instance = "objects"
    bucket            = "blobs"
  }
  assert {
    condition = (
      length(google_spanner_instance.refs) + length(google_spanner_database.cas) + length(google_bigtable_instance.objects) +
      length(google_bigtable_app_profile.gc) + length(google_storage_bucket.blobs) == 0
    )
    error_message = "create = false must create no part of the backend."
  }
  assert {
    condition = (
      google_spanner_database_iam_member.init.instance == "refs" && google_spanner_database_iam_member.server.database == "db" &&
      google_bigtable_instance_iam_member.init.instance == "objects" && google_storage_bucket_iam_member.server_objects.bucket == "blobs" &&
      length(google_project_iam_custom_role.init) == 1
    )
    error_message = "The access must be on the existing resources."
  }
  assert {
    condition     = yamldecode(output.helm_values).backend.bigtableInstance == "objects" && yamldecode(output.helm_values).backend.bucket == "blobs"
    error_message = "The chart must get the names of the existing backend."
  }
}

run "existing_backend_needs_its_bucket" {
  command = plan
  variables {
    create = false
  }
  expect_failures = [var.bucket]
}

run "no_custom_roles" {
  command = plan
  variables {
    init_bigtable_role = "organizations/123456789012/roles/abfsInit"
  }
  assert {
    condition     = length(google_project_iam_custom_role.init) == 0 && google_bigtable_instance_iam_member.init.role == "organizations/123456789012/roles/abfsInit"
    error_message = "A role of the organization must replace the custom role."
  }
}

run "bigtable_autoscaling_range" {
  command = plan
  variables {
    bigtable_max_nodes = 11
  }
  expect_failures = [var.bigtable_max_nodes]
}

run "spanner_units" {
  command = plan
  variables {
    spanner_processing_units = 1500
  }
  expect_failures = [var.spanner_processing_units]
}
