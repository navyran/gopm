package guardian

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

func Enabled() bool       { return os.Getenv("GOPM_WORKER") == "1" }
func Generation() uint64  { n, _ := strconv.ParseUint(os.Getenv("GOPM_GENERATION"), 10, 64); return n }
func OperationID() string { return os.Getenv("GOPM_OPERATION_ID") }

func RecoveryID() string {
	id := os.Getenv("GOPM_GUARDIAN_RECOVERY_ID")
	if validRecoveryID(id) {
		return id
	}
	return ""
}

func validRecoveryID(id string) bool {
	return id != "" && !strings.ContainsFunc(id, func(r rune) bool {
		return !(r >= 'A' && r <= 'Z' || r >= '2' && r <= '7')
	})
}

// Request must succeed before a gated child is permitted to execute.
func Request(path string, owner Ownership, operationID string) error {
	return send(path, request{Owner: owner, OperationID: operationID})
}
func send(path string, q request) error {
	if !Enabled() {
		return errors.New("guardian: this is not a supervised worker")
	}
	addr := os.Getenv("GOPM_GUARDIAN_ADDR")
	a, e := net.ResolveTCPAddr("tcp", addr)
	if e != nil || a.IP == nil || !a.IP.IsLoopback() || a.Port == 0 {
		return errors.New("guardian: invalid loopback address")
	}
	t := os.Getenv("GOPM_GUARDIAN_TOKEN")
	if len(t) != 64 {
		return errors.New("guardian: missing authentication token")
	}
	q.Generation = Generation()
	b, e := json.Marshal(q)
	if e != nil {
		return e
	}
	r, e := http.NewRequest("POST", "http://"+addr+path, bytes.NewReader(b))
	if e != nil {
		return e
	}
	r.Header.Set("Authorization", "Bearer "+t)
	response, e := (&http.Client{Timeout: 5 * time.Second}).Do(r)
	if e != nil {
		return e
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return fmt.Errorf("guardian: %s rejected (%s)", path, response.Status)
	}
	return nil
}

// StartWorker registers a private probe. The callback MUST acquire the actual
// supervisor control lock and verify lifecycle progress; an unrelated heartbeat
// is not evidence that the control path is healthy. Call before starting programs.
func StartWorker(probe func(context.Context) error) (func(), error) {
	if !Enabled() {
		return func() {}, nil
	}
	if probe == nil {
		return nil, errors.New("guardian: control probe is required")
	}
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		return nil, e
	}
	// A single slot prevents timed-out, blocked control probes from accumulating.
	slot := make(chan struct{}, 1)
	h := authorized(os.Getenv("GOPM_GUARDIAN_TOKEN"), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/probe" {
			http.NotFound(w, r)
			return
		}
		select {
		case slot <- struct{}{}:
		default:
			http.Error(w, "control probe busy", 503)
			return
		}
		done := make(chan error, 1)
		go func() { defer func() { <-slot }(); done <- probe(r.Context()) }()
		select {
		case e := <-done:
			if e != nil {
				http.Error(w, "control path unavailable", 503)
			}
		case <-r.Context().Done():
			http.Error(w, "control probe timed out", 503)
		}
	}))
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 3 * time.Second, WriteTimeout: 4 * time.Second}
	go srv.Serve(l)
	if e = send("/ready", request{Probe: l.Addr().String()}); e != nil {
		srv.Close()
		return nil, e
	}
	return func() { srv.Close() }, nil
}
