# Unity Accelerator Adapters

Use Unity Accelerator to share compiler outputs and Git LFS downloads across
trusted machines. Each adapter runs independently and connects directly to
Accelerator over TCP using the same [Go client](internal/accelerator).

| Adapter | Command | What it caches |
| --- | --- | --- |
| [WebDAV for sccache](WEBDAV.md) | `unity-accelerator-webdav` | Compiler objects served over HTTP with GET, HEAD and PUT |
| [Git LFS checkout filter](LFS.md) | `git-lfs-accelerator` | Eligible signed GitHub downloads during Git LFS checkout |

Use separate Accelerator namespaces for compiler objects and LFS content.
The native connection uses plaintext without authentication. Restrict access
to trusted machines. Namespaces separate keys but do not enforce permissions.

## Install

The adapters are versioned separately. Install either or both on Linux amd64,
Linux arm64 or macOS Apple Silicon. Install sccache or Git LFS separately.

### mise

Run the [mise Packslip](https://mise.jdx.dev/dev-tools/backends/packslip.html)
command for the adapter you want.

```sh
# WebDAV for sccache
mise use 'packslip:github.com/capyvara/unity-accelerator-adapters/webdav@0.1.0'
mise exec -- unity-accelerator-webdav -help

# Git LFS checkout filter
mise use 'packslip:github.com/capyvara/unity-accelerator-adapters/lfs@0.1.0'
mise exec -- git-lfs-accelerator -help
```

To pin the signing workflow, keep the relevant entries in `mise.toml` and run
`mise install`.

```toml
[tools."packslip:github.com/capyvara/unity-accelerator-adapters/webdav"]
version = "0.1.0"
workflow = "release.yml@refs/heads/main"

[tools."packslip:github.com/capyvara/unity-accelerator-adapters/lfs"]
version = "0.1.0"
workflow = "release.yml@refs/heads/main"
```

### Standalone Packslip

With the [Packslip CLI](https://github.com/jdx/packslip) installed, choose
the command for your adapter.

```sh
packslip install github.com/capyvara/unity-accelerator-adapters/webdav --user --version 0.1.0
packslip install github.com/capyvara/unity-accelerator-adapters/lfs --user --version 0.1.0
```

### Manual download

Download the archive for your platform and `checksums.txt` from the same
release. Use a separate directory for each adapter.

| Release | Executable | Signed manifest |
| --- | --- | --- |
| [WebDAV v0.1.0](https://github.com/capyvara/unity-accelerator-adapters/releases/tag/webdav-v0.1.0) | `unity-accelerator-webdav` | `packslip.webdav.sigstore.json` |
| [Git LFS v0.1.0](https://github.com/capyvara/unity-accelerator-adapters/releases/tag/lfs-v0.1.0) | `git-lfs-accelerator` | `packslip.lfs.sigstore.json` |

For example, to install WebDAV on Linux amd64, run these commands in the
download directory. For Git LFS, set `binary=git-lfs-accelerator` instead.

```sh
set -e
binary=unity-accelerator-webdav
archive="$binary-0.1.0-linux-amd64.tar.gz"
grep -F "  $archive" checksums.txt | sha256sum -c -
tar -xzf "$archive" "$binary"
install -d "$HOME/.local/bin"
install -m 0755 "$binary" "$HOME/.local/bin/"
```

On macOS, use the `darwin-arm64` archive and `shasum -a 256 -c -`. Add
`$HOME/.local/bin` to your PATH. To verify the publisher before extraction,
download the corresponding signed manifest. For example, for WebDAV use
the following with `archive` set to the downloaded filename.

```sh
packslip verify packslip.webdav.sigstore.json --artifact "$archive" \
  --identity https://github.com/capyvara/unity-accelerator-adapters/.github/workflows/release.yml@refs/heads/main \
  --issuer https://token.actions.githubusercontent.com
```

## Build

With Go 1.26 installed, run these commands from the repository root.

```sh
go build -o .local/ ./cmd/...
.local/unity-accelerator-webdav -help
.local/git-lfs-accelerator -help
```

Or use [mise](https://mise.jdx.dev/) to install the pinned tools and build
both commands. The generated Protocol Buffers bindings are included.

```sh
mise trust
mise install
mise run build
```

For Linux amd64 and arm64, run `mise run build-linux`. For Apple Silicon,
run `mise run build-macos`. These tasks append the OS and architecture to
each binary name in `.local/`.

## Set up on macOS

For the integration suite, install Git LFS and the Xcode command line tools,
including clang++ and Python 3. Unity's macOS executable requires Rosetta on
Apple Silicon. Run these checks after installing the mise tools.

```sh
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

The [integration suite](integration_test.go) starts a disposable Accelerator
and checks transfers against Unity's CLI around the 60 KiB chunk boundary.
It exercises concurrent HTTP requests and a 65 MiB stream, restores a C++
object through sccache without recompiling and verifies disk fallback during
an outage. The [Git LFS tests](lfs_integration_test.go) use a local HTTP
fixture and synthetic credentials. No cloud account is required.

Run in a normal terminal if sandbox restrictions break Unity's macOS metrics
collector. For a manual trial, `mise run accelerator` starts the local server
on `127.0.0.1:21080`. Ctrl-C stops it and discards its cache.

## Development

Run `mise run generate` after changing the minimal [cache](internal/wire/cache.proto)
or [RPC](internal/wire/rpc.proto) schemas.
`mise run verify` checks formatting, runs `go vet` and tests the Go packages
with the race detector enabled.

## Releases

Run `mise run package webdav 0.1.0` or `mise run package lfs 0.1.0` with
Python 3 to build three archives and `checksums.txt` under
`.local/dist/<adapter>/<version>/`.

To publish, run the [Release workflow](.github/workflows/release.yml) from
`main`. Select `webdav` or `lfs` and enter an unused stable version for that
adapter. The workflow tests both adapters, packages the selected one, signs
its Packslip manifest using GitHub Actions OIDC and verifies all three
archives. Each run creates one release tagged `webdav-vX.Y.Z` or `lfs-vX.Y.Z`.
For shared client changes, release each affected adapter separately.

## License

[MIT](LICENSE). Unity Accelerator, Git LFS and sccache are distributed separately.
