---
title: Pool policies
weight: 3
---

## Pool policies

A pool sets three policies: how to handle a full filesystem, how to handle a missing
node, and what to do with volumes left by local-path-provisioner. By default the driver
reports all these conditions without tainting nodes, releasing orphan deletions,
or collecting legacy PVs. To change those defaults on an existing pool:

{{< tabs >}}
{{< tab name="Helm" >}}
```yaml
pool:
  exhaustion:
    outOfSpacePolicy: NoSchedule
  orphanPolicy: Delete
  orphanGracePeriod: 2h
  legacyGCPolicy: Delete
```
{{< /tab >}}
{{< tab name="kustomize" >}}
```yaml
# pool.yaml (add these fields to the existing spec)
spec:
  exhaustion:
    outOfSpacePolicy: NoSchedule
  orphanPolicy: Delete
  orphanGracePeriod: 2h
  legacyGCPolicy: Delete
```
{{< /tab >}}
{{< /tabs >}}

### Exhaustion

The driver reports `CapacityCritical` and metrics even when tainting is
disabled. `exhaustion` sets the event thresholds for PVCs and Nodes;
an empty threshold list disables those threshold events.

| Field | Default | |
|---|---|---|
| `outOfSpacePolicy` | `Disabled` | `NoSchedule` taints the node at high water. `NoExecute` also evicts pods that do not tolerate the taint. |
| `highWaterPercent` / `lowWaterPercent` | `95` / `85` | The taint is applied at or above high water and removed at or below low water. |
| `minTaintDurationSeconds` | `300` | The shortest time the taint stays. |
| `volumeEventThresholdsPercent` | `[75, 90, 95, 100]` | Usage levels of a volume at which its PVC gets a Warning. |
| `poolEventThresholdsPercent` | `[75, 90, 95]` | Fill levels of the filesystem at which the Node gets a Warning. |

Recovering a full pool is documented in the [exhaustion runbook](/docs/runbooks/exhaustion/).

### Orphaned volumes

`orphanPolicy` decides what happens to a volume whose Node object is gone.
`Retain`, the default, holds it until an operator decides. `Delete` lets a
deletion that was already requested complete once `orphanGracePeriod`
(default `1h`) has passed; it never deletes anything by itself. See the
[orphaned volumes runbook](/docs/runbooks/orphaned-volumes/).

### Legacy GC

`legacyGCPolicy: Delete` collects eligible `Released` `rancher.io/local-path`
PVs with reclaim policy `Delete` and their directories inside this pool.
`Retain`, the default, collects nothing.
See [Legacy GC](/docs/runbooks/migration/#legacy-gc) in the migration
runbook.
