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
  description = "The backend's part of installs/<name>/values-infra.yaml, written by `make tf-values`."
  value = yamlencode({
    backend = {
      project          = var.project
      zone             = var.zone
      spannerInstance  = local.spanner_instance
      spannerDatabase  = local.spanner_database
      bigtableInstance = local.bigtable_instance
      bucket           = local.blobs
    }
  })
}
