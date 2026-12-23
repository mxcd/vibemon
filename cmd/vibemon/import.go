package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/govengers/config/v2"

	"github.com/mxcd/vibemon/internal/core"
	"github.com/mxcd/vibemon/internal/sharedstate"
)

const stateUsage = "usage: vibemon state import --state <dir> --codex-homes <dir> [--check]"

// runState is vibemon state: the import of an installation with files into the shared state. The old
// server has to be stopped. It reads VIBEMON_SEAL_KEYS and DATABASE_URL.
func runState(args []string, out io.Writer) error {
	if len(args) == 0 || args[0] != "import" {
		return errors.New(stateUsage)
	}
	flags := flag.NewFlagSet("state import", flag.ContinueOnError)
	stateDir := flags.String("state", "", "the state directory of the old server")
	homes := flags.String("codex-homes", "", "the directory of its codex homes")
	check := flags.Bool("check", false, "read and seal everything, write nothing")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() > 0 || *stateDir == "" || *homes == "" {
		return errors.New(stateUsage)
	}
	var databaseURL, sealKeys string
	if err := config.LoadConfigWithOptions([]config.Value{
		config.String("DATABASE_URL").NotEmpty().Sensitive().Into(&databaseURL),
		config.String("VIBEMON_SEAL_KEYS").NotEmpty().Sensitive().Into(&sealKeys),
	}, &config.LoadConfigOptions{DisableDotEnv: true}); err != nil {
		return err
	}
	sealer, err := sealerOf(sealKeys)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// A dry run writes nothing, not even the schema, so it also takes the database of the version
	// before, which has no tables for the shared state.
	if !*check {
		db, err := openDatabase(ctx, databaseURL, "")
		if err != nil {
			return err
		}
		if err := db.Close(); err != nil {
			return err
		}
	}
	store, err := sharedstate.Open(ctx, &sharedstate.Options{URL: databaseURL, Sealer: sealer, Holder: "import"})
	if err != nil {
		return err
	}
	defer store.Close()
	at, done, err := store.ImportedAt(ctx)
	if err != nil {
		return err
	}
	if done {
		fmt.Fprintf(out, "the import was completed on %s; nothing was changed\n", at.UTC().Format("02.01.2006 15:04:05 UTC"))
		return nil
	}
	source, err := core.OpenImportSource(*stateDir, *homes)
	if err != nil {
		return err
	}
	defer source.Close()
	err = store.Import(ctx, source, *check)
	for _, note := range source.Notes {
		fmt.Fprintln(os.Stderr, "vibemon: "+note)
	}
	if err != nil {
		return err
	}
	if *check {
		migrated, err := store.Migrated(ctx)
		if err != nil {
			return err
		}
		if !migrated {
			fmt.Fprintln(out, "the database has no tables for the shared state yet: the import will make them")
		}
		fmt.Fprintln(out, "the installation can be imported; nothing was written")
		return nil
	}
	fmt.Fprintln(out, "the import is complete")
	return nil
}
