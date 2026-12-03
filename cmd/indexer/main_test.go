package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"strings"
	"testing"
	"time"

	"github.com/hyperledger/fabric-gateway/pkg/client"
	"github.com/jackc/pgx/v5/pgconn"
)

type rec struct {
	sql  string
	args []any
}
type mockExec struct{ recs []rec }

func (m *mockExec) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	m.recs = append(m.recs, rec{sql, args})
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func newIdx() (*Indexer, *mockExec) {
	m := &mockExec{}
	return NewIndexerWithExec(m), m
}

func ev(name string, payload map[string]any) *client.ChaincodeEvent {
	b, _ := json.Marshal(payload)
	return &client.ChaincodeEvent{EventName: name, Payload: b, BlockNumber: 5, TransactionID: "tx1"}
}

func TestTransferSingleMintUpsert(t *testing.T) {
	idx, m := newIdx()
	if err := idx.HandleEvent(context.Background(), ev("TransferSingle", map[string]any{"id": "t1", "from": "0x0", "to": "alice", "value": 10.0})); err != nil {
		t.Fatal(err)
	}
	// chaincode_events + balances insert
	if len(m.recs) != 3 {
		t.Fatalf("expected 3 execs (event + credit + checkpoint), got %d", len(m.recs))
	}
	if m.recs[1].args[1] != "alice" || m.recs[1].args[2] != "10" {
		t.Fatalf("bad balance args: %v", m.recs[1].args)
	}
}

func TestTransferSingleDebitsFrom(t *testing.T) {
	idx, m := newIdx()
	if err := idx.HandleEvent(context.Background(), ev("TransferSingle", map[string]any{"id": "t1", "from": "bob", "to": "alice", "value": 4.0})); err != nil {
		t.Fatal(err)
	}
	if len(m.recs) != 4 {
		t.Fatalf("expected 4 execs (event + debit + credit + checkpoint), got %d", len(m.recs))
	}
	if m.recs[1].args[1] != "bob" || m.recs[1].args[2] != "4" {
		t.Fatalf("bad debit args: %v", m.recs[1].args)
	}
}

func TestAskCreatedUpsert(t *testing.T) {
	idx, m := newIdx()
	p := map[string]any{"id": "t1", "seller": "s", "listingId": "L1", "amount": 3.0, "price": 100.0, "priceHash": "abc"}
	if err := idx.HandleEvent(context.Background(), ev("AskCreated", p)); err != nil {
		t.Fatal(err)
	}
	if len(m.recs) != 3 {
		t.Fatalf("expected 3 execs, got %d", len(m.recs))
	}
	if m.recs[1].args[0] != "L1" || m.recs[1].args[4] != "100" {
		t.Fatalf("bad args: %v", m.recs[1].args)
	}
}

func TestTradeUpdatesBalancesAndListing(t *testing.T) {
	idx, m := newIdx()
	p := map[string]any{"id": "t1", "seller": "s", "buyer": "b", "listingId": "L1", "amount": 2.0, "price": 7.0, "priceHash": ""}
	if err := idx.HandleEvent(context.Background(), ev("Trade", p)); err != nil {
		t.Fatal(err)
	}
	if len(m.recs) != 6 {
		t.Fatalf("expected 6 execs (event + debit + credit + trade + sold + checkpoint), got %d", len(m.recs))
	}
	// trade_id is the transaction id, not the listing id: one listing can be
	// filled by many partial trades.
	if m.recs[3].args[0] != "tx1" {
		t.Fatalf("trade_id = %v, want the transaction id", m.recs[3].args[0])
	}
	if m.recs[4].args[0] != "L1" {
		t.Fatalf("listing sold arg = %v", m.recs[5].args)
	}
}

