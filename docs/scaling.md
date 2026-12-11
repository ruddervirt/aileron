# Scaling VM capacity

This runbook is for environment owners. It explains how Aileron reserves CPU and memory for VMs, how to choose the overcommit ratios, and how to protect the nodes.

## How a VM reserves resources

A VM declares `resources.cpu` and `resources.memory`. The guest always gets `ceil(cpu)` vCPUs and exactly `memory` of RAM.

The Kubernetes scheduler places a VM pod by its requests, not by its real use. Aileron sets the requests to the declared values divided by the overcommit ratios:

- CPU request = declared cpu / `cpuRatio`, rounded up to a millicore, with a floor of 50m.
- Memory request = declared memory / `memoryRatio`, rounded up to a MiB.

A ratio of 1 reserves the full declared value. Build VMs use `overcommit.build`. Clone VMs use `overcommit.clone`. When Aileron creates a clone, it applies the current clone ratios. A ratio change therefore applies to new clones of existing templates without a rebuild. Clones that exist already keep their requests.

KubeVirt also has a cluster-wide `cpuAllocationRatio` and `memoryOvercommit`. They apply only to VMs without explicit requests. Aileron sets requests on every VM, so those two KubeVirt fields have no effect on Aileron VMs.

## Capacity example

The rudderusa cluster has 3 nodes with 44 CPU and about 376 GiB of RAM each. System pods request about 20 CPU in total. Most lab VMs are 2 vCPU with 4 GiB.

| Clone `cpuRatio` | CPU request per 2-vCPU VM | VMs that fit by CPU | VMs that fit by memory (4 GiB) |
|---|---|---|---|
| 1 | 2 | about 55 | about 240 |
| 4 | 500m | about 220 | about 240 |
| 8 | 250m | about 440 | about 240 |

At ratio 8, memory is the limit, not CPU.

## Choose the ratios

1. Start with the chart defaults: build `cpuRatio` 2, clone `cpuRatio` 4, both `memoryRatio` 1.
2. Watch the real load during busy periods, for example an exam start or a mass grade. Use `kubectl top nodes`, node load, and the CPU steal time in the guests.
3. If the nodes have CPU to spare under load, raise the clone `cpuRatio` toward 8.
4. Keep `memoryRatio` at 1 unless KSM and the node reserves below are in place. Do not go above about 1.25.

When many VMs are busy at the same time, CPU overcommit makes them slower. The grader boot wait (`grading.bootWaitSeconds`) and the clone health checks can time out. The `grading.maxConcurrent` and `clone.maxConcurrentProvisioning` limits reduce these bursts.

Memory overcommit is different. When guests use more memory than the node has, the kubelet evicts VMs or the kernel kills them. For the guest, this is the same as a power cut. KubeVirt has no memory ballooning, so a guest does not give memory back to the host.

Overload is quiet. With overcommit, the scheduler accepts more VMs, and an overloaded node gets slow instead of refusing new VMs. Watch the real use, not only the requests.

## VM priority

Every build and clone VM gets the PriorityClass `aileron-vm` (value -10, `preemptionPolicy: Never`). The results are:

- VMs never preempt other pods.
- Under node pressure, the kubelet evicts VMs before other pods of the same QoS class.
- A pending pod at priority 0 or higher can preempt a running VM.

VM pods have no limits, so they are in the Burstable QoS class. Pods without requests (BestEffort) are evicted before VMs. Give important services requests and a priority class. On rudderusa, `openbao` and `velero` are BestEffort today.

## KSM

KSM (kernel same-page merging) shares identical memory pages between VMs. Many clones of the same template hold the same pages, so KSM saves real memory. If the KubeVirt CR has no `spec.configuration.ksmConfiguration.nodeLabelSelector`, Aileron sets it at startup. Aileron never changes or removes an existing KSM configuration.

KSM has two costs:

- It uses CPU to scan memory.
- It opens a cross-VM timing side channel. One VM can learn which memory pages another VM holds. If a zone runs security labs where students attack each other, set `kubevirt.ksm.enabled` to false. Then remove `ksmConfiguration` from the KubeVirt CR by hand.

## Protect the nodes

Aileron does not manage node configuration. These steps are for the people who install k3s.

On rudderusa, every node runs the control plane and etcd, inside the k3s process. Today the nodes reserve nothing for the host (allocatable equals capacity), so pods can take memory that k3s and etcd need.

1. Reserve resources for the host. In the k3s configuration on each node, add kubelet arguments. Size them from the real host use. Ceph, kube-ovn and k3s use about 20 GiB at idle on rudderusa.

   ```yaml
   kubelet-arg:
     - "system-reserved=cpu=2,memory=16Gi"
     - "kube-reserved=cpu=2,memory=8Gi"
     - "eviction-hard=memory.available<10Gi"
     - "eviction-soft=memory.available<20Gi"
     - "eviction-soft-grace-period=memory.available=1m"
   ```

   With the default `enforce-node-allocatable=pods`, the reserves cap the cgroup that holds all pods. Pods together, VMs included, then cannot use the reserved memory. If pods run out of memory, the kernel kills a pod, not k3s or etcd.

   The default hard eviction threshold is 100Mi, which is too small for a 376 GiB node. The kubelet must evict VMs before the kernel OOM killer runs. Hard eviction kills a VM with no grace period. Soft eviction gives the grace period above first.

2. Give k3s a larger CPU share. Add a systemd drop-in, for example `/etc/systemd/system/k3s.service.d/cpu.conf`:

   ```ini
   [Service]
   CPUWeight=1000
   ```

   Then run `systemctl daemon-reload` and restart k3s on one node at a time.

3. Make sure that the k3s process has a negative OOM score adjustment. On each node, run:

   ```bash
   cat /proc/$(pgrep -o k3s)/oom_score_adj
   ```

   If the value is not negative, add `OOMScoreAdjust=-999` to the same drop-in.

4. Restart k3s on one node at a time. Wait until the node is `Ready` before you continue to the next node.

## See request pressure

To see how full each node is by requests, run:

```bash
kubectl describe nodes | grep -A8 "Allocated resources"
```

To see the real use, run:

```bash
kubectl top nodes
```

A large gap between the two is the room that overcommit uses. If a VM pod stays Pending with "Insufficient cpu" or "Insufficient memory", the requests are full, even if the real use is low.
