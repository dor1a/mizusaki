package hook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dor1a/mizusaki/internal/protocol"
)

const secret = "0123456789abcdef0123456789abcdef"

func sign(key string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// told records the refs each agent was told of.
type told struct {
	mu   sync.Mutex
	refs map[string][]string
}

func (t *told) agent(name string, ans protocol.FetchAnswer, err error) Agent {
	return Agent{Name: name, Fetch: func(_ context.Context, ref string) (protocol.FetchAnswer, error) {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.refs[name] = append(t.refs[name], ref)
		return ans, err
	}}
}

func deliver(h http.Handler, event, contentType string, body []byte, signature string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/hooks/github", bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", "72d3162e-cc78-11e3-81ab-4c9367dc0958")
	req.Header.Set("Content-Type", contentType)
	if signature != "" {
		req.Header.Set("X-Hub-Signature-256", signature)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestPushTellsEveryAgent(t *testing.T) {
	tl := &told{refs: map[string][]string{}}
	h := NewGitHub(secret, []Agent{
		tl.agent("web1", protocol.FetchAnswer{Woken: true}, nil),
		tl.agent("web2", protocol.FetchAnswer{Reason: "this agent follows another branch"}, nil),
		tl.agent("web3", protocol.FetchAnswer{}, errors.New("the agent cannot be reached: http://192.0.2.3:7788")),
	}, slog.New(slog.DiscardHandler))
	body := []byte(`{"ref":"refs/heads/main","deleted":false,"commits":[]}`)
	rec := deliver(h, "push", "application/json", body, sign(secret, body))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d, body %q", rec.Code, rec.Body)
	}
	var res Result
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"web1": woken, "web2": letGo + "this agent follows another branch", "web3": failed}
	if res.Ref != "refs/heads/main" || len(res.Agents) != len(want) {
		t.Fatalf("answered %+v", res)
	}
	for name, what := range want {
		if res.Agents[name] != what {
			t.Errorf("%s: %q, want %q", name, res.Agents[name], what)
		}
		if got := tl.refs[name]; len(got) != 1 || got[0] != "refs/heads/main" {
			t.Errorf("%s was told %q", name, got)
		}
	}
	// An agent's address stays in the server's log.
	if strings.Contains(rec.Body.String(), "192.0.2.3") {
		t.Errorf("the answer names an agent's address: %s", rec.Body)
	}
}

// A delivery with no signature, another secret's, or a body changed after
// signing tells no agent.
func TestSignatureRequired(t *testing.T) {
	body := []byte(`{"ref":"refs/heads/main"}`)
	for _, c := range []struct{ name, signature string }{
		{"none", ""},
		{"another secret", sign("another secret that is long enough!!", body)},
		{"another body", sign(secret, []byte(`{"ref":"refs/heads/dev"}`))},
		{"sha1 only", "sha1=" + strings.Repeat("0", 40)},
		{"not hex", "sha256=zz"},
		{"cut short", sign(secret, body)[:20]},
	} {
		t.Run(c.name, func(t *testing.T) {
			tl := &told{refs: map[string][]string{}}
			h := NewGitHub(secret, []Agent{tl.agent("web1", protocol.FetchAnswer{Woken: true}, nil)}, slog.New(slog.DiscardHandler))
			rec := deliver(h, "push", "application/json", body, c.signature)
			if rec.Code != http.StatusUnauthorized || len(tl.refs) != 0 {
				t.Errorf("status %d, told %v", rec.Code, tl.refs)
			}
		})
	}
}

func TestOtherDeliveries(t *testing.T) {
	for _, c := range []struct {
		name, event, body string
		code              int
	}{
		{"ping", "ping", `{"zen":"Design for failure."}`, http.StatusOK},
		{"another event", "issues", `{"action":"opened"}`, http.StatusOK},
		{"a tag", "push", `{"ref":"refs/tags/v1.0.0"}`, http.StatusOK},
		{"a branch deleted", "push", `{"ref":"refs/heads/main","deleted":true}`, http.StatusOK},
		{"not a push", "push", `{"zen":"x"}`, http.StatusBadRequest},
		{"not JSON", "push", `ref=main`, http.StatusBadRequest},
	} {
		t.Run(c.name, func(t *testing.T) {
			tl := &told{refs: map[string][]string{}}
			h := NewGitHub(secret, []Agent{tl.agent("web1", protocol.FetchAnswer{Woken: true}, nil)}, slog.New(slog.DiscardHandler))
			rec := deliver(h, c.event, "application/json", []byte(c.body), sign(secret, []byte(c.body)))
			if rec.Code != c.code || len(tl.refs) != 0 {
				t.Errorf("status %d, want %d; told %v", rec.Code, c.code, tl.refs)
			}
		})
	}
}

