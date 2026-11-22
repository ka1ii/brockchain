package peer

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"brockchain/internal/chain"
	"brockchain/internal/protocol"
)

const MaxMessageBytes = 1024 * 1024
const SyncBatch = 1000

type announcement struct {
	path string
	body []byte
}
type syncProgress struct {
	next uint64
	last protocol.Hash
}
type inventory struct {
	Hashes []string `json:"hashes"`
}
type blockMessage struct {
	Block string `json:"block"`
}
type transactionMessage struct {
	Transaction string `json:"transaction"`
}
type pendingMessage struct {
	Update       string   `json:"update,omitempty"`
	Transactions []string `json:"transactions"`
	Next         int      `json:"next"`
}

func mustHash(text string) protocol.Hash {
	hash, _ := protocol.ParseHash(text) // Only called after validated status parsing.
	return hash
}

func (n *Node) getJSON(ctx context.Context, address, path string, limit int, result any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address+path, nil)
	if err != nil {
		return err
	}
	response, err := n.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: HTTP %d", path, response.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, int64(limit+1)))
	if err != nil {
		return err
	}
	if len(raw) > limit {
		return errors.New("peer response exceeds size limit")
	}
	return json.Unmarshal(raw, result)
}

func (n *Node) enqueue(path string, value any) {
	raw, err := json.Marshal(value)
	if err != nil {
		n.logger.Error("could not encode announcement", "path", path, "error", err)
		return
	}
	select {
	case n.outbound <- announcement{path, raw}:
	default: // Periodic history and mempool reconciliation recovers dropped announcements.
		n.logger.Warn("relay queue full; periodic synchronization will retry", "path", path)
	}
}

func (n *Node) notify() {
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

func (n *Node) relay(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case message := <-n.outbound:
			var wg sync.WaitGroup
			slots := make(chan struct{}, 4)
			for _, p := range n.Peers() {
				select {
				case slots <- struct{}{}:
				case <-ctx.Done():
					wg.Wait()
					return
				}
				wg.Add(1)
				go func(address string) {
					defer wg.Done()
					defer func() { <-slots }()
					request, err := http.NewRequestWithContext(ctx, http.MethodPost, address+message.path, bytes.NewReader(message.body))
					if err != nil {
						return
					}
					request.Header.Set("Content-Type", "application/json")
					response, err := n.client.Do(request)
					if err != nil {
						if ctx.Err() == nil {
							n.logger.Debug("relay failed", "peer", address, "path", message.path, "error", err)
						}
						return
					}
					io.Copy(io.Discard, io.LimitReader(response.Body, MaxStatusBytes))
					response.Body.Close()
					n.logger.Debug("announcement relayed", "peer", address, "path", message.path, "status", response.StatusCode)
				}(p.URL)
			}
			wg.Wait()
		}
	}
}

func (n *Node) acceptTransaction(tx protocol.Transfer) (added bool, err error) {
	defer func() { n.logRejection("transaction", err, "sender", tx.Sender.String(), "nonce", tx.Nonce) }()
	n.operations.Lock()
	defer n.operations.Unlock()
	id, err := tx.ID()
	if err != nil {
		return false, err
	}
	if err := tx.Verify(n.chainID); err != nil {
		return false, err
	}
	if n.store.HasTransfer(id) {
		n.logger.Debug("duplicate transaction ignored", "transaction_id", id.String())
		return false, nil
	}
	if err := n.store.Submit(tx); err != nil {
		return false, err
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		return false, err
	}
	n.enqueue("/v1/transactions", transactionMessage{hex.EncodeToString(raw)})
	n.logger.Info("transaction accepted", "transaction_id", id.String(), "sender", tx.Sender.String(), "recipient", tx.Recipient.String(), "amount", tx.Amount, "nonce", tx.Nonce, "pending", n.store.Status().Pending)
	return true, nil
}

