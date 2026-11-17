package platform

import (
	"context"
	"sync"
)

type Outcome string

const (
	OutcomeAccepted  Outcome = "ACCEPTED"
	OutcomeRejected  Outcome = "DEFINITIVE_FAILURE"
	OutcomeTemporary Outcome = "TEMPORARY_FAILURE"
	OutcomeUnknown   Outcome = "UNKNOWN"
)

type Provider interface {
	Send(ctx context.Context, channel Channel, requestID, body string) Outcome
	Lookup(ctx context.Context, channel Channel, requestID string) (Outcome, bool)
}

type DemoProvider struct {
	mu    sync.Mutex
	modes map[Channel]string
	sent  map[string]Outcome
	calls map[Channel]int
}

func NewDemoProvider() *DemoProvider {
	return &DemoProvider{modes: map[Channel]string{}, sent: map[string]Outcome{}, calls: map[Channel]int{}}
}

func (p *DemoProvider) SetMode(ch Channel, mode string) bool {
	switch mode {
	case "accepted", "rejected", "temporary", "unknown_accepted", "unknown_unconfirmed":
	default:
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.modes[ch] = mode
	return true
}

func (p *DemoProvider) Send(ctx context.Context, ch Channel, key, body string) Outcome {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls[ch]++
	if outcome, exists := p.sent[key]; exists {
		return outcome
	}
	switch p.modes[ch] {
	case "rejected":
		return OutcomeRejected
	case "temporary":
		return OutcomeTemporary
	case "unknown_accepted":
		p.sent[key] = OutcomeAccepted
		return OutcomeUnknown
	case "unknown_unconfirmed":
		return OutcomeUnknown
	default:
		p.sent[key] = OutcomeAccepted
		return OutcomeAccepted
	}
}

func (p *DemoProvider) Lookup(ctx context.Context, ch Channel, key string) (Outcome, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	value, exists := p.sent[key]
	return value, exists
}

func (p *DemoProvider) Calls(ch Channel) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[ch]
}
