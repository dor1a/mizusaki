package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/dor1a/mizusaki/internal/agent"
	"github.com/dor1a/mizusaki/internal/status"
)

const statusTimeout = 2 * time.Minute

// printStatus prints every stack's status. It fails when one could not be
// worked out, not when one is OutOfSync.
func printStatus(stdout io.Writer) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	config, err := agent.LoadConfig(os.LookupEnv)
	if err != nil {
		return err
	}
	a, err := agent.New(config, os.LookupEnv)
	if err != nil {
		return err
	}
	r, err := a.Status(ctx)
	if err != nil {
		return err
	}
	if err := writeReport(stdout, r); err != nil {
		return err
	}
	unknown := 0
	for _, st := range r.Stacks {
		if st.Sync == status.Unknown {
			unknown++
		}
	}
	if unknown > 0 {
		return fmt.Errorf("the status of %d of %d stacks is unknown", unknown, len(r.Stacks))
	}
	return nil
}

func writeReport(w io.Writer, r agent.Report) error {
	fmt.Fprintf(w, "%s, Compose %s\n%s\n\n", r.Dir, r.Compose, checkoutLine(r))
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "STACK\tSYNC\tHEALTH\tSERVICES")
	for _, st := range r.Stacks {
		if st.Sync == status.Unknown {
			fmt.Fprintf(tw, "%s\t%s\t-\t-\n", st.Name, st.Sync)
			continue
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\n", st.Name, st.Sync, st.Health, len(st.Services))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	// What there is to say about a stack goes under the table, so the table
	// keeps its columns.
	var notes strings.Builder
	for _, st := range r.Stacks {
		if st.Err != nil {
			fmt.Fprintf(&notes, "%s: %v\n", st.Name, st.Err)
		}
		for _, s := range st.Services {
			if len(s.Why) > 0 {
				fmt.Fprintf(&notes, "%s/%s: %s, %s: %s\n", st.Name, s.Name, s.Sync, s.Health, strings.Join(s.Why, "; "))
			}
		}
		for _, name := range st.Orphans {
			fmt.Fprintf(&notes, "%s: container %s belongs to no service in the files\n", st.Name, name)
		}
	}
	if notes.Len() > 0 {
		fmt.Fprintf(w, "\n%s", notes.String())
	}
	return nil
}

func checkoutLine(r agent.Report) string {
	c := r.Checkout
	line := "checkout " + c.Commit[:min(7, len(c.Commit))]
	if c.Branch != "" {
		line += " on " + c.Branch
	}
	if c.Upstream != "" {
		line += fmt.Sprintf(", %d behind %s", c.Behind, c.Upstream)
		if !c.Fetched.IsZero() {
			line += " as fetched " + c.Fetched.Format("2006-01-02 15:04 MST")
		}
	}
	if c.Changed > 0 {
		line += fmt.Sprintf(", %d files changed and not committed", c.Changed)
	}
	return line
}
