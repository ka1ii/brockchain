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

The first part of stage 5 adds persistent HTTP nodes and peer status checks. A peer is online when its most recent status probe succeeds and its protocol version and chain ID match. Each node polls its configured peers immediately and every five seconds, with three-second request timeouts and at most four simultaneous probes.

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

Peer status is an untrusted advertisement used for connectivity checks. Chain-ID matching checks network compatibility. Advertised height, target, and work never update the local chain. Transaction propagation, block exchange, automatic discovery, and synchronization remain upcoming stage-five work.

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

The command returns JSON with the canonical signed transaction hex and transaction ID. It does not submit, mine, or confirm it. The nonce must match the sender's next account nonce when executed; an offline wallet cannot check current balances or nonces. A deployed genesis file and network are not created yet.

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

Stage-four tests exercise equal-work ties, shorter higher-work branches, restoration of difficulty and rewards, pending-transaction recovery, side-branch retention across restart, snapshot corruption, and failed-write atomicity. Peer connectivity is implemented. Transaction and block propagation and chain synchronization remain in stage 5.
