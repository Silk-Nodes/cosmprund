package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"

	dbm "github.com/cosmos/cosmos-db"
	gogotypes "github.com/cosmos/gogoproto/types"
	"github.com/cosmos/iavl"
	"github.com/stretchr/testify/require"

	cpdb "github.com/01builders/cosmprund/v2/internal/db"
	"github.com/01builders/cosmprund/v2/internal/testutil"
)

func metadataOptions(keep int64) Options {
	return Options{KeepVersions: keep, Workers: 1, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func TestPruneCommitInfoRetainsHundredAndCurrentTreeHash(t *testing.T) {
	for _, backend := range []cpdb.Backend{cpdb.BackendGoLevelDB, cpdb.BackendPebbleDB} {
		t.Run(string(backend), func(t *testing.T) {
			db := testutil.NewDB(t, t.TempDir(), "application", backend)
			defer testutil.CloseDB(t, db)
			testutil.WriteAppStore(t, db, "bank", 215)
			before := map[int64][]byte{}
			for h := int64(1); h <= 215; h++ {
				testutil.WriteCommitInfo(t, db, h, "bank")
				bz, err := db.Get(fmt.Appendf(nil, "s/%d", h))
				require.NoError(t, err)
				before[h] = bytes.Clone(bz)
			}
			// Preserve every unknown namespace and every non-canonical height.
			unknown := []string{"s/0", "s/00", "s/01", "s/-1", "s/+1", "s/1x", "s/1/extra", "s/1\x00", "s/9223372036854775808", "s/", "s/future", "unrelated"}
			for _, key := range unknown {
				require.NoError(t, db.Set([]byte(key), []byte("untouched:"+key)))
			}
			hashes := retainedTreeHashes(t, db, 116, 215)
			latestBefore, err := db.Get([]byte(latestVersionKey))
			require.NoError(t, err)
			latestBefore = bytes.Clone(latestBefore)
			_, err = Check(context.Background(), db, metadataOptions(100))
			require.NoError(t, err)
			first, err := db.Get([]byte("s/1"))
			require.NoError(t, err)
			require.Equal(t, before[1], first, "check must not mutate metadata")
			_, err = Prune(context.Background(), db, metadataOptions(100))
			require.NoError(t, err)
			for h := int64(1); h <= 215; h++ {
				bz, err := db.Get(fmt.Appendf(nil, "s/%d", h))
				require.NoError(t, err)
				if h <= 115 {
					require.Nil(t, bz, "height %d", h)
				} else {
					require.Equal(t, before[h], bz, "height %d", h)
				}
			}
			for _, key := range unknown {
				bz, err := db.Get([]byte(key))
				require.NoError(t, err)
				require.Equal(t, []byte("untouched:"+key), bz, key)
			}
			latestAfter, err := db.Get([]byte(latestVersionKey))
			require.NoError(t, err)
			require.Equal(t, latestBefore, latestAfter)
			require.Equal(t, hashes, retainedTreeHashes(t, db, 116, 215))
			earliest, err := earliestVersion(db, 215)
			require.NoError(t, err)
			require.EqualValues(t, 116, earliest)
		})
	}
}

func retainedTreeHashes(t *testing.T, db dbm.DB, from, to int64) map[int64][]byte {
	t.Helper()
	tree := iavl.NewMutableTree(cpdb.IAVL{DB: dbm.NewPrefixDB(db, []byte("s/k:bank/"))}, 100, true, iavl.NewNopLogger())
	_, err := tree.LoadVersion(0)
	require.NoError(t, err)
	result := map[int64][]byte{}
	for h := from; h <= to; h++ {
		immutable, err := tree.GetImmutable(h)
		require.NoError(t, err)
		result[h] = bytes.Clone(immutable.Hash())
	}
	require.NoError(t, tree.Close())
	return result
}

func TestCommitInfoCanonicalHeights(t *testing.T) {
	for _, key := range []string{"s/0", "s/00", "s/01", "s/-1", "s/+1", "s/1x", "s/1/", "s/1\x00", "s/9223372036854775808", "s/latest", "s/k:a/1", "s/", "1"} {
		_, ok := commitInfoHeight([]byte(key))
		require.False(t, ok, key)
	}
	for _, h := range []int64{1, 9, 10, 99, 100, 999, 1000, 9223372036854775807} {
		got, ok := commitInfoHeight(fmt.Appendf(nil, "s/%d", h))
		require.True(t, ok)
		require.Equal(t, h, got)
	}
}

func TestCommitInfoBatchesCrossLexicographicBoundaries(t *testing.T) {
	db := &trackedMetadataDB{DB: dbm.NewMemDB()}
	defer testutil.CloseDB(t, db)
	for h := int64(1); h <= 12000; h++ {
		require.NoError(t, db.Set(fmt.Appendf(nil, "s/%d", h), []byte("record")))
	}
	deleted, err := pruneCommitInfo(context.Background(), db, 9900)
	require.NoError(t, err)
	require.EqualValues(t, 9900, deleted)
	require.Greater(t, db.batches, 1)
	require.LessOrEqual(t, db.maxDeletes, metadataBatchSize)
	for h := int64(1); h <= 12000; h++ {
		has, err := db.Has(fmt.Appendf(nil, "s/%d", h))
		require.NoError(t, err)
		require.Equal(t, h > 9900, has, "height %d", h)
	}
}

func TestCommitInfoDoesNotChangeOnTreePruningFailure(t *testing.T) {
	base := dbm.NewMemDB()
	defer testutil.CloseDB(t, base)
	testutil.WriteAppStore(t, base, "bank", 20)
	for h := int64(1); h <= 20; h++ {
		testutil.WriteCommitInfo(t, base, h, "bank")
	}
	db := &trackedMetadataDB{DB: base, failDeletePrefix: []byte("s/k:")}
	_, err := Prune(context.Background(), db, metadataOptions(5))
	require.ErrorContains(t, err, "injected delete failure")
	for h := int64(1); h <= 20; h++ {
		_, err := ReadCommitInfo(base, h)
		require.NoError(t, err)
	}
	bz, err := base.Get([]byte(earliestVersionKey))
	require.NoError(t, err)
	require.Nil(t, bz)
}

func TestCommitInfoSurvivesSkippedLegacyStore(t *testing.T) {
	db := dbm.NewMemDB()
	defer testutil.CloseDB(t, db)
	testutil.WriteAppStore(t, db, "bank", 20)
	testutil.WriteAppStore(t, db, "legacy", 20)
	// Mixed-format migration roots inside the keep window must not be
	// partially pruned, even when another store can be pruned normally.
	testutil.WriteLegacyRoot(t, db, "legacy", 19)
	for h := int64(1); h <= 20; h++ {
		testutil.WriteCommitInfo(t, db, h, "bank", "legacy")
	}
	earliest, err := gogotypes.StdInt64Marshal(3)
	require.NoError(t, err)
	require.NoError(t, db.Set([]byte(earliestVersionKey), earliest))
	results, err := Prune(context.Background(), db, metadataOptions(5))
	require.NoError(t, err)
	require.EqualValues(t, 15, results[0].PrunedTo)
	require.Contains(t, results[1].Skipped, "inside the keep window")
	for h := int64(1); h <= 20; h++ {
		_, err := ReadCommitInfo(db, h)
		require.NoError(t, err)
	}
	got, err := db.Get([]byte(earliestVersionKey))
	require.NoError(t, err)
	require.Equal(t, earliest, got)
}

func TestCommitInfoPropagatesBatchFailureAndCancellation(t *testing.T) {
	for _, failure := range []string{"delete", "write", "close"} {
		t.Run(failure, func(t *testing.T) {
			db := &trackedMetadataDB{DB: dbm.NewMemDB(), failBatch: failure}
			defer testutil.CloseDB(t, db)
			require.NoError(t, db.Set([]byte("s/1"), []byte("old")))
			_, err := pruneCommitInfo(context.Background(), db, 1)
			require.ErrorContains(t, err, "injected "+failure+" failure")
		})
	}
	db := dbm.NewMemDB()
	defer testutil.CloseDB(t, db)
	require.NoError(t, db.Set([]byte("s/1"), []byte("old")))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := pruneCommitInfo(ctx, db, 1)
	require.ErrorIs(t, err, context.Canceled)
	bz, err := db.Get([]byte("s/1"))
	require.NoError(t, err)
	require.Equal(t, []byte("old"), bz)
}

func TestEarliestVersionUsesSDKEncodingAndNeverRegresses(t *testing.T) {
	db := dbm.NewMemDB()
	defer testutil.CloseDB(t, db)
	bz, err := gogotypes.StdInt64Marshal(200)
	require.NoError(t, err)
	require.NoError(t, db.Set([]byte(earliestVersionKey), bz))
	require.NoError(t, advanceEarliestVersion(db, 215, 116))
	got, err := db.Get([]byte(earliestVersionKey))
	require.NoError(t, err)
	require.Equal(t, bz, got)
	require.NoError(t, advanceEarliestVersion(db, 215, 201))
	got, err = db.Get([]byte(earliestVersionKey))
	require.NoError(t, err)
	var decoded int64
	require.NoError(t, gogotypes.StdInt64Unmarshal(&decoded, got))
	require.EqualValues(t, 201, decoded)
}

func TestMalformedEarliestRejectsBeforeTreeMutation(t *testing.T) {
	db := dbm.NewMemDB()
	defer testutil.CloseDB(t, db)
	testutil.WriteAppStore(t, db, "bank", 20)
	testutil.WriteCommitInfo(t, db, 20, "bank")
	require.NoError(t, db.Set([]byte("s/1"), []byte("old")))
	require.NoError(t, db.Set([]byte(earliestVersionKey), []byte{0xff}))
	_, err := Prune(context.Background(), db, metadataOptions(5))
	require.ErrorContains(t, err, "decode earliest version")
	require.Len(t, retainedTreeHashes(t, db, 1, 20), 20)
	bz, err := db.Get([]byte("s/1"))
	require.NoError(t, err)
	require.Equal(t, []byte("old"), bz)
}

// Enforce the iterator/write contract and inject failures below PrefixDB so
// the integration test fails during actual IAVL deletion, after validation.
type trackedMetadataDB struct {
	dbm.DB
	iterators, batches, maxDeletes int
	failDeletePrefix               []byte
	failBatch                      string
}

func (db *trackedMetadataDB) Iterator(start, end []byte) (dbm.Iterator, error) {
	it, err := db.DB.Iterator(start, end)
	if err != nil {
		return nil, err
	}
	db.iterators++
	return &trackedIterator{Iterator: it, db: db}, nil
}

func (db *trackedMetadataDB) NewBatch() dbm.Batch {
	return &trackedBatch{Batch: db.DB.NewBatch(), db: db}
}

func (db *trackedMetadataDB) NewBatchWithSize(size int) dbm.Batch {
	return &trackedBatch{Batch: db.DB.NewBatchWithSize(size), db: db}
}

type trackedIterator struct {
	dbm.Iterator
	db *trackedMetadataDB
}

func (it *trackedIterator) Close() error { it.db.iterators--; return it.Iterator.Close() }

type trackedBatch struct {
	dbm.Batch
	db      *trackedMetadataDB
	deletes int
}

func (b *trackedBatch) Delete(key []byte) error {
	if b.db.failBatch == "delete" || (len(b.db.failDeletePrefix) > 0 && bytes.HasPrefix(key, b.db.failDeletePrefix)) {
		return errors.New("injected delete failure")
	}
	b.deletes++
	return b.Batch.Delete(key)
}
func (b *trackedBatch) WriteSync() error {
	if b.db.iterators != 0 {
		return errors.New("write while iterator remains open")
	}
	if b.db.failBatch == "write" {
		return errors.New("injected write failure")
	}
	b.db.batches++
	if b.deletes > b.db.maxDeletes {
		b.db.maxDeletes = b.deletes
	}
	return b.Batch.WriteSync()
}
func (b *trackedBatch) Close() error {
	err := b.Batch.Close()
	if b.db.failBatch == "close" {
		return errors.Join(err, errors.New("injected close failure"))
	}
	return err
}
