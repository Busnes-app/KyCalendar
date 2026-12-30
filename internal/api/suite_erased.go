package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kycalendar/internal/crypto"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// erasedSubject is one entry of KyIdentity's GET /api/suite/erased.
type erasedSubject struct {
	Sub      string `json:"sub"`
	OrgID    string `json:"org_id"`
	Revision int64  `json:"revision"`
}

// errErasedMalformed refuses a whole answer with any entry KyCalendar would not apply. It quotes
// no entry, so no subject or org ID is logged.
var errErasedMalformed = errors.New("suite directory: erased: malformed answer")

// suiteErased reads the erased subjects after revision since, one page of them, and whether there are more. It uses the
// app's client credentials, as suitedir does for /api/suite/orgs: HTTPS only (loopback HTTP for tests), no
// redirects, a bounded body, and a malformed entry fails the page.
func suiteErased(ctx context.Context, dir *suitedir.Client, since int64) (page []erasedSubject, more bool, err error) {
	base, err := url.Parse(strings.TrimRight(dir.Issuer, "/"))
	if err != nil || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" ||
		base.Scheme != "https" && (base.Scheme != "http" || !loopbackHost(base.Hostname())) {
		return nil, false, suitedir.ErrInsecureIssuer
	}
	client := http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return errors.New("redirects are refused")
	}}
	if dir.HTTP != nil {
		client.Transport = dir.HTTP.Transport
	}
	u := base.JoinPath("api", "suite", "erased")
	u.RawQuery = url.Values{"since": {strconv.FormatInt(since, 10)}, "limit": {"500"}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, false, err
	}
	req.SetBasicAuth(dir.ClientID, dir.ClientSecret)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		return nil, false, fmt.Errorf("suite directory: erased: %w", err)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	_ = resp.Body.Close()
	switch {
	case err != nil:
		return nil, false, fmt.Errorf("suite directory: erased: %w", err)
	case resp.StatusCode == http.StatusUnauthorized:
		return nil, false, suitedir.ErrUnauthorized
	case resp.StatusCode != http.StatusOK:
		return nil, false, fmt.Errorf("suite directory: erased: status %d", resp.StatusCode)
	case len(raw) > 1<<20:
		return nil, false, errErasedMalformed
	}
	var body struct {
		Subjects []erasedSubject `json:"subjects"`
		Next     string          `json:"next"`
	}
	if json.Unmarshal(raw, &body) != nil || body.Subjects == nil {
		return nil, false, errErasedMalformed
	}
	for _, e := range body.Subjects {
		if e.Sub == "" || len(e.Sub) > 255 || e.OrgID == "" || len(e.OrgID) > 64 || e.Revision <= since {
			return nil, false, errErasedMalformed
		}
		since = e.Revision
	}
	if body.Next == "" || len(body.Subjects) == 0 {
		return body.Subjects, false, nil
	}
	if next, err := strconv.ParseInt(body.Next, 10, 64); err != nil || next != since {
		return nil, false, errErasedMalformed
	}
	return body.Subjects, true, nil
}

func loopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// erasedAfter in store.ErasedPendingSetting is followed by the revision that eraseAfterRestore reached.
const erasedAfter = "after:"

