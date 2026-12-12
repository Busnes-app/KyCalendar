/// <reference types="vite/client" />
/** The build's brand profile, from KY_BRAND in vite.config.ts. */
declare const __KY_BRAND__: 'ky' | 'krotri';
declare const __KY_HOSTED_WEB__: boolean;
declare module 'virtual:calendar-wasm' {
  export const url: string;
  export const pin: string;
}