// An event name the indexer does not project must be recorded but not act on.
// (The chaincode retired its standalone `URI` event in 2026-12-03; metadata
// now rides inside TransferSingle/TransferBatch. Unknown events stay handled.)
// A partial fill must leave the listing active with the reduced amount: the
// chaincode keeps the remainder listed, so marking it sold would fork the
// projected view from the ledger after every partial purchase.
func TestTradePartialFillKeepsListingActive(t *testing.T) {
	idx, m := newIdx()
	p := map[string]any{"id": "t1", "seller": "s", "buyer": "b", "listingId": "L1", "amount": 2.0, "price": 7.0, "remaining": 3.0}
	if err := idx.HandleEvent(context.Background(), ev("Trade", p)); err != nil {
		t.Fatal(err)
	}
	listingUpdate := m.recs[4]
	if !strings.Contains(listingUpdate.sql, "status='active'") {
		t.Fatalf("partial fill marked the listing sold: %q", listingUpdate.sql)
	}
	if listingUpdate.args[0] != "L1" || fmt.Sprintf("%v", listingUpdate.args[1]) != "3" {
		t.Fatalf("listing update args = %v, want L1 with remaining 3", listingUpdate.args)
	}
	if !strings.Contains(listingUpdate.sql, "amount=$2::numeric") {
		t.Fatalf("partial fill did not store the remaining amount: %q", listingUpdate.sql)
	}
}

func TestTradeFullFillMarksSold(t *testing.T) {
	idx, m := newIdx()
	p := map[string]any{"id": "t1", "seller": "s", "buyer": "b", "listingId": "L1", "amount": 5.0, "price": 7.0, "remaining": 0.0}
	if err := idx.HandleEvent(context.Background(), ev("Trade", p)); err != nil {
		t.Fatal(err)
	}
	if got := m.recs[4].sql; !strings.Contains(got, "status='sold'") {
		t.Fatalf("full fill did not mark the listing sold: %q", got)
	}
}

// Two partial fills of one listing are two distinct trades. Scoping trade_id
// by listing id made the second insert collide and vanish.
func TestTradeIDIsScopedByTransaction(t *testing.T) {
	idx, m := newIdx()
	p := map[string]any{"id": "t1", "seller": "s", "buyer": "b", "listingId": "L1", "amount": 1.0, "price": 7.0, "remaining": 1.0}
	if err := idx.HandleEvent(context.Background(), ev("Trade", p)); err != nil {
		t.Fatal(err)
	}
	first := m.recs[3].args[0]
	ev2 := ev("Trade", p)
	ev2.TransactionID = "tx2"
	if err := idx.HandleEvent(context.Background(), ev2); err != nil {
		t.Fatal(err)
	}
	second := m.recs[9].args[0] // second event: raw, debit, credit, trade insert
	if first == second {
		t.Fatalf("both trades share trade_id %v; the second collides", first)
	}
	if first != "tx1" || second != "tx2" {
		t.Fatalf("trade ids = %v, %v; want transaction ids", first, second)
	}
}

func TestUnknownEventOnlyLogged(t *testing.T) {
	idx, m := newIdx()
	if err := idx.HandleEvent(context.Background(), ev("URI", map[string]any{"id": "t1", "uri": "u"})); err != nil {
		t.Fatal(err)
	}
	if len(m.recs) != 2 {
		t.Fatalf("expected 2 execs (raw event + checkpoint), got %d", len(m.recs))
	}
}

func TestTransferBatch(t *testing.T) {
	idx, m := newIdx()
	p := map[string]any{
		"ids":    []any{"t1", "t2"},
		"from":   "0x0",
		"to":     "batch",
		"values": []any{1.0, 2.0},
	}
	if err := idx.HandleEvent(context.Background(), ev("TransferBatch", p)); err != nil {
		t.Fatal(err)
	}
	if len(m.recs) != 4 {
		t.Fatalf("expected 4 execs (event + 2 credits + checkpoint), got %d", len(m.recs))
	}
}

// duplicateExec records the raw-event insert as having matched the primary key
// (RowsAffected == 0), i.e. this event was already projected.
type duplicateExec struct{ recs []rec }

func (m *duplicateExec) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	m.recs = append(m.recs, rec{sql, args})
	return pgconn.NewCommandTag("INSERT 0 0"), nil
}

func TestDuplicateEventIsNotProjectedTwice(t *testing.T) {
	m := &duplicateExec{}
	idx := NewIndexerWithExec(m)
	if err := idx.HandleEvent(context.Background(), ev("TransferSingle", map[string]any{"id": "t1", "from": "bob", "to": "alice", "value": 4})); err != nil {
		t.Fatal(err)
	}
	if len(m.recs) != 1 {
		t.Fatalf("duplicate event ran %d execs, want raw insert only", len(m.recs))
	}
}

