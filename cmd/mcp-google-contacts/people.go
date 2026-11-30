package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	defaultPeopleBaseURL    = "https://people.googleapis.com/v1"
	defaultHTTPTimeout      = 12 * time.Second
	maxResponseBytes        = 2 << 20 // 2 MiB
	maxQueryRunes           = 200
	defaultSearchMaxResults = 10
	maxSearchMaxResults     = 30
	defaultGroupMaxResults  = 50
	maxGroupMaxResults      = 100
	contactGroupPageSize    = 200
	maxGroupPages           = 5
	batchGetChunkSize       = 50

	contactPersonFields = "names,nicknames,phoneNumbers,emailAddresses,addresses,organizations,birthdays,biographies,memberships,userDefined"
	profilePersonFields = "names,emailAddresses,phoneNumbers,organizations,birthdays"
)

var (
	personResourceRe       = regexp.MustCompile(`^people/[A-Za-z0-9._-]+$`)
	contactGroupResourceRe = regexp.MustCompile(`^contactGroups/[A-Za-z0-9._-]+$`)
	googleStatusRe         = regexp.MustCompile(`^[A-Z0-9_]{1,64}$`)
)

// Contact is a normalized read-only Google contact record.
type Contact struct {
	ResourceName  string         `json:"resource_name"`
	Names         []string       `json:"names,omitempty"`
	Nicknames     []string       `json:"nicknames,omitempty"`
	Phones        []Phone        `json:"phones,omitempty"`
	Emails        []Email        `json:"emails,omitempty"`
	Addresses     []string       `json:"addresses,omitempty"`
	Organizations []Organization `json:"organizations,omitempty"`
	Birthdays     []string       `json:"birthdays,omitempty"`
	Notes         []string       `json:"notes,omitempty"`
	Labels        []string       `json:"labels,omitempty"`
	CustomFields  []CustomField  `json:"custom_fields,omitempty"`
}

// Phone is a normalized phone number entry.
type Phone struct {
	Value     string `json:"value"`
	Canonical string `json:"canonical,omitempty"`
	Type      string `json:"type,omitempty"`
}

// Email is a normalized email address entry.
type Email struct {
	Value string `json:"value"`
	Type  string `json:"type,omitempty"`
}

// Organization is a normalized organization affiliation.
type Organization struct {
	Name  string `json:"name,omitempty"`
	Title string `json:"title,omitempty"`
}

// CustomField is a normalized user-defined key/value entry.
type CustomField struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// ContactGroup is a normalized Google Contacts label/group.
type ContactGroup struct {
	ResourceName string `json:"resource_name"`
	Name         string `json:"name,omitempty"`
	GroupType    string `json:"group_type,omitempty"`
	MemberCount  int    `json:"member_count"`
}

// ListContactGroupsResponse is the JSON output of list_contact_groups.
type ListContactGroupsResponse struct {
	Groups []ContactGroup `json:"groups"`
}

// ContactsByGroupResponse is the JSON output of list_contacts_by_group.
type ContactsByGroupResponse struct {
	Group    ContactGroup `json:"group"`
	Contacts []Contact    `json:"contacts"`
}

// UserProfile is the normalized profile output of get_user_profile.
type UserProfile struct {
	ResourceName  string         `json:"resource_name"`
	Names         []string       `json:"names,omitempty"`
	Emails        []Email        `json:"emails,omitempty"`
	Phones        []Phone        `json:"phones,omitempty"`
	Organizations []Organization `json:"organizations,omitempty"`
	Birthdays     []string       `json:"birthdays,omitempty"`
}

type peopleClient struct {
	baseURL string
	http    *http.Client
}

func newPeopleClient(baseURL string, hc *http.Client) *peopleClient {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = defaultPeopleBaseURL
	}
	if hc == nil {
		hc = &http.Client{Timeout: defaultHTTPTimeout}
	}
	return &peopleClient{baseURL: base, http: hc}
}

func validateBearerToken(token string) error {
	if token == "" || strings.TrimSpace(token) != token || strings.ContainsAny(token, " \t\r\n") {
		return errors.New("missing or invalid bearer token")
	}
	return nil
}

func extractBearerToken(authHeader string) (string, error) {
	scheme, rest, ok := strings.Cut(strings.TrimSpace(authHeader), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", errors.New("missing or invalid Authorization Bearer header")
	}
	token := strings.TrimSpace(rest)
	if err := validateBearerToken(token); err != nil {
		return "", errors.New("missing or invalid Authorization Bearer header")
	}
	return token, nil
}

