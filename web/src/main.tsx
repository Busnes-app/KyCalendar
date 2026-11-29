import './theme';
import React from 'react';
import ReactDOM from 'react-dom/client';
import { App } from './App';
import { BookingPublic } from './pages/BookingPublic';
import { watchForUpdate } from './ky-ui/update.js';
import { NEW_LINK_KEY } from './eventForm';
import { names } from './brand';

// Keep registration in the bundled script so script-src 'self' permits it.
if (import.meta.env.PROD && 'serviceWorker' in navigator) {
  window.addEventListener('load', () => {
    void navigator.serviceWorker.register('/sw.js').catch(() => {});
  }, { once: true });
}

watchForUpdate({ name: names.calendar });

// /new is the "New meeting" deep link: keep its query for the calendar to open once signed in
// (sign-in, SSO included, returns to /), and leave the path. Nothing is stored server-side.
if (location.pathname === '/new') {
  sessionStorage.setItem(NEW_LINK_KEY, location.search);
  history.replaceState(null, '', '/#/calendar');
}

// Booking pages are for visitors without an account: no sign-in, no app shell.
const booking = location.pathname.startsWith('/book/');

ReactDOM.createRoot(document.getElementById('root')!).render(
  <React.StrictMode>
    {booking ? <BookingPublic path={location.pathname} /> : <App />}
  </React.StrictMode>
);
