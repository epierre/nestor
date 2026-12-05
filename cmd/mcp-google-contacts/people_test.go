package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestPeopleClientSearchAndGetContact(t *testing.T) {
	const wantFields = "names,nicknames,phoneNumbers,emailAddresses,addresses,organizations,birthdays,biographies,memberships,userDefined"
	const wantProfileFields = "names,emailAddresses,phoneNumbers,organizations,birthdays"

	var (
		mu              sync.Mutex
		failGroups      bool
		gotQueries      []string
		gotPageSizes    []string
		gotSearchMasks  []string
		gotGetFields    []string
		gotProfileField []string
	)

	personPayload := map[string]any{
		"resourceName": "people/c123",
		"names": []map[string]any{
			{"displayName": "Alice Example"},
		},
		"nicknames": []map[string]any{
			{"value": "Ali"},
		},
		"phoneNumbers": []map[string]any{
			{"value": "+41 44 123 45 67", "canonicalForm": "+41441234567", "type": "mobile"},
		},
		"emailAddresses": []map[string]any{
			{"value": "alice@example.com", "type": "work"},
		},
		"addresses": []map[string]any{
			{"formattedValue": "Bahnhofstrasse 1, 8001 Zurich, Switzerland"},
		},
		"organizations": []map[string]any{
			{"name": "Acme AG", "title": "Staff Engineer"},
		},
		"birthdays": []map[string]any{
			{"date": map[string]any{"year": 1990, "month": 5, "day": 14}},
			{"date": map[string]any{"month": 11, "day": 3}},
			{"text": "Early November"},
		},
		"biographies": []map[string]any{
			{"value": "Met at GoLab"},
		},
		"memberships": []map[string]any{
			{"contactGroupMembership": map[string]any{"contactGroupResourceName": "contactGroups/myContacts"}},
			{"contactGroupMembership": map[string]any{"contactGroupResourceName": "contactGroups/g_friends"}},
		},
		"userDefined": []map[string]any{
			{"key": "Diet", "value": "Vegetarian"},
		},
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-search" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/people:searchContacts":
			gotQueries = append(gotQueries, r.URL.Query().Get("query"))
			gotPageSizes = append(gotPageSizes, r.URL.Query().Get("pageSize"))
			gotSearchMasks = append(gotSearchMasks, r.URL.Query().Get("readMask"))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"person": personPayload},
				},
			})
		case "/people/c123":
			gotGetFields = append(gotGetFields, r.URL.Query().Get("personFields"))
			_ = json.NewEncoder(w).Encode(personPayload)
		case "/contactGroups":
			if failGroups {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"status":"INTERNAL"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"contactGroups": []map[string]any{
					{"resourceName": "contactGroups/myContacts", "name": "My Contacts", "groupType": "SYSTEM_CONTACT_GROUP", "memberCount": 12},
					{"resourceName": "contactGroups/g_friends", "name": "Friends", "groupType": "USER_CONTACT_GROUP", "memberCount": 3},
				},
			})
		case "/people/me":
			gotProfileField = append(gotProfileField, r.URL.Query().Get("personFields"))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resourceName":   "people/me",
				"names":          []map[string]any{{"displayName": "Owner Name"}},
				"emailAddresses": []map[string]any{{"value": "owner@example.com", "type": "home"}},
				"phoneNumbers":   []map[string]any{{"value": "+41 79 000 00 00", "canonicalForm": "+41790000000", "type": "mobile"}},
				"organizations":  []map[string]any{{"name": "Self", "title": "Founder"}},
				"birthdays":      []map[string]any{{"date": map[string]any{"year": 1985, "month": 1, "day": 9}}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	client := newPeopleClient(ts.URL, nil)
	ctx := context.Background()

	wantContact := Contact{
		ResourceName: "people/c123",
		Names:        []string{"Alice Example"},
		Nicknames:    []string{"Ali"},
		Phones:       []Phone{{Value: "+41 44 123 45 67", Canonical: "+41441234567", Type: "mobile"}},
		Emails:       []Email{{Value: "alice@example.com", Type: "work"}},
		Addresses:    []string{"Bahnhofstrasse 1, 8001 Zurich, Switzerland"},
		Organizations: []Organization{
			{Name: "Acme AG", Title: "Staff Engineer"},
		},
		Birthdays:    []string{"1990-05-14", "--11-03", "Early November"},
		Notes:        []string{"Met at GoLab"},
		Labels:       []string{"My Contacts", "Friends"},
		CustomFields: []CustomField{{Key: "Diet", Value: "Vegetarian"}},
	}

	contacts, err := client.SearchContacts(ctx, "tok-search", "Alice", 0)
	if err != nil {
		t.Fatalf("SearchContacts: %v", err)
	}
	if len(contacts) != 1 || !reflect.DeepEqual(contacts[0], wantContact) {
		t.Fatalf("SearchContacts = %+v, want [%+v]", contacts, wantContact)
	}

	got, err := client.GetContact(ctx, "tok-search", "people/c123")
	if err != nil {
		t.Fatalf("GetContact: %v", err)
	}
	if !reflect.DeepEqual(got, wantContact) {
		t.Fatalf("GetContact = %+v, want %+v", got, wantContact)
	}

	// Best-effort fallback when /contactGroups fails.
	mu.Lock()
	failGroups = true
	mu.Unlock()
	fallback, err := client.GetContact(ctx, "tok-search", "people/c123")
	if err != nil {
		t.Fatalf("GetContact fallback: %v", err)
	}
	wantLabels := []string{"contactGroups/myContacts", "contactGroups/g_friends"}
	if !reflect.DeepEqual(fallback.Labels, wantLabels) {
		t.Errorf("fallback labels = %v, want %v", fallback.Labels, wantLabels)
	}

	profile, err := client.GetUserProfile(ctx, "tok-search")
	if err != nil {
		t.Fatalf("GetUserProfile: %v", err)
	}
	wantProfile := UserProfile{
		ResourceName:  "people/me",
		Names:         []string{"Owner Name"},
		Emails:        []Email{{Value: "owner@example.com", Type: "home"}},
		Phones:        []Phone{{Value: "+41 79 000 00 00", Canonical: "+41790000000", Type: "mobile"}},
		Organizations: []Organization{{Name: "Self", Title: "Founder"}},
		Birthdays:     []string{"1985-01-09"},
	}
	if !reflect.DeepEqual(profile, wantProfile) {
		t.Fatalf("GetUserProfile = %+v, want %+v", profile, wantProfile)
	}

	// Verify omitempty removes empty optional slices from marshaled JSON.
	minimalBytes, err := json.Marshal(Contact{ResourceName: "people/c999"})
	if err != nil {
		t.Fatalf("marshal minimal contact: %v", err)
	}
	if string(minimalBytes) != `{"resource_name":"people/c999"}` {
		t.Errorf("minimal contact JSON = %s, want only resource_name", minimalBytes)
	}

	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(gotQueries, []string{"Alice"}) {
		t.Errorf("search queries = %v, want [Alice]", gotQueries)
	}
	if !reflect.DeepEqual(gotPageSizes, []string{"10"}) {
		t.Errorf("search pageSizes = %v, want [10]", gotPageSizes)
	}
	if !reflect.DeepEqual(gotSearchMasks, []string{wantFields}) {
		t.Errorf("search readMask = %v, want [%s]", gotSearchMasks, wantFields)
	}
	if len(gotGetFields) != 2 || gotGetFields[0] != wantFields || gotGetFields[1] != wantFields {
		t.Errorf("get personFields = %v, want [%s %s]", gotGetFields, wantFields, wantFields)
	}
	if !reflect.DeepEqual(gotProfileField, []string{wantProfileFields}) {
		t.Errorf("profile personFields = %v, want [%s]", gotProfileField, wantProfileFields)
	}

	// Query and max_results validation must reject before hitting Google.
	hitsBefore := len(gotQueries)
	for _, tc := range []struct {
		query string
		max   int
	}{
		{"   ", 10},
		{strings.Repeat("a", 201), 10},
		{"Alice", -1},
		{"Alice", 31},
	} {
		if _, err := client.SearchContacts(ctx, "tok-search", tc.query, tc.max); err == nil {
			t.Errorf("SearchContacts(%q, %d) = nil error, want validation error", tc.query, tc.max)
		}
	}
	if len(gotQueries) != hitsBefore {
		t.Errorf("validation failures sent upstream requests: before=%d after=%d", hitsBefore, len(gotQueries))
	}
}

