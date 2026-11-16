package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"brockchain/internal/chain"
	"brockchain/internal/protocol"
	"brockchain/internal/wallet"
)

func forkDemo() error {
	alice, err := wallet.New()
	if err != nil {
		return err
	}
	bob, err := wallet.New()
	if err != nil {
		return err
	}
	miner, err := wallet.New()
	if err != nil {
		return err
	}
	genesis := protocol.Genesis{
		Authority:   alice.Address(),
		Allocations: []protocol.Allocation{{Address: alice.Address(), Balance: 100}},
	}
	dir, err := os.MkdirTemp("", "brockchain-fork-demo-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "chain.json")
	store, err := chain.Open(path, genesis)
	if err != nil {
		return err
	}
	root := store.Status().Tip
	first, err := alice.Transfer(root, bob.Address(), 3, 0, "branch A")
	if err != nil {
		return err
	}
	second, err := alice.Transfer(root, bob.Address(), 5, 0, "branch B")
	if err != nil {
		return err
	}

	mine := func(parent protocol.Hash, transfers []protocol.Transfer) (protocol.Block, error) {
		candidate, target, err := store.CandidateAt(parent, miner.Address(), nil)
		if err != nil {
			return protocol.Block{}, err
		}
		candidate.Transfers = transfers
		candidate.Header.TransactionsHash, candidate.Header.TargetUpdateHash, err = candidate.Commitments()
		if err != nil {
			return protocol.Block{}, err
		}
		return chain.Mine(context.Background(), candidate, target)
	}
	a, err := mine(root, []protocol.Transfer{first})
	if err != nil {
		return err
	}
	b, err := mine(root, []protocol.Transfer{second})
	if err != nil {
		return err
	}
	if err := store.Add(a); err != nil {
		return err
	}
	if err := store.Add(b); err != nil {
		return err
	}
	fmt.Printf("Two valid height-one branches. Retained first-seen A: %s\n", store.Status().Tip)
	fmt.Printf("Branch A balances: Alice=%d, Bob=%d\n", store.Account(alice.Address()).Balance, store.Account(bob.Address()).Balance)
	child, err := mine(b.Header.Hash(), nil)
	if err != nil {
		return err
	}
	if err := store.Add(child); err != nil {
		return err
	}
	status := store.Status()
	fmt.Printf("Extended B wins: height=%d, work=%s, tip=%s\n", status.Height, status.Chainwork, status.Tip)
	fmt.Printf("Reorganized balances: Alice=%d, Bob=%d; pending=%d\n", store.Account(alice.Address()).Balance, store.Account(bob.Address()).Balance, status.Pending)

	reopened, err := chain.Open(path, genesis)
	if err != nil {
		return err
	}
	if reopened.Status() != status || reopened.Account(alice.Address()) != store.Account(alice.Address()) ||
		reopened.Account(bob.Address()) != store.Account(bob.Address()) {
		return errors.New("restart changed selected history or balances")
	}
	if _, ok := reopened.Block(a.Header.Hash()); !ok {
		return errors.New("restart lost competing branch")
	}
	fmt.Printf("Reopened snapshot: same tip and balances; all %d blocks retained\n", reopened.Status().Blocks)
	return nil
}
