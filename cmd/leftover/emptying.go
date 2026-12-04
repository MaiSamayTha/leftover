package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/MaiSamayTha/leftover/internal/vault"
)

// finishEmptying waits for emptied vault entries to be deleted, showing
// progress when there's a terminal to show it on. Ctrl-C stops waiting;
// what's left is deleted the next time.
func finishEmptying(v *vault.Vault, show bool) error {
	ctx, stop := interruptible()
	defer stop()
	show = show && useColor
	t := time.NewTicker(150 * time.Millisecond)
	defer t.Stop()
	for {
		st := v.Status()
		if !st.Running {
			if show {
				fmt.Fprint(os.Stderr, "\r\x1b[2K")
			}
			if st.Error != "" {
				return partialError(fmt.Sprintf("%s couldn't be deleted yet: %s. Close any app using it, then run leftover vault empty again", human(st.Bytes), st.Error))
			}
			return nil
		}
		if show {
			total := max(st.Total, st.Freed, 1)
			fmt.Fprintf(os.Stderr, "\r\x1b[2K%s %s of %s", dim("Deleting"), human(min(st.Freed, total)), human(total))
		}
		select {
		case <-ctx.Done():
			if show {
				fmt.Fprint(os.Stderr, "\r\x1b[2K")
			}
			return &exitErr{exitInterrupted, errors.New("stopped deleting; the rest is deleted the next time you empty the vault, scan, or open Leftover")}
		case <-t.C:
		}
	}
}

// waitForEmptying is the last thing Leftover does before exiting, so files
// a command emptied in the background (a scan empties expired vault items)
// are really gone. It says so if it takes more than a moment.
func waitForEmptying() {
	quick, cancel := context.WithTimeout(context.Background(), time.Second)
	err := vault.Wait(quick)
	cancel()
	if err == nil {
		return
	}
	fmt.Fprintln(os.Stderr, dim("Finishing deleting emptied vault items… (Ctrl-C stops; the rest is deleted next time)"))
	ctx, stop := interruptible()
	defer stop()
	vault.Wait(ctx)
}
