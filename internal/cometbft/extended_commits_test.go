package cometbft

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	cmtjson "github.com/cometbft/cometbft/libs/json"
	sm "github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/store"
	"github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/stretchr/testify/require"

	cpdb "github.com/01builders/cosmprund/v2/internal/db"
	"github.com/01builders/cosmprund/v2/internal/testutil"
)

// Model a producer whose older headers are already below its blockstore base.
// Preserve the EC family and the canonical RPC header at each fixture height.
func ecFixture(t *testing.T) (dbm.DB, dbm.DB, map[int64]types.Header) {
	t.Helper()
	blocks, states := dbm.NewMemDB(), dbm.NewMemDB()
	t.Cleanup(func() { testutil.CloseDB(t, blocks); testutil.CloseDB(t, states) })
	testutil.WriteChain(t, blocks, states, 30, false)
	bs := store.NewBlockStore(cpdb.CometBFT{DB: blocks})
	headers := map[int64]types.Header{}
	for h := int64(1); h <= 30; h++ {
		headers[h] = bs.LoadBlockMeta(h).Header
		ec := bs.LoadSeenCommit(h).WrappedExtendedCommit()
		ec.ExtendedSignatures[0].ExtensionSignature = bytes.Repeat([]byte{7}, 64)
		data, err := ec.ToProto().Marshal()
		require.NoError(t, err)
		require.NoError(t, blocks.Set(fmt.Appendf(nil, "EC:%d", h), data))
		if h < 30 {
			require.NoError(t, blocks.Delete(fmt.Appendf(nil, "H:%d", h)))
		}
	}
	ss := sm.NewStore(cpdb.CometBFT{DB: states}, sm.StoreOptions{})
	state, err := ss.Load()
	require.NoError(t, err)
	state.ConsensusParams.Evidence.MaxAgeNumBlocks = 8
	state.ConsensusParams.Evidence.MaxAgeDuration = 12 * time.Hour
	require.NoError(t, ss.Save(state))
	return blocks, states, headers
}

func rpcHeader(t *testing.T, header types.Header) []byte {
	t.Helper()
	raw, err := cmtjson.Marshal(header)
	require.NoError(t, err)
	return raw
}

func TestSweepVerifiedOldExtendedCommits(t *testing.T) {
	blocks, states, headers := ecFixture(t)
	ctx := context.Background()
	// State tip 30, block limit 22, time boundary 18, verified anchor 17.
	anchor := rpcHeader(t, headers[17])
	plan, err := PlanExtendedCommits(ctx, blocks, states, anchor)
	require.NoError(t, err)
	require.EqualValues(t, 17, plan.Before)
	for _, k := range []string{"EC:01", "EC:+5", "EC:0", "EC:1foo", "EC:99999999999999999999", "C:6", "H:6", "P:7:0"} {
		require.NoError(t, blocks.Set([]byte(k), []byte("opaque")))
	}
	var badKeys = []string{"EC:1", "EC:2", "EC:3"}
	require.NoError(t, blocks.Set([]byte("EC:1"), []byte("invalid")))
	wrongHeight, err := blocks.Get([]byte("EC:9"))
	require.NoError(t, err)
	require.NoError(t, blocks.Set([]byte("EC:2"), wrongHeight))
	// A wrapped normal commit lacks vote extension signatures.
	broken, err := store.NewBlockStore(cpdb.CometBFT{DB: blocks}).LoadSeenCommit(3).WrappedExtendedCommit().ToProto().Marshal()
	require.NoError(t, err)
	require.NoError(t, blocks.Set([]byte("EC:3"), broken))
	deleted, malformed, err := plan.Apply(ctx, blocks, 12)
	require.NoError(t, err)
	require.EqualValues(t, 8, deleted, "heights 4..11 below base")
	require.EqualValues(t, 8, malformed, "5 malformed keys plus 3 malformed records")
	deleted, _, err = plan.Apply(ctx, blocks, 25)
	require.NoError(t, err)
	require.EqualValues(t, 5, deleted, "remaining heights 12..16")
	for _, k := range append(badKeys, "EC:01", "EC:+5", "EC:0", "EC:1foo", "EC:99999999999999999999", "C:6", "H:6", "P:7:0") {
		has, err := blocks.Has([]byte(k))
		require.NoError(t, err)
		require.True(t, has, k)
	}
	for h := int64(4); h <= 30; h++ {
		has, err := blocks.Has(fmt.Appendf(nil, "EC:%d", h))
		require.NoError(t, err)
		require.Equal(t, h >= 17, has)
	}
	plan, err = PlanExtendedCommits(ctx, blocks, states, anchor)
	require.NoError(t, err, "anchor authenticates again after sweep")
	deleted, _, err = plan.Apply(ctx, blocks, 25)
	require.NoError(t, err)
	require.Zero(t, deleted)
}

