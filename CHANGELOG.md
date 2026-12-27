# Changelog

Versions follow [semver](https://semver.org): the number is in [VERSION](VERSION), in the binary (`--version`) and in the chart.

## 0.3.2 (2026-12-28)

- The node stays closed until all dead mounts of the deleted pods are gone, not only the one that was healed.
- A pod that does not stop 2 minutes after its grace period (a process hangs on the dead device) counts as stuck: it is
  reported, never forced, and uses up no attempt.

## 0.3.1 (2026-12-27)

- Fixed: the taint of 0.3.0 was never removed again. The API replaces the taints of a node as a whole; they are read first
  now, the others are kept, and a node that is as wanted is not written to. **Do not use 0.3.0.**

## 0.3.0 (2026-12-27)

- Fixed: a Deployment starts the next pod before the old one is gone; on the same node it got the same dead mount and never
  started. The node now gets the taint `volume-medic/healing` until the mount is gone, for 3 minutes at most.
- New rights `get` and `patch` on nodes, writes are limited by the admission policy to this one taint of the own node.

## 0.2.0 (2026-12-27)

- CloudNativePG: copies are healed one after the other, only while all others are ready and follow the primary; the primary
  only if a replica has all its data; two broken copies are only reported; a single instance once its storage is back.
- Fixed: a ready connection pooler counted as another ready instance of the database.
- Reads the CloudNativePG clusters (new right `get`) and the metrics of the instances (port 9187).

## 0.1.2 (2026-12-27)

- Fixed: nothing was healed when installed by Argo CD, which leaves the Lease of the chart out without a word. The service
  creates the Lease itself now; the admission policy lets it create only that one.

## 0.1.1 (2026-12-27)

- Removed two unused fields (staticcheck); example Argo CD project and application.

## 0.1.0 (2026-12-27)

- First version: finds mounted Mayastor volumes whose block device is gone and recreates the pods that use them, on every
  node for itself, one volume at a time in the cluster; reports only by default. Helm chart, metrics, tests.
