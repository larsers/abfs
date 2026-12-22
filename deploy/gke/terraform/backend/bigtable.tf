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

# One cluster: the server needs single-cluster routing. The init Job creates the
# tables.
resource "google_bigtable_instance" "objects" {
  count = var.create ? 1 : 0

  name                = var.bigtable_instance
  display_name        = "ABFS objects"
  labels              = { app = "abfs" }
  deletion_protection = var.deletion_protection

  cluster {
    cluster_id   = var.bigtable_cluster
    zone         = var.zone
    storage_type = "SSD"
    autoscaling_config {
      min_nodes  = var.bigtable_min_nodes
      max_nodes  = var.bigtable_max_nodes
      cpu_target = var.bigtable_cpu_target
    }
  }
}

# A new cluster ID with a new zone is an update for the provider: it makes an
# empty cluster and deletes the old one with its data, and deletion_protection
# does not stop it. This keeps the first values, and the plan fails on others.
resource "terraform_data" "bigtable_location" {
  count = var.create ? 1 : 0

  input = { cluster = var.bigtable_cluster, zone = var.zone }

  lifecycle {
    ignore_changes = [input]
    postcondition {
      condition     = self.output == { cluster = var.bigtable_cluster, zone = var.zone }
      error_message = "bigtable_cluster and zone are fixed after creation: a change deletes the Bigtable cluster with its data. Set them back to ${self.output.cluster} and ${self.output.zone}."
    }
  }

  depends_on = [google_bigtable_instance.objects]
}

# The garbage collector's scans and writes are batch work: single-cluster routing
# with single-row transactions, which `gc run --delete` checks, at low priority.
# The servers keep the default profile.
resource "google_bigtable_app_profile" "gc" {
  count = var.create ? 1 : 0

  instance       = google_bigtable_instance.objects[0].name
  app_profile_id = "abfs-gc"
  description    = "ABFS GC collector"
  # Without it Bigtable refuses to change or delete a profile in use.
  ignore_warnings = true

  single_cluster_routing {
    cluster_id                 = var.bigtable_cluster
    allow_transactional_writes = true
  }

  standard_isolation {
    priority = "PRIORITY_LOW"
  }
}
