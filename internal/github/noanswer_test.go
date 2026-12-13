package github

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestNoAnswerFromTheNetwork(t *testing.T) {
	// A port nothing listens on: the connection is refused.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	refused := NewClient("http://"+addr, "secret-token", "vidan/test")

	// A server slower than the client's timeout.
	slow := serve(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	slow.http.Timeout = 50 * time.Millisecond

	// A response cut off in its body.
	cut := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.Write([]byte(`{"number":`))
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		conn.Close()
	})

	for name, c := range map[string]*Client{"refused": refused, "timeout": slow, "cut body": cut} {
		t.Run(name, func(t *testing.T) {
			_, err := c.PullRequest(context.Background(), "acme/api", 1)
			if !Unreachable(err) {
				t.Fatalf("Unreachable(%v) = false, want true", err)
			}
			// The message is the one it always was.
			if !strings.HasPrefix(err.Error(), "github: GET /repos/acme/api/pulls/1: ") {
				t.Errorf("err = %q", err)
			}
		})
	}
}

func TestAnAnswerIsNotNoAnswer(t *testing.T) {
	bad := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		w.Write([]byte(`{"message": "server error"}`))
	})
	// A certificate the client does not trust.
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(tlsSrv.Close)
	untrusted := NewClient(tlsSrv.URL, "secret-token", "vidan/test")
	// The caller gave up.
	waiting := serve(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	cases := map[string]struct {
		c   *Client
		ctx context.Context
	}{
		"HTTP 502":    {bad, context.Background()},
		"certificate": {untrusted, context.Background()},
		"canceled":    {waiting, canceled},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := tc.c.PullRequest(tc.ctx, "acme/api", 1)
			if err == nil || Unreachable(err) {
				t.Fatalf("Unreachable(%v) = true or no error, want an error that is not no answer", err)
			}
		})
	}
}

func TestNoAnswerKinds(t *testing.T) {
	wrap := func(err error) error { return &url.Error{Op: "Get", URL: "https://api.github.com/x", Err: err} }
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"DNS":                  {wrap(&net.DNSError{Err: "no such host", Name: "api.github.com", IsNotFound: true}), true},
		"connection reset":     {wrap(&net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}), true},
		"EOF":                  {wrap(io.EOF), true},
		"unexpected EOF":       {io.ErrUnexpectedEOF, true},
		"deadline":             {wrap(context.DeadlineExceeded), true},
		"canceled":             {wrap(context.Canceled), false},
		"certificate":          {wrap(&tls.CertificateVerificationError{Err: errors.New("x509: unknown authority")}), false},
		"other":                {wrap(errors.New("unsupported protocol scheme")), false},
		"url.Error of nothing": {&url.Error{Op: "Get", URL: "x", Err: errors.New("x")}, false},
	} {
		t.Run(name, func(t *testing.T) {
			got := noAnswer(tc.err)
			var na *NoAnswerError
			if is := errors.As(got, &na); is != tc.want {
				t.Fatalf("noAnswer(%v) is a NoAnswerError: %v, want %v", tc.err, is, tc.want)
			}
			if got.Error() != tc.err.Error() {
				t.Errorf("message %q, want %q", got, tc.err)
			}
		})
	}
}

func TestUnreachableNeedsEveryError(t *testing.T) {
	none := func() error { return &NoAnswerError{Err: errors.New("dial tcp: lookup api.github.com: no such host")} }
	answered := fmt.Errorf("github: POST /graphql: %w", &APIError{Status: 502, Message: "Bad Gateway"})
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"nil":            {nil, false},
		"plain":          {errors.New("journal: disk full"), false},
		"one":            {fmt.Errorf("github: GET /x: %w", none()), true},
		"joined":         {errors.Join(none(), none()), true},
		"wrapped joined": {fmt.Errorf("tracking acme/api#1: %w", errors.Join(none(), fmt.Errorf("b: %w", none()))), true},
		"one answered":   {errors.Join(none(), answered), false},
		"one other":      {errors.Join(none(), errors.New("journal: disk full")), false},
		"empty join":     {fmt.Errorf("x: %w", errors.Join()), false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Unreachable(tc.err); got != tc.want {
				t.Errorf("Unreachable(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
