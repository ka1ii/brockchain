package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"brockchain/internal/chain"
	"brockchain/internal/peer"
	"brockchain/internal/protocol"
)

type peerFlags []string

func (p *peerFlags) String() string         { return fmt.Sprint([]string(*p)) }
func (p *peerFlags) Set(value string) error { *p = append(*p, value); return nil }

func startNode(args []string) error {
	if len(args) == 0 || args[0] != "start" {
		return errors.New("usage: node start --genesis genesis.bin --data node-data --listen 127.0.0.1:8080 --peer http://127.0.0.1:8081")
	}
	flags := flag.NewFlagSet("node start", flag.ContinueOnError)
	genesisPath := flags.String("genesis", "", "canonical binary genesis file")
	dataDir := flags.String("data", "node-data", "persistent data directory")
	listen := flags.String("listen", "127.0.0.1:8080", "HTTP listen address")
	var configured peerFlags
	flags.Var(&configured, "peer", "configured HTTP(S) peer origin; repeat for multiple peers")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 || *genesisPath == "" {
		return errors.New("provide --genesis and no positional arguments")
	}
	raw, err := os.ReadFile(*genesisPath)
	if err != nil {
		return err
	}
	genesis, err := protocol.DecodeGenesis(raw)
	if err != nil {
		return err
	}
	chainID, err := genesis.ChainID()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*dataDir, 0700); err != nil {
		return err
	}
	store, err := chain.Open(filepath.Join(*dataDir, "chain.json"), genesis)
	if err != nil {
		return err
	}
	node, err := peer.New(store, configured)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler: node.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second,
		WriteTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 * 1024,
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	pollDone := make(chan struct{})
	go func() { defer close(pollDone); node.Run(ctx) }()
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(listener) }()
	fmt.Printf("Node listening on %s; chain ID %s; data %s\n", listener.Addr(), chainID, *dataDir)
	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-serveDone:
	}
	cancel()
	shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if err := server.Shutdown(shutdown); err != nil {
		server.Close()
		return err
	}
	<-pollDone
	if errors.Is(serveErr, http.ErrServerClosed) {
		return nil
	}
	return serveErr
}
