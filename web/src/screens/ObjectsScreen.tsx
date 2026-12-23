import { useCallback, useEffect, useId, useRef, useState, type FormEvent, type KeyboardEvent } from 'react';

import {
  api,
  ApiError,
  objectDownloadUrl,
  unwrap,
  type ObjectAccessSummary,
  type ObjectList,
  type ObjectMetadata,
  type RequiredTag,
  type SearchResults,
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
import { ProblemNotice } from '../ui/ProblemNotice';
import { reasonOf } from '../ui/reason';
import {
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
import { BucketDetails, useBucketFacts } from './BucketDetails';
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
}

// The columns that say who uploaded an object and how often it was
// downloaded: there only when the listing carries that.
const ACCESS_COLUMNS: readonly Column[] = [
  { label: 'Uploaded by' },
  { label: 'Uploaded' },
  { label: 'Downloads', className: 'grid-number' },
  { label: 'Copies', className: 'grid-number' },
  { label: 'Last downloaded' },
];

/**
 * The columns of the grid of objects. The headings are drawn from this, and
 * the details of an object, which lie across the whole grid, span as many
 * columns as it names.
 */
function columnsOf(withAccess: boolean): readonly Column[] {
  return [
    { label: 'Select', className: 'grid-check', hidden: true },
    { label: 'Name', className: 'grid-name' },
    { label: 'Size' },
    { label: 'Last modified' },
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

/** What the Objects table shows: a page of the folder, or of what a search found. */
interface Shown {
  page: ObjectList;
  /** The search, when the page is what it found. */
  found?: SearchResults;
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
export function ObjectsScreen({ bucket, prefix, passwordSession = false }: ObjectsScreenProps) {
  // The continuation tokens of the pages before this one and of this one; the
  // first page has none.
  const [tokens, setTokens] = useState<string[]>([]);
  const token = tokens.at(-1);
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
    async (signal: AbortSignal): Promise<Shown> => {
      if (sought !== null) {
        const found = await searchPage(
          { q: sought, bucket, prefix: prefix === '' ? undefined : prefix, continuation: token },
          signal,
        );
        return { page: pageOfSearch(found), found };
      }
      const page = await unwrap(
        api.GET('/buckets/{bucket}/objects', {
          params: {
            path: { bucket },
            query: {
              prefix: prefix === '' ? undefined : prefix,
              delimiter: DELIMITER,
              continuation_token: token,
              // Who uploaded each object and how often it was downloaded,
              // with the listing: the API says whether the caller may see it.
              access: true,
            },
          },
          signal,
        }),
      );
      return { page };
    },
    [bucket, prefix, token, sought],
  );
  const listing = useLoad(load);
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

  const several = files.length > 1;
  const { reload } = listing;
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
        listing.reload();
      },
      { done: `Deleted ${objectKey} from ${bucket}`, failed: `${objectKey} was not deleted from ${bucket}` },
    );
  };

  // Another page is another choice: what was ticked on the page left behind
  // is not carried along, where nobody can see it. Nor are the details that
  // were open on it.
  const turnTo = (pages: string[]) => {
    setChosen([]);
    setChosenSubs([]);
    setOpen([]);
    setKnown(new Map());
    setTokens(pages);
  };

  const choose = (objectKey: string, on: boolean) => {
    setChosen((keys) => (on ? [...keys.filter((k) => k !== objectKey), objectKey] : keys.filter((k) => k !== objectKey)));
  };

  // Deletes what is ticked on the page shown - the keys the count and the
  // question name, and no others - one request an object, as the API has it,
  // several at once through the console's deletions. A refusal is counted
  // with its reason and the others go on. It goes on when another screen is
  // shown, and how it ended is said as a notice, here or not.
  const removeChosen = (keys: string[], subs: string[]) => {
    deletions.deleteKeys(bucket, keys, subs);
  };

  const chooseSub = (path: string, on: boolean) => {
    setChosenSubs((paths) => (on ? [...paths.filter((p) => p !== path), path] : paths.filter((p) => p !== path)));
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
  // of before it, while it runs or after it failed.
  const shown = searchRefused || (sought !== null && listing.data?.found === undefined) ? undefined : listing.data;
  const page = shown?.page;
  const found = shown?.found;
  const searchPending = sought !== null && shown === undefined && listing.error === null;
  // When the list was read again: the details of an object that is still in
  // it stay open, those of one that is gone close - and stay closed should a
  // key of that name come back.
  const [listed, setListed] = useState(page);
  if (page !== listed) {
    setListed(page);
    const there = new Set(page?.objects.map((object) => object.key) ?? []);
    setOpen((keys) => keys.filter((k) => there.has(k)));
    setKnown((old) => new Map([...old].filter(([k]) => there.has(k))));
  }
  const nextToken = page?.truncated === true ? page.next_continuation_token : undefined;
  const empty = page !== undefined && page.objects.length === 0 && page.common_prefixes.length === 0;
  // The sub-buckets of the level are listed above its folders and objects,
  // on the first page of the folder and not while a search is shown (PLAN
  // AO.1). A folder that is one of them is listed as it, once - on every
  // page, so that the level names it once.
  const withSubBuckets = sought === null && tokens.length === 0;
  // What the last read said: none while it failed - the rows of an earlier
  // read may be of sub-buckets that are gone - and the folders then are
  // those the listing has.
  const subBucketsRead = subBuckets.error === null ? (subBuckets.items ?? []) : [];
  const subBucketPrefixes = new Set(subBucketsRead.map((sub) => `${pathOf(sub)}${DELIMITER}`));
  const subBucketRows = withSubBuckets ? subBucketsRead : [];
  const folders = page?.common_prefixes.filter((commonPrefix) => !subBucketPrefixes.has(commonPrefix)) ?? [];
  // Whether the table would have no row: a page whose only folders are
  // sub-buckets listed on the first page shows nothing on a later one.
  const nothingShown =
    (page === undefined || (page.objects.length === 0 && folders.length === 0)) && subBucketRows.length === 0;
  const subBucketsFailed =
    withSubBuckets && subBuckets.error !== null && !noSubBucketsHere(subBuckets.error) ? subBuckets.error : null;
  const subBucketsPending = withSubBuckets && level !== undefined && subBuckets.loading;
  // Whether the bucket holds nothing to delete, as far as is known: its usage
  // counted no object to the end, or the top of it lists nothing.
  const bucketEmpty =
    (facts.usage.data?.complete === true && facts.usage.data.object_count === 0) || (prefix === '' && empty);
  // Everything under the prefix is no choice made from what a search found.
  const withDeleteAll = passwordSession && page !== undefined && !bucketEmpty && sought === null;
  const pageKeys = page?.objects.map((object) => object.key) ?? [];
  // Only what is still on the page counts as chosen.
  const selected = chosen.filter((k) => pageKeys.includes(k));
  const subPaths = subBucketRows.map(pathOf);
  const selectedSubs = chosenSubs.filter((path) => subPaths.includes(path));
  const choices = pageKeys.length + subPaths.length;
  const selectedCount = selected.length + selectedSubs.length;
  // "Select all on this page" ticks the objects; a sub-bucket, deleted
  // with everything in it, is ticked one at a time (PLAN Goal AW).
  const allChosen = pageKeys.length > 0 && selected.length === pageKeys.length;
  // Whether the listing says who uploaded its objects and how often they were
  // downloaded. Whether the caller may see that is for the API to decide:
  // without it the columns are not there at all.
  const withAccess = page?.access_included === true;
  const columns = columnsOf(withAccess);

  return (
    <SubBucketsChanged.Provider value={subBuckets.reload}>
      <h1>{bucket}</h1>
      <Breadcrumbs bucket={bucket} prefix={prefix} />
      {/* A listing refused is no failure: the caller may still upload, or make a sub-bucket (PLAN Goal U). */}
      <ProblemNotice error={action.error ?? (listingRefused || searchRefused ? null : listing.error)} />
      {/* Folded each time a bucket is browsed to: a page of its own per bucket. */}
      <BucketDetails key={bucket} bucket={bucket} facts={facts} startFolded />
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
            turnTo([]);
            if (q === sought) {
              listing.reload();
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
                turnTo([]);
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
            {page === undefined || page.objects.length === 0
              ? found.complete
                ? 'Nothing found.'
                : 'Nothing found on this page; Next page searches on.'
              : `${page.objects.length.toLocaleString('en')} found on this page${found.complete ? '' : '; Next page searches on'}.`}{' '}
            Examined {found.examined.toLocaleString('en')} {found.examined === 1 ? 'key' : 'keys'}, reading the search as{' '}
            {READ_AS[found.match]}.
          </p>
        )}
        {listing.loading || searchPending ? <Loading /> : null}
        {listing.error !== null && page !== undefined && !searchRefused ? (
          <p className="list-stale" role="status">
            The list could not be read again: what is shown is the last one that could.{' '}
            <button type="button" className="btn btn-outline-secondary btn-sm" onClick={listing.reload} title="Read the list of objects again">
              <i className="bi bi-arrow-clockwise" aria-hidden="true" /> <span className="btn-text">Reload</span>
            </button>
          </p>
        ) : null}
        {page !== undefined && nothingShown && listing.error === null && sought === null && !subBucketsPending ? (
          <p>There is nothing here.</p>
        ) : null}
        {subBucketsFailed === null ? null : <p className="form-hint">{subBucketsNote(subBucketsFailed)}</p>}
        {listingRefused && page === undefined ? (
          <p role="status">You may not list the objects of this bucket. You can still upload, and make a sub-bucket, where you are allowed to.</p>
        ) : null}
        <BucketDeletions
          bucket={bucket}
          focusId={focusDeletion}
          onFocused={focused}
        />
        {page !== undefined && (choices > 0 || withDeleteAll) ? (
          <div className="toolbar">
            {choices > 0 ? (
              <>
                <label className="check">
                  <input
                    className="form-check-input"
                    type="checkbox"
                    checked={allChosen}
                    disabled={pageKeys.length === 0}
                    onChange={(event) => {
                      setChosen(event.target.checked ? pageKeys : []);
                    }}
                  />
                  <span>Select all on this page</span>
                </label>
                <span className="toolbar-count" aria-live="polite">
                  {selectedCount} selected
                </span>
                <DeleteSelected
                  question={deleteQuestionOf(selected.length, selectedSubs.length)}
                  subBuckets={selectedSubs.length}
                  disabled={action.busy || deleting || checkingPassword || selectedCount === 0}
                  busy={action.busy || deleting}
                  onChecking={setCheckingPassword}
                  onConfirmed={() => {
                    removeChosen(selected, selectedSubs);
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
                    <th key={column.label} scope="col" className={column.className}>
                      {column.hidden === true ? <span className="visually-hidden">{column.label}</span> : column.label}
                    </th>
                  ))}
                </tr>
              </thead>
              <tbody>
                {subBucketRows.map((sub) => (
                  <SubBucketRow
                    key={`sub-bucket ${pathOf(sub)}`}
                    bucket={bucket}
                    path={pathOf(sub)}
                    name={sub.name}
                    withAccess={withAccess}
                    chosen={selectedSubs.includes(pathOf(sub))}
                    onChoose={chooseSub}
                  />
                ))}
                {withSubBuckets && subBuckets.error === null ? <MoreSubBuckets pages={subBuckets} columns={columns.length} /> : null}
                {folders.map((commonPrefix) => (
                  <tr key={`prefix ${commonPrefix}`}>
                    <td className="grid-check" />
                    <td data-label="Name">
                      <a
                        className="btn btn-link-row"
                        href={routeHref(['buckets', bucket], { prefix: commonPrefix })}
                        title="Open this folder"
                      >
                        <i className="bi bi-folder" aria-hidden="true" />
                        {commonPrefix.slice(prefix.length)}
                      </a>
                    </td>
                    <td data-label="Size">-</td>
                    <td data-label="Last modified">-</td>
                    {withAccess ? <AccessCells access={undefined} /> : null}
                    <td data-label="Actions">-</td>
                  </tr>
                ))}
                {page?.objects.map((object, index) => (
                  <ObjectRow
                    key={`object ${object.key}`}
                    bucket={bucket}
                    object={object}
                    name={object.key.slice(prefix.length)}
                    regionId={`${detailsId}-details-${String(index)}`}
                    columns={columns.length}
                    withAccess={withAccess}
                    chosen={selected.includes(object.key)}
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
                ))}
              </tbody>
            </table>
          </div>
        ) : null}
        <div className="pager">
          <button
            type="button"
            className="btn btn-outline-secondary"
            disabled={tokens.length === 0}
            onClick={() => {
              turnTo([]);
            }}
            title="Go to the first page"
          >
            <i className="bi bi-chevron-double-left" aria-hidden="true" /> <span className="btn-text">First page</span>
          </button>
          <button
            type="button"
            className="btn btn-outline-secondary"
            disabled={tokens.length === 0}
            onClick={() => {
              turnTo(tokens.slice(0, -1));
            }}
            title="Go to the page before"
          >
            <i className="bi bi-chevron-left" aria-hidden="true" /> <span className="btn-text">Previous page</span>
          </button>
          <button
            type="button"
            className="btn btn-outline-secondary"
            disabled={nextToken === undefined}
            onClick={() => {
              if (nextToken !== undefined) {
                turnTo([...tokens, nextToken]);
              }
            }}
            title="Go to the next page"
          >
            <i className="bi bi-chevron-right" aria-hidden="true" /> <span className="btn-text">Next page</span>
          </button>
          <span>Page {tokens.length + 1}</span>
        </div>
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
 * sub-buckets with everything in them?", or both (PLAN Goal AW).
 */
export function deleteQuestionOf(objects: number, subBuckets: number): string {
  const parts: string[] = [];
  if (objects > 0 || subBuckets === 0) {
    parts.push(`${String(objects)} ${objects === 1 ? 'object' : 'objects'}`);
  }
  if (subBuckets > 0) {
    parts.push(
      `${String(subBuckets)} ${subBuckets === 1 ? 'sub-bucket' : 'sub-buckets'} with everything in ${subBuckets === 1 ? 'it' : 'them'} - the sub-buckets inside included`,
    );
  }
  return `Delete ${parts.join(' and ')}?`;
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
function SubBucketRow({ bucket, path, name, withAccess, chosen, onChoose }: SubBucketRowProps) {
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
      {withAccess ? <AccessCells access={undefined} /> : null}
      <td data-label="Actions">-</td>
    </tr>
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
