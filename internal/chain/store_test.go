package chain

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"brockchain/internal/protocol"
)

func storeTx(t *testing.T, chain protocol.Hash, amount uint64) protocol.Transfer {
	t.Helper()
	seed := make([]byte, 32)
	for i := range seed {
		seed[i] = byte(i + 32)
	}
	private := ed25519.NewKeyFromSeed(seed)
	var sender, recipient protocol.Address
	copy(sender[:], private.Public().(ed25519.PublicKey))
	otherSeed := make([]byte, 32)
	for i := range otherSeed {
		otherSeed[i] = byte(i + 64)
	}
	copy(recipient[:], ed25519.NewKeyFromSeed(otherSeed).Public().(ed25519.PublicKey))
	tx := protocol.Transfer{Version: 1, ChainID: chain, Sender: sender, Recipient: recipient, Amount: amount}
	if err := tx.Sign(private); err != nil {
		t.Fatal(err)
	}
	return tx
}

func storeBlock(t *testing.T, s *Store, parent protocol.Hash, txs []protocol.Transfer, update *protocol.TargetUpdate, marker byte) protocol.Block {
	t.Helper()
	miner := protocol.Address{0: marker}
	b, target, err := s.CandidateAt(parent, miner, update)
	if err != nil {
		t.Fatal(err)
	}
	if txs != nil {
		b.Transfers = txs
		b.Header.TransactionsHash, b.Header.TargetUpdateHash, err = b.Commitments()
		if err != nil {
			t.Fatal(err)
		}
	}
	b, err = Mine(context.Background(), b, target)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func addStoreBlock(t *testing.T, s *Store, b protocol.Block) {
	t.Helper()
	if err := s.Add(b); err != nil {
		t.Fatal(err)
	}
}

func TestStoreForkReorgAndRestart(t *testing.T) {
	_, g := loadVectors(t)
	path := filepath.Join(t.TempDir(), "chain.json")
	s, err := Open(path, g)
	if err != nil {
		t.Fatal(err)
	}
	genesis := s.Status().Tip
	aTx := storeTx(t, genesis, 3)
	bTx := storeTx(t, genesis, 5)
	if err := s.Submit(aTx); err != nil {
		t.Fatal(err)
	}
	if err := s.Submit(bTx); err == nil {
		t.Fatal("accepted conflicting pending nonce")
	}
	a := storeBlock(t, s, genesis, []protocol.Transfer{aTx}, nil, 1)
	b := storeBlock(t, s, genesis, []protocol.Transfer{bTx}, nil, 2)
	addStoreBlock(t, s, a)
	addStoreBlock(t, s, b)
	if s.Status().Tip != a.Header.Hash() || s.Status().Blocks != 2 || len(s.Pending()) != 0 {
		t.Fatal("equal-work branch replaced active tip or confirmed transaction remained pending")
	}
	child := storeBlock(t, s, b.Header.Hash(), nil, nil, 2)
	addStoreBlock(t, s, child)
	if s.Status().Tip != child.Header.Hash() || s.Account(aTx.Sender).Balance != 95 || s.Account(aTx.Recipient).Balance != 30 || len(s.Pending()) != 0 {
		t.Fatal("conflicting losing transfer survived reorg")
	}
	if s.Account(protocol.Address{0: 1}).Balance != 0 || s.Account(protocol.Address{0: 2}).Balance != 100 {
		t.Fatal("reorg did not replace miner rewards")
	}

	reopened, err := Open(path, g)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.Status() != s.Status() || reopened.Account(aTx.Sender) != s.Account(aTx.Sender) {
		t.Fatal("restart changed tip or balances")
	}
	raw, ok := reopened.Block(a.Header.Hash())
	if !ok {
		t.Fatal("side branch lost on restart")
	}
	raw[0] ^= 255
	stored, _ := reopened.Block(a.Header.Hash())
	if stored[0] != 0 {
		t.Fatal("caller mutated stored block")
	}
	aChild := storeBlock(t, reopened, a.Header.Hash(), nil, nil, 1)
	addStoreBlock(t, reopened, aChild)
	if reopened.Status().Tip != child.Header.Hash() {
		t.Fatal("equal-work branch replaced tip after restart")
	}
	aGrandchild := storeBlock(t, reopened, aChild.Header.Hash(), nil, nil, 1)
	addStoreBlock(t, reopened, aGrandchild)
	if reopened.Status().Tip != aGrandchild.Header.Hash() || reopened.Account(aTx.Sender).Balance != 97 {
		t.Fatal("could not extend saved side branch")
	}
	restarted, err := Open(path, g)
	if err != nil || restarted.Status() != reopened.Status() {
		t.Fatal("second restart mismatch", err)
	}
}

func TestStoreMostWorkWinsAndRestoresDifficulty(t *testing.T) {
	v, g := loadVectors(t)
	s, err := NewStore(g)
	if err != nil {
		t.Fatal(err)
	}
	genesis := s.Status().Tip
	update, err := protocol.DecodeTargetUpdate(unhex(t, v.Updates["maximum_target"].Raw))
	if err != nil {
		t.Fatal(err)
	}
	easy := storeBlock(t, s, genesis, nil, &update, 1)
	addStoreBlock(t, s, easy)
	easyTip := easy.Header.Hash()
	for i := 0; i < 3; i++ {
		b := storeBlock(t, s, easyTip, nil, nil, 1)
		addStoreBlock(t, s, b)
		easyTip = b.Header.Hash()
	}
	if s.Status().Height != 4 || s.Status().Chainwork != "65539" {
		t.Fatal("incorrect easy-branch work")
	}
	hard := storeBlock(t, s, genesis, nil, nil, 2)
	addStoreBlock(t, s, hard)
	if s.Status().Tip != easyTip {
		t.Fatal("weaker branch replaced tip")
	}
	hardChild := storeBlock(t, s, hard.Header.Hash(), nil, nil, 2)
	addStoreBlock(t, s, hardChild)
	if s.Status().Tip != hardChild.Header.Hash() || s.Status().Height != 2 ||
		s.Status().Target != protocol.InitialTarget() || s.Status().Chainwork != "131072" || s.active.sequence != 0 {
		t.Fatal("shorter higher-work branch did not restore parent difficulty state")
	}
}

func TestStoreDisplacedTransferReturnsToPending(t *testing.T) {
	_, g := loadVectors(t)
	path := filepath.Join(t.TempDir(), "chain.json")
	s, err := Open(path, g)
	if err != nil {
		t.Fatal(err)
	}
	genesis := s.Status().Tip
	tx := storeTx(t, genesis, 3)
	a := storeBlock(t, s, genesis, []protocol.Transfer{tx}, nil, 1)
	addStoreBlock(t, s, a)
	b := storeBlock(t, s, genesis, nil, nil, 2)
	addStoreBlock(t, s, b)
	child := storeBlock(t, s, b.Header.Hash(), nil, nil, 2)
	addStoreBlock(t, s, child)
	pending := s.Pending()
	if len(pending) != 1 || pending[0] != tx || s.Account(tx.Sender).Balance != 100 {
		t.Fatal("executable displaced transfer missing")
	}
	reopened, err := Open(path, g)
	if err != nil || len(reopened.Pending()) != 1 || reopened.Pending()[0] != tx {
		t.Fatal("pending transfer lost on restart", err)
	}
	next := storeBlock(t, reopened, reopened.Status().Tip, nil, nil, 2)
	if len(next.Transfers) != 1 {
		t.Fatal("pending transfer not selected for next candidate")
	}
	addStoreBlock(t, reopened, next)
	if len(reopened.Pending()) != 0 || reopened.Account(tx.Sender).Balance != 97 {
		t.Fatal("reconfirmed transaction remained pending")
	}
}

func TestStoreRejectsInvalidAndFailedWritesAtomically(t *testing.T) {
	_, g := loadVectors(t)
	path := filepath.Join(t.TempDir(), "chain.json")
	s, err := Open(path, g)
	if err != nil {
		t.Fatal(err)
	}
	before := s.Status()
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b := storeBlock(t, s, before.Tip, nil, nil, 1)
	bad := b
	bad.Header.ParentHash = protocol.Hash{0: 99}
	if err := s.Add(bad); err == nil {
		t.Fatal("accepted unknown parent")
	}
	bad = b
	bad.Header.TransactionsHash[0] ^= 1
	if err := s.Add(bad); err == nil {
		t.Fatal("accepted commitment mismatch")
	}
	if s.Status() != before {
		t.Fatal("invalid input changed store")
	}
	s.path = filepath.Join(t.TempDir(), "absent", "chain.json")
	if err := s.Add(b); err == nil {
		t.Fatal("expected snapshot write failure")
	}
	if s.Status() != before {
		t.Fatal("failed persistence changed active state")
	}
	actual, err := os.ReadFile(path)
	if err != nil || string(actual) != string(original) {
		t.Fatal("failed persistence changed disk", err)
	}
	s.path = path
	addStoreBlock(t, s, b)
	addStoreBlock(t, s, b)
	if s.Status().Blocks != 1 {
		t.Fatal("duplicate block not idempotent")
	}
}

func TestStoreRejectsCorruptSnapshots(t *testing.T) {
	_, g := loadVectors(t)
	path := filepath.Join(t.TempDir(), "chain.json")
	s, err := Open(path, g)
	if err != nil {
		t.Fatal(err)
	}
	b := storeBlock(t, s, s.Status().Tip, nil, nil, 1)
	addStoreBlock(t, s, b)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tip", "block", "genesis", "duplicate"} {
		t.Run(name, func(t *testing.T) {
			var data snapshot
			if err := json.Unmarshal(raw, &data); err != nil {
				t.Fatal(err)
			}
			switch name {
			case "tip":
				data.Tip = s.active.ChainID().String()
			case "block":
				data.Blocks[0] = "00"
			case "genesis":
				data.Genesis = "00"
			case "duplicate":
				data.Blocks = append(data.Blocks, data.Blocks[0])
			}
			encoded, err := json.Marshal(data)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, encoded, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Open(path, g); err == nil {
				t.Fatal("accepted corrupt snapshot")
			}
		})
	}
}

