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

# The Cloud Storage bucket of the Terraform state. It must exist, with object
# versioning, before the first run. The state is under abfs/<name>/, with the name of
# this directory: a renamed directory finds no state and plans a second install.
# Installs of several projects can share the bucket; a project holds one install,
# because the names of its accounts and network are fixed.
bucket = "example-project-tfstate"
