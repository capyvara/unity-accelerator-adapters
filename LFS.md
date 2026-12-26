# Git LFS checkout filter

`git-lfs-accelerator` starts one IPv4 loopback listener per eligible long-running
Git filter and runs stock Git LFS on the original stdin and stdout. The existing
Git credential helper and Batch API stay in charge of authentication. The filter
rewrites downloads from `https://github-cloud.githubusercontent.com/` within that
child process only. No shared listener or custom transfer endpoint is required.

## Build and qualify

Use the [toolchain and local server setup](README.md#set-up-on-macos) and install
Git LFS. Run from this directory.

```sh
mise run verify
mise run integration
mise run build-linux
mise run build-macos
shasum -a 256 .local/git-lfs-accelerator-*
```

The integration task uses stock Git LFS, a disposable Accelerator, a synthetic
credential helper and an HTTP fixture. Only the test executable can substitute
the object origin. It exercises cold, shared and local reads through 256 MiB,
a corrupt hit with restart, an offline backend, simultaneous writers and failed
downloads. The normal WebDAV checks run against the same disposable server.

## Invocation

Install the platform binary alongside stock Git LFS. Configure
`filter.lfs.process` in a disposable checkout to call a launcher that runs
the following command only when enabled. Supply the expected origin and
repository ID independently of the checkout.

```sh
exec "$binary" -work "$absolute_worktree" -origin "$https_git_origin" \
  -repo-id "$numeric_id" -namespace "$namespace" -accelerator "$host:10080"
```

Keep a direct stock mode independent of this binary. Unset tracing, suppress
raw filter stderr and protect local error logs in the launcher too. The binary
uses a private transient LFS storage directory with the original object directory
linked into it and blocks diagnostic file creation. Stock Git LFS continues
to populate and validate the persistent mirror. A worktree, remote list, origin
or LFS endpoint mismatch selects direct transfers. A failure to launch a
listener also selects direct transfers. A crash after the filter handshake
requires a new checkout.

Only signed GETs matching the supported path and query shape are eligible.
The path ends in a lowercase SHA-256 digest. The query must have a matching
repository ID and AWS signature fields. An unexpected shape on the selected
host fails closed. Other hosts stay direct. Never log action URLs. Treat local
processes and native cache clients as trusted. The loopback nonce, signature
shape and versioned key are routing safeguards. They do not authenticate
clients or enforce repository permissions. Native TCP is plaintext.

On a hit the relay verifies frames and SHA-256 before releasing the final byte.
A damaged stream is aborted. A retry starts from byte zero with a full HTTPS
response. On a miss the relay streams immediately, verifies an unlinked spool
and queues a best-effort PUT. Two workers share a 64-entry queue and a 1 GiB
spool limit. Large fills check for an existing same-size copy at 16 MiB.
Concurrent misses may independently download the same object. The filter
drains uploads for up to two seconds before cancellation. Two consecutive
backend errors open a 15-second circuit, followed by a single recovery probe.

The filter emits aggregate counters on stderr. Optional `-dogstatsd` sends
the same samples under `git_lfs.cache.*` to UDP 127.0.0.1:8125. Check the
local collector before relying on them. Timings are millisecond totals per
filter, with separate transfer counts by size. Never enable verbose Git or
HTTP tracing on real signed requests.
