# WebDAV adapter for sccache

`unity-accelerator-webdav` stores compiler objects in Unity Accelerator.
It implements the HTTP operations used by sccache 0.21.0 and listens on
IPv4 loopback by default. Follow the [setup guide](README.md#set-up-on-macos)
to run a disposable Accelerator.

## Try it locally

Start `mise run accelerator` and `mise run serve` in
separate terminals. Check the round trip in a third terminal.

```sh
curl -fsS -T README.md http://127.0.0.1:19090/demo/readme
curl -fsS http://127.0.0.1:19090/demo/readme | cmp README.md -
curl -fsS http://127.0.0.1:19090/-/stats
```

Set these variables before starting a fresh sccache daemon. Keep the same
prefix across agents intended to share objects. Use different prefixes for
incompatible build scopes.

```sh
export SCCACHE_MULTILEVEL_CHAIN=disk,webdav
export SCCACHE_WEBDAV_ENDPOINT=http://127.0.0.1:19090
export SCCACHE_WEBDAV_DISABLE_CREATE_DIR=true
export SCCACHE_WEBDAV_KEY_PREFIX=demo/
export SCCACHE_MULTILEVEL_WRITE_ERROR_POLICY=l0
export SCCACHE_SKIP_CACHE_CHECK=true
```

With these disk-first settings, sccache can start when the remote cache is
down. Check remote write failures in `sccache --show-stats --stats-format=json`
because local compilation can still succeed during an outage.

Stop the adapter first with Ctrl-C or SIGTERM. It allows 15 seconds to
drain requests. Ctrl-C stops the trial Accelerator and discards its cache.
The build outputs remain in `.local/`.

## Connect to an existing Accelerator

[Install](README.md#install) and start `unity-accelerator-webdav`
with `-accelerator-host`, `-accelerator-port` and a dedicated `-namespace`.
See `unity-accelerator-webdav -help` for defaults. The daemon accepts
GET, HEAD and PUT with a known Content-Length. The full escaped path is the key.
[Disable directory creation](https://github.com/mozilla/sccache/blob/v0.21.0/docs/Webdav.md)
so sccache skips PROPFIND and MKCOL.

For a shared test host, bind `-listen-ip` to its private IPv4 address
and restrict inbound TCP 19090 to the test agents. Wildcards and public
addresses are rejected. The HTTP listener is plaintext. Keep the backend
on loopback. Use a separate namespace for every unrelated experiment.

## Operating limits

- **Trust boundary.** Only share compiler objects among trusted builders.
  For authenticated local access, supply the same secret through
  `ACCELERATOR_WEBDAV_TOKEN` on the adapter and `SCCACHE_WEBDAV_TOKEN`
  on the client. Without it, any local process can read or write the cache.
  The token also protects `/-/stats`. The TCP hop to Accelerator is plaintext
  and unauthenticated. Use a private trusted network or a protected tunnel.
- **Concurrency.** `-concurrency` sets the pool size. Each socket serves one
  operation at a time. At most four times the pool size can be active or
  waiting. Excess requests get 503. Each operation has a deadline. A stale
  connection can trigger one fresh read before response headers go out.
  Writes are never replayed automatically.
- **Memory.** PUT and GET stream in chunks. HEAD uses a metadata request.
  Set `-max-object-bytes` to cap transfers. Zero disables the cap. Each
  Protobuf frame is limited to 1 MiB. The adapter validates chunk offsets
  and CRC32, then checks the write acknowledgement before returning 201.
- **Monitoring.** GET `/-/stats` returns cumulative operation and byte counts,
  connections opened and reused, errors, rejections and current requests.
  These include startup probes. `LatencyBuckets` counts admitted requests
  in disjoint intervals up to each inclusive `LatencyUpperMS` bound, with
  one final overflow bucket. Subtract snapshots for a test interval.
  Use sccache's multi-level stats for compiler
  hit rates. Missing keys return 404, backend failures 502 and expired
  operations 504. A late stream failure closes the response early.
- **Rollout.** Check shared capacity and eviction pressure, interrupted builds,
  and remote latency on a restricted pilot before replacing an existing
  backend. Revert by restoring the previous sccache settings and starting
  a fresh daemon.

## Replay a Unity IL2CPP workload

Build a macOS Apple Silicon player with the IL2CPP scripting backend in
your Unity project. Use the Unity Hub editor version listed in
`ProjectSettings/ProjectVersion.txt`. The replay expects generated C++ files
under `Library/Bee/artifacts/MacStandalonePlayerBuildProgram/il2cppOutput/cpp`.
On a fresh checkout, allow time for code generation and any Burst compilation
passes. Only the generated C++ files and matching editor headers are used.

From the adapter repository, point `UNITY_PROJECT` at the folder containing
`Assets` and `ProjectSettings`.

```sh
export UNITY_PROJECT=/absolute/path/to/UnityProject
WORKLOAD_SAMPLE=128 WORKLOAD_JOBS=8 mise run workload
```

The [workload task](workload_test.go) samples generated files by size and
compiles them with Apple clang++ for macOS arm64 using the matching Unity
headers. It uses a fixed set of IL2CPP flags, `-O3` and debug symbols.
The replay reads headers directly and does not need Bee's precompiled headers.
Set `WORKLOAD_SAMPLE` to a positive file count and `WORKLOAD_JOBS` to 1–32
parallel compilers. The defaults are 128 files and eight workers.

The task reads the project and writes objects to a temporary directory.
It starts a local Accelerator and two isolated sccache daemons. The cold
pass compiles the sample and waits for uploads. The second pass must
restore byte-identical objects from WebDAV with an empty disk cache and
zero compilations. The timings exclude Unity import, linking and packaging.

## Shared Accelerator host

Use `unity-accelerator-webdav` from the matching [Linux release](README.md#install)
or build it with `mise run build-linux`. Install the executable as
`/opt/unity-accelerator-webdav/unity-accelerator-webdav` (root, 0755).
Copy the [environment file](deploy/unity-accelerator-webdav.cfg.example) to
`/var/lib/unity-accelerator-webdav/unity-accelerator-webdav.cfg` (root, 0600)
and set `LISTEN_IP` to the host's private IPv4 address. Install the
[systemd unit](deploy/unity-accelerator-webdav.service) in `/etc/systemd/system`,
run `systemctl daemon-reload` and `systemctl enable --now unity-accelerator-webdav`.
After editing the configuration, run `systemctl restart unity-accelerator-webdav`.
View logs with `journalctl -u unity-accelerator-webdav`. Reinstall on replacement hosts.

The example uses loopback port 10080 for Accelerator and the namespace
`sccache`. Choose a dedicated namespace for each group of trusted builders.
Restrict TCP 19090 to those builders. Check `/-/stats` from a client and
verify the configured namespace. Monitor free space because compiler
objects share storage with Unity assets.

To retire the adapter, switch clients back to their previous cache settings
and let active builds finish. Run `systemctl disable --now unity-accelerator-webdav`
and remove the firewall rule for the listener. If you need to remove cached
objects, confirm the namespace before using Accelerator's
`cache delete-namespace` command. It permanently deletes every entry in
that namespace. Agent disk caches are separate.
