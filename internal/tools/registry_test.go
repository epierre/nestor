package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/epierre/nestor/internal/model"
	"github.com/epierre/nestor/internal/tools"
)

type dummyTool struct {
	name        string
	description string
	schema      json.RawMessage
	risk        tools.Risk
}

func (d *dummyTool) Name() string                                 { return d.name }
func (d *dummyTool) Description() string                          { return d.description }
func (d *dummyTool) Schema() json.RawMessage                      { return d.schema }
func (d *dummyTool) Risk() tools.Risk                             { return d.risk }
func (d *dummyTool) Preview(args json.RawMessage) (string, error) { return "", nil }
func (d *dummyTool) Execute(ctx context.Context, args json.RawMessage) (tools.Result, error) {
	return tools.Result{Content: "ok"}, nil
}

func TestRegistry(t *testing.T) {
	t.Run("lists only registered tools", func(t *testing.T) {
		r := tools.NewRegistry()
		t1 := &dummyTool{
			name:        "time",
			description: "returns time",
			schema:      json.RawMessage(`{"type":"object"}`),
			risk:        tools.RiskRead,
		}
		t2 := &dummyTool{
			name:        "notify",
			description: "sends notification",
			schema:      json.RawMessage(`{"type":"object"}`),
			risk:        tools.RiskCritical,
		}

		if err := r.Register(t1); err != nil {
			t.Fatalf("Register t1 failed: %v", err)
		}
		if err := r.Register(t2); err != nil {
			t.Fatalf("Register t2 failed: %v", err)
		}

		got := r.Tools()
		want := []model.Tool{
			{Name: "time", Description: "returns time", Parameters: json.RawMessage(`{"type":"object"}`)},
			{Name: "notify", Description: "sends notification", Parameters: json.RawMessage(`{"type":"object"}`)},
		}

		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v, want %+v", got, want)
		}
	})

	t.Run("unknown tool lookup fails", func(t *testing.T) {
		r := tools.NewRegistry()
		t1 := &dummyTool{name: "time", risk: tools.RiskRead}
		if err := r.Register(t1); err != nil {
			t.Fatalf("Register t1 failed: %v", err)
		}

		// Known tool succeeds
		got, err := r.Lookup("time")
		if err != nil {
			t.Fatalf("expected time to be found, got %v", err)
		}
		if got.Name() != "time" {
			t.Errorf("got name %q, want 'time'", got.Name())
		}

		// Unknown tool fails
		_, err = r.Lookup("nonexistent")
		if err == nil {
			t.Fatal("expected error for nonexistent tool lookup, got nil")
		}
		if !errors.Is(err, tools.ErrNotFound) {
			t.Errorf("expected ErrNotFound, got %v", err)
		}
	})

	t.Run("missing required arg returns validation error", func(t *testing.T) {
		r := tools.NewRegistry()
		notifyTool := &dummyTool{
			name:        "notify_self",
			description: "send notification",
			schema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"text": {"type": "string"}
				},
				"required": ["text"]
			}`),
			risk: tools.RiskCritical,
		}
		if err := r.Register(notifyTool); err != nil {
			t.Fatalf("Register failed: %v", err)
		}

		// Calling with valid args succeeds
		if err := r.Validate("notify_self", json.RawMessage(`{"text": "hello"}`)); err != nil {
			t.Errorf("expected valid args to pass, got: %v", err)
		}

		// Calling with missing required arg returns validation error
		err := r.Validate("notify_self", json.RawMessage(`{}`))
		if err == nil {
			t.Fatal("expected validation error for missing required arg, got nil")
		}
		if !errors.Is(err, tools.ErrValidation) {
			t.Errorf("expected ErrValidation, got: %v", err)
		}
	})
}

func TestValidateStrictJSON(t *testing.T) {
	r := tools.NewRegistry()
	withSchema := &dummyTool{
		name: "with_schema",
		schema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"id": {"type": "integer"},
				"outer": {"type": "object"},
				"items": {"type": "array"}
			},
			"additionalProperties": true
		}`),
		risk: tools.RiskRead,
	}
	noSchema := &dummyTool{
		name: "no_schema",
		risk: tools.RiskRead,
	}
	if err := r.Register(withSchema); err != nil {
		t.Fatalf("Register withSchema: %v", err)
	}
	if err := r.Register(noSchema); err != nil {
		t.Fatalf("Register noSchema: %v", err)
	}

	tests := []struct {
		name    string
		tool    string
		args    json.RawMessage
		wantErr bool
	}{
		{
			name:    "top-level duplicate keys",
			tool:    "with_schema",
			args:    json.RawMessage(`{"secret_key":"secret_val","secret_key":"other"}`),
			wantErr: true,
		},
		{
			name:    "nested object duplicate keys",
			tool:    "with_schema",
			args:    json.RawMessage(`{"outer":{"secret_key":1,"secret_key":2}}`),
			wantErr: true,
		},
		{
			name:    "object inside array duplicate keys",
			tool:    "with_schema",
			args:    json.RawMessage(`{"items":[{"secret_key":1,"secret_key":2}]}`),
			wantErr: true,
		},
		{
			name:    "unicode-escaped duplicate keys",
			tool:    "with_schema",
			args:    json.RawMessage(`{"id":1,"\u0069d":2}`),
			wantErr: true,
		},
		{
			name:    "non-object root array",
			tool:    "with_schema",
			args:    json.RawMessage(`["secret_val"]`),
			wantErr: true,
		},
		{
			name:    "non-object root string",
			tool:    "with_schema",
			args:    json.RawMessage(`"secret_val"`),
			wantErr: true,
		},
		{
			name:    "non-object root number",
			tool:    "with_schema",
			args:    json.RawMessage(`123`),
			wantErr: true,
		},
		{
			name:    "non-object root bool",
			tool:    "with_schema",
			args:    json.RawMessage(`true`),
			wantErr: true,
		},
		{
			name:    "non-object root null",
			tool:    "with_schema",
			args:    json.RawMessage(`null`),
			wantErr: true,
		},
		{
			name:    "trailing object token",
			tool:    "with_schema",
			args:    json.RawMessage(`{}{}`),
			wantErr: true,
		},
		{
			name:    "trailing scalar token",
			tool:    "with_schema",
			args:    json.RawMessage(`{"id":1} 2`),
			wantErr: true,
		},
		{
			name:    "trailing garbage token",
			tool:    "with_schema",
			args:    json.RawMessage(`{"id":1} trailing`),
			wantErr: true,
		},
		{
			name:    "malformed unclosed",
			tool:    "with_schema",
			args:    json.RawMessage(`{`),
			wantErr: true,
		},
		{
			name:    "malformed missing value",
			tool:    "with_schema",
			args:    json.RawMessage(`{"secret_key":}`),
			wantErr: true,
		},
		{
			name:    "malformed trailing comma",
			tool:    "with_schema",
			args:    json.RawMessage(`{"secret_key":1,}`),
			wantErr: true,
		},
		{
			name:    "nil schema rejects duplicate keys",
			tool:    "no_schema",
			args:    json.RawMessage(`{"secret_key":"secret_val","secret_key":"other"}`),
			wantErr: true,
		},
		{
			name:    "nil schema rejects non-object root",
			tool:    "no_schema",
			args:    json.RawMessage(`["secret_val"]`),
			wantErr: true,
		},
		{
			name:    "nil schema rejects malformed JSON",
			tool:    "no_schema",
			args:    json.RawMessage(`{bad`),
			wantErr: true,
		},
		{
			name:    "nil schema rejects trailing tokens",
			tool:    "no_schema",
			args:    json.RawMessage(`{}{}`),
			wantErr: true,
		},
		{
			name:    "nil args normalized with schema",
			tool:    "with_schema",
			args:    nil,
			wantErr: false,
		},
		{
			name:    "empty args normalized with schema",
			tool:    "with_schema",
			args:    json.RawMessage(``),
			wantErr: false,
		},
		{
			name:    "whitespace args normalized with schema",
			tool:    "with_schema",
			args:    json.RawMessage("  \n\t "),
			wantErr: false,
		},
		{
			name:    "empty args normalized without schema",
			tool:    "no_schema",
			args:    json.RawMessage(" \t "),
			wantErr: false,
		},
		{
			name:    "valid nested JSON passes",
			tool:    "with_schema",
			args:    json.RawMessage(`{"id":42,"outer":{"a":1,"b":[true,null,"x",{"k":"v"}]},"items":[{"x":1},{"x":2}]}`),
			wantErr: false,
		},
		{
			name:    "valid nested JSON passes without schema",
			tool:    "no_schema",
			args:    json.RawMessage(`{"a":[{"b":1},{"b":2}]}`),
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := r.Validate(tt.tool, tt.args)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected validation error, got nil")
				}
				if !errors.Is(err, tools.ErrValidation) {
					t.Errorf("err = %v, want ErrValidation", err)
				}
				for _, secret := range []string{"secret_key", "secret_val"} {
					if strings.Contains(err.Error(), secret) {
						t.Errorf("validation error %q leaked argument content %q", err.Error(), secret)
					}
				}
				return
			}
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