// eraseAfterRestore deletes every account KyIdentity lists as erased, as user.erased does for
// one (an account of another org than the entry's only loses its access, for good), and keeps the deletion of whoever has
// none here, then clears the pending mark.
// Any failure leaves the mark, so the restored orgs stay unserved and the next poll goes on after the last
// one that is done: a poll's time is too short for a long list.
func (s *Server) eraseAfterRestore(ctx context.Context, dir *suitedir.Client, pending string) error {
	since := int64(0) // also for a mark that names no revision
	if v, ok := strings.CutPrefix(pending, erasedAfter); ok {
		since, _ = strconv.ParseInt(v, 10, 64)
	}
	bound, err := sso.Bound(ctx, s.store.Settings())
	if err != nil {
		return err
	}
	from := since
	defer func() {
		if since > from { // not finished; ctx may be over
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := s.store.Settings().SetSetting(ctx, store.ErasedPendingSetting, erasedAfter+strconv.FormatInt(since, 10)); err != nil {
				log.Printf("orgs: the erasures after a restore start over: %s", store.Cause(err))
			}
		}
	}()
	for {
		page, more, err := suiteErased(ctx, dir, since)
		if err != nil {
			return err
		}
		for _, e := range page {
			if err := s.eraseSubject(ctx, bound, e); err != nil {
				return fmt.Errorf("erased subject at revision %d: %w", e.Revision, err)
			}
			since = e.Revision
		}
		if !more {
			err := s.store.Settings().DeleteSetting(ctx, store.ErasedPendingSetting)
			if err == nil {
				from = since
			}
			return err
		}
	}
}

