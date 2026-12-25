package api

import (
	"crypto/sha256"

	"github.com/google/uuid"
)

// CalendarIDForTest is the random-looking calendar ID a hosted test uses for name: a hosted server takes
// only version 4 UUIDs (store.RandomCalendarID).
func CalendarIDForTest(name string) string {
	h := sha256.Sum256([]byte(name))
	u := uuid.UUID(h[:16])
	u[6], u[8] = u[6]&0x0f|0x40, u[8]&0x3f|0x80
	return "cal_" + u.String()
}
