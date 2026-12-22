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

# Checks and builds of the GKE deployment. Run from deploy/gke or the root of the
# release bundle. lint, template, upgrade, kustomize, examples, agents and ddl-check need helm and
# kubectl, upgrade also jq, and no network. ddl, and ddl-check with DDL_SOURCE, read the
# GCP server schema from a source tree or a commit of DDL_REPO. terraform needs Terraform
# and, for the providers, the network; the tf- targets also Google credentials. images and
# bundle need the ABFS repository and docker; bundle also needs the output of images.

SHELL := /bin/bash
.SHELLFLAGS := -euo pipefail -c

CHART := chart/abfs
CI := $(CHART)/ci
KCC := kcc
OUT := out

# Test values: full values files, and overlays that go on top of the seed values.
CI_VALUES := $(CI)/seed-values.yaml $(CI)/steady-values.yaml
CI_OVERLAYS := $(filter-out $(CI)/fail-%,$(wildcard $(CI)/*-overlay.yaml))
# Overlays whose render must fail.
CI_FAILS := $(wildcard $(CI)/fail-*-overlay.yaml)
# The example values carry no digests and no VIP; these stand in for them.
EXAMPLE_VALUES := $(CHART)/values-example.yaml
EXAMPLE_SET := --set image.allowTag=true --set gateway.vip=10.0.0.10

# Earlier releases: <version>-values.yaml and <version>-fixed.json of each.
UPGRADES := $(patsubst %-values.yaml,%,$(wildcard $(CI)/upgrade/*-values.yaml))
FIXED_FIELDS := $(CI)/upgrade/fixed-fields.jq

OVERLAYS := $(wildcard $(KCC)/overlays/*/kustomization.yaml)

# The smoke test files of docs/install.md.
EXAMPLES := docs/examples

# images and bundle.
REGISTRY ?= europe-west4-docker.pkg.dev/example-project/abfs
COMMIT ?= HEAD
CASFS ?=
IMAGES_TXT ?= $(OUT)/images/images.txt

.PHONY: all check lint template upgrade kustomize examples agents ddl ddl-check images bundle clean
.PHONY: terraform tf-plan tf-apply tf-values tf-install

all: check

check: lint template upgrade kustomize examples agents ddl-check

lint:
	@for v in $(CI_VALUES); do \
	  echo "== helm lint $$v"; \
	  helm lint --strict $(CHART) -f $$v; \
	done
	@for o in $(CI_OVERLAYS); do \
	  echo "== helm lint $(CI)/seed-values.yaml + $$o"; \
	  helm lint --strict $(CHART) -f $(CI)/seed-values.yaml -f $$o; \
	done
	@echo "== helm lint $(EXAMPLE_VALUES)"
	@helm lint --strict $(CHART) -f $(EXAMPLE_VALUES) $(EXAMPLE_SET)

# Helm 4 `lint --strict` reports a template fail() only as information and does
# not fail on it, so the render checks and the expected failures are here. An
# overlay's "# expect: <text>" lines name text its render must contain, and a fail
# overlay's "# expect-error: <text>" lines name text its error must contain.
template:
	@mkdir -p $(OUT)/template
	@for v in $(CI_VALUES); do \
	  n=$$(basename $$v .yaml); \
	  helm template abfs $(CHART) -n abfs -f $$v >$(OUT)/template/$$n.yaml; \
	  echo "OK: $$v ($$(grep -c '^kind:' $(OUT)/template/$$n.yaml) objects)"; \
	done
	@for o in $(CI_OVERLAYS); do \
	  n=$$(basename $$o .yaml); \
	  helm template abfs $(CHART) -n abfs -f $(CI)/seed-values.yaml -f $$o >$(OUT)/template/$$n.yaml; \
	  echo "OK: seed-values + $$o ($$(grep -c '^kind:' $(OUT)/template/$$n.yaml) objects)"; \
	  srv=; proj=; read -r srv proj < <(sed -n 's/^# expect-manifest: //p' $$o) || true; \
	  if [[ -n "$$srv" ]]; then \
	    for want in "manifest-server: $$srv" "manifest-project-name: $$proj" \
	        "--kv \"manifest-server=$$srv\"" "--kv \"manifest-project-name=$$proj\""; do \
	      grep -qF -- "$$want" $(OUT)/template/$$n.yaml || { echo "FAIL: $$o: no '$$want' in the render" >&2; exit 1; }; \
	    done; \
	    echo "OK: $$o gives the clients $$srv $$proj"; \
	  fi; \
	  while IFS= read -r want; do \
	    grep -qF -- "$$want" $(OUT)/template/$$n.yaml || { echo "FAIL: $$o: no '$$want' in the render" >&2; exit 1; }; \
	    echo "OK: $$o renders '$$want'"; \
	  done < <(sed -n 's/^# expect: //p' $$o); \
	done
	@helm template abfs $(CHART) -n abfs -f $(EXAMPLE_VALUES) $(EXAMPLE_SET) >$(OUT)/template/example.yaml
	@echo "OK: $(EXAMPLE_VALUES) ($$(grep -c '^kind:' $(OUT)/template/example.yaml) objects)"
	@show() { helm template abfs $(CHART) -n abfs -f $(CI)/seed-values.yaml --show-only "templates/$$1" "$${@:2}"; } ; \
	want() { grep -qxF -- "$$2" <<<"$$1" || { echo "FAIL: $$3 lacks '$$2'" >&2; exit 1; }; } ; \
	s=$$(show server-deployment.yaml); \
	for w in '      automountServiceAccountToken: false' '          topologyKey: kubernetes.io/hostname' \
	    '          whenUnsatisfiable: ScheduleAnyway' '          nodeTaintsPolicy: Honor' '          startupProbe:'; do \
	  want "$$s" "$$w" "the server Deployment"; \
	done; \
	[[ $$(grep -A2 '^          startupProbe:$$' <<<"$$s" | tail -n 1) == '              port: 50051' ]] || \
	  { echo "FAIL: the server startup probe is not TCP on 50051" >&2; exit 1; }; \
	echo "OK: the server has a TCP startup probe, spreads over nodes and mounts no token"; \
	[[ $$(show pdb.yaml | grep -cxF '  unhealthyPodEvictionPolicy: AlwaysAllow') == 2 ]] || \
	  { echo "FAIL: not both PodDisruptionBudgets allow the eviction of pods that are not ready" >&2; exit 1; }; \
	echo "OK: both PodDisruptionBudgets allow the eviction of pods that are not ready"; \
	p=$$(show pusher-statefulset.yaml); \
	want "$$p" '              path: /info' "the pusher StatefulSet"; \
	if grep -qE '^          (liveness|startup)Probe:' <<<"$$p"; then echo "FAIL: the pusher has a liveness or startup probe" >&2; exit 1; fi; \
	echo "OK: the pusher is ready on /info and has no liveness probe"; \
	want "$$p" '        - name: git-pusher-seed' "the seed pusher StatefulSet"; \
	want "$$(show pusher-statefulset.yaml --set pusher.phase=steady)" '        - name: git-pusher' "the steady pusher StatefulSet"; \
	pv=$$(show pusher-vpa.yaml --set pusher.phase=steady); \
	want "$$pv" '      - containerName: git-pusher' "the pusher VerticalPodAutoscaler"; \
	[[ $$(grep -A1 -xF '      - containerName: "*"' <<<"$$pv" | tail -n 1) == '        mode: "Off"' ]] || \
	  { echo "FAIL: the pusher VerticalPodAutoscaler has no '*' container policy in mode Off" >&2; exit 1; }; \
	ar=$$(show alert-rules.yaml --set alerts.enabled=true --set alerts.clusterName=x); \
	grep -qF 'container_name=~"git-pusher(-seed)?"' <<<"$$ar" || \
	  { echo "FAIL: AbfsPusherRestarted does not match both pusher container names" >&2; exit 1; }; \
	echo "OK: the pusher container is git-pusher-seed in seed and git-pusher in steady, the VPA controls only git-pusher, and the restart alert matches both"; \
	grep -qF 'alert: AbfsCachemanRestarted' <<<"$$ar" && \
	  grep -qF 'namespace_name="abfs-ci", container_name="cacheman"' <<<"$$ar" || \
	  { echo "FAIL: AbfsCachemanRestarted does not match the cacheman container in abfs-ci" >&2; exit 1; }; \
	if grep -qF 'AbfsCachemanRestarted' <<<"$$(show alert-rules.yaml --set alerts.enabled=true --set alerts.clusterName=x --set ci.enabled=false)"; then \
	  echo "FAIL: ci.enabled=false still renders AbfsCachemanRestarted" >&2; exit 1; \
	fi; \
	echo "OK: AbfsCachemanRestarted matches cacheman in abfs-ci and only renders with ci.enabled"; \
	ao=$$(show alert-rules.yaml --set alerts.enabled=true --set alerts.clusterName=x --set otel.enabled=true); \
	for w in '{__name__="abfs.pusher.project.count"}' '{__name__="abfs.pusher.pool.project.count"}' \
	    '{__name__="abfs.build.progress.stall"'; do \
	  grep -qF -- "$$w" <<<"$$ao" || { echo "FAIL: the alert rules lack '$$w'" >&2; exit 1; }; \
	done; \
	if grep -qE 'abfs_pusher_projects|abfs_pusher_pool_projects|abfs_build_progress_stall_seconds' <<<"$$ao"; then \
	  echo "FAIL: the alert rules still name a metric by its old name" >&2; exit 1; \
	fi; \
	if grep -qxF '  name: abfs-pusher' <<<"$$(show alert-rules.yaml --set alerts.enabled=true --set alerts.clusterName=x --set otel.enabled=false)"; then \
	  echo "FAIL: otel.enabled=false still renders the abfs-pusher Rules" >&2; exit 1; \
	fi; \
	g="--set alerts.enabled=true --set alerts.clusterName=x --set gcCollector.enabled=true --set server.gc.enabled=true"; \
	grep -qxF '  name: abfs-gc-collector' <<<"$$(show alert-rules.yaml $$g --set otel.enabled=true)" || { echo "FAIL: the abfs-gc-collector Rules do not render" >&2; exit 1; }; \
	if grep -qxF '  name: abfs-gc-collector' <<<"$$(show alert-rules.yaml $$g --set otel.enabled=false)"; then \
	  echo "FAIL: otel.enabled=false still renders the abfs-gc-collector Rules" >&2; exit 1; \
	fi; \
	echo "OK: the pusher and build alerts select the OpenTelemetry names with __name__, name no old metric, and the pusher and GC Rules only render with otel.enabled"; \
	r=$$(awk '/^        - alert: AbfsBigtableStorageHigh$$/ { c = 1; print; next } /^        - (alert|record):|^---$$/ { c = 0 } c' <<<"$$ar"); \
	for w in '            bigtable_googleapis_com:cluster_autoscaling_storage_utilization_at_max{monitored_resource="bigtable_cluster",' \
	    '            project_id="example-project", instance="abfs-objects"} > 0.7' '          for: 15m'; do \
	  want "$$r" "$$w" "AbfsBigtableStorageHigh"; \
	done; \
	ar=$$(show alert-rules.yaml --set alerts.enabled=true --set alerts.clusterName=x --set server.enabled=false \
	  --set bootstrap.computeClass= --set tests.computeClass=); \
	if ! grep -qF 'alert: AbfsNodeDiskHigh' <<<"$$ar" || grep -qF 'AbfsBigtableStorageHigh' <<<"$$ar"; then \
	  echo "FAIL: server.enabled=false does not render the other GlobalRules, or still renders AbfsBigtableStorageHigh" >&2; exit 1; \
	fi; \
	ar=$$(show alert-rules.yaml --set alerts.enabled=true --set alerts.clusterName= --set ci.enabled=false --set pusher.enabled=false); \
	if ! grep -qF 'alert: AbfsBigtableStorageHigh' <<<"$$ar" || grep -qE 'alert: Abfs(NodeDisk|CachemanRestarted|PusherRestarted)' <<<"$$ar"; then \
	  echo "FAIL: a server-only release without alerts.clusterName does not render AbfsBigtableStorageHigh alone" >&2; exit 1; \
	fi; \
	echo "OK: AbfsBigtableStorageHigh reads storage_utilization_at_max of the bigtable_cluster resources of the instance of backend for 15m, only renders with server.enabled, and renders alone in a server-only release without alerts.clusterName"; \
	for v in true false; do \
	  want "$$(show cacheman-daemonset.yaml --set server.gc.enabled=$$v)" "                --kv \"gc-keepalive=$$v\" \\" \
	    "the cacheman DaemonSet with server.gc.enabled $$v"; \
	  want "$$(show bootstrap-configmap.yaml --set server.gc.enabled=$$v)" "        gc-keepalive: $$v" \
	    "the client config with server.gc.enabled $$v"; \
	done; \
	echo "OK: the client config and cacheman's local config carry gc-keepalive of server.gc.enabled, true or false"; \
	co() { show "$$1" --set server.enabled=false --set bootstrap.computeClass= --set tests.computeClass= "$${@:2}"; } ; \
	for v in true false; do \
	  if grep -qF -- '--kv "gc-keepalive=' <<<"$$(co cacheman-daemonset.yaml --set server.gc.enabled=$$v)"; then \
	    echo "FAIL: a release without server.enabled writes gc-keepalive into cacheman's local config" >&2; exit 1; \
	  fi; \
	done; \
	if grep -q '^  clients-configs:' <<<"$$(co bootstrap-configmap.yaml)" || grep -qF 'config:clients/configs=' <<<"$$(co bootstrap-job.yaml)"; then \
	  echo "FAIL: a release without server.enabled writes config:clients/configs" >&2; exit 1; \
	fi; \
	want "$$(co bootstrap-job.yaml)" '              set -- "config:git-pusher/default=/config/git-pusher-default"' "the bootstrap Job without server.enabled"; \
	b=$$(show bootstrap-job.yaml); \
	want "$$b" '              set -- "config:git-pusher/default=/config/git-pusher-default" "config:clients/configs=/config/clients-configs"' "the bootstrap Job"; \
	want "$$b" '    "helm.sh/hook": post-install,post-upgrade,post-rollback' "the bootstrap Job"; \
	helm template abfs $(CHART) -n abfs -f $(CI)/seed-values.yaml -f $(CI)/fail-gc-keepalive-overlay.yaml \
	  --set bootstrap.clientConfig.gc-keepalive=null >/dev/null || \
	  { echo "FAIL: --set bootstrap.clientConfig.gc-keepalive=null does not clear the value" >&2; exit 1; }; \
	echo "OK: a release without server.enabled writes no gc-keepalive and no client config, the bootstrap Job also runs after a rollback, and a null gc-keepalive counts as unset"; \
	v=$$(show cacheman-vpa.yaml); \
	for w in '    kind: DaemonSet' '    updateMode: "Off"' '        controlledResources: ["memory"]'; do \
	  want "$$v" "$$w" "the cacheman VerticalPodAutoscaler"; \
	done; \
	if grep -q '^kind:' <<<"$$(show cacheman-vpa.yaml --set ci.enabled=false)"; then \
	  echo "FAIL: ci.enabled=false still renders the cacheman VerticalPodAutoscaler" >&2; exit 1; \
	fi; \
	echo "OK: the cacheman VerticalPodAutoscaler is Off, memory only, and only with ci.enabled"; \
	pc=$$(show ci-priorityclass.yaml); \
	for w in 'kind: PriorityClass' '  name: abfs-ci-node' 'value: 1000000000' 'globalDefault: false' \
	    'preemptionPolicy: PreemptLowerPriority'; do \
	  want "$$pc" "$$w" "the CI PriorityClass"; \
	done; \
	for t in cacheman-daemonset.yaml casfs-loader-daemonset.yaml; do \
	  want "$$(show $$t)" '      priorityClassName: abfs-ci-node' "templates/$$t"; \
	done; \
	if grep -q '^kind:' <<<"$$(show ci-priorityclass.yaml --set ci.enabled=false)"; then \
	  echo "FAIL: ci.enabled=false still renders the CI PriorityClass" >&2; exit 1; \
	fi; \
	echo "OK: cacheman and the casfs loader run at the PriorityClass abfs-ci-node, which preempts build pods"; \
	cc=$$(show computeclasses.yaml); \
	for k in ci server pusher-seed pusher-steady; do \
	  c=$$(awk -v n="  name: abfs-$$k" '$$0 == n { c = 1 } /^---$$/ { c = 0 } c' <<<"$$cc"); \
	  for w in '      enableSecureBoot: true' '      enableIntegrityMonitoring: true'; do \
	    want "$$c" "$$w" "the ComputeClass abfs-$$k"; \
	  done; \
	done; \
	want "$$(awk '/^  name: abfs-ci$$/ { c = 1 } /^---$$/ { c = 0 } c' <<<"$$cc")" '    imageType: cos_containerd' \
	  "the CI ComputeClass with ci.casfs.provider image"; \
	echo "OK: every ComputeClass turns secure boot and integrity monitoring on, and the CI class runs COS, for ci.casfs.provider image"; \
	c=$$(show computeclasses.yaml --set ci.casfs.provider=daemonset | awk '/^  name: abfs-ci$$/ { c = 1 } /^---$$/ { c = 0 } c'); \
	for w in '    imageType: ubuntu_containerd' '      enableSecureBoot: false' '      enableIntegrityMonitoring: true'; do \
	  want "$$c" "$$w" "the CI ComputeClass with ci.casfs.provider daemonset"; \
	done; \
	echo "OK: the CI class runs Ubuntu with secure boot off and integrity monitoring on for ci.casfs.provider daemonset"; \
	tiers() { awk -v n="  name: abfs-$$1" '$$0 == n { c = 1 } /^---$$/ { c = 0 } \
	  c && /^    - nodepools:/ { print "nodepools" } c && /^      spot:/ { s = $$2 } c && /^        zones:/ { print s " " $$2 }' | uniq | tr '\n' ';'; } ; \
	cc=$$(show computeclasses.yaml -f $(CI)/zone-fallback-overlay.yaml); \
	t=$$(tiers ci <<<"$$cc"); \
	[[ $$t == 'nodepools;true ["europe-west4-b"];false ["europe-west4-b"];true ["europe-west4-a","europe-west4-c"];false ["europe-west4-a","europe-west4-c"];' ]] || \
	  { echo "FAIL: the CI class rules are not nodepools, primary Spot, primary on-demand, fallback Spot, fallback on-demand: $$t" >&2; exit 1; }; \
	t=$$(tiers server <<<"$$cc"); \
	[[ $$t == 'false ["europe-west4-b"];false ["europe-west4-a","europe-west4-c"];' ]] || \
	  { echo "FAIL: the server class rules are not the primary zone, then the fallback zones: $$t" >&2; exit 1; }; \
	[[ $$(grep -c '^        locationPolicy: ANY$$' <<<"$$cc") == $$(grep -cF '        zones: ["europe-west4-a","europe-west4-c"]' <<<"$$cc") ]] || \
	  { echo "FAIL: a fallback rule lacks locationPolicy ANY" >&2; exit 1; }; \
	t=$$(tiers ci <<<"$$(show computeclasses.yaml)"); \
	[[ $$t == 'false ["europe-west4-b"];' ]] || { echo "FAIL: without fallback zones the CI class is not on the primary zone only: $$t" >&2; exit 1; }; \
	echo "OK: the CI and server classes try nodepools, then the primary zone (Spot first), then the fallback zones with locationPolicy ANY; without fallback zones the primary zone only"; \
	sg() { awk '/^  name: abfs-ci$$/ { c = 1 } /^---$$/ { c = 0 } c && /^    - / { if (r != "") print r; r = "" } \
	  c && /^      spot:/ { r = $$2 } c && /^          shutdownGracePeriodSeconds:/ { r = r "/" $$2 } END { if (r != "") print r }' | sort -u | tr '\n' ';'; } ; \
	t=$$(sg <<<"$$cc"); \
	[[ $$t == 'false;true/120;' ]] || { echo "FAIL: not every Spot rule of the CI class, and no other rule, sets shutdownGracePeriodSeconds 120: $$t" >&2; exit 1; }; \
	t=$$(sg <<<"$$(show computeclasses.yaml)"); \
	[[ $$t == 'false;' ]] || { echo "FAIL: without Spot a CI class rule sets shutdownGracePeriodSeconds: $$t" >&2; exit 1; }; \
	echo "OK: the Spot rules of the CI class, and only they, give pods 120 s at node shutdown"; \
	mc() { awk '/^  name: abfs-ci$$/ { c = 1 } /^---$$/ { c = 0 } c && /^    - / { if (n != "") print r " " n; r = $$3; n = "" } \
	  c && /^      spot:/ { r = r " " $$2 } c && /^        targetNodeCount:/ { n = $$2 } c && /^        zones:/ { r = r " " $$2 } \
	  END { if (n != "") print r " " n }' | tr '\n' ';'; } ; \
	t=$$(mc <<<"$$(show computeclasses.yaml -f $(CI)/warm-floor-overlay.yaml)"); \
	[[ $$t == 'n4-standard-32 false ["europe-west4-b"] 3;' ]] || \
	  { echo "FAIL: the warm floor is not on the first on-demand rule of the primary zone alone: $$t" >&2; exit 1; }; \
	t=$$(mc <<<"$$(show computeclasses.yaml -f $(CI)/local-ssd-overlay.yaml --set computeClasses.ci.minimumCapacity.targetNodeCount=2)"); \
	[[ $$t == 'c4d-standard-96-lssd false ["europe-west4-b"] 2;' ]] || \
	  { echo "FAIL: with Local SSD the warm floor is not on the first -lssd rule of the primary zone alone: $$t" >&2; exit 1; }; \
	if grep -qF 'minimumCapacity:' <<<"$$(show computeclasses.yaml -f $(CI)/capacity-buffer-overlay.yaml)"; then \
	  echo "FAIL: a CI class rule carries minimumCapacity with targetNodeCount 0" >&2; exit 1; \
	fi; \
	echo "OK: the warm floor goes on the first on-demand machine type of the primary zone only, Local SSD types included, and targetNodeCount 0 renders none"; \
	for t in cacheman-daemonset.yaml casfs-loader-daemonset.yaml; do \
	  if grep -qF 'buffer.gke.io/standby-capacity-node-suspended' <<<"$$(show $$t)"; then \
	    echo "FAIL: templates/$$t tolerates suspended standby nodes without ci.capacityBuffer" >&2; exit 1; \
	  fi; \
	  [[ $$(show $$t -f $(CI)/capacity-buffer-overlay.yaml | grep -A1 -xF '        - key: buffer.gke.io/standby-capacity-node-suspended' | tail -n 1) == '          operator: Exists' ]] || \
	    { echo "FAIL: templates/$$t lacks the toleration of suspended standby nodes with ci.capacityBuffer" >&2; exit 1; }; \
	done; \
	echo "OK: cacheman and the casfs loader tolerate suspended standby nodes only with ci.capacityBuffer"; \
	j=$$(show ci-example-job.yaml --set ci.exampleJob.enabled=true --set ci.exampleJob.image=example.com/android-build:1); \
	want "$$j" '              set -euo pipefail' "the example Job"; \
	[[ $$(grep -A5 -xF '              cd "$$WORK/src"' <<<"$$j" | tail -n 5 | tr '\n' '|') == \
	    '              set +u|              {|                source build/envsetup.sh && lunch "$$TARGET" && m|              } &|              wait $$!|' ]] || \
	  { echo "FAIL: the example Job does not run its default command in the background after set +u" >&2; exit 1; }; \
	echo "OK: the example Job runs the ABFS steps under set -euo pipefail and its command in the background after set +u"; \
	want "$$j" '      terminationGracePeriodSeconds: 90' "the example Job"; \
	e="              trap '[ -n \"\$${in_exit:-}\" ] || exit 143' TERM|              trap '[ -n \"\$${in_exit:-}\" ] || exit 131' QUIT|"; \
	e+="              trap 'rc=\$$? in_exit=1; cd /; if [ \"\$$(stat -f -c %t \"\$$WORK/src\" 2>/dev/null)\" = ca5f5000 ]; then abfs -i ci unmount --kill \"\$$WORK/src\" || abfs -i ci unmount --kill \"\$$WORK/src\" || echo \"unmount failed\" >&2; fi; exit \$$rc' EXIT|"; \
	e+='              set -euo pipefail|              mkdir -p "$$HOME" "$$WORK/src"|'; \
	e+='              abfs -i ci ready -b "$$BRANCH" --wait --timeout 2h -o "$$WORK/pinned.xml" &|              wait $$!|'; \
	t=$$(awk '/^        - name: build$$/ { b = 1 } b && /^            - [|]$$/ { b = 0; n = 7; next } n-- > 0' <<<"$$j" | tr '\n' '|'); \
	[[ $$t == "$$e" ]] || \
	  { echo "FAIL: the example Job does not start with the TERM, QUIT and EXIT traps, then set, mkdir and ready in the background: $$t" >&2; exit 1; }; \
	echo "OK: the example Job sets its traps first, ignores signals during the EXIT trap, unmounts a casfs mount with --kill and once more if that fails, keeps the exit status of the build, waits for ready in the background and has 90 s to stop"; \
	c=$$(show cacheman-daemonset.yaml); \
	want "$$c" '      terminationGracePeriodSeconds: 105' "the cacheman DaemonSet"; \
	for w in '            preStop:' '                    end=$$((SECONDS + 90))' \
	    '                    while [ "$$(cat /sys/module/casfs/refcnt 2>/dev/null || echo 0)" != 0 ] && [ "$$SECONDS" -lt "$$end" ]; do' \
	    '                      timeout -k 2 "$$left" abfs -i ci cacheman wait -t "$$left" || true'; do \
	  want "$$c" "$$w" "the cacheman preStop hook"; \
	done; \
	echo "OK: cacheman has 105 s to stop, and its preStop hook serves the node's casfs mounts, then pushes its queue, 90 s at most"; \
	wc=$$(awk '/^        - name: wait-for-cacheman$$/ { c = 1; print; next } c && /^        - name: |^      containers:$$/ { c = 0 } c' <<<"$$j"); \
	for w in \
	    '              until [ -x /var/lib/abfs/bin/abfs ] && timeout -k 2 8 /var/lib/abfs/bin/abfs -i ci cacheman ping -t 5s; do' \
	    '            - name: USER' '            - name: ABFS_BASE_DIR' \
	    '              cpu: 10m' '              memory: 32Mi' '              memory: 128Mi'; do \
	  want "$$wc" "$$w" "the wait-for-cacheman init container"; \
	done; \
	echo "OK: wait-for-cacheman pings cacheman with a timeout, sets USER and ABFS_BASE_DIR, and sets resource requests and a memory limit"; \
	helm template abfs $(CHART) -n abfs -f $(CI)/seed-values.yaml -f $(CI)/fail-evict-threshold-overlay.yaml \
	  --set ci.cacheman.evictThreshold=null >/dev/null || \
	  { echo "FAIL: --set ci.cacheman.evictThreshold=null does not clear the removed value" >&2; exit 1; }; \
	echo "OK: --set ci.cacheman.evictThreshold=null clears the removed value"; \
	ssd="--set ci.localSsd.enabled=true --set ci.hostCacheDir=/var/lib/kubelet/abfs --set ci.buildDisk=150Gi"; \
	for s in standard highmem; do for nd in 32:2 48:4 64:6 96:8 192:16 384:32; do \
	  t=c4d-$$s-$${nd%:*}-lssd; \
	  c=$$(show computeclasses.yaml $$ssd --set "computeClasses.ci.machineTypes={$$t}"); \
	  [[ $$(grep -A6 -xF "    - machineType: $$t" <<<"$$c" | grep -E '^        (bootDiskSize|localSSDCount):' | tr '\n' '|') == \
	      "        bootDiskSize: 200|        localSSDCount: $${nd#*:}|" ]] || \
	    { echo "FAIL: the CI ComputeClass rule of $$t lacks bootDiskSize 200 or localSSDCount $${nd#*:}" >&2; exit 1; }; \
	done; done; \
	if show computeclasses.yaml $$ssd --set "computeClasses.ci.machineTypes={c4d-standard-16-lssd}" >/dev/null 2>$(OUT)/template/fail.err || \
	    ! grep -qF '"c4d-standard-16-lssd" attaches Local SSD; the chart supports only' $(OUT)/template/fail.err; then \
	  echo "FAIL: c4d-standard-16-lssd, outside the Local SSD table, does not fail as such: $$(cat $(OUT)/template/fail.err)" >&2; exit 1; \
	fi; \
	echo "OK: every C4D -lssd rule of the table has a 200 GiB boot disk and the shape's localSSDCount, and a C4D -lssd type outside it fails"; \
	for pe in ci.families:c3 server.families:n2 pusherSeed.families:n4a pusherSteady.families:c4a \
	    ci.machineTypes:c3-standard-44 ci.machineTypes:c4a-standard-32; do \
	  if show computeclasses.yaml --set "computeClasses.$${pe%:*}={$${pe#*:}}" >/dev/null 2>$(OUT)/template/fail.err || \
	      ! grep -qF "computeClasses.$${pe%:*} entry \"$${pe#*:}\": the chart supports only the x86 machine series n4, n4d, c4 and c4d" $(OUT)/template/fail.err; then \
	    echo "FAIL: $${pe#*:} in computeClasses.$${pe%:*} does not fail as such: $$(cat $(OUT)/template/fail.err)" >&2; exit 1; \
	  fi; \
	done; \
	show computeclasses.yaml --set ci.enabled=false --set 'computeClasses.ci.machineTypes={c3-standard-44}' >/dev/null || \
	  { echo "FAIL: a machine type of a class that is not rendered fails" >&2; exit 1; }; \
	want "$$(show computeclasses.yaml --set 'computeClasses.ci.machineTypes={n4-custom-32-131072}')" '    - machineType: n4-custom-32-131072' \
	  "the CI ComputeClass with a custom type"; \
	echo "OK: every families list and the CI machine types refuse a machine series other than n4, n4d, c4 and c4d, and accept a custom type"
	@login() { helm template abfs $(CHART) -n abfs -f $(CI)/seed-values.yaml "$$@"; } ; \
	diff <(login) <(login --set googleLogin.hostname=abfs.example.com --set googleLogin.audit=true \
	  --set 'googleLogin.roles.writer={domain:example.com}') >/dev/null || \
	  { echo "FAIL: googleLogin changes the render without googleLogin.enabled" >&2; exit 1; }; \
	if grep -qE 'gcpsa|tls-server-name|--auth-enabled|--roles-file|port: 443|serviceAccountName: abfs-(cacheman|build|pusher|bootstrap)' <<<"$$(login)"; then \
	  echo "FAIL: the default render has a part of the Google login" >&2; exit 1; \
	fi; \
	r=$$(login -f $(CI)/google-login-overlay.yaml); \
	if grep -qE -- '--auth-enabled|--roles-file|name: abfs-roles' <<<"$$r"; then \
	  echo "FAIL: googleLogin.enabled alone changes the server" >&2; exit 1; \
	fi; \
	ports() { login -f $(CI)/$$1 --show-only templates/gateway.yaml | sed -n '/^  listeners:/,/^---/s/^      port: //p' | tr '\n' ' '; } ; \
	[[ $$(ports google-login-overlay.yaml) == '50051 443 ' && $$(ports google-login-required-overlay.yaml) == '443 ' ]] || \
	  { echo "FAIL: the Gateway does not listen on 50051 and 443 with googleLogin.enabled, and on 443 alone with required" >&2; exit 1; }; \
	r=$$(login -f $(CI)/google-login-required-overlay.yaml); \
	if grep -qF '10.0.0.10:50051' <<<"$$r"; then \
	  echo "FAIL: with googleLogin.required a client still uses the plaintext port" >&2; exit 1; \
	fi; \
	for r in "$$(login)" "$$(login -f $(CI)/google-login-overlay.yaml)" "$$r"; do \
	  if grep -qF 'gcpsa' <<<"$$(grep -F -- '10.0.0.10:' <<<"$$r" | grep -F -- '--disable-tls ')"; then \
	    echo "FAIL: a client sends a login to the Gateway without TLS" >&2; exit 1; \
	  fi; \
	done; \
	grep -qxF '    audit: true' <<<"$$(login -f $(CI)/google-login-required-overlay.yaml --set googleLogin.audit=true)" || \
	  { echo "FAIL: googleLogin.audit does not reach the roles file" >&2; exit 1; }; \
	echo "OK: googleLogin changes nothing without enabled, enabled leaves the server alone, required leaves no plaintext port on the Gateway, and no client sends a login to the Gateway without TLS"
	@with() { helm template abfs $(CHART) -n abfs -f $(CI)/seed-values.yaml "$$@"; } ; \
	r=$$(with; with --set server.init.enabled=true --set server.enabled=false --set bootstrap.computeClass= --set tests.computeClass=); \
	if grep -qF 'abfs-init' <<<"$$r"; then \
	  echo "FAIL: the init Job renders without server.init.enabled or without server.enabled" >&2; exit 1; \
	fi; \
	j=$$(with --set server.init.enabled=true --show-only templates/init-job.yaml); \
	a=$$(with --set server.init.enabled=true --show-only templates/init-serviceaccount.yaml); \
	for w in '    "helm.sh/hook": pre-install,pre-upgrade' '    "helm.sh/hook-delete-policy": before-hook-creation'; do \
	  for o in "$$j" "$$a"; do \
	    grep -qxF -- "$$w" <<<"$$o" || { echo "FAIL: the init Job or its ServiceAccount lacks '$$w'" >&2; exit 1; }; \
	  done; \
	done; \
	weight() { sed -n 's/^    "helm.sh\/hook-weight": "\(.*\)"$$/\1/p' <<<"$$1"; } ; \
	[[ $$(weight "$$a") -lt $$(weight "$$j") ]] || { echo "FAIL: the ServiceAccount of the init Job is not created before the Job" >&2; exit 1; }; \
	for w in '      serviceAccountName: abfs-init' '      automountServiceAccountToken: false' '      restartPolicy: Never' \
	    '  backoffLimit: 0' '            readOnlyRootFilesystem: true' '            - --project=example-project' \
	    '            - --bucket=example-project-abfs-blobs'; do \
	  grep -qxF -- "$$w" <<<"$$j" || { echo "FAIL: the init Job lacks '$$w'" >&2; exit 1; }; \
	done; \
	if grep -qE -- '--gc$$|^      (nodeSelector|tolerations):' <<<"$$j"; then \
	  echo "FAIL: the init Job passes --gc without server.gc.enabled, or does not run on the system pool" >&2; exit 1; \
	fi; \
	j=$$(with --is-upgrade --set server.init.enabled=true --set server.init.computeClass=abfs-server --show-only templates/init-job.yaml); \
	grep -qxF '        cloud.google.com/compute-class: abfs-server' <<<"$$j" || \
	  { echo "FAIL: an upgrade cannot run the init Job on the class abfs-server" >&2; exit 1; }; \
	echo "OK: the init Job is off by default, runs after its ServiceAccount and before the rest, on the system pool, and passes --gc only with server.gc.enabled"; \
	c=$$(with -f $(CI)/local-ssd-overlay.yaml --set computeClasses.ci.bootDiskIops=20000 --set computeClasses.ci.bootDiskThroughput=1200 \
	  --show-only templates/computeclasses.yaml | \
	  awk '/^    - machineType:/ { t = $$3 } /^        bootDiskProvisioned(Iops|Throughput):/ { printf "%s %s;", t, $$2 }'); \
	[[ $$c == 'n4-standard-32 20000;n4-standard-32 1200;' ]] || \
	  { echo "FAIL: the CI boot disk speed is not on the types without Local SSD alone: $$c" >&2; exit 1; }; \
	echo "OK: the CI boot disk speed goes on every type but the Local SSD ones"; \
	up() { with --set server.reapi.enabled=true --set server.memoryLimit=52Gi "$$@"; } ; \
	speed="--set pusher.dataDisk.storageClass=abfs-pusher-hyperdisk --set pusher.dataDisk.iops=6000"; \
	c=$$(up $$speed | awk '/^kind: StorageClass$$/ { s = 1 } s && /^  name:/ { n = $$2; s = 0 } /^  provisioned-iops/ { n = n "+iops" } /^volumeBindingMode:/ { printf "%s;", n }'); \
	[[ $$c == 'abfs-pusher-hyperdisk+iops;abfs-hyperdisk-balanced;' ]] || \
	  { echo "FAIL: the upload disks of the servers have no StorageClass of their own next to pusher disks with a speed: $$c" >&2; exit 1; }; \
	grep -qxF '                storageClassName: abfs-hyperdisk-balanced' <<<"$$(up $$speed)" || \
	  { echo "FAIL: the upload disks of the servers use the speed of the pusher disks" >&2; exit 1; }; \
	echo "OK: the upload disks of the servers do not take the speed of the pusher disks"
	@for o in $(CI_FAILS); do \
	  if helm template abfs $(CHART) -n abfs -f $(CI)/seed-values.yaml -f $$o >/dev/null 2>$(OUT)/template/fail.err; then \
	    echo "FAIL: seed-values + $$o rendered, but must fail" >&2; exit 1; \
	  fi; \
	  while IFS= read -r want; do \
	    grep -qF -- "$$want" $(OUT)/template/fail.err || { echo "FAIL: $$o: the error lacks '$$want': $$(cat $(OUT)/template/fail.err)" >&2; exit 1; }; \
	  done < <(sed -n 's/^# expect-error: //p' $$o); \
	  echo "OK: seed-values + $$o fails as expected: $$(sed -n 's/^Error: execution error at ([^)]*): //p' $(OUT)/template/fail.err | head -n 1)"; \
	done
	@if helm template abfs $(CHART) -n abfs -f $(CI)/seed-values.yaml --set image.server.digest= >/dev/null 2>$(OUT)/template/fail.err; then \
	  echo "FAIL: an empty digest rendered, but must fail" >&2; exit 1; \
	fi
	@echo "OK: an empty digest fails as expected: $$(grep -o 'image.server.digest.*' $(OUT)/template/fail.err)"
	@gc() { helm template abfs $(CHART) -n abfs -f $(CI)/seed-values.yaml --set server.gc.enabled=true \
	  --set gcCollector.enabled=true "$$@"; } ; \
	c=$$(gc --show-only templates/gc-collector-cronjob.yaml); \
	grep -qxF -- '                - --dry-run' <<<"$$c" || { echo "FAIL: the default collector does not run --dry-run" >&2; exit 1; }; \
	if grep -qE -- '--(min-replicas|delete-types)' <<<"$$c"; then echo "FAIL: the dry run passes --min-replicas or --delete-types" >&2; exit 1; fi; \
	if grep -qF -- '--retention' <<<"$$c"; then echo "FAIL: the default collector passes --retention" >&2; exit 1; fi; \
	c=$$(gc --show-only templates/gc-collector-cronjob.yaml --set gcCollector.mode=condemn); \
	grep -qxF -- '                - --min-replicas=2' <<<"$$c" || { echo "FAIL: condemn mode lacks --min-replicas=2" >&2; exit 1; }; \
	if grep -qE -- '--(delete-types|deadline)' <<<"$$c"; then echo "FAIL: condemn mode passes --delete-types or --deadline" >&2; exit 1; fi; \
	c=$$(gc --show-only templates/gc-collector-cronjob.yaml --set gcCollector.mode=delete --set 'gcCollector.deleteTypes={commit}'); \
	grep -qxF -- '                - --deadline=14400s' <<<"$$c" || { echo "FAIL: delete mode lacks --deadline=14400s" >&2; exit 1; }; \
	c=$$(gc --show-only templates/gc-collector-cronjob.yaml --set gcCollector.mode=delete --set 'gcCollector.deleteTypes={commit}' \
	  --set-json gcCollector.deadlineSeconds=1000000); \
	grep -qxF -- '      activeDeadlineSeconds: 1000000' <<<"$$c" && grep -qxF -- '                - --deadline=1000000s' <<<"$$c" || \
	  { echo "FAIL: a deadlineSeconds of 1000000 from a values file does not render as an integer" >&2; exit 1; }; \
	for m in dry-run condemn delete; do \
	  c=$$(gc --show-only templates/gc-collector-cronjob.yaml --set gcCollector.mode=$$m --set 'gcCollector.deleteTypes={commit}' \
	    --set gcCollector.retention=360h); \
	  grep -qxF -- '                - --retention=360h' <<<"$$c" || { echo "FAIL: $$m mode lacks --retention=360h" >&2; exit 1; }; \
	  if grep -qE -- '--(mount-idle|grace|build-retention|snapshot-retention|map-retention|longest-push|accept-mounts-without-keepalive)' <<<"$$c"; then \
	    echo "FAIL: $$m mode passes a collector flag the chart does not set" >&2; exit 1; \
	  fi; \
	done; \
	bad() { if gc --set "$$1" >/dev/null 2>$(OUT)/template/fail.err; then echo "FAIL: $$1 rendered, but must fail" >&2; exit 1; fi; \
	  grep -qF -- "$$2" $(OUT)/template/fail.err || { echo "FAIL: $$1: the error lacks '$$2': $$(cat $(OUT)/template/fail.err)" >&2; exit 1; }; } ; \
	bad gcCollector.retention=1000000h "at '/gcCollector/retention'"; \
	bad gcCollector.retention=0h "at '/gcCollector/retention'"; \
	bad gcCollector.deadlineSeconds=3599 "at '/gcCollector/deadlineSeconds': minimum"; \
	bad gcCollector.bigtableAppProfile=abfs-gc "additional properties 'bigtableAppProfile' not allowed"; \
	bad 'gcCollector.deleteTypes={build}' "at '/gcCollector/deleteTypes/0'"; \
	bad 'server.extraArgs={--gc=true}' 'server.extraArgs "--gc=true": set server.gc.enabled'; \
	c=$$(gc --show-only templates/gc-collector-cronjob.yaml --set gcCollector.mode=delete --set gcCollector.retention=999999h \
	  --set 'gcCollector.deleteTypes={commit,tag,project-status,build-start,build-info,build-request,build-result,tree,deeptree,blob}'); \
	grep -qxF -- '                - --delete-types=commit,tag,project-status,build-start,build-info,build-request,build-result,tree,deeptree,blob' <<<"$$c" && \
	  grep -qxF -- '                - --retention=999999h' <<<"$$c" || \
	  { echo "FAIL: the documented delete types or a retention of 999999h do not render" >&2; exit 1; }; \
	echo "OK: the schema refuses a retention of 7 digits or 0, a deadlineSeconds below 3600, gcCollector.bigtableAppProfile and an unknown delete type; --gc in server.extraArgs fails; the documented delete types render"; \
	c=$$(gc --show-only templates/gc-collector-cronjob.yaml --set otel.enabled=false --set alerts.enabled=false); \
	if grep -qE -- 'metrics-provider|OTEL_' <<<"$$c"; then echo "FAIL: the collector exports telemetry with otel.enabled=false" >&2; exit 1; fi; \
	if grep -qF 'alert: AbfsGc' <<<"$$(gc --set alerts.enabled=false)"; then echo "FAIL: alerts.enabled=false renders the GC rules" >&2; exit 1; fi; \
	echo "OK: the collector runs --dry-run by default with the binary's retention, condemn adds only --min-replicas, delete passes --deadline from deadlineSeconds, both deadlines render as integers, every mode passes gcCollector.retention, otel.enabled=false drops telemetry, and no GC rules without alerts"

# An install of an earlier release upgrades with its values file unchanged: the chart
# renders with it in both pusher phases, keeps every object, and changes no field that is
# fixed after creation.
# fixed-fields.jq names the fields and says how to record a release. kubectl annotate
# --local only turns the YAML into JSON; it contacts no cluster.
upgrade:
	@mkdir -p $(OUT)/template
	@[[ -n "$(UPGRADES)" ]] || { echo "FAIL: no earlier release in $(CI)/upgrade" >&2; exit 1; }
	@for u in $(UPGRADES); do for phase in seed steady; do \
	  n=$$(basename $$u); \
	  c=$$(jq length $$u-fixed.json); \
	  [[ $$c -gt 0 ]] || { echo "FAIL: $$u-fixed.json holds no object" >&2; exit 1; }; \
	  helm template abfs $(CHART) -n abfs -f $$u-values.yaml $(EXAMPLE_SET) --set pusher.phase=$$phase >$(OUT)/template/upgrade-$$n.yaml || \
	    { echo "FAIL: the chart does not render with the values of $$n, phase $$phase" >&2; exit 1; }; \
	  KUBECONFIG=/dev/null kubectl annotate --local -f $(OUT)/template/upgrade-$$n.yaml -o json x- | jq -S -s -f $(FIXED_FIELDS) >$(OUT)/template/upgrade-$$n.json; \
	  d=$$(jq -r --slurpfile new $(OUT)/template/upgrade-$$n.json 'to_entries[] | .key as $$o | $$new[0][$$o] as $$now | \
	    if $$now == null then "\($$o) is gone" else .value | to_entries[] | select(.value != $$now[.key]) | \
	    "\($$o) \(.key) was \(.value | tojson), is \($$now[.key] | tojson)" end' $$u-fixed.json); \
	  [[ -z $$d ]] || { echo "FAIL: an upgrade from $$n, phase $$phase, changes what Kubernetes or a running install does not allow:" >&2; echo "$$d" >&2; exit 1; }; \
	  echo "OK: an upgrade from $$n, phase $$phase, keeps its $$c objects and their fixed fields"; \
	done; done

# AGENTS.md stays short, and what it names exists: files, make targets, and the sections
# it quotes after a page.
agents:
	@n=$$(wc -w <AGENTS.md); \
	[[ $$n -le 740 ]] || { echo "FAIL: AGENTS.md has $$n words, more than 740" >&2; exit 1; }; \
	while read -r f; do \
	  [[ -e $$f ]] || { echo "FAIL: AGENTS.md names $$f, which does not exist" >&2; exit 1; }; \
	done < <(grep -oE '`(docs|scripts|chart|kcc|terraform|manifests)/[^`<> ]*`' AGENTS.md | tr -d '`' | sort -u); \
	while read -r t; do \
	  grep -qE "^([a-z-]+ )*$$t( [a-z-]+)*:" Makefile || { echo "FAIL: AGENTS.md names make $$t, which does not exist" >&2; exit 1; }; \
	done < <(grep -oE '`make [a-z-]+' AGENTS.md | sed 's/.* //' | sort -u); \
	c=0; \
	while IFS='|' read -r f h; do \
	  c=$$((c + 1)); \
	  grep -qE "^#+ ([0-9]+\. )?$$h$$" $$f || { echo "FAIL: AGENTS.md names the section $$h, which $$f does not have" >&2; exit 1; }; \
	done < <(grep -oE '`docs/[a-z-]+\.md`, "[^"]+"' AGENTS.md | sed 's/`\(.*\)`, "\(.*\)"/\1|\2/'); \
	[[ $$c -gt 0 ]] || { echo "FAIL: no section found in AGENTS.md" >&2; exit 1; }; \
	echo "OK: AGENTS.md has $$n words, and its files, make targets and $$c sections exist"

# The smoke test values render on the example values, replace its pool, and give the
# clients the server and project of the manifest host; the host file builds, and its
# Service has the name, namespace and port of the pool URL.
#
# The starter values of installs/example render with stand-ins of the two generated files and
# set no value of theirs: the order of the files makes no difference. manifests/namespace.yaml
# has the Pod Security labels of the KCC base.
examples:
	@mkdir -p $(OUT)/template $(OUT)/kustomize
	@v=installs/example/values.yaml; r=$(OUT)/template/install-example; \
	infra="-f $(CI)/install-infra-values.yaml -f $(CI)/install-images-values.yaml"; \
	helm lint --strict $(CHART) -f $$v $$infra >/dev/null; \
	helm template abfs $(CHART) -n abfs -f $$v $$infra >$$r.yaml; \
	helm template abfs $(CHART) -n abfs $$infra -f $$v >$$r-last.yaml; \
	cmp -s $$r.yaml $$r-last.yaml || { echo "FAIL: $$v sets a value of values-infra.yaml or values-images.yaml" >&2; exit 1; }; \
	for want in 'name: abfs-init' 'manifest-project-name: platform/manifest' 'kind: GlobalRules'; do \
	  grep -qF -- "$$want" $$r.yaml || { echo "FAIL: $$v: no '$$want' in the render" >&2; exit 1; }; \
	done; \
	if grep -qF 'kind: StatefulSet' $$r.yaml; then echo "FAIL: $$v starts pushers, and with them the full seed" >&2; exit 1; fi; \
	seed=$$(helm template abfs $(CHART) -n abfs -f $$v $$infra --set pusher.enabled=true); \
	for want in 'storageClassName: abfs-pusher-hyperdisk' 'cloud.google.com/compute-class: abfs-pusher-seed'; do \
	  grep -qF -- "$$want" <<<"$$seed" || { echo "FAIL: $$v with pusher.enabled: no '$$want' in the render" >&2; exit 1; }; \
	done; \
	grep -qF 'cloud.google.com/compute-class: abfs-pusher-steady' <<<"$$(helm template abfs $(CHART) -n abfs -f $$v $$infra -f $(EXAMPLES)/values-smoke.yaml)" || \
	  { echo "FAIL: the smoke test starts no small pushers with $$v" >&2; exit 1; }; \
	echo "OK: $$v ($$(grep -c '^kind:' $$r.yaml) objects) starts no seed before pusher.enabled, also with $(EXAMPLES)/values-smoke.yaml"
	@l=$$(grep '^    pod-security' $(KCC)/base/namespace.yaml); \
	[[ -n $$l && $$(grep '^    pod-security' manifests/namespace.yaml) == "$$l" ]] || \
	  { echo "FAIL: manifests/namespace.yaml does not have the Pod Security labels of the KCC base" >&2; exit 1; }; \
	KUBECONFIG=/dev/null kubectl annotate --local -f manifests/namespace.yaml -o name x- >/dev/null; \
	echo "OK: manifests/namespace.yaml has the Pod Security labels of the KCC base"
	@v=$(EXAMPLES)/values-smoke.yaml; r=$(OUT)/template/smoke.yaml; \
	helm template abfs $(CHART) -n abfs -f $(EXAMPLE_VALUES) $(EXAMPLE_SET) -f $$v >$$r; \
	url=$$(sed -n 's/^ *url: //p' $$v); \
	[[ $$url =~ ^http://([a-z0-9-]+)\.([a-z0-9-]+)\.svc\.cluster\.local:([0-9]+)/([a-z]+)$$ ]] || \
	  { echo "FAIL: $$v: the pool URL $$url is not http://<service>.<namespace>.svc.cluster.local:<port>/<project>" >&2; exit 1; }; \
	svc=$${BASH_REMATCH[1]}; ns=$${BASH_REMATCH[2]}; port=$${BASH_REMATCH[3]}; proj=$${BASH_REMATCH[4]}; \
	for want in "url: $$url" "manifest-server: $$svc.$$ns.svc.cluster.local:$$port" "manifest-project-name: $$proj" \
	    "manifest-scheme: http" "cloud.google.com/compute-class: abfs-pusher-steady"; do \
	  grep -qF -- "$$want" $$r || { echo "FAIL: $$v: no '$$want' in the render" >&2; exit 1; }; \
	done; \
	if grep -q 'platform/manifest' $$r; then echo "FAIL: $$v keeps the pool of $(EXAMPLE_VALUES)" >&2; exit 1; fi; \
	echo "OK: $$v gives the clients $$svc.$$ns.svc.cluster.local:$$port $$proj"; \
	t=$$(mktemp -d); trap 'rm -rf "$$t"' EXIT; \
	cp $(EXAMPLES)/smoke-manifest-host.yaml "$$t/"; \
	printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - smoke-manifest-host.yaml\n' >"$$t/kustomization.yaml"; \
	h=$(OUT)/kustomize/smoke-manifest-host.yaml; kubectl kustomize "$$t" >$$h; \
	[[ $$(grep -c '^kind:' $$h) == 3 ]] || { echo "FAIL: smoke-manifest-host.yaml does not hold three objects" >&2; exit 1; }; \
	awk '/^kind: Service$$/ { s = 1 } /^---$$/ { s = 0 } s' $$h >"$$t/svc.yaml"; \
	for want in "  name: $$svc" "  namespace: $$ns" "    port: $$port"; do \
	  grep -qxF -- "$$want" "$$t/svc.yaml" || { echo "FAIL: the Service of smoke-manifest-host.yaml lacks '$$want'" >&2; exit 1; }; \
	done; \
	grep -qF "path: /$$proj/info/refs" $$h || { echo "FAIL: smoke-manifest-host.yaml does not serve /$$proj" >&2; exit 1; }; \
	echo "OK: $(EXAMPLES)/smoke-manifest-host.yaml (3 objects; Service $$svc.$$ns port $$port serves /$$proj)"

# Each overlay, then the components the example overlay leaves out, then the
# rules that the two backend modes exclude each other, that backend-new holds
# no garbage collector resource, that gc builds only with backend-new, that
# backend-instances is backend-new without the tables and the schema, with the
# same access objects, that gc-app-profile builds only with it, that init-account
# builds with every backend, and that both backend modes grant the server the
# bucket reader role.
kustomize:
	@mkdir -p $(OUT)/kustomize
	@for k in $(OVERLAYS); do \
	  d=$$(dirname $$k); n=$$(basename $$d); \
	  kubectl kustomize $$d >$(OUT)/kustomize/$$n.yaml; \
	  echo "OK: $$d ($$(grep -c '^kind:' $(OUT)/kustomize/$$n.yaml) objects)"; \
	done
	@t=$$(mktemp -d); trap 'rm -rf "$$t"' EXIT; \
	k=$$(realpath --relative-to="$$t" $(KCC)); \
	cp $(KCC)/overlays/example/settings.yaml "$$t/"; \
	kz() { printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - %s/base\n  - settings.yaml\ncomponents:\n' "$$k"; \
	  for c in "$$@"; do printf '  - %s/components/%s\n' "$$k" "$$c"; done; } ; \
	kz backend-existing network/proxy-subnet settings >"$$t/kustomization.yaml"; \
	kubectl kustomize "$$t" >$(OUT)/kustomize/existing-proxy-subnet.yaml; \
	echo "OK: backend-existing + network/proxy-subnet ($$(grep -c '^kind:' $(OUT)/kustomize/existing-proxy-subnet.yaml) objects)"; \
	kz backend-new backend-existing settings >"$$t/kustomization.yaml"; \
	if kubectl kustomize "$$t" >/dev/null 2>&1; then \
	  echo "FAIL: backend-new and backend-existing together built, but must fail" >&2; exit 1; \
	fi; \
	echo "OK: backend-new + backend-existing fails as expected"; \
	kz backend-new settings >"$$t/kustomization.yaml"; \
	kubectl kustomize "$$t" >$(OUT)/kustomize/new.yaml; \
	if grep -qE 'name: abfs-(gc|table-abfsgc|gc-policy-(abfsgc-[et]|objects-abfsgc))$$|family: abfsgc$$|Gc[A-Z][a-z]+ \(' $(OUT)/kustomize/new.yaml; then \
	  echo "FAIL: backend-new without gc holds a garbage collector resource" >&2; exit 1; \
	fi; \
	echo "OK: backend-new without gc holds no garbage collector resource ($$(grep -c '^kind:' $(OUT)/kustomize/new.yaml) objects)"; \
	kz backend-new gc settings >"$$t/kustomization.yaml"; \
	kubectl kustomize "$$t" >$(OUT)/kustomize/new-gc.yaml; \
	[[ $$(grep -cE '^  name: abfs-(table-abfsgc|gc-policy-(abfsgc-[et]|objects-abfsgc))$$|^  - family: abfsgc$$' $(OUT)/kustomize/new-gc.yaml) == 5 ]] || \
	  { echo "FAIL: backend-new + gc lacks the table abfsgc, the family objects:abfsgc or their policies" >&2; exit 1; }; \
	fam() { awk '/^kind: BigtableTable$$/ { t = 1 } /^---$$/ { t = 0 } t && /^  name: abfs-table-objects$$/ { o = 1 } \
	  o && /^  - family: / { printf "%s ", $$3 } /^---$$/ { o = 0 }' "$$1"; } ; \
	[[ $$(fam $(OUT)/kustomize/new.yaml) == "meta data " ]] || \
	  { echo "FAIL: the table objects of backend-new has the families $$(fam $(OUT)/kustomize/new.yaml), not meta data" >&2; exit 1; }; \
	[[ $$(fam $(OUT)/kustomize/new-gc.yaml) == "meta data abfsgc " ]] || \
	  { echo "FAIL: the table objects of backend-new + gc has the families $$(fam $(OUT)/kustomize/new-gc.yaml), not meta data abfsgc" >&2; exit 1; }; \
	awk '/^kind: BigtableAppProfile$$/ { p = 1 } /^---$$/ { p = 0 } p' $(OUT)/kustomize/new-gc.yaml >"$$t/profile.yaml"; \
	for want in '  name: abfs-gc' '  resourceID: abfs-gc' '    name: abfs-objects' \
	    '    allowTransactionalWrites: true' '    clusterId: abfs-objects-c1' '    priority: PRIORITY_LOW'; do \
	  grep -qxF -- "$$want" "$$t/profile.yaml" || { echo "FAIL: the app profile abfs-gc of backend-new + gc lacks '$$want'" >&2; exit 1; }; \
	done; \
	echo "OK: backend-new + gc ($$(grep -c '^kind:' $(OUT)/kustomize/new-gc.yaml) objects; objects families meta data abfsgc; app profile abfs-gc)"; \
	kz backend-existing gc settings >"$$t/kustomization.yaml"; \
	if kubectl kustomize "$$t" >/dev/null 2>&1; then \
	  echo "FAIL: backend-existing and gc together built, but must fail" >&2; exit 1; \
	fi; \
	echo "OK: backend-existing + gc fails as expected"; \
	build() { local o=$$1; shift; kz "$$@" settings >"$$t/kustomization.yaml"; kubectl kustomize "$$t" >"$$o"; } ; \
	kinds() { awk -v want="$$2" 'BEGIN { RS = "\n---\n" } match($$0, /(^|\n)kind: [A-Za-z]+/) { k = substr($$0, RSTART, RLENGTH); sub(/.*kind: /, "", k); if (k ~ want) print $$0 "\n---" }' "$$1"; } ; \
	build $(OUT)/kustomize/instances.yaml backend-instances; \
	build $(OUT)/kustomize/instances-gc.yaml backend-instances gc-app-profile; \
	for f in instances instances-gc; do \
	  if grep -qE '^kind: Bigtable(Table|GCPolicy)$$|^  ddl:' $(OUT)/kustomize/$$f.yaml; then \
	    echo "FAIL: $$f.yaml holds a Bigtable table, a cleanup policy or a ddl list" >&2; exit 1; \
	  fi; \
	done; \
	[[ $$(kinds $(OUT)/kustomize/new.yaml '^IAM' | grep -c '^  name: abfs-server-\(spanner\|bigtable\|storage\)-') == 4 ]] || \
	  { echo "FAIL: backend-new does not hold the four roles of the server on the backend" >&2; exit 1; }; \
	diff <(kinds $(OUT)/kustomize/new.yaml '^(Bigtable(Instance|AppProfile)|[^B].*)$$' | awk '/^  ddl:$$/ { d = 1; next } /^(  )?[a-zA-Z]/ || /^---$$/ { d = 0 } !d') \
	  <(kinds $(OUT)/kustomize/instances.yaml '.') >&2 || \
	  { echo "FAIL: backend-instances differs from backend-new in more than the tables, their cleanup policies and the ddl list" >&2; exit 1; }; \
	echo "OK: backend-instances is backend-new without the tables, their cleanup policies and the ddl list; the access objects are equal"; \
	diff <(kinds $(OUT)/kustomize/new-gc.yaml '^BigtableAppProfile$$') <(kinds $(OUT)/kustomize/instances-gc.yaml '^BigtableAppProfile$$') >&2 || \
	  { echo "FAIL: the app profiles of gc and gc-app-profile differ" >&2; exit 1; }; \
	[[ $$(grep -c '^kind:' $(OUT)/kustomize/instances-gc.yaml) == $$(( $$(grep -c '^kind:' $(OUT)/kustomize/instances.yaml) + 1 )) ]] || \
	  { echo "FAIL: gc-app-profile adds more than the app profile" >&2; exit 1; }; \
	echo "OK: backend-instances + gc-app-profile adds only the app profile of gc"; \
	for bad in 'backend-instances backend-new' 'backend-instances backend-existing' 'backend-instances gc' \
	    'backend-new gc-app-profile' 'backend-new gc gc-app-profile' 'backend-existing gc-app-profile'; do \
	  if build /dev/null $$bad 2>/dev/null; then echo "FAIL: $$bad together built, but must fail" >&2; exit 1; fi; \
	  echo "OK: $${bad// / + } fails as expected"; \
	done; \
	for mode in backend-new backend-existing backend-instances; do \
	  build "$$t/init.yaml" $$mode init-account; \
	  while IFS='|' read -r kind name want; do \
	    m=$$(kinds "$$t/init.yaml" "^$$kind\$$" | awk -v n="$$name" 'BEGIN { RS = "\n---\n" } index($$0 "\n", "\n  name: " n "\n")'); \
	    grep -qxF -- "$$want" <<<"$$m" || { echo "FAIL: init-account with $$mode: $$kind $$name lacks '$$want'" >&2; exit 1; }; \
	  done < <(printf '%s\n' \
	    'IAMServiceAccount|abfs-init|  displayName: ABFS init Job' \
	    'IAMPolicyMember|abfs-init-workload-identity|  member: serviceAccount:example-project.svc.id.goog[abfs/abfs-init]' \
	    'IAMPolicyMember|abfs-init-workload-identity|  role: roles/iam.workloadIdentityUser' \
	    'IAMPolicyMember|abfs-init-spanner-database-user|  role: roles/spanner.databaseUser' \
	    'IAMPolicyMember|abfs-init-spanner-database-user|    external: projects/example-project/instances/abfs/databases/cas' \
	    'IAMPolicyMember|abfs-init-bigtable-tables|  role: projects/example-project/roles/abfsInit' \
	    'IAMPolicyMember|abfs-init-bigtable-tables|    external: projects/example-project/instances/abfs-objects' \
	    'IAMPolicyMember|abfs-init-storage-object-viewer|  role: roles/storage.objectViewer' \
	    'IAMPolicyMember|abfs-init-storage-object-viewer|    external: example-project-abfs-blobs'); \
	  if grep -q '^kind: IAMCustomRole$$' "$$t/init.yaml" || [[ $$(grep -c '^  name: abfs-init' "$$t/init.yaml") != 5 ]]; then \
	    echo "FAIL: init-account with $$mode adds more than the account and its four access objects" >&2; exit 1; \
	  fi; \
	done; \
	printf 'patches:\n  - target: {kind: IAMPolicyMember, name: abfs-init-bigtable-tables}\n    patch: |-\n      - op: replace\n        path: /spec/role\n        value: projects/example-project/roles/otherInit\n' >>"$$t/kustomization.yaml"; \
	[[ $$(kubectl kustomize "$$t" | grep -c '^  role: projects/example-project/roles/otherInit$$') == 1 ]] || \
	  { echo "FAIL: an overlay patch does not change the custom role that init-account names" >&2; exit 1; }; \
	echo "OK: init-account has the account and its four access objects, with every backend; an overlay can name another custom role"
	@br() { awk 'BEGIN { RS = "\n---\n" } /\nkind: IAMPolicyMember\n/ && /\n  name: abfs-server-storage-legacy-bucket-reader\n/' "$$1"; } ; \
	for f in new:'    name: abfs-blobs' existing-proxy-subnet:'    external: example-project-abfs-blobs'; do \
	  m=$$(br $(OUT)/kustomize/$${f%%:*}.yaml); \
	  for want in '  role: roles/storage.legacyBucketReader' '    kind: StorageBucket' "$${f#*:}"; do \
	    grep -qxF -- "$$want" <<<"$$m" || { echo "FAIL: the bucket reader member of $${f%%:*}.yaml lacks '$$want'" >&2; exit 1; }; \
	  done; \
	done; \
	echo "OK: both backend modes grant the server roles/storage.legacyBucketReader on the bucket"
	@sizes() { awk 'BEGIN { RS = "\n---\n" } /\nkind: (BigtableInstance|SpannerInstance)\n/' "$$1" | \
	  awk '/^ *minNodes:/ { mn = $$2 } /^ *maxNodes:/ { mx = $$2 } /^ *cpuTarget:/ { ct = $$2 } /^  processingUnits:/ { pu = $$2 } \
	  END { e = ""; \
	    if (mn != "" || mx != "" || ct != "") { \
	      if (mn !~ /^[0-9]+$$/ || mx !~ /^[0-9]+$$/ || ct !~ /^[0-9]+$$/) e = e "Bigtable minNodes, maxNodes and cpuTarget must be integers; "; \
	      else { if (mn < 1 || mx < mn) e = e "Bigtable needs 1 <= minNodes <= maxNodes; "; \
	        if (mx > 10 * mn) e = e "Bigtable maxNodes " mx " is above 10 x minNodes " mn "; "; \
	        if (ct < 10 || ct > 80) e = e "Bigtable cpuTarget " ct " is outside 10 to 80; " } } \
	    if (pu != "" && (pu !~ /^[0-9]+$$/ || pu < 100 || (pu <= 1000 && pu % 100) || (pu > 1000 && pu % 1000))) \
	      e = e "Spanner processingUnits " pu " is not 100 to 1000 in steps of 100 or a multiple of 1000; "; \
	    printf "%s", e }'; } ; \
	for f in $(OUT)/kustomize/*.yaml; do \
	  e=$$(sizes $$f); [[ -z $$e ]] || { echo "FAIL: $$f: $$e" >&2; exit 1; }; \
	done; \
	echo "OK: every build keeps Bigtable maxNodes at most 10 x minNodes, cpuTarget in 10 to 80, and valid Spanner processing units"; \
	t=$$(mktemp -d); trap 'rm -rf "$$t"' EXIT; \
	k=$$(realpath --relative-to="$$t" $(KCC)); \
	printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - %s/base\n  - settings.yaml\ncomponents:\n  - %s/components/backend-new\n  - %s/components/settings\n' "$$k" "$$k" "$$k" >"$$t/kustomization.yaml"; \
	for bad in 'bigtableMaxNodes: "11"' 'bigtableCpuTarget: "85"' 'spannerProcessingUnits: "1500"'; do \
	  sed "s/^  $${bad%%:*}: .*/  $$bad/" $(KCC)/overlays/example/settings.yaml >"$$t/settings.yaml"; \
	  e=$$(sizes <(kubectl kustomize "$$t")); \
	  [[ -n $$e ]] || { echo "FAIL: settings $$bad passed the size check" >&2; exit 1; }; \
	  echo "OK: settings $$bad fails as expected: $$e"; \
	done; \
	cp $(KCC)/overlays/example/settings.yaml "$$t/settings.yaml"; \
	for mode in backend-new backend-existing; do \
	  printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - %s/base\n  - settings.yaml\ncomponents:\n  - %s/components/%s\n  - %s/components/links-content\n  - %s/components/settings\n' "$$k" "$$k" "$$mode" "$$k" "$$k" >"$$t/kustomization.yaml"; \
	  m=$$(kubectl kustomize "$$t" | awk 'BEGIN { RS = "\n---\n" } /\n  name: abfs-server-token-creator-self\n/'); \
	  for want in '  role: roles/iam.serviceAccountTokenCreator' '    kind: IAMServiceAccount' '      name: abfs-server' '    name: abfs-server'; do \
	    grep -qxF -- "$$want" <<<"$$m" || { echo "FAIL: links-content with $$mode lacks '$$want'" >&2; exit 1; }; \
	  done; \
	done; \
	echo "OK: links-content grants the server roles/iam.serviceAccountTokenCreator on itself, with either backend mode"; \
	for mode in backend-new backend-existing; do \
	  printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - %s/base\n  - settings.yaml\ncomponents:\n  - %s/components/%s\n  - %s/components/google-login\n  - %s/components/settings\n' "$$k" "$$k" "$$mode" "$$k" "$$k" >"$$t/kustomization.yaml"; \
	  kubectl kustomize "$$t" >"$$t/login.yaml"; \
	  for a in abfs-ci/abfs-cacheman abfs-ci/abfs-build abfs/abfs-pusher abfs/abfs-bootstrap; do \
	    n=$${a#*/}; \
	    [[ -n "$$(awk -v n="$$n" 'BEGIN { RS = "\n---\n" } /\nkind: IAMServiceAccount\n/ && index($$0 "\n", "\n  name: " n "\n")' "$$t/login.yaml")" ]] || \
	      { echo "FAIL: google-login with $$mode lacks the account $$n" >&2; exit 1; }; \
	    m=$$(awk -v n="$$n-workload-identity" 'BEGIN { RS = "\n---\n" } index($$0, "\n  name: " n "\n")' "$$t/login.yaml"); \
	    for want in "  member: serviceAccount:example-project.svc.id.goog[$$a]" '  role: roles/iam.workloadIdentityUser' "    name: $$n"; do \
	      grep -qxF -- "$$want" <<<"$$m" || { echo "FAIL: google-login with $$mode lacks '$$want'" >&2; exit 1; }; \
	    done; \
	  done; \
	done; \
	echo "OK: google-login has the four accounts of the clients and their Workload Identity bindings, with either backend mode"

# The schema source of ddl and ddl-check: an ABFS source tree, or a commit of
# DDL_REPO that has the GCP server, for example
#   make check DDL_REPO=<abfs repo> DDL_SOURCE=<commit>
DDL_FILE := $(KCC)/components/backend-new/spanner-database-ddl.yaml
DDL_SOURCE ?=
DDL_REPO ?= .

# Writes the ddl list of DDL_SOURCE to out/ for review. It never writes the KCC
# file: entries there are only ever appended by hand (see docs/runbook.md).
ddl:
	@[[ -n "$(DDL_SOURCE)" ]] || { echo "set DDL_SOURCE=<source dir | commit>, and DDL_REPO=<abfs repo> for a commit" >&2; exit 2; }
	@mkdir -p $(OUT)
	@scripts/gen-ddl.sh -C $(DDL_REPO) -o $(OUT)/spanner-database-ddl.yaml $(DDL_SOURCE)
	@if diff -q $(OUT)/spanner-database-ddl.yaml $(DDL_FILE) >/dev/null; then \
	  echo "OK: $(OUT)/spanner-database-ddl.yaml equals the KCC file"; \
	else \
	  echo "$(OUT)/spanner-database-ddl.yaml differs from the KCC file:"; \
	  diff -u $(DDL_FILE) $(OUT)/spanner-database-ddl.yaml || true; \
	fi

# Without DDL_SOURCE the list is checked against the ddl-base hash of the file.
ddl-check:
	@scripts/check-ddl.sh -C $(DDL_REPO) $(DDL_FILE) $(DDL_SOURCE)

# Offline checks of both Terraform roots, with the inputs of installs/example and
# mocked providers. Not part of check: the first run downloads the providers.
# Mocks do not show the order of creation, so the graph of the platform root is read
# too, from a copy with a local state, because terraform graph wants the state bucket.
TF_ROOTS := platform backend

terraform:
	@terraform fmt -check -diff -recursive terraform
	@terraform fmt -check -diff installs/example
	@mkdir -p $(OUT)/terraform
	@for r in $(TF_ROOTS); do \
	  tf() { TF_DATA_DIR=$(CURDIR)/$(OUT)/terraform/$$r terraform -chdir=terraform/$$r "$$@"; } ; \
	  echo "== terraform validate and test: $$r"; \
	  tf init -backend=false -input=false -lockfile=readonly >$(OUT)/terraform/$$r.log 2>&1 || \
	    { cat $(OUT)/terraform/$$r.log >&2; exit 1; }; \
	  tf validate; \
	  for v in $$(sed -n 's/^\(# \)\{0,1\}\([a-z_]*\) *= .*/\2/p' installs/example/common.tfvars installs/example/$$r.tfvars); do \
	    grep -q "^variable \"$$v\" " terraform/$$r/variables.tf || \
	      { echo "FAIL: installs/example names $$v, which terraform/$$r does not have" >&2; exit 1; }; \
	  done; \
	  tf test -var-file=$(CURDIR)/installs/example/common.tfvars -var-file=$(CURDIR)/installs/example/$$r.tfvars; \
	done
	@g=$(CURDIR)/$(OUT)/terraform/graph; mkdir -p $$g; \
	cat terraform/platform/*.tf >$$g/main.tf; \
	cp terraform/platform/.terraform.lock.hcl $$g/; \
	printf 'terraform {\n  backend "local" {}\n}\n' >$$g/override.tf; \
	tf() { TF_DATA_DIR=$$g/data terraform -chdir=$$g "$$@"; } ; \
	tf init -input=false -lockfile=readonly -plugin-dir=$(CURDIR)/$(OUT)/terraform/platform/providers >$$g/init.log 2>&1 || \
	  { cat $$g/init.log >&2; exit 1; }; \
	tf graph >$$g/graph.dot; \
	grep -qF '"google_dns_managed_zone.google_apis" -> "google_compute_global_forwarding_rule.endpoint"' $$g/graph.dot || \
	  { echo "FAIL: the DNS zones do not wait for the endpoint they point to" >&2; exit 1; }; \
	echo "OK: the DNS zones wait for the endpoint they point to"

# The Terraform of one install, installs/<name>, a copy of installs/example:
#   make tf-plan INSTALL=<name>     saves the plans of both roots; read them
#   make tf-apply INSTALL=<name>    applies exactly these plans; ALLOW_DELETE=1 when
#                                   they delete or replace something
#   make tf-values INSTALL=<name>   writes installs/<name>/values-infra.yaml
tf-plan tf-apply tf-values: tf-install

tf-install:
	@[[ "$(INSTALL)" =~ ^[a-z0-9][a-z0-9-]*$$ ]] || \
	  { echo "set INSTALL=<name>, a directory of installs/ named with lower-case letters, digits and hyphens" >&2; exit 2; }
	@command -v terraform >/dev/null || { echo "terraform not found on the PATH" >&2; exit 2; }
	@for f in common.tfvars platform.tfvars backend.tfvars state.hcl; do \
	  [[ -f installs/$(INSTALL)/$$f ]] || \
	    { echo "installs/$(INSTALL)/$$f not found; copy installs/example to installs/$(INSTALL) and set its values" >&2; exit 2; }; \
	done

# tf <root> <arguments> runs Terraform with a data directory of the install, so
# that two installs never share a state. tf_init <root> selects the state.
TF_SH = d=$(CURDIR)/installs/$(INSTALL); \
	tf() { TF_DATA_DIR=$$d/.terraform/$$1 terraform -chdir=terraform/$$1 "$${@:2}"; } ; \
	tf_init() { tf $$1 init -input=false -lockfile=readonly -backend-config=$$d/state.hcl -backend-config=prefix=abfs/$(INSTALL)/$$1; }

# The old plans go first, so that tf-apply never finds one beside a failed new plan.
tf-plan:
	@rm -f installs/$(INSTALL)/platform.tfplan installs/$(INSTALL)/backend.tfplan
	@$(TF_SH); \
	for r in $(TF_ROOTS); do \
	  echo "== terraform plan: $$r"; \
	  tf_init $$r; \
	  tf $$r plan -input=false -var-file=$$d/common.tfvars -var-file=$$d/$$r.tfvars -out=$$d/$$r.tfplan; \
	done; \
	echo "Read both plans. To apply exactly these: make tf-apply INSTALL=$(INSTALL)"

# Deletion protection acts only when Terraform reaches the protected resource, after it
# deleted what depends on it. So both plans are read before anything is applied, and a
# plan that deletes or replaces something needs ALLOW_DELETE=1.
tf-apply:
	@command -v jq >/dev/null || { echo "jq not found on the PATH" >&2; exit 2; }
	@$(TF_SH); \
	for r in $(TF_ROOTS); do \
	  [[ -f $$d/$$r.tfplan ]] || \
	    { echo "installs/$(INSTALL)/$$r.tfplan not found; run make tf-plan INSTALL=$(INSTALL) and read the plans" >&2; exit 2; }; \
	done; \
	gone=; \
	for r in $(TF_ROOTS); do \
	  plan=$$(tf $$r show -json $$d/$$r.tfplan); \
	  list=$$(jq -r '.resource_changes[]? | select(.change.actions | index("delete")) | (if .change.actions == ["delete"] then "delete " else "replace " end) + .address' <<<"$$plan"); \
	  [[ -z $$list ]] || gone+="$$r:"$$'\n'"$$list"$$'\n'; \
	done; \
	if [[ -n $$gone ]]; then \
	  printf 'These plans delete or replace:\n%s' "$$gone" >&2; \
	  [[ "$(ALLOW_DELETE)" == 1 ]] || \
	    { echo "Nothing was applied. If you want exactly this: make tf-apply INSTALL=$(INSTALL) ALLOW_DELETE=1" >&2; exit 1; }; \
	fi; \
	for r in $(TF_ROOTS); do \
	  echo "== terraform apply: $$r"; \
	  tf $$r apply -input=false $$d/$$r.tfplan || \
	    { echo "the apply of $$r failed; fix the cause, then run make tf-plan INSTALL=$(INSTALL) again" >&2; exit 1; }; \
	  rm installs/$(INSTALL)/$$r.tfplan; \
	done

# Both outputs are read before the file is written.
tf-values:
	@$(TF_SH); \
	values() { tf_init $$1 >/dev/null && tf $$1 output -raw helm_values || \
	  { echo "no output of $$1; run make tf-plan and make tf-apply with INSTALL=$(INSTALL) first" >&2; return 1; }; } ; \
	platform=$$(values platform); \
	backend=$$(values backend); \
	printf '%s\n' "# Written by make tf-values INSTALL=$(INSTALL). Do not edit." "$$platform" "$$backend" >$$d/values-infra.yaml; \
	echo "wrote installs/$(INSTALL)/values-infra.yaml"

# Builds the four images locally, without a push. CASFS is the abfs-casfs
# repository. The base images and Go modules must be in the local caches to
# build offline.
images:
	@[[ -n "$(CASFS)" ]] || { echo "set CASFS=<abfs-casfs repository>" >&2; exit 2; }
	scripts/build-images.sh --casfs $(CASFS) --work $(OUT)/images $(REGISTRY) $(COMMIT)

# The release bundle from the local images of `make images`.
bundle:
	@[[ -f "$(IMAGES_TXT)" ]] || { echo "$(IMAGES_TXT) not found; run make images first" >&2; exit 2; }
	@[[ -n "$(CASFS)" ]] || { echo "set CASFS=<abfs-casfs repository>" >&2; exit 2; }
	scripts/bundle.sh --images $(IMAGES_TXT) --casfs $(CASFS) --from-docker --out $(OUT) $(COMMIT)

clean:
	rm -rf $(OUT)
