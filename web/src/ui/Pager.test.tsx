import { fireEvent, render, screen, within } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';

import { newestFirstBeforeOf, newestFirstPageOf, newestFirstPagesOf, oldestFirstLastAfterOf, oldestFirstPageOf } from '../screens/AuditScreen';
import { Pager, pagerLabelOf, pageTypedOf, refuseBeyondReached, refuseOutOf } from './Pager';

// The pager of a paged list (PLAN Goal BE).

describe('a page typed', () => {
  it.each([
    { typed: '1', page: 1 },
    { typed: '42', page: 42 },
    { typed: ' 7 ', page: 7 },
    { typed: '007', page: 7 },
    { typed: '999999999', page: 999_999_999 },
    { typed: '0', page: undefined },
    { typed: '', page: undefined },
    { typed: '   ', page: undefined },
    { typed: '-1', page: undefined },
    { typed: '+1', page: undefined },
    { typed: '1.0', page: undefined },
    { typed: '2.5', page: undefined },
    { typed: '1e3', page: undefined },
    { typed: 'three', page: undefined },
    { typed: '1 2', page: undefined },
    { typed: '1000000000', page: undefined },
    { typed: '٣', page: undefined },
  ])('reads "$typed" as $page', ({ typed, page }) => {
    expect(pageTypedOf(typed)).toBe(page);
  });
});

describe('the refusals of a page typed', () => {
  it.each([
    { page: 1, pages: 1, said: undefined },
    { page: 3, pages: 3, said: undefined },
    { page: 2, pages: 1, said: 'There is only 1 page.' },
    { page: 4, pages: 3, said: 'There are only 3 pages.' },
    { page: 1001, pages: 1000, said: 'There are only 1,000 pages.' },
  ])('page $page of $pages: $said', ({ page, pages, said }) => {
    expect(refuseOutOf(page, pages)).toBe(said);
  });

  it.each([
    { page: 2, reached: 2, next: false, said: undefined },
    { page: 3, reached: 2, next: true, said: undefined },
    { page: 3, reached: 2, next: false, said: 'Page 3 is not reached yet: pages 1 to 2 can be gone to; each Next page reads one more.' },
    { page: 5, reached: 2, next: true, said: 'Page 5 is not reached yet: pages 1 to 3 can be gone to; each Next page reads one more.' },
  ])('page $page with $reached reached, a next one following: $next', ({ page, reached, next, said }) => {
    expect(refuseBeyondReached(page, reached, next)).toBe(said);
  });
});

describe('the pages of the audit trail, numbered from 1 without gaps', () => {
  it.each([
    { latest: 0, pages: 1 },
    { latest: 1, pages: 1 },
    { latest: 50, pages: 1 },
    { latest: 51, pages: 2 },
    { latest: 120, pages: 3 },
  ])('newest first, $latest records make $pages pages', ({ latest, pages }) => {
    expect(newestFirstPagesOf(latest)).toBe(pages);
  });

  it.each([
    { before: undefined, latest: 120, page: 1 },
    { before: 71, latest: 120, page: 2 },
    { before: 21, latest: 120, page: 3 },
    // Records written since: the newer of the two pages it lies between.
    { before: 71, latest: 130, page: 2 },
    { before: 61, latest: 120, page: 2 },
    // Out of the trail: held to its pages.
    { before: 500, latest: 120, page: 1 },
    { before: -40, latest: 120, page: 3 },
  ])('newest first, the records below $before of $latest are page $page', ({ before, latest, page }) => {
    expect(newestFirstPageOf(before, latest)).toBe(page);
  });

  it('newest first, each page begins where its number says, and is read back as that page', () => {
    for (const latest of [1, 49, 50, 51, 120, 1234]) {
      const pages = newestFirstPagesOf(latest);
      for (let page = 1; page <= pages; page++) {
        expect(newestFirstPageOf(newestFirstBeforeOf(page, latest), latest)).toBe(page);
      }
    }
    expect(newestFirstBeforeOf(1, 120)).toBeUndefined();
    expect(newestFirstBeforeOf(3, 120)).toBe(21);
  });

  it.each([
    { latest: 0, after: 0 },
    { latest: 1, after: 0 },
    { latest: 50, after: 0 },
    { latest: 51, after: 50 },
    { latest: 1230, after: 1200 },
    { latest: 1250, after: 1200 },
  ])('oldest first, the last page of $latest records is after $after', ({ latest, after }) => {
    expect(oldestFirstLastAfterOf(latest)).toBe(after);
  });

  it.each([
    { after: 0, page: 1 },
    { after: 49, page: 1 },
    { after: 50, page: 2 },
    { after: 1200, page: 25 },
  ])('oldest first, the records after $after are page $page', ({ after, page }) => {
    expect(oldestFirstPageOf(after)).toBe(page);
  });
});

