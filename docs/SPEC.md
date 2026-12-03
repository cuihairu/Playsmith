# Fabric-1155 Specification (Playsmith)

Goal
- Define a Fabric-native protocol that mirrors ERC-1155 semantics for game assets: mint, transfer, approvals, metadata, supply, listings, and trades.
- Provide stable chaincode functions, state layout, events, and API mapping.

Identity
- Owner/operator identifiers are strings. Recommended format: `playerId` or `mspId:subject`.
- Authorization uses Fabric identities: MSP and X.509 attributes (e.g., `role=MINTER`).

State Keys (Composite)
- `bal~{id}~{owner}` -> uint64 (decimal string on the ledger)
- `meta~{id}` -> JSON `{ tokenId, uri, creator }`
- `supply~{id}` -> uint64 (decimal string)
- `op~{owner}~{operator}` -> "1" or "0"
- `ask~{id}~{seller}~{listingId}` -> JSON `{ amount, price?, priceHash?, ts }` (public listing has `price`; private listing has `priceHash` instead)
- Private Data (optional): collection `playsmithPvt`
  - `askpvt~{id}~{seller}~{listingId}` -> JSON `{ price, ts }`

Transactions (Chaincode)
- Assets
  - `Mint(id, to, uri, amount)` -> void (MINTER only)
  - `BatchMint(idsJSON, tosJSON, amountsJSON, urisJSON)` -> void
  - `Transfer(id, from, to, amount)` -> void
  - `BatchTransfer(idsJSON, from, to, amountsJSON)` -> void
  - `SetApprovalForAll(owner, operator, approved)` -> void
  - `IsApprovedForAll(owner, operator)` -> bool
  - `URI(id)` -> string
  - `TotalSupply(id)` -> uint64
  - `Exists(id)` -> bool
  - `BalanceOf(id, owner)` -> uint64
- Marketplace
  - `ListForSale(id, seller, amount, price)` -> listingId (public price)
  - `ListForSalePrivate(id, seller, amount)` -> listingId (price from transient, stored in PDC, public state stores priceHash)
  - `CancelListing(id, seller, listingId)` -> void
  - `Buy(id, seller, listingId, buyer, amount)` -> void (works for both public/private listings)

Events (JSON payloads)
- One event per transaction: Fabric's `SetEvent` keeps only the last event a transaction sets, so earlier events are never observable. Payloads below therefore carry everything a consumer needs in that single event. `operator` is the resolved invoker identity: a transaction whose client identity cannot be resolved aborts before emitting, so no event carries an empty operator.
- `TransferSingle`: `{ operator, from, to, id, value }`, plus `uri` only when the transaction created the token metadata (the standalone `URI` event this replaces would always have been dropped by the last-event-wins rule)
- `TransferBatch`: `{ operator, from, to, tos, ids, values }`, plus `uris` (parallel to `ids`) only when the batch created at least one token; `tos` is parallel to `ids` because a batch mint addresses many recipients; a plain batch transfer repeats the single recipient in every slot
- `ApprovalForAll`: `{ owner, operator, approved }`
- `AskCreated`: `{ id, seller, listingId, amount, price, priceHash }` (public listing: no `priceHash` key; private listing: `price` emitted as `0` and `priceHash` present)
- `AskCanceled`: `{ id, seller, listingId }`
- `Trade`: `{ id, seller, buyer, listingId, amount, remaining, price, priceHash }` (public listing emits real `price`, no `priceHash` key; private listing emits `price=0` and `priceHash`; `remaining` is the units still listed after the fill, so `0` means the listing was fully consumed and `>0` leaves it active with that amount)

Authorization (enforced in `chaincode/playsmith-assets/main.go`)
- MINTER: cert attribute `role=MINTER` required by `Mint` and `BatchMint`.
- Transfers: invoker must be owner or approved operator (`op~{owner}~{operator}` == "1").
- Listings: the invoker must be the seller or an approved operator, and the seller must hold at least `amount` balance; `CancelListing` applies the same seller check and also requires the listing to exist.
- Approvals: only the owner may call `SetApprovalForAll` for its own state; a third party self-authorising as operator is rejected.
- Amounts: `Buy` caps the fill at the listed amount and leaves the remainder listed; balance and supply additions reject a result that would overflow `uint64` rather than wrapping.
- Self-moves: `Transfer`/`Buy` where the source equals the destination keep the balance unchanged instead of reading it back through the write set.

Concurrency & Idempotency
- Use listingId = `TxID` by default. Optional external idempotency key can be implemented via `dedup~{extId}`.
- Keys are sharded by `(id, owner)` to minimize MVCC conflicts.

API Mapping (Gateway)
- REST (request bodies use the gateway's JSON field names, `tokenId` etc.; `GET /api/v1/assets/{id}/balance/{owner}` works after the route-parser fix)
  - POST `/api/v1/assets/mint` `{ tokenId, to, uri, amount }`
  - POST `/api/v1/assets/batchMint` `{ ids, tos, amounts, uris }`
  - POST `/api/v1/assets/transfer` `{ tokenId, from, to, amount }`
  - POST `/api/v1/assets/batchTransfer` `{ ids, from, to, amounts }`
  - POST `/api/v1/assets/approveAll` `{ owner, operator, approved }`
  - GET  `/api/v1/assets/{id}/balance/{owner}` (see the dead-route note above)
  - GET  `/api/v1/assets/{id}/uri`
  - GET  `/api/v1/assets/{id}/exists`
  - GET  `/api/v1/assets/{id}/totalSupply`
  - POST `/api/v1/market/list` `{ tokenId, seller, amount, price }`
  - POST `/api/v1/market/list-private` `{ tokenId, seller, amount, price }` (price sent via transient)
  - POST `/api/v1/market/cancel` `{ tokenId, seller, listingId }` (body struct uses lowercase json tags)
  - POST `/api/v1/market/buy` `{ tokenId, seller, listingId, buyer, amount }`
- gRPC: implemented (`internal/gateway` + `proto/playsmith/v1/gateway.proto`); requires `Authorization: Bearer <JWT>` metadata, issuer `playsmith`, audience `game-server`, HS256; mirrors the REST surface.
- JWT: platform-hosted model uses `internal/auth` (HS256, `JWT_SECRET` ≥32B); `POST /api/v1/auth/token` issues with `X-Issue-Secret`; REST middleware requires bearer when `JWT_SECRET` set. Every authenticated call must carry non-empty `mspId`/`role` claims, and `Mint`/`BatchMint` additionally require `role=MINTER` (gateway-level per-operation authorization, `internal/auth/authorize.go`).

Private Data Option
- Enable collection `playsmithPvt` across trading orgs. Client sends `price` in transient map:
  - Key: `price` -> bytes (string or uint64 encoded)
  - Chaincode computes `priceHash=sha256(price)` and publishes it in public state/events.

Endorsement Policy
- Default: `AND('Org1.peer','Org2.peer')`. Use State-Based Endorsement (SBE) for asset-level hardening if needed.

Errors (actual behavior)
- Chaincode returns plain error strings (`invalid args`, `insufficient balance`, `listing not found`, `length mismatch`, `missing transient price`).
- The current API Gateway maps every upstream error to HTTP 500 with `{"error": ...}`; the 400/404 mapping below is the spec target, not implemented.
- Spec target: 400-range invalid args / insufficient balance / not approved; 404 listing not found; 500 state errors.

Compatibility Notes
- Keep event names/fields aligned with ERC-1155 to ease indexer/frontend reuse.
- No gas; apply rate limiting/quotas at API layer.

Versioning
- Contract name: `playsmith-assets`, version v0.1.0.
