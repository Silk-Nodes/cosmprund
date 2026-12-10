package cmd

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	cmtjson "github.com/cometbft/cometbft/libs/json"
	sm "github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/store"
	"github.com/stretchr/testify/require"

	cpdb "github.com/01builders/cosmprund/v2/internal/db"
	"github.com/01builders/cosmprund/v2/internal/testutil"
)

// Exercise the opt-in sweep on an already-pruned blockstore, including
// retry and fallback paths used by a scheduled publisher.
func TestExtendedCommitCommand(t *testing.T) {
	for _, backend := range []cpdb.Backend{cpdb.BackendGoLevelDB, cpdb.BackendPebbleDB} {
		t.Run(string(backend), func(t *testing.T) {
			dir := t.TempDir()
			b := testutil.NewDB(t, dir, "blockstore", backend)
			s := testutil.NewDB(t, dir, "state", backend)
			testutil.WriteChain(t, b, s, 30, false)
			ss := sm.NewStore(cpdb.CometBFT{DB: s}, sm.StoreOptions{})
			state, err := ss.Load()
			require.NoError(t, err)
			bs := store.NewBlockStore(cpdb.CometBFT{DB: b})
			header := bs.LoadBlockMeta(15).Header
			anchor, err := cmtjson.Marshal(header)
			require.NoError(t, err)
			header.Time = header.Time.Add(-time.Hour)
			badAnchor, err := cmtjson.Marshal(header)
			require.NoError(t, err)
			files := filepath.Join(dir, "header.json")
			require.NoError(t, os.WriteFile(files, badAnchor, 0600))
			ec := bs.LoadSeenCommit(8).WrappedExtendedCommit()
			ec.ExtendedSignatures[0].ExtensionSignature = []byte{123}
			ec8, err := ec.ToProto().Marshal()
			require.NoError(t, err)
			ec = bs.LoadSeenCommit(15).WrappedExtendedCommit()
			ec.ExtendedSignatures[0].ExtensionSignature = []byte{123}
			ec15, err := ec.ToProto().Marshal()
			require.NoError(t, err)
			state.ConsensusParams.Evidence.MaxAgeNumBlocks = 5
			state.ConsensusParams.Evidence.MaxAgeDuration = 4 * time.Hour
			require.NoError(t, ss.Save(state))
			_, _, err = bs.PruneBlocks(28, state)
			require.NoError(t, err)
			// Leave no locally time-expired header, as in a header-trimmed snapshot.
			require.NoError(t, b.Delete([]byte("H:25")))
			require.NoError(t, b.Set([]byte("EC:8"), ec8))
			require.NoError(t, b.Set([]byte("EC:15"), ec15))
			testutil.CloseDB(t, b)
			testutil.CloseDB(t, s)

			run := func(flags ...string) error {
				c := NewRootCmd()
				args := []string{"prune", dir, "--cosmos-sdk=false", "--blocks=3", "--prune-consensus-state=false"}
				c.SetArgs(append(args, flags...))
				return c.Execute()
			}
			check := func(want bool) {
				db, _, err := cpdb.Open(dir, "blockstore", backend)
				require.NoError(t, err)
				defer testutil.CloseDB(t, db)
				v, err := db.Get([]byte("EC:8"))
				require.NoError(t, err)
				if want {
					require.Equal(t, ec8, v)
				} else {
					require.Empty(t, v)
				}
			}
			const sweep = "--prune-expired-extended-commits"
			const optional = "--optional-extended-commit-anchor"
			arg := "--extended-commit-anchor=" + files
			require.NoError(t, run())
			check(true)
			require.ErrorContains(t, run(arg), "requires --prune-expired")
			require.ErrorContains(t, run(sweep, arg), "hash differs")
			check(true)
			require.NoError(t, run(sweep, arg, optional))
			check(true)
			require.NoError(t, run(sweep, "--extended-commit-anchor="+files+".missing", optional))
			check(true)
			require.NoError(t, os.WriteFile(files, anchor, 0600))
			require.NoError(t, run(sweep, arg, "--compact=false"))
			check(false)
			require.NoError(t, run(sweep, arg, "--compact=true"))
			check(false)
		})
	}
}