func TestECStrictEvidenceBoundariesAndMissingAnchor(t *testing.T) {
	blocks, states, headers := ecFixture(t)
	ctx := context.Background()
	for _, h := range []int64{0, 18, 19, 24} {
		var raw []byte
		if h > 0 {
			raw = rpcHeader(t, headers[h])
		}
		p, err := PlanExtendedCommits(ctx, blocks, states, raw)
		require.NoError(t, err)
		require.Zero(t, p.Before, "missing, equality or too-recent header at %d", h)
	}
	ss := sm.NewStore(cpdb.CometBFT{DB: states}, sm.StoreOptions{})
	s, err := ss.Load()
	require.NoError(t, err)
	s.ConsensusParams.Evidence.MaxAgeDuration = time.Hour
	require.NoError(t, ss.Save(s))
	for _, h := range []int64{22, 24} {
		p, err := PlanExtendedCommits(ctx, blocks, states, rpcHeader(t, headers[h]))
		require.NoError(t, err)
		require.EqualValues(t, 22, p.Before, "retain height-age equality")
	}
}

func TestECRejectsInvalidExternalHeaderAndInconsistentState(t *testing.T) {
	blocks, states, headers := ecFixture(t)
	ctx := context.Background()
	header := headers[10]
	header.Time = header.Time.Add(-time.Hour)
	_, err := PlanExtendedCommits(ctx, blocks, states, rpcHeader(t, header))
	require.ErrorIs(t, err, ErrUnverifiedAnchor, "recomputed hash must match")
	header = headers[10]
	header.ChainID = "other"
	_, err = PlanExtendedCommits(ctx, blocks, states, rpcHeader(t, header))
	require.ErrorIs(t, err, ErrUnverifiedAnchor)
	_, err = PlanExtendedCommits(ctx, blocks, states, []byte("incomplete"))
	require.ErrorIs(t, err, ErrUnverifiedAnchor)
	require.NoError(t, blocks.Set([]byte("EC:10"), []byte{255}))
	_, err = PlanExtendedCommits(ctx, blocks, states, rpcHeader(t, headers[10]))
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrUnverifiedAnchor, "corrupt local reference is a hard error")
	require.NoError(t, blocks.Delete([]byte("EC:10")))
	_, err = PlanExtendedCommits(ctx, blocks, states, rpcHeader(t, headers[10]))
	require.ErrorIs(t, err, ErrUnverifiedAnchor)
	require.NoError(t, blocks.Delete([]byte("H:30")))
	_, err = PlanExtendedCommits(ctx, blocks, states, nil)
	require.ErrorContains(t, err, "tip header does not match")
}

func TestECLocalHeaderAnchor(t *testing.T) {
	blocks, states, headers := ecFixture(t)
	ecData, err := blocks.Get([]byte("EC:17"))
	require.NoError(t, err)
	ec := extendedCommit(ecData, 17)
	bm := types.BlockMeta{Header: headers[17], BlockID: ec.BlockID}
	data, err := bm.ToProto().Marshal()
	require.NoError(t, err)
	require.NoError(t, blocks.Set([]byte("H:17"), data))
	require.NoError(t, blocks.Set([]byte("H:22"), data)) // mismatched key height
	require.NoError(t, blocks.Delete([]byte("EC:17")))
	for _, raw := range [][]byte{nil, rpcHeader(t, headers[17])} {
		p, err := PlanExtendedCommits(context.Background(), blocks, states, raw)
		require.NoError(t, err)
		require.EqualValues(t, 17, p.Before)
	}
}

func TestECPageContinuation(t *testing.T) {
	blocks, states, headers := ecFixture(t)
	ctx := context.Background()
	raw, err := blocks.Get([]byte("EC:1"))
	require.NoError(t, err)
	tmp := extendedCommit(raw, 1).ToProto()
	before := int64(3*ecPageSize + 1)
	for h := int64(31); h <= before+10; h++ {
		tmp.Height = h
		raw, err := tmp.Marshal()
		require.NoError(t, err)
		require.NoError(t, blocks.Set(fmt.Appendf(nil, "EC:%d", h), raw))
	}
	p := ExtendedCommitPlan{Before: before}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	deleted, _, err := p.Apply(cancelled, blocks, before)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, deleted)
	deleted, _, err = p.Apply(ctx, blocks, before)
	require.NoError(t, err)
	require.EqualValues(t, before-1, deleted)
	has, err := blocks.Has(fmt.Appendf(nil, "EC:%d", before))
	require.NoError(t, err)
	require.True(t, has)
	_, err = PlanExtendedCommits(ctx, blocks, states, rpcHeader(t, headers[29]))
	require.ErrorIs(t, err, ErrUnverifiedAnchor)
}
