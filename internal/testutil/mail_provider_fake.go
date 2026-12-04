package testutil

import (
	"context"
	"slices"
	"sync"

	"github.com/epierre/nestor/internal/mail"
)

var _ mail.Provider = (*FakeMailProvider)(nil)

// FakeMailSend records one SendMessage call.
type FakeMailSend struct {
	Config mail.SMTPConfig
	Req    mail.SendRequest
}

// FakeMailDraft records one AppendDraft call.
type FakeMailDraft struct {
	Config mail.IMAPConfig
	Req    mail.AppendDraftRequest
}

// FakeMailLabelCall records one UpdateLabels call.
type FakeMailLabelCall struct {
	Config mail.IMAPConfig
	Req    mail.UpdateLabelsRequest
}

// FakeMailProvider is a thread-safe in-memory fake of mail.Provider for unit, agent, CLI, and
// eval tests.
type FakeMailProvider struct {
	OnList     func(context.Context, mail.IMAPConfig, mail.ListRequest) ([]mail.MessageSummary, error)
	OnRead     func(context.Context, mail.IMAPConfig, mail.ReadRequest) (mail.MessageDetail, error)
	OnLabels   func(context.Context, mail.IMAPConfig, mail.UpdateLabelsRequest) ([]string, error)
	OnDraft    func(context.Context, mail.IMAPConfig, mail.AppendDraftRequest) (mail.AppendDraftResult, error)
	OnSend     func(context.Context, mail.SMTPConfig, mail.SendRequest) (mail.SendResult, error)
	OnTestIMAP func(context.Context, mail.IMAPConfig) (mail.IMAPTestResult, error)
	OnTestSMTP func(context.Context, mail.SMTPConfig) error
	OnScan     func(context.Context, mail.IMAPConfig, mail.InboxScanRequest) (mail.InboxScanResult, error)

	mu            sync.Mutex
	listCalls     []mail.ListRequest
	readCalls     []mail.ReadRequest
	labelCalls    []FakeMailLabelCall
	draftCalls    []FakeMailDraft
	sendCalls     []FakeMailSend
	testIMAPCalls []mail.IMAPConfig
	testSMTPCalls []mail.SMTPConfig
	scanCalls     []mail.InboxScanRequest
}

// ListMessages implements mail.Provider.
func (p *FakeMailProvider) ListMessages(ctx context.Context, cfg mail.IMAPConfig, req mail.ListRequest) ([]mail.MessageSummary, error) {
	p.mu.Lock()
	p.listCalls = append(p.listCalls, req)
	fn := p.OnList
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, cfg, req)
	}
	return nil, nil
}

// ReadMessage implements mail.Provider.
func (p *FakeMailProvider) ReadMessage(ctx context.Context, cfg mail.IMAPConfig, req mail.ReadRequest) (mail.MessageDetail, error) {
	p.mu.Lock()
	p.readCalls = append(p.readCalls, req)
	fn := p.OnRead
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, cfg, req)
	}
	return mail.MessageDetail{}, mail.ErrMessageNotFound
}

// UpdateLabels implements mail.Provider.
func (p *FakeMailProvider) UpdateLabels(ctx context.Context, cfg mail.IMAPConfig, req mail.UpdateLabelsRequest) ([]string, error) {
	p.mu.Lock()
	p.labelCalls = append(p.labelCalls, FakeMailLabelCall{Config: cfg, Req: req})
	fn := p.OnLabels
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, cfg, req)
	}
	return slices.Clone(req.Add), nil
}

// AppendDraft implements mail.Provider.
func (p *FakeMailProvider) AppendDraft(ctx context.Context, cfg mail.IMAPConfig, req mail.AppendDraftRequest) (mail.AppendDraftResult, error) {
	p.mu.Lock()
	p.draftCalls = append(p.draftCalls, FakeMailDraft{Config: cfg, Req: req})
	fn := p.OnDraft
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, cfg, req)
	}
	return mail.AppendDraftResult{Folder: "Drafts", UID: 1}, nil
}

// SendMessage implements mail.Provider.
func (p *FakeMailProvider) SendMessage(ctx context.Context, cfg mail.SMTPConfig, req mail.SendRequest) (mail.SendResult, error) {
	p.mu.Lock()
	p.sendCalls = append(p.sendCalls, FakeMailSend{Config: cfg, Req: req})
	fn := p.OnSend
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, cfg, req)
	}
	return mail.SendResult{MessageID: req.MessageID}, nil
}

// TestIMAP implements mail.Provider.
func (p *FakeMailProvider) TestIMAP(ctx context.Context, cfg mail.IMAPConfig) (mail.IMAPTestResult, error) {
	p.mu.Lock()
	p.testIMAPCalls = append(p.testIMAPCalls, cfg)
	fn := p.OnTestIMAP
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, cfg)
	}
	return mail.IMAPTestResult{DraftsFolder: "Drafts", CustomKeywords: true}, nil
}

// TestSMTP implements mail.Provider.
func (p *FakeMailProvider) TestSMTP(ctx context.Context, cfg mail.SMTPConfig) error {
	p.mu.Lock()
	p.testSMTPCalls = append(p.testSMTPCalls, cfg)
	fn := p.OnTestSMTP
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, cfg)
	}
	return nil
}

// ScanInboxWindow implements mail.Provider.
func (p *FakeMailProvider) ScanInboxWindow(ctx context.Context, cfg mail.IMAPConfig, req mail.InboxScanRequest) (mail.InboxScanResult, error) {
	p.mu.Lock()
	p.scanCalls = append(p.scanCalls, req)
	fn := p.OnScan
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, cfg, req)
	}
	return mail.InboxScanResult{}, nil
}

// ScanCalls returns recorded ScanInboxWindow requests.
func (p *FakeMailProvider) ScanCalls() []mail.InboxScanRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.scanCalls)
}

// ListCalls returns recorded ListMessages requests.
func (p *FakeMailProvider) ListCalls() []mail.ListRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.listCalls)
}

// ReadCalls returns recorded ReadMessage requests.
func (p *FakeMailProvider) ReadCalls() []mail.ReadRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.readCalls)
}

// LabelCalls returns recorded UpdateLabels calls.
func (p *FakeMailProvider) LabelCalls() []FakeMailLabelCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.labelCalls)
}

// DraftCalls returns recorded AppendDraft calls.
func (p *FakeMailProvider) DraftCalls() []FakeMailDraft {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.draftCalls)
}

// SendCalls returns recorded SendMessage calls.
func (p *FakeMailProvider) SendCalls() []FakeMailSend {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.sendCalls)
}

// TestIMAPCalls returns recorded TestIMAP calls.
func (p *FakeMailProvider) TestIMAPCalls() []mail.IMAPConfig {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.testIMAPCalls)
}

// TestSMTPCalls returns recorded TestSMTP calls.
func (p *FakeMailProvider) TestSMTPCalls() []mail.SMTPConfig {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.testSMTPCalls)
}
