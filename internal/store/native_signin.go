package store

import (
	"context"
	"database/sql"
	"errors"
	"net/netip"
	"strings"
	"time"
)

// Native Android sign-in (Calendar Android design C-1, the Wave 3 Chat pattern).

// maxNativeFlows is the pending-flow count at which CreateNativeFlow starts evicting. It is a
// soft ceiling: when no flow is old and over-represented enough to evict, a caller still under
// its fair share is admitted above it. Tests lower it with SetMaxNativeFlowsForTest.
var maxNativeFlows = 10000

// SetMaxNativeFlowsForTest sets the eviction threshold and returns a function restoring it.
func SetMaxNativeFlowsForTest(n int) (restore func()) {
	old := maxNativeFlows
	maxNativeFlows = n
	return func() { maxNativeFlows = old }
}

// ErrNativeFlowQuota refuses a native flow over its address prefix's pending quota.
var ErrNativeFlowQuota = errors.New("native sign-in quota exceeded")

const (
	// NativeFlowTTL covers KyIdentity's 5-minute login, its 10-minute keyring handoff, the
	// 60 s code and binding and a margin.
	NativeFlowTTL = 18 * time.Minute
	// NativeSessionTTL and NativeSessionIdleTTL are a native session's hard and idle caps.
	NativeSessionTTL     = 30 * 24 * time.Hour
	NativeSessionIdleTTL = 14 * 24 * time.Hour
	// NativeTombstoneTTL keeps a native session's tombstone past its hard cap, so the app can
	// tell a revoked session from an expired one.
	NativeTombstoneTTL = 100 * 24 * time.Hour

	nativeFlowMinEvict   = 60 * time.Second
	nativeLeafQuota      = 100
	nativeV6MidQuota     = 400
	nativeV6AggQuota     = 1000
	nativeV4AggQuota     = 500
	nativeLeafFair       = 2
	nativeV6MidFair      = 8
	nativeV6AggFair      = 20
	nativeV4AggFair      = 10
	nativeFlowColumns    = "state_hash, nonce, code_challenge, keyring_pk_hash, fresh, prefix_leaf, prefix_mid, prefix_agg, created_ms, expires_ms"
	nativeFlowPlaceholds = "?, ?, ?, ?, ?, ?, ?, ?, ?, ?"
)

// NativeFlow is one pending native authorization. StateHash is SHA-256 of the state the app
// holds; KeyringPKHash is SHA-256 of its ephemeral keyring public key.
type NativeFlow struct {
	StateHash, Nonce, CodeChallenge, KeyringPKHash string
	// Fresh flows asked KyIdentity for prompt=login, max_age=0 and MFA.
	Fresh                            bool
	PrefixLeaf, PrefixMid, PrefixAgg string
	CreatedAt, ExpiresAt             time.Time
}

// NativePrefixHierarchy maps a client address to its quota prefixes: IPv4 /32, /24, /24 and
// IPv6 /64, /56, /48. Callers store keyed hashes of these, never the prefixes themselves; only
// the "v4:"/"v6:" family tag before the first colon must survive, because the quotas differ by
// family.
func NativePrefixHierarchy(rawIP string) (leaf, mid, agg string) {
	addr, err := netip.ParseAddr(strings.TrimSpace(rawIP))
	if err != nil {
		return "unknown:/0", "unknown:/0", "unknown:/0"
	}
	addr = addr.Unmap()
	if addr.Is4() {
		p32, _ := addr.Prefix(32)
		p24, _ := addr.Prefix(24)
		return "v4:" + p32.String(), "v4:" + p24.String(), "v4:" + p24.String()
	}
	p64, _ := addr.Prefix(64)
	p56, _ := addr.Prefix(56)
	p48, _ := addr.Prefix(48)
	return "v6:" + p64.String(), "v6:" + p56.String(), "v6:" + p48.String()
}

func nativeBlockQuotas(agg string) (midQuota, aggQuota, midFair, aggFair int) {
	if strings.HasPrefix(agg, "v6:") {
		return nativeV6MidQuota, nativeV6AggQuota, nativeV6MidFair, nativeV6AggFair
	}
	return nativeV4AggQuota, nativeV4AggQuota, nativeV4AggFair, nativeV4AggFair
}