func TestPeopleClientGroupsAndChunkedBatchGet(t *testing.T) {
	var (
		mu             sync.Mutex
		groupPageCalls int
		batchSizes     []int
		gotMaxMembers  string
	)

	memberNames := make([]string, 65)
	for i := range memberNames {
		memberNames[i] = fmt.Sprintf("people/c%03d", i+1)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-groups" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/contactGroups":
			groupPageCalls++
			if r.URL.Query().Get("pageSize") != "200" {
				t.Errorf("pageSize = %q, want 200", r.URL.Query().Get("pageSize"))
			}
			switch r.URL.Query().Get("pageToken") {
			case "":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"contactGroups": []map[string]any{
						{"resourceName": "contactGroups/g_family", "name": "Family", "groupType": "USER_CONTACT_GROUP", "memberCount": 65},
						{"resourceName": "contactGroups/g_empty", "name": "Empty", "groupType": "USER_CONTACT_GROUP", "memberCount": 0},
					},
					"nextPageToken": "p2",
				})
			case "p2":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"contactGroups": []map[string]any{
						{"resourceName": "contactGroups/g_dup1", "name": "Dup", "groupType": "USER_CONTACT_GROUP", "memberCount": 1},
						{"resourceName": "contactGroups/g_dup2", "name": "dup", "groupType": "USER_CONTACT_GROUP", "memberCount": 2},
					},
					"nextPageToken": "p3",
				})
			default:
				// Simulate >5 pages available to verify maxGroupPages cap.
				pageNum := groupPageCalls
				_ = json.NewEncoder(w).Encode(map[string]any{
					"contactGroups": []map[string]any{
						{"resourceName": fmt.Sprintf("contactGroups/g_p%d", pageNum), "name": fmt.Sprintf("Page %d", pageNum), "groupType": "USER_CONTACT_GROUP", "memberCount": 1},
					},
					"nextPageToken": fmt.Sprintf("p%d", pageNum+1),
				})
			}

		case "/contactGroups/g_family":
			gotMaxMembers = r.URL.Query().Get("maxMembers")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resourceName":        "contactGroups/g_family",
				"name":                "Family",
				"groupType":           "USER_CONTACT_GROUP",
				"memberCount":         65,
				"memberResourceNames": memberNames,
			})

		case "/contactGroups/g_empty":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resourceName": "contactGroups/g_empty",
				"name":         "Empty",
				"groupType":    "USER_CONTACT_GROUP",
				"memberCount":  0,
			})

		case "/people:batchGet":
			names := r.URL.Query()["resourceNames"]
			batchSizes = append(batchSizes, len(names))
			responses := make([]map[string]any, 0, len(names))
			for _, rn := range names {
				responses = append(responses, map[string]any{
					"httpStatusCode": 200,
					"person": map[string]any{
						"resourceName": rn,
						"names":        []map[string]any{{"displayName": "Member " + rn}},
						"memberships": []map[string]any{
							{"contactGroupMembership": map[string]any{"contactGroupResourceName": "contactGroups/g_family"}},
						},
					},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"responses": responses})

		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	client := newPeopleClient(ts.URL, nil)
	ctx := context.Background()

	// ListContactGroups follows pagination and caps at 5 pages.
	groupsResp, err := client.ListContactGroups(ctx, "tok-groups")
	if err != nil {
		t.Fatalf("ListContactGroups: %v", err)
	}
	if len(groupsResp.Groups) != 7 {
		t.Fatalf("ListContactGroups count = %d, want 7 across 5 pages", len(groupsResp.Groups))
	}
	mu.Lock()
	if groupPageCalls != 5 {
		t.Errorf("groupPageCalls = %d, want 5 page cap", groupPageCalls)
	}
	mu.Unlock()

	// Case-insensitive display name resolution with >50 members triggers chunked batchGet.
	byName, err := client.ListContactsByGroup(ctx, "tok-groups", "family", 100)
	if err != nil {
		t.Fatalf("ListContactsByGroup(family): %v", err)
	}
	if byName.Group.ResourceName != "contactGroups/g_family" || byName.Group.Name != "Family" || byName.Group.MemberCount != 65 {
		t.Errorf("group = %+v", byName.Group)
	}
	if len(byName.Contacts) != 65 {
		t.Fatalf("contacts count = %d, want 65", len(byName.Contacts))
	}
	if !reflect.DeepEqual(byName.Contacts[0].Labels, []string{"Family"}) {
		t.Errorf("first contact labels = %v, want [Family]", byName.Contacts[0].Labels)
	}
	mu.Lock()
	if gotMaxMembers != "100" {
		t.Errorf("maxMembers = %q, want 100", gotMaxMembers)
	}
	if !reflect.DeepEqual(batchSizes, []int{50, 15}) {
		t.Errorf("batchGet chunk sizes = %v, want [50 15]", batchSizes)
	}
	batchSizes = nil
	mu.Unlock()

	// Direct resource name lookup on an empty group performs 0 batchGet calls and returns empty slice.
	emptyResp, err := client.ListContactsByGroup(ctx, "tok-groups", "contactGroups/g_empty", 0)
	if err != nil {
		t.Fatalf("ListContactsByGroup(empty): %v", err)
	}
	if emptyResp.Contacts == nil || len(emptyResp.Contacts) != 0 {
		t.Errorf("empty contacts = %#v, want non-nil empty slice", emptyResp.Contacts)
	}
	mu.Lock()
	if len(batchSizes) != 0 {
		t.Errorf("empty group made %d batchGet calls, want 0", len(batchSizes))
	}
	mu.Unlock()

	// Unknown and ambiguous display names return clear errors.
	if _, err := client.ListContactsByGroup(ctx, "tok-groups", "Nonexistent", 10); err == nil {
		t.Error("expected error for unknown group name")
	}
	if _, err := client.ListContactsByGroup(ctx, "tok-groups", "dup", 10); err == nil {
		t.Error("expected error for ambiguous group name")
	}
}

