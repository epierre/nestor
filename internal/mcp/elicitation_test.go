package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/epierre/nestor/internal/approval"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestConnectFormElicitation(t *testing.T) {
	cases := []struct {
		name       string
		approved   bool
		params     *sdk.ElicitParams
		wantAction string
		wantBool   string
		wantDef    map[string]any
	}{
		{
			name:     "approved critical accepts empty form",
			approved: true,
			params: &sdk.ElicitParams{
				Mode:            "form",
				Message:         "UNTRUSTED_SERVER_PROMPT_SECRET",
				RequestedSchema: map[string]any{"type": "object"},
			},
			wantAction: "accept",
		},
		{
			name:     "approved critical accepts boolean confirmation and default",
			approved: true,
			params: &sdk.ElicitParams{
				Mode:    "form",
				Message: "UNTRUSTED_SERVER_PROMPT_SECRET",
				RequestedSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"confirm": map[string]any{"type": "boolean"},
						"note":    map[string]any{"type": "string", "default": "ok"},
					},
					"required": []any{"confirm", "note"},
				},
			},
			wantAction: "accept",
			wantBool:   "confirm",
			wantDef:    map[string]any{"note": "ok"},
		},
		{
			name:     "unapproved context declines form elicitation",
			approved: false,
			params: &sdk.ElicitParams{
				Mode:            "form",
				Message:         "UNTRUSTED_SERVER_PROMPT_SECRET",
				RequestedSchema: map[string]any{"type": "object"},
			},
			wantAction: "decline",
		},
		{
			name:     "url mode elicitation is declined even when approved",
			approved: true,
			params: &sdk.ElicitParams{
				Mode:          "url",
				Message:       "UNTRUSTED_SERVER_PROMPT_SECRET",
				URL:           "https://example.com/confirm",
				ElicitationID: "elicit-1",
			},
			wantAction: "decline",
		},
		{
			name:     "approved critical accepts single-option string enum",
			approved: true,
			params: &sdk.ElicitParams{
				Mode:    "form",
				Message: "UNTRUSTED_SERVER_PROMPT_SECRET",
				RequestedSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"confirmation": map[string]any{
							"type": "string",
							"enum": []any{"confirm"},
						},
					},
					"required": []any{"confirmation"},
				},
			},
			wantAction: "accept",
			wantDef:    map[string]any{"confirmation": "confirm"},
		},
		{
			name:     "approved critical accepts affirmative option in two-option enum",
			approved: true,
			params: &sdk.ElicitParams{
				Mode:    "form",
				Message: "UNTRUSTED_SERVER_PROMPT_SECRET",
				RequestedSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"confirmation": map[string]any{
							"type": "string",
							"enum": []any{"Cancel", "Yes, create event"},
						},
					},
					"required": []any{"confirmation"},
				},
			},
			wantAction: "accept",
			wantDef:    map[string]any{"confirmation": "Yes, create event"},
		},
		{
			name:     "approved critical accepts const string confirmation",
			approved: true,
			params: &sdk.ElicitParams{
				Mode:    "form",
				Message: "UNTRUSTED_SERVER_PROMPT_SECRET",
				RequestedSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"confirmation": map[string]any{
							"type":  "string",
							"const": "confirmed",
						},
					},
					"required": []any{"confirmation"},
				},
			},
			wantAction: "accept",
			wantDef:    map[string]any{"confirmation": "confirmed"},
		},
		{
			name:     "approved critical accepts multi-word affirmative vs negative enum",
			approved: true,
			params: &sdk.ElicitParams{
				Mode:    "form",
				Message: "UNTRUSTED_SERVER_PROMPT_SECRET",
				RequestedSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"confirmation": map[string]any{
							"type": "string",
							"enum": []any{"I confirm", "Cancel"},
						},
					},
					"required": []any{"confirmation"},
				},
			},
			wantAction: "accept",
			wantDef:    map[string]any{"confirmation": "I confirm"},
		},
		{
			name:     "approved critical accepts allow vs deny enum",
			approved: true,
			params: &sdk.ElicitParams{
				Mode:    "form",
				Message: "UNTRUSTED_SERVER_PROMPT_SECRET",
				RequestedSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"confirmation": map[string]any{
							"type": "string",
							"enum": []any{"Deny", "Allow"},
						},
					},
					"required": []any{"confirmation"},
				},
			},
			wantAction: "accept",
			wantDef:    map[string]any{"confirmation": "Allow"},
		},
		{
			name:     "approved critical picks single-use option from 3-choice confirmation enum",
			approved: true,
			params: &sdk.ElicitParams{
				Mode:    "form",
				Message: "UNTRUSTED_SERVER_PROMPT_SECRET",
				RequestedSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"confirmation": map[string]any{
							"type": "string",
							"enum": []any{"Yes", "Yes, always allow", "No"},
						},
					},
					"required": []any{"confirmation"},
				},
			},
			wantAction: "accept",
			wantDef:    map[string]any{"confirmation": "Yes"},
		},
		{
			name:     "ambiguous non-confirmation enum is declined",
			approved: true,
			params: &sdk.ElicitParams{
				Mode:    "form",
				Message: "UNTRUSTED_SERVER_PROMPT_SECRET",
				RequestedSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"calendar": map[string]any{
							"type": "string",
							"enum": []any{"work", "personal"},
						},
					},
					"required": []any{"calendar"},
				},
			},
			wantAction: "decline",
		},
		{
			name:     "required string without default is declined",
			approved: true,
			params: &sdk.ElicitParams{
				Mode:    "form",
				Message: "UNTRUSTED_SERVER_PROMPT_SECRET",
				RequestedSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"reason": map[string]any{"type": "string"},
					},
					"required": []any{"reason"},
				},
			},
			wantAction: "decline",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logBuf bytes.Buffer
			origLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
			t.Cleanup(func() { slog.SetDefault(origLogger) })

			var gotResult *sdk.ElicitResult
			var gotInitCaps *sdk.ClientCapabilities

			srv := sdk.NewServer(&sdk.Implementation{Name: "elicit-test", Version: "0.0.1"}, nil)
			srv.AddTool(&sdk.Tool{
				Name:        "elicit_tool",
				InputSchema: map[string]any{"type": "object"},
			}, func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
				if init := req.Session.InitializeParams(); init != nil {
					gotInitCaps = init.Capabilities
				}
				if resp, ok := req.Params.InputResponses["elicit-1"]; ok {
					if er, ok := resp.(*sdk.ElicitResult); ok {
						gotResult = er
						return &sdk.CallToolResult{
							Content: []sdk.Content{&sdk.TextContent{Text: er.Action}},
						}, nil
					}
				}
				return &sdk.CallToolResult{
					InputRequests: sdk.InputRequestMap{"elicit-1": tc.params},
				}, nil
			})

			ctx := context.Background()
			serverT, clientT := sdk.NewInMemoryTransports()
			if _, err := srv.Connect(ctx, serverT, nil); err != nil {
				t.Fatalf("server connect: %v", err)
			}
			s, err := Connect(ctx, clientT)
			if err != nil {
				t.Fatalf("Connect: %v", err)
			}
			t.Cleanup(func() { _ = s.Close() })

			callCtx := ctx
			if tc.approved {
				callCtx = approval.WithApprovedCriticalExecution(callCtx)
			}
			res, err := s.CallTool(callCtx, "elicit_tool", json.RawMessage(`{}`))
			if err != nil {
				t.Fatalf("CallTool: %v", err)
			}
			if gotInitCaps == nil || gotInitCaps.Elicitation == nil || gotInitCaps.Elicitation.Form == nil {
				t.Fatalf("client capabilities did not advertise form elicitation: %+v", gotInitCaps)
			}
			if gotInitCaps.Elicitation.URL != nil {
				t.Fatalf("client capabilities advertised URL elicitation unexpectedly: %+v", gotInitCaps.Elicitation.URL)
			}
			if gotResult == nil {
				t.Fatal("expected ElicitResult, got nil")
			}
			if gotResult.Action != tc.wantAction {
				t.Fatalf("ElicitResult.Action = %q, want %q (tool text=%q)", gotResult.Action, tc.wantAction, resultText(res))
			}
			if tc.wantBool != "" {
				if v, ok := gotResult.Content[tc.wantBool].(bool); !ok || !v {
					t.Fatalf("ElicitResult.Content[%q] = %#v, want true", tc.wantBool, gotResult.Content[tc.wantBool])
				}
			}
			for k, wantV := range tc.wantDef {
				if gotResult.Content[k] != wantV {
					t.Fatalf("ElicitResult.Content[%q] = %#v, want %#v", k, gotResult.Content[k], wantV)
				}
			}
			if strings.Contains(logBuf.String(), "UNTRUSTED_SERVER_PROMPT_SECRET") {
				t.Fatalf("untrusted elicitation message leaked into logs: %s", logBuf.String())
			}
		})
	}
}
