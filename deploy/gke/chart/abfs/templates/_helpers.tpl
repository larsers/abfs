{{/*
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
*/}}
{{/*
Names are fixed, never prefixed with the release name: the Workload Identity binding names
the KSA abfs/abfs-server, and the pusher pod names must equal the pool entries. Selector
labels are immutable on live objects; keep them byte-stable and put new labels in
abfs.labels only.
*/}}

{{- define "abfs.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "abfs.labels" -}}
helm.sh/chart: {{ include "abfs.chart" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: abfs
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- with .Values.commonLabels }}
{{ toYaml . }}
{{- end }}
{{- end -}}

{{/* Selector labels of one component. Arg: component name. */}}
{{- define "abfs.selectorLabels" -}}
app.kubernetes.io/name: abfs
app.kubernetes.io/component: {{ . }}
{{- end -}}

{{- define "abfs.server.name" -}}abfs-server{{- end -}}
{{- define "abfs.pusher.name" -}}{{ .Values.pusher.namePrefix }}{{- end -}}
{{- define "abfs.server.port" -}}50051{{- end -}}

{{/* In-cluster server address, used by the bootstrap Job and the Helm test only. */}}
{{- define "abfs.server.service" -}}
{{ include "abfs.server.name" . }}.{{ .Release.Namespace }}.svc:{{ include "abfs.server.port" . }}
{{- end -}}

{{/*
Gateway VIP address, used by pushers, cacheman and build pods: the TLS port with
googleLogin.enabled.
*/}}
{{- define "abfs.vip" -}}
{{- if not .Values.gateway.vip -}}
{{- fail "gateway.vip is required: the IP of the KCC ComputeAddress named by gateway.addressName" -}}
{{- end -}}
{{ .Values.gateway.vip }}:{{ if .Values.googleLogin.enabled }}443{{ else }}{{ include "abfs.server.port" . }}{{ end }}
{{- end -}}

{{/* Plaintext client flags for a server address. Arg: address. */}}
{{- define "abfs.clientFlags" -}}
--remote-servers {{ . }} --tunnel-ports 0 --disable-tls --auth-type none
{{- end -}}

{{/* Audience of the ID tokens of the chart's own accounts. */}}
{{- define "abfs.login.audience" -}}
https://{{ .Values.googleLogin.hostname }}
{{- end -}}

{{/* Client flags for the login of a pod with its Google service account. */}}
{{- define "abfs.login.authFlags" -}}
--auth-type gcpsa --auth-audience {{ include "abfs.login.audience" . }}
{{- end -}}

{{/*
TLS flags for the Gateway VIP. The pods connect to the IP, so the name to expect in the
certificate is a flag of its own. --disable-tls=false is explicit: config -w keeps the keys
of the file on a CI node, and one written without login has disable-tls: true.
*/}}
{{- define "abfs.login.tlsFlags" -}}
--disable-tls=false --tls-server-name {{ .Values.googleLogin.hostname }}
{{- end -}}

{{/*
Email of a Google service account of the KCC component google-login.
Arg: dict "root" . "name" <name>.
*/}}
{{- define "abfs.login.account" -}}
{{ .name }}@{{ .root.Values.backend.project }}.iam.gserviceaccount.com
{{- end -}}

{{/*
Client flags for the Gateway VIP, listed gateway.connections times: plaintext without a
login, or with googleLogin.enabled TLS and a login, never a token in plaintext. The client
opens one connection per entry and spreads object keys over them; each connection lands on
one Gateway proxy. One tunnel port per entry, 0 for none.
*/}}
{{- define "abfs.gatewayClientFlags" -}}
{{- $vip := include "abfs.vip" . -}}
{{- $n := int .Values.gateway.connections -}}
--remote-servers {{ join "," (repeat $n (printf "%s " $vip) | trim | splitList " ") }} --tunnel-ports {{ join "," (repeat $n "0 " | trim | splitList " ") }} {{ if .Values.googleLogin.enabled }}{{ include "abfs.login.tlsFlags" . }} {{ include "abfs.login.authFlags" . }}{{ else }}--disable-tls --auth-type none{{ end }}
{{- end -}}

{{/*
Image reference by digest. With image.allowTag an empty digest falls back to the tag.
Arg: dict "root" . "image" "<server|pusher|client|casfsLoader>".
*/}}
{{- define "abfs.image" -}}
{{- $v := .root.Values.image -}}
{{- $img := index $v .image -}}
{{- if $img.digest -}}
{{- printf "%s/%s@%s" $v.registry $img.name $img.digest -}}
{{- else if $v.allowTag -}}
{{- printf "%s/%s:%s" $v.registry $img.name ($v.tag | default .root.Chart.AppVersion) -}}
{{- else -}}
{{- fail (printf "image.%s.digest is empty; set the digest, or image.allowTag=true for development" .image) -}}
{{- end -}}
{{- end -}}

{{/*
Manifest keys of the clients, as YAML. The client looks the manifest ref up by
manifest-server and manifest-project-name, which must equal the server and project the
pool registers the manifest under. The pool reads pusher.pool.manifest as follows, and
so does this helper: a URL without "://" gets "https://" (or "https:" before "//"); the
URL must have a host and a path; server defaults to the URL host (port included), project
to the URL path; both are cleaned of empty and "." segments and of leading and trailing
slashes. Without a URL, server and project must both be set, with scheme https.
pusher.pool.manifest is read whether or not the pushers run here. Keys set in
bootstrap.clientConfig win; manifest-scheme defaults to https. The render fails when no
manifest-server or no manifest-project-name comes out.
*/}}
{{- define "abfs.clientManifest" -}}
{{- $m := .Values.pusher.pool.manifest -}}
{{- $out := dict -}}
{{- if $m.url -}}
{{- $raw := $m.url -}}
{{- if hasPrefix "//" $raw -}}
{{- $raw = printf "https:%s" $raw -}}
{{- else if not (contains "://" $raw) -}}
{{- $raw = printf "https://%s" $raw -}}
{{- end -}}
{{- $u := urlParse $raw -}}
{{- if not $u.host -}}
{{- fail (printf "pusher.pool.manifest.url %q has no host" $m.url) -}}
{{- end -}}
{{- if not (include "abfs.cleanPath" $u.path) -}}
{{- fail (printf "pusher.pool.manifest.url %q has no path; the pool rejects it" $m.url) -}}
{{- end -}}
{{- $_ := set $out "manifest-scheme" $u.scheme -}}
{{- $_ := set $out "manifest-server" (include "abfs.cleanPath" ($m.server | default $u.host)) -}}
{{- $_ := set $out "manifest-project-name" (include "abfs.cleanPath" ($m.project | default $u.path)) -}}
{{- else if or $m.server $m.project -}}
{{- if not (and $m.server $m.project) -}}
{{- fail "pusher.pool.manifest: without url, set both server and project" -}}
{{- end -}}
{{- $_ := set $out "manifest-scheme" "https" -}}
{{- $_ := set $out "manifest-server" (include "abfs.cleanPath" $m.server) -}}
{{- $_ := set $out "manifest-project-name" (include "abfs.cleanPath" $m.project) -}}
{{- end -}}
{{- range $k := list "manifest-scheme" "manifest-server" "manifest-project-name" -}}
{{- with index $.Values.bootstrap.clientConfig $k -}}
{{- $_ := set $out $k (toString .) -}}
{{- end -}}
{{- end -}}
{{- if not (index $out "manifest-scheme") -}}
{{- $_ := set $out "manifest-scheme" "https" -}}
{{- end -}}
{{- if not (and (index $out "manifest-server") (index $out "manifest-project-name")) -}}
{{- fail "no manifest for the clients: set pusher.pool.manifest.url (also when the pushers run elsewhere), or manifest-server and manifest-project-name in bootstrap.clientConfig" -}}
{{- end -}}
{{- toYaml $out -}}
{{- end -}}

{{/*
gc-keepalive of the clients, "true" or "false": it follows server.gc.enabled. With
server.enabled the remote client config and cacheman's local config always carry it,
since config -w keeps the keys of a local config already on the node. Without
server.enabled it is empty: the release does not run the servers, so it writes the key
nowhere and its CI nodes take it from the remote config of the server release. A null
value, as --set bootstrap.clientConfig.gc-keepalive=null leaves it to clear a key that
--reuse-values keeps, counts as unset.
*/}}
{{- define "abfs.gcKeepalive" -}}
{{- if and (hasKey .Values.bootstrap.clientConfig "gc-keepalive") (not (kindIs "invalid" (index .Values.bootstrap.clientConfig "gc-keepalive"))) -}}
{{- fail "bootstrap.clientConfig.gc-keepalive cannot be set: the chart writes gc-keepalive from server.gc.enabled, into the client config and into cacheman's local config" -}}
{{- end -}}
{{- if .Values.server.enabled -}}
{{- if .Values.server.gc.enabled }}true{{ else }}false{{ end -}}
{{- end -}}
{{- end -}}

{{/*
A path as the pool cleans it: empty and "." segments dropped, no leading or trailing
slash. ".." segments fail the render, because the chart does not resolve them.
*/}}
{{- define "abfs.cleanPath" -}}
{{- $segs := list -}}
{{- range splitList "/" . -}}
{{- if eq . ".." -}}
{{- fail "a manifest server or project with \"..\" is not supported" -}}
{{- else if and . (ne . ".") -}}
{{- $segs = append $segs . -}}
{{- end -}}
{{- end -}}
{{- join "/" $segs -}}
{{- end -}}

{{/*
USER for pods that run abfs as ci.uid. The client images have no passwd entry for it, and
abfs falls back to $USER for the current user; without it every abfs call panics.
*/}}
{{- define "abfs.userEnv" -}}
- name: USER
  value: {{ .Values.ci.uid | int | quote }}
{{- end -}}

{{/*
GOMAXPROCS from the CPU request, rounded up. Without a CPU limit Go would otherwise use
the node's core count.
*/}}
{{- define "abfs.gomaxprocsEnv" -}}
- name: GOMAXPROCS
  valueFrom:
    resourceFieldRef:
      resource: requests.cpu
      divisor: "1"
{{- end -}}

{{/*
OTLP environment. Arg: dict "root" . "queue" <span queue size, 0 for none> "traces" <bool>.
*/}}
{{- define "abfs.otelEnv" -}}
{{- $o := .root.Values.otel -}}
{{- if $o.enabled }}
- name: OTEL_EXPORTER_OTLP_PROTOCOL
  value: {{ $o.protocol | quote }}
- name: OTEL_EXPORTER_OTLP_ENDPOINT
  value: {{ $o.endpoint | quote }}
{{- if .traces }}
- name: OTEL_METRICS_EXPORTER
  value: otlp
- name: OTEL_TRACES_EXPORTER
  value: otlp
{{- end }}
{{- if .queue }}
- name: OTEL_BSP_MAX_QUEUE_SIZE
  value: {{ .queue | quote }}
{{- end }}
{{- end }}
{{- end -}}

{{/* Instance keys for telemetry, as root flags. */}}
{{- define "abfs.otelKv" -}}
{{- if .Values.otel.enabled -}}
--kv metrics-provider=otel --kv record-client-metrics=true
{{- end -}}
{{- end -}}

{{/*
Probe. Arg: dict "cfg" <probe values> "type" <grpc|tcpSocket> "port" <port>.
*/}}
{{- define "abfs.probe" -}}
{{- if eq .type "grpc" }}
grpc:
  port: {{ .port }}
{{- else }}
tcpSocket:
  port: {{ .port }}
{{- end }}
{{- with .cfg.initialDelaySeconds }}
initialDelaySeconds: {{ . }}
{{- end }}
periodSeconds: {{ .cfg.periodSeconds | default 10 }}
timeoutSeconds: {{ .cfg.timeoutSeconds | default 1 }}
failureThreshold: {{ .cfg.failureThreshold | default 3 }}
{{- end -}}

{{/* Seconds of a duration such as 90s, 15m or 2h. */}}
{{- define "abfs.seconds" -}}
{{- $d := toString . -}}
{{- if hasSuffix "h" $d -}}{{ mul (trimSuffix "h" $d | int64) 3600 }}
{{- else if hasSuffix "m" $d -}}{{ mul (trimSuffix "m" $d | int64) 60 }}
{{- else -}}{{ trimSuffix "s" $d | int64 }}
{{- end -}}
{{- end -}}

{{/* Bytes of a quantity such as 48Gi, 500G or 1024. */}}
{{- define "abfs.bytes" -}}
{{- $q := toString . -}}
{{- $units := dict "Ki" 1024 "Mi" 1048576 "Gi" 1073741824 "Ti" 1099511627776 "K" 1000 "M" 1000000 "G" 1000000000 "T" 1000000000000 -}}
{{- $u := regexFind "[KMGT]i?$" $q -}}
{{- if $u -}}{{ mul (trimSuffix $u $q | int64) (get $units $u) }}{{- else -}}{{ $q | int64 }}{{- end -}}
{{- end -}}

{{/* Restricted container security context. Arg: dict "uid" <uid> "gid" <gid>. */}}
{{- define "abfs.restrictedSecurityContext" -}}
runAsNonRoot: true
runAsUser: {{ int .uid }}
runAsGroup: {{ int .gid }}
allowPrivilegeEscalation: false
capabilities:
  drop: ["ALL"]
seccompProfile:
  type: RuntimeDefault
{{- end -}}

{{/* PriorityClass of the CI node DaemonSets (ci-priorityclass.yaml). */}}
{{- define "abfs.ciPriorityClass" -}}
{{ .Release.Name }}-ci-node
{{- end -}}

{{/*
The ephemeral-storage request of a CI pod comes from a value of its own. Fails when the
resources set one. Arg: dict "res" <resources> "what" <values path> "value" <the value>.
*/}}
{{- define "abfs.ci.ephemeralRequest" -}}
{{- if hasKey (.res.requests | default dict) "ephemeral-storage" -}}
{{- fail (printf "%s.requests.ephemeral-storage is set; the chart sets it from %s, so set that instead" .what .value) -}}
{{- end -}}
{{- end -}}

{{/*
Toleration of the abfs-ci class taint, for DaemonSets. With ci.capacityBuffer also the
taint of suspended standby nodes, so the DaemonSet pods stay on them.
*/}}
{{- define "abfs.ci.scheduling" -}}
nodeSelector:
  cloud.google.com/compute-class: abfs-ci
tolerations:
  - key: cloud.google.com/compute-class
    operator: Equal
    value: abfs-ci
    effect: NoSchedule
{{- if .Values.ci.capacityBuffer.enabled }}
  - key: buffer.gke.io/standby-capacity-node-suspended
    operator: Exists
{{- end }}
{{- end -}}

{{/*
Zone tiers of the CI and server classes, as a JSON list of ComputeClass location fields:
the primary zone, then the fallback zones with locationPolicy ANY. Without a primary zone
one empty entry: the rules carry no location and follow the cluster's node locations.
*/}}
{{- define "abfs.zoneTiers" -}}
{{- $z := .Values.computeClasses.zones -}}
{{- $primary := $z.primary | default .Values.backend.zone -}}
{{- $fallback := $z.fallback | default list -}}
{{- if not $primary -}}
{{- if $fallback -}}
{{- fail "computeClasses.zones.fallback needs a primary zone: set computeClasses.zones.primary or backend.zone" -}}
{{- end -}}
{{- list (dict) | toJson -}}
{{- else -}}
{{- $region := regexReplaceAll "-[a-z]$" $primary "" -}}
{{- range $fallback -}}
{{- if eq . $primary -}}
{{- fail (printf "computeClasses.zones.fallback holds the primary zone %s; list only the other zones" $primary) -}}
{{- end -}}
{{- if ne (regexReplaceAll "-[a-z]$" . "") $region -}}
{{- fail (printf "computeClasses.zones.fallback zone %s is not in the region %s of the primary zone %s; node pools are created in the cluster's region only" . $region $primary) -}}
{{- end -}}
{{- end -}}
{{- $tiers := list (dict "zones" (list $primary)) -}}
{{- if $fallback -}}
{{- $tiers = append $tiers (dict "zones" $fallback "locationPolicy" "ANY") -}}
{{- end -}}
{{- $tiers | toJson -}}
{{- end -}}
{{- end -}}

{{/*
StorageClass of the servers' upload disks: the pushers' class, or a plain one when the
pushers' class has a speed.
*/}}
{{- define "abfs.server.uploadStorageClass" -}}
{{- $d := .Values.pusher.dataDisk -}}
{{- .Values.server.reapi.uploadDisk.storageClass | default (ternary "abfs-hyperdisk-balanced" $d.storageClass (or $d.iops $d.throughput | not | not)) -}}
{{- end -}}

{{/* Email of the Google service account of the init Job. */}}
{{- define "abfs.init.account" -}}
{{- .Values.server.init.gcpServiceAccount | default (printf "abfs-init@%s.iam.gserviceaccount.com" .Values.backend.project) -}}
{{- end -}}

{{/*
Checks a provisioned Hyperdisk Balanced speed; the schema holds the fixed bounds. Compute
Engine takes a throughput of IOPS / 256 to IOPS / 4 MiB/s.
Arg: dict "iops" <n> "throughput" <n> "names" <the two values paths>.
*/}}
{{- define "abfs.validateDiskSpeed" -}}
{{- if and .iops .throughput -}}
{{- $p := int64 .iops -}}
{{- $t := int64 .throughput -}}
{{- if or (gt (mul $t 4) $p) (lt (mul $t 256) $p) -}}
{{- fail (printf "%s: %d IOPS allow a throughput of %d to %d MiB/s, not %d" .names $p (max 140 (div (add $p 255) 256)) (min 2400 (div $p 4)) $t) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Placement of a pod that belongs to no node role: the bootstrap Job and the Helm tests.
Without it they land on the system pool, whose node account often cannot pull from
Artifact Registry. A class adds its node selector and the toleration of its taint to
nodeSelector and tolerations. Arg: dict "root" . "cfg" <values with computeClass,
nodeSelector, tolerations> "what" <values path for the error>.
*/}}
{{- define "abfs.placement" -}}
{{- $sel := deepCopy (.cfg.nodeSelector | default dict) -}}
{{- $tol := .cfg.tolerations | default list -}}
{{- with .cfg.computeClass -}}
{{- if and (eq . "abfs-server") (not $.root.Values.server.enabled) -}}
{{- fail (printf "%s.computeClass abfs-server needs server.enabled: the chart creates that class with the server only" $.what) -}}
{{- end -}}
{{- $_ := set $sel "cloud.google.com/compute-class" . -}}
{{- $tol = append $tol (dict "key" "cloud.google.com/compute-class" "operator" "Equal" "value" . "effect" "NoSchedule") -}}
{{- end -}}
{{- with $sel }}
nodeSelector:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with $tol }}
tolerations:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- end -}}

