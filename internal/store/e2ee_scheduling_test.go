package store_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/Busnes-app/kycalendar/internal/calendar"
	"github.com/Busnes-app/kycalendar/internal/contentkey"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// E2EE P5: a scheduling-inbox row without a record is mail, and only of two shapes: an invitation
// KyPost sealed at its edge (sender, inbox key version and ciphertext), or a skeleton-only REPLY
// from mail or out-of-office (nothing sealed). Mail holds at most MaxInboxMail rows of an inbox,
// and the whole inbox at most MaxSchedulingInbox, so mail can't crowd out colleagues' envelopes.
func TestSchedulingInboxMailShapesAndCap(t *testing.T) {
	t.Parallel()
	st, u, _ := setupE2EEStore(t)
	ctx := context.Background()
	put := func(it store.SchedulingInboxItem) error {
		it.UserID, it.UID, it.Skeleton = u.ID, "inv-m", v2Skel("inv-m")
		if it.ID == "" {
			it.ID = "inb-" + it.MessageID
		}
		return st.E2EE().PutSchedulingInbox(ctx, store.DefaultOrg, &it)
	}
	for name, it := range map[string]store.SchedulingInboxItem{
		"client, no record":       {MessageID: "m1", Method: "REQUEST", Provenance: "client"},
		"mail REQUEST, unsealed":  {MessageID: "m2", Method: "REQUEST", Provenance: "mail"},
		"sealed mail, no sender":  {MessageID: "m3", Method: "REQUEST", Provenance: "mail", InboxKeyVersion: 1, InboxKeyHash: "h", Proof: "sender", Sealed: []byte("ct")},
		"sealed mail, no version": {MessageID: "m4", Method: "REQUEST", Provenance: "mail", MailFrom: "pat@x.example", Sealed: []byte("ct")},
		"REPLY with a sender":     {MessageID: "m5", Method: "REPLY", Provenance: "mail", MailFrom: "pat@x.example"},
		"version past int64":      {MessageID: "m6", Method: "REQUEST", Provenance: "mail", MailFrom: "pat@x.example", InboxKeyVersion: 1 << 63, InboxKeyHash: "h", Proof: "sender", Sealed: []byte("ct")},
		"sealed mail, no proof":   {MessageID: "m7", Method: "REQUEST", Provenance: "mail", MailFrom: "pat@x.example", InboxKeyVersion: 1, InboxKeyHash: "h", Sealed: []byte("ct")},
		"sealed mail, no hash":    {MessageID: "m8", Method: "REQUEST", Provenance: "mail", MailFrom: "pat@x.example", InboxKeyVersion: 1, Proof: "sender", Sealed: []byte("ct")},
		"no message ID":           {Method: "REPLY", Provenance: "mail", ID: "inb-none"},
	} {
		if err := put(it); !errors.Is(err, store.ErrInvalidParts) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := put(store.SchedulingInboxItem{MessageID: "ok1", Method: "REQUEST", Provenance: "mail", MailFrom: "pat@x.example",
		InboxKeyVersion: 2, InboxKeyHash: "h", Proof: "sender", Sealed: []byte("ct")}); err != nil {
		t.Fatalf("sealed mail: %v", err)
	}
	if err := put(store.SchedulingInboxItem{MessageID: "ok2", Method: "REPLY", Provenance: "mail"}); err != nil {
		t.Fatalf("skeleton-only answer: %v", err)
	}
	items, err := st.E2EE().ListSchedulingInbox(ctx, store.DefaultOrg, u.ID, nil, 10)
	if err != nil || len(items) != 2 || items[0].MailFrom != "pat@x.example" || items[0].InboxKeyVersion != 2 {
		t.Fatalf("inbox: %+v, %v", items, err)
	}
	for i := len(items); i < store.MaxInboxMail; i++ {
		if err := put(store.SchedulingInboxItem{MessageID: fmt.Sprintf("fill-%d", i), Method: "REPLY", Provenance: "mail"}); err != nil {
			t.Fatalf("fill %d: %v", i, err)
		}
	}
	if err := put(store.SchedulingInboxItem{MessageID: "over", Method: "REPLY", Provenance: "mail"}); !errors.Is(err, store.ErrQuotaExceeded) {
		t.Fatalf("mail past its share: %v", err)
	}
	// Colleagues' envelopes still fit, up to the whole inbox.
	_, rec := mustSignRec(t, contentkey.TypeWrap, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: u.ID, Version: "1"}, mustHybridKey(t),
		[]byte("calendar"), []byte("cal_x"), []byte("1"), []byte("account"), []byte(u.ID), []byte("1"), sum32([]byte("b")), sum32([]byte("w")))
	client := func(id string) error {
		return put(store.SchedulingInboxItem{MessageID: id, Method: "REQUEST", Provenance: "client", SenderID: "u_bob", EnvelopeRecord: rec})
	}
	for i := store.MaxInboxMail; i < store.MaxSchedulingInbox; i++ {
		if err := client(fmt.Sprintf("env-%d", i)); err != nil {
			t.Fatalf("envelope %d: %v", i, err)
		}
	}
	if err := client("env-over"); !errors.Is(err, store.ErrQuotaExceeded) {
		t.Fatalf("a full inbox: %v", err)
	}
	if err := client(fmt.Sprintf("env-%d", store.MaxInboxMail)); err != nil {
		t.Fatalf("a redelivery into a full inbox is a no-op: %v", err)
	}
}

