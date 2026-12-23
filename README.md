# Unity Accelerator WebDAV adapter for sccache

Use an agent-local Go process to store sccache compiler objects in Unity
Accelerator. The adapter defaults to IPv4 loopback. It talks directly to
Accelerator over TCP using Protobuf. The tested versions are sccache 0.21.0
and Accelerator 1.6.19+g101b198b.

## Set up on macOS

Install mise and the Xcode command line tools, including clang++ and Python 3.
Unity's macOS executable requires Rosetta on Apple Silicon.

```sh
mise trust
mise install
mise run setup-macos
mise run verify
mise run integration
```

[setup-macos](.mise/tasks/setup-macos) extracts the executable, license and
notices from the pinned [Unity release](https://docs.unity.com/en-us/engine/6000.7/manual/assets-and-media/importing-caching-assets/accelerator-install/download)
into `.local/accelerator-1.6.19/`. It checks the disk image and executable
digests and verifies Unity's signature. It installs no system service.
To supply your own copy instead, set `ACCELERATOR_BIN` to the absolute
executable path and skip setup.

[Integration tests](integration_test.go) start a disposable local server.
They compare transfers against Unity's CLI around the 60 KiB chunk boundary,
check concurrent requests and a 65 MiB stream, and compile a C++ file twice.
The second daemon must restore the original object without recompiling.
A separate outage test drops the Accelerator connection and verifies that
a subsequent compile request hits the disk cache.
Run in a normal terminal if sandbox restrictions break Unity's macOS metrics
collector. No AWS credentials are needed.

## Use the adapter

For a local trial, start `mise run accelerator` and `mise run serve` in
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

For an existing server, run `mise run build` and start `.local/adapter`
with `-accelerator-host`, `-accelerator-port` and a dedicated `-namespace`.
See `.local/adapter -help` for defaults. The daemon accepts GET, HEAD and
PUT with a known Content-Length. The full escaped path is the key.
[Disable directory creation](https://github.com/mozilla/sccache/blob/v0.21.0/docs/Webdav.md)
so sccache skips PROPFIND and MKCOL.

Stop the adapter first with Ctrl-C or SIGTERM. It allows 15 seconds to
drain requests. Ctrl-C stops the trial Accelerator and discards its cache.
After all tasks stop, remove only the trial files you no longer need under
`.local/`. This directory may also hold build outputs.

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
  one final overflow bucket. For the configured `Namespace`, `PutSizeBuckets`
  and `PutBytesByBucket` count successful uploads and their bytes using
  inclusive `PutSizeUpperBytes` bounds plus overflow. `MaxPutBytes` is the
  largest successful upload since startup. Rewrites count again. These
  counters measure traffic and cannot show current disk occupancy.
  Subtract snapshots for a test interval. Use sccache's multi-level stats for compiler
  hit rates. Missing keys return 404, backend failures 502 and expired
  operations 504. A late stream failure closes the response early.
- **Rollout.** Check shared capacity and eviction pressure, interrupted builds,
  and remote latency on a restricted pilot before replacing an existing
  backend. Revert by restoring the previous sccache settings and starting
  a fresh daemon.

## Development

Run `mise run generate` after changing the minimal [cache](internal/wire/cache.proto)
or [RPC](internal/wire/rpc.proto) schemas. The Go bindings are included.
`mise run verify` checks formatting, runs go vet and race-tests the Go packages.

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

Build with `mise run build-linux` and install `.local/adapter-linux-amd64` as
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
