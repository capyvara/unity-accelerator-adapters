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

Choose one method. Each installs both commands. Linux amd64, Linux arm64 and
macOS Apple Silicon are supported. Install sccache or Git LFS separately
for the adapter you want to use.

### mise

Use the [Packslip backend](https://mise.jdx.dev/dev-tools/backends/packslip.html)
to pin a release in your project.

```sh
mise use 'packslip:github.com/capyvara/unity-accelerator-adapters@0.1.0'
mise exec -- unity-accelerator-webdav -help
mise exec -- git-lfs-accelerator -help
```

To require the exact signing workflow, use this entry in `mise.toml` and run
`mise install`.

```toml
[tools."packslip:github.com/capyvara/unity-accelerator-adapters"]
version = "0.1.0"
workflow = "release.yml@refs/heads/main"
```

### Standalone Packslip

With the [Packslip CLI](https://github.com/jdx/packslip) installed, run
the following to verify and install the release for your user account.

```sh
packslip install github.com/capyvara/unity-accelerator-adapters --user --version 0.1.0
```

### Manual download

From [GitHub Releases](https://github.com/capyvara/unity-accelerator-adapters/releases),
download the archive for your platform and `checksums.txt`. For example,
on Linux amd64, run these commands in the download directory.

```sh
archive=unity-accelerator-adapters-0.1.0-linux-amd64.tar.gz
grep -F "  $archive" checksums.txt | sha256sum -c -
tar -xzf "$archive" git-lfs-accelerator unity-accelerator-webdav
install -d "$HOME/.local/bin"
install -m 0755 git-lfs-accelerator unity-accelerator-webdav "$HOME/.local/bin/"
```

On macOS, use the `darwin-arm64` archive and `shasum -a 256 -c -`. Add
`$HOME/.local/bin` to your PATH. To verify the publisher as well as the file
digest, download `packslip.sigstore.json` from the same release and run
the following with `archive` set to the downloaded filename.

```sh
packslip verify packslip.sigstore.json --artifact "$archive" \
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

Run `mise run package 0.1.0` with Python 3 to build local archives and
`.local/dist/checksums.txt`. To publish a new version, run the
[Release workflow](.github/workflows/release.yml) from `main` with an unused
stable version such as `0.1.1`. The workflow runs the tests, builds all
three archives, signs the Packslip manifest using GitHub Actions OIDC and
verifies it against the archives before creating the tag and GitHub Release.

## License

[MIT](LICENSE). Unity Accelerator, Git LFS and sccache are distributed separately.
