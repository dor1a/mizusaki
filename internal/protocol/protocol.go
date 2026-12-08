// Package protocol holds what the server and its agents say to each other
// over HTTP. The server dials each agent (R20) with that agent's token in an
// Authorization: Bearer header.
package protocol

import (
	"time"

	"github.com/dor1a/mizusaki/internal/git"
	"github.com/dor1a/mizusaki/internal/status"
)

// Version goes up when a message changes so that the other side would
// misread it. Each side sends its own in VersionHeader and refuses another.
const (
	Version       = "1"
	VersionHeader = "Mizusaki-Protocol"
)

// Paths the agent serves with the token. PathDiff takes the name of a stack.
const (
	PathStatus = "/api/v1/status"
	PathDiff   = "/api/v1/stacks/{stack}/diff"
)

// Report is the state of a host's stacks at one time.
type Report struct {
	// Agent is the version of the agent's build.
	Agent string `json:"agent"`
	// Time is when the state was read.
	Time     time.Time      `json:"time"`
	Dir      string         `json:"dir"`
	Compose  string         `json:"compose"`
	Checkout git.Checkout   `json:"checkout"`
	Source   *Source        `json:"source,omitempty"`
	Stacks   []status.Stack `json:"stacks"`
}

// Source is the branch in Git the host follows, as the agent last fetched it.
type Source struct {
	Branch string `json:"branch"`
	// Commit is "" before the first fetch that worked.
	Commit  string      `json:"commit,omitempty"`
	Fetched git.Fetched `json:"fetched"`
	// Base is the newest commit of the checkout that the branch has as well:
	// the one checked out, unless the host has commits of its own.
	Base string `json:"base,omitempty"`
	// Behind counts the commits of the branch since Base.
	Behind int `json:"behind,omitempty"`
	// Err is what is wrong with the comparison. Without a Base there is none.
	Err string `json:"error,omitempty"`
}

// Diff is the text of what Git has for a stack and the checkout does not.
type Diff struct {
	// From is the Base of the checkout and To the commit in Git.
	From string `json:"from"`
	To   string `json:"to"`
	Text string `json:"text"`
	// Cut is set when Text ends before the diff does.
	Cut bool `json:"cut,omitempty"`
}

// Error is the body of an answer that is not a success.
type Error struct {
	Error string `json:"error"`
}
