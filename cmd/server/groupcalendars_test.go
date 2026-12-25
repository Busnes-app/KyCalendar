package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/store"
)

// The command names no calendar, changes nothing without -confirm and is for multi-tenant servers only.
func TestRemoveGroupCalendarsReportsFirst(t *testing.T) {
	ctx := context.Background()
	st := openBootstrapStore(t)
	run := func(confirm bool) (string, error) {
		var out bytes.Buffer
		err := removeGroupCalendars(ctx, st, confirm, &out)
		return out.String(), err
	}
	if out, err := run(true); err == nil || out != "" {
		t.Fatalf("single-tenant: %q %v", out, err)
	}
	for k, v := range map[string]string{store.TenancySetting: "multi", store.StaffOrgSetting: "org-staff"} {
		if err := st.Settings().SetSetting(ctx, k, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.ApplyOrgs(ctx, "org-staff", []store.MirroredOrg{{ID: "org-a", Status: "active", Revision: 1, Enabled: true, Quotas: `{}`}}, 9); err != nil {
		t.Fatal(err)
	}
	for id, org := range map[string]store.OrgID{"g1": "org-a", "g2": "org-a", "g3": store.DefaultOrg} {
		if _, err := st.Org(org).ReconcileSuiteGroup(ctx, store.SCIMScope{}, store.SuiteGroup{ID: id, Name: "Secret name", Active: true}); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct {
		confirm bool
		want    string
		left    int
	}{
		{false, "3 group calendars: 2 removable, 1 kept. Nothing was changed", 3},
		{true, "3 group calendars: 2 deleted, 1 kept.", 1},
		{true, "1 group calendars: 0 deleted, 1 kept.", 1},
	} {
		out, err := run(step.confirm)
		if err != nil || !strings.Contains(out, step.want) || strings.Contains(out, "Secret name") || !strings.Contains(out, "not a customer organization") {
			t.Fatalf("confirm %v: %q %v", step.confirm, out, err)
		}
		if cals, err := st.ListGroupCalendars(ctx, "org-staff"); err != nil || len(cals) != step.left {
			t.Fatalf("confirm %v: %d calendars left, %v", step.confirm, len(cals), err)
		}
	}
}