func validatePersonResourceName(name string) error {
	if !personResourceRe.MatchString(name) {
		return fmt.Errorf("invalid person resource_name %q", name)
	}
	id := strings.TrimPrefix(name, "people/")
	if id == "." || id == ".." {
		return fmt.Errorf("invalid person resource_name %q", name)
	}
	return nil
}

func validateContactGroupResourceName(name string) error {
	if !contactGroupResourceRe.MatchString(name) {
		return fmt.Errorf("invalid contact group resource_name %q", name)
	}
	id := strings.TrimPrefix(name, "contactGroups/")
	if id == "." || id == ".." {
		return fmt.Errorf("invalid contact group resource_name %q", name)
	}
	return nil
}

func validateQuery(q string) (string, error) {
	trimmed := strings.TrimSpace(q)
	if trimmed == "" {
		return "", errors.New("query must not be empty")
	}
	if utf8.RuneCountInString(trimmed) > maxQueryRunes {
		return "", fmt.Errorf("query exceeds %d characters", maxQueryRunes)
	}
	return trimmed, nil
}

func validateRange(val, defaultVal, maxVal int, field string) (int, error) {
	if val == 0 {
		return defaultVal, nil
	}
	if val < 1 || val > maxVal {
		return 0, fmt.Errorf("%s must be between 1 and %d", field, maxVal)
	}
	return val, nil
}

func (c *peopleClient) SearchContacts(ctx context.Context, token, query string, maxResults int) ([]Contact, error) {
	if err := validateBearerToken(token); err != nil {
		return nil, err
	}
	q, err := validateQuery(query)
	if err != nil {
		return nil, err
	}
	limit, err := validateRange(maxResults, defaultSearchMaxResults, maxSearchMaxResults, "max_results")
	if err != nil {
		return nil, err
	}

	params := url.Values{}
	params.Set("query", q)
	params.Set("pageSize", strconv.Itoa(limit))
	params.Set("readMask", contactPersonFields)

	var raw struct {
		Results []struct {
			Person rawPerson `json:"person"`
		} `json:"results"`
	}
	if err := c.doJSON(ctx, token, "/people:searchContacts", params, &raw); err != nil {
		return nil, err
	}

	persons := make([]rawPerson, 0, len(raw.Results))
	for _, r := range raw.Results {
		if r.Person.ResourceName != "" || len(r.Person.Names) > 0 || len(r.Person.EmailAddresses) > 0 || len(r.Person.PhoneNumbers) > 0 {
			persons = append(persons, r.Person)
		}
	}

	var groupNames map[string]string
	if hasAnyMembership(persons) {
		groupNames = c.fetchGroupNamesBestEffort(ctx, token)
	}

	contacts := make([]Contact, 0, len(persons))
	for _, p := range persons {
		contacts = append(contacts, normalizeContact(p, groupNames))
	}
	return contacts, nil
}

func (c *peopleClient) GetContact(ctx context.Context, token, resourceName string) (Contact, error) {
	if err := validateBearerToken(token); err != nil {
		return Contact{}, err
	}
	if err := validatePersonResourceName(resourceName); err != nil {
		return Contact{}, err
	}

	params := url.Values{}
	params.Set("personFields", contactPersonFields)

	var person rawPerson
	if err := c.doJSON(ctx, token, "/"+resourceName, params, &person); err != nil {
		return Contact{}, err
	}

	var groupNames map[string]string
	if len(person.Memberships) > 0 {
		groupNames = c.fetchGroupNamesBestEffort(ctx, token)
	}
	return normalizeContact(person, groupNames), nil
}

