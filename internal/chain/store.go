// Store tracks competing valid branches and persists canonical history snapshots.
package chain

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"brockchain/internal/protocol"
	"brockchain/internal/state"
)

const MaxPending = 10000

var ErrPersistence = errors.New("chain snapshot persistence failed")

type record struct {
	raw    []byte
	parent protocol.Hash
	work   *big.Int
}

// Store serializes access within one process. A disk path must have one owner.
type Store struct {
	mu            sync.Mutex
	genesis       protocol.Genesis
	blocks        map[protocol.Hash]record
	order         []protocol.Hash
	active        *Chain
	pending       []protocol.Transfer
	path          string
	pendingUpdate *protocol.TargetUpdate
}

func NewStore(genesis protocol.Genesis) (*Store, error) {
	raw, err := genesis.MarshalBinary()
	if err != nil {
		return nil, err
	}
	// Detach the caller's allocation slice.
	owned, err := protocol.DecodeGenesis(raw)
	if err != nil {
		return nil, err
	}
	active, err := New(owned)
	if err != nil {
		return nil, err
	}
	return &Store{genesis: owned, active: active, blocks: make(map[protocol.Hash]record)}, nil
}

func BlockWork(target protocol.Hash) *big.Int {
	denominator := new(big.Int).SetBytes(target[:])
	denominator.Add(denominator, big.NewInt(1))
	return new(big.Int).Div(new(big.Int).Lsh(big.NewInt(1), 256), denominator)
}

type Status struct {
	ChainID        protocol.Hash
	UpdateSequence uint64
	Tip            protocol.Hash
	Height         uint64
	Target         protocol.Hash
	Chainwork      string
	Blocks         int
	Pending        int
}

func (s *Store) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Status{
		ChainID:        s.active.ChainID(),
		UpdateSequence: s.active.sequence,
		Tip:            s.active.tip,
		Height:         s.active.height,
		Target:         s.active.target,
		Chainwork:      s.work(s.active.tip).String(),
		Blocks:         len(s.blocks),
		Pending:        len(s.pending),
	}
}

func (s *Store) Account(address protocol.Address) state.Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active.Account(address)
}

func (s *Store) work(hash protocol.Hash) *big.Int {
	if hash == s.active.ChainID() {
		return new(big.Int)
	}
	return new(big.Int).Set(s.blocks[hash].work)
}

func (s *Store) history(tip protocol.Hash) ([][]byte, error) {
	var reverse [][]byte
	for tip != s.active.ChainID() {
		entry, exists := s.blocks[tip]
		if !exists {
			return nil, errors.New("unknown block or parent")
		}
		reverse = append(reverse, entry.raw)
		tip = entry.parent
	}
	history := make([][]byte, len(reverse))
	for i := range reverse {
		history[len(reverse)-1-i] = reverse[i]
	}
	return history, nil
}

func (s *Store) at(tip protocol.Hash) (*Chain, error) {
	if tip == s.active.tip {
		copy := *s.active
		return &copy, nil
	}
	history, err := s.history(tip)
	if err != nil {
		return nil, err
	}
	return Replay(s.genesis, history)
}

// CandidateAt permits explicit mining on any known valid parent.
func (s *Store) CandidateAt(parent protocol.Hash, miner protocol.Address, update *protocol.TargetUpdate) (protocol.Block, protocol.Hash, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.at(parent)
	if err != nil {
		return protocol.Block{}, protocol.Hash{}, err
	}
	if update == nil && parent == s.active.tip {
		update = s.pendingUpdate
	}
	b, err := c.Candidate(miner, s.pending, update)
	return b, c.Target(), err
}

func (s *Store) Block(hash protocol.Hash) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.blocks[hash]
	return bytes.Clone(entry.raw), ok
}

func (s *Store) Pending() []protocol.Transfer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]protocol.Transfer(nil), s.pending...)
}

func (s *Store) staged() *Store {
	next := &Store{
		genesis:       s.genesis,
		active:        s.active,
		path:          s.path,
		blocks:        make(map[protocol.Hash]record, len(s.blocks)),
		order:         append([]protocol.Hash(nil), s.order...),
		pending:       append([]protocol.Transfer(nil), s.pending...),
		pendingUpdate: s.pendingUpdate,
	}
	for hash, entry := range s.blocks {
		next.blocks[hash] = entry
	}
	return next
}

func (s *Store) commit(next *Store) error {
	if err := next.persist(); err != nil {
		return fmt.Errorf("%w: %w", ErrPersistence, err)
	}
	s.blocks, s.order, s.active, s.pending = next.blocks, next.order, next.active, next.pending
	s.pendingUpdate = next.pendingUpdate
	return nil
}

