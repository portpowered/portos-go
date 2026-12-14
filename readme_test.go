package portos_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	portos "github.com/portpowered/portos-go"
	"github.com/portpowered/portos-go/generated/capabilities/power"
)

// README:testing
func TestControlTurnsOnTheLight(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.URL.Path != "/message-requests" ||
			r.Header.Get("Authorization") != "Bearer test-token" ||
			!strings.Contains(string(body), `"name":"turn-on"`) {
			t.Errorf("unexpected request: %s %s %s", r.Method, r.URL.Path, body)
		}
		if calls.Add(1) == 1 { // throttle the first attempt
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"m1","status":"QUEUED"}`)
	}))
	defer srv.Close()

	clock := &fakeClock{now: time.Unix(0, 0)}
	client, err := portos.NewClient(
		portos.WithBaseURL(srv.URL),
		portos.WithToken("test-token"),
		portos.WithClock(clock), // retries wait on the fake clock: the test never sleeps
	)
	if err != nil {
		t.Fatal(err)
	}
	mr, err := client.Control(context.Background(), portos.EndpointTarget("light-1"), power.TurnOn())
	if err != nil || mr.ID != "m1" {
		t.Fatalf("Control = %+v, %v", mr, err)
	}
	if calls.Load() != 2 || len(clock.sleeps) != 1 || clock.sleeps[0] != 2*time.Second {
		t.Fatalf("calls = %d, sleeps = %v", calls.Load(), clock.sleeps)
	}
}

// fakeClock is a portos.Clock whose Sleep records the wait and moves time on at once.
type fakeClock struct {
	now    time.Time
	sleeps []time.Duration
}

func (c *fakeClock) Now() time.Time { return c.now }

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	return ctx.Err()
}

// README:end

var region = regexp.MustCompile(`(?s)\n[ \t]*// README:([a-z-]+)\n(.*?)\n[ \t]*// README:end\n`)

// TestReadmeSnippets fails when a README Go block differs from the compiled snippet it shows.
func TestReadmeSnippets(t *testing.T) {
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, file := range []string{"example_test.go", "readme_test.go"} {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range region.FindAllStringSubmatch(strings.ReplaceAll(string(src), "\r\n", "\n"), -1) {
			found++
			block := "```go\n" + dedent(m[2]) + "\n```\n"
			if !strings.Contains(strings.ReplaceAll(string(readme), "\r\n", "\n"), block) {
				t.Errorf("README.md is missing the %q snippet from %s; paste:\n%s", m[1], file, block)
			}
		}
	}
	if found < 12 {
		t.Errorf("found %d snippets", found)
	}
}

// dedent removes the indentation every line shares.
func dedent(s string) string {
	lines := strings.Split(s, "\n")
	prefix := ""
	for i, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		ws := l[:len(l)-len(strings.TrimLeft(l, "\t"))]
		if i == 0 || len(ws) < len(prefix) || prefix == "" {
			prefix = ws
		}
	}
	for i, l := range lines {
		lines[i] = strings.TrimPrefix(l, prefix)
	}
	return strings.Join(lines, "\n")
}
