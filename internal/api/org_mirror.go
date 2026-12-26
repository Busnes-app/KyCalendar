package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"sync"
	"time"

	"github.com/Busnes-app/kycalendar/internal/kymessages"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// OrgsInterval is how often cmd/server polls KyIdentity's org list (tenancy spec D6).
const OrgsInterval = time.Minute

// A sign-in naming an org that does not serve polls at once, at most every orgAskEvery per org,
// and waits up to orgAskWait for the poll (tenancy spec, Sign-in step 2).
var orgAskEvery, orgAskWait = 10 * time.Second, 5 * time.Second

// orgPoll runs at most one mirror poll per process; callers arriving during one join it.
type orgPoll struct {
	mu      sync.Mutex
	running *orgRun
	asked   map[store.OrgID]time.Time // when each org last started a poll
}

// orgRun is one poll: err is set before done closes.
type orgRun struct {
	began time.Time
	done  chan struct{}
	err   error
}

// SyncOrgs mirrors /api/suite/orgs into the orgs table. Multi-tenant installs with a live
// KyIdentity provider only; a failed poll keeps the portions it wrote, and the next goes on behind them.
// Logs carry no org data.
func (s *Server) SyncOrgs(ctx context.Context) {
	s.orgs.mu.Lock()
	r := s.pollOrgsLocked()
	s.orgs.mu.Unlock()
	select {
	case <-r.done:
		if r.err != nil {
			// suitedir errors carry neither the credentials nor the response body.
			log.Printf("suite: orgs: %s", store.LogText(r.err))
		} else {
			s.SyncStoragePool(ctx)
		}
	case <-ctx.Done():
	}
}

// pollOrgsLocked joins the poll running or starts one; s.orgs.mu is held. The poll belongs to
// no caller, so one that stops waiting cancels nothing others joined; StopDetached ends it, and
// the store closes only after it returns.
func (s *Server) pollOrgsLocked() *orgRun {
	if s.orgs.running != nil {
		return s.orgs.running
	}
	r := &orgRun{began: time.Now(), done: make(chan struct{})}
	s.orgs.running = r
	s.detached.add()
	go func() {
		defer s.detached.done()
		ctx, cancel := context.WithTimeout(s.stopping, 30*time.Second)
		r.err = s.syncOrgs(ctx)
		cancel()
		s.orgs.mu.Lock()
		s.orgs.running = nil
		s.orgs.mu.Unlock()
		close(r.done)
	}()
	return r
}

// syncOrgs is one poll: read the orgs after the cursor and write them with the next cursor.
func (s *Server) syncOrgs(ctx context.Context) error {
	ten, err := s.store.Tenancy(ctx)
	if err != nil || !ten.Multi {
		return err
	}
	p := s.signin.Load()
	if p == nil || p.Kind != sso.KindKyIdentity {
		return nil
	}
	dir, err := p.SuiteDirectory()
	if err != nil {
		return err
	}
	v, err := s.store.Settings().GetSettings(ctx, store.OrgsCursorSetting, store.ErasedPendingSetting)
	if err != nil {
		return err
	}
	// After a restore, no org answers until every erased person is gone again.
	if pending := v[store.ErasedPendingSetting]; pending != "" {
		if err := s.eraseAfterRestore(ctx, dir, pending); err != nil {
			return err
		}
	}
	since, _ := strconv.ParseInt(v[store.OrgsCursorSetting], 10, 64) // none or unreadable: read all
	since = max(since, 0)
	// A call cut short at its page bound returns a cursor below its last revision: keep listing
	// until one reaches the end, the only answer that keeps every org fresh (store.OrgFresh).
	for {
		orgs, next, err := dir.Orgs(ctx, since)
		if err != nil {
			return err
		}
		mirrored := make([]store.MirroredOrg, len(orgs))
		for i, o := range orgs {
			mirrored[i] = store.MirroredOrg{ID: store.OrgID(o.ID), Status: o.Status, Revision: o.Revision, Enabled: o.Enabled, Quotas: string(o.Quotas), HomeRegion: o.HomeRegion, Export: bool(o.Export)}
		}
		if err := s.store.ApplyOrgs(ctx, ten.Staff, mirrored, next); err != nil {
			return err
		}
		if len(orgs) == 0 || next >= orgs[len(orgs)-1].Revision {
			return nil
		}
		since = next
	}
}

