package cometbft

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"

	statepb "github.com/cometbft/cometbft/proto/tendermint/state"
	typespb "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
)

const (
	validatorHistory = "validatorsKey"
	parameterHistory = "consensusParamsKey"
	// CometBFT state/store.go lastStoredHeightFor in both v0.38.26 and
	// v0.39.3. The checkpoint interval is independent of the evidence limits.
	validatorCheckpointInterval = 100000
)

// ConsensusHistoryPlan protects all retained lookups and their full source
// records. The zero value leaves a sparse or unverified history untouched.
type ConsensusHistoryPlan struct {
	first                        int64
	stateHash                    [32]byte
	validatorRefs, parameterRefs map[int64]bool
}

// PlanConsensusHistory receives the exclusive cutoff already authenticated
// against block timestamps and capped at the blockstore base. Keep the previous
// height too, including the validators responsible for the previous commit.
func PlanConsensusHistory(ctx context.Context, states dbm.DB, before int64) (ConsensusHistoryPlan, error) {
	var plan ConsensusHistoryPlan
	if err := ctx.Err(); err != nil || before <= 2 {
		return plan, err
	}
	if err := checkKeyLayout(states, "state"); err != nil {
		return plan, err
	}
	raw, err := states.Get([]byte("stateKey"))
	if err != nil {
		return plan, err
	}
	var state statepb.State
	if err := state.Unmarshal(raw); err != nil {
		return plan, err
	}
	tip := state.LastBlockHeight
	ev := state.ConsensusParams.Evidence
	if tip < 1 || tip > math.MaxInt64-2 || state.InitialHeight < 1 || state.InitialHeight > tip ||
		ev == nil || ev.MaxAgeNumBlocks <= 0 || ev.MaxAgeDuration <= 0 || before > tip-ev.MaxAgeNumBlocks {
		return plan, fmt.Errorf("unsafe consensus history cutoff %d at height %d", before, tip)
	}
	if before-1 <= state.InitialHeight {
		return plan, nil
	}
	first := before - 1
	// Save writes validators for the next two blocks and params for the next
	// block. Validate both ranges before the caller makes its first write.
	vs, err := retainedHistory(ctx, states, validatorHistory, first, tip+2, state.LastHeightValidatorsChanged)
	if err != nil {
		return plan, err
	}
	ps, err := retainedHistory(ctx, states, parameterHistory, first, tip+1, state.LastHeightConsensusParamsChanged)
	if err != nil {
		return plan, err
	}
	return ConsensusHistoryPlan{first: first, stateHash: sha256.Sum256(raw), validatorRefs: vs, parameterRefs: ps}, nil
}

func retainedHistory(ctx context.Context, db dbm.DB, name string, first, last, liveChange int64) (refs map[int64]bool, err error) {
	it, err := db.Iterator([]byte(name+":"), []byte(name+";"))
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	refs = map[int64]bool{liveChange: true}
	full := make(map[int64]bool)
	var count int64
	for ; it.Valid(); it.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		h := canonicalHeight(it.Key()[len(name)+1:])
		if h < first {
			continue
		}
		if h > last {
			return nil, fmt.Errorf("unexpected %s height %d beyond %d", name, h, last)
		}
		change, complete, err := decodeHistory(name, h, it.Value())
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", name, h, err)
		}
		count++
		if complete {
			full[h] = true
		}
		refs[change] = true
		if name == validatorHistory && !complete {
			refs[max(change, h-h%validatorCheckpointInterval)] = true
		}
	}
	if err := it.Error(); err != nil {
		return nil, err
	}
	// Canonical keys are unique. Counting them avoids relying on the lexical
	// order of decimal heights and permits arbitrary gaps below first.
	if count != last-first+1 {
		return nil, fmt.Errorf("incomplete %s history in [%d,%d]: found %d records", name, first, last, count)
	}
	for h := range refs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if h >= first {
			if !full[h] {
				return nil, fmt.Errorf("missing full %s reference at %d", name, h)
			}
			delete(refs, h)
			continue
		}
		raw, err := db.Get(fmt.Appendf(nil, "%s:%d", name, h))
		if err != nil {
			return nil, err
		}
		_, complete, err := decodeHistory(name, h, raw)
		if err != nil || !complete {
			return nil, fmt.Errorf("missing or invalid full %s reference at %d", name, h)
		}
	}
	return refs, nil
}