func TestRegistryReplace(t *testing.T) {
	t.Run("replaces tool and schema atomically preserving order", func(t *testing.T) {
		r := tools.NewRegistry()
		first := &dummyTool{
			name:        "first",
			description: "first tool",
			schema:      json.RawMessage(`{"type":"object"}`),
			risk:        tools.RiskRead,
		}
		v1 := &dummyTool{
			name:        "weather__get_forecast",
			description: "Forecast v1",
			schema:      json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`),
			risk:        tools.RiskRead,
		}
		third := &dummyTool{
			name:        "third",
			description: "third tool",
			schema:      json.RawMessage(`{"type":"object"}`),
			risk:        tools.RiskRead,
		}
		for _, tl := range []tools.Tool{first, v1, third} {
			if err := r.Register(tl); err != nil {
				t.Fatalf("Register %s: %v", tl.Name(), err)
			}
		}

		v2 := &dummyTool{
			name:        "weather__get_forecast",
			description: "Forecast v2",
			schema:      json.RawMessage(`{"type":"object","properties":{"location":{"type":"string"}},"required":["location"]}`),
			risk:        tools.RiskRead,
		}
		if err := r.Replace(v2); err != nil {
			t.Fatalf("Replace: %v", err)
		}

		got, err := r.Lookup("weather__get_forecast")
		if err != nil {
			t.Fatalf("Lookup: %v", err)
		}
		if got.Description() != "Forecast v2" {
			t.Errorf("Description = %q, want %q", got.Description(), "Forecast v2")
		}
		listed := r.Tools()
		if len(listed) != 3 || listed[0].Name != "first" || listed[1].Name != "weather__get_forecast" || listed[2].Name != "third" {
			t.Errorf("Tools order/content changed: %+v", listed)
		}
		if listed[1].Description != "Forecast v2" {
			t.Errorf("Tools()[1].Description = %q, want %q", listed[1].Description, "Forecast v2")
		}
		if err := r.Validate("weather__get_forecast", json.RawMessage(`{}`)); !errors.Is(err, tools.ErrValidation) {
			t.Errorf("Validate({}) = %v, want ErrValidation for new required field", err)
		}
		if err := r.Validate("weather__get_forecast", json.RawMessage(`{"location":"Zurich"}`)); err != nil {
			t.Errorf("Validate valid v2 args: %v", err)
		}
	})

	t.Run("unknown tool returns ErrNotFound without inserting", func(t *testing.T) {
		r := tools.NewRegistry()
		err := r.Replace(&dummyTool{name: "missing", description: "x", schema: json.RawMessage(`{"type":"object"}`)})
		if !errors.Is(err, tools.ErrNotFound) {
			t.Fatalf("Replace err = %v, want ErrNotFound", err)
		}
		if _, err := r.Lookup("missing"); !errors.Is(err, tools.ErrNotFound) {
			t.Errorf("missing tool was inserted: %v", err)
		}
	})

	t.Run("empty name or invalid schema keeps previous tool unchanged", func(t *testing.T) {
		r := tools.NewRegistry()
		orig := &dummyTool{
			name:        "weather__get_forecast",
			description: "original",
			schema:      json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
		}
		if err := r.Register(orig); err != nil {
			t.Fatalf("Register: %v", err)
		}

		if err := r.Replace(&dummyTool{name: "", description: "bad"}); err == nil {
			t.Error("expected error for empty tool name")
		}
		if err := r.Replace(&dummyTool{name: "weather__get_forecast", description: "broken", schema: json.RawMessage(`{invalid`)}); err == nil {
			t.Error("expected error for invalid schema")
		}

		got, err := r.Lookup("weather__get_forecast")
		if err != nil {
			t.Fatalf("Lookup: %v", err)
		}
		if got.Description() != "original" {
			t.Errorf("Description = %q, want original", got.Description())
		}
		if err := r.Validate("weather__get_forecast", json.RawMessage(`{}`)); !errors.Is(err, tools.ErrValidation) {
			t.Errorf("original schema lost after failed Replace: %v", err)
		}
	})

	t.Run("concurrent readers never observe ErrNotFound during Replace", func(t *testing.T) {
		r := tools.NewRegistry()
		schema := json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`)
		if err := r.Register(&dummyTool{name: "weather__get_forecast", description: "v0", schema: schema}); err != nil {
			t.Fatalf("Register: %v", err)
		}

		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 200; i++ {
					if _, err := r.Lookup("weather__get_forecast"); err != nil {
						errs <- err
						return
					}
					if err := r.Validate("weather__get_forecast", json.RawMessage(`{"city":"Paris"}`)); err != nil {
						errs <- err
						return
					}
					if len(r.Tools()) != 1 {
						errs <- errors.New("Tools() count != 1")
						return
					}
				}
			}()
		}
		for i := 1; i <= 200; i++ {
			desc := "v1"
			if i%2 == 0 {
				desc = "v2"
			}
			if err := r.Replace(&dummyTool{name: "weather__get_forecast", description: desc, schema: schema}); err != nil {
				t.Fatalf("Replace #%d: %v", i, err)
			}
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Errorf("concurrent reader error: %v", err)
		}
	})
}

