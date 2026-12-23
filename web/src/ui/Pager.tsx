import { useId, useState, type FormEvent, type ReactNode } from 'react';

// The pager of a paged list (PLAN Goal BE): the same one above the list and
// below it, both drawn from one state the screen keeps, so that they move
// together. The screen decides what a page is and how to reach it; this
// draws the buttons, reads a page typed and says why one cannot be gone to.

/** Where a pager stands: above the list or below it. Its `nav` is named "Pages, top" or "Pages". */
export type PagerPlace = 'top' | 'bottom';

/** The accessible name of the `nav` of a pager in a place. */
export function pagerLabelOf(place: PagerPlace): string {
  return place === 'top' ? 'Pages, top' : 'Pages';
}

/** The words and hint of one button of a pager. */
export interface PagerButton {
  /** Its accessible name, for example "Next page". */
  name: string;
  /** Its hint. */
  title: string;
}

/** The words of the four buttons of a pager. */
export interface PagerNames {
  first: PagerButton;
  previous: PagerButton;
  next: PagerButton;
  last: PagerButton;
}

/** The words of a pager unless a list has its own: First, Previous, Next and Last page. */
export const PAGER_NAMES: PagerNames = {
  first: { name: 'First page', title: 'Go to the first page' },
  previous: { name: 'Previous page', title: 'Go to the page before' },
  next: { name: 'Next page', title: 'Go to the next page' },
  last: { name: 'Last page', title: 'Go to the last page' },
};

/** The most digits a page typed may have: more is no page of any list. */
const MOST_PAGE_DIGITS = 9;

/**
 * The page a typed text asks for: a whole number from 1, in digits and
 * nothing else (spaces around it aside); undefined for anything else.
 */
export function pageTypedOf(typed: string): number | undefined {
  const text = typed.trim();
  if (!new RegExp(`^\\d{1,${String(MOST_PAGE_DIGITS)}}$`).test(text)) {
    return undefined;
  }
  const page = Number(text);
  return page >= 1 ? page : undefined;
}

/**
 * Why page `page` of a list of `pages` pages cannot be gone to, in words, or
 * undefined when it can: a list whose number of pages is known.
 */
export function refuseOutOf(page: number, pages: number): string | undefined {
  if (page <= pages) {
    return undefined;
  }
  return pages === 1 ? 'There is only 1 page.' : `There are only ${pages.toLocaleString('en')} pages.`;
}

/**
 * Why page `page` cannot be gone to on a list that is read page by page
 * (a continuation token each) and whose end is not known yet: only the
 * pages reached, and the one after the last of them when it follows.
 */
export function refuseBeyondReached(page: number, reached: number, nextFollows: boolean): string | undefined {
  const most = reached + (nextFollows ? 1 : 0);
  if (page <= most) {
    return undefined;
  }
  return `Page ${page.toLocaleString('en')} is not reached yet: pages 1 to ${most.toLocaleString('en')} can be gone to; each Next page reads one more.`;
}

/** What a pager draws: one state of the screen's, drawn once above the list and once below. */
export interface PagerProps {
  /** Above the list or below it. */
  place: PagerPlace;
  /** The page shown, from 1. */
  page: number;
  /** How many pages there are, once that is known. */
  pages?: number;
  /** The words beside the buttons; "Page p", or "Page p of n" once n is known, unless given. */
  says?: string;
  /** Whether there is a page before; there is unless the first is shown, unless given. */
  hasPrevious?: boolean;
  /** Whether there is a page after. */
  hasNext: boolean;
  onFirst: () => void;
  onPrevious: () => void;
  onNext: () => void;
  /** Goes to the last page; with none, "Last page" is not offered as able. */
  onLast?: () => void;
  /**
   * Goes to a page typed, from 1, which `refuse` let through. It may read on
   * before it moves; what it says meanwhile is the `note`.
   */
  onGo: (page: number) => void;
  /**
   * Why a page typed cannot be gone to, in words, or undefined when it can.
   * Unless given: refused beyond `pages`, and refused but for the page shown
   * while `pages` is not known.
   */
  refuse?: (page: number) => string | undefined;
  /** The words of its buttons, where the list has its own. */
  names?: PagerNames;
  /** While true every button waits: something is read. */
  busy?: boolean;
  /** What the screen says of the pages: "Reading…", or why a page could not be gone to. */
  note?: string;
  /** A button beside the note - "Stop" a read the note says is on its way. */
  noteAction?: PagerButton & { onClick: () => void };
  /** More, after the buttons: the size of a page, for one. */
  children?: ReactNode;
}

