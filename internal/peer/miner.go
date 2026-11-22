package peer

import (
	"context"
	"errors"
	"time"

	"brockchain/internal/chain"
	"brockchain/internal/protocol"
)

// MineOne constructs and searches one candidate, canceling when its parent is displaced.
func (n *Node) MineOne(ctx context.Context, miner protocol.Address) (protocol.Block, error) {
	parent := n.store.Status().Tip
	candidate, target, err := n.store.CandidateAt(parent, miner, nil)
	if err != nil {
		return protocol.Block{}, err
	}
	n.logger.Debug("mining candidate assembled", "height", candidate.Header.Height, "parent", parent.String(), "transactions", len(candidate.Transfers), "target", target.String(), "authority_update", candidate.Update != nil)
	started := time.Now()
	search, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-search.Done():
				return
			case <-ticker.C:
				if n.store.Status().Tip != parent {
					n.logger.Debug("mining canceled after tip changed", "parent", parent.String())
					cancel()
					return
				}
			}
		}
	}()
	block, err := chain.Mine(search, candidate, target)
	cancel()
	<-stopped
	if err != nil {
		return protocol.Block{}, err
	}
	if n.store.Status().Tip != parent {
		return protocol.Block{}, context.Canceled
	}
	if _, err := n.acceptBlock(block); err != nil {
		return protocol.Block{}, err
	}
	n.logger.Info("block mined", "height", block.Header.Height, "block", block.Header.Hash().String(), "nonce", block.Header.MiningNonce, "transactions", len(block.Transfers), "duration", time.Since(started))
	return block, nil
}

// RunMiner pauses between candidates to keep the educational chain manageable.
func (n *Node) RunMiner(ctx context.Context, miner protocol.Address, interval time.Duration, report func(protocol.Block)) error {
	if interval < 0 {
		return errors.New("mining interval must be nonnegative")
	}
	for {
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		block, err := n.MineOne(ctx, miner)
		if err != nil {
			if ctx.Err() != nil {
				n.logger.Debug("miner stopped")
				return nil
			}
			if errors.Is(err, context.Canceled) {
				n.logger.Debug("rebuilding mining candidate")
				continue
			}
			n.logger.Error("mining failed", "error", err)
			return err
		}
		if report != nil {
			report(block)
		}
	}
}