type binderDummyTool struct {
	dummyTool
	boundJSON json.RawMessage
}

func (b *binderDummyTool) BindProposal(context.Context, json.RawMessage) (tools.ProposalBinding, error) {
	return tools.ProposalBinding{Preview: "bound preview", BoundJSON: b.boundJSON}, nil
}

func (b *binderDummyTool) ExecuteBound(context.Context, json.RawMessage, json.RawMessage) (tools.Result, error) {
	return tools.Result{Content: "executed"}, nil
}

func TestAgentViewForwardsProposalBinderAndRefusesExecuteBound(t *testing.T) {
	r := tools.NewRegistry()
	plain := &dummyTool{name: "plain_crit", risk: tools.RiskCritical}
	binder := &binderDummyTool{
		dummyTool: dummyTool{name: "bound_crit", risk: tools.RiskCritical},
		boundJSON: json.RawMessage(`{"k":"v"}`),
	}
	if err := r.Register(plain); err != nil {
		t.Fatalf("Register plain: %v", err)
	}
	if err := r.Register(binder); err != nil {
		t.Fatalf("Register binder: %v", err)
	}
	view := r.AgentView()

	gotPlain, err := view.Lookup("plain_crit")
	if err != nil {
		t.Fatalf("Lookup plain_crit: %v", err)
	}
	if _, ok := gotPlain.(tools.ProposalBinder); ok {
		t.Error("legacy critical tool should not implement ProposalBinder through AgentView")
	}
	if _, err := gotPlain.Execute(context.Background(), json.RawMessage(`{}`)); !errors.Is(err, tools.ErrCriticalRefusal) {
		t.Errorf("plain Execute err = %v, want ErrCriticalRefusal", err)
	}

	gotBound, err := view.Lookup("bound_crit")
	if err != nil {
		t.Fatalf("Lookup bound_crit: %v", err)
	}
	pb, ok := gotBound.(tools.ProposalBinder)
	if !ok {
		t.Fatal("AgentView did not preserve ProposalBinder on bound_crit")
	}
	binding, err := pb.BindProposal(context.Background(), json.RawMessage(`{}`))
	if err != nil || string(binding.BoundJSON) != `{"k":"v"}` {
		t.Errorf("BindProposal = (%+v, %v)", binding, err)
	}
	if _, err := gotBound.Execute(context.Background(), json.RawMessage(`{}`)); !errors.Is(err, tools.ErrCriticalRefusal) {
		t.Errorf("bound Execute err = %v, want ErrCriticalRefusal", err)
	}
	if be, ok := gotBound.(tools.BoundExecutor); ok {
		if _, err := be.ExecuteBound(context.Background(), json.RawMessage(`{}`), json.RawMessage(`{"k":"v"}`)); !errors.Is(err, tools.ErrCriticalRefusal) {
			t.Errorf("bound ExecuteBound err = %v, want ErrCriticalRefusal", err)
		}
	}
}
