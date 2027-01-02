package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/user"
	"strings"
	"time"

	"github.com/consize-oss/consize/internal/setup"
	"github.com/consize-oss/consize/internal/store"
)

// recoverAdministratorUsage is printed for every mistake in the arguments.
const recoverAdministratorUsage = `usage: consize recover-administrator [-config path] [-timeout duration] -reason text -confirm "recover <account>"
       [-reset-password] [-clear-mfa] [-re-enable] [-promote] [-local-sign-in-for duration]
       [-operator identity] [-dry-run] <username or email>`

// recoveryRun holds what the flags say, apart from how they were read, so the
// steps can be tested without a process.
type recoveryRun struct {
	Account        string
	Reason         string
	Confirm        string
	Operator       string
	ResetPassword  bool
	ClearMFA       bool
	Reenable       bool
	Promote        bool
	LocalSignInFor time.Duration
	DryRun         bool
}

// confirmation is the exact text the operator types to go ahead. It names the
// account as typed, so a command pasted from another incident does not run.
func confirmation(account string) string { return "recover " + account }

// runRecoverAdministrator restores one administrator. It is a local command on
// purpose: it works on the database directly and needs the installation's
// identity key, so network access to the API is not enough, and no HTTP request
// can start it.
func runRecoverAdministrator(parent context.Context, args []string) error {
	fs := flag.NewFlagSet("recover-administrator", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configPath := fs.String("config", "", "Path to the Consize configuration, if it names the database")
	timeout := fs.Duration("timeout", defaultStorageOperationTimeout, "Maximum time to wait for PostgreSQL")
	run := recoveryRun{}
	fs.StringVar(&run.Reason, "reason", "", "Why access is being restored, written for the audit record")
	fs.StringVar(&run.Confirm, "confirm", "", `Type "recover <account>" to go ahead`)
	fs.StringVar(&run.Operator, "operator", "", "Who is running this, as you want it recorded; defaults to the operating-system user, host and pod")
	fs.BoolVar(&run.ResetPassword, "reset-password", false, "Print a one-time value that sets a new password")
	fs.BoolVar(&run.ClearMFA, "clear-mfa", false, "Remove every second factor, so the person sets one up at next sign-in")
	fs.BoolVar(&run.Reenable, "re-enable", false, "Turn a disabled account back on")
	fs.BoolVar(&run.Promote, "promote", false, "Make the account an administrator, only when no administrator is active")
	fs.DurationVar(&run.LocalSignInFor, "local-sign-in-for", 0, "Allow this person to sign in locally for this long, while it is off for everyone else (up to 24h)")
	fs.BoolVar(&run.DryRun, "dry-run", false, "Show what would happen and change nothing")
	if err := fs.Parse(args); err != nil {
		return exitError{exitUsage, recoverAdministratorUsage}
	}
	if fs.NArg() != 1 || *timeout <= 0 {
		return exitError{exitUsage, recoverAdministratorUsage}
	}
	run.Account = fs.Arg(0)
	if err := run.check(); err != nil {
		return err
	}
	// Anyone who can read the database password but not the installation's
	// identity key is not the operator of this installation.
	keyring, err := setup.IdentityKeyring(os.Getenv)
	if err != nil {
		return exitError{exitUsage, err.Error()}
	}
	if keyring == nil {
		return exitError{exitUsage, "this command needs the installation's identity key: set " + setup.IdentityKeyEnv + " as the server does"}
	}
	databaseURL, cfg, err := databaseSettings(*configPath)
	if err != nil {
		return err
	}
	if cfg != nil && !cfg.Auth.Enabled {
		fmt.Fprintln(os.Stderr, "note: authentication is off in this configuration; turn on auth.enabled to use accounts")
	}
	if run.Operator == "" {
		run.Operator = defaultOperator()
	}
	ctx, cancel := context.WithTimeout(parent, *timeout)
	defer cancel()
	return recoverAdministrator(ctx, databaseURL, run, os.Stdout, os.Stderr)
}

// check refuses a run that is missing something, before the database is opened.
func (r recoveryRun) check() error {
	switch {
	case strings.TrimSpace(r.Account) == "":
		return exitError{exitUsage, recoverAdministratorUsage}
	case strings.TrimSpace(r.Reason) == "":
		return exitError{exitUsage, "say why with -reason; it is written to the audit record"}
	case len(strings.TrimSpace(r.Reason)) > store.RecoveryReasonLimit:
		return exitError{exitUsage, fmt.Sprintf("-reason can be up to %d characters", store.RecoveryReasonLimit)}
	case !r.ResetPassword && !r.ClearMFA && !r.Reenable && !r.Promote && r.LocalSignInFor <= 0:
		return exitError{exitUsage, "choose what to do: -reset-password, -clear-mfa, -re-enable, -promote or -local-sign-in-for"}
	case r.LocalSignInFor < 0 || r.LocalSignInFor > store.MaxLocalSignInException:
		return exitError{exitUsage, "-local-sign-in-for can be up to 24h"}
	case !r.DryRun && r.Confirm != confirmation(r.Account):
		return exitError{exitUsage, fmt.Sprintf("nothing was changed. To go ahead, add: -confirm %q", confirmation(r.Account))}
	}
	return nil
}

// defaultOperator names the local user, host and, in Kubernetes, the pod. None
// of it is verified: anyone with the database credentials can claim any name.
func defaultOperator() string {
	name := "unknown"
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}
	host, _ := os.Hostname()
	out := name + "@" + host
	if pod := os.Getenv("POD_NAME"); pod != "" {
		out += " (pod " + pod + ")"
	}
	return out
}

