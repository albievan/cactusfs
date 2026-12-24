import { useCallback, useEffect, useId, useMemo, useRef, useState, type FormEvent, type KeyboardEvent } from 'react';

import {
  api,
  ApiError,
  objectDownloadUrl,
  unwrap,
  type ObjectAccessSummary,
  type ObjectList,
  type ObjectMetadata,
  type PrefixCount,
  type RequiredTag,
  type SearchResults,
  type SubBucketSummary,
} from '../api/client';
import { useDeleting, useDeletionList, useDeletions } from '../deletions/context';
import { doneOf, outcomeOf, progressLineOf, totalOf } from '../deletions/state';
import { offersPreview } from '../preview/kinds';
import { PreviewButton } from '../preview/PreviewButton';
import { routeHref } from '../router';
import { ConfirmButton } from '../ui/ConfirmButton';
import { useEmailSharing } from '../ui/emailShare';
import { EmailShareDialog } from '../ui/EmailShareDialog';
import { formatBytes, formatTime } from '../ui/format';
import { useAction, useLoad } from '../ui/hooks';
import { Loading } from '../ui/Loading';
import {
  boundsOf,
  MOST_ROWS_CHOSEN,
  OBJECT_PAGE_LIMIT,
  pageCountOf,
  pageOfRow,
  pageShownOf,
  sortsAfter,
  readRowsPerPage,
  readsMoreObjects,
  rememberRowsPerPage,
  ROWS_CHOICES,
  rowsChoiceOf,
  useObjectPages,
  type RowsPerPage,
} from '../ui/objectPages';
import { MOST_ROWS_SORTED, nextSort, sortableColumns, sortRows, type Sort, type SortKey, type SortValues } from '../ui/objectSort';
import { countHint, countLabel, usePrefixCounts } from '../ui/prefixCounts';
import { Pager, refuseBeyondReached, refuseOutOf, type PagerPlace } from '../ui/Pager';
import { ProblemNotice } from '../ui/ProblemNotice';
import { reasonOf } from '../ui/reason';
import {
  canNameSubBucket,
  OlderNodeNesting,
  parentOfPrefix,
  pathOf,
  SubBucketsChanged,
  useSubBucketPages,
  type SubBucketPages,
} from '../ui/subBucketPages';
import { capIsSingleUpload, formatSize, uploadCeiling } from '../ui/size';
import { taggingOf, tagsOf, withRequired, type TagRow } from '../ui/tags';
import { useUploadCeiling, useUploadList, useUploads } from '../uploads/context';
import { UPLOADS_AT_ONCE } from '../uploads/engine';
import { totalsOf } from '../uploads/state';
import { UploadTile } from '../uploads/UploadTile';
import { BucketTabs, useBucketFacts } from './BucketDetails';
import { NewSubBucket } from './SubBuckets';
import { REPLICATION_STATUS_HINTS } from './BucketReplication';
import { DeleteAll } from './DeleteAll';
import { DeleteSelected } from './DeleteSelected';
import { READ_AS, searchPage } from './searchPage';
import { ObjectTags } from './ObjectTags';
import { UploadTags } from './UploadTags';

const DELIMITER = '/';

interface ObjectsScreenProps {
  /** The bucket to browse. */
  bucket: string;
  /** The prefix to list; empty for the top of the bucket. */
  prefix: string;
  /**
   * The key of an object of the level whose details are shown once it is
   * found among the rows (`open=` in the address, PLAN BB.4): the page that
   * holds it is turned to.
   */
  open?: string;
  /**
   * Whether the session was signed in to with a password, as the API says:
   * only then is "Delete all" offered, which asks for it again.
   */
  passwordSession?: boolean;
}

/**
 * How long the list waits, while files keep being stored, before it is read
 * again: thirty-nine files that are stored one after the other are not
 * thirty-nine readings of the list.
 */
const RELOAD_EVERY_MS = 1000;

// How who uploaded an object and when it was last downloaded are worded: in
// its details and in the grid alike.
function uploaderOf(uploadedBy: string | undefined): string {
  return uploadedBy ?? 'not recorded';
}

function lastDownloadOf(lastDownloadedAt: string | undefined): string {
  return lastDownloadedAt === undefined ? 'never' : formatTime(lastDownloadedAt);
}

/** An object as a listing has it. */
type ObjectSummary = ObjectList['objects'][number];

/** A column of the grid of objects, as its heading names it. */
interface Column {
  /** What the heading says. */
  label: string;
  /** The class of the heading, where it has one. */
  className?: string;
  /** True where the heading is read out and not shown. */
  hidden?: boolean;
  /** What the column is sorted by, where it can be (PLAN BM.3). */
  sort?: SortKey;
}

// The columns that say who uploaded an object and how often it was
// downloaded: there only when the listing carries that.
const ACCESS_COLUMNS: readonly Column[] = [
  { label: 'Uploaded by', sort: 'uploadedBy' },
  { label: 'Uploaded', sort: 'uploaded' },
  { label: 'Downloads', className: 'grid-number', sort: 'downloads' },
  { label: 'Copies', className: 'grid-number', sort: 'copies' },
  { label: 'Last downloaded', sort: 'lastDownloaded' },
];

/**
 * The columns of the grid of objects. The headings are drawn from this, and
 * the details of an object, which lie across the whole grid, span as many
 * columns as it names.
 */
function columnsOf(withAccess: boolean): readonly Column[] {
  return [
    { label: 'Select', className: 'grid-check', hidden: true },
    { label: 'Name', className: 'grid-name', sort: 'name' },
    { label: 'Size', sort: 'size' },
    { label: 'Last modified', sort: 'modified' },
    // How many objects and sub-buckets each row holds (PLAN BC.3).
    { label: 'Objects', className: 'grid-number', sort: 'objects' },
    { label: 'Sub-buckets', className: 'grid-number', sort: 'subBuckets' },
    ...(withAccess ? ACCESS_COLUMNS : []),
    { label: 'Actions' },
  ];
}

/**
 * What tells one version of an object from the next in a listing: when it
 * changes, the object was replaced and what was known of it no longer holds.
 */
function stampOf(object: ObjectSummary): string {
  return `${object.etag} ${object.last_modified}`;
}

/** What was read of an object, and of which version of it. */
interface KnownDetails {
  /** The stamp of the listed object the details were asked for. */
  stamp: string;
  /** What the API said of it. */
  metadata: ObjectMetadata;
}

/**
 * Whether a failed read of the sub-buckets of a level is passed over in
 * silence: 404 - the prefix is a folder and no sub-bucket, or the node is
 * of a release without the listing; 400, a prefix no sub-bucket can be;
 * 403, a caller who may not list them, who would otherwise be told so on
 * every folder; and a node of a release before nesting (`OlderNodeNesting`),
 * which is only met during a rolling upgrade. Anything else - 503, no
 * answer - is said, quietly, above the folders.
 */
function noSubBucketsHere(error: unknown): boolean {
  return (
    error instanceof OlderNodeNesting ||
    (error instanceof ApiError && [400, 403, 404].includes(error.problem.status))
  );
}

/** What the object browser says, in one quiet line, of sub-buckets it could not read. */
function subBucketsNote(error: unknown): string {
  return `The sub-buckets here could not be read (${reasonOf(error, 'the request failed')}): the folders are those the objects are under.`;
}

/** What a search shows in the Objects table: a page of what it found. */
interface Shown {
  page: ObjectList;
  /** The search the page is of. */
  found: SearchResults;
  /** Which page of the search it is, from 0. */
  at: number;
  /** Which search it is: the bucket, the prefix and the query (searchKeyOf). */
  key: string;
}

/** What tells one search from another: the bucket, the prefix and the query. */
function searchKeyOf(bucket: string, prefix: string, sought: string | null): string {
  return `${bucket}\n${prefix}\n${sought ?? ''}`;
}

/** What each part a Refresh waits for had as its answer - data and error - when it was pressed (PLAN BI.1). */
interface RefreshedFrom {
  bucket: readonly [unknown, unknown];
  usage: readonly [unknown, unknown];
  listing: readonly [unknown, unknown];
}

/** Whether a part still has the answer it had: then its new one is not in yet. */
function sameAnswer(before: readonly [unknown, unknown], now: readonly [unknown, unknown]): boolean {
  return before[0] === now[0] && before[1] === now[1];
}

/** How many further reads of objects a page typed may ask for before the end of a level is known (PLAN BE.2). */
const TYPED_PAGE_READS = 10;

/**
 * A page of rows of a level asked for that is not read yet (PLAN BE.2): a
 * page typed, from 0, or the last page. The rows are read on until it is,
 * or until there is nothing more to read.
 */
type PageGoal = { page: number } | { last: true };

/**
 * A row of the Objects table of a level (PLAN BA.2): the sub-buckets come
 * first, then the plain folders, then the objects, and the table shows a
 * page of them at a time.
 */
type Row =
  | { kind: 'sub-bucket'; sub: SubBucketSummary; path: string }
  | { kind: 'folder'; prefix: string }
  | { kind: 'object'; object: ObjectSummary };

/** The prefix a sub-bucket or a folder row is counted under; undefined for an object. */
function containerPrefixOf(row: Row): string | undefined {
  return row.kind === 'sub-bucket' ? `${row.path}${DELIMITER}` : row.kind === 'folder' ? row.prefix : undefined;
}

/**
 * What a row of a level is sorted by (PLAN BM.3): the values its cells
 * show. An object holds 1 object and no sub-bucket; a sub-bucket or a
 * folder has the counts the API gave under it - none where it refused, or
 * has not said - and no size, time or access. searchSizes are the sizes a
 * search said, by key, while one is shown.
 */
function sortValuesOf(
  row: Row,
  prefix: string,
  counts: ReadonlyMap<string, PrefixCount> | undefined,
  searchSizes: ReadonlyMap<string, number | undefined> | undefined,
): SortValues {
  if (row.kind === 'object') {
    const { object } = row;
    const access = object.access;
    return {
      group: 'object',
      name: object.key.slice(prefix.length) || object.key,
      // A result of a search says its size, or has none - never 0 for none.
      size: searchSizes === undefined ? object.size : searchSizes.get(object.key),
      modified: object.last_modified,
      objects: { count: 1, complete: true },
      subBuckets: { count: 0, complete: true },
      uploadedBy: access?.uploaded_by,
      uploaded: access?.uploaded_at,
      downloads: access?.download_count,
      copies: access?.copy_count,
      lastDownloaded: access?.last_downloaded_at,
    };
  }
  const count = counts?.get(containerPrefixOf(row) ?? '');
  const known = count !== undefined && count.refused !== true ? count : undefined;
  return {
    group: row.kind,
    name: row.kind === 'sub-bucket' ? row.sub.name : row.prefix.slice(prefix.length),
    objects: known === undefined ? undefined : { count: known.objects, complete: known.complete },
    subBuckets: known === undefined ? undefined : { count: known.sub_buckets, complete: known.complete },
  };
}

/** What a heading's button says it does, for its hint (PLAN BM.3). */
function sortHintOf(label: string, sorting: Sort | null, key: SortKey): string {
  if (sorting?.key !== key) {
    return `Sort by ${label}, ascending`;
  }
  return sorting.direction === 'ascending' ? `Sort by ${label}, descending` : "Back to the listing's order";
}

/** The objects a search found, as a page of the table: no folders, no access columns. */
function pageOfSearch(found: SearchResults): ObjectList {
  return {
    objects: found.results.flatMap((r) =>
      r.kind === 'object' && r.key !== undefined
        ? [{ key: r.key, size: r.size ?? 0, etag: r.etag ?? '', last_modified: r.last_modified ?? '' }]
        : [],
    ),
    access_included: false,
    common_prefixes: [],
    truncated: !found.complete,
    next_continuation_token: found.next_continuation,
  };
}

/**
 * The object browser of one bucket: walks prefixes as if they were folders,
 * pages through long listings, uploads, downloads, deletes, and shows what is
 * known about an object - in the grid, under the row of the object, and of
 * as many objects at a time as are opened.
 *
 * The uploads are the console's, not this screen's: the form hands the files
 * over, and they go on when another screen is shown. What is shown here of
 * them is how the uploads into this bucket stand - the same on coming back.
 * So are the deletions of several objects - of those ticked, and of every
 * object of the bucket - and so is what is shown of them.
 *
 * Above it all, the details of the bucket, read again when an upload into
 * it or a deletion of its objects is over.
 */
