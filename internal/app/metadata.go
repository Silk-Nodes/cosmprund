package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"

	dbm "github.com/cosmos/cosmos-db"
	gogotypes "github.com/cosmos/gogoproto/types"
)

const (
	earliestVersionKey = "s/earliest"
	metadataBatchSize  = 4096
)

// commitInfoHeight accepts only the canonical positive decimal keys written by
// SDK rootmulti. Other keys, including numeric-looking extension keys, survive.
func commitInfoHeight(key []byte) (int64, bool) {
	if len(key) < 3 || key[0] != 's' || key[1] != '/' || key[2] < '1' || key[2] > '9' {
		return 0, false
	}
	for _, b := range key[3:] {
		if b < '0' || b > '9' {
			return 0, false
		}
	}
	h, err := strconv.ParseInt(string(key[2:]), 10, 64)
	return h, err == nil
}

// pruneCommitInfo runs only after all IAVL stores finish pruning. Decimal keys
// sort lexicographically, so the cutoff must be compared numerically. Iterators
// are closed before every batch write, as required by the cosmos-db contract.
func pruneCommitInfo(ctx context.Context, db dbm.DB, through int64) (int64, error) {
	var deleted int64
	start := []byte("s/0")
	for {
		if err := ctx.Err(); err != nil {
			return deleted, err
		}
		keys, next, err := commitInfoPage(ctx, db, start, through)
		if err != nil {
			return deleted, err
		}
		if err := ctx.Err(); err != nil {
			return deleted, err
		}
		if len(keys) != 0 {
			if err := deleteCommitInfoBatch(db, keys); err != nil {
				return deleted, err
			}
			deleted += int64(len(keys))
		}
		if next == nil {
			return deleted, nil
		}
		start = next
	}
}

func commitInfoPage(ctx context.Context, db dbm.DB, start []byte, through int64) (keys [][]byte, next []byte, err error) {
	it, err := db.Iterator(start, []byte("s/:"))
	if err != nil {
		return nil, nil, err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	for n := 0; it.Valid() && n < metadataBatchSize; n++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		key := it.Key()
		if h, ok := commitInfoHeight(key); ok && h <= through {
			keys = append(keys, bytes.Clone(key))
		}
		// The appended NUL excludes this exact key but includes any longer key.
		next = append(bytes.Clone(key), 0)
		it.Next()
	}
	if !it.Valid() {
		next = nil
	}
	return keys, next, it.Error()
}

func deleteCommitInfoBatch(db dbm.DB, keys [][]byte) (err error) {
	batch := db.NewBatch()
	defer func() { err = errors.Join(err, batch.Close()) }()
	for _, key := range keys {
		if err := batch.Delete(key); err != nil {
			return err
		}
	}
	return batch.WriteSync()
}

// SDK store/v2 encodes s/earliest as gogoproto Int64Value and defaults to 1.
// Validate before pruning and never move an existing earliest height backwards.
func earliestVersion(db dbm.DB, latest int64) (int64, error) {
	bz, err := db.Get([]byte(earliestVersionKey))
	if err != nil {
		return 0, fmt.Errorf("read earliest version: %w", err)
	}
	if bz == nil {
		return 1, nil
	}
	var earliest int64
	if err := gogotypes.StdInt64Unmarshal(&earliest, bz); err != nil {
		return 0, fmt.Errorf("decode earliest version: %w", err)
	}
	if earliest < 1 || earliest > latest {
		return 0, fmt.Errorf("earliest version %d is outside committed range 1..%d", earliest, latest)
	}
	return earliest, nil
}

func advanceEarliestVersion(db dbm.DB, latest, earliest int64) error {
	old, err := earliestVersion(db, latest)
	if err != nil || old >= earliest {
		return err
	}
	bz, err := gogotypes.StdInt64Marshal(earliest)
	if err != nil {
		return fmt.Errorf("encode earliest version: %w", err)
	}
	if err := db.SetSync([]byte(earliestVersionKey), bz); err != nil {
		return fmt.Errorf("persist earliest version: %w", err)
	}
	return nil
}
