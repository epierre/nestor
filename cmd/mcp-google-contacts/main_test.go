package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type staticAuthTransport struct {
	auth string
	base http.RoundTripper
}

func (t staticAuthTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if t.auth != "" {
		r.Header.Set("Authorization", t.auth)
	} else {
		r.Header.Del("Authorization")
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(r)
}

func connectHTTPMCP(t *testing.T, endpoint, authHeader string) *sdk.ClientSession {
	t.Helper()
	transport := &sdk.StreamableClientTransport{
		Endpoint:             endpoint,
		DisableStandaloneSSE: true,
		HTTPClient: &http.Client{
			Transport: staticAuthTransport{auth: authHeader},
		},
	}
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "test-client", Version: "1.0.0"}, nil).Connect(context.Background(), transport, nil)
	if err != nil {
		t.Fatalf("Connect(%q): %v", endpoint, err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func callMCPTool(t *testing.T, cs *sdk.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool(%s): %v", name, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if txt, ok := c.(*sdk.TextContent); ok {
			b.WriteString(txt.Text)
		}
	}
	return b.String(), res.IsError
}

func TestMCPToolsSearchGetGroupsAndProfile(t *testing.T) {
	var (
		mu             sync.Mutex
		upstreamCalls  int
		groupBatchSeen []int
	)

	memberNames := make([]string, 55)
	for i := range memberNames {
		memberNames[i] = fmt.Sprintf("people/m%02d", i+1)
	}

	alicePerson := map[string]any{
		"resourceName":   "people/c1",
		"names":          []map[string]any{{"displayName": "Alice Example"}},
		"phoneNumbers":   []map[string]any{{"value": "+41 44 111 22 33", "canonicalForm": "+41441112233", "type": "mobile"}},
		"emailAddresses": []map[string]any{{"value": "alice@example.com", "type": "work"}},
		"addresses":      []map[string]any{{"formattedValue": "Bahnhofstrasse 1, Zurich"}},
		"organizations":  []map[string]any{{"name": "Acme", "title": "Engineer"}},
		"birthdays":      []map[string]any{{"date": map[string]any{"year": 1991, "month": 4, "day": 12}}},
		"biographies":    []map[string]any{{"value": "Conference speaker"}},
		"memberships": []map[string]any{
			{"contactGroupMembership": map[string]any{"contactGroupResourceName": "contactGroups/g_team"}},
		},
		"userDefined": []map[string]any{{"key": "Pronouns", "value": "she/her"}},
	}

	peopleTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		upstreamCalls++
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer test-token-user-a" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/people:searchContacts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{{"person": alicePerson}},
			})
		case "/people/c1":
			_ = json.NewEncoder(w).Encode(alicePerson)
		case "/contactGroups":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"contactGroups": []map[string]any{
					{"resourceName": "contactGroups/g_team", "name": "Team", "groupType": "USER_CONTACT_GROUP", "memberCount": 55},
				},
			})
		case "/contactGroups/g_team":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resourceName":        "contactGroups/g_team",
				"name":                "Team",
				"groupType":           "USER_CONTACT_GROUP",
				"memberCount":         55,
				"memberResourceNames": memberNames,
			})
		case "/people:batchGet":
			names := r.URL.Query()["resourceNames"]
			mu.Lock()
			groupBatchSeen = append(groupBatchSeen, len(names))
			mu.Unlock()
			items := make([]map[string]any, 0, len(names))
			for _, rn := range names {
				items = append(items, map[string]any{
					"httpStatusCode": 200,
					"person": map[string]any{
						"resourceName": rn,
						"names":        []map[string]any{{"displayName": "Person " + rn}},
						"memberships": []map[string]any{
							{"contactGroupMembership": map[string]any{"contactGroupResourceName": "contactGroups/g_team"}},
						},
					},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"responses": items})
		case "/people/me":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resourceName":   "people/me",
				"names":          []map[string]any{{"displayName": "Owner User"}},
				"emailAddresses": []map[string]any{{"value": "owner@example.com", "type": "work"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer peopleTS.Close()

	mcpTS := httptest.NewServer(newHTTPHandler(newPeopleClient(peopleTS.URL, nil)))
	defer mcpTS.Close()

	cs := connectHTTPMCP(t, mcpTS.URL+"/mcp", "Bearer test-token-user-a")

	// ListTools must serve static metadata with zero Google People API calls.
	toolsRes, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	mu.Lock()
	callsAfterList := upstreamCalls
	mu.Unlock()
	if callsAfterList != 0 {
		t.Fatalf("initialize + tools/list made %d Google API calls, want 0", callsAfterList)
	}

	var names []string
	schemas := make(map[string]map[string]any, len(toolsRes.Tools))
	for _, tool := range toolsRes.Tools {
		names = append(names, tool.Name)
		if tool.Description == "" {
			t.Errorf("tool %s has empty description", tool.Name)
		}
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("tool %s missing ReadOnlyHint=true", tool.Name)
		}
		if m, ok := tool.InputSchema.(map[string]any); ok {
			schemas[tool.Name] = m
		}
	}
	slices.Sort(names)
	wantNames := []string{
		"get_contact",
		"get_user_profile",
		"list_contact_groups",
		"list_contacts_by_group",
		"search_contacts",
	}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("tools = %v, want %v", names, wantNames)
	}
	for _, noArgTool := range []string{"list_contact_groups", "get_user_profile"} {
		ap, ok := schemas[noArgTool]["additionalProperties"].(bool)
		if !ok || ap {
			t.Errorf("%s schema additionalProperties = %v, want false", noArgTool, schemas[noArgTool]["additionalProperties"])
		}
	}

	if err := cs.Ping(context.Background(), nil); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	// 1. search_contacts
	raw, isErr := callMCPTool(t, cs, "search_contacts", map[string]any{"query": "Alice", "max_results": 5})
	if isErr {
		t.Fatalf("search_contacts unexpected error: %s", raw)
	}
	var searchOut []Contact
	if err := json.Unmarshal([]byte(raw), &searchOut); err != nil {
		t.Fatalf("unmarshal search_contacts: %v (%s)", err, raw)
	}
	if len(searchOut) != 1 || searchOut[0].ResourceName != "people/c1" ||
		len(searchOut[0].Phones) != 1 || searchOut[0].Phones[0].Canonical != "+41441112233" ||
		!slices.Equal(searchOut[0].Labels, []string{"Team"}) ||
		!slices.Equal(searchOut[0].Notes, []string{"Conference speaker"}) ||
		len(searchOut[0].CustomFields) != 1 || searchOut[0].CustomFields[0].Key != "Pronouns" {
		t.Fatalf("search_contacts output = %+v", searchOut)
	}

	// 2. get_contact
	raw, isErr = callMCPTool(t, cs, "get_contact", map[string]any{"resource_name": "people/c1"})
	if isErr {
		t.Fatalf("get_contact unexpected error: %s", raw)
	}
	var gotContact Contact
	if err := json.Unmarshal([]byte(raw), &gotContact); err != nil {
		t.Fatalf("unmarshal get_contact: %v", err)
	}
	if gotContact.ResourceName != "people/c1" || !slices.Equal(gotContact.Addresses, []string{"Bahnhofstrasse 1, Zurich"}) {
		t.Fatalf("get_contact output = %+v", gotContact)
	}

	// 3. list_contact_groups
	raw, isErr = callMCPTool(t, cs, "list_contact_groups", map[string]any{})
	if isErr {
		t.Fatalf("list_contact_groups unexpected error: %s", raw)
	}
	var groupsOut ListContactGroupsResponse
	if err := json.Unmarshal([]byte(raw), &groupsOut); err != nil {
		t.Fatalf("unmarshal list_contact_groups: %v", err)
	}
	if len(groupsOut.Groups) != 1 || groupsOut.Groups[0].Name != "Team" {
		t.Fatalf("list_contact_groups output = %+v", groupsOut)
	}

	// 4. list_contacts_by_group (>50 members -> chunked batchGet)
	raw, isErr = callMCPTool(t, cs, "list_contacts_by_group", map[string]any{"group": "team", "max_results": 60})
	if isErr {
		t.Fatalf("list_contacts_by_group unexpected error: %s", raw)
	}
	var byGroupOut ContactsByGroupResponse
	if err := json.Unmarshal([]byte(raw), &byGroupOut); err != nil {
		t.Fatalf("unmarshal list_contacts_by_group: %v", err)
	}
	if byGroupOut.Group.ResourceName != "contactGroups/g_team" || len(byGroupOut.Contacts) != 55 {
		t.Fatalf("list_contacts_by_group output = group:%+v count:%d", byGroupOut.Group, len(byGroupOut.Contacts))
	}
	mu.Lock()
	if !reflect.DeepEqual(groupBatchSeen, []int{50, 5}) {
		t.Errorf("batchGet chunk sizes = %v, want [50 5]", groupBatchSeen)
	}
	mu.Unlock()

	// 5. get_user_profile
	raw, isErr = callMCPTool(t, cs, "get_user_profile", map[string]any{})
	if isErr {
		t.Fatalf("get_user_profile unexpected error: %s", raw)
	}
	var profileOut UserProfile
	if err := json.Unmarshal([]byte(raw), &profileOut); err != nil {
		t.Fatalf("unmarshal get_user_profile: %v", err)
	}
	if profileOut.ResourceName != "people/me" || !slices.Equal(profileOut.Names, []string{"Owner User"}) {
		t.Fatalf("get_user_profile output = %+v", profileOut)
	}
}