export function ObjectsScreen({ bucket, prefix, open: openKey, passwordSession = false }: ObjectsScreenProps) {
  // The continuation tokens of the pages of a search reached so far - that
  // of page 2 first; the first page has none - the page of it shown, from 0,
  // and how many pages it has once a page without a next one was shown
  // (PLAN BE.2). A search keeps its own pages.
  const [searchTrail, setSearchTrail] = useState<string[]>([]);
  const [searchAt, setSearchAt] = useState(0);
  const [searchPages, setSearchPages] = useState<number | undefined>(undefined);
  // The page of rows of the level shown, from 0, and how many rows a page
  // has, as this browser keeps it (PLAN BA.2).
  const [viewPage, setViewPage] = useState(0);
  const [rowsPerPage, setRowsPerPage] = useState<RowsPerPage>(readRowsPerPage);
  const token = searchAt === 0 ? undefined : searchTrail[searchAt - 1];
  // A page typed or the last page asked for that is not read yet: the rows
  // of the level are read on until it is, or until the end (PLAN BE.2).
  const [goal, setGoal] = useState<PageGoal | null>(null);
  // Why the page asked for could not be gone to, once read on for.
  const [goalRefused, setGoalRefused] = useState<string | null>(null);
  // What is typed into the search field, and the search shown - null while
  // the folder is listed (PLAN AH.4).
  const [typed, setTyped] = useState('');
  const [sought, setSought] = useState<string | null>(null);
  const searchId = useId();
  // Whether a search is shown, for what deletions tell the screen.
  const searchingNow = useRef(false);
  useEffect(() => {
    searchingNow.current = sought !== null;
  }, [sought]);

  // A search nobody waits for any more is given up: the API runs one search
  // at a time for a caller.
  const load = useCallback(
    async (signal: AbortSignal): Promise<Shown | undefined> => {
      if (sought === null) {
        return undefined;
      }
      const found = await searchPage(
        { q: sought, bucket, prefix: prefix === '' ? undefined : prefix, continuation: token },
        signal,
      );
      return { page: pageOfSearch(found), found, at: searchAt, key: searchKeyOf(bucket, prefix, sought) };
    },
    [bucket, prefix, token, sought, searchAt],
  );
  const search = useLoad(load);
  // The objects and folders of the level, read 1000 a request as far as the
  // page shown needs (PLAN BA.2); nothing while a search is shown.
  const objectPages = useObjectPages(bucket, prefix, sought === null);
  const { reload: reloadSearch } = search;
  const { reload: reloadObjects } = objectPages;
  // How many times the list was read again: the counts of its rows are
  // asked for again with it (PLAN BC.3).
  const [countsRound, setCountsRound] = useState(0);
  // Reads the list shown again: the objects from their first page, or the search.
  const reload = useCallback(() => {
    reloadSearch();
    reloadObjects();
    setCountsRound((round) => round + 1);
  }, [reloadSearch, reloadObjects]);
  // Which search, and which page of it, a failure is of: it comes from the
  // read asked last, and is said only while that page is the one asked for
  // - never as that of another page on its way.
  const searchOf = `${searchKeyOf(bucket, prefix, sought)}\n${String(searchAt)}`;
  const [searchFailure, setSearchFailure] = useState<{ error: unknown; of: string } | null>(null);
  if (search.error !== (searchFailure?.error ?? null)) {
    setSearchFailure(search.error === null || search.error === undefined ? null : { error: search.error, of: searchOf });
  }
  const searchError = searchFailure !== null && searchFailure.of === searchOf ? searchFailure.error : null;
  const listing = {
    error: sought === null ? objectPages.error : searchError,
    loading: sought === null ? objectPages.loading : search.loading,
    reload,
  };
  // The sub-buckets of this level, empty or not (PLAN AO.1): at the top of
  // the bucket those of the first level, under `a/` those inside `a`. Who is
  // shown which is the API's to say; a level that cannot be a sub-bucket is
  // not asked about.
  const level = parentOfPrefix(prefix);
  const subBuckets = useSubBucketPages(bucket, '', BROWSER_SUB_BUCKET_PAGE, level ?? '', level !== undefined);
  // Every sub-bucket of the level is read by itself, a page after another,
  // up to BROWSER_SUB_BUCKET_PAGES_READ pages (PLAN AZ.1): one not yet read
  // would be shown as a plain folder, with no box to tick and no mark.
  const readOn = readsOn(subBuckets);
  const { loadMore: loadMoreSubs } = subBuckets;
  useEffect(() => {
    if (readOn) {
      loadMoreSubs();
    }
  }, [readOn, loadMoreSubs]);
  // How the sub-buckets of the level are read again, for what the deletions
  // tell, which are listened to once.
  const reloadSubBuckets = useRef(subBuckets.reload);
  useEffect(() => {
    reloadSubBuckets.current = subBuckets.reload;
  });
  // A search the API would not run - a regular expression it cannot read -
  // is said under the field, and what was shown before is not shown with it.
  const searchRefused =
    sought !== null && listing.error instanceof ApiError && listing.error.problem.status === 400;
  const listingRefused = listing.error instanceof ApiError && listing.error.problem.status === 403;
  const action = useAction();
  // The keys of the objects whose details are open, of this page. Several can
  // be: one compares objects by reading them side by side.
  const [open, setOpen] = useState<string[]>([]);
  // What was read of the objects of this page, kept for as long as the page
  // is shown: an object is asked about once, and again only when the listing
  // says that it was replaced.
  const [known, setKnown] = useState<ReadonlyMap<string, KnownDetails>>(() => new Map());
  // The ids of the regions the details are in start with this. They are made
  // of the place of the row, never of the key: a key holds any character.
  const detailsId = useId();
  const uploads = useUploads();
  const deletions = useDeletions();
  const deleting = useDeleting(bucket);
  const facts = useBucketFacts(bucket);
  // Whether files can be sent by email (PLAN AT.12): the API says so for the
  // deployment; whether this caller may send a file is said when they try.
  const sharing = useEmailSharing();
  // The object whose Email dialog is open, if one is.
  const [emailing, setEmailing] = useState<{ key: string; name: string; size: number } | null>(null);
  const stopEmailing = useCallback(() => {
    setEmailing(null);
  }, []);
  // Whether the password of "Delete all" is being checked: nothing else is
  // deleted meanwhile from here.
  const [checkingPassword, setCheckingPassword] = useState(false);
  // The deletion "Delete all" just began: the keyboard goes to its progress.
  const [focusDeletion, setFocusDeletion] = useState<string | null>(null);
  const focused = useCallback(() => {
    setFocusDeletion(null);
  }, []);
  const uploadForm = useRef<HTMLFormElement>(null);
  // The files chosen for upload. One file can be given any key; several go
  // under a prefix, each by its own name.
  const [files, setFiles] = useState<File[]>([]);
  const [key, setKey] = useState('');
  // The batch this form sent off and that is still on its way: until it is
  // over the form sends nothing more, so that the same files are not sent
  // twice by a second click.
  const submitted = useRef<string | null>(null);
  // The files that batch was made of, and the files that are chosen now: the
  // form is emptied when the batch is stored only if they are still the same.
  const submittedFiles = useRef<File[] | null>(null);
  const chosenFiles = useRef<File[]>(files);
  const [sending, setSending] = useState(false);
  // The tags every file of the next upload is given, as typed. They stay when
  // an upload is over: the next is likely to want the same.
  const [tagRows, setTagRows] = useState<TagRow[]>([]);
  // Whether files were ever chosen here: from then on the tags field reads
  // the bucket's tag rules.
  const [askRules, setAskRules] = useState(false);
  // Puts the keys the bucket's rules require in the rows, once they are read:
  // those required of the key typed - or of the prefix of several files - then.
  const putRequired = useCallback(
    (required: RequiredTag[]) => {
      setTagRows((rows) => withRequired(rows, required, key));
    },
    [key],
  );
  // The keys ticked for deletion, of this page.
  const [chosen, setChosen] = useState<string[]>([]);
  // The sub-buckets ticked (PLAN Goal AW), by their paths: deleted with
  // everything in them, and then removed.
  const [chosenSubs, setChosenSubs] = useState<string[]>([]);
  // The plain folders ticked (PLAN BA.1), by their prefixes: every object
  // under them deleted; no sub-bucket removed.
  const [chosenFolders, setChosenFolders] = useState<string[]>([]);

  const several = files.length > 1;
  // The files the API would refuse as larger than the session's upload limit
  // (or 5 GiB), said before anything is sent, and not sent (PLAN AM.7). The
  // API decides every upload; this only spares a request it would refuse.
  // The limit is the one the session named when the console was loaded; when
  // a chosen file is over it, the session is read again, so that a limit an
  // administrator raised since holds without a reload.
  const { limit: sessionLimit } = useUploadCeiling();
  const [readAgain, setReadAgain] = useState<{ bytes: number | undefined } | null>(null);
  const limit = readAgain === null ? sessionLimit : readAgain.bytes;
  const ceiling = uploadCeiling(limit);
  const tooLarge = files.filter((file) => file.size > ceiling);
  const anyTooLarge = tooLarge.length > 0;
  useEffect(() => {
    if (!anyTooLarge) {
      return undefined;
    }
    const given = new AbortController();
    unwrap(api.GET('/session', { signal: given.signal })).then(
      (identity) => {
        setReadAgain({ bytes: identity.max_upload_bytes });
      },
      () => undefined,
    );
    return () => {
      given.abort();
    };
  }, [files, anyTooLarge]);
  // What the last upload held back, said under the form after it is emptied.
  const [heldBack, setHeldBack] = useState<string | null>(null);

  // What the uploads tell this screen. A file stored under the prefix that
  // is shown belongs in the list, so the list is read again: when the batch
  // the file is of is over, and while files keep being stored a moment after
  // the first of them, once for all that were stored in it. A batch of which
  // a file was cancelled is read after too: the API may have stored the file
  // before it heard that it was given up. And when the batch this form sent
  // off is over, the form is free again - and empty, if every file of it was
  // stored and no other files were chosen meanwhile.
  useEffect(() => {
    // Whether something was stored that the list does not show yet.
    let behind = false;
    let later: ReturnType<typeof setTimeout> | undefined;
    const catchUp = () => {
      clearTimeout(later);
      later = undefined;
      if (behind) {
        behind = false;
        reload();
      }
    };
    const stopListening = uploads.listen((event) => {
      if (event.type === 'stored') {
        if (event.bucket === bucket && event.key.startsWith(prefix)) {
          behind = true;
          later ??= setTimeout(catchUp, RELOAD_EVERY_MS);
        }
        return;
      }
      if (event.bucket === bucket) {
        if (event.cancelled > 0) {
          behind = true;
        }
        catchUp();
      }
      if (event.batch === submitted.current) {
        const sent = submittedFiles.current;
        submitted.current = null;
        submittedFiles.current = null;
        setSending(false);
        // Files chosen while these were on their way are another choice:
        // it stays, with its key, for the next upload.
        if (event.stored === event.files && chosenFiles.current === sent) {
          uploadForm.current?.reset();
          chosenFiles.current = [];
          setFiles([]);
          setKey('');
        }
      }
    });
    return () => {
      stopListening();
      clearTimeout(later);
    };
  }, [uploads, bucket, prefix, reload]);

  // What the deletions tell this screen. An object that was deleted is no
  // longer ticked and its details close; the list is read again a moment
  // after objects under the prefix shown were deleted - once for all that
  // were deleted in that moment - and when a deletion of the bucket is over.
  useEffect(() => {
    let behind = false;
    let later: ReturnType<typeof setTimeout> | undefined;
    const catchUp = () => {
      clearTimeout(later);
      later = undefined;
      if (behind) {
        behind = false;
        reload();
      }
    };
    const stopListening = deletions.listen((event) => {
      if (event.bucket !== bucket) {
        return;
      }
      // The server deletes; the listing is read again now and then while
      // it does, and once it is over. A search is read again only then:
      // each would give up the one before, and could cost seconds.
      if (event.type === 'progress' && searchingNow.current) {
        return;
      }
      if (event.type === 'progress') {
        behind = true;
        later ??= setTimeout(catchUp, RELOAD_EVERY_MS);
        return;
      }
      // Its sub-buckets were removed, or some stay: the sub-buckets of the
      // level are read again, and those it was asked to remove are no
      // longer ticked - others ticked meanwhile stay ticked.
      const asked = event.subBuckets;
      if (asked !== undefined) {
        setChosenSubs((left) => (asked === 'all' ? [] : left.filter((path) => !asked.includes(path))));
        reloadSubBuckets.current();
      }
      const folders = event.folders;
      if (folders !== undefined) {
        setChosenFolders((left) => left.filter((folder) => !folders.includes(folder)));
      }
      const gone = event.keys;
      if (gone !== undefined) {
        setChosen((left) => left.filter((k) => !gone.includes(k)));
        setOpen((keys) => keys.filter((k) => !gone.includes(k)));
        setKnown((old) => new Map([...old].filter(([k]) => !gone.includes(k))));
      }
      behind = true;
      catchUp();
    });
    return () => {
      stopListening();
      clearTimeout(later);
    };
  }, [deletions, bucket, reload]);

  // Hands the files over to the console's uploads: they are sent a few at a
  // time, and go on whatever screen is shown.
  const upload = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const sendable = files.filter((file) => file.size <= ceiling);
    if (sendable.length === 0 || submitted.current !== null) {
      return;
    }
    submittedFiles.current = files;
    const tagging = taggingOf(tagsOf(tagRows));
    const names = tooLarge.map((file) => file.name);
    const reason = heldBackReason(limit);
    submitted.current = uploads.start(
      bucket,
      sendable.map((file) => ({
        file,
        key: several ? key + file.name : key,
        tagging: tagging === '' ? undefined : tagging,
      })),
      names.length === 0 ? undefined : { names, reason },
    );
    setHeldBack(names.length === 0 ? null : `Not sent: ${names.join(', ')}. ${reason}`);
    setSending(true);
  };

  // An object that was deleted has no details: its row closes.
  const forget = (objectKey: string) => {
    setOpen((keys) => keys.filter((k) => k !== objectKey));
    setKnown((old) => new Map([...old].filter(([k]) => k !== objectKey)));
  };

  const remove = (objectKey: string) => {
    void action.run(
      async () => {
        await unwrap(
          api.DELETE('/buckets/{bucket}/object', { params: { path: { bucket }, query: { key: objectKey } } }),
        );
        forget(objectKey);
        setChosen((left) => left.filter((k) => k !== objectKey));
        reload();
      },
      { done: `Deleted ${objectKey} from ${bucket}`, failed: `${objectKey} was not deleted from ${bucket}` },
    );
  };

  // Another page is another choice: what was ticked on the page left behind
  // is not carried along, where nobody can see it. Nor are the details that
  // were open on it.
  const leavePage = () => {
    setChosen([]);
    setChosenSubs([]);
    setChosenFolders([]);
    setOpen([]);
    setKnown(new Map());
  };
  // A search from its first page: its pages are those of another search.
  const restartSearch = () => {
    leavePage();
    setGoal(null);
    setGoalRefused(null);
    setSearchTrail([]);
    setSearchAt(0);
    setSearchPages(undefined);
  };
  // A page of a search reached before, from 0.
  const turnSearch = (at: number) => {
    leavePage();
    setSearchAt(at);
  };
  // The page of a search after the one shown, by the token it gave.
  const turnSearchOn = (next: string) => {
    leavePage();
    setSearchTrail((trail) => (trail[searchAt] === next ? trail : [...trail.slice(0, searchAt), next]));
    setSearchAt(searchAt + 1);
  };
  // A page of rows of the level (PLAN BA.2); what was read on for is given up.
  const turnView = (page: number) => {
    leavePage();
    setGoal(null);
    setGoalRefused(null);
    setViewPage(page);
  };
  // Another size of page: from the first page, and kept in this browser.
  const chooseRows = (rows: RowsPerPage) => {
    leavePage();
    setGoal(null);
    setGoalRefused(null);
    setViewPage(0);
    setRowsPerPage(rows);
    rememberRowsPerPage(rows);
  };

  const choose = (objectKey: string, on: boolean) => {
    setChosen((keys) => (on ? [...keys.filter((k) => k !== objectKey), objectKey] : keys.filter((k) => k !== objectKey)));
  };

  // Deletes what is ticked on the page shown - the keys the count and the
  // question name, and no others - one request an object, as the API has it,
  // several at once through the console's deletions. A refusal is counted
  // with its reason and the others go on. It goes on when another screen is
  // shown, and how it ended is said as a notice, here or not.
  const removeChosen = (keys: string[], subs: string[], folders: string[]) => {
    deletions.deleteKeys(bucket, keys, subs, folders);
  };

  const chooseSub = (path: string, on: boolean) => {
    setChosenSubs((paths) => (on ? [...paths.filter((p) => p !== path), path] : paths.filter((p) => p !== path)));
  };

  const chooseFolder = (folder: string, on: boolean) => {
    setChosenFolders((folders) => (on ? [...folders.filter((f) => f !== folder), folder] : folders.filter((f) => f !== folder)));
  };

  const toggleDetails = useCallback((objectKey: string) => {
    setOpen((keys) => (keys.includes(objectKey) ? keys.filter((k) => k !== objectKey) : [...keys, objectKey]));
  }, []);

  const closeDetails = useCallback((objectKey: string) => {
    setOpen((keys) => keys.filter((k) => k !== objectKey));
  }, []);

  const remember = useCallback((objectKey: string, stamp: string, metadata: ObjectMetadata) => {
    setKnown((old) => new Map(old).set(objectKey, { stamp, metadata }));
  }, []);

  // While a search is shown, only what it found is: never the folder's rows
  // of before it, while it runs or after it failed - nor the page of another
  // search, or another page of this one, while the page asked for is read
  // (PLAN BE.2): what is shown, counted and followed is the page asked for.
  const searchShown =
    sought === null ||
    searchRefused ||
    search.data === undefined ||
    search.data.key !== searchKeyOf(bucket, prefix, sought) ||
    search.data.at !== searchAt
      ? undefined
      : search.data;
  const found = searchShown?.found;
  const searchPending = sought !== null && searchShown === undefined && searchError === null;
  // The level as far as it is read (PLAN BA.2), while no search is shown.
  const read = sought === null ? objectPages.read : undefined;
  const { readMore: readMoreObjects } = objectPages;
  // The objects listed: of the level, or of the page of a search.
  const listedObjects = sought === null ? read?.objects : searchShown?.page.objects;
  // Whether there is a listing to show at all, of the level or of a search.
  const listedKnown = listedObjects !== undefined;
  // The token of the next page of a search, where one follows.
  const nextToken = searchShown?.page.truncated === true ? searchShown.page.next_continuation_token : undefined;
  // A page of a search with none after it is its last: from then on its
  // number of pages is known (PLAN BE.2).
  if (searchShown !== undefined && nextToken === undefined && searchPages !== searchAt + 1) {
    setSearchPages(searchAt + 1);
  } else if (searchShown !== undefined && nextToken !== undefined && searchPages !== undefined && searchAt + 1 >= searchPages) {
    // What was the last page has a next one now: the end is not known.
    setSearchPages(undefined);
  }
  // When the list was read again: the details of an object that is still in
  // it stay open, those of one that is gone close - and stay closed should a
  // key of that name come back.
  const [listed, setListed] = useState(listedObjects);
  if (listedObjects !== listed) {
    setListed(listedObjects);
    const there = new Set(listedObjects?.map((object) => object.key) ?? []);
    setOpen((keys) => keys.filter((k) => there.has(k)));
    setKnown((old) => new Map([...old].filter(([k]) => there.has(k))));
  }
  const objectsComplete = read !== undefined && read.next === undefined;
  const empty = objectsComplete && read.objects.length === 0 && read.prefixes.length === 0;
  // The sub-buckets of the level are listed above its folders and objects,
  // and not while a search is shown (PLAN AO.1). A folder that is one of
  // them is listed as it, once.
  const withSubBuckets = sought === null;
  // What the last read said: none while it failed - the rows of an earlier
  // read may be of sub-buckets that are gone - and the folders then are
  // those the listing has.
  const subBucketsRead = subBuckets.error === null ? (subBuckets.items ?? []) : [];
  const subBucketPrefixes = new Set(subBucketsRead.map((sub) => `${pathOf(sub)}${DELIMITER}`));
  const subBucketRows = withSubBuckets ? subBucketsRead : [];
  const folders = sought === null ? (read?.prefixes ?? []).filter((commonPrefix) => !subBucketPrefixes.has(commonPrefix)) : [];
  // Every row of the level, in the order they are shown: sub-buckets, then
  // folders, then objects (PLAN BA.2).
  const listedRows: Row[] = [
    ...subBucketRows.map((sub): Row => ({ kind: 'sub-bucket', sub, path: pathOf(sub) })),
    ...folders.map((commonPrefix): Row => ({ kind: 'folder', prefix: commonPrefix })),
    ...(listedObjects ?? []).map((object): Row => ({ kind: 'object', object })),
  ];
  const subBucketsFailed =
    withSubBuckets && subBuckets.error !== null && !noSubBucketsHere(subBuckets.error) ? subBuckets.error : null;
  const subBucketsPending = withSubBuckets && level !== undefined && subBuckets.loading;
  // Whether sub-buckets of the level are still on their way by themselves:
  // they fill the first rows, so objects are read on only once they are in.
  const subBucketsComing =
    withSubBuckets &&
    level !== undefined &&
    subBuckets.error === null &&
    (subBuckets.items === undefined || subBuckets.loadingMore || readOn);
  // Whether every row of the level is read: then the pages are counted.
  const allRead = objectsComplete && !subBucketsComing && !(subBuckets.error === null && subBuckets.more);
  // A column sorted (PLAN BM.3): over the whole level, never the pages read
  // so far. Pressing a heading reads the rest of the level - with progress
  // and Stop, at most MOST_ROWS_SORTED rows, else it says why - and, for the
  // Objects and Sub-buckets columns, the counts of every sub-bucket and
  // folder in batches; the rows are shown sorted only once all of that is
  // in. A search is sorted only once it is complete in one page. Dropped when
  // the level changes: the screen is made anew for every prefix.
  const [sortAsked, setSortAsked] = useState<Sort | null>(null);
  const [sortSaid, setSortSaid] = useState<string | null>(null);
  const byCount = sortAsked?.key === 'objects' || sortAsked?.key === 'subBuckets';
  const searchWhole = sought !== null && searchShown !== undefined && searchShown.found.complete && searchAt === 0;
  // The sub-buckets and folders of the level, as their rows name them - made
  // again only when what they are read from changes, not at every render.
  const countedSubs = subBuckets.error === null ? subBuckets.items : undefined;
  const readPrefixes = read?.prefixes;
  const containerPrefixes = useMemo((): readonly string[] => {
    if (!byCount || sought !== null || !allRead) {
      return [];
    }
    const subs = (countedSubs ?? []).map((sub) => `${pathOf(sub)}${DELIMITER}`);
    const taken = new Set(subs);
    return [...subs, ...(readPrefixes ?? []).filter((commonPrefix) => !taken.has(commonPrefix))];
  }, [byCount, sought, allRead, countedSubs, readPrefixes]);
  const sortCounts = usePrefixCounts(bucket, containerPrefixes, true);
  const { reload: reloadSortCounts } = sortCounts;
  // Whether the rest of the level is being read for the sort.
  const sortReading = sortAsked !== null && sought === null && !allRead;
  const refusal =
    sortAsked === null || sought !== null
      ? null
      : listedRows.length > MOST_ROWS_SORTED
        ? `This level has more than ${MOST_ROWS_SORTED.toLocaleString('en')} rows: it is not sorted, and keeps the listing's order. A search narrows it.`
        : !allRead && objectPages.error !== null
          ? "The level could not be read to its end, so it is not sorted: it keeps the listing's order."
          : !allRead && subBuckets.moreError !== null
            ? "The sub-buckets of this level could not all be read, so it is not sorted: it keeps the listing's order."
            : byCount && sortCounts.failed
              ? "The counts could not be read, so the rows are not sorted by them: they keep the listing's order."
              : null;
  if (refusal !== null) {
    setSortAsked(null);
    setSortSaid(refusal);
  }
  // The sub-buckets beyond those read by themselves are read for the sort too.
  const readsOnForSort =
    sortReading &&
    subBuckets.error === null &&
    subBuckets.items !== undefined &&
    subBuckets.more &&
    !subBuckets.reloading &&
    !subBuckets.loadingMore &&
    subBuckets.moreError === null &&
    !readOn;
  useEffect(() => {
    if (readsOnForSort) {
      loadMoreSubs();
    }
  }, [readsOnForSort, loadMoreSubs]);
  const sortReady = sought === null ? allRead && (!byCount || sortCounts.settled) : searchWhole;
  // Nothing is sorted in the render that refuses the sort: it is dropped.
  const sorted = refusal === null && sortAsked !== null && sortReady ? sortAsked : null;
  // The rows land sorted from the first page, with nothing ticked or open:
  // pages turned while the level was read were of the listing's order.
  const [wasSorted, setWasSorted] = useState(false);
  if ((sorted !== null) !== wasSorted) {
    setWasSorted(sorted !== null);
    if (sorted !== null) {
      leavePage();
      setViewPage(0);
    }
  }
  // The sizes a search said, by key: a result without one has none to sort by.
  const searchSizes = useMemo(
    () =>
      sought === null || searchShown === undefined
        ? undefined
        : new Map(searchShown.found.results.flatMap((r) => (r.kind === 'object' && r.key !== undefined ? [[r.key, r.size] as const] : []))),
    [sought, searchShown],
  );
  // Sorted once for what it is sorted from - up to MOST_ROWS_SORTED rows -
  // and not again at every render: a tick or a page turned sorts nothing.
  const sortInputs: readonly unknown[] = [
    sorted?.key,
    sorted?.direction,
    sought,
    listedObjects,
    read?.prefixes,
    subBuckets.items,
    subBuckets.error,
    sortCounts.counts,
    searchSizes,
  ];
  const [sortMemo, setSortMemo] = useState<{ inputs: readonly unknown[]; rows: Row[] } | null>(null);
  let rows = listedRows;
  if (sorted !== null) {
    if (sortMemo !== null && sortMemo.inputs.every((input, i) => input === sortInputs[i])) {
      rows = sortMemo.rows;
    } else {
      rows = sortRows(listedRows, sorted, (row) => sortValuesOf(row, prefix, sortCounts.counts, searchSizes));
      setSortMemo({ inputs: sortInputs, rows });
    }
  } else if (sortMemo !== null) {
    setSortMemo(null);
  }
  // Presses a heading: ascending, descending, then the listing's order; from the first page.
  const sortBy = (key: SortKey) => {
    leavePage();
    setGoal(null);
    setGoalRefused(null);
    setViewPage(0);
    setSortAsked(nextSort(sortAsked, key));
    setSortSaid(null);
  };
  const sortLabel = sortAsked === null ? '' : (columnsOf(true).find((column) => column.sort === sortAsked.key)?.label ?? '');
  // What is read out of the sort, politely, as it changes.
  const sortAnnounced =
    sorted !== null
      ? `Sorted by ${sortLabel}, ${sorted.direction}.`
      : sortAsked !== null && sought === null
        ? `Reading every row of this level to sort by ${sortLabel}.`
        : (sortSaid ?? '');
  // The object the address names (PLAN BB.4) is looked for among the rows,
  // read on as far as it takes, until it is found - its page is turned to
  // and its details open - or it is known not to be there: every object is
  // read, or the last one read comes after it (a listing is in key order),
  // and that is said. The sub-buckets come first: it is placed once they
  // are in.
  const [seeking, setSeeking] = useState(openKey);
  const [missing, setMissing] = useState<string | undefined>(undefined);
  if (seeking !== undefined && sought === null && !subBucketsComing) {
    const at = rows.findIndex((row) => row.kind === 'object' && row.object.key === seeking);
    const lastRead = read?.objects.at(-1)?.key;
    if (at >= 0) {
      setSeeking(undefined);
      setViewPage(pageOfRow(at, rowsPerPage));
      setOpen([seeking]);
    } else if (objectPages.error !== null) {
      setSeeking(undefined);
    } else if (objectsComplete || (lastRead !== undefined && sortsAfter(lastRead, seeking))) {
      setSeeking(undefined);
      setMissing(seeking);
    }
  }
  // The page of rows shown. A search shows the page it found whole.
  const viewRows: RowsPerPage = sought === null ? rowsPerPage : 'all';
  const shownPage = pageShownOf(viewPage, rows.length, viewRows, allRead);
  const { start, end } = boundsOf(shownPage, viewRows);
  const pageRows = rows.slice(start, end);
  const pageCount = pageCountOf(rows.length, viewRows);
  const hasNextView = viewRows !== 'all' && (rows.length > end || (sought === null && read !== undefined && !objectsComplete));
  // Whether nothing more of the level is read by itself: every object is
  // read and the sub-buckets that come by themselves are in. Sub-buckets
  // beyond those wait for "Load more sub-buckets".
  const readEnded = objectsComplete && !subBucketsComing;
  // How many pages the rows read make, and whether that is all there is to
  // know of the number of pages: every row is read, or nothing more is read
  // by itself.
  const pagesKnown = viewRows === 'all' || allRead || readEnded;
  // Past the last row a page asked for needs: Infinity for the last page.
  const goalEnd = goal === null ? 0 : 'last' in goal ? Number.POSITIVE_INFINITY : boundsOf(goal.page, viewRows).end;
  // A page asked for (PLAN BE.2) is turned to once its rows are read - all of
  // them, or as many as there are - and refused in words when the level
  // ends before it; a failed read gives it up, and says why as any read.
  if (goal !== null && sought === null) {
    if (objectPages.error !== null) {
      setGoal(null);
    } else if (!('last' in goal) && !subBucketsComing && rows.length >= goalEnd) {
      turnView(goal.page);
    } else if (readEnded) {
      const count = pageCountOf(rows.length, viewRows);
      if ('last' in goal) {
        turnView(count - 1);
      } else if (goal.page < count) {
        turnView(goal.page);
      } else {
        setGoal(null);
        setGoalRefused(refuseOutOf(goal.page + 1, count) ?? null);
      }
    }
  }
  // The objects are read on, 1000 a request, only as far as the page shown
  // needs - or as a page asked for does.
  const wantsMore =
    sought === null &&
    readsMoreObjects({
      rows: rows.length,
      // A sort reads the whole level, up to its bound and a row past it.
      end: sortReading && rows.length <= MOST_ROWS_SORTED ? Number.POSITIVE_INFINITY : Math.max(end, goalEnd),
      more: read?.next !== undefined,
      reading: objectPages.loading || objectPages.readingMore,
      failed: objectPages.error !== null,
      subBucketsComing,
      seeking: seeking !== undefined,
    });
  useEffect(() => {
    if (wantsMore) {
      readMoreObjects();
    }
  }, [wantsMore, readMoreObjects]);
  // How many objects and sub-buckets are under the sub-buckets and folders
  // of the page shown, asked for once the page is in - all of them in one
  // request - and under the level itself, all of it, for the total
  // (PLAN BC.3). Both are asked for again when the list is.
  const pageSettled =
    sought === null && !subBucketsComing && !objectPages.loading && !objectPages.readingMore && !wantsMore;
  const countedPrefixes = pageRows.flatMap((row) => containerPrefixOf(row) ?? []);
  // A sort by a count read them all: the page's are among them.
  const allCounted = byCount && sortCounts.counts !== undefined;
  const { counts: pageCounts, reload: reloadRowCounts } = usePrefixCounts(bucket, countedPrefixes, pageSettled && !allCounted);
  const rowCounts = allCounted ? sortCounts.counts : pageCounts;
  const { counts: levelCounts, reload: reloadLevelCounts } = usePrefixCounts(bucket, [prefix], sought === null);
  useEffect(() => {
    if (countsRound > 0) {
      reloadRowCounts();
      reloadLevelCounts();
      reloadSortCounts();
    }
  }, [countsRound, reloadRowCounts, reloadLevelCounts, reloadSortCounts]);
  const levelCount = sought === null ? levelCounts?.get(prefix) : undefined;

  // Refresh beside the bucket's name (PLAN BI.1): reads this bucket again -
  // its details and usage, the sub-buckets of the level, its folders and
  // objects from the first page (the page shown, the rows a page and the
  // folder stay), the counts of the page and, once opened, its
  // transformations - and nothing of another bucket. It reads until each
  // part it waits for has another answer, figures or a failure; a failure
  // is said where each part says it.
  const [refreshRound, setRefreshRound] = useState(0);
  const [refreshedFrom, setRefreshedFrom] = useState<RefreshedFrom | null>(null);
  const refreshParts: RefreshedFrom = {
    // Counted by answers: a bucket not in the caller's list is undefined before and after.
    bucket: [facts.bucket.answers, facts.bucket.error],
    usage: [facts.usage.answers, facts.usage.error],
    listing: sought === null ? [objectPages.read, objectPages.error] : [search.data, search.error],
  };
  const refreshing =
    refreshedFrom !== null &&
    ((['bucket', 'usage', 'listing'] as const).some((part) => sameAnswer(refreshedFrom[part], refreshParts[part])) ||
      subBuckets.reloading);
  if (refreshedFrom !== null && !refreshing) {
    setRefreshedFrom(null);
  }
  const refreshBucket = () => {
    setRefreshedFrom(refreshParts);
    facts.bucket.reload();
    facts.usage.reload();
    if (level !== undefined) {
      subBuckets.reload();
    }
    reload();
    setRefreshRound((round) => round + 1);
  };
  // "Load more sub-buckets" stays where the sub-buckets end: on the page that holds their end.
  const subBucketsEnd = subBucketRows.length;
  const withMoreSubBuckets =
    withSubBuckets && subBuckets.error === null && subBucketsEnd <= end && (subBucketsEnd > start || start === 0);
  // Whether the table would have no row.
  const nothingShown = pageRows.length === 0 && !(withMoreSubBuckets && (subBuckets.more || subBuckets.moreError !== null));
  const nothingHere =
    sought === null && empty && rows.length === 0 && objectPages.error === null && !subBucketsPending;
  // Whether the bucket holds nothing to delete, as far as is known: its usage
  // counted no object to the end, or the top of it lists nothing.
  const bucketEmpty =
    (facts.usage.data?.complete === true && facts.usage.data.object_count === 0) || (prefix === '' && empty);
  // Everything under the prefix is no choice made from what a search found.
  const withDeleteAll = passwordSession && read !== undefined && !bucketEmpty && sought === null;
  const pageKeys = pageRows.flatMap((row) => (row.kind === 'object' ? [row.object.key] : []));
  const pageSubs = pageRows.flatMap((row) => (row.kind === 'sub-bucket' ? [row.path] : []));
  const pageFolders = pageRows.flatMap((row) => (row.kind === 'folder' ? [row.prefix] : []));
  // Only what is still on the page shown counts as chosen.
  const keysHere = new Set(pageKeys);
  const subsHere = new Set(pageSubs);
  const foldersHere = new Set(pageFolders);
  const selected = chosen.filter((k) => keysHere.has(k));
  const selectedSubs = chosenSubs.filter((path) => subsHere.has(path));
  const selectedFolders = chosenFolders.filter((folder) => foldersHere.has(folder));
  const selectedKeys = new Set(selected);
  const selectedSubPaths = new Set(selectedSubs);
  const selectedFolderPrefixes = new Set(selectedFolders);
  const choices = pageRows.length;
  const selectedCount = selected.length + selectedSubs.length + selectedFolders.length;
  // "Select all on this page" ticks every row of the page shown - sub-buckets,
  // folders and objects - and unticks them all again (PLAN BA.1).
  const allChosen = choices > 0 && selectedCount === choices;
  const someChosen = selectedCount > 0 && !allChosen;
  // Whether the listing says who uploaded its objects and how often they were
  // downloaded. Whether the caller may see that is for the API to decide:
  // without it the columns are not there at all.
  const withAccess = sought === null ? read?.accessIncluded === true : searchShown?.page.access_included === true;
  const columns = columnsOf(withAccess);
  const sortable = sortableColumns(withAccess);

  // Where "Load more sub-buckets" goes among the rows of the page: where the sub-buckets end.
  const moreAt = Math.min(Math.max(subBucketsEnd - start, 0), pageRows.length);
  // The row of the table of one row of the level; `index` is its place on the page.
  const rowOf = (row: Row, index: number) => {
    if (row.kind === 'sub-bucket') {
      return (
        <SubBucketRow
          key={`sub-bucket ${row.path}`}
          bucket={bucket}
          path={row.path}
          name={row.sub.name}
          withAccess={withAccess}
          count={rowCounts?.get(`${row.path}${DELIMITER}`)}
          chosen={selectedSubPaths.has(row.path)}
          onChoose={chooseSub}
        />
      );
    }
    if (row.kind === 'folder') {
      return (
        <FolderRow
          key={`prefix ${row.prefix}`}
          bucket={bucket}
          commonPrefix={row.prefix}
          name={row.prefix.slice(prefix.length)}
          withAccess={withAccess}
          count={rowCounts?.get(row.prefix)}
          chosen={selectedFolderPrefixes.has(row.prefix)}
          onChoose={chooseFolder}
        />
      );
    }
    const { object } = row;
    return (
      <ObjectRow
        key={`object ${object.key}`}
        bucket={bucket}
        object={object}
        name={object.key.slice(prefix.length)}
        regionId={`${detailsId}-details-${String(index)}`}
        columns={columns.length}
        withAccess={withAccess}
        chosen={selectedKeys.has(object.key)}
        open={open.includes(object.key)}
        known={known.get(object.key)}
        busy={action.busy}
        onChoose={choose}
        onToggle={toggleDetails}
        onClose={closeDetails}
        onKnown={remember}
        onRemove={remove}
        onEmail={
          sharing?.enabled === true
            ? (objectKey, name, size) => {
                setEmailing({ key: objectKey, name, size });
              }
            : undefined
        }
      />
    );
  };

  // The pager, drawn above the list and below it from one state (PLAN BE.1):
  // the pages of rows of the level, or those of a search. "Last page" and a
  // page typed beyond what is read read on, 1000 objects a request, saying
  // so, and stop at the end (PLAN BE.2).
  const pagerOf = (place: PagerPlace) =>
    sought === null ? (
      <Pager
        place={place}
        page={shownPage + 1}
        pages={pagesKnown ? pageCount : undefined}
        says={allRead ? `Page ${String(shownPage + 1)} of ${String(pageCount)}` : `Page ${String(shownPage + 1)}`}
        hasNext={hasNextView && goal === null}
        onFirst={() => {
          turnView(0);
        }}
        onPrevious={() => {
          turnView(shownPage - 1);
        }}
        onNext={() => {
          turnView(shownPage + 1);
        }}
        onLast={
          viewRows === 'all' || goal !== null || (pagesKnown && shownPage === pageCount - 1)
            ? undefined
            : pagesKnown
              ? () => {
                  turnView(pageCount - 1);
                }
              : () => {
                  setGoalRefused(null);
                  setGoal({ last: true });
                }
        }
        refuse={(asked) => {
          if (pagesKnown) {
            return refuseOutOf(asked, pageCount);
          }
          // The end is not known: a page typed is read on for only as far
          // as TYPED_PAGE_READS further reads reach; Last page reads to the
          // end, and can be stopped.
          const further = TYPED_PAGE_READS * OBJECT_PAGE_LIMIT;
          // (Every row on one page is a known number of pages.)
          return (asked - 1) * viewRows >= rows.length + further
            ? `Page ${asked.toLocaleString('en')} is further than the ${further.toLocaleString('en')} objects read next; Last page reads to the end.`
            : undefined;
        }}
        onGo={(asked) => {
          const bounds = boundsOf(asked - 1, viewRows);
          if (pagesKnown || rows.length > bounds.start) {
            turnView(asked - 1);
            return;
          }
          setGoalRefused(null);
          setGoal({ page: asked - 1 });
        }}
        note={goal !== null ? 'Reading…' : (goalRefused ?? undefined)}
        noteAction={
          goal === null
            ? undefined
            : {
                name: 'Stop',
                title: 'Stop reading: stay on the page shown',
                onClick: () => {
                  setGoal(null);
                },
              }
        }
      >
        <RowsChoice rows={rowsPerPage} onChoose={chooseRows} />
      </Pager>
    ) : (
      <Pager
        place={place}
        page={searchAt + 1}
        pages={searchPages}
        hasNext={nextToken !== undefined}
        onFirst={() => {
          turnSearch(0);
        }}
        onPrevious={() => {
          turnSearch(searchAt - 1);
        }}
        onNext={() => {
          if (nextToken !== undefined) {
            turnSearchOn(nextToken);
          }
        }}
        onLast={
          searchPages !== undefined && searchAt + 1 < searchPages
            ? () => {
                turnSearch(searchPages - 1);
              }
            : undefined
        }
        refuse={(asked) =>
          searchPages !== undefined
            ? refuseOutOf(asked, searchPages)
            : refuseBeyondReached(asked, searchTrail.length + 1, searchAt === searchTrail.length && nextToken !== undefined)
        }
        onGo={(asked) => {
          if (asked - 1 <= searchTrail.length) {
            turnSearch(asked - 1);
          } else if (nextToken !== undefined) {
            turnSearchOn(nextToken);
          }
        }}
        busy={searchPending}
      />
    );

  return (
    <SubBucketsChanged.Provider value={subBuckets.reload}>
      <div className="bucket-heading">
        <h1>{bucket}</h1>
        <button
          type="button"
          className="btn btn-outline-secondary btn-sm"
          aria-label={`Refresh ${bucket}`}
          aria-busy={refreshing}
          disabled={refreshing}
          onClick={refreshBucket}
          title="Read this bucket again: its details, sub-buckets, folders and objects"
        >
          <i className="bi bi-arrow-clockwise" aria-hidden="true" /> <span className="btn-text">Refresh</span>
        </button>
      </div>
      <Breadcrumbs bucket={bucket} prefix={prefix} />
      {/* A listing refused is no failure: the caller may still upload, or make a sub-bucket (PLAN Goal U). */}
      <ProblemNotice error={action.error ?? (listingRefused || searchRefused ? null : listing.error)} />
      {/* Its details and its name transformations, tabs that drop down (PLAN BM.1), closed each time a bucket is browsed to. */}
      <BucketTabs key={bucket} bucket={bucket} facts={facts} round={refreshRound} />
      <NewSubBucket bucket={bucket} prefix={prefix} />

      <section className="card card-body panel" aria-labelledby="upload-object">
        <h2 id="upload-object">Upload an object</h2>
        <form className="form-row" ref={uploadForm} onSubmit={upload}>
          <label className="field">
            <span>File</span>
            <input
              className="form-control"
              name="file"
              type="file"
              multiple
              required
              onChange={(event) => {
                const chosen = Array.from(event.target.files ?? []);
                chosenFiles.current = chosen;
                setHeldBack(null);
                setFiles(chosen);
                if (chosen.length > 0) {
                  setAskRules(true);
                }
                const [only] = chosen;
                setKey(chosen.length === 1 && only !== undefined ? prefix + only.name : prefix);
              }}
            />
          </label>
          <label className="field field-wide">
            <span>{several ? 'Upload under this prefix' : 'Object key'}</span>
            <input
              className="form-control"
              name="key"
              required={!several}
              spellCheck={false}
              value={key}
              onChange={(event) => {
                setKey(event.target.value);
              }}
            />
          </label>
          <button type="submit" className="btn btn-primary" disabled={sending} title="Upload the chosen files to this bucket">
            <i className="bi bi-upload" aria-hidden="true" /> <span className="btn-text">Upload</span>
          </button>
        </form>
        {tooLarge.length === 0 ? null : <TooLargeFiles files={tooLarge} limit={limit} all={files.length} />}
        {heldBack === null || tooLarge.length > 0 ? null : <p className="form-hint upload-held-back">{heldBack}</p>}
        <UploadTags
          bucket={bucket}
          rows={tagRows}
          onRows={setTagRows}
          active={askRules}
          onRequired={putRequired}
          disabled={sending}
        />
        {several ? (
          <p className="form-hint">
            {files.length} files chosen: each is stored under the prefix by its own name, {UPLOADS_AT_ONCE} at a time. A
            file whose key already exists replaces it.
          </p>
        ) : null}
        <p className="form-hint">
          An upload goes on when you open another screen of the console, and the bar at the top says how it stands.
          Reloading or closing the page stops it.
        </p>
        <BucketUploads bucket={bucket} />
      </section>

      <section className="card card-body panel" aria-labelledby="object-list">
        <h2 id="object-list">Objects</h2>
        <form
          className="form-row object-search"
          role="search"
          aria-label="Object search"
          onSubmit={(event: FormEvent) => {
            event.preventDefault();
            const q = typed.trim();
            if (q === '') {
              return;
            }
            restartSearch();
            if (q === sought) {
              reloadSearch();
            }
            setSought(q);
          }}
        >
          <label className="field field-wide">
            <span>{prefix === '' ? `Search objects in ${bucket}` : `Search objects under ${prefix}`}</span>
            <input
              className="form-control"
              type="search"
              name="q"
              maxLength={256}
              autoCapitalize="none"
              autoComplete="off"
              spellCheck={false}
              aria-describedby={`${searchId}-hint`}
              value={typed}
              onChange={(event) => {
                setTyped(event.target.value);
              }}
            />
          </label>
          <button type="submit" className="btn btn-primary" disabled={typed.trim() === ''} title="Search the objects of this folder and the folders in it">
            <i className="bi bi-search" aria-hidden="true" /> <span className="btn-text">Search</span>
          </button>
          {sought === null ? null : (
            <button
              type="button"
              className="btn btn-outline-secondary"
              title="Show the folder again"
              onClick={() => {
                restartSearch();
                setTyped('');
                setSought(null);
              }}
            >
              <i className="bi bi-x-lg" aria-hidden="true" /> <span className="btn-text">Clear search</span>
            </button>
          )}
        </form>
        <p className="search-hint" id={`${searchId}-hint`}>
          <code>text</code> finds the names that contain it, whatever their case; <code>*.jpg</code> or{' '}
          <code>photo?.png</code> is a pattern for a whole name, where <code>*</code> is any run of characters and{' '}
          <code>?</code> exactly one; <code>rx:^2026-\d+</code> is a regular expression, case as written. Names are
          read below {prefix === '' ? 'the top of the bucket' : prefix}, the folders in it included.
        </p>
        {searchRefused ? <ProblemNotice error={listing.error} /> : null}
        {found === undefined ? null : (
          <p className="search-figures" role="status">
            {searchShown === undefined || searchShown.page.objects.length === 0
              ? found.complete
                ? 'Nothing found.'
                : 'Nothing found on this page; Next page searches on.'
              : `${searchShown.page.objects.length.toLocaleString('en')} found on this page${found.complete ? '' : '; Next page searches on'}.`}{' '}
            Examined {found.examined.toLocaleString('en')} {found.examined === 1 ? 'key' : 'keys'}, reading the search as{' '}
            {READ_AS[found.match]}.
          </p>
        )}
        {listing.loading || searchPending || (sought === null && objectPages.readingMore) ? <Loading /> : null}
        {listing.error !== null && listedKnown && !searchRefused ? (
          <p className="list-stale" role="status">
            The list could not be read again: what is shown is the last one that could.{' '}
            <button type="button" className="btn btn-outline-secondary btn-sm" onClick={listing.reload} title="Read the list of objects again">
              <i className="bi bi-arrow-clockwise" aria-hidden="true" /> <span className="btn-text">Reload</span>
            </button>
          </p>
        ) : null}
        {missing !== undefined && sought === null ? (
          <p className="list-stale" role="status">
            {missing.slice(prefix.length)} is not in this folder: it may have been deleted, or moved, since it was
            found.
          </p>
        ) : null}
        {nothingHere ? <p>There is nothing here.</p> : null}
        {subBucketsFailed === null ? null : <p className="form-hint">{subBucketsNote(subBucketsFailed)}</p>}
        {listingRefused && !listedKnown ? (
          <p role="status">You may not list the objects of this bucket. You can still upload, and make a sub-bucket, where you are allowed to.</p>
        ) : null}
        <BucketDeletions
          bucket={bucket}
          focusId={focusDeletion}
          onFocused={focused}
        />
        <p className="visually-hidden" aria-live="polite">
          {sortAnnounced}
        </p>
        {sortAsked !== null && sorted === null && sought === null ? (
          <p className="list-stale sort-progress">
            <progress className="upload-bar" aria-label={`Reading to sort by ${sortLabel}`} />{' '}
            {allRead
              ? `Counting under ${containerPrefixes.length.toLocaleString('en')} sub-buckets and folders to sort by ${sortLabel}…`
              : `Reading every row of this level to sort by ${sortLabel}: ${rows.length.toLocaleString('en')} read so far, at most ${MOST_ROWS_SORTED.toLocaleString('en')}.`}{' '}
            <button
              type="button"
              className="btn btn-outline-secondary btn-sm"
              title="Stop reading: the rows keep the listing's order"
              onClick={() => {
                setSortAsked(null);
                setSortSaid("Sorting stopped: the rows keep the listing's order.");
              }}
            >
              <i className="bi bi-stop-circle" aria-hidden="true" /> <span className="btn-text">Stop</span>
            </button>
          </p>
        ) : null}
        {sortAsked !== null && sought !== null && !searchWhole && searchShown !== undefined ? (
          <p className="list-stale" role="status">
            A search is sorted only once it is complete in one page: this one goes on over further pages, so its
            results keep the order they were found in.
          </p>
        ) : null}
        {/* Read out by the line above: shown here, not said twice. */}
        {sortSaid !== null && sortAsked === null ? <p className="list-stale">{sortSaid}</p> : null}
        {listedKnown ? pagerOf('top') : null}
        {listedKnown && (choices > 0 || withDeleteAll) ? (
          <div className="toolbar">
            {choices > 0 ? (
              <>
                <SelectAll
                  checked={allChosen}
                  mixed={someChosen}
                  onChange={(on) => {
                    setChosen(on ? pageKeys : []);
                    setChosenSubs(on ? pageSubs : []);
                    setChosenFolders(on ? pageFolders : []);
                  }}
                />
                <span className="toolbar-count" aria-live="polite">
                  {selectedCount} selected
                </span>
                <DeleteSelected
                  question={deleteQuestionOf(selected.length, selectedSubs.length, selectedFolders.length)}
                  subBuckets={selectedSubs.length}
                  folders={selectedFolders.length}
                  disabled={action.busy || deleting || checkingPassword || selectedCount === 0}
                  busy={action.busy || deleting}
                  onChecking={setCheckingPassword}
                  onConfirmed={() => {
                    removeChosen(selected, selectedSubs, selectedFolders);
                  }}
                />
              </>
            ) : (
              <span className="toolbar-count" />
            )}
            {withDeleteAll ? (
              <DeleteAll
                bucket={bucket}
                usage={facts.usage}
                disabled={deleting}
                onChecking={setCheckingPassword}
                onConfirmed={(expected, withSubBuckets) => {
                  setFocusDeletion(deletions.deleteAll(bucket, expected, withSubBuckets));
                }}
              />
            ) : null}
          </div>
        ) : null}
        {!nothingShown ? (
          <div className="table-responsive grid-scroll grid-scroll-details">
            <table className={`table table-hover align-middle grid grid-keep${withAccess ? ' grid-wide' : ''}`}>
              <thead>
                <tr>
                  {columns.map((column) => (
                    <th
                      key={column.label}
                      scope="col"
                      className={column.className}
                      aria-sort={sorted !== null && sorted.key === column.sort ? sorted.direction : undefined}
                    >
                      {column.hidden === true ? (
                        <span className="visually-hidden">{column.label}</span>
                      ) : column.sort !== undefined && sortable.includes(column.sort) ? (
                        <SortButton
                          label={column.label}
                          sortKey={column.sort}
                          asked={sortAsked}
                          sorted={sorted}
                          onSort={sortBy}
                        />
                      ) : (
                        column.label
                      )}
                    </th>
                  ))}
                </tr>
              </thead>
              <tbody>
                {pageRows.slice(0, moreAt).map((row, index) => rowOf(row, index))}
                {withMoreSubBuckets ? <MoreSubBuckets pages={subBuckets} columns={columns.length} /> : null}
                {pageRows.slice(moreAt).map((row, index) => rowOf(row, moreAt + index))}
              </tbody>
              {sought === null ? <LevelTotal count={levelCount} withAccess={withAccess} /> : null}
            </table>
          </div>
        ) : null}
        {pagerOf('bottom')}
      </section>
      {emailing !== null && sharing !== undefined ? (
        <EmailShareDialog
          bucket={bucket}
          objectKey={emailing.key}
          name={emailing.name}
          size={emailing.size}
          linkMinutes={sharing.link_ttl_minutes}
          maxObjectBytes={sharing.max_object_bytes}
          maxSharesPerDay={sharing.max_shares_per_day}
          senderEmailMasked={sharing.sender_email_masked}
          onClose={stopEmailing}
        />
      ) : null}
    </SubBucketsChanged.Provider>
  );
}

