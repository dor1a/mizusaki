package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/dor1a/mizusaki/internal/agent"
	"github.com/dor1a/mizusaki/internal/compose"
	"github.com/dor1a/mizusaki/internal/protocol"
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

func writeReport(w io.Writer, r protocol.Report) error {
	fmt.Fprintf(w, "%s, Compose %s\n%s\n", r.Dir, r.Compose, checkoutLine(r))
	if r.Source != nil {
		fmt.Fprintln(w, sourceLine(*r.Source))
	}
	fmt.Fprintln(w)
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
	if len(r.Stacks) == 0 {
		fmt.Fprintf(&notes, "no stack here yet: a stack is a directory NN-<name> with a %s\n", compose.File)
	}
	for _, st := range r.Stacks {
		if st.Err != "" {
			fmt.Fprintf(&notes, "%s: %s\n", st.Name, st.Err)
		}
		if p := st.Pending; p != nil {
			what := "not pulled yet"
			if st.New {
				what = "a new stack, not pulled yet"
			}
			files := p.Files
			if p.Elsewhere > 0 {
				// Where they are can come from an .env file (R27).
				files = append(slices.Clone(files), fmt.Sprintf("%d more not shown", p.Elsewhere))
			}
			fmt.Fprintf(&notes, "%s: %s: %s\n", st.Name, what, strings.Join(files, ", "))
		}
		for _, s := range st.Services {
			if len(s.Why) > 0 {
				fmt.Fprintf(&notes, "%s/%s: %s, %s: %s\n", st.Name, s.Name, s.Sync, s.Health, strings.Join(s.Why, "; "))
			}
		}
		for _, o := range st.Orphans {
			fmt.Fprintf(&notes, "%s: container %s is of service %s, which is not in the files\n", st.Name, o.ID, o.Service)
		}
	}
	if notes.Len() > 0 {
		fmt.Fprintf(w, "\n%s", notes.String())
	}
	return nil
}

func checkoutLine(r protocol.Report) string {
	c := r.Checkout
	line := "checkout " + c.Commit[:min(7, len(c.Commit))]
	if c.Branch != "" {
		line += " on " + c.Branch
	}
	// The agent's own copy of the repository is newer than what the checkout
	// knows of its upstream.
	if c.Upstream != "" && r.Source == nil {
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

func sourceLine(s protocol.Source) string {
	line := "Git " + s.Branch
	if s.Commit != "" {
		line += fmt.Sprintf(" at %s, fetched %s", s.Commit[:min(7, len(s.Commit))], s.Fetched.At.Local().Format("2006-01-02 15:04 MST"))
	}
	switch {
	case s.Err != "":
		line += ": " + s.Err
	case s.Behind > 0:
		line += fmt.Sprintf(", %d commits ahead of the checkout", s.Behind)
	}
	if s.Fetched.Err != "" {
		line += "; the last fetch failed: " + s.Fetched.Err
	}
	return line
}