// recoverAdministrator writes the reset value, if one was asked for, only to
// out, so it can be piped and never reaches a log. Everything else goes to notes.
func recoverAdministrator(ctx context.Context, databaseURL string, run recoveryRun, out, notes io.Writer) error {
	st, err := store.OpenPostgres(ctx, databaseURL)
	if err != nil {
		return err
	}
	defer st.Close()

	request := store.RecoveryRequest{
		Identifier: run.Account, Reason: run.Reason, Operator: run.Operator,
		ClearMFA: run.ClearMFA, Reenable: run.Reenable, Promote: run.Promote,
		LocalSignInFor: run.LocalSignInFor, DryRun: run.DryRun,
	}
	var value string
	if run.ResetPassword {
		var hash []byte
		if value, hash, err = store.NewOneTimeSecret(); err != nil {
			return err
		}
		request.ResetHash = hash
		request.ResetExpires = time.Now().Add(store.RecoveryResetLifetime)
	}
	result, err := st.RecoverAdministrator(ctx, request)
	if err != nil {
		return explainRecovery(err)
	}

	heading := "Recovery finished"
	if result.DryRun {
		heading = "Dry run: nothing was changed. A real run would do this"
	}
	fmt.Fprintf(notes, "%s for %s (%s).\n", heading, result.User.Username, result.User.Role)
	fmt.Fprintf(notes, "  Sessions ended:            %d\n", result.SessionsRevoked)
	fmt.Fprintf(notes, "  Reset values revoked:      %d\n", result.ResetLinksRevoked)
	fmt.Fprintf(notes, "  Recovery codes revoked:    %d\n", result.RecoveryCodesRevoked)
	for _, action := range result.Actions {
		switch action {
		case store.RecoveryReset:
			fmt.Fprintf(notes, "  A one-time reset value is issued; it works once, for %s.\n", store.RecoveryResetLifetime)
		case store.RecoveryClearMFA:
			fmt.Fprintf(notes, "  Second factors removed:    %d. They set one up at next sign-in.\n", result.FactorsRemoved)
		case store.RecoveryReenable:
			fmt.Fprintln(notes, "  The account is enabled.")
		case store.RecoveryLocalSignIn:
			fmt.Fprintf(notes, "  Local sign-in is allowed for them until %s.\n", result.LocalSignInUntil.Local().Format("15:04 MST on 2 January 2006"))
		case store.RecoveryPromote:
			fmt.Fprintln(notes, "  The account is now an administrator.")
		}
	}
	if result.DryRun {
		return nil
	}
	fmt.Fprintf(notes, "Recorded as run by %q. That name is as you gave it; Consize cannot prove who ran this.\n", run.Operator)
	fmt.Fprintln(notes, "Every administrator will see a notice when they next sign in.")
	if value != "" {
		if _, err := fmt.Fprintln(out, value); err != nil {
			return err
		}
		fmt.Fprintf(notes, "\nThe reset value above is shown once and is not stored. It works until %s.\n", result.ResetExpiresAt.Local().Format("15:04 MST"))
	}
	return nil
}

// explainRecovery gives an operator the reason in words. The store's errors
// have fixed text that holds no value.
func explainRecovery(err error) error {
	switch {
	case errors.Is(err, store.ErrInvalidIdentityInput), errors.Is(err, store.ErrRecoveryNothingToDo):
		return exitError{exitUsage, err.Error()}
	}
	return fmt.Errorf("recovery refused, and nothing was changed: %w", err)
}
