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

# The accounts, their exact roles, and the values that the chart gets.

mock_provider "google" {
  mock_resource "google_service_account" {
    defaults = { name = "projects/example-project/serviceAccounts/login" }
  }
}
mock_provider "google-beta" {}

override_resource {
  target = google_service_account.system_nodes
  values = { email = "abfs-system-nodes@example-project.iam.gserviceaccount.com", member = "serviceAccount:system-nodes", name = "projects/example-project/serviceAccounts/system-nodes" }
}
override_resource {
  target = google_service_account.nodes
  values = { email = "abfs-nodes@example-project.iam.gserviceaccount.com", member = "serviceAccount:nodes", name = "projects/example-project/serviceAccounts/nodes" }
}
override_resource {
  target = google_service_account.server
  values = { email = "abfs-server@example-project.iam.gserviceaccount.com", member = "serviceAccount:server", name = "projects/example-project/serviceAccounts/server" }
}
override_resource {
  target = google_service_account.init
  values = { email = "abfs-init@example-project.iam.gserviceaccount.com", member = "serviceAccount:init", name = "projects/example-project/serviceAccounts/init" }
}
override_resource {
  target = google_compute_address.gateway
  values = { address = "10.0.0.10" }
}

variables {
  project = "example-project"
  region  = "europe-west4"
  zone    = "europe-west4-b"
}

run "roles" {
  assert {
    condition = toset([for r in concat(values(google_project_iam_member.system_nodes), values(google_project_iam_member.nodes),
      [google_artifact_registry_repository_iam_member.system_nodes]) : "${r.member} ${r.role}"]) == toset([
      "serviceAccount:system-nodes roles/container.defaultNodeServiceAccount",
      "serviceAccount:system-nodes roles/serviceusage.serviceUsageConsumer",
      "serviceAccount:system-nodes roles/artifactregistry.reader",
      "serviceAccount:nodes roles/container.defaultNodeServiceAccount",
      "serviceAccount:nodes roles/serviceusage.serviceUsageConsumer",
      "serviceAccount:nodes roles/artifactregistry.reader",
    ])
    error_message = "The node accounts must hold exactly these roles."
  }
  assert {
    condition = toset([for r in [google_service_account_iam_member.server_workload_identity, google_service_account_iam_member.init_workload_identity] :
      "${basename(r.service_account_id)} ${r.role} ${r.member}"]) == toset([
      "server roles/iam.workloadIdentityUser serviceAccount:example-project.svc.id.goog[abfs/abfs-server]",
      "init roles/iam.workloadIdentityUser serviceAccount:example-project.svc.id.goog[abfs/abfs-init]",
    ])
    error_message = "The server and the init Job must act as their accounts."
  }
  assert {
    condition = (
      length(google_service_account.login) + length(google_service_account_iam_member.server_token_creator_self) +
      length(google_artifact_registry_repository_iam_member.nodes) + length(google_project_iam_member.registry_service_usage) == 0
    )
    error_message = "The accounts and roles of the options must be off by default."
  }
}

run "helm_values" {
  assert {
    condition = yamldecode(output.helm_values) == {
      image          = { registry = "europe-west4-docker.pkg.dev/example-project/abfs" }
      gateway        = { addressName = "abfs-gateway", vip = "10.0.0.10" }
      computeClasses = { nodeServiceAccount = "abfs-nodes@example-project.iam.gserviceaccount.com" }
      networkPolicy  = { proxyOnlySubnetCidr = "172.16.0.0/22" }
      alerts         = { clusterName = "abfs" }
      server = {
        gcpServiceAccount = "abfs-server@example-project.iam.gserviceaccount.com"
        init              = { gcpServiceAccount = "abfs-init@example-project.iam.gserviceaccount.com" }
      }
    }
    error_message = "values-infra.yaml must have exactly these keys and values."
  }
}

run "google_login" {
  variables {
    google_login = true
  }
  assert {
    condition = {
      for k, r in google_service_account_iam_member.login_workload_identity : k => r.member
      } == {
      abfs-cacheman  = "serviceAccount:example-project.svc.id.goog[abfs-ci/abfs-cacheman]"
      abfs-build     = "serviceAccount:example-project.svc.id.goog[abfs-ci/abfs-build]"
      abfs-pusher    = "serviceAccount:example-project.svc.id.goog[abfs/abfs-pusher]"
      abfs-bootstrap = "serviceAccount:example-project.svc.id.goog[abfs/abfs-bootstrap]"
    }
    error_message = "Each login account must be used by the Kubernetes service account of its name."
  }
}

run "links_content" {
  variables {
    links_content = true
  }
  assert {
    condition = (
      google_service_account_iam_member.server_token_creator_self[0].service_account_id == google_service_account.server.name &&
      google_service_account_iam_member.server_token_creator_self[0].member == "serviceAccount:server"
    )
    error_message = "The server may create tokens for itself only."
  }
}

run "repository_of_another_project" {
  variables {
    image_repository = "projects/example-images/locations/europe/repositories/tools"
  }
  assert {
    condition     = length(google_artifact_registry_repository.abfs) == 0 && yamldecode(output.helm_values).image.registry == "europe-docker.pkg.dev/example-images/tools"
    error_message = "The chart must use the existing repository, and none may be created."
  }
  assert {
    condition = toset([for r in concat(values(google_project_iam_member.registry_service_usage), google_artifact_registry_repository_iam_member.nodes[*],
      [google_artifact_registry_repository_iam_member.system_nodes]) : "${r.project} ${r.member} ${r.role}"]) == toset([
      "example-images serviceAccount:nodes roles/artifactregistry.reader",
      "example-images serviceAccount:nodes roles/serviceusage.serviceUsageConsumer",
      "example-images serviceAccount:system-nodes roles/artifactregistry.reader",
      "example-images serviceAccount:system-nodes roles/serviceusage.serviceUsageConsumer",
    ])
    error_message = "Both node accounts must be able to pull and stream from the other project."
  }
}