func TestStorePendingPersistenceAndCorruption(t *testing.T) {
	_, genesis := loadVectors(t)
	path := filepath.Join(t.TempDir(), "chain.json")
	store, err := Open(path, genesis)
	if err != nil {
		t.Fatal(err)
	}
	tx := storeTx(t, store.Status().Tip, 3)
	originalPath := store.path
	store.path = filepath.Join(t.TempDir(), "missing", "chain.json")
	if err := store.Submit(tx); err == nil || len(store.Pending()) != 0 {
		t.Fatal("failed submit persisted in memory")
	}
	store.path = originalPath
	if err := store.Submit(tx); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var data snapshot
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	data.Pending = append(data.Pending, data.Pending[0])
	encoded, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, encoded, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, genesis); err == nil {
		t.Fatal("accepted duplicate pending record")
	}
}

func TestPendingTargetUpdatePersistence(t *testing.T) {
	v, genesis := loadVectors(t)
	path := filepath.Join(t.TempDir(), "chain.json")
	store, err := Open(path, genesis)
	if err != nil {
		t.Fatal(err)
	}
	update, err := protocol.DecodeTargetUpdate(unhex(t, v.Updates["maximum_target"].Raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SubmitUpdate(update); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path, genesis)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.PendingUpdate() == nil || *reopened.PendingUpdate() != update {
		t.Fatal("pending target update lost on restart")
	}
	b := storeBlock(t, reopened, reopened.Status().Tip, nil, nil, 9)
	if b.Update == nil || *b.Update != update {
		t.Fatal("candidate omitted pending update")
	}
	addStoreBlock(t, reopened, b)
	if reopened.PendingUpdate() != nil || reopened.Status().Target != update.NewTarget {
		t.Fatal("update not activated/cleared")
	}
	restarted, err := Open(path, genesis)
	if err != nil || restarted.PendingUpdate() != nil || restarted.Status() != reopened.Status() {
		t.Fatal("mined target update recovery failed", err)
	}
}
