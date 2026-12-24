import { useId, useRef, useState, type KeyboardEvent, type ReactNode } from 'react';

/** One tab of a strip of DropTabs, and the panel it drops down. */
export interface DropTab {
  /** What tells the tab from the others of its strip; never shown. */
  id: string;
  /** The words of the tab, and the name of its panel: "Bucket details". */
  title: string;
  /** What it shows, for the hint of the tab: "the details of this bucket". */
  what: string;
  /** What is said beside the tab while its panel is closed; nothing by default. */
  summary?: ReactNode;
  /**
   * Whether what the panel holds is made - and so asks the API - only once
   * it is first opened. It is kept, with what was typed into it, when it is
   * closed again.
   */
  lazy?: boolean;
  /** A class of its own beside the panel's. */
  className?: string;
  /** What the panel holds; a function is told whether the panel is open. */
  children: ReactNode | ((open: boolean) => ReactNode);
}

interface DropTabsProps {
  /** The name of the strip: "About this bucket". */
  label: string;
  /** The tabs, in the order they are shown. */
  tabs: readonly DropTab[];
  /** The id of the tab whose panel is open at first; none by default. Nothing of it is remembered. */
  startOpen?: string;
}

/**
 * Tabs that drop down (PLAN BM.1): a strip of buttons styled as tabs in a
 * group, each a disclosure that says whether its panel is open
 * (`aria-expanded`) and which panel it opens (`aria-controls`). At most one
 * panel is open, below the strip, under a heading of its title that only
 * assistive technology shows; pressing the open tab closes it, and so does
 * Escape, which puts the keyboard back on its tab. A panel once made is
 * kept, hidden, with what was typed into it. They are not ARIA tabs, which
 * always show one panel: these can all be closed. Bucket details and
 * Transformations are two of them, on the page of a bucket.
 */
export function DropTabs({ label, tabs, startOpen }: DropTabsProps) {
  const baseId = useId();
  const [open, setOpen] = useState<string | undefined>(startOpen);
  // The tabs whose panels were made: those not lazy, and those opened once.
  const [made, setMade] = useState<ReadonlySet<string>>(
    () => new Set(tabs.filter((tab) => tab.lazy !== true || tab.id === startOpen).map((tab) => tab.id)),
  );
  const buttons = useRef(new Map<string, HTMLButtonElement>());

  const toggle = (id: string) => {
    setOpen(open === id ? undefined : id);
    if (!made.has(id)) {
      setMade(new Set([...made, id]));
    }
  };

  // Escape closes the open panel - from its tab or from inside it - unless
  // something inside heard it first (the details of a row), it was pressed
  // in a dialog or a question of a panel, which is the dialog's to close, or
  // it ends the composition of a word (an input method).
  const closeOnEscape = (event: KeyboardEvent<HTMLDivElement>) => {
    if (event.key !== 'Escape' || event.defaultPrevented || event.nativeEvent.isComposing || open === undefined) {
      return;
    }
    if (event.target instanceof Element && event.target.closest('dialog, [role="dialog"], [role="alertdialog"]') !== null) {
      return;
    }
    event.stopPropagation();
    buttons.current.get(open)?.focus();
    setOpen(undefined);
  };

  const idOf = (tab: DropTab, part: 'tab' | 'title' | 'summary' | 'panel' | 'heading') => `${baseId}-${part}-${tab.id}`;

  return (
    // Escape is heard on the whole for the controls inside it: the strip itself is not something to press.
    <div className="drop-tabs" onKeyDown={closeOnEscape}>
      <div className="drop-tabs-strip" role="group" aria-label={label}>
        {tabs.map((tab) => {
          const isOpen = open === tab.id;
          const summary = isOpen || tab.summary === undefined ? undefined : tab.summary;
          return (
            <span key={tab.id} className="drop-tabs-item">
              <button
                ref={(button) => {
                  if (button === null) {
                    buttons.current.delete(tab.id);
                  } else {
                    buttons.current.set(tab.id, button);
                  }
                }}
                type="button"
                id={idOf(tab, 'tab')}
                className={`drop-tabs-tab${isOpen ? ' active' : ''}`}
                aria-expanded={isOpen}
                aria-controls={idOf(tab, 'panel')}
                aria-describedby={summary === undefined ? undefined : idOf(tab, 'summary')}
                title={isOpen ? `Hide ${tab.what}` : `Show ${tab.what}`}
                onClick={() => {
                  toggle(tab.id);
                }}
              >
                <span id={idOf(tab, 'title')}>{tab.title}</span>
                <i className={`bi ${isOpen ? 'bi-chevron-up' : 'bi-chevron-down'}`} aria-hidden="true" />
              </button>
              {summary === undefined ? null : (
                <span id={idOf(tab, 'summary')} className="drop-tabs-summary">
                  {summary}
                </span>
              )}
            </span>
          );
        })}
      </div>
      {tabs.map((tab) => {
        const isOpen = open === tab.id;
        return (
          <section
            key={tab.id}
            id={idOf(tab, 'panel')}
            className={`card card-body panel drop-tabs-panel${tab.className === undefined ? '' : ` ${tab.className}`}`}
            aria-labelledby={idOf(tab, 'heading')}
            hidden={!isOpen}
          >
            {/* The panel's heading, for those who move by headings: the tab says it to the eye. */}
            <h2 id={idOf(tab, 'heading')} className="visually-hidden">
              {tab.title}
            </h2>
            {made.has(tab.id) ? (typeof tab.children === 'function' ? tab.children(isOpen) : tab.children) : null}
          </section>
        );
      })}
    </div>
  );
}
