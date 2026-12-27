# Changelog

Versions follow [semver](https://semver.org): the number is in [VERSION](VERSION), in the binary (`--version`) and in the chart.

## 0.1.2 (2026-12-27)

- Fixed: nothing was healed when installed by Argo CD, which leaves the Lease of the chart out without a word. The service
  creates the Lease itself now; the admission policy lets it create only that one.

## 0.1.1 (2026-12-27)

- Removed two unused fields (staticcheck); example Argo CD project and application.

## 0.1.0 (2026-12-27)

- First version: finds mounted Mayastor volumes whose block device is gone and recreates the pods that use them, on every
  node for itself, one volume at a time in the cluster; reports only by default. Helm chart, metrics, tests.