/**
 * Why files were held back (PLAN AM.7): over the caller's upload limit -
 * which an administrator may raise - or over the 5 GiB one upload through
 * the console may be, which nobody raises: an S3 client sends such an
 * object in parts.
 */
function heldBackReason(limit: number | undefined): string {
  return capIsSingleUpload(limit)
    ? 'One upload through the console is at most 5 GiB: upload larger objects with an S3 client, which sends them in parts.'
    : `Your upload limit is ${formatSize(limit ?? 0)}: ask an administrator for a larger one.`;
}

/**
 * Says which of the chosen files are too large, before any is sent: they
 * are not sent (PLAN AM.7). The others are.
 */
function TooLargeFiles({ files, limit, all }: { files: File[]; limit: number | undefined; all: number }) {
  const [first] = files;
  const what = capIsSingleUpload(limit)
    ? 'larger than 5 GiB, the most one upload through the console can be'
    : `larger than your upload limit of ${formatSize(limit ?? 0)}`;
  return (
    <div className="alert alert-warning notice upload-too-large" role="status">
      <i className="bi bi-exclamation-triangle-fill" aria-hidden="true" />{' '}
      {files.length === 1 && first !== undefined
        ? `${first.name} (${formatSize(first.size)}) is ${what}: it will not be sent.`
        : `${String(files.length)} files are ${what} and will not be sent: ${files.map((file) => file.name).join(', ')}.`}
      {files.length < all ? ' The other files are sent as usual. ' : ' '}
      {capIsSingleUpload(limit)
        ? 'Upload larger objects with an S3 client, which sends them in parts.'
        : 'Choose smaller files, or ask an administrator for a larger limit.'}
    </div>
  );
}

