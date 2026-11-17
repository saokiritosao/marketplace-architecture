package platform

import (
	"context"
	"strconv"
	"time"
)

type Engine struct {
	Store      *Store
	Provider   Provider
	Grace      time.Duration
	Lease      time.Duration
	RetryDelay time.Duration
	MaxRetries int
}

func NewEngine(s *Store, p Provider) *Engine {
	return &Engine{Store: s, Provider: p, Grace: 700 * time.Millisecond, Lease: 2 * time.Second, RetryDelay: 200 * time.Millisecond, MaxRetries: 2}
}

func (e *Engine) Run(ctx context.Context) {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, id := range e.Store.Due(time.Now()) {
				if ctx.Err() != nil {
					return
				}
				e.Step(ctx, id)
			}
		}
	}
}

func (e *Engine) Step(ctx context.Context, id string) {
	n, ok := e.Store.Get(id)
	if !ok || ctx.Err() != nil {
		return
	}
	now := time.Now().UTC()
	if !n.Request.ExpiresAt.IsZero() && now.After(n.Request.ExpiresAt) && n.Status != Accepted {
		_, _ = e.Store.Update(id, func(n *Notification) bool {
			if n.Status == Accepted || n.Status == Failed || n.Status == Expired || n.Status == Suppressed {
				return false
			}
			n.Status = Expired
			return true
		})
		return
	}
	switch n.Status {
	case Sending:
		_, _ = e.Store.Update(id, func(n *Notification) bool {
			if n.Status != Sending || time.Now().Before(n.NextActionAt) {
				return false
			}
			n.Status = Unknown
			n.NextActionAt = time.Now().UTC()
			if len(n.Attempts) > 0 {
				n.Attempts[len(n.Attempts)-1].Outcome = string(OutcomeUnknown)
			}
			return true
		})
	case Unknown:
		e.reconcile(ctx, id, n)
	case Queued, Retry:
		e.send(ctx, id)
	}
}

func (e *Engine) reconcile(ctx context.Context, id string, n Notification) {
	if len(n.Attempts) == 0 {
		return
	}
	last := n.Attempts[len(n.Attempts)-1]
	outcome, exists := e.Provider.Lookup(ctx, last.Channel, last.ProviderKey)
	if exists && outcome == OutcomeAccepted {
		_, _ = e.Store.Update(id, func(n *Notification) bool {
			if n.Status != Unknown {
				return false
			}
			n.Status = Accepted
			n.Attempts[len(n.Attempts)-1].Outcome = string(OutcomeAccepted)
			n.Attempts[len(n.Attempts)-1].FinishedAt = time.Now().UTC()
			return true
		})
		return
	}
	if time.Since(last.StartedAt) < e.Grace {
		_, _ = e.Store.Update(id, func(n *Notification) bool {
			if n.Status != Unknown {
				return false
			}
			n.NextActionAt = time.Now().UTC().Add(100 * time.Millisecond)
			return true
		})
		return
	}
	_, _ = e.Store.Update(id, func(n *Notification) bool {
		if n.Status != Unknown {
			return false
		}
		n.DuplicateRisk = true
		n.CurrentChannel++
		n.Retries = 0
		n.Status = Queued
		n.NextActionAt = time.Now().UTC()
		return true
	})
}

func (e *Engine) send(ctx context.Context, id string) {
	n, err := e.Store.Update(id, func(n *Notification) bool {
		if n.Status != Queued && n.Status != Retry {
			return false
		}
		if n.CurrentChannel >= len(n.Channels) {
			n.Status = Failed
			return true
		}
		ch := n.Channels[n.CurrentChannel]
		key := n.ID + "-" + strconv.Itoa(n.CurrentChannel)
		n.Attempts = append(n.Attempts, Attempt{
			Number: len(n.Attempts) + 1, Channel: ch, ProviderKey: key,
			Outcome: Sending, StartedAt: time.Now().UTC(),
		})
		n.Status = Sending
		n.NextActionAt = time.Now().UTC().Add(e.Lease)
		return true
	})
	if err != nil || n.Status != Sending || len(n.Attempts) == 0 {
		return
	}
	attempt := n.Attempts[len(n.Attempts)-1]
	outcome := e.Provider.Send(ctx, attempt.Channel, attempt.ProviderKey, n.Request.Message)
	_, _ = e.Store.Update(id, func(n *Notification) bool {
		if n.Status != Sending || len(n.Attempts) == 0 || n.Attempts[len(n.Attempts)-1].Number != attempt.Number {
			return false
		}
		last := &n.Attempts[len(n.Attempts)-1]
		last.Outcome = string(outcome)
		last.FinishedAt = time.Now().UTC()
		switch outcome {
		case OutcomeAccepted:
			n.Status = Accepted
		case OutcomeRejected:
			n.CurrentChannel++
			n.Retries = 0
			n.Status = Queued
			n.NextActionAt = time.Now().UTC()
		case OutcomeTemporary:
			n.Retries++
			if n.Retries <= e.MaxRetries {
				n.Status = Retry
				n.NextActionAt = time.Now().UTC().Add(e.RetryDelay * time.Duration(1<<uint(n.Retries-1)))
			} else {
				n.CurrentChannel++
				n.Retries = 0
				n.Status = Queued
				n.NextActionAt = time.Now().UTC()
			}
		case OutcomeUnknown:
			n.Status = Unknown
			n.NextActionAt = time.Now().UTC().Add(100 * time.Millisecond)
		}
		return true
	})
}
