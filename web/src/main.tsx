import './theme';
// Go's WebAssembly glue, bundled into this integrity-checked entry; the vault module loads lazily.
import './vault/wasm_exec.js';
import React from 'react';
import ReactDOM from 'react-dom/client';
import { App } from './App';
import { watchForUpdate } from './ky-ui/update.js';
import { GuestPage } from './pages/GuestPage';
import { SharePage } from './pages/SharePage';
import { takeShareFragment } from './vault/links';
import { names } from './brand';
import { landKeyring, setLanding } from './vault/keyring';

// A public link's fragment (/s/#<id>.<key>) leaves the address bar before anything else runs.
const share = /^\/s\/?$/.test(location.pathname) ? takeShareFragment() : null;

// Upgrades unregister only this app's legacy worker; a verified page cannot install one.
if (import.meta.env.PROD && 'serviceWorker' in navigator) {
  void navigator.serviceWorker.getRegistration('/').then(async (registration) => {
    const worker = registration?.active ?? registration?.waiting ?? registration?.installing;
    if (worker?.scriptURL !== new URL('/sw.js', location.origin).href || !registration) return;
    await registration.unregister();
    for (const key of await caches.keys()) {
      if (key.startsWith('kydrive-')) await caches.delete(key);
    }
  }).catch(err => console.warn('Legacy service worker cleanup failed:', err));
}

watchForUpdate({ name: names.drive });

// A keyring sign-in returns with #kh= in the address bar: it is opened and stripped before the router mounts.
const landing = share === null && !/^\/g(\/|$)/.test(location.pathname) ? landKeyring() : Promise.resolve(null);

void landing.then(setLanding).finally(() => ReactDOM.createRoot(document.getElementById('root')!).render(
  <React.StrictMode>
    {share !== null ? <SharePage fragment={share} /> : /^\/g(\/|$)/.test(location.pathname) ? <GuestPage /> : <App />}
  </React.StrictMode>
));