func (c *peopleClient) ListContactGroups(ctx context.Context, token string) (ListContactGroupsResponse, error) {
	if err := validateBearerToken(token); err != nil {
		return ListContactGroupsResponse{}, err
	}

	groups := []ContactGroup{}
	pageToken := ""
	for page := 0; page < maxGroupPages; page++ {
		params := url.Values{}
		params.Set("pageSize", strconv.Itoa(contactGroupPageSize))
		params.Set("groupFields", "name,groupType,memberCount")
		if pageToken != "" {
			params.Set("pageToken", pageToken)
		}

		var raw struct {
			ContactGroups []rawContactGroup `json:"contactGroups"`
			NextPageToken string            `json:"nextPageToken"`
		}
		if err := c.doJSON(ctx, token, "/contactGroups", params, &raw); err != nil {
			return ListContactGroupsResponse{}, err
		}
		for _, g := range raw.ContactGroups {
			groups = append(groups, ContactGroup{
				ResourceName: g.ResourceName,
				Name:         g.Name,
				GroupType:    g.GroupType,
				MemberCount:  g.MemberCount,
			})
		}
		if raw.NextPageToken == "" {
			break
		}
		pageToken = raw.NextPageToken
	}

	return ListContactGroupsResponse{Groups: groups}, nil
}

func (c *peopleClient) ListContactsByGroup(ctx context.Context, token, group string, maxResults int) (ContactsByGroupResponse, error) {
	if err := validateBearerToken(token); err != nil {
		return ContactsByGroupResponse{}, err
	}
	groupQuery, err := validateQuery(group)
	if err != nil {
		return ContactsByGroupResponse{}, errors.New("group must be a non-empty string up to 200 characters")
	}
	if groupQuery == "." || groupQuery == ".." || strings.Contains(groupQuery, "../") || strings.Contains(groupQuery, "/..") {
		return ContactsByGroupResponse{}, fmt.Errorf("invalid group %q", group)
	}
	limit, err := validateRange(maxResults, defaultGroupMaxResults, maxGroupMaxResults, "max_results")
	if err != nil {
		return ContactsByGroupResponse{}, err
	}

	var (
		groupResourceName string
		groupNames        map[string]string
	)
	if strings.HasPrefix(groupQuery, "contactGroups/") {
		if err := validateContactGroupResourceName(groupQuery); err != nil {
			return ContactsByGroupResponse{}, err
		}
		groupResourceName = groupQuery
	} else {
		listed, err := c.ListContactGroups(ctx, token)
		if err != nil {
			return ContactsByGroupResponse{}, err
		}
		groupNames = make(map[string]string, len(listed.Groups))
		var matches []ContactGroup
		for _, g := range listed.Groups {
			if g.ResourceName != "" && g.Name != "" {
				groupNames[g.ResourceName] = g.Name
			}
			if strings.EqualFold(g.Name, groupQuery) {
				matches = append(matches, g)
			}
		}
		switch len(matches) {
		case 0:
			return ContactsByGroupResponse{}, fmt.Errorf("contact group %q not found", groupQuery)
		case 1:
			if err := validateContactGroupResourceName(matches[0].ResourceName); err != nil {
				return ContactsByGroupResponse{}, err
			}
			groupResourceName = matches[0].ResourceName
		default:
			return ContactsByGroupResponse{}, fmt.Errorf("contact group %q matched multiple groups; use a contactGroups/... resource_name", groupQuery)
		}
	}

	groupParams := url.Values{}
	groupParams.Set("maxMembers", strconv.Itoa(limit))
	groupParams.Set("groupFields", "name,memberCount")

	var rawGroup rawContactGroup
	if err := c.doJSON(ctx, token, "/"+groupResourceName, groupParams, &rawGroup); err != nil {
		return ContactsByGroupResponse{}, err
	}

	resolvedGroup := ContactGroup{
		ResourceName: rawGroup.ResourceName,
		Name:         rawGroup.Name,
		GroupType:    rawGroup.GroupType,
		MemberCount:  rawGroup.MemberCount,
	}
	if resolvedGroup.ResourceName == "" {
		resolvedGroup.ResourceName = groupResourceName
	}

	memberNames := rawGroup.MemberResourceNames
	if len(memberNames) > limit {
		memberNames = memberNames[:limit]
	}

	contacts := make([]Contact, 0, len(memberNames))
	if len(memberNames) == 0 {
		return ContactsByGroupResponse{Group: resolvedGroup, Contacts: contacts}, nil
	}

	var persons []rawPerson
	for start := 0; start < len(memberNames); start += batchGetChunkSize {
		end := start + batchGetChunkSize
		if end > len(memberNames) {
			end = len(memberNames)
		}
		batchParams := url.Values{}
		batchParams.Set("personFields", contactPersonFields)
		for _, rn := range memberNames[start:end] {
			if err := validatePersonResourceName(rn); err != nil {
				continue
			}
			batchParams.Add("resourceNames", rn)
		}
		if len(batchParams["resourceNames"]) == 0 {
			continue
		}

		var batchResp struct {
			Responses []struct {
				HTTPStatusCode int       `json:"httpStatusCode"`
				Person         rawPerson `json:"person"`
			} `json:"responses"`
		}
		if err := c.doJSON(ctx, token, "/people:batchGet", batchParams, &batchResp); err != nil {
			return ContactsByGroupResponse{}, err
		}
		for _, item := range batchResp.Responses {
			if item.HTTPStatusCode != 0 && item.HTTPStatusCode >= http.StatusBadRequest {
				continue
			}
			if item.Person.ResourceName != "" {
				persons = append(persons, item.Person)
			}
		}
	}

	if groupNames == nil && hasAnyMembership(persons) {
		groupNames = c.fetchGroupNamesBestEffort(ctx, token)
	}
	if resolvedGroup.ResourceName != "" && resolvedGroup.Name != "" {
		if groupNames == nil {
			groupNames = map[string]string{}
		}
		groupNames[resolvedGroup.ResourceName] = resolvedGroup.Name
	}

	for _, p := range persons {
		contacts = append(contacts, normalizeContact(p, groupNames))
	}
	return ContactsByGroupResponse{Group: resolvedGroup, Contacts: contacts}, nil
}