/**
 * How the uploads into one bucket stand, whichever screen they were sent off
 * from and whatever prefix is shown: a tile a file, with what was stored and
 * what was not counted above them. It is a part of its own, so that the
 * progress of the files draws this again and not the whole screen.
 */
function BucketUploads({ bucket }: { bucket: string }) {
  const uploads = useUploads();
  const all = useUploadList();
  const mine = all.filter((upload) => upload.bucket === bucket);
  if (mine.length === 0) {
    return null;
  }
  const totals = totalsOf(mine);
  return (
    <>
      <p className="uploads-summary" role="status">
        <strong>
          {totals.stored} of {totals.files} stored
        </strong>
        {totals.failed > totals.undecided ? (
          <span className="uploads-failed"> · {totals.failed - totals.undecided} not stored</span>
        ) : null}
        {totals.undecided > 0 ? <span className="uploads-failed"> · {totals.undecided} not confirmed</span> : null}
        {totals.cancelled > 0 ? <span className="uploads-cancelled"> · {totals.cancelled} cancelled</span> : null}
        {totals.failed > 0 && totals.inFlight === 0 ? (
          <button
            type="button"
            className="btn btn-outline-danger btn-sm"
            onClick={() => {
              uploads.retryFailed({ bucket });
            }}
            title="Send again the files that were not stored"
          >
            <i className="bi bi-arrow-repeat" aria-hidden="true" /> <span className="btn-text">Retry failed</span>
          </button>
        ) : null}
        {totals.inFlight > 0 ? null : (
          <button
            type="button"
            className="btn btn-outline-secondary btn-sm"
            onClick={() => {
              uploads.dismissFinished({ bucket });
            }}
            title="Clear the upload status"
          >
            <i className="bi bi-x-lg" aria-hidden="true" /> <span className="btn-text">Clear</span>
          </button>
        )}
      </p>
      <ul className="uploads" aria-label="Upload progress">
        {mine.map((upload) => (
          <UploadTile key={upload.id} upload={upload} barLabel={`Upload of ${upload.key}`} onCancel={uploads.cancel} />
        ))}
      </ul>
    </>
  );
}

