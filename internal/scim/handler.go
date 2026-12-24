package scim

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	protocol "github.com/elimity-com/scim"
	protocolErrors "github.com/elimity-com/scim/errors"
	"github.com/elimity-com/scim/optional"
	"github.com/elimity-com/scim/schema"
	"github.com/scim2/filter-parser/v2"

	"github.com/Busnes-app/kycalendar/internal/access"
	"github.com/Busnes-app/kycalendar/internal/config"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

type Server struct {
	config   config.SCIMConfig
	protocol http.Handler
	users    *userResourceHandler
	groups   *groupResourceHandler
}

func NewServer(st store.Store, cfg config.SCIMConfig, appURL string) *Server {
	userHandler := &userResourceHandler{store: st}
	groupHandler := &groupResourceHandler{store: st}
	server, err := protocol.NewServer(&protocol.ServerArgs{
		ServiceProviderConfig: &protocol.ServiceProviderConfig{
			DocumentationURI: optional.NewString("https://busnes.app/docs/scim"),
			SupportPatch:     true, SupportFiltering: true, MaxResults: 200,
			AuthenticationSchemes: []protocol.AuthenticationScheme{{Type: protocol.AuthenticationTypeOauthBearerToken, Name: "OAuth Bearer Token", Description: "RFC 6750 bearer token", SpecURI: optional.NewString("https://www.rfc-editor.org/rfc/rfc6750"), Primary: true}},
		},
		ResourceTypes: []protocol.ResourceType{
			{ID: optional.NewString("User"), Name: "User", Endpoint: "/Users", Description: optional.NewString("User Account"), Schema: schema.CoreUserSchema(), Handler: userHandler},
			{ID: optional.NewString("Group"), Name: "Group", Endpoint: "/Groups", Description: optional.NewString("Group Resource"), Schema: schema.CoreGroupSchema(), Handler: groupHandler},
		},
	}, protocol.WithBaseURL(strings.TrimRight(appURL, "/")+"/scim/v2"))
	if err != nil {
		return &Server{config: cfg, protocol: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "SCIM initialization failed", http.StatusInternalServerError)
		})}
	}
	return &Server{config: cfg, protocol: server, users: userHandler, groups: groupHandler}
}

// SetIPHasher configures the ephemeral keyed IP hasher recorded on SCIM refusal audit rows.
// Call before serving requests.
func (s *Server) SetIPHasher(fn func(*http.Request) string) {
	if s.users != nil {
		s.users.hashIP = fn
	}
	if s.groups != nil {
		s.groups.hashIP = fn
	}
}

// SetBeforeDelete registers a hook that runs before DeleteSCIMUser (e.g. closing video meetings).
func (s *Server) SetBeforeDelete(fn func(ctx context.Context, userID string) error) {
	if s.users != nil {
		s.users.beforeDelete = fn
	}
}

// RegisterRoutes mounts the SCIM endpoints through handle, which records them.
func (s *Server) RegisterRoutes(handle func(pattern string, h http.Handler)) {
	h := http.StripPrefix("/scim", s.protocol)
	handle("/scim/v2", h)
	handle("/scim/v2/", h)
}

