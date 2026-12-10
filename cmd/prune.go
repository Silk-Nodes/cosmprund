package cmd // Modified by Silk Nodes for evidence-aware offline pruning.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"

	dbm "github.com/cosmos/cosmos-db"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"

	"github.com/01builders/cosmprund/v2/internal/app"
	"github.com/01builders/cosmprund/v2/internal/cometbft"
	cpdb "github.com/01builders/cosmprund/v2/internal/db"
)

// maxKeep keeps flag values representable as positive int64 heights.
const maxKeep = 1 << 62

type pruneFlags struct {
	blocks                       uint64
	versions                     uint64
	backend                      string
	cosmosSDK                    bool
	cometBFT                     bool
	pruneConsensusState          bool
	pruneExpiredExtendedCommits  bool
	pruneExpiredHeaders          bool
	pruneExpiredHistory          bool
	extendedCommitAnchor         string
	optionalExtendedCommitAnchor bool
	compact                      bool
	workers                      int
}

func pruneCmd() *cobra.Command {
	var f pruneFlags
	cmd := &cobra.Command{
		Use:   "prune [path_to_data_dir]",
		Short: "prune blocks, consensus state and application state; the node must be stopped",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPrune(cmd.Context(), args[0], f)
		},
	}

	fs := cmd.Flags()
	fs.Uint64VarP(&f.blocks, "blocks", "b", 10, "number of recent blocks to keep")
	fs.Uint64VarP(&f.versions, "versions", "v", 10, "number of recent application state versions to keep")
	fs.StringVar(&f.backend, "backend", string(cpdb.BackendAuto), "database backend: auto, goleveldb, pebbledb or rocksdb")
	fs.BoolVar(&f.cosmosSDK, "cosmos-sdk", true, "prune application state (set false for non Cosmos SDK chains)")
	fs.BoolVar(&f.cometBFT, "tendermint", true, "prune CometBFT/Tendermint blocks and state")
	fs.BoolVar(&f.pruneConsensusState, "prune-consensus-state", true, "use native CometBFT state pruning; disable for the separate evidence-aware history sweep")
	fs.BoolVar(&f.pruneExpiredHeaders, "prune-expired-headers", false, "revisit expired header and commit pairs below the blockstore base")
	fs.BoolVar(&f.pruneExpiredHistory, "prune-expired-consensus-history", false, "prune expired validator and parameter history while preserving lookups and checkpoints")
	fs.BoolVar(&f.pruneExpiredExtendedCommits, "prune-expired-extended-commits", false, "sweep expired extended commits below the blockstore base using verified header times")
	fs.StringVar(&f.extendedCommitAnchor, "extended-commit-anchor", "", "optional RPC header JSON file to authenticate against this blockstore")
	fs.BoolVar(&f.optionalExtendedCommitAnchor, "optional-extended-commit-anchor", false, "ignore an unavailable or unauthenticated external header and use verified local headers")
	fs.BoolVar(&f.compact, "compact", true, "compact databases after pruning to reclaim disk space")
	fs.IntVar(&f.workers, "workers", 4, "number of application stores pruned concurrently")
	return cmd
}

