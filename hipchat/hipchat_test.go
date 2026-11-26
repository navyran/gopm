package hipchat

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type trackedBody struct {
	io.Reader
	closed bool
}

func (b *trackedBody) Close() error { b.closed = true; return nil }

func TestNotifyStatusAndBody(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusUnauthorized, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			body := &trackedBody{Reader: strings.NewReader("")}
			previous := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = previous })
			http.DefaultTransport = testTransport(func(r *http.Request) (*http.Response, error) {
				if _, ok := r.Context().Deadline(); !ok {
					t.Error("request has no timeout")
				}
				return &http.Response{StatusCode: status, Body: body, Header: make(http.Header)}, nil
			})
			err := Notify(Params{Room: "test", Token: "test"})
			if (err == nil) != (status == http.StatusNoContent) {
				t.Fatalf("status %d: %v", status, err)
			}
			if !body.closed {
				t.Fatal("response body was not closed")
			}
		})
	}
}
