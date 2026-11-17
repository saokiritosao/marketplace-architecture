package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenStore(filepath.Join(t.TempDir(), "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func testRequest() Request {
	return Request{
		SourceSystem: "payments", IdempotencyKey: "payment-100", UserID: "user1", Type: "TRANSACTIONAL",
		EventType: "TRANSFER_CONFIRMED", Message: "Transfer complete", PreferredChannels: []Channel{Push, SMS, Email},
	}
}

func stepUntil(t *testing.T, e *Engine, id string, status string) Notification {
	t.Helper()
	for i := 0; i < 150; i++ {
		e.Step(context.Background(), id)
		n, _ := e.Store.Get(id)
		if n.Status == status {
			return n
		}
		time.Sleep(12 * time.Millisecond)
	}
	n, _ := e.Store.Get(id)
	t.Fatalf("expected status %s, got %s after %d attempts", status, n.Status, len(n.Attempts))
	return Notification{}
}

func TestIdempotencyAndConflict(t *testing.T) {
	s := testStore(t)
	req := testRequest()
	n, replay, err := s.Create(req)
	if err != nil || replay {
		t.Fatalf("first create: %v %v", err, replay)
	}
	copyN, replay, err := s.Create(req)
	if err != nil || !replay || n.ID != copyN.ID {
		t.Fatalf("replay mismatch: %v %v", err, replay)
	}
	req.Message = "tampered"
	_, _, err = s.Create(req)
	if err != ErrConflict {
		t.Fatalf("expected conflict, got %v", err)
	}
}

func TestConcurrentIdempotency(t *testing.T) {
	s := testStore(t)
	const workers = 40
	ids := make(chan string, workers)
	wg := sync.WaitGroup{}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, _, err := s.Create(testRequest())
			if err != nil {
				ids <- "ERROR"
				return
			}
			ids <- n.ID
		}()
	}
	wg.Wait()
	close(ids)
	first := ""
	for id := range ids {
		if id == "ERROR" {
			t.Fatal("create failed")
		}
		if first == "" {
			first = id
		}
		if first != id {
			t.Fatalf("IDs differ: %s and %s", first, id)
		}
	}
}

func TestDurableRestartAndReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.jsonl")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	n, _, err := s.Create(testRequest())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	got, ok := s2.Get(n.ID)
	if !ok || got.ID != n.ID {
		t.Fatal("notification lost after restart")
	}
	replay, old, err := s2.Create(testRequest())
	if err != nil || !old || replay.ID != n.ID {
		t.Fatalf("replay after restart: %+v %v %v", replay, old, err)
	}
	changed := testRequest()
	changed.Message = "other message"
	_, _, err = s2.Create(changed)
	if err != ErrConflict {
		t.Fatalf("expected persisted payload conflict, got %v", err)
	}
}

func TestConfirmedFailureTriggersSMS(t *testing.T) {
	s := testStore(t)
	p := NewDemoProvider()
	p.SetMode(Push, "rejected")
	n, _, _ := s.Create(testRequest())
	e := NewEngine(s, p)
	result := stepUntil(t, e, n.ID, Accepted)
	if len(result.Attempts) != 2 || result.Attempts[0].Channel != Push || result.Attempts[1].Channel != SMS {
		t.Fatalf("wrong failover: %+v", result.Attempts)
	}
	if result.DuplicateRisk {
		t.Fatal("confirmed failure should not set duplicate risk")
	}
}

func TestUnknownAcceptedDoesNotSendSMS(t *testing.T) {
	s := testStore(t)
	p := NewDemoProvider()
	p.SetMode(Push, "unknown_accepted")
	n, _, _ := s.Create(testRequest())
	e := NewEngine(s, p)
	result := stepUntil(t, e, n.ID, Accepted)
	if len(result.Attempts) != 1 || p.Calls(SMS) != 0 || result.DuplicateRisk {
		t.Fatalf("unsafe reconciliation: %+v", result)
	}
}

func TestUnknownUnconfirmedEventuallyFailsOver(t *testing.T) {
	s := testStore(t)
	p := NewDemoProvider()
	p.SetMode(Push, "unknown_unconfirmed")
	n, _, _ := s.Create(testRequest())
	e := NewEngine(s, p)
	e.Grace = 60 * time.Millisecond
	result := stepUntil(t, e, n.ID, Accepted)
	if !result.DuplicateRisk || len(result.Attempts) != 2 || result.Attempts[1].Channel != SMS {
		t.Fatalf("ambiguous failover was not recorded: %+v", result)
	}
}

func TestRetryExhaustionAndChannelFailover(t *testing.T) {
	s := testStore(t)
	p := NewDemoProvider()
	p.SetMode(Push, "temporary")
	n, _, _ := s.Create(testRequest())
	e := NewEngine(s, p)
	e.RetryDelay = 5 * time.Millisecond
	result := stepUntil(t, e, n.ID, Accepted)
	if p.Calls(Push) != 3 || p.Calls(SMS) != 1 || len(result.Attempts) != 4 {
		t.Fatalf("retry count: %+v", result.Attempts)
	}
	for _, a := range result.Attempts[:3] {
		if a.ProviderKey != result.Attempts[0].ProviderKey {
			t.Fatal("unstable provider idempotency key")
		}
	}
}

func TestPreferencesAndMandatory(t *testing.T) {
	s := testStore(t)
	prefs := DefaultPreferences("user1")
	prefs.Disabled[Push] = true
	prefs.MarketingOptIn = false
	if err := s.SetPreferences(prefs); err != nil {
		t.Fatal(err)
	}
	req := testRequest()
	req.Type = "MARKETING"
	m, _, err := s.Create(req)
	if err != nil || m.Status != Suppressed {
		t.Fatalf("marketing should be suppressed: %+v %v", m, err)
	}
	req2 := testRequest()
	req2.IdempotencyKey = "transaction-2"
	critical, _, err := s.Create(req2)
	if err != nil || critical.Status != Queued || critical.Channels[0] != Push {
		t.Fatalf("mandatory notification blocked: %+v %v", critical, err)
	}
	prefs.MarketingOptIn = true
	if err := s.SetPreferences(prefs); err != nil {
		t.Fatal(err)
	}
	req.IdempotencyKey = "marketing-2"
	allowed, _, err := s.Create(req)
	if err != nil || allowed.Status != Queued || allowed.Channels[0] != SMS {
		t.Fatalf("marketing channel opt out ignored: %+v %v", allowed, err)
	}
}

func TestHTTPAPI(t *testing.T) {
	s := testStore(t)
	p := NewDemoProvider()
	srv := httptest.NewServer((&HTTPServer{Store: s, Provider: p}).Handler())
	defer srv.Close()
	req := testRequest()
	body, _ := json.Marshal(req)
	r, err := http.Post(srv.URL+"/v1/notifications", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if r.StatusCode != 202 {
		t.Fatalf("first status: %d", r.StatusCode)
	}
	var reply map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&reply); err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	id := fmt.Sprint(reply["notification_id"])
	r, err = http.Post(srv.URL+"/v1/notifications", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if r.StatusCode != 200 {
		t.Fatalf("replay status: %d", r.StatusCode)
	}
	r.Body.Close()
	r, err = http.Get(srv.URL + "/v1/notifications/" + id)
	if err != nil {
		t.Fatal(err)
	}
	if r.StatusCode != 200 {
		t.Fatalf("get status: %d", r.StatusCode)
	}
	r.Body.Close()
}
