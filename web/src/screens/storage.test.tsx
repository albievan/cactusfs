import { File as NodeFile } from 'node:buffer';

import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import type { ReactElement } from 'react';
import { describe, expect, it, vi } from 'vitest';

import { App } from '../App';
import { DeletionsProvider } from '../deletions/DeletionsProvider';
import { fakeApi, holdRequests, json, noContent, problem, refusal, serverDeletions, signedIn, type Call, type FakeApi, type Handler } from '../test/fakeApi';
import { MOST_ROWS_SORTED } from '../ui/objectSort';
import { ROWS_KEY } from '../ui/objectPages';
import { UploadsProvider } from '../uploads/UploadsProvider';
import { BucketsScreen } from './BucketsScreen';
import { BROWSER_SUB_BUCKET_PAGES_READ, deleteQuestionOf, ObjectsScreen, readsOn } from './ObjectsScreen';
import { Screens } from './Screens';

const CREATED = '2026-10-01T00:00:00Z';

/**
 * Shows the object browser as the console does: beneath the uploads of the
 * console, which the screen hands its files to and reads its tiles from, and
 * beneath its deletions, which it hands what is to be deleted to.
 */
function renderObjects(screenOfABucket: ReactElement) {
  return render(
    <UploadsProvider>
      <DeletionsProvider>{screenOfABucket}</DeletionsProvider>
    </UploadsProvider>,
  );
}

function object(key: string, size = 10) {
  return { key, size, etag: '"e"', last_modified: CREATED };
}

/** The key of the object numbered `i` of pagedObjects: `k00042`. */
function keyOf(i: number): string {
  return `k${String(i).padStart(5, '0')}`;
}

/**
 * A listing of one level that pages as the API does (PLAN BA.2): `limit`
 * objects at a time after `continuation_token`, `count` objects named by
 * keyOf, and the folders with the first page.
 */
function pagedObjects(count: number, prefixes: string[] = []): Handler {
  const keys = Array.from({ length: count }, (_, i) => keyOf(i));
  return (call: Call) => {
    const limit = Number(call.query.get('limit') ?? '200');
    const after = call.query.get('continuation_token');
    const from = after === null ? 0 : keys.indexOf(after) + 1;
    const page = keys.slice(from, from + limit);
    const truncated = from + limit < keys.length;
    return json(200, {
      objects: page.map((k) => object(k)),
      common_prefixes: from === 0 ? prefixes : [],
      truncated,
      access_included: false,
      next_continuation_token: truncated ? page.at(-1) : undefined,
    });
  };
}

/** The objects of pagedObjects the table shows, by their boxes. */
function shownKeys(): string[] {
  // By the DOM, not by role: a page may hold thousands of rows, and the roles are slow to compute.
  return [...document.querySelectorAll('input[aria-label^="Select k"]')].map((box) => (box.getAttribute('aria-label') ?? '').slice('Select '.length));
}

/** The pager below the list (PLAN BE.1): the one above it is named "Pages, top". */
function bottomPager(): HTMLElement {
  const nav = document.querySelector<HTMLElement>('nav[aria-label="Pages"]');
  if (nav === null) {
    throw new Error('no pager below the list');
  }
  return nav;
}

/** The pager above the list (PLAN BE.1). */
function topPager(): HTMLElement {
  const nav = document.querySelector<HTMLElement>('nav[aria-label="Pages, top"]');
  if (nav === null) {
    throw new Error('no pager above the list');
  }
  return nav;
}

/**
 * A button of a pager - the one below the list unless another is named - by
 * its words, found by the DOM: a page may hold thousands of rows, and roles
 * are slow to compute over them. That the buttons have these names as their
 * accessible names, other tests read.
 */
function pagerButton(name: 'First page' | 'Previous page' | 'Next page' | 'Last page' | 'Go', pager: HTMLElement = bottomPager()): HTMLButtonElement {
  const button = [...pager.querySelectorAll<HTMLButtonElement>('button')].find((one) => one.textContent?.trim() === name);
  if (button === undefined) {
    throw new Error(`no ${name} button`);
  }
  return button;
}

/** A pager's words: "Page 2", "Page 1 of 3". */
function pagerSays(pager: HTMLElement = bottomPager()): string | null | undefined {
  return pager.querySelector('.pager-says')?.textContent;
}

/** What a pager says of the pages: "Reading…", or why a page could not be gone to. */
function pagerNote(pager: HTMLElement = bottomPager()): string | undefined {
  return [...pager.querySelectorAll('.pager-note')].map((note) => note.textContent).join(' ') || undefined;
}

/** The object browser's search form, by the DOM: a query by role over a page of rows is slow (PLAN BJ.9). */
function objectSearch(): HTMLElement {
  const form = document.querySelector<HTMLElement>('form[role="search"][aria-label="Object search"]');
  if (form === null) {
    throw new Error('no object search');
  }
  return form;
}

/** Types a page into a pager and presses Enter. */
function typePage(text: string, pager: HTMLElement = bottomPager()) {
  const field = within(pager).getByLabelText('Go to page');
  fireEvent.change(field, { target: { value: text } });
  fireEvent.submit(field.closest('form') as HTMLFormElement);
}

/** Chooses how many rows a page has, in the pager below the list. */
function chooseRows(value: string) {
  fireEvent.change(within(bottomPager()).getByLabelText('Rows a page'), { target: { value } });
}

/** What the API says of an object nobody has read and whose uploader was not recorded, with what a test adds. */
function access(more: Record<string, unknown> = {}) {
  return {
    uploaded_at: CREATED,
    download_count: 0,
    copy_count: 0,
    readers: [],
    other_readers: 0,
    other_downloads: 0,
    other_copies: 0,
    ...more,
  };
}

/** What the API says of an object of the bucket "photos", with what a test changes of it. */
function metadataOf(key: string, more: Record<string, unknown> = {}) {
  return {
    bucket: 'photos',
    key,
    size: 10,
    etag: '"0123abcd"',
    last_modified: CREATED,
    content_type: 'text/plain',
    encryption: 'SSE-S3',
    ...more,
  };
}

/** The answers behind the details of one object of the bucket "photos". */
function detailsOf(key: string) {
  return {
    'GET /buckets/photos/objects': () => json(200, { objects: [object(key)], common_prefixes: [], truncated: false, access_included: false }),
    'GET /buckets/photos/object/metadata': () => json(200, metadataOf(key)),
  };
}

/** The row of an object in the grid: the one its tick is in. */
function rowOf(name: string): HTMLTableRowElement {
  return screen.getByLabelText(`Select ${name}`).closest('tr') as HTMLTableRowElement;
}

/** The row of an object, once the grid shows it. */
async function findRow(name: string): Promise<HTMLTableRowElement> {
  return (await screen.findByLabelText(`Select ${name}`)).closest('tr') as HTMLTableRowElement;
}

/** The name of an object in its row: the button that opens its details. */
function nameButton(row: HTMLElement, name: string): HTMLElement {
  return within(row).getByRole('button', { name });
}

/** The details button among the actions of a row. */
function detailsButton(row: HTMLElement, name: string): HTMLElement {
  return within(row).getByRole('button', { name: `Details of ${name}` });
}

/** What the details of an object say of one fact: the value beside its name. */
function factOf(region: HTMLElement, name: string): string | null | undefined {
  return within(region).getByText(name, { selector: 'dt' }).nextElementSibling?.textContent;
}

/**
 * Watches for the page being scrolled by the console: with `window.scrollTo`,
 * `window.scrollBy` or `scrollIntoView` of an element. jsdom has no
 * `scrollIntoView`; one is put there for the watch, and what was there
 * before - nothing, or another - is put back by `restore`.
 */
function watchScrolling() {
  const scrollTo = vi.spyOn(window, 'scrollTo').mockImplementation(() => undefined);
  const scrollBy = vi.spyOn(window, 'scrollBy').mockImplementation(() => undefined);
  const before = Object.getOwnPropertyDescriptor(Element.prototype, 'scrollIntoView');
  const scrollIntoView = vi.fn();
  Object.defineProperty(Element.prototype, 'scrollIntoView', { configurable: true, writable: true, value: scrollIntoView });
  return {
    count: () => scrollTo.mock.calls.length + scrollBy.mock.calls.length + scrollIntoView.mock.calls.length,
    restore: () => {
      if (before === undefined) {
        Reflect.deleteProperty(Element.prototype, 'scrollIntoView');
      } else {
        Object.defineProperty(Element.prototype, 'scrollIntoView', before);
      }
    },
  };
}