func TestMCPPerRequestBearerIsolationAndRejection(t *testing.T) {
	const (
		tokenA          = "token-user-a-sentinel"
		tokenB          = "token-user-b-sentinel"
		upstreamLeakMsg = "raw-google-internal-error-body"
	)

	var (
		mu          sync.Mutex
		callsByAuth = map[string]int{}
	)

	peopleTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		callsByAuth[auth]++
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch auth {
		case "Bearer " + tokenA:
			switch r.URL.Path {
			case "/people:searchContacts":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"results": []map[string]any{{"person": map[string]any{
						"resourceName": "people/a1",
						"names":        []map[string]any{{"displayName": "Alice-for-A"}},
					}}},
				})
			case "/people/err403":
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprintf(w, `{"error":{"status":"PERMISSION_DENIED","message":"%s"}}`, upstreamLeakMsg)
			case "/people/err500":
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = fmt.Fprint(w, upstreamLeakMsg+" "+tokenA)
			default:
				http.NotFound(w, r)
			}
		case "Bearer " + tokenB:
			switch r.URL.Path {
			case "/people:searchContacts":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"results": []map[string]any{{"person": map[string]any{
						"resourceName": "people/b1",
						"names":        []map[string]any{{"displayName": "Bob-for-B"}},
					}}},
				})
			default:
				http.NotFound(w, r)
			}
		default:
			http.Error(w, "unexpected auth", http.StatusUnauthorized)
		}
	}))
	defer peopleTS.Close()

	mcpTS := httptest.NewServer(newHTTPHandler(newPeopleClient(peopleTS.URL, nil)))
	defer mcpTS.Close()

	csA := connectHTTPMCP(t, mcpTS.URL+"/mcp", "Bearer "+tokenA)
	csB := connectHTTPMCP(t, mcpTS.URL+"/mcp", "Bearer "+tokenB)
	csNoAuth := connectHTTPMCP(t, mcpTS.URL+"/mcp", "")
	csBasicAuth := connectHTTPMCP(t, mcpTS.URL+"/mcp", "Basic dGVzdA==")
	csEmptyBearer := connectHTTPMCP(t, mcpTS.URL+"/mcp", "Bearer   ")

	// Interleaved calls A -> B -> A must use each caller's own Bearer token with zero caching.
	raw, isErr := callMCPTool(t, csA, "search_contacts", map[string]any{"query": "test"})
	if isErr || !strings.Contains(raw, "Alice-for-A") || strings.Contains(raw, "Bob-for-B") {
		t.Fatalf("call A1: isErr=%v raw=%s", isErr, raw)
	}
	raw, isErr = callMCPTool(t, csB, "search_contacts", map[string]any{"query": "test"})
	if isErr || !strings.Contains(raw, "Bob-for-B") || strings.Contains(raw, "Alice-for-A") {
		t.Fatalf("call B1: isErr=%v raw=%s", isErr, raw)
	}
	raw, isErr = callMCPTool(t, csA, "search_contacts", map[string]any{"query": "test"})
	if isErr || !strings.Contains(raw, "Alice-for-A") || strings.Contains(raw, "Bob-for-B") {
		t.Fatalf("call A2: isErr=%v raw=%s", isErr, raw)
	}

	mu.Lock()
	if callsByAuth["Bearer "+tokenA] != 2 || callsByAuth["Bearer "+tokenB] != 1 {
		t.Fatalf("callsByAuth = %v, want A=2 B=1", callsByAuth)
	}
	totalBeforeRejections := len(callsByAuth)
	aBefore := callsByAuth["Bearer "+tokenA]
	bBefore := callsByAuth["Bearer "+tokenB]
	mu.Unlock()

	// Missing or malformed Authorization headers must return tool errors without calling Google.
	for _, tc := range []struct {
		name string
		cs   *sdk.ClientSession
	}{
		{"missing auth", csNoAuth},
		{"basic auth", csBasicAuth},
		{"empty bearer", csEmptyBearer},
	} {
		msg, isErr := callMCPTool(t, tc.cs, "get_user_profile", map[string]any{})
		if !isErr {
			t.Errorf("%s: expected tool error, got success %q", tc.name, msg)
		}
	}

	// Path traversal / invalid resource names must return tool errors without calling Google.
	if msg, isErr := callMCPTool(t, csA, "get_contact", map[string]any{"resource_name": "people/../me"}); !isErr {
		t.Errorf("people/../me expected error, got %q", msg)
	}
	if msg, isErr := callMCPTool(t, csA, "list_contacts_by_group", map[string]any{"group": "contactGroups/foo?bar"}); !isErr {
		t.Errorf("contactGroups/foo?bar expected error, got %q", msg)
	}

	mu.Lock()
	if len(callsByAuth) != totalBeforeRejections ||
		callsByAuth["Bearer "+tokenA] != aBefore ||
		callsByAuth["Bearer "+tokenB] != bBefore {
		t.Fatalf("rejected calls hit upstream Google: %v", callsByAuth)
	}
	mu.Unlock()

	// Upstream 403 and 500 errors must be sanitized without leaking tokens or raw upstream body.
	msg403, isErr := callMCPTool(t, csA, "get_contact", map[string]any{"resource_name": "people/err403"})
	if !isErr {
		t.Fatalf("err403 expected tool error, got %q", msg403)
	}
	if !strings.Contains(msg403, "403") || !strings.Contains(msg403, "PERMISSION_DENIED") {
		t.Errorf("err403 msg = %q, want 403 and PERMISSION_DENIED", msg403)
	}
	if strings.Contains(msg403, tokenA) || strings.Contains(msg403, tokenB) || strings.Contains(msg403, upstreamLeakMsg) {
		t.Errorf("err403 msg leaked secret/body: %q", msg403)
	}

	msg500, isErr := callMCPTool(t, csA, "get_contact", map[string]any{"resource_name": "people/err500"})
	if !isErr {
		t.Fatalf("err500 expected tool error, got %q", msg500)
	}
	if !strings.Contains(msg500, "500") {
		t.Errorf("err500 msg = %q, want 500", msg500)
	}
	if strings.Contains(msg500, tokenA) || strings.Contains(msg500, tokenB) || strings.Contains(msg500, upstreamLeakMsg) {
		t.Errorf("err500 msg leaked secret/body: %q", msg500)
	}
}