func runPrune(ctx context.Context, dataDir string, f pruneFlags) error {
	backend, err := cpdb.ParseBackend(f.backend)
	if err != nil {
		return err
	}
	if !f.cosmosSDK && !f.cometBFT {
		return errors.New("nothing to do: both --cosmos-sdk and --tendermint are false")
	}
	if f.optionalExtendedCommitAnchor && f.extendedCommitAnchor == "" {
		return errors.New("--optional-extended-commit-anchor requires --extended-commit-anchor")
	}
	if f.extendedCommitAnchor != "" && !f.pruneExpiredExtendedCommits {
		return errors.New("--extended-commit-anchor requires --prune-expired-extended-commits")
	}
	if f.pruneExpiredExtendedCommits && !f.cometBFT {
		return errors.New("--prune-expired-extended-commits requires --tendermint=true")
	}
	if f.pruneExpiredHeaders && !f.pruneExpiredExtendedCommits {
		return errors.New("--prune-expired-headers requires --prune-expired-extended-commits")
	}
	if f.pruneExpiredHistory && !f.pruneExpiredHeaders {
		return errors.New("--prune-expired-consensus-history requires --prune-expired-headers")
	}
	if f.pruneExpiredHeaders && f.pruneConsensusState {
		return errors.New("--prune-expired-headers requires --prune-consensus-state=false to avoid independent native state deletion")
	}
	if f.blocks < 1 || f.blocks > maxKeep || f.versions < 1 || f.versions > maxKeep {
		return fmt.Errorf("--blocks and --versions must be between 1 and %d", uint64(maxKeep))
	}
	if f.workers < 1 {
		return errors.New("--workers must be at least 1")
	}
	if fi, err := os.Stat(dataDir); err != nil || !fi.IsDir() {
		return fmt.Errorf("data directory %s not found", dataDir)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if err := pruneNode(ctx, dataDir, backend, f, logger); err != nil {
		logger.Error("pruning failed", "err", err)
		return err
	}
	logger.Info("pruning complete")
	return nil
}

// node holds the open databases of a data directory. A nil field means that
// part of the node is not being pruned.
type node struct {
	app, blocks, state dbm.DB
}

func pruneNode(ctx context.Context, dataDir string, backend cpdb.Backend, f pruneFlags, logger *slog.Logger) (err error) {
	var n node
	defer func() {
		for _, db := range []dbm.DB{n.app, n.blocks, n.state} {
			if db != nil {
				closeDB(db, &err)
			}
		}
	}()
	if err := n.open(dataDir, backend, f, logger); err != nil {
		return err
	}

	appOpts := app.Options{KeepVersions: int64(f.versions), Workers: f.workers, Logger: logger.With("db", "application")}
	cmtLogger := logger.With("db", "cometbft")

	// Validate everything before deleting anything, so an unsupported store
	// does not leave the node half pruned.
	var ecPlan cometbft.ExtendedCommitPlan
	var history cometbft.ConsensusHistoryPlan
	if f.pruneExpiredExtendedCommits {
		var header []byte
		if f.extendedCommitAnchor != "" {
			header, err = os.ReadFile(f.extendedCommitAnchor)
			if err != nil {
				if !f.optionalExtendedCommitAnchor {
					return err
				}
				cmtLogger.Warn("external header unavailable, using local headers", "err", err)
				header = nil
			}
		}
		ecPlan, err = cometbft.PlanExtendedCommits(ctx, n.blocks, n.state, header)
		if f.optionalExtendedCommitAnchor && errors.Is(err, cometbft.ErrUnverifiedAnchor) {
			cmtLogger.Warn("external header not authenticated, using local headers", "err", err)
			ecPlan, err = cometbft.PlanExtendedCommits(ctx, n.blocks, n.state, nil)
		}
		if err != nil {
			return fmt.Errorf("check extended commit expiry: %w", err)
		}
		if f.pruneExpiredHistory {
			// PruneBlocks can only advance the base. Validate references before
			// either the application or blockstore writes its first batch.
			newBase := max(ecPlan.Base, ecPlan.Height-int64(f.blocks)+1)
			history, err = cometbft.PlanConsensusHistory(ctx, n.state, min(ecPlan.Before, newBase))
			if err != nil {
				return fmt.Errorf("check retained consensus history: %w", err)
			}
		}
	} else if n.blocks != nil {
		if err := cometbft.Check(n.blocks, n.state); err != nil {
			return err
		}
	}
	if n.app != nil {
		if _, err := app.Check(ctx, n.app, appOpts); err != nil {
			return err
		}
	}

	// The databases are independent, so prune them concurrently.
	g, gctx := errgroup.WithContext(ctx)
	if n.blocks != nil {
		g.Go(func() error { return pruneCometBFT(gctx, n.blocks, n.state, f, ecPlan, history, cmtLogger) })
	}
	if n.app != nil {
		g.Go(func() error { return pruneApp(gctx, n.app, appOpts, f.compact) })
	}
	return g.Wait()
}

func (n *node) open(dataDir string, backend cpdb.Backend, f pruneFlags, logger *slog.Logger) error {
	targets := []struct {
		enabled bool
		name    string
		dst     *dbm.DB
	}{
		{f.cosmosSDK, "application", &n.app},
		{f.cometBFT, "blockstore", &n.blocks},
		{f.cometBFT, "state", &n.state},
	}
	for _, t := range targets {
		if !t.enabled {
			continue
		}
		db, b, err := cpdb.Open(dataDir, t.name, backend)
		if err != nil {
			return err
		}
		*t.dst = db
		logger.Info("opened database", "db", t.name, "backend", b)
	}
	return nil
}

func pruneCometBFT(ctx context.Context, blockDB, stateDB dbm.DB, f pruneFlags, ecPlan cometbft.ExtendedCommitPlan, history cometbft.ConsensusHistoryPlan, logger *slog.Logger) error {
	res, err := cometbft.PruneWithOptions(blockDB, stateDB, int64(f.blocks), cometbft.Options{KeepConsensusState: !f.pruneConsensusState}, logger)
	if err != nil {
		return err
	}
	logger.Info("pruned blocks", "pruned", res.Pruned, "base", res.NewBase, "height", res.Height)
	if f.pruneExpiredHeaders && (res.Height != ecPlan.Height || res.NewBase != max(ecPlan.Base, ecPlan.Height-int64(f.blocks)+1)) {
		return errors.New("blockstore height or base disagrees with the validated history plan")
	}

	var expired int64
	if f.pruneExpiredExtendedCommits {
		var malformed int64
		expired, malformed, err = ecPlan.Apply(ctx, blockDB, res.NewBase)
		if err != nil {
			return fmt.Errorf("prune expired extended commits: %w", err)
		}
		logger.Info("swept expired extended commits", "time_anchor_height", ecPlan.Anchor, "before_height", min(ecPlan.Before, res.NewBase), "deleted", expired, "malformed_preserved", malformed)
	}
	if f.pruneExpiredHeaders {
		before := min(ecPlan.Before, res.NewBase)
		pairs, skipped, err := cometbft.PruneExpiredHeaderPairs(ctx, blockDB, before, ecPlan.ChainID)
		if err != nil {
			return fmt.Errorf("prune expired headers and commits: %w", err)
		}
		logger.Info("swept expired header and commit pairs", "before_height", before, "pairs_deleted", pairs, "skipped", skipped)
	}
	if f.pruneExpiredHistory {
		validators, params, err := history.Apply(ctx, stateDB)
		if err != nil {
			return fmt.Errorf("prune expired consensus history: %w", err)
		}
		logger.Info("swept expired consensus history", "validators_deleted", validators, "params_deleted", params)
	}
	// An interrupted previous sweep may already have persisted every deletion,
	// leaving compaction pending even when this run removes no further keys.
	if !f.compact || (res.Pruned == 0 && !f.pruneExpiredExtendedCommits) {
		return nil
	}
	logger.Info("compacting block store")
	if err := cpdb.Compact(blockDB); err != nil {
		return fmt.Errorf("compact block store: %w", err)
	}
	if res.Pruned == 0 && !f.pruneExpiredHistory {
		return nil
	}
	logger.Info("compacting state store")
	if err := cpdb.Compact(stateDB); err != nil {
		return fmt.Errorf("compact state store: %w", err)
	}
	return nil
}

func pruneApp(ctx context.Context, appDB dbm.DB, opts app.Options, compact bool) error {
	results, err := app.Prune(ctx, appDB, opts)
	if err != nil {
		return err
	}

	pruned := 0
	for _, r := range results {
		if r.Skipped != "" {
			opts.Logger.Info("skipped store", "store", r.Name, "reason", r.Skipped)
			continue
		}
		pruned++
	}
	opts.Logger.Info("pruned application stores", "pruned", pruned, "total", len(results))

	if !compact || pruned == 0 {
		return nil
	}
	opts.Logger.Info("compacting application state")
	if err := cpdb.Compact(appDB); err != nil {
		return fmt.Errorf("compact application state: %w", err)
	}
	return nil
}

func closeDB(db dbm.DB, err *error) {
	if cerr := db.Close(); cerr != nil {
		*err = errors.Join(*err, fmt.Errorf("close database: %w", cerr))
	}
}