// decodeHistory reads the on-disk protobuf directly. CometBFT's store exits
// the process on a corrupt protobuf, which would bypass preflight error handling.
func decodeHistory(name string, h int64, raw []byte) (change int64, complete bool, err error) {
	if name == validatorHistory {
		var v statepb.ValidatorsInfo
		if err := v.Unmarshal(raw); err != nil {
			return 0, false, err
		}
		change, complete = v.LastHeightChanged, v.ValidatorSet != nil
		if complete {
			if _, err := types.ValidatorSetFromProto(v.ValidatorSet); err != nil {
				return 0, false, err
			}
		}
	} else {
		var p statepb.ConsensusParamsInfo
		if err := p.Unmarshal(raw); err != nil {
			return 0, false, err
		}
		params := p.ConsensusParams
		change, complete = p.LastHeightChanged, !params.Equal(&typespb.ConsensusParams{})
		if complete {
			if params.Block == nil || params.Evidence == nil || params.Validator == nil || params.Version == nil {
				return 0, false, errors.New("incomplete consensus parameters")
			}
			if err := types.ConsensusParamsFromProto(params).ValidateBasic(); err != nil {
				return 0, false, err
			}
		}
	}
	if change < 1 || change > h || (!complete && (change == h || (name == validatorHistory && h%validatorCheckpointInterval == 0))) {
		return 0, false, fmt.Errorf("invalid change height %d or missing full record", change)
	}
	return change, complete, nil
}

// Apply only removes canonical, decodable history keys. The live state,
// ABCI responses, offline state-sync marker and all other namespaces survive.
func (p ConsensusHistoryPlan) Apply(ctx context.Context, states dbm.DB) (validators, params int64, err error) {
	if p.first == 0 {
		return 0, 0, nil
	}
	raw, err := states.Get([]byte("stateKey"))
	if err != nil {
		return 0, 0, err
	}
	if sha256.Sum256(raw) != p.stateHash {
		return 0, 0, errors.New("consensus state changed after history preflight")
	}
	validators, err = p.pruneFamily(ctx, states, validatorHistory, p.validatorRefs)
	if err != nil {
		return validators, 0, err
	}
	params, err = p.pruneFamily(ctx, states, parameterHistory, p.parameterRefs)
	return validators, params, err
}

func (p ConsensusHistoryPlan) pruneFamily(ctx context.Context, db dbm.DB, name string, refs map[int64]bool) (int64, error) {
	var deleted int64
	for start := []byte(name + ":"); start != nil; {
		batch := db.NewBatch()
		next, n, err := p.historyPage(ctx, db, batch, name, refs, start)
		if err == nil {
			err = ctx.Err()
		}
		if err == nil && n > 0 {
			err = batch.WriteSync()
		}
		if err = errors.Join(err, batch.Close()); err != nil {
			return deleted, err
		}
		deleted += n
		start = next
	}
	return deleted, nil
}

func (p ConsensusHistoryPlan) historyPage(ctx context.Context, db dbm.DB, batch dbm.Batch, name string, refs map[int64]bool, start []byte) (next []byte, n int64, err error) {
	it, err := db.Iterator(start, []byte(name+";"))
	if err != nil {
		return nil, 0, err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	for i := 0; it.Valid(); i++ {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		key := it.Key()
		if i == 2048 {
			return bytes.Clone(key), n, it.Error()
		}
		h := canonicalHeight(key[len(name)+1:])
		if h > 0 && h < p.first && !refs[h] {
			if _, _, err := decodeHistory(name, h, it.Value()); err == nil {
				if err := batch.Delete(bytes.Clone(key)); err != nil {
					return nil, 0, err
				}
				n++
			}
		}
		it.Next()
	}
	return nil, n, it.Error()
}