// Add validates against the referenced parent, retains side branches, and switches
// only when the new branch has strictly greater accumulated work.
func (s *Store) Add(block protocol.Block) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Canonical decoding also detaches caller-owned pointers and transfer slices.
	raw, err := block.MarshalBinary()
	if err != nil {
		return err
	}
	owned, err := protocol.DecodeBlock(raw)
	if err != nil {
		return err
	}
	hash := owned.Header.Hash()
	if existing, ok := s.blocks[hash]; ok {
		if !bytes.Equal(existing.raw, raw) {
			return errors.New("known header with different body")
		}
		return nil
	}
	parent, err := s.at(owned.Header.ParentHash)
	if err != nil {
		return err
	}
	work := new(big.Int).Add(s.work(parent.tip), BlockWork(parent.target))
	if err := parent.Append(owned); err != nil {
		return err
	}

	next := s.staged()
	next.blocks[hash] = record{raw: raw, parent: owned.Header.ParentHash, work: work}
	next.order = append(next.order, hash)
	if work.Cmp(s.work(s.active.tip)) > 0 {
		oldHistory, err := s.history(s.active.tip)
		if err != nil {
			return err
		}
		next.active = parent
		next.pendingUpdate = nil
		candidates := append([]protocol.Transfer(nil), s.pending...)
		for _, raw := range oldHistory {
			b, err := protocol.DecodeBlock(raw)
			if err != nil {
				return err
			}
			candidates = append(candidates, b.Transfers...)
		}
		if err := next.rebuildPending(candidates); err != nil {
			return err
		}
	}
	return s.commit(next)
}

func (s *Store) Submit(tx protocol.Transfer) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := tx.ID()
	if err != nil {
		return err
	}
	for _, existing := range s.pending {
		existingID, err := existing.ID()
		if err != nil {
			return err
		}
		if id == existingID {
			return nil
		}
		if tx.Sender == existing.Sender && tx.Nonce == existing.Nonce {
			return errors.New("pending sender nonce already occupied")
		}
	}
	if len(s.pending) >= MaxPending {
		return errors.New("mempool full")
	}
	if err := s.active.state.Clone().Apply(tx); err != nil {
		return err
	}
	next := s.staged()
	next.pending = append(next.pending, tx)
	return s.commit(next)
}

func (s *Store) rebuildPending(candidates []protocol.Transfer) error {
	history, err := s.history(s.active.tip)
	if err != nil {
		return err
	}
	confirmed := make(map[protocol.Hash]bool)
	for _, raw := range history {
		block, err := protocol.DecodeBlock(raw)
		if err != nil {
			return err
		}
		for _, tx := range block.Transfers {
			id, err := tx.ID()
			if err != nil {
				return err
			}
			confirmed[id] = true
		}
	}
	type entry struct {
		id protocol.Hash
		tx protocol.Transfer
	}
	ordered := make([]entry, 0, len(candidates))
	seen := make(map[protocol.Hash]bool)
	for _, tx := range candidates {
		id, err := tx.ID()
		if err != nil || confirmed[id] || seen[id] {
			continue
		}
		seen[id] = true
		ordered = append(ordered, entry{id, tx})
	}
	sort.Slice(ordered, func(i, j int) bool { return bytes.Compare(ordered[i].id[:], ordered[j].id[:]) < 0 })
	s.pending = nil
	scratch := s.active.state.Clone()
	for len(ordered) > 0 && len(s.pending) < MaxPending {
		before := len(s.pending)
		skipped := ordered[:0]
		for _, candidate := range ordered {
			if err := scratch.Apply(candidate.tx); err != nil {
				skipped = append(skipped, candidate)
				continue
			}
			s.pending = append(s.pending, candidate.tx)
			if len(s.pending) == MaxPending {
				break
			}
		}
		if before == len(s.pending) {
			break
		}
		ordered = skipped
	}
	return nil
}

// snapshot preserves parent-first arrival order, including tie decisions.
type snapshot struct {
	Version      int      `json:"version"`
	Genesis      string   `json:"genesis"`
	Blocks       []string `json:"blocks"`
	Tip          string   `json:"tip"`
	Pending      []string `json:"pending"`
	TargetUpdate string   `json:"target_update,omitempty"`
}

