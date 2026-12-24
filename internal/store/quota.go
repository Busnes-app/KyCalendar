package store

import "errors"

const (
	QuotaUserCap                 = "user_cap"
	QuotaCalendarCap             = "calendar_cap"
	QuotaInstanceCap             = "instance_cap"
	QuotaOrgPool                 = "org_pool"
	QuotaSchedulingReservation   = "scheduling_reservation"
	QuotaCancellationReservation = "cancellation_reservation"
)

// Units of the limits on key material (keyLimits).
const (
	unitKeyRecords   = "key records"
	unitKeySlots     = "key slots"
	unitPreviousKeys = "previous keys"
	unitKeyBytes     = "key bytes"
)

// QuotaError holds only the values from the failing admission check, never content or identities.
// Used excludes replaced data wherever the check credits its space back to the write.
type QuotaError struct {
	Reason, Unit        string
	Limit, Used, Adding int64
	cause               error
}

func (e *QuotaError) Error() string { return e.Unwrap().Error() }

func (e *QuotaError) Unwrap() error {
	if e.cause != nil {
		return e.cause
	}
	return ErrQuotaExceeded
}

func byteQuota(reason string, limit, used, adding int64) *QuotaError {
	return &QuotaError{Reason: reason, Unit: "bytes", Limit: limit, Used: used, Adding: adding}
}

func countQuota(reason, unit string, limit, used, adding int) *QuotaError {
	return &QuotaError{Reason: reason, Unit: unit, Limit: int64(limit), Used: int64(used), Adding: int64(adding)}
}

func QuotaDetails(err error) *QuotaError {
	var q *QuotaError
	if errors.As(err, &q) {
		return q
	}
	return &QuotaError{Reason: "unknown", Unit: "unknown", Limit: -1, Used: -1, Adding: -1}
}

// KeyMaterial reports whether the limit is one on key records, slots or previous keys.
func (e *QuotaError) KeyMaterial() bool {
	return e.Unit == unitKeyRecords || e.Unit == unitKeySlots || e.Unit == unitPreviousKeys || e.Unit == unitKeyBytes
}

func (e *QuotaError) Message() string {
	switch e.Reason {
	case QuotaCalendarCap:
		return "You have reached the limit on the number of calendars."
	case QuotaUserCap:
		if e.KeyMaterial() {
			return "The limit on key changes is reached, so no person and no device can be added here."
		}
		if e.Unit == "objects" {
			return "The calendar owner has reached their limit on events and tasks."
		}
		return "The calendar owner has reached their storage limit."
	case QuotaInstanceCap:
		return "This calendar service has reached its storage limit."
	case QuotaOrgPool:
		return "This organization does not have enough storage available for this change."
	case QuotaSchedulingReservation:
		return "There is not enough storage to queue the scheduling messages for this change."
	case QuotaCancellationReservation:
		return "There is not enough space to reserve for meeting cancellations."
	default:
		return "Calendar storage is full."
	}
}
