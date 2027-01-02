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
	"github.com/consize-oss/consize/internal/bootstrap"
	"github.com/consize-oss/consize/internal/config"
	"github.com/consize-oss/consize/internal/store"
)

// databaseCommand reads the flags shared by commands that work directly on the
// accounts database. Anyone who can run one already has its credentials.
func databaseCommand(name, operand string, args []string) (databaseURL string, rest []string, cfg *bootstrap.Config, timeout time.Duration, err error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	configPath := fs.String("config", "", "Path to the Consize configuration, if it names the database")
	limit := fs.Duration("timeout", defaultStorageOperationTimeout, "Maximum time to wait for PostgreSQL")
	if err := fs.Parse(args); err != nil {
		return "", nil, nil, 0, exitError{exitUsage, err.Error()}
	}
	want := 0
	if operand != "" {
		want, operand = 1, " "+operand
	}
	if fs.NArg() != want || *limit <= 0 {
		return "", nil, nil, 0, exitError{exitUsage, fmt.Sprintf("usage: consize %s [-config path] [-timeout duration]%s", name, operand)}
	}
	databaseURL, cfg, err = databaseSettings(*configPath)
	if err != nil {
		return "", nil, nil, 0, err
	}
	return databaseURL, fs.Args(), cfg, *limit, nil
}

// databaseSettings finds the database a command works on: the configuration
// file if one is named, else CONSIZE_DATABASE_URL.
func databaseSettings(configPath string) (databaseURL string, cfg *bootstrap.Config, err error) {
	if configPath != "" {
		loaded, err := config.LoadBootstrap(configPath)
		if err != nil {
			return "", nil, err
		}
		cfg, databaseURL = &loaded, loaded.DatabaseURL
	}
	if databaseURL == "" {
		databaseURL = os.Getenv("CONSIZE_DATABASE_URL")
	}
	if databaseURL == "" {
		return "", nil, exitError{exitUsage, "accounts need PostgreSQL: set CONSIZE_DATABASE_URL, or pass -config"}
	}
	return databaseURL, cfg, nil
}

func runClearLimit(parent context.Context, args []string) error {
	databaseURL, rest, _, timeout, err := databaseCommand("clear-sign-in-limit", "<username, email or IP address>", args)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	return clearLimit(ctx, databaseURL, rest[0], os.Stdout)
}

func clearLimit(ctx context.Context, databaseURL, target string, out io.Writer) error {
	if target == "" {
		return errors.New("name a username, email or IP address")
	}
	st, err := store.OpenPostgres(ctx, databaseURL)
	if err != nil {
		return err
	}
	defer st.Close()
	cleared, err := st.ClearAttempts(audit.WithActor(ctx, audit.Actor{Type: "service", ID: "consize-clear-sign-in-limit"}), target)
	if err != nil {
		return err
	}
	if cleared == 0 {
		fmt.Fprintln(out, "No attempts are counted against this person or address. If they still cannot sign in, clear the address they use too.")
		return nil
	}
	fmt.Fprintln(out, "Cleared. They can try again now.")
	return nil
}