// A webhook set to form sends the JSON in the payload field, and signs the
// form as sent.
func TestFormPayload(t *testing.T) {
	tl := &told{refs: map[string][]string{}}
	h := NewGitHub(secret, []Agent{tl.agent("web1", protocol.FetchAnswer{Woken: true}, nil)}, slog.New(slog.DiscardHandler))
	body := []byte(url.Values{"payload": {`{"ref":"refs/heads/main"}`}}.Encode())
	rec := deliver(h, "push", "application/x-www-form-urlencoded", body, sign(secret, body))
	if rec.Code != http.StatusAccepted || len(tl.refs["web1"]) != 1 {
		t.Errorf("status %d, told %v", rec.Code, tl.refs)
	}
}

// When no agent answers, GitHub is told the delivery failed, so it can be
// sent again.
func TestNoAgentAnswers(t *testing.T) {
	tl := &told{refs: map[string][]string{}}
	h := NewGitHub(secret, []Agent{tl.agent("web1", protocol.FetchAnswer{}, errors.New("down"))}, slog.New(slog.DiscardHandler))
	body := []byte(`{"ref":"refs/heads/main"}`)
	if rec := deliver(h, "push", "application/json", body, sign(secret, body)); rec.Code != http.StatusBadGateway {
		t.Errorf("status %d", rec.Code)
	}
}

// An agent that hangs is given up on, and the others are still answered for.
func TestSlowAgent(t *testing.T) {
	tl := &told{refs: map[string][]string{}}
	slow := Agent{Name: "web2", Fetch: func(ctx context.Context, _ string) (protocol.FetchAnswer, error) {
		<-ctx.Done()
		return protocol.FetchAnswer{}, ctx.Err()
	}}
	h := NewGitHub(secret, []Agent{tl.agent("web1", protocol.FetchAnswer{Woken: true}, nil), slow}, slog.New(slog.DiscardHandler))
	h.answerBy = 500 * time.Millisecond
	body := []byte(`{"ref":"refs/heads/main"}`)
	start := time.Now()
	rec := deliver(h, "push", "application/json", body, sign(secret, body))
	if took := time.Since(start); took > h.answerBy+time.Second {
		t.Errorf("answered after %s", took)
	}
	var res Result
	json.Unmarshal(rec.Body.Bytes(), &res)
	if rec.Code != http.StatusAccepted || res.Agents["web1"] != woken || res.Agents["web2"] != failed {
		t.Errorf("status %d, answered %+v", rec.Code, res)
	}
}

func TestPayloadTooLarge(t *testing.T) {
	h := NewGitHub(secret, nil, slog.New(slog.DiscardHandler))
	body := bytes.Repeat([]byte("x"), maxPayload+1)
	if rec := deliver(h, "push", "application/json", body, sign(secret, body)); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status %d", rec.Code)
	}
}

// A delivery is answered within answerBy of its start: the body and the agents
// share the time GitHub waits, so a body that comes slowly leaves the agents
// less.
func TestAnsweredInTime(t *testing.T) {
	tl := &told{refs: map[string][]string{}}
	slow := Agent{Name: "web2", Fetch: func(ctx context.Context, _ string) (protocol.FetchAnswer, error) {
		<-ctx.Done()
		return protocol.FetchAnswer{}, ctx.Err()
	}}
	h := NewGitHub(secret, []Agent{tl.agent("web1", protocol.FetchAnswer{Woken: true}, nil), slow}, slog.New(slog.DiscardHandler))
	h.answerBy, h.readLimit = 600*time.Millisecond, 400*time.Millisecond
	srv := httptest.NewServer(h)
	defer srv.Close()
	post := func(body []byte, pause time.Duration) (*http.Response, time.Duration) {
		t.Helper()
		pr, pw := io.Pipe()
		go func() {
			pw.Write(body[:5])
			time.Sleep(pause)
			pw.Write(body[5:])
			pw.Close()
		}()
		req, _ := http.NewRequest(http.MethodPost, srv.URL, pr)
		req.Header.Set("X-GitHub-Event", "push")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Hub-Signature-256", sign(secret, body))
		start := time.Now()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp, time.Since(start)
	}
	body := []byte(`{"ref":"refs/heads/main"}`)
	if resp, took := post(body, 300*time.Millisecond); resp.StatusCode != http.StatusAccepted || took > h.answerBy+200*time.Millisecond {
		t.Errorf("a slow body: %d after %s", resp.StatusCode, took)
	}
	// A body slower than readLimit is not waited for, and tells no agent.
	before := len(tl.refs["web1"])
	if resp, took := post(body, time.Second); resp.StatusCode/100 == 2 || took > h.readLimit+300*time.Millisecond || len(tl.refs["web1"]) != before {
		t.Errorf("a body too slow: %d after %s", resp.StatusCode, took)
	}
}

