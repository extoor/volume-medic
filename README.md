**English** | [Українська](README.uk.md) | [Русский](README.ru.md)

# volume-medic

Recreates pods whose [Mayastor](https://openebs.io) volume lost its block device.

## The problem

A volume with one copy lives on one storage node. If that node hangs, the kernel of the node with the pod waits for the
NVMe-oF target for a while, then removes the block device. The mount stays, but every access ends in `Input/output error`,
also after the storage node is back. Kubernetes restarts the container in the same pod, with the same dead mount; a process that
does not exit (PostgreSQL) even stays `Running`. Only a new pod gets a new mount.

## What it does

One copy per node, every 30 s: reads the mount table and checks in sysfs that the block device of each staged volume still
exists. No file system is touched, so a hanging volume cannot block it. When a device is gone for a minute, it deletes the pods on
this node that use the volume, and their controller creates them again.

| Guard | |
|---|---|
| Storage | waits until Mayastor reports the volume `Online` / `Degraded` |
| Databases | CloudNativePG: one copy at a time, only while all others are ready and following; the primary only if a replica has all its data, then without waiting for the storage; two broken copies: report only; a single instance once its storage is back |
| Pace | one volume per minute in the whole cluster (a Lease) |
| Retries | 3 per volume, 10 min apart, then `volume_medic_stuck_volumes` |
| Many at once | over 6 dead volumes on a node: report only |
| Pods | only pods with a controller; normal grace period, never by force; one that does not stop is reported as stuck |
| Same node | a Deployment starts the next pod at once, and on the same node it gets the same dead mount: the node gets the taint `volume-medic/healing` until all dead mounts of the pod are gone, 3 minutes at most |
| Opt out | annotation `volume-medic/ignore: "true"` on the pod, or the namespace in `reportOnly` |

It cannot delete volumes or claims, and an admission policy limits it to pods and this one taint of its own node. It does not repair a node that hangs.

## Install

Reports only until `act=true`; the rights to delete pods and to set the taint are granted only then. Kubernetes 1.32 or newer.

```sh
helm upgrade --install volume-medic deploy/helm/volume-medic -n openebs
```

Metrics on `:9809/metrics`: `volume_medic_dead_volumes`, `volume_medic_stuck_volumes`, `volume_medic_pods_deleted_total`,
`volume_medic_failed_checks_total`. Settings: [values.yaml](deploy/helm/volume-medic/values.yaml), `volume-medic --help`.
