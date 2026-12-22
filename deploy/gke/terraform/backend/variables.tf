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

# The variables of common.tfvars, the same in both roots.

variable "project" {
  description = "The project of the cluster and the backend."
  type        = string

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{4,28}[a-z0-9]$", var.project))
    error_message = "Set project to a project ID, such as example-project, not to a project name or number."
  }
}

variable "region" {
  description = "The region of the cluster and the backend."
  type        = string
}

variable "zone" {
  description = "The zone of the Bigtable cluster, where the servers run. Fixed after creation."
  type        = string

  validation {
    condition     = can(regex("^${var.region}-[a-z]$", var.zone))
    error_message = "Set zone to a zone of the region ${var.region}, such as ${var.region}-b."
  }
}

variable "deletion_protection" {
  description = "Refuse to delete the cluster and its system pool, the Gateway address, the image repository, the accounts of the server and the init Job, and the backend. It does not protect their access: a destroy removes that first. Only for a throwaway install: set it to false and apply before a destroy."
  type        = bool
  default     = true
}

# Backend.

variable "create" {
  description = "Create the Spanner instance and database, the Bigtable instance and the bucket. With false they exist, and only the access of the ABFS accounts is granted. Never change true to false later: that plans the deletion of the backend."
  type        = bool
  default     = true
}

variable "spanner_instance" {
  description = "The Spanner instance, for projects and refs."
  type        = string
  default     = "abfs"
}

variable "spanner_database" {
  description = "The Spanner database."
  type        = string
  default     = "cas"
}

variable "spanner_processing_units" {
  description = "The Spanner compute capacity. Spanner holds projects and refs only; raise it by hand on CPU."
  type        = number
  default     = 100

  validation {
    condition     = var.spanner_processing_units >= 100 && var.spanner_processing_units % (var.spanner_processing_units < 1000 ? 100 : 1000) == 0
    error_message = "Set spanner_processing_units to 100 to 1000 in steps of 100, or to a multiple of 1000."
  }
}

variable "bigtable_instance" {
  description = "The Bigtable instance, for objects and map results."
  type        = string
  default     = "abfs-objects"

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{4,31}[a-z0-9]$", var.bigtable_instance))
    error_message = "Set bigtable_instance to 6 to 33 lower-case letters, digits and hyphens."
  }
}

variable "bigtable_cluster" {
  description = "The one cluster of a new Bigtable instance. Fixed after creation."
  type        = string
  default     = "abfs-objects-c1"

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{4,28}[a-z0-9]$", var.bigtable_cluster))
    error_message = "Set bigtable_cluster to 6 to 30 lower-case letters, digits and hyphens."
  }
}

variable "bigtable_min_nodes" {
  description = "The fewest Bigtable nodes. Set it for the morning ramp: new nodes take up to 20 minutes to carry load."
  type        = number
  default     = 1
}

variable "bigtable_max_nodes" {
  description = "The most Bigtable nodes, the cost cap. It counts against the node quota of the zone."
  type        = number
  default     = 3

  validation {
    condition     = var.bigtable_max_nodes >= var.bigtable_min_nodes && var.bigtable_max_nodes <= 10 * var.bigtable_min_nodes
    error_message = "Set bigtable_max_nodes from bigtable_min_nodes to 10 times bigtable_min_nodes."
  }
}

variable "bigtable_cpu_target" {
  description = "The CPU use in percent that Bigtable autoscaling keeps. 60 suits the latency of the servers."
  type        = number
  default     = 60

  validation {
    condition     = var.bigtable_cpu_target >= 10 && var.bigtable_cpu_target <= 80
    error_message = "Set bigtable_cpu_target to 10 to 80."
  }
}

variable "bucket" {
  description = "The bucket for large objects. Bucket names are global. Empty means <project>-abfs-blobs, for a new bucket."
  type        = string
  default     = ""

  validation {
    condition     = var.create || var.bucket != ""
    error_message = "With create = false, set bucket to the name of the existing bucket."
  }
}

variable "init_role_id" {
  description = "The ID of the custom role of the init Job. A deleted role blocks its ID for up to 44 days; use another ID then."
  type        = string
  default     = "abfsInit"
}

variable "init_bigtable_role" {
  description = "An existing role for the init Job on the Bigtable instance, for a project that forbids custom roles, such as organizations/123/roles/abfsInit. Empty creates the custom role."
  type        = string
  default     = ""
}
