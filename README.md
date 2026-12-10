# Silk Nodes cosmprund · Epix prune4

This fork of [01builders/cosmprund](https://github.com/01builders/cosmprund/tree/8f6e42af6cbfc9edb858ec92400a72ddaec8d5f6) adds SDK CommitInfo cleanup and opt-in history pruning for Epix. The changes are on the `epix-prune4` branch. The original Go module path is retained so the tested binary can be reproduced from this checkout.

cosmprund prunes a stopped Cosmos SDK / CometBFT node down to its most recent
blocks and application state versions, so you can reclaim disk space without
state syncing.

## Before you use it

- **Stop the node** and **back up the data directory**. Pruning deletes data
  and cannot be undone.
- Check whether you need this tool at all. Recent nodes can prune themselves:
  `pruning` in `app.toml`, `min-retain-blocks` in `app.toml`, and the
  `<appd> prune` command shipped with Cosmos SDK v0.47+.

## Compatibility

| Component | Supported |
| --- | --- |
| Application state | Cosmos SDK v0.50+ (IAVL v1), including chains upgraded from v0.47 |
| Consensus data | Tendermint v0.34, CometBFT v0.37, v0.38, and v1.x with the default key layout |
| Databases | goleveldb, pebbledb (detected automatically per database); rocksdb when built with `-tags rocksdb` |

Stores written only in the legacy IAVL format (Cosmos SDK v0.47 and earlier)
are refused with a clear error; use cosmprund v1.x for those chains. On chains
upgraded from v0.47, legacy versions are removed once they fall outside the keep
window. CometBFT v1 databases using the ordered `v2` key layout are refused.

Prune4 checks the node state and retained references before deletion. A failure during pruning can leave a partially pruned database. Keep a recovery copy until the node has resumed syncing.

## Upgrade an existing Silk Nodes prune3 producer

Run this as the node owner on Linux x86-64 with glibc 2.34 or newer. The [release](https://github.com/Silk-Nodes/cosmprund/releases/tag/epix-prune4-v1) includes the tested executable, its license and dependency notices, and the [installer](scripts/install-silk-prune4.sh). The installer checks the stock publisher and binary hashes, takes the snapshot lock, and saves the previous publisher and checksum file. It leaves the existing prune3 binary in place. It does not run a prune, restart services or edit cron.

```bash
(
  set -eu
  dir=$(mktemp -d)
  trap 'rm -rf -- "$dir"' EXIT
  cd "$dir"
  curl -fLsS --retry 3 --proto '=https' --proto-redir '=https' -o prune4.tgz \
    https://github.com/Silk-Nodes/cosmprund/releases/download/epix-prune4-v1/cosmprund-epix-prune4-linux-amd64.tar.gz
  echo '8ed82b5147552f8775cb713e1e6785a2397544251693e6d969c80d8474a67a41  prune4.tgz' | sha256sum -c -
  tar -xzf prune4.tgz
  bash epix-prune4/install-silk-prune4.sh
)
```

The next scheduled snapshot uses prune4. If the publisher has local changes, the installer stops before switching binaries. Keep the existing service guard in place.

## Build the Silk Nodes version

```bash
git clone --branch epix-prune4 https://github.com/Silk-Nodes/cosmprund.git
cd cosmprund
go mod verify
make test
make prune4
./build/cosmprund-epix-prune4 --version
```

The Linux AMD64 test build uses Go 1.26.10, CGO and GCC. `make build` also builds the fork with version information from your checkout.

## Epix offline example

Run on a stopped, backed-up copy. Replace the example directory with the path to that copy. The first pass retains 100 block bodies and 100 application versions. The evidence window is independent of those two settings.

```bash
./build/cosmprund-epix-prune4 prune /path/to/copy/data \
  --blocks=100 --versions=100 --workers=1 --compact=true \
  --prune-consensus-state=false --prune-expired-extended-commits \
  --prune-expired-headers --prune-expired-consensus-history
```

Each run reads the block and time limits from consensus state. A locally verified header establishes the time cutoff. Only records older than **both** limits and below the retained blockstore base qualify. A header without a matching commit, a malformed record or an unproven expiry is preserved. The header and consensus sweeps also retain one predecessor.

The consensus sweep checks validator sets through the next two heights and parameters through the next height. It preserves the full records needed to resolve checkpoint and change references. It leaves the current state, ABCI responses and unrelated keys intact. Missing required history stops preflight. Omit `--prune-expired-consensus-history` to preserve all consensus history.

For a sparse blockstore, pass a CometBFT header JSON object from `.result.header` with `--extended-commit-anchor`. The pruner authenticates its hash against local metadata or an extended commit. The optional fallback uses locally retained headers. An unavailable time boundary can delay cleanup. Current application state and the size of signatures and validator sets can vary even with a bounded history window.

## General usage

```bash
sudo systemctl stop cosmovisor
./build/cosmprund-epix-prune4 prune ~/.gaiad/data --blocks 100 --versions 100
```

The argument is the node's `data` directory, containing `application.db`,
`blockstore.db` and `state.db`.

| Flag | Default | Description |
| --- | --- | --- |
| `-b, --blocks` | 10 | Recent blocks to keep |
| `-v, --versions` | 10 | Recent application state versions to keep |
| `--backend` | `auto` | `auto`, `goleveldb`, `pebbledb` or `rocksdb` |
| `--cosmos-sdk` | true | Prune application state; set `false` for non Cosmos SDK chains |
| `--tendermint` | true | Prune CometBFT/Tendermint blocks and state |
| `--prune-consensus-state` | true | Native CometBFT state pruning. Set to `false` for the Epix history sweeps. |
| `--prune-expired-extended-commits` | false | Revisit expired extended commits below the blockstore base. |
| `--extended-commit-anchor` | empty | Optional historical header JSON file. |
| `--optional-extended-commit-anchor` | false | Fall back to local headers if the supplied header is unavailable or fails authentication. |
| `--prune-expired-headers` | false | Revisit matched header and commit pairs. Requires the extended-commit sweep. |
| `--prune-expired-consensus-history` | false | Revisit expired validator and consensus parameter records. Requires the header sweep. |
| `--compact` | true | Compact databases afterwards to reclaim disk space |
| `--workers` | 4 | Application stores pruned concurrently |

Block pruning follows CometBFT's own rules: headers and commits still inside the
chain's evidence window are kept, while block contents are removed.

## License

[Apache-2.0](LICENSE)