func (s *Server) AuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/scim/v2") {
			next.ServeHTTP(w, r)
			return
		}
		if !s.config.Enabled {
			writeAuthError(w, http.StatusForbidden, "SCIM provisioning is disabled")
			return
		}
		parts := strings.Fields(r.Header.Get("Authorization"))
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || !constantTimeEqual(parts[1], s.config.BearerToken) {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			writeAuthError(w, http.StatusUnauthorized, "Invalid or missing bearer token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func constantTimeEqual(a, b string) bool {
	return len(a) == len(b) && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func writeAuthError(w http.ResponseWriter, status int, detail string) {
	w.Header().Set("Content-Type", "application/scim+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(protocolErrors.ScimError{Status: status, Detail: detail})
}

// Scope is every account SCIM reaches: KyIdentity's providers (a SCIM row is signed in by a
// KyIdentity login with its sub) bound to the stored sign-in binding, the rows a create under it
// makes or adopts. Another binding's rows, an OIDC login's included, are another directory's.
func Scope(ctx context.Context, settings store.SettingsStore) (store.SCIMScope, error) {
	bound, err := sso.Bound(ctx, settings)
	return store.SCIMScope{Issuer: bound, Providers: sso.AccountProviders(sso.KindKyIdentity)}, err
}

type userResourceHandler struct {
	store        store.Store
	hashIP       func(*http.Request) string
	beforeDelete func(ctx context.Context, userID string) error
}

func (h *userResourceHandler) Create(r *http.Request, attrs protocol.ResourceAttributes) (protocol.Resource, error) {
	res, err := h.adoptOrCreate(r, attrs)
	if errors.Is(err, store.ErrSubjectExists) { // a first sign-in was faster: adopt its account
		res, err = h.adoptOrCreate(r, attrs)
	}
	if errors.Is(err, store.ErrSubjectExists) { // SCIM made it before
		return protocol.Resource{}, refusedUser(r, h.store, h.hashIP, "", "name_taken", protocolErrors.ScimErrorUniqueness)
	}
	return res, err
}

func (h *userResourceHandler) adoptOrCreate(r *http.Request, attrs protocol.ResourceAttributes) (protocol.Resource, error) {
	username, _ := attrs["userName"].(string)
	// A new row belongs to the current binding; replace and patch never move it to another.
	scope, err := Scope(r.Context(), h.store.Settings())
	if err != nil {
		return protocol.Resource{}, err
	}
	// KyIdentity's externalId is the KySignOn sub: a user who signed in first is this user, if
	// they signed in through the bound issuer. Another issuer's row is never adopted (409).
	if ext := stringValue(attrs, "externalId", ""); ext != "" {
		existing, err := h.store.Users().GetUserBySSO(r.Context(), "kysignon", ext)
		if err == nil && !scope.Contains(existing) {
			return protocol.Resource{}, refusedUser(r, h.store, h.hashIP, existing.ID, "other_binding", protocolErrors.ScimErrorUniqueness)
		}
		if err == nil {
			res, err := h.Replace(r, existing.ID, attrs)
			if err == nil {
				_ = h.store.Audit().LogAudit(r.Context(), &store.AuditRecord{UserID: existing.ID, Action: "scim.user.adopt", Resource: existing.ID})
			}
			return res, err
		}
		if !errors.Is(err, store.ErrNotFound) {
			return protocol.Resource{}, err
		}
	}
	user := &store.User{ID: "usr_" + crypto.RandomHex(12), Username: username, Email: primaryValue(attrs["emails"]), DisplayName: stringValue(attrs, "displayName", username), Role: roleFromSCIM(attrs["roles"]), Status: statusFromActive(attrs), SSOProvider: "scim", SSOSubject: stringValue(attrs, "externalId", ""), SSOIssuer: scope.Issuer}
	if user.Status == "active" && user.SSOSubject != "" { // what SCIM says now is newer than any removal
		now := time.Now()
		if err := h.store.Users().ReviveUnknownSubject(r.Context(), scope.Issuer, user.SSOSubject, store.DirectoryOrder{Revision: now.Unix(), Signed: now}); err != nil {
			return protocol.Resource{}, err
		}
	}
	if err := h.store.Users().CreateUser(r.Context(), user); err != nil {
		if errors.Is(err, store.ErrSubjectExists) {
			return protocol.Resource{}, err
		}
		if errors.Is(err, store.ErrAlreadyExists) {
			return protocol.Resource{}, refusedUser(r, h.store, h.hashIP, "", "name_taken", protocolErrors.ScimErrorUniqueness)
		}
		return protocol.Resource{}, scimStoreError(err, user.ID)
	}
	_ = h.store.Audit().LogAudit(r.Context(), &store.AuditRecord{UserID: user.ID, Action: "scim.user.create", Resource: user.ID})
	return userResource(user), nil
}

// scimUser loads an account in SCIM's scope with the scope. Any other account (a local one, an
// OIDC login's, another binding's) is not this IdP's: it reads as missing, so a reconciling IdP
// never demotes, disables or deletes it.
func (h *userResourceHandler) scimUser(r *http.Request, id string) (*store.User, store.SCIMScope, error) {
	scope, err := Scope(r.Context(), h.store.Settings())
	if err != nil {
		return nil, scope, err
	}
	user, err := h.store.Users().GetUserByID(r.Context(), id)
	if err == nil && !scope.Contains(user) {
		err = store.ErrNotFound
	}
	if err != nil {
		return nil, scope, scimStoreError(err, id)
	}
	return user, scope, nil
}

func (h *userResourceHandler) Get(r *http.Request, id string) (protocol.Resource, error) {
	user, _, err := h.scimUser(r, id)
	if err != nil {
		return protocol.Resource{}, err
	}
	return userResource(user), nil
}

// eqFilter is the one filter shape IdPs send to look a resource up: `<attr> eq "<value>"`, the
// value escaping `"` and `\` with a backslash.
var eqFilter = regexp.MustCompile(`^\s*([A-Za-z][\w.]*)\s+(?i:eq)\s+"((?:[^"\\]|\\.)*)"\s*$`)

const maxFilterValue = 1024

// parseEqFilter reads an eq filter; anything else, an escape other than `\"` or `\\`, or a
// value over maxFilterValue bytes is invalidFilter.
func parseEqFilter(raw string) (attr, value string, err error) {
	m := eqFilter.FindStringSubmatch(raw)
	if m == nil {
		return "", "", protocolErrors.ScimErrorInvalidFilter
	}
	var b strings.Builder
	for i := 0; i < len(m[2]); i++ {
		c := m[2][i]
		if c == '\\' {
			i++
			if c = m[2][i]; c != '"' && c != '\\' {
				return "", "", protocolErrors.ScimErrorInvalidFilter
			}
		}
		b.WriteByte(c)
	}
	if b.Len() > maxFilterValue {
		return "", "", protocolErrors.ScimErrorInvalidFilter
	}
	return m[1], b.String(), nil
}

var filterFields = map[string]store.UserField{
	"username":     store.UserFieldUsername,
	"emails.value": store.UserFieldEmail,
	"emails":       store.UserFieldEmail,
	"email":        store.UserFieldEmail,
	"displayname":  store.UserFieldDisplayName,
}

func (h *userResourceHandler) GetAll(r *http.Request, params protocol.ListRequestParams) (protocol.Page, error) {
	scope, err := Scope(r.Context(), h.store.Settings())
	if err != nil {
		return protocol.Page{}, err
	}
	filter := store.UserFilter{SCIM: &scope}
	if raw := r.URL.Query().Get("filter"); raw != "" {
		attr, value, err := parseEqFilter(raw)
		if err != nil {
			return protocol.Page{}, err
		}
		field, ok := filterFields[strings.ToLower(attr)]
		if !ok && !strings.EqualFold(attr, "externalId") {
			return protocol.Page{}, protocolErrors.ScimErrorInvalidFilter
		}
		filter.Field, filter.Value = field, value
		if strings.EqualFold(attr, "externalId") {
			// KyIdentity's lookup of the account it provisions: its user ID is the sub. Exact.
			filter.Field = store.UserFieldSSOSubject
		}
	}
	users, total, err := h.store.Users().ListUsers(r.Context(), params.StartIndex-1, params.Count, filter)
	if err != nil {
		return protocol.Page{}, err
	}
	resources := make([]protocol.Resource, 0, len(users))
	for _, user := range users {
		resources = append(resources, userResource(user))
	}
	return protocol.Page{TotalResults: total, Resources: resources}, nil
}

func (h *userResourceHandler) Replace(r *http.Request, id string, attrs protocol.ResourceAttributes) (protocol.Resource, error) {
	user, scope, err := h.scimUser(r, id)
	if err != nil {
		return protocol.Resource{}, err
	}
	expectedRole, expectedStatus := user.Role, user.Status
	user.Username, _ = attrs["userName"].(string)
	user.Email = primaryValue(attrs["emails"])
	user.DisplayName = stringValue(attrs, "displayName", user.Username)
	user.Role = roleFromSCIM(attrs["roles"]) // PUT replaces: no roles means no admin grant
	user.Status = statusFromActive(attrs)
	return h.saveAndRead(r, scope, user, expectedRole, expectedStatus)
}

func (h *userResourceHandler) Delete(r *http.Request, id string) error {
	scope, err := Scope(r.Context(), h.store.Settings())
	if err != nil {
		return err
	}
	if h.beforeDelete != nil {
		// Durably deactivate the in-scope account first so no concurrent write can open a new
		// video meeting while beforeDelete sends KyMessages DELETE requests.
		if err := h.store.Users().RevokeSCIMUser(r.Context(), scope, id); err != nil {
			return scimStoreError(err, id)
		}
		if err := h.beforeDelete(r.Context(), id); err != nil {
			log.Printf("[SCIM] closing meetings for %q before delete: %s", id, store.LogText(err))
			return protocolErrors.ScimErrorInternal
		}
	}
	return scimStoreError(h.store.Users().DeleteSCIMUser(r.Context(), scope, id), id)
}

func (h *userResourceHandler) Patch(r *http.Request, id string, operations []protocol.PatchOperation) (protocol.Resource, error) {
	user, scope, err := h.scimUser(r, id)
	if err != nil {
		return protocol.Resource{}, err
	}
	expectedRole, expectedStatus := user.Role, user.Status
	for _, op := range operations {
		if op.Path == nil {
			if values, ok := op.Value.(map[string]interface{}); ok && op.Op != protocol.PatchOperationRemove {
				applyUserValues(user, values)
			}
			continue
		}
		// Match on the attribute name, so "urn:...:User:roles" and "roles[value eq ...]" count.
		attr := strings.ToLower(op.Path.AttributePath.AttributeName)
		if op.Op == protocol.PatchOperationRemove {
			if attr == "roles" || attr == "role" {
				user.Role = "user" // the role is single-valued: removing any value removes the grant
			}
			continue
		}
		if op.Path.ValueExpression == nil && op.Path.SubAttribute == nil && op.Path.AttributePath.SubAttribute == nil {
			applyUserValue(user, attr, op.Value)
		}
	}
	return h.saveAndRead(r, scope, user, expectedRole, expectedStatus)
}

// saveAndRead saves user and answers with the account as stored, which a concurrent change may
// have made differ from the request.
func (h *userResourceHandler) saveAndRead(r *http.Request, scope store.SCIMScope, user *store.User, expectedRole, expectedStatus string) (protocol.Resource, error) {
	if err := h.save(r, scope, user, expectedRole, expectedStatus); err != nil {
		if errors.Is(err, store.ErrAccessChanged) {
			return protocol.Resource{}, refusedUser(r, h.store, h.hashIP, user.ID, "access_changed", scimStoreError(err, user.ID))
		}
		return protocol.Resource{}, scimStoreError(err, user.ID)
	}
	stored, err := h.store.Users().GetUserByID(r.Context(), user.ID)
	if err != nil {
		return protocol.Resource{}, scimStoreError(err, user.ID)
	}
	return userResource(stored), nil
}

// save stores user through UpdateSCIMUser against the role and status the handler read: SCIM
// writes only the access it changes; a removal always lands; a grant lands only if nothing changed
// the account since SCIM read it, otherwise the IdP is asked to retry (412). The store rechecks
// scope in the write, so a row that left it since the read is 404.
func (h *userResourceHandler) save(r *http.Request, scope store.SCIMScope, user *store.User, expectedRole, expectedStatus string) error {
	return h.store.Users().UpdateSCIMUser(r.Context(), scope, user, expectedRole, expectedStatus)
}

// roleFromSCIM is "admin" only when the IdP sends the KyCalendar app role; any other value,
// including KyIdentity's global "admin", is an everyday user.
func roleFromSCIM(value interface{}) string {
	if access.IsAdmin(access.RoleValues(value)) {
		return "admin"
	}
	return "user"
}

func applyUserValues(user *store.User, values map[string]interface{}) {
	for key, value := range values {
		applyUserValue(user, strings.ToLower(key), value)
	}
}
func applyUserValue(user *store.User, path string, value interface{}) {
	switch path {
	case "active":
		if active, ok := value.(bool); ok {
			if active {
				user.Status = "active"
			} else {
				user.Status = "inactive"
			}
		}
	case "displayname":
		if v, ok := value.(string); ok {
			user.DisplayName = v
		}
	case "username":
		if v, ok := value.(string); ok {
			user.Username = v
		}
	case "roles", "role":
		user.Role = roleFromSCIM(value)
	case "emails":
		user.Email = primaryValue(value)
	}
}

func userResource(user *store.User) protocol.Resource {
	attrs := protocol.ResourceAttributes{"userName": user.Username, "displayName": user.DisplayName, "active": user.Status == "active"}
	if user.Email != "" {
		attrs["emails"] = []interface{}{map[string]interface{}{"value": user.Email, "type": "work", "primary": true}}
	}
	if user.Role == "admin" {
		attrs["roles"] = []interface{}{map[string]interface{}{"value": access.AdminAppRole, "primary": true}}
	}
	return protocol.Resource{ID: user.ID, ExternalID: optional.NewString(user.SSOSubject), Attributes: attrs, Meta: protocol.Meta{Created: &user.CreatedAt, LastModified: &user.UpdatedAt}}
}

type groupResourceHandler struct {
	store  store.Store
	hashIP func(*http.Request) string
}

// ConflictKey names the setting that flags a SCIM group name a local group already holds, so the
// Groups screen can ask an admin to rename the local group. Hashed: names outgrow the key column.
func ConflictKey(name string) string {
	return "scim_group_conflict:" + crypto.SHA256Hex([]byte(strings.ToLower(name)))
}

// scimGroup loads a group SCIM owns. A local group is not SCIM's to read or change, so it reads
// as missing: an IdP reconciling its directory must never rename, empty or delete one.
func (h *groupResourceHandler) scimGroup(r *http.Request, id string) (*store.Group, error) {
	group, err := h.store.Org(store.DefaultOrg).GetGroup(r.Context(), id) // SCIM is single-tenant only
	if err == nil && group.Source != store.GroupSourceSCIM {
		err = store.ErrNotFound
	}
	if err != nil {
		return nil, scimStoreError(err, id)
	}
	if err := h.visibleMembers(r, group); err != nil {
		return nil, err
	}
	return group, nil
}

// visibleMembers narrows group.Members to SCIM's scope. A membership of any other account is
// not SCIM's: it is neither reported nor removed.
func (h *groupResourceHandler) visibleMembers(r *http.Request, group *store.Group) error {
	scope, err := Scope(r.Context(), h.store.Settings())
	if err == nil {
		group.Members, err = h.store.Users().SCIMUserIDs(r.Context(), scope, group.Members)
	}
	return err
}

// write runs a SCIM group write. A member outside SCIM's scope refuses the whole request before
// anything is written, so SCIM never grants another directory's account a group's calendars.
func (h *groupResourceHandler) write(r *http.Request, id string, write func(store.SCIMScope) (*store.Group, error)) (protocol.Resource, error) {
	scope, err := Scope(r.Context(), h.store.Settings())
	if err != nil {
		return protocol.Resource{}, err
	}
	group, err := write(scope)
	if errors.Is(err, store.ErrInvalidMember) {
		return protocol.Resource{}, refusedGroup(r, h.store, h.hashIP, id, "invalid_member", protocolErrors.ScimErrorInvalidValue)
	}
	if err != nil {
		return protocol.Resource{}, scimStoreError(err, id)
	}
	return groupResource(group), nil
}

func (h *groupResourceHandler) Create(r *http.Request, attrs protocol.ResourceAttributes) (protocol.Resource, error) {
	group := &store.Group{ID: "grp_" + crypto.RandomHex(12), DisplayName: stringValue(attrs, "displayName", ""), ExternalID: stringValue(attrs, "externalId", ""), Members: memberValues(attrs["members"])}
	res, err := h.write(r, "", func(scope store.SCIMScope) (*store.Group, error) {
		return group, h.store.Groups().CreateSCIMGroup(r.Context(), scope, group)
	})
	if errors.Is(err, protocolErrors.ScimErrorUniqueness) {
		return protocol.Resource{}, refusedGroup(r, h.store, h.hashIP, h.flagLocalTwin(r, group.DisplayName), "name_taken", err)
	}
	return res, err
}

// flagLocalTwin records that a local group holds name, so SCIM could not create it, and returns
// the ID of the group holding it ("" when unknown).
func (h *groupResourceHandler) flagLocalTwin(r *http.Request, name string) string {
	g, err := h.store.Groups().GetGroupByName(r.Context(), name)
	if err != nil {
		return ""
	}
	if g.Source == store.GroupSourceLocal {
		_ = h.store.Settings().SetSetting(r.Context(), ConflictKey(name), time.Now().UTC().Format(time.RFC3339))
	}
	return g.ID
}

func (h *groupResourceHandler) Get(r *http.Request, id string) (protocol.Resource, error) {
	group, err := h.scimGroup(r, id)
	if err != nil {
		return protocol.Resource{}, err
	}
	return groupResource(group), nil
}

func (h *groupResourceHandler) GetAll(r *http.Request, params protocol.ListRequestParams) (protocol.Page, error) {
	var groups []*store.Group
	var total int
	var err error
	if raw := r.URL.Query().Get("filter"); raw != "" {
		// The one Groups filter: KyIdentity's lookup of a group it provisions.
		attr, value, perr := parseEqFilter(raw)
		if perr != nil || !strings.EqualFold(attr, "externalId") {
			return protocol.Page{}, protocolErrors.ScimErrorInvalidFilter
		}
		// Exact, SCIM groups only; a lookup is never more than a page.
		groups, err = h.store.Groups().GroupsByExternalID(r.Context(), value, store.GroupSourceSCIM)
		total = len(groups)
		if start := min(max(params.StartIndex-1, 0), len(groups)); err == nil {
			groups = groups[start:]
			if params.Count >= 0 && params.Count < len(groups) {
				groups = groups[:params.Count]
			}
		}
	} else {
		groups, total, err = h.store.Groups().ListGroups(r.Context(), params.StartIndex-1, params.Count, store.GroupSourceSCIM)
	}
	if err != nil {
		return protocol.Page{}, err
	}
	resources := make([]protocol.Resource, 0, len(groups))
	for _, group := range groups {
		if err := h.visibleMembers(r, group); err != nil {
			return protocol.Page{}, err
		}
		resources = append(resources, groupResource(group))
	}
	return protocol.Page{TotalResults: total, Resources: resources}, nil
}

// Replace sets the name, external ID and SCIM-visible members; other memberships stay.
func (h *groupResourceHandler) Replace(r *http.Request, id string, attrs protocol.ResourceAttributes) (protocol.Resource, error) {
	return h.write(r, id, func(scope store.SCIMScope) (*store.Group, error) {
		return h.store.Groups().UpdateSCIMGroup(r.Context(), scope, id, func(g *store.Group) error {
			g.DisplayName = stringValue(attrs, "displayName", g.DisplayName)
			g.ExternalID = stringValue(attrs, "externalId", g.ExternalID)
			g.Members = memberValues(attrs["members"])
			return nil
		})
	})
}

func (h *groupResourceHandler) Delete(r *http.Request, id string) error {
	if _, err := h.scimGroup(r, id); err != nil {
		return err
	}
	return scimStoreError(h.store.Groups().DeleteGroup(r.Context(), id), id)
}

// Patch applies RFC 7644 3.5.2 to members: add appends (duplicates ignored), remove with
// `members[value eq "<id>"]` drops that member, remove of `members` drops all, replace replaces.
// displayName and externalId are replaced; other attributes are ignored.
// The operations apply to the group as stored when the write begins, inside its transaction.
func (h *groupResourceHandler) Patch(r *http.Request, id string, operations []protocol.PatchOperation) (protocol.Resource, error) {
	return h.write(r, id, func(scope store.SCIMScope) (*store.Group, error) {
		return h.store.Groups().UpdateSCIMGroup(r.Context(), scope, id, func(g *store.Group) error {
			p := groupPatch{group: g, members: g.Members}
			for _, op := range operations {
				if err := p.apply(op); err != nil {
					return err
				}
			}
			g.Members = p.members
			return nil
		})
	})
}

// groupPatch is a group being patched; members are the SCIM-visible ones.
type groupPatch struct {
	group   *store.Group
	members []string
}

func (p *groupPatch) apply(op protocol.PatchOperation) error {
	if op.Path == nil {
		values, _ := op.Value.(map[string]interface{})
		for key, value := range values {
			p.set(op.Op, strings.ToLower(key), value)
		}
		return nil
	}
	attr := strings.ToLower(op.Path.AttributePath.AttributeName)
	if attr != "members" {
		if op.Op != protocol.PatchOperationRemove && op.Path.ValueExpression == nil && op.Path.SubAttribute == nil && op.Path.AttributePath.SubAttribute == nil {
			p.set(op.Op, attr, op.Value)
		}
		return nil
	}
	switch {
	case op.Path.SubAttribute != nil || op.Path.AttributePath.SubAttribute != nil:
		return protocolErrors.ScimErrorInvalidPath
	case op.Path.ValueExpression != nil:
		id, ok := memberFilterID(op.Path.ValueExpression)
		if !ok || op.Op != protocol.PatchOperationRemove {
			return protocolErrors.ScimErrorInvalidFilter
		}
		p.members = slices.DeleteFunc(p.members, func(m string) bool { return m == id })
	case op.Op == protocol.PatchOperationRemove:
		p.members = nil
	default:
		p.set(op.Op, attr, op.Value)
	}
	return nil
}

func (p *groupPatch) set(op, attr string, value interface{}) {
	switch attr {
	case "displayname":
		if v, ok := value.(string); ok && v != "" {
			p.group.DisplayName = v
		}
	case "externalid":
		if v, ok := value.(string); ok && v != "" {
			p.group.ExternalID = v
		}
	case "members":
		ids := memberValues(value)
		if op == protocol.PatchOperationReplace {
			p.members = nil
		}
		for _, id := range ids {
			if !slices.Contains(p.members, id) {
				p.members = append(p.members, id)
			}
		}
	}
}

// memberFilterID reads the one member filter supported: `value eq "<id>"`.
func memberFilterID(expr filter.Expression) (string, bool) {
	e, ok := expr.(*filter.AttributeExpression)
	if !ok || e.Operator != filter.EQ || !strings.EqualFold(e.AttributePath.AttributeName, "value") || e.AttributePath.SubAttribute != nil || e.AttributePath.URIPrefix != nil {
		return "", false
	}
	id, ok := e.CompareValue.(string)
	return id, ok && id != ""
}

func groupResource(group *store.Group) protocol.Resource {
	return protocol.Resource{ID: group.ID, ExternalID: optional.NewString(group.ExternalID), Attributes: protocol.ResourceAttributes{"displayName": group.DisplayName, "members": memberMaps(group.Members)}, Meta: protocol.Meta{Created: &group.CreatedAt, LastModified: &group.UpdatedAt}}
}
func memberMaps(ids []string) []interface{} {
	out := make([]interface{}, 0, len(ids))
	for _, id := range ids {
		out = append(out, map[string]interface{}{"value": id})
	}
	return out
}
func memberValues(value interface{}) []string {
	var out []string
	for _, item := range interfaceSlice(value) {
		if m, ok := item.(map[string]interface{}); ok {
			if v, ok := m["value"].(string); ok && v != "" {
				out = append(out, v)
			}
		}
	}
	return out
}
func primaryValue(value interface{}) string {
	for _, item := range interfaceSlice(value) {
		if m, ok := item.(map[string]interface{}); ok {
			if v, ok := m["value"].(string); ok {
				return v
			}
		}
		if v, ok := item.(string); ok {
			return v
		}
	}
	if v, ok := value.(string); ok {
		return v
	}
	return ""
}
func interfaceSlice(value interface{}) []interface{} {
	if values, ok := value.([]interface{}); ok {
		return values
	}
	return nil
}
func stringValue(attrs protocol.ResourceAttributes, key, fallback string) string {
	if value, ok := attrs[key].(string); ok && value != "" {
		return value
	}
	return fallback
}
func statusFromActive(attrs protocol.ResourceAttributes) string {
	if active, ok := attrs["active"].(bool); ok && !active {
		return "inactive"
	}
	return "active"
}

// refusedUser and refusedGroup log and audit a refused SCIM write with the target ID (or "")
// and a reason code only, never the request, and return err.
func refusedUser(r *http.Request, st store.Store, hashIP func(*http.Request) string, id, reason string, err error) error {
	return refused(r, st, hashIP, &store.AuditRecord{UserID: id, Action: "scim.user.refused", Resource: id, Details: "reason=" + reason}, err)
}

func refusedGroup(r *http.Request, st store.Store, hashIP func(*http.Request) string, id, reason string, err error) error {
	return refused(r, st, hashIP, &store.AuditRecord{Action: "scim.group.refused", Resource: id, Details: "reason=" + reason}, err)
}

func refused(r *http.Request, st store.Store, hashIP func(*http.Request) string, rec *store.AuditRecord, err error) error {
	if hashIP != nil {
		rec.IPAddress = hashIP(r)
	}
	log.Printf("[SCIM] %s id=%q %s", rec.Action, rec.Resource, rec.Details)
	// Detached: a client that hangs up never drops the audit row.
	if aerr := st.Audit().LogAudit(context.WithoutCancel(r.Context()), rec); aerr != nil {
		log.Printf("[SCIM] audit of %s failed: %s", rec.Action, store.Cause(aerr))
	}
	return err
}

func scimStoreError(err error, id string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, store.ErrNotFound) {
		return protocolErrors.ScimErrorResourceNotFound(id)
	}
	if errors.Is(err, store.ErrAlreadyExists) {
		return protocolErrors.ScimErrorUniqueness
	}
	if errors.Is(err, store.ErrSubjectEnded) {
		return protocolErrors.ScimError{Status: http.StatusForbidden, Detail: "The directory deleted this person"}
	}
	if errors.Is(err, store.ErrAccessChanged) { // RFC 7644 3.14: the resource changed; retry from a fresh read
		return protocolErrors.ScimError{Status: http.StatusPreconditionFailed, Detail: "The account changed since it was read; retry the request"}
	}
	return err
}
