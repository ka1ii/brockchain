// Package peer provides configured HTTP peers and network-identity checks.
package peer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"brockchain/internal/chain"
	"brockchain/internal/protocol"
)

const MaxPeers = 64
const MaxStatusBytes = 16 * 1024

type Status struct {
	Version        uint16 `json:"version"`
	ChainID        string `json:"chain_id"`
	Height         uint64 `json:"height"`
	Tip            string `json:"tip"`
	Chainwork      string `json:"chainwork"`
	Target         string `json:"target"`
	UpdateSequence uint64 `json:"update_sequence"`
}

type Peer struct {
	URL       string    `json:"url"`
	Online    bool      `json:"online"`
	LastSeen  time.Time `json:"last_seen"`
	LastError string    `json:"last_error,omitempty"`
	Remote    *Status   `json:"remote,omitempty"`
}

type Node struct {
	logger         *slog.Logger
	store          *chain.Store
	chainID        protocol.Hash
	client         *http.Client
	mu             sync.Mutex
	peers          map[string]Peer
	operations     sync.Mutex
	syncMu         sync.Mutex
	progress       map[string]syncProgress
	pendingOffsets map[string]int
	outbound       chan announcement
	wake           chan struct{}
	orphans        map[protocol.Hash]protocol.Block
}

func New(store *chain.Store, configured []string, options ...Option) (*Node, error) {
	if len(configured) > MaxPeers {
		return nil, errors.New("too many configured peers")
	}
	n := &Node{
		logger: slog.Default(),
		store:  store, chainID: store.Status().ChainID, peers: make(map[string]Peer),
		progress: make(map[string]syncProgress), pendingOffsets: make(map[string]int),
		outbound: make(chan announcement, 128), wake: make(chan struct{}, 1),
		orphans: make(map[protocol.Hash]protocol.Block),
		client: &http.Client{
			Timeout:       3 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return errors.New("peer redirects are unsupported") },
		},
	}
	for _, option := range options {
		option(n)
	}
	for _, address := range configured {
		canonical, err := normalize(address)
		if err != nil {
			return nil, err
		}
		n.peers[canonical] = Peer{URL: canonical}
	}
	return n, nil
}

func normalize(address string) (string, error) {
	u, err := url.Parse(address)
	if err != nil {
		return "", err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("peer must be an HTTP(S) origin: %q", address)
	}
	u.Path = ""
	u.Host = strings.ToLower(u.Host)
	return u.String(), nil
}

func (n *Node) Status() Status {
	s := n.store.Status()
	return Status{
		Version: protocol.Version, ChainID: n.chainID.String(), Height: s.Height,
		Tip: s.Tip.String(), Chainwork: s.Chainwork, Target: s.Target.String(), UpdateSequence: s.UpdateSequence,
	}
}

func (n *Node) Peers() []Peer {
	n.mu.Lock()
	defer n.mu.Unlock()
	result := make([]Peer, 0, len(n.peers))
	for _, p := range n.peers {
		if p.Remote != nil {
			remote := *p.Remote
			p.Remote = &remote
		}
		result = append(result, p)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].URL < result[j].URL })
	return result
}

func (n *Node) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(n.Status())
	})
	mux.HandleFunc("GET /v1/peers", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(n.Peers())
	})
	n.addRoutes(mux)
	return n.logRequests(mux)
}

func (n *Node) fetch(ctx context.Context, address string) (*Status, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address+"/v1/status", nil)
	if err != nil {
		return nil, err
	}
	response, err := n.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("peer returned HTTP %d", response.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, MaxStatusBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxStatusBytes {
		return nil, errors.New("peer status exceeds size limit")
	}
	var status Status
	if err := json.Unmarshal(raw, &status); err != nil {
		return nil, err
	}
	if status.Version != protocol.Version || status.ChainID != n.chainID.String() {
		return nil, errors.New("peer protocol version or chain ID mismatch")
	}
	if _, err := protocol.ParseHash(status.Tip); err != nil {
		return nil, err
	}
	target, err := protocol.ParseHash(status.Target)
	if err != nil || target == (protocol.Hash{}) {
		return nil, errors.New("invalid advertised target")
	}
	if status.Chainwork == "" || strings.Trim(status.Chainwork, "0123456789") != "" {
		return nil, errors.New("invalid advertised chainwork")
	}
	work, ok := new(big.Int).SetString(status.Chainwork, 10)
	if !ok || work.Sign() < 0 {
		return nil, errors.New("invalid advertised chainwork")
	}
	return &status, nil
}

// Poll contacts only explicitly configured peers. Advertised state is informational.
func (n *Node) Poll(ctx context.Context) {
	var wg sync.WaitGroup
	workers := make(chan struct{}, 4)
	for _, p := range n.Peers() {
		wg.Add(1)
		go func(address string) {
			defer wg.Done()
			select {
			case workers <- struct{}{}:
				defer func() { <-workers }()
			case <-ctx.Done():
				return
			}
			n.logger.Debug("probing peer", "peer", address)
			status, err := n.fetch(ctx, address)
			var syncErr error
			if err == nil {
				syncErr = n.syncTo(ctx, address, status.Tip)
				if syncErr == nil && n.store.Known(mustHash(status.Tip)) {
					syncErr = n.syncPending(ctx, address)
					n.recoverOrphans(ctx, address)
				}
			}
			n.mu.Lock()
			defer n.mu.Unlock()
			p := n.peers[address]
			previousOnline, previousError := p.Online, p.LastError
			p.Online = err == nil
			if err != nil {
				p.LastError = err.Error()
			} else {
				p.LastSeen = time.Now().UTC()
				p.LastError = ""
				p.Remote = status
				if syncErr != nil {
					p.LastError = syncErr.Error()
				}
			}
			n.peers[address] = p
			if ctx.Err() == nil {
				switch {
				case err != nil && (previousOnline || previousError != p.LastError):
					n.logger.Warn("peer unavailable", "peer", address, "error", err)
				case err == nil && !previousOnline:
					n.logger.Info("peer connected", "peer", address, "height", status.Height, "tip", status.Tip)
				}
				if syncErr != nil && previousError != p.LastError {
					n.logger.Warn("peer synchronization failed", "peer", address, "error", syncErr)
				} else if err == nil && syncErr == nil {
					n.logger.Debug("peer probe completed", "peer", address, "height", status.Height, "tip", status.Tip)
				}
			}
		}(p.URL)
	}
	wg.Wait()
}

func (n *Node) Run(ctx context.Context) {
	relayDone := make(chan struct{})
	go func() { defer close(relayDone); n.relay(ctx) }()
	defer func() { <-relayDone }()
	n.Poll(ctx)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n.Poll(ctx)
		case <-n.wake:
			n.Poll(ctx)
		}
	}
}
