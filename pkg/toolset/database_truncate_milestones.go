package toolset

import (
	"fmt"
	"os"

	flag "github.com/spf13/pflag"

	"github.com/iotaledger/hornet/pkg/model/milestone"
)

// databaseTruncateMilestones deletes all milestones above the target index (default: the ledger index) from the database.
// This is needed if the database contains milestones that can't be confirmed anymore (e.g. the milestone message got lost),
// because the node would otherwise wait forever for these milestones to become solid.
func databaseTruncateMilestones(args []string) error {

	fs := flag.NewFlagSet("", flag.ContinueOnError)
	databasePathFlag := fs.String(FlagToolDatabasePath, DefaultValueMainnetDatabasePath, "the path to the database folder (containing the 'tangle' and 'utxo' databases)")
	targetIndexFlag := fs.Uint32(FlagToolDatabaseTargetIndex, 0, "all milestones above this index are deleted (optional, default: the ledger index)")

	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage of %s:\n", ToolDatabaseTruncateMilestones)
		fs.PrintDefaults()
		println(fmt.Sprintf("\nexample: %s --%s %s",
			ToolDatabaseTruncateMilestones,
			FlagToolDatabasePath,
			DefaultValueMainnetDatabasePath))
	}

	if err := parseFlagSet(fs, args); err != nil {
		return err
	}

	if len(*databasePathFlag) == 0 {
		return fmt.Errorf("'%s' not specified", FlagToolDatabasePath)
	}

	tangleStore, err := getTangleStorage(*databasePathFlag, "database", string(DefaultValueDatabaseEngine), true, false, true, false, true)
	if err != nil {
		return err
	}
	defer func() {
		tangleStore.ShutdownStorages()
		_ = tangleStore.FlushAndCloseStores()
	}()

	ledgerIndex, err := tangleStore.UTXOManager().ReadLedgerIndex()
	if err != nil {
		return err
	}

	targetIndex := ledgerIndex
	if *targetIndexFlag != 0 {
		targetIndex = milestone.Index(*targetIndexFlag)
	}

	if targetIndex < ledgerIndex {
		return fmt.Errorf("target index (%d) is older than the ledger index (%d)", targetIndex, ledgerIndex)
	}

	var milestonesToDelete []milestone.Index
	tangleStore.ForEachMilestoneIndex(func(msIndex milestone.Index) bool {
		if msIndex > targetIndex {
			milestonesToDelete = append(milestonesToDelete, msIndex)
		}
		return true
	})

	for _, msIndex := range milestonesToDelete {
		println(fmt.Sprintf("deleting milestone %d", msIndex))
		tangleStore.DeleteMilestone(msIndex)
	}

	println(fmt.Sprintf("deleted %d milestones above index %d (ledger index: %d)", len(milestonesToDelete), targetIndex, ledgerIndex))

	return nil
}
