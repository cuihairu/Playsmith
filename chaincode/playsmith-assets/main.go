package main

import (
    "crypto/sha256"
    "encoding/hex"
    "encoding/json"
    "errors"
    "math"
    "sort"
    "strconv"
	"strings"

    "github.com/hyperledger/fabric-contract-api-go/contractapi"
)

// GameContract implements a simple 1155-like asset and marketplace
// Minimal, production should add authorization, operator approvals, and better validation.
type GameContract struct {
	contractapi.Contract
}

type Meta struct {
    TokenID   string `json:"tokenId"`
    URI       string `json:"uri"`
    Creator   string `json:"creator"`
}

// Mint mints amount of tokenID to 'to' and writes meta if first time.
func (c *GameContract) Mint(ctx contractapi.TransactionContextInterface, tokenID, to, uri string, amount uint64) error {
    if tokenID == "" || to == "" || amount == 0 {
        return errors.New("invalid args")
    }
    if err := requireMinter(ctx); err != nil {
        return err
    }
    if err := putAddBalance(ctx, tokenID, to, amount); err != nil {
        return err
    }
    metaKey, err := ctx.GetStub().CreateCompositeKey("meta", []string{tokenID})
    if err != nil {
        return err
    }
    exists, err := ctx.GetStub().GetState(metaKey)
    if err != nil {
        return err
    }
    // One event per transaction: Fabric keeps only the last SetEvent, so a
    // standalone URI event emitted before TransferSingle would never reach a
    // consumer. The metadata travels inside the surviving event instead.
    newToken := len(exists) == 0
    if newToken {
        b, _ := json.Marshal(Meta{TokenID: tokenID, URI: uri, Creator: to})
        if err := ctx.GetStub().PutState(metaKey, b); err != nil {
            return err
        }
    }
    // increase total supply
    if err := addSupply(ctx, tokenID, amount); err != nil { return err }
    operator, err := invokerIdentity(ctx)
    if err != nil { return err }
    payload := map[string]any{"operator": operator, "from": "0x0", "to": to, "id": tokenID, "value": amount}
    if newToken {
        // present only when this transaction created the token metadata
        payload["uri"] = uri
    }
    _ = emitEvent(ctx, "TransferSingle", payload)
    return nil
}

// Transfer moves amount of tokenID from -> to
func (c *GameContract) Transfer(ctx contractapi.TransactionContextInterface, tokenID, from, to string, amount uint64) error {
    if tokenID == "" || from == "" || to == "" || amount == 0 {
        return errors.New("invalid args")
    }
    if err := requireTransferAuth(ctx, from); err != nil {
        return err
    }
    // A self-transfer nets to zero. Reading and then writing the same balance
    // key would double credit it (GetState does not observe this transaction's
    // pending writes), so skip both writes and keep the balance untouched.
    if from != to {
        if err := putSubBalance(ctx, tokenID, from, amount); err != nil {
            return err
        }
        if err := putAddBalance(ctx, tokenID, to, amount); err != nil {
            return err
        }
    }
    operator, err := invokerIdentity(ctx)
    if err != nil { return err }
    _ = emitEvent(ctx, "TransferSingle", map[string]any{"operator": operator, "from": from, "to": to, "id": tokenID, "value": amount})
    return nil
}

// ListForSale creates a listing entry. Price model simplified.
func (c *GameContract) ListForSale(ctx contractapi.TransactionContextInterface, tokenID, seller string, amount uint64, price uint64) (string, error) {
	if tokenID == "" || seller == "" || amount == 0 {
		return "", errors.New("invalid args")
	}
	if err := requireTransferAuth(ctx, seller); err != nil {
		return "", err
	}
	if err := requireBalance(ctx, tokenID, seller, amount); err != nil {
		return "", err
	}
	listingID := ctx.GetStub().GetTxID()
	key, err := ctx.GetStub().CreateCompositeKey("ask", []string{tokenID, seller, listingID})
	if err != nil {
		return "", err
	}
	val, _ := json.Marshal(map[string]any{"amount": amount, "price": price, "ts": txTS(ctx)})
    if err := ctx.GetStub().PutState(key, val); err != nil {
        return "", err
    }
    _ = emitEvent(ctx, "AskCreated", map[string]any{"id": tokenID, "seller": seller, "listingId": listingID, "amount": amount, "price": price})
    return listingID, nil
}

