package store

import (
	"context"
	"errors"
	"slices"
)

// PutGuestObject stores an event with guests and queues what tells them about it, in one
// transaction: either both exist or neither does. ifMatch is the ETag the caller read and checked
// the change against, or "" for an event that must not exist yet. A caller whose answer got lost
// sends the same request again: when the event already is exactly o and every message was queued,
// that succeeds and changes nothing. A message ID used for anything else is ErrMessageIDUsed.
func (e *e2eeStore) PutGuestObject(ctx context.Context, org OrgID, o *CalendarObject, ifMatch string, expectPartsVersion *int64, messages []*OutboxMessage, lim OwnerLimits) (bool, error) {
	if org == "" {
		return false, ErrNotFound
	}
	for _, m := range messages {
		m.MustBeNew = true
	}
	preValidateV2BestEffort(o)
	uid := o.UID
	opts := putOpts{forceV2: true, expectOrg: org, expectPartsVersion: expectPartsVersion, countMessages: true, writer: o.Writer}
	plan := func([]byte) ([]byte, []*OutboxMessage, error) { return nil, messages, nil }
	created, err := retryObjectWrite(func(exclusiveOrg bool) (bool, error) {
		o.UID = uid
		opts.exclusiveOrg = exclusiveOrg
		return e.store.calendars.putObjectPlanned(ctx, o, ifMatch, ifMatch == "", lim, plan, nil, opts)
	})
	if !errors.Is(err, ErrPreconditionFailed) && !errors.Is(err, ErrMessageIDUsed) {
		return created, err
	}
	same, serr := e.GuestObjectStored(ctx, org, o, messages)
	if serr != nil {
		return false, serr
	}
	if !same {
		return false, err
	}
	return false, nil
}

// GuestObjectStored reports whether o is stored exactly as it is, each of messages was queued or
// recorded and the inbox item it files is gone: whether this very PutGuestObject has happened. It then
// completes o as that did. The same event with another message under an ID used before is
// ErrMessageIDUsed: that message was never queued.
func (e *e2eeStore) GuestObjectStored(ctx context.Context, org OrgID, o *CalendarObject, messages []*OutboxMessage) (bool, error) {
	stored, err := e.GetSealedObject(ctx, org, o.CalendarID, o.Name)
	if errors.Is(err, ErrNotFound) || (err == nil && stored.ETag != objectETag(o.Data, o.Sealed)) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if o.FoldInboxID != "" {
		// The write deletes the item it files: one still there was never filed.
		var waiting int
		if err := e.store.db.QueryRowContext(ctx, e.q(`SELECT COUNT(*) FROM scheduling_inbox WHERE id = ? AND user_id = ?`), o.FoldInboxID, o.WriterID).Scan(&waiting); err != nil || waiting != 0 {
			return false, err
		}
	}
	for _, m := range messages {
		states, err := e.OutboxStates(ctx, m.SenderID, []string{m.MessageID})
		if err != nil {
			return false, err
		}
		if len(states) != 1 {
			return false, nil
		}
		if states[0].Digest != m.digest() {
			return false, ErrMessageIDUsed
		}
	}
	o.ETag, o.PartsVersion = stored.ETag, stored.PartsVersion
	return true, nil
}

// OutboxKey is the dedupe key of a message whose ID its sender's client chose: one sender's IDs
// never collide with another's.
func OutboxKey(senderID, messageID string) string { return senderID + "/" + messageID }

// OutboxStates is what became of senderID's own messages, by the message IDs its client chose. An ID
// the sender never used, or whose row is gone (PruneOutbox), is left out.
func (e *e2eeStore) OutboxStates(ctx context.Context, senderID string, messageIDs []string) ([]OutboxState, error) {
	var out []OutboxState
	for chunk := range slices.Chunk(messageIDs, 500) {
		keys := make([]string, len(chunk))
		for i, id := range chunk {
			keys[i] = OutboxKey(senderID, id)
		}
		in, args := inList(keys)
		rows, err := e.store.db.QueryContext(ctx, e.q(`SELECT message_id, recipient, method, kind, status, last_error, digest FROM scheduling_outbox
WHERE sender_id = ? AND dedupe_key IN (`+in+`) ORDER BY created_at, id`), append([]any{senderID}, args...)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var s OutboxState
			if err := rows.Scan(&s.MessageID, &s.Recipient, &s.Method, &s.Kind, &s.Status, &s.Reason, &s.Digest); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, s)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
