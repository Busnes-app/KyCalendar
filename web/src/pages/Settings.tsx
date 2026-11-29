import React, { useEffect, useState } from 'react';
import { PageHeader } from '../components/ui';
import { JSON_HEADERS, REAUTH, failure, send } from '../admin';
import { names } from '../brand';

interface SettingsProps {
  settings: any;
}

interface ExemptStatus {
  networks: string;
  environment: string;
  exempted: number;
}

const NETWORKS_ROUTE = '/api/settings/rate-limit-networks';

// readStatus validates the route's reply at the boundary; anything else is null.
const readStatus = async (res: Response): Promise<ExemptStatus | null> => {
  const b = await res.json().catch(() => null);
  return b && typeof b.networks === 'string' && typeof b.environment === 'string' && typeof b.exempted === 'number' ? b : null;
};

const lines = (list: string) => list.split(',').filter(Boolean).join('\n');

// Office networks whose requests skip the per-address limits. One network per line.
const ExemptNetworks: React.FC = () => {
  const [status, setStatus] = useState<ExemptStatus | null>(null);
  const [text, setText] = useState('');
  const [saving, setSaving] = useState(false);
  const [message, setMessage] = useState('');
  const [error, setError] = useState('');

  const show = (s: ExemptStatus) => {
    setStatus(s);
    setText(lines(s.networks));
  };

  useEffect(() => {
    void send(NETWORKS_ROUTE).then(async (res) => {
      const s = res?.ok ? await readStatus(res) : null;
      if (s) show(s);
      else setError(res && !res.ok ? `Could not load the networks (HTTP ${res.status}).` : 'Could not load the networks.');
    });
  }, []);

  const save = async (e: React.FormEvent) => {
    e.preventDefault();
    setSaving(true);
    setMessage('');
    setError('');
    const res = await send(NETWORKS_ROUTE, {
      method: 'PUT',
      headers: JSON_HEADERS,
      body: JSON.stringify({ networks: text.split(/[\s,]+/).filter(Boolean).join(',') }),
    });
    setSaving(false);
    if (!res?.ok) {
      const f = await failure(res);
      setError(f.code === 'reauth_required' ? REAUTH : (f.error ?? 'Could not save the networks.'));
      return;
    }
    const body = await readStatus(res);
    if (!body) {
      setError('Could not read the saved networks. Reload the page.');
      return;
    }
    show(body);
    setMessage(body.networks ? 'Saved. These networks now skip the per-address limit.' : 'Saved. No network skips the limit.');
  };

  return (
    <form className="card form-card" onSubmit={save} aria-labelledby="exempt-heading">
      <h2 className="section-title" id="exempt-heading">Office networks</h2>
      <p className="field-hint card-body">
        Sign-in and calendar apps are limited per network address. Staff in one office usually share one address and can trip that limit
        together. Networks listed here skip it; per-account limits and the security check still apply.
      </p>
      <div className="form form-wide">
        <div className="field">
          <label htmlFor="exempt-networks">Networks that skip the per-address limit, one per line</label>
          <textarea
            id="exempt-networks"
            className="font-mono"
            rows={4}
            value={text}
            onChange={(e) => setText(e.target.value)}
            placeholder="203.0.113.0/24"
            aria-describedby="exempt-hint"
            disabled={!status}
          />
          <span className="field-hint" id="exempt-hint">
            List only networks you control: everyone behind a listed address loses the limit, so never add guest Wi-Fi, a VPN provider or
            your reverse proxy. The widest range accepted is /16 (IPv4) or /48 (IPv6).
          </span>
        </div>
        {error && <p role="alert">{error}</p>}
        {message && <p role="status">{message}</p>}
        {status && (
          <dl className="facts">
            {status.environment && (
              <>
                <dt>Also set by the server environment</dt>
                <dd className="font-mono">{status.environment.split(',').join(', ')}</dd>
              </>
            )}
            <dt>Requests that skipped the limit</dt>
            <dd>{status.exempted} since the last change or restart</dd>
          </dl>
        )}
      </div>
      <div className="form-actions card-footer">
        <button type="submit" disabled={saving || !status}>Save networks</button>
      </div>
    </form>
  );
};

