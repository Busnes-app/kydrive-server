import './theme';
import React from 'react';
import ReactDOM from 'react-dom/client';
import { App } from './App';
import { watchForUpdate } from './ky-ui/update.js';
import { GuestPage } from './pages/GuestPage';
import { names } from './brand';

// Keep registration in the bundled script so script-src 'self' permits it.
if (import.meta.env.PROD && 'serviceWorker' in navigator) {
  window.addEventListener('load', () => {
    void navigator.serviceWorker.register('/sw.js').catch(err => console.warn('Service worker registration failed:', err));
  }, { once: true });
}

watchForUpdate({ name: names.drive });

ReactDOM.createRoot(document.getElementById('root')!).render(
  <React.StrictMode>
    {/^\/g(\/|$)/.test(location.pathname) ? <GuestPage /> : <App />}
  </React.StrictMode>
);
