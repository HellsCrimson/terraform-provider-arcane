package sdkclient

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Client is a minimal Arcane API client using API key auth.
type Client struct {
	BaseURL *url.URL
	APIKey  string
	http    *http.Client

	// ForgetMissingEnvironments, when true, makes IsResourceGone also treat the
	// manager's "environment not found" proxy error (a 500) as a gone resource,
	// so per-environment resources whose environment no longer exists are dropped
	// from state instead of hard-erroring. Defaults to false.
	ForgetMissingEnvironments bool
}

// IsResourceGone reports whether an API error means the target resource should be
// treated as gone (removed from state).
//
// A missing *environment* ("environment not found") is gone only when
// ForgetMissingEnvironments is enabled, whatever the status: Arcane v2 reported
// it as a 500 from its proxy, Arcane v3 as a 404. Without the flag it stays an
// error, so a deleted or unreachable environment never silently wipes the
// resources that live in it from state. Any other 404 always qualifies. The
// phrase match is narrow so transient proxy/connectivity 500s are never gone.
func (c *Client) IsResourceGone(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "environment not found") {
		return c.ForgetMissingEnvironments
	}
	return strings.Contains(msg, "404")
}

func NewClient(endpoint, apiKey string) *Client {
	return NewClientWithTimeout(endpoint, apiKey, 30*time.Second)
}

func NewClientWithTimeout(endpoint, apiKey string, timeout time.Duration) *Client {
	return NewClientWithOptions(endpoint, apiKey, timeout, false)
}

func NewClientWithOptions(endpoint, apiKey string, timeout time.Duration, insecure bool) *Client {
	if !strings.HasSuffix(endpoint, "/") {
		endpoint += "/"
	}
	u, _ := url.Parse(endpoint)
	return &Client{
		BaseURL: u,
		APIKey:  apiKey,
		http: &http.Client{
			Timeout: timeout,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: insecure},
			},
		},
	}
}

func (c *Client) endpoint(p string) string {
	rel := &url.URL{Path: path.Join(c.BaseURL.Path, p)}
	return c.BaseURL.ResolveReference(rel).String()
}

// multipartJSONPart is one JSON-encoded form field of a multipart request.
type multipartJSONPart struct {
	Name  string
	Value any
}

// newMultipartJSONRequest builds a multipart/form-data request whose parts are
// each a JSON document. Arcane models a few endpoints this way (project
// creation, workspace updates) so that file uploads can ride along with the
// JSON configuration; a plain JSON body is rejected with "cannot read multipart
// form: request Content-Type isn't multipart/form-data".
func (c *Client) newMultipartJSONRequest(ctx context.Context, method, p string, parts ...multipartJSONPart) (*http.Request, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, part := range parts {
		w, err := mw.CreateFormField(part.Name)
		if err != nil {
			return nil, err
		}
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(part.Value); err != nil {
			return nil, err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint(p), &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-API-Key", c.APIKey)
	return req, nil
}

func (c *Client) newRequest(ctx context.Context, method, p string, body any) (*http.Request, error) {
	u := c.endpoint(p)
	var buf io.ReadWriter
	if body != nil {
		buf = new(bytes.Buffer)
		enc := json.NewEncoder(buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(body); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, u, buf)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-API-Key", c.APIKey)
	return req, nil
}

// newRequestWithQuery is newRequest with URL query parameters. Arcane v3
// models most non-CRUD operations as `POST /resource?action=<name>`.
func (c *Client) newRequestWithQuery(ctx context.Context, method, p string, query url.Values, body any) (*http.Request, error) {
	req, err := c.newRequest(ctx, method, p, body)
	if err != nil {
		return nil, err
	}
	req.URL.RawQuery = query.Encode()
	return req, nil
}

func (c *Client) do(req *http.Request, v any) error {
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		return fmt.Errorf("arcane API error: %s: %s", res.Status, strings.TrimSpace(string(b)))
	}
	if v == nil {
		io.Copy(io.Discard, res.Body)
		return nil
	}
	dec := json.NewDecoder(res.Body)
	return dec.Decode(v)
}

// doStream runs a project operation that Arcane answers with a stream of
// JSON lines (up, redeploy, pull). The HTTP status only says the operation
// started: it is 200 even when the operation then fails, which Arcane reports
// as an {"error": ...} line, while success ends with {"done": true}. So the
// stream is read to its end, and an error line, or a stream that ends without
// finishing, is an error. A response that isn't a stream is checked like any
// other.
func (c *Client) doStream(req *http.Request) error {
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		return fmt.Errorf("arcane API error: %s: %s", res.Status, strings.TrimSpace(string(b)))
	}
	if !isJSONStream(res.Header.Get("Content-Type")) {
		_, _ = io.Copy(io.Discard, res.Body)
		return nil
	}
	return readOperationStream(res.Body)
}

func isJSONStream(contentType string) bool {
	ct := strings.ToLower(contentType)
	return strings.Contains(ct, "json-stream") || strings.Contains(ct, "ndjson") || strings.Contains(ct, "jsonl")
}

// oneShotFinished matches the error docker compose's --wait gives for a
// container that has stopped, when its exit code is 0: "container web-setup-1
// exited (0)", possibly behind Arcane's "failed to deploy project: ". Compose
// counts every stopped container as a failure unless another service depends
// on it with condition service_completed_successfully, so a one-shot setup
// job that finished (or that finished on an earlier deploy and wasn't
// recreated) fails the wait, though exit 0 is exactly what it should do.
// Compose's "dependency failed to start: container ... exited (0)" is not
// matched: there a service waited for that container to be healthy.
var oneShotFinished = regexp.MustCompile(`^(?:failed to deploy project: )?container \S+ exited \(0\)$`)

// readOperationStream reads an operation's JSON lines until {"done": true}
// or an error. Lines that aren't JSON objects (raw docker output) are skipped.
//
// A container that exited 0 (see oneShotFinished) is not a failure: the
// operation counts as finished when the stream ends after it, with no other
// error.
func readOperationStream(r io.Reader) error {
	finishedOneShot := false
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var msg struct {
			Done        bool   `json:"done"`
			Error       string `json:"error"`
			ErrorDetail struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		if json.Unmarshal(line, &msg) != nil {
			continue
		}
		if msg.Error != "" {
			if oneShotFinished.MatchString(strings.TrimSpace(msg.Error)) {
				finishedOneShot = true
				continue
			}
			return fmt.Errorf("arcane operation failed: %s", msg.Error)
		}
		if msg.ErrorDetail.Message != "" {
			return fmt.Errorf("arcane operation failed: %s", msg.ErrorDetail.Message)
		}
		if msg.Done {
			return nil
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("reading arcane operation output: %w", err)
	}
	if finishedOneShot {
		return nil
	}
	return fmt.Errorf("arcane operation output ended before the operation finished")
}

func (c *Client) doBytes(req *http.Request) ([]byte, error) {
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		return nil, fmt.Errorf("arcane API error: %s: %s", res.Status, strings.TrimSpace(string(b)))
	}
	return io.ReadAll(res.Body)
}

// User models
// components/schemas/UserCreateUser
type CreateUserRequest struct {
	DisplayName *string `json:"displayName,omitempty"`
	Email       *string `json:"email,omitempty"`
	Locale      *string `json:"locale,omitempty"`
	Password    string  `json:"password"`
	Username    string  `json:"username"`
}

// components/schemas/UserUpdateUser
type UpdateUserRequest struct {
	DisplayName *string `json:"displayName,omitempty"`
	Email       *string `json:"email,omitempty"`
	Locale      *string `json:"locale,omitempty"`
	Password    *string `json:"password,omitempty"`
}

// components/schemas/UserRoleAssignmentSummary
// Read-only summary of a role assignment as returned on the user object.
type UserRoleAssignment struct {
	RoleID        string `json:"roleId"`
	Source        string `json:"source"` // "manual" or "oidc"
	EnvironmentID string `json:"environmentId,omitempty"`
}

// components/schemas/RoleUserAssignmentInput
type RoleAssignmentInput struct {
	RoleID        string  `json:"roleId"`
	EnvironmentID *string `json:"environmentId,omitempty"`
}

// components/schemas/RoleSetUserAssignments
type setUserAssignmentsRequest struct {
	Assignments []RoleAssignmentInput `json:"assignments"`
}

// components/schemas/UserUser
type User struct {
	ID              string               `json:"id"`
	Username        string               `json:"username"`
	Display         *string              `json:"displayName,omitempty"`
	Email           *string              `json:"email,omitempty"`
	Locale          *string              `json:"locale,omitempty"`
	RoleAssignments []UserRoleAssignment `json:"roleAssignments,omitempty"`
	CreatedAt       *string              `json:"createdAt,omitempty"`
	UpdatedAt       *string              `json:"updatedAt,omitempty"`
}

// components/schemas/BaseApiResponseUser
type userResponse struct {
	Success bool `json:"success"`
	Data    User `json:"data"`
}

// CreateUser POST /users
func (c *Client) CreateUser(ctx context.Context, reqBody CreateUserRequest) (*User, error) {
	req, err := c.newRequest(ctx, http.MethodPost, "users", reqBody)
	if err != nil {
		return nil, err
	}
	var out userResponse
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out.Data, nil
}

// GetUser GET /users/{id}
func (c *Client) GetUser(ctx context.Context, id string) (*User, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("users", id), nil)
	if err != nil {
		return nil, err
	}
	var out userResponse
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out.Data, nil
}

// UpdateUser PUT /users/{id}
func (c *Client) UpdateUser(ctx context.Context, id string, body UpdateUserRequest) (*User, error) {
	req, err := c.newRequest(ctx, http.MethodPatch, path.Join("users", id), body)
	if err != nil {
		return nil, err
	}
	var out userResponse
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out.Data, nil
}

// DeleteUser DELETE /users/{id}
func (c *Client) DeleteUser(ctx context.Context, id string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, path.Join("users", id), nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

// SetUserRoleAssignments PUT /users/{id}/roles
// Replaces every source="manual" assignment for the user; source="oidc"
// assignments are left untouched by the server.
func (c *Client) SetUserRoleAssignments(ctx context.Context, userID string, assignments []RoleAssignmentInput) error {
	if assignments == nil {
		assignments = []RoleAssignmentInput{}
	}
	body := setUserAssignmentsRequest{Assignments: assignments}
	req, err := c.newRequest(ctx, http.MethodPut, path.Join("users", userID, "roles"), body)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

// -------- Roles (RBAC) --------
// components/schemas/RoleCreateRole
type RoleCreateRequest struct {
	Name        string   `json:"name"`
	Description *string  `json:"description,omitempty"`
	Permissions []string `json:"permissions"`
}

// components/schemas/RoleUpdateRole
type RoleUpdateRequest struct {
	Name        string   `json:"name"`
	Description *string  `json:"description,omitempty"`
	Permissions []string `json:"permissions"`
}

// components/schemas/RoleRole
type Role struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Description       string   `json:"description,omitempty"`
	Permissions       []string `json:"permissions"`
	BuiltIn           bool     `json:"builtIn"`
	AssignedUserCount int64    `json:"assignedUserCount"`
	CreatedAt         string   `json:"createdAt"`
	UpdatedAt         string   `json:"updatedAt,omitempty"`
}

type roleEnvelope struct {
	Success bool `json:"success"`
	Data    Role `json:"data"`
}

type roleListEnvelope struct {
	Success    bool       `json:"success"`
	Data       []Role     `json:"data"`
	Pagination Pagination `json:"pagination"`
}

// CreateRole POST /roles
func (c *Client) CreateRole(ctx context.Context, body RoleCreateRequest) (*Role, error) {
	req, err := c.newRequest(ctx, http.MethodPost, "roles", body)
	if err != nil {
		return nil, err
	}
	var out roleEnvelope
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out.Data, nil
}

// GetRole GET /roles/{id}
func (c *Client) GetRole(ctx context.Context, id string) (*Role, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("roles", id), nil)
	if err != nil {
		return nil, err
	}
	var out roleEnvelope
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out.Data, nil
}

// UpdateRole PUT /roles/{id}
func (c *Client) UpdateRole(ctx context.Context, id string, body RoleUpdateRequest) (*Role, error) {
	req, err := c.newRequest(ctx, http.MethodPatch, path.Join("roles", id), body)
	if err != nil {
		return nil, err
	}
	var out roleEnvelope
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out.Data, nil
}