/**
 * How the deletions of objects of one bucket stand, whichever screen they
 * were begun from: while one is on its way, how many of how many with a bar
 * and a button that cancels what has not begun; once it is over, what was
 * deleted, what was not and why, until that is cleared. It is a part of its
 * own, so that the progress draws this again and not the whole screen.
 */
interface BucketDeletionsProps {
  bucket: string;
  /** A deletion whose "Cancel deletion" is to have the keyboard, once it is shown. */
  focusId: string | null;
  /** Told once the keyboard was put there. */
  onFocused: () => void;
}

function BucketDeletions({ bucket, focusId, onFocused }: BucketDeletionsProps) {
  const deletions = useDeletions();
  const mine = useDeletionList().filter((deletion) => deletion.bucket === bucket);
  const cancelButtons = useRef(new Map<string, HTMLButtonElement>());
  useEffect(() => {
    if (focusId !== null) {
      cancelButtons.current.get(focusId)?.focus();
      onFocused();
    }
  }, [focusId, onFocused]);
  if (mine.length === 0) {
    return null;
  }
  const running = mine.filter((deletion) => deletion.running);
  const over = mine.filter((deletion) => !deletion.running);
  return (
    <div className="deletions">
      {/* What is read out: that objects are being deleted, and none of the
          figures that change as they are - those are for the eye. */}
      <p className="visually-hidden" aria-live="polite">
        {running.length > 0 ? `Deleting objects from ${bucket}.` : ''}
      </p>
      {running.map((deletion) => {
        const total = totalOf(deletion);
        return (
          <p key={deletion.id} className="uploads-summary">
            <strong>{progressLineOf(deletion, false)}</strong>
            <progress
              className="upload-bar deletions-bar"
              aria-label={`Deletion from ${bucket}`}
              value={total.count === 0 ? 0 : Math.min(1, doneOf(deletion) / total.count)}
              max={1}
            />
            <button
              ref={(button) => {
                if (button === null) {
                  cancelButtons.current.delete(deletion.id);
                } else {
                  cancelButtons.current.set(deletion.id, button);
                }
              }}
              type="button"
              className="btn btn-outline-danger btn-sm"
              disabled={deletion.cancelled}
              onClick={() => {
                deletions.cancel(deletion.id);
              }}
              title="Stop deleting: what has not begun is not sent, what is on its way is answered and counted"
            >
              <i className="bi bi-stop-circle" aria-hidden="true" /> <span className="btn-text">Cancel deletion</span>
            </button>
          </p>
        );
      })}
      {over.map((deletion) => {
        const outcome = outcomeOf(deletion);
        return (
          <div
            key={deletion.id}
            className={`alert notice ${outcome.kind === 'error' ? 'alert-danger' : outcome.kind === 'success' ? 'alert-success' : 'alert-info'}`}
            role={outcome.kind === 'error' ? 'alert' : 'status'}
          >
            <p className="notice-title">{outcome.title}</p>
            {outcome.detail === undefined ? null : <p>{outcome.detail}</p>}
          </div>
        );
      })}
      {over.length > 0 ? (
        <button
          type="button"
          className="btn btn-outline-secondary btn-sm"
          onClick={() => {
            deletions.dismissFinished(bucket);
          }}
          title="Clear what is said of the deletions that are over"
        >
          <i className="bi bi-x-lg" aria-hidden="true" /> <span className="btn-text">Clear</span>
        </button>
      ) : null}
    </div>
  );
}

