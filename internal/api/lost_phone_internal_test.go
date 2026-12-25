package api

import (
	"fmt"
	"testing"
	"time"
)

// daysPass moves what is left of every phone's sign-in into the past, with the daily clean-up before and after.
func (w *pauseWorld) daysPass(days int) {
	w.Helper()
	cleanUp := func() {
		w.Helper()
		if err := w.s.store.Sessions().CleanExpiredSessions(w.Context()); err != nil {
			w.Fatal(err)
		}
	}
	cleanUp()
	db := rawSQL(w.T, w.s)
	for table, where := range map[string]string{"sessions": " WHERE native", "native_session_tombstones": ""} {
		rows, err := db.Query(`SELECT token_hash, created_at, expires_at, hard_expires_at FROM ` + table + where)
		if err != nil {
			w.Fatal(err)
		}
		moved := map[string][3]time.Time{}
		for rows.Next() {
			var token string
			var at [3]time.Time
			if err := rows.Scan(&token, &at[0], &at[1], &at[2]); err != nil {
				w.Fatal(err)
			}
			for i := range at {
				at[i] = at[i].UTC().Add(-time.Duration(days) * 24 * time.Hour)
			}
			moved[token] = at
		}
		if err := rows.Err(); err != nil {
			w.Fatal(err)
		}
		for token, at := range moved {
			if _, err := db.Exec(`UPDATE `+table+` SET created_at = $1, expires_at = $2, hard_expires_at = $3 WHERE token_hash = $4`, at[0], at[1], at[2], token); err != nil {
				w.Fatal(err)
			}
		}
	}
	cleanUp()
}

// A phone that is off for months still hears that somebody signed it out: its sign-in was ended by a changed
// password first, while it lived or 60 days after it had run out, and on purpose up to 97 days later. It hears so
// at once and up to 97 days after that. Once 100 days have passed since the last logout, nothing is left of it.
func TestALostPhoneIsToldMonthsLater(t *testing.T) {
	w := newPauseWorld(t)
	for _, ranOut := range []bool{false, true} {
		for _, reason := range []string{"", "access_revoked"} {
			for _, everywhere := range []bool{false, true} { // the whole person's logins, or each by its sid
				for _, days := range []int{1, 60, 97} {
					t.Run(fmt.Sprintf("ran out first %t, reason %q, everywhere %t, %d days", ranOut, reason, everywhere, days), func(t *testing.T) {
						w.T = t
						w.signIn()
						end := func(reason string) {
							t.Helper()
							if everywhere {
								w.deliver(w.logout("", reason))
								return
							}
							w.deliver(w.logout(w.sid("web"), reason))
							w.deliver(w.logout(w.sid("phone"), reason))
						}
						if ranOut {
							w.daysPass(60)
						}
						end("sign_in_again")
						w.daysPass(days)
						w.expired("before the logout on purpose")
						end(reason)
						w.signedOut("at once")
						w.daysPass(97)
						w.signedOut("97 days later")
						w.daysPass(4)
						if code, why := w.asks("/api/calendars"); code != 401 || why == "device_revoked" || why == "account_revoked" {
							t.Errorf("101 days later: %d %s", code, why)
						}
						var left int
						if err := rawSQL(t, w.s).QueryRow(`SELECT (SELECT COUNT(*) FROM sessions WHERE native) + (SELECT COUNT(*) FROM native_session_tombstones)`).Scan(&left); err != nil || left != 0 {
							t.Errorf("101 days later %d rows of the sign-in are left (%v)", left, err)
						}
					})
				}
			}
		}
	}
}