// CreateNativeFlow stores f under hierarchical per-prefix quotas. At the global cap it evicts
// the oldest flow of the most over-represented prefix (never one younger than a minute), so a
// flood from one block never locks out unrelated callers.
func (s *sessionStore) CreateNativeFlow(ctx context.Context, f *NativeFlow, now time.Time) error {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	nowMs := now.UTC().UnixMilli()
	if _, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM native_signin_flows WHERE expires_ms <= ?`), nowMs); err != nil {
		return err
	}
	count := func(q string, args ...any) (int, error) {
		var n int
		err := tx.QueryRowContext(ctx, s.store.rebind(q), args...).Scan(&n)
		return n, err
	}
	leaf, err := count(`SELECT COUNT(*) FROM native_signin_flows WHERE prefix_leaf = ?`, f.PrefixLeaf)
	if err != nil {
		return err
	}
	mid, err := count(`SELECT COUNT(*) FROM native_signin_flows WHERE prefix_mid = ?`, f.PrefixMid)
	if err != nil {
		return err
	}
	agg, err := count(`SELECT COUNT(*) FROM native_signin_flows WHERE prefix_agg = ?`, f.PrefixAgg)
	if err != nil {
		return err
	}
	midQuota, aggQuota, midFair, aggFair := nativeBlockQuotas(f.PrefixAgg)
	if leaf >= nativeLeafQuota || mid >= midQuota || agg >= aggQuota {
		return ErrNativeFlowQuota
	}
	total, err := count(`SELECT COUNT(*) FROM native_signin_flows`)
	if err != nil {
		return err
	}
	if total >= maxNativeFlows {
		var victim string
		err := tx.QueryRowContext(ctx, s.store.rebind(`
SELECT f.state_hash FROM native_signin_flows f
JOIN (SELECT prefix_agg, COUNT(*) AS agg_cnt FROM native_signin_flows GROUP BY prefix_agg) a ON a.prefix_agg = f.prefix_agg
JOIN (SELECT prefix_mid, COUNT(*) AS mid_cnt FROM native_signin_flows GROUP BY prefix_mid) m ON m.prefix_mid = f.prefix_mid
JOIN (SELECT prefix_leaf, COUNT(*) AS leaf_cnt FROM native_signin_flows GROUP BY prefix_leaf) l ON l.prefix_leaf = f.prefix_leaf
WHERE f.created_ms <= ? AND (l.leaf_cnt > ?
  OR (f.prefix_agg LIKE 'v6:%' AND (m.mid_cnt > ? OR a.agg_cnt > ?))
  OR (f.prefix_agg NOT LIKE 'v6:%' AND a.agg_cnt > ?))
ORDER BY a.agg_cnt DESC, m.mid_cnt DESC, l.leaf_cnt DESC, f.created_ms ASC, f.state_hash ASC
LIMIT 1`), now.Add(-nativeFlowMinEvict).UTC().UnixMilli(), nativeLeafFair, nativeV6MidFair, nativeV6AggFair, nativeV4AggFair).Scan(&victim)
		switch {
		case err == nil:
			if _, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM native_signin_flows WHERE state_hash = ?`), victim); err != nil {
				return err
			}
		case !errors.Is(err, sql.ErrNoRows):
			return err
		case leaf >= nativeLeafFair || mid >= midFair || agg >= aggFair:
			return ErrNativeFlowQuota
		}
	}
	if _, err := tx.ExecContext(ctx, s.store.rebind(`INSERT INTO native_signin_flows (`+nativeFlowColumns+`) VALUES (`+nativeFlowPlaceholds+`)`),
		f.StateHash, f.Nonce, f.CodeChallenge, f.KeyringPKHash, f.Fresh, f.PrefixLeaf, f.PrefixMid, f.PrefixAgg,
		f.CreatedAt.UTC().UnixMilli(), f.ExpiresAt.UTC().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

// ConsumeNativeFlow deletes and returns the live flow for stateHash: it is single-use.
func (s *sessionStore) ConsumeNativeFlow(ctx context.Context, stateHash string, now time.Time) (*NativeFlow, error) {
	var f NativeFlow
	var created, expires int64
	err := s.store.db.QueryRowContext(ctx, s.store.rebind(`DELETE FROM native_signin_flows WHERE state_hash = ? AND expires_ms > ?
RETURNING `+nativeFlowColumns), stateHash, now.UTC().UnixMilli()).Scan(
		&f.StateHash, &f.Nonce, &f.CodeChallenge, &f.KeyringPKHash, &f.Fresh, &f.PrefixLeaf, &f.PrefixMid, &f.PrefixAgg, &created, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	f.CreatedAt, f.ExpiresAt = time.UnixMilli(created).UTC(), time.UnixMilli(expires).UTC()
	return &f, nil
}

// NativeSessionEnd says why a native token no longer finds a session.
type NativeSessionEnd int

const (
	// NativeSessionUnknown: no tombstone; the token never named a native session, or its
	// tombstone aged out.
	NativeSessionUnknown NativeSessionEnd = iota
	// NativeSessionRevoked: the session was deleted while still live (sign-out, back-channel
	// logout, deactivation, an administrator).
	NativeSessionRevoked
	// NativeSessionExpired: the session reached its idle or hard cap.
	NativeSessionExpired
)

// NativeSessionEnded reads the tombstone the delete trigger left for tokenHash. A session
// deleted before its deadline was revoked; one past it expired. A revoke shortly before a
// deadline reads as expired once that deadline passes.
func (s *sessionStore) NativeSessionEnded(ctx context.Context, tokenHash string, now time.Time) (NativeSessionEnd, error) {
	var expires, hard time.Time
	err := s.store.db.QueryRowContext(ctx, s.store.rebind(`SELECT expires_at, hard_expires_at FROM native_session_tombstones WHERE token_hash = ?`), tokenHash).Scan(&expires, &hard)
	if errors.Is(err, sql.ErrNoRows) {
		return NativeSessionUnknown, nil
	}
	if err != nil {
		return NativeSessionUnknown, err
	}
	if !now.Before(expires) || !now.Before(hard) {
		return NativeSessionExpired, nil
	}
	return NativeSessionRevoked, nil
}

func (s *sessionStore) cleanNativeSignin(ctx context.Context, now time.Time) error {
	if _, err := s.store.db.ExecContext(ctx, s.store.rebind(`DELETE FROM native_signin_flows WHERE expires_ms <= ?`), now.UnixMilli()); err != nil {
		return err
	}
	_, err := s.store.db.ExecContext(ctx, s.store.rebind(`DELETE FROM native_session_tombstones WHERE hard_expires_at <= ?`), now.Add(-NativeTombstoneTTL))
	return err
}

func nullTime(t *time.Time) sql.NullTime {
	if t == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: t.UTC(), Valid: true}
}