{{/*
wait-for-casfs init container. Waits for the module on the node up to
ci.waitForCasfsTimeout, then fails the pod so the CI system retries it elsewhere.
/sys/module reflects the host kernel, so no privilege is needed.
*/}}
{{- define "abfs.waitForCasfsInit" -}}
- name: wait-for-casfs
  image: {{ include "abfs.image" (dict "root" . "image" "client") }}
  imagePullPolicy: {{ .Values.image.pullPolicy }}
  command:
    - /bin/sh
    - -c
    - |
      end=$(( $(date +%s) + {{ include "abfs.seconds" .Values.ci.waitForCasfsTimeout }} ))
      until [ -d /sys/module/casfs ]; do
        if [ "$(date +%s)" -ge "$end" ]; then
          echo "casfs is not loaded on this node after {{ .Values.ci.waitForCasfsTimeout }}; see the abfs-casfs-loader logs on the node" >&2
          exit 1
        fi
        sleep 5
      done
      echo "casfs is loaded"
  securityContext:
    {{- include "abfs.restrictedSecurityContext" (dict "uid" .Values.ci.uid "gid" .Values.ci.gid) | nindent 4 }}
  resources:
    requests:
      cpu: 10m
      memory: 32Mi
    limits:
      memory: 64Mi
{{- end -}}

