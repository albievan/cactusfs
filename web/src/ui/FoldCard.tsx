import { useId, useState, type ReactNode } from 'react';

interface FoldCardProps {
  /** The heading, and the name of the card's region: "Bucket details". */
  title: string;
  /** What it shows, for the hint of the chevron: "the details of this bucket". */
  what: string;
  /** What the heading still says while the card is folded; nothing by default. */
  summary?: ReactNode;
  /** Whether it begins folded, its heading alone shown. Nothing of the fold is remembered. */
  startFolded?: boolean;
  /**
   * Whether what it holds is made - and so asks the API - only once it is
   * first unfolded. It is kept, with what was typed into it, when it is
   * folded again.
   */
  lazy?: boolean;
  /** A class of its own beside the card's. */
  className?: string;
  /** What it holds; a function is told whether the card is folded. */
  children: ReactNode | ((folded: boolean) => ReactNode);
}

/**
 * A card of a bucket's page that folds under its heading (PLAN BG.1): a
 * chevron button that says whether it is open (`aria-expanded`) and which
 * body it opens (`aria-controls`), a short summary while folded where the
 * card has one, and the body below. Bucket details and Transformations are
 * two of them, side by side on the page of a bucket.
 */
export function FoldCard({ title, what, summary, startFolded = false, lazy = false, className, children }: FoldCardProps) {
  const headingId = useId();
  const bodyId = useId();
  const [folded, setFolded] = useState(startFolded);
  const [made, setMade] = useState(!lazy || !startFolded);
  return (
    <section className={`card card-body panel bucket-details${className === undefined ? '' : ` ${className}`}`} aria-labelledby={headingId}>
      <h2 id={headingId} className="bucket-details-heading">
        <button
          type="button"
          className="bucket-details-toggle"
          aria-expanded={!folded}
          aria-controls={bodyId}
          title={folded ? `Show ${what}` : `Hide ${what}`}
          onClick={() => {
            setFolded(!folded);
            setMade(true);
          }}
        >
          <i className={`bi ${folded ? 'bi-chevron-right' : 'bi-chevron-down'}`} aria-hidden="true" />
          {title}
        </button>
        {folded ? summary : null}
      </h2>
      <div id={bodyId} hidden={folded}>
        {made ? (typeof children === 'function' ? children(folded) : children) : null}
      </div>
    </section>
  );
}
