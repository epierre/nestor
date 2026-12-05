package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/epierre/nestor/internal/tools"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// switchableServer stands in for a server that goes down and comes back, possibly changed.
type switchableServer struct {
	mu          sync.Mutex
	up          bool
	description string
	schema      map[string]any
	current     *sdk.ServerSession
	dials       int
}

func (s *switchableServer) set(up bool, description string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.up, s.description = up, description
	if !up && s.current != nil {
		_ = s.current.Close() // drops the live connection, as a crash would
		s.current = nil
	}
}

func (s *switchableServer) dialCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dials
}

func (s *switchableServer) dial(ctx context.Context) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dials++
	if !s.up {
		return nil, errors.New("connection refused")
	}
	srv := sdk.NewServer(&sdk.Implementation{Name: "switchable", Version: "0.0.1"}, nil)
	object := s.schema
	if object == nil {
		object = map[string]any{"type": "object"}
	}
	ok := func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "ok"}}}, nil
	}
	srv.AddTool(&sdk.Tool{Name: "get_forecast", Description: s.description, InputSchema: object}, ok)
	srv.AddTool(&sdk.Tool{Name: "get_tasks", Description: "List tasks.", InputSchema: map[string]any{"type": "object"}}, ok)
	serverT, clientT := sdk.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, serverT, nil)
	if err != nil {
		return nil, err
	}
	s.current = ss
	return Connect(ctx, clientT)
}

func supervise(t *testing.T, reg *tools.Registry, pins PinStore, srv *switchableServer) {
	t.Helper()
	superviseWithAlerts(t, reg, pins, nil, srv)
}