// E2EE P5: mail is bounded in bytes too, and no inbox item is larger than an object.
func TestSchedulingInboxMailBytes(t *testing.T) {
	t.Parallel()
	st, u, _ := setupE2EEStore(t)
	ctx := context.Background()
	big := bytes.Repeat([]byte{0x5a}, calendar.MaxObjectSize-2048)
	put := func(id string, sealed []byte) error {
		return st.E2EE().PutSchedulingInbox(ctx, store.DefaultOrg, &store.SchedulingInboxItem{ID: "inb-" + id, UserID: u.ID,
			MessageID: id, Method: "REQUEST", UID: "inv-b", Skeleton: v2Skel("inv-b"), Provenance: "mail",
			MailFrom: "pat@x.example", InboxKeyVersion: 1, InboxKeyHash: "h", Proof: "sender", Sealed: sealed})
	}
	if err := put("huge", bytes.Repeat([]byte{0x5a}, calendar.MaxObjectSize)); !errors.Is(err, store.ErrInvalidParts) {
		t.Fatalf("an item larger than an object: %v", err)
	}
	n := 0
	for ; n < 200; n++ {
		if err := put(fmt.Sprintf("b-%d", n), big); err != nil {
			if !errors.Is(err, store.ErrQuotaExceeded) {
				t.Fatal(err)
			}
			break
		}
	}
	if max := store.MaxInboxMailBytes / len(big); n != max {
		t.Fatalf("mail filed %d items of %d bytes, want %d", n, len(big), max)
	}
}

// E2EE P5: a fold files only the writer's own inbox item, into a calendar the writer owns. A
// co-holder writing into the owner's calendar can't file (and so delete) the owner's items.
func TestFoldOnlyTheWritersOwnItem(t *testing.T) {
	t.Parallel()
	st, u, cal := setupE2EEStore(t)
	ctx := context.Background()
	it := &store.SchedulingInboxItem{ID: "inb-f", UserID: u.ID, MessageID: "mf", Method: "REPLY", Provenance: "mail", UID: "fold-1",
		Skeleton: v2Skel("fold-1")}
	if err := st.E2EE().PutSchedulingInbox(ctx, store.DefaultOrg, it); err != nil {
		t.Fatal(err)
	}
	kcp2 := mustKCP2(t, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: []byte("ct")})
	put := func(writer string) error {
		o := &store.CalendarObject{CalendarID: cal.ID, Name: "fold-1.ics", Component: "VEVENT", UID: "fold-1", Data: v2Skel("fold-1"),
			Sealed: kcp2, WriterID: writer, FoldInboxID: it.ID}
		_, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, o, "", true, nil, store.OwnerLimits{})
		return err
	}
	for _, w := range []string{"", "u_carol"} {
		if err := put(w); !errors.Is(err, store.ErrPreconditionFailed) {
			t.Fatalf("writer %q filed alice's item: %v", w, err)
		}
	}
	if err := put(u.ID); err != nil {
		t.Fatalf("alice files her own item: %v", err)
	}
	if items, _ := st.E2EE().ListSchedulingInbox(ctx, store.DefaultOrg, u.ID, nil, 10); len(items) != 0 {
		t.Fatalf("inbox after the fold: %d", len(items))
	}
}

