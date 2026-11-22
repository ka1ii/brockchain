package peer

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"brockchain/internal/chain"
	"brockchain/internal/protocol"
)

func networkFixture(t *testing.T) (protocol.Genesis, protocol.Transfer, protocol.TargetUpdate) {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/protocol-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures struct {
		Genesis map[string]struct {
			Raw string `json:"configuration_hex"`
		}
		Transfers map[string]struct {
			Raw string `json:"full_hex"`
		}
		Updates map[string]struct {
			Raw string `json:"full_hex"`
		}
	}
	if err := json.Unmarshal(raw, &fixtures); err != nil {
		t.Fatal(err)
	}
	decode := func(text string) []byte {
		raw, err := hex.DecodeString(text)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	genesis, err := protocol.DecodeGenesis(decode(fixtures.Genesis["funded"].Raw))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := protocol.DecodeTransfer(decode(fixtures.Transfers["ascii"].Raw))
	if err != nil {
		t.Fatal(err)
	}
	update, err := protocol.DecodeTargetUpdate(decode(fixtures.Updates["maximum_target"].Raw))
	if err != nil {
		t.Fatal(err)
	}
	return genesis, tx, update
}

func networkNode(t *testing.T, genesis protocol.Genesis, peers []string) (*Node, *httptest.Server) {
	t.Helper()
	store, err := chain.NewStore(genesis)
	if err != nil {
		t.Fatal(err)
	}
	node, err := New(store, peers)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(node.Handler())
	t.Cleanup(server.Close)
	return node, server
}

func runNetworkNode(t *testing.T, node *Node) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); node.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

func eventually(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("network condition did not become true")
}

func postMessage(t *testing.T, address, path string, message any) int {
	t.Helper()
	raw, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.Post(address+path, "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	return response.StatusCode
}

func TestTransactionPropagationMiningAndFreshNodeSync(t *testing.T) {
	genesis, tx, _ := networkFixture(t)
	b, bServer := networkNode(t, genesis, nil)
	a, aServer := networkNode(t, genesis, []string{bServer.URL})
	// One-way configuration is sufficient for A to relay to B.
	runNetworkNode(t, a)
	runNetworkNode(t, b)
	if err := SubmitTransaction(context.Background(), aServer.URL, tx); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return len(b.store.Pending()) == 1 })
	block, err := b.MineOne(context.Background(), tx.Recipient)
	if err != nil {
		t.Fatal(err)
	}
	// A discovers B's new canonical tip on its next status probe.
	a.Poll(context.Background())
	if a.store.Status().Tip != block.Header.Hash() || a.store.Account(tx.Sender).Balance != 97 || a.store.Account(tx.Recipient).Balance != 78 {
		t.Fatal("peer did not validate the mined transfer and reward")
	}
	c, _ := networkNode(t, genesis, []string{aServer.URL})
	c.Poll(context.Background())
	if c.store.Status() != a.store.Status() || c.store.Account(tx.Sender) != a.store.Account(tx.Sender) {
		t.Fatal("fresh node failed to synchronize independently")
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if code := postMessage(t, aServer.URL, "/v1/transactions", transactionMessage{hex.EncodeToString(raw)}); code != 200 {
		t.Fatalf("duplicate confirmed transfer returned %d", code)
	}
	raw, err = block.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if code := postMessage(t, aServer.URL, "/v1/blocks", blockMessage{hex.EncodeToString(raw)}); code != 200 {
		t.Fatalf("duplicate block returned %d", code)
	}
	bad := tx
	bad.Signature[0] ^= 1
	before := a.store.Status()
	if err := SubmitTransaction(context.Background(), aServer.URL, bad); err == nil || a.store.Status() != before {
		t.Fatal("bad signature accepted or changed state")
	}
}

func TestUnknownParentAndInvalidBlock(t *testing.T) {
	genesis, _, _ := networkFixture(t)
	source, sourceServer := networkNode(t, genesis, nil)
	miner := protocol.Address{0: 42}
	first, err := source.MineOne(context.Background(), miner)
	if err != nil {
		t.Fatal(err)
	}
	second, err := source.MineOne(context.Background(), miner)
	if err != nil {
		t.Fatal(err)
	}
	target, targetServer := networkNode(t, genesis, []string{sourceServer.URL})
	raw, err := second.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if code := postMessage(t, targetServer.URL, "/v1/blocks", blockMessage{hex.EncodeToString(raw)}); code != 409 {
		t.Fatalf("unknown parent returned %d", code)
	}
	target.Poll(context.Background())
	if target.store.Status().Tip != second.Header.Hash() || !target.store.Known(first.Header.Hash()) {
		t.Fatal("missing ancestors were not recovered")
	}
	candidate, _, err := target.store.CandidateAt(second.Header.Hash(), miner, nil)
	if err != nil {
		t.Fatal(err)
	}
	candidate.Header.TransactionsHash[0] ^= 1
	raw, err = candidate.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	before := target.store.Status()
	if code := postMessage(t, targetServer.URL, "/v1/blocks", blockMessage{hex.EncodeToString(raw)}); code != 400 || target.store.Status() != before {
		t.Fatal("invalid block was accepted")
	}
}

