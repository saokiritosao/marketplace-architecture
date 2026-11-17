package platform

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

var ErrConflict = errors.New("idempotency key reused with different payload")
var ErrNotFound = errors.New("notification not found")

type journalEvent struct {
	Kind         string        `json:"kind"`
	Notification *Notification `json:"notification,omitempty"`
	Preferences  *Preferences  `json:"preferences,omitempty"`
}

type Store struct {
	mu    sync.Mutex
	f     *os.File
	byID  map[string]Notification
	byKey map[string]string
	prefs map[string]Preferences
}

func OpenStore(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	s := &Store{f: f, byID: map[string]Notification{}, byKey: map[string]string{}, prefs: map[string]Preferences{}}
	reader := bufio.NewReader(f)
	var good int64
	for {
		line, readErr := reader.ReadBytes('\n')
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			f.Close()
			return nil, readErr
		}
		var ev journalEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			f.Close()
			return nil, fmt.Errorf("corrupt journal at offset %d: %w", good, err)
		}
		if err := s.apply(ev); err != nil {
			f.Close()
			return nil, err
		}
		good += int64(len(line))
	}
	if err := f.Truncate(good); err != nil {
		f.Close()
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		f.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.f.Close()
}

func (s *Store) apply(ev journalEvent) error {
	switch ev.Kind {
	case "notification":
		if ev.Notification == nil {
			return errors.New("journal notification without payload")
		}
		n := *ev.Notification
		n.PayloadHash = HashRequest(n.Request)
		s.byID[n.ID] = n
		s.byKey[n.Request.SourceSystem+"\x00"+n.Request.IdempotencyKey] = n.ID
	case "preferences":
		if ev.Preferences == nil {
			return errors.New("journal preferences without payload")
		}
		s.prefs[ev.Preferences.UserID] = *ev.Preferences
	default:
		return fmt.Errorf("unknown journal event %q", ev.Kind)
	}
	return nil
}

func (s *Store) persist(ev journalEvent) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	n, err := s.f.Write(b)
	if err != nil || n != len(b) {
		return fmt.Errorf("journal write: %v, %d/%d bytes", err, n, len(b))
	}
	if err := s.f.Sync(); err != nil {
		return err
	}
	return s.apply(ev)
}

func randomID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (s *Store) Create(req Request) (Notification, bool, error) {
	if err := Validate(req); err != nil {
		return Notification{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := req.SourceSystem + "\x00" + req.IdempotencyKey
	hash := HashRequest(req)
	if id, exists := s.byKey[key]; exists {
		n := s.byID[id]
		if n.PayloadHash != hash {
			return Notification{}, false, ErrConflict
		}
		return n, true, nil
	}
	id, err := randomID()
	if err != nil {
		return Notification{}, false, err
	}
	now := time.Now().UTC()
	prefs, ok := s.prefs[req.UserID]
	if !ok {
		prefs = DefaultPreferences(req.UserID)
	}
	channels := AllowedChannels(req, prefs)
	status := Queued
	if len(channels) == 0 {
		status = Suppressed
	}
	n := Notification{ID: id, Request: req, PayloadHash: hash, Channels: channels, Status: status, CreatedAt: now, UpdatedAt: now, NextActionAt: now, Attempts: []Attempt{}}
	if err := s.persist(journalEvent{Kind: "notification", Notification: &n}); err != nil {
		return Notification{}, false, err
	}
	return n, false, nil
}

func (s *Store) Update(id string, fn func(*Notification) bool) (Notification, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, ok := s.byID[id]
	if !ok {
		return Notification{}, ErrNotFound
	}
	copyN := old
	copyN.Attempts = append([]Attempt(nil), old.Attempts...)
	if !fn(&copyN) {
		return old, nil
	}
	copyN.UpdatedAt = time.Now().UTC()
	if err := s.persist(journalEvent{Kind: "notification", Notification: &copyN}); err != nil {
		return Notification{}, err
	}
	return copyN, nil
}

func (s *Store) Get(id string) (Notification, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, exists := s.byID[id]
	return n, exists
}

func (s *Store) Due(now time.Time) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0)
	for id, n := range s.byID {
		if n.Status == Queued || n.Status == Retry || n.Status == Unknown || n.Status == Sending {
			if !n.NextActionAt.After(now) {
				ids = append(ids, id)
			}
		}
	}
	sort.Strings(ids)
	return ids
}

func (s *Store) SetPreferences(p Preferences) error {
	if p.UserID == "" || len(p.UserID) > 128 {
		return errors.New("invalid user_id")
	}
	for ch := range p.Disabled {
		if ch != Push && ch != SMS && ch != Email {
			return fmt.Errorf("unknown channel %s", ch)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.persist(journalEvent{Kind: "preferences", Preferences: &p})
}

func (s *Store) GetPreferences(id string) Preferences {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.prefs[id]
	if !ok {
		return DefaultPreferences(id)
	}
	return p
}