// Only the event an invitation is about files it: with another organizer, or several, it is refused,
// its sender is charged nothing and the item stays. The same for a cancellation into a stored copy.
func TestFoldOnlyAsItsOrganizersEvent(t *testing.T) {
	t.Parallel()
	st, u, cal := setupE2EEStore(t)
	ctx := context.Background()
	bob := &store.User{ID: "u_bob", Username: "bob", Email: "bob@example.com", Role: "user", Status: "active", SSOProvider: "local", OrgID: store.DefaultOrg}
	if err := st.Users().CreateUser(ctx, bob); err != nil {
		t.Fatal(err)
	}
	_, rec := mustSignRec(t, contentkey.TypeWrap, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: u.ID, Version: "1"}, mustHybridKey(t),
		[]byte("calendar"), []byte("cal_x"), []byte("1"), []byte("account"), []byte(u.ID), []byte("1"), sum32([]byte("b")), sum32([]byte("w")))
	const byBob, byDave = "ORGANIZER:mailto:bob@example.com", "ORGANIZER:mailto:dave@example.com"
	item := func(id, method string, organizer ...string) {
		t.Helper()
		if err := st.E2EE().PutSchedulingInbox(ctx, store.DefaultOrg, &store.SchedulingInboxItem{ID: id, UserID: u.ID, SenderID: bob.ID,
			MessageID: id, Method: method, UID: "f-org", Skeleton: v2Skel("f-org", organizer...), EnvelopeRecord: rec, Provenance: "client"}); err != nil {
			t.Fatal(err)
		}
	}
	kcp2 := mustKCP2(t, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client", Sealed: []byte("ct")})
	put := func(fold, etag string, data []byte) (string, error) {
		o := &store.CalendarObject{CalendarID: cal.ID, Name: "f-org.ics", Component: "VEVENT", UID: "f-org", Data: data, Sealed: kcp2, WriterID: u.ID, FoldInboxID: fold}
		_, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, o, etag, etag == "", nil, store.OwnerLimits{})
		return o.ETag, err
	}
	refused := func(name, fold, etag string, data []byte) {
		t.Helper()
		if _, err := put(fold, etag, data); !errors.Is(err, store.ErrPreconditionFailed) {
			t.Fatalf("%s: %v", name, err)
		}
		if items, err := st.E2EE().ListSchedulingInbox(ctx, store.DefaultOrg, u.ID, nil, 10); err != nil || len(items) != 1 {
			t.Fatalf("%s: the inbox holds %d items, %v", name, len(items), err)
		}
	}
	two := v2Skel("f-org", byDave)
	event := two[bytes.Index(two, []byte("BEGIN:VEVENT")):bytes.Index(two, []byte("END:VCALENDAR"))]
	second := bytes.Replace(event, []byte(byDave), []byte(byBob+"\r\nRECURRENCE-ID:20261214T090000Z"), 1)
	two = bytes.Replace(two, []byte("END:VCALENDAR"), append(second, []byte("END:VCALENDAR")...), 1)

	item("i-none", "REQUEST")
	refused("nobody's invitation", "i-none", "", v2Skel("f-org"))
	if err := st.E2EE().DeleteSchedulingInbox(ctx, store.DefaultOrg, u.ID, "i-none"); err != nil {
		t.Fatal(err)
	}
	item("i-req", "REQUEST", byBob)
	refused("another organizer", "i-req", "", v2Skel("f-org", byDave))
	refused("no organizer", "i-req", "", v2Skel("f-org"))
	refused("two organizers", "i-req", "", two)
	etag, err := put("i-req", "", v2Skel("f-org", byBob))
	if err != nil {
		t.Fatalf("bob's invitation as his event: %v", err)
	}
	if etag, err = put("", etag, v2Skel("f-org", byDave)); err != nil {
		t.Fatal(err)
	}
	item("i-cancel", "CANCEL", byBob)
	refused("bob cancels dave's event", "i-cancel", etag, v2Skel("f-org", byDave))
}