// DeleteRole DELETE /roles/{id}
func (c *Client) DeleteRole(ctx context.Context, id string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, path.Join("roles", id), nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

// ListRoles GET /roles (paginated; returns built-in + custom roles)
func (c *Client) ListRoles(ctx context.Context) ([]Role, error) {
	const pageSize = 100
	var all []Role
	start := 0
	for {
		u := *c.BaseURL
		u.Path = path.Join(c.BaseURL.Path, "roles")
		q := u.Query()
		q.Set("limit", strconv.Itoa(pageSize))
		q.Set("start", strconv.Itoa(start))
		u.RawQuery = q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-API-Key", c.APIKey)
		var out roleListEnvelope
		if err := c.do(req, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Data...)
		start += pageSize
		if len(out.Data) == 0 || int64(start) >= out.Pagination.TotalItems {
			break
		}
	}
	return all, nil
}

// -------- Permission manifest --------
type RolePermissionAction struct {
	Key        string `json:"key"`
	Permission string `json:"permission"`
	Label      string `json:"label"`
}

type RolePermissionResource struct {
	Key     string                 `json:"key"`
	Label   string                 `json:"label"`
	Scope   string                 `json:"scope"`
	Actions []RolePermissionAction `json:"actions"`
}

type RolePermissionPreset struct {
	Key         string   `json:"key"`
	Label       string   `json:"label"`
	Permissions []string `json:"permissions"`
}

type PermissionsManifest struct {
	Resources []RolePermissionResource `json:"resources"`
	Presets   []RolePermissionPreset   `json:"presets,omitempty"`
}

type permissionsManifestEnvelope struct {
	Success bool                `json:"success"`
	Data    PermissionsManifest `json:"data"`
}

// GetPermissionsManifest GET /roles/permissions
func (c *Client) GetPermissionsManifest(ctx context.Context) (*PermissionsManifest, error) {
	req, err := c.newRequest(ctx, http.MethodGet, "roles/permissions", nil)
	if err != nil {
		return nil, err
	}
	var out permissionsManifestEnvelope
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out.Data, nil
}

// -------- OIDC role mappings --------
// components/schemas/RoleCreateOidcRoleMapping
type OidcRoleMappingCreateRequest struct {
	ClaimValue    string  `json:"claimValue"`
	RoleID        string  `json:"roleId"`
	EnvironmentID *string `json:"environmentId,omitempty"`
}

// components/schemas/RoleUpdateOidcRoleMapping
type OidcRoleMappingUpdateRequest struct {
	ClaimValue    string  `json:"claimValue"`
	RoleID        string  `json:"roleId"`
	EnvironmentID *string `json:"environmentId,omitempty"`
}

// components/schemas/RoleOidcRoleMapping
type OidcRoleMapping struct {
	ID            string `json:"id"`
	ClaimValue    string `json:"claimValue"`
	RoleID        string `json:"roleId"`
	EnvironmentID string `json:"environmentId,omitempty"`
	Source        string `json:"source"` // "manual" or "env"
	CreatedAt     string `json:"createdAt"`
	UpdatedAt     string `json:"updatedAt,omitempty"`
}

type oidcRoleMappingEnvelope struct {
	Success bool            `json:"success"`
	Data    OidcRoleMapping `json:"data"`
}

type oidcRoleMappingListEnvelope struct {
	Success bool              `json:"success"`
	Data    []OidcRoleMapping `json:"data"`
}

// CreateOidcRoleMapping POST /oidc/mappings
func (c *Client) CreateOidcRoleMapping(ctx context.Context, body OidcRoleMappingCreateRequest) (*OidcRoleMapping, error) {
	req, err := c.newRequest(ctx, http.MethodPost, "oidc/mappings", body)
	if err != nil {
		return nil, err
	}
	var out oidcRoleMappingEnvelope
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out.Data, nil
}

// ListOidcRoleMappings GET /oidc/mappings (there is no get-by-id endpoint)
func (c *Client) ListOidcRoleMappings(ctx context.Context) ([]OidcRoleMapping, error) {
	req, err := c.newRequest(ctx, http.MethodGet, "oidc/mappings", nil)
	if err != nil {
		return nil, err
	}
	var out oidcRoleMappingListEnvelope
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return out.Data, nil
}

// UpdateOidcRoleMapping PUT /oidc/mappings/{id}
func (c *Client) UpdateOidcRoleMapping(ctx context.Context, id string, body OidcRoleMappingUpdateRequest) (*OidcRoleMapping, error) {
	req, err := c.newRequest(ctx, http.MethodPatch, path.Join("oidc", "mappings", id), body)
	if err != nil {
		return nil, err
	}
	var out oidcRoleMappingEnvelope
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out.Data, nil
}

// DeleteOidcRoleMapping DELETE /oidc/mappings/{id}
func (c *Client) DeleteOidcRoleMapping(ctx context.Context, id string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, path.Join("oidc", "mappings", id), nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

// -------- Federated credentials --------
// components/schemas/FederatedCreateFederatedCredential
type FederatedCredentialCreateRequest struct {
	Name            string   `json:"name"`
	Enabled         bool     `json:"enabled"`
	IssuerURL       string   `json:"issuerUrl"`
	Audiences       []string `json:"audiences"`
	SubjectMatch    string   `json:"subjectMatch"`
	RoleID          string   `json:"roleId"`
	Description     *string  `json:"description,omitempty"`
	EnvironmentID   *string  `json:"environmentId,omitempty"`
	ExpiresAt       *string  `json:"expiresAt,omitempty"`
	MatchType       *string  `json:"matchType,omitempty"`
	SubjectClaim    *string  `json:"subjectClaim,omitempty"`
	TokenTTLSeconds *int64   `json:"tokenTtlSeconds,omitempty"`
}

// components/schemas/FederatedUpdateFederatedCredential
type FederatedCredentialUpdateRequest struct {
	Name            *string  `json:"name,omitempty"`
	Enabled         *bool    `json:"enabled,omitempty"`
	IssuerURL       *string  `json:"issuerUrl,omitempty"`
	Audiences       []string `json:"audiences,omitempty"`
	SubjectMatch    *string  `json:"subjectMatch,omitempty"`
	RoleID          *string  `json:"roleId,omitempty"`
	Description     *string  `json:"description,omitempty"`
	EnvironmentID   *string  `json:"environmentId,omitempty"`
	ExpiresAt       *string  `json:"expiresAt,omitempty"`
	MatchType       *string  `json:"matchType,omitempty"`
	SubjectClaim    *string  `json:"subjectClaim,omitempty"`
	TokenTTLSeconds *int64   `json:"tokenTtlSeconds,omitempty"`
}

// components/schemas/FederatedFederatedCredential
type FederatedCredential struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Enabled         bool     `json:"enabled"`
	IssuerURL       string   `json:"issuerUrl"`
	Audiences       []string `json:"audiences"`
	SubjectClaim    string   `json:"subjectClaim"`
	SubjectMatch    string   `json:"subjectMatch"`
	MatchType       string   `json:"matchType"`
	RoleID          string   `json:"roleId"`
	RoleName        string   `json:"roleName,omitempty"`
	Description     string   `json:"description,omitempty"`
	EnvironmentID   string   `json:"environmentId,omitempty"`
	EnvironmentName string   `json:"environmentName,omitempty"`
	ExpiresAt       string   `json:"expiresAt,omitempty"`
	IdentityUserID  string   `json:"identityUserId"`
	ServiceUsername string   `json:"serviceUsername,omitempty"`
	TokenTTLSeconds int64    `json:"tokenTtlSeconds"`
	LastUsedAt      string   `json:"lastUsedAt,omitempty"`
	CreatedAt       string   `json:"createdAt"`
	UpdatedAt       string   `json:"updatedAt,omitempty"`
}

type federatedCredentialEnvelope struct {
	Success bool                `json:"success"`
	Data    FederatedCredential `json:"data"`
}

// CreateFederatedCredential POST /federated/credentials
func (c *Client) CreateFederatedCredential(ctx context.Context, body FederatedCredentialCreateRequest) (*FederatedCredential, error) {
	req, err := c.newRequest(ctx, http.MethodPost, "federated/credentials", body)
	if err != nil {
		return nil, err
	}
	var out federatedCredentialEnvelope
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out.Data, nil
}

// GetFederatedCredential GET /federated/credentials/{id}
func (c *Client) GetFederatedCredential(ctx context.Context, id string) (*FederatedCredential, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("federated/credentials", id), nil)
	if err != nil {
		return nil, err
	}
	var out federatedCredentialEnvelope
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out.Data, nil
}

// UpdateFederatedCredential PUT /federated/credentials/{id}
func (c *Client) UpdateFederatedCredential(ctx context.Context, id string, body FederatedCredentialUpdateRequest) (*FederatedCredential, error) {
	req, err := c.newRequest(ctx, http.MethodPatch, path.Join("federated/credentials", id), body)
	if err != nil {
		return nil, err
	}
	var out federatedCredentialEnvelope
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out.Data, nil
}

