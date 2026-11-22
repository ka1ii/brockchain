# Brockchain

A learning blockchain built in Go. Stage 1 defines the protocol; stage 2 implements offline wallets, canonical genesis/transfer encoding, and deterministic account state. Stage 3 adds offline block assembly, mining, validation, rewards, and replay. Stage 4 adds competing branches, most-work fork choice, pending-transaction recovery, and disk snapshots.

## Run the stage-two demo

Install Go 1.22 or later, then from this folder:

```sh
go test ./...
go run ./cmd/brockchain demo
```

The demo creates temporary in-memory wallets, funds Alice with 100 units in a demo genesis, signs a 3-unit transfer to Bob, applies it, and rejects a replay. Expected balances are Alice 97 and Bob 3; Alice's next nonce becomes 1. This exercises state transitions directly: no block is mined, no network is contacted, and no wallet files are created.

## Mine and replay a block

```sh
go run ./cmd/brockchain mine-demo
```

The demo signs a transfer from Alice to Bob, assembles it into a candidate, and searches for a valid mining nonce. Confirmed balances change when the chain validates and accepts the block. It then rebuilds the chain from genesis and the encoded block. Expected balances are Alice 97, Bob 3, and the miner 50.

The mining demo uses a single in-memory chain. The fork demo below exercises branch selection and disk persistence.

## Reorganize branches and restore from disk

```sh
go run ./cmd/brockchain fork-demo
```

The demo creates two valid blocks extending genesis. Alice sends Bob 3 units on branch A and 5 units on branch B, both with nonce zero. It accepts A first, retains A when B has equal work, then extends B. The store switches to B, yielding Alice 95 and Bob 5. The conflicting transfer from A is excluded from the pending pool.

It writes a snapshot after every accepted change and reopens the snapshot to verify the same active tip, balances, and all three blocks. The demo uses a temporary directory that is removed on exit.

The `chain.Store` API supports longer-lived use through `Open(path, genesis)`. The containing directory must exist. `Submit` admits signed pending transactions, `CandidateAt` assembles on a known parent, and `Add` validates and retains a block. `Status`, `Account`, `Block`, and `Pending` expose copies or values for inspection. `NewStore` provides the same behavior in memory.

Blocks are indexed by header hash and parent. Chainwork uses arbitrary-precision integers and the parent branch's target. Equal-work arrivals retain the current tip. When another branch wins, account and difficulty state are reconstructed from that branch, and executable displaced transactions return to the pending pool. Confirmed and conflicting transactions are removed.

Snapshots contain canonical genesis and block bytes as hex, parent-first arrival order, the selected tip, and pending transfers. Loading revalidates all stored blocks, recomputes fork choice, and checks the saved tip. Corrupt history and invalid pending records return errors.

Persistence uses a synced temporary file and atomic rename in the same directory before committing the in-memory change. A store serializes its operations within one process. Each snapshot path requires a single owner process. Whole-history snapshots and replay favor readability for a small learning chain, with storage and recovery costs increasing as history grows. There is no directory fsync or multi-process locking in this version.

## Run two nodes with configured peers

Stage 5 adds persistent HTTP nodes, peer checks, transaction and block propagation, and independently validated synchronization. A peer is online when its most recent status probe succeeds and its protocol version and chain ID match. Each node polls its configured peers immediately and every five seconds, with three-second request timeouts and at most four simultaneous probes. New blocks and transactions are also announced between polls. Status probes trigger validated block synchronization and pending-pool reconciliation.

For a local demonstration, export the public test genesis into a binary file.

```sh
mkdir -p .local
python3 - <<'PYGENESIS'
import json
from pathlib import Path
vectors = json.loads(Path("testdata/protocol-v1.json").read_text())
Path(".local/genesis.bin").write_bytes(
    bytes.fromhex(vectors["genesis"]["funded"]["configuration_hex"])
)
PYGENESIS
```

This genesis uses published test keys. Use the same genesis file for both nodes. Run these commands in separate terminals, with a separate data directory for each node.

```sh
go run ./cmd/brockchain node start \
  --genesis .local/genesis.bin --data .local/node-a \
  --listen 127.0.0.1:8080 --peer http://127.0.0.1:8081
```

```sh
go run ./cmd/brockchain node start \
  --genesis .local/genesis.bin --data .local/node-b \
  --listen 127.0.0.1:8081 --peer http://127.0.0.1:8080
```

Inspect the local chain status and peer probes from a third terminal.

```sh
curl http://127.0.0.1:8080/v1/status
curl http://127.0.0.1:8080/v1/peers
```

Status includes version, chain ID, active height, tip, chainwork as a decimal string, target, and authority-update sequence. Peer inspection includes configured URL, online status, last successful probe time, last error, and the last accepted status response. An offline peer can retain an older response, with its online flag set to false.