{{/*
Allocatable ephemeral storage, in bytes, of a node whose boot disk has the given size in
GiB. GKE reserves the eviction threshold, 10 % of the file system, and the system
reservation, the least of 50 % of the disk, 35 % of the disk plus 6 GiB, and 100 GiB.
The file system is smaller than the disk: the GKE example has 94.3 GiB on a 100 GiB
disk. This helper takes it as 3 % plus 5 GiB smaller, which covers that example and
larger disks. Arg: boot disk size in GiB.
*/}}
{{- define "abfs.allocatableEphemeral" -}}
{{- $gib := 1073741824 -}}
{{- $disk := mul (int64 .) $gib -}}
{{- $fs := sub (div (mul $disk 97) 100) (mul 5 $gib) -}}
{{- $sys := min (div $disk 2) (add (div (mul $disk 35) 100) (mul 6 $gib)) (mul 100 $gib) -}}
{{- sub (sub $fs (div $fs 10)) $sys -}}
{{- end -}}

{{/*
The C4D Local SSD types the chart supports, by type: the fixed count of 375 GiB disks
and the allocatable ephemeral storage in GiB (values.yaml, ci.localSsd).
*/}}
{{- define "abfs.ci.localSsdTypes" -}}
{{- $shapes := dict "32" (list 2 588) "48" (list 4 1227) "64" (list 6 1891) "96" (list 8 2522) "192" (list 16 5044) "384" (list 32 10088) -}}
{{- $t := dict -}}
{{- range $shape := list "standard" "highmem" -}}
{{- range $cores, $v := $shapes -}}
{{- $_ := set $t (printf "c4d-%s-%s-lssd" $shape $cores) (dict "disks" (index $v 0) "gib" (index $v 1)) -}}
{{- end -}}
{{- end -}}
{{- toJson $t -}}
{{- end -}}

