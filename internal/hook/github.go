// Package hook takes the webhook GitHub sends on a push (R60) and tells every
// agent to fetch now, so a commit reaches the automatic stacks in seconds
// rather than at the agents' next poll (R18). The poll stays: a delivery that
// is lost costs that wait and nothing more.
//
// The route is open, since GitHub has no account to sign in with. What lets
// a delivery through is its signature, an HMAC-SHA256 of the body with the
// secret set on both sides. A delivery sent again only makes the agents fetch
// once more.
package hook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/dor1a/mizusaki/internal/protocol"
)

const (
	// MinSecretLength keeps a guessable secret out, as with the agents'
	// tokens.
	MinSecretLength = 32
	// maxPayload is the largest body taken. GitHub sends up to 25 MB, but a
	// push to a repository of Compose files takes a few kilobytes. A larger
	// one is refused, and the agents' poll brings it.
	maxPayload = 5 << 20
	// maxAtOnce is how many deliveries are taken at once, so the bodies held
	// before their signatures are checked take maxAtOnce*maxPayload at most.
	maxAtOnce = 4
	// answerBy is how soon after a delivery starts it is answered, since
	// GitHub gives up at 10 seconds. The body has readLimit to arrive, and
	// the agents, which answer in milliseconds before they fetch, have what
	// is left.
	answerBy  = 8 * time.Second
	readLimit = 6 * time.Second
)

// Agent is one agent to tell of a push.
type Agent struct {
	Name  string
	Fetch func(ctx context.Context, ref string) (protocol.FetchAnswer, error)
}

// GitHub answers the deliveries of a GitHub webhook.
type GitHub struct {
	secret []byte
	agents []Agent
	log    *slog.Logger
	// answerBy and readLimit are the constants, shorter in tests.
	answerBy, readLimit time.Duration
	// taking holds a place for each delivery being taken, maxAtOnce of them.
	taking chan struct{}
}

// NewGitHub returns the handler of deliveries signed with secret.
func NewGitHub(secret string, agents []Agent, log *slog.Logger) *GitHub {
	return &GitHub{secret: []byte(secret), agents: agents, log: log, answerBy: answerBy, readLimit: readLimit,
		taking: make(chan struct{}, maxAtOnce)}
}

// Result is what a push delivery is answered with: what each agent said.
type Result struct {
	Ref    string            `json:"ref"`
	Agents map[string]string `json:"agents"`
}

// What an agent said, in Result.
const (
	woken  = "fetching"
	letGo  = "not fetching: "
	failed = "did not answer as an agent does; see the server's log"
)

func (g *GitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	select {
	case g.taking <- struct{}{}:
		defer func() { <-g.taking }()
	default:
		say(w, http.StatusServiceUnavailable, "too many deliveries at once")
		return
	}
	start := time.Now()
	id := delivery(r)
	refuse := func() {
		g.log.Warn("webhook delivery without a valid signature refused", "from", r.RemoteAddr, "delivery", id)
		say(w, http.StatusUnauthorized, "the signature is not made with this server's secret")
	}
	// A delivery with no signature of the right form is refused before its
	// body is read.
	want, ok := signature(r.Header.Get("X-Hub-Signature-256"))
	if !ok {
		refuse()
		return
	}
	// A body that comes slowly, signed or not, holds the connection no
	// longer than this. A writer that cannot set it is a test's.
	_ = http.NewResponseController(w).SetReadDeadline(start.Add(g.readLimit))
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPayload))
	if err != nil {
		if errors.As(err, new(*http.MaxBytesError)) {
			say(w, http.StatusRequestEntityTooLarge, "the payload is larger than a push to a repository of Compose files")
			return
		}
		say(w, http.StatusBadRequest, "the payload broke off")
		return
	}
	if !g.signed(body, want) {
		refuse()
		return
	}
	switch event := r.Header.Get("X-GitHub-Event"); event {
	case "ping":
		g.log.Info("webhook ping", "delivery", id)
		say(w, http.StatusOK, "pong")
		return
	case "push":
	default:
		say(w, http.StatusOK, "only push events are used")
		return
	}
	push, err := pushOf(r.Header.Get("Content-Type"), body)
	if err != nil {
		say(w, http.StatusBadRequest, err.Error())
		return
	}
	if push.Deleted || !strings.HasPrefix(push.Ref, "refs/heads/") {
		say(w, http.StatusOK, "not a push to a branch")
		return
	}
	ctx, cancel := context.WithDeadline(context.WithoutCancel(r.Context()), start.Add(g.answerBy))
	defer cancel()
	res := Result{Ref: push.Ref, Agents: g.ask(ctx, push.Ref, id)}
	code := http.StatusAccepted
	if len(g.agents) > 0 && !answered(res.Agents) {
		// GitHub shows the delivery as failed, and it can be sent again.
		code = http.StatusBadGateway
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(res)
}