Repeat `--peer` to configure more peers, up to 64. Configure each direction explicitly. Peers must be HTTP(S) origins, such as `http://127.0.0.1:8081`. Status responses are limited to 16 KiB, redirects are rejected, and incoming HTTP requests have header and time limits.

Ctrl+C shuts down the server and polling. Restarting the same command restores its snapshot from the persistent data directory. The default listener is loopback, suitable for local processes. Connecting friends across machines requires a reachable listener and configured peer addresses, such as addresses on a shared VPN.

Peer status is an untrusted advertisement. Nodes request blocks by hash, validate ancestry, signatures, execution, and proof of work, and compute chainwork locally before switching history. Sync processes at most 1,000 blocks per batch and continues from the validated prefix. Missing-parent announcements schedule ancestor fetching. Automatic peer discovery remains deferred.

## Enable mining on a running node

Restart both node processes after updating the code. Create a wallet to receive mining rewards once.

```sh
go run ./cmd/brockchain wallet create --file .local/miner.wallet.json
```

Restart node B with its reward address. Keep node A running with its earlier command.

```sh
go run ./cmd/brockchain node start \
  --genesis .local/genesis.bin --data .local/node-b \
  --listen 127.0.0.1:8081 --peer http://127.0.0.1:8080 \
  --miner "$(go run ./cmd/brockchain wallet address --file .local/miner.wallet.json)" \
  --mine-interval 3s
```

Mining is enabled by `--miner`. Each accepted block creates the fixed 50-unit reward. The default three-second interval is a local pause before each candidate search, chosen to keep the demo chain manageable. It is configurable down to zero and does not impose a consensus block interval. Hash searching itself runs until success, cancellation, or nonce exhaustion. A changed tip cancels stale searches, and accepted blocks are announced to peers.

Both nodes' heights should now increase. Use `--miner` on both processes to let them compete.

## Send a payment through the network

After A has received B's reward blocks, create a recipient wallet and obtain the sender's current nonce.

```sh
RECIPIENT="$(go run ./cmd/brockchain wallet create --file .local/recipient.wallet.json)"
MINER_ADDRESS="$(go run ./cmd/brockchain wallet address --file .local/miner.wallet.json)"
CHAIN_ID="$(curl -fsS http://127.0.0.1:8080/v1/status | python3 -c 'import json,sys; print(json.load(sys.stdin)["chain_id"])')"
NONCE="$(curl -fsS "http://127.0.0.1:8080/v1/accounts/$MINER_ADDRESS" | python3 -c 'import json,sys; print(json.load(sys.stdin)["next_nonce"])')"

go run ./cmd/brockchain transfer \
  --wallet .local/miner.wallet.json --chain "$CHAIN_ID" \
  --to "$RECIPIENT" --amount 3 --nonce "$NONCE" \
  --memo "Hello from node A" --node http://127.0.0.1:8080

curl "http://127.0.0.1:8080/v1/accounts/$RECIPIENT"
curl "http://127.0.0.1:8081/v1/accounts/$RECIPIENT"
```

The CLI signs locally and submits to A. A validates and relays the transfer, B mines it, and A independently validates the block. Account responses contain decimal-string balances and next nonces. A successful submission means pending acceptance; inspect account state after a block is accepted to see the transfer's effect.

A fresh node can join with a new data directory and an existing node as its peer. It downloads and validates historical blocks from genesis, then follows new announcements. This version uses full historical execution. Browser WASM execution, state snapshots, and light-client synchronization remain future work.

## Log levels

Node events use Go's structured `log/slog` logger. Logs include timestamps, severity, and the configured node address, and are written to stderr. The default minimum level is `info`, with `console` formatting through `tint`.

Console output uses short timestamps, aligned severity labels (`DBG`, `INF`, `WRN`, `ERR`), rounded durations, and abbreviated hex identifiers. Terminal output includes colors. Redirection disables colors automatically, and `NO_COLOR=1` or `TERM=dumb` also disables them.

Use `--log-format text` for the original key-value format or `--log-format json` for JSON records. Both preserve full identifiers and exact duration values. Format and level are independent, so `--log-format json --log-level debug` enables detailed structured logging.

Append `--log-level debug` to your existing `node start` command for detailed tracing. Accepted levels are `debug`, `info`, `warn`, and `error`, with case-insensitive parsing.

| Level | Events |
| --- | --- |
| DEBUG | Peer probes, HTTP requests, relays, duplicate suppression, block fetches, candidate assembly, and canceled stale mining |
| INFO | Chain loading, node startup/shutdown, peer connections, accepted transactions, chain advancement/reorganization, mining results, and sync progress |
| WARN | Peer failures, synchronization failures, rejected inputs, and a full relay queue |
| ERROR | Persistence failures, fatal mining failures, server errors, and command failures |

Each level includes events of greater severity. For example, `warn` includes warnings and errors. Repeated healthy probes are debug events, and unchanged peer failures avoid repeating warnings on every poll. Structured fields include transaction/block hashes, heights, chainwork, pending counts, peer addresses, durations, and errors. Transaction memo contents and private keys are excluded.

