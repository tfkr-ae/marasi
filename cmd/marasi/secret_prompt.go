package main

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// promptSecret asks for one line on the terminal without echoing it. The
// prompt goes to stderr, so stdout keeps only the command's result.
func promptSecret(cmd *cobra.Command, prompt string) ([]byte, error) {
	stdin, ok := cmd.InOrStdin().(*os.File)
	if !ok || !term.IsTerminal(int(stdin.Fd())) {
		return nil, errors.New("the secret value requires --file, piped stdin, or a terminal to prompt on")
	}
	fd := int(stdin.Fd())
	state, err := term.GetState(fd)
	if err != nil {
		return nil, fmt.Errorf("reading terminal state: %w", err)
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if _, err := fmt.Fprint(cmd.ErrOrStderr(), prompt); err != nil {
		return nil, err
	}

	type result struct {
		value []byte
		err   error
	}
	read := make(chan result, 1)
	go func() {
		value, err := term.ReadPassword(fd)
		read <- result{value, err}
	}()
	var got result
	select {
	case got = <-read:
	case <-ctx.Done():
		// The read cannot be cancelled, so turn echo back on here before the
		// command exits and leaves the shell with a silent terminal.
		got.err = errors.Join(errors.New("interrupted"), term.Restore(fd, state))
	}
	// Enter was not echoed either.
	fmt.Fprintln(cmd.ErrOrStderr())
	if got.err != nil {
		return nil, fmt.Errorf("reading secret value: %w", got.err)
	}
	return got.value, nil
}
