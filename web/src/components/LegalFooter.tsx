import { createContext, useContext, useEffect } from 'react';
import build from '../ky-ui/brand-build.json';

// The legal footer every page ends with: the EULA · Privacy Policy links (hosted build only), the
// operator line, then the boxed "Code not verified" notice. The hosted (Krotri) build shows the
// notice on every page, as KyCalendar, KyMessages and KyPost do; the self-hosted (Ky) build shows it
// only where `notice` is set (pages that handle keys).
const brand: Pick<typeof build, 'strings' | 'suite'> & { legal?: { eula: string; privacy: string } } = build;

// D13 (amended 29 Nov) fixes this wording; the suite name follows the brand catalogue.
export const NOTICE = `Code not verified: you're trusting ${brand.suite}'s server for this page.`;

/** The suite's boxed "Code not verified" notice (`.ky-code-notice` in styles/theme.css). */
export function CodeNotice() {
  return <p className="ky-code-notice" role="note">{NOTICE}</p>;
}

/** Set by the app frame: a page that handles keys turns the notice on in the self-hosted build. */
export const CodeNoticeContext = createContext<(on: boolean) => void>(() => {});

/** Shows the notice under the legal footer while the calling page is mounted. */
export function useCodeNotice() {
  const show = useContext(CodeNoticeContext);
  useEffect(() => { show(true); return () => show(false); }, [show]);
}

export function LegalFooter({ notice = false }: { notice?: boolean }) {
  return (
    <footer className="ky-legal-footer">
      {brand.legal && <div className="ky-legal-links">
        <a href={brand.legal.eula} target="_blank" rel="noopener noreferrer">EULA</a>
        <span aria-hidden="true">·</span>
        <a href={brand.legal.privacy} target="_blank" rel="noopener noreferrer">Privacy Policy</a>
      </div>}
      <p className="ky-legal-line">{brand.strings.operatorLine}</p>
      {(brand.legal || notice) && <CodeNotice />}
    </footer>
  );
}