func (c *peopleClient) GetUserProfile(ctx context.Context, token string) (UserProfile, error) {
	if err := validateBearerToken(token); err != nil {
		return UserProfile{}, err
	}

	params := url.Values{}
	params.Set("personFields", profilePersonFields)

	var person rawPerson
	if err := c.doJSON(ctx, token, "/people/me", params, &person); err != nil {
		return UserProfile{}, err
	}

	normalized := normalizeContact(person, nil)
	return UserProfile{
		ResourceName:  normalized.ResourceName,
		Names:         normalized.Names,
		Emails:        normalized.Emails,
		Phones:        normalized.Phones,
		Organizations: normalized.Organizations,
		Birthdays:     normalized.Birthdays,
	}, nil
}

func (c *peopleClient) fetchGroupNamesBestEffort(ctx context.Context, token string) map[string]string {
	listed, err := c.ListContactGroups(ctx, token)
	if err != nil {
		return nil
	}
	out := make(map[string]string, len(listed.Groups))
	for _, g := range listed.Groups {
		if g.ResourceName != "" && g.Name != "" {
			out[g.ResourceName] = g.Name
		}
	}
	return out
}

func (c *peopleClient) doJSON(ctx context.Context, token, path string, query url.Values, dst any) error {
	reqURL := c.baseURL + path
	if len(query) > 0 {
		reqURL += "?" + query.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return errors.New("google people api request build failed")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			return errors.New("google people api request timed out")
		case errors.Is(err, context.Canceled):
			return errors.New("google people api request canceled")
		default:
			var netErr interface{ Timeout() bool }
			if errors.As(err, &netErr) && netErr.Timeout() {
				return errors.New("google people api request timed out")
			}
			return errors.New("google people api request failed")
		}
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return errors.New("google people api response read failed")
	}
	if len(body) > maxResponseBytes {
		return errors.New("google people api response exceeded size limit")
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var apiErr struct {
			Error struct {
				Status string `json:"status"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &apiErr) == nil && googleStatusRe.MatchString(apiErr.Error.Status) {
			return fmt.Errorf("google people api error (status %d, %s)", resp.StatusCode, apiErr.Error.Status)
		}
		return fmt.Errorf("google people api error (status %d)", resp.StatusCode)
	}

	if err := json.Unmarshal(body, dst); err != nil {
		return errors.New("google people api returned invalid JSON")
	}
	return nil
}

type rawContactGroup struct {
	ResourceName        string   `json:"resourceName"`
	Name                string   `json:"name"`
	GroupType           string   `json:"groupType"`
	MemberCount         int      `json:"memberCount"`
	MemberResourceNames []string `json:"memberResourceNames"`
}

type rawPerson struct {
	ResourceName string `json:"resourceName"`
	Names        []struct {
		DisplayName string `json:"displayName"`
	} `json:"names"`
	Nicknames []struct {
		Value string `json:"value"`
	} `json:"nicknames"`
	PhoneNumbers []struct {
		Value         string `json:"value"`
		CanonicalForm string `json:"canonicalForm"`
		Type          string `json:"type"`
	} `json:"phoneNumbers"`
	EmailAddresses []struct {
		Value string `json:"value"`
		Type  string `json:"type"`
	} `json:"emailAddresses"`
	Addresses []struct {
		FormattedValue string `json:"formattedValue"`
	} `json:"addresses"`
	Organizations []struct {
		Name  string `json:"name"`
		Title string `json:"title"`
	} `json:"organizations"`
	Birthdays []struct {
		Date *struct {
			Year  int `json:"year"`
			Month int `json:"month"`
			Day   int `json:"day"`
		} `json:"date"`
		Text string `json:"text"`
	} `json:"birthdays"`
	Biographies []struct {
		Value string `json:"value"`
	} `json:"biographies"`
	Memberships []struct {
		ContactGroupMembership *struct {
			ContactGroupResourceName string `json:"contactGroupResourceName"`
		} `json:"contactGroupMembership"`
	} `json:"memberships"`
	UserDefined []struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	} `json:"userDefined"`
}

func hasAnyMembership(persons []rawPerson) bool {
	for _, p := range persons {
		if len(p.Memberships) > 0 {
			return true
		}
	}
	return false
}

func normalizeContact(p rawPerson, groupNames map[string]string) Contact {
	out := Contact{ResourceName: p.ResourceName}

	for _, n := range p.Names {
		if v := strings.TrimSpace(n.DisplayName); v != "" {
			out.Names = append(out.Names, v)
		}
	}
	for _, n := range p.Nicknames {
		if v := strings.TrimSpace(n.Value); v != "" {
			out.Nicknames = append(out.Nicknames, v)
		}
	}
	for _, ph := range p.PhoneNumbers {
		v := strings.TrimSpace(ph.Value)
		if v == "" && strings.TrimSpace(ph.CanonicalForm) == "" {
			continue
		}
		out.Phones = append(out.Phones, Phone{
			Value:     v,
			Canonical: strings.TrimSpace(ph.CanonicalForm),
			Type:      strings.TrimSpace(ph.Type),
		})
	}
	for _, em := range p.EmailAddresses {
		v := strings.TrimSpace(em.Value)
		if v == "" {
			continue
		}
		out.Emails = append(out.Emails, Email{
			Value: v,
			Type:  strings.TrimSpace(em.Type),
		})
	}
	for _, a := range p.Addresses {
		if v := strings.TrimSpace(a.FormattedValue); v != "" {
			out.Addresses = append(out.Addresses, v)
		}
	}
	for _, o := range p.Organizations {
		name := strings.TrimSpace(o.Name)
		title := strings.TrimSpace(o.Title)
		if name == "" && title == "" {
			continue
		}
		out.Organizations = append(out.Organizations, Organization{
			Name:  name,
			Title: title,
		})
	}
	for _, b := range p.Birthdays {
		if b.Date != nil && b.Date.Month > 0 && b.Date.Day > 0 {
			if b.Date.Year > 0 {
				out.Birthdays = append(out.Birthdays, fmt.Sprintf("%04d-%02d-%02d", b.Date.Year, b.Date.Month, b.Date.Day))
			} else {
				out.Birthdays = append(out.Birthdays, fmt.Sprintf("--%02d-%02d", b.Date.Month, b.Date.Day))
			}
			continue
		}
		if v := strings.TrimSpace(b.Text); v != "" {
			out.Birthdays = append(out.Birthdays, v)
		}
	}
	for _, bio := range p.Biographies {
		if v := strings.TrimSpace(bio.Value); v != "" {
			out.Notes = append(out.Notes, v)
		}
	}
	for _, m := range p.Memberships {
		if m.ContactGroupMembership == nil {
			continue
		}
		rn := strings.TrimSpace(m.ContactGroupMembership.ContactGroupResourceName)
		if rn == "" {
			continue
		}
		if label, ok := groupNames[rn]; ok && label != "" {
			out.Labels = append(out.Labels, label)
		} else {
			out.Labels = append(out.Labels, rn)
		}
	}
	for _, cf := range p.UserDefined {
		k := strings.TrimSpace(cf.Key)
		v := strings.TrimSpace(cf.Value)
		if k == "" && v == "" {
			continue
		}
		out.CustomFields = append(out.CustomFields, CustomField{Key: k, Value: v})
	}

	return out
}
