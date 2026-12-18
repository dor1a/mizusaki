// Package protocol holds what the server and its agents say to each other
// over HTTP. The server dials each agent (R20) with that agent's token in an
// Authorization: Bearer header.
package protocol

import (
	"time"

	"github.com/dor1a/mizusaki/internal/git"
	"github.com/dor1a/mizusaki/internal/history"
	"github.com/dor1a/mizusaki/internal/status"
)

// Version goes up when a message changes so that the other side would
// misread it. Each side sends its own in VersionHeader and refuses another.
const (
	Version       = "7"
	VersionHeader = "Mizusaki-Protocol"
)

// Paths the agent serves with the token. The others take the name of a
// stack. PathSync is a POST of a SyncRequest.
const (
	PathStatus  = "/api/v1/status"
	PathDiff    = "/api/v1/stacks/{stack}/diff"
	PathSync    = "/api/v1/stacks/{stack}/sync"
	PathHistory = "/api/v1/stacks/{stack}/history"
	PathPause   = "/api/v1/stacks/{stack}/pause"
	// PathService also takes the name of a service, and PathServiceGit
	// answers its ServiceGit.
	PathService    = "/api/v1/stacks/{stack}/services/{service}"
	PathServiceGit = "/api/v1/stacks/{stack}/services/{service}/git"
	// PathMounts answers Mounts, and PathContainer, which also takes the
	// short ID of a container, a Container.
	PathMounts    = "/api/v1/stacks/{stack}/mounts"
	PathContainer = "/api/v1/stacks/{stack}/containers/{container}"
	// PathMessages answers Messages, and PathSettings Settings.
	PathMessages = "/api/v1/messages"
	PathSettings = "/api/v1/settings"
	// PathFetch is a POST of a FetchRequest, answered with a FetchAnswer.
	PathFetch = "/api/v1/fetch"
)

// SyncRequest asks an agent to sync one stack. It answers 202 with the
// history.Run it started, or 409 with why it did not. A dry run is answered
// 200 with a Plan, and changes nothing (R47).
type SyncRequest struct {
	// User is who asks, as the server names them.
	User string `json:"user"`
	// Prune is nil to go by the stack's setting (R39).
	Prune *bool `json:"prune,omitempty"`
	// Force recreates the services synced even when they are Synced (R45).
	Force bool `json:"force,omitempty"`
	// Services are the services to sync, all when empty. Compose runs on them
	// alone, so what they depend on stays as it is.
	Services []string `json:"services,omitempty"`
	DryRun   bool     `json:"dry_run,omitempty"`
	// Commit is the commit in Git the one who asks saw, "" for any. A sync
	// is refused when Git has another by the time it starts, before the
	// checkout is written, so what was confirmed is what is synced.
	Commit string `json:"commit,omitempty"`
	// Removes are the containers prune was shown to remove, as Plan names
	// them, when Checked is set: a sync that would remove another is
	// refused before it removes anything. A sync of its own leaves Checked
	// unset, and so does one whose plan was Unsure, as it was shown that
	// prune can remove more.
	Removes []string `json:"removes,omitempty"`
	Checked bool     `json:"checked,omitempty"`
}

// Plan is what a sync would do, as a dry run works it out from the files:
// it does not run Compose (R47).
type Plan struct {
	// From is the checkout's commit and To the one in Git.
	From string `json:"from"`
	To   string `json:"to"`
	// Commits are those a sync would bring that change the stack, the
	// newest first. Behind is how many commits the checkout would move by,
	// those of other stacks too.
	Commits []git.Commit `json:"commits,omitempty"`
	Behind  int          `json:"behind,omitempty"`
	// Refused is why a sync would be refused now, "" when it would start.
	Refused string `json:"refused,omitempty"`
	// Prune is whether the sync would prune, as asked or by the setting.
	Prune bool `json:"prune,omitempty"`
	Force bool `json:"force,omitempty"`
	// Services are what it would do to each service, by name.
	Services []PlanService `json:"services,omitempty"`
	// Removes are the containers prune would remove, by service and number.
	// Unsure is set when the files do not tell which services Git no longer
	// has: those in Git cannot be cut out of the Compose file, or the
	// checkout's files cannot be read. Prune can remove more than Removes.
	Removes []string `json:"removes,omitempty"`
	Unsure  bool     `json:"unsure,omitempty"`
	// Diff is the text of what Git changes in the stack's files, as Diff has
	// it.
	Diff Diff `json:"diff"`
}

// PlanService is what a sync would do to one service, and why.
type PlanService struct {
	Name string `json:"name"`
	// Recreate is set when a sync would make its containers again, Gone for
	// a service Git no longer has, New for one only Git has, Skip for one
	// left out of the sync, and Protected for one no sync touches (R58).
	Recreate  bool     `json:"recreate,omitempty"`
	Gone      bool     `json:"gone,omitempty"`
	New       bool     `json:"new,omitempty"`
	Skip      bool     `json:"skip,omitempty"`
	Protected bool     `json:"protected,omitempty"`
	Why       []string `json:"why,omitempty"`
}