func (s *Store) persist() error {
	if s.path == "" {
		return nil
	}
	genesis, err := s.genesis.MarshalBinary()
	if err != nil {
		return err
	}
	data := snapshot{Version: 1, Genesis: hex.EncodeToString(genesis), Tip: s.active.tip.String()}
	for _, hash := range s.order {
		data.Blocks = append(data.Blocks, hex.EncodeToString(s.blocks[hash].raw))
	}
	for _, tx := range s.pending {
		raw, err := tx.MarshalBinary()
		if err != nil {
			return err
		}
		data.Pending = append(data.Pending, hex.EncodeToString(raw))
	}
	if s.pendingUpdate != nil {
		raw, err := s.pendingUpdate.MarshalBinary()
		if err != nil {
			return err
		}
		data.TargetUpdate = hex.EncodeToString(raw)
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(s.path), ".brockchain-*")
	if err != nil {
		return err
	}
	name := file.Name()
	defer os.Remove(name)
	defer file.Close()
	if _, err = file.Write(encoded); err != nil {
		return err
	}
	if err = file.Sync(); err != nil {
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	return os.Rename(name, s.path)
}

// Open revalidates every saved branch and checks the saved fork-choice result.
// The directory must exist. One process owns a path at a time.
func Open(path string, genesis protocol.Genesis) (*Store, error) {
	if path == "" {
		return nil, errors.New("empty store path")
	}
	s, err := NewStore(genesis)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		s.path = path
		if err := s.persist(); err != nil {
			return nil, err
		}
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var data snapshot
	if err = json.Unmarshal(raw, &data); err != nil {
		return nil, err
	}
	expected, err := genesis.MarshalBinary()
	if err != nil {
		return nil, err
	}
	stored, err := hex.DecodeString(data.Genesis)
	if err != nil || !bytes.Equal(expected, stored) || data.Version != 1 {
		return nil, errors.New("store genesis or version mismatch")
	}
	for i, text := range data.Blocks {
		raw, err := hex.DecodeString(text)
		if err != nil {
			return nil, fmt.Errorf("stored block %d: %w", i, err)
		}
		block, err := protocol.DecodeBlock(raw)
		if err != nil {
			return nil, fmt.Errorf("stored block %d: %w", i, err)
		}
		if _, exists := s.blocks[block.Header.Hash()]; exists {
			return nil, errors.New("duplicate stored block")
		}
		if err := s.Add(block); err != nil {
			return nil, fmt.Errorf("stored block %d: %w", i, err)
		}
	}
	if s.active.tip.String() != data.Tip {
		return nil, errors.New("saved tip disagrees with validated fork choice")
	}
	if len(data.Pending) > MaxPending {
		return nil, errors.New("too many stored pending transfers")
	}
	s.pending = nil
	scratch := s.active.state.Clone()
	seen := make(map[protocol.Hash]bool)
	for _, text := range data.Pending {
		raw, err := hex.DecodeString(text)
		if err != nil {
			return nil, err
		}
		tx, err := protocol.DecodeTransfer(raw)
		if err != nil {
			return nil, err
		}
		id, err := tx.ID()
		if err != nil {
			return nil, err
		}
		if seen[id] {
			return nil, errors.New("duplicate stored pending transfer")
		}
		if err := scratch.Apply(tx); err != nil {
			return nil, fmt.Errorf("invalid stored pending transfer: %w", err)
		}
		seen[id] = true
		s.pending = append(s.pending, tx)
	}
	if data.TargetUpdate != "" {
		raw, err := hex.DecodeString(data.TargetUpdate)
		if err != nil {
			return nil, err
		}
		update, err := protocol.DecodeTargetUpdate(raw)
		if err != nil {
			return nil, err
		}
		if err := s.active.validateUpdate(&update); err != nil {
			return nil, err
		}
		s.pendingUpdate = &update
	}
	s.path = path
	return s, nil
}

// Inventory returns a bounded, height-ordered segment of a known branch.
func (s *Store) Inventory(tip protocol.Hash, start uint64, limit int) ([]protocol.Hash, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit < 1 || limit > 128 {
		return nil, errors.New("inventory limit must be between 1 and 128")
	}
	history, err := s.history(tip)
	if err != nil {
		return nil, err
	}
	result := make([]protocol.Hash, 0, limit)
	if start == 0 {
		result = append(result, s.active.ChainID())
		start++
	}
	for start <= uint64(len(history)) && len(result) < limit {
		block, err := protocol.DecodeBlock(history[start-1])
		if err != nil {
			return nil, err
		}
		result = append(result, block.Header.Hash())
		start++
	}
	return result, nil
}

func (s *Store) Known(hash protocol.Hash) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, exists := s.blocks[hash]
	return exists || hash == s.active.ChainID()
}

func (s *Store) HasTransfer(id protocol.Hash) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, tx := range s.pending {
		known, err := tx.ID()
		if err == nil && known == id {
			return true
		}
	}
	history, err := s.history(s.active.tip)
	if err != nil {
		return false
	}
	for _, raw := range history {
		block, err := protocol.DecodeBlock(raw)
		if err != nil {
			return false
		}
		for _, tx := range block.Transfers {
			known, err := tx.ID()
			if err == nil && known == id {
				return true
			}
		}
	}
	return false
}

// PendingUpdate returns a detached copy of the current tip's signed target update.
func (s *Store) PendingUpdate() *protocol.TargetUpdate {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingUpdate == nil {
		return nil
	}
	copy := *s.pendingUpdate
	return &copy
}

func (s *Store) SubmitUpdate(update protocol.TargetUpdate) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.active.validateUpdate(&update); err != nil {
		return err
	}
	if s.pendingUpdate != nil {
		if *s.pendingUpdate == update {
			return nil
		}
		return errors.New("a target update is already pending for this tip")
	}
	next := s.staged()
	next.pendingUpdate = &update
	return s.commit(next)
}
