# Hexcovery Agent

The agent that runs on your Linux hosts and Kubernetes clusters, collects system metrics, Kubernetes metrics and logs, and sends them to [Hexcovery](https://hexcovery.com).

This repository is public so that you can read what you install, check how it is built, and build it yourself. What the agent sends is defined by the messages in [`hexcovery/api`](https://github.com/hexcovery/api). Installation and configuration are documented at [docs.hexcovery.com](https://docs.hexcovery.com/data-collection/agent-linux/).

## Features

- **System metrics**: CPU, memory, disk, network, filesystem, load, processes, systemd units, hardware sensors
- **Disk health**: SMART per device and mdadm RAID arrays — both opt-in, see [Disk health](#disk-health-smart--raid)
- **Kubernetes metrics**: nodes (with their disks), namespaces, pods, containers (CPU throttling, rootfs, logs), workloads, jobs, cronjobs, HPAs, PVCs and the space used on them, events — node, pod, container and volume usage from each node's kubelet
- **Log collection**: file tailing, journald, container logs
- **Efficient**: batched, gzipped on the wire, in-memory queue with counted drops rather than unbounded growth
- **Flexible**: profile-based configuration, per-collector intervals
- **Secure**: TLS, API-key auth, a dedicated non-root user inside a systemd sandbox

## Quick Start

### Kubernetes (Helm)

By default the chart collects **node, pod and container metrics, pod logs and the nodes' host metrics** (CPU, memory, load, disk I/O, network), and **creates the API-key Secret itself** from `server.apiKey`. Put the key in a values file rather than on the command line — a `--set` lands in your shell history and in `ps` for every local user:

```yaml
# agent-values.yaml — chmod 0600, do not commit
server:
  apiKey: YOUR_API_KEY
collectors:
  kubernetes:
    clusterName: my-cluster
```

```bash
helm install hexcovery-agent oci://registry.hexcovery.com/hexcovery-agent/charts/agent \
  --namespace hexcovery --create-namespace -f agent-values.yaml
```

Endpoint (`ingest.hexcovery.com:4317`) + TLS are chart defaults. Install **one release per
cluster**: each release collects the whole cluster, so a second one, in any namespace, sends
everything twice. Host metrics read each node's `/proc` and `/sys`, mounted read-only; `hostMetrics.enabled: false` turns them and the mounts off. Process collection stays opt-in (`collectors.process.enabled`, with `hostAccess.hostPID`).

**Kubelet certificates.** The DaemonSet reads its own node's kubelet and verifies its
certificate against the cluster CA. Where kubelets serve self-signed certificates — the
cluster's own metrics-server then runs with `--kubelet-insecure-tls`, as on some managed
Kubernetes services — set `kubelet.tlsVerify: false`; the agent's log names the setting when
verification fails. With it off, the DaemonSet sends its ServiceAccount token to whatever
answers on the node's kubelet port without checking who it is: leave it on wherever the
certificates verify.

The chart installs **two workloads**. A **DaemonSet** (`role: node`) reports its node, the pods scheduled on it and their containers — from the Node object and its kubelet's `/stats/summary` and `/metrics/cadvisor`, the way Datadog and New Relic do — plus the node's host metrics, container logs and the pod log enricher. A single leader-elected **cluster-agent Deployment** (`role: cluster`, `clusterAgent.enabled`, default on) owns the cluster-wide objects (namespaces, workloads, jobs, cronjobs, HPAs, PVCs, events) and the pods no node has taken yet, so each pod has one producer at a time. Pod DELETEs yield an authoritative `Terminated` status. The two run under **separate ServiceAccounts**: the DaemonSet's reads the pods, its node, and its kubelet's stats and metrics (`nodes/stats`, `nodes/metrics` — never `nodes/proxy`); the cluster agent's holds the cluster-wide reads — with list/watch on nodes to report a node deleted from the cluster, which closes its "not reporting" alerts, and to read the nodes' allocatable for the namespaces' percentages — plus a namespaced Role for the `coordination.k8s.io/Lease` it uses for leader election (all created with `rbac.create`). Neither can read secrets, pod logs through the API, or exec into pods. **Keep `clusterAgent.enabled=true` on K8s** — with it off, cluster-wide object metrics aren't collected at all. On upgrade, Helm rolls out the Deployment alongside the DaemonSet; a brief overlap during the roll is harmless.

### Linux Daemon (systemd)

The agent is the `hexcovery-agent` `.deb`/`.rpm` package in a signed APT and RPM repository at
`download.hexcovery.com` (Debian, Ubuntu, RHEL, Rocky, Alma, Amazon Linux). The repository
commands per distribution, the key fingerprint and the tarball for systemd distributions with
neither package manager are on [docs.hexcovery.com](https://docs.hexcovery.com/data-collection/agent-linux/).
Upgrades are `apt upgrade` / `dnf upgrade`; they never touch `/etc/hexcovery-agent/config.yaml`
or `environment`, which the package creates once and leaves to you.

For an evaluation, one line adds the repository, installs the package and prompts for the API
key (hidden input, so it stays out of your shell history). It raises its own privilege, so run
it as yourself:

```bash
sh -c "$(curl -fsSL https://get.hexcovery.com/agent)"
```

Unattended: `HEXCOVERY_API_KEY=YOUR_API_KEY sh -c "$(curl -fsSL https://get.hexcovery.com/agent)"`.

When the host reboots or powers off, the agent tells the server as systemd stops it, so a
planned reboot or shutdown opens no "not reporting" incident; stopping only the agent is not
a shutdown and reads as silence.

**Do not put the key in front of `sudo`.** `sudo HEXCOVERY_API_KEY=… sh` makes the key an
argument sudo parses, and sudo logs every accepted command — environment included — to the
journal, which this agent collects by default: the key would arrive in your own `logs`,
readable by everyone in your organization, for the whole retention. A
plain shell prefix as shown above never leaves the process. The installer detects the old
form and tells you to rotate the key.

**Configuration management installs the package**, from the repository, and templates
`config.yaml` and `environment` before it if it manages them: the package creates either
file only when it is absent. Copying the binary and the unit by hand yields a service that
fails at `217/USER` — the unit runs as a `hexcovery-agent` user the package creates; the
tarball procedure on the docs site lists every step.

## Configuration

### Profiles

Profiles set default collector configuration for your deployment type:

| Profile | Use Case | System Metrics | K8s Metrics |
|---------|----------|----------------|-------------|
| `linux` | Linux host | ✅ | ❌ |
| `bare-metal` | Bare metal K8s | ✅ | ✅ |
| `eks` | AWS EKS | ❌ | ✅ |
| `gke` | Google GKE | ❌ | ✅ |
| `aks` | Azure AKS | ❌ | ✅ |

You can override profile defaults by explicitly setting `enabled: true/false` for each collector.

### Intervals

Collection intervals are resolved in priority order:

1. **Collector-specific**: `collectors.disk.interval: 20s`
2. **Global default**: `interval: 10s`
3. **Built-in binary defaults**: host/network 5s, disk/filesystem 10s, process 10s, K8s 15s (applied when no global or per-collector interval is set; a flat 10s is the final net)

### Environment Variables

These environment variables override the config file (a value the agent cannot parse fails startup with a message naming the variable):

| Variable | Overrides |
|----------|-----------|
| `HEXCOVERY_API_KEY` | `server.api_key` |
| `HEXCOVERY_SERVER_ENDPOINT` | `server.endpoint` |
| `HEXCOVERY_SERVER_TLS` | `server.tls` (`true`/`false`, `1`/`0`) |
| `HEXCOVERY_PROFILE` | `profile` |
| `HEXCOVERY_INTERVAL` | `interval` (e.g. `15s`) |
| `HEXCOVERY_CLUSTER_NAME` | `collectors.kubernetes.cluster_name` |
| `HEXCOVERY_K8S_ROLE` | `collectors.kubernetes.role` (`node` / `cluster`) |
| `HEXCOVERY_HOST_ROOT` | `host_root` — where the host's `/proc` and `/sys` are mounted (`/host` in the chart) |

> **Logs are ON by default on host installs, as three independent additive groups** (all unattributed): `system_defaults` (common `/var/log` files), `service_defaults` (auto-detect nginx/apache/postgresql/mysql/docker, tagged with a service name only), and `journald.all_units` (every journald unit). Set any to `false` to disable just that group. **Anything you add is ADDED ON TOP** — a `logs.paths` entry or a `journald.units` entry attributes that specific log (overriding the default for that path/unit) without losing the rest. With `all_units` on, listing `journald.units` *attributes* those units without filtering out the others; set `all_units: false` to instead collect only the listed units.
>
> **Log service attribution is per-path/per-unit, not global.** Each `logs.paths` / `logs.journald.units` entry declares its own `service:` / `project:` — `service` becomes OTel `service.name`, `project` becomes OTel `service.namespace` (drives the dashboard's Projects page). The per-path `application:` / `service_namespace:` keys, the top-level `logs.service` / `logs.service_namespace` keys, and the `HEXCOVERY_SERVICE` / `HEXCOVERY_SERVICE_NAMESPACE` env vars are deprecated (no effect). See `config.example.yaml`.
>
> **A JSON log line is read field by field.** The message comes from `message` or `msg`; the level from `level`, `log.level`, `severity`, `lvl` or `severity_text`, or from the numbers pino and bunyan write in `level`; the time from `timestamp`, `@timestamp`, `time` or `ts`, in RFC 3339 or as a Unix time in seconds or milliseconds (in a container, the runtime's own time is used instead). The first one found counts; every other field becomes an attribute. Without a message field the whole line is the message.
>
> **journald fields are named as OpenTelemetry names them.** `CODE_FILE`, `CODE_LINE` and `CODE_FUNC` become `code.file.path`, `code.line.number` and `code.function.name`; `SYSLOG_IDENTIFIER`, `SYSLOG_FACILITY`, `SYSLOG_PID` and `SYSLOG_TIMESTAMP` become `syslog.identifier`, `syslog.facility.code`, `syslog.pid` and `syslog.timestamp`. `TRACE_ID` and `SPAN_ID` link the line to its trace, and the unit is `systemd.unit`. Every other field an application sets, and `_TRANSPORT`, is `journald.` plus its own name: `ORDER_ID` is `journald.ORDER_ID`. The rest of the fields starting with `_`, which journald adds itself, are not sent.

> **What the agent holds back is decided per source, each with its own switch.**
>
> **Command lines** (`collectors.process.scrub_args`, on by default): the value of any argument whose name *contains* one of the built-in words — `password`, `passwd`, `pwd`, `secret`, `token`, `api_key`, `apikey`, `auth`, `credential`, `bearer`, `private_key`, `access_key`, `session_key` — becomes `********`, whether written `--password=x`, `--password x`, `PASSWORD=x` or `Authorization: Bearer x`, or as a pair or a JSON field inside a longer argument. `-` and `.` read as `_`, so `--api-key` and `--api_key` both count. The credentials inside a connection string are masked too, wherever it appears: `--dsn=postgres://user:pw@host` keeps the scheme and the user and loses the password. The word list lives in the binary, so it improves with each release; `custom_sensitive_words` adds to it. **Short flags are not recognized**: `mysqldump -pSECRET` ships as typed, because `-p` is a password for mysql and a port for ssh and an argument list does not say which program ran. Masking goes by name: a secret passed as a bare argument, with no name next to it, ships as typed too, and so does one given after its flag that starts with `-`, which reads as the next flag.
>
> **Crash dumps** (`logs.journald.coredump_payload`, held back by default): `systemd-coredump` writes a journal entry carrying the dead process's entire environment, raw command line and memory map. Only the diagnosis is collected — which unit, which binary, which signal. Set it `true` on a staging host where a full dump is worth more than the risk.
>
> **Structured log fields** (`logs.journald.scrub_fields`, off by default): applications can attach fields to a journal entry, and Docker's journald driver copies container environment variables in with `--log-opt env=`. There is no built-in list here, because those fields exist only if your own code or runtime emits them: name them yourself in `custom_sensitive_patterns`, as **globs over the field name** (`"*PASSWORD*"`, `"ACME_*_KEY"`) rather than the substrings the command-line list uses. A match keeps the key and replaces the value; the message text is never touched.

See `config.example.yaml` for full configuration reference.

### Disk health (SMART + RAID)

Two **off-by-default** collectors for bare-metal hosts (enable per host that has the hardware):

```yaml
collectors:
  smart:
    enabled: true   # SMART for all disk classes (NVMe/SATA/SAS) via smartctl
  raid:
    enabled: true   # software RAID (mdadm) from /proc/mdstat
```

- **SMART** reports per-device health, temperature, NVMe wear/spare/critical-warning/media-errors, and ATA reallocated/pending/uncorrectable sectors. Reading it means talking to the disks (`smartctl`, from `smartmontools`) with **`CAP_SYS_RAWIO`** (ATA passthrough), **`CAP_SYS_ADMIN`** (NVMe admin) and **`CAP_DAC_READ_SEARCH`** (device nodes are root-owned 0600) — root-equivalent, and the agent holds none of them unless you say so. The package ships `deploy/systemd/hexcovery-agent-smart.conf` inactive, under `/usr/share/hexcovery-agent/`; copying it to `/etc/systemd/system/hexcovery-agent.service.d/10-smart.conf` (what the one-liner's `HEXCOVERY_ENABLE_SMART=1` does, beside turning the collector on) installs a drop-in that adds exactly those capabilities over an otherwise untouched unit, with device access restricted to reads. **With SMART on, the agent can read every disk raw and issue raw writes.** There is no unprivileged way to read SMART — the kernel gates the operation, not the caller — which is why it is off unless you ask for it, and why disks are the one place the agent's sandbox is deliberately opened. Turning the collector on without the drop-in collects nothing and warns once, naming what to install. A device whose smartctl output carries no `smart_status` (a virtual disk, SMART off on the drive) is skipped and named once in the journal — never reported as failing. The scan interval defaults to 5 minutes.

- **RAID** parses the world-readable `/proc/mdstat` — **no privilege needed**. Reports array level/state, active/failed/spare device counts, degraded flag, and resync/recovery progress.

Both stay silent where the source is absent (no smartctl, no `/proc/mdstat`) and warn once where it is present but unreadable — a permissions problem must not look like a host without the hardware. Surfaced on the dashboard Host detail (Disk health / Software RAID panels) and alertable in OQL (e.g. `SELECT min(available_spare) FROM smart`, `SELECT max(degraded) FROM raid`).

## Data volume & tuning

> **⚠️ Warning — the agent ships RICH defaults by design.**
> The defaults live in the **binary**, so any install — including the one-line installer — gets them with no config: high resolution (host/network every 5s, disk/filesystem/process every 10s), **every process** (`mode: all`), and logs (journald all-units + common `/var/log` files + auto-detected service logs, all unattributed) on host profiles. The three log groups are independent additive toggles (`logs.system_defaults`, `logs.service_defaults`, `logs.journald.all_units`); your own `logs.paths`/`journald.units` are added on top, attributing specific logs without dropping the rest. This maximizes the legitimate signal your dashboards, alerts, and investigations have to work with — but it also ingests more data than minimal collection.
>
> The package also writes a **rich, self-documented `/etc/hexcovery-agent/config.yaml`** on a first install (a copy of `config.example.yaml`, shipped as `config.yaml.default`, defaults shown as comments) — a documented surface to read and tune. Upgrades never touch it.
>
> The shipped systemd unit grants **`CAP_DAC_READ_SEARCH` by default** so the process collector reports complete per-process I/O for every process. Trade-off: the agent can read any file's contents (a read-only DAC bypass), bounded to the dedicated non-root user with no write access, no `/home`, no ptrace-attach, no device access, a `@system-service` syscall filter and the rest of the systemd sandbox (`ProtectKernel*`, `RestrictNamespaces`, `MemoryDenyWriteExecute`, …).
>
> **Lowering frequency or disabling collectors DEGRADES product features.** Coarser intervals reduce metric resolution and alert accuracy; trimming `mode: all` → `mode: top` hides the long tail of processes; dropping log paths/units removes log visibility from the Logs page. Tune deliberately, not reflexively.

### Dial-down knobs

If you must reduce volume, these are the levers (each trades a feature for bytes):

| Knob | How | What you lose |
|------|-----|---------------|
| Per-collector `interval` | `collectors.<name>.interval: 30s` | Metric resolution + alert responsiveness |
| Disable a collector | `collectors.<name>.enabled: false` | That collector's signal entirely |
| Process `mode` | `collectors.process.mode: top` + `top_n: 25` | Visibility of all but the busiest N processes |
| Disable system file logs | `logs.system_defaults: false` | The common `/var/log` files |
| Disable service auto-detect | `logs.service_defaults: false` | Auto-detected nginx/postgres/… logs |
| Disable / filter journald | `logs.journald.all_units: false` (then list `units` to keep only those) | All but the listed units' logs |

### Volume estimation

Volume is counted **uncompressed**; the agent gzips on the wire, so it is not what crosses
the network.

The volume depends on what your hosts run, so this is the shape rather than a figure: what
runs, how often, and what each collector scales with. Multiply by your own row counts, or
measure your own hosts for a week.

#### System metrics (per host)

| Collector | Default interval | Rows per scrape | On by default |
|-----------|------------------|-----------------|---------------|
| Host (+ per-core, vmstat, TCP, fd) | 5s | 1, plus one per CPU core | yes |
| Network | 5s | one per interface | yes |
| Disk | 10s | one per device | yes |
| Filesystem | 10s | one per mount | yes |
| Process | 10s | one per process (`mode: all`) or `top_n` (default 25) | yes, `mode: all` |
| Systemd units | 30s, **not configurable** | one per unit | with the host collector |
| Sensors | 60s, **not configurable** | one per sensor; usually none on a VM | with the host collector |
| SMART | 5m | one per physical device | **no** |
| RAID | 60s | one per mdadm array | **no** |

**Process dominates**, by a wide margin and on every host: it is the only collector whose
row count scales with what the machine is doing rather than with what it has. If you are
trimming anything, trim that first — `mode: top` with a `top_n` you choose.

#### Kubernetes metrics (per cluster)

Every object collector runs at `collectors.kubernetes.interval` (default 15s) and emits one
row per object per scrape, so the volume is `objects × scrapes`. Events are streamed as they
happen rather than scraped.

| Collector | Scales with |
|-----------|-------------|
| Node · Namespace · Pod · Container | nodes, namespaces, pods, containers |
| Workload · Job · CronJob · HPA · PVC | workloads, jobs, cronjobs, HPAs, PVCs |
| Event | cluster event rate (streaming) |

Pods and containers are almost always the largest two, and they are the ones that grow when
the cluster does. Raising `collectors.kubernetes.interval` scales the whole group down
proportionally. The nodes' host metrics (`hostMetrics`) add the per-host rows above, one
host per node.

#### Logs (per host or pod)

Log volume is your applications' verbosity, not ours: it is the one number nothing on our
side predicts, and it is routinely larger than every metric collector combined.

**There is no sampling or filtering in the agent.** The levers are the three default
groups, and which paths and units you list — see [Dial-down knobs](#dial-down-knobs). A
file log line longer than 256 KiB is truncated to that size and flagged with
`log.truncated=true`; the rest of the line is discarded.

## Deployment

### Kubernetes (Helm)

#### Installation

The chart renders the API-key Secret itself from `server.apiKey`. To keep the key out of Helm's release history, point it at a Secret you manage instead:

```bash
# Option A: let the chart create the Secret — key in a values file (chmod 0600),
# never in --set: the command line is in your shell history and in `ps`.
helm install hexcovery-agent oci://registry.hexcovery.com/hexcovery-agent/charts/agent \
  --namespace hexcovery --create-namespace -f agent-values.yaml

# Option B: bring your own Secret (any name, any key). Type the key into a file
# instead of onto a command line: --from-literal shows it in `ps` to every local
# user, and the shell records the line either way.
read -rsp 'Hexcovery API key: ' key && printf %s "$key" > api-key && unset key
kubectl create secret generic hexcovery-api-key --from-file=api-key -n hexcovery
shred -u api-key
helm install hexcovery-agent oci://registry.hexcovery.com/hexcovery-agent/charts/agent \
  --namespace hexcovery \
  --set server.existingSecret=hexcovery-api-key \
  --set collectors.kubernetes.clusterName=my-cluster
```

`helm install` fails immediately if neither `server.apiKey` nor `server.existingSecret` is set.

#### Customization

```yaml
# values-custom.yaml
server:
  endpoint: ingest.hexcovery.com:4317
  existingSecret: hexcovery-api-key
  tls: true

collectors:
  kubernetes:
    interval: 60s          # collect less frequently
    namespace: production  # limit object collection to one namespace
    metadata:
      label_allow: [app.kubernetes.io/, team]

logs:
  containerLogs:
    enabled: false         # metrics only; the DaemonSet then runs non-root

hostMetrics:
  enabled: false           # no node CPU/memory/disk I/O/network, no /proc and /sys mounts

kubelet:
  tlsVerify: false         # kubelets with self-signed certificates

resources:
  requests:
    cpu: 200m
    memory: 256Mi
  limits:
    cpu: 1000m
    memory: 1Gi

nodeSelector:
  monitoring: enabled

tolerations:
  - effect: NoSchedule
    key: dedicated
    value: monitoring

# nodeSelector applies to both workloads, tolerations to the DaemonSet only: the
# cluster agent must not tolerate the cordon, so it takes the taints it may
# tolerate by name.
clusterAgent:
  tolerations:
    - effect: NoSchedule
      key: dedicated
      value: monitoring
```

```bash
helm install hexcovery-agent oci://registry.hexcovery.com/hexcovery-agent/charts/agent \
  -n hexcovery \
  -f values-custom.yaml
```

#### Upgrade

```bash
helm upgrade hexcovery-agent oci://registry.hexcovery.com/hexcovery-agent/charts/agent \
  -n hexcovery \
  -f values-custom.yaml
```

#### Rotate the API key

The key is an env var from a Secret, and a container reads it once at startup — so
updating the Secret leaves the running pods on the old key. Restart them:

```bash
# new key created, old one still active, then:
helm upgrade … --set server.apiKey=NEW_KEY
kubectl -n hexcovery rollout restart daemonset/hexcovery-agent
kubectl -n hexcovery rollout restart deployment/hexcovery-agent-cluster
# only now revoke the old key
```

Revoking before the restart makes every pod exit and restart at once, dropping the
queue each one held, at a moment nobody chose.

#### Uninstall

```bash
helm uninstall hexcovery-agent -n hexcovery
```

### Linux Daemon (systemd)

See [Quick Start](#linux-daemon-systemd) above.

#### State directory

`/var/lib/hexcovery-agent` (systemd's `StateDirectory`) holds what must survive a restart: `host-id` (the host identity) and `journald-cursor` (the last journal entry sent, refreshed every 5s). On restart journald collection resumes from that cursor, so the gap is delivered and nothing is replayed; on a first install only new journal entries are collected. **Log files have no saved position**: at each start they are read from their end, so lines written while the agent was stopped are not sent.

`host-id` is written at the first start, from the machine-id. In a **VM template**, delete it (and reset `/etc/machine-id`, as for any template) before taking the image: clones that share it are one host to the server.

On **Kubernetes** nothing is stored: a node's identity comes from its cluster (the UID of the `kube-system` namespace) and its name, so nodes with the same name in two clusters are two hosts.

Removing the package, `apt purge` included, leaves `/etc/hexcovery-agent`, `/var/lib/hexcovery-agent` and the `hexcovery-agent` user in place, so a reinstall is the same host with the same configuration. Delete them by hand to leave nothing behind.

#### Log Rotation

Agent writes to stdout, captured by systemd journal. Configure journald retention:

```bash
# /etc/systemd/journald.conf
[Journal]
SystemMaxUse=1G
MaxRetentionSec=7day
```

## K8s Pod Log Enricher

When running as a DaemonSet, the agent enriches container logs with Kubernetes metadata by watching pods on the local node:

- **Namespace, pod, container**: Extracted from the log file path under `/var/log/pods/`
- **Service namespace**: Read from the `hexcovery.com/service-namespace` pod annotation
- **Service name**: Falls back to the `app` label if no annotation is present
- **Node filtering**: Only watches pods scheduled on the local node (field selector on `spec.nodeName`)

### Pod Annotations

Pod metadata decides which service and which Project a pod's telemetry is attributed to —
**both its logs and its metrics**, not just logs.

```yaml
metadata:
  annotations:
    hexcovery.com/service: checkout-service   # the service name
    hexcovery.com/service-namespace: ecommerce # the Project
  labels:
    app: checkout-service                      # fallback for the service name
```

**Service name**, first match wins: the `hexcovery.com/service` annotation, then the `app`
label, then the `app.kubernetes.io/name` label.

**Project** comes from the `hexcovery.com/service-namespace` annotation and **nothing else** —
there is no label fallback. A pod without it is collected and searchable, but stays out of
the Projects catalog.

## DaemonSet Security Model

The DaemonSet is configured with minimal host access:

- **`hostNetwork` off**: the agent does not need the host network namespace
- **`hostPID` off**: the agent does not need the host PID namespace
- **`SYS_PTRACE` not granted**: not needed for log collection (`extraCapabilities` can still add it — these are chart defaults, not removed features)
- **Read-only mounts**: `/var/log/pods` (not `/var/log`), and with `hostMetrics` the node's `/proc` and `/sys` at `/host/proc` and `/host/sys` — never the host's root filesystem
- **The kubelet through RBAC, not a mount**: `nodes/stats` and `nodes/metrics` on the authenticated port; `nodes/proxy` is not granted
- **Runs as root** (`runAsUser: 0`) **when container-log collection is enabled** — to read the root-owned CRI log files under `/var/log/pods`. This is the industry standard (Datadog, New Relic/Fluent Bit tail `/var/log/pods` as root); the Kubernetes API (`GetLogs`) alternative was rejected because it loads the API server and doesn't scale. Root reads the files via ownership, so **no Linux capability is added** — the container keeps `capabilities.drop: [ALL]`, `readOnlyRootFilesystem`, `allowPrivilegeEscalation: false`, and the read-only `/var/log/pods` mount. Disable `logs.containerLogs` to keep the agent non-root (metrics only).

- **One port, for Kubernetes' probes**: `/live` and `/ready` on `healthPort` (5317), answered with a status and nothing collected. On a Linux host the agent opens no port

Container logs are read directly from the CRI log files in `/var/log/pods/`.

### Liveness and readiness

- **Live**: the agent's own loops are turning. One stuck for minutes is restarted. A server that does not answer is not a reason: the agent keeps the data and retries, and a restart would lose it.
- **Ready**: on a node, the server has accepted a first batch, so a rollout stops at the first node where the new version cannot deliver. A pod that stays not ready says why in its log. The cluster agent is ready once it knows which replica leads.

## Security

- ✅ No secrets in code or config files
- ✅ TLS enabled by default
- ✅ Read-only root filesystem, all capabilities dropped, no privilege escalation
- ⚠️ **The K8s DaemonSet runs as root by default.** Container logs are root-owned files
  under `/var/log/pods`, and reading them is what the DaemonSet is for; every agent that
  collects container logs does this (Datadog, New Relic, Fluent Bit). **No capability is
  added** — root reads them through ownership — and the rest of the hardening stays on.
  Set `logs.containerLogs.enabled=false` and the DaemonSet pins itself to `runAsNonRoot`
  with UID 65532, collecting metrics only.
- ✅ The Linux host daemon runs as a dedicated non-root user
- ✅ Linux daemon: a full systemd sandbox; grants `CAP_DAC_READ_SEARCH` (read-only DAC bypass) for full per-process I/O visibility; `CAP_SYS_PTRACE` stays bounding-ceiling only (opt-in); the SMART device capabilities are not even in the ceiling — only the opt-in drop-in adds them
- ✅ K8s DaemonSet: zero host capabilities (logs read from CRI files)

## Troubleshooting

### Agent not starting

```bash
# Check service status
sudo systemctl status hexcovery-agent

# View logs
sudo journalctl -u hexcovery-agent -n 100

# Common issues:
# - Invalid config: check YAML syntax
# - Missing API key: set server.api_key or HEXCOVERY_API_KEY
# - Network: verify server.endpoint is reachable
```

### High memory usage

The agent holds no on-disk buffer. The export queue is bounded twice — 1000 messages **and** 16 MiB of serialized data, whichever binds first — because a message can be anything from a few hundred bytes to a megabyte. When it is full the **oldest** messages are evicted, not the newest: the queue only fills while the server is unreachable, and what you need when it returns is the present. Everything evicted is counted in the drop total and named in the journal.

The garbage collector is also told the process's cgroup memory limit, so it collects harder as it approaches instead of letting the heap double and being killed. Set `GOMEMLIMIT` yourself to override that.

The rest is the per-read log batches (500 lines or 1 MiB) and the 256 KiB line cap. If usage still grows:

```bash
# Disable expensive collectors
# - process.mode: top (instead of all)
# - Increase intervals for disk/filesystem

# Check for log collection on high-volume paths
```

### Missing Kubernetes metrics

Nodes, and the pods and containers running on them, come from the **DaemonSet** pod on
that node; namespaces, workloads, jobs, cronjobs, HPAs, PVCs, events and not-yet-scheduled pods come
from the **cluster agent**. Resource names below assume the release is named
`hexcovery-agent`; substitute yours if not.

```bash
# The DaemonSet pod on the node in question: kubelet errors (certificate, RBAC) are named here
kubectl -n hexcovery logs ds/hexcovery-agent

# The cluster agent: cluster-wide objects
kubectl -n hexcovery logs deploy/hexcovery-agent-cluster

# RBAC: the DaemonSet and the cluster agent hold separate roles
kubectl describe clusterrole hexcovery-agent-node hexcovery-agent-cluster

# Namespace usage totals come from metrics-server; without it those columns stay empty
kubectl get deployment metrics-server -n kube-system
```

A node whose usage, disks and container throttling stay at zero while its pods' state is
reported has a DaemonSet that cannot read its kubelet: the log says whether the
certificate (set `kubelet.tlsVerify: false` for self-signed kubelets) or the permission
(`nodes/stats`, `nodes/metrics` — upgrade the chart) is at fault.

Do not reach for `kubectl logs -l <label> -f` on a cluster of any size: it opens one stream
per pod and refuses above five. Name the workload instead, as above.

### Data not appearing in the server

Start with the unit, because the agent stops itself for the one failure it cannot work around:

```bash
systemctl status hexcovery-agent
journalctl -u hexcovery-agent -n 50
```

**A failed unit means the server rejected the API key.** Nothing collected after that could be delivered, so the agent stops rather than run on looking healthy. Fix the key in `/etc/hexcovery-agent/environment` and `systemctl restart hexcovery-agent`.

**A running unit with no data** means exports are failing for a reason worth retrying, and the journal says which — each message names what to do:

| What the journal says | What it means |
|---|---|
| `cannot reach the server, or it cannot answer now` | when it lasts: wrong `server.endpoint`, no route out to that port, or `server.tls` disagreeing with what the endpoint expects. The agent keeps retrying on its own |
| `the server is overloaded for now` | nothing to do: the agent sends the data again after the wait the server asks for |
| `no answer within the flush timeout` | the traffic is being dropped rather than refused — usually a firewall — or the server is overloaded |
| `this organization has reached its ingest limit … or the batch is over the 16 MB` | the server's own message, in `err`, says which: the account is over its daily or monthly quota, or one batch is too large, which is a bug to report |

Exports back off progressively while they keep failing, so a server that comes back is picked up in about a minute without a restart. A line saying `sending it again with the next rounds` means the batch is kept and resent for up to 5 minutes; `the data in it is gone` means it was dropped.

### Check a config file

The agent validates the whole file at startup and refuses to start on anything it does not understand, naming the key and its line. So the check is the restart itself:

```bash
systemctl restart hexcovery-agent
systemctl status hexcovery-agent
```

Do not run the binary by hand to test a config: it would not see `/etc/hexcovery-agent/environment` (systemd reads that, not your shell), so it fails on a missing API key even when the file is perfect — and if it got past that, it would start a second agent shipping duplicate data alongside the real one.

### Running a development build

Support may ask you to run a build from the tip of development rather than a release —
usually to confirm a fix before it ships. These are built on every change, are not release
tested, and carry no support commitment of their own; **install one only when asked, and
move back to a release afterwards.**

```bash
# host: VERSION=edge switches the repository to its edge suite; going back is
# Suites: stable in the repository file, then installing the release by number
VERSION=edge sh -c "$(curl -fsSL https://get.hexcovery.com/agent)"

# kubernetes: pin the exact commit you were given, not the moving `edge` tag
helm upgrade hexcovery-agent oci://registry.hexcovery.com/hexcovery-agent/charts/agent \
  --namespace hexcovery --reuse-values --set image.tag=<commit-sha>
# …or, when asked for the latest one:
#   --set image.tag="$(curl -fsSL https://download.hexcovery.com/agent/edge-commit)"
```

There is no development build of the chart — only of the image and the host binaries — so
`--set image.tag` on the released chart is the way to pin one. Going back is the plain
install command from [Quick Start](#quick-start).

## Performance

### Resource limits

What the agent uses depends on what the host runs. These are the limits **enforced** on it:

| Where | Limit | What happens at it |
|-------|-------|--------------------|
| Linux host | `MemoryMax=512M` in the systemd unit | the kernel OOM-kills the agent; systemd restarts it |
| Kubernetes | requests 100m / 128Mi, limits 500m / 512Mi (both workloads) | CPU throttling, then an OOMKill at the memory limit |

Process collection with `mode: all` on a busy host is the realistic way to meet the memory
ceiling. If the agent is being restarted for memory, that is the first dial.

### Optimization Tips

The agent ships rich defaults on purpose — read [Data volume & tuning](#data-volume--tuning) before turning anything down, since each knob trades a product feature for bytes. In short: raise per-collector `interval`s, switch process to `mode: top`, trim `logs.paths`/`logs.journald`, and on K8s set `kubernetes.namespace` to limit scope.

## Building and checking it yourself

```bash
make build           # bin/hexcovery-agent-<os>-<arch>
make install-tools   # golangci-lint, govulncheck, go-licenses, gitleaks
make check           # tests, linter, vulnerabilities, shell scripts, secrets, licenses
make package-e2e     # the .deb/.rpm on every supported distribution; needs docker and goreleaser
```

`make check` runs on Linux and also wants `helm` and `shellcheck` on `PATH`. To check a published
artifact instead — package, tarball or image — see
[SECURITY.md](SECURITY.md#checking-what-you-download).

- **gosec** runs inside golangci-lint (`make security-scan` runs it alone). A finding is fixed, or
  answered on its line with a `#nosec` that says why it does not apply; no rule is switched off.
- **govulncheck** fails the build on a known vulnerability the agent's code reaches, **Trivy** on a
  high or critical one in the image that has a fix.
- **gitleaks** (`make secrets-check`) scans the whole history.

## Releases

What changes in each version is in its [release notes](https://github.com/hexcovery/agent/releases).
The files themselves are at `download.hexcovery.com` and `registry.hexcovery.com`.

## Issues and security

Open an [issue](https://github.com/hexcovery/agent/issues) for a problem or a question.
Report a vulnerability as [SECURITY.md](SECURITY.md) says, never in an issue. We do not take
external contributions: see [CONTRIBUTING.md](CONTRIBUTING.md).

## License

[Apache-2.0](LICENSE). The license and copyright notice of every third-party component compiled
into the agent are in [`THIRD_PARTY_NOTICES`](THIRD_PARTY_NOTICES), which ships in the tarball,
the packages and the container image.