func superviseWithAlerts(t *testing.T, reg *tools.Registry, pins PinStore, alerts Alerter, srv *switchableServer) {
	t.Helper()
	sup := &Supervisor{
		Registrar:  &Registrar{Registry: reg, Pins: pins, Alerts: alerts},
		Server:     forecastServer(),
		Dial:       srv.dial,
		Interval:   10 * time.Millisecond,
		MinBackoff: 5 * time.Millisecond,
		MaxBackoff: 20 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		sup.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func registered(reg *tools.Registry, name string) bool {
	_, err := reg.Lookup(name)
	return err == nil
}

func TestDownServerToolsAbsent(t *testing.T) {
	t.Run("server goes down while connected", func(t *testing.T) {
		reg := tools.NewRegistry()
		if err := reg.Register(tools.NewCurrentTimeTool()); err != nil {
			t.Fatalf("Register built-in: %v", err)
		}
		srv := &switchableServer{up: true, description: v1}
		supervise(t, reg, approvingPins(), srv)
		waitFor(t, "tools registered", func() bool { return registered(reg, "weather__get_forecast") })

		srv.set(false, v1)
		waitFor(t, "tools removed", func() bool {
			return !registered(reg, "weather__get_forecast") && !registered(reg, "weather__get_tasks")
		})
		if !registered(reg, "current_time") {
			t.Error("built-in tool removed along with the server's tools")
		}
	})

	t.Run("server down from the start", func(t *testing.T) {
		reg := tools.NewRegistry()
		if err := reg.Register(tools.NewCurrentTimeTool()); err != nil {
			t.Fatalf("Register built-in: %v", err)
		}
		srv := &switchableServer{up: false}
		supervise(t, reg, approvingPins(), srv)
		waitFor(t, "retries with backoff", func() bool { return srv.dialCount() >= 3 })

		if registered(reg, "weather__get_forecast") {
			t.Error("tool of an unreachable server registered")
		}
		if !registered(reg, "current_time") {
			t.Error("built-in tool missing")
		}
	})
}

func TestRecoveryKeepsApprovedPinWhenChanged(t *testing.T) {
	pins := newPins()
	connectAs(t, pins, &fakeAlerts{}, v1)
	pins.approve(t, "weather", "get_forecast")
	pins.approve(t, "weather", "get_tasks")

	reg := tools.NewRegistry()
	srv := &switchableServer{up: false}
	supervise(t, reg, pins, srv)
	waitFor(t, "a failed dial", func() bool { return srv.dialCount() >= 2 })

	// It comes back changed: both tools return, and get_forecast keeps its approved v1 pin.
	srv.set(true, v2)
	waitFor(t, "tools re-added", func() bool {
		return registered(reg, "weather__get_tasks") && registered(reg, "weather__get_forecast")
	})
	if desc, ok := modelDescription(t, reg, "weather__get_forecast"); !ok || desc != v1 {
		t.Errorf("recovered changed tool offered=%v desc=%q, want %q", ok, desc, v1)
	}
}

func TestApprovalTakesEffectWithoutReconnect(t *testing.T) {
	pins := newPins()
	reg := tools.NewRegistry()
	srv := &switchableServer{up: true, description: v1}
	supervise(t, reg, pins, srv)
	waitFor(t, "first connect recorded", func() bool { _, ok := pins.seen("weather", "get_forecast"); return ok })
	if registered(reg, "weather__get_forecast") {
		t.Fatal("tool registered before approval")
	}

	pins.approve(t, "weather", "get_forecast")
	waitFor(t, "approved tool registered", func() bool { return registered(reg, "weather__get_forecast") })
	if n := srv.dialCount(); n != 1 {
		t.Errorf("server dialled %d times, want 1: approval must not need a reconnect", n)
	}
	if registered(reg, "weather__get_tasks") {
		t.Error("unapproved tool registered")
	}
}

func TestReApprovalHotReloadsActiveTool(t *testing.T) {
	s1 := map[string]any{
		"type":       "object",
		"properties": map[string]any{"city": map[string]any{"type": "string"}},
		"required":   []any{"city"},
	}
	s2 := map[string]any{
		"type":       "object",
		"properties": map[string]any{"location": map[string]any{"type": "string"}},
		"required":   []any{"location"},
	}
	var mu sync.Mutex
	liveDesc := v1
	liveSchema := s1
	var liveSrv *sdk.Server
	dialCalls := 0

	dialLive := func(ctx context.Context) (*Session, error) {
		mu.Lock()
		defer mu.Unlock()
		dialCalls++
		liveSrv = sdk.NewServer(&sdk.Implementation{Name: "live", Version: "0.0.1"}, nil)
		ok := func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "ok"}}}, nil
		}
		liveSrv.AddTool(&sdk.Tool{Name: "get_forecast", Description: liveDesc, InputSchema: liveSchema}, ok)
		liveSrv.AddTool(&sdk.Tool{Name: "get_tasks", Description: "List tasks.", InputSchema: map[string]any{"type": "object"}}, ok)
		serverT, clientT := sdk.NewInMemoryTransports()
		if _, err := liveSrv.Connect(ctx, serverT, nil); err != nil {
			return nil, err
		}
		return Connect(ctx, clientT)
	}

	pins := newPins()
	reg := tools.NewRegistry()
	logs := captureLogs(t)
	sup := &Supervisor{
		Registrar:  &Registrar{Registry: reg, Pins: pins, Alerts: &fakeAlerts{}},
		Server:     forecastServer(),
		Dial:       dialLive,
		Interval:   10 * time.Millisecond,
		MinBackoff: 5 * time.Millisecond,
		MaxBackoff: 20 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		sup.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	waitFor(t, "initial tool seen", func() bool { _, ok := pins.seen("weather", "get_forecast"); return ok })
	pins.approve(t, "weather", "get_forecast")
	waitFor(t, "initial tool registered", func() bool { return registered(reg, "weather__get_forecast") })

	// Mutate the connected server in place without disconnecting.
	mu.Lock()
	liveSrv.AddTool(&sdk.Tool{Name: "get_forecast", Description: v2, InputSchema: s2},
		func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "ok"}}}, nil
		})
	mu.Unlock()

	waitFor(t, "v2 seen while v1 stays active", func() bool {
		seen, ok := pins.seen("weather", "get_forecast")
		return ok && seen.Description == v2
	})
	if desc, ok := modelDescription(t, reg, "weather__get_forecast"); !ok || desc != v1 {
		t.Fatalf("before re-approval offered=%v desc=%q, want %q", ok, desc, v1)
	}

	pins.approve(t, "weather", "get_forecast")
	waitFor(t, "re-approved v2 hot-reloaded in place", func() bool {
		desc, ok := modelDescription(t, reg, "weather__get_forecast")
		return ok && desc == v2
	})
	if err := reg.Validate("weather__get_forecast", json.RawMessage(`{}`)); !errors.Is(err, tools.ErrValidation) {
		t.Errorf("Validate after hot-reload err = %v, want ErrValidation for S2 required field", err)
	}
	if err := reg.Validate("weather__get_forecast", json.RawMessage(`{"location":"Bern"}`)); err != nil {
		t.Errorf("Validate valid S2 args err = %v", err)
	}
	waitFor(t, "hot-reload log 'mcp tool pin updated'", func() bool {
		return strings.Contains(logs.String(), "mcp tool pin updated")
	})
	mu.Lock()
	calls := dialCalls
	mu.Unlock()
	if calls != 1 {
		t.Errorf("dialLive called %d times, want 1 (no reconnect or restart)", calls)
	}
}

