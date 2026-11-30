package mail

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

const defaultIdleCycleInterval = 20 * time.Minute

// ErrIdleUnsupported is returned when the IMAP server lacks both IDLE and IMAP4rev2 support.
var ErrIdleUnsupported = errors.New("imap server does not support IDLE")

// RawMessageResult carries raw RFC 5322 bytes for one UID or TooLarge when > maxRawBytes.
type RawMessageResult struct {
	Raw      []byte
	TooLarge bool
}

// RawMessageFetcher fetches raw RFC 5322 message bytes via BODY.PEEK[] without altering \Seen.
type RawMessageFetcher interface {
	FetchRawMessages(ctx context.Context, cfg IMAPConfig, folder string, uids []uint32, maxRawBytes int64) (map[uint32]RawMessageResult, error)
}

// IdleWatcher watches an IMAP folder in read-only EXAMINE mode using RFC 2177 IDLE.
type IdleWatcher interface {
	WatchInbox(ctx context.Context, cfg IMAPConfig, folder string, cycleInterval time.Duration, onUpdate func()) error
}

var (
	_ RawMessageFetcher = (*IMAPSMTPProvider)(nil)
	_ IdleWatcher       = (*IMAPSMTPProvider)(nil)
)

// FetchRawMessages fetches raw RFC 5322 bytes for uids via EXAMINE + BODY.PEEK[]<0.maxRawBytes+1>
// without altering \Seen.
func (p *IMAPSMTPProvider) FetchRawMessages(
	ctx context.Context,
	cfg IMAPConfig,
	folder string,
	uids []uint32,
	maxRawBytes int64,
) (map[uint32]RawMessageResult, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	client, cancel, err := p.dialIMAP(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer closeIMAP(client, cancel)

	if _, err := client.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		return nil, fmt.Errorf("examine %s: %w", folder, err)
	}

	var set imap.UIDSet
	for _, u := range uids {
		set.AddNum(imap.UID(u))
	}
	var partial *imap.SectionPartial
	if maxRawBytes > 0 {
		partial = &imap.SectionPartial{Offset: 0, Size: maxRawBytes + 1}
	}
	rawSection := &imap.FetchItemBodySection{
		Partial: partial,
		Peek:    true,
	}
	msgs, err := client.Fetch(set, &imap.FetchOptions{
		UID:         true,
		BodySection: []*imap.FetchItemBodySection{rawSection},
	}).Collect()
	if err != nil {
		return nil, fmt.Errorf("fetch raw messages: %w", err)
	}

	out := make(map[uint32]RawMessageResult, len(msgs))
	for _, m := range msgs {
		raw := m.FindBodySection(rawSection)
		if maxRawBytes > 0 && int64(len(raw)) > maxRawBytes {
			out[uint32(m.UID)] = RawMessageResult{TooLarge: true}
			continue
		}
		out[uint32(m.UID)] = RawMessageResult{Raw: raw}
	}
	return out, nil
}

// WatchInbox opens folder read-only (EXAMINE) and runs RFC 2177 IDLE, cycling every cycleInterval
// and invoking onUpdate asynchronously whenever the server sends unilateral mailbox updates.
func (p *IMAPSMTPProvider) WatchInbox(
	ctx context.Context,
	cfg IMAPConfig,
	folder string,
	cycleInterval time.Duration,
	onUpdate func(),
) error {
	if cycleInterval <= 0 {
		cycleInterval = defaultIdleCycleInterval
	}
	notifyCh := make(chan struct{}, 1)
	doneCh := make(chan struct{})
	defer close(doneCh)

	if onUpdate != nil {
		go func() {
			for {
				select {
				case <-doneCh:
					return
				case <-ctx.Done():
					return
				case <-notifyCh:
					onUpdate()
				}
			}
		}()
	}

	dialCtx, dialCancel, deadline := p.operationContext(ctx)
	tlsCfg := tlsConfigFor(cfg.Host, cfg.TLSConfig)
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: p.timeout()},
		Config:    tlsCfg,
	}
	conn, err := dialer.DialContext(dialCtx, "tcp", fmtPortAddr(cfg.Host, cfg.Port))
	if err != nil {
		dialCancel()
		return fmt.Errorf("imap idle connect: %w", err)
	}
	_ = conn.SetDeadline(deadline)

	opts := &imapclient.Options{
		UnilateralDataHandler: &imapclient.UnilateralDataHandler{
			Mailbox: func(_ *imapclient.UnilateralDataMailbox) {
				select {
				case notifyCh <- struct{}{}:
				default:
				}
			},
		},
	}
	client := imapclient.New(conn, opts)
	saslClient, err := saslClientFor(cfg.AuthMethod, cfg.Username, cfg.Secret)
	if err != nil {
		dialCancel()
		_ = client.Close()
		return err
	}
	if err := client.Authenticate(saslClient); err != nil {
		if err := client.Login(cfg.Username, cfg.Secret).Wait(); err != nil {
			dialCancel()
			_ = client.Close()
			return fmt.Errorf("imap idle auth: %w", err)
		}
	}
	dialCancel()
	// Clear the handshake deadline so long-lived IDLE connections do not time out prematurely.
	_ = conn.SetDeadline(time.Time{})
	defer func() {
		_ = client.Close()
	}()

	caps, err := client.Capability().Wait()
	if err != nil {
		caps = client.Caps()
	}
	if !caps.Has(imap.CapIdle) && !caps.Has(imap.CapIMAP4rev2) {
		return ErrIdleUnsupported
	}

	if _, err := client.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		return fmt.Errorf("imap idle examine %s: %w", folder, err)
	}

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		idleCmd, err := client.Idle()
		if err != nil {
			return fmt.Errorf("imap start idle: %w", err)
		}
		idleDone := make(chan error, 1)
		go func() {
			idleDone <- idleCmd.Wait()
		}()

		timer := time.NewTimer(cycleInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = idleCmd.Close()
			<-idleDone
			return ctx.Err()
		case err := <-idleDone:
			timer.Stop()
			if err != nil {
				return fmt.Errorf("imap idle wait: %w", err)
			}
		case <-timer.C:
			if err := idleCmd.Close(); err != nil {
				<-idleDone
				return fmt.Errorf("imap idle cycle close: %w", err)
			}
			if err := <-idleDone; err != nil {
				return fmt.Errorf("imap idle cycle wait: %w", err)
			}
		}
	}
}
