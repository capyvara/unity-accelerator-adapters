# Unity Accelerator WebDAV prototype for sccache

This Go adapter lets sccache 0.21.0 store compiler objects in Unity Accelerator
1.6.19. It uses HTTP on loopback and speaks Protobuf directly over TCP to
Accelerator. The Unity CLI serves as a separate check during integration tests.

## Run the proof on macOS

You need mise, the Xcode command line tools (including clang++ and Python 3),
and Rosetta on Apple Silicon for Unity's x86-64 binary. Run from this directory.

```sh
mise trust
mise install
mise run setup-macos
mise run test
mise run integration
```

[setup-macos](.mise/tasks/setup-macos) downloads the pinned
[Unity release](https://docs.unity.com/en-us/engine/6000.7/manual/assets-and-media/importing-caching-assets/accelerator-install/download)
and extracts the executable, license and notices into `.local/accelerator-1.6.19/`.
It verifies the disk image and executable checksums and Unity's code signature.
It installs no system service. If you already have this release, skip setup and
set `ACCELERATOR_BIN` to the absolute path of the executable.

The [integration test](integration_test.go) starts a disposable Accelerator on
loopback. It verifies the server version and compares binary transfers with the
Unity CLI in both directions, including values around the 60 KiB chunk boundary.

It then compiles a C++ file twice with the same compiler, options and remote
prefix. Each run gets a separate adapter process, sccache daemon and empty disk
cache. The test waits for the first WebDAV write, removes the output file and
compares the restored object byte for byte.

| Run | Disk misses | WebDAV writes | WebDAV hits | Compilations |
| --- | ---: | ---: | ---: | ---: |
| Cold | 1 | 1 | 0 | 1 |
| Restore | 1 | 0 | 1 | 0 |

The test stops its processes and removes its temporary cache on exit.
If the macOS metrics collector fails under a restricted sandbox, run the
integration task in a normal terminal. The test requires no AWS credentials.

## Try the adapter manually

Run `mise run accelerator` in one terminal and `mise run serve` in another.
Both commands stay in the foreground. Test a round trip in a third terminal.

```sh
curl -fsS -T README.md http://127.0.0.1:19090/demo/readme
curl -fsS http://127.0.0.1:19090/demo/readme | cmp README.md -
```

A fresh sccache daemon can use the adapter with these settings. The integration
task sets them automatically with isolated socket paths and ports.

```sh
export SCCACHE_MULTILEVEL_CHAIN=disk,webdav
export SCCACHE_WEBDAV_ENDPOINT=http://127.0.0.1:19090
export SCCACHE_WEBDAV_DISABLE_CREATE_DIR=true
export SCCACHE_WEBDAV_KEY_PREFIX=demo/
```

Stop the adapter and server with Ctrl-C. The manual server discards its cache
on exit. The downloaded server and built adapter stay in `.local/`. After all
tasks stop, you can delete that directory to remove the local binaries and any
interrupted runs.

## Scope and development

- The default adapter uses `127.0.0.1:19090` and connects to `127.0.0.1:21080`.
  Run `mise run build` and `.local/adapter -help` for flags.
- Each escaped HTTP path, including its prefix, is a key in the
  `sccache-prototype` namespace. GET, HEAD and PUT are supported.
  Disable [WebDAV directory creation](https://github.com/mozilla/sccache/blob/v0.21.0/docs/Webdav.md).
  A missing object returns 404. Backend failures return 502.
- The prototype opens one TCP connection per operation, buffers up to four
  objects concurrently and limits each to 64 MiB. HEAD reads the full object.
  It checks each chunk's CRC32 before returning any data.
- Only use this unauthenticated adapter on a trusted local machine.
  It has no TLS or access controls. Shared cache performance remains untested.
- Run `mise run generate` after editing the minimal [cache](internal/wire/cache.proto)
  or [RPC](internal/wire/rpc.proto) schemas. The Go bindings are included.