/**
 * The pager of a paged list: first, previous, next and last page, where the
 * list stands, a page typed ("Go to page", Enter or Go), and what the list
 * adds. A page typed out of range is refused in words, by the pager it was
 * typed in, and nothing moves.
 */
export function Pager({
  place,
  page,
  pages,
  says,
  hasPrevious = page > 1,
  hasNext,
  onFirst,
  onPrevious,
  onNext,
  onLast,
  onGo,
  refuse,
  names = PAGER_NAMES,
  busy = false,
  note,
  noteAction,
  children,
}: PagerProps) {
  const id = useId();
  const [typed, setTyped] = useState('');
  const [refusal, setRefusal] = useState<string | null>(null);
  // A refusal is of the page it was typed on: another page, however it was
  // turned to, puts it away.
  const [refusedOn, setRefusedOn] = useState(page);
  if (page !== refusedOn) {
    setRefusedOn(page);
    setRefusal(null);
  }
  const words = says ?? (pages === undefined ? `Page ${page.toLocaleString('en')}` : `Page ${page.toLocaleString('en')} of ${pages.toLocaleString('en')}`);

  const go = (event: FormEvent) => {
    event.preventDefault();
    const asked = pageTypedOf(typed);
    if (asked === undefined) {
      setRefusal('Type a whole number from 1.');
      return;
    }
    const why = refuse !== undefined ? refuse(asked) : pages === undefined ? (asked === page ? undefined : 'The number of pages is not known yet.') : refuseOutOf(asked, pages);
    if (why !== undefined) {
      setRefusal(why);
      return;
    }
    setRefusal(null);
    setTyped('');
    onGo(asked);
  };

  return (
    <nav className={place === 'top' ? 'pager pager-top' : 'pager'} aria-label={pagerLabelOf(place)}>
      <button type="button" className="btn btn-outline-secondary" disabled={busy || !hasPrevious} onClick={onFirst} title={names.first.title}>
        <i className="bi bi-chevron-double-left" aria-hidden="true" /> <span className="btn-text">{names.first.name}</span>
      </button>
      <button type="button" className="btn btn-outline-secondary" disabled={busy || !hasPrevious} onClick={onPrevious} title={names.previous.title}>
        <i className="bi bi-chevron-left" aria-hidden="true" /> <span className="btn-text">{names.previous.name}</span>
      </button>
      <button type="button" className="btn btn-outline-secondary" disabled={busy || !hasNext} onClick={onNext} title={names.next.title}>
        <i className="bi bi-chevron-right" aria-hidden="true" /> <span className="btn-text">{names.next.name}</span>
      </button>
      <button
        type="button"
        className="btn btn-outline-secondary"
        disabled={busy || onLast === undefined}
        onClick={onLast}
        title={names.last.title}
      >
        <i className="bi bi-chevron-double-right" aria-hidden="true" /> <span className="btn-text">{names.last.name}</span>
      </button>
      <span className="pager-says">{words}</span>
      <form className="pager-go" onSubmit={go} aria-label={place === 'top' ? 'Go to a page, top' : 'Go to a page'}>
        <label htmlFor={`${id}-page`} className="visually-hidden">
          Go to page
        </label>
        <input
          id={`${id}-page`}
          className="form-control form-control-sm"
          type="text"
          inputMode="numeric"
          autoComplete="off"
          placeholder="Page"
          size={5}
          value={typed}
          aria-invalid={refusal !== null}
          aria-describedby={refusal === null ? undefined : `${id}-refused`}
          onChange={(event) => {
            setTyped(event.target.value);
            setRefusal(null);
          }}
        />
        <button type="submit" className="btn btn-outline-secondary" disabled={busy} title="Go to the page typed">
          <i className="bi bi-arrow-return-right" aria-hidden="true" /> <span className="btn-text">Go</span>
        </button>
      </form>
      {children}
      {refusal === null ? null : (
        <span className="pager-note form-hint" id={`${id}-refused`} role="alert">
          {refusal}
        </span>
      )}
      {note === undefined ? null : (
        // Said in both pagers, announced by the one below only.
        <span className="pager-note form-hint" role={place === 'bottom' ? 'status' : undefined}>
          {note}
          {noteAction === undefined ? null : (
            <>
              {' '}
              <button type="button" className="btn btn-outline-secondary btn-sm pager-note-action" onClick={noteAction.onClick} title={noteAction.title}>
                {noteAction.name}
              </button>
            </>
          )}
        </span>
      )}
    </nav>
  );
}
