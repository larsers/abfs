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

# The starter files of installs/example, which `make terraform` passes with
# -var-file, plan a complete new install.

mock_provider "google" {}
mock_provider "google-beta" {}

run "example" {
  command = plan

  assert {
    condition     = length(google_compute_network.abfs) == 1 && google_container_cluster.abfs.workload_identity_config[0].workload_pool == "${var.project}.svc.id.goog"
    error_message = "The example must create a network and the cluster of its project."
  }
}
