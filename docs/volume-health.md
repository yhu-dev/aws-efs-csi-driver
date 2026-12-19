# Node-side volume health

Status: proposal, behind `--volume-health-opt-in` (off by default).

## Goal

Report whether each EFS mount on a node can still make progress, through the CSI `VolumeCondition` field of `NodeGetVolumeStats`. Kubelet reads it when the driver advertises the `VOLUME_CONDITION` node capability and the `CSIVolumeHealth` feature gate is on, and raises a `VolumeConditionAbnormal` warning event on the pod when a volume is abnormal (kubelet 1.33, `pkg/kubelet/server/stats/volume_stat_calculator.go`).

Design constraints, from the review of the earlier attempt:

- Its own feature flag, separate from `--vol-metrics-opt-in`.
- Read-only: the check never writes, creates or reads anything on the file system. It reads local kernel counters and efs-utils state files only.
- No automatic recovery. The driver reports; it does not remount or kill.
- End-to-end tests (see the test plan).

## What counts as abnormal

The check judges progress, not latency. A slow but working file system keeps completing requests and is healthy; a stuck one stops completing them.

Every `--volume-health-sample-interval` (30s) a background monitor reads `/proc/self/mountstats` once and, for each NFS mount, compares three cumulative counters with the previous sample:

- **Completed**: sum of the first column (ops) of all per-op statistics lines. RPCs the client finished, of any kind.
- **Replies**: `recvs` on the `xprt:` line(s). Replies received on the transport.
- **Attempts**: `sends` on the `xprt:` line(s). Transmissions, retransmissions included.

Progress means Completed or Replies went up. Then, per mount:

1. **Busy but stuck.** Requests were sent since the last progress (Attempts went up) and nothing completed or got a reply for `--volume-health-stall-threshold` (2m): abnormal.
2. **Idle, heartbeat expected.** On NFSv4.1 the client renews its lease with a standalone SEQUENCE whenever it has sent nothing for a third of the lease, so a healthy idle mount still completes an RPC roughly every 2/3 of the lease time. Nothing sent and nothing completed for max(stall threshold, 2 x lease time): abnormal, including the kernel's own `lease_expired` in the message. This also covers a mount so stuck that the client cannot even transmit, where Attempts stays flat.
3. **Idle, no heartbeat** (NFSv4.0 without state, NFSv3): silence proves nothing, so the answer is unknown, reported as not abnormal.
4. **TLS proxy gone.** For a mount whose server is 127.0.0.1 (TLS through efs-proxy or stunnel), the efs-utils state file for its port names the proxy pid. If that process is not running, or is a zombie, or the pid now belongs to another program, for longer than `--volume-health-proxy-recovery-window` (1m): abnormal. The efs-utils watchdog normally restarts the proxy well within that window.

The first sample of a mount, and the first sample after it is replaced (its age or any counter goes down), is a baseline and reports unknown.

When a mount is abnormal, `NodeGetVolumeStats` returns the condition without calling stat on the volume path or starting a usage walk, since both block in the kernel on a stuck hard NFS mount. With `--vol-metrics-opt-in` it adds the last cached usage, if any. With volume health on and metrics off, it returns the condition with no usage, which kubelet accepts when `VOLUME_CONDITION` is advertised (`pkg/volume/csi/csi_client.go`).

## Kernel facts this relies on

- `xprt:` for TCP prints, in order: `srcport bind_count connect_count connect_time idle_time sends recvs bad_xids req_u bklog_u max_slots sending_u pending_u` (`xs_tcp_print_stats`, `net/sunrpc/xprtsock.c`). `srcport` is the client's local port. The server port of a mount (the efs-proxy port for TLS) is the `port=` option on the `opts:` line. `req_u`, `bklog_u`, `sending_u` and `pending_u` are running sums sampled at each transmit, not current queue depths, so they are not used.
- Per-op counters (ops, ntrans, timeouts, errors) are only updated when an RPC completes (`rpc_count_iostats_metrics`). mountstats has no count of requests in flight; the check infers "requests outstanding" from Attempts growing without Completed or Replies.
- Lease renewal: `nfs4_renew_state` renews when more than a third of the lease has passed, and for v4.1 uses the machine credential, so it does not depend on open state. It sends a standalone SEQUENCE on the NFS client's own `rpc_clnt`.
- `rpc_clnt_show_stats` sums each per-op line over the mount's `rpc_clnt` and its `cl_parent` chain, so renewal SEQUENCEs appear in the mount's own SEQUENCE line. The `xprt:` counters belong to the shared transport and include them too.
- `nfsv4:` prints `lease_time=<s>,lease_expired=<s>` (`show_lease`), where `lease_expired` is 0 while the lease is current.

