package cometbft

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	cmtjson "github.com/cometbft/cometbft/libs/json"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cometbft/cometbft/store"
	"github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"

	cpdb "github.com/01builders/cosmprund/v2/internal/db"
)

// ErrUnverifiedAnchor identifies an unusable external input. Errors reading or
// decoding stored references remain hard failures even for optional anchors.
var ErrUnverifiedAnchor = errors.New("unverified external header")

// ExtendedCommitPlan is computed before native block pruning can remove headers.
// Only heights strictly below Before pass both evidence age limits. Apply also
// caps deletions at the post-prune blockstore base.
type ExtendedCommitPlan struct {
	Before  int64
	Anchor  int64
	ChainID string
	Base    int64
	Height  int64
}

// PlanExtendedCommits trusts the stopped node's blockstore and consensus state.
// An optional RPC header may come from any source: its recomputed hash must
// match this store. Vote timestamps in a locally seen commit are not header times.
func PlanExtendedCommits(ctx context.Context, blocks, states dbm.DB, headerJSON []byte) (ExtendedCommitPlan, error) {
	var plan ExtendedCommitPlan
	state, err := load(blocks, states)
	if err != nil {
		return plan, err
	}
	store := store.NewBlockStore(cpdb.CometBFT{DB: blocks})
	height := state.LastBlockHeight
	p := state.ConsensusParams.Evidence
	if height <= 0 || height != store.Height() || store.Base() < 1 || store.Base() > height ||
		p.MaxAgeNumBlocks <= 0 || p.MaxAgeDuration <= 0 || state.LastBlockTime.IsZero() || state.ChainID == "" {
		return plan, errors.New("invalid evidence parameters or inconsistent consensus and blockstore heights")
	}
	tip, err := blocks.Get(fmt.Appendf(nil, "H:%d", height))
	if err != nil {
		return plan, err
	}
	tipMeta, err := blockMeta(tip, height, state.ChainID)
	if err != nil || !tipMeta.Header.Time.Equal(state.LastBlockTime) || !tipMeta.BlockID.Equals(state.LastBlockID) {
		return plan, errors.New("blockstore tip header does not match consensus state")
	}

	// A valid canonical header later than h bounds time(h) because CometBFT
	// requires strictly increasing block time. Retain the anchor itself so
	// its EC record remains available to authenticate the same file on retry.
	timeLimit := state.LastBlockTime.Add(-p.MaxAgeDuration)
	heightLimit := height - p.MaxAgeNumBlocks
	if headerJSON != nil {
		var h types.Header
		if err := cmtjson.Unmarshal(headerJSON, &h); err != nil {
			return plan, fmt.Errorf("%w: decode header: %v", ErrUnverifiedAnchor, err)
		}
		if err := h.ValidateBasic(); err != nil || h.ChainID != state.ChainID || h.Height > height || h.Time.IsZero() || len(h.Hash()) == 0 {
			return plan, fmt.Errorf("%w: invalid header or wrong chain", ErrUnverifiedAnchor)
		}
		if err := matchHeader(blocks, &h); err != nil {
			return plan, err
		}
		if h.Time.Before(timeLimit) {
			plan.Anchor = h.Height
		}
	}
	if plan.Anchor < heightLimit {
		local, err := localTimeAnchor(ctx, blocks, state.ChainID, height, heightLimit, timeLimit)
		if err != nil {
			return plan, err
		}
		plan.Anchor = max(plan.Anchor, local)
	}
	plan.Before = min(plan.Anchor, heightLimit)
	plan.ChainID = state.ChainID
	plan.Base = store.Base()
	plan.Height = height
	return plan, nil
}

func blockMeta(data []byte, height int64, chainID string) (*types.BlockMeta, error) {
	var pb cmtproto.BlockMeta
	if err := pb.Unmarshal(data); err != nil {
		return nil, err
	}
	meta, err := types.BlockMetaFromProto(&pb)
	if err != nil {
		return nil, err
	}
	if meta.Header.Height != height || meta.Header.ChainID != chainID || meta.Header.Time.IsZero() || !meta.BlockID.IsComplete() {
		return nil, errors.New("invalid block metadata")
	}
	return meta, nil
}

