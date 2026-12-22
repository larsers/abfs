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

# The inputs of terraform/backend: Spanner, Bigtable, the bucket and the access
# to them. As it is, it creates a new backend with the smallest sizes.
# terraform/backend/variables.tf has every variable with its default.

# Bucket names are global. The default is <project>-abfs-blobs.
# bucket = "example-project-abfs-blobs"

# The Bigtable cost cap, at most 10 times bigtable_min_nodes.
# bigtable_max_nodes = 3

# An existing backend: only the access is granted. Set its names.
# create            = false
# spanner_instance  = "abfs"
# spanner_database  = "cas"
# bigtable_instance = "abfs-objects"