// Buy consumes a listing and transfers amount from seller to buyer
func (c *GameContract) Buy(ctx contractapi.TransactionContextInterface, tokenID, seller, listingID, buyer string, amount uint64) error {
	if tokenID == "" || seller == "" || buyer == "" || listingID == "" || amount == 0 {
		return errors.New("invalid args")
	}
	askKey, err := ctx.GetStub().CreateCompositeKey("ask", []string{tokenID, seller, listingID})
	if err != nil {
		return err
	}
	v, err := ctx.GetStub().GetState(askKey)
	if err != nil {
		return err
	}
	if len(v) == 0 {
		return errors.New("listing not found")
	}
	var ask struct {
		Amount    uint64  `json:"amount"`
		Price     *uint64 `json:"price"`
		PriceHash string  `json:"priceHash"`
	}
	if err := json.Unmarshal(v, &ask); err != nil {
		// Backward compatibility: pre-JSON listings stored "<price>:<amount>".
		parts := strings.SplitN(string(v), ":", 2)
		if len(parts) != 2 {
			return errors.New("invalid listing state")
		}
		price, perr := strconv.ParseUint(parts[0], 10, 64)
		amt, aerr := strconv.ParseUint(parts[1], 10, 64)
		if perr != nil || aerr != nil {
			return errors.New("invalid listing state")
		}
		ask.Amount = amt
		ask.Price = &price
	}
	if amount > ask.Amount {
		return errors.New("amount exceeds listing")
	}
	if seller != buyer {
		if err := putSubBalance(ctx, tokenID, seller, amount); err != nil {
			return err
		}
		if err := putAddBalance(ctx, tokenID, buyer, amount); err != nil {
			return err
		}
	}
	if amount == ask.Amount {
		if err := ctx.GetStub().DelState(askKey); err != nil {
			return err
		}
	} else {
		// Partial fill: keep the listing alive for its remaining units so a
		// smaller request cannot consume more of it than the request asked for.
		remaining := map[string]any{"amount": ask.Amount - amount}
		if ask.Price != nil {
			remaining["price"] = *ask.Price
		} else {
			remaining["priceHash"] = ask.PriceHash
		}
		remaining["ts"] = txTS(ctx)
		rb, _ := json.Marshal(remaining)
		if err := ctx.GetStub().PutState(askKey, rb); err != nil {
			return err
		}
	}
    // remaining: units still listed after this fill; 0 when the listing is
    // fully consumed and deleted. Consumers project listing state from it.
    tradePayload := map[string]any{"id": tokenID, "seller": seller, "buyer": buyer, "listingId": listingID, "amount": amount, "remaining": ask.Amount - amount}
    if ask.Price != nil {
        // public listing: real price, no priceHash key
        tradePayload["price"] = *ask.Price
    } else {
        // private listing: keep price hidden (emit 0), publish priceHash
        tradePayload["price"] = 0
        tradePayload["priceHash"] = ask.PriceHash
    }
    _ = emitEvent(ctx, "Trade", tradePayload)
    return nil
}

// BalanceOf returns current balance for owner of tokenID
func (c *GameContract) BalanceOf(ctx contractapi.TransactionContextInterface, tokenID, owner string) (uint64, error) {
	k, err := balKey(ctx, tokenID, owner)
	if err != nil {
		return 0, err
	}
	b, err := ctx.GetStub().GetState(k)
	if err != nil {
		return 0, err
	}
	if len(b) == 0 {
		return 0, nil
	}
	v, err := strconv.ParseUint(string(b), 10, 64)
	if err != nil {
		return 0, err
	}
	return v, nil
}