describe('buckets', () => {
  it('lists the buckets with links to their objects', async () => {
    fakeApi({ 'GET /buckets': () => json(200, [{ name: 'photos', created_at: CREATED }]) });
    render(<BucketsScreen />);

    const link = await screen.findByRole('link', { name: 'Open photos' });
    expect(link.getAttribute('href')).toBe('#/buckets/photos');
  });

  // How much each bucket holds, and the rest of the grid: buckets.test.tsx.

  it('says so when there are none', async () => {
    fakeApi({ 'GET /buckets': () => json(200, []) });
    render(<BucketsScreen />);

    expect(await screen.findByText('There are no buckets yet.')).toBeDefined();
  });

  it('creates a bucket and lists again', async () => {
    const buckets: { name: string; created_at: string }[] = [];
    const api = fakeApi({
      'GET /buckets': () => json(200, buckets),
      'POST /buckets': (call) => {
        const bucket = { name: (JSON.parse(call.body) as { name: string }).name, created_at: CREATED };
        buckets.push(bucket);
        return json(201, bucket);
      },
    });
    render(<BucketsScreen />);

    await screen.findByText('There are no buckets yet.');
    fireEvent.change(screen.getByLabelText('Bucket name'), { target: { value: 'photos' } });
    fireEvent.click(screen.getByRole('button', { name: 'Create bucket' }));

    expect(await screen.findByRole('link', { name: 'Open photos' })).toBeDefined();
    expect(JSON.parse(api.callsTo('POST', '/buckets')[0]?.body ?? '')).toEqual({ name: 'photos' });
    expect((screen.getByLabelText('Bucket name') as HTMLInputElement).value).toBe('');
  });

  it('deletes a bucket only after the question is answered', async () => {
    let buckets = [{ name: 'photos', created_at: CREATED }];
    const api = fakeApi({
      'GET /buckets': () => json(200, buckets),
      'DELETE /buckets/photos': () => {
        buckets = [];
        return noContent();
      },
    });
    render(<BucketsScreen />);

    fireEvent.click(await screen.findByRole('button', { name: 'Delete' }));
    expect(screen.getByText('Delete bucket photos?')).toBeDefined();
    expect(api.callsTo('DELETE', '/buckets/photos')).toHaveLength(0);

    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete' }));

    expect(await screen.findByText('There are no buckets yet.')).toBeDefined();
    expect(api.callsTo('DELETE', '/buckets/photos')).toHaveLength(1);
  });

  it('can be talked out of deleting', async () => {
    const api = fakeApi({ 'GET /buckets': () => json(200, [{ name: 'photos', created_at: CREATED }]) });
    render(<BucketsScreen />);

    fireEvent.click(await screen.findByRole('button', { name: 'Delete' }));
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));

    expect(screen.getByRole('button', { name: 'Delete' })).toBeDefined();
    expect(api.calls.every((call) => call.method === 'GET')).toBe(true);
  });

  it('shows the problem of the API when it refuses', async () => {
    fakeApi({
      'GET /buckets': () => json(200, [{ name: 'photos', created_at: CREATED }]),
      'DELETE /buckets/photos': () =>
        problem(409, 'The bucket is not empty', 'Delete its objects first.', 'req-42'),
    });
    render(<BucketsScreen />);

    fireEvent.click(await screen.findByRole('button', { name: 'Delete' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete' }));

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('The bucket is not empty');
    expect(alert.textContent).toContain('Delete its objects first.');
    expect(alert.textContent).toContain('req-42');
    expect(alert.parentElement?.getAttribute('aria-live')).toBe('assertive');
    expect(screen.getByRole('link', { name: 'Open photos' })).toBeDefined();
  });

  it('shows the refusal to list, and does not hide the form because of it', async () => {
    fakeApi({ 'GET /buckets': () => problem(403, 'Access denied', 's3:ListAllMyBuckets is not allowed.') });
    render(<BucketsScreen />);

    expect((await screen.findByRole('alert')).textContent).toContain('Access denied');
    expect(screen.getByRole('button', { name: 'Create bucket' })).toBeDefined();
  });
});

describe('object browser', () => {
  it('lists one level of a prefix, with the delimiter', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': () =>
        json(200, {
          objects: [object('2026/readme.txt', 2048)],
          common_prefixes: ['2026/january/'],
          truncated: false,
          access_included: false,
        }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="2026/" />);

    const folder = await screen.findByRole('link', { name: 'january/' });
    expect(folder.getAttribute('href')).toBe('#/buckets/photos?prefix=2026%2Fjanuary%2F');
    expect(screen.getByText('readme.txt')).toBeDefined();
    expect(screen.getByText('2.0 KiB')).toBeDefined();

    const [call] = api.calls;
    expect(call?.query.get('prefix')).toBe('2026/');
    expect(call?.query.get('delimiter')).toBe('/');
    expect(call?.query.has('continuation_token')).toBe(false);
    // Who uploaded and how often it was downloaded is asked for with the
    // listing, not object by object.
    expect(call?.query.get('access')).toBe('true');
  });

  it('sends no prefix at the top of the bucket', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': () => json(200, { objects: [], common_prefixes: [], truncated: false, access_included: false }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    expect(await screen.findByText('There is nothing here.')).toBeDefined();
    expect(api.calls[0]?.query.has('prefix')).toBe(false);
  });

  it('says calmly that the objects may not be listed, and still offers a new sub-bucket (PLAN Goal U)', async () => {
    fakeApi({ 'GET /buckets/photos/objects': () => problem(403, 'Access denied', 's3:ListBucket is not allowed.') });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    expect(await screen.findByText(/You may not list the objects of this bucket/)).toBeDefined();
    expect(screen.queryByText(/s3:ListBucket is not allowed/)).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'New sub-bucket' }));
    expect((screen.getByLabelText('Sub-bucket name') as HTMLInputElement).value).toBe('');
    expect(screen.getByRole('button', { name: 'Upload' })).toBeDefined();
  });

  it('offers to make a first-level prefix a sub-bucket, and nothing deeper (PLAN Goal U)', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': () => json(200, { objects: [], common_prefixes: [], truncated: false, access_included: false }),
      'PUT /buckets/photos/subbuckets/2026': (call) => json(200, { name: '2026', created_at: CREATED, ...(JSON.parse(call.body) as object) }),
    });
    const { unmount } = renderObjects(<ObjectsScreen bucket="photos" prefix="2026/" />);
    fireEvent.click(await screen.findByRole('button', { name: 'Make 2026 a sub-bucket' }));
    expect((screen.getByLabelText('Sub-bucket name') as HTMLInputElement).value).toBe('2026');
    fireEvent.click(screen.getByRole('button', { name: 'Create sub-bucket' }));
    expect(await screen.findByText('2026 is a sub-bucket now: its keys are as they were.')).toBeDefined();
    expect(api.callsTo('PUT', '/buckets/photos/subbuckets/2026')[0]?.headers.get('If-None-Match')).toBe('*');
    unmount();

    renderObjects(<ObjectsScreen bucket="photos" prefix="2026/january/" />);
    await screen.findByText('There is nothing here.');
    expect(screen.queryByRole('button', { name: /sub-bucket/ })).toBeNull();
  });

  it('shows the way back up as breadcrumbs', async () => {
    fakeApi({
      'GET /buckets/photos/objects': () => json(200, { objects: [], common_prefixes: [], truncated: false, access_included: false }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="2026/january/" />);

    const crumbs = within(screen.getByRole('navigation', { name: 'Prefix' }));
    expect(crumbs.getByRole('link', { name: 'Buckets' }).getAttribute('href')).toBe('#/buckets');
    expect(crumbs.getByRole('link', { name: 'photos' }).getAttribute('href')).toBe('#/buckets/photos');
    expect(crumbs.getByRole('link', { name: '2026' }).getAttribute('href')).toBe('#/buckets/photos?prefix=2026%2F');
    expect(crumbs.getByRole('link', { name: 'january' }).getAttribute('href')).toBe(
      '#/buckets/photos?prefix=2026%2Fjanuary%2F',
    );
    await screen.findByText('There is nothing here.');
  });

  it('walks into a prefix when its link is followed', async () => {
    const api = signedIn({
      'GET /buckets/photos/objects': (call) =>
        call.query.get('prefix') === '2026/'
          ? json(200, { objects: [object('2026/inside.txt')], common_prefixes: [], truncated: false, access_included: false })
          : json(200, { objects: [], common_prefixes: ['2026/'], truncated: false, access_included: false }),
    });
    window.location.hash = '#/buckets/photos';
    render(<App />);

    const folder = await screen.findByRole('link', { name: '2026/' });
    window.location.hash = folder.getAttribute('href') ?? '';

    expect(await screen.findByText('inside.txt')).toBeDefined();
    expect(api.callsTo('GET', '/buckets/photos/objects').at(-1)?.query.get('prefix')).toBe('2026/');
  });

  it('pages the rows of a level, reading objects 1000 a request only as far as the page shown needs (PLAN BA.2)', async () => {
    const api = fakeApi({ 'GET /buckets/photos/objects': pagedObjects(1500) });
    const reads = () => api.callsTo('GET', '/buckets/photos/objects');
    const next = () => {
      fireEvent.click(pagerButton('Next page'));
    };
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    // 100 rows a page by default, of the first 1000 objects read.
    await waitFor(() => {
      expect(shownKeys()).toHaveLength(100);
    });
    expect(shownKeys().at(-1)).toBe('k00099');
    expect(reads()).toHaveLength(1);
    expect(reads()[0]?.query.get('limit')).toBe('1000');
    expect(reads()[0]?.query.has('continuation_token')).toBe(false);
    // Not all read: the pages are not counted yet.
    expect(pagerSays()).toBe('Page 1');
    expect(pagerButton('Previous page').disabled).toBe(true);
    expect(pagerButton('First page').disabled).toBe(true);
    expect((within(bottomPager()).getByLabelText('Rows a page') as HTMLSelectElement).value).toBe('100');

    next();
    await waitFor(() => {
      expect(shownKeys()[0]).toBe('k00100');
    });
    expect(pagerSays()).toBe('Page 2');
    // Turning to a page within what is read reads nothing.
    expect(reads()).toHaveLength(1);

    // 300 a page, from the first page: three pages are in the first 1000; the fourth needs the next 1000.
    chooseRows('300');
    await waitFor(() => {
      expect(shownKeys()).toHaveLength(300);
    });
    expect(shownKeys()[0]).toBe('k00000');
    next();
    next();
    await waitFor(() => {
      expect(shownKeys()[0]).toBe('k00600');
    });
    expect(reads()).toHaveLength(1);
    next();
    await waitFor(() => {
      expect(shownKeys().at(-1)).toBe('k01199');
    });
    expect(reads()).toHaveLength(2);
    expect(reads()[1]?.query.get('continuation_token')).toBe(keyOf(999));
    expect(reads()[1]?.query.get('limit')).toBe('1000');
    expect(pagerSays()).toBe('Page 4 of 5');

    next();
    await waitFor(() => {
      expect(shownKeys().at(-1)).toBe('k01499');
    });
    expect(pagerSays()).toBe('Page 5 of 5');
    expect(pagerButton('Next page').disabled).toBe(true);
    fireEvent.click(pagerButton('Previous page'));
    await waitFor(() => {
      expect(shownKeys()[0]).toBe('k00900');
    });
    fireEvent.click(pagerButton('First page'));
    await waitFor(() => {
      expect(shownKeys()[0]).toBe('k00000');
    });
    expect(pagerSays()).toBe('Page 1 of 5');
    expect(reads()).toHaveLength(2);
  }, 20_000);

  it('reads every object for "All", 1000 a request, and shows them on one page', async () => {
    window.localStorage.setItem(ROWS_KEY, 'all');
    const api = fakeApi({ 'GET /buckets/photos/objects': pagedObjects(1001) });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await waitFor(
      () => {
        expect(shownKeys()).toHaveLength(1001);
      },
      { timeout: 15_000 },
    );
    const reads = api.callsTo('GET', '/buckets/photos/objects');
    expect(reads.map((call) => call.query.get('continuation_token'))).toEqual([null, keyOf(999)]);
    expect(reads.every((call) => call.query.get('limit') === '1000')).toBe(true);
    expect(pagerSays()).toBe('Page 1 of 1');
    expect(pagerButton('Next page').disabled).toBe(true);
  }, 20_000);

  describe('the pager above the list too, the last page and a page typed (PLAN BE)', () => {
    it('draws the same pager above the list and below it, and both move together (PLAN BE.1)', async () => {
      fakeApi({ 'GET /buckets/photos/objects': pagedObjects(250) });
      renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
      await waitFor(() => {
        expect(shownKeys()).toHaveLength(100);
      });
      expect(screen.getByRole('navigation', { name: 'Pages, top' })).toBe(topPager());
      expect(screen.getByRole('navigation', { name: 'Pages' })).toBe(bottomPager());
      expect(pagerSays(topPager())).toBe('Page 1 of 3');
      expect(pagerSays()).toBe('Page 1 of 3');

      // Turned on above, it is turned below as well.
      fireEvent.click(pagerButton('Next page', topPager()));
      await waitFor(() => {
        expect(shownKeys()[0]).toBe('k00100');
      });
      expect(pagerSays()).toBe('Page 2 of 3');
      expect(pagerSays(topPager())).toBe('Page 2 of 3');
      // Turned below, above as well.
      fireEvent.click(pagerButton('Previous page'));
      await waitFor(() => {
        expect(shownKeys()[0]).toBe('k00000');
      });
      expect(pagerSays(topPager())).toBe('Page 1 of 3');

      // One size of page for both: chosen above, it is the size below.
      fireEvent.change(within(topPager()).getByLabelText('Rows a page'), { target: { value: '50' } });
      await waitFor(() => {
        expect(shownKeys()).toHaveLength(50);
      });
      expect((within(bottomPager()).getByLabelText('Rows a page') as HTMLSelectElement).value).toBe('50');
      expect(pagerSays()).toBe('Page 1 of 5');
      // A number chosen below shows its field above too, with that number.
      chooseRows('number');
      fireEvent.change(within(bottomPager()).getByLabelText('Number of rows a page'), { target: { value: '70' } });
      await waitFor(() => {
        expect(shownKeys()).toHaveLength(70);
      });
      expect((within(topPager()).getByLabelText('Rows a page') as HTMLSelectElement).value).toBe('number');
      expect((within(topPager()).getByLabelText('Number of rows a page') as HTMLInputElement).value).toBe('70');
    });

    it('goes to the last page, reading on 1000 a request to the end and saying so (PLAN BE.2)', async () => {
      const api = fakeApi({ 'GET /buckets/photos/objects': pagedObjects(2500) });
      const reads = () => api.callsTo('GET', '/buckets/photos/objects');
      renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
      await waitFor(() => {
        expect(shownKeys()).toHaveLength(100);
      });
      expect(reads()).toHaveLength(1);
      // Not every object is read: the last page is read on for.
      expect(pagerButton('Last page').disabled).toBe(false);

      fireEvent.click(pagerButton('Last page', topPager()));
      expect(pagerNote()).toBe('Reading… Stop');
      expect(pagerNote(topPager())).toBe('Reading… Stop');
      expect(pagerButton('Next page').disabled).toBe(true);
      await waitFor(
        () => {
          expect(shownKeys().at(-1)).toBe('k02499');
        },
        { timeout: 15_000 },
      );
      expect(shownKeys()[0]).toBe('k02400');
      expect(pagerSays()).toBe('Page 25 of 25');
      expect(pagerNote()).toBeUndefined();
      // Read 1000 a request, and no further than the end.
      expect(reads().map((call) => call.query.get('continuation_token'))).toEqual([null, keyOf(999), keyOf(1999)]);
      expect(reads().every((call) => call.query.get('limit') === '1000')).toBe(true);
      // On the last page there is no last page to go to.
      expect(pagerButton('Last page').disabled).toBe(true);
      expect(pagerButton('Next page').disabled).toBe(true);

      // Known now: from the first page, the last is turned to at once.
      fireEvent.click(pagerButton('First page'));
      await waitFor(() => {
        expect(shownKeys()[0]).toBe('k00000');
      });
      fireEvent.click(pagerButton('Last page'));
      await waitFor(() => {
        expect(shownKeys()[0]).toBe('k02400');
      });
      expect(reads()).toHaveLength(3);
    }, 30_000);

    it('goes to a page typed, reading on as far as it, and refuses one past the end in words (PLAN BE.2)', async () => {
      const api = fakeApi({ 'GET /buckets/photos/objects': pagedObjects(1500) });
      const reads = () => api.callsTo('GET', '/buckets/photos/objects');
      renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
      await waitFor(() => {
        expect(shownKeys()).toHaveLength(100);
      });

      // Within what is read: turned to at once, nothing read.
      typePage('3', topPager());
      await waitFor(() => {
        expect(shownKeys()[0]).toBe('k00200');
      });
      expect(pagerSays()).toBe('Page 3');
      expect(reads()).toHaveLength(1);

      // Beyond what is read: read on as far as it.
      typePage('12');
      await waitFor(() => {
        expect(shownKeys()[0]).toBe('k01100');
      });
      expect(pagerSays()).toBe('Page 12 of 15');
      expect(reads()).toHaveLength(2);

      // Past the end, once everything is read: refused in words, nothing moves.
      typePage('16');
      expect(within(bottomPager()).getByRole('alert').textContent).toBe('There are only 15 pages.');
      expect(shownKeys()[0]).toBe('k01100');
      expect(pagerSays()).toBe('Page 12 of 15');
      // Said by the pager it was typed in only.
      expect(within(topPager()).queryByRole('alert')).toBeNull();
    }, 20_000);

    it('reads on for a page typed past what is read, stops at the end, and says there is no such page (PLAN BE.2)', async () => {
      const api = fakeApi({ 'GET /buckets/photos/objects': pagedObjects(1500) });
      const reads = () => api.callsTo('GET', '/buckets/photos/objects');
      renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
      await waitFor(() => {
        expect(shownKeys()).toHaveLength(100);
      });

      typePage('40');
      expect(pagerNote()).toBe('Reading… Stop');
      await waitFor(() => {
        expect(pagerNote()).toBe('There are only 15 pages.');
      });
      // Read to the end and no further; the page shown stays.
      expect(reads().map((call) => call.query.get('continuation_token'))).toEqual([null, keyOf(999)]);
      expect(shownKeys()[0]).toBe('k00000');
      expect(pagerSays()).toBe('Page 1 of 15');
      // Turning a page puts it away.
      fireEvent.click(pagerButton('Next page'));
      await waitFor(() => {
        expect(shownKeys()[0]).toBe('k00100');
      });
      expect(pagerNote()).toBeUndefined();
    }, 20_000);

    it('stops reading for the last page when asked, and lets the first pages be gone to meanwhile (PLAN BE.2)', async () => {
      const api = fakeApi({ 'GET /buckets/photos/objects': pagedObjects(60_000) });
      const reads = () => api.callsTo('GET', '/buckets/photos/objects').length;
      renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
      await waitFor(() => {
        expect(shownKeys()).toHaveLength(100);
      });
      fireEvent.click(pagerButton('Next page'));
      await waitFor(() => {
        expect(shownKeys()[0]).toBe('k00100');
      });

      fireEvent.click(pagerButton('Last page'));
      // While it reads, the pages before stay within reach; the next and the last wait.
      expect(pagerButton('Previous page').disabled).toBe(false);
      expect(pagerButton('First page').disabled).toBe(false);
      expect(pagerButton('Next page').disabled).toBe(true);
      expect(pagerButton('Last page').disabled).toBe(true);
      fireEvent.click(within(bottomPager()).getByRole('button', { name: 'Stop' }));
      expect(pagerNote()).toBeUndefined();
      const stoppedAt = reads();
      await new Promise((resolve) => setTimeout(resolve, 100));
      // Nothing more is asked for, but what was on its way; the page shown stays.
      expect(reads()).toBeLessThanOrEqual(stoppedAt + 1);
      expect(reads()).toBeLessThan(10);
      expect(shownKeys()[0]).toBe('k00100');
      expect(pagerButton('Last page').disabled).toBe(false);

      // Going to the first page while it reads gives the read up too.
      fireEvent.click(pagerButton('Last page'));
      fireEvent.click(pagerButton('First page', topPager()));
      await waitFor(() => {
        expect(shownKeys()[0]).toBe('k00000');
      });
      expect(pagerNote()).toBeUndefined();
      const after = reads();
      await new Promise((resolve) => setTimeout(resolve, 100));
      expect(reads()).toBeLessThanOrEqual(after + 1);
    }, 20_000);

    it('refuses, without reading, a page typed further than the next 10,000 objects while the end is not known (PLAN BE.2)', async () => {
      const api = fakeApi({ 'GET /buckets/photos/objects': pagedObjects(60_000) });
      renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
      await waitFor(() => {
        expect(shownKeys()).toHaveLength(100);
      });
      // 1000 rows read: page 111 begins at row 11,000, past the 10,000 read next.
      typePage('111');
      expect(within(bottomPager()).getByRole('alert').textContent).toBe(
        'Page 111 is further than the 10,000 objects read next; Last page reads to the end.',
      );
      expect(pagerNote()).not.toContain('Reading');
      await new Promise((resolve) => setTimeout(resolve, 50));
      expect(api.callsTo('GET', '/buckets/photos/objects')).toHaveLength(1);
      expect(shownKeys()[0]).toBe('k00000');
    });

    it('forgets a page refused when a search is begun (PLAN BE.2)', async () => {
      fakeApi({
        'GET /buckets/photos/objects': pagedObjects(1500),
        'GET /search': () => json(200, { results: [], match: 'substring', examined: 1, complete: true }),
      });
      renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
      await waitFor(() => {
        expect(shownKeys()).toHaveLength(100);
      });
      typePage('40');
      await waitFor(() => {
        expect(pagerNote()).toBe('There are only 15 pages.');
      });
      // The search form by the DOM, its controls by role within it: a
      // button by role over the page of 100 rows took 300 of the test's
      // 530 ms, past 5 s on a loaded machine (PLAN BJ.9).
      const search = objectSearch();
      fireEvent.change(within(search).getByLabelText('Search objects in photos'), { target: { value: 'k0' } });
      fireEvent.click(within(search).getByRole('button', { name: 'Search' }));
      await screen.findByText(/^Nothing found\./);
      fireEvent.click(within(objectSearch()).getByRole('button', { name: 'Clear search' }));
      await waitFor(() => {
        expect(shownKeys()).toHaveLength(100);
      });
      expect(pagerNote()).toBeUndefined();
    });

    it.each([
      { typed: '0', said: 'Type a whole number from 1.' },
      { typed: '-2', said: 'Type a whole number from 1.' },
      { typed: '2.5', said: 'Type a whole number from 1.' },
      { typed: 'two', said: 'Type a whole number from 1.' },
      { typed: '', said: 'Type a whole number from 1.' },
      { typed: '4', said: 'There are only 3 pages.' },
    ])('refuses the page typed "$typed" in words and moves nothing (PLAN BE.2)', async ({ typed, said }) => {
      fakeApi({ 'GET /buckets/photos/objects': pagedObjects(250) });
      renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
      await waitFor(() => {
        expect(pagerSays()).toBe('Page 1 of 3');
      });
      typePage(typed);
      expect(within(bottomPager()).getByRole('alert').textContent).toBe(said);
      expect(within(bottomPager()).getByLabelText('Go to page').getAttribute('aria-invalid')).toBe('true');
      expect(shownKeys()[0]).toBe('k00000');
      expect(pagerSays()).toBe('Page 1 of 3');
      // A whole number in range goes, with Go as with Enter.
      fireEvent.change(within(bottomPager()).getByLabelText('Go to page'), { target: { value: ' 3 ' } });
      fireEvent.click(pagerButton('Go'));
      await waitFor(() => {
        expect(shownKeys()[0]).toBe('k00200');
      });
      expect(within(bottomPager()).queryByRole('alert')).toBeNull();
    });
  });

  it.each([
    { kept: null, select: '100', rows: 100 },
    { kept: '50', select: '50', rows: 50 },
    { kept: '300', select: '300', rows: 300 },
    { kept: '7', select: 'number', rows: 7 },
    { kept: 'all', select: 'all', rows: 400 },
    // What this console did not keep is the default.
    { kept: '0', select: '100', rows: 100 },
    { kept: '10001', select: '100', rows: 100 },
    { kept: 'lots', select: '100', rows: 100 },
  ])('shows the size of page this browser kept: $kept', async ({ kept, select, rows }) => {
    if (kept !== null) {
      window.localStorage.setItem(ROWS_KEY, kept);
    }
    fakeApi({ 'GET /buckets/photos/objects': pagedObjects(400) });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByLabelText('Select k00000');
    expect((within(bottomPager()).getByLabelText('Rows a page') as HTMLSelectElement).value).toBe(select);
    expect(shownKeys()).toHaveLength(rows);
  });

  it('keeps the size of page chosen in this browser, and offers 50, 100, 300, 500, 700, a number and all', async () => {
    fakeApi({ 'GET /buckets/photos/objects': pagedObjects(120) });
    const { unmount } = renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByLabelText('Select k00000');
    const select = within(bottomPager()).getByLabelText('Rows a page') as HTMLSelectElement;
    expect([...select.options].map((option) => option.textContent)).toEqual(['50', '100', '300', '500', '700', 'A number…', 'All']);
    for (const [value, kept] of [
      ['50', '50'],
      ['700', '700'],
      ['all', 'all'],
      ['300', '300'],
    ]) {
      chooseRows(value ?? '');
      expect(window.localStorage.getItem(ROWS_KEY)).toBe(kept);
    }
    chooseRows('50');
    unmount();

    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByLabelText('Select k00000');
    expect((within(bottomPager()).getByLabelText('Rows a page') as HTMLSelectElement).value).toBe('50');
    expect(shownKeys()).toHaveLength(50);
  });

  it.each([
    { typed: '0', used: false },
    { typed: '10001', used: false },
    { typed: '2.5', used: false },
    { typed: '-3', used: false },
    { typed: '', used: false },
    { typed: '1', used: true },
    { typed: '25', used: true },
    { typed: '10000', used: true },
  ])('uses a number typed for the rows of a page only when it is a whole number from 1 to 10,000: "$typed"', async ({ typed, used }) => {
    fakeApi({ 'GET /buckets/photos/objects': pagedObjects(60) });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByLabelText('Select k00000');
    chooseRows('50');
    expect(within(bottomPager()).queryByLabelText('Number of rows a page')).toBeNull();
    chooseRows('number');
    const field = within(bottomPager()).getByLabelText('Number of rows a page') as HTMLInputElement;
    expect(field.value).toBe('50');
    fireEvent.change(field, { target: { value: typed } });
    if (used) {
      const n = Math.min(Number(typed), 60);
      await waitFor(() => {
        expect(shownKeys()).toHaveLength(n);
      });
      expect(window.localStorage.getItem(ROWS_KEY)).toBe(typed);
      expect(field.getAttribute('aria-invalid')).toBe('false');
    } else {
      // Said, and the pages keep the size they had.
      expect(field.getAttribute('aria-invalid')).toBe('true');
      expect(screen.getByText(/^A whole number from 1 to 10,000: the pages keep 50 rows until then\./)).toBeDefined();
      expect(shownKeys()).toHaveLength(50);
      expect(window.localStorage.getItem(ROWS_KEY)).toBe('50');
    }
  });

  it('downloads through a plain same-origin link', async () => {
    fakeApi({
      'GET /buckets/photos/objects': () =>
        json(200, { objects: [object('2026/a b.jpg')], common_prefixes: [], truncated: false, access_included: false }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="2026/" />);

    const link = await screen.findByRole('link', { name: 'Download a b.jpg' });
    expect(link.getAttribute('href')).toBe('/api/v1/buckets/photos/object?key=2026%2Fa+b.jpg');
    expect(link.hasAttribute('download')).toBe(true);
  });

  it('opens what is known about an object under its row, when its name is clicked', async () => {
    const scrolling = watchScrolling();
    const api = fakeApi({
      'GET /buckets/photos/objects': () =>
        json(200, { objects: [object('a.txt'), object('b.txt')], common_prefixes: [], truncated: false, access_included: false }),
      'GET /buckets/photos/object/metadata': (call) => json(200, metadataOf(call.query.get('key') ?? '')),
      'GET /buckets/photos/object/access': () =>
        json(200, access({ uploaded_by: 'user/alice', download_count: 9, copy_count: 2 })),
    });
    try {
      renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

      const row = await findRow('a.txt');
      const name = nameButton(row, 'a.txt');
      const details = detailsButton(row, 'a.txt');
      // Closed: both say so, and there is no row under it but the next object's.
      expect(name.getAttribute('aria-expanded')).toBe('false');
      expect(details.getAttribute('aria-expanded')).toBe('false');
      expect(row.nextElementSibling).toBe(rowOf('b.txt'));

      name.focus();
      fireEvent.click(name);

      // The details are in the row directly under the row of the object, and
      // nowhere else: there is no panel above the grid any more.
      const region = screen.getByRole('region', { name: 'Details of a.txt' });
      const detailRow = region.closest('tr');
      expect(detailRow).not.toBeNull();
      expect(row.nextElementSibling).toBe(detailRow);
      expect(detailRow?.className).toBe('grid-detail');
      expect(detailRow?.nextElementSibling).toBe(rowOf('b.txt'));
      expect(screen.queryByRole('heading', { name: 'Object details' })).toBeNull();
      expect(row.closest('table')?.contains(region)).toBe(true);

      // Everything the panel showed.
      await within(region).findByText('Bucket', { selector: 'dt' });
      expect(factOf(region, 'Bucket')).toBe('photos');
      expect(factOf(region, 'Key')).toBe('a.txt');
      expect(factOf(region, 'Size')).toBe('10 bytes');
      expect(factOf(region, 'ETag')).toBe('"0123abcd"');
      expect(factOf(region, 'Last modified')).toBe(new Date(CREATED).toLocaleString());
      expect(factOf(region, 'Content type')).toBe('text/plain');
      expect(factOf(region, 'Encryption')).toBe('SSE-S3');
      await within(region).findByRole('heading', { name: 'Uploads and downloads' });
      expect(factOf(region, 'Uploaded by')).toBe('user/alice');
      expect(factOf(region, 'Uploaded')).toBe(new Date(CREATED).toLocaleString());
      expect(factOf(region, 'Downloads')).toBe('9');
      expect(factOf(region, 'Copies')).toBe('2');
      expect(factOf(region, 'Last downloaded')).toBe('never');
      expect(within(region).getByText(/counts kept as well as can be, not an audit trail/)).toBeDefined();
      expect(within(region).getByRole('button', { name: 'Close details' })).toBeDefined();

      // Both of what opens it say that it is open, and what they opened.
      expect(name.getAttribute('aria-expanded')).toBe('true');
      expect(details.getAttribute('aria-expanded')).toBe('true');
      expect(region.id).not.toBe('');
      expect(name.getAttribute('aria-controls')).toBe(region.id);
      expect(details.getAttribute('aria-controls')).toBe(region.id);
      // The id is not made of the key.
      expect(region.id).not.toContain('a.txt');
      // The other row is as it was.
      expect(nameButton(rowOf('b.txt'), 'b.txt').getAttribute('aria-expanded')).toBe('false');

      // Nothing moved: the keyboard is where it was, and the page was not scrolled.
      expect(document.activeElement).toBe(name);
      expect(scrolling.count()).toBe(0);
      expect(screen.queryByRole('alert')).toBeNull();
      const asked = api.callsTo('GET', '/buckets/photos/object/metadata');
      expect(asked).toHaveLength(1);
      expect(asked[0]?.query.get('key')).toBe('a.txt');

      // The same click closes it.
      fireEvent.click(name);
      expect(screen.queryByRole('region', { name: 'Details of a.txt' })).toBeNull();
      expect(row.nextElementSibling).toBe(rowOf('b.txt'));
      expect(name.getAttribute('aria-expanded')).toBe('false');
      expect(details.getAttribute('aria-expanded')).toBe('false');
      expect(document.activeElement).toBe(name);
      expect(scrolling.count()).toBe(0);
    } finally {
      scrolling.restore();
    }
  });

  it('opens and closes them with the details button too, which says which of the two it will do', async () => {
    const api = fakeApi({ ...detailsOf('a.txt'), 'GET /buckets/photos/object/access': () => json(200, access()) });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    const row = await findRow('a.txt');
    const name = nameButton(row, 'a.txt');
    const details = detailsButton(row, 'a.txt');
    expect(details.getAttribute('title')).toBe('Show details');
    expect(name.getAttribute('title')).toBe('Show details');

    details.focus();
    fireEvent.click(details);

    const region = screen.getByRole('region', { name: 'Details of a.txt' });
    expect(row.nextElementSibling).toBe(region.closest('tr'));
    await waitFor(() => {
      expect(factOf(region, 'Content type')).toBe('text/plain');
    });
    expect(details.getAttribute('aria-expanded')).toBe('true');
    expect(name.getAttribute('aria-expanded')).toBe('true');
    expect(details.getAttribute('aria-controls')).toBe(region.id);
    expect(details.getAttribute('title')).toBe('Hide details');
    expect(name.getAttribute('title')).toBe('Hide details');
    // That it is open is not said by colour alone.
    expect(details.className).toContain('active');
    expect(document.activeElement).toBe(details);
    expect(api.callsTo('GET', '/buckets/photos/object/metadata')[0]?.query.get('key')).toBe('a.txt');

    fireEvent.click(details);

    expect(screen.queryByRole('region', { name: 'Details of a.txt' })).toBeNull();
    expect(row.nextElementSibling).toBeNull();
    expect(details.getAttribute('aria-expanded')).toBe('false');
    expect(name.getAttribute('aria-expanded')).toBe('false');
    expect(details.getAttribute('title')).toBe('Show details');
    expect(document.activeElement).toBe(details);
  });

  it('closes them with their own button and with Escape, and gives the keyboard back to what opened them', async () => {
    const api = fakeApi({ ...detailsOf('a.txt'), 'GET /buckets/photos/object/access': () => json(200, access()) });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    const row = await findRow('a.txt');
    const name = nameButton(row, 'a.txt');
    const details = detailsButton(row, 'a.txt');
    const region = () => screen.queryByRole('region', { name: 'Details of a.txt' });
    const closeButton = () => within(region() as HTMLElement).getByRole('button', { name: 'Close details' });

    // Opened by the name, closed by the button at its end.
    fireEvent.click(name);
    await within(region() as HTMLElement).findByText('Encryption', { selector: 'dt' });
    const close = closeButton();
    expect(close.getAttribute('title')).toBe('Close the details');
    close.focus();
    fireEvent.click(close);
    expect(region()).toBeNull();
    expect(name.getAttribute('aria-expanded')).toBe('false');
    expect(document.activeElement).toBe(name);

    // Opened by the details button, closed by Escape from inside.
    fireEvent.click(details);
    expect(region()).not.toBeNull();
    closeButton().focus();
    fireEvent.keyDown(closeButton(), { key: 'Escape' });
    expect(region()).toBeNull();
    expect(details.getAttribute('aria-expanded')).toBe('false');
    expect(document.activeElement).toBe(details);

    // Escape anywhere else closes nothing, and neither does another key inside.
    fireEvent.click(name);
    expect(region()).not.toBeNull();
    name.focus();
    fireEvent.keyDown(name, { key: 'Escape' });
    expect(region()).not.toBeNull();
    fireEvent.keyDown(closeButton(), { key: 'Enter' });
    expect(region()).not.toBeNull();

    // What was read of the object was read once, however often it was opened.
    await within(region() as HTMLElement).findByText('Encryption', { selector: 'dt' });
    expect(api.callsTo('GET', '/buckets/photos/object/metadata')).toHaveLength(1);
  });

  it('shows who uploaded an object and who downloaded it', async () => {
    const api = fakeApi({
      ...detailsOf('a.txt'),
      'GET /buckets/photos/object/access': () =>
        json(
          200,
          access({
            uploaded_by: 'user/alice',
            download_count: 9,
            copy_count: 2,
            last_downloaded_at: '2026-10-05T10:00:00Z',
            readers: [
              { who: 'anonymous', presigned: false, downloads: 1, copies: 0, last_at: '2026-10-02T10:00:00Z' },
              { who: 'user/bob', presigned: false, downloads: 3, copies: 2, last_at: '2026-10-05T10:00:00Z' },
              { who: 'user/bob', presigned: true, downloads: 2, copies: 0, last_at: '2026-10-04T10:00:00Z' },
            ],
            other_readers: 4,
            other_downloads: 3,
            other_copies: 1,
          }),
        ),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    fireEvent.click(await screen.findByRole('button', { name: 'Details of a.txt' }));

    const region = screen.getByRole('region', { name: 'Details of a.txt' });
    const panel = (await within(region).findByRole('heading', { name: 'Uploads and downloads' })).closest('section');
    expect(panel).not.toBeNull();
    const facts = within(panel as HTMLElement);
    const fact = (name: string) => facts.getByText(name, { selector: 'dt' }).nextElementSibling?.textContent;
    expect(fact('Uploaded by')).toBe('user/alice');
    expect(fact('Uploaded')).toBe(new Date(CREATED).toLocaleString());
    expect(fact('Downloads')).toBe('9');
    expect(fact('Copies')).toBe('2');
    expect(fact('Last downloaded')).toBe(new Date('2026-10-05T10:00:00Z').toLocaleString());

    const table = facts.getByRole('table', { name: 'Downloaded by' });
    expect(within(table).getAllByRole('columnheader').map((th) => th.textContent)).toEqual([
      'Who',
      'Downloads',
      'Copies',
      'Last time',
    ]);
    const rows = within(table)
      .getAllByRole('row')
      .slice(1)
      .map((row) =>
        within(row)
          .getAllByRole('cell')
          .map((cell) => cell.textContent.trim()),
      );
    expect(rows).toEqual([
      ['anonymous', '1', '0', new Date('2026-10-02T10:00:00Z').toLocaleString()],
      ['user/bob', '3', '2', new Date('2026-10-05T10:00:00Z').toLocaleString()],
      ['user/bob presigned link', '2', '0', new Date('2026-10-04T10:00:00Z').toLocaleString()],
    ]);
    // What a presigned link means is said where it is shown.
    expect(within(table).getByText('presigned link').getAttribute('title')).toContain('whoever held the link');
    expect(facts.getByText('and 4 others, with 3 downloads and 1 copy between them')).toBeDefined();
    // The figures are called what they are.
    expect(facts.getByText(/counts kept as well as can be, not an audit trail/)).toBeDefined();

    const asked = api.callsTo('GET', '/buckets/photos/object/access');
    expect(asked).toHaveLength(1);
    expect(asked[0]?.query.get('key')).toBe('a.txt');
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('says so when the uploader was not recorded and nobody downloaded the object', async () => {
    fakeApi({ ...detailsOf('a.txt'), 'GET /buckets/photos/object/access': () => json(200, access()) });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    fireEvent.click(await screen.findByRole('button', { name: 'Details of a.txt' }));

    const region = screen.getByRole('region', { name: 'Details of a.txt' });
    const panel = (await within(region).findByRole('heading', { name: 'Uploads and downloads' })).closest('section');
    const facts = within(panel as HTMLElement);
    const fact = (name: string) => facts.getByText(name, { selector: 'dt' }).nextElementSibling?.textContent;
    expect(fact('Uploaded by')).toBe('not recorded');
    expect(fact('Downloads')).toBe('0');
    expect(fact('Last downloaded')).toBe('never');
    expect(facts.queryByRole('table')).toBeNull();
    expect(facts.queryByText(/others/)).toBeNull();
  });

  it('says in one line, in the row and without an alert, that who accessed an object may not be seen', async () => {
    fakeApi({
      ...detailsOf('a.txt'),
      'GET /buckets/photos/object/access': () => problem(403, 'Access denied'),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    fireEvent.click(await screen.findByRole('button', { name: 'Details of a.txt' }));

    const region = screen.getByRole('region', { name: 'Details of a.txt' });
    expect(await within(region).findByText('You may not see who accessed this object.')).toBeDefined();
    // The details themselves are shown, and nothing is reported as failed.
    expect(factOf(region, 'Content type')).toBe('text/plain');
    expect(factOf(region, 'Encryption')).toBe('SSE-S3');
    expect(factOf(region, 'ETag')).toBe('"0123abcd"');
    expect(screen.queryByRole('alert')).toBeNull();
    expect(screen.queryByRole('heading', { name: 'Uploads and downloads' })).toBeNull();
    expect(screen.queryByText('Uploaded by')).toBeNull();
    expect(screen.queryByText(/Access denied/)).toBeNull();
  });

  it('says why when who accessed an object cannot be loaded, and still shows the details', async () => {
    fakeApi({
      ...detailsOf('a.txt'),
      'GET /buckets/photos/object/access': () => problem(503, 'Temporarily unavailable'),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    fireEvent.click(await screen.findByRole('button', { name: 'Details of a.txt' }));

    const region = screen.getByRole('region', { name: 'Details of a.txt' });
    expect(
      await within(region).findByText('Who accessed this object could not be loaded: Temporarily unavailable'),
    ).toBeDefined();
    expect(factOf(region, 'Content type')).toBe('text/plain');
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('keeps the details of several objects open at once, each asked for once and each with its own', async () => {
    const scrolling = watchScrolling();
    const api = fakeApi({
      'GET /buckets/photos/objects': () =>
        json(200, { objects: [object('a.txt'), object('b.txt')], common_prefixes: [], truncated: false, access_included: false }),
      'GET /buckets/photos/object/metadata': (call) =>
        json(200, metadataOf(call.query.get('key') ?? '', { content_type: call.query.get('key') === 'a.txt' ? 'text/plain' : 'image/png' })),
      'GET /buckets/photos/object/access': (call) =>
        json(200, access({ uploaded_by: call.query.get('key') === 'a.txt' ? 'user/alice' : 'user/bob' })),
    });
    try {
      renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

      fireEvent.click(await screen.findByRole('button', { name: 'Details of a.txt' }));
      const regionA = screen.getByRole('region', { name: 'Details of a.txt' });
      await within(regionA).findByRole('heading', { name: 'Uploads and downloads' });
      // The one lower down is opened by its name: the table grows downward.
      fireEvent.click(nameButton(rowOf('b.txt'), 'b.txt'));
      const regionB = screen.getByRole('region', { name: 'Details of b.txt' });
      await within(regionB).findByRole('heading', { name: 'Uploads and downloads' });

      // Both are open, each under its own row.
      expect(screen.getByRole('region', { name: 'Details of a.txt' })).toBe(regionA);
      expect(rowOf('a.txt').nextElementSibling).toBe(regionA.closest('tr'));
      expect(regionA.closest('tr')?.nextElementSibling).toBe(rowOf('b.txt'));
      expect(rowOf('b.txt').nextElementSibling).toBe(regionB.closest('tr'));
      expect(regionB.closest('tr')?.nextElementSibling).toBeNull();
      // Each says what is known of its own object.
      expect(factOf(regionA, 'Key')).toBe('a.txt');
      expect(factOf(regionA, 'Content type')).toBe('text/plain');
      expect(factOf(regionA, 'Uploaded by')).toBe('user/alice');
      expect(factOf(regionB, 'Key')).toBe('b.txt');
      expect(factOf(regionB, 'Content type')).toBe('image/png');
      expect(factOf(regionB, 'Uploaded by')).toBe('user/bob');
      // Two regions, two ids, and two headings that do not share one either.
      expect(regionA.id).not.toBe(regionB.id);
      const headings = screen.getAllByRole('heading', { name: 'Uploads and downloads' });
      expect(headings).toHaveLength(2);
      expect(new Set(headings.map((heading) => heading.id)).size).toBe(2);

      // The screen is drawn again - an object is ticked, and unticked - and
      // nothing is asked for a second time.
      fireEvent.click(screen.getByLabelText('Select a.txt'));
      fireEvent.click(screen.getByLabelText('Select a.txt'));
      expect(api.callsTo('GET', '/buckets/photos/object/metadata').map((call) => call.query.get('key'))).toEqual([
        'a.txt',
        'b.txt',
      ]);
      expect(api.callsTo('GET', '/buckets/photos/object/access').map((call) => call.query.get('key'))).toEqual([
        'a.txt',
        'b.txt',
      ]);

      // Closing one leaves the other.
      fireEvent.click(within(regionA).getByRole('button', { name: 'Close details' }));
      expect(screen.queryByRole('region', { name: 'Details of a.txt' })).toBeNull();
      expect(screen.getByRole('region', { name: 'Details of b.txt' })).toBe(regionB);
      expect(factOf(regionB, 'Key')).toBe('b.txt');
      expect(scrolling.count()).toBe(0);
    } finally {
      scrolling.restore();
    }
  });

  it('lays the details across every column of the grid, with the access columns and without', async () => {
    for (const withAccess of [false, true]) {
      fakeApi({
        'GET /buckets/photos/objects': () =>
          json(200, {
            objects: [
              withAccess
                ? { ...object('a.txt'), access: { uploaded_at: CREATED, download_count: 0, copy_count: 0 } }
                : object('a.txt'),
            ],
            common_prefixes: ['dir/'],
            truncated: false,
            access_included: withAccess,
          }),
        'GET /buckets/photos/object/metadata': () => json(200, metadataOf('a.txt')),
        'GET /buckets/photos/object/access': () => json(200, access()),
      });
      const shown = renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

      const row = await findRow('a.txt');
      fireEvent.click(nameButton(row, 'a.txt'));
      const region = screen.getByRole('region', { name: 'Details of a.txt' });
      await within(region).findByText('Bucket', { selector: 'dt' });

      const table = row.closest('table') as HTMLTableElement;
      const headings = table.tHead?.rows[0]?.cells.length;
      expect(headings).toBe(withAccess ? 12 : 7);
      const detailRow = row.nextElementSibling as HTMLTableRowElement;
      expect(detailRow.cells).toHaveLength(1);
      expect(detailRow.cells[0]?.colSpan).toBe(headings);
      // The row of the object has a cell a column, as it had.
      expect(row.cells).toHaveLength(withAccess ? 12 : 7);
      // The row of the details has nothing to tick.
      expect(within(detailRow).queryByRole('checkbox')).toBeNull();

      shown.unmount();
    }
  });

  it('says in the row, and not above the page, that the details of an object could not be read, and reads them when asked again', async () => {
    let failing = true;
    const api = fakeApi({
      'GET /buckets/photos/objects': () =>
        json(200, { objects: [object('a.txt'), object('b.txt')], common_prefixes: [], truncated: false, access_included: false }),
      'GET /buckets/photos/object/metadata': (call) =>
        failing && call.query.get('key') === 'a.txt'
          ? problem(503, 'Temporarily unavailable', 'No metadata leader.', 'req-5')
          : json(200, metadataOf(call.query.get('key') ?? '')),
      'GET /buckets/photos/object/access': () => json(200, access()),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    fireEvent.click(nameButton(await findRow('a.txt'), 'a.txt'));
    const regionA = screen.getByRole('region', { name: 'Details of a.txt' });

    // Why, in the words of the API, inside the row that was opened...
    const alert = await within(regionA).findByRole('alert');
    expect(alert.textContent).toContain('Temporarily unavailable');
    expect(alert.textContent).toContain('No metadata leader.');
    expect(alert.textContent).toContain('req-5');
    // ...and nowhere else: the page reports no failure of its own.
    expect(screen.getAllByRole('alert')).toHaveLength(1);
    expect(screen.getAllByRole('alert')[0]).toBe(alert);
    expect(within(regionA).queryByText('Bucket', { selector: 'dt' })).toBeNull();
    expect(within(regionA).queryByRole('heading', { name: 'Uploads and downloads' })).toBeNull();
    // The row stays open, and can be closed.
    expect(nameButton(rowOf('a.txt'), 'a.txt').getAttribute('aria-expanded')).toBe('true');
    expect(within(regionA).getByRole('button', { name: 'Close details' })).toBeDefined();

    // Another object is not held up by it.
    fireEvent.click(nameButton(rowOf('b.txt'), 'b.txt'));
    const regionB = screen.getByRole('region', { name: 'Details of b.txt' });
    await waitFor(() => {
      expect(factOf(regionB, 'Key')).toBe('b.txt');
    });
    expect(within(regionB).queryByRole('alert')).toBeNull();
    expect(screen.getAllByRole('alert')).toHaveLength(1);
    expect(screen.getAllByRole('alert')[0]).toBe(alert);

    // Asked again, it is read.
    failing = false;
    const again = within(regionA).getByRole('button', { name: 'Try again' });
    expect(again.getAttribute('title')).toBe('Ask for the details of this object again');
    fireEvent.click(again);
    await waitFor(() => {
      expect(factOf(regionA, 'Key')).toBe('a.txt');
    });
    expect(screen.queryByRole('alert')).toBeNull();
    expect(within(regionA).queryByRole('button', { name: 'Try again' })).toBeNull();
    expect(
      api.callsTo('GET', '/buckets/photos/object/metadata').map((call) => call.query.get('key')),
    ).toEqual(['a.txt', 'b.txt', 'a.txt']);
  });

  it('keeps the details open when the list is read again, and asks again only about an object that was replaced', async () => {
    let objects = [object('a.txt'), object('b.txt'), object('c.txt'), object('d.txt')];
    let etag = '"first"';
    let uploader = 'user/alice';
    const api = fakeApi({
      'GET /buckets/photos/objects': () => json(200, { objects, common_prefixes: [], truncated: false, access_included: false }),
      'GET /buckets/photos/object/metadata': (call) => json(200, metadataOf(call.query.get('key') ?? '', { etag })),
      'GET /buckets/photos/object/access': () => json(200, access({ uploaded_by: uploader })),
      'DELETE /buckets/photos/object': (call) => {
        objects = objects.filter((o) => o.key !== call.query.get('key'));
        return noContent();
      },
    });
    const lists = () => api.callsTo('GET', '/buckets/photos/objects').length;
    const metadataAsked = () => api.callsTo('GET', '/buckets/photos/object/metadata').length;
    const accessAsked = () => api.callsTo('GET', '/buckets/photos/object/access').length;
    // Deleting another object is what has the list read again.
    const deleteOther = async (name: string) => {
      const before = lists();
      fireEvent.click(within(rowOf(name)).getByRole('button', { name: 'Delete' }));
      fireEvent.click(within(rowOf(name)).getByRole('button', { name: 'Yes, delete' }));
      await waitFor(() => {
        expect(screen.queryByLabelText(`Select ${name}`)).toBeNull();
      });
      expect(lists()).toBe(before + 1);
    };
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    fireEvent.click(nameButton(await findRow('a.txt'), 'a.txt'));
    const region = screen.getByRole('region', { name: 'Details of a.txt' });
    await within(region).findByRole('heading', { name: 'Uploads and downloads' });
    expect(factOf(region, 'ETag')).toBe('"first"');
    expect(metadataAsked()).toBe(1);
    expect(accessAsked()).toBe(1);

    // Read again, and the object is as it was: its details stay, and nothing is asked.
    await deleteOther('b.txt');
    expect(screen.getByRole('region', { name: 'Details of a.txt' })).toBe(region);
    expect(rowOf('a.txt').nextElementSibling).toBe(region.closest('tr'));
    expect(factOf(region, 'ETag')).toBe('"first"');
    expect(nameButton(rowOf('a.txt'), 'a.txt').getAttribute('aria-expanded')).toBe('true');
    expect(metadataAsked()).toBe(1);
    expect(accessAsked()).toBe(1);

    // Read again, and the object was replaced: its details stay open and are asked for anew.
    objects = objects.map((o) => (o.key === 'a.txt' ? { ...o, etag: '"second"' } : o));
    etag = '"second"';
    uploader = 'user/bob';
    await deleteOther('c.txt');
    await waitFor(() => {
      expect(factOf(screen.getByRole('region', { name: 'Details of a.txt' }), 'ETag')).toBe('"second"');
    });
    await waitFor(() => {
      expect(factOf(screen.getByRole('region', { name: 'Details of a.txt' }), 'Uploaded by')).toBe('user/bob');
    });
    expect(nameButton(rowOf('a.txt'), 'a.txt').getAttribute('aria-expanded')).toBe('true');
    expect(metadataAsked()).toBe(2);
    expect(accessAsked()).toBe(2);

    // Read again, and the object is gone: so are its details.
    objects = objects.filter((o) => o.key !== 'a.txt');
    await deleteOther('d.txt');
    await waitFor(() => {
      expect(screen.queryByLabelText('Select a.txt')).toBeNull();
    });
    expect(screen.queryByRole('region', { name: 'Details of a.txt' })).toBeNull();
    expect(metadataAsked()).toBe(2);
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('closes the details when another page is turned to', async () => {
    window.localStorage.setItem(ROWS_KEY, '50');
    const api = fakeApi({
      'GET /buckets/photos/objects': pagedObjects(51),
      'GET /buckets/photos/object/metadata': (call) => json(200, metadataOf(call.query.get('key') ?? '')),
      'GET /buckets/photos/object/access': () => json(200, access()),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    fireEvent.click(nameButton(await findRow('k00000'), 'k00000'));
    await within(screen.getByRole('region', { name: 'Details of k00000' })).findByText('Bucket', { selector: 'dt' });

    fireEvent.click(within(bottomPager()).getByRole('button', { name: 'Next page' }));
    await findRow('k00050');
    expect(screen.queryByRole('region', { name: 'Details of k00000' })).toBeNull();
    expect(rowOf('k00050').nextElementSibling).toBeNull();

    // Back on the page it was opened on, it is closed.
    fireEvent.click(within(bottomPager()).getByRole('button', { name: 'Previous page' }));
    const row = await findRow('k00000');
    expect(screen.queryByRole('region', { name: 'Details of k00000' })).toBeNull();
    expect(row.nextElementSibling?.className).not.toBe('grid-detail');
    expect(nameButton(row, 'k00000').getAttribute('aria-expanded')).toBe('false');
    expect(detailsButton(row, 'k00000').getAttribute('aria-expanded')).toBe('false');
    expect(api.callsTo('GET', '/buckets/photos/object/metadata')).toHaveLength(1);
  });

  it('closes the details when another prefix is walked into', async () => {
    signedIn({
      'GET /buckets/photos/objects': (call) =>
        call.query.get('prefix') === '2026/'
          ? json(200, { objects: [object('2026/inside.txt')], common_prefixes: [], truncated: false, access_included: false })
          : json(200, { objects: [object('top.txt')], common_prefixes: ['2026/'], truncated: false, access_included: false }),
      'GET /buckets/photos/object/metadata': (call) => json(200, metadataOf(call.query.get('key') ?? '')),
      'GET /buckets/photos/object/access': () => json(200, access()),
    });
    window.location.hash = '#/buckets/photos';
    render(<App />);

    fireEvent.click(nameButton(await findRow('top.txt'), 'top.txt'));
    await within(screen.getByRole('region', { name: 'Details of top.txt' })).findByText('Bucket', { selector: 'dt' });

    window.location.hash = screen.getByRole('link', { name: '2026/' }).getAttribute('href') ?? '';
    await findRow('inside.txt');
    expect(screen.queryByRole('region', { name: 'Details of top.txt' })).toBeNull();

    window.location.hash = '#/buckets/photos';
    const row = await findRow('top.txt');
    expect(screen.queryByRole('region', { name: 'Details of top.txt' })).toBeNull();
    expect(nameButton(row, 'top.txt').getAttribute('aria-expanded')).toBe('false');
  });

  it('closes the details of an object that is deleted, and of no other', async () => {
    // The list is slow to forget what was deleted: that the details close is
    // the doing of the deletion, not of the object having left the list.
    const api = fakeApi({
      'GET /buckets/photos/objects': () =>
        json(200, { objects: [object('a.txt'), object('b.txt')], common_prefixes: [], truncated: false, access_included: false }),
      'GET /buckets/photos/object/metadata': (call) => json(200, metadataOf(call.query.get('key') ?? '')),
      'GET /buckets/photos/object/access': () => json(200, access()),
      'DELETE /buckets/photos/object': () => noContent(),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    fireEvent.click(nameButton(await findRow('a.txt'), 'a.txt'));
    fireEvent.click(nameButton(rowOf('b.txt'), 'b.txt'));
    await within(screen.getByRole('region', { name: 'Details of a.txt' })).findByText('Bucket', { selector: 'dt' });
    await within(screen.getByRole('region', { name: 'Details of b.txt' })).findByText('Bucket', { selector: 'dt' });

    fireEvent.click(within(rowOf('a.txt')).getByRole('button', { name: 'Delete' }));
    fireEvent.click(within(rowOf('a.txt')).getByRole('button', { name: 'Yes, delete' }));

    await waitFor(() => {
      expect(screen.queryByRole('region', { name: 'Details of a.txt' })).toBeNull();
    });
    await waitFor(() => {
      expect(api.callsTo('GET', '/buckets/photos/objects')).toHaveLength(2);
    });
    expect(api.callsTo('DELETE', '/buckets/photos/object')[0]?.query.get('key')).toBe('a.txt');
    expect(screen.queryByRole('region', { name: 'Details of a.txt' })).toBeNull();
    expect(nameButton(rowOf('a.txt'), 'a.txt').getAttribute('aria-expanded')).toBe('false');
    const regionB = screen.getByRole('region', { name: 'Details of b.txt' });
    expect(rowOf('b.txt').nextElementSibling).toBe(regionB.closest('tr'));
    expect(factOf(regionB, 'Key')).toBe('b.txt');
  });

  it('keeps opening the details and ticking an object apart', async () => {
    fakeApi({
      'GET /buckets/photos/objects': () =>
        json(200, { objects: [object('a.txt'), object('b.txt')], common_prefixes: [], truncated: false, access_included: false }),
      'GET /buckets/photos/object/metadata': (call) => json(200, metadataOf(call.query.get('key') ?? '')),
      'GET /buckets/photos/object/access': () => json(200, access()),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    // The name opens the details and ticks nothing.
    const row = await findRow('a.txt');
    fireEvent.click(nameButton(row, 'a.txt'));
    const region = screen.getByRole('region', { name: 'Details of a.txt' });
    await within(region).findByText('Bucket', { selector: 'dt' });
    expect((screen.getByLabelText('Select a.txt') as HTMLInputElement).checked).toBe(false);
    expect(screen.getByText('0 selected')).toBeDefined();
    expect(row.className).not.toContain('grid-chosen');

    // The tick opens nothing, and closes nothing.
    fireEvent.click(screen.getByLabelText('Select b.txt'));
    expect(screen.getByText('1 selected')).toBeDefined();
    expect(screen.queryByRole('region', { name: 'Details of b.txt' })).toBeNull();
    expect(screen.getByRole('region', { name: 'Details of a.txt' })).toBe(region);

    // The row of the details is no object: all of the page is the two objects, and it has nothing to tick.
    fireEvent.click(screen.getByLabelText('Select all on this page'));
    expect(screen.getByText('2 selected')).toBeDefined();
    expect(within(row.closest('table') as HTMLTableElement).getAllByRole('checkbox')).toHaveLength(2);
    expect(region.closest('tr')?.className).toBe('grid-detail');
    fireEvent.click(screen.getByRole('button', { name: 'Delete selected' }));
    expect(screen.getByRole('group', { name: 'Delete 2 objects?' })).toBeDefined();
  });

  it('deletes an object and lists again', async () => {
    let objects = [object('a.txt')];
    const api = fakeApi({
      'GET /buckets/photos/objects': () => json(200, { objects, common_prefixes: [], truncated: false, access_included: false }),
      'DELETE /buckets/photos/object': () => {
        objects = [];
        return noContent();
      },
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    fireEvent.click(await screen.findByRole('button', { name: 'Delete' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete' }));

    expect(await screen.findByText('There is nothing here.')).toBeDefined();
    expect(api.callsTo('DELETE', '/buckets/photos/object')[0]?.query.get('key')).toBe('a.txt');
  });

  it('deletes the objects that are ticked, and only those', async () => {
    let objects = [object('a.txt'), object('b.txt'), object('c.txt')];
    // The server deletes them (PLAN Goal AG), one by one, as it is asked to.
    const server = serverDeletions('photos', (call) => {
      objects = objects.filter((o) => o.key !== call.query.get('key'));
      return noContent();
    });
    fakeApi({
      'GET /buckets/photos/objects': () => json(200, { objects, common_prefixes: ['dir/'], truncated: false, access_included: false }),
      ...server.routes,
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    // Nothing is ticked: nothing can be deleted.
    const bulk = await screen.findByRole('button', { name: 'Delete selected' });
    expect((bulk as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getByText('0 selected')).toBeDefined();

    fireEvent.click(screen.getByLabelText('Select a.txt'));
    fireEvent.click(screen.getByLabelText('Select c.txt'));
    expect(screen.getByText('2 selected')).toBeDefined();
    fireEvent.click(screen.getByRole('button', { name: 'Delete selected' }));
    // It asks first, and says how many.
    expect(screen.getByRole('group', { name: 'Delete 2 objects?' })).toBeDefined();
    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete selected' }));

    await waitFor(() => {
      expect(server.tried).toEqual(['a.txt', 'c.txt']);
    });
    await waitFor(() => {
      expect(screen.queryByLabelText('Select a.txt')).toBeNull();
    });
    expect(screen.getByLabelText('Select b.txt')).toBeDefined();
    expect(screen.getByText('0 selected')).toBeDefined();
  });

  it('deletes nothing that was ticked on another page', async () => {
    window.localStorage.setItem(ROWS_KEY, '50');
    const server = serverDeletions('photos', () => noContent());
    fakeApi({ 'GET /buckets/photos/objects': pagedObjects(51), ...server.routes });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    fireEvent.click(await screen.findByLabelText('Select k00000'));
    fireEvent.click(screen.getByLabelText('Select k00001'));
    fireEvent.click(within(bottomPager()).getByRole('button', { name: 'Next page' }));
    fireEvent.click(await screen.findByLabelText('Select k00050'));
    expect(screen.getByText('1 selected')).toBeDefined();
    fireEvent.click(screen.getByRole('button', { name: 'Delete selected' }));
    expect(screen.getByRole('group', { name: 'Delete 1 object?' })).toBeDefined();
    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete selected' }));

    await waitFor(() => {
      expect(server.tried).toEqual(['k00050']);
    });
    // Back on the first page nothing is ticked any more.
    fireEvent.click(within(bottomPager()).getByRole('button', { name: 'First page' }));
    expect(((await screen.findByLabelText('Select k00000')) as HTMLInputElement).checked).toBe(false);
    expect(server.tried).toEqual(['k00050']);
  });

  it('ticks every object of the page at once, and counts a refusal with its reason while the rest go on', async () => {
    const objects = [object('a.txt'), object('b.txt')];
    const server = serverDeletions('photos', (call) =>
      call.query.get('key') === 'a.txt' ? noContent() : problem(403, 'Access denied', undefined, 'req-9'),
    );
    fakeApi({
      'GET /buckets/photos/objects': () => json(200, { objects, common_prefixes: [], truncated: false, access_included: false }),
      ...server.routes,
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    fireEvent.click(await screen.findByLabelText('Select all on this page'));
    expect(screen.getByText('2 selected')).toBeDefined();
    expect((screen.getByLabelText('Select b.txt') as HTMLInputElement).checked).toBe(true);
    fireEvent.click(screen.getByRole('button', { name: 'Delete selected' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete selected' }));

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('Deleted 1 of 2 objects from photos: 1 not deleted');
    // In the server's words, which name no key.
    expect(alert.textContent).toContain('access denied');
    expect(server.tried).toEqual(['a.txt', 'b.txt']);
  });

  it('uploads several files at a time, each with a bar of its own, and tries every one of them', async () => {
    const stored: string[] = [];
    let allowA = false;
    let flaky = 2;
    const api = fakeApi({
      'GET /buckets/photos/objects': () =>
        json(200, { objects: stored.map((k) => object(k)), common_prefixes: [], truncated: false, access_included: false }),
      'PUT /buckets/photos/object': (call) => {
        const key = call.query.get('key') ?? '';
        if (key.endsWith('a.txt') && !allowA) {
          return problem(403, 'Access denied', 'Not this one.', 'req-3');
        }
        // A node that is restarting says "not now" twice, then stores it.
        if (key.endsWith('c.txt') && flaky > 0) {
          flaky -= 1;
          return problem(503, 'No metadata leader');
        }
        stored.push(key);
        return json(200, {
          bucket: 'photos',
          key,
          size: call.body.length,
          etag: '"e"',
          last_modified: CREATED,
          content_type: 'text/plain',
          encryption: 'SSE-S3',
        });
      },
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="notes/" />);
    await screen.findByText('There is nothing here.');

    const names = ['a.txt', 'b.txt', 'c.txt', 'd.txt', 'e.txt', 'f.txt'];
    const files = names.map((name) => new NodeFile([name], name, { type: 'text/plain' }));
    fireEvent.change(screen.getByLabelText('File'), { target: { files } });
    // Several files: the field is the prefix they go under.
    expect((screen.getByLabelText('Upload under this prefix') as HTMLInputElement).value).toBe('notes/');
    expect(screen.getByText(/6 files chosen/)).toBeDefined();
    fireEvent.submit(screen.getByRole('button', { name: 'Upload' }).closest('form') as HTMLFormElement);

    // Every file is tried. One is refused, and that does not hold the others
    // up; one meets a node that says "not now" and is sent again.
    const progress = within(await screen.findByRole('list', { name: 'Upload progress' }));
    await waitFor(
      () => {
        expect(progress.getAllByText('Stored')).toHaveLength(5);
      },
      { timeout: 5000 },
    );
    expect(progress.getByText('Not stored')).toBeDefined();
    expect(screen.getByText('5 of 6 stored')).toBeDefined();
    expect(screen.getByText(/1 not stored/)).toBeDefined();
    // While files were on their way there was nothing to clear: see the test
    // of the button below. Now that none is, there is.
    await screen.findByRole('button', { name: 'Clear' });
    // Why, beside the file it is about.
    expect(progress.getByText('Access denied: Not this one.')).toBeDefined();
    const puts = () => api.callsTo('PUT', '/buckets/photos/object');
    expect(puts().filter((call) => call.query.get('key') === 'notes/a.txt')).toHaveLength(1);
    // The attempts at one file carry one Idempotency-Key: stored once, whatever happened to an answer.
    const attempts = puts().filter((call) => call.query.get('key') === 'notes/c.txt');
    expect(attempts).toHaveLength(3);
    expect(new Set(attempts.map((call) => call.headers.get('Idempotency-Key'))).size).toBe(1);
    expect(new Set(puts().map((call) => call.headers.get('Idempotency-Key'))).size).toBe(6);
    // Each file has a bar of its own, under its name.
    const bar = screen.getByRole('progressbar', { name: 'Upload of notes/b.txt' }) as HTMLProgressElement;
    expect(bar.value).toBe(1);
    expect(bar.previousElementSibling?.textContent).toContain('notes/b.txt');
    expect((screen.getByRole('progressbar', { name: 'Upload of notes/a.txt' }) as HTMLProgressElement).value).toBeLessThan(1);
    const sentB = puts().find((call) => call.query.get('key') === 'notes/b.txt');
    expect(sentB?.headers.get('Content-Type')).toBe('text/plain');
    expect(sentB?.body).toBe('b.txt');
    // What was stored is listed.
    await waitFor(() => {
      expect(screen.getByLabelText('Select b.txt')).toBeDefined();
    });

    // What failed, and only that, can be sent again.
    allowA = true;
    const before = puts().length;
    fireEvent.click(screen.getByRole('button', { name: 'Retry failed' }));
    await waitFor(() => {
      expect(screen.getByText('6 of 6 stored')).toBeDefined();
    });
    expect(puts().slice(before).map((call) => call.query.get('key'))).toEqual(['notes/a.txt']);
    expect(screen.queryByRole('button', { name: 'Retry failed' })).toBeNull();
  });

  it('clears what became of an upload when asked to, and not while files are on their way', async () => {
    const stored: string[] = [];
    // The uploads are held until the test lets them go.
    let release: () => void = () => undefined;
    const held = new Promise<void>((resolve) => {
      release = resolve;
    });
    const api = fakeApi({
      'GET /buckets/photos/objects': () =>
        json(200, { objects: stored.map((k) => object(k)), common_prefixes: [], truncated: false, access_included: false }),
      'PUT /buckets/photos/object': (call) => {
        const key = call.query.get('key') ?? '';
        if (key === 'bad.txt') {
          return problem(403, 'Access denied');
        }
        stored.push(key);
        return json(200, {
          bucket: 'photos',
          key,
          size: call.body.length,
          etag: '"e"',
          last_modified: CREATED,
          content_type: 'text/plain',
          encryption: 'SSE-S3',
        });
      },
    });
    // The fake's XMLHttpRequest answers through fetch: holding fetch for a
    // PUT holds the upload.
    const answer = globalThis.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = input instanceof Request ? input : new Request(input, init);
      if (request.method === 'PUT') {
        await held;
      }
      return answer(request);
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByText('There is nothing here.');

    const files = ['good.txt', 'bad.txt'].map((name) => new NodeFile([name], name, { type: 'text/plain' }));
    fireEvent.change(screen.getByLabelText('File'), { target: { files } });
    fireEvent.submit(screen.getByRole('button', { name: 'Upload' }).closest('form') as HTMLFormElement);

    // On their way: there is a status, and no way to clear it.
    await screen.findByRole('list', { name: 'Upload progress' });
    expect(screen.getByText('0 of 2 stored')).toBeDefined();
    expect(screen.queryByRole('button', { name: 'Clear' })).toBeNull();

    release();
    const clear = await screen.findByRole('button', { name: 'Clear' });
    expect(screen.getByText('1 of 2 stored')).toBeDefined();
    expect(screen.getByRole('button', { name: 'Retry failed' })).toBeDefined();
    expect(clear.getAttribute('title')).toBe('Clear the upload status');
    expect(clear.querySelector('.btn-text')?.textContent).toBe('Clear');
    expect(clear.querySelector('i.bi')).not.toBeNull();
    await screen.findByLabelText('Select good.txt');
    // Why a file was not stored stands in its tile, and nowhere else: the
    // page has no alert for it.
    expect(within(screen.getByRole('list', { name: 'Upload progress' })).getByText('Access denied')).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
    const puts = api.callsTo('PUT', '/buckets/photos/object').length;
    const lists = api.callsTo('GET', '/buckets/photos/objects').length;

    fireEvent.click(clear);

    // The summary, the tiles and the way to send again are gone...
    expect(screen.queryByRole('list', { name: 'Upload progress' })).toBeNull();
    expect(screen.queryByText('1 of 2 stored')).toBeNull();
    expect(screen.queryByText(/not stored/)).toBeNull();
    expect(screen.queryByRole('button', { name: 'Retry failed' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Clear' })).toBeNull();
    // ...with what the upload was refused for, which went with its tile...
    expect(screen.queryByText('Access denied')).toBeNull();
    expect(screen.queryByRole('alert')).toBeNull();
    // ...and nothing else is touched: the files chosen, the field, the objects.
    expect(screen.getByText(/2 files chosen/)).toBeDefined();
    expect(screen.getByLabelText('Upload under this prefix')).toBeDefined();
    expect(screen.getByLabelText('Select good.txt')).toBeDefined();
    expect(api.callsTo('PUT', '/buckets/photos/object')).toHaveLength(puts);
    expect(api.callsTo('GET', '/buckets/photos/objects')).toHaveLength(lists);
  });

  it('empties the form when its files are stored, unless other files were chosen meanwhile', async () => {
    const stored: string[] = [];
    // The uploads are held until the test lets them go.
    let release: () => void = () => undefined;
    let held = new Promise<void>((resolve) => {
      release = resolve;
    });
    const api = fakeApi({
      'GET /buckets/photos/objects': () =>
        json(200, { objects: stored.map((k) => object(k)), common_prefixes: [], truncated: false, access_included: false }),
      'PUT /buckets/photos/object': (call) => {
        const key = call.query.get('key') ?? '';
        stored.push(key);
        // Stored whole: the size of what was sent (PLAN Goal BK).
        return json(200, { ...metadataOf(key), size: call.body.length });
      },
    });
    const answer = globalThis.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = input instanceof Request ? input : new Request(input, init);
      if (request.method === 'PUT') {
        await held;
      }
      return answer(request);
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByText('There is nothing here.');
    const choose = (name: string) => {
      fireEvent.change(screen.getByLabelText('File'), { target: { files: [new NodeFile([name], name, { type: 'text/plain' })] } });
    };
    const submit = () => {
      fireEvent.submit(screen.getByRole('button', { name: 'Upload' }).closest('form') as HTMLFormElement);
    };
    const keyField = () => screen.getByLabelText('Object key') as HTMLInputElement;

    choose('one.txt');
    expect(keyField().value).toBe('one.txt');
    submit();
    await screen.findByText('0 of 1 stored');

    // While it is on its way another file is chosen, for the next upload.
    choose('two.txt');
    expect(keyField().value).toBe('two.txt');
    release();
    await screen.findByText('1 of 1 stored');
    await screen.findByLabelText('Select one.txt');
    await waitFor(() => {
      expect((screen.getByRole('button', { name: 'Upload' }) as HTMLButtonElement).disabled).toBe(false);
    });
    // The first is stored, and the choice made meanwhile is still there.
    expect(keyField().value).toBe('two.txt');
    expect(api.callsTo('PUT', '/buckets/photos/object').map((call) => call.query.get('key'))).toEqual(['one.txt']);

    // It is sent as it stands, with nothing chosen again...
    held = new Promise<void>((resolve) => {
      release = resolve;
    });
    submit();
    await waitFor(() => {
      expect((screen.getByRole('button', { name: 'Upload' }) as HTMLButtonElement).disabled).toBe(true);
    });
    release();
    await screen.findByText('2 of 2 stored');
    expect(api.callsTo('PUT', '/buckets/photos/object').map((call) => call.query.get('key'))).toEqual(['one.txt', 'two.txt']);
    // ...and this time nothing else was chosen meanwhile: the form is empty again.
    await waitFor(() => {
      expect(keyField().value).toBe('');
    });
  });

  it('lists what was uploaded into an empty bucket, with nothing more asked of the user', async () => {
    const stored: string[] = [];
    const api = fakeApi({
      'GET /buckets/photos/objects': () =>
        json(200, { objects: stored.map((k) => object(k)), common_prefixes: [], truncated: false, access_included: false }),
      'PUT /buckets/photos/object': (call) => {
        const key = call.query.get('key') ?? '';
        stored.push(key);
        return json(200, {
          bucket: 'photos',
          key,
          size: call.body.length,
          etag: '"e"',
          last_modified: CREATED,
          content_type: 'text/plain',
          encryption: 'SSE-S3',
        });
      },
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByText('There is nothing here.');

    const names = ['one.txt', 'two.txt', 'three.txt', 'four.txt'];
    const files = names.map((name) => new NodeFile([name], name, { type: 'text/plain' }));
    fireEvent.change(screen.getByLabelText('File'), { target: { files } });
    fireEvent.submit(screen.getByRole('button', { name: 'Upload' }).closest('form') as HTMLFormElement);

    await screen.findByText('4 of 4 stored');
    // Every one of them is in the grid, and the bucket is no longer called
    // empty - without a click, a reload or a change of page.
    for (const name of names) {
      expect(await screen.findByLabelText(`Select ${name}`)).toBeDefined();
    }
    expect(screen.queryByText('There is nothing here.')).toBeNull();
    // The listing was asked for again after the last file was stored.
    const lastPut = api.calls.findLastIndex((call) => call.method === 'PUT');
    const lastList = api.calls.findLastIndex((call) => call.method === 'GET' && call.path === '/buckets/photos/objects');
    expect(lastList).toBeGreaterThan(lastPut);
    expect(api.callsTo('GET', '/buckets/photos/objects')).toHaveLength(2);
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('does not call a bucket empty when the list could not be read again, and reads it again when asked', async () => {
    const stored: string[] = [];
    let failing = false;
    fakeApi({
      'GET /buckets/photos/objects': () =>
        failing
          ? json(503, { type: 'about:blank', title: 'Temporarily unavailable', status: 503, code: 'Unavailable' })
          : json(200, { objects: stored.map((k) => object(k)), common_prefixes: [], truncated: false, access_included: false }),
      'PUT /buckets/photos/object': (call) => {
        const key = call.query.get('key') ?? '';
        stored.push(key);
        return json(200, {
          bucket: 'photos',
          key,
          size: call.body.length,
          etag: '"e"',
          last_modified: CREATED,
          content_type: 'text/plain',
          encryption: 'SSE-S3',
        });
      },
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByText('There is nothing here.');

    // The file is stored, and the list that follows cannot be read.
    failing = true;
    const file = new NodeFile(['one'], 'one.txt', { type: 'text/plain' });
    fireEvent.change(screen.getByLabelText('File'), { target: { files: [file] } });
    fireEvent.submit(screen.getByRole('button', { name: 'Upload' }).closest('form') as HTMLFormElement);
    await screen.findByText('1 of 1 stored');

    // What is shown is the list of before: it is said to be that, and the
    // bucket is not said to hold nothing.
    await screen.findByText(/The list could not be read again/);
    expect(screen.queryByText('There is nothing here.')).toBeNull();

    failing = false;
    fireEvent.click(screen.getByRole('button', { name: 'Reload' }));
    expect(await screen.findByLabelText('Select one.txt')).toBeDefined();
    expect(screen.queryByText(/The list could not be read again/)).toBeNull();
  });

  it('shows who uploaded each object and how often it was downloaded, when the listing carries it', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': () =>
        json(200, {
          objects: [
            {
              ...object('read.txt'),
              access: {
                uploaded_by: 'user/alice',
                uploaded_at: '2026-10-02T08:00:00Z',
                download_count: 1234,
                copy_count: 2,
                last_downloaded_at: '2026-10-05T10:00:00Z',
              },
            },
            // Uploaded before uploaders were recorded, and never read.
            { ...object('old.txt'), access: { uploaded_at: CREATED, download_count: 0, copy_count: 0 } },
            // One the caller may not see it of: the API says nothing.
            object('secret.txt'),
          ],
          common_prefixes: ['dir/'],
          truncated: false,
          access_included: true,
        }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    const table = (await screen.findByRole('table')) as HTMLTableElement;
    expect(within(table).getAllByRole('columnheader').map((th) => th.textContent)).toEqual([
      'Select',
      'Name',
      'Size',
      'Last modified',
      'Objects',
      'Sub-buckets',
      'Uploaded by',
      'Uploaded',
      'Downloads',
      'Copies',
      'Last downloaded',
      'Actions',
    ]);
    // Wide: it is scrolled inside its panel, the page is not.
    expect(table.className).toContain('grid-wide');
    expect(table.className).toContain('grid-keep');
    expect(table.parentElement?.className).toContain('table-responsive');

    // The five cells after the counts of the row of an object.
    const facts = (name: string) => {
      const row = within(table).getByLabelText(`Select ${name}`).closest('tr') as HTMLTableRowElement;
      const cells = within(row).getAllByRole('cell');
      expect(cells).toHaveLength(12);
      expect(cells.map((cell) => cell.getAttribute('data-label')).slice(6, 11)).toEqual([
        'Uploaded by',
        'Uploaded',
        'Downloads',
        'Copies',
        'Last downloaded',
      ]);
      return cells.slice(6, 11).map((cell) => cell.textContent);
    };
    // Worded as the details of an object word the same facts.
    expect(facts('read.txt')).toEqual([
      'user/alice',
      new Date('2026-10-02T08:00:00Z').toLocaleString(),
      '1234',
      '2',
      new Date('2026-10-05T10:00:00Z').toLocaleString(),
    ]);
    expect(facts('old.txt')).toEqual(['not recorded', new Date(CREATED).toLocaleString(), '0', '0', 'never']);
    expect(facts('secret.txt')).toEqual(['', '', '', '', '']);
    // A folder has none of it: its cells are there, and empty.
    const folder = within(table).getByRole('link', { name: 'dir/' }).closest('tr') as HTMLTableRowElement;
    const folderCells = within(folder).getAllByRole('cell');
    expect(folderCells).toHaveLength(12);
    expect(folderCells.slice(6, 11).map((cell) => cell.textContent)).toEqual(['', '', '', '', '']);
    expect(folderCells[11]?.getAttribute('data-label')).toBe('Actions');
    // The counts are figures in a column of figures.
    const downloads = within(table).getByRole('columnheader', { name: 'Downloads' });
    expect(downloads.className).toContain('grid-number');
    expect(within(table).getByRole('columnheader', { name: 'Copies' }).className).toContain('grid-number');
    expect(within(table).getByRole('columnheader', { name: 'Uploaded by' }).className).not.toContain('grid-number');

    // All of it came with the one listing: no question an object. The page's
    // other questions are of the bucket - its details, its usage and its
    // sub-buckets (PLAN AO.1) - and of the deployment - whether files can be
    // sent by email (PLAN AT.12) - and of no object; and how many objects
    // and sub-buckets the rows and the level hold (PLAN BC.3).
    const ofObjects = api.calls.filter(
      (call) =>
        call.path !== '/buckets' &&
        call.path !== '/buckets/photos/usage' &&
        call.path !== '/buckets/photos/subbucket-pages' &&
        call.path !== '/buckets/photos/counts' &&
        call.path !== '/email-shares/availability',
    );
    expect(ofObjects).toHaveLength(1);
    expect(ofObjects[0]?.query.get('access')).toBe('true');
    expect(api.callsTo('GET', '/buckets/photos/object/access')).toHaveLength(0);
  });

  it('shows none of those columns when the listing does not carry them', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': () =>
        json(200, { objects: [object('a.txt')], common_prefixes: ['dir/'], truncated: false, access_included: false }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    const table = (await screen.findByRole('table')) as HTMLTableElement;
    const headings = within(table)
      .getAllByRole('columnheader')
      .map((th) => th.textContent);
    expect(headings).toEqual(['Select', 'Name', 'Size', 'Last modified', 'Objects', 'Sub-buckets', 'Actions']);
    for (const heading of ['Uploaded by', 'Uploaded', 'Downloads', 'Copies', 'Last downloaded']) {
      expect(headings).not.toContain(heading);
      expect(table.querySelector(`[data-label="${heading}"]`)).toBeNull();
    }
    // No empty columns either: a row has the cells it always had. The foot
    // is the total of the level (PLAN BC.3).
    for (const row of within(table).getAllByRole('row').slice(1, -1)) {
      expect(within(row).getAllByRole('cell')).toHaveLength(7);
    }
    expect(table.className).not.toContain('grid-wide');
    // It was asked for all the same: the API said no, and that is no failure.
    expect(api.calls[0]?.query.get('access')).toBe('true');
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('gives every button a hint, and the buttons of a row their name as one', async () => {
    fakeApi({
      'GET /buckets/photos/objects': () =>
        json(200, { objects: [object('a.txt')], common_prefixes: ['dir/'], truncated: false, access_included: false }),
      'GET /buckets/photos/object/metadata': () => json(200, metadataOf('a.txt')),
      'GET /buckets/photos/object/access': () => json(200, access()),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByLabelText('Select a.txt');

    for (const control of [...screen.getAllByRole('button'), ...screen.getAllByRole('link')]) {
      if (control.className.includes('btn')) {
        expect(control.getAttribute('title'), control.textContent).toBeTruthy();
      }
    }
    // In a row the icon is the button: its name is still there to be read
    // out, in the element the stylesheet folds away.
    const details = screen.getByRole('button', { name: 'Details of a.txt' });
    expect(details.getAttribute('title')).toBe('Show details');
    expect(details.querySelector('.btn-text')?.textContent).toBe('Details');
    expect(details.querySelector('i.bi')).not.toBeNull();
    // The name of an object is a button too, with the same hint and a mark
    // beside it; a folder keeps its link.
    const name = nameButton(rowOf('a.txt'), 'a.txt');
    expect(name.getAttribute('title')).toBe('Show details');
    expect(name.querySelector('i.bi')).not.toBeNull();
    expect(screen.getByRole('link', { name: 'dir/' }).getAttribute('title')).toBe('Open this folder');
    const remove = screen.getByRole('button', { name: 'Delete' });
    expect(remove.getAttribute('title')).toContain('Delete a.txt?');
    expect(remove.querySelector('.btn-text')?.textContent).toBe('Delete');

    // Opened, the row has buttons of its own: they have hints as well.
    fireEvent.click(name);
    const region = screen.getByRole('region', { name: 'Details of a.txt' });
    const close = await within(region).findByRole('button', { name: 'Close details' });
    expect(close.getAttribute('title')).toBe('Close the details');
    expect(close.querySelector('.btn-text')?.textContent).toBe('Close details');
    for (const control of [...screen.getAllByRole('button'), ...screen.getAllByRole('link')]) {
      if (control.className.includes('btn')) {
        expect(control.getAttribute('title'), control.textContent).toBeTruthy();
      }
    }
    // Nothing of the details is styled in the page itself: the policy of the server forbids it.
    expect(region.closest('tr')?.querySelector('[style]')).toBeNull();
  });

  it('keeps the objects in a table, whatever the width of the screen', async () => {
    fakeApi({
      'GET /buckets/photos/objects': () => json(200, { objects: [object('a.txt')], common_prefixes: [], truncated: false, access_included: false }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    const table = (await screen.findByRole('table')) as HTMLTableElement;
    // The class that keeps it from being turned into cards on a phone.
    expect(table.className).toContain('grid-keep');
    expect(within(table).getAllByRole('columnheader').map((th) => th.textContent)).toEqual([
      'Select',
      'Name',
      'Size',
      'Last modified',
      'Objects',
      'Sub-buckets',
      'Actions',
    ]);
  });

  it('uploads a file under the current prefix and lists again', async () => {
    let objects: ReturnType<typeof object>[] = [];
    const api = fakeApi({
      'GET /buckets/photos/objects': () => json(200, { objects, common_prefixes: [], truncated: false, access_included: false }),
      'PUT /buckets/photos/object': (call) => {
        objects = [object(call.query.get('key') ?? '', call.body.length)];
        return json(200, {
          bucket: 'photos',
          key: call.query.get('key'),
          size: call.body.length,
          etag: '"e"',
          last_modified: CREATED,
          content_type: 'text/plain',
          encryption: 'SSE-S3',
        });
      },
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="notes/" />);
    await screen.findByText('There is nothing here.');

    const file = new NodeFile(['hello'], 'hello.txt', { type: 'text/plain' });
    fireEvent.change(screen.getByLabelText('File'), { target: { files: [file] } });
    expect((screen.getByLabelText('Object key') as HTMLInputElement).value).toBe('notes/hello.txt');
    // jsdom does not count a file set by a test as a value of a required
    // field, so submit the form itself rather than click its button.
    fireEvent.submit(screen.getByRole('button', { name: 'Upload' }).closest('form') as HTMLFormElement);

    expect(await screen.findByText('hello.txt')).toBeDefined();
    const [put] = api.callsTo('PUT', '/buckets/photos/object');
    expect(put?.query.get('key')).toBe('notes/hello.txt');
    expect(put?.headers.get('Content-Type')).toBe('text/plain');
    expect(put?.body).toBe('hello');
    await waitFor(() => {
      expect((screen.getByLabelText('Object key') as HTMLInputElement).value).toBe('');
    });
  });

  it('says before sending which files are larger than the upload limit of the session, and sends only the others (PLAN AM.7)', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': () => json(200, { objects: [], common_prefixes: [], truncated: false, access_included: false }),
      'PUT /buckets/photos/object': (call) =>
        json(200, {
          bucket: 'photos',
          key: call.query.get('key'),
          size: call.body.length,
          etag: '"e"',
          last_modified: CREATED,
          content_type: 'text/plain',
          encryption: 'SSE-S3',
        }),
      // Read again when a file is over the limit: still 4 bytes.
      'GET /session': () => json(200, { kind: 'user', via: 'session', user: 'alice', max_upload_bytes: 4 }),
    });
    // The session's limit: 4 bytes.
    render(
      <UploadsProvider maxUploadBytes={4}>
        <DeletionsProvider>
          <ObjectsScreen bucket="photos" prefix="" />
        </DeletionsProvider>
      </UploadsProvider>,
    );
    await screen.findByText('There is nothing here.');
    const form = screen.getByRole('button', { name: 'Upload' }).closest('form') as HTMLFormElement;

    // One file, over the limit: said, and not sent.
    const large = new NodeFile(['hello'], 'hello.txt', { type: 'text/plain' });
    fireEvent.change(screen.getByLabelText('File'), { target: { files: [large] } });
    expect(
      screen.getByText(/hello\.txt \(5 bytes\) is larger than your upload limit of 4 bytes: it will not be sent\./),
    ).toBeDefined();
    fireEvent.submit(form);
    expect(api.callsTo('PUT', '/buckets/photos/object')).toHaveLength(0);

    // Two files, one over: the other is sent.
    const small = new NodeFile(['hi'], 'hi.txt', { type: 'text/plain' });
    fireEvent.change(screen.getByLabelText('File'), { target: { files: [large, small] } });
    expect(screen.getByText(/The other files are sent as usual\./)).toBeDefined();
    fireEvent.submit(form);
    await waitFor(() => {
      expect(api.callsTo('PUT', '/buckets/photos/object')).toHaveLength(1);
    });
    expect(api.callsTo('PUT', '/buckets/photos/object')[0]?.query.get('key')).toBe('hi.txt');
    expect(api.callsTo('GET', '/session').length).toBeGreaterThan(0);

    // Once the batch is over the form is emptied; what was held back is still said.
    await waitFor(() => {
      expect((screen.getByLabelText('Object key') as HTMLInputElement).value).toBe('');
    });
    expect(screen.queryByText(/will not be sent/)).toBeNull();
    expect(
      screen.getByText('Not sent: hello.txt. Your upload limit is 4 bytes: ask an administrator for a larger one.'),
    ).toBeDefined();
    // A new choice takes it away.
    fireEvent.change(screen.getByLabelText('File'), { target: { files: [small] } });
    expect(screen.queryByText(/^Not sent:/)).toBeNull();
  });

  it('reads the session again when a file is over its limit, and sends it when the limit was raised since (PLAN AM.7)', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': () => json(200, { objects: [], common_prefixes: [], truncated: false, access_included: false }),
      'GET /session': () => json(200, { kind: 'user', via: 'session', user: 'alice', max_upload_bytes: 1024 }),
      'PUT /buckets/photos/object': (call) =>
        json(200, {
          bucket: 'photos',
          key: call.query.get('key'),
          size: call.body.length,
          etag: '"e"',
          last_modified: CREATED,
          content_type: 'text/plain',
          encryption: 'SSE-S3',
        }),
    });
    render(
      <UploadsProvider maxUploadBytes={4}>
        <DeletionsProvider>
          <ObjectsScreen bucket="photos" prefix="" />
        </DeletionsProvider>
      </UploadsProvider>,
    );
    await screen.findByText('There is nothing here.');
    const large = new NodeFile(['hello'], 'hello.txt', { type: 'text/plain' });
    fireEvent.change(screen.getByLabelText('File'), { target: { files: [large] } });
    await waitFor(() => {
      expect(screen.queryByText(/is larger than your upload limit/)).toBeNull();
    });
    fireEvent.submit(screen.getByRole('button', { name: 'Upload' }).closest('form') as HTMLFormElement);
    await waitFor(() => {
      expect(api.callsTo('PUT', '/buckets/photos/object')).toHaveLength(1);
    });
  });

  it('expects no file over 5 GiB in one upload, whatever the limit, and says nothing of files below it', async () => {
    fakeApi({
      'GET /buckets/photos/objects': () => json(200, { objects: [], common_prefixes: [], truncated: false, access_included: false }),
    });
    render(
      <UploadsProvider maxUploadBytes={5 * 1024 ** 4}>
        <DeletionsProvider>
          <ObjectsScreen bucket="photos" prefix="" />
        </DeletionsProvider>
      </UploadsProvider>,
    );
    await screen.findByText('There is nothing here.');
    const huge = new NodeFile(['x'], 'huge.iso', { type: 'application/octet-stream' });
    Object.defineProperty(huge, 'size', { value: 6 * 1024 ** 3 });
    fireEvent.change(screen.getByLabelText('File'), { target: { files: [huge] } });
    // Not the user's limit: the 5 GiB of one upload, which an S3 client goes beyond in parts.
    const said = screen.getByText(/huge\.iso \(6 GiB\) is larger than 5 GiB, the most one upload through the console can be/);
    expect(said.textContent).toContain('Upload larger objects with an S3 client');
    expect(said.textContent).not.toContain('administrator');

    const small = new NodeFile(['hi'], 'hi.txt', { type: 'text/plain' });
    fireEvent.change(screen.getByLabelText('File'), { target: { files: [small] } });
    expect(screen.queryByText(/will not be sent/)).toBeNull();
  });

  it('shows the problem of the API when a listing is refused', async () => {
    fakeApi({
      'GET /buckets/photos/objects': () => problem(404, 'No such bucket', 'There is no bucket photos.', 'req-7'),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toContain('No such bucket');
    expect(alert.textContent).toContain('req-7');
  });
});

describe('searching the objects of a bucket (PLAN AH.4)', () => {
  const listing = () =>
    json(200, { objects: [object('2026/readme.txt')], common_prefixes: ['2026/january/'], truncated: false, access_included: false });
  const searchOf = (field: HTMLElement, query: string) => {
    fireEvent.change(field, { target: { value: query } });
    fireEvent.click(screen.getByRole('button', { name: 'Search' }));
  };

  it('searches the folder shown, by wildcard, and shows what was found in the table, by its names below the folder', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': listing,
      'GET /search': () =>
        json(200, {
          results: [
            { kind: 'object', bucket: 'photos', key: '2026/january/beach.jpg', size: 2048, etag: '"e"', last_modified: CREATED },
            { kind: 'object', bucket: 'photos', key: '2026/cover.jpg', size: 10, etag: '"e"', last_modified: CREATED },
          ],
          match: 'wildcard',
          examined: 40,
          complete: true,
        }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="2026/" passwordSession />);
    await screen.findByText('readme.txt');
    expect(screen.getByRole('button', { name: 'Delete all' })).toBeDefined();

    searchOf(screen.getByLabelText('Search objects under 2026/'), ' *.jpg ');
    expect(await screen.findByText('january/beach.jpg')).toBeDefined();
    expect(screen.getByText('cover.jpg')).toBeDefined();
    // The folder is not listed with them, and neither is what was found before.
    expect(screen.queryByText('readme.txt')).toBeNull();
    expect(screen.queryByRole('link', { name: 'january/' })).toBeNull();
    expect(screen.getByRole('status').textContent).toBe('2 found on this page. Examined 40 keys, reading the search as a wildcard.');

    const call = api.callsTo('GET', '/search')[0];
    expect(call?.query.get('q')).toBe('*.jpg');
    expect(call?.query.get('bucket')).toBe('photos');
    expect(call?.query.get('prefix')).toBe('2026/');
    expect(call?.query.has('continuation')).toBe(false);

    // What was found is chosen and deleted as a page of the folder is, but
    // everything under the folder is no choice made from a search.
    expect(screen.queryByRole('button', { name: 'Delete all' })).toBeNull();
    fireEvent.click(screen.getByRole('checkbox', { name: 'Select all on this page' }));
    expect(screen.getByText('2 selected')).toBeDefined();

    // Clear shows the folder again.
    fireEvent.click(screen.getByRole('button', { name: 'Clear search' }));
    expect(await screen.findByText('readme.txt')).toBeDefined();
    expect((screen.getByLabelText('Search objects under 2026/') as HTMLInputElement).value).toBe('');
  });

  it('searches on, a page at a time, until the search is complete', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': listing,
      'GET /search': (call) =>
        call.query.get('continuation') === 'more'
          ? json(200, {
              results: [{ kind: 'object', bucket: 'photos', key: 'z/late.log', size: 1, etag: '"e"', last_modified: CREATED }],
              match: 'regex',
              examined: 10,
              complete: true,
            })
          : json(200, { results: [], match: 'regex', examined: 50000, complete: false, next_continuation: 'more' }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByText('2026/readme.txt');

    searchOf(screen.getByLabelText('Search objects in photos'), 'rx:\\.log$');
    expect(await screen.findByText('Nothing found on this page; Next page searches on. Examined 50,000 keys, reading the search as a regular expression.')).toBeDefined();
    expect(screen.queryByText('There is nothing here.')).toBeNull();
    expect(api.callsTo('GET', '/search')[0]?.query.has('prefix')).toBe(false);

    fireEvent.click(within(bottomPager()).getByRole('button', { name: 'Next page' }));
    expect(await screen.findByText('z/late.log')).toBeDefined();
    expect(api.callsTo('GET', '/search').at(-1)?.query.get('continuation')).toBe('more');
    expect((within(bottomPager()).getByRole('button', { name: 'Next page' }) as HTMLButtonElement).disabled).toBe(true);
  });

  it('pages a search above and below, goes to the pages reached, and to the last once it is known (PLAN BE)', async () => {
    // Four pages of one key each: c1, c2, c3, then the last, c4.
    const api = fakeApi({
      'GET /buckets/photos/objects': listing,
      'GET /search': (call) => {
        const at = Number((call.query.get('continuation') ?? 'c0').slice(1)) + 1;
        return json(200, {
          results: [{ kind: 'object', bucket: 'photos', key: `found-${String(at)}.log`, size: 1, etag: '"e"', last_modified: CREATED }],
          match: 'regex',
          examined: 10,
          complete: at === 4,
          next_continuation: at === 4 ? undefined : `c${String(at)}`,
        });
      },
    });
    const searches = () => api.callsTo('GET', '/search').map((call) => call.query.get('continuation'));
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByText('2026/readme.txt');
    searchOf(screen.getByLabelText('Search objects in photos'), 'rx:\\.log$');
    expect(await screen.findByText('found-1.log')).toBeDefined();
    expect(pagerSays(topPager())).toBe('Page 1');
    // The end is not known: no last page, and no page typed past the next.
    expect(pagerButton('Last page').disabled).toBe(true);
    typePage('3');
    expect(within(bottomPager()).getByRole('alert').textContent).toBe(
      'Page 3 is not reached yet: pages 1 to 2 can be gone to; each Next page reads one more.',
    );
    expect(searches()).toEqual([null]);

    // The next page, typed, is searched on to.
    typePage('2', topPager());
    expect(await screen.findByText('found-2.log')).toBeDefined();
    expect(pagerSays()).toBe('Page 2');
    fireEvent.click(pagerButton('Next page', topPager()));
    expect(await screen.findByText('found-3.log')).toBeDefined();
    fireEvent.click(pagerButton('Next page'));
    expect(await screen.findByText('found-4.log')).toBeDefined();
    // The last page is known now: four.
    expect(pagerSays()).toBe('Page 4 of 4');
    expect(pagerSays(topPager())).toBe('Page 4 of 4');
    expect(pagerButton('Last page').disabled).toBe(true);

    // A page reached is gone to by its token.
    typePage('2');
    expect(await screen.findByText('found-2.log')).toBeDefined();
    expect(searches().at(-1)).toBe('c1');
    expect(pagerSays()).toBe('Page 2 of 4');
    typePage('5');
    expect(within(bottomPager()).getByRole('alert').textContent).toBe('There are only 4 pages.');
    fireEvent.click(pagerButton('Last page', topPager()));
    expect(await screen.findByText('found-4.log')).toBeDefined();
    expect(searches().at(-1)).toBe('c3');

    // Another search has pages of its own.
    searchOf(screen.getByLabelText('Search objects in photos'), 'rx:found');
    await waitFor(() => {
      expect(pagerSays()).toBe('Page 1');
    });
  });

  it('counts the pages of the search asked for, never those of the search before it (PLAN BE.2)', async () => {
    // "one" finds one page; "many" pages on with tokens.
    fakeApi({
      'GET /buckets/photos/objects': listing,
      'GET /search': (call) =>
        call.query.get('q') === 'one'
          ? json(200, { results: [{ kind: 'object', bucket: 'photos', key: 'one.log', size: 1, etag: '"e"', last_modified: CREATED }], match: 'substring', examined: 1, complete: true })
          : json(200, {
              results: [{ kind: 'object', bucket: 'photos', key: `many-${call.query.get('continuation') ?? 'first'}.log`, size: 1, etag: '"e"', last_modified: CREATED }],
              match: 'substring',
              examined: 10,
              complete: false,
              next_continuation: `${call.query.get('continuation') ?? ''}n`,
            }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByText('2026/readme.txt');
    searchOf(screen.getByLabelText('Search objects in photos'), 'one');
    expect(await screen.findByText('one.log')).toBeDefined();
    expect(pagerSays()).toBe('Page 1 of 1');

    fireEvent.click(screen.getByRole('button', { name: 'Clear search' }));
    await screen.findByText('2026/readme.txt');
    searchOf(screen.getByLabelText('Search objects in photos'), 'many');
    expect(await screen.findByText('many-first.log')).toBeDefined();
    // Not "Page 1 of 1" from the search before: the end is not known, and the next page follows.
    expect(pagerSays()).toBe('Page 1');
    expect(pagerSays(topPager())).toBe('Page 1');
    expect(pagerButton('Next page').disabled).toBe(false);
    expect(pagerButton('Last page').disabled).toBe(true);
  });

  it('turns to the next page of a search once however often Next is pressed while it is read (PLAN BE.2)', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': listing,
      'GET /search': (call) => {
        const at = Number((call.query.get('continuation') ?? 'c0').slice(1)) + 1;
        return json(200, {
          results: [{ kind: 'object', bucket: 'photos', key: `found-${String(at)}.log`, size: 1, etag: '"e"', last_modified: CREATED }],
          match: 'substring',
          examined: 10,
          complete: at === 4,
          next_continuation: at === 4 ? undefined : `c${String(at)}`,
        });
      },
    });
    const searches = () => api.callsTo('GET', '/search').map((call) => call.query.get('continuation'));
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByText('2026/readme.txt');
    searchOf(screen.getByLabelText('Search objects in photos'), 'found');
    expect(await screen.findByText('found-1.log')).toBeDefined();

    // Pressed twice before page 2 is in: the second waits, and nothing of page 1 is shown under "Page 2".
    fireEvent.click(pagerButton('Next page'));
    expect(pagerButton('Next page').disabled).toBe(true);
    expect(screen.queryByText('found-1.log')).toBeNull();
    // (The pager above waits for the list; the one below stays, waiting too.)
    fireEvent.click(pagerButton('Next page'));
    expect(await screen.findByText('found-2.log')).toBeDefined();
    expect(pagerSays()).toBe('Page 2');
    fireEvent.click(pagerButton('Next page'));
    expect(await screen.findByText('found-3.log')).toBeDefined();
    expect(pagerSays()).toBe('Page 3');
    // Each page read once, by the token of the page before it.
    expect(searches()).toEqual([null, 'c1', 'c2']);
    fireEvent.click(pagerButton('Previous page'));
    expect(await screen.findByText('found-2.log')).toBeDefined();
    expect(searches().at(-1)).toBe('c1');
  });

  it('deletes what was found, by its whole key, and searches again once it is gone', async () => {
    let keys = ['2026/january/beach.jpg', '2026/cover.jpg', '2026/notes.txt'];
    const server = serverDeletions('photos', (call) => {
      keys = keys.filter((k) => k !== call.query.get('key'));
      return noContent();
    });
    const api = fakeApi({
      'GET /buckets/photos/objects': listing,
      'GET /search': () =>
        json(200, {
          results: keys
            .filter((k) => k.endsWith('.jpg'))
            .map((key) => ({ kind: 'object', bucket: 'photos', key, size: 1, etag: '"e"', last_modified: CREATED })),
          match: 'wildcard',
          examined: keys.length,
          complete: true,
        }),
      ...server.routes,
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="2026/" />);
    await screen.findByText('readme.txt');

    searchOf(screen.getByLabelText('Search objects under 2026/'), '*.jpg');
    await screen.findByText('january/beach.jpg');
    fireEvent.click(screen.getByRole('checkbox', { name: 'Select all on this page' }));
    fireEvent.click(screen.getByRole('button', { name: 'Delete selected' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete selected' }));

    await waitFor(() => {
      expect(server.tried).toEqual(['2026/january/beach.jpg', '2026/cover.jpg']);
    });
    expect(await screen.findByText('Nothing found. Examined 1 key, reading the search as a wildcard.')).toBeDefined();
    expect(api.callsTo('GET', '/search').length).toBeGreaterThan(1);
    // The folder is not what is shown meanwhile.
    expect(screen.queryByText('readme.txt')).toBeNull();
  });

  it('asks once more when its own previous search still held its place', async () => {
    let asked = 0;
    fakeApi({
      'GET /buckets/photos/objects': listing,
      'GET /search': () => {
        asked += 1;
        return asked === 1
          ? new Response(JSON.stringify({ type: 'about:blank', title: 'Too many requests', status: 429, code: 'TooManyRequests' }), {
              status: 429,
              headers: { 'Content-Type': 'application/problem+json', 'Retry-After': '0' },
            })
          : json(200, {
              results: [{ kind: 'object', bucket: 'photos', key: 'a.log', size: 1, etag: '"e"', last_modified: CREATED }],
              match: 'substring',
              examined: 2,
              complete: true,
            });
      },
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByText('2026/readme.txt');

    searchOf(screen.getByLabelText('Search objects in photos'), 'log');
    expect(await screen.findByText('a.log', {}, { timeout: 4000 })).toBeDefined();
    expect(asked).toBe(2);
  });

  it('says under the field why a search was refused, and shows nothing it found before', async () => {
    fakeApi({
      'GET /buckets/photos/objects': listing,
      'GET /search': () => problem(400, 'Invalid request', 'regular expression: error parsing regexp: missing closing )'),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByText('2026/readme.txt');

    searchOf(screen.getByLabelText('Search objects in photos'), 'rx:(unclosed');
    expect(await screen.findByText(/missing closing \)/)).toBeDefined();
    expect(screen.queryByText('2026/readme.txt')).toBeNull();
    expect(screen.queryByText(/The list could not be read again/)).toBeNull();
  });
});

describe('the sub-buckets of a level in the object browser (PLAN AO.1)', () => {
  /** A listing of one level of the bucket "photos". */
  const listingOf = (objects: ReturnType<typeof object>[], commonPrefixes: string[] = [], more: Record<string, unknown> = {}) =>
    json(200, { objects, common_prefixes: commonPrefixes, truncated: false, access_included: false, ...more });
  /** A sub-bucket as a page of them has it. */
  const sub = (path: string) => ({ name: path.split('/').at(-1) ?? path, path, created_at: CREATED });

  it('reads this bucket again by Refresh beside its name, each part once, nothing of another bucket (PLAN BI.1)', async () => {
    let objectsRead = 0;
    const api = fakeApi({
      'GET /buckets': () => json(200, [{ name: 'photos', created_at: CREATED }, { name: 'other', created_at: CREATED }]),
      'GET /buckets/photos/usage': () => json(200, { object_count: 1, total_size: 10, complete: true }),
      'GET /buckets/photos/objects': () => {
        objectsRead += 1;
        return listingOf([object(objectsRead === 1 ? 'old.txt' : 'new.txt')], ['videos/']);
      },
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [sub('videos')] }),
      'POST /buckets/photos/counts': () => json(200, { counts: [] }),
      'GET /buckets/photos/transformation-rules': () => json(200, { rules: [] }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    expect(await screen.findByText('old.txt')).toBeDefined();
    // The transformations, unfolded, are read again with the rest.
    fireEvent.click(screen.getByTitle('Show the name transformations of this bucket'));
    await waitFor(() => {
      expect(api.callsTo('GET', '/buckets/photos/transformation-rules')).toHaveLength(1);
    });
    await waitFor(() => {
      expect(api.callsTo('POST', '/buckets/photos/counts').length).toBeGreaterThan(0);
    });
    await new Promise((resolve) => setTimeout(resolve, 30));
    const before = api.calls.length;

    const refresh = screen.getByRole('button', { name: 'Refresh photos' });
    expect(refresh.closest('.bucket-heading')?.querySelector('h1')?.textContent).toBe('photos');
    fireEvent.click(refresh);
    expect(refresh.getAttribute('aria-busy')).toBe('true');
    expect((refresh as HTMLButtonElement).disabled).toBe(true);
    expect(await screen.findByText('new.txt')).toBeDefined();
    await waitFor(() => {
      expect((refresh as HTMLButtonElement).disabled).toBe(false);
    });
    expect(refresh.getAttribute('aria-busy')).toBe('false');
    await new Promise((resolve) => setTimeout(resolve, 30));

    const asked = api.calls.slice(before).map((call) => `${call.method} ${call.path}`);
    const once = (what: string) => asked.filter((one) => one === what).length;
    expect(once('GET /buckets')).toBe(1);
    expect(once('GET /buckets/photos/usage')).toBe(1);
    expect(once('GET /buckets/photos/objects')).toBe(1);
    expect(once('GET /buckets/photos/subbucket-pages')).toBe(1);
    expect(once('GET /buckets/photos/transformation-rules')).toBe(1);
    expect(once('POST /buckets/photos/counts')).toBeGreaterThan(0);
    // Nothing of another bucket, and nothing but these.
    expect(asked.every((one) => one === 'GET /buckets' || one.includes(' /buckets/photos/'))).toBe(true);
    expect(asked.some((one) => one.includes('/other'))).toBe(false);
  });

  it('ends its reading for a bucket the list does not name, and says a count again that failed (PLAN BI.1)', async () => {
    let counted = 0;
    fakeApi({
      'GET /buckets': () => json(200, [{ name: 'other', created_at: CREATED }]),
      'GET /buckets/photos/usage': () => {
        counted += 1;
        return counted === 1 ? json(200, { object_count: 4321, total_size: 10, complete: true, exact: true }) : problem(500, 'Internal error', 'The count failed.');
      },
      'GET /buckets/photos/objects': () => listingOf([object('a.txt')]),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [] }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    expect(await screen.findByText('a.txt')).toBeDefined();
    await screen.findByText(/4,321 objects/);
    const refresh = screen.getByRole('button', { name: 'Refresh photos' });
    fireEvent.click(refresh);
    expect((refresh as HTMLButtonElement).disabled).toBe(true);
    // The bucket is not in the list before nor after: the button is free again all the same.
    await waitFor(() => {
      expect((refresh as HTMLButtonElement).disabled).toBe(false);
    });
    expect(refresh.getAttribute('aria-busy')).toBe('false');
    expect(screen.getByText(/4,321 objects .*from before: could not count again/)).toBeDefined();
    fireEvent.click(screen.getByTitle('Show the details of this bucket'));
    const region = screen.getByRole('region', { name: 'Bucket details' });
    expect(within(region).getByRole('alert').textContent).toMatch(/Could not count again: .*The count failed\..*from before/);
  });

  it('reads the transformations again on Refresh only while they are shown, else once they are unfolded (PLAN BI.1)', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': () => listingOf([object('a.txt')]),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [] }),
      'GET /buckets/photos/transformation-rules': () => json(200, { rules: [] }),
    });
    const rules = () => api.callsTo('GET', '/buckets/photos/transformation-rules').length;
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    expect(await screen.findByText('a.txt')).toBeDefined();
    const toggle = () => screen.getByRole('button', { name: 'Transformations' });
    fireEvent.click(toggle());
    await waitFor(() => {
      expect(rules()).toBe(1);
    });
    fireEvent.click(toggle());
    const refresh = screen.getByRole('button', { name: 'Refresh photos' });
    fireEvent.click(refresh);
    await waitFor(() => {
      expect((refresh as HTMLButtonElement).disabled).toBe(false);
    });
    await new Promise((resolve) => setTimeout(resolve, 30));
    expect(rules()).toBe(1);
    fireEvent.click(toggle());
    await waitFor(() => {
      expect(rules()).toBe(2);
    });
    await new Promise((resolve) => setTimeout(resolve, 30));
    expect(rules()).toBe(2);
  });

  it('says a part that could not be read again where it says it, and can be pressed again (PLAN BI.1)', async () => {
    let fail = false;
    fakeApi({
      'GET /buckets/photos/objects': () => (fail ? problem(500, 'Internal error', 'The objects could not be listed.') : listingOf([object('a.txt')])),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [] }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    expect(await screen.findByText('a.txt')).toBeDefined();
    fail = true;
    const refresh = screen.getByRole('button', { name: 'Refresh photos' });
    fireEvent.click(refresh);
    expect(await screen.findByText(/The objects could not be listed\./)).toBeDefined();
    await waitFor(() => {
      expect((refresh as HTMLButtonElement).disabled).toBe(false);
    });
  });

  it('lists an empty sub-bucket at the top of the bucket, marked as one, and calls nothing empty', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': () => listingOf([]),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [sub('videos')] }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    const link = await screen.findByRole('link', { name: 'videos/' });
    expect(link.getAttribute('href')).toBe('#/buckets/photos?prefix=videos%2F');
    expect(link.querySelector('.bi-folder-symlink')).not.toBeNull();
    const row = link.closest('tr') as HTMLTableRowElement;
    expect(within(row).getByText('sub-bucket')).toBeDefined();
    expect(screen.queryByText('There is nothing here.')).toBeNull();

    // The first level: asked without a parent, a page of 1000 (PLAN AZ.1).
    const [call] = api.callsTo('GET', '/buckets/photos/subbucket-pages');
    expect(call?.query.has('parent')).toBe(false);
    expect(call?.query.get('limit')).toBe('1000');
    expect(call?.query.has('prefix')).toBe(false);
  });

  it('lists an empty sub-bucket inside a sub-bucket under its prefix', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': () => listingOf([object('videos/intro.mp4')]),
      'GET /buckets/photos/subbucket-pages': (call) =>
        call.query.get('parent') === 'videos' ? json(200, { items: [sub('videos/2026')] }) : json(200, { items: [sub('videos')] }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="videos/" />);

    const link = await screen.findByRole('link', { name: '2026/' });
    expect(link.getAttribute('href')).toBe('#/buckets/photos?prefix=videos%2F2026%2F');
    expect(screen.getByText('intro.mp4')).toBeDefined();
    expect(api.callsTo('GET', '/buckets/photos/subbucket-pages').map((c) => c.query.get('parent'))).toEqual(['videos']);
  });

  it('asks nothing of a prefix no sub-bucket can be, and says nothing of a folder that is no sub-bucket', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': () => listingOf([]),
      'GET /buckets/photos/subbucket-pages': () => refusal(404, 'NoSuchSubBucket', 'No such sub-bucket'),
    });
    const { unmount } = renderObjects(<ObjectsScreen bucket="photos" prefix="Holiday Snaps/" />);
    await screen.findByText('There is nothing here.');
    expect(api.callsTo('GET', '/buckets/photos/subbucket-pages')).toHaveLength(0);
    unmount();

    renderObjects(<ObjectsScreen bucket="photos" prefix="2026/january/" />);
    await waitFor(() => {
      expect(api.callsTo('GET', '/buckets/photos/subbucket-pages')).toHaveLength(1);
    });
    expect(await screen.findByText('There is nothing here.')).toBeDefined();
    expect(screen.queryByText(/sub-buckets here/)).toBeNull();
  });

  it('lists a sub-bucket that is also a folder of the listing once, as a sub-bucket', async () => {
    fakeApi({
      'GET /buckets/photos/objects': () => listingOf([object('a.txt')], ['other/', 'videos/']),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [sub('empty'), sub('videos')] }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    const videos = await screen.findAllByRole('link', { name: 'videos/' });
    expect(videos).toHaveLength(1);
    expect(videos[0]?.querySelector('.bi-folder-symlink')).not.toBeNull();
    expect(screen.getByRole('link', { name: 'empty/' }).querySelector('.bi-folder-symlink')).not.toBeNull();
    // A folder that is no sub-bucket stays a folder, below the sub-buckets.
    const other = screen.getByRole('link', { name: 'other/' });
    expect(other.querySelector('.bi-folder')).not.toBeNull();
    const table = within(screen.getByRole('table'));
    const folderNames = table.getAllByRole('link').flatMap((link) => (link.textContent?.endsWith('/') === true ? [link.textContent] : []));
    expect(folderNames).toEqual(['empty/', 'videos/', 'other/']);
    expect(screen.getAllByText('sub-bucket')).toHaveLength(2);
  });

  it('walks into a sub-bucket when it is opened, as into a folder', async () => {
    const api = signedIn({
      'GET /buckets/photos/objects': (call) =>
        call.query.get('prefix') === 'videos/' ? listingOf([object('videos/inside.mp4')]) : listingOf([]),
      'GET /buckets/photos/subbucket-pages': (call) =>
        call.query.get('parent') === 'videos' ? json(200, { items: [] }) : json(200, { items: [sub('videos')] }),
    });
    window.location.hash = '#/buckets/photos';
    render(<App />);

    const link = await screen.findByRole('link', { name: 'videos/' });
    window.location.hash = link.getAttribute('href') ?? '';

    expect(await screen.findByText('inside.mp4')).toBeDefined();
    expect(api.callsTo('GET', '/buckets/photos/objects').at(-1)?.query.get('prefix')).toBe('videos/');
    expect(api.callsTo('GET', '/buckets/photos/subbucket-pages').at(-1)?.query.get('parent')).toBe('videos');
  });

  // A sub-bucket has a tick of its own (PLAN Goal AW); "Select all on this
  // page" ticks it too, with every other row of the page (PLAN BA.1).
  it('ticks the sub-buckets with "Select all" too, and unticks them all again (PLAN BA.1)', async () => {
    fakeApi({
      'GET /buckets/photos/objects': () => listingOf([object('a.txt')]),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [sub('videos')] }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    const row = (await screen.findByRole('link', { name: 'videos/' })).closest('tr') as HTMLTableRowElement;
    const tick = within(row).getByRole('checkbox', { name: 'Select sub-bucket videos' }) as HTMLInputElement;
    expect(within(row).queryByRole('button')).toBeNull();

    fireEvent.click(screen.getByRole('checkbox', { name: 'Select all on this page' }));
    expect(screen.getByText('2 selected')).toBeDefined();
    expect(tick.checked).toBe(true);
    expect((screen.getByLabelText('Select a.txt') as HTMLInputElement).checked).toBe(true);
    fireEvent.click(screen.getByRole('checkbox', { name: 'Select all on this page' }));
    expect(screen.getByText('0 selected')).toBeDefined();
    expect(tick.checked).toBe(false);
  });

  it('lists the objects, and says nothing, when the sub-buckets may not be read (403)', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': () => listingOf([object('a.txt')], ['videos/']),
      'GET /buckets/photos/subbucket-pages': () => problem(403, 'Access denied', 's3:ListSubBuckets is not allowed.'),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    expect(await screen.findByText('a.txt')).toBeDefined();
    await waitFor(() => {
      expect(api.callsTo('GET', '/buckets/photos/subbucket-pages')).toHaveLength(1);
    });
    expect(screen.getByRole('link', { name: 'videos/' }).querySelector('.bi-folder')).not.toBeNull();
    expect(screen.queryByText('sub-bucket')).toBeNull();
    expect(screen.queryByText(/sub-buckets here/)).toBeNull();
    expect(screen.queryByText(/s3:ListSubBuckets is not allowed/)).toBeNull();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('says nothing of a prefix the API calls no sub-bucket name (400)', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': () => listingOf([object('a.txt')], ['b/']),
      'GET /buckets/photos/subbucket-pages': () => refusal(400, 'InvalidArgument', 'Invalid argument'),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    expect(await screen.findByText('a.txt')).toBeDefined();
    await waitFor(() => {
      expect(api.callsTo('GET', '/buckets/photos/subbucket-pages')).toHaveLength(1);
    });
    expect(screen.getByRole('link', { name: 'b/' })).toBeDefined();
    expect(screen.queryByText(/sub-buckets here/)).toBeNull();
  });

  it('says nothing when a node of an older release lists the first level for a nested one', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': () => listingOf([object('videos/intro.mp4')]),
      // No `path`, the parent ignored: what a node before metadata level 12 answers.
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [{ name: 'videos', created_at: CREATED }] }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="videos/" />);

    expect(await screen.findByText('intro.mp4')).toBeDefined();
    await waitFor(() => {
      expect(api.callsTo('GET', '/buckets/photos/subbucket-pages')).toHaveLength(1);
    });
    expect(screen.queryByText('sub-bucket')).toBeNull();
    expect(screen.queryByText(/sub-buckets here/)).toBeNull();
    expect(screen.queryByText(/older release/)).toBeNull();
  });

  it('lists the objects when the sub-buckets cannot be read now, and says why in one line', async () => {
    fakeApi({
      'GET /buckets/photos/objects': () => listingOf([object('a.txt')]),
      'GET /buckets/photos/subbucket-pages': () => problem(503, 'Unavailable', 'The metadata cannot be read now.'),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    expect(await screen.findByText(/^The sub-buckets here could not be read/)).toBeDefined();
    expect(screen.getByText('a.txt')).toBeDefined();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('shows the sub-buckets even when the objects may not be listed', async () => {
    fakeApi({
      'GET /buckets/photos/objects': () => problem(403, 'Access denied'),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [sub('videos')] }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    expect(await screen.findByRole('link', { name: 'videos/' })).toBeDefined();
    expect(screen.getByText(/You may not list the objects of this bucket/)).toBeDefined();
  });

  it('pages the sub-buckets, then the folders, then the objects, and reads no sub-bucket again to turn a page (PLAN BA.2)', async () => {
    window.localStorage.setItem(ROWS_KEY, '50');
    const api = fakeApi({
      'GET /buckets/photos/objects': pagedObjects(100, ['CD03731/', 'CD26980/', 'north/', 'CD29115/', 'CD29399/']),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [sub('east'), sub('north'), sub('west')] }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    /** The names of the rows of the table, in order. */
    const names = () =>
      within(screen.getByRole('table'))
        .getAllByRole('checkbox')
        .map((box) => (box.getAttribute('aria-label') ?? '').replace(/^Select /, ''));
    await screen.findByLabelText('Select sub-bucket west');
    await screen.findByLabelText('Select k00042');
    // Page 1: 3 sub-buckets, 4 folders (north/ is a sub-bucket, listed once as it), 43 objects.
    expect(names().slice(0, 8)).toEqual([
      'sub-bucket east',
      'sub-bucket north',
      'sub-bucket west',
      'folder CD03731',
      'folder CD26980',
      'folder CD29115',
      'folder CD29399',
      'k00000',
    ]);
    expect(names()).toHaveLength(50);
    expect(names().at(-1)).toBe('k00042');
    expect(pagerSays()).toBe('Page 1 of 3');

    fireEvent.click(within(bottomPager()).getByRole('button', { name: 'Next page' }));
    await screen.findByLabelText('Select k00043');
    expect(names()).toHaveLength(50);
    expect(names()[0]).toBe('k00043');
    expect(names().at(-1)).toBe('k00092');
    expect(screen.queryByRole('link', { name: 'north/' })).toBeNull();
    expect(pagerSays()).toBe('Page 2 of 3');

    fireEvent.click(within(bottomPager()).getByRole('button', { name: 'Next page' }));
    await screen.findByLabelText('Select k00093');
    expect(names()).toEqual(['k00093', 'k00094', 'k00095', 'k00096', 'k00097', 'k00098', 'k00099']);
    expect(pagerSays()).toBe('Page 3 of 3');
    expect((within(bottomPager()).getByRole('button', { name: 'Next page' }) as HTMLButtonElement).disabled).toBe(true);

    fireEvent.click(within(bottomPager()).getByRole('button', { name: 'First page' }));
    expect(await screen.findByRole('link', { name: 'north/' })).toBeDefined();
    // Turning the pages reads neither the sub-buckets nor the objects again.
    expect(api.callsTo('GET', '/buckets/photos/subbucket-pages')).toHaveLength(1);
    expect(api.callsTo('GET', '/buckets/photos/objects')).toHaveLength(1);
  });

  it('reads every page of sub-buckets by itself, after the last one read', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': () => listingOf([]),
      'GET /buckets/photos/subbucket-pages': (call) =>
        call.query.get('start_after') === 'alpha'
          ? json(200, { items: [sub('beta')] })
          : json(200, { items: [sub('alpha')], next_start_after: 'alpha' }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    expect(await screen.findByRole('link', { name: 'beta/' })).toBeDefined();
    expect(screen.getByRole('link', { name: 'alpha/' })).toBeDefined();
    expect(screen.queryByRole('button', { name: 'Load more sub-buckets' })).toBeNull();
    const asks = api.callsTo('GET', '/buckets/photos/subbucket-pages');
    expect(asks).toHaveLength(2);
    expect(asks[0]?.query.get('limit')).toBe('1000');
    expect(asks.at(-1)?.query.get('start_after')).toBe('alpha');
  });

  it('lists a sub-bucket of a later page of sub-buckets as one, not as a plain folder (PLAN AZ)', async () => {
    // Albie's inventory: the folder 022562/ is a sub-bucket the first page
    // of sub-buckets does not reach; CD26980/ is a folder no sub-bucket can be.
    fakeApi({
      'GET /buckets/citydeep/objects': () => listingOf([], ['inventory/017292/', 'inventory/022562/', 'inventory/CD26980/']),
      'GET /buckets/citydeep/subbucket-pages': (call) =>
        call.query.get('start_after') === '017292'
          ? json(200, { items: [sub('inventory/022562')] })
          : json(200, { items: [sub('inventory/017292')], next_start_after: '017292' }),
    });
    renderObjects(<ObjectsScreen bucket="citydeep" prefix="inventory/" />);

    expect(await screen.findByRole('checkbox', { name: 'Select sub-bucket 022562' })).toBeDefined();
    expect(screen.getByRole('checkbox', { name: 'Select sub-bucket 017292' })).toBeDefined();
    expect(screen.getAllByRole('link', { name: '022562/' })).toHaveLength(1);
    expect(screen.getByRole('link', { name: '022562/' }).querySelector('.bi-folder-symlink')).not.toBeNull();
    expect(screen.getByRole('link', { name: 'CD26980/' }).querySelector('.bi-folder')).not.toBeNull();
    expect(screen.queryByRole('button', { name: 'Load more sub-buckets' })).toBeNull();
  });

  it('asks for the next page of sub-buckets by itself only while fewer than its bound of pages are read', () => {
    const read = { items: [], more: true, pages: 1, reloading: false, loadingMore: false, moreError: null };
    expect(readsOn(read)).toBe(true);
    expect(readsOn({ ...read, items: undefined })).toBe(false);
    expect(readsOn({ ...read, more: false })).toBe(false);
    expect(readsOn({ ...read, reloading: true })).toBe(false);
    expect(readsOn({ ...read, loadingMore: true })).toBe(false);
    expect(readsOn({ ...read, moreError: new Error('failed') })).toBe(false);
    expect(readsOn({ ...read, pages: BROWSER_SUB_BUCKET_PAGES_READ - 1 })).toBe(true);
    expect(readsOn({ ...read, pages: BROWSER_SUB_BUCKET_PAGES_READ })).toBe(false);
  });

  it('asks for at most its bound of pages by itself, however few names each holds, then offers the next in words', async () => {
    // A caller shown few of many sub-buckets: one name a page, more always following.
    const api = fakeApi({
      'GET /buckets/photos/objects': () => listingOf([]),
      'GET /buckets/photos/subbucket-pages': (call) => {
        const after = call.query.get('start_after');
        const name = `s${String(after === null ? 0 : Number(after.slice(1)) + 1).padStart(2, '0')}`;
        return json(200, { items: [sub(name)], next_start_after: name });
      },
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    // Waited for by its text, which is cheap to look for while ten pages are
    // read one after another; its role is checked once it is there (PLAN BJ.5).
    await screen.findByText('s09/');
    expect(screen.getByRole('link', { name: 's09/' })).toBeDefined();
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(api.callsTo('GET', '/buckets/photos/subbucket-pages')).toHaveLength(BROWSER_SUB_BUCKET_PAGES_READ);
    expect(screen.queryByRole('link', { name: 's10/' })).toBeNull();
    const more = await screen.findByRole('button', { name: 'Load more sub-buckets' });
    expect(more.textContent).toContain('Load more sub-buckets');
    fireEvent.click(more);
    await screen.findByText('s10/');
    expect(screen.getByRole('link', { name: 's10/' })).toBeDefined();
    expect(api.callsTo('GET', '/buckets/photos/subbucket-pages')).toHaveLength(BROWSER_SUB_BUCKET_PAGES_READ + 1);
  });

  it('asks for no page after the earlier first one while the sub-buckets are read again', async () => {
    let reread = false;
    fakeApi({
      'GET /buckets/photos/objects': () => listingOf([]),
      'GET /buckets/photos/subbucket-pages': (call) =>
        call.query.has('start_after')
          ? json(200, { items: [sub('beta')] })
          : json(200, reread ? { items: [sub('alpha'), sub('more')] } : { items: [sub('alpha')], next_start_after: 'alpha' }),
      'PUT /buckets/photos/subbuckets/more': () => {
        reread = true;
        return json(200, sub('more'));
      },
    });
    // Every read of a page after the first, and the first read again, is held.
    const asked: string[] = [];
    const held: (() => void)[] = [];
    const inner = globalThis.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const request = input instanceof Request ? input : new Request(input, init);
      const url = new URL(request.url);
      if (url.pathname.endsWith('/subbucket-pages')) {
        asked.push(url.searchParams.get('start_after') ?? '');
        if (url.searchParams.has('start_after') || reread) {
          await new Promise<void>((resolve, reject) => {
            request.signal.addEventListener('abort', () => {
              reject(new DOMException('The request was given up', 'AbortError'));
            });
            held.push(resolve);
          });
        }
      }
      return inner(request);
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByRole('link', { name: 'alpha/' });
    await waitFor(() => {
      expect(asked).toEqual(['', 'alpha']);
    });

    // Making a sub-bucket reads them again while the second page is asked for.
    fireEvent.click(screen.getByRole('button', { name: 'New sub-bucket' }));
    fireEvent.change(screen.getByLabelText('Sub-bucket name'), { target: { value: 'more' } });
    fireEvent.click(screen.getByRole('button', { name: 'Create sub-bucket' }));
    await waitFor(() => {
      expect(asked).toHaveLength(3);
    });
    await new Promise((resolve) => setTimeout(resolve, 50));
    // No page is asked for after the first page of the earlier read.
    expect(asked).toEqual(['', 'alpha', '']);

    for (const release of held) {
      release();
    }
    expect(await screen.findByRole('link', { name: 'more/' })).toBeDefined();
    expect(asked).toEqual(['', 'alpha', '']);
  });

  it('shows only what a search found while it is shown, and the sub-buckets again once it is cleared', async () => {
    fakeApi({
      'GET /buckets/photos/objects': () => listingOf([object('a.txt')]),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [sub('videos')] }),
      'GET /search': () =>
        json(200, {
          results: [{ kind: 'object', bucket: 'photos', key: 'videos/clip.mp4', size: 10, etag: '"e"', last_modified: CREATED }],
          match: 'substring',
          examined: 2,
          complete: true,
        }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByRole('link', { name: 'videos/' });

    fireEvent.change(screen.getByLabelText('Search objects in photos'), { target: { value: 'video' } });
    fireEvent.click(screen.getByRole('button', { name: 'Search' }));
    expect(await screen.findByText('videos/clip.mp4')).toBeDefined();
    expect(screen.queryByRole('link', { name: 'videos/' })).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: 'Clear search' }));
    expect(await screen.findByRole('link', { name: 'videos/' })).toBeDefined();
  });

  it('lists a sub-bucket made from the browser at once', async () => {
    let made = false;
    fakeApi({
      'GET /buckets/photos/objects': () => listingOf([]),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: made ? [sub('videos')] : [] }),
      'PUT /buckets/photos/subbuckets/videos': () => {
        made = true;
        return json(200, sub('videos'));
      },
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByText('There is nothing here.');

    fireEvent.click(screen.getByRole('button', { name: 'New sub-bucket' }));
    fireEvent.change(screen.getByLabelText('Sub-bucket name'), { target: { value: 'videos' } });
    fireEvent.click(screen.getByRole('button', { name: 'Create sub-bucket' }));
    expect(await screen.findByRole('link', { name: 'videos/' })).toBeDefined();
    expect(screen.queryByText('There is nothing here.')).toBeNull();
  });

  it('lists once, as a sub-bucket, a folder of a later page of objects that is one (PLAN BA.2)', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': (call) =>
        call.query.get('continuation_token') === 'page-2'
          ? listingOf([object('b.txt')], ['videos/'])
          : listingOf([object('a.txt')], [], { truncated: true, next_continuation_token: 'page-2' }),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [sub('videos')] }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    // The page of 100 rows is not full: the next page of objects is read by itself.
    await screen.findByText('b.txt');
    expect(screen.getByText('a.txt')).toBeDefined();
    const videos = screen.getAllByRole('link', { name: 'videos/' });
    expect(videos).toHaveLength(1);
    expect(videos[0]?.querySelector('.bi-folder-symlink')).not.toBeNull();
    expect(screen.queryByLabelText('Select folder videos')).toBeNull();
    expect(api.callsTo('GET', '/buckets/photos/objects')).toHaveLength(2);
    expect(pagerSays()).toBe('Page 1 of 1');
  });

  it('shows no sub-bucket of an earlier read once reading them again failed', async () => {
    let failing = false;
    fakeApi({
      'GET /buckets/photos/objects': () => listingOf([object('a.txt')], ['videos/']),
      'GET /buckets/photos/subbucket-pages': () =>
        failing ? problem(503, 'Unavailable', 'The metadata cannot be read now.') : json(200, { items: [sub('videos'), sub('empty')] }),
      'PUT /buckets/photos/subbuckets/more': () => json(200, sub('more')),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByRole('link', { name: 'empty/' });

    // Making a sub-bucket reads them again; that read fails.
    failing = true;
    fireEvent.click(screen.getByRole('button', { name: 'New sub-bucket' }));
    fireEvent.change(screen.getByLabelText('Sub-bucket name'), { target: { value: 'more' } });
    fireEvent.click(screen.getByRole('button', { name: 'Create sub-bucket' }));

    expect(await screen.findByText(/^The sub-buckets here could not be read/)).toBeDefined();
    expect(screen.queryByRole('link', { name: 'empty/' })).toBeNull();
    expect(screen.queryByText('sub-bucket')).toBeNull();
    // The folder the listing has is shown as one again.
    expect(screen.getByRole('link', { name: 'videos/' }).querySelector('.bi-folder')).not.toBeNull();
    expect(screen.getByText('a.txt')).toBeDefined();
  });

  it('says why the next page of sub-buckets could not be read, and keeps those it has', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': () => listingOf([]),
      'GET /buckets/photos/subbucket-pages': (call) =>
        call.query.get('start_after') === 'alpha'
          ? problem(503, 'Unavailable', 'The metadata cannot be read now.')
          : json(200, { items: [sub('alpha')], next_start_after: 'alpha' }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    // Read by itself, the next page fails: it is said, and asked again with the button.
    expect(await screen.findByText(/^More sub-buckets could not be read/)).toBeDefined();
    expect(screen.getByRole('link', { name: 'alpha/' })).toBeDefined();
    expect(api.callsTo('GET', '/buckets/photos/subbucket-pages')).toHaveLength(2);
    fireEvent.click(screen.getByRole('button', { name: 'Load more sub-buckets' }));
    await waitFor(() => {
      expect(api.callsTo('GET', '/buckets/photos/subbucket-pages')).toHaveLength(3);
    });
    expect(await screen.findByText(/^More sub-buckets could not be read/)).toBeDefined();
    expect(screen.getByRole('button', { name: 'Load more sub-buckets' })).toBeDefined();
  });

  /** Unfolds the sub-buckets of Bucket details, folded on arrival. */
  async function unfoldSubBuckets() {
    fireEvent.click(screen.getByRole('button', { name: /^Bucket details/ }));
    // Within the details: the heading of the grid's Sub-buckets column is a button too (PLAN BM.3).
    fireEvent.click(await within(screen.getByRole('region', { name: 'Bucket details' })).findByRole('button', { name: 'Sub-buckets' }));
  }

  it('takes away the row of a sub-bucket deleted in Bucket details › Sub-buckets', async () => {
    let listed = [sub('videos'), sub('empty')];
    fakeApi({
      'GET /buckets/photos/objects': () => listingOf([object('a.txt')]),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: listed }),
      'DELETE /buckets/photos/subbuckets/empty': () => {
        listed = [sub('videos')];
        return noContent();
      },
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByRole('link', { name: 'empty/' });

    await unfoldSubBuckets();
    const row = (await screen.findByRole('button', { name: 'Open sub-bucket empty' })).closest('tr') as HTMLElement;
    fireEvent.click(within(row).getByRole('button', { name: 'Delete' }));
    fireEvent.click(screen.getByRole('button', { name: 'Yes, delete' }));

    await waitFor(() => {
      expect(screen.queryByRole('link', { name: 'empty/' })).toBeNull();
    });
    expect(screen.getByRole('link', { name: 'videos/' })).toBeDefined();
  });

  /** The answers behind a bucket whose sub-bucket `videos` holds sub-buckets, browsed at `videos/`. */
  function nestedRoutes(inside: () => ReturnType<typeof sub>[]): Record<string, Handler> {
    return {
      'GET /buckets/photos/objects': () => listingOf([object('videos/intro.mp4')]),
      'GET /buckets/photos/subbucket-pages': (call) =>
        call.query.get('parent') === 'videos' ? json(200, { items: inside() }) : json(200, { items: [sub('videos')] }),
      'GET /buckets/photos/subbuckets/videos': () => json(200, sub('videos')),
      'GET /settings/sub-buckets': () => json(200, { max_depth: 15 }),
    };
  }

  /** Opens `videos` in Bucket details › Sub-buckets and unfolds the sub-buckets inside it. */
  async function openInsideVideos() {
    await unfoldSubBuckets();
    fireEvent.click(await screen.findByRole('button', { name: 'Open sub-bucket videos' }));
    const panel = within(await screen.findByRole('region', { name: 'Sub-bucket videos' }));
    fireEvent.click(panel.getByRole('button', { name: 'Sub-buckets inside videos' }));
    const list = await screen.findByRole('region', { name: 'Sub-buckets inside videos' });
    return within(list.closest('.nested-sub-buckets') as HTMLElement);
  }

  /** The reads of the sub-buckets inside `videos` so far. */
  function insideVideosReads(api: FakeApi): number {
    return api.callsTo('GET', '/buckets/photos/subbucket-pages').filter((call) => call.query.get('parent') === 'videos').length;
  }

  it('lists a sub-bucket made inside the one shown, asking again with it as the parent', async () => {
    let inside = [sub('videos/2026')];
    const api = fakeApi({
      ...nestedRoutes(() => inside),
      'PUT /buckets/photos/subbuckets/videos%2F2027': () => {
        inside = [sub('videos/2026'), sub('videos/2027')];
        return json(200, sub('videos/2027'));
      },
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="videos/" />);
    await screen.findByRole('link', { name: '2026/' });
    expect(screen.queryByRole('link', { name: '2027/' })).toBeNull();

    const nested = await openInsideVideos();
    // The Objects card's read, and the one of the unfolded list.
    await nested.findByRole('button', { name: 'Open sub-bucket videos/2026' });
    const before = insideVideosReads(api);
    const create = within(
      (await nested.findByRole('heading', { name: 'Create a sub-bucket inside videos' })).closest('section') as HTMLElement,
    );
    fireEvent.change(create.getByLabelText('Sub-bucket name'), { target: { value: '2027' } });
    fireEvent.click(create.getByRole('button', { name: 'Create sub-bucket' }));

    const made = await screen.findByRole('link', { name: '2027/' });
    expect(made.getAttribute('href')).toBe('#/buckets/photos?prefix=videos%2F2027%2F');
    expect(within(made.closest('tr') as HTMLElement).getByText('sub-bucket')).toBeDefined();
    // Both lists ask again: the nested one and the Objects card, each with `videos` as the parent.
    await waitFor(() => {
      expect(insideVideosReads(api)).toBe(before + 2);
    });
  });

  it('takes away the row of a sub-bucket deleted inside the one shown', async () => {
    let inside = [sub('videos/2026'), sub('videos/old')];
    fakeApi({
      ...nestedRoutes(() => inside),
      'DELETE /buckets/photos/subbuckets/videos%2Fold': () => {
        inside = [sub('videos/2026')];
        return noContent();
      },
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="videos/" />);
    await screen.findByRole('link', { name: 'old/' });

    const nested = await openInsideVideos();
    const row = (await nested.findByRole('button', { name: 'Open sub-bucket videos/old' })).closest('tr') as HTMLElement;
    fireEvent.click(within(row).getByRole('button', { name: 'Delete' }));
    fireEvent.click(nested.getByRole('button', { name: 'Yes, delete' }));

    await waitFor(() => {
      expect(screen.queryByRole('link', { name: 'old/' })).toBeNull();
    });
    expect(screen.getByRole('link', { name: '2026/' })).toBeDefined();
  });

  it('deletes ticked sub-buckets with everything in them, after the objects ticked, and removes them (PLAN Goal AW)', async () => {
    const server = serverDeletions('photos', () => noContent());
    const started: unknown[] = [];
    const removals: unknown[] = [];
    let subs = [sub('north'), sub('south')];
    const api = fakeApi({
      'GET /buckets/photos/objects': () => listingOf([object('a.txt')]),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: subs }),
      ...server.routes,
      'POST /buckets/photos/deletions': (call) => {
        started.push(JSON.parse(call.body));
        const route = server.routes['POST /buckets/photos/deletions'];
        if (route === undefined) {
          throw new Error('no route of deletions');
        }
        return route(call);
      },
      'POST /buckets/photos/subbucket-removals': (call) => {
        removals.push(JSON.parse(call.body));
        subs = subs.filter((one) => one.path !== 'north');
        return json(200, { results: [{ path: 'north', outcome: 'removed', removed: 2 }], removed: 2, kept: 0, truncated: false });
      },
      // The server judges the password (open question 120).
      'POST /session/unlock': (call) => {
        const body = JSON.parse(call.body) as { password?: unknown };
        if (body.password !== 'the right one') {
          return refusal(403, 'AccessDenied', 'The password is wrong');
        }
        return json(200, { user: 'alice', csrf_token: 'csrf-2', expires_at: '2026-10-15T12:00:00Z' });
      },
    });
    // The deletions are followed every millisecond: there are two, one after
    // the other, before the removal.
    render(
      <UploadsProvider>
        <DeletionsProvider pollMs={1}>
          <ObjectsScreen bucket="photos" prefix="" />
        </DeletionsProvider>
      </UploadsProvider>,
    );

    // Every row can be ticked, sub-buckets too; "Select all" ticks every
    // row of the page (PLAN BA.1), and unticks them all again.
    const selectAll = await screen.findByLabelText('Select all on this page');
    await screen.findByLabelText('Select sub-bucket south');
    fireEvent.click(selectAll);
    expect(screen.getByText('3 selected')).toBeDefined();
    expect((screen.getByLabelText('Select sub-bucket north') as HTMLInputElement).checked).toBe(true);
    fireEvent.click(selectAll);
    expect(screen.getByText('0 selected')).toBeDefined();

    fireEvent.click(screen.getByLabelText('Select sub-bucket north'));
    fireEvent.click(screen.getByLabelText('Select a.txt'));
    expect(screen.getByText('2 selected')).toBeDefined();
    // A ticked sub-bucket asks for the password, as "Delete all" does
    // (Albie, 2026-12-21, open question 120): a wrong one deletes nothing.
    fireEvent.click(screen.getByRole('button', { name: 'Delete selected' }));
    const dialog = screen.getByRole('dialog', {
      name: 'Delete 1 object and 1 sub-bucket with everything in it - the sub-buckets inside included?',
    });
    const password = within(dialog).getByLabelText('Your password') as HTMLInputElement;
    fireEvent.change(password, { target: { value: 'a wrong one' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Delete selected' }));
    expect(await within(dialog).findByRole('alert')).toBeDefined();
    expect(within(dialog).getByRole('alert').textContent).toMatch(/^The password is wrong\. Nothing was deleted\./);
    expect(started).toEqual([]);
    expect(password.value).toBe('');
    fireEvent.change(password, { target: { value: 'the right one' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Delete selected' }));

    await waitFor(() => {
      expect(removals).toEqual([{ paths: ['north'] }]);
    });
    expect(started).toEqual([{ keys: ['a.txt'] }, { all: true, prefix: 'north/' }]);
    // The sub-buckets of the level are read again: north is gone, south stays unticked.
    await waitFor(() => {
      expect(screen.queryByLabelText('Select sub-bucket north')).toBeNull();
    });
    expect((screen.getByLabelText('Select sub-bucket south') as HTMLInputElement).checked).toBe(false);
    expect(api.callsTo('GET', '/buckets/photos/subbucket-pages').length).toBeGreaterThan(1);
  });

  it('asks no password for objects alone, and puts the password aside once no sub-bucket is ticked', async () => {
    fakeApi({
      'GET /buckets/photos/objects': () => listingOf([object('a.txt')]),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [sub('north')] }),
    });
    render(
      <UploadsProvider>
        <DeletionsProvider>
          <ObjectsScreen bucket="photos" prefix="" />
        </DeletionsProvider>
      </UploadsProvider>,
    );
    fireEvent.click(await screen.findByLabelText('Select a.txt'));
    fireEvent.click(screen.getByRole('button', { name: 'Delete selected' }));
    expect(screen.getByRole('group', { name: 'Delete 1 object?' })).toBeDefined();
    expect(screen.queryByLabelText('Your password')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));

    fireEvent.click(await screen.findByLabelText('Select sub-bucket north'));
    fireEvent.click(screen.getByRole('button', { name: 'Delete selected' }));
    expect(screen.getByLabelText('Your password')).toBeDefined();
    fireEvent.click(screen.getByLabelText('Select sub-bucket north'));
    await waitFor(() => {
      expect(screen.queryByLabelText('Your password')).toBeNull();
    });
  });

  it('gives every plain folder a box, and deletes everything under a ticked one without removing a sub-bucket (PLAN BA.1)', async () => {
    const server = serverDeletions('photos', () => noContent());
    const started: unknown[] = [];
    const removals: unknown[] = [];
    const api = fakeApi({
      'GET /buckets/citydeep/objects': () => listingOf([object('inventory/a.txt')], ['inventory/017292/', 'inventory/CD26980/', 'inventory/CD29115/']),
      'GET /buckets/citydeep/subbucket-pages': () => json(200, { items: [sub('inventory/017292')] }),
      'GET /activities/*': server.routes['GET /activities/*'] as Handler,
      'POST /buckets/citydeep/deletions': (call) => {
        started.push(JSON.parse(call.body));
        const route = server.routes['POST /buckets/photos/deletions'];
        if (route === undefined) {
          throw new Error('no route of deletions');
        }
        return route(call);
      },
      'POST /buckets/citydeep/subbucket-removals': (call) => {
        removals.push(JSON.parse(call.body));
        return json(200, { results: [], removed: 0, kept: 0, truncated: false });
      },
      'POST /session/unlock': () => json(200, { user: 'alice', csrf_token: 'csrf-2', expires_at: '2026-10-15T12:00:00Z' }),
    });
    render(
      <UploadsProvider>
        <DeletionsProvider pollMs={1}>
          <ObjectsScreen bucket="citydeep" prefix="inventory/" />
        </DeletionsProvider>
      </UploadsProvider>,
    );

    // Albie's inventory: the upper-case folders, no sub-buckets, have boxes too.
    const box = (await screen.findByRole('checkbox', { name: 'Select folder CD26980' })) as HTMLInputElement;
    expect(screen.getByRole('checkbox', { name: 'Select folder CD29115' })).toBeDefined();
    expect(screen.getByRole('checkbox', { name: 'Select sub-bucket 017292' })).toBeDefined();
    expect(screen.queryByRole('checkbox', { name: 'Select folder 017292' })).toBeNull();
    expect(box.closest('tr')?.querySelector('.bi-folder')).not.toBeNull();

    fireEvent.click(box);
    expect(box.checked).toBe(true);
    expect(screen.getByText('1 selected')).toBeDefined();
    // Everything under it goes: the password is asked for first, as for a sub-bucket.
    fireEvent.click(screen.getByRole('button', { name: 'Delete selected' }));
    const dialog = screen.getByRole('dialog', { name: 'Delete 1 folder with everything in it?' });
    expect(within(dialog).getByText('A ticked folder is deleted with everything in it')).toBeDefined();
    expect(within(dialog).queryByText(/A ticked sub-bucket/)).toBeNull();
    const reads = api.callsTo('GET', '/buckets/citydeep/objects').length;
    fireEvent.change(within(dialog).getByLabelText('Your password'), { target: { value: 'mine' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Delete selected' }));

    await waitFor(() => {
      expect(started).toEqual([{ all: true, prefix: 'inventory/CD26980/' }]);
    });
    // Once it is over the list is read again, from its first page; the box is no longer ticked.
    await waitFor(() => {
      expect(api.callsTo('GET', '/buckets/citydeep/objects').length).toBeGreaterThan(reads);
    });
    const again = api.callsTo('GET', '/buckets/citydeep/objects').at(-1);
    expect(again?.query.has('continuation_token')).toBe(false);
    expect(again?.query.get('limit')).toBe('1000');
    await waitFor(() => {
      expect((screen.getByRole('checkbox', { name: 'Select folder CD26980' }) as HTMLInputElement).checked).toBe(false);
    });
    // A folder is no sub-bucket: nothing was asked to be removed.
    expect(removals).toEqual([]);
  });

  it('labels every plain folder "folder", saying why an upper-case one is no sub-bucket, and every sub-bucket "sub-bucket" (PLAN BF.1)', async () => {
    fakeApi({
      'GET /buckets/citydeep/objects': () => listingOf([], ['inventory/022614/', 'inventory/099999/', 'inventory/CD26980/']),
      'GET /buckets/citydeep/subbucket-pages': () => json(200, { items: [sub('inventory/022614')] }),
    });
    renderObjects(<ObjectsScreen bucket="citydeep" prefix="inventory/" />);
    const rowOf = async (box: string) => within((await screen.findByRole('checkbox', { name: box })).closest('tr') as HTMLElement);

    const plain = await rowOf('Select folder CD26980');
    const label = plain.getByText('folder');
    expect(label.getAttribute('title')).toBe(
      'A folder: the names of objects that begin with CD26980/. Not a sub-bucket - a sub-bucket is named with lower-case letters, digits and hyphens.',
    );
    expect(label.className).toContain('badge-folder');
    expect(plain.queryByText('sub-bucket')).toBeNull();

    // A name that could be a sub-bucket's, and is not one: no reason given beyond that.
    const could = await rowOf('Select folder 099999');
    expect(could.getByText('folder').getAttribute('title')).toBe('A folder: the names of objects that begin with 099999/. Not a sub-bucket.');

    const registered = await rowOf('Select sub-bucket 022614');
    expect(registered.getByText('sub-bucket').className).not.toContain('badge-folder');
    expect(registered.queryByText('folder')).toBeNull();
  });

  it('ticks every row of a page of sub-buckets and folders with "Select all", half-checked when some are, and unticks them all (PLAN BA.1)', async () => {
    fakeApi({
      'GET /buckets/citydeep/objects': () =>
        listingOf([], ['inventory/017292/', 'inventory/CD03731/', 'inventory/CD26980/', 'inventory/CD29115/', 'inventory/CD29399/']),
      'GET /buckets/citydeep/subbucket-pages': () =>
        json(200, { items: [sub('inventory/017292'), sub('inventory/022562'), sub('inventory/030001')] }),
    });
    renderObjects(<ObjectsScreen bucket="citydeep" prefix="inventory/" />);

    await screen.findByRole('checkbox', { name: 'Select folder CD29399' });
    const selectAll = screen.getByRole('checkbox', { name: 'Select all on this page' }) as HTMLInputElement;
    const boxes = () => within(screen.getByRole('table')).getAllByRole('checkbox') as HTMLInputElement[];
    expect(selectAll.disabled).toBe(false);
    expect(boxes()).toHaveLength(7);

    fireEvent.click(selectAll);
    expect(screen.getByText('7 selected')).toBeDefined();
    expect(boxes().every((one) => one.checked)).toBe(true);
    expect(selectAll.checked).toBe(true);
    expect(selectAll.indeterminate).toBe(false);
    fireEvent.click(screen.getByRole('button', { name: 'Delete selected' }));
    expect(
      screen.getByRole('dialog', {
        name: 'Delete 4 folders with everything in them and 3 sub-buckets with everything in them - the sub-buckets inside included?',
      }),
    ).toBeDefined();
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));

    // Ticked again, it unticks them all.
    fireEvent.click(selectAll);
    expect(screen.getByText('0 selected')).toBeDefined();
    expect(boxes().some((one) => one.checked)).toBe(false);
    expect(selectAll.checked).toBe(false);

    // Some ticked: half-checked; ticked then, every row is.
    fireEvent.click(screen.getByRole('checkbox', { name: 'Select folder CD03731' }));
    fireEvent.click(screen.getByRole('checkbox', { name: 'Select sub-bucket 022562' }));
    expect(screen.getByText('2 selected')).toBeDefined();
    expect(selectAll.checked).toBe(false);
    expect(selectAll.indeterminate).toBe(true);
    fireEvent.click(selectAll);
    expect(screen.getByText('7 selected')).toBeDefined();
    expect(selectAll.indeterminate).toBe(false);
    expect(selectAll.checked).toBe(true);
    // Every row unticked one at a time: not half-checked any more.
    for (const one of boxes()) {
      fireEvent.click(one);
    }
    expect(screen.getByText('0 selected')).toBeDefined();
    expect(selectAll.indeterminate).toBe(false);
  });

  it('ticks with "Select all" only the rows of the page shown (PLAN BA.1)', async () => {
    window.localStorage.setItem(ROWS_KEY, '50');
    fakeApi({
      'GET /buckets/photos/objects': pagedObjects(120, ['CD03731/', 'CD26980/']),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [sub('east'), sub('west')] }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByLabelText('Select sub-bucket west');
    await screen.findByLabelText('Select k00045');

    fireEvent.click(screen.getByRole('checkbox', { name: 'Select all on this page' }));
    expect(screen.getByText('50 selected')).toBeDefined();
    expect((screen.getByLabelText('Select sub-bucket east') as HTMLInputElement).checked).toBe(true);
    expect((screen.getByLabelText('Select folder CD26980') as HTMLInputElement).checked).toBe(true);
    expect((screen.getByLabelText('Select k00045') as HTMLInputElement).checked).toBe(true);
    expect(screen.queryByLabelText('Select k00046')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Delete selected' }));
    expect(
      screen.getByRole('dialog', {
        name: 'Delete 46 objects, 2 folders with everything in them and 2 sub-buckets with everything in them - the sub-buckets inside included?',
      }),
    ).toBeDefined();
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));

    // The next page is another choice: nothing on it is ticked.
    fireEvent.click(within(bottomPager()).getByRole('button', { name: 'Next page' }));
    expect(((await screen.findByLabelText('Select k00046')) as HTMLInputElement).checked).toBe(false);
    expect(screen.getByText('0 selected')).toBeDefined();
    fireEvent.click(screen.getByRole('checkbox', { name: 'Select all on this page' }));
    expect(screen.getByText('50 selected')).toBeDefined();
    expect((screen.getByLabelText('Select k00095') as HTMLInputElement).checked).toBe(true);
  });

  it.each([
    { objects: 2, subs: 0, folders: 0, question: 'Delete 2 objects?' },
    { objects: 0, subs: 0, folders: 0, question: 'Delete 0 objects?' },
    { objects: 0, subs: 2, folders: 0, question: 'Delete 2 sub-buckets with everything in them - the sub-buckets inside included?' },
    { objects: 1, subs: 1, folders: 0, question: 'Delete 1 object and 1 sub-bucket with everything in it - the sub-buckets inside included?' },
    // Folders (PLAN BA.1): named before the sub-buckets, whose words end the question.
    { objects: 0, subs: 0, folders: 1, question: 'Delete 1 folder with everything in it?' },
    { objects: 0, subs: 0, folders: 4, question: 'Delete 4 folders with everything in them?' },
    { objects: 3, subs: 0, folders: 1, question: 'Delete 3 objects and 1 folder with everything in it?' },
    {
      objects: 0,
      subs: 3,
      folders: 4,
      question: 'Delete 4 folders with everything in them and 3 sub-buckets with everything in them - the sub-buckets inside included?',
    },
    {
      objects: 1,
      subs: 1,
      folders: 2,
      question:
        'Delete 1 object, 2 folders with everything in them and 1 sub-bucket with everything in it - the sub-buckets inside included?',
    },
  ])('asks about $objects objects, $subs sub-buckets and $folders folders in words', ({ objects, subs, folders, question }) => {
    expect(deleteQuestionOf(objects, subs, folders)).toBe(question);
  });
});

describe('how many objects and sub-buckets the rows of a level hold (PLAN BC.3)', () => {
  /** What the counts endpoint answers, by prefix; a prefix it does not name holds nothing. */
  const countsOf = (known: Record<string, Record<string, unknown>>): Handler => (call: Call) => {
    const { prefixes } = JSON.parse(call.body) as { prefixes: string[] };
    return json(200, {
      counts: prefixes.map((prefix) => ({ prefix, objects: 0, sub_buckets: 0, complete: true, ...known[prefix] })),
    });
  };
  /** The prefixes each request for counts asked, in the order they were made. */
  const askedCounts = (api: FakeApi) =>
    api.callsTo('POST', '/buckets/photos/counts').map((call) => (JSON.parse(call.body) as { prefixes: string[] }).prefixes);
  /** The Objects and Sub-buckets cells of a row. */
  const countCells = (row: HTMLTableRowElement) =>
    ['Objects', 'Sub-buckets'].map((label) => row.querySelector(`td[data-label="${label}"]`)?.textContent);

  it('shows the counts of each sub-bucket and folder, 1 and 0 for an object, and the total of the level', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': () =>
        json(200, {
          objects: [object('a.txt')],
          common_prefixes: ['big/', 'dir/', 'secret/', 'videos/'],
          truncated: false,
          access_included: false,
        }),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [{ name: 'videos', path: 'videos', created_at: CREATED }] }),
      'POST /buckets/photos/counts': countsOf({
        'videos/': { objects: 12, sub_buckets: 3 },
        'big/': { objects: 1500, complete: false },
        'dir/': { objects: 2 },
        'secret/': { complete: false, refused: true },
        '': { objects: 1515, sub_buckets: 4 },
      }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    const rowOf = (name: string) => screen.getByRole('link', { name }).closest('tr') as HTMLTableRowElement;
    await waitFor(() => {
      expect(countCells(rowOf('videos/'))).toEqual(['12', '3']);
    });
    expect(countCells(rowOf('big/'))).toEqual(['1,500+', '0+']);
    expect(rowOf('big/').querySelector('td[data-label="Objects"]')?.getAttribute('title')).toBe(
      'At least this many objects: not all could be counted in the time of a request',
    );
    expect(countCells(rowOf('dir/'))).toEqual(['2', '0']);
    expect(countCells(rowOf('secret/'))).toEqual(['-', '-']);
    expect(rowOf('secret/').querySelector('td[data-label="Sub-buckets"]')?.getAttribute('title')).toBe(
      'You may not list here: the sub-buckets are not counted',
    );
    expect(countCells(screen.getByLabelText('Select a.txt').closest('tr') as HTMLTableRowElement)).toEqual(['1', '0']);

    // The foot: everything under the level, not only the page.
    const table = screen.getByRole('table') as HTMLTableElement;
    const total = table.tFoot?.rows[0] as HTMLTableRowElement;
    expect(within(total).getByRole('rowheader').textContent).toBe('Total in this level');
    await waitFor(() => {
      expect(countCells(total)).toEqual(['1,515', '4']);
    });
    expect(table.querySelectorAll('tfoot td, tfoot th').length).toBe(4);

    // One request for the rows of the page, all of them, and one for the level.
    expect(askedCounts(api)).toHaveLength(2);
    expect(askedCounts(api)).toContainEqual(['videos/', 'big/', 'dir/', 'secret/']);
    expect(askedCounts(api)).toContainEqual(['']);
    const [first] = api.callsTo('POST', '/buckets/photos/counts');
    expect(first?.headers.get('Content-Type')).toContain('application/json');
  });

  it('asks once a page for the rows of that page, and for the level once', async () => {
    window.localStorage.setItem(ROWS_KEY, '50');
    const folders = Array.from({ length: 60 }, (_, i) => `f${String(i).padStart(2, '0')}/`);
    const api = fakeApi({
      'GET /buckets/photos/objects': pagedObjects(0, folders),
      'POST /buckets/photos/counts': countsOf({ 'f07/': { objects: 7 }, 'f55/': { objects: 55 } }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    const cellOf = (name: string) => screen.getByRole('link', { name }).closest('tr')?.querySelector('td[data-label="Objects"]')?.textContent;
    await waitFor(() => {
      expect(cellOf('f07/')).toBe('7');
    });
    expect(askedCounts(api)).toEqual(expect.arrayContaining([folders.slice(0, 50), ['']]));
    expect(askedCounts(api)).toHaveLength(2);

    fireEvent.click(pagerButton('Next page'));
    await waitFor(() => {
      expect(cellOf('f55/')).toBe('55');
    });
    expect(askedCounts(api)).toHaveLength(3);
    expect(askedCounts(api).at(-1)).toEqual(folders.slice(50));
  });

  it('leaves the cells empty, and says nothing, when the counts cannot be read', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': () =>
        json(200, { objects: [object('a.txt')], common_prefixes: ['dir/'], truncated: false, access_included: false }),
      'POST /buckets/photos/counts': () => problem(404, 'Not found'),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);

    const row = (await screen.findByRole('link', { name: 'dir/' })).closest('tr') as HTMLTableRowElement;
    await waitFor(() => {
      expect(api.callsTo('POST', '/buckets/photos/counts')).toHaveLength(2);
    });
    expect(countCells(row)).toEqual(['', '']);
    expect(countCells((screen.getByRole('table') as HTMLTableElement).tFoot?.rows[0] as HTMLTableRowElement)).toEqual(['', '']);
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('counts nothing while a search is shown, and shows no total', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': () => json(200, { objects: [object('a.txt')], common_prefixes: [], truncated: false, access_included: false }),
      'GET /search': () =>
        json(200, { results: [{ kind: 'object', bucket: 'photos', key: 'b.txt', size: 1 }], match: 'substring', examined: 1, complete: true }),
      'POST /buckets/photos/counts': countsOf({}),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByLabelText('Select a.txt');
    await waitFor(() => {
      expect(askedCounts(api)).toEqual([['']]);
    });

    const field = screen.getByLabelText('Search objects in photos');
    fireEvent.change(field, { target: { value: 'b' } });
    fireEvent.submit(screen.getByRole('search', { name: 'Object search' }));
    const row = (await screen.findByLabelText('Select b.txt')).closest('tr') as HTMLTableRowElement;
    expect(countCells(row)).toEqual(['1', '0']);
    expect((screen.getByRole('table') as HTMLTableElement).tFoot).toBeNull();
    expect(askedCounts(api)).toEqual([['']]);
  });
});

describe('an object a search result opens, with its details shown (PLAN BB.4)', () => {
  it('turns to the page that holds it, reading on as far as it takes, and opens its details', async () => {
    // 50 rows a page, the fewest there are: each page drawn on the way is cheap (PLAN BJ.5).
    window.localStorage.setItem(ROWS_KEY, '50');
    const api = fakeApi({
      'GET /buckets/photos/objects': pagedObjects(1500),
      'GET /buckets/photos/object/metadata': (call) => json(200, metadataOf(call.query.get('key') ?? '')),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" open="k01234" />);

    // Waited for by the DOM, then read once by its role: roles are slow to
    // compute over a page of rows, and a wait would compute them on every
    // change of the page (PLAN BJ.5).
    await waitFor(() => {
      expect(document.querySelector('[aria-label="Details of k01234"]')).not.toBeNull();
    });
    expect(screen.getByRole('region', { name: 'Details of k01234' })).toBeDefined();
    expect(shownKeys()[0]).toBe('k01200');
    expect(pagerSays()).toBe('Page 25 of 30');
    expect(api.callsTo('GET', '/buckets/photos/objects')).toHaveLength(2);
    // Only that one is open.
    expect(screen.getAllByRole('region', { name: /^Details of / })).toHaveLength(1);
  });

  it('opens an object of a folder by its key, and nothing for a key that is not there', async () => {
    fakeApi({
      'GET /buckets/photos/objects': () =>
        json(200, {
          objects: [object('docs/a.txt'), object('docs/x.txt')],
          common_prefixes: [],
          truncated: false,
          access_included: false,
        }),
      'GET /buckets/photos/object/metadata': (call) => json(200, metadataOf(call.query.get('key') ?? '')),
    });
    const { unmount } = renderObjects(<ObjectsScreen bucket="photos" prefix="docs/" open="docs/x.txt" />);
    expect(await screen.findByRole('region', { name: 'Details of docs/x.txt' })).toBeDefined();
    expect(screen.queryByRole('region', { name: 'Details of docs/a.txt' })).toBeNull();
    unmount();

    renderObjects(<ObjectsScreen bucket="photos" prefix="docs/" open="docs/gone.txt" />);
    await screen.findByLabelText('Select a.txt');
    expect((await screen.findByText(/is not in this folder/)).textContent).toContain('gone.txt is not in this folder');
    await waitFor(() => {
      expect(pagerSays()).toBe('Page 1 of 1');
    });
    expect(screen.queryByRole('region', { name: /^Details of / })).toBeNull();
    expect(pagerSays()).toBe('Page 1 of 1');
  });

  it('reads on no further than the keys sort past a key that is not there, and says so', async () => {
    const api = fakeApi({ 'GET /buckets/photos/objects': pagedObjects(3000) });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" open="k00999z" />);

    expect((await screen.findByText(/is not in this folder/)).textContent).toContain('k00999z is not in this folder');
    // The first 1000 end at k00999, before it; the next 1000 pass it: no third read.
    expect(api.callsTo('GET', '/buckets/photos/objects')).toHaveLength(2);
    expect(screen.queryByRole('region', { name: /^Details of / })).toBeNull();
  });

  it('reads the object to open from the address', async () => {
    fakeApi({
      'GET /buckets/photos/objects': () =>
        json(200, { objects: [object('docs/x.txt')], common_prefixes: [], truncated: false, access_included: false }),
      'GET /buckets/photos/object/metadata': (call) => json(200, metadataOf(call.query.get('key') ?? '')),
    });
    window.location.hash = '#/buckets/photos?prefix=docs%2F&open=docs%2Fx.txt';
    renderObjects(<Screens />);
    expect(await screen.findByRole('region', { name: 'Details of docs/x.txt' })).toBeDefined();
  });
});

describe('sorting the object browser by a column (PLAN BM.3)', () => {
  const listingOf = (objects: ReturnType<typeof object>[], commonPrefixes: string[] = []) =>
    json(200, { objects, common_prefixes: commonPrefixes, truncated: false, access_included: false });
  const sub = (path: string) => ({ name: path.split('/').at(-1) ?? path, path, created_at: CREATED });
  /** The button of a heading, found by the DOM: a page may hold many rows. */
  const heading = (label: string): HTMLButtonElement => {
    const button = [...document.querySelectorAll<HTMLButtonElement>('thead button.grid-sort')].find(
      (one) => one.textContent?.trim() === label,
    );
    if (button === undefined) {
      throw new Error(`no heading ${label}`);
    }
    return button;
  };
  /** The aria-sort of every heading that has one, by its words. */
  const sortedHeadings = () =>
    [...document.querySelectorAll('thead th[aria-sort]')].map((th) => `${th.textContent?.trim() ?? ''} ${th.getAttribute('aria-sort') ?? ''}`);
  /** What is read out of the sort. */
  const announced = () => document.querySelector('p.visually-hidden[aria-live="polite"]')?.textContent;
  const reads = (api: FakeApi) => api.callsTo('GET', '/buckets/photos/objects');

  it('offers a button in every heading but Select and Actions', async () => {
    fakeApi({
      'GET /buckets/photos/objects': pagedObjects(3),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [] }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByLabelText('Select k00000');
    const table = screen.getByRole('table');
    const buttons = [...table.querySelectorAll('thead button')].map((button) => button.textContent?.trim());
    expect(buttons).toEqual(['Name', 'Size', 'Last modified', 'Objects', 'Sub-buckets']);
    expect(heading('Size').getAttribute('title')).toBe('Sort by Size, ascending');
    // The columns keep their names.
    expect(within(table).getByRole('columnheader', { name: 'Name' })).toBeDefined();
    expect(sortedHeadings()).toEqual([]);
  });

  it('reads the whole level of 2 500 objects across 3 pages, then sorts it, and gives the listing order back on the third press', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': pagedObjects(2500),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [] }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByLabelText('Select k00000');
    expect(reads(api)).toHaveLength(1);
    // The second page of rows is shown: a sort goes back to the first.
    fireEvent.click(pagerButton('Next page'));
    expect(shownKeys()[0]).toBe('k00100');

    fireEvent.click(heading('Name'));
    // While the level is read: said, with Stop, and not yet shown as sorted.
    expect(document.querySelector('.sort-progress')?.textContent).toMatch(/Reading every row of this level to sort by Name: [\d,]+ read so far, at most 50,000\./);
    expect(announced()).toBe('Reading every row of this level to sort by Name.');
    await waitFor(() => {
      expect(sortedHeadings()).toEqual(['Name ascending']);
    });
    expect(reads(api).map((call) => call.query.get('continuation_token'))).toEqual([null, keyOf(999), keyOf(1999)]);
    expect(document.querySelector('.sort-progress')).toBeNull();
    expect(announced()).toBe('Sorted by Name, ascending.');
    expect(shownKeys()[0]).toBe('k00000');
    expect(pagerSays()).toBe('Page 1 of 25');
    expect(heading('Name').getAttribute('title')).toBe('Sort by Name, descending');

    fireEvent.click(heading('Name'));
    expect(sortedHeadings()).toEqual(['Name descending']);
    expect(shownKeys().slice(0, 3)).toEqual(['k02499', 'k02498', 'k02497']);
    fireEvent.click(pagerButton('Last page'));
    expect(shownKeys().at(-1)).toBe('k00000');
    // Nothing more was read for it.
    expect(reads(api)).toHaveLength(3);

    fireEvent.click(heading('Name'));
    expect(sortedHeadings()).toEqual([]);
    expect(pagerSays()).toBe('Page 1 of 25');
    expect(shownKeys()[0]).toBe('k00000');
    expect(heading('Name').getAttribute('title')).toBe('Sort by Name, ascending');
  });

  it('sorts by size, ties in the listing order, and keeps sub-buckets and folders above the objects', async () => {
    fakeApi({
      'GET /buckets/photos/objects': () =>
        listingOf([object('a.txt', 5), object('b.txt', 50), object('c.txt', 5), object('d.txt', 7)], ['dir/', 'videos/']),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [sub('videos')] }),
      'POST /buckets/photos/counts': () => json(200, { counts: [] }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByLabelText('Select a.txt');
    const order = () =>
      [...document.querySelectorAll('tbody input[type="checkbox"]')].map((box) => box.getAttribute('aria-label'));
    fireEvent.click(heading('Size'));
    fireEvent.click(heading('Size'));
    await waitFor(() => {
      expect(sortedHeadings()).toEqual(['Size descending']);
    });
    expect(order()).toEqual(['Select sub-bucket videos', 'Select folder dir', 'Select b.txt', 'Select d.txt', 'Select a.txt', 'Select c.txt']);
  });

  it('reads the counts of every sub-bucket and folder in batches to sort by Objects, "N+" after N', async () => {
    const folders = Array.from({ length: 1200 }, (_, i) => `f${String(i).padStart(4, '0')}/`);
    const askedCounts: string[][] = [];
    fakeApi({
      'GET /buckets/photos/objects': () => listingOf([object('a.txt')], folders),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [] }),
      'POST /buckets/photos/counts': (call: Call) => {
        const { prefixes } = JSON.parse(call.body) as { prefixes: string[] };
        askedCounts.push(prefixes);
        return json(200, {
          counts: prefixes.map((prefix) => {
            const i = folders.indexOf(prefix);
            // f0007 and f0008 both hold 2000; f0008 could not count to the end.
            const objects = i === 7 || i === 8 ? 2000 : i < 0 ? 0 : i % 50;
            return { prefix, objects, sub_buckets: 0, complete: i !== 8 };
          }),
        });
      },
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    // The folders fill the first pages: the object is on the last.
    await screen.findByLabelText('Select folder f0000');
    await waitFor(() => {
      expect(askedCounts.length).toBeGreaterThan(0);
    });
    const before = askedCounts.length;

    fireEvent.click(heading('Objects'));
    fireEvent.click(heading('Objects'));
    await waitFor(() => {
      expect(sortedHeadings()).toEqual(['Objects descending']);
    });
    // The page's 100 are asked on their own; the sort asks for all 1 200 in batches.
    const forTheSort = askedCounts.slice(before).filter((batch) => batch.length >= 200);
    expect(forTheSort.map((batch) => batch.length)).toEqual([1000, 200]);
    const first = [...document.querySelectorAll('tbody input[aria-label^="Select folder"]')]
      .slice(0, 3)
      .map((box) => box.getAttribute('aria-label'));
    expect(first).toEqual(['Select folder f0008', 'Select folder f0007', 'Select folder f0049']);
    const row = screen.getByLabelText('Select folder f0008').closest('tr') as HTMLTableRowElement;
    expect(row.querySelector('td[data-label="Objects"]')?.textContent).toBe('2,000+');
  });

  it('stops reading when Stop is pressed, and keeps the listing order', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': pagedObjects(2500),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [] }),
    });
    let held = 0;
    holdRequests('/buckets/photos/objects', (release) => {
      held += 1;
      if (held === 1) {
        release();
      }
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByLabelText('Select k00000');
    fireEvent.click(heading('Size'));
    await waitFor(() => {
      expect(held).toBe(2);
    });
    fireEvent.click(within(document.querySelector('.sort-progress') as HTMLElement).getByRole('button', { name: 'Stop' }));
    expect(document.querySelector('.sort-progress')).toBeNull();
    expect(screen.getByText("Sorting stopped: the rows keep the listing's order.", { selector: 'p.list-stale' })).toBeDefined();
    expect(announced()).toBe("Sorting stopped: the rows keep the listing's order.");
    expect(sortedHeadings()).toEqual([]);
    expect(shownKeys()[0]).toBe('k00000');
    await new Promise((resolve) => setTimeout(resolve, 30));
    expect(held).toBe(2);
    expect(reads(api)).toHaveLength(1);
  });

  it('says why a level of more than 50 000 rows is not sorted, and reads no further', async () => {
    const api = fakeApi({
      'GET /buckets/photos/objects': pagedObjects(MOST_ROWS_SORTED + 1500),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [] }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByLabelText('Select k00000');
    fireEvent.click(heading('Name'));
    expect(
      await screen.findByText(
        "This level has more than 50,000 rows: it is not sorted, and keeps the listing's order. A search narrows it.",
        { selector: 'p.list-stale' },
        { timeout: 20_000 },
      ),
    ).toBeDefined();
    expect(sortedHeadings()).toEqual([]);
    // 51 pages: 51 000 rows, one page past the bound; not the last.
    expect(reads(api)).toHaveLength(51);
    expect(shownKeys()[0]).toBe('k00000');
  }, 30_000);

  it('turns to the page of the object the address names, and sorts that level from the first page after', async () => {
    fakeApi({
      'GET /buckets/photos/objects': pagedObjects(2500),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [] }),
      'GET /buckets/photos/object/metadata': (call) => json(200, metadataOf(call.query.get('key') ?? '')),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" open="k01234" />);
    expect(await screen.findByRole('region', { name: 'Details of k01234' })).toBeDefined();
    expect(shownKeys()[0]).toBe('k01200');
    fireEvent.click(heading('Name'));
    fireEvent.click(heading('Name'));
    await waitFor(() => {
      expect(sortedHeadings()).toEqual(['Name descending']);
    });
    expect(pagerSays()).toBe('Page 1 of 25');
    expect(shownKeys()[0]).toBe('k02499');
  });

  it('sorts a search only once it is complete in one page', async () => {
    let complete = false;
    fakeApi({
      'GET /buckets/photos/objects': () => listingOf([object('z.txt')]),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [] }),
      'GET /search': () =>
        json(200, {
          results: [
            { kind: 'object', bucket: 'photos', key: 'b.txt', size: 1, etag: '"e"', last_modified: CREATED },
            { kind: 'object', bucket: 'photos', key: 'a.txt', size: 2, etag: '"e"', last_modified: CREATED },
          ],
          complete,
          examined: 2,
          match: 'substring',
          ...(complete ? {} : { next_continuation: 'more' }),
        }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByLabelText('Select z.txt');
    const order = () => [...document.querySelectorAll('tbody input[type="checkbox"]')].map((box) => box.getAttribute('aria-label'));
    const search = () => {
      fireEvent.change(screen.getByRole('searchbox'), { target: { value: 'txt' } });
      fireEvent.submit(screen.getByRole('search'));
    };
    search();
    await screen.findByLabelText('Select b.txt');
    fireEvent.click(heading('Name'));
    expect(screen.getByText(/A search is sorted only once it is complete in one page/)).toBeDefined();
    expect(sortedHeadings()).toEqual([]);
    expect(order()).toEqual(['Select b.txt', 'Select a.txt']);

    complete = true;
    search();
    await waitFor(() => {
      expect(sortedHeadings()).toEqual(['Name ascending']);
    });
    expect(order()).toEqual(['Select a.txt', 'Select b.txt']);
  });

  it('sorts a result of a search that says no size after those that do, both ways', async () => {
    fakeApi({
      'GET /buckets/photos/objects': () => listingOf([object('z.txt')]),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [] }),
      'GET /search': () =>
        json(200, {
          results: [
            { kind: 'object', bucket: 'photos', key: 'none.txt', etag: '"e"', last_modified: CREATED },
            { kind: 'object', bucket: 'photos', key: 'big.txt', size: 9, etag: '"e"', last_modified: CREATED },
            { kind: 'object', bucket: 'photos', key: 'small.txt', size: 1, etag: '"e"', last_modified: CREATED },
          ],
          complete: true,
          examined: 3,
          match: 'substring',
        }),
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByLabelText('Select z.txt');
    const order = () => [...document.querySelectorAll('tbody input[type="checkbox"]')].map((box) => box.getAttribute('aria-label'));
    fireEvent.change(screen.getByRole('searchbox'), { target: { value: 'txt' } });
    fireEvent.submit(screen.getByRole('search'));
    await screen.findByLabelText('Select none.txt');
    fireEvent.click(heading('Size'));
    await waitFor(() => {
      expect(sortedHeadings()).toEqual(['Size ascending']);
    });
    expect(order()).toEqual(['Select small.txt', 'Select big.txt', 'Select none.txt']);
    fireEvent.click(heading('Size'));
    expect(order()).toEqual(['Select big.txt', 'Select small.txt', 'Select none.txt']);
  });

  it('lands the sort on the first page with nothing ticked, though a page was turned and a row ticked while the level was read', async () => {
    fakeApi({
      'GET /buckets/photos/objects': pagedObjects(2500),
      'GET /buckets/photos/subbucket-pages': () => json(200, { items: [] }),
    });
    const held: (() => void)[] = [];
    holdRequests('/buckets/photos/objects', (release) => {
      if (held.length === 0) {
        release();
      }
      held.push(release);
    });
    renderObjects(<ObjectsScreen bucket="photos" prefix="" />);
    await screen.findByLabelText('Select k00000');
    fireEvent.click(heading('Name'));
    await waitFor(() => {
      expect(held).toHaveLength(2);
    });
    // While the second page of the listing is held: page 2, a row ticked.
    fireEvent.click(pagerButton('Next page'));
    expect(shownKeys()[0]).toBe('k00100');
    fireEvent.click(screen.getByLabelText('Select k00100'));
    expect((screen.getByLabelText('Select k00100') as HTMLInputElement).checked).toBe(true);
    held[1]?.();
    await waitFor(() => {
      expect(held).toHaveLength(3);
    });
    held[2]?.();
    await waitFor(() => {
      expect(sortedHeadings()).toEqual(['Name ascending']);
    });
    expect(pagerSays()).toBe('Page 1 of 25');
    expect(shownKeys()[0]).toBe('k00000');
    expect([...document.querySelectorAll<HTMLInputElement>('tbody input[type="checkbox"]')].some((box) => box.checked)).toBe(false);
  });
});