interface ObjectRowProps {
  /** The bucket the object is in. */
  bucket: string;
  /** The object, as the listing has it. */
  object: ObjectSummary;
  /** Its key below the prefix that is shown. */
  name: string;
  /** The id of the region its details are in when they are open. */
  regionId: string;
  /** How many columns the grid has: the details lie across all of them. */
  columns: number;
  /** Whether the grid says who uploaded its objects and how often they were downloaded. */
  withAccess: boolean;
  /** Whether the object is ticked. */
  chosen: boolean;
  /** Whether its details are open. */
  open: boolean;
  /** What was read of it before, if anything. */
  known: KnownDetails | undefined;
  /** True while a change is being carried out. */
  busy: boolean;
  /** Ticks the object, or not. */
  onChoose: (objectKey: string, on: boolean) => void;
  /** Opens its details, or closes them. */
  onToggle: (objectKey: string) => void;
  /** Closes its details. */
  onClose: (objectKey: string) => void;
  /** Keeps what was read of it. */
  onKnown: (objectKey: string, stamp: string, metadata: ObjectMetadata) => void;
  /** Deletes it. */
  onRemove: (objectKey: string) => void;
  /** Opens the dialog that sends it by email; undefined where files cannot be sent so (PLAN AT.12). */
  onEmail?: (objectKey: string, name: string, size: number) => void;
}

/**
 * The row of an object, and under it - when it is opened by the name or by
 * the details button - a row with everything that is known of the object,
 * across the whole grid. Opening it moves nothing: the page is not scrolled
 * and the keyboard stays on what opened it. Closing it from inside, with its
 * button or with Escape, puts the keyboard back there.
 */
function ObjectRow({
  bucket,
  object,
  name,
  regionId,
  columns,
  withAccess,
  chosen,
  open,
  known,
  busy,
  onChoose,
  onToggle,
  onClose,
  onKnown,
  onRemove,
  onEmail,
}: ObjectRowProps) {
  const nameButton = useRef<HTMLButtonElement>(null);
  const detailsButton = useRef<HTMLButtonElement>(null);
  // Which of the two opened the details: where the keyboard goes back to.
  const opener = useRef<'name' | 'details'>('name');
  const hint = open ? 'Hide details' : 'Show details';

  const toggle = (by: 'name' | 'details') => {
    opener.current = by;
    onToggle(object.key);
  };

  const close = () => {
    (opener.current === 'details' ? detailsButton : nameButton).current?.focus();
    onClose(object.key);
  };

  // Escape closes the details the keyboard is in - it is heard here only
  // when it is - and no others.
  const closeOnEscape = (event: KeyboardEvent<HTMLDivElement>) => {
    if (event.key === 'Escape' && !event.defaultPrevented) {
      event.stopPropagation();
      close();
    }
  };

  return (
    <>
      <tr className={chosen ? 'grid-chosen' : undefined}>
        <td className="grid-check">
          <input
            className="form-check-input"
            type="checkbox"
            aria-label={`Select ${name}`}
            checked={chosen}
            onChange={(event) => {
              onChoose(object.key, event.target.checked);
            }}
          />
        </td>
        <td data-label="Name">
          <button
            type="button"
            ref={nameButton}
            className="grid-name-toggle"
            aria-expanded={open}
            aria-controls={regionId}
            onClick={() => {
              toggle('name');
            }}
            title={hint}
          >
            <i className="bi bi-chevron-right grid-name-mark" aria-hidden="true" />
            {name === '' ? object.key : name}
          </button>
        </td>
        <td data-label="Size">{formatBytes(object.size)}</td>
        <td data-label="Last modified">{formatTime(object.last_modified)}</td>
        {/* An object is one object, and holds no sub-bucket (PLAN BC.3). */}
        <td data-label="Objects" className="grid-number">
          1
        </td>
        <td data-label="Sub-buckets" className="grid-number">
          0
        </td>
        {withAccess ? <AccessCells access={object.access} /> : null}
        <td data-label="Actions">
          <span className="d-flex flex-wrap gap-2">
            <a
              className="btn btn-outline-secondary"
              href={objectDownloadUrl(bucket, object.key)}
              download
              aria-label={`Download ${name}`}
              title="Download this object"
            >
              <i className="bi bi-download" aria-hidden="true" /> <span className="btn-text">Download</span>
            </a>
            {onEmail === undefined ? null : (
              <button
                type="button"
                className="btn btn-outline-secondary"
                aria-label={`Email ${name}`}
                aria-haspopup="dialog"
                title="Send this file by email: a one-time link and a one-time password"
                onClick={() => {
                  onEmail(object.key, name === '' ? object.key : name, object.size);
                }}
              >
                <i className="bi bi-envelope" aria-hidden="true" /> <span className="btn-text">Email</span>
              </button>
            )}
            <button
              type="button"
              ref={detailsButton}
              className={`btn btn-outline-secondary${open ? ' active' : ''}`}
              aria-label={`Details of ${name}`}
              aria-expanded={open}
              aria-controls={regionId}
              onClick={() => {
                toggle('details');
              }}
              title={hint}
            >
              <i className={open ? 'bi bi-info-circle-fill' : 'bi bi-info-circle'} aria-hidden="true" />{' '}
              <span className="btn-text">Details</span>
            </button>
            <ConfirmButton
              label="Delete"
              question={`Delete ${name}?`}
              disabled={busy}
              onConfirm={() => {
                onRemove(object.key);
              }}
            />
          </span>
        </td>
      </tr>
      {open ? (
        <tr className="grid-detail">
          <td colSpan={columns}>
            {/* Escape is heard on the region for the controls inside it: the
                region itself is not something to press. */}
            <div
              className="grid-detail-body"
              role="region"
              id={regionId}
              aria-label={`Details of ${object.key}`}
              onKeyDown={closeOnEscape}
            >
              <ObjectDetails bucket={bucket} object={object} known={known} onKnown={onKnown} />
              <div className="grid-detail-end">
                <button type="button" className="btn btn-outline-secondary" onClick={close} title="Close the details">
                  <i className="bi bi-x-lg" aria-hidden="true" /> <span className="btn-text">Close details</span>
                </button>
              </div>
            </div>
          </td>
        </tr>
      ) : null}
    </>
  );
}

