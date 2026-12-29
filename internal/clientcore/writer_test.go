package clientcore

import "testing"

// A phone's own key writes only where the account is the one holder there ever was, and in no subscription.
func TestPhoneRefusal(t *testing.T) {
	f := loadFixture(t)
	a := f.unlock(t)
	own := func(change func(*Collection)) *Collection {
		c := *must(a.OpenCollection(f.Tasks))(t)
		change(&c)
		return &c
	}
	onceShared := must(a.OpenCollection(f.Calendar))(t)
	onceShared.granted = false // its chain alone names the other holder
	for name, c := range map[string]struct {
		c    *Collection
		want error
	}{
		"own":               {own(func(*Collection) {}), nil},
		"written as editor": {own(func(c *Collection) { c.Role = "editor" }), RefusedShared},
		"granted":           {own(func(c *Collection) { c.granted = true }), RefusedShared},
		"once shared":       {onceShared, RefusedShared},
		"a subscription": {own(func(c *Collection) {
			c.metadata = must(c.Key.SealCalendarMeta(c.Org, "x", FeedMarker))(t)
		}), RefusedReadOnly},
		"due": {own(func(c *Collection) { c.Due = true }), RefusedDue},
	} {
		if err := c.c.PhoneRefusal(); err != c.want {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}
