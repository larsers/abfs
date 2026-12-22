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

# Copy the directory installs/example to installs/<name> and set the values of
# all files there. This file goes to both Terraform roots, platform and backend.

# The project of the cluster and the backend.
project = "example-project"
region  = "europe-west4"
# The zone of the Bigtable cluster, where the servers run.
zone = "europe-west4-b"

# Only for a throwaway install: false lets Terraform delete the cluster and the
# backend. Apply it before the destroy.
# deletion_protection = false
