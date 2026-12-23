package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kycalendar/internal/sso"
	"github.com/Busnes-app/kycalendar/internal/store"
)

// SyncStoragePool is called by the elected org worker after a successful mirror poll.
// Each bounded batch is snapshotted durably before HTTP, so takeover retries exact bytes.
// No network call holds an org's write lock. The mirror job and early-refresh job share the
// same persisted snapshots and idempotent result handling.
func (s *Server) SyncStoragePool(ctx context.Context) {
	if err := s.syncStoragePool(ctx); err != nil {
		log.Printf("suite: storage: %s", store.LogText(err))
	}
}

// SyncStorageRefresh runs only inside the existing elected application worker. It reports
// whether any org was due or the pass failed, so the worker polls again soon.
func (s *Server) SyncStorageRefresh(ctx context.Context) bool {
	due, err := s.reportStoragePool(ctx, true)
	if err != nil {
		log.Printf("suite: storage refresh: %s", store.LogText(err))
	}
	return due || err != nil
}
func (s *Server) syncStoragePool(ctx context.Context) error {
	_, err := s.reportStoragePool(ctx, false)
	return err
}

// reportStoragePool reports the due orgs; due is whether there were any.
func (s *Server) reportStoragePool(ctx context.Context, early bool) (due bool, err error) {
	ten, err := s.store.Tenancy(ctx)
	if err != nil || !ten.Multi {
		return false, err
	}
	p := s.signin.Load()
	if p == nil || p.Kind != sso.KindKyIdentity {
		return false, nil
	}
	dir, err := p.SuiteDirectory()
	if err != nil {
		return false, err
	}
	v, err := s.store.Settings().GetSettings(ctx, store.ErasedPendingSetting)
	if err != nil || v[store.ErasedPendingSetting] != "" {
		return false, err
	}
	orgs, err := s.store.StorageReportOrgs(ctx, early)
	if err != nil || len(orgs) == 0 {
		return false, err
	}
	return true, s.sendStorageReports(ctx, dir, orgs)
}

func (s *Server) sendStorageReports(ctx context.Context, dir *suitedir.Client, orgs []store.StorageDemand) error {
	for chunk := range slices.Chunk(orgs, 200) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		begun, err := s.store.BeginStorageReports(ctx, chunk)
		if err != nil {
			return err
		}
		batch := make([]suitedir.StorageReport, 0, len(begun))
		pending := map[store.OrgID]store.StorageReport{}
		var refused error
		for _, b := range begun {
			switch {
			case errors.Is(b.Err, store.ErrStorageSequence):
				log.Printf("suite: storage: org %s needs operator sequence recovery", b.Report.Org)
			case errors.Is(b.Err, store.ErrNotFound):
			case b.Err != nil:
				if refused == nil {
					refused = fmt.Errorf("org %s: %w", b.Report.Org, b.Err)
				}
			default:
				r := b.Report
				pending[r.Org] = r
				batch = append(batch, suitedir.StorageReport{OrgID: string(r.Org), Seq: r.Seq, UsedBytes: r.UsedBytes, WantBytes: r.WantBytes})
			}
		}
		if err := s.sendStorageBatch(ctx, dir, batch, pending); err != nil {
			return err
		}
		if refused != nil {
			return refused
		}
	}
	return nil
}

// sendStorageBatch sends one batch and records the answers: grants in chunked transactions,
// stale and unknown_org answers one org at a time.
func (s *Server) sendStorageBatch(ctx context.Context, dir *suitedir.Client, batch []suitedir.StorageReport, pending map[store.OrgID]store.StorageReport) error {
	if len(batch) == 0 {
		return nil
	}
	answers, err := dir.ReportStorage(ctx, batch)
	if err != nil {
		return err
	}
	var grants []store.StorageGrant
	for _, a := range answers {
		org := store.OrgID(a.OrgID)
		r := pending[org]
		switch a.Result {
		case "ok":
			grants = append(grants, store.StorageGrant{Org: org, Seq: a.Seq, Ceiling: a.CeilingBytes, TTL: a.TTLSeconds})
		case "stale":
			err = s.store.StaleStorageReport(ctx, org, r.Seq, a.Seq)
			log.Printf("suite: storage: org %s report %d is stale; latest remote sequence %d; operator recovery required", org, r.Seq, a.Seq)
		case "unknown_org":
			err = s.store.ForgetStorageGrant(ctx, org, r.Seq)
		}
		if err != nil {
			return err
		}
	}
	return s.store.ApplyStorageGrants(ctx, grants)
}