// DeleteFederatedCredential DELETE /federated/credentials/{id}
func (c *Client) DeleteFederatedCredential(ctx context.Context, id string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, path.Join("federated/credentials", id), nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

// -------- Settings --------
// SettingsPublicSetting is a single key/value setting.
type SettingsPublicSetting struct {
	Key   string `json:"key"`
	Type  string `json:"type"`
	Value string `json:"value"`
}

// SettingState is one setting as Arcane v3 reports it
// (components/schemas/SettingState).
type SettingState struct {
	Key       string `json:"key"`
	Value     string `json:"value"`
	Type      string `json:"type"`
	Default   string `json:"default"`
	Source    string `json:"source"` // default, db or env
	Scope     string `json:"scope"`  // manager, authentication or environment
	Locked    bool   `json:"locked"`
	Sensitive bool   `json:"sensitive"`
}

// SettingsSnapshot is the (unwrapped) response of every v3 settings endpoint.
type SettingsSnapshot struct {
	Settings []SettingState `json:"settings"`
	ReadOnly bool           `json:"readOnly"`
}

// Settings scopes. Arcane v3 splits settings across three endpoints and each
// rejects keys that belong to another scope.
const (
	SettingsScopeEnvironment    = "environment"
	SettingsScopeManager        = "manager"
	SettingsScopeAuthentication = "authentication"
)

func settingsPath(envID, scope string) string {
	switch scope {
	case SettingsScopeManager:
		return "settings"
	case SettingsScopeAuthentication:
		return "settings/authentication"
	default:
		return path.Join("agents", envID, "settings")
	}
}

func (c *Client) getSettingsSnapshot(ctx context.Context, p string) (*SettingsSnapshot, error) {
	req, err := c.newRequest(ctx, http.MethodGet, p, nil)
	if err != nil {
		return nil, err
	}
	var out SettingsSnapshot
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetSettingStates returns the environment settings of envID together with
// the app-wide (manager) and authentication settings, which are global.
func (c *Client) GetSettingStates(ctx context.Context, envID string) ([]SettingState, error) {
	var all []SettingState
	for _, scope := range []string{SettingsScopeEnvironment, SettingsScopeManager, SettingsScopeAuthentication} {
		snap, err := c.getSettingsSnapshot(ctx, settingsPath(envID, scope))
		if err != nil {
			return nil, err
		}
		all = append(all, snap.Settings...)
	}
	return all, nil
}

// GetSettings returns every setting visible for envID (environment, manager
// and authentication scopes) as key -> value.
func (c *Client) GetSettings(ctx context.Context, envID string) (map[string]string, error) {
	states, err := c.GetSettingStates(ctx, envID)
	if err != nil {
		return nil, err
	}
	res := make(map[string]string, len(states))
	for _, s := range states {
		res[s.Key] = s.Value
	}
	return res, nil
}

// UpdateSettings writes values, routing each key to the endpoint of its scope:
// PATCH /agents/{id}/settings (environment), PATCH /settings (manager) or
// PATCH /settings/authentication. Keys Arcane does not report are sent to the
// environment endpoint, which rejects them with a descriptive error.
func (c *Client) UpdateSettings(ctx context.Context, envID string, values map[string]string) ([]SettingState, error) {
	if len(values) == 0 {
		return nil, nil
	}
	states, err := c.GetSettingStates(ctx, envID)
	if err != nil {
		return nil, err
	}
	scopeOf := make(map[string]string, len(states))
	for _, s := range states {
		scopeOf[s.Key] = s.Scope
	}
	groups := map[string]map[string]string{}
	for k, v := range values {
		scope := scopeOf[k]
		if scope == "" {
			scope = SettingsScopeEnvironment
		}
		if groups[scope] == nil {
			groups[scope] = map[string]string{}
		}
		groups[scope][k] = v
	}
	var out []SettingState
	for _, scope := range []string{SettingsScopeEnvironment, SettingsScopeManager, SettingsScopeAuthentication} {
		group, ok := groups[scope]
		if !ok {
			continue
		}
		req, err := c.newRequest(ctx, http.MethodPatch, settingsPath(envID, scope), group)
		if err != nil {
			return nil, err
		}
		var snap SettingsSnapshot
		if err := c.do(req, &snap); err != nil {
			return nil, fmt.Errorf("update %s settings: %w", scope, err)
		}
		out = append(out, snap.Settings...)
	}
	return out, nil
}

// -------- Projects --------
type ProjectCreateRequest struct {
	ComposeContent string  `json:"composeContent"`
	EnvContent     *string `json:"envContent,omitempty"`
	Name           string  `json:"name"`
}

// createProjectManifest is the workspace manifest part that the multipart
// project create endpoint requires alongside the project configuration. The
// provider manages compose/env content only and never uploads workspace files,
// so the change set is always empty.
type createProjectManifest struct {
	FileChanges []any `json:"fileChanges"`
}

type ProjectCreateResponse struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Path         string `json:"path"`
	ServiceCount int    `json:"serviceCount"`
	RunningCount int    `json:"runningCount"`
	Status       string `json:"status"`
	IsArchived   bool   `json:"isArchived"`
	ArchivedAt   string `json:"archivedAt,omitempty"`
	CreatedAt    string `json:"createdAt"`
	UpdatedAt    string `json:"updatedAt"`
}

type projectCreateEnvelope struct {
	Success bool                  `json:"success"`
	Data    ProjectCreateResponse `json:"data"`
}

type ProjectUpdateRequest struct {
	ComposeContent *string `json:"composeContent,omitempty"`
	EnvContent     *string `json:"envContent,omitempty"`
	Name           *string `json:"name,omitempty"`
}

type ProjectDetails struct {
	ID               string  `json:"id"`
	Name             string  `json:"name"`
	Path             string  `json:"path"`
	ServiceCount     int     `json:"serviceCount"`
	RunningCount     int     `json:"runningCount"`
	Status           string  `json:"status"`
	IsArchived       bool    `json:"isArchived"`
	IsDiscovered     bool    `json:"isDiscovered,omitempty"`
	RedeployDisabled bool    `json:"redeployDisabled,omitempty"`
	ArchivedAt       string  `json:"archivedAt,omitempty"`
	CreatedAt        string  `json:"createdAt"`
	UpdatedAt        string  `json:"updatedAt"`
	ComposeContent   *string `json:"composeContent,omitempty"`
	EnvContent       *string `json:"envContent,omitempty"`
	IncludeFiles     []struct {
		Path         string `json:"path"`
		RelativePath string `json:"relativePath"`
		Content      string `json:"content"`
	} `json:"includeFiles,omitempty"`
}

type projectDetailsEnvelope struct {
	Success bool           `json:"success"`
	Data    ProjectDetails `json:"data"`
}

type ProjectDestroyOptions struct {
	RemoveFiles   bool `json:"removeFiles"`
	RemoveVolumes bool `json:"removeVolumes"`
}

// ProjectDeployOptions is the optional request body for the project "up"
// (deploy) and "redeploy" endpoints. components/schemas/ProjectDeployOptions
type ProjectDeployOptions struct {
	Build           *bool   `json:"build,omitempty"`
	RecreateVolumes *bool   `json:"recreateVolumes,omitempty"`
	ForceRecreate   *bool   `json:"forceRecreate,omitempty"`
	PullPolicy      *string `json:"pullPolicy,omitempty"`
	RemoveOrphans   *bool   `json:"removeOrphans,omitempty"`
}

func (c *Client) CreateProject(ctx context.Context, envID string, body ProjectCreateRequest) (*ProjectCreateResponse, error) {
	// Project creation is multipart/form-data: a JSON "project" part with the
	// configuration and a JSON "manifest" part with the initial workspace file
	// changes. Both parts are required.
	req, err := c.newMultipartJSONRequest(ctx, http.MethodPost, path.Join("agents", envID, "projects"),
		multipartJSONPart{Name: "project", Value: body},
		multipartJSONPart{Name: "manifest", Value: createProjectManifest{FileChanges: []any{}}},
	)
	if err != nil {
		return nil, err
	}
	var env projectCreateEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

func (c *Client) GetProject(ctx context.Context, envID, projectID string) (*ProjectDetails, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("agents", envID, "projects", projectID), nil)
	if err != nil {
		return nil, err
	}
	var env projectDetailsEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

func (c *Client) UpdateProject(ctx context.Context, envID, projectID string, body ProjectUpdateRequest) (*ProjectDetails, error) {
	req, err := c.newRequest(ctx, http.MethodPatch, path.Join("agents", envID, "projects", projectID), body)
	if err != nil {
		return nil, err
	}
	var env projectDetailsEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// DeployProject POST /agents/{id}/projects/{projectId}/deploy?action=up
func (c *Client) DeployProject(ctx context.Context, envID, projectID string) error {
	return c.UpProject(ctx, envID, projectID, nil)
}

// projectDeployAction runs one of the streamed deploy actions (up, redeploy,
// pull) via POST /agents/{id}/projects/{projectId}/deploy?action=<action>.
func (c *Client) projectDeployAction(ctx context.Context, envID, projectID, action string, opts *ProjectDeployOptions) error {
	var body any
	if opts != nil {
		body = opts
	}
	req, err := c.newRequestWithQuery(ctx, http.MethodPost, path.Join("agents", envID, "projects", projectID, "deploy"),
		url.Values{"action": {action}}, body)
	if err != nil {
		return err
	}
	return c.doStream(req)
}

// projectAction runs one of the non-streamed project actions (down, restart,
// archive, unarchive, updateservices) via
// POST /agents/{id}/projects/{projectId}?action=<action>.
func (c *Client) projectAction(ctx context.Context, envID, projectID, action string) error {
	req, err := c.newRequestWithQuery(ctx, http.MethodPost, path.Join("agents", envID, "projects", projectID),
		url.Values{"action": {action}}, nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

// DestroyProject DELETE /agents/{id}/projects/{projectId}
func (c *Client) DestroyProject(ctx context.Context, envID, projectID string, opts ProjectDestroyOptions) error {
	req, err := c.newRequest(ctx, http.MethodDelete, path.Join("agents", envID, "projects", projectID), opts)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

type projectListPagination struct {
	TotalPages   int `json:"totalPages"`
	TotalItems   int `json:"totalItems"`
	CurrentPage  int `json:"currentPage"`
	ItemsPerPage int `json:"itemsPerPage"`
}

type projectListEnvelope struct {
	Success    bool                  `json:"success"`
	Data       []ProjectDetails      `json:"data"`
	Pagination projectListPagination `json:"pagination"`
}

// ListProjects returns every project in the environment. The result includes
// archived projects (archived=all) and folders Arcane has discovered on disk
// but that are not yet fully registered (these surface in this listing once
// Arcane has scanned the projects directory). It paginates through all pages.
func (c *Client) ListProjects(ctx context.Context, envID string) ([]ProjectDetails, error) {
	const pageSize = 100
	var all []ProjectDetails
	start := 0
	for {
		u := *c.BaseURL
		u.Path = path.Join(c.BaseURL.Path, "agents", envID, "projects")
		q := u.Query()
		q.Set("limit", strconv.Itoa(pageSize))
		q.Set("start", strconv.Itoa(start))
		q.Set("archived", "all")
		u.RawQuery = q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-API-Key", c.APIKey)
		var out projectListEnvelope
		if err := c.do(req, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Data...)
		start += pageSize
		if len(out.Data) == 0 || start >= out.Pagination.TotalItems {
			break
		}
	}
	return all, nil
}

// -------- Swarm Stacks --------
type SwarmStackDeployRequest struct {
	Name             string  `json:"name"`
	ComposeContent   string  `json:"composeContent"`
	EnvContent       *string `json:"envContent,omitempty"`
	Prune            *bool   `json:"prune,omitempty"`
	ResolveImage     *string `json:"resolveImage,omitempty"`
	WithRegistryAuth *bool   `json:"withRegistryAuth,omitempty"`
	OverrideContent  *string `json:"overrideContent,omitempty"`
}

type SwarmStackDeployResponse struct {
	Name string `json:"name"`
}

type SwarmStackInspect struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Services  int64  `json:"services"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
}

type SwarmSyncFile struct {
	RelativePath string `json:"relativePath"`
	Content      string `json:"content"`
}

type SwarmStackSource struct {
	Name            string          `json:"name"`
	ComposeContent  string          `json:"composeContent"`
	EnvContent      string          `json:"envContent,omitempty"`
	OverrideContent string          `json:"overrideContent,omitempty"`
	Files           []SwarmSyncFile `json:"files,omitempty"`
}

type SwarmStackSourceUpdateRequest struct {
	ComposeContent  string  `json:"composeContent"`
	EnvContent      *string `json:"envContent,omitempty"`
	OverrideContent *string `json:"overrideContent,omitempty"`
}

type DockerSwarmVersion struct {
	Index int64 `json:"Index"`
}

type DockerSwarmSecretSpec struct {
	Name string `json:"Name,omitempty"`
	Data string `json:"Data,omitempty"`
	// Labels is required by Arcane v3 (an empty object is fine).
	Labels map[string]string `json:"Labels"`
}

type SwarmSecretSummary struct {
	ID        string                `json:"id"`
	Spec      DockerSwarmSecretSpec `json:"spec"`
	Version   DockerSwarmVersion    `json:"version"`
	CreatedAt string                `json:"createdAt"`
	UpdatedAt string                `json:"updatedAt"`
}

type SwarmSecretCreateRequest struct {
	Spec DockerSwarmSecretSpec `json:"spec"`
}

type swarmStackDeployEnvelope struct {
	Success bool                     `json:"success"`
	Data    SwarmStackDeployResponse `json:"data"`
}

type swarmStackInspectEnvelope struct {
	Success bool              `json:"success"`
	Data    SwarmStackInspect `json:"data"`
}

type swarmStackSourceEnvelope struct {
	Success bool             `json:"success"`
	Data    SwarmStackSource `json:"data"`
}

type swarmSecretEnvelope struct {
	Success bool               `json:"success"`
	Data    SwarmSecretSummary `json:"data"`
}

func (c *Client) DeploySwarmStack(ctx context.Context, envID string, body SwarmStackDeployRequest) (*SwarmStackDeployResponse, error) {
	req, err := c.newRequest(ctx, http.MethodPost, path.Join("agents", envID, "swarm", "stacks"), body)
	if err != nil {
		return nil, err
	}
	var env swarmStackDeployEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

func (c *Client) GetSwarmStack(ctx context.Context, envID, stackName string) (*SwarmStackInspect, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("agents", envID, "swarm", "stacks", stackName), nil)
	if err != nil {
		return nil, err
	}
	var env swarmStackInspectEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

func (c *Client) GetSwarmStackSource(ctx context.Context, envID, stackName string) (*SwarmStackSource, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("agents", envID, "swarm", "stacks", stackName, "source"), nil)
	if err != nil {
		return nil, err
	}
	var env swarmStackSourceEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

func (c *Client) UpdateSwarmStackSource(ctx context.Context, envID, stackName string, body SwarmStackSourceUpdateRequest) (*SwarmStackSource, error) {
	req, err := c.newRequest(ctx, http.MethodPatch, path.Join("agents", envID, "swarm", "stacks", stackName, "source"), body)
	if err != nil {
		return nil, err
	}
	var env swarmStackSourceEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

func (c *Client) DeleteSwarmStack(ctx context.Context, envID, stackName string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, path.Join("agents", envID, "swarm", "stacks", stackName), nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

func EncodeSwarmSecretData(raw string) string {
	return base64.StdEncoding.EncodeToString([]byte(raw))
}

func (c *Client) CreateSwarmSecret(ctx context.Context, envID string, body SwarmSecretCreateRequest) (*SwarmSecretSummary, error) {
	if body.Spec.Labels == nil {
		body.Spec.Labels = map[string]string{}
	}
	req, err := c.newRequest(ctx, http.MethodPost, path.Join("agents", envID, "swarm", "secrets"), body)
	if err != nil {
		return nil, err
	}
	var env swarmSecretEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

func (c *Client) GetSwarmSecret(ctx context.Context, envID, secretID string) (*SwarmSecretSummary, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("agents", envID, "swarm", "secrets", secretID), nil)
	if err != nil {
		return nil, err
	}
	var env swarmSecretEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

func (c *Client) DeleteSwarmSecret(ctx context.Context, envID, secretID string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, path.Join("agents", envID, "swarm", "secrets", secretID), nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

type DockerSwarmConfigSpec struct {
	Name string `json:"Name,omitempty"`
	Data string `json:"Data,omitempty"`
	// Labels is required by Arcane v3 (an empty object is fine).
	Labels map[string]string `json:"Labels"`
}

type SwarmConfigSummary struct {
	ID        string                `json:"id"`
	Spec      DockerSwarmConfigSpec `json:"spec"`
	Version   DockerSwarmVersion    `json:"version"`
	CreatedAt string                `json:"createdAt"`
	UpdatedAt string                `json:"updatedAt"`
}

type SwarmConfigCreateRequest struct {
	Spec DockerSwarmConfigSpec `json:"spec"`
}

type swarmConfigEnvelope struct {
	Success bool               `json:"success"`
	Data    SwarmConfigSummary `json:"data"`
}

func EncodeSwarmConfigData(raw string) string {
	return base64.StdEncoding.EncodeToString([]byte(raw))
}

// DecodeSwarmConfigData reverses EncodeSwarmConfigData. Unlike secrets, the
// config API returns spec.Data on read, so imported configs can recover their
// plaintext content.
func DecodeSwarmConfigData(encoded string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// CreateSwarmConfig POST /agents/{id}/swarm/configs
func (c *Client) CreateSwarmConfig(ctx context.Context, envID string, body SwarmConfigCreateRequest) (*SwarmConfigSummary, error) {
	if body.Spec.Labels == nil {
		body.Spec.Labels = map[string]string{}
	}
	req, err := c.newRequest(ctx, http.MethodPost, path.Join("agents", envID, "swarm", "configs"), body)
	if err != nil {
		return nil, err
	}
	var env swarmConfigEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// GetSwarmConfig GET /agents/{id}/swarm/configs/{configId}
func (c *Client) GetSwarmConfig(ctx context.Context, envID, configID string) (*SwarmConfigSummary, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("agents", envID, "swarm", "configs", configID), nil)
	if err != nil {
		return nil, err
	}
	var env swarmConfigEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// DeleteSwarmConfig DELETE /agents/{id}/swarm/configs/{configId}
func (c *Client) DeleteSwarmConfig(ctx context.Context, envID, configID string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, path.Join("agents", envID, "swarm", "configs", configID), nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

// -------- Notifications --------
type NotificationUpdate struct {
	Provider string         `json:"provider"`
	Enabled  bool           `json:"enabled"`
	Config   map[string]any `json:"config"`
}

type NotificationResponse struct {
	ID       int64          `json:"id"`
	Provider string         `json:"provider"`
	Enabled  bool           `json:"enabled"`
	Config   map[string]any `json:"config"`
}

// Notifications are app-wide in Arcane v3 (no environment).

// UpsertNotification POST /notifications/settings
func (c *Client) UpsertNotification(ctx context.Context, body NotificationUpdate) (*NotificationResponse, error) {
	req, err := c.newRequest(ctx, http.MethodPost, "notifications/settings", body)
	if err != nil {
		return nil, err
	}
	var out NotificationResponse
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetNotification GET /notifications/settings/{provider}
func (c *Client) GetNotification(ctx context.Context, provider string) (*NotificationResponse, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("notifications", "settings", provider), nil)
	if err != nil {
		return nil, err
	}
	var out NotificationResponse
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteNotification DELETE /notifications/settings/{provider}
func (c *Client) DeleteNotification(ctx context.Context, provider string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, path.Join("notifications", "settings", provider), nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

// TestNotification triggers Arcane to send a test message through the configured
// provider: POST /notifications/settings/{provider}?action=test&type=<notifyType>.
func (c *Client) TestNotification(ctx context.Context, provider, notifyType string) error {
	q := url.Values{"action": {"test"}}
	if notifyType != "" {
		q.Set("type", notifyType)
	}
	req, err := c.newRequestWithQuery(ctx, http.MethodPost, path.Join("notifications", "settings", provider), q, nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

// -------- Containers --------
type ContainerCreateRequest struct {
	Name            string                      `json:"name"`
	Image           string                      `json:"image"`
	AutoRemove      *bool                       `json:"autoRemove,omitempty"`
	Command         []string                    `json:"command,omitempty"`
	CPUs            *float64                    `json:"cpus,omitempty"`
	Entrypoint      []string                    `json:"entrypoint,omitempty"`
	Environment     []string                    `json:"environment,omitempty"`
	Memory          *int64                      `json:"memory,omitempty"`
	Networks        []string                    `json:"networks,omitempty"`
	Ports           map[string]string           `json:"ports,omitempty"`
	Privileged      *bool                       `json:"privileged,omitempty"`
	RestartPolicy   *string                     `json:"restartPolicy,omitempty"`
	User            *string                     `json:"user,omitempty"`
	Volumes         []string                    `json:"volumes,omitempty"`
	WorkingDir      *string                     `json:"workingDir,omitempty"`
	Hostname        *string                     `json:"hostname,omitempty"`
	Domainname      *string                     `json:"domainname,omitempty"`
	Labels          map[string]string           `json:"labels,omitempty"`
	TTY             *bool                       `json:"tty,omitempty"`
	AttachStdin     *bool                       `json:"attachStdin,omitempty"`
	AttachStdout    *bool                       `json:"attachStdout,omitempty"`
	AttachStderr    *bool                       `json:"attachStderr,omitempty"`
	OpenStdin       *bool                       `json:"openStdin,omitempty"`
	StdinOnce       *bool                       `json:"stdinOnce,omitempty"`
	NetworkDisabled *bool                       `json:"networkDisabled,omitempty"`
	HostConfig      *ContainerHostConfigCreate  `json:"hostConfig,omitempty"`
	Healthcheck     *ContainerHealthcheckCreate `json:"healthcheck,omitempty"`
}

// ContainerHostConfigCreate is the subset of components/schemas/ContainerHostConfigCreate
// the provider manages.
type ContainerHostConfigCreate struct {
	CapAdd          []string                      `json:"capAdd,omitempty"`
	CapDrop         []string                      `json:"capDrop,omitempty"`
	ReadonlyRootfs  *bool                         `json:"readonlyRootfs,omitempty"`
	PublishAllPorts *bool                         `json:"publishAllPorts,omitempty"`
	MemorySwap      *int64                        `json:"memorySwap,omitempty"`
	CPUShares       *int64                        `json:"cpuShares,omitempty"`
	NetworkMode     *string                       `json:"networkMode,omitempty"`
	RestartPolicy   *ContainerRestartPolicyCreate `json:"restartPolicy,omitempty"`
	Mounts          []ContainerMountCreate        `json:"mounts,omitempty"`
}

// Empty reports whether no host setting is set.
func (h *ContainerHostConfigCreate) Empty() bool {
	return len(h.CapAdd) == 0 && len(h.CapDrop) == 0 && h.ReadonlyRootfs == nil && h.PublishAllPorts == nil &&
		h.MemorySwap == nil && h.CPUShares == nil && h.NetworkMode == nil && h.RestartPolicy == nil && len(h.Mounts) == 0
}

// ContainerRestartPolicyCreate is components/schemas/ContainerRestartPolicyCreate.
type ContainerRestartPolicyCreate struct {
	Name              string `json:"name"`
	MaximumRetryCount int64  `json:"maximumRetryCount,omitempty"`
}

// ContainerMountCreate is components/schemas/ContainerMountCreate.
type ContainerMountCreate struct {
	Type     string `json:"type"`
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"readOnly,omitempty"`
}

// ContainerHealthcheckCreate is components/schemas/ContainerHealthcheckCreate;
// durations are in seconds.
type ContainerHealthcheckCreate struct {
	Test          []string `json:"test,omitempty"`
	Interval      *int64   `json:"interval,omitempty"`
	Timeout       *int64   `json:"timeout,omitempty"`
	Retries       *int64   `json:"retries,omitempty"`
	StartPeriod   *int64   `json:"startPeriod,omitempty"`
	StartInterval *int64   `json:"startInterval,omitempty"`
}

type ContainerCreated struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Image   string `json:"image"`
	Status  string `json:"status"`
	Created string `json:"created"`
}

type containerCreatedEnvelope struct {
	Success bool             `json:"success"`
	Data    ContainerCreated `json:"data"`
}

type ContainerDetails struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Image            string `json:"image"`
	Created          string `json:"created"`
	Status           string `json:"status"`
	RedeployDisabled bool   `json:"redeployDisabled,omitempty"`
}

type containerDetailsEnvelope struct {
	Success bool             `json:"success"`
	Data    ContainerDetails `json:"data"`
}

func (c *Client) CreateContainer(ctx context.Context, envID string, body ContainerCreateRequest) (*ContainerCreated, error) {
	req, err := c.newRequest(ctx, http.MethodPost, path.Join("agents", envID, "containers"), body)
	if err != nil {
		return nil, err
	}
	var env containerCreatedEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

func (c *Client) GetContainer(ctx context.Context, envID, containerID string) (*ContainerDetails, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("agents", envID, "containers", containerID), nil)
	if err != nil {
		return nil, err
	}
	var env containerDetailsEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

func (c *Client) DeleteContainer(ctx context.Context, envID, containerID string, force, volumes bool) error {
	// These are query parameters per OpenAPI
	p := path.Join("agents", envID, "containers", containerID)
	u := *c.BaseURL
	u.Path = path.Join(c.BaseURL.Path, p)
	q := u.Query()
	if force {
		q.Set("force", "true")
	}
	if volumes {
		q.Set("volumes", "true")
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-API-Key", c.APIKey)
	return c.do(req, nil)
}

// ContainerSummary is a single item from the container listing endpoint. Docker
// reports container names as a list, each prefixed with a leading slash
// (e.g. "/my-container").
type ContainerSummary struct {
	ID    string   `json:"id"`
	Names []string `json:"names"`
	Image string   `json:"image"`
}

type containerListEnvelope struct {
	Success    bool                  `json:"success"`
	Data       []ContainerSummary    `json:"data"`
	Pagination projectListPagination `json:"pagination"`
}

// ListContainers returns every container in the environment, paginating through
// all pages.
func (c *Client) ListContainers(ctx context.Context, envID string) ([]ContainerSummary, error) {
	const pageSize = 100
	var all []ContainerSummary
	start := 0
	for {
		u := *c.BaseURL
		u.Path = path.Join(c.BaseURL.Path, "agents", envID, "containers")
		q := u.Query()
		q.Set("limit", strconv.Itoa(pageSize))
		q.Set("start", strconv.Itoa(start))
		u.RawQuery = q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-API-Key", c.APIKey)
		var out containerListEnvelope
		if err := c.do(req, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Data...)
		start += pageSize
		if len(out.Data) == 0 || start >= out.Pagination.TotalItems {
			break
		}
	}
	return all, nil
}

// -------- Container Registries --------
type CreateContainerRegistryRequest struct {
	URL                string   `json:"url"`
	Username           string   `json:"username"`
	Token              string   `json:"token"`
	Description        *string  `json:"description"`
	Insecure           *bool    `json:"insecure"`
	Enabled            *bool    `json:"enabled"`
	RegistryType       string   `json:"registryType"`
	RepositoryNames    []string `json:"repositoryNames"`
	AWSAccessKeyID     string   `json:"awsAccessKeyId"`
	AWSSecretAccessKey string   `json:"awsSecretAccessKey"`
	AWSRegion          string   `json:"awsRegion"`
}

type UpdateContainerRegistryRequest struct {
	URL                *string   `json:"url"`
	Username           *string   `json:"username"`
	Token              *string   `json:"token"`
	Description        *string   `json:"description"`
	Insecure           *bool     `json:"insecure"`
	Enabled            *bool     `json:"enabled"`
	RegistryType       *string   `json:"registryType"`
	RepositoryNames    *[]string `json:"repositoryNames"`
	AWSAccessKeyID     *string   `json:"awsAccessKeyId"`
	AWSSecretAccessKey *string   `json:"awsSecretAccessKey"`
	AWSRegion          *string   `json:"awsRegion"`
}

type ContainerRegistry struct {
	ID                 string   `json:"id"`
	URL                string   `json:"url"`
	Username           string   `json:"username"`
	Description        string   `json:"description"`
	Insecure           bool     `json:"insecure"`
	Enabled            bool     `json:"enabled"`
	RegistryType       string   `json:"registryType"`
	RepositoryNames    []string `json:"repositoryNames"`
	AWSAccessKeyID     string   `json:"awsAccessKeyId"`
	AWSSecretAccessKey string   `json:"awsSecretAccessKey"`
	AWSRegion          string   `json:"awsRegion"`
	Host               string   `json:"host"`
	Namespace          string   `json:"namespace"`
	CreatedAt          string   `json:"createdAt"`
	UpdatedAt          string   `json:"updatedAt"`
}

type containerRegistryEnvelope struct {
	Success bool              `json:"success"`
	Data    ContainerRegistry `json:"data"`
}

func (c *Client) CreateContainerRegistry(ctx context.Context, body CreateContainerRegistryRequest) (*ContainerRegistry, error) {
	// The API rejects a body without repositoryNames ("expected required
	// property repositoryNames to be present"), so always send an array.
	if body.RepositoryNames == nil {
		body.RepositoryNames = []string{}
	}
	req, err := c.newRequest(ctx, http.MethodPost, "registries", body)
	if err != nil {
		return nil, err
	}
	var env containerRegistryEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

func (c *Client) GetContainerRegistry(ctx context.Context, id string) (*ContainerRegistry, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("registries", id), nil)
	if err != nil {
		return nil, err
	}
	var env containerRegistryEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

func (c *Client) UpdateContainerRegistry(ctx context.Context, id string, body UpdateContainerRegistryRequest) (*ContainerRegistry, error) {
	req, err := c.newRequest(ctx, http.MethodPatch, path.Join("registries", id), body)
	if err != nil {
		return nil, err
	}
	var env containerRegistryEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

func (c *Client) DeleteContainerRegistry(ctx context.Context, id string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, path.Join("registries", id), nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

type ContainerRegistryPullUsage struct {
	AuthMethod    string `json:"authMethod"`
	AuthUsername  string `json:"authUsername,omitempty"`
	CheckedAt     string `json:"checkedAt"`
	DisplayName   string `json:"displayName"`
	Error         string `json:"error,omitempty"`
	Limit         int64  `json:"limit,omitempty"`
	ObservedPulls int64  `json:"observedPulls"`
	Provider      string `json:"provider"`
	Registry      string `json:"registry"`
	RegistryID    string `json:"registryId"`
	Remaining     int64  `json:"remaining,omitempty"`
	Repository    string `json:"repository,omitempty"`
	Source        string `json:"source,omitempty"`
	Used          int64  `json:"used,omitempty"`
	WindowSeconds int64  `json:"windowSeconds,omitempty"`
}

func (c *Client) GetContainerRegistryPullUsage(ctx context.Context) ([]ContainerRegistryPullUsage, error) {
	req, err := c.newRequest(ctx, http.MethodGet, "registries/usage", nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Success bool `json:"success"`
		Data    struct {
			Registries []ContainerRegistryPullUsage `json:"registries"`
		} `json:"data"`
	}
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return out.Data.Registries, nil
}

// -------- Environments --------
// Arcane v3 environments are agent-based: only name and enabled are writable.
// The API URL is derived by the server (agent://<name>) and agents join with an
// enrollment token minted by POST /agents/{id}/deployment. Unknown body
// properties are rejected with 422, so the v2 fields (apiUrl, accessToken,
// isEdge, useApiKey, regenerateApiKey) must not be sent.
type EnvironmentCreateRequest struct {
	Name    *string `json:"name,omitempty"`
	Enabled *bool   `json:"enabled,omitempty"`
}

type EnvironmentUpdateRequest struct {
	Name    *string `json:"name,omitempty"`
	Enabled *bool   `json:"enabled,omitempty"`
}

// EnvironmentAgentMTLSCertificate is components/schemas/AgentMTLSCertificate.
type EnvironmentAgentMTLSCertificate struct {
	CommonName    string `json:"commonName,omitempty"`
	DaysRemaining int64  `json:"daysRemaining,omitempty"`
	Expired       bool   `json:"expired"`
	ExpiresAt     string `json:"expiresAt,omitempty"`
	ExpiringSoon  bool   `json:"expiringSoon"`
}

type Environment struct {
	ID                   string                           `json:"id"`
	APIURL               string                           `json:"apiUrl"`
	Name                 string                           `json:"name"`
	Status               string                           `json:"status"`
	Enabled              bool                             `json:"enabled"`
	Connected            bool                             `json:"connected"`
	AgentInstance        string                           `json:"agentInstance,omitempty"`
	AgentCapabilities    []string                         `json:"agentCapabilities,omitempty"`
	AgentMTLSCertificate *EnvironmentAgentMTLSCertificate `json:"agentMTLSCertificate,omitempty"`
	AgentSecurityMode    string                           `json:"agentSecurityMode,omitempty"`
	AgentSessionID       string                           `json:"agentSessionId,omitempty"`
	AgentTransport       string                           `json:"agentTransport,omitempty"`
}

type environmentEnvelope struct {
	Success bool        `json:"success"`
	Data    Environment `json:"data"`
}

func (c *Client) CreateEnvironment(ctx context.Context, body EnvironmentCreateRequest) (*Environment, error) {
	req, err := c.newRequest(ctx, http.MethodPost, "agents", body)
	if err != nil {
		return nil, err
	}
	var env environmentEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

func (c *Client) GetEnvironment(ctx context.Context, id string) (*Environment, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("agents", id), nil)
	if err != nil {
		return nil, err
	}
	var env environmentEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

func (c *Client) UpdateEnvironment(ctx context.Context, id string, body EnvironmentUpdateRequest) (*Environment, error) {
	req, err := c.newRequest(ctx, http.MethodPatch, path.Join("agents", id), body)
	if err != nil {
		return nil, err
	}
	var env environmentEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

func (c *Client) DeleteEnvironment(ctx context.Context, id string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, path.Join("agents", id), nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

// DownloadEdgeMTLSCA GET /agent/mtls/ca
func (c *Client) DownloadEdgeMTLSCA(ctx context.Context) ([]byte, error) {
	req, err := c.newRequest(ctx, http.MethodGet, "agent/mtls/ca", nil)
	if err != nil {
		return nil, err
	}
	return c.doBytes(req)
}

func (c *Client) DownloadEnvironmentMTLSBundle(ctx context.Context, envID string) ([]byte, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("agents", envID, "deployment", "mtls", "bundle"), nil)
	if err != nil {
		return nil, err
	}
	return c.doBytes(req)
}

func (c *Client) DownloadEnvironmentMTLSFile(ctx context.Context, envID, fileName string) ([]byte, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("agents", envID, "deployment", "mtls", fileName), nil)
	if err != nil {
		return nil, err
	}
	return c.doBytes(req)
}

// Project lifecycle: up/down/redeploy/pull/archive/unarchive

// UpProject POST /agents/{id}/projects/{projectId}/deploy?action=up (streamed).
func (c *Client) UpProject(ctx context.Context, envID, projectID string, opts *ProjectDeployOptions) error {
	return c.projectDeployAction(ctx, envID, projectID, "up", opts)
}

// DownProject POST /agents/{id}/projects/{projectId}?action=down
func (c *Client) DownProject(ctx context.Context, envID, projectID string) error {
	return c.projectAction(ctx, envID, projectID, "down")
}

// RedeployProject POST /agents/{id}/projects/{projectId}/deploy?action=redeploy.
// It takes the same optional body as UpProject and, like it, is streamed in v3.
func (c *Client) RedeployProject(ctx context.Context, envID, projectID string, opts *ProjectDeployOptions) error {
	return c.projectDeployAction(ctx, envID, projectID, "redeploy", opts)
}

// PullProjectImages POST /agents/{id}/projects/{projectId}/deploy?action=pull
func (c *Client) PullProjectImages(ctx context.Context, envID, projectID string) error {
	return c.projectDeployAction(ctx, envID, projectID, "pull", nil)
}

// ArchiveProject POST /agents/{id}/projects/{projectId}?action=archive
func (c *Client) ArchiveProject(ctx context.Context, envID, projectID string) error {
	return c.projectAction(ctx, envID, projectID, "archive")
}

// UnarchiveProject POST /agents/{id}/projects/{projectId}?action=unarchive
func (c *Client) UnarchiveProject(ctx context.Context, envID, projectID string) error {
	return c.projectAction(ctx, envID, projectID, "unarchive")
}

func (c *Client) GetProjectSectionData(ctx context.Context, envID, projectID, section string) (map[string]any, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("agents", envID, "projects", projectID, section), nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Success bool           `json:"success"`
		Data    map[string]any `json:"data"`
	}
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return out.Data, nil
}

// -------- Git Repositories --------
type GitRepositoryCreateRequest struct {
	Name                   string  `json:"name"`
	URL                    string  `json:"url"`
	AuthType               string  `json:"authType"`
	Description            *string `json:"description,omitempty"`
	Enabled                *bool   `json:"enabled,omitempty"`
	SSHHostKeyVerification *string `json:"sshHostKeyVerification,omitempty"`
	SSHKey                 *string `json:"sshKey,omitempty"`
	Token                  *string `json:"token,omitempty"`
	Username               *string `json:"username,omitempty"`
	Provider               *string `json:"provider,omitempty"`
	CommitAuthorName       *string `json:"commitAuthorName,omitempty"`
	CommitAuthorEmail      *string `json:"commitAuthorEmail,omitempty"`
	SigningKey             *string `json:"signingKey,omitempty"`
	SigningKeyPassphrase   *string `json:"signingKeyPassphrase,omitempty"`
}

type GitRepositoryUpdateRequest struct {
	Name                   *string `json:"name,omitempty"`
	URL                    *string `json:"url,omitempty"`
	AuthType               *string `json:"authType,omitempty"`
	Description            *string `json:"description,omitempty"`
	Enabled                *bool   `json:"enabled,omitempty"`
	SSHHostKeyVerification *string `json:"sshHostKeyVerification,omitempty"`
	SSHKey                 *string `json:"sshKey,omitempty"`
	Token                  *string `json:"token,omitempty"`
	Username               *string `json:"username,omitempty"`
	Provider               *string `json:"provider,omitempty"`
	CommitAuthorName       *string `json:"commitAuthorName,omitempty"`
	CommitAuthorEmail      *string `json:"commitAuthorEmail,omitempty"`
	SigningKey             *string `json:"signingKey,omitempty"`
	SigningKeyPassphrase   *string `json:"signingKeyPassphrase,omitempty"`
}

type GitRepository struct {
	ID                     string `json:"id"`
	Name                   string `json:"name"`
	URL                    string `json:"url"`
	AuthType               string `json:"authType"`
	Enabled                bool   `json:"enabled"`
	Username               string `json:"username"`
	Description            string `json:"description"`
	SSHHostKeyVerification string `json:"sshHostKeyVerification"`
	HasSSHKey              bool   `json:"hasSshKey"`
	HasToken               bool   `json:"hasToken"`
	HasSigningKey          bool   `json:"hasSigningKey"`
	Provider               string `json:"provider"`
	CommitAuthorName       string `json:"commitAuthorName"`
	CommitAuthorEmail      string `json:"commitAuthorEmail"`
	CreatedAt              string `json:"createdAt"`
	UpdatedAt              string `json:"updatedAt"`
}

type gitRepositoryEnvelope struct {
	Success bool          `json:"success"`
	Data    GitRepository `json:"data"`
}

func (c *Client) CreateGitRepository(ctx context.Context, body GitRepositoryCreateRequest) (*GitRepository, error) {
	req, err := c.newRequest(ctx, http.MethodPost, "gitops/repositories", body)
	if err != nil {
		return nil, err
	}
	var env gitRepositoryEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

func (c *Client) GetGitRepository(ctx context.Context, id string) (*GitRepository, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("gitops/repositories", id), nil)
	if err != nil {
		return nil, err
	}
	var env gitRepositoryEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

func (c *Client) UpdateGitRepository(ctx context.Context, id string, body GitRepositoryUpdateRequest) (*GitRepository, error) {
	req, err := c.newRequest(ctx, http.MethodPatch, path.Join("gitops/repositories", id), body)
	if err != nil {
		return nil, err
	}
	var env gitRepositoryEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

func (c *Client) DeleteGitRepository(ctx context.Context, id string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, path.Join("gitops/repositories", id), nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

// -------- API Keys --------
// components/schemas/ApikeyPermissionGrant
type ApiKeyPermissionGrant struct {
	Permission    string  `json:"permission"`
	EnvironmentID *string `json:"environmentId,omitempty"`
}

type CreateApiKeyRequest struct {
	Name        string                  `json:"name"`
	Description *string                 `json:"description,omitempty"`
	ExpiresAt   *string                 `json:"expiresAt,omitempty"` // RFC3339 date-time
	Permissions []ApiKeyPermissionGrant `json:"permissions"`         // required, min 1
}

type UpdateApiKeyRequest struct {
	Name        *string                 `json:"name,omitempty"`
	Description *string                 `json:"description,omitempty"`
	ExpiresAt   *string                 `json:"expiresAt,omitempty"` // RFC3339 date-time
	Permissions []ApiKeyPermissionGrant `json:"permissions,omitempty"`
}

type ApiKey struct {
	ID          string                  `json:"id"`
	Name        string                  `json:"name"`
	Description *string                 `json:"description,omitempty"`
	KeyPrefix   string                  `json:"keyPrefix"`
	UserID      string                  `json:"userId"`
	ExpiresAt   *string                 `json:"expiresAt,omitempty"`
	LastUsedAt  *string                 `json:"lastUsedAt,omitempty"`
	IsBootstrap bool                    `json:"isBootstrap"`
	IsStatic    bool                    `json:"isStatic"`
	Permissions []ApiKeyPermissionGrant `json:"permissions,omitempty"`
	CreatedAt   string                  `json:"createdAt"`
	UpdatedAt   *string                 `json:"updatedAt,omitempty"`
}

type ApiKeyCreated struct {
	ID          string                  `json:"id"`
	Name        string                  `json:"name"`
	Description *string                 `json:"description,omitempty"`
	Key         string                  `json:"key"` // Only returned on creation
	KeyPrefix   string                  `json:"keyPrefix"`
	UserID      string                  `json:"userId"`
	ExpiresAt   *string                 `json:"expiresAt,omitempty"`
	IsBootstrap bool                    `json:"isBootstrap"`
	IsStatic    bool                    `json:"isStatic"`
	Permissions []ApiKeyPermissionGrant `json:"permissions,omitempty"`
	CreatedAt   string                  `json:"createdAt"`
	UpdatedAt   *string                 `json:"updatedAt,omitempty"`
}

type apiKeyEnvelope struct {
	Success bool   `json:"success"`
	Data    ApiKey `json:"data"`
}

type apiKeyCreatedEnvelope struct {
	Success bool          `json:"success"`
	Data    ApiKeyCreated `json:"data"`
}

// CreateApiKey POST /apikeys
func (c *Client) CreateApiKey(ctx context.Context, body CreateApiKeyRequest) (*ApiKeyCreated, error) {
	req, err := c.newRequest(ctx, http.MethodPost, "apikeys", body)
	if err != nil {
		return nil, err
	}
	var env apiKeyCreatedEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// GetApiKey GET /apikeys/{id}
func (c *Client) GetApiKey(ctx context.Context, id string) (*ApiKey, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("apikeys", id), nil)
	if err != nil {
		return nil, err
	}
	var env apiKeyEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// UpdateApiKey PATCH /apikeys/{id}
func (c *Client) UpdateApiKey(ctx context.Context, id string, body UpdateApiKeyRequest) (*ApiKey, error) {
	req, err := c.newRequest(ctx, http.MethodPatch, path.Join("apikeys", id), body)
	if err != nil {
		return nil, err
	}
	var env apiKeyEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// DeleteApiKey DELETE /apikeys/{id}
func (c *Client) DeleteApiKey(ctx context.Context, id string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, path.Join("apikeys", id), nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

// -------- Templates --------
type CreateTemplateRequest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Content     string `json:"content"`    // docker-compose.yml content
	EnvContent  string `json:"envContent"` // .env content
}

type UpdateTemplateRequest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Content     string `json:"content"`
	EnvContent  string `json:"envContent"`
}

type Template struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Content     string  `json:"content"`
	EnvContent  *string `json:"envContent,omitempty"`
	IsCustom    bool    `json:"isCustom"`
	IsRemote    bool    `json:"isRemote"`
	RegistryID  *string `json:"registryId,omitempty"`
}

type templateEnvelope struct {
	Success bool     `json:"success"`
	Data    Template `json:"data"`
}

// CreateTemplate POST /templates
func (c *Client) CreateTemplate(ctx context.Context, body CreateTemplateRequest) (*Template, error) {
	req, err := c.newRequest(ctx, http.MethodPost, "templates", body)
	if err != nil {
		return nil, err
	}
	var env templateEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// GetTemplate GET /templates/{id}
func (c *Client) GetTemplate(ctx context.Context, id string) (*Template, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("templates", id), nil)
	if err != nil {
		return nil, err
	}
	var env templateEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// UpdateTemplate PATCH /templates/{id}
func (c *Client) UpdateTemplate(ctx context.Context, id string, body UpdateTemplateRequest) (*Template, error) {
	req, err := c.newRequest(ctx, http.MethodPatch, path.Join("templates", id), body)
	if err != nil {
		return nil, err
	}
	var env templateEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// DeleteTemplate DELETE /templates/{id}
func (c *Client) DeleteTemplate(ctx context.Context, id string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, path.Join("templates", id), nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

// -------- Volumes --------
type CreateVolumeRequest struct {
	Name       string            `json:"name"`
	Driver     *string           `json:"driver,omitempty"`
	DriverOpts map[string]string `json:"options,omitempty"` // v3: renamed driverOpts -> options
	Labels     map[string]string `json:"labels,omitempty"`
}

type Volume struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Driver     string            `json:"driver"`
	Mountpoint string            `json:"mountpoint"`
	Scope      string            `json:"scope"`
	Options    map[string]string `json:"options"`
	Labels     map[string]string `json:"labels"`
	CreatedAt  string            `json:"createdAt"`
	InUse      bool              `json:"inUse"`
	Size       int64             `json:"size"`
	Containers []string          `json:"containers"`
}

type volumeEnvelope struct {
	Success bool   `json:"success"`
	Data    Volume `json:"data"`
}

// CreateVolume POST /agents/{id}/volumes
func (c *Client) CreateVolume(ctx context.Context, envID string, body CreateVolumeRequest) (*Volume, error) {
	req, err := c.newRequest(ctx, http.MethodPost, path.Join("agents", envID, "volumes"), body)
	if err != nil {
		return nil, err
	}
	var env volumeEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// GetVolume GET /agents/{id}/volumes/{volumeName}
func (c *Client) GetVolume(ctx context.Context, envID, volumeName string) (*Volume, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("agents", envID, "volumes", volumeName), nil)
	if err != nil {
		return nil, err
	}
	var env volumeEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// DeleteVolume DELETE /agents/{id}/volumes/{volumeName}
func (c *Client) DeleteVolume(ctx context.Context, envID, volumeName string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, path.Join("agents", envID, "volumes", volumeName), nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

// -------- Volume Backups --------
type VolumeBackup struct {
	ID                string  `json:"id"`
	VolumeName        string  `json:"volumeName"`
	Size              int64   `json:"size"`
	Status            string  `json:"status"`
	Trigger           string  `json:"trigger"`
	Destination       string  `json:"destination"`
	Format            string  `json:"format"`
	Type              string  `json:"type"`
	Error             string  `json:"error"`
	PolicyID          string  `json:"policyId"`
	S3DestinationID   string  `json:"s3DestinationId"`
	S3DestinationName string  `json:"s3DestinationName"`
	RemoteAvailable   bool    `json:"remoteAvailable"`
	CreatedAt         string  `json:"createdAt"`
	UpdatedAt         *string `json:"updatedAt,omitempty"`
}

// CreateVolumeBackupRequest is the optional body of a manual volume backup.
// components/schemas/CreateVolumeBackupRequest
type CreateVolumeBackupRequest struct {
	Destination     string `json:"destination,omitempty"`
	PolicyID        string `json:"policyId,omitempty"`
	S3DestinationID string `json:"s3DestinationId,omitempty"`
}

type volumeBackupEnvelope struct {
	Success bool         `json:"success"`
	Data    VolumeBackup `json:"data"`
}

type Pagination struct {
	CurrentPage     int64  `json:"currentPage"`
	ItemsPerPage    int64  `json:"itemsPerPage"`
	TotalItems      int64  `json:"totalItems"`
	TotalPages      int64  `json:"totalPages"`
	GrandTotalItems *int64 `json:"grandTotalItems,omitempty"`
}

type volumeBackupListEnvelope struct {
	Success    bool           `json:"success"`
	Data       []VolumeBackup `json:"data"`
	Pagination Pagination     `json:"pagination"`
}

// CreateVolumeBackup POST /agents/{id}/volumes/{volumeName}/backups
func (c *Client) CreateVolumeBackup(ctx context.Context, envID, volumeName string, body *CreateVolumeBackupRequest) (*VolumeBackup, error) {
	var payload any
	if body != nil {
		payload = body
	}
	req, err := c.newRequest(ctx, http.MethodPost, path.Join("agents", envID, "volumes", volumeName, "backups"), payload)
	if err != nil {
		return nil, err
	}
	var env volumeBackupEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// ListVolumeBackups GET /agents/{id}/volumes/{volumeName}/backups
func (c *Client) ListVolumeBackups(ctx context.Context, envID, volumeName string) ([]VolumeBackup, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("agents", envID, "volumes", volumeName, "backups"), nil)
	if err != nil {
		return nil, err
	}
	var env volumeBackupListEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return env.Data, nil
}

// DeleteVolumeBackup DELETE /agents/{id}/volumes/backups/{backupId}
func (c *Client) DeleteVolumeBackup(ctx context.Context, envID, backupID string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, path.Join("agents", envID, "volumes", "backups", backupID), nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

// -------- Networks --------
type NetworkCreateOptions struct {
	Driver         *string           `json:"driver,omitempty"`
	Attachable     *bool             `json:"attachable,omitempty"`
	Internal       *bool             `json:"internal,omitempty"`
	EnableIPv6     *bool             `json:"enableIPv6,omitempty"`
	CheckDuplicate *bool             `json:"checkDuplicate,omitempty"`
	Ingress        *bool             `json:"ingress,omitempty"`
	Labels         map[string]string `json:"labels,omitempty"`
	Options        map[string]string `json:"options,omitempty"`
	IPAM           *NetworkIPAM      `json:"ipam,omitempty"`
}

// NetworkIPAM is the IP address management of a network.
// components/schemas/NetworkIPAM
type NetworkIPAM struct {
	Driver  string              `json:"driver,omitempty"`
	Options map[string]string   `json:"options,omitempty"`
	Config  []NetworkIPAMConfig `json:"config,omitempty"`
}

// NetworkIPAMConfig is one IPAM pool. components/schemas/NetworkIPAMConfig
type NetworkIPAMConfig struct {
	Subnet     string            `json:"subnet,omitempty"`
	IPRange    string            `json:"ipRange,omitempty"`
	Gateway    string            `json:"gateway,omitempty"`
	AuxAddress map[string]string `json:"auxAddress,omitempty"`
}

type NetworkCreateRequest struct {
	Name    string               `json:"name"`
	Options NetworkCreateOptions `json:"options"`
}

type NetworkCreateResponse struct {
	ID      string  `json:"id"`
	Warning *string `json:"warning,omitempty"`
}

type NetworkInspect struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Driver     string            `json:"driver"`
	Scope      string            `json:"scope"`
	Attachable bool              `json:"attachable"`
	Internal   bool              `json:"internal"`
	EnableIPv4 bool              `json:"enableIPv4"`
	EnableIPv6 bool              `json:"enableIPv6"`
	Labels     map[string]string `json:"labels"`
	Options    map[string]string `json:"options"`
	Created    string            `json:"created"`
}

type networkCreateEnvelope struct {
	Success bool                  `json:"success"`
	Data    NetworkCreateResponse `json:"data"`
}

type networkInspectEnvelope struct {
	Success bool           `json:"success"`
	Data    NetworkInspect `json:"data"`
}

// CreateNetwork POST /agents/{id}/networks
func (c *Client) CreateNetwork(ctx context.Context, envID string, body NetworkCreateRequest) (*NetworkCreateResponse, error) {
	req, err := c.newRequest(ctx, http.MethodPost, path.Join("agents", envID, "networks"), body)
	if err != nil {
		return nil, err
	}
	var env networkCreateEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// GetNetwork GET /agents/{id}/networks/{networkId}
func (c *Client) GetNetwork(ctx context.Context, envID, networkID string) (*NetworkInspect, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("agents", envID, "networks", networkID), nil)
	if err != nil {
		return nil, err
	}
	var env networkInspectEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// DeleteNetwork DELETE /agents/{id}/networks/{networkId}
func (c *Client) DeleteNetwork(ctx context.Context, envID, networkID string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, path.Join("agents", envID, "networks", networkID), nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

// -------- Template Registries --------
type CreateTemplateRegistryRequest struct {
	Name        string `json:"name"`
	URL         string `json:"url"`
	Description string `json:"description"`
	Enabled     bool   `json:"enabled"`
}

type UpdateTemplateRegistryRequest struct {
	Name        string `json:"name"`
	URL         string `json:"url"`
	Description string `json:"description"`
	Enabled     bool   `json:"enabled"`
}

type TemplateRegistry struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	Description string `json:"description"`
	Enabled     bool   `json:"enabled"`
}

type templateRegistryEnvelope struct {
	Success bool             `json:"success"`
	Data    TemplateRegistry `json:"data"`
}

type templateRegistryListEnvelope struct {
	Success bool               `json:"success"`
	Data    []TemplateRegistry `json:"data"`
}

// CreateTemplateRegistry POST /templates/registries
func (c *Client) CreateTemplateRegistry(ctx context.Context, body CreateTemplateRegistryRequest) (*TemplateRegistry, error) {
	req, err := c.newRequest(ctx, http.MethodPost, "templates/registries", body)
	if err != nil {
		return nil, err
	}
	var env templateRegistryEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// GetTemplateRegistry lists template registries and returns the matching ID.
// Arcane v1.19.4 exposes list/create/update/delete, but no get-by-ID endpoint.
func (c *Client) GetTemplateRegistry(ctx context.Context, id string) (*TemplateRegistry, error) {
	req, err := c.newRequest(ctx, http.MethodGet, "templates/registries", nil)
	if err != nil {
		return nil, err
	}
	var env templateRegistryListEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	for i := range env.Data {
		if env.Data[i].ID == id {
			return &env.Data[i], nil
		}
	}
	return nil, fmt.Errorf("arcane API error: 404 Not Found: template registry %q not found", id)
}

// UpdateTemplateRegistry PATCH /templates/registries/{id}
func (c *Client) UpdateTemplateRegistry(ctx context.Context, id string, body UpdateTemplateRegistryRequest) (*TemplateRegistry, error) {
	req, err := c.newRequest(ctx, http.MethodPatch, path.Join("templates/registries", id), body)
	if err != nil {
		return nil, err
	}
	if err := c.do(req, nil); err != nil {
		return nil, err
	}
	return c.GetTemplateRegistry(ctx, id)
}

// DeleteTemplateRegistry DELETE /templates/registries/{id}
func (c *Client) DeleteTemplateRegistry(ctx context.Context, id string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, path.Join("templates/registries", id), nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

// -------- Job Schedules --------
// UpdateJobSchedulesRequest is components/schemas/JobScheduleConfig. v3
// dropped analyticsHeartbeatInterval and gitopsSyncInterval (sending them is a
// 422) and added imageAutoPatchInterval.
type UpdateJobSchedulesRequest struct {
	AutoHealInterval               *string `json:"autoHealInterval,omitempty"`
	AutoUpdateInterval             *string `json:"autoUpdateInterval,omitempty"`
	DockerClientRefreshInterval    *string `json:"dockerClientRefreshInterval,omitempty"`
	EnvironmentHealthInterval      *string `json:"environmentHealthInterval,omitempty"`
	EventCleanupInterval           *string `json:"eventCleanupInterval,omitempty"`
	ExpiredSessionsCleanupInterval *string `json:"expiredSessionsCleanupInterval,omitempty"`
	ImageAutoPatchInterval         *string `json:"imageAutoPatchInterval,omitempty"`
	PollingInterval                *string `json:"pollingInterval,omitempty"`
	ScheduledPruneInterval         *string `json:"scheduledPruneInterval,omitempty"`
	VulnerabilityScanInterval      *string `json:"vulnerabilityScanInterval,omitempty"`
}

type JobSchedulesConfig struct {
	AutoHealInterval               string `json:"autoHealInterval"`
	AutoUpdateInterval             string `json:"autoUpdateInterval"`
	DockerClientRefreshInterval    string `json:"dockerClientRefreshInterval"`
	EnvironmentHealthInterval      string `json:"environmentHealthInterval"`
	EventCleanupInterval           string `json:"eventCleanupInterval"`
	ExpiredSessionsCleanupInterval string `json:"expiredSessionsCleanupInterval"`
	ImageAutoPatchInterval         string `json:"imageAutoPatchInterval"`
	PollingInterval                string `json:"pollingInterval"`
	ScheduledPruneInterval         string `json:"scheduledPruneInterval"`
	VulnerabilityScanInterval      string `json:"vulnerabilityScanInterval"`
}

// UpdateJobSchedules PUT /agents/{id}/job-schedules
func (c *Client) UpdateJobSchedules(ctx context.Context, envID string, body UpdateJobSchedulesRequest) (*JobSchedulesConfig, error) {
	req, err := c.newRequest(ctx, http.MethodPatch, path.Join("agents", envID, "jobs", "schedules"), body)
	if err != nil {
		return nil, err
	}
	var out struct {
		Success bool               `json:"success"`
		Data    JobSchedulesConfig `json:"data"`
	}
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out.Data, nil
}

// GetJobSchedules GET /agents/{id}/job-schedules
func (c *Client) GetJobSchedules(ctx context.Context, envID string) (*JobSchedulesConfig, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("agents", envID, "jobs", "schedules"), nil)
	if err != nil {
		return nil, err
	}
	var config JobSchedulesConfig
	if err := c.do(req, &config); err != nil {
		return nil, err
	}
	return &config, nil
}

// -------- GitOps Syncs --------
type GitOpsSyncCreateRequest struct {
	Name                 string  `json:"name"`
	RepositoryID         string  `json:"repositoryId"`
	Branch               string  `json:"branch"`
	ComposePath          string  `json:"composePath"`
	ProjectName          *string `json:"projectName,omitempty"`
	AutoSync             *bool   `json:"autoSync,omitempty"`
	SyncInterval         *int64  `json:"syncInterval,omitempty"`
	MaxSyncBinarySize    *int64  `json:"maxSyncBinarySize,omitempty"`
	MaxSyncFiles         *int64  `json:"maxSyncFiles,omitempty"`
	MaxSyncTotalSize     *int64  `json:"maxSyncTotalSize,omitempty"`
	SyncDirectory        *bool   `json:"syncDirectory,omitempty"`
	PullImageAfterSync   *bool   `json:"pullImageAfterSync,omitempty"`
	RedeployAfterSync    *bool   `json:"redeployAfterSync,omitempty"`
	TargetType           *string `json:"targetType,omitempty"`
	PreDeployScriptPath  *string `json:"preDeployScriptPath,omitempty"`
	PreDeployRunnerImage *string `json:"preDeployRunnerImage,omitempty"`
	PreDeployEnv         *string `json:"preDeployEnv,omitempty"`
	PreDeployExtraMounts *string `json:"preDeployExtraMounts,omitempty"`
	PreDeployTimeoutSec  *int64  `json:"preDeployTimeoutSec,omitempty"`
	PreDeployNetworkMode *string `json:"preDeployNetworkMode,omitempty"`
	// Mode is "deploy" (default), "backup" or "bidirectional". The backup
	// modes push an existing project (ProjectID) to BackupDirectory.
	Mode                *string   `json:"mode,omitempty"`
	ProjectID           *string   `json:"projectId,omitempty"`
	BackupDirectory     *string   `json:"backupDirectory,omitempty"`
	BackupPaths         *[]string `json:"backupPaths,omitempty"`
	BackupOnSave        *bool     `json:"backupOnSave,omitempty"`
	ComposeOverridePath *string   `json:"composeOverridePath,omitempty"`
	EnvContent          *string   `json:"envContent,omitempty"`
}

type GitOpsSyncUpdateRequest struct {
	Name                 *string   `json:"name,omitempty"`
	RepositoryID         *string   `json:"repositoryId,omitempty"`
	Branch               *string   `json:"branch,omitempty"`
	ComposePath          *string   `json:"composePath,omitempty"`
	ProjectName          *string   `json:"projectName,omitempty"`
	AutoSync             *bool     `json:"autoSync,omitempty"`
	SyncInterval         *int64    `json:"syncInterval,omitempty"`
	MaxSyncBinarySize    *int64    `json:"maxSyncBinarySize,omitempty"`
	MaxSyncFiles         *int64    `json:"maxSyncFiles,omitempty"`
	MaxSyncTotalSize     *int64    `json:"maxSyncTotalSize,omitempty"`
	SyncDirectory        *bool     `json:"syncDirectory,omitempty"`
	PullImageAfterSync   *bool     `json:"pullImageAfterSync,omitempty"`
	RedeployAfterSync    *bool     `json:"redeployAfterSync,omitempty"`
	TargetType           *string   `json:"targetType,omitempty"`
	PreDeployScriptPath  *string   `json:"preDeployScriptPath,omitempty"`
	PreDeployRunnerImage *string   `json:"preDeployRunnerImage,omitempty"`
	PreDeployEnv         *string   `json:"preDeployEnv,omitempty"`
	PreDeployExtraMounts *string   `json:"preDeployExtraMounts,omitempty"`
	PreDeployTimeoutSec  *int64    `json:"preDeployTimeoutSec,omitempty"`
	PreDeployNetworkMode *string   `json:"preDeployNetworkMode,omitempty"`
	BackupDirectory      *string   `json:"backupDirectory,omitempty"`
	BackupPaths          *[]string `json:"backupPaths,omitempty"`
	BackupOnSave         *bool     `json:"backupOnSave,omitempty"`
	ComposeOverridePath  *string   `json:"composeOverridePath,omitempty"`
	EnvContent           *string   `json:"envContent,omitempty"`
}

type GitOpsSync struct {
	ID                 string  `json:"id"`
	Name               string  `json:"name"`
	EnvironmentID      string  `json:"environmentId"`
	RepositoryID       string  `json:"repositoryId"`
	Branch             string  `json:"branch"`
	ComposePath        string  `json:"composePath"`
	ProjectName        string  `json:"projectName"`
	ProjectID          *string `json:"projectId,omitempty"`
	AutoSync           bool    `json:"autoSync"`
	SyncInterval       int64   `json:"syncInterval"`
	MaxSyncBinarySize  int64   `json:"maxSyncBinarySize"`
	MaxSyncFiles       int64   `json:"maxSyncFiles"`
	MaxSyncTotalSize   int64   `json:"maxSyncTotalSize"`
	SyncDirectory      bool    `json:"syncDirectory"`
	PullImageAfterSync bool    `json:"pullImageAfterSync"`
	RedeployAfterSync  bool    `json:"redeployAfterSync"`
	TargetType         string  `json:"targetType"`
	Enabled            bool    `json:"enabled"`
	LastSyncAt         *string `json:"lastSyncAt,omitempty"`
	LastSyncCommit     *string `json:"lastSyncCommit,omitempty"`
	LastSyncStatus     *string `json:"lastSyncStatus,omitempty"`
	LastSyncError      *string `json:"lastSyncError,omitempty"`
	// Pre-deploy lifecycle hook configuration. NetworkMode and TimeoutSec
	// always carry server-side defaults ("none", 60) even when never
	// configured; the rest are absent until set.
	PreDeployScriptPath  *string `json:"preDeployScriptPath,omitempty"`
	PreDeployRunnerImage *string `json:"preDeployRunnerImage,omitempty"`
	PreDeployEnv         *string `json:"preDeployEnv,omitempty"`
	PreDeployExtraMounts *string `json:"preDeployExtraMounts,omitempty"`
	PreDeployTimeoutSec  int64   `json:"preDeployTimeoutSec"`
	PreDeployNetworkMode string  `json:"preDeployNetworkMode"`
	// Read-only status of the most recent pre-deploy hook run.
	PreDeployLastRunStatus *string  `json:"preDeployLastRunStatus,omitempty"`
	PreDeployLastRunAt     *string  `json:"preDeployLastRunAt,omitempty"`
	PreDeployLastRunOutput *string  `json:"preDeployLastRunOutput,omitempty"`
	Mode                   string   `json:"mode"`
	BackupDirectory        string   `json:"backupDirectory"`
	BackupPaths            []string `json:"backupPaths"`
	BackupOnSave           bool     `json:"backupOnSave"`
	BackupPending          bool     `json:"backupPending"`
	BackupState            string   `json:"backupState"`
	BackupFailureReason    string   `json:"backupFailureReason"`
	LastBackupAt           *string  `json:"lastBackupAt,omitempty"`
	ComposeOverridePath    string   `json:"composeOverridePath"`
	CreatedAt              string   `json:"createdAt"`
	UpdatedAt              string   `json:"updatedAt"`
}

type gitOpsSyncEnvelope struct {
	Success bool       `json:"success"`
	Data    GitOpsSync `json:"data"`
}

func (c *Client) CreateGitOpsSync(ctx context.Context, envID string, body GitOpsSyncCreateRequest) (*GitOpsSync, error) {
	req, err := c.newRequest(ctx, http.MethodPost, path.Join("agents", envID, "gitops", "syncs"), body)
	if err != nil {
		return nil, err
	}
	var env gitOpsSyncEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	env.Data.EnvironmentID = envID
	return &env.Data, nil
}

func (c *Client) GetGitOpsSync(ctx context.Context, envID, syncID string) (*GitOpsSync, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("agents", envID, "gitops", "syncs", syncID), nil)
	if err != nil {
		return nil, err
	}
	var env gitOpsSyncEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	env.Data.EnvironmentID = envID
	return &env.Data, nil
}

func (c *Client) UpdateGitOpsSync(ctx context.Context, envID, syncID string, body GitOpsSyncUpdateRequest) (*GitOpsSync, error) {
	req, err := c.newRequest(ctx, http.MethodPatch, path.Join("agents", envID, "gitops", "syncs", syncID), body)
	if err != nil {
		return nil, err
	}
	var env gitOpsSyncEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	env.Data.EnvironmentID = envID
	return &env.Data, nil
}

func (c *Client) DeleteGitOpsSync(ctx context.Context, envID, syncID string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, path.Join("agents", envID, "gitops", "syncs", syncID), nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

type gitOpsSyncListEnvelope struct {
	Success    bool                  `json:"success"`
	Data       []GitOpsSync          `json:"data"`
	Pagination projectListPagination `json:"pagination"`
}

// ListGitOpsSyncs returns every GitOps sync in the environment, paginating
// through all pages.
func (c *Client) ListGitOpsSyncs(ctx context.Context, envID string) ([]GitOpsSync, error) {
	const pageSize = 100
	var all []GitOpsSync
	start := 0
	for {
		u := *c.BaseURL
		u.Path = path.Join(c.BaseURL.Path, "agents", envID, "gitops", "syncs")
		q := u.Query()
		q.Set("limit", strconv.Itoa(pageSize))
		q.Set("start", strconv.Itoa(start))
		u.RawQuery = q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-API-Key", c.APIKey)
		var out gitOpsSyncListEnvelope
		if err := c.do(req, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Data...)
		start += pageSize
		if len(out.Data) == 0 || start >= out.Pagination.TotalItems {
			break
		}
	}
	return all, nil
}

// -------- Vulnerability Ignore --------
type VulnerabilityIgnorePayload struct {
	CreatedBy        *string `json:"createdBy,omitempty"`
	ImageID          string  `json:"imageId"`
	InstalledVersion *string `json:"installedVersion,omitempty"`
	PkgName          string  `json:"pkgName"`
	Reason           *string `json:"reason,omitempty"`
	VulnerabilityID  string  `json:"vulnerabilityId"`
}

type IgnoredVulnerability struct {
	ID               string `json:"id"`
	EnvironmentID    string `json:"environmentId"`
	ImageID          string `json:"imageId"`
	VulnerabilityID  string `json:"vulnerabilityId"`
	PkgName          string `json:"pkgName"`
	InstalledVersion string `json:"installedVersion"`
	CreatedBy        string `json:"createdBy"`
	CreatedAt        string `json:"createdAt"`
	Reason           string `json:"reason"`
}

type ignoredVulnerabilityEnvelope struct {
	Success bool                 `json:"success"`
	Data    IgnoredVulnerability `json:"data"`
}

type ignoredVulnerabilityListEnvelope struct {
	Success    bool                   `json:"success"`
	Data       []IgnoredVulnerability `json:"data"`
	Pagination Pagination             `json:"pagination"`
}

// IgnoreVulnerability POST /agents/{id}/vulnerabilities/ignore
func (c *Client) IgnoreVulnerability(ctx context.Context, envID string, body VulnerabilityIgnorePayload) (*IgnoredVulnerability, error) {
	req, err := c.newRequest(ctx, http.MethodPost, path.Join("agents", envID, "vulnerabilities", "ignored"), body)
	if err != nil {
		return nil, err
	}
	var env ignoredVulnerabilityEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// ListIgnoredVulnerabilities GET /agents/{id}/vulnerabilities/ignored
func (c *Client) ListIgnoredVulnerabilities(ctx context.Context, envID string) ([]IgnoredVulnerability, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("agents", envID, "vulnerabilities", "ignored"), nil)
	if err != nil {
		return nil, err
	}
	var env ignoredVulnerabilityListEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return env.Data, nil
}

// UnignoreVulnerability DELETE /agents/{id}/vulnerabilities/ignore/{ignoreId}
func (c *Client) UnignoreVulnerability(ctx context.Context, envID, ignoreID string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, path.Join("agents", envID, "vulnerabilities", "ignored", ignoreID), nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

// -------- Additional Read Models (Data Sources) --------
type DeploymentSnippet struct {
	DockerRun       string                 `json:"dockerRun"`
	DockerCompose   string                 `json:"dockerCompose"`
	EnrollmentToken string                 `json:"enrollmentToken"`
	MTLS            *DeploymentSnippetMTLS `json:"mtls,omitempty"`
}

type DeploymentSnippetMTLS struct {
	DockerRun     string                  `json:"dockerRun"`
	DockerCompose string                  `json:"dockerCompose"`
	Files         []DeploymentSnippetFile `json:"files"`
	HostDirHint   string                  `json:"hostDirHint"`
}

type DeploymentSnippetFile struct {
	ContainerPath string `json:"containerPath"`
	Content       string `json:"content,omitempty"`
	DownloadURL   string `json:"downloadUrl,omitempty"`
	Name          string `json:"name"`
	Permissions   string `json:"permissions"`
	Sensitive     bool   `json:"sensitive,omitempty"`
}

type deploymentSnippetEnvelope struct {
	Success bool              `json:"success"`
	Data    DeploymentSnippet `json:"data"`
}

// GetDeploymentSnippet POST /agents/{id}/deployment. In v3 every call mints a
// new single-use enrollment token that the returned snippets embed.
func (c *Client) GetDeploymentSnippet(ctx context.Context, envID string) (*DeploymentSnippet, error) {
	req, err := c.newRequest(ctx, http.MethodPost, path.Join("agents", envID, "deployment"), nil)
	if err != nil {
		return nil, err
	}
	var out deploymentSnippetEnvelope
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out.Data, nil
}

type BackupHasPathResponse struct {
	Exists bool `json:"exists"`
}

type backupHasPathEnvelope struct {
	Success bool                  `json:"success"`
	Data    BackupHasPathResponse `json:"data"`
}

func (c *Client) ListVolumeBackupFiles(ctx context.Context, envID, backupID string) ([]string, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("agents", envID, "volumes", "backups", backupID, "files"), nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Success bool     `json:"success"`
		Data    []string `json:"data"`
	}
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return out.Data, nil
}

func (c *Client) VolumeBackupHasPath(ctx context.Context, envID, backupID, checkPath string) (bool, error) {
	p := path.Join("agents", envID, "volumes", "backups", backupID, "files", "exists")
	u := *c.BaseURL
	u.Path = path.Join(c.BaseURL.Path, p)
	q := u.Query()
	if checkPath != "" {
		q.Set("path", checkPath)
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-API-Key", c.APIKey)
	var out backupHasPathEnvelope
	if err := c.do(req, &out); err != nil {
		return false, err
	}
	return out.Data.Exists, nil
}

type ImageSummary struct {
	ID          string `json:"id"`
	Repo        string `json:"repo"`
	Tag         string `json:"tag"`
	Created     int64  `json:"created"`
	Size        int64  `json:"size"`
	VirtualSize int64  `json:"virtualSize"`
	InUse       bool   `json:"inUse"`
}

type imageListEnvelope struct {
	Success    bool           `json:"success"`
	Data       []ImageSummary `json:"data"`
	Pagination Pagination     `json:"pagination"`
}

func (c *Client) ListImages(ctx context.Context, envID string) ([]ImageSummary, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("agents", envID, "images"), nil)
	if err != nil {
		return nil, err
	}
	var out imageListEnvelope
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return out.Data, nil
}

type ImageDetail struct {
	ID           string   `json:"id"`
	RepoTags     []string `json:"repoTags"`
	RepoDigests  []string `json:"repoDigests"`
	Comment      string   `json:"comment"`
	Created      string   `json:"created"`
	Author       string   `json:"author"`
	Architecture string   `json:"architecture"`
	OS           string   `json:"os"`
	Size         int64    `json:"size"`
}

type imageDetailEnvelope struct {
	Success bool        `json:"success"`
	Data    ImageDetail `json:"data"`
}

func (c *Client) GetImage(ctx context.Context, envID, imageID string) (*ImageDetail, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("agents", envID, "images", imageID), nil)
	if err != nil {
		return nil, err
	}
	var out imageDetailEnvelope
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out.Data, nil
}

type JobStatus struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Description    string `json:"description"`
	Category       string `json:"category"`
	Schedule       string `json:"schedule"`
	Enabled        bool   `json:"enabled"`
	ManagerOnly    bool   `json:"managerOnly"`
	IsContinuous   bool   `json:"isContinuous"`
	CanRunManually bool   `json:"canRunManually"`
	NextRun        string `json:"nextRun"`
}

type JobsListResponse struct {
	IsAgent bool        `json:"isAgent"`
	Jobs    []JobStatus `json:"jobs"`
}

func (c *Client) ListJobs(ctx context.Context, envID string) (*JobsListResponse, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("agents", envID, "jobs"), nil)
	if err != nil {
		return nil, err
	}
	var out JobsListResponse
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

type Category struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Icon        string   `json:"icon"`
	URL         string   `json:"url"`
	Keywords    []string `json:"keywords"`
}

func (c *Client) GetSettingsCategories(ctx context.Context) ([]Category, error) {
	req, err := c.newRequest(ctx, http.MethodGet, "settings/categories", nil)
	if err != nil {
		return nil, err
	}
	var out []Category
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return out, nil
}

type GitBranch struct {
	Name      string `json:"name"`
	IsDefault bool   `json:"isDefault"`
}

type gitBranchesEnvelope struct {
	Success bool `json:"success"`
	Data    struct {
		Branches []GitBranch `json:"branches"`
	} `json:"data"`
}

func (c *Client) ListGitRepositoryBranches(ctx context.Context, repoID string) ([]GitBranch, error) {
	req, err := c.newRequest(ctx, http.MethodGet, path.Join("gitops", "repositories", repoID, "branches"), nil)
	if err != nil {
		return nil, err
	}
	var out gitBranchesEnvelope
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return out.Data.Branches, nil
}

type GitFileTreeNode struct {
	Name     string            `json:"name"`
	Path     string            `json:"path"`
	Type     string            `json:"type"`
	Size     int64             `json:"size,omitempty"`
	Children []GitFileTreeNode `json:"children,omitempty"`
}

type GitBrowseResponse struct {
	Path  string            `json:"path"`
	Files []GitFileTreeNode `json:"files"`
}

type gitBrowseEnvelope struct {
	Success bool              `json:"success"`
	Data    GitBrowseResponse `json:"data"`
}

// BrowseGitRepositoryFiles GET /gitops/repositories/{id}/files. v3 requires a
// branch; when none is given the repository's default branch is used.
func (c *Client) BrowseGitRepositoryFiles(ctx context.Context, repoID, branch, browsePath string) (*GitBrowseResponse, error) {
	if branch == "" {
		branches, err := c.ListGitRepositoryBranches(ctx, repoID)
		if err != nil {
			return nil, fmt.Errorf("resolving default branch: %w", err)
		}
		for _, b := range branches {
			if b.IsDefault {
				branch = b.Name
				break
			}
		}
		if branch == "" && len(branches) > 0 {
			branch = branches[0].Name
		}
	}
	p := path.Join("gitops", "repositories", repoID, "files")
	u := *c.BaseURL
	u.Path = path.Join(c.BaseURL.Path, p)
	q := u.Query()
	if branch != "" {
		q.Set("branch", branch)
	}
	if browsePath != "" {
		q.Set("path", browsePath)
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-API-Key", c.APIKey)
	var out gitBrowseEnvelope
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out.Data, nil
}

type DefaultTemplatesResponse struct {
	ComposeTemplate string `json:"composeTemplate"`
	EnvTemplate     string `json:"envTemplate"`
}

type defaultTemplatesEnvelope struct {
	Success bool                     `json:"success"`
	Data    DefaultTemplatesResponse `json:"data"`
}

func (c *Client) GetDefaultTemplates(ctx context.Context) (*DefaultTemplatesResponse, error) {
	req, err := c.newRequest(ctx, http.MethodGet, "templates/default", nil)
	if err != nil {
		return nil, err
	}
	var out defaultTemplatesEnvelope
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out.Data, nil
}

// TemplateVariable is a global variable (components/schemas/GlobalVariable).
// Secret values are redacted by the API.
type TemplateVariable struct {
	ID                   string   `json:"id,omitempty"`
	Key                  string   `json:"key"`
	Value                string   `json:"value"`
	IsSecret             bool     `json:"isSecret,omitempty"`
	AllEnvironments      bool     `json:"allEnvironments,omitempty"`
	EnvironmentIDs       []string `json:"environmentIds,omitempty"`
	InjectIntoContainers bool     `json:"injectIntoContainers,omitempty"`
	CreatedAt            string   `json:"createdAt,omitempty"`
}

// GetTemplateVariables GET /variables (global variables, v3).
func (c *Client) GetTemplateVariables(ctx context.Context) ([]TemplateVariable, error) {
	req, err := c.newRequest(ctx, http.MethodGet, "variables", nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Success bool               `json:"success"`
		Data    []TemplateVariable `json:"data"`
	}
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return out.Data, nil
}

// GlobalVariableRequest is the create/update body of a global variable.
// Nil fields are left out, so an update keeps them (a secret's value too).
// components/schemas/GlobalVariable
type GlobalVariableRequest struct {
	Key                  *string   `json:"key,omitempty"`
	Value                *string   `json:"value,omitempty"`
	IsSecret             *bool     `json:"isSecret,omitempty"`
	AllEnvironments      *bool     `json:"allEnvironments,omitempty"`
	EnvironmentIDs       *[]string `json:"environmentIds,omitempty"`
	InjectIntoContainers *bool     `json:"injectIntoContainers,omitempty"`
}

type globalVariableMutationEnvelope struct {
	Data struct {
		Variable TemplateVariable `json:"variable"`
	} `json:"data"`
}

// CreateGlobalVariable POST /variables
func (c *Client) CreateGlobalVariable(ctx context.Context, body GlobalVariableRequest) (*TemplateVariable, error) {
	req, err := c.newRequest(ctx, http.MethodPost, "variables", body)
	if err != nil {
		return nil, err
	}
	var env globalVariableMutationEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data.Variable, nil
}

// UpdateGlobalVariable PATCH /variables/{id}
func (c *Client) UpdateGlobalVariable(ctx context.Context, id string, body GlobalVariableRequest) (*TemplateVariable, error) {
	req, err := c.newRequest(ctx, http.MethodPatch, path.Join("variables", id), body)
	if err != nil {
		return nil, err
	}
	var env globalVariableMutationEnvelope
	if err := c.do(req, &env); err != nil {
		return nil, err
	}
	return &env.Data.Variable, nil
}

// DeleteGlobalVariable DELETE /variables/{id}
func (c *Client) DeleteGlobalVariable(ctx context.Context, id string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, path.Join("variables", id), nil)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

// GetGlobalVariable finds a global variable by ID. Arcane has no endpoint for
// a single variable, so it lists them; a missing one is a 404 error.
func (c *Client) GetGlobalVariable(ctx context.Context, id string) (*TemplateVariable, error) {
	vars, err := c.GetTemplateVariables(ctx)
	if err != nil {
		return nil, err
	}
	for i := range vars {
		if vars[i].ID == id {
			return &vars[i], nil
		}
	}
	return nil, fmt.Errorf("arcane API error: 404 Not Found: global variable %q not found", id)
}

// GetPublicSettings GET /agents/{id}/settings/public
func (c *Client) GetPublicSettings(ctx context.Context, envID string) (map[string]string, error) {
	snap, err := c.getSettingsSnapshot(ctx, path.Join("agents", envID, "settings", "public"))
	if err != nil {
		return nil, err
	}
	res := make(map[string]string, len(snap.Settings))
	for _, s := range snap.Settings {
		res[s.Key] = s.Value
	}
	return res, nil
}
