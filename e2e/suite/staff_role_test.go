package suite

import (
	"encoding/json"
	"testing"
)

// appRole is the staff-admin-by-role setup every app shares: find the app's registry record, turn
// the app on for the staff org, and give userID both the app and a named app role. It returns the
// app-registry URL and the role's ID so a test can take the role away again (revokeAppRole). The
// role is created in the staff org; the apps gate admin on the staff org, so a customer org's
// same-named role grants nothing. Reused by KyPost today and KyDrive/KyNotes/KyMessages/KyCalendar
// as each gains a staff-admin-by-role check.
func (s *suite) appRole(t *testing.T, client, role, userID string) (app, roleID string) {
	t.Helper()
	staff := *s.staff
	staff.t, staff.org = t, s.staff.staffOrg()["X-Ky-Org"]
	var registry struct {
		Records []struct{ ID, ClientID string }
	}
	if err := json.Unmarshal(staff.must(200, "GET", issuer+"/api/admin/app-registry", nil, staff.staffOrg()), &registry); err != nil {
		t.Fatal(err)
	}
	for _, r := range registry.Records {
		if r.ClientID == client {
			app = issuer + "/api/admin/app-registry/" + r.ID
		}
	}
	if app == "" {
		t.Fatalf("no app registry record for %s", client)
	}
	var made struct{ Role struct{ ID string } }
	raw := staff.admin(s.adminPass, 200, "POST", app+"/roles", map[string]string{"name": role, "description": role})
	if json.Unmarshal(raw, &made) != nil || made.Role.ID == "" {
		t.Fatalf("%s role: %s", role, raw)
	}
	staff.admin(s.adminPass, 200, "PUT", app+"/staff-org", map[string]bool{"enabled": true})
	at := "/assignments/users/" + userID
	staff.admin(s.adminPass, 200, "PUT", app+at, nil)
	staff.admin(s.adminPass, 200, "PUT", app+"/roles/"+made.Role.ID+at, nil)
	return app, made.Role.ID
}
