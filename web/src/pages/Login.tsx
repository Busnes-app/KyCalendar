import { LoginLoader } from '../LoginLoader';
import { names, profile } from '../brand';
import React, { useEffect, useState } from 'react';
import { Key, AlertCircle, LogIn } from 'lucide-react';
import { CaptchaWidget } from '../components/CaptchaWidget';
import { ThemeSwitcher } from '../components/ThemeSwitcher';
import { ensureCSRF, secureFetch } from '../api';
import { LegalFooter } from '../components/LegalFooter';

interface LoginProps {
  onSuccess: (user: any) => void;
  appName: string;
  /** The configured provider's button label; no button without one. */
  signinName?: string;
  emailFirst?: boolean;
  /** The SSO link asks the provider to check the credentials again (after signing out). */
  stepUp?: boolean;
  /** A message from the previous screen, such as a completed password change. */
  notice?: string;
}

const returnPath = () => location.pathname === '/login'
  ? new URLSearchParams(location.search).get('return_to') ?? '/'
  : location.pathname + location.search + location.hash;

function ssoStart(stepUp: boolean, explicit: boolean, loginHint?: string): string {
  const query = new URLSearchParams({ return_to: returnPath() });
  if (stepUp) query.set('step_up', '1');
  if (explicit) query.set('retry', '1');
  if (loginHint) query.set('login_hint', loginHint);
  return `/api/sso/kysignon/login?${query}`;
}

export function WebSSO({ hosted, stepUp, issuer }: { hosted: boolean; stepUp: boolean; issuer?: string }) {
  const query = new URLSearchParams(location.search);
  const failed = location.pathname === '/login' && query.get('sso_error') === '1';
  const [attempt, setAttempt] = useState(0);
  // An export-only sign-in of an account that has nothing here: only another one can bring anything else.
  const otherAccount = location.pathname === '/login' && query.get('sso_error') === 'nothing_to_export';
  const nothing = otherAccount && attempt === 0;
  const fresh = stepUp || otherAccount || (failed && query.get('step_up') === '1');
  const [startFailed, setStartFailed] = useState(false);
  const showError = startFailed || (failed && attempt === 0);
  const landing = returnPath();
  useEffect(() => {
    if (!hosted || showError || nothing) return;
    if (!__KY_HOSTED_WEB__) {
      location.replace(ssoStart(fresh, stepUp || attempt > 0));
      return;
    }
    const controller = new AbortController();
    void import('../calendarLogin').then(({ startCalendarLogin }) => {
      controller.signal.throwIfAborted();
      return startCalendarLogin(issuer, landing, fresh, !stepUp && attempt === 0, controller.signal);
    }).catch(() => { if (!controller.signal.aborted) setStartFailed(true); });
    return () => controller.abort();
  }, [hosted, showError, attempt, issuer, landing, fresh, stepUp, nothing]);
  if (nothing) return (
    <main className="ky-auth auth-page">
      <div className="ky-auth-body">
        <div className="ky-auth-card">
          <h1>Nothing to export</h1>
          <p>Your organisation isn’t active in {names.calendar}, and this account has no calendars or tasks here to take with you.</p>
          <button type="button" className="ky-auth-submit" onClick={() => setAttempt(1)}>Sign in with another account</button>
        </div>
      </div>
      <LegalFooter />
    </main>
  );
  if (!showError) return profile !== 'ky' ? <LoginLoader /> : null;
  return (
    <main className="ky-auth auth-page">
      <div className="ky-auth-body">
        <div className="ky-auth-card">
          <h1>Couldn't sign in</h1>
          <p>Single sign-on didn’t finish. Try again to continue.</p>
          <button type="button" className="ky-auth-submit" onClick={() => {
            if (!hosted) location.replace(ssoStart(fresh, true));
            else { setStartFailed(false); setAttempt(previous => previous + 1); }
          }}>Try again</button>
          {!hosted && <a className="ky-auth-link" href="/">Back to sign-in</a>}
        </div>
      </div>
      <LegalFooter />
    </main>
  );
}

type Step = { kind: 'email' } | { kind: 'password' } | { kind: 'sso'; hint: string };