// BatchMint accepts JSON arrays for ids, tos, amounts, uris.
//
// It does not loop Mint: Fabric's GetState returns the value committed before
// this transaction, so chained single mints to the same key would each read the
// stale value and the last write would win. All changes are aggregated per key
// and each key is read, validated and written exactly once.
func (c *GameContract) BatchMint(ctx contractapi.TransactionContextInterface, idsJSON, tosJSON, amountsJSON, urisJSON string) error {
    ids, err := parseStrArray(idsJSON); if err != nil { return err }
    tos, err := parseStrArray(tosJSON); if err != nil { return err }
    amts, err := parseUintArray(amountsJSON); if err != nil { return err }
    uris, err := parseStrArray(urisJSON); if err != nil { return err }
    if len(ids) != len(tos) || len(ids) != len(amts) || len(ids) != len(uris) { return errors.New("length mismatch") }
    if err := requireMinter(ctx); err != nil { return err }
    bal, supply := newPendingBalance(), newPendingBalance()
    for i := range ids {
        if ids[i] == "" || tos[i] == "" || amts[i] == 0 { return errors.New("invalid args") }
        bkey, err := balKey(ctx, ids[i], tos[i])
        if err != nil { return err }
        if err := bal.add(bkey, amts[i]); err != nil { return err }
        skey, err := ctx.GetStub().CreateCompositeKey("supply", []string{ids[i]})
        if err != nil { return err }
        if err := supply.add(skey, amts[i]); err != nil { return err }
    }
    if err := bal.apply(ctx); err != nil { return err }
    if err := supply.apply(ctx); err != nil { return err }
    newUris := make([]string, len(ids))
    anyNew := false
    for i := range ids {
        metaKey, err := ctx.GetStub().CreateCompositeKey("meta", []string{ids[i]})
        if err != nil { return err }
        exists, err := ctx.GetStub().GetState(metaKey)
        if err != nil { return err }
        if len(exists) == 0 {
            b, _ := json.Marshal(Meta{TokenID: ids[i], URI: uris[i], Creator: tos[i]})
            if err := ctx.GetStub().PutState(metaKey, b); err != nil { return err }
            // recorded positionally; the array rides in TransferBatch below
            // because a standalone URI event would be dropped by the
            // last-event-wins semantics.
            newUris[i] = uris[i]
            anyNew = true
        }
    }
    // One event per transaction carries every recipient: real Fabric keeps only
    // the last SetEvent, so per-item events would all be dropped. Newly minted
    // tokens add a parallel uris array so their metadata stays observable
    // without a separate event.
    operator, err := invokerIdentity(ctx)
    if err != nil { return err }
    batchPayload := map[string]any{"operator": operator, "from": "0x0", "tos": tos, "ids": ids, "values": amts}
    if anyNew {
        batchPayload["uris"] = newUris
    }
    _ = emitEvent(ctx, "TransferBatch", batchPayload)
    return nil
}

// BatchTransfer accepts JSON arrays for ids and amounts
func (c *GameContract) BatchTransfer(ctx contractapi.TransactionContextInterface, idsJSON, from, to, amountsJSON string) error {
    ids, err := parseStrArray(idsJSON); if err != nil { return err }
    amts, err := parseUintArray(amountsJSON); if err != nil { return err }
    if len(ids) != len(amts) { return errors.New("length mismatch") }
    if from == "" || to == "" { return errors.New("invalid args") }
    if err := requireTransferAuth(ctx, from); err != nil { return err }
    bal := newPendingBalance()
    for i := range ids {
        if ids[i] == "" || amts[i] == 0 { return errors.New("invalid args") }
        if from != to {
            fk, err := balKey(ctx, ids[i], from)
            if err != nil { return err }
            if err := bal.sub(fk, amts[i]); err != nil { return err }
            tk, err := balKey(ctx, ids[i], to)
            if err != nil { return err }
            if err := bal.add(tk, amts[i]); err != nil { return err }
        }
    }
    if err := bal.apply(ctx); err != nil { return err }
    tos := make([]string, len(ids))
    for i := range ids { tos[i] = to }
    operator, err := invokerIdentity(ctx)
    if err != nil { return err }
    _ = emitEvent(ctx, "TransferBatch", map[string]any{"operator": operator, "from": from, "to": to, "tos": tos, "ids": ids, "values": amts})
    return nil
}

