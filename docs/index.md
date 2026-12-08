---
title: Bitcoin Exposed Keys
titleTemplate: false
pageClass: overview
aside: false
outline: false
---

<script setup>
import { withBase } from 'vitepress'
</script>

# Bitcoin Exposed Keys

Scan the active Bitcoin chain from genesis. The CLI indexes public-key evidence, related locking scripts and confirmed UTXOs in a local SQLite database.

## Install

The release installer supports **Linux x86_64**. It checks the archive's SHA-256 checksum and installs the executable and man page under `~/.local`.

<div class="install-command">

```sh
curl -fsSL https://plan-b.foundation/bitcoin-exposed-keys/install.sh | sh
```

</div>

<p><a :href="withBase('/install.sh')">View or download <code>install.sh</code></a> · <a href="https://github.com/LuganoPlanB/bitcoin-exposed-keys/releases">Release archives and checksums</a></p>

Add `~/.local/bin` to your `PATH` if needed. Set `PREFIX` on the shell to change the destination, or pass `sh -s -- v0.1.1` to choose a release. To build from source, use Go 1.24 or newer and a C compiler for CGO, then run `go build -trimpath .`.

## Scan and inspect

The scanner reads blocks from a fully synced archival Bitcoin Roots or Bitcoin Core node. It records the first evidence for each observed key and script relationship, keeps zero-balance scripts, and stores amounts as integer satoshis at the database's committed tip.

- [Scan guide](./scan.md) covers RPC setup, the first scan, and how to resume it.
- [Reference](./reference.md) covers recognized scripts, JSON commands, and balance interpretation.
- [PostgreSQL export](./postgresql.md) covers snapshots, address and txid lookups, and balance pagination.