// ServiceGit is what Git has for one service: its block of the Compose file
// as written, and what Git changes in it and in the files it mounts (R48).
type ServiceGit struct {
	// File is the Compose file, from the host's directory, and Commit the
	// commit Desired is from: the one in Git, or the checkout's when Git is
	// not followed.
	File   string `json:"file"`
	Commit string `json:"commit"`
	// Desired is the service's block, its variables left as ${...}. Whole is
	// set when it is the whole file, as the block could not be cut out, and
	// Gone when Git no longer has the service.
	Desired string `json:"desired,omitempty"`
	Whole   bool   `json:"whole,omitempty"`
	Gone    bool   `json:"gone,omitempty"`
	// Diff is what Git changes against the checkout, From to Commit: the
	// part of the Compose file that touches the block, and the files the
	// service mounts.
	From string `json:"from,omitempty"`
	Diff string `json:"diff,omitempty"`
	Cut  bool   `json:"cut,omitempty"`
	// Hidden is how many files it mounts change at paths a variable picks.
	// They are left out of Diff: a value from an env file says where they
	// are (R27).
	Hidden int `json:"hidden,omitempty"`
	// EnvFiles is how many env files it mounts change. They are left out of
	// Diff too: they hold values (R27).
	EnvFiles int `json:"env_files,omitempty"`
	// Ignored is set when the service reads its files again by itself
	// (mizusaki.files: ignore): a sync does not make it again for them.
	Ignored bool `json:"ignored,omitempty"`
}

// PauseRequest pauses the automatic sync of a stack (R40), or starts it
// again. The agent answers with the stack's history.Pause, null once started.
type PauseRequest struct {
	Paused bool `json:"paused"`
	// User is who asks, as the server names them.
	User string `json:"user"`
}

// FetchRequest tells an agent that Git has a push (R60), so it fetches and
// syncs its automatic stacks now rather than at the end of its wait.
type FetchRequest struct {
	// Ref is the ref pushed, such as refs/heads/main. An agent that follows
	// another branch lets it go; "" is any.
	Ref string `json:"ref,omitempty"`
}

// FetchAnswer says whether the agent will fetch. It answers before the
// fetch runs, so it holds nothing of what the fetch finds.
type FetchAnswer struct {
	Woken bool `json:"woken"`
	// Reason is why not, when not: one of the Reason constants.
	Reason string `json:"reason,omitempty"`
}

// Why an agent does not fetch, in FetchAnswer.
const (
	ReasonNoRepository = "this agent follows no repository"
	ReasonOtherBranch  = "this agent follows another branch"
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
	// Settings is why the settings in the repository cannot be read. No
	// stack can be synced until they can.
	Settings string `json:"settings,omitempty"`
	// Env is why no stack can be synced while the env file lacks keys its
	// example lists (R41). It names the keys, never a value.
	Env string `json:"env,omitempty"`
	// Window is the sync window on now (R38), "" when none is.
	Window string `json:"window,omitempty"`
	// Syncing is the sync that runs on the host now, nil when none does.
	Syncing *history.Run `json:"syncing,omitempty"`
	// Commits are the author, time and subject of the commits the report
	// names, by ID: the checkout's, the one Git has and the one each stack's
	// last sync went to.
	Commits map[string]git.Commit `json:"commits,omitempty"`
}

// Source is the branch in Git the host follows, as the agent last fetched it.
type Source struct {
	// Repo is the repository's name alone: its URL can hold a password. An
	// agent before 0.1.1 leaves it out.
	Repo   string `json:"repo,omitempty"`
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
	// Elsewhere is how many files changed that Text leaves out: a value from
	// an .env file can pick where they are (R27).
	Elsewhere int `json:"elsewhere,omitempty"`
	// EnvFiles is how many env files changed. Text leaves them out too: they
	// hold values (R27).
	EnvFiles int `json:"env_files,omitempty"`
}

// Service is one service as its files have it in Git and as Docker runs it
// (R35). It holds no value of a variable, no log and nothing a health check
// printed: they can hold values from .env files (R27). Paths in the host's
// directory are from it.
type Service struct {
	Stack string `json:"stack"`
	Name  string `json:"name"`
	// Image is as written, its variables left as ${...}.
	Image string `json:"image,omitempty"`
	// EnvFiles are where the values come from: the host's env file for the
	// variables of the files, and the service's own env_file entries.
	EnvFiles []EnvFile `json:"env_files,omitempty"`
	// Variables are the names of the variables its files use, Environment
	// the names it sets in its containers.
	Variables   []string    `json:"variables,omitempty"`
	Environment []string    `json:"environment,omitempty"`
	Mounts      []Mount     `json:"mounts,omitempty"`
	Ports       []string    `json:"ports,omitempty"`
	Networks    []string    `json:"networks,omitempty"`
	Containers  []Container `json:"containers"`
	// Err is why part of it could not be read.
	Err string `json:"error,omitempty"`
}