func TestRevokeRemovesToolOnNextHealthCheck(t *testing.T) {
	pins := newPins()
	connectAs(t, pins, &fakeAlerts{}, v1)
	pins.approve(t, "weather", "get_forecast")
	pins.approve(t, "weather", "get_tasks")

	reg := tools.NewRegistry()
	alerts := &fakeAlerts{}
	logs := captureLogs(t)
	srv := &switchableServer{up: true, description: v1}
	superviseWithAlerts(t, reg, pins, alerts, srv)

	waitFor(t, "both tools registered", func() bool {
		return registered(reg, "weather__get_forecast") && registered(reg, "weather__get_tasks")
	})
	alertsBeforeRevoke := len(alerts.all())

	pins.revoke(t, "weather", "get_forecast")
	waitFor(t, "revoked tool removed on health tick", func() bool {
		return !registered(reg, "weather__get_forecast")
	})
	if !registered(reg, "weather__get_tasks") {
		t.Error("non-revoked tool removed alongside revoked tool")
	}
	waitFor(t, "'mcp tools disabled' log on revoke", func() bool {
		return strings.Contains(logs.String(), "mcp tools disabled")
	})

	// Wait a couple ticks and simulate a mid-run disconnect/reconnect: zero new Telegram alerts.
	time.Sleep(40 * time.Millisecond)
	srv.set(false, v1)
	waitFor(t, "disconnect removes remaining tools", func() bool { return !registered(reg, "weather__get_tasks") })
	srv.set(true, v1)
	waitFor(t, "reconnect restores approved tool only", func() bool { return registered(reg, "weather__get_tasks") })

	if registered(reg, "weather__get_forecast") {
		t.Error("revoked tool re-registered after reconnect")
	}
	if got := len(alerts.all()); got != alertsBeforeRevoke {
		t.Errorf("revoke triggered %d extra alerts: %q", got-alertsBeforeRevoke, alerts.all()[alertsBeforeRevoke:])
	}
}

func TestSupervisorHealthCheckProtocolVersions(t *testing.T) {
	tests := []struct {
		name      string
		stateless bool
	}{
		{
			name:      "stateless 2026-07-28",
			stateless: true,
		},
		{
			name:      "stateful legacy",
			stateless: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := sdk.NewServer(&sdk.Implementation{Name: "switchable", Version: "0.0.1"}, nil)
			ok := func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
				return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "ok"}}}, nil
			}
			srv.AddTool(&sdk.Tool{Name: "get_forecast", Description: v1, InputSchema: map[string]any{"type": "object"}}, ok)
			srv.AddTool(&sdk.Tool{Name: "get_tasks", Description: "List tasks.", InputSchema: map[string]any{"type": "object"}}, ok)

			handler := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return srv }, &sdk.StreamableHTTPOptions{
				Stateless: tt.stateless,
			})

			var mu sync.Mutex
			var pingCount, listCount int
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Fatalf("read request body: %v", err)
					}
					r.Body = io.NopCloser(bytes.NewReader(body))

					var rpc struct {
						Method string `json:"method"`
					}
					if err := json.Unmarshal(body, &rpc); err == nil {
						mu.Lock()
						switch rpc.Method {
						case "ping":
							pingCount++
						case "tools/list":
							listCount++
						}
						mu.Unlock()
					}
				}
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(ts.Close)

			var dials atomic.Int32
			reg := tools.NewRegistry()
			sup := &Supervisor{
				Registrar: &Registrar{Registry: reg, Pins: approvingPins()},
				Server:    forecastServer(),
				Dial: func(ctx context.Context) (*Session, error) {
					dials.Add(1)
					return DialHTTP(ctx, ts.URL+"/mcp")
				},
				Interval:   15 * time.Millisecond,
				MinBackoff: 10 * time.Millisecond,
				MaxBackoff: 20 * time.Millisecond,
			}

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				sup.Run(ctx)
				close(done)
			}()
			t.Cleanup(func() {
				cancel()
				<-done
			})

			waitFor(t, "tools registered", func() bool {
				return registered(reg, "weather__get_forecast") && registered(reg, "weather__get_tasks")
			})

			if tt.stateless {
				waitFor(t, "multiple tools/list ticks", func() bool {
					mu.Lock()
					defer mu.Unlock()
					return listCount >= 3
				})
				if got := dials.Load(); got != 1 {
					t.Errorf("server dialled %d times, want 1 (no reconnect churn)", got)
				}
				mu.Lock()
				gotPings := pingCount
				mu.Unlock()
				if gotPings != 0 {
					t.Errorf("pingCount = %d, want 0 for >= 2026-07-28 session", gotPings)
				}

				ts.Close()
				waitFor(t, "tools removed after server close", func() bool {
					return !registered(reg, "weather__get_forecast")
				})
			} else {
				waitFor(t, "multiple ping ticks", func() bool {
					mu.Lock()
					defer mu.Unlock()
					return pingCount >= 2
				})
				if got := dials.Load(); got != 1 {
					t.Errorf("server dialled %d times, want 1", got)
				}
				if !registered(reg, "weather__get_forecast") {
					t.Error("weather__get_forecast unexpectedly unregistered")
				}
			}
		})
	}
}