func (s *Server) eraseSubject(ctx context.Context, bound string, e erasedSubject) error {
	u, err := s.directoryAccount(ctx, bound, e.Sub)
	if u == nil && err == nil { // none in the backup: a sign-in under way makes none either
		err = s.store.Users().EndUnknownSubject(ctx, bound, e.Sub, store.OrgID(e.OrgID), true, store.DirectoryOrder{})
		if errors.Is(err, store.ErrSubjectExists) { // made since we looked
			u, err = s.directoryAccount(ctx, bound, e.Sub)
		}
	}
	if err != nil || u == nil {
		return err
	}
	if store.OrgOf(u) == store.OrgID(e.OrgID) {
		err = s.eraseAccount(ctx, u.ID)
	} else { // KyIdentity uses no subject twice, so the person is gone; what is another org's stays, as for user.erased
		err = s.store.Users().RevokeErasedSSOUser(ctx, u.ID)
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

// The routine read of the list repeats every erasure whose message never came. Once a day it starts over, for an
// entry that KyIdentity shows only later, as when an organisation gets Calendar back.
const (
	erasedAgain   = 24 * time.Hour
	erasedRunMost = 30 * time.Second
	erasedWaitMax = 30 * time.Minute
)

// erasedPosition is store.ErasedPositionSetting: everybody up to this entry of the issuer's list is done. The
// entry is named too, so that another list is noticed: one that starts again, or goes back to older numbers,
// doesn't have the same entry there.
type erasedPosition struct {
	Issuer   string `json:"issuer"`
	Revision int64  `json:"revision"` // 0: nobody yet
	Entry    string `json:"entry"`    // SHA-256 of the person and their organisation
	Began    int64  `json:"began"`    // when this pass left the start of the list
}

func (p erasedPosition) after(e erasedSubject) erasedPosition {
	p.Revision, p.Entry = e.Revision, crypto.SHA256Hex([]byte(e.OrgID+" "+e.Sub))
	return p
}

// erasedRetry is store.ErasedRetrySetting: it spaces the runs after one that failed without getting further,
// whichever server is elected by then.
type erasedRetry struct {
	Wait int64 `json:"wait"` // in seconds; 0: the last run didn't fail
	At   int64 `json:"at"`   // no run before this time
}

func (r erasedRetry) after(now time.Time) erasedRetry {
	wait := min(max(2*time.Duration(r.Wait)*time.Second, 2*OrgsInterval), erasedWaitMax)
	return erasedRetry{Wait: int64(wait.Seconds()), At: now.Add(wait - OrgsInterval/2).Unix()} // before the run it lets through
}

// SyncErased applies KyIdentity's list of erased people (GET /api/suite/erased) as it grows, so that an erasure
// whose message was lost is made up for. Multi-tenant installs with a live KyIdentity provider only.
//
// Two servers may do this at once: an erasure can be repeated, and each writes only a position whose people it
// found done, so the worst is that some are read again.
func (s *Server) SyncErased(ctx context.Context) {
	// With ctx over, this server stops, or isn't the elected one any more.
	if err := s.syncErased(ctx); err != nil && ctx.Err() == nil {
		log.Printf("suite: erased: %s", store.LogText(err))
	}
}

func (s *Server) syncErased(ctx context.Context) error {
	ten, err := s.store.Tenancy(ctx)
	if err != nil || !ten.Multi {
		return err
	}
	p := s.signin.Load()
	if p == nil || p.Kind != sso.KindKyIdentity {
		return nil
	}
	v, err := s.store.Settings().GetSettings(ctx, sso.KeyBound, store.ErasedPendingSetting, store.ErasedPositionSetting, store.ErasedRetrySetting)
	if err != nil {
		return err
	}
	if v[sso.KeyBound] != p.Binding || v[store.ErasedPendingSetting] != "" { // eraseAfterRestore reads all of it first
		return nil
	}
	var retry, next erasedRetry
	_ = json.Unmarshal([]byte(v[store.ErasedRetrySetting]), &retry) // none or unreadable: run now
	if wait := time.Until(time.Unix(retry.At, 0)); wait > 0 && wait <= erasedWaitMax {
		return nil
	}
	further, err := s.readErased(ctx, p, v[store.ErasedPositionSetting])
	if err != nil && !further {
		next = retry.after(time.Now())
	}
	if next != retry {
		err = errors.Join(err, s.saveErased(ctx, store.ErasedRetrySetting, next))
	}
	return err
}

// saveErased stores what a run found, also when ctx ended it.
func (s *Server) saveErased(ctx context.Context, key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return s.store.Settings().SetSetting(ctx, key, string(raw))
}

// readErased reads the list from its position to its end, as far as erasedRunMost allows, and says whether the
// position got further. Whoever can't be erased now holds the position, not the people behind them.
func (s *Server) readErased(ctx context.Context, p *sso.Provider, position string) (further bool, err error) {
	bound := p.Binding
	dir, err := p.SuiteDirectory()
	if err != nil {
		return false, err
	}
	var stored erasedPosition
	_ = json.Unmarshal([]byte(position), &stored) // none or unreadable: read all
	now := time.Now()
	start := erasedPosition{Issuer: bound, Began: now.Unix()}
	at := stored
	if age := now.Sub(time.Unix(at.Began, 0)); at.Issuer != bound || at.Revision <= 0 || age < 0 || age >= erasedAgain {
		at = start
	}
	runCtx, cancel := context.WithTimeout(ctx, erasedRunMost)
	defer cancel()
	defer func() {
		if at == stored || at.Revision == 0 && stored.Revision == 0 {
			return
		}
		if serr := s.saveErased(ctx, store.ErasedPositionSetting, at); serr != nil {
			further, err = false, errors.Join(err, serr)
		}
	}()
	since, check := max(at.Revision-1, 0), at.Revision > 0
	var held error
	stop := func(err error) (bool, error) {
		if further && runCtx.Err() != nil { // out of time: the next run goes on from here
			err = nil
		}
		return further, errors.Join(held, err)
	}
	for {
		page, more, err := suiteErased(runCtx, dir, since)
		if err != nil {
			return stop(err)
		}
		if check { // the page begins with the entry of the position, if it is still the same list
			check = false
			if len(page) == 0 || at.after(page[0]) != at {
				at, since = start, 0
				continue
			}
		}
		for _, e := range page {
			since = e.Revision
			if e.Revision == at.Revision {
				continue
			}
			if err := s.eraseSubject(runCtx, bound, e); err != nil {
				if runCtx.Err() != nil {
					return stop(err)
				}
				if held == nil {
					held = fmt.Errorf("the erasure at revision %d waits: %w", e.Revision, err)
				}
			}
			if held == nil {
				at, further = at.after(e), true
			}
		}
		if !more {
			return further, held
		}
	}
}
