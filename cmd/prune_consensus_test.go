package cmd

import (
	"crypto/sha256"
	"encoding/binary"
	"testing"

	"github.com/cometbft/cometbft/store"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/stretchr/testify/require"

	cpdb "github.com/01builders/cosmprund/v2/internal/db"
	"github.com/01builders/cosmprund/v2/internal/testutil"
)

// hashLogicalEntries fingerprints every key/value with length framing. Physical
// database files may change during compaction while these entries must not.
func hashLogicalEntries(t *testing.T, db dbm.DB) (uint64, [32]byte) {
	t.Helper()
	iterator, err := db.Iterator(nil, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, iterator.Close()) }()
	hash := sha256.New()
	var count uint64
	var length [8]byte
	for ; iterator.Valid(); iterator.Next() {
		for _, value := range [][]byte{iterator.Key(), iterator.Value()} {
			binary.BigEndian.PutUint64(length[:], uint64(len(value)))
			_, err := hash.Write(length[:])
			require.NoError(t, err)
			_, err = hash.Write(value)
			require.NoError(t, err)
		}
		count++
	}
	require.NoError(t, iterator.Error())
	var digest [32]byte
	copy(digest[:], hash.Sum(nil))
	return count, digest
}

func TestPruneWithoutConsensusDeletionPreservesSnapshotState(t *testing.T) {
	for _, backend := range []cpdb.Backend{cpdb.BackendGoLevelDB, cpdb.BackendPebbleDB} {
		t.Run(string(backend), func(t *testing.T) {
			dir := t.TempDir()
			blockDB := testutil.NewDB(t, dir, "blockstore", backend)
			stateDB := testutil.NewDB(t, dir, "state", backend)
			testutil.WriteChain(t, blockDB, stateDB, 150, false)
			// Model a snapshot whose older validator metadata has already been
			// removed, including the evidence boundary required by PruneStates.
			require.NoError(t, stateDB.Delete([]byte("validatorsKey:1")))
			require.NoError(t, stateDB.Set([]byte("opaque/epix-snapshot-extra"), []byte{0, 255, 7}))
			beforeCount, beforeDigest := hashLogicalEntries(t, stateDB)
			bs := store.NewBlockStore(cpdb.CometBFT{DB: blockDB})
			headers := make(map[int64][]byte)
			for height := int64(1); height <= 50; height++ {
				header, err := bs.LoadBlockMeta(height).Header.ToProto().Marshal()
				require.NoError(t, err)
				require.NotEmpty(t, header)
				headers[height] = header
			}
			require.NoError(t, blockDB.Close())
			require.NoError(t, stateDB.Close())

			command := NewRootCmd()
			command.SetArgs([]string{"prune", dir, "--cosmos-sdk=false", "--blocks=100", "--versions=100", "--workers=1", "--compact=true", "--prune-consensus-state=false"})
			require.NoError(t, command.Execute())

			stateDB, _, err := cpdb.Open(dir, "state", cpdb.BackendAuto)
			require.NoError(t, err)
			defer testutil.CloseDB(t, stateDB)
			afterCount, afterDigest := hashLogicalEntries(t, stateDB)
			require.Equal(t, beforeCount, afterCount)
			require.Equal(t, beforeDigest, afterDigest, "all logical consensus keys must survive pruning and compaction")
			missing, err := stateDB.Get([]byte("validatorsKey:1"))
			require.NoError(t, err)
			require.Empty(t, missing, "missing validator metadata must not be synthesized")

			blockDB, _, err = cpdb.Open(dir, "blockstore", cpdb.BackendAuto)
			require.NoError(t, err)
			defer testutil.CloseDB(t, blockDB)
			bs = store.NewBlockStore(cpdb.CometBFT{DB: blockDB})
			require.EqualValues(t, 51, bs.Base())
			require.EqualValues(t, 150, bs.Height())
			for height := int64(1); height <= 50; height++ {
				require.Nil(t, bs.LoadBlock(height), "old block body at %d", height)
				meta := bs.LoadBlockMeta(height)
				require.NotNil(t, meta, "required evidence header at %d", height)
				header, err := meta.Header.ToProto().Marshal()
				require.NoError(t, err)
				require.Equal(t, headers[height], header)
				require.NotNil(t, bs.LoadBlockCommit(height), "required evidence commit at %d", height)
			}
			var bodies int
			for height := int64(51); height <= 150; height++ {
				require.NotNil(t, bs.LoadBlock(height), "retained block body at %d", height)
				bodies++
			}
			require.Equal(t, 100, bodies)
		})
	}
}

func TestDefaultConsensusPruningStillReportsMissingMetadata(t *testing.T) {
	command := NewRootCmd()
	prune, _, err := command.Find([]string{"prune"})
	require.NoError(t, err)
	require.Equal(t, "true", prune.Flags().Lookup("prune-consensus-state").DefValue)
	dir := t.TempDir()
	blockDB := testutil.NewDB(t, dir, "blockstore", cpdb.BackendGoLevelDB)
	stateDB := testutil.NewDB(t, dir, "state", cpdb.BackendGoLevelDB)
	testutil.WriteChain(t, blockDB, stateDB, 150, false)
	require.NoError(t, stateDB.Delete([]byte("validatorsKey:1")))
	require.NoError(t, blockDB.Close())
	require.NoError(t, stateDB.Close())
	command.SetArgs([]string{"prune", dir, "--cosmos-sdk=false", "--blocks=100", "--workers=1"})
	require.ErrorContains(t, command.Execute(), "prune states: validators at height")
}