interface ObjectDetailsProps {
  /** The bucket the object is in. */
  bucket: string;
  /** The object, as the listing has it. */
  object: ObjectSummary;
  /** What was read of it before, if anything. */
  known: KnownDetails | undefined;
  /** Keeps what is read of it. */
  onKnown: (objectKey: string, stamp: string, metadata: ObjectMetadata) => void;
}

/**
 * Everything that is known of one object: what it is, who uploaded and
 * downloaded it, and its tags. It is asked for when the details are first opened and when
 * the listing says the object was replaced, and not otherwise. That it is on
 * its way, and that it could not be had, is said here, in the row: the
 * details of one object failing are no failure of the screen, nor of the
 * details of another. Where the stored type is one the API may preview,
 * "Preview" is offered beside what is known.
 */
function ObjectDetails({ bucket, object, known, onKnown }: ObjectDetailsProps) {
  const objectKey = object.key;
  const stamp = stampOf(object);
  const fresh = known?.stamp === stamp;
  // How often it was asked for again after a failure.
  const [attempt, setAttempt] = useState(0);
  const [failure, setFailure] = useState<{ stamp: string; attempt: number; error: unknown } | null>(null);

  useEffect(() => {
    if (fresh) {
      return undefined;
    }
    let current = true;
    const abandoned = new AbortController();
    unwrap(
      api.GET('/buckets/{bucket}/object/metadata', {
        params: { path: { bucket }, query: { key: objectKey } },
        signal: abandoned.signal,
      }),
    ).then(
      (metadata) => {
        if (current) {
          onKnown(objectKey, stamp, metadata);
        }
      },
      (error: unknown) => {
        if (current) {
          setFailure({ stamp, attempt, error });
        }
      },
    );
    return () => {
      current = false;
      abandoned.abort();
    };
  }, [bucket, objectKey, stamp, attempt, fresh, onKnown]);

  if (known !== undefined && fresh) {
    const { metadata } = known;
    return (
      <>
        <div className="grid-detail-group">
          <h3>Object</h3>
          <dl className="facts">
            <dt>Bucket</dt>
            <dd>{metadata.bucket}</dd>
            <dt>Key</dt>
            <dd>{metadata.key}</dd>
            <dt>Size</dt>
            <dd>{metadata.size} bytes</dd>
            <dt>ETag</dt>
            <dd>
              <code>{metadata.etag}</code>
            </dd>
            <dt>Last modified</dt>
            <dd>{formatTime(metadata.last_modified)}</dd>
            <dt>Content type</dt>
            <dd>{metadata.content_type}</dd>
            <dt>Encryption</dt>
            <dd>{metadata.encryption}</dd>
            {/* Absent for a version no replication rule is about: then nothing is said. */}
            {metadata.replication_status === undefined ? null : (
              <>
                <dt>Replication</dt>
                <dd>
                  <span title={REPLICATION_STATUS_HINTS[metadata.replication_status]}>{metadata.replication_status}</span>
                </dd>
              </>
            )}
          </dl>
          {/* Offered from the type the API told; whether it is shown is the API's answer. */}
          {offersPreview(metadata.content_type) ? (
            <div className="grid-detail-actions">
              <PreviewButton bucket={metadata.bucket} objectKey={metadata.key} contentType={metadata.content_type} />
            </div>
          ) : null}
        </div>
        <div className="grid-detail-group">
          {/* Asked for again when the object was replaced: another upload has another uploader. */}
          <ObjectAccessFacts key={stamp} bucket={metadata.bucket} objectKey={metadata.key} />
        </div>
        <div className="grid-detail-group">
          {/* And another version has tags of its own. */}
          <ObjectTags key={stamp} bucket={metadata.bucket} objectKey={metadata.key} />
        </div>
      </>
    );
  }
  if (failure !== null && failure.stamp === stamp && failure.attempt === attempt) {
    return (
      <div className="grid-detail-group grid-detail-problem">
        <ProblemNotice error={failure.error} />
        <button
          type="button"
          className="btn btn-outline-secondary"
          onClick={() => {
            setAttempt((n) => n + 1);
          }}
          title="Ask for the details of this object again"
        >
          <i className="bi bi-arrow-clockwise" aria-hidden="true" /> <span className="btn-text">Try again</span>
        </button>
      </div>
    );
  }
  return (
    <div className="grid-detail-group">
      <Loading />
    </div>
  );
}

/**
 * The cells of a row of the grid that say who uploaded an object and how
 * often it was downloaded, worded as the details of the object word them.
 * They are empty for a folder, and for an object the API says nothing of.
 */
function AccessCells({ access }: { access: ObjectAccessSummary | undefined }) {
  if (access === undefined) {
    return (
      <>
        <td data-label="Uploaded by" />
        <td data-label="Uploaded" />
        <td data-label="Downloads" className="grid-number" />
        <td data-label="Copies" className="grid-number" />
        <td data-label="Last downloaded" />
      </>
    );
  }
  return (
    <>
      <td data-label="Uploaded by">{uploaderOf(access.uploaded_by)}</td>
      <td data-label="Uploaded">{formatTime(access.uploaded_at)}</td>
      <td data-label="Downloads" className="grid-number">
        {access.download_count}
      </td>
      <td data-label="Copies" className="grid-number">
        {access.copy_count}
      </td>
      <td data-label="Last downloaded">{lastDownloadOf(access.last_downloaded_at)}</td>
    </>
  );
}

/**
 * Who uploaded an object and who downloaded it, as the API tells it. Seeing
 * it takes a permission of its own: a refusal is said in one line, and is no
 * failure of the details above it.
 */