func (n *Node) acceptBlock(block protocol.Block) (added bool, err error) {
	defer func() {
		n.logRejection("block", err, "height", block.Header.Height, "block", block.Header.Hash().String())
	}()
	n.operations.Lock()
	defer n.operations.Unlock()
	hash := block.Header.Hash()
	if raw, ok := n.store.Block(hash); ok {
		incoming, err := block.MarshalBinary()
		if err != nil {
			return false, err
		}
		if !bytes.Equal(raw, incoming) {
			return false, errors.New("known header with different body")
		}
		n.logger.Debug("duplicate block ignored", "block", hash.String(), "height", block.Header.Height)
		return false, nil
	}
	before := n.store.Status()
	if err := n.store.Add(block); err != nil {
		return false, err
	}
	raw, err := block.MarshalBinary()
	if err != nil {
		return false, err
	}
	n.enqueue("/v1/blocks", blockMessage{hex.EncodeToString(raw)})
	after := n.store.Status()
	event := "side branch retained"
	if after.Tip != before.Tip {
		event = "chain advanced"
		if block.Header.ParentHash != before.Tip {
			event = "chain reorganized"
		}
	}
	n.logger.Info(event, "block", hash.String(), "height", block.Header.Height, "transactions", len(block.Transfers), "previous_tip", before.Tip.String(), "tip", after.Tip.String(), "active_height", after.Height, "chainwork", after.Chainwork, "pending", after.Pending, "target", after.Target.String())
	return true, nil
}

func (n *Node) addRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/target-updates", func(w http.ResponseWriter, r *http.Request) {
		var message updateMessage
		if !readJSON(w, r, &message) {
			return
		}
		raw, err := hex.DecodeString(message.Update)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		update, err := protocol.DecodeTargetUpdate(raw)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if update.ChainID != n.chainID {
			http.Error(w, "wrong chain ID", 400)
			return
		}
		if update.ParentHash != n.store.Status().Tip {
			http.Error(w, "target update refers to a different tip", 409)
			return
		}
		added, err := n.acceptUpdate(update)
		if err != nil {
			admissionError(w, err)
			return
		}
		code := 200
		if added {
			code = 202
		}
		writeJSON(w, code, map[string]string{"status": "accepted"})
	})
	mux.HandleFunc("GET /v1/accounts/{address}", func(w http.ResponseWriter, r *http.Request) {
		address, err := protocol.ParseAddress(r.PathValue("address"))
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		account := n.store.Account(address)
		writeJSON(w, 200, map[string]string{"address": address.String(), "balance": strconv.FormatUint(account.Balance, 10), "next_nonce": strconv.FormatUint(account.NextNonce, 10)})
	})
	mux.HandleFunc("GET /v1/blocks/{hash}", func(w http.ResponseWriter, r *http.Request) {
		hash, err := protocol.ParseHash(r.PathValue("hash"))
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		raw, ok := n.store.Block(hash)
		if !ok {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, 200, blockMessage{hex.EncodeToString(raw)})
	})
	mux.HandleFunc("GET /v1/chain", func(w http.ResponseWriter, r *http.Request) {
		tip, err := protocol.ParseHash(r.URL.Query().Get("tip"))
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		start, err := strconv.ParseUint(r.URL.Query().Get("start"), 10, 64)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
		if err != nil || limit < 1 || limit > 128 {
			http.Error(w, "invalid inventory limit", 400)
			return
		}
		hashes, err := n.store.Inventory(tip, start, limit)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		response := inventory{Hashes: make([]string, 0, len(hashes))}
		for _, hash := range hashes {
			response.Hashes = append(response.Hashes, hash.String())
		}
		writeJSON(w, 200, response)
	})
	mux.HandleFunc("GET /v1/pending", func(w http.ResponseWriter, r *http.Request) {
		offset := 0
		if text := r.URL.Query().Get("offset"); text != "" {
			var err error
			offset, err = strconv.Atoi(text)
			if err != nil || offset < 0 {
				http.Error(w, "invalid pending offset", 400)
				return
			}
		}
		pending := n.store.Pending()
		response := pendingMessage{Transactions: []string{}}
		if update := n.store.PendingUpdate(); update != nil {
			raw, err := update.MarshalBinary()
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			response.Update = hex.EncodeToString(raw)
		}
		if offset < len(pending) {
			end := min(offset+128, len(pending))
			for _, tx := range pending[offset:end] {
				raw, err := tx.MarshalBinary()
				if err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
				response.Transactions = append(response.Transactions, hex.EncodeToString(raw))
			}
			if end < len(pending) {
				response.Next = end
			}
		}
		writeJSON(w, 200, response)
	})
	mux.HandleFunc("POST /v1/transactions", func(w http.ResponseWriter, r *http.Request) {
		var message transactionMessage
		if !readJSON(w, r, &message) {
			return
		}
		raw, err := hex.DecodeString(message.Transaction)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		tx, err := protocol.DecodeTransfer(raw)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		added, err := n.acceptTransaction(tx)
		if err != nil {
			admissionError(w, err)
			return
		}
		code := http.StatusOK
		if added {
			code = http.StatusAccepted
		}
		id, _ := tx.ID()
		writeJSON(w, code, map[string]string{"transaction_id": id.String()})
	})
	mux.HandleFunc("POST /v1/blocks", func(w http.ResponseWriter, r *http.Request) {
		var message blockMessage
		if !readJSON(w, r, &message) {
			return
		}
		raw, err := hex.DecodeString(message.Block)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		block, err := protocol.DecodeBlock(raw)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if block.Header.ChainID != n.chainID {
			http.Error(w, "wrong chain ID", 400)
			return
		}
		if !n.store.Known(block.Header.ParentHash) {
			n.logger.Debug("block awaiting ancestors", "block", block.Header.Hash().String(), "parent", block.Header.ParentHash.String())
			n.mu.Lock()
			if len(n.orphans) < 64 {
				n.orphans[block.Header.Hash()] = block
			}
			n.mu.Unlock()
			n.notify()
			http.Error(w, "unknown parent; scheduled ancestor fetch", 409)
			return
		}
		added, err := n.acceptBlock(block)
		if err != nil {
			admissionError(w, err)
			return
		}
		code := http.StatusOK
		if added {
			code = http.StatusAccepted
		}
		writeJSON(w, code, map[string]string{"block_hash": block.Header.Hash().String()})
	})
}

