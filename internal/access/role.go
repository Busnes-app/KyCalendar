package access

import "github.com/Busnes-app/kycalendar/internal/store"

// Role is what a user may do with one calendar; each role includes every role below it.
type Role int

const (
	None    Role = iota
	Reader       // sees events
	Editor       // creates, edits and deletes events
	Manager      // also renames, recolours and changes grants
	Owner        // a personal calendar's owner
)

// ParseRole reads a grant's role. Owner and None are never granted.
func ParseRole(s string) (Role, bool) {
	switch s {
	case "reader":
		return Reader, true
	case "editor":
		return Editor, true
	case "manager":
		return Manager, true
	}
	return None, false
}

func (r Role) CanRead() bool   { return r >= Reader }
func (r Role) CanWrite() bool  { return r >= Editor }
func (r Role) CanManage() bool { return r >= Manager }

// CanSealName is whether r may set c's sealed name: a personal calendar's name is its owner's word
// alone, a group's calendar has no owner, so its managers name it.
func CanSealName(c *store.Calendar, r Role) bool {
	return r == Owner || (c.OwnerKind == "group" && r.CanManage())
}

// CanEditEvents is whether r may create, change or delete events in c. A subscribed calendar
// mirrors its link and an archived suite group's calendar is kept read-only, so nobody edits
// their events; the store refuses such writes as well.
func CanEditEvents(c *store.Calendar, r Role) bool {
	return r.CanWrite() && !c.Subscribed && !c.Archived
}

// Resolve is u's role on c. grants must be u's own grants. Administrators get None on every
// calendar, because they never read events. Personal calendars are owner-only. A group calendar
// takes the highest role among the grants naming it.
func Resolve(u *store.User, c *store.Calendar, grants []store.CalendarGrant) Role {
	if u.Role == "admin" {
		return None
	}
	switch c.OwnerKind {
	case "user":
		if c.OwnerID == u.ID {
			return Owner
		}
	case "group":
		best := None
		for _, g := range grants {
			if r, ok := ParseRole(g.Role); ok && g.CalendarID == c.ID && r > best {
				best = r
			}
		}
		return best
	}
	return None
}

// ResolveE2EE resolves u's role on c for E2EE sharing (CE5 / EE6 / EE21), including direct
// account grants on personal and group calendars as well as group grants on both group calendars
// and (under confirm policy) shared personal calendars. Administrators and unknown owner kinds
// always resolve to None.
func ResolveE2EE(u *store.User, c *store.Calendar, grants []store.CalendarGrant, accountGrants []store.CalendarAccountGrant) Role {
	if u.Role == "admin" {
		return None
	}
	if c.OwnerKind != "user" && c.OwnerKind != "group" {
		return None
	}
	if c.OwnerKind == "user" && c.OwnerID == u.ID {
		return Owner
	}
	best := None
	for _, g := range grants {
		if r, ok := ParseRole(g.Role); ok && g.CalendarID == c.ID && r > best {
			best = r
		}
	}
	for _, ag := range accountGrants {
		if r, ok := ParseRole(ag.Role); ok && ag.CalendarID == c.ID && ag.UserID == u.ID && r > best {
			best = r
		}
	}
	return best
}