// Only the reasons the protocol names reach GitHub. An answer no agent of
// this release gives counts as no answer.
func TestStrangeAnswers(t *testing.T) {
	for _, c := range []struct {
		name string
		ans  protocol.FetchAnswer
		code int
		what string
	}{
		{"another branch", protocol.FetchAnswer{Reason: protocol.ReasonOtherBranch}, http.StatusAccepted, letGo + protocol.ReasonOtherBranch},
		{"no repository", protocol.FetchAnswer{Reason: protocol.ReasonNoRepository}, http.StatusAccepted, letGo + protocol.ReasonNoRepository},
		{"a reason of its own", protocol.FetchAnswer{Reason: "offline http://192.0.2.1:7788"}, http.StatusBadGateway, failed},
		{"nothing", protocol.FetchAnswer{}, http.StatusBadGateway, failed},
	} {
		t.Run(c.name, func(t *testing.T) {
			tl := &told{refs: map[string][]string{}}
			h := NewGitHub(secret, []Agent{tl.agent("web1", c.ans, nil)}, slog.New(slog.DiscardHandler))
			body := []byte(`{"ref":"refs/heads/main"}`)
			rec := deliver(h, "push", "application/json", body, sign(secret, body))
			var res Result
			json.Unmarshal(rec.Body.Bytes(), &res)
			if rec.Code != c.code || res.Agents["web1"] != c.what || strings.Contains(rec.Body.String(), "192.0.2.1") {
				t.Errorf("%d %s", rec.Code, rec.Body)
			}
		})
	}
}

// readCounter counts the reads of a body.
type readCounter struct{ n int }

func (r *readCounter) Read([]byte) (int, error) {
	r.n++
	return 0, io.EOF
}

// A delivery without a signature of the right form is refused before its
// body is read, so it holds no memory.
func TestBodyNotReadUnsigned(t *testing.T) {
	h := NewGitHub(secret, nil, slog.New(slog.DiscardHandler))
	for _, header := range []string{"", "sha256=", "sha256=abc", "sha1=" + strings.Repeat("0", 40), "sha256=" + strings.Repeat("z", 64)} {
		body := &readCounter{}
		req := httptest.NewRequest(http.MethodPost, "/hooks/github", body)
		req.Header.Set("X-GitHub-Event", "push")
		req.Header.Set("X-Hub-Signature-256", header)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || body.n != 0 {
			t.Errorf("%q: %d, %d reads", header, rec.Code, body.n)
		}
	}
}

// Past maxAtOnce deliveries being taken, the next is turned away before its
// body is read, and taken once a place is free.
func TestDeliveriesAtOnce(t *testing.T) {
	tl := &told{refs: map[string][]string{}}
	h := NewGitHub(secret, []Agent{tl.agent("web1", protocol.FetchAnswer{Woken: true}, nil)}, slog.New(slog.DiscardHandler))
	for range maxAtOnce {
		h.taking <- struct{}{}
	}
	body := []byte(`{"ref":"refs/heads/main"}`)
	if rec := deliver(h, "push", "application/json", body, sign(secret, body)); rec.Code != http.StatusServiceUnavailable || len(tl.refs) != 0 {
		t.Errorf("one too many: %d, told %v", rec.Code, tl.refs)
	}
	<-h.taking
	if rec := deliver(h, "push", "application/json", body, sign(secret, body)); rec.Code != http.StatusAccepted || len(h.taking) != maxAtOnce-1 {
		t.Errorf("with a place free: %d, %d taken", rec.Code, len(h.taking))
	}
}
