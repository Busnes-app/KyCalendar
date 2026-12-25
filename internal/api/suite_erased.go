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
// one (an account of another org than the entry's is left alone), and keeps the deletion of whoever has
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
	if err != nil || u == nil || store.OrgOf(u) != store.OrgID(e.OrgID) {
		return err
	}
	if err := s.eraseAccount(ctx, u.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return nil
}
