package cometbft

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	storepb "github.com/cometbft/cometbft/proto/tendermint/store"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
)

// PruneExpiredHeaderPairs revisits evidence retained below the blockstore base.
// The caller must prove both evidence age limits for heights strictly below
// before. Keep one extra predecessor and never touch an unpaired commit.
func PruneExpiredHeaderPairs(ctx context.Context, blocks dbm.DB, before int64, chainID string) (pairs, skipped int64, err error) {
	if before <= 2 {
		return 0, 0, nil
	}
	raw, err := blocks.Get([]byte("blockStore"))
	if err != nil {
		return 0, 0, err
	}
	var store storepb.BlockStoreState
	if err := store.Unmarshal(raw); err != nil {
		return 0, 0, fmt.Errorf("decode blockstore retention: %w", err)
	}
	if chainID == "" || before > store.Base || store.Base > store.Height {
		return 0, 0, fmt.Errorf("unsafe header cleanup boundary %d for chain %q, base %d, tip %d", before, chainID, store.Base, store.Height)
	}

	start := []byte("H:")
	for start != nil {
		batch := blocks.NewBatch()
		var count, invalid int64
		start, count, invalid, err = stageHeaderPage(ctx, blocks, batch, start, before-1, chainID)
		if err == nil {
			err = ctx.Err()
		}
		if err == nil && count != 0 {
			err = batch.WriteSync()
		}
		if err = errors.Join(err, batch.Close()); err != nil {
			return pairs, skipped, err
		}
		pairs += count
		skipped += invalid
	}
	return pairs, skipped, nil
}

// Heights in H: keys are decimal strings. Scan in key order, but compare
// numerically. Close each iterator before writing its batch of matched pairs.
func stageHeaderPage(ctx context.Context, blocks dbm.DB, batch dbm.Batch, start []byte, keepFrom int64, chainID string) (next []byte, count, skipped int64, err error) {
	it, err := blocks.Iterator(start, []byte("H;"))
	if err != nil {
		return nil, 0, 0, err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	n := 0
	for ; it.Valid() && n < ecPageSize; it.Next() {
		n++
		if err := ctx.Err(); err != nil {
			return nil, 0, 0, err
		}
		key := it.Key()
		if n == ecPageSize {
			next = append(bytes.Clone(key), 0)
		}
		height := canonicalHeight(key[2:])
		if height == 0 {
			skipped++
			continue
		}
		if height >= keepFrom {
			continue
		}
		meta, decodeErr := blockMeta(it.Value(), height, chainID)
		if decodeErr != nil || meta.BlockSize <= 0 || meta.NumTxs < 0 {
			skipped++
			continue
		}
		commitKey := fmt.Appendf(nil, "C:%d", height)
		data, err := blocks.Get(commitKey)
		if err != nil {
			return nil, 0, 0, fmt.Errorf("read commit %d: %w", height, err)
		}
		if !matchesHeader(data, meta) {
			skipped++
			continue
		}
		if err := batch.Delete(bytes.Clone(key)); err != nil {
			return nil, 0, 0, err
		}
		if err := batch.Delete(commitKey); err != nil {
			return nil, 0, 0, err
		}
		count++
	}
	if !it.Valid() {
		next = nil
	}
	return next, count, skipped, it.Error()
}

func matchesHeader(data []byte, meta *types.BlockMeta) bool {
	var pb cmtproto.Commit
	if err := pb.Unmarshal(data); err != nil || pb.Height != meta.Header.Height {
		return false
	}
	commit, err := types.CommitFromProto(&pb)
	if err != nil || !commit.BlockID.Equals(meta.BlockID) {
		return false
	}
	hasCommit := false
	for _, sig := range commit.Signatures {
		if sig.BlockIDFlag != types.BlockIDFlagAbsent && sig.Timestamp.IsZero() {
			return false
		}
		hasCommit = hasCommit || sig.BlockIDFlag == types.BlockIDFlagCommit
	}
	return hasCommit
}
