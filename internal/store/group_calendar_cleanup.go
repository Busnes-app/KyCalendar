package store

import (
	"context"
	"database/sql"
	"errors"
)

// GroupCalendar is one calendar made for a KyIdentity group, without its name.
type GroupCalendar struct {
	ID     string
	Org    OrgID
	Staff  bool // it belongs to the staff or default organization
	Events int64
	Sealed bool // it has a sealed name
	Keyed  bool // it has a key, or a record of one
}

// Removable reports whether DeleteEmptyGroupCalendar may delete it.
func (g GroupCalendar) Removable() bool { return !g.Staff && g.Events == 0 && !g.Sealed && !g.Keyed }

// A multi-tenant server makes no group calendars any more: their names would be readable to it.
func groupCalendars(where string) string {
	return `SELECT c.id, c.org_id, (SELECT COUNT(*) FROM calendar_objects o WHERE o.calendar_id = c.id), c.sealed_metadata IS NOT NULL,
 EXISTS (SELECT 1 FROM calendar_keys k WHERE k.calendar_id = c.id) OR EXISTS (SELECT 1 FROM calendar_chain_records r WHERE r.calendar_id = c.id)
 OR EXISTS (SELECT 1 FROM worker_keys w WHERE w.calendar_id = c.id)
FROM calendars c JOIN suite_group_calendars g ON g.calendar_id = c.id WHERE c.owner_kind = 'group' ` + where + ` ORDER BY c.org_id, c.id`
}

func scanGroupCalendar(staff OrgID, scan func(...any) error) (g GroupCalendar, err error) {
	err = scan(&g.ID, &g.Org, &g.Events, &g.Sealed, &g.Keyed)
	g.Staff = g.Org == staff || g.Org == DefaultOrg
	return g, err
}

func (s *SQLStore) ListGroupCalendars(ctx context.Context, staff OrgID) ([]GroupCalendar, error) {
	rows, err := s.db.QueryContext(ctx, groupCalendars(""))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GroupCalendar
	for rows.Next() {
		g, err := scanGroupCalendar(staff, rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *SQLStore) DeleteEmptyGroupCalendar(ctx context.Context, staff OrgID, id string) (bool, error) {
	tx, err := s.lockedTx(ctx, "group-names") // an older replica's reconcile holds it too
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if s.driver == "postgres" {
		// Whatever adds an event, a name or a key takes this row as well: it is seen below or waits.
		if _, err := tx.ExecContext(ctx, `SELECT 1 FROM calendars WHERE id = $1 FOR UPDATE`, id); err != nil {
			return false, err
		}
	}
	g, err := scanGroupCalendar(staff, tx.QueryRowContext(ctx, s.rebind(groupCalendars("AND c.id = ?")), id).Scan)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !g.Removable()) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM calendars WHERE id = ?`), id); err != nil {
		return false, err
	}
	if err := s.calendars.closeMeetings(ctx, tx, `calendar_id = ?`, id); err != nil {
		return false, err
	}
	if err := s.insertAudit(ctx, tx, AuditRecord{UserID: "system", Action: "platform.group_calendar_removed", Resource: id, Details: "org=" + string(g.Org)}); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