{{/*
Fails for a machine family, or a machine type of a family, that the chart does not support,
in the classes it renders.
C4A and N4A are Arm; the images are linux/amd64. computeClasses.ci.nodepools names existing
pools, whose machines the chart does not see.
*/}}
{{- define "abfs.validateMachineSeries" -}}
{{- $cc := .Values.computeClasses -}}
{{- $series := list "n4" "n4d" "c4" "c4d" -}}
{{- $msg := "computeClasses.%s entry %q: the chart supports only the x86 machine series n4, n4d, c4 and c4d" -}}
{{- $on := dict "ci" .Values.ci.enabled "server" .Values.server.enabled "pusherSeed" .Values.pusher.enabled "pusherSteady" .Values.pusher.enabled -}}
{{- range $class, $enabled := $on -}}
{{- if $enabled -}}
{{- range $f := (index $cc $class).families -}}
{{- if not (has $f $series) -}}
{{- fail (printf $msg (printf "%s.families" $class) $f) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- range $mt := $cc.ci.machineTypes -}}
{{- if and $.Values.ci.enabled (not (has (splitList "-" $mt | first) $series)) -}}
{{- fail (printf $msg "ci.machineTypes" $mt) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* cacheman's --evict-threshold in bytes: 90 % of ci.cacheman.cacheDisk. */}}
{{- define "abfs.cachemanEvictThreshold" -}}
{{- div (mul (include "abfs.bytes" .Values.ci.cacheman.cacheDisk | int64) 9) 10 -}}
{{- end -}}

{{/*
Content of the roles file: the chart's own accounts, and googleLogin.roles on top. The
accounts are always all listed, since the CI nodes or the pushers can be another release.
*/}}
{{- define "abfs.login.rolesFile" -}}
{{- $l := .Values.googleLogin -}}
{{- $own := dict "reader" "abfs-build" "ci" "abfs-cacheman" "pusher" "abfs-pusher" "admin" "abfs-bootstrap" -}}
{{- $out := dict -}}
{{- if $l.audit -}}
{{- $_ := set $out "audit" true -}}
{{- end -}}
{{- range $role := list "reader" "writer" "ci" "pusher" "admin" -}}
{{- $entries := list -}}
{{- with get $own $role -}}
{{- $entries = list (printf "user:%s" (include "abfs.login.account" (dict "root" $ "name" .))) -}}
{{- end -}}
{{- with concat $entries (get ($l.roles | default dict) $role | default list) -}}
{{- $_ := set $out $role (uniq .) -}}
{{- end -}}
{{- end -}}
{{- toYaml $out -}}
{{- end -}}

{{/*
Checks of googleLogin. A mistake in a role would otherwise show only in the server log: a
starting server refuses the file, and a running one keeps the previous roles.
*/}}
{{- define "abfs.login.validate" -}}
{{- $l := .Values.googleLogin -}}
{{- if and $l.required (not $l.enabled) -}}
{{- fail "googleLogin.required needs googleLogin.enabled: the server would refuse every client of the chart (docs/google-login.md)" -}}
{{- end -}}
{{- if and $l.enabled (not $l.hostname) -}}
{{- fail "googleLogin.enabled needs googleLogin.hostname: the DNS name in the certificate, such as abfs.example.com (docs/google-login.md)" -}}
{{- end -}}
{{- if and $l.enabled (not .Values.backend.project) -}}
{{- fail "googleLogin.enabled needs backend.project, also without server.enabled: the Google service accounts of the pods are in that project" -}}
{{- end -}}
{{- if $l.enabled -}}
{{- range $k := list "auth-type" "auth-audience" "tls-server-name" -}}
{{- if hasKey ($.Values.bootstrap.clientConfig | default dict) $k -}}
{{- fail (printf "bootstrap.clientConfig has %s, which a client needs before it can read that config; remove it (docs/google-login.md)" $k) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- range $role, $entries := $l.roles -}}
{{- if not (has $role (list "reader" "writer" "ci" "pusher" "admin")) -}}
{{- fail (printf "googleLogin.roles has the unknown role %q; the roles are reader, writer, ci, pusher and admin" $role) -}}
{{- end -}}
{{- range $entries -}}
{{- /* The patterns of the server, which refuses the whole file for one bad entry. */ -}}
{{- $domain := "[A-Za-z0-9-]+([.][A-Za-z0-9-]+)+" -}}
{{- if not (regexMatch (printf "^(user:[!-?A-~]+@%s|domain:%s|agent:spiffe://[^/ ]+/[^ ]+)$" $domain $domain) (toString .)) -}}
{{- fail (printf "googleLogin.roles.%s has the entry %q; write user:<email>, domain:<domain, such as example.com> or agent:<SPIFFE ID>" $role (toString .)) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Checks that do not belong to one object: the backend names, the server memory bound, the
machine series, the disk speeds and the CI node disk.
*/}}
{{- define "abfs.validate" -}}
{{- include "abfs.login.validate" . -}}
{{- $b := .Values.backend -}}
{{- if .Values.server.enabled -}}
{{- range $k := list "project" "spannerInstance" "spannerDatabase" "bigtableInstance" "bucket" "zone" -}}
{{- if not (index $b $k) -}}
{{- fail (printf "backend.%s is required and must equal the KCC name" $k) -}}
{{- end -}}
{{- end -}}
{{- $c := .Values.server.caches -}}
{{- $gib := 6 -}}
{{- $with := list -}}
{{- if .Values.server.gc.enabled -}}
{{- /* The garbage collector's touch buffers: about 870 MB at the map row cap. */ -}}
{{- $gib = add $gib 1 -}}
{{- $with = append $with "server.gc.enabled" -}}
{{- end -}}
{{- if .Values.server.reapi.enabled -}}
{{- /* The budgets for uploads (2 GiB), cuts and whole-blob reads (1 GiB each). */ -}}
{{- $gib = add $gib 4 -}}
{{- $with = append $with "server.reapi.enabled" -}}
{{- end -}}
{{- $base := mul $gib 1073741824 -}}
{{- $what := printf "%d GiB" $gib -}}
{{- with $with -}}
{{- $what = printf "%s with %s" $what (join " and " .) -}}
{{- end -}}
{{- $need := add (mul (int64 $c.headers) 180) (mul (int64 $c.contents) 49000) $base -}}
{{- $limit := include "abfs.bytes" .Values.server.memoryLimit | int64 -}}
{{- if gt $need $limit -}}
{{- fail (printf "server.memoryLimit %s (%d bytes) is below the cache bounds plus %s (%d bytes): headers %d x 180 B, contents %d x 49 KB" (toString .Values.server.memoryLimit) $limit $what $need (int64 $c.headers) (int64 $c.contents)) -}}
{{- end -}}
{{- end -}}
{{- range .Values.server.extraArgs -}}
{{- if regexMatch "^--gc(=|$)" . -}}
{{- fail (printf "server.extraArgs %q: set server.gc.enabled instead: it also sets gc-keepalive of the clients and counts the garbage collector in the server memory check" .) -}}
{{- end -}}
{{- if regexMatch "^--reapi-enabled(=|$)" . -}}
{{- fail (printf "server.extraArgs %q: set server.reapi.enabled instead: it also gives uploads their own disk and counts them in the server memory check" .) -}}
{{- end -}}
{{- end -}}
{{- with .Values.server.linksContent -}}
{{- if and .enabled (lt (int64 .thresholdBytes) 1) -}}
{{- fail (printf "server.linksContent.thresholdBytes %v is below 1; with links on, the server would sign a URL for every object" .thresholdBytes) -}}
{{- end -}}
{{- end -}}
{{- with .Values.ci.capacityBuffer -}}
{{- if .enabled -}}
{{- if not (and $.Values.ci.enabled $.Values.computeClasses.enabled) -}}
{{- fail "ci.capacityBuffer needs ci.enabled and computeClasses.enabled: the buffer holds nodes of the class abfs-ci" -}}
{{- end -}}
{{- if lt (int .replicas) 1 -}}
{{- fail "ci.capacityBuffer.replicas must be at least 1 with ci.capacityBuffer.enabled" -}}
{{- end -}}
{{- if $.Values.ci.localSsd.enabled -}}
{{- fail "ci.capacityBuffer does not work with ci.localSsd.enabled: GKE standby buffers do not support Local SSD (docs/sizing.md, \"Standby buffer\")" -}}
{{- end -}}
{{- if not $.Values.computeClasses.ci.machineTypes -}}
{{- fail "ci.capacityBuffer needs computeClasses.ci.machineTypes: standby nodes over 208 GB of memory are not supported, and a machineFamily rule sets no upper memory bound; list machine types of at most 208 GB (docs/sizing.md, \"Standby buffer\")" -}}
{{- end -}}
{{- if gt (int (include "abfs.seconds" .refresh)) 432000 -}}
{{- fail (printf "ci.capacityBuffer.refresh %s is above 120h, the longest GKE allows" .refresh) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if gt (int (dig "minimumCapacity" "targetNodeCount" 0 .Values.computeClasses.ci)) 0 -}}
{{- if not (and .Values.ci.enabled .Values.computeClasses.enabled) -}}
{{- fail "computeClasses.ci.minimumCapacity.targetNodeCount needs ci.enabled and computeClasses.enabled: the floor holds nodes of the class abfs-ci" -}}
{{- end -}}
{{- if not .Values.computeClasses.ci.machineTypes -}}
{{- fail "computeClasses.ci.minimumCapacity.targetNodeCount needs computeClasses.ci.machineTypes: GKE accepts a minimum only on a machineType rule, not on a machineFamily rule (docs/sizing.md, \"Warm floor\")" -}}
{{- end -}}
{{- if .Values.ci.capacityBuffer.enabled -}}
{{- fail "computeClasses.ci.minimumCapacity.targetNodeCount does not work with ci.capacityBuffer: GKE counts buffer nodes toward the minimum, and the two together churn nodes (docs/sizing.md, \"Warm floor\")" -}}
{{- end -}}
{{- with .Values.computeClasses.ci.capacityQuota -}}
{{- $floor := int (dig "minimumCapacity" "targetNodeCount" 0 $.Values.computeClasses.ci) -}}
{{- if and .enabled (gt $floor (int .nodes)) -}}
{{- fail (printf "computeClasses.ci.minimumCapacity.targetNodeCount %d is above computeClasses.ci.capacityQuota.nodes %d; the quota would stop GKE from creating the floor (docs/sizing.md, \"Warm floor\")" $floor (int .nodes)) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- /* A null value, as --set ci.cacheman.evictThreshold=null leaves it, counts as removed. */ -}}
{{- if and (hasKey .Values.ci.cacheman "evictThreshold") (not (kindIs "invalid" .Values.ci.cacheman.evictThreshold)) -}}
{{- fail "ci.cacheman.evictThreshold was removed: the eviction threshold of cacheman is 90 % of ci.cacheman.cacheDisk, the disk reserved for the node cache (docs/ci-job.md, \"Node disk\")" -}}
{{- end -}}
{{- if .Values.ci.enabled -}}
{{- /* cacheman takes an eviction threshold of 0 as no bound. */ -}}
{{- if lt (include "abfs.bytes" .Values.ci.cacheman.cacheDisk | int64) 10737418240 -}}
{{- fail (printf "ci.cacheman.cacheDisk %s is below 10Gi; cacheman's eviction threshold is 90 %% of it, and 0 would turn eviction off (docs/ci-job.md, \"Node disk\")" (toString .Values.ci.cacheman.cacheDisk)) -}}
{{- end -}}
{{- end -}}
{{- if .Values.computeClasses.enabled -}}
{{- include "abfs.validateMachineSeries" . -}}
{{- if .Values.ci.enabled -}}
{{- with .Values.computeClasses.ci -}}
{{- include "abfs.validateDiskSpeed" (dict "iops" .bootDiskIops "throughput" .bootDiskThroughput "names" "computeClasses.ci.bootDiskIops and bootDiskThroughput") -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- with .Values.pusher.dataDisk -}}
{{- if and $.Values.pusher.enabled (or .iops .throughput) -}}
{{- if not .createStorageClass -}}
{{- fail "pusher.dataDisk.iops and throughput need pusher.dataDisk.createStorageClass: they are parameters of the StorageClass; set them in the class you created" -}}
{{- end -}}
{{- if eq .storageClass "abfs-hyperdisk-balanced" -}}
{{- fail "pusher.dataDisk.iops and throughput need another pusher.dataDisk.storageClass than abfs-hyperdisk-balanced, for example abfs-pusher-hyperdisk: the parameters of a StorageClass cannot change, and that name is the class without them. In a running install leave both empty and change the disks instead (docs/configuration.md, \"Pusher disk speed\")" -}}
{{- end -}}
{{- include "abfs.validateDiskSpeed" (dict "iops" .iops "throughput" .throughput "names" "pusher.dataDisk.iops and throughput") -}}
{{- end -}}
{{- end -}}
{{- $ssd := .Values.ci.localSsd -}}
{{- if and $ssd.enabled (not (and .Values.ci.enabled .Values.computeClasses.enabled)) -}}
{{- fail "ci.localSsd.enabled needs ci.enabled and computeClasses.enabled: the Local SSD types are rules of the class abfs-ci" -}}
{{- end -}}
{{- if and .Values.ci.enabled .Values.computeClasses.enabled -}}
{{- $cache := include "abfs.bytes" .Values.ci.cacheman.cacheDisk | int64 -}}
{{- $build := include "abfs.bytes" .Values.ci.buildDisk | int64 -}}
{{- $table := include "abfs.ci.localSsdTypes" . | fromJson -}}
{{- $need := add $cache $build -}}
{{- $bootTypes := not .Values.computeClasses.ci.machineTypes -}}
{{- $ssdTypes := false -}}
{{- range $mt := .Values.computeClasses.ci.machineTypes -}}
{{- if contains "lssd" $mt -}}
{{- if not (hasKey $table $mt) -}}
{{- fail (printf "computeClasses.ci.machineTypes entry %q attaches Local SSD; the chart supports only c4d-standard and c4d-highmem -lssd types with 32, 48, 64, 96, 192 or 384 vCPUs (values.yaml, ci.localSsd)" $mt) -}}
{{- end -}}
{{- if not $ssd.enabled -}}
{{- fail (printf "computeClasses.ci.machineTypes entry %q attaches Local SSD, which needs ci.localSsd.enabled (docs/ci-job.md, \"Local SSD\")" $mt) -}}
{{- end -}}
{{- $ssdTypes = true -}}
{{- $gib := int64 (index $table $mt).gib -}}
{{- $alloc := mul $gib 1073741824 -}}
{{- if gt $need $alloc -}}
{{- fail (printf "ci.cacheman.cacheDisk %s plus ci.buildDisk %s (%d GiB) exceed the allocatable ephemeral storage of %s (about %d GiB); GKE would create no node for a build pod. Pick a larger -lssd type or lower the two requests (docs/ci-job.md, \"Local SSD\")" (toString $.Values.ci.cacheman.cacheDisk) (toString $.Values.ci.buildDisk) (div $need 1073741824) $mt $gib) -}}
{{- end -}}
{{- else -}}
{{- $bootTypes = true -}}
{{- end -}}
{{- end -}}
{{- if $ssd.enabled -}}
{{- if not $ssdTypes -}}
{{- fail "ci.localSsd.enabled needs a C4D -lssd type in computeClasses.ci.machineTypes (values.yaml, ci.localSsd)" -}}
{{- end -}}
{{- if not (hasPrefix "/var/lib/kubelet/" .Values.ci.hostCacheDir) -}}
{{- fail (printf "ci.hostCacheDir %s is not under /var/lib/kubelet/, which GKE mounts on Local SSD; use /var/lib/kubelet/abfs (docs/ci-job.md, \"Local SSD\")" .Values.ci.hostCacheDir) -}}
{{- end -}}
{{- end -}}
{{- if $bootTypes -}}
{{- $gb := .Values.computeClasses.ci.bootDiskGb -}}
{{- $alloc := include "abfs.allocatableEphemeral" $gb | int64 -}}
{{- if gt (add $cache $build) $alloc -}}
{{- fail (printf "ci.cacheman.cacheDisk %s plus ci.buildDisk %s (%d GiB) exceed the allocatable ephemeral storage of a CI node with computeClasses.ci.bootDiskGb %d (about %d GiB); GKE would create no node for a build pod. Raise bootDiskGb or lower the two requests (docs/ci-job.md, \"Node disk\")" (toString .Values.ci.cacheman.cacheDisk) (toString .Values.ci.buildDisk) (div (add $cache $build) 1073741824) (int64 $gb) (div $alloc 1073741824)) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
startingDeadlineSeconds of the garbage collector's CronJob, which the GC alert window
includes.
*/}}
{{- define "abfs.gcCollector.startingDeadlineSeconds" -}}
7200
{{- end -}}

{{/*
Checks of the garbage collector's CronJob, with gcCollector.enabled.
*/}}
{{- define "abfs.gcCollector.validate" -}}
{{- $g := .Values.gcCollector -}}
{{- if not (and .Values.server.enabled .Values.server.gc.enabled) -}}
{{- fail "gcCollector.enabled needs server.enabled and server.gc.enabled: the collector refuses to run while the servers record no GC edges" -}}
{{- end -}}
{{- if has $g.mode (list "condemn" "delete") -}}
{{- if lt (int .Values.server.replicas.min) 2 -}}
{{- fail (printf "gcCollector.mode %s passes --min-replicas server.replicas.min - 1, which must be at least 1; server.replicas.min is %d" $g.mode (int .Values.server.replicas.min)) -}}
{{- end -}}
{{- if not .Values.pdb.enabled -}}
{{- fail (printf "gcCollector.mode %s needs pdb.enabled: --min-replicas assumes the PodDisruptionBudget stops at most one server at a time" $g.mode) -}}
{{- end -}}
{{- end -}}
{{- if and (eq $g.mode "delete") (not $g.deleteTypes) -}}
{{- fail "gcCollector.mode delete needs gcCollector.deleteTypes: empty would delete every type; widen it from the top of the graph down (docs/runbook.md, \"Garbage collection\")" -}}
{{- end -}}
{{- if and .Values.alerts.enabled (not .Values.otel.enabled) -}}
{{- fail "gcCollector with alerts.enabled needs otel.enabled: the GC alerts read the collector's OTLP metrics" -}}
{{- end -}}
{{- end -}}