// SetApprovalForAll sets operator approval for owner. Only the owner itself may
// change its own approval state.
func (c *GameContract) SetApprovalForAll(ctx contractapi.TransactionContextInterface, owner, operator, approved string) error {
    if owner == "" || operator == "" { return errors.New("invalid args") }
    inv, err := invokerIdentity(ctx)
    if err != nil { return err }
    if inv != owner { return errors.New("not authorized: only owner can set approval") }
    key, err := ctx.GetStub().CreateCompositeKey("op", []string{owner, operator})
    if err != nil { return err }
    v := "0"
    if approved == "true" || approved == "1" { v = "1" }
    if err := ctx.GetStub().PutState(key, []byte(v)); err != nil { return err }
    _ = emitEvent(ctx, "ApprovalForAll", map[string]any{"owner": owner, "operator": operator, "approved": (v == "1")})
    return nil
}

// IsApprovedForAll returns operator approval
func (c *GameContract) IsApprovedForAll(ctx contractapi.TransactionContextInterface, owner, operator string) (bool, error) {
    key, err := ctx.GetStub().CreateCompositeKey("op", []string{owner, operator})
    if err != nil { return false, err }
    b, err := ctx.GetStub().GetState(key)
    if err != nil { return false, err }
    return string(b) == "1", nil
}

// URI returns token metadata URI
func (c *GameContract) URI(ctx contractapi.TransactionContextInterface, tokenID string) (string, error) {
    metaKey, err := ctx.GetStub().CreateCompositeKey("meta", []string{tokenID})
    if err != nil { return "", err }
    b, err := ctx.GetStub().GetState(metaKey)
    if err != nil { return "", err }
    if len(b) == 0 { return "", nil }
    var m Meta
    if err := json.Unmarshal(b, &m); err != nil { return "", err }
    return m.URI, nil
}

// TotalSupply returns total minted minus burned (burn not implemented yet)
func (c *GameContract) TotalSupply(ctx contractapi.TransactionContextInterface, tokenID string) (uint64, error) {
    k, err := ctx.GetStub().CreateCompositeKey("supply", []string{tokenID})
    if err != nil { return 0, err }
    b, err := ctx.GetStub().GetState(k)
    if err != nil { return 0, err }
    if len(b) == 0 { return 0, nil }
    v, err := strconv.ParseUint(string(b), 10, 64); if err != nil { return 0, err }
    return v, nil
}

// Exists reports whether token meta exists
func (c *GameContract) Exists(ctx contractapi.TransactionContextInterface, tokenID string) (bool, error) {
    metaKey, err := ctx.GetStub().CreateCompositeKey("meta", []string{tokenID})
    if err != nil { return false, err }
    b, err := ctx.GetStub().GetState(metaKey)
    if err != nil { return false, err }
    return len(b) > 0, nil
}

// ListForSalePrivate stores price in private data, public state has amount and priceHash
func (c *GameContract) ListForSalePrivate(ctx contractapi.TransactionContextInterface, tokenID, seller string, amount uint64) (string, error) {
    if tokenID == "" || seller == "" || amount == 0 { return "", errors.New("invalid args") }
    if err := requireTransferAuth(ctx, seller); err != nil { return "", err }
    if err := requireBalance(ctx, tokenID, seller, amount); err != nil { return "", err }
    // expect transient key "price" with bytes of price as decimal string
    tm, err := ctx.GetStub().GetTransient()
    if err != nil { return "", err }
    pb, ok := tm["price"]; if !ok || len(pb) == 0 { return "", errors.New("missing transient price") }
    // compute hash
    sum := sha256.Sum256(pb)
    priceHash := hex.EncodeToString(sum[:])
    listingID := ctx.GetStub().GetTxID()
    askKey, err := ctx.GetStub().CreateCompositeKey("ask", []string{tokenID, seller, listingID})
    if err != nil { return "", err }
    // store public with amount and priceHash
    pv := map[string]any{"amount": amount, "priceHash": priceHash, "ts": txTS(ctx)}
    pvb, _ := json.Marshal(pv)
    if err := ctx.GetStub().PutState(askKey, pvb); err != nil { return "", err }
    // store private price
    pvtKey, err := ctx.GetStub().CreateCompositeKey("askpvt", []string{tokenID, seller, listingID})
    if err != nil { return "", err }
    pdoc := map[string]any{"price": string(pb), "ts": txTS(ctx)}
    pdocb, _ := json.Marshal(pdoc)
    if err := ctx.GetStub().PutPrivateData("playsmithPvt", pvtKey, pdocb); err != nil { return "", err }
    _ = emitEvent(ctx, "AskCreated", map[string]any{"id": tokenID, "seller": seller, "listingId": listingID, "amount": amount, "price": 0, "priceHash": priceHash})
    return listingID, nil
}

