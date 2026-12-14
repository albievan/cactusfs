import mark from '../assets/brand/cactusfs-trace-mark.svg';

/** How the logo is shown: the mark with the name and tagline, or the mark alone where there is no room. */
export type BrandLockupProps = {
  /** The mark alone: the folded sidebar. */
  markOnly?: boolean;
  /** Smaller, for the sidebar and the lock screen. */
  compact?: boolean;
};

/**
 * The CactusFS logo, the one of every screen (Albie, 2026-12-13, PLAN Goal
 * AG): the trace mark (PLAN Goal AE), the name in two greens and the tagline
 * set as text beside it. It is one image to a screen reader, named CactusFS.
 */
export function BrandLockup({ markOnly = false, compact = false }: BrandLockupProps) {
  if (markOnly) {
    return <img className="brand-lockup-mark brand-lockup-mark-only" src={mark} alt="CactusFS" />;
  }
  return (
    <span className={compact ? 'brand-lockup brand-lockup-compact' : 'brand-lockup'} role="img" aria-label="CactusFS">
      <img className="brand-lockup-mark" src={mark} alt="" />
      <span className="brand-lockup-words" aria-hidden="true">
        <span className="brand-lockup-name">
          cactus<span className="brand-lockup-fs">FS</span>
        </span>
        <span className="brand-lockup-tagline">Secure object storage</span>
      </span>
    </span>
  );
}
