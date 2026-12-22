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

# The fields of a rendered chart that an upgrade must not change, by object, for
# `make upgrade`. Kubernetes refuses a change of all of them but one: the Google service
# account of a ServiceAccount can change, and the pods then lose their access. Not here:
# the bootstrap Job and the test Pods, whose hooks delete and create them again. An
# absent field counts as its Kubernetes default.
#
# To record a release, take <chart>, the chart/abfs folder of its bundle or commit, copy
# <chart>/values-example.yaml to <version>-values.yaml in this folder, and run from
# deploy/gke:
#
#   helm template abfs <chart> -n abfs -f <chart>/values-example.yaml \
#     --set image.allowTag=true --set gateway.vip=10.0.0.10 >out/release.yaml
#   KUBECONFIG=/dev/null kubectl annotate --local -f out/release.yaml -o json x- |
#     jq -S -s -f chart/abfs/ci/upgrade/fixed-fields.jq >chart/abfs/ci/upgrade/<version>-fixed.json
#
# Never record a release again to make the check pass. After a new field here, record
# every release again from its own chart.

def fixed:
  if .kind == "StatefulSet" then
    .spec | {serviceName, selector, podManagementPolicy: (.podManagementPolicy // "OrderedReady"), volumeClaimTemplates}
  elif .kind == "Deployment" or .kind == "DaemonSet" then
    .spec | {selector}
  elif .kind == "StorageClass" then
    {provisioner, parameters, reclaimPolicy: (.reclaimPolicy // "Delete"), volumeBindingMode: (.volumeBindingMode // "Immediate")}
  elif .kind == "PriorityClass" then
    {value, preemptionPolicy: (.preemptionPolicy // "PreemptLowerPriority")}
  elif .kind == "Service" then
    # None makes the Service headless; a headless Service cannot get an address later.
    {clusterIP: (.spec.clusterIP // "")}
  elif .kind == "ServiceAccount" then
    {"iam.gke.io/gcp-service-account": .metadata.annotations["iam.gke.io/gcp-service-account"]}
  else
    {}
  end;

# The key names a namespace other than the release namespace abfs.
map(.metadata as $m | (if ($m.namespace // "abfs") == "abfs" then "" else $m.namespace + "/" end) as $ns |
  {key: "\(.kind) \($ns)\($m.name)", value: fixed}) | from_entries
