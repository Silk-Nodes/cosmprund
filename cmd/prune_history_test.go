package cmd

import (
	"testing"
	"time"

	sm "github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/store"
	"github.com/stretchr/testify/require"

	cpdb "github.com/01builders/cosmprund/v2/internal/db"
	"github.com/01builders/cosmprund/v2/internal/testutil"
)

func TestHistoryCommand(t *testing.T) {
	const extended = "--prune-expired-extended-commits"
	const headers = "--prune-expired-headers"
	const history = "--prune-expired-consensus-history"
	const preserve = "--prune-consensus-state=false"
	for _, backend := range []cpdb.Backend{cpdb.BackendGoLevelDB, cpdb.BackendPebbleDB} {
		t.Run(string(backend), func(t *testing.T) {
			dir := t.TempDir()
			run := func(flags ...string) error {
				c := NewRootCmd()
				c.SetArgs(append([]string{"prune", dir, "--blocks=3", "--cosmos-sdk=false"}, flags...))
				return c.Execute()
			}
			require.ErrorContains(t, run(headers), "requires --prune-expired-extended-commits")
			require.ErrorContains(t, run(extended, headers), "requires --prune-consensus-state=false")
			require.ErrorContains(t, run(extended, preserve, history), "requires --prune-expired-headers")
			b := testutil.NewDB(t, dir, "blockstore", backend)
			s := testutil.NewDB(t, dir, "state", backend)
			testutil.WriteChain(t, b, s, 30, false)
			ss := sm.NewStore(cpdb.CometBFT{DB: s}, sm.StoreOptions{})
			state, err := ss.Load()
			require.NoError(t, err)
			// Prune while evidence is still current, then age it past both limits.
			bs := store.NewBlockStore(cpdb.CometBFT{DB: b})
			_, _, err = bs.PruneBlocks(27, state)
			require.NoError(t, err)
			state.ConsensusParams.Evidence.MaxAgeNumBlocks = 8
			state.ConsensusParams.Evidence.MaxAgeDuration = 4 * time.Hour
			require.NoError(t, ss.Save(state))
			key := []byte("validatorsKey:22")
			data, err := s.Get(key)
			require.NoError(t, err)
			require.NoError(t, s.Delete(key))
			testutil.CloseDB(t, b)
			testutil.CloseDB(t, s)
			require.ErrorContains(t, run(extended, headers, history, preserve), "check retained consensus history")
			b, _, err = cpdb.Open(dir, "blockstore", backend)
			require.NoError(t, err)
			bs = store.NewBlockStore(cpdb.CometBFT{DB: b})
			require.EqualValues(t, 27, bs.Base(), "preflight precedes live block pruning")
			require.NotNil(t, bs.LoadBlockMeta(10))
			testutil.CloseDB(t, b)
			s, _, err = cpdb.Open(dir, "state", backend)
			require.NoError(t, err)
			require.NoError(t, s.Set(key, data))
			testutil.CloseDB(t, s)
			for pass := 0; pass < 2; pass++ {
				require.NoError(t, run(extended, headers, history, preserve))
				b, _, err = cpdb.Open(dir, "blockstore", backend)
				require.NoError(t, err)
				s, _, err = cpdb.Open(dir, "state", backend)
				require.NoError(t, err)
				bs = store.NewBlockStore(cpdb.CometBFT{DB: b})
				ss = sm.NewStore(cpdb.CometBFT{DB: s}, sm.StoreOptions{})
				require.EqualValues(t, 28, bs.Base())
				require.Nil(t, bs.LoadBlockMeta(20))
				require.Nil(t, bs.LoadBlockCommit(20))
				for _, k := range []string{"validatorsKey:20", "consensusParamsKey:20"} {
					exists, err := s.Has([]byte(k))
					require.NoError(t, err)
					require.False(t, exists, k)
				}
				for h := int64(21); h <= 30; h++ {
					require.NotNil(t, bs.LoadBlockMeta(h))
					if h < 30 {
						require.NotNil(t, bs.LoadBlockCommit(h))
					}
					_, err := ss.LoadValidators(h)
					require.NoError(t, err)
					_, err = ss.LoadConsensusParams(h)
					require.NoError(t, err)
				}
				testutil.CloseDB(t, b)
				testutil.CloseDB(t, s)
			}
		})
	}
}