An illustrative entry is:

```text
11:17:06.766 INF block mined node=127.0.0.1:8081 height=30 block=00006d5e3346…2dbd8f nonce=11653 transactions=0 duration=8.1ms
```

Logs preserve stdout for CLI results such as wallet addresses and signed-transaction JSON. Restart running node processes after updating the code to use the new logging options.

## HTTP endpoints

| Endpoint | Purpose |
| --- | --- |
| `GET /v1/status` | Local validated chain status |
| `GET /v1/peers` | Configured peers and their last advertised status |
| `GET /v1/accounts/{address}` | Active balance and next nonce |
| `POST /v1/transactions` | Submit or relay `{"transaction":"<canonical hex>"}` |
| `POST /v1/blocks` | Submit or relay `{"block":"<canonical hex>"}` |
| `POST /v1/target-updates` | Submit `{"update":"<signed authority update hex>"}` |
| `GET /v1/blocks/{hash}` | Fetch a known block |
| `GET /v1/chain?tip={hash}&start={height}&limit={count}` | Up to 128 hashes in a specific branch |
| `GET /v1/pending?offset={offset}` | Up to 128 pending transfers, next offset, and any pending target update |

Submissions return 202 for new acceptance, 200 for duplicates, 400 for invalid inputs, 409 for missing parents or stale target updates, 413 for oversized bodies, and 500 for snapshot write failures. Incoming bodies and block responses are bounded to 1 MiB. Broadcasts use a bounded queue, and periodic reconciliation recovers announcements missed while peers were offline.

Pending authority updates are verified against the genesis authority key and current parent, relayed, and saved in snapshots. Miners include an accepted update in a candidate. The carrying block uses the old target; its children use the new target. A tip change clears a pending update tied to the previous parent.

## Create wallets

```sh
go run ./cmd/brockchain wallet create --file alice.wallet.json
go run ./cmd/brockchain wallet create --file bob.wallet.json
go run ./cmd/brockchain wallet address --file alice.wallet.json
```

Creation prints the public address. Wallet files contain an **unencrypted private seed**, are created with owner-only permissions on Unix, and cannot be overwritten by the create command. Keep them private. These are learning wallets; OS permissions are not encryption or a backup mechanism.

## Sign an offline transfer

Use the chain ID from your shared genesis configuration and the recipient's public address:

```sh
go run ./cmd/brockchain transfer \
  --wallet alice.wallet.json \
  --chain <64-hex-character-chain-id> \
  --to <64-hex-character-bob-address> \
  --amount 3 --nonce 0 --memo "Thanks for lunch!"
```

The command returns JSON with the canonical signed transaction hex and transaction ID. Add `--node http://127.0.0.1:8080` to submit it; omission keeps signing offline. The nonce must match the sender's next account nonce when executed; an offline wallet cannot check current balances or nonces. A deployed genesis file and network are not created yet.

## Packages and specification

Executable entry points live in `cmd/`; implementation packages live in `internal/`, which prevents external projects from importing them.

- `internal/protocol`: canonical genesis, transfer, block, and target-update formats, hashes, and signature verification.
- `internal/chain`: candidate assembly, nonce search, block validation, reward issuance, replay, branch tracking, fork choice, pending transactions, and snapshot persistence.
- `internal/wallet`: random Ed25519 keys, wallet save/load, and signed transfer construction.
- `internal/state`: balances and next nonces, genesis initialization, independent state copies, and validation-before-mutation transfer execution. State is in memory and not concurrency-safe; a future node must serialize access.
- `internal/peer`: configured peer polling, network-identity checks, and HTTP inspection endpoints.
- `cmd/brockchain`: wallet commands, offline demos, and the persistent node service.
- [protocol.md](protocol.md): byte formats, cryptography, and genesis identity.
- [NODE_DESIGN.md](NODE_DESIGN.md): execution and consensus design.
- [ROADMAP.md](ROADMAP.md): completed and upcoming stages.
- [testdata/README.md](testdata/README.md): language-independent fixtures and Python reference verification.

Go tests consume the committed genesis/transfer fixtures independently of the Python reference tool. Chain tests consume the block and authority-update fixtures, and exercise atomic validation, next-block target activation, and replay. Rejection tests cover wrong signatures/chain IDs/nonces, replay, overspending, self-transfers, zero amounts, malformed memos, and overflow; failed execution must leave state unchanged.

Stage-four tests exercise equal-work ties, shorter higher-work branches, restoration of difficulty and rewards, pending-transaction recovery, side-branch retention across restart, snapshot corruption, and failed-write atomicity. Stage-five tests exercise cross-node payments, fresh-node sync, missing ancestors, partition recovery, authority updates, duplicate suppression, bounded sync batches, oversized messages, and miner cancellation.