func writeJSON(w http.ResponseWriter, code int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(value)
}

func readJSON(w http.ResponseWriter, r *http.Request, value any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, MaxMessageBytes)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(value); err != nil {
		var limit *http.MaxBytesError
		code := 400
		if errors.As(err, &limit) {
			code = 413
		}
		http.Error(w, err.Error(), code)
		return false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		http.Error(w, "expected one JSON object", 400)
		return false
	}
	return true
}

// syncTo verifies an immutable branch inventory and imports ancestors forward.
func (n *Node) syncTo(ctx context.Context, address, tipText string) error {
	n.syncMu.Lock()
	defer n.syncMu.Unlock()
	tip, err := protocol.ParseHash(tipText)
	if err != nil {
		return err
	}
	if n.store.Known(tip) {
		n.logger.Debug("peer tip already known", "peer", address, "tip", tip.String())
		return nil
	}
	started := time.Now()
	progress := n.progress[address]
	if progress.next == 0 {
		progress = syncProgress{1, n.chainID}
	}
	if progress.next > 1 {
		var previous inventory
		path := fmt.Sprintf("/v1/chain?tip=%s&start=%d&limit=1", tip, progress.next-1)
		if err := n.getJSON(ctx, address, path, MaxStatusBytes, &previous); err != nil {
			return err
		}
		if len(previous.Hashes) != 1 || previous.Hashes[0] != progress.last.String() {
			progress = syncProgress{1, n.chainID}
		}
	}
	n.logger.Info("synchronization started", "peer", address, "remote_tip", tip.String(), "start_height", progress.next)
	imported := 0
	for imported < SyncBatch {
		var page inventory
		path := fmt.Sprintf("/v1/chain?tip=%s&start=%d&limit=%d", tip, progress.next, min(128, SyncBatch-imported))
		if err := n.getJSON(ctx, address, path, MaxStatusBytes, &page); err != nil {
			return err
		}
		if len(page.Hashes) == 0 || len(page.Hashes) > min(128, SyncBatch-imported) {
			return errors.New("invalid branch inventory length")
		}
		for _, text := range page.Hashes {
			hash, err := protocol.ParseHash(text)
			if err != nil {
				return err
			}
			raw, exists := n.store.Block(hash)
			if !exists {
				n.logger.Debug("fetching block", "peer", address, "block", text, "height", progress.next)
				var message blockMessage
				if err := n.getJSON(ctx, address, "/v1/blocks/"+text, MaxMessageBytes, &message); err != nil {
					return err
				}
				raw, err = hex.DecodeString(message.Block)
				if err != nil {
					return err
				}
			}
			block, err := protocol.DecodeBlock(raw)
			if err != nil {
				return err
			}
			if block.Header.Hash() != hash || block.Header.ParentHash != progress.last || block.Header.Height != progress.next {
				return errors.New("branch inventory does not match block ancestry")
			}
			if _, err := n.acceptBlock(block); err != nil {
				return err
			}
			imported++
			progress.last = hash
			if hash == tip {
				delete(n.progress, address)
				n.logger.Info("synchronization completed", "peer", address, "remote_tip", tip.String(), "processed_blocks", imported, "duration", time.Since(started))
				return nil
			}
			if progress.next == ^uint64(0) {
				return errors.New("sync height overflow")
			}
			progress.next++
			n.progress[address] = progress
		}
	}
	n.logger.Info("synchronization batch completed", "peer", address, "processed_blocks", imported, "next_height", progress.next, "duration", time.Since(started))
	n.notify() // Continue a bounded batch without waiting for the next five-second tick.
	return nil
}

