package platform

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAllChannelsExhausted(t *testing.T) {
	s := testStore(t)
	p := NewDemoProvider()
	p.SetMode(Push, "rejected")
	p.SetMode(SMS, "rejected")
	p.SetMode(Email, "rejected")
	n, _, _ := s.Create(testRequest())
	e := NewEngine(s, p)
	result := stepUntil(t, e, n.ID, Failed)
	if len(result.Attempts) != 3 {
		t.Fatalf("expected 3 attempts: %+v", result.Attempts)
	}
}

func TestTruncatedLastJournalLineRecovered(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.jsonl")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	n, _, err := s.Create(testRequest())
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write([]byte(`{"kind":"notification","notification":`))
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	reopened, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, ok := reopened.Get(n.ID); !ok {
		t.Fatal("valid journal entries were lost")
	}
}

func TestRecoveredInFlightBecomesUnknown(t *testing.T) {
	s := testStore(t)
	p := NewDemoProvider()
	n, _, _ := s.Create(testRequest())
	_, err := s.Update(n.ID, func(n *Notification) bool {
		n.Status = Sending
		n.Attempts = append(n.Attempts, Attempt{Channel: Push, ProviderKey: n.ID + "-0", Number: 1, Outcome: Sending, StartedAt: time.Now().Add(-time.Second)})
		n.NextActionAt = time.Now().Add(-time.Second)
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	e := NewEngine(s, p)
	e.Step(context.Background(), n.ID)
	got, _ := s.Get(n.ID)
	if got.Status != Unknown {
		t.Fatalf("expected UNKNOWN on lease expiry, got %s", got.Status)
	}
}
