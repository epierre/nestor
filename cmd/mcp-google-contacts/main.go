// Command mcp-google-contacts is Nestor's stateless, read-only MCP server for Google Contacts.
// It wraps the Google People REST API v1 and authenticates every call using the caller's
// Authorization: Bearer access token, keeping no cross-request cache or persistent state.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type searchContactsArgs struct {
	Query      string `json:"query" jsonschema:"name, email, phone number, or keyword to search for (max 200 chars)"`
	MaxResults int    `json:"max_results,omitempty" jsonschema:"maximum number of contacts to return (1-30, default 10)"`
}

type getContactArgs struct {
	ResourceName string `json:"resource_name" jsonschema:"Google People contact resource name (people/...)"`
}

type listContactsByGroupArgs struct {
	Group      string `json:"group" jsonschema:"contact group resource name (contactGroups/...) or display name"`
	MaxResults int    `json:"max_results,omitempty" jsonschema:"maximum number of group members to return (1-100, default 50)"`
}

type emptyArgs struct{}

func emptyObjectSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"properties":           map[string]any{},
		"additionalProperties": false,
	}
}

func newServer(client *peopleClient) *sdk.Server {
	s := sdk.NewServer(&sdk.Implementation{Name: "nestor-google-contacts", Version: "1.0.0"}, nil)
	readOnly := &sdk.ToolAnnotations{ReadOnlyHint: true}

	sdk.AddTool(s, &sdk.Tool{
		Name:        "search_contacts",
		Description: "Searches Google Contacts by name, email, phone number, or keyword, returning phones, emails, addresses, organizations, birthdays, notes, labels, and custom fields.",
		Annotations: readOnly,
	}, func(ctx context.Context, req *sdk.CallToolRequest, in searchContactsArgs) (*sdk.CallToolResult, any, error) {
		tok, err := bearerToken(req)
		if err != nil {
			return failure(err), nil, nil
		}
		contacts, err := client.SearchContacts(ctx, tok, in.Query, in.MaxResults)
		if err != nil {
			return failure(err), nil, nil
		}
		return jsonText(contacts), nil, nil
	})

	sdk.AddTool(s, &sdk.Tool{
		Name:        "get_contact",
		Description: "Fetches full details for one Google contact by resource_name (people/...).",
		Annotations: readOnly,
	}, func(ctx context.Context, req *sdk.CallToolRequest, in getContactArgs) (*sdk.CallToolResult, any, error) {
		tok, err := bearerToken(req)
		if err != nil {
			return failure(err), nil, nil
		}
		contact, err := client.GetContact(ctx, tok, in.ResourceName)
		if err != nil {
			return failure(err), nil, nil
		}
		return jsonText(contact), nil, nil
	})

	sdk.AddTool(s, &sdk.Tool{
		Name:        "list_contact_groups",
		Description: "Lists the user's Google Contacts labels/groups with resource names and member counts.",
		InputSchema: emptyObjectSchema(),
		Annotations: readOnly,
	}, func(ctx context.Context, req *sdk.CallToolRequest, _ emptyArgs) (*sdk.CallToolResult, any, error) {
		tok, err := bearerToken(req)
		if err != nil {
			return failure(err), nil, nil
		}
		groups, err := client.ListContactGroups(ctx, tok)
		if err != nil {
			return failure(err), nil, nil
		}
		return jsonText(groups), nil, nil
	})

	sdk.AddTool(s, &sdk.Tool{
		Name:        "list_contacts_by_group",
		Description: "Lists normalized contacts belonging to a Google Contacts group specified by resource name (contactGroups/...) or display name.",
		Annotations: readOnly,
	}, func(ctx context.Context, req *sdk.CallToolRequest, in listContactsByGroupArgs) (*sdk.CallToolResult, any, error) {
		tok, err := bearerToken(req)
		if err != nil {
			return failure(err), nil, nil
		}
		resp, err := client.ListContactsByGroup(ctx, tok, in.Group, in.MaxResults)
		if err != nil {
			return failure(err), nil, nil
		}
		return jsonText(resp), nil, nil
	})

	sdk.AddTool(s, &sdk.Tool{
		Name:        "get_user_profile",
		Description: "Returns the authenticated user's own Google profile (name, emails, phones, organizations, birthdays).",
		InputSchema: emptyObjectSchema(),
		Annotations: readOnly,
	}, func(ctx context.Context, req *sdk.CallToolRequest, _ emptyArgs) (*sdk.CallToolResult, any, error) {
		tok, err := bearerToken(req)
		if err != nil {
			return failure(err), nil, nil
		}
		profile, err := client.GetUserProfile(ctx, tok)
		if err != nil {
			return failure(err), nil, nil
		}
		return jsonText(profile), nil, nil
	})

	return s
}

func newHTTPHandler(client *peopleClient) http.Handler {
	server := newServer(client)
	mux := http.NewServeMux()
	mux.Handle("/mcp", sdk.NewStreamableHTTPHandler(
		func(*http.Request) *sdk.Server { return server },
		nil,
	))
	return mux
}

func bearerToken(req *sdk.CallToolRequest) (string, error) {
	if req == nil || req.Extra == nil || req.Extra.Header == nil {
		return "", errors.New("missing Authorization Bearer header")
	}
	return extractBearerToken(req.Extra.Header.Get("Authorization"))
}

func jsonText(v any) *sdk.CallToolResult {
	b, err := json.Marshal(v)
	if err != nil {
		return failure(errors.New("failed to encode response"))
	}
	return &sdk.CallToolResult{
		Content: []sdk.Content{&sdk.TextContent{Text: string(b)}},
	}
}

func failure(err error) *sdk.CallToolResult {
	return &sdk.CallToolResult{
		IsError: true,
		Content: []sdk.Content{&sdk.TextContent{Text: err.Error()}},
	}
}

func main() {
	addr := flag.String("addr", ":8080", "address to serve streamable HTTP on, at /mcp")
	peopleBaseURL := flag.String("people-base-url", defaultPeopleBaseURL, "base URL for Google People API v1")
	flag.Parse()

	client := newPeopleClient(*peopleBaseURL, nil)
	srv := &http.Server{
		Addr:              *addr,
		Handler:           newHTTPHandler(client),
		ReadHeaderTimeout: 10 * time.Second,
	}

	slog.Info("mcp-google-contacts listening", "addr", *addr)
	if err := srv.ListenAndServe(); err != nil {
		slog.Error("mcp-google-contacts stopped", "error", err)
		os.Exit(1)
	}
}
