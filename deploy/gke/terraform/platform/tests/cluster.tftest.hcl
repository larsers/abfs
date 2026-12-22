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

mock_provider "google" {}
mock_provider "google-beta" {}

variables {
  project = "example-project"
  region  = "europe-west4"
  zone    = "europe-west4-b"
}

run "old_machine_series" {
  command = plan
  variables {
    system_machine_type = "n2-standard-4"
  }
  expect_failures = [var.system_machine_type]
}

run "arm_machine_series" {
  command = plan
  variables {
    system_machine_type = "n4a-standard-4"
  }
  expect_failures = [var.system_machine_type]
}

run "first_version_that_drops_traffic" {
  command = plan
  variables {
    gke_version = "1.37.1-gke.3011000"
  }
  expect_failures = [var.gke_version]
}

run "last_version_that_drops_traffic" {
  command = plan
  variables {
    gke_version = "1.37.3-gke.1214000"
  }
  expect_failures = [var.gke_version]
}

run "first_fixed_version" {
  command = plan
  variables {
    gke_version = "1.37.3-gke.1303000"
  }
}

# A higher patch number does not make a lower minor version newer.
run "version_that_needs_a_default_pool" {
  command = plan
  variables {
    gke_version = "1.35.12-gke.9999000"
  }
  expect_failures = [var.gke_version]
}

run "version_without_patch" {
  command = plan
  variables {
    gke_version = "1.37"
  }
  expect_failures = [var.gke_version]
}

run "server_zone_without_nodes" {
  command = plan
  variables {
    node_locations = ["europe-west4-a", "europe-west4-c"]
  }
  expect_failures = [var.node_locations]
}

run "protection" {
  command = plan
  assert {
    condition = (
      google_container_cluster.abfs.deletion_protection &&
      google_container_node_pool.system.deletion_policy == "PREVENT" &&
      google_compute_address.gateway.deletion_policy == "PREVENT" &&
      google_service_account.server.deletion_policy == "PREVENT" &&
      google_service_account.init.deletion_policy == "PREVENT" &&
      google_artifact_registry_repository.abfs[0].deletion_policy == "PREVENT"
    )
    error_message = "The cluster, its system pool, the Gateway address, the two accounts and the repository must be protected by default."
  }
}

run "throwaway" {
  command = plan
  variables {
    deletion_protection = false
  }
  assert {
    condition = (
      !google_container_cluster.abfs.deletion_protection &&
      google_container_node_pool.system.deletion_policy == "DELETE" &&
      google_compute_address.gateway.deletion_policy == "DELETE" &&
      google_service_account.server.deletion_policy == "DELETE" &&
      google_service_account.init.deletion_policy == "DELETE" &&
      google_artifact_registry_repository.abfs[0].deletion_policy == "DELETE"
    )
    error_message = "deletion_protection = false must lift every protection."
  }
}
