package toolset

import (
	"fmt"
	"os"
	"path/filepath"

	flag "github.com/spf13/pflag"

	databasecore "github.com/iotaledger/hornet/core/database"
	"github.com/iotaledger/hornet/pkg/database"
	"github.com/iotaledger/hornet/pkg/model/storage"
)

func databaseResetHealth(args []string) error {

	fs := flag.NewFlagSet("", flag.ContinueOnError)
	databasePathFlag := fs.String(FlagToolDatabasePath, DefaultValueMainnetDatabasePath, "the path to the database folder (containing the 'tangle' and 'utxo' databases)")
	resetTaintedFlag := fs.Bool(FlagToolDatabaseResetTainted, false, "also reset the tainted flag of the database")

	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage of %s:\n", ToolDatabaseResetHealth)
		fs.PrintDefaults()
		println(fmt.Sprintf("\nexample: %s --%s %s",
			ToolDatabaseResetHealth,
			FlagToolDatabasePath,
			DefaultValueMainnetDatabasePath))
	}

	if err := parseFlagSet(fs, args); err != nil {
		return err
	}

	if len(*databasePathFlag) == 0 {
		return fmt.Errorf("'%s' not specified", FlagToolDatabasePath)
	}

	resetDatabaseHealth := func(path string, name string, resetTainted bool) error {

		dbExists, err := database.DatabaseExists(path)
		if err != nil {
			return err
		}

		if !dbExists {
			return fmt.Errorf("database %s does not exist (%s)", name, path)
		}

		dbStore, err := database.StoreWithDefaultSettings(path, false)
		if err != nil {
			return fmt.Errorf("%s database initialization failed: %w", name, err)
		}
		defer func() { _ = dbStore.Close() }()

		healthTracker, err := storage.NewStoreHealthTracker(dbStore)
		if err != nil {
			return err
		}

		corrupted, err := healthTracker.IsCorrupted()
		if err != nil {
			return err
		}

		tainted, err := healthTracker.IsTainted()
		if err != nil {
			return err
		}

		if err := healthTracker.MarkHealthy(); err != nil {
			return err
		}

		if resetTainted {
			if err := healthTracker.MarkUntainted(); err != nil {
				return err
			}
		}

		if err := healthTracker.Flush(); err != nil {
			return err
		}

		taintedAfter := tainted && !resetTainted

		fmt.Printf(`    >
        - Database:       %s
        - Healthy:        %s -> %s
        - Tainted:        %s -> %s`+"\n\n",
			name,
			yesOrNo(!corrupted), yesOrNo(true),
			yesOrNo(tainted), yesOrNo(taintedAfter),
		)

		if taintedAfter {
			fmt.Printf("WARNING: database %s is still tainted, use --%s to reset this flag as well\n\n", name, FlagToolDatabaseResetTainted)
		}

		return nil
	}

	for _, name := range []string{databasecore.TangleDatabaseDirectoryName, databasecore.UTXODatabaseDirectoryName} {
		if err := resetDatabaseHealth(filepath.Join(*databasePathFlag, name), name, *resetTaintedFlag); err != nil {
			return err
		}
	}

	return nil
}
