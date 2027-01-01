package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/config"
	"github.com/consize-oss/consize/internal/store"
)

// runSetupToken issues the token that creates the first administrator. Anyone
// who can run it already has the installation's database credentials.
func runSetupToken(parent context.Context, args []string) error {
	fs := flag.NewFlagSet("setup-token", flag.ContinueOnError)
	configPath := fs.String("config", "", "Path to the Consize configuration, if it names the database")
	timeout := fs.Duration("timeout", defaultStorageOperationTimeout, "Maximum time to wait for PostgreSQL")
	if err := fs.Parse(args); err != nil {
		return exitError{exitUsage, err.Error()}
	}
	if fs.NArg() > 0 || *timeout <= 0 {
		return exitError{exitUsage, "usage: consize setup-token [-config path] [-timeout duration]"}
	}
	databaseURL := ""
	if *configPath != "" {
		cfg, err := config.LoadBootstrap(*configPath)
		if err != nil {
			return err
		}
		databaseURL = cfg.DatabaseURL
		if !cfg.Auth.Enabled {
			fmt.Fprintln(os.Stderr, "note: authentication is off in this configuration; turn on auth.enabled to use accounts")
		}
	}
	if databaseURL == "" {
		databaseURL = os.Getenv("CONSIZE_DATABASE_URL")
	}
	if databaseURL == "" {
		return exitError{exitUsage, "accounts need PostgreSQL: set CONSIZE_DATABASE_URL, or pass -config"}
	}
	ctx, cancel := context.WithTimeout(parent, *timeout)
	defer cancel()
	return issueSetupToken(ctx, databaseURL, os.Stdout, os.Stderr)
}

// issueSetupToken writes only the token to out, so it can be piped.
func issueSetupToken(ctx context.Context, databaseURL string, out, notes io.Writer) error {
	st, err := store.OpenPostgres(ctx, databaseURL)
	if err != nil {
		return err
	}
	defer st.Close()
	value, hash, err := store.NewOneTimeSecret()
	if err != nil {
		return err
	}
	ctx = audit.WithActor(ctx, audit.Actor{Type: "service", ID: "consize-setup-token"})
	issued, err := st.CreateOneTimeToken(ctx, store.NewOneTimeToken{Purpose: store.PurposeSetup, Hash: hash, ExpiresAt: time.Now().Add(store.SetupLifetime)})
	if errors.Is(err, store.ErrSetupCompleted) {
		return errors.New("setup is already complete, so no token was issued")
	}
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(out, value); err != nil {
		return err
	}
	fmt.Fprintf(notes, "\nThis setup token works once, until %s. It is not shown again.\nAny earlier setup token has stopped working.\n", issued.ExpiresAt.Local().Format("15:04 MST on 2 January 2006"))
	return nil
}