export const Login: React.FC<LoginProps> = ({ onSuccess, appName, signinName, emailFirst = true, stepUp = false, notice }) => {
  const [step, setStep] = useState<Step>(signinName && emailFirst ? { kind: 'email' } : { kind: 'password' });
  const [email, setEmail] = useState('');
  const [username, setUsername] = useState<string>('');
  const [password, setPassword] = useState<string>('');
  const [captchaToken, setCaptchaToken] = useState<string>('');
  // A solved captcha is single-use: a failed attempt remounts the widget for a fresh one.
  const [captchaKey, setCaptchaKey] = useState<number>(0);
  const [loading, setLoading] = useState<boolean>(false);
  const [error, setError] = useState<string>('');

  const usePassword = () => {
    setError('');
    setStep({ kind: 'password' });
  };

  const chooseRoute = async (e: React.FormEvent) => {
    e.preventDefault();
    if (loading) return;
    const hint = email.trim();
    setError('');
    setLoading(true);
    try {
      await ensureCSRF();
      const response = await secureFetch('/api/auth/signin-route', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ email: hint }),
      });
      const answer: unknown = await response.json();
      if (response.ok && answer && typeof answer === 'object' && 'method' in answer) {
        if (answer.method === 'sso') {
          setStep({ kind: 'sso', hint });
          return;
        }
        if (answer.method === 'password') {
          usePassword();
          return;
        }
      }
      setError(response.status === 429 ? 'Too many sign-in attempts. Try again in a minute.' : 'Couldn’t check the sign-in method. Try again or use a password instead.');
    } catch {
      setError('Couldn’t check the sign-in method. Try again or use a password instead.');
    } finally {
      setLoading(false);
    }
  };

  const handleLogin = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    setLoading(true);

    try {
      await ensureCSRF();
      const resp = await secureFetch('/api/auth/login', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          username,
          password,
          captcha_token: captchaToken || undefined,
        }),
      });

      const data = await resp.json();
      if (!resp.ok) {
        throw new Error(data.error || 'Login failed');
      }

      if (data.authenticated) {
        onSuccess(data.user);
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Login failed');
      setCaptchaToken('');
      setCaptchaKey((k) => k + 1);
    } finally {
      setLoading(false);
    }
  };

  return (
    <main className="ky-auth auth-page">
      <div className="ky-auth-theme">
        <ThemeSwitcher />
      </div>

      <div className="ky-auth-body">
        <div className="ky-auth-brand">
          <img className="brand-mark" src="/app-icon.png" width={56} height={56} alt="" />
          <h1>{appName}</h1>
          <p>Your calendars, on your own server.</p>
        </div>

        <div className="ky-auth-card">
          {notice && !error && <p role="status" className="alert alert-success">{notice}</p>}
          {error && (
            <div role="alert" className="alert alert-error auth-error">
              <AlertCircle size={16} aria-hidden="true" />
              <span>{error}</span>
            </div>
          )}

          {step.kind === 'email' && (
            <form onSubmit={chooseRoute}>
              <div className="ky-auth-field">
                <label htmlFor="login-email">Email</label>
                <input id="login-email" type="email" autoComplete="email" autoCapitalize="none"
                  spellCheck={false} autoFocus required maxLength={255} readOnly={loading}
                  value={email} onChange={(event) => setEmail(event.target.value)} />
              </div>
              <button type="submit" className="ky-auth-submit" aria-disabled={loading}>
                {loading ? 'Checking…' : 'Continue'}
              </button>
              <button type="button" className="ky-auth-link" onClick={usePassword} disabled={loading}>Use a password instead</button>
            </form>
          )}
          {step.kind === 'sso' && (
            <>
              <a href={ssoStart(stepUp, true, step.hint)} className="ky-auth-sso" ref={(link) => { link?.focus(); }}>
                <Key aria-hidden="true" />
                Continue with {signinName}
              </a>
              <button type="button" className="ky-auth-link" onClick={usePassword}>Use a password instead</button>
            </>
          )}
          {step.kind === 'password' && (
            <form onSubmit={handleLogin}>
              <div className="ky-auth-field">
                <label htmlFor="login-username">Username</label>
                <input
                  id="login-username"
                  type="text"
                  autoComplete="username"
                  autoCapitalize="none"
                  spellCheck={false}
                  autoFocus
                  value={username}
                  onChange={(e) => setUsername(e.target.value)}
                  required
                />
              </div>

              <div className="ky-auth-field">
                <label htmlFor="login-password">Password</label>
                <input
                  id="login-password"
                  type="password"
                  autoComplete="current-password"
                  value={password}
                  onChange={(e) => setPassword(e.target.value)}
                  required
                />
              </div>

              <CaptchaWidget key={captchaKey} onToken={setCaptchaToken} />

              <button type="submit" className="ky-auth-submit" disabled={loading}>
                <LogIn aria-hidden="true" />
                {loading ? 'Signing in…' : 'Sign in'}
              </button>

              {signinName && (
                <>
                  <hr className="ky-auth-divider" />
                  <a href={ssoStart(stepUp, true)} className="ky-auth-sso">
                    <Key aria-hidden="true" />
                    Continue with {signinName}
                  </a>
                </>
              )}
            </form>
          )}
        </div>
      </div>
      <LegalFooter />
    </main>
  );
};
