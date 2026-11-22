package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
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
	minerHex := flags.String("miner", "", "reward address; enables mining")
	mineInterval := flags.Duration("mine-interval", 3*time.Second, "pause between mining candidates")
	logLevel := flags.String("log-level", "info", "minimum log level: debug, info, warn, error")
	logFormat := flags.String("log-format", "console", "log output: console, text, json")
	var configured peerFlags
	flags.Var(&configured, "peer", "configured HTTP(S) peer origin; repeat for multiple peers")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 || *genesisPath == "" {
		return errors.New("provide --genesis and no positional arguments")
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(*logLevel)); err != nil {
		return err
	}
	logger, err := newLogger(os.Stderr, level, *logFormat)
	if err != nil {
		return err
	}
	logger = logger.With("node", *listen)
	slog.SetDefault(logger)
	var miner protocol.Address
	if *minerHex != "" {
		var err error
		miner, err = protocol.ParseAddress(*minerHex)
		if err != nil {
			return err
		}
		if *mineInterval < 0 {
			return errors.New("mining interval must be nonnegative")
		}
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
	logger.Info("loading chain", "data", *dataDir, "chain_id", chainID.String())
	store, err := chain.Open(filepath.Join(*dataDir, "chain.json"), genesis)
	if err != nil {
		return err
	}
	saved := store.Status()
	logger.Info("chain loaded", "height", saved.Height, "tip", saved.Tip.String(), "chainwork", saved.Chainwork, "blocks", saved.Blocks, "pending", saved.Pending)
	node, err := peer.New(store, configured, peer.WithLogger(logger))
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	server := &http.Server{
		ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelError),
		Handler:  node.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second,
		WriteTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 * 1024,
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var background sync.WaitGroup
	background.Add(1)
	go func() { defer background.Done(); node.Run(ctx) }()
	minerError := make(chan error, 1)
	if *minerHex != "" {
		background.Add(1)
		go func() {
			defer background.Done()
			logger.Info("mining enabled", "reward_address", miner.String(), "interval", *mineInterval)
			if err := node.RunMiner(ctx, miner, *mineInterval, nil); err != nil {
				minerError <- err
			}
		}()
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(listener) }()
	logger.Info("node listening", "address", listener.Addr().String(), "chain_id", chainID.String(), "data", *dataDir, "peers", len(node.Peers()), "mining", *minerHex != "")
	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-serveDone:
	case serveErr = <-minerError:
	}
	logger.Info("node stopping", "error", serveErr)
	cancel()
	shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	shutdownErr := server.Shutdown(shutdown)
	if shutdownErr != nil {
		server.Close()
	}
	background.Wait()
	if shutdownErr != nil {
		return shutdownErr
	}
	if errors.Is(serveErr, http.ErrServerClosed) {
		return nil
	}
	logger.Info("node stopped")
	return serveErr
}