// CancelListing removes a listing
func (c *GameContract) CancelListing(ctx contractapi.TransactionContextInterface, tokenID, seller, listingID string) error {
    if tokenID == "" || seller == "" || listingID == "" { return errors.New("invalid args") }
    if err := requireTransferAuth(ctx, seller); err != nil { return err }
    askKey, err := ctx.GetStub().CreateCompositeKey("ask", []string{tokenID, seller, listingID})
    if err != nil { return err }
    // DelState succeeds on an absent key, which would emit AskCanceled for a
    // listing that was never created. Verify the listing exists first.
    v, err := ctx.GetStub().GetState(askKey)
    if err != nil { return err }
    if len(v) == 0 { return errors.New("listing not found") }
    if err := ctx.GetStub().DelState(askKey); err != nil { return err }
    // best-effort delete private
    pvtKey, err := ctx.GetStub().CreateCompositeKey("askpvt", []string{tokenID, seller, listingID})
    if err != nil { return err }
    _ = ctx.GetStub().DelPrivateData("playsmithPvt", pvtKey)
    _ = emitEvent(ctx, "AskCanceled", map[string]any{"id": tokenID, "seller": seller, "listingId": listingID})
    return nil
}

// helpers
func balKey(ctx contractapi.TransactionContextInterface, tokenID, owner string) (string, error) {
    return ctx.GetStub().CreateCompositeKey("bal", []string{tokenID, owner})
}

func getBalance(ctx contractapi.TransactionContextInterface, tokenID, owner string) (uint64, error) {
	k, err := balKey(ctx, tokenID, owner)
	if err != nil { return 0, err }
	b, err := ctx.GetStub().GetState(k)
	if err != nil { return 0, err }
	if len(b) == 0 { return 0, nil }
	return strconv.ParseUint(string(b), 10, 64)
}

func requireBalance(ctx contractapi.TransactionContextInterface, tokenID, owner string, amt uint64) error {
	bal, err := getBalance(ctx, tokenID, owner)
	if err != nil { return err }
	if bal < amt { return errors.New("insufficient balance") }
	return nil
}

func requireMinter(ctx contractapi.TransactionContextInterface) error {
	ci := ctx.GetClientIdentity()
	if ci == nil {
		return errors.New("not authorized: cannot determine client identity")
	}
	role, found, err := ci.GetAttributeValue("role")
	if err != nil { return err }
	if !found || role != "MINTER" { return errors.New("not authorized: role=MINTER required") }
	return nil
}

func requireTransferAuth(ctx contractapi.TransactionContextInterface, from string) error {
	inv, err := invokerIdentity(ctx)
	if err != nil { return err }
	if inv == from { return nil }
	key, err := ctx.GetStub().CreateCompositeKey("op", []string{from, inv})
	if err != nil { return err }
	b, err := ctx.GetStub().GetState(key)
	if err != nil { return err }
	if string(b) != "1" { return errors.New("not authorized: caller is not owner or approved operator") }
	return nil
}

// invokerIdentity resolves the client identity id, failing closed.
func invokerIdentity(ctx contractapi.TransactionContextInterface) (string, error) {
	ci := ctx.GetClientIdentity()
	if ci == nil {
		return "", errors.New("not authorized: cannot determine invoker identity")
	}
	inv, err := ci.GetID()
	if err != nil { return "", errors.New("cannot determine invoker identity") }
	return inv, nil
}

func txTS(ctx contractapi.TransactionContextInterface) int64 {
	ts, err := ctx.GetStub().GetTxTimestamp()
	if err != nil || ts == nil { return 0 }
	return ts.GetSeconds()
}

func checkAdd(n, amt uint64) (uint64, error) {
	if amt > math.MaxUint64-n {
		return 0, errors.New("numeric overflow")
	}
	return n + amt, nil
}

func readUint(ctx contractapi.TransactionContextInterface, k string) (uint64, error) {
	cur, err := ctx.GetStub().GetState(k)
	if err != nil { return 0, err }
	if len(cur) == 0 { return 0, nil }
	return strconv.ParseUint(string(cur), 10, 64)
}

