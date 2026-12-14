package toolset

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	flag "github.com/spf13/pflag"

	databasecore "github.com/iotaledger/hornet/core/database"
	"github.com/iotaledger/hornet/pkg/dag"
	"github.com/iotaledger/hornet/pkg/database"
	"github.com/iotaledger/hornet/pkg/model/milestone"
	"github.com/iotaledger/hornet/pkg/model/storage"
	"github.com/iotaledger/hornet/pkg/whiteflag"
)

// databaseRebuildLedger rebuilds the UTXO database (ledger state, milestone diffs and ledger index)
// by loading the genesis snapshot and re-applying all milestones found in the tangle database.
// The source tangle database is only used for reading the messages and milestones,
// except that missing "referenced" flags of messages are restored on the way.
func databaseRebuildLedger(args []string) error {

	fs := flag.NewFlagSet("", flag.ContinueOnError)
	databasePathSourceFlag := fs.String(FlagToolDatabasePathSource, "", "the path to the source database folder (containing the 'tangle' database)")
	databasePathTargetFlag := fs.String(FlagToolDatabasePathTarget, "", "the path to the new 'utxo' database folder that should be created (must not exist)")
	genesisSnapshotFilePathFlag := fs.String(FlagToolSnapshotPath, "", "the path to the genesis snapshot file")
	targetIndexFlag := fs.Uint32(FlagToolDatabaseTargetIndex, 0, "the target milestone index to rebuild the ledger to (optional, default: all milestones in the database)")
	prefetchWorkersFlag := fs.Int("prefetchWorkers", 16, "the amount of workers that load the cones of upcoming milestones in parallel (0 to disable)")
	prefetchWindowFlag := fs.Uint32("prefetchWindow", 100, "how many milestones the prefetch workers may run ahead")

	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage of %s:\n", ToolDatabaseRebuildLedger)
		fs.PrintDefaults()
		println(fmt.Sprintf("\nexample: %s --%s %s --%s %s --%s %s",
			ToolDatabaseRebuildLedger,
			FlagToolDatabasePathSource,
			"mainnetdb",
			FlagToolDatabasePathTarget,
			"mainnetdb/utxo_rebuilt",
			FlagToolSnapshotPath,
			"snapshots/mainnet/full_snapshot_genesis.bin"))
	}

	if err := parseFlagSet(fs, args); err != nil {
		return err
	}

	if len(*databasePathSourceFlag) == 0 {
		return fmt.Errorf("'%s' not specified", FlagToolDatabasePathSource)
	}
	if len(*databasePathTargetFlag) == 0 {
		return fmt.Errorf("'%s' not specified", FlagToolDatabasePathTarget)
	}
	if len(*genesisSnapshotFilePathFlag) == 0 {
		return fmt.Errorf("'%s' not specified", FlagToolSnapshotPath)
	}

	if _, err := os.Stat(*databasePathTargetFlag); err == nil || !os.IsNotExist(err) {
		return fmt.Errorf("'%s' (%s) already exists", FlagToolDatabasePathTarget, *databasePathTargetFlag)
	}

	tangleDatabasePath := filepath.Join(*databasePathSourceFlag, databasecore.TangleDatabaseDirectoryName)
	tangleDatabaseExists, err := database.DatabaseExists(tangleDatabasePath)
	if err != nil {
		return err
	}
	if !tangleDatabaseExists {
		return fmt.Errorf("source tangle database does not exist (%s)", tangleDatabasePath)
	}

	// source storage: the existing tangle database and an in-memory dummy utxo database (the old utxo database is not touched)
	storeTangleSource, err := database.StoreWithDefaultSettings(tangleDatabasePath, false)
	if err != nil {
		return fmt.Errorf("source tangle database initialization failed: %w", err)
	}
	storeUTXODummy, err := database.StoreWithDefaultSettings("", true, database.EngineMapDB)
	if err != nil {
		return err
	}
	tangleStoreSource, err := storage.New(storeTangleSource, storeUTXODummy)
	if err != nil {
		return fmt.Errorf("source storage initialization failed: %w", err)
	}
	defer func() {
		tangleStoreSource.ShutdownStorages()
		_ = tangleStoreSource.FlushAndCloseStores()
	}()

	if err := checkSnapshotInfo(tangleStoreSource); err != nil {
		return err
	}

	// target storage: an in-memory dummy tangle database and the new utxo database
	storeTangleDummy, err := database.StoreWithDefaultSettings("", true, database.EngineMapDB)
	if err != nil {
		return err
	}
	storeUTXOTarget, err := database.StoreWithDefaultSettings(*databasePathTargetFlag, true, database.EngineRocksDB)
	if err != nil {
		return fmt.Errorf("target utxo database initialization failed: %w", err)
	}
	tangleStoreTarget, err := storage.New(storeTangleDummy, storeUTXOTarget)
	if err != nil {
		return fmt.Errorf("target storage initialization failed: %w", err)
	}
	defer func() {
		tangleStoreTarget.ShutdownStorages()
		_ = tangleStoreTarget.FlushAndCloseStores()
	}()

	println("loading genesis snapshot...")
	if err := loadGenesisSnapshot(tangleStoreTarget, *genesisSnapshotFilePathFlag, true, tangleStoreSource.SnapshotInfo().NetworkID); err != nil {
		return fmt.Errorf("loading genesis snapshot failed: %w", err)
	}

	if tangleStoreSource.SnapshotInfo().EntryPointIndex != tangleStoreTarget.SnapshotInfo().EntryPointIndex {
		return fmt.Errorf("entry point index does not match genesis snapshot index: (%d != %d)", tangleStoreSource.SnapshotInfo().EntryPointIndex, tangleStoreTarget.SnapshotInfo().EntryPointIndex)
	}

	utxoManagerTarget := tangleStoreTarget.UTXOManager()

	ledgerIndex, err := utxoManagerTarget.ReadLedgerIndex()
	if err != nil {
		return err
	}

	msIndexStart, msIndexEnd := getStorageMilestoneRange(tangleStoreSource)
	println(fmt.Sprintf("existing milestone range source database: %d-%d, genesis ledger index: %d", msIndexStart, msIndexEnd, ledgerIndex))

	if *targetIndexFlag != 0 {
		if milestone.Index(*targetIndexFlag) > msIndexEnd {
			return fmt.Errorf("target index (%d) is newer than the latest milestone in the database (%d)", *targetIndexFlag, msIndexEnd)
		}
		msIndexEnd = milestone.Index(*targetIndexFlag)
	}

	msIndexFirst := ledgerIndex + 1

	// the ledger computation walks the milestone cones one after another, which is bound by the read latency of the disk.
	// the prefetch workers load the cones of upcoming milestones in parallel, so the data is already cached.
	var confirmedIndex atomic.Uint32
	confirmedIndex.Store(uint32(ledgerIndex))
	prefetchCtx, prefetchCancel := context.WithCancel(context.Background())
	prefetchWg := &sync.WaitGroup{}
	defer func() {
		prefetchCancel()

		// wait for the prefetch workers to finish, but do not block the shutdown forever
		prefetchDone := make(chan struct{})
		go func() {
			prefetchWg.Wait()
			close(prefetchDone)
		}()

		select {
		case <-prefetchDone:
		case <-time.After(10 * time.Second):
			println("WARNING: prefetch workers did not stop in time")
		}
	}()

	if *prefetchWorkersFlag > 0 {
		prefetchIndexes := make(chan milestone.Index)

		prefetchWg.Add(1)
		go func() {
			defer prefetchWg.Done()
			defer close(prefetchIndexes)

			for msIndex := msIndexFirst; msIndex <= msIndexEnd; msIndex++ {
				for uint32(msIndex) > confirmedIndex.Load()+*prefetchWindowFlag {
					select {
					case <-prefetchCtx.Done():
						return
					case <-time.After(5 * time.Millisecond):
					}
				}

				select {
				case <-prefetchCtx.Done():
					return
				case prefetchIndexes <- msIndex:
				}
			}
		}()

		for i := 0; i < *prefetchWorkersFlag; i++ {
			prefetchWg.Add(1)
			go func() {
				defer prefetchWg.Done()

				// every worker walks a different milestone cone, so a simple traverser per worker is sufficient
				parentsTraverser := dag.NewParentsTraverser(tangleStoreSource)
				for msIndex := range prefetchIndexes {
					milestoneMessageID, err := getMilestoneMessageIDFromStorage(tangleStoreSource, msIndex)
					if err != nil {
						continue
					}

					cachedMsgMilestone := tangleStoreSource.CachedMessageOrNil(milestoneMessageID) // message +1
					if cachedMsgMilestone == nil {
						continue
					}
					parents := cachedMsgMilestone.Message().Parents()
					cachedMsgMilestone.Release(true) // message -1

					// errors are ignored, the prefetching only warms up the caches
					_ = parentsTraverser.Traverse(
						prefetchCtx,
						parents,
						func(cachedMsgMeta *storage.CachedMetadata) (bool, error) { // meta +1
							defer cachedMsgMeta.Release(true) // meta -1

							referenced, at := cachedMsgMeta.Metadata().ReferencedWithIndex()
							if referenced && at < msIndex {
								return false, nil
							}

							if cachedMsg := tangleStoreSource.CachedMessageOrNil(cachedMsgMeta.Metadata().MessageID()); cachedMsg != nil { // message +1
								cachedMsg.Release(true) // message -1
							}

							return true, nil
						},
						nil,
						nil,
						nil,
						false)
				}
			}()
		}
	}

	ts := time.Now()
	lastStatusTime := time.Now()
	var msgsTotal, txMsgsTotal, conflictingMsgsTotal int
	var rebuildErr error

	for msIndex := ledgerIndex + 1; msIndex <= msIndexEnd; msIndex++ {

		milestoneMessageID, err := getMilestoneMessageIDFromStorage(tangleStoreSource, msIndex)
		if err != nil {
			rebuildErr = err
			break
		}

		// messages referenced by this milestone in the current run.
		referencedMessages := make(map[string]struct{})

		confirmedMilestoneStats, _, err := whiteflag.ConfirmMilestone(
			utxoManagerTarget,
			tangleStoreSource,
			tangleStoreSource.CachedMessage,
			milestoneMessageID,
			// traversal stops if no more messages pass the given condition
			// Caution: condition func is not in DFS order
			func(cachedMsgMeta *storage.CachedMetadata) (bool, error) { // meta +1
				defer cachedMsgMeta.Release(true) // meta -1

				// messages referenced by older milestones are not traversed.
				// messages without the referenced flag are traversed as well, since the flag could have been lost.
				referenced, at := cachedMsgMeta.Metadata().ReferencedWithIndex()
				return !referenced || at >= msIndex, nil
			},
			func(meta *storage.MessageMetadata) bool {
				referenced, at := meta.ReferencedWithIndex()
				if referenced && at < msIndex {
					return true
				}

				_, exists := referencedMessages[meta.MessageID().ToMapKey()]
				return exists
			},
			func(meta *storage.MessageMetadata, referenced bool, msIndex milestone.Index) {
				referencedMessages[meta.MessageID().ToMapKey()] = struct{}{}
				if wasReferenced, at := meta.ReferencedWithIndex(); !wasReferenced || at != msIndex {
					meta.SetReferenced(referenced, msIndex)
				}
			},
			nil,
			nil,
			nil,
			nil,
			nil,
			nil,
			nil,
		)
		if err != nil {
			rebuildErr = fmt.Errorf("confirming milestone %d failed: %w", msIndex, err)
			break
		}

		ledgerIndex = msIndex
		confirmedIndex.Store(uint32(msIndex))
		msgsTotal += len(referencedMessages)
		txMsgsTotal += confirmedMilestoneStats.MessagesIncludedWithTransactions
		conflictingMsgsTotal += confirmedMilestoneStats.MessagesExcludedWithConflictingTransactions

		if time.Since(lastStatusTime) >= printStatusInterval {
			lastStatusTime = time.Now()
			elapsed := time.Since(ts)
			msPerSecond := float64(msIndex-msIndexFirst+1) / elapsed.Seconds()
			remaining := time.Duration(float64(msIndexEnd-msIndex)/msPerSecond) * time.Second
			println(fmt.Sprintf("rebuilt milestone %d/%d, msgs: %d, msgs with txs: %d, conflicting: %d, %.1f ms/s, elapsed: %v, remaining: ~%v",
				msIndex, msIndexEnd, msgsTotal, txMsgsTotal, conflictingMsgsTotal, msPerSecond, elapsed.Truncate(time.Second), remaining.Truncate(time.Second)))
		}
	}

	println(fmt.Sprintf("\nledger rebuilt up to milestone %d (latest milestone in database: %d), msgs: %d, msgs with txs: %d, conflicting: %d, took %v",
		ledgerIndex, msIndexEnd, msgsTotal, txMsgsTotal, conflictingMsgsTotal, time.Since(ts).Truncate(time.Second)))

	if rebuildErr != nil {
		println(fmt.Sprintf("\nWARNING: rebuilding stopped at milestone %d: %s", ledgerIndex+1, rebuildErr))
	}

	return nil
}