interface BookingAdmin {
  allowed: boolean;
  available: boolean;
  prerequisite: string;
}

const BOOKING_ROUTE = '/api/admin/booking';
const PREREQ: Record<string, string> = {
  kypost_unpaired: `${names.calendar} is not paired with ${names.mail}, which mails the booking emails and invitations. Pair ${names.mail} (see Sign-in) to turn this on.`,
  scheduling_off: 'Invitations are off on this server (KYCALENDAR_SCHEDULING). Booking pages send invitations, so they need it on.',
};

const readBooking = async (res: Response): Promise<BookingAdmin | null> => {
  const b = await res.json().catch(() => null);
  return b && typeof b.allowed === 'boolean' && typeof b.available === 'boolean' && typeof b.prerequisite === 'string' ? b : null;
};

// The administrator switch for booking pages: off by default, and only possible with KyPost paired.
const BookingPagesCard: React.FC = () => {
  const [status, setStatus] = useState<BookingAdmin | null>(null);
  const [error, setError] = useState('');
  const [saving, setSaving] = useState(false);

  useEffect(() => {
    void send(BOOKING_ROUTE).then(async (res) => {
      const s = res?.ok ? await readBooking(res) : null;
      if (s) setStatus(s);
      else setError('Could not load the booking page setting.');
    });
  }, []);

  const toggle = async (allowed: boolean) => {
    setSaving(true);
    setError('');
    const res = await send(BOOKING_ROUTE, { method: 'PUT', headers: JSON_HEADERS, body: JSON.stringify({ allowed }) });
    setSaving(false);
    const s = res?.ok ? await readBooking(res) : null;
    if (s) {
      setStatus(s);
      return;
    }
    const f = await failure(res);
    setError(f.code === 'reauth_required' ? REAUTH : (f.error ?? 'Could not save the setting.'));
  };

  const blocked = !!status?.prerequisite && !status.allowed;
  return (
    <div className="card" aria-labelledby="booking-heading">
      <h2 className="section-title" id="booking-heading">Booking pages</h2>
      <p className="field-hint card-body">
        Members can publish a link where people outside your organisation pick a free time with them. Visitors see free times only, confirm by
        email, and get an ordinary invitation sent from the member's mailbox through {names.mail}.
      </p>
      <div className="form form-wide">
        <label className="check-row">
          <input
            type="checkbox"
            role="switch"
            checked={!!status?.allowed}
            disabled={!status || saving || blocked}
            aria-describedby={blocked ? 'booking-why' : undefined}
            onChange={(e) => void toggle(e.target.checked)}
          />
          Allow booking pages
        </label>
        {status?.prerequisite && <p role="note" id="booking-why">{PREREQ[status.prerequisite] ?? status.prerequisite}</p>}
        {error && <p role="alert">{error}</p>}
      </div>
    </div>
  );
};

const DRIVERS: Record<string, string> = { sqlite: 'SQLite', postgres: 'PostgreSQL', postgresql: 'PostgreSQL', pgx: 'PostgreSQL' };

export const Settings: React.FC<SettingsProps> = ({ settings }) => {
  const driver = String(settings?.db_driver || 'sqlite');
  const version = settings?.version ? String(settings.version) : '';
  return (
    <section>
      <PageHeader title="Server settings" lede="Where the server keeps its data, which version it runs, whether members may publish booking pages, and which office networks skip the per-address limit." />

      <div className="card">
        <h2 className="section-title">Database</h2>
        <dl className="facts">
          <dt>Engine</dt>
          <dd>
            <span className="badge">{DRIVERS[driver] ?? driver}</span>
          </dd>
        </dl>
        <p className="field-hint card-body">
          Set by <code>KY_DB_DRIVER</code> and <code>KY_DB_DSN</code> when the server starts. Backups capture SQLite only; see Backups.
        </p>
      </div>

      <div className="card">
        <h2 className="section-title">About</h2>
        <dl className="facts">
          <dt>Version</dt>
          <dd>{version || 'Unknown'}</dd>
        </dl>
        <p className="field-hint card-body">
          Stamped into the server when it was built. <code>dev</code> means it was built from source, not from a release.
        </p>
      </div>

      <BookingPagesCard />

      <ExemptNetworks />
    </section>
  );
};