func (n *Node) syncPending(ctx context.Context, address string) error {
	n.syncMu.Lock()
	defer n.syncMu.Unlock()
	var message pendingMessage
	offset := n.pendingOffsets[address]
	if err := n.getJSON(ctx, address, fmt.Sprintf("/v1/pending?offset=%d", offset), MaxMessageBytes, &message); err != nil {
		return err
	}
	if len(message.Transactions) > 128 || message.Next < 0 || message.Next > 10000 {
		return errors.New("invalid pending page")
	}
	for _, text := range message.Transactions {
		raw, err := hex.DecodeString(text)
		if err != nil {
			return err
		}
		tx, err := protocol.DecodeTransfer(raw)
		if err != nil {
			return err
		}
		// Local state or a conflicting first-seen transaction may reject admission.
		if _, err := n.acceptTransaction(tx); errors.Is(err, chain.ErrPersistence) {
			return err
		}
	}
	if message.Update != "" {
		raw, err := hex.DecodeString(message.Update)
		if err != nil {
			return err
		}
		update, err := protocol.DecodeTargetUpdate(raw)
		if err != nil {
			return err
		}
		if _, err := n.acceptUpdate(update); errors.Is(err, chain.ErrPersistence) {
			return err
		}
	}
	n.pendingOffsets[address] = message.Next
	n.logger.Debug("pending pool reconciled", "peer", address, "received", len(message.Transactions), "next_offset", message.Next)
	return nil
}

// SubmitTransaction sends a signed offline transaction to a configured HTTP origin.
func SubmitTransaction(ctx context.Context, address string, tx protocol.Transfer) error {
	address, err := normalize(address)
	if err != nil {
		return err
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		return err
	}
	body, err := json.Marshal(transactionMessage{hex.EncodeToString(raw)})
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address+"/v1/transactions", bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return errors.New("redirect rejected") }}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != 200 && response.StatusCode != 202 {
		message, _ := io.ReadAll(io.LimitReader(response.Body, MaxStatusBytes))
		return fmt.Errorf("transaction rejected: HTTP %d: %s", response.StatusCode, message)
	}
	return nil
}

type updateMessage struct {
	Update string `json:"update"`
}

func (n *Node) acceptUpdate(update protocol.TargetUpdate) (added bool, err error) {
	defer func() {
		n.logRejection("authority update", err, "parent", update.ParentHash.String(), "sequence", update.Sequence)
	}()
	n.operations.Lock()
	defer n.operations.Unlock()
	if existing := n.store.PendingUpdate(); existing != nil && *existing == update {
		return false, nil
	}
	if err := n.store.SubmitUpdate(update); err != nil {
		return false, err
	}
	raw, err := update.MarshalBinary()
	if err != nil {
		return false, err
	}
	n.enqueue("/v1/target-updates", updateMessage{hex.EncodeToString(raw)})
	n.logger.Info("authority update accepted", "parent", update.ParentHash.String(), "sequence", update.Sequence, "target", update.NewTarget.String())
	return true, nil
}

func (n *Node) recoverOrphans(ctx context.Context, address string) {
	n.mu.Lock()
	blocks := make([]protocol.Block, 0, len(n.orphans))
	for _, block := range n.orphans {
		blocks = append(blocks, block)
	}
	n.mu.Unlock()
	for i, block := range blocks {
		if i == 4 {
			return
		}
		if !n.store.Known(block.Header.ParentHash) {
			if err := n.syncTo(ctx, address, block.Header.ParentHash.String()); err != nil {
				continue
			}
		}
		if n.store.Known(block.Header.ParentHash) {
			n.acceptBlock(block)
			n.mu.Lock()
			delete(n.orphans, block.Header.Hash())
			n.mu.Unlock()
		}
	}
}

func admissionError(w http.ResponseWriter, err error) {
	code := http.StatusBadRequest
	if errors.Is(err, chain.ErrPersistence) {
		code = http.StatusInternalServerError
	}
	http.Error(w, err.Error(), code)
}