func TestLargeAmountKeepsEveryDigit(t *testing.T) {
	idx, m := newIdx()
	raw := []byte(`{"id":"t1","from":"0x0","to":"alice","value":9007199254740993}`)
	if err := idx.HandleEvent(context.Background(), &client.ChaincodeEvent{EventName: "TransferSingle", Payload: raw, BlockNumber: 5, TransactionID: "tx1"}); err != nil {
		t.Fatal(err)
	}
	got := m.recs[1].args[2]
	if fmt.Sprintf("%v", got) != "9007199254740993" {
		t.Fatalf("amount = %v, want 9007199254740993 (float64 rounds it)", got)
	}
}

func TestAmountOutOfRangeIsRejected(t *testing.T) {
	idx, _ := newIdx()
	raw := []byte(`{"id":"t1","from":"0x0","to":"alice","value":18446744073709551616}`)
	if err := idx.HandleEvent(context.Background(), &client.ChaincodeEvent{EventName: "TransferSingle", Payload: raw, BlockNumber: 5, TransactionID: "tx1"}); err == nil {
		t.Fatal("expected an out-of-range amount to be rejected")
	}
}

func TestTransferBatchCarriesRecipients(t *testing.T) {
	idx, m := newIdx()
	p := map[string]any{
		"ids":    []any{"t1", "t2"},
		"from":   "0x0",
		"tos":    []any{"alice", "bob"},
		"values": []any{1, 2},
	}
	if err := idx.HandleEvent(context.Background(), ev("TransferBatch", p)); err != nil {
		t.Fatal(err)
	}
	// raw insert + 2 credits + checkpoint
	if len(m.recs) != 4 {
		t.Fatalf("expected 4 execs (event + 2 credits + checkpoint), got %d", len(m.recs))
	}
	if m.recs[1].args[1] != "alice" || fmt.Sprintf("%v", m.recs[1].args[2]) != "1" {
		t.Fatalf("first credit: %v", m.recs[1].args)
	}
	if m.recs[2].args[1] != "bob" || fmt.Sprintf("%v", m.recs[2].args[2]) != "2" {
		t.Fatalf("second credit: %v", m.recs[2].args)
	}
}

func TestBalancesUpsertRefreshesUpdatedAt(t *testing.T) {
	idx, m := newIdx()
	if err := idx.HandleEvent(context.Background(), ev("TransferSingle", map[string]any{"id": "t1", "from": "bob", "to": "alice", "value": 4})); err != nil {
		t.Fatal(err)
	}
	if got := m.recs[1].sql; !strings.Contains(got, "updated_at") {
		t.Fatalf("debit stopped touching updated_at: %q", got)
	}
	if got := m.recs[2].sql; !strings.Contains(got, "updated_at") {
		t.Fatalf("credit stopped touching updated_at: %q", got)
	}
}

// queryStub answers the checkpoint read so resumeBlock is testable without a
// database.
type queryStub struct {
	row pgx.Row
}

func (q queryStub) QueryRow(_ context.Context, _ string, _ ...any) pgx.Row { return q.row }

type rowStub struct{ n uint64 }

func (r rowStub) Scan(dest ...any) error {
	if len(dest) != 1 {
		return errors.New("rowStub scans one column")
	}
	*(dest[0].(*uint64)) = r.n
	return nil
}

type rowStubMissing struct{}

func (rowStubMissing) Scan(dest ...any) error { return pgx.ErrNoRows }

func TestResumeBlockFromCheckpoint(t *testing.T) {
	if got, err := resumeBlock(context.Background(), queryStub{row: rowStub{n: 42}}); err != nil || got != 42 {
		t.Fatalf("resumeBlock = %d, %v; want 42", got, err)
	}
	if got, err := resumeBlock(context.Background(), queryStub{row: rowStubMissing{}}); err != nil || got != 0 {
		t.Fatalf("resumeBlock(missing) = %d, %v; want 0, nil", got, err)
	}
}

// failAllExec models a database that will not answer.
type failAllExec struct{}

func (m *failAllExec) Exec(_ context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
	return pgconn.NewCommandTag(""), errors.New("db down")
}

// flakyExec succeeds until call failAt, then fails every call: it models a
// database that dies mid-stream, so the first event projects and the second
// cannot.
type flakyExec struct {
	recs   []rec
	failAt int
	calls  int
}

func (m *flakyExec) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	m.calls++
	if m.calls >= m.failAt {
		return pgconn.NewCommandTag(""), errors.New("db down")
	}
	m.recs = append(m.recs, rec{sql, args})
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

