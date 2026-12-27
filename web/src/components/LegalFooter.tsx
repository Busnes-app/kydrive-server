import build from '../ky-ui/brand-build.json';

// The legal footer every page ends with: the EULA · Privacy Policy links (hosted build only), then
// the operator line.
const brand: Pick<typeof build, 'strings'> & { legal?: { eula: string; privacy: string } } = build;

export function LegalFooter() {
  return (
    <footer className="ky-legal-footer">
      {brand.legal && <div className="ky-legal-links">
        <a href={brand.legal.eula} target="_blank" rel="noopener noreferrer">EULA</a>
        <span aria-hidden="true">·</span>
        <a href={brand.legal.privacy} target="_blank" rel="noopener noreferrer">Privacy Policy</a>
      </div>}
      <p className="ky-legal-line">{brand.strings.operatorLine}</p>
    </footer>
  );
}
