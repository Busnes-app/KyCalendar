// Display names and the brand line, from ky-ui's brand.json (brand-krotri.json when
// vite.config.ts selects Krotri). No runtime name override:
// the app_name setting (KY_APP_NAME) is not the display name.
import brand from './ky-ui/brand.json';

/** The build's profile: 'krotri' only when vite.config.ts selected it from KY_BRAND. */
export const profile = __KY_BRAND__;

/** What the whole family of apps is called, as in "uses Ky". */
export const suite = brand.suite;

const p = brand.products;
export const names = {
  calendar: p.kycalendar.name,
  mail: p.kypost.name,
  drive: p.kydrive.name,
  chat: p.kymessage.name,
  account: p.kyidentity.name,
};

/** The sign-in and About line; only an install busnes.app LLC operates shows the operator line. */
export const brandLine = (operated: boolean) => operated ? brand.strings.operatorLine : brand.strings.technologyLine;

/** What a browser user trusts, said once in a hosted member's Settings → Account (owner decision 2026-12-27). */
export const TRUST_TEXT = [brand.strings.browserTrustLine, brand.strings.phoneAppsLine, brand.strings.phoneSignInLine].filter(Boolean).join(' ');

/** What a shared calendar doesn't prove, said beside the safety number (docs/CONTENT-ENCRYPTION-FORMAT.md). */
export const WRITER_TEXT = "In a calendar you share, or that is shared with you, the app can't prove who wrote an entry: everybody who can open it holds the same key, also those who may only read, and the server decides whose changes it takes.";
