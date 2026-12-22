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

# Spanner holds projects and refs only. No managed autoscaler: it needs at least
# 1000 processing units and the Enterprise edition. A new instance gets
# Spanner's default daily backups, which must be deleted before the instance.
resource "google_spanner_instance" "refs" {
  count = var.create ? 1 : 0

  name             = var.spanner_instance
  config           = "regional-${var.region}"
  display_name     = "ABFS refs"
  edition          = "STANDARD"
  processing_units = var.spanner_processing_units
  labels           = { app = "abfs" }
  deletion_policy  = var.deletion_protection ? "PREVENT" : "DELETE"
}

# An empty database: the init Job creates the schema. Terraform does not read the
# schema back, so that is no difference in a later plan.
resource "google_spanner_database" "cas" {
  count = var.create ? 1 : 0

  instance            = google_spanner_instance.refs[0].name
  name                = var.spanner_database
  database_dialect    = "GOOGLE_STANDARD_SQL"
  deletion_protection = var.deletion_protection
}