// E2EE P5: filing an invitation charges its sender only for what they delivered. A recipient
// who files a larger object, or enlarges a sponsored copy with a later item, pays for it.
func TestFoldChargesTheSenderOnlyWhatTheySent(t *testing.T) {
	t.Parallel()
	st, u, cal := setupE2EEStore(t)
	ctx := context.Background()
	bob := &store.User{ID: "u_bob", Username: "bob", Email: "bob@example.com", Role: "user", Status: "active", SSOProvider: "local", OrgID: store.DefaultOrg}
	if err := st.Users().CreateUser(ctx, bob); err != nil {
		t.Fatal(err)
	}
	_, rec := mustSignRec(t, contentkey.TypeWrap, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: u.ID, Version: "1"}, mustHybridKey(t),
		[]byte("calendar"), []byte("cal_x"), []byte("1"), []byte("account"), []byte(u.ID), []byte("1"), sum32([]byte("b")), sum32([]byte("w")))
	item := func(id, uid string, sealed int) {
		t.Helper()
		it := &store.SchedulingInboxItem{ID: id, UserID: u.ID, SenderID: bob.ID, MessageID: id, Method: "REQUEST", UID: uid,
			Skeleton: v2Skel(uid, "ORGANIZER:mailto:bob@example.com"), EnvelopeRecord: rec, Sealed: bytes.Repeat([]byte{1}, sealed), Provenance: "client"}
		if err := st.E2EE().PutSchedulingInbox(ctx, store.DefaultOrg, it); err != nil {
			t.Fatal(err)
		}
	}
	fold := func(id, uid string, sealed int, create bool) *store.CalendarObject {
		t.Helper()
		kcp2 := mustKCP2(t, contentkey.PartV2{Kind: contentkey.PartBase, Seq: 1, Ref: contentkey.RefCalendar, KeyVersion: 1, Provenance: "client",
			Sealed: bytes.Repeat([]byte{2}, sealed)})
		o := &store.CalendarObject{CalendarID: cal.ID, Name: uid + ".ics", Component: "VEVENT", UID: uid,
			Data: v2Skel(uid, "ORGANIZER:mailto:bob@example.com"), Sealed: kcp2, WriterID: u.ID, FoldInboxID: id}
		etag := ""
		if !create {
			cur, err := st.Calendars().GetObject(ctx, cal.ID, uid+".ics")
			if err != nil {
				t.Fatal(err)
			}
			etag = cur.ETag
		}
		if _, err := st.E2EE().PutSealedObject(ctx, store.DefaultOrg, o, etag, create, nil, store.OwnerLimits{}); err != nil {
			t.Fatal(err)
		}
		got, err := st.Calendars().GetObject(ctx, cal.ID, uid+".ics")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	item("i-same", "f-same", 2000)
	if o := fold("i-same", "f-same", 2000, true); o.InvitationSender != bob.ID {
		t.Fatalf("a copy the size bob sent: sender %q", o.InvitationSender)
	}
	item("i-big", "f-big", 100)
	// Unsponsored, the copy is charged where any of the owner's objects is: to its writer.
	if o := fold("i-big", "f-big", 100+2*store.FoldResealAllowance, true); o.InvitationSender != "" || o.InvitationRecipient != "" {
		t.Fatalf("a copy larger than bob sent: sender %q, recipient %q", o.InvitationSender, o.InvitationRecipient)
	}
	// A later item for the sponsored copy: filing it larger moves the copy to its writer.
	item("i-later", "f-same", 2000)
	if o := fold("i-later", "f-same", 2000+2*store.FoldResealAllowance, false); o.InvitationSender != "" || o.InvitationRecipient != u.ID {
		t.Fatalf("an enlarged sponsored copy: sender %q, recipient %q", o.InvitationSender, o.InvitationRecipient)
	}
}