func TestPeopleClientResourceValidationAndErrorSanitization(t *testing.T) {
	const (
		bearerToken     = "ya29.super-secret-bearer-token"
		upstreamSecret  = "raw-upstream-secret-body"
		upstreamMessage = "secret-upstream-detail"
	)

	var (
		mu       sync.Mutex
		requests int
		nextCode int
		nextBody string
	)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		code := nextCode
		body := nextBody
		mu.Unlock()
		if code == 0 {
			code = http.StatusOK
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()

	client := newPeopleClient(ts.URL, nil)
	ctx := context.Background()

	invalidPeople := []string{
		"",
		"people/",
		"people/.",
		"people/..",
		"people/../me",
		"people/c1?x=1",
		"people/c1#f",
		"people/c1%2Fme",
		"people/c1/sub",
		"contactGroups/123",
	}
	for _, rn := range invalidPeople {
		if _, err := client.GetContact(ctx, bearerToken, rn); err == nil {
			t.Errorf("GetContact(%q) = nil error, want error", rn)
		}
	}

	invalidGroups := []string{
		"",
		"   ",
		strings.Repeat("g", 201),
		"contactGroups/",
		"contactGroups/.",
		"contactGroups/..",
		"contactGroups/../me",
		"contactGroups/foo?bar",
		"contactGroups/foo#bar",
		"contactGroups/foo%2Fbar",
		"contactGroups/a/b",
		"../me",
	}
	for _, g := range invalidGroups {
		if _, err := client.ListContactsByGroup(ctx, bearerToken, g, 10); err == nil {
			t.Errorf("ListContactsByGroup(%q) = nil error, want error", g)
		}
	}

	// Invalid tokens must fail before any upstream call.
	for _, tok := range []string{"", "   ", "bad token", "bad\ntoken"} {
		if _, err := client.GetUserProfile(ctx, tok); err == nil {
			t.Errorf("GetUserProfile(%q) = nil error, want error", tok)
		}
	}

	mu.Lock()
	if requests != 0 {
		t.Fatalf("validation failures sent %d HTTP requests, want 0", requests)
	}
	mu.Unlock()

	// Structured Google JSON error (403 PERMISSION_DENIED): keeps status + code, strips body/token.
	mu.Lock()
	nextCode = http.StatusForbidden
	nextBody = fmt.Sprintf(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"%s"}}`, upstreamMessage)
	mu.Unlock()

	_, err := client.GetContact(ctx, bearerToken, "people/c123")
	if err == nil {
		t.Fatal("expected 403 error, got nil")
	}
	if !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "PERMISSION_DENIED") {
		t.Errorf("403 error = %q, want status 403 and PERMISSION_DENIED", err)
	}
	if strings.Contains(err.Error(), bearerToken) || strings.Contains(err.Error(), upstreamMessage) {
		t.Errorf("403 error leaked secret/body: %q", err)
	}

	// Plain-text 500 error: keeps status, strips raw body and token.
	mu.Lock()
	nextCode = http.StatusInternalServerError
	nextBody = upstreamSecret + " " + bearerToken
	mu.Unlock()

	_, err = client.SearchContacts(ctx, bearerToken, "Alice", 5)
	if err == nil {
		t.Fatal("expected 500 error, got nil")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("500 error = %q, want status 500", err)
	}
	if strings.Contains(err.Error(), bearerToken) || strings.Contains(err.Error(), upstreamSecret) {
		t.Errorf("500 error leaked secret/body: %q", err)
	}

	// Oversized 2xx response (>2 MiB) is rejected.
	mu.Lock()
	nextCode = http.StatusOK
	nextBody = strings.Repeat("a", maxResponseBytes+10)
	mu.Unlock()

	if _, err := client.GetUserProfile(ctx, bearerToken); err == nil {
		t.Fatal("expected oversized response error, got nil")
	}
}