// awaitOrg waits for a poll that began after an org was named: one already running, or, if
// none is, a new one. The org came from a verified token or signed webhook that it does not
// serve yet, so a new customer's first sign-in succeeds. Only KyIdentity can name an org, and
// each one starts a poll at most every orgAskEvery; joining a running poll is always allowed.
func (s *Server) awaitOrg(ctx context.Context, org store.OrgID) {
	named := time.Now()
	t := time.NewTimer(orgAskWait)
	defer t.Stop()
	for {
		s.orgs.mu.Lock()
		r := s.orgs.running
		if r == nil {
			now := time.Now()
			if now.Sub(s.orgs.asked[org]) < orgAskEvery {
				s.orgs.mu.Unlock()
				return
			}
			for id, at := range s.orgs.asked {
				if now.Sub(at) >= orgAskEvery {
					delete(s.orgs.asked, id)
				}
			}
			if s.orgs.asked == nil {
				s.orgs.asked = map[store.OrgID]time.Time{}
			}
			s.orgs.asked[org] = now
			r = s.pollOrgsLocked()
		}
		s.orgs.mu.Unlock()
		select {
		case <-r.done:
			if !r.began.Before(named) {
				return
			}
			// That poll may predate the org: wait for, or start, one more.
		case <-t.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

// refreshStoppedOrg returns once this server knows the state of org, which KyIdentity just said is
// not active: at once when it is already stopped here, otherwise after a poll that began later
// succeeded. Calls that wait together share that poll. In single-tenant mode there is no state.
func (s *Server) refreshStoppedOrg(ctx context.Context, org store.OrgID) error {
	ten, err := s.store.Tenancy(ctx)
	if err != nil || !ten.Multi {
		return err
	}
	if st, err := s.store.OrgState(ctx, org); err != nil || st == store.OrgStopped || st == store.OrgDeleted {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, orgAskWait)
	defer cancel()
	for asked := time.Now(); ; {
		s.orgs.mu.Lock()
		r := s.pollOrgsLocked()
		s.orgs.mu.Unlock()
		select {
		case <-r.done:
			if !r.began.Before(asked) {
				return r.err
			}
			// That poll may predate the change: wait for, or start, one more.
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// PurgeDeletedOrg closes every open video meeting of a deleted org in KyMessages (with
// durable closing state and persisted retry/backoff) and blocks store.PurgeOrg until every
// DELETE succeeds or KyMessages confirms the room is already closed. Shared by the scheduled
// org-purge worker and the purge-org CLI.
func PurgeDeletedOrg(ctx context.Context, st store.Store, km *kymessages.Link, org store.OrgID) error {
	ten, err := st.Tenancy(ctx)
	if err != nil {
		return err
	}
	if !ten.Multi {
		return errors.New("a single-tenant install has one org; nothing to purge")
	}
	if err := closeOrgMeetings(ctx, st, km, ten.Staff, org); err != nil {
		return err
	}
	return st.PurgeOrg(ctx, ten.Staff, org)
}

// PurgeDeletedOrg closes org's video meetings through the server's KyMessages link before
// purging org's data.
func (s *Server) PurgeDeletedOrg(ctx context.Context, org store.OrgID) error {
	return PurgeDeletedOrg(ctx, s.store, s.kymessages, org)
}

// PurgeDeletedOrgs deletes the data of every org KyIdentity reported deleted (tenancy spec D12),
// in multi-tenant mode, closing each org's video meetings first. A purge cut short or held by a
// KyMessages outage resumes on the next run. One begins only while KyIdentity still says deleted: it
// can't be undone, neither here nor on the phones it reaches.
func (s *Server) PurgeDeletedOrgs(ctx context.Context) {
	ten, err := s.store.Tenancy(ctx)
	if err != nil || !ten.Multi {
		return
	}
	due, err := s.store.OrgsToPurge(ctx)
	if err != nil {
		log.Printf("orgs: listing deleted orgs: %s", store.Cause(err))
		return
	}
	for _, org := range due {
		if ctx.Err() != nil {
			return
		}
		if org.Confirm {
			if err := s.stillDeleted(ctx, org); err != nil {
				log.Printf("orgs: purge of %s not started, asks again next run: %s", org.ID, store.LogText(err))
				continue
			}
		}
		if err := s.PurgeDeletedOrg(ctx, org.ID); err != nil {
			log.Printf("orgs: purge of %s stopped, resumes next run: %s", org.ID, store.LogText(err))
			continue
		}
		log.Printf("orgs: purged %s", org.ID)
	}
}

// ConfirmDeletion asks KyIdentity once more before purge-org begins the purge of an org that its answer
// deleted, as PurgeDeletedOrgs does. An org it has not reported is the operator's own decision.
func (s *Server) ConfirmDeletion(ctx context.Context, org store.OrgID) error {
	due, err := s.store.OrgsToPurge(ctx)
	if err != nil {
		return err
	}
	for _, o := range due {
		if o.ID != org || !o.Confirm {
			continue
		}
		if err := s.signInOnce(ctx); err != nil {
			return err
		}
		if err := s.stillDeleted(ctx, o); err != nil {
			return fmt.Errorf("nothing was deleted: KyIdentity reported org %s deleted and must confirm it now, because its people's phones erase their copy: %w", org, err)
		}
	}
	return nil
}

// stillDeleted asks KyIdentity for org once more: one listing from just before the revision that deleted
// it. A KyIdentity restored since then lists it with its older state, or refuses a cursor from before.
func (s *Server) stillDeleted(ctx context.Context, org store.OrgToPurge) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	p := s.signin.Load()
	if p == nil || p.Kind != sso.KindKyIdentity {
		return errors.New("no KyIdentity to confirm the deletion")
	}
	dir, err := p.SuiteDirectory()
	if err != nil {
		return err
	}
	orgs, _, err := dir.Orgs(ctx, max(org.Revision-1, 0))
	if err != nil {
		return err
	}
	for _, o := range orgs {
		if store.OrgID(o.ID) == org.ID && o.Status == "deleted" {
			return nil
		}
	}
	return errors.New("KyIdentity does not list it as deleted now")
}