// EnvFile is a file a service takes values from.
type EnvFile struct {
	Path string `json:"path"`
	// Host is set for the env file of the variables in the files.
	Host     bool `json:"host,omitempty"`
	Optional bool `json:"optional,omitempty"`
	// Missing is set when it is not there.
	Missing bool `json:"missing,omitempty"`
}

// Mount is one of a service's mounts, as written.
type Mount struct {
	Type     string `json:"type"`
	Source   string `json:"source,omitempty"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
	// Tracked is how many files Git tracks in a bind, and Changed how many
	// of them changed since its container started; -1 when not known.
	Tracked int `json:"tracked"`
	Changed int `json:"changed"`
	// Dir is set for a bind of a directory.
	Dir bool `json:"dir,omitempty"`
	// Ignored is set when a change in it does not count for the service
	// (mizusaki.files: ignore). An agent before 0.1.1 leaves it out.
	Ignored bool `json:"ignored,omitempty"`
}

// Mounts are the mounts of each service of a stack, by the name of the
// service, as Service has them.
type Mounts map[string][]Mount

// Container is what Docker says of one container of a service.
type Container struct {
	ID string `json:"id"`
	// Number is the one Compose gave it among the containers of its service.
	Number     int       `json:"number,omitempty"`
	State      string    `json:"state"`
	ExitCode   int       `json:"exit_code"`
	OOMKilled  bool      `json:"oom_killed,omitempty"`
	Restarts   int       `json:"restarts"`
	StartedAt  time.Time `json:"started_at,omitzero"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
	Health     string    `json:"health,omitempty"`
	Checks     []Check   `json:"checks,omitempty"`
	// Image is the ID of its image, Digest the one it was pulled by.
	Image  string  `json:"image"`
	Digest string  `json:"digest,omitempty"`
	Events []Event `json:"events,omitempty"`
}

// Check is one run of a health check, without what it printed.
type Check struct {
	Start    time.Time `json:"start"`
	End      time.Time `json:"end"`
	ExitCode int       `json:"exit_code"`
}

// Event is one of die, oom, restart and health_status, the last with its
// status.
type Event struct {
	Time     time.Time `json:"time"`
	Action   string    `json:"action"`
	ExitCode *int      `json:"exit_code,omitempty"`
}

// Messages are the messages an agent made for Discord, the newest first.
type Messages struct {
	// Discord is set when the host sends them. Without a webhook they are
	// only kept.
	Discord bool              `json:"discord"`
	List    []history.Message `json:"list"`
}

// Settings are how an agent is set up, and the settings in Git it follows
// (R43). They hold no token and no secret.
type Settings struct {
	Agent   string `json:"agent"`
	Compose string `json:"compose,omitempty"`
	Dir     string `json:"dir"`
	// EnvFile is "" for the .env in each stack's directory.
	EnvFile string `json:"env_file,omitempty"`
	Data    string `json:"data"`
	// Branch is the branch followed, "" when the agent looks at the checkout
	// as it is.
	Branch string `json:"branch,omitempty"`
	// Poll is how often the agent fetches and looks at its stacks.
	Poll    string `json:"poll,omitempty"`
	Discord bool   `json:"discord"`
	// Webhook is the Discord webhook's address without its token. An agent
	// before 0.1.1 leaves it out.
	Webhook string       `json:"webhook,omitempty"`
	WebURL  string       `json:"web_url,omitempty"`
	File    SettingsFile `json:"file"`
}

// SettingsFile is the settings file in Git as the agent read it.
type SettingsFile struct {
	Path string `json:"path"`
	// Commit is the commit it was read from, "" for the checkout's work tree.
	Commit string `json:"commit,omitempty"`
	// Err is why it cannot be read; nothing below is set then.
	Err     string    `json:"error,omitempty"`
	Manual  []Pattern `json:"manual,omitempty"`
	Auto    []Pattern `json:"auto,omitempty"`
	Prune   []Pattern `json:"prune,omitempty"`
	Windows []Window  `json:"windows,omitempty"`
}

// Pattern is a pattern of <host directory>/<stack> and the stacks of the host
// it matches.
type Pattern struct {
	Pattern string   `json:"pattern"`
	Stacks  []string `json:"stacks,omitempty"`
}

// Window is a time of day in which no automatic sync starts, and whether it
// is on.
type Window struct {
	From string `json:"from"`
	To   string `json:"to"`
	Zone string `json:"zone"`
	On   bool   `json:"on"`
}

// Error is the body of an answer that is not a success.
type Error struct {
	Error string `json:"error"`
}
