package peer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"brockchain/internal/chain"
	"brockchain/internal/protocol"
)

func testStore(t *testing.T) *chain.Store {
	t.Helper()
	store, err := chain.NewStore(protocol.Genesis{NetworkNonce: protocol.Hash{0: 1}})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestTwoPeersAndHTTPInspection(t *testing.T) {
	a := httptest.NewUnstartedServer(nil)
	b := httptest.NewUnstartedServer(nil)
	aURL := "http://" + a.Listener.Addr().String()
	bURL := "http://" + b.Listener.Addr().String()
	first, err := New(testStore(t), []string{bURL, bURL + "/"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := New(testStore(t), []string{aURL})
	if err != nil {
		t.Fatal(err)
	}
	a.Config.Handler = first.Handler()
	b.Config.Handler = second.Handler()
	a.Start()
	b.Start()
	defer a.Close()
	defer b.Close()
	first.Poll(context.Background())
	second.Poll(context.Background())
	for _, node := range []*Node{first, second} {
		peers := node.Peers()
		if len(peers) != 1 || !peers[0].Online || peers[0].Remote.ChainID != node.Status().ChainID || peers[0].LastSeen.IsZero() {
			t.Fatal("peer handshake failed", peers)
		}
		peers[0].Remote.ChainID = "mutated"
		if node.Peers()[0].Remote.ChainID != node.Status().ChainID {
			t.Fatal("caller modified peer state")
		}
	}
	response, err := http.Get(a.URL + "/v1/peers")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var peers []Peer
	if err := json.NewDecoder(response.Body).Decode(&peers); err != nil || len(peers) != 1 || !peers[0].Online {
		t.Fatal("inspection endpoint failed", err)
	}
	b.Close()
	first.Poll(context.Background())
	if first.Peers()[0].Online || first.Peers()[0].LastError == "" {
		t.Fatal("offline peer not recorded")
	}
}

func TestPeerFailureAndRecovery(t *testing.T) {
	store := testStore(t)
	local, err := New(store, nil)
	if err != nil {
		t.Fatal(err)
	}
	var unavailable atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if unavailable.Load() {
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		status := local.Status()
		// Advertised work is retained as peer information, without selecting a new chain.
		status.Height = 999
		status.Chainwork = "999999999999999999999999"
		json.NewEncoder(w).Encode(status)
	}))
	defer server.Close()
	node, err := New(store, []string{server.URL})
	if err != nil {
		t.Fatal(err)
	}
	before := store.Status()
	node.Poll(context.Background())
	if !node.Peers()[0].Online || store.Status() != before {
		t.Fatal("peer advertisement changed local chain")
	}
	unavailable.Store(true)
	node.Poll(context.Background())
	if node.Peers()[0].Online {
		t.Fatal("failed peer remained online")
	}
	unavailable.Store(false)
	node.Poll(context.Background())
	if !node.Peers()[0].Online || node.Peers()[0].LastError != "" {
		t.Fatal("peer did not recover")
	}
}

func TestRejectInvalidRemoteStatus(t *testing.T) {
	store := testStore(t)
	local, err := New(store, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"wrong_chain", "wrong_version", "bad_tip", "zero_target", "bad_work", "oversized", "malformed", "redirect"} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				status := local.Status()
				switch name {
				case "wrong_chain":
					status.ChainID = strings.Repeat("a", 64)
				case "wrong_version":
					status.Version = 2
				case "bad_tip":
					status.Tip = "00"
				case "zero_target":
					status.Target = strings.Repeat("0", 64)
				case "bad_work":
					status.Chainwork = "-1"
				case "oversized":
					w.Write([]byte(strings.Repeat("x", MaxStatusBytes+1)))
					return
				case "malformed":
					w.Write([]byte("{"))
					return
				case "redirect":
					http.Redirect(w, r, "/v1/status", http.StatusFound)
					return
				}
				json.NewEncoder(w).Encode(status)
			}))
			defer server.Close()
			node, err := New(store, []string{server.URL})
			if err != nil {
				t.Fatal(err)
			}
			node.Poll(context.Background())
			if node.Peers()[0].Online || node.Peers()[0].LastError == "" {
				t.Fatal("accepted invalid peer")
			}
		})
	}
}

func TestCancellationAndConfiguration(t *testing.T) {
	for _, url := range []string{"localhost:8080", "ftp://localhost", "http://user:pass@localhost", "http://localhost/path", "http://localhost?query=1"} {
		if _, err := New(testStore(t), []string{url}); err == nil {
			t.Fatalf("accepted invalid origin %q", url)
		}
	}
	configured := make([]string, MaxPeers+1)
	if _, err := New(testStore(t), configured); err == nil {
		t.Fatal("accepted too many peers")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	node, err := New(testStore(t), []string{server.URL})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	node.Poll(ctx)
	if node.Peers()[0].Online {
		t.Fatal("canceled probe succeeded")
	}
}
