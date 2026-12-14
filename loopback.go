package portos

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
)

// LoopbackRedirect receives the authorization code redirect of a desktop or CLI sign-in on
// http://127.0.0.1:<port>/callback (RFC 8252 section 7.3). Register that redirect URI with your client.
type LoopbackRedirect struct {
	server   *http.Server
	listener net.Listener
	result   chan loopbackResult
}

type loopbackResult struct {
	code, state string
	err         error
}

// NewLoopbackRedirect listens on 127.0.0.1:port; port 0 picks a free port.
func NewLoopbackRedirect(port int) (*LoopbackRedirect, error) {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return nil, fmt.Errorf("portos: loopback redirect: %w", err)
	}
	l := &LoopbackRedirect{listener: ln, result: make(chan loopbackResult, 1)}
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", l.handle)
	l.server = &http.Server{Handler: mux}
	go func() { _ = l.server.Serve(ln) }()
	return l, nil
}

// RedirectURI is the redirect_uri to use in the authorization request.
func (l *LoopbackRedirect) RedirectURI() string {
	return fmt.Sprintf("http://127.0.0.1:%d/callback", l.listener.Addr().(*net.TCPAddr).Port)
}

func (l *LoopbackRedirect) handle(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	res := loopbackResult{code: q.Get("code"), state: q.Get("state")}
	switch {
	case q.Get("error") != "":
		res.err = &OAuthError{StatusCode: http.StatusBadRequest, Code: q.Get("error"), Description: q.Get("error_description")}
	case res.code == "":
		res.err = errors.New("portos: the redirect carried no authorization code")
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if res.err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("Sign-in failed. You can close this window.\n"))
	} else {
		_, _ = w.Write([]byte("Signed in. You can close this window.\n"))
	}
	select {
	case l.result <- res:
	default:
	}
}

// Wait returns the code and state of the first redirect, or ctx's error.
func (l *LoopbackRedirect) Wait(ctx context.Context) (code, state string, err error) {
	select {
	case r := <-l.result:
		return r.code, r.state, r.err
	case <-ctx.Done():
		return "", "", ctx.Err()
	}
}

// Close stops listening.
func (l *LoopbackRedirect) Close() error { return l.server.Close() }