## SEQUENCE per mount or per NFS client?

Per NFS client. `nfs_match_client` matches the full server address including the port, plus NFS version, minor version and transport. TLS mounts get their own local proxy port, so each has its own client, lease and heartbeat. Non-TLS mounts to the same mount target IP share one client, and their verdicts move together. If a kernel does not sum per-op stats up the parent chain, xprt `recvs` still advances with each renewal reply.

Manual check, on a node with the driver's efs-utils:

1. Mount the same file system twice with `tls` and twice without `tls`, at four mount points.
2. Record the `port=` option and the SEQUENCE ops count of each mount in `/proc/self/mountstats`.
3. Leave all four idle for 60s and record them again.
4. Expect: the two TLS mounts have different `port=` values and their SEQUENCE counts advance independently; the two non-TLS mounts share `port=2049` and their SEQUENCE counts advance together.

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `--volume-health-opt-in` | false | Turns the feature on and advertises `GET_VOLUME_STATS` and `VOLUME_CONDITION`. |
| `--volume-health-sample-interval` | 30s | One mountstats read covers all mounts. |
| `--volume-health-stall-threshold` | 2m | Busy-but-stuck window; the idle window is at least 2 x lease. Must be at least twice the interval. |
| `--volume-health-proxy-recovery-window` | 1m | How long a TLS proxy may be down. |

Helm: `node.volumeHealthOptIn`, `node.volumeHealthSampleInterval`, `node.volumeHealthStallThreshold`, `node.volumeHealthProxyRecoveryWindow`.

## Code layout (`pkg/volumehealth`)

- `mountstats.go`: parser for `/proc/<pid>/mountstats`.
- `source.go`: `Source` interface and `Counters`, a backend-neutral snapshot; `MountStatsSource` fills it from mountstats and the proxy check.
- `proxy.go`: finds the efs-utils state file (`<fs-id>.<file-safe mount point>.<port>` in `/var/run/efs`) and checks the pid in `/proc`.
- `tracker.go`: the progress logic above, independent of where counters come from.
- `monitor.go`: background sampling and the `Checker` used by the node service. If sampling fails for more than three intervals, answers become unknown.

The node service changes are in `pkg/driver` (`driver.go`, `node.go`, `options.go`, `volume_health_test.go`). A future FUSE client can plug in as another `Source`, with `HeartbeatExpected` set only if it has a keep-alive.

## Known limits

- Idle NFSv4.0 or any mount without keep-alive: unknown (not abnormal).
- Verdicts lag up to one sample interval.
- Does not detect a single request the server holds forever while the session stays alive (lease renewals keep counting as progress).
- The proxy check depends on the efs-utils state file layout and on the driver container seeing the proxy pid.
- Only mounts in the efs-plugin container's mount namespace are seen.

## Test plan

Unit tests (in this change): the parser on a mountstats fixture written from the kernel format strings (`pkg/volumehealth/testdata`); tracker scenarios (busy, slow, stalled, idle with and without heartbeat, long lease, remount, proxy down and back); proxy state file matching; monitor staleness; and `NodeGetVolumeStats` with a fake checker (abnormal never stats the path, metrics on and off).

End-to-end (not yet automated), each with the `CSIVolumeHealth` kubelet feature gate on:

1. **Network cut.** A pod writes continuously to a TLS-mounted volume; block traffic from the node to the mount target. Expect a `VolumeConditionAbnormal` event on the pod within stall threshold plus one interval, with the "none completed" message; unblock and expect the condition to clear.
2. **Idle cut.** Same with an idle NFSv4.1 volume. Expect abnormal within max(stall, 2 x lease) plus one interval, with `lease_expired` in the message.
3. **Proxy kill.** Kill the efs-proxy process of one mount and stop the efs-utils watchdog from restarting it. Expect abnormal after the recovery window; restart the proxy and expect it to clear.
4. **Off by default.** With default chart values, `NodeGetCapabilities` does not list `VOLUME_CONDITION` and no condition is returned.
