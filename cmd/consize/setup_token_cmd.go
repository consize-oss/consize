package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/consize-oss/consize/internal/audit"
	"github.com/consize-oss/consize/internal/store"
)

// runSetupToken issues the token that creates the first administrator. Anyone
// who can run it already has the installation's database credentials.
func runSetupToken(parent context.Context, args []string) error {
	databaseURL, _, cfg, timeout, err := databaseCommand("setup-token", "", args)
	if err != nil {
		return err
	}
	if cfg != nil && !cfg.Auth.Enabled {
		fmt.Fprintln(os.Stderr, "note: authentication is off in this configuration; turn on auth.enabled to use accounts")
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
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
