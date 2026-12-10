package cometbft

import (
	"context"
	"fmt"
	"testing"

	statepb "github.com/cometbft/cometbft/proto/tendermint/state"
	sm "github.com/cometbft/cometbft/state"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/stretchr/testify/require"

	cpdb "github.com/01builders/cosmprund/v2/internal/db"
	"github.com/01builders/cosmprund/v2/internal/testutil"
)

func historyFixture(t *testing.T, states dbm.DB) {
	t.Helper()
	blocks := dbm.NewMemDB()
	defer testutil.CloseDB(t, blocks)
	testutil.WriteChain(t, blocks, states, 30, true)
}

func historyValue(t *testing.T, db dbm.DB, key string) []byte {
	t.Helper()
	b, err := db.Get([]byte(key))
	require.NoError(t, err)
	return b
}

func TestPruneConsensusHistory(t *testing.T) {
	ctx := context.Background()
	for _, backend := range []cpdb.Backend{cpdb.BackendGoLevelDB, cpdb.BackendPebbleDB} {
		t.Run(string(backend), func(t *testing.T) {
			states := testutil.NewDB(t, t.TempDir(), "state", backend)
			defer testutil.CloseDB(t, states)
			historyFixture(t, states)
			require.NoError(t, states.Delete([]byte("validatorsKey:5"))) // sparse outside the evidence window
			opaque := []string{"validatorsKey:06", "validatorsKey:6", "validatorsKey:0", "consensusParamsKey:+1", "abciResponsesKey:3", "lastABCIResponseKey", "offlineStateSyncHeightKey", "other:3"}
			for _, key := range opaque {
				require.NoError(t, states.Set([]byte(key), []byte{255}))
			}
			store := sm.NewStore(cpdb.CometBFT{DB: states}, sm.StoreOptions{})
			initial := historyValue(t, states, "stateKey")
			plan, err := PlanConsensusHistory(ctx, states, 20)
			require.NoError(t, err)
			validators, params, err := plan.Apply(ctx, states)
			require.NoError(t, err)
			require.EqualValues(t, 15, validators)
			require.EqualValues(t, 17, params)
			require.Equal(t, initial, historyValue(t, states, "stateKey"))
			for _, key := range opaque {
				require.Equal(t, []byte{255}, historyValue(t, states, key), key)
			}
			for h := int64(19); h <= 32; h++ {
				_, err := store.LoadValidators(h)
				require.NoError(t, err)
				if h <= 31 {
					_, err := store.LoadConsensusParams(h)
					require.NoError(t, err)
				}
			}
			for _, name := range []string{validatorHistory, parameterHistory} {
				require.NotNil(t, historyValue(t, states, name+":1"), "last changed at genesis")
				require.Nil(t, historyValue(t, states, name+":18"))
			}
			plan, err = PlanConsensusHistory(ctx, states, 20)
			require.NoError(t, err)
			validators, params, err = plan.Apply(ctx, states)
			require.NoError(t, err)
			require.Zero(t, validators)
			require.Zero(t, params)
		})
	}
}

func TestConsensusHistoryRequiresCompleteRetainedRecords(t *testing.T) {
	for _, key := range []string{"validatorsKey:1", "validatorsKey:19", "validatorsKey:25", "validatorsKey:32", "consensusParamsKey:1", "consensusParamsKey:20", "consensusParamsKey:31"} {
		t.Run(key, func(t *testing.T) {
			states := dbm.NewMemDB()
			defer testutil.CloseDB(t, states)
			historyFixture(t, states)
			for _, bad := range [][]byte{nil, {255}} {
				if bad == nil {
					require.NoError(t, states.Delete([]byte(key)))
				} else {
					require.NoError(t, states.Set([]byte(key), bad))
				}
				_, err := PlanConsensusHistory(context.Background(), states, 20)
				require.Error(t, err)
				require.NotNil(t, historyValue(t, states, "validatorsKey:2"), "preflight must not write")
			}
		})
	}
}

func TestConsensusHistoryCheckpointAndPages(t *testing.T) {
	ctx := context.Background()
	states := dbm.NewMemDB()
	defer testutil.CloseDB(t, states)
	historyFixture(t, states)
	// Simulate an unchanged validator set past a checkpoint, with large gaps
	// in the old state. CometBFT loads from 100000 rather than from height 1.
	var state statepb.State
	require.NoError(t, state.Unmarshal(historyValue(t, states, "stateKey")))
	state.LastBlockHeight = 100010
	raw, err := state.Marshal()
	require.NoError(t, err)
	require.NoError(t, states.Set([]byte("stateKey"), raw))
	vals := historyValue(t, states, "validatorsKey:2")
	params := historyValue(t, states, "consensusParamsKey:2")
	for h := 33; h <= 4300; h++ {
		require.NoError(t, states.Set(fmt.Appendf(nil, "validatorsKey:%d", h), vals))
	}
	for h := 100005; h <= 100012; h++ {
		require.NoError(t, states.Set(fmt.Appendf(nil, "validatorsKey:%d", h), vals))
		if h <= 100011 {
			require.NoError(t, states.Set(fmt.Appendf(nil, "consensusParamsKey:%d", h), params))
		}
	}
	_, err = PlanConsensusHistory(ctx, states, 100006)
	require.ErrorContains(t, err, "100000")
	require.NoError(t, states.Set([]byte("validatorsKey:100000"), historyValue(t, states, "validatorsKey:1")))
	plan, err := PlanConsensusHistory(ctx, states, 100006)
	require.NoError(t, err)
	vs, ps, err := plan.Apply(ctx, states)
	require.NoError(t, err)
	require.EqualValues(t, 4299, vs)
	require.EqualValues(t, 30, ps)
	store := sm.NewStore(cpdb.CometBFT{DB: states}, sm.StoreOptions{})
	for h := int64(100005); h <= 100012; h++ {
		_, err = store.LoadValidators(h)
		require.NoError(t, err)
	}
	require.NotNil(t, historyValue(t, states, "validatorsKey:1"))
	require.NotNil(t, historyValue(t, states, "validatorsKey:100000"))
}

func TestConsensusHistoryCutoffAndStateGuard(t *testing.T) {
	states := dbm.NewMemDB()
	defer testutil.CloseDB(t, states)
	historyFixture(t, states)
	ctx := context.Background()
	_, err := PlanConsensusHistory(ctx, states, 30)
	require.Error(t, err)
	none, err := PlanConsensusHistory(ctx, states, 0)
	require.NoError(t, err)
	vs, ps, err := none.Apply(ctx, states)
	require.NoError(t, err)
	require.Zero(t, vs)
	require.Zero(t, ps)
	plan, err := PlanConsensusHistory(ctx, states, 20)
	require.NoError(t, err)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, _, err = plan.Apply(canceled, states)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, states.Set([]byte("stateKey"), []byte("changed")))
	_, _, err = plan.Apply(ctx, states)
	require.ErrorContains(t, err, "changed")
	require.NotNil(t, historyValue(t, states, "validatorsKey:2"))
}