// E2EE P5: free/busy reads only what can count. InboxUIDs names the REQUEST and CANCEL UIDs;
// InboxSkeletons reads a colleague's REQUESTs and CANCELs, never mail, and no skeleton over the size bound.
func TestInboxSkeletonsReadsOnlyWhatFreeBusyNeeds(t *testing.T) {
	t.Parallel()
	st, u, _ := setupE2EEStore(t)
	ctx := context.Background()
	bob := &store.User{ID: "u_bob", Username: "bob", Email: "bob@example.com", Role: "user", Status: "active", SSOProvider: "local", OrgID: store.DefaultOrg}
	if err := st.Users().CreateUser(ctx, bob); err != nil {
		t.Fatal(err)
	}
	_, rec := mustSignRec(t, contentkey.TypeWrap, string(store.DefaultOrg),
		contentkey.SignerRef{Kind: contentkey.SignerIdentity, ID: u.ID, Version: "1"}, mustHybridKey(t),
		[]byte("calendar"), []byte("cal_x"), []byte("1"), []byte("account"), []byte(u.ID), []byte("1"), sum32([]byte("b")), sum32([]byte("w")))
	put := func(it *store.SchedulingInboxItem) {
		t.Helper()
		it.UserID, it.MessageID = u.ID, it.ID
		if err := st.E2EE().PutSchedulingInbox(ctx, store.DefaultOrg, it); err != nil {
			t.Fatal(err)
		}
	}
	colleague := func(id, method, uid string, extra ...string) {
		put(&store.SchedulingInboxItem{ID: id, SenderID: bob.ID, Method: method, UID: uid, EnvelopeRecord: rec, Provenance: "client",
			Skeleton: v2Skel(uid, append([]string{"ORGANIZER:mailto:bob@example.com"}, extra...)...)})
	}
	mail := func(id, uid string) {
		put(&store.SchedulingInboxItem{ID: id, Method: "REQUEST", UID: uid, Provenance: "mail", MailFrom: "pat@x.example",
			InboxKeyVersion: 1, InboxKeyHash: "h", Proof: "sender", Sealed: []byte("sealed"), Skeleton: v2Skel(uid, "ORGANIZER:mailto:pat@x.example")})
	}
	colleague("c-req", "REQUEST", "uid-c")
	colleague("c-cancel", "CANCEL", "uid-x")
	colleague("c-big", "REQUEST", "uid-big", "X-KY-ROOM:"+strings.Repeat("r", 600))
	colleague("c-reply", "REPLY", "uid-c2")
	mail("m-new", "uid-new")
	mail("m-same", "uid-c")
	put(&store.SchedulingInboxItem{ID: "r-reply", Method: "REPLY", UID: "uid-r", Provenance: "mail", Skeleton: v2Skel("uid-r")})

	uids, err := st.E2EE().InboxUIDs(ctx, u.ID)
	sort.Strings(uids)
	if err != nil || strings.Join(uids, ",") != "uid-big,uid-c,uid-x" {
		t.Fatalf("InboxUIDs: %v, %v", uids, err)
	}
	var ids []string
	err = st.E2EE().InboxSkeletons(ctx, u.ID, 500, func(it store.SchedulingInboxItem) bool {
		ids = append(ids, it.ID)
		if len(it.EnvelopeRecord) != 0 || len(it.Sealed) != 0 {
			t.Errorf("free/busy read a record or ciphertext: %+v", it)
		}
		return true
	})
	if err != nil || strings.Join(ids, ",") != "c-cancel,c-req" {
		t.Fatalf("InboxSkeletons: %v, %v", ids, err)
	}
	for stop, want := range map[int]int{1: 1, 9: 2} {
		n := 0
		if err := st.E2EE().InboxSkeletons(ctx, u.ID, 500, func(store.SchedulingInboxItem) bool { n++; return n < stop }); err != nil || n != want {
			t.Fatalf("%d of colleagues' two messages are read, %v, want %d", n, err, want)
		}
	}
}