func matchHeader(db dbm.DB, header *types.Header) error {
	// A full blockstore may have H when EC has never existed at this height.
	meta, err := db.Get(fmt.Appendf(nil, "H:%d", header.Height))
	if err != nil {
		return err
	}
	if meta != nil {
		m, err := blockMeta(meta, header.Height, header.ChainID)
		if err != nil {
			return fmt.Errorf("decode local block metadata at height %d: %w", header.Height, err)
		}
		if !bytes.Equal(m.BlockID.Hash, header.Hash()) {
			return fmt.Errorf("%w: hash differs from local metadata at height %d", ErrUnverifiedAnchor, header.Height)
		}
		return nil
	}
	data, err := db.Get(fmt.Appendf(nil, "EC:%d", header.Height))
	if err != nil {
		return err
	}
	if data == nil {
		return fmt.Errorf("%w: no local reference for height %d", ErrUnverifiedAnchor, header.Height)
	}
	ec := extendedCommit(data, header.Height)
	if ec == nil {
		return fmt.Errorf("invalid stored extended commit at height %d", header.Height)
	}
	if !bytes.Equal(ec.BlockID.Hash, header.Hash()) {
		return fmt.Errorf("%w: hash differs from local extended commit at height %d", ErrUnverifiedAnchor, header.Height)
	}
	return nil
}

func localTimeAnchor(ctx context.Context, db dbm.DB, chainID string, tip, heightLimit int64, timeLimit time.Time) (best int64, err error) {
	it, err := db.Iterator([]byte("H:"), []byte("H;"))
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	for ; it.Valid(); it.Next() {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		h := canonicalHeight(it.Key()[2:])
		if h <= best || h > tip {
			continue
		}
		meta, err := blockMeta(it.Value(), h, chainID)
		if err == nil && meta.Header.Time.Before(timeLimit) {
			best = h
			if best >= heightLimit {
				break
			}
		}
	}
	return best, it.Error()
}

func canonicalHeight(s []byte) int64 {
	if len(s) == 0 || s[0] < '1' || s[0] > '9' {
		return 0
	}
	h, err := strconv.ParseInt(string(s), 10, 64)
	if err != nil {
		return 0
	}
	return h
}

func extendedCommit(data []byte, height int64) *types.ExtendedCommit {
	var pb cmtproto.ExtendedCommit
	if err := pb.Unmarshal(data); err != nil || pb.Height != height {
		return nil
	}
	ec, err := types.ExtendedCommitFromProto(&pb)
	if err != nil || !ec.BlockID.IsComplete() || ec.EnsureExtensions(true) != nil {
		return nil
	}
	hasCommit := false
	for _, sig := range ec.ExtendedSignatures {
		if sig.BlockIDFlag != types.BlockIDFlagAbsent && sig.Timestamp.IsZero() {
			return nil
		}
		hasCommit = hasCommit || sig.BlockIDFlag == types.BlockIDFlagCommit
	}
	if !hasCommit {
		return nil
	}
	return ec
}

const ecPageSize = 2048

// Apply deletes only well-formed EC records in the permitted range. Each page
// closes its read iterator before writing, then resumes strictly past its last
// examined key. Numeric heights in these keys are not lexically ordered.
func (p ExtendedCommitPlan) Apply(ctx context.Context, db dbm.DB, base int64) (deleted, malformed int64, err error) {
	before := min(p.Before, base)
	if before <= 1 {
		return 0, 0, nil
	}
	start := []byte("EC:")
	for start != nil {
		batch := db.NewBatch()
		var count, skipped int64
		start, count, skipped, err = stageECPage(ctx, db, batch, start, before)
		if err == nil {
			err = ctx.Err()
		}
		if err == nil && count != 0 {
			err = batch.WriteSync()
		}
		if err = errors.Join(err, batch.Close()); err != nil {
			return deleted, malformed, err
		}
		deleted += count
		malformed += skipped
	}
	return deleted, malformed, nil
}

func stageECPage(ctx context.Context, db dbm.DB, batch dbm.Batch, start []byte, before int64) (next []byte, count, malformed int64, err error) {
	it, err := db.Iterator(start, []byte("EC;"))
	if err != nil {
		return nil, 0, 0, err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	for n := 0; it.Valid() && n < ecPageSize; n++ {
		if err := ctx.Err(); err != nil {
			return nil, 0, 0, err
		}
		key := it.Key()
		h := canonicalHeight(key[3:])
		switch {
		case h == 0:
			malformed++
		case h < before:
			if extendedCommit(it.Value(), h) == nil {
				malformed++
			} else {
				if err := batch.Delete(bytes.Clone(key)); err != nil {
					return nil, 0, 0, err
				}
				count++
			}
		}
		if n == ecPageSize-1 {
			next = append(bytes.Clone(key), 0)
		}
		it.Next()
	}
	if !it.Valid() {
		next = nil
	}
	return next, count, malformed, it.Error()
}