func TestAuthorityUpdatePropagationAndActivation(t *testing.T) {
	genesis, _, update := networkFixture(t)
	b, bServer := networkNode(t, genesis, nil)
	a, aServer := networkNode(t, genesis, []string{bServer.URL})
	runNetworkNode(t, a)
	runNetworkNode(t, b)
	raw, err := update.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if code := postMessage(t, aServer.URL, "/v1/target-updates", updateMessage{hex.EncodeToString(raw)}); code != 202 {
		t.Fatalf("update returned %d", code)
	}
	eventually(t, func() bool { return b.store.PendingUpdate() != nil })
	first, err := b.MineOne(context.Background(), protocol.Address{0: 7})
	if err != nil {
		t.Fatal(err)
	}
	if first.Update == nil || b.store.Status().Target != update.NewTarget || b.store.PendingUpdate() != nil {
		t.Fatal("mined update was not activated and cleared")
	}
	a.Poll(context.Background())
	if a.store.Status().Target != update.NewTarget || a.store.Status().UpdateSequence != 1 {
		t.Fatal("peer did not validate update during sync")
	}
	if code := postMessage(t, aServer.URL, "/v1/target-updates", updateMessage{hex.EncodeToString(raw)}); code != 409 {
		t.Fatalf("stale update returned %d", code)
	}
}

func TestMiningLoopCancellation(t *testing.T) {
	genesis, _, _ := networkFixture(t)
	node, _ := networkNode(t, genesis, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	mined := 0
	done := make(chan error, 1)
	go func() {
		done <- node.RunMiner(ctx, protocol.Address{0: 4}, 100*time.Millisecond, func(protocol.Block) {
			mu.Lock()
			mined++
			mu.Unlock()
		})
	}()
	eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return mined > 0 })
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("miner did not stop")
	}
}

func TestSyncContinuesAcrossBoundedBatches(t *testing.T) {
	genesis, _, update := networkFixture(t)
	source, sourceServer := networkNode(t, genesis, nil)
	root := source.store.Status().Tip
	b, target, err := source.store.CandidateAt(root, protocol.Address{0: 9}, &update)
	if err != nil {
		t.Fatal(err)
	}
	b, err = chain.Mine(context.Background(), b, target)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.acceptBlock(b); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < SyncBatch+1; i++ {
		if _, err := source.MineOne(context.Background(), protocol.Address{0: 9}); err != nil {
			t.Fatal(err)
		}
	}
	targetNode, _ := networkNode(t, genesis, []string{sourceServer.URL})
	targetNode.Poll(context.Background())
	if targetNode.store.Status().Height != SyncBatch {
		t.Fatal("sync did not respect batch bound")
	}
	targetNode.Poll(context.Background())
	if targetNode.store.Status().Tip != source.store.Status().Tip {
		t.Fatal("sync did not resume from its validated prefix")
	}
}

func TestPeerPartitionReorganization(t *testing.T) {
	genesis, tx, _ := networkFixture(t)
	aServer := httptest.NewUnstartedServer(nil)
	bServer := httptest.NewUnstartedServer(nil)
	aStore, err := chain.NewStore(genesis)
	if err != nil {
		t.Fatal(err)
	}
	bStore, err := chain.NewStore(genesis)
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(aStore, []string{"http://" + bServer.Listener.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	b, err := New(bStore, []string{"http://" + aServer.Listener.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	aServer.Config.Handler = a.Handler()
	bServer.Config.Handler = b.Handler()
	// No servers or relay loops are started while the miners are detached.
	if err := a.store.Submit(tx); err != nil {
		t.Fatal(err)
	}
	conflict := tx
	conflict.Amount = 5
	seed := make([]byte, 32)
	for i := range seed {
		seed[i] = byte(i + 32)
	}
	if err := conflict.Sign(ed25519.NewKeyFromSeed(seed)); err != nil {
		t.Fatal(err)
	}
	if err := b.store.Submit(conflict); err != nil {
		t.Fatal(err)
	}
	if _, err := a.MineOne(context.Background(), protocol.Address{0: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.MineOne(context.Background(), protocol.Address{0: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.MineOne(context.Background(), protocol.Address{0: 2}); err != nil {
		t.Fatal(err)
	}
	aServer.Start()
	bServer.Start()
	defer aServer.Close()
	defer bServer.Close()
	a.Poll(context.Background())
	if a.store.Status().Tip != b.store.Status().Tip ||
		a.store.Account(tx.Sender).Balance != 95 || a.store.Account(tx.Recipient).Balance != 30 ||
		len(a.store.Pending()) != 0 {
		t.Fatal("partitioned peers did not converge on the winning conflicting history")
	}
}

func TestHTTPInputBoundsAndWrongNetwork(t *testing.T) {
	genesis, tx, _ := networkFixture(t)
	node, server := networkNode(t, genesis, nil)
	before := node.store.Status()
	body := bytes.NewReader([]byte("{\"transaction\":\"" + strings.Repeat("0", MaxMessageBytes) + "\"}"))
	response, err := http.Post(server.URL+"/v1/transactions", "application/json", body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != 413 {
		t.Fatalf("oversized input returned %d", response.StatusCode)
	}
	response.Body.Close()
	bad := tx
	bad.ChainID = protocol.Hash{0: 99}
	raw, err := bad.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if code := postMessage(t, server.URL, "/v1/transactions", transactionMessage{hex.EncodeToString(raw)}); code != 400 {
		t.Fatalf("wrong chain returned %d", code)
	}
	if node.store.Status() != before {
		t.Fatal("rejected input changed chain")
	}
}