// failOnceExec fails exactly the first exec of the second event, which the
// retry inside consume is meant to absorb.
type failOnceExec struct {
	recs  []rec
	calls int
}

func (m *failOnceExec) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	m.calls++
	if m.calls == 4 {
		return pgconn.NewCommandTag(""), errors.New("db blip")
	}
	m.recs = append(m.recs, rec{sql, args})
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func withFastRetry(t *testing.T) {
	t.Helper()
	prev := retryDelay
	retryDelay = 0
	t.Cleanup(func() { retryDelay = prev })
}

// A permanent projection failure must stop the indexer: skipping the event
// and letting later blocks advance the checkpoint would lose it forever.
func TestConsumeStopsOnPermanentFailure(t *testing.T) {
	withFastRetry(t)
	idx := NewIndexerWithExec(&failAllExec{})
	e := ev("TransferSingle", map[string]any{"id": "t1", "from": "0x0", "to": "alice", "value": 1.0})
	e.BlockNumber = 9
	ch := make(chan *client.ChaincodeEvent, 1)
	ch <- e
	close(ch)
	committed, err := consume(context.Background(), idx, ch, 7)
	if err == nil {
		t.Fatal("permanent projection failure was swallowed")
	}
	if committed != 7 {
		t.Fatalf("committed advanced to %d over a failing event, want 7", committed)
	}
}

// The checkpoint may only move past blocks whose projection is durable, so a
// failure at block 9 must not carry the block-5 event's checkpoint with it.
func TestConsumeKeepsCheckpointOfGoodEvents(t *testing.T) {
	withFastRetry(t)
	m := &flakyExec{failAt: 4} // first event uses three execs, the second fails
	idx := NewIndexerWithExec(m)
	ch := make(chan *client.ChaincodeEvent, 2)
	ch <- ev("TransferSingle", map[string]any{"id": "t1", "from": "0x0", "to": "alice", "value": 1.0})
	ch <- ev("TransferSingle", map[string]any{"id": "t2", "from": "0x0", "to": "bob", "value": 1.0})
	close(ch)
	committed, err := consume(context.Background(), idx, ch, 0)
	if err == nil {
		t.Fatal("expected the failing event to stop the loop")
	}
	if committed != 5 {
		t.Fatalf("committed = %d, want 5 (the last durable block)", committed)
	}
}

func TestConsumeRetriesTransientFailure(t *testing.T) {
	withFastRetry(t)
	idx := NewIndexerWithExec(&failOnceExec{})
	ch := make(chan *client.ChaincodeEvent, 2)
	ch <- ev("TransferSingle", map[string]any{"id": "t1", "from": "0x0", "to": "alice", "value": 1.0})
	ch <- ev("TransferSingle", map[string]any{"id": "t2", "from": "0x0", "to": "bob", "value": 1.0})
	close(ch)
	committed, err := consume(context.Background(), idx, ch, 0)
	if err != nil {
		t.Fatalf("transient failure ended the loop: %v", err)
	}
	if committed != 5 {
		t.Fatalf("committed = %d, want 5", committed)
	}
}

func TestConsumeStopsOnCancel(t *testing.T) {
	idx := NewIndexerWithExec(&failAllExec{})
	ch := make(chan *client.ChaincodeEvent, 1)
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	committed, err := consume(ctx, idx, ch, 3)
	if err != nil || committed != 3 {
		t.Fatalf("consume(cancel) = %d, %v; want 3 and no error", committed, err)
	}
}

// TestSchemaAndSQLAgree is the regression guard for the "SQL touched a column
// the schema never created" class of defect: whatever column the balance
// updates stamp must exist in the DDL they run against.
func TestSchemaAndSQLAgree(t *testing.T) {
	if !strings.Contains(schema, "ALTER TABLE balances ADD COLUMN IF NOT EXISTS updated_at") {
		t.Fatal("schema does not migrate an existing balances table to add updated_at")
	}
	idx, m := newIdx()
	if err := idx.HandleEvent(context.Background(), ev("TransferSingle", map[string]any{"id": "t1", "from": "bob", "to": "alice", "value": 4})); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m.recs[1].sql, "updated_at = now()") {
		t.Fatalf("balance debit does not stamp updated_at: %q", m.recs[1].sql)
	}
	if !strings.Contains(schema, "updated_at TIMESTAMPTZ") {
		t.Fatal("balances schema has no updated_at column")
	}
}