function ObjectAccessFacts({ bucket, objectKey }: { bucket: string; objectKey: string }) {
  const load = useCallback(
    () =>
      unwrap(
        api.GET('/buckets/{bucket}/object/access', {
          params: { path: { bucket }, query: { key: objectKey } },
        }),
      ),
    [bucket, objectKey],
  );
  const access = useLoad(load);
  // Several objects can be open at once: each heading has an id of its own.
  const headingId = useId();

  if (access.loading) {
    return <Loading />;
  }
  const record = access.data;
  if (access.error !== null || record === undefined) {
    const refused = access.error instanceof ApiError && access.error.problem.status === 403;
    return (
      <p className="form-hint object-access-note">
        {refused
          ? 'You may not see who accessed this object.'
          : `Who accessed this object could not be loaded: ${reasonOf(access.error, 'the request failed')}`}
      </p>
    );
  }
  return (
    <section className="object-access" aria-labelledby={headingId}>
      <h3 id={headingId}>Uploads and downloads</h3>
      <dl className="facts">
        <dt>Uploaded by</dt>
        <dd>{uploaderOf(record.uploaded_by)}</dd>
        <dt>Uploaded</dt>
        <dd>{formatTime(record.uploaded_at)}</dd>
        <dt>Downloads</dt>
        <dd>{record.download_count}</dd>
        <dt>Copies</dt>
        <dd>{record.copy_count}</dd>
        <dt>Last downloaded</dt>
        <dd>{lastDownloadOf(record.last_downloaded_at)}</dd>
      </dl>
      {record.readers.length > 0 ? (
        <div className="table-responsive">
          <table className="table table-hover align-middle grid">
            <caption className="object-access-caption">Downloaded by</caption>
            <thead>
              <tr>
                <th scope="col">Who</th>
                <th scope="col">Downloads</th>
                <th scope="col">Copies</th>
                <th scope="col">Last time</th>
              </tr>
            </thead>
            <tbody>
              {record.readers.map((reader) => (
                <tr key={`${reader.who} ${String(reader.presigned)}`}>
                  <td data-label="Who">
                    {reader.who}{' '}
                    {reader.presigned ? (
                      <span
                        className="badge text-bg-light"
                        title="Downloaded with a link this reader signed: whoever held the link, not necessarily the signer"
                      >
                        presigned link
                      </span>
                    ) : null}
                  </td>
                  <td data-label="Downloads">{reader.downloads}</td>
                  <td data-label="Copies">{reader.copies}</td>
                  <td data-label="Last time">{formatTime(reader.last_at)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : null}
      {record.other_readers > 0 ? (
        <p className="form-hint">
          and {record.other_readers} {record.other_readers === 1 ? 'other' : 'others'}, with {record.other_downloads}{' '}
          {record.other_downloads === 1 ? 'download' : 'downloads'} and {record.other_copies}{' '}
          {record.other_copies === 1 ? 'copy' : 'copies'} between them
        </p>
      ) : null}
      <p className="form-hint">
        These figures are counts kept as well as can be, not an audit trail: a download may be recorded up to half a
        minute or so after it was made, and a node that fails loses what it had counted and not yet recorded.
      </p>
    </section>
  );
}

/**
 * The question of "Delete selected": "Delete 3 objects?", "Delete 2
 * sub-buckets with everything in them?", "Delete 4 folders with everything
 * in them?", or several of them (PLAN Goal AW, BA.1). The folders are named
 * before the sub-buckets, whose words end the question.
 */
export function deleteQuestionOf(objects: number, subBuckets: number, folders = 0): string {
  const parts: string[] = [];
  if (objects > 0 || (subBuckets === 0 && folders === 0)) {
    parts.push(`${String(objects)} ${objects === 1 ? 'object' : 'objects'}`);
  }
  if (folders > 0) {
    parts.push(`${String(folders)} ${folders === 1 ? 'folder' : 'folders'} with everything in ${folders === 1 ? 'it' : 'them'}`);
  }
  if (subBuckets > 0) {
    parts.push(
      `${String(subBuckets)} ${subBuckets === 1 ? 'sub-bucket' : 'sub-buckets'} with everything in ${subBuckets === 1 ? 'it' : 'them'} - the sub-buckets inside included`,
    );
  }
  const last = parts.pop() ?? '';
  return `Delete ${parts.length === 0 ? last : `${parts.join(', ')} and ${last}`}?`;
}

/**
 * "Select all on this page" (PLAN BA.1): ticks every row of the page shown -
 * sub-buckets, folders and objects - and, ticked again, unticks them all.
 * Checked when every row is ticked, half-checked when some are.
 */
function SelectAll({ checked, mixed, onChange }: { checked: boolean; mixed: boolean; onChange: (on: boolean) => void }) {
  const box = useRef<HTMLInputElement>(null);
  useEffect(() => {
    if (box.current !== null) {
      box.current.indeterminate = mixed;
    }
  }, [mixed]);
  return (
    <label className="check">
      <input
        ref={box}
        className="form-check-input"
        type="checkbox"
        checked={checked}
        onChange={(event) => {
          onChange(event.target.checked);
        }}
      />
      <span>Select all on this page</span>
    </label>
  );
}

interface SortButtonProps {
  /** The words of the heading. */
  label: string;
  /** What the column is sorted by. */
  sortKey: SortKey;
  /** The sort asked for, shown or still being read for. */
  asked: Sort | null;
  /** The sort the rows are shown in, once everything it needs is read. */
  sorted: Sort | null;
  /** Presses the heading. */
  onSort: (key: SortKey) => void;
}

/**
 * The button of a sortable heading (PLAN BM.3): its words, and a mark of
 * which way the column is sorted - up for ascending, down for descending,
 * an hourglass while the level is read for it. Pressed, it sorts ascending,
 * then descending, then gives the listing's order back.
 */
function SortButton({ label, sortKey, asked, sorted, onSort }: SortButtonProps) {
  const icon =
    sorted?.key === sortKey
      ? sorted.direction === 'ascending'
        ? 'bi-arrow-up'
        : 'bi-arrow-down'
      : asked?.key === sortKey
        ? 'bi-hourglass-split'
        : 'bi-arrow-down-up grid-sort-idle';
  return (
    <button
      type="button"
      className="grid-sort"
      title={sortHintOf(label, asked, sortKey)}
      onClick={() => {
        onSort(sortKey);
      }}
    >
      {label}
      <i className={`bi ${icon}`} aria-hidden="true" />
    </button>
  );
}

/** The value of the choice of a size of page that reveals the field of a number. */
const ROWS_NUMBER = 'number';

/**
 * How many rows a page of the object browser has (PLAN BA.2): 50, 100,
 * 300, 500, 700, a number typed - a whole number from 1 to 10,000, used only
 * once it is one - or all of them.
 */
function RowsChoice({ rows, onChoose }: { rows: RowsPerPage; onChoose: (rows: RowsPerPage) => void }) {
  const hintId = useId();
  const preset = rows === 'all' ? 'all' : ROWS_CHOICES.includes(rows) ? String(rows) : ROWS_NUMBER;
  // The field of a number is shown while one is typed here, and wherever the
  // size is a number of none of the choices - chosen in the other pager too
  // (PLAN BE.1): it then shows that number until something is typed here.
  const [typingHere, setTypingHere] = useState(false);
  const [typedHere, setTypedHere] = useState<string | null>(null);
  const typing = typingHere || preset === ROWS_NUMBER;
  const typed = typedHere ?? (preset === ROWS_NUMBER ? String(rows) : '');
  const setTyping = (on: boolean) => {
    setTypingHere(on);
    if (!on) {
      setTypedHere(null);
    }
  };
  const setTyped = setTypedHere;
  // A size chosen in the other pager closes what was typed here.
  const [chosenHere, setChosenHere] = useState<RowsPerPage | null>(null);
  const [seenRows, setSeenRows] = useState(rows);
  if (rows !== seenRows) {
    setSeenRows(rows);
    if (chosenHere !== rows) {
      setTypingHere(false);
      setTypedHere(null);
    }
  }
  const chooseHere = (chosen: RowsPerPage) => {
    setChosenHere(chosen);
    onChoose(chosen);
  };
  const wrong = typing && rowsChoiceOf(typed) === undefined;
  return (
    <span className="pager-rows">
      <label>
        <span>Rows a page</span>
        <select
          className="form-select form-select-sm"
          value={typing ? ROWS_NUMBER : preset}
          onChange={(event) => {
            const value = event.target.value;
            if (value === ROWS_NUMBER) {
              setTyping(true);
              setTyped(rows === 'all' ? '' : String(rows));
              return;
            }
            setTyping(false);
            chooseHere(value === 'all' ? 'all' : Number(value));
          }}
        >
          {ROWS_CHOICES.map((n) => (
            <option key={n} value={String(n)}>
              {n}
            </option>
          ))}
          <option value={ROWS_NUMBER}>A number…</option>
          <option value="all">All</option>
        </select>
      </label>
      {typing ? (
        <>
          <label>
            <span className="visually-hidden">Number of rows a page</span>
            <input
              className="form-control form-control-sm"
              type="number"
              inputMode="numeric"
              min={1}
              max={MOST_ROWS_CHOSEN}
              step={1}
              value={typed}
              aria-invalid={wrong}
              aria-describedby={hintId}
              onChange={(event) => {
                const text = event.target.value;
                setTyped(text);
                const n = rowsChoiceOf(text);
                if (n !== undefined && n !== rows) {
                  chooseHere(n);
                }
              }}
            />
          </label>
          <span className="form-hint" id={hintId}>
            {wrong
              ? `A whole number from 1 to ${MOST_ROWS_CHOSEN.toLocaleString('en')}: the pages keep ${rows === 'all' ? 'every row' : `${rows.toLocaleString('en')} rows`} until then.`
              : `A whole number from 1 to ${MOST_ROWS_CHOSEN.toLocaleString('en')}.`}
          </span>
        </>
      ) : null}
    </span>
  );
}

interface FolderRowProps {
  /** The bucket it is a folder of. */
  bucket: string;
  /** Its whole prefix, as the listing has it: `a/b/`. */
  commonPrefix: string;
  /** Its name below the prefix shown: `b/`. */
  name: string;
  /** Whether the grid has the columns of who uploaded and downloaded. */
  withAccess: boolean;
  /** How many objects and sub-buckets are under it, once the API said (PLAN BC.3). */
  count: PrefixCount | undefined;
  /** Whether it is ticked. */
  chosen: boolean;
  /** Ticks it, or not, by its prefix. */
  onChoose: (commonPrefix: string, on: boolean) => void;
}

/**
 * The hint of the label "folder" of a plain folder named `name` (PLAN BF.1):
 * what it is, that it is no sub-bucket, and - when its name could never
 * name one - why.
 */
export function folderHint(name: string): string {
  const why = canNameSubBucket(name) ? '' : ' - a sub-bucket is named with lower-case letters, digits and hyphens';
  return `A folder: the names of objects that begin with ${name}${DELIMITER}. Not a sub-bucket${why}.`;
}

/**
 * The row of a plain folder of the level shown: a prefix objects are under
 * that is no sub-bucket. Opening it walks into the prefix. Ticked (PLAN
 * BA.1), "Delete selected" deletes every object under it; there is nothing
 * to remove after them.
 */
function FolderRow({ bucket, commonPrefix, name, withAccess, count, chosen, onChoose }: FolderRowProps) {
  const bare = name.endsWith(DELIMITER) ? name.slice(0, -DELIMITER.length) : name;
  return (
    <tr className={chosen ? 'grid-chosen' : undefined}>
      <td className="grid-check">
        <input
          className="form-check-input"
          type="checkbox"
          aria-label={`Select folder ${bare}`}
          checked={chosen}
          onChange={(event) => {
            onChoose(commonPrefix, event.target.checked);
          }}
        />
      </td>
      <td data-label="Name">
        <a className="btn btn-link-row" href={routeHref(['buckets', bucket], { prefix: commonPrefix })} title="Open this folder">
          <i className="bi bi-folder" aria-hidden="true" />
          {name}
        </a>{' '}
        <span className="badge badge-folder" title={folderHint(bare)}>
          folder
        </span>
      </td>
      <td data-label="Size">-</td>
      <td data-label="Last modified">-</td>
      <CountCells count={count} />
      {withAccess ? <AccessCells access={undefined} /> : null}
      <td data-label="Actions">-</td>
    </tr>
  );
}

interface SubBucketRowProps {
  /** The bucket it is a sub-bucket of. */
  bucket: string;
  /** Its whole path: `a/b`. */
  path: string;
  /** Its name: the last segment of the path. */
  name: string;
  /** Whether the grid has the columns of who uploaded and downloaded. */
  withAccess: boolean;
  /** How many objects and sub-buckets are in it, once the API said (PLAN BC.3). */
  count: PrefixCount | undefined;
  /** Whether it is ticked. */
  chosen: boolean;
  /** Ticks it, or not, by its path. */
  onChoose: (path: string, on: boolean) => void;
}

/**
 * The row of a sub-bucket of the level shown (PLAN AO.1): a folder that is
 * there whether anything was stored under it or not, marked as a
 * sub-bucket. Opening it walks into its prefix as a folder's link does.
 * Ticked, "Delete selected" deletes everything in it and then removes it,
 * with the sub-buckets inside it (PLAN Goal AW).
 */
function SubBucketRow({ bucket, path, name, withAccess, count, chosen, onChoose }: SubBucketRowProps) {
  return (
    <tr className="grid-sub-bucket">
      <td className="grid-check">
        <input
          className="form-check-input"
          type="checkbox"
          aria-label={`Select sub-bucket ${name}`}
          checked={chosen}
          onChange={(event) => {
            onChoose(path, event.target.checked);
          }}
        />
      </td>
      <td data-label="Name">
        <a
          className="btn btn-link-row"
          href={routeHref(['buckets', bucket], { prefix: `${path}${DELIMITER}` })}
          title="Open this sub-bucket"
        >
          <i className="bi bi-folder-symlink" aria-hidden="true" />
          {name}
          {DELIMITER}
        </a>{' '}
        <span
          className="badge text-bg-light"
          title="A registered prefix with a policy of its own, listed even while nothing is stored in it. Tick it and Delete selected to delete everything in it and remove it."
        >
          sub-bucket
        </span>
      </td>
      <td data-label="Size">-</td>
      <td data-label="Last modified">-</td>
      <CountCells count={count} />
      {withAccess ? <AccessCells access={undefined} /> : null}
      <td data-label="Actions">-</td>
    </tr>
  );
}

/**
 * The cells of the Objects and the Sub-buckets columns of a sub-bucket or a
 * folder (PLAN BC.3): "12", "1,000+" where not all could be counted, "-"
 * where the caller may not list there, and nothing until the API said.
 */
function CountCells({ count }: { count: PrefixCount | undefined }) {
  return (
    <>
      <td data-label="Objects" className="grid-number" title={countHint('objects', count)}>
        {count === undefined ? '' : countLabel(count.objects, count.complete, count.refused === true)}
      </td>
      <td data-label="Sub-buckets" className="grid-number" title={countHint('sub-buckets', count)}>
        {count === undefined ? '' : countLabel(count.sub_buckets, count.complete, count.refused === true)}
      </td>
    </>
  );
}

/**
 * The foot of the grid of a level (PLAN BC.3): how many objects and
 * sub-buckets are under the level - all of it, not only the page shown -
 * under the Objects and the Sub-buckets columns.
 */
function LevelTotal({ count, withAccess }: { count: PrefixCount | undefined; withAccess: boolean }) {
  return (
    <tfoot>
      <tr className="grid-total">
        <th scope="row" colSpan={4} className="grid-total-label">
          Total in this level
        </th>
        <CountCells count={count} />
        <td colSpan={withAccess ? ACCESS_COLUMNS.length + 1 : 1} />
      </tr>
    </tfoot>
  );
}

/** How many sub-buckets of a level the object browser asks for at a time: the most the contract answers. */
export const BROWSER_SUB_BUCKET_PAGE = 1000;

/**
 * How many pages of the sub-buckets of a level the object browser reads by
 * itself (PLAN AZ.1), 10,000 names at most; beyond them "Load more
 * sub-buckets" reads the next page. A bound of asks, not of names: a caller
 * shown few of many may be answered few names a page.
 */
export const BROWSER_SUB_BUCKET_PAGES_READ = 10;

/**
 * Whether the object browser asks for the next page of the sub-buckets of a
 * level by itself: the first page is read and not being read again, more
 * follow, none is being asked for, the last ask did not fail (then "Load
 * more sub-buckets" tries again), and fewer than
 * BROWSER_SUB_BUCKET_PAGES_READ pages are read.
 */
export function readsOn(
  read: Pick<SubBucketPages, 'items' | 'more' | 'pages' | 'reloading' | 'loadingMore' | 'moreError'>,
): boolean {
  return (
    read.items !== undefined &&
    read.more &&
    !read.reloading &&
    !read.loadingMore &&
    read.moreError === null &&
    read.pages < BROWSER_SUB_BUCKET_PAGES_READ
  );
}

/**
 * The row under the sub-buckets of a level with "Load more" where another
 * page of them follows, and why the last ask for one failed. Nothing
 * otherwise.
 */
function MoreSubBuckets({ pages, columns }: { pages: SubBucketPages; columns: number }) {
  if (pages.items === undefined || (!pages.more && pages.moreError === null)) {
    return null;
  }
  return (
    <tr className="grid-sub-bucket-more">
      <td colSpan={columns}>
        {pages.moreError === null ? null : (
          <p className="form-hint">
            More sub-buckets could not be read ({reasonOf(pages.moreError, 'the request failed')}).
          </p>
        )}
        {pages.more ? (
          <button
            type="button"
            className="btn btn-outline-secondary btn-sm"
            disabled={pages.loadingMore}
            onClick={pages.loadMore}
            title="Show the next sub-buckets of this level"
          >
            <i className="bi bi-chevron-down" aria-hidden="true" />{' '}
            {/* Said in words, not as a bare chevron (PLAN AZ.2): the cells' buttons show only their icons. */}
            <span>{pages.loadingMore ? 'Loading…' : 'Load more sub-buckets'}</span>
          </button>
        ) : null}
      </td>
    </tr>
  );
}

function Breadcrumbs({ bucket, prefix }: { bucket: string; prefix: string }) {
  const parts = prefix.split(DELIMITER);
  if (parts.at(-1) === '') {
    parts.pop();
  }
  return (
    <nav aria-label="Prefix">
      <ol className="crumbs">
        <li>
          <a className="btn btn-outline-secondary btn-sm" href={routeHref(['buckets'])} title="Back to all buckets">
            <i className="bi bi-bucket" aria-hidden="true" />
            Buckets
          </a>
        </li>
        <li>
          <a
            className="btn btn-outline-secondary btn-sm"
            href={routeHref(['buckets', bucket])}
            title="The top of this bucket"
          >
            {bucket}
          </a>
        </li>
        {parts.map((part, index) => {
          const upTo = parts.slice(0, index + 1).join(DELIMITER) + DELIMITER;
          return (
            <li key={upTo}>
              <a
                className="btn btn-outline-secondary btn-sm"
                href={routeHref(['buckets', bucket], { prefix: upTo })}
                title="Go to this folder"
              >
                {part === '' ? DELIMITER : part}
              </a>
            </li>
          );
        })}
      </ol>
    </nav>
  );
}
