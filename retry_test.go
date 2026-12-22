package rewindrewind_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync"
	"testing"
	"time"

	rr "rewindrewind.com/go"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

type scriptedServer struct {
	mu       sync.Mutex
	statuses []int
	eventIDs []string
	headers  map[int]string
}

func (s *scriptedServer) handler(w http.ResponseWriter, r *http.Request) {
	var body struct {
		EventID string `json:"event_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	s.mu.Lock()
	attempt := len(s.eventIDs)
	s.eventIDs = append(s.eventIDs, body.EventID)
	status := http.StatusAccepted
	if attempt < len(s.statuses) {
		status = s.statuses[attempt]
	}
	retryAfter := s.headers[attempt]
	s.mu.Unlock()
	if retryAfter != "" {
		w.Header().Set("Retry-After", retryAfter)
	}
	w.WriteHeader(status)
	if status == http.StatusAccepted {
		_, _ = w.Write([]byte(`{"ok":true,"event_id":"` + body.EventID + `"}`))
	}
}

func (s *scriptedServer) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.eventIDs...)
}

func retryingClient(url string, onError func(error)) *rr.Client {
	return rr.New(rr.Config{Key: "rrpub_test", Endpoint: url, Environment: "test", RetryBackoff: time.Millisecond, OnError: onError})
}

func TestCaptureExceptionRetriesWithTheSameEventID(t *testing.T) {
	script := &scriptedServer{statuses: []int{http.StatusServiceUnavailable, http.StatusInternalServerError}}
	srv := httptest.NewServer(http.HandlerFunc(script.handler))
	defer srv.Close()

	id := retryingClient(srv.URL, nil).CaptureException(errors.New("boom"))

	seen := script.seen()
	if len(seen) != 3 {
		t.Fatalf("attempts = %d, want 3", len(seen))
	}
	if !uuidPattern.MatchString(seen[0]) || seen[1] != seen[0] || seen[2] != seen[0] {
		t.Fatalf("event ids = %v, want one UUID repeated", seen)
	}
	if id != seen[0] {
		t.Errorf("returned id = %q, want %q", id, seen[0])
	}
}

func TestCaptureEventRetriesTransportFailures(t *testing.T) {
	script := &scriptedServer{statuses: []int{http.StatusTooManyRequests}, headers: map[int]string{0: "0"}}
	srv := httptest.NewServer(http.HandlerFunc(script.handler))
	defer srv.Close()

	var reported []error
	retryingClient(srv.URL, func(err error) { reported = append(reported, err) }).CaptureEvent("signup", nil)

	seen := script.seen()
	if len(seen) != 2 || seen[0] != seen[1] || !uuidPattern.MatchString(seen[0]) {
		t.Fatalf("event ids = %v, want the same UUID twice", seen)
	}
	if len(reported) != 0 {
		t.Errorf("reported %v, want no error after a successful retry", reported)
	}
}

func TestRejectedPayloadIsNotRetried(t *testing.T) {
	script := &scriptedServer{statuses: []int{http.StatusBadRequest}}
	srv := httptest.NewServer(http.HandlerFunc(script.handler))
	defer srv.Close()

	var reported []error
	id := retryingClient(srv.URL, func(err error) { reported = append(reported, err) }).CaptureException(errors.New("bad"))

	if got := len(script.seen()); got != 1 {
		t.Fatalf("attempts = %d, want 1", got)
	}
	if id != "" || len(reported) != 1 {
		t.Errorf("id = %q, reported = %v; want empty id and one error", id, reported)
	}
}

func TestMaxRetriesBoundsAttempts(t *testing.T) {
	script := &scriptedServer{statuses: []int{503, 503, 503, 503}}
	srv := httptest.NewServer(http.HandlerFunc(script.handler))
	defer srv.Close()

	none := 0
	rr.New(rr.Config{Key: "rrpub_test", Endpoint: srv.URL, Environment: "test", MaxRetries: &none}).CaptureEvent("once", nil)
	if got := len(script.seen()); got != 1 {
		t.Fatalf("attempts with MaxRetries 0 = %d, want 1", got)
	}

	retryingClient(srv.URL, nil).CaptureEvent("default", nil)
	if got := len(script.seen()); got != 4 {
		t.Fatalf("attempts after default retries = %d, want 1+3", got)
	}
}

func TestDistinctCapturesGetDistinctEventIDs(t *testing.T) {
	script := &scriptedServer{}
	srv := httptest.NewServer(http.HandlerFunc(script.handler))
	defer srv.Close()

	c := retryingClient(srv.URL, nil)
	c.CaptureEvent("a", nil)
	c.CaptureEvent("b", nil)
	seen := script.seen()
	if len(seen) != 2 || seen[0] == seen[1] {
		t.Fatalf("event ids = %v, want two distinct ids", seen)
	}
}
