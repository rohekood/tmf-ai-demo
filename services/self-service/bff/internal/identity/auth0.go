package identity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"tmf/pkg/apiauth"
	"tmf/pkg/erasure"
)

// managementScopes are the scopes asked for the Management API token: update:users_app_metadata
// writes the claim source, read:users finds the users of an erased customer (the search on
// app_metadata.customer_id). Nothing else.
const managementScopes = "update:users_app_metadata read:users"

// searchPageSize is the page of the user search: one customer has one or two users, far below it.
const searchPageSize = 100

const maxResponseBody = 1 << 20

// TokenSource hands out Management API access tokens (apiauth.ClientCredentials implements it).
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// Auth0 is the Provider that uses the Auth0 Management API. Its machine-to-machine credential comes
// from configuration (the secret through gitops/SOPS); it holds no credential of its own.
type Auth0 struct {
	baseURL string // https://<domain>/api/v2
	tokens  TokenSource
	client  *http.Client
}

// NewAuth0 builds the adapter for the tenant domain (for example "tenant.eu.auth0.com") and the
// client-credentials grant of its M2M application.
func NewAuth0(domain, clientID, clientSecret string) *Auth0 {
	domain = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(domain, "https://"), "http://"), "/")
	return newAuth0("https://"+domain+"/api/v2", &apiauth.ClientCredentials{
		TokenURL: "https://" + domain + "/oauth/token", ClientID: clientID, ClientSecret: clientSecret,
		Audience: "https://" + domain + "/api/v2/", Scope: managementScopes,
	}, &http.Client{Timeout: 10 * time.Second})
}

func newAuth0(baseURL string, tokens TokenSource, client *http.Client) *Auth0 {
	return &Auth0{baseURL: baseURL, tokens: tokens, client: client}
}

// SetCustomerID implements Provider: PATCH /users/{id} with a merge of app_metadata (null removes a key).
func (a *Auth0) SetCustomerID(ctx context.Context, userID, customerID string) error {
	if userID == "" || customerID == "" {
		return errors.New("identity: user id and customer id are required")
	}
	return a.patch(ctx, userID, map[string]any{MetaCustomerID: customerID, MetaCustomerErased: nil})
}

// ClearCustomerID implements Provider: find the users by app_metadata.customer_id, then clear each.
func (a *Auth0) ClearCustomerID(ctx context.Context, customerID string) error {
	if customerID == "" {
		return errors.New("identity: customer id is required")
	}
	ids, err := a.findUsers(ctx, erasure.CanonicalCustomerID(customerID))
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := a.patch(ctx, id, map[string]any{MetaCustomerID: nil, MetaCustomerErased: true}); err != nil {
			return err
		}
	}
	return nil
}

func (a *Auth0) findUsers(ctx context.Context, customerID string) ([]string, error) {
	q := url.Values{
		"q":              {MetaCustomerIDQuery(customerID)},
		"search_engine":  {"v3"},
		"fields":         {"user_id"},
		"include_fields": {"true"},
		"per_page":       {fmt.Sprint(searchPageSize)},
	}
	body, err := a.do(ctx, http.MethodGet, a.baseURL+"/users?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	var users []struct {
		UserID string `json:"user_id"`
	}
	if err := json.Unmarshal(body, &users); err != nil {
		return nil, fmt.Errorf("management API user search: %w", err)
	}
	ids := make([]string, 0, len(users))
	for _, u := range users {
		if u.UserID != "" {
			ids = append(ids, u.UserID)
		}
	}
	return ids, nil
}

// MetaCustomerIDQuery is the Lucene query that finds the users whose app_metadata.customer_id is id.
// The id is quoted and its quote and backslash escaped, so no id can widen the query.
func MetaCustomerIDQuery(id string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return `app_metadata.` + MetaCustomerID + `:"` + r.Replace(id) + `"`
}

func (a *Auth0) patch(ctx context.Context, userID string, appMetadata map[string]any) error {
	payload, _ := json.Marshal(map[string]any{"app_metadata": appMetadata}) // strings, bools and nil always marshal
	_, err := a.do(ctx, http.MethodPatch, a.baseURL+"/users/"+url.PathEscape(userID), payload)
	return err
}

// do sends one authenticated Management API request. Errors name the method and status only: a
// response body can echo the profile, and the email never leaves this process.
func (a *Auth0) do(ctx context.Context, method, target string, payload []byte) ([]byte, error) {
	token, err := a.tokens.Token(ctx)
	if err != nil {
		return nil, fmt.Errorf("management API token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("management API request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("management API %s: %w", method, errors.Unwrap(err))
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
	if err != nil {
		return nil, fmt.Errorf("management API %s response: %w", method, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("management API %s answered %d", method, resp.StatusCode)
	}
	return body, nil
}