func putAddBalance(ctx contractapi.TransactionContextInterface, tokenID, owner string, amt uint64) error {
	k, err := balKey(ctx, tokenID, owner)
	if err != nil { return err }
	n, err := readUint(ctx, k)
	if err != nil { return err }
	v, err := checkAdd(n, amt)
	if err != nil { return err }
	return ctx.GetStub().PutState(k, []byte(strconv.FormatUint(v, 10)))
}

func putSubBalance(ctx contractapi.TransactionContextInterface, tokenID, owner string, amt uint64) error {
	k, err := balKey(ctx, tokenID, owner)
	if err != nil { return err }
	v, err := readUint(ctx, k)
	if err != nil { return err }
	if v < amt {
		return errors.New("insufficient balance")
	}
	return ctx.GetStub().PutState(k, []byte(strconv.FormatUint(v-amt, 10)))
}

func addSupply(ctx contractapi.TransactionContextInterface, tokenID string, amt uint64) error {
    k, err := ctx.GetStub().CreateCompositeKey("supply", []string{tokenID})
    if err != nil { return err }
    n, err := readUint(ctx, k)
    if err != nil { return err }
    v, err := checkAdd(n, amt)
    if err != nil { return err }
    return ctx.GetStub().PutState(k, []byte(strconv.FormatUint(v, 10)))
}

// pendingBalance accumulates per-key balance deltas before they are applied.
//
// A single state key can be touched many times inside one transaction (a batch
// minting twice to the same recipient, a batch transfer of several tokens).
// Applying each delta straight away is wrong here: the shim's GetState returns
// the value committed before this transaction, so every delta would read the
// same base and the last write would silently discard the earlier ones.
// Aggregating first, then reading, validating and writing each key exactly
// once, matches what a real ledger would commit.
type pendingBalance struct {
	adds map[string]uint64
	subs map[string]uint64
}

func newPendingBalance() pendingBalance {
	return pendingBalance{adds: map[string]uint64{}, subs: map[string]uint64{}}
}

func (p pendingBalance) add(key string, amt uint64) error {
	v, err := checkAdd(p.adds[key], amt)
	if err != nil { return err }
	p.adds[key] = v
	return nil
}

func (p pendingBalance) sub(key string, amt uint64) error {
	v, err := checkAdd(p.subs[key], amt)
	if err != nil { return err }
	p.subs[key] = v
	return nil
}

// apply nets each key's adds and subs, then reads, validates and writes that
// key once. Keys whose delta nets to zero still get a write so their on-chain
// value stays a decimal of the committed base.
func (p pendingBalance) apply(ctx contractapi.TransactionContextInterface) error {
	keys := make([]string, 0, len(p.adds)+len(p.subs))
	seen := map[string]bool{}
	for k := range p.adds {
		if !seen[k] { seen[k] = true; keys = append(keys, k) }
	}
	for k := range p.subs {
		if !seen[k] { seen[k] = true; keys = append(keys, k) }
	}
	sort.Strings(keys)
	for _, key := range keys {
		base, err := readUint(ctx, key)
		if err != nil { return err }
		added, err := checkAdd(base, p.adds[key])
		if err != nil { return err }
		if added < p.subs[key] { return errors.New("insufficient balance") }
		if err := ctx.GetStub().PutState(key, []byte(strconv.FormatUint(added-p.subs[key], 10))); err != nil {
			return err
		}
	}
	return nil
}

func emitEvent(ctx contractapi.TransactionContextInterface, name string, payload any) error {
    b, _ := json.Marshal(payload)
    return ctx.GetStub().SetEvent(name, b)
}

func parseStrArray(s string) ([]string, error) {
    var a []string
    if err := json.Unmarshal([]byte(s), &a); err != nil { return nil, errors.New("invalid string array json") }
    return a, nil
}

func parseUintArray(s string) ([]uint64, error) {
    var a []uint64
    if err := json.Unmarshal([]byte(s), &a); err != nil { return nil, errors.New("invalid uint array json") }
    return a, nil
}

func main() {
	chaincode, err := contractapi.NewChaincode(new(GameContract))
	if err != nil {
		panic(err)
	}
	if err := chaincode.Start(); err != nil {
		panic(err)
	}
}