describe('the pager', () => {
  const handlers = () => ({
    onFirst: vi.fn(),
    onPrevious: vi.fn(),
    onNext: vi.fn(),
    onGo: vi.fn(),
  });

  it('is a navigation named by its place', () => {
    expect(pagerLabelOf('top')).toBe('Pages, top');
    expect(pagerLabelOf('bottom')).toBe('Pages');
    render(
      <>
        <Pager place="top" page={1} pages={2} hasNext {...handlers()} />
        <Pager place="bottom" page={1} pages={2} hasNext {...handlers()} />
      </>,
    );
    expect(screen.getByRole('navigation', { name: 'Pages, top' })).toBeDefined();
    expect(screen.getByRole('navigation', { name: 'Pages' })).toBeDefined();
  });

  it('offers the first and the page before only past the first page, and the last only when it is given', () => {
    const on = handlers();
    const onLast = vi.fn();
    const { rerender } = render(<Pager place="bottom" page={1} pages={3} hasNext {...on} />);
    const nav = within(screen.getByRole('navigation', { name: 'Pages' }));
    const button = (name: string) => nav.getByRole('button', { name }) as HTMLButtonElement;
    expect(button('First page').disabled).toBe(true);
    expect(button('Previous page').disabled).toBe(true);
    expect(button('Next page').disabled).toBe(false);
    expect(button('Last page').disabled).toBe(true);
    expect(nav.getByText('Page 1 of 3')).toBeDefined();

    rerender(<Pager place="bottom" page={2} pages={3} hasNext onLast={onLast} {...on} />);
    fireEvent.click(button('First page'));
    fireEvent.click(button('Previous page'));
    fireEvent.click(button('Next page'));
    fireEvent.click(button('Last page'));
    expect(on.onFirst).toHaveBeenCalledOnce();
    expect(on.onPrevious).toHaveBeenCalledOnce();
    expect(on.onNext).toHaveBeenCalledOnce();
    expect(onLast).toHaveBeenCalledOnce();

    // While something is read, every button waits, and the pager says so.
    rerender(<Pager place="bottom" page={2} hasNext onLast={onLast} busy note="Reading…" {...on} />);
    expect(button('Next page').disabled).toBe(true);
    expect(button('Last page').disabled).toBe(true);
    expect(button('Go').disabled).toBe(true);
    expect(nav.getByRole('status').textContent).toBe('Reading…');
    expect(nav.getByText('Page 2')).toBeDefined();
  });

  it('goes to a page typed with Enter or Go, and refuses one out of range in words, moving nothing', () => {
    const on = handlers();
    render(<Pager place="bottom" page={1} pages={3} hasNext {...on} />);
    const nav = within(screen.getByRole('navigation', { name: 'Pages' }));
    const field = nav.getByLabelText('Go to page') as HTMLInputElement;

    fireEvent.change(field, { target: { value: '4' } });
    fireEvent.submit(field.closest('form') as HTMLFormElement);
    expect(nav.getByRole('alert').textContent).toBe('There are only 3 pages.');
    expect(field.getAttribute('aria-invalid')).toBe('true');
    expect(on.onGo).not.toHaveBeenCalled();

    // Typing again puts the refusal away.
    fireEvent.change(field, { target: { value: '3' } });
    expect(nav.queryByRole('alert')).toBeNull();
    fireEvent.click(nav.getByRole('button', { name: 'Go' }));
    expect(on.onGo).toHaveBeenCalledWith(3);
    expect(field.value).toBe('');
  });

  it('puts a refusal away once another page is turned to, however it was turned to', () => {
    const on = handlers();
    const { rerender } = render(<Pager place="bottom" page={1} pages={3} hasNext {...on} />);
    const nav = within(screen.getByRole('navigation', { name: 'Pages' }));
    const field = nav.getByLabelText('Go to page');
    fireEvent.change(field, { target: { value: '9' } });
    fireEvent.submit(field.closest('form') as HTMLFormElement);
    expect(nav.getByRole('alert').textContent).toBe('There are only 3 pages.');
    // The other pager, or Next, turned the page.
    rerender(<Pager place="bottom" page={2} pages={3} hasNext {...on} />);
    expect(nav.queryByRole('alert')).toBeNull();
    expect(field.getAttribute('aria-invalid')).toBe('false');
  });

  it('offers a button beside its note, such as Stop', () => {
    const on = handlers();
    const stop = vi.fn();
    render(<Pager place="bottom" page={1} hasNext={false} note="Reading…" noteAction={{ name: 'Stop', title: 'Stop reading', onClick: stop }} {...on} />);
    const nav = within(screen.getByRole('navigation', { name: 'Pages' }));
    fireEvent.click(nav.getByRole('button', { name: 'Stop' }));
    expect(stop).toHaveBeenCalledOnce();
    expect(nav.getByRole('status').textContent).toBe('Reading… Stop');
  });

  it('refuses a page as the list says, and every page but the one shown while their number is not known', () => {
    const on = handlers();
    const { rerender } = render(<Pager place="top" page={2} hasNext {...on} />);
    const nav = within(screen.getByRole('navigation', { name: 'Pages, top' }));
    const go = (text: string) => {
      const field = nav.getByLabelText('Go to page');
      fireEvent.change(field, { target: { value: text } });
      fireEvent.submit(field.closest('form') as HTMLFormElement);
    };
    go('5');
    expect(nav.getByRole('alert').textContent).toBe('The number of pages is not known yet.');
    go('2');
    expect(on.onGo).toHaveBeenCalledWith(2);

    rerender(<Pager place="top" page={2} hasNext refuse={(page) => (page > 9 ? 'Not that far.' : undefined)} {...on} />);
    go('10');
    expect(nav.getByRole('alert').textContent).toBe('Not that far.');
    go('9');
    expect(on.onGo).toHaveBeenLastCalledWith(9);
  });
});
