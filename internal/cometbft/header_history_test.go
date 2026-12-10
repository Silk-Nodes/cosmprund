package cometbft

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	sm "github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/store"
	"github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/stretchr/testify/require"

	cpdb "github.com/01builders/cosmprund/v2/internal/db"
	"github.com/01builders/cosmprund/v2/internal/testutil"
)

// Simulate an earlier prune that advanced the base while retaining evidence.
func headerFixture(t *testing.T, blocks dbm.DB, height int64) {
	t.Helper()
	states := dbm.NewMemDB()
	defer testutil.CloseDB(t, states)
	testutil.WriteChain(t, blocks, states, height, false)
	state, err := sm.NewStore(cpdb.CometBFT{DB: states}, sm.StoreOptions{}).Load()
	require.NoError(t, err)
	bs := store.NewBlockStore(cpdb.CometBFT{DB: blocks})
	_, _, err = bs.PruneBlocks(height-9, state)
	require.NoError(t, err)
	require.Equal(t, height-9, bs.Base())
	require.NotNil(t, bs.LoadBlockMeta(1))
	require.NotNil(t, bs.LoadBlockCommit(1))
}

func TestExpiredHeaderPairs(t *testing.T) {
	for _, backend := range []cpdb.Backend{cpdb.BackendGoLevelDB, cpdb.BackendPebbleDB} {
		t.Run(string(backend), func(t *testing.T) {
			blocks := testutil.NewDB(t, t.TempDir(), "blockstore", backend)
			defer testutil.CloseDB(t, blocks)
			headerFixture(t, blocks, 30)
			ctx := context.Background()
			for _, boundary := range []int64{0, 1, 2} {
				pairs, _, err := PruneExpiredHeaderPairs(ctx, blocks, boundary, testutil.ChainID)
				require.NoError(t, err)
				require.Zero(t, pairs)
			}
			_, _, err := PruneExpiredHeaderPairs(ctx, blocks, 22, testutil.ChainID)
			require.ErrorContains(t, err, "unsafe header cleanup")
			_, _, err = PruneExpiredHeaderPairs(ctx, blocks, 17, "")
			require.ErrorContains(t, err, "unsafe header cleanup")
			pairs, skipped, err := PruneExpiredHeaderPairs(ctx, blocks, 17, "different-chain")
			require.NoError(t, err)
			require.Zero(t, pairs)
			require.EqualValues(t, 15, skipped)

			pairs, skipped, err = PruneExpiredHeaderPairs(ctx, blocks, 17, testutil.ChainID)
			require.NoError(t, err)
			require.EqualValues(t, 15, pairs)
			require.Zero(t, skipped)
			bs := store.NewBlockStore(cpdb.CometBFT{DB: blocks})
			require.EqualValues(t, 21, bs.Base())
			require.NotNil(t, bs.LoadBlock(21))
			require.NotNil(t, bs.LoadBlockCommit(0))
			for h := int64(1); h < 30; h++ {
				require.Equal(t, h >= 16, bs.LoadBlockMeta(h) != nil, "header %d", h)
				require.Equal(t, h >= 16, bs.LoadBlockCommit(h) != nil, "commit %d", h)
			}
			pairs, _, err = PruneExpiredHeaderPairs(ctx, blocks, 17, testutil.ChainID)
			require.NoError(t, err)
			require.Zero(t, pairs)
			pairs, _, err = PruneExpiredHeaderPairs(ctx, blocks, 21, testutil.ChainID)
			require.NoError(t, err)
			require.EqualValues(t, 4, pairs)
		})
	}
}

func TestExpiredHeaderPairsPreserveMalformedAndUnpairedRecords(t *testing.T) {
	blocks := dbm.NewMemDB()
	defer testutil.CloseDB(t, blocks)
	headerFixture(t, blocks, 30)
	bs := store.NewBlockStore(cpdb.CometBFT{DB: blocks})
	for _, key := range []string{"H:0", "H:01", "H:-1", "H:9223372036854775808", "C:01", "EC:10", "H:1", "C:3"} {
		require.NoError(t, blocks.Set([]byte(key), []byte{0xff}))
	}
	require.NoError(t, blocks.Delete([]byte("H:2")))
	require.NoError(t, blocks.Delete([]byte("C:4")))
	for h := int64(5); h <= 8; h++ {
		commit := bs.LoadBlockCommit(h)
		switch h {
		case 5:
			commit.Height++
		case 6:
			commit.BlockID.PartSetHeader.Total++
		case 7:
			commit.Signatures[0] = types.NewCommitSigAbsent()
		case 8:
			commit.Signatures[0].Timestamp = time.Time{}
		}
		raw, err := commit.ToProto().Marshal()
		require.NoError(t, err)
		require.NoError(t, blocks.Set(fmt.Appendf(nil, "C:%d", h), raw))
	}
	before := headerRecords(t, blocks)
	pairs, skipped, err := PruneExpiredHeaderPairs(context.Background(), blocks, 12, testutil.ChainID)
	require.NoError(t, err)
	require.EqualValues(t, 2, pairs)
	require.EqualValues(t, 11, skipped)
	for _, key := range []string{"H:9", "C:9", "H:10", "C:10"} {
		delete(before, key)
	}
	require.Equal(t, before, headerRecords(t, blocks))
}

func headerRecords(t *testing.T, blocks dbm.DB) map[string]string {
	t.Helper()
	it, err := blocks.Iterator(nil, nil)
	require.NoError(t, err)
	records := map[string]string{}
	for ; it.Valid(); it.Next() {
		records[string(it.Key())] = string(it.Value())
	}
	require.NoError(t, it.Error())
	require.NoError(t, it.Close())
	return records
}

type brokenCommitRead struct{ dbm.DB }

func (b brokenCommitRead) Get(key []byte) ([]byte, error) {
	if string(key) == "C:3" {
		return nil, errors.New("test commit read error")
	}
	return b.DB.Get(key)
}

func TestExpiredHeaderPairsAbortBeforeWritingPage(t *testing.T) {
	blocks := dbm.NewMemDB()
	defer testutil.CloseDB(t, blocks)
	headerFixture(t, blocks, 30)
	before := headerRecords(t, blocks)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := PruneExpiredHeaderPairs(ctx, blocks, 17, testutil.ChainID)
	require.ErrorIs(t, err, context.Canceled)
	_, _, err = PruneExpiredHeaderPairs(context.Background(), brokenCommitRead{blocks}, 17, testutil.ChainID)
	require.ErrorContains(t, err, "test commit read error")
	require.Equal(t, before, headerRecords(t, blocks))
}

func TestExpiredHeaderPairsPageContinuation(t *testing.T) {
	blocks := dbm.NewMemDB()
	defer testutil.CloseDB(t, blocks)
	const height = ecPageSize + 50
	headerFixture(t, blocks, height)
	pairs, skipped, err := PruneExpiredHeaderPairs(context.Background(), blocks, height-9, testutil.ChainID)
	require.NoError(t, err)
	require.EqualValues(t, height-11, pairs)
	require.Zero(t, skipped)
}