// signature is the HMAC an X-Hub-Signature-256 header holds, when it holds
// one of the right form: sha256= and 64 hexadecimal digits.
func signature(header string) ([]byte, bool) {
	sum, ok := strings.CutPrefix(header, "sha256=")
	if !ok {
		return nil, false
	}
	got, err := hex.DecodeString(sum)
	return got, err == nil && len(got) == sha256.Size
}

// signed tells whether want is the HMAC of body with the secret.
func (g *GitHub) signed(body, want []byte) bool {
	mac := hmac.New(sha256.New, g.secret)
	mac.Write(body)
	return hmac.Equal(want, mac.Sum(nil))
}

// ask tells every agent at once, and waits for their answers until ctx ends.
// Only the reasons the protocol names go into the answer to GitHub.
func (g *GitHub) ask(ctx context.Context, ref, id string) map[string]string {
	said := make(map[string]string, len(g.agents))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, a := range g.agents {
		wg.Go(func() {
			ans, err := a.Fetch(ctx, ref)
			what := failed
			switch {
			case err != nil:
				// The error can name the agent's address, which stays in the log.
				g.log.Warn("webhook: the agent was not told", "host", a.Name, "delivery", id, "err", err)
			case ans.Woken:
				what = woken
			case ans.Reason == protocol.ReasonNoRepository || ans.Reason == protocol.ReasonOtherBranch:
				what = letGo + ans.Reason
			default:
				g.log.Warn("webhook: the agent answered as no agent of this release does", "host", a.Name, "delivery", id)
			}
			mu.Lock()
			said[a.Name] = what
			mu.Unlock()
		})
	}
	wg.Wait()
	g.log.Info("webhook push", "ref", ref, "delivery", id, "agents", said)
	return said
}

func answered(said map[string]string) bool {
	for _, what := range said {
		if what != failed {
			return true
		}
	}
	return false
}

// push is what is read of a push event's payload.
type push struct {
	Ref     string `json:"ref"`
	Deleted bool   `json:"deleted"`
}

// pushOf reads the payload, which GitHub sends as JSON or, when the webhook
// is set to form, as JSON in its payload field.
func pushOf(contentType string, body []byte) (push, error) {
	var p push
	if mt, _, _ := mime.ParseMediaType(contentType); mt == "application/x-www-form-urlencoded" {
		form, err := url.ParseQuery(string(body))
		if err != nil {
			return p, errors.New("the form is not one GitHub sends")
		}
		body = []byte(form.Get("payload"))
	}
	if err := json.Unmarshal(body, &p); err != nil || p.Ref == "" {
		return p, errors.New("the payload is not a push event")
	}
	return p, nil
}

// deliveryID is how GitHub names a delivery: a UUID.
var deliveryID = regexp.MustCompile(`^[0-9a-fA-F-]{1,64}$`)

// delivery is the delivery's ID for the log, or "" when the header holds
// something else.
func delivery(r *http.Request) string {
	if id := r.Header.Get("X-GitHub-Delivery"); deliveryID.MatchString(id) {
		return id
	}
	return ""
}

func say(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	io.WriteString(w, msg+"\n")
}
