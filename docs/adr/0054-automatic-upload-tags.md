# ADR-0054: Automatic tags of an upload - original_filepath, original_clientuploadip, filetype

- **Status:** accepted (as built 2026-12-24, PLAN BL.7; Goal BL). Built in BL.1 to BL.6
  as "As built" says; the gate of BL.7 (`make check`, s3-compat, chaos) is pending. The
  choices below are defaults on the stricter reading until Albie answers open questions
  123 to 130 and 183 of the threat model. Behind a proxy, the address tag is right only
  when the deployment names its trusted proxies (`CACTUSFS_TRUSTED_PROXIES`; PLAN BL.8,
  pending Albie for cactusfs-only).
- **Deciders:** Albie (the goal), Claude (the design).
- **Builds on:** ADR-0006 (the single authorizer, the audit trail), ADR-0018 (tags, the
  bucket's tag rules and the catalogue), ADR-0028 (the signatures of `preview`),
  ADR-0051 item 12 (the trusted proxies of the admin listener, `ClientAddresses`),
  ADR-0052 item 6 (`original_filename`, a lineage tag).
- **Amends:** ADR-0018 (three keys reserved on every path, exempt from `lowercase` and
  `catalogue_only`) and ADR-0052 (a copy carries the automatic tags as lineage beside
  `original_filename`).
- **No metadata level, no Raft entry change:** tags stay the map they are on a version.

## Context

Albie, 2026-12-24: "i also want you to add another tag called original_filepath and i need
the full path of the file being uploaded, i also want o original_clienuploadip which must
be the client ip address" and "add a tag called filetype which can be binary, image,
json, xml, csv, excel, doc, pdf etc."

1. An upload carries the tags its client gives (`X-CactusFS-Tagging` on the admin API's
   `putObject`, `x-amz-tagging` on S3), at most 10 (`object.MaxObjectTags`), each value
   at most 256 characters of letters, digits, spaces and `+ - = . _ : / @`
   (`object.ValidateTagValue`). Nothing the server knows is a tag today, except
   `original_filename` on a transformation's copy (ADR-0052).
2. The admin API already decides the client's address once per request:
   `adminapi.ClientAddresses.Of` (the TCP peer, or the header of a trusted proxy,
   ADR-0051 item 12) becomes `iam.Session.SourceIP` of the principal (`handler.go`).
3. A browser does not give a page the full path of a chosen file: `File.name` is the
   name, and `File.webkitRelativePath` is the path below a folder the user picked.
4. `internal/domain/preview` already reads signatures from an object's first 4 KiB
   (`HeadSize`), unexported.

## Decision

1. **Where.** Every upload through the admin API's `putObject` - the console, and an API
   client with a key. Not S3 `PutObject`, `CompleteMultipartUpload` or `CopyObject`: S3
   clients and the compatibility suite expect `GetObjectTagging` to answer exactly the
   tags they set (open question 124 asks whether a bucket setting should add them on S3
   too). `PutInput.Automatic` is nil for S3, so the use case knows which path it serves
   without an adapter deciding a rule.
2. **The keys** are `original_filepath`, `original_clientuploadip` and `filetype`
   (`object.AutomaticTagKeys`, `object.IsAutomaticTag`). Albie wrote
   "original_clienuploadip"; the spelling with "client" is the default (open question
   123), and changing it after the first release would leave two keys in stored data.
3. **Reserved on every path.** A client that gives one of the three keys, in any case, is
   refused 400 `InvalidTag` ("set by the store"): `X-CactusFS-Tagging`,
   `PUT /object/tags`, S3 `x-amz-tagging`, `PutObjectTagging`, `CreateMultipartUpload`,
   and `CopyObject` with `REPLACE` (as built: an unchanged echo is accepted, and
   `CreateMultipartUpload` leaves them out - "As built" items 6 and 11). Replacing the tag set (`SetTags`) or deleting it
   (`DeleteTags`) keeps them: the three are never a client's to change. Whether
   `cluster-admin` may change them is open question 128; the default is no one.
4. **Counted in S3's 10.** The automatic tags are tags: `GetObjectTagging` returns them
   and `x-amz-tagging-count` counts them. An upload with all three leaves room for 7 of
   the client's own (open question 129); more is refused with words that say so ("7 of
   your own: 3 are set by the store").
5. **Permissions.** None beyond `s3:PutObject`: the tags are the server's account of the
   upload, not the client's tagging, so `s3:PutObjectTagging` is not asked for them. A
   copy (`CopyObject` `COPY`, a transformation) carries them as lineage, as
   `original_filename` is carried (ADR-0052 item 6, `PutInput.lineageTag`), without
   `s3:PutObjectTagging` on the target; the source's other tags still need it.
6. **Bucket tag rules** (ADR-0018). `bucket.TagRules.CheckAutomatic` judges them apart:
   - exempt from `lowercase` (a path keeps its case; an IPv6 address is already lower
     case; a file type is);
   - exempt from `catalogue_only` (the catalogue is the client's vocabulary);
   - `required` judges them: a rule that requires `filetype`, or `filetype` of given
     values, is met by an admin upload whose type matches, and refuses every S3 upload
     (which neither gets the tag nor may set it).
7. **`original_filepath`** comes from the header `X-CactusFS-Original-Path`:
   percent-encoded UTF-8, at most 4096 bytes once decoded; a header that does not decode,
   or is not UTF-8, is 400 `InvalidArgument`. No header (or an empty one), no tag. The
   sanitizer (`object.OriginalPathTag`), in this order:
   1. backslashes become `/` (a Windows path reads as one);
   2. every character a tag may not hold (control characters included) becomes `_`;
   3. a value over 256 characters keeps its end: `.../` and its last 252 characters
      (the file name is the part most worth keeping).

   It is the client's word, never checked against anything: a browser sends
   `File.webkitRelativePath`, or `File.name` when there is none (open question 125 asks
   for a folder picker so that the path holds `folder/name`); an API client may send a
   full path, or anything. Whether the unsanitized path should also be kept, in user
   metadata, is open question 127 (default: no). The path is never a filesystem path of
   the store (CLAUDE.md §2): it is a string in a tag.
8. **`original_clientuploadip`** is `principal.Session.SourceIP` as `ClientAddresses.Of`
   decided it: the TCP peer, or - only when the peer is a trusted proxy - the address its
   header names. Never a header of the client's choosing. An unknown address, no tag.
   IPv6 is written canonical (`netip.Addr.String`, zone dropped); an IPv4-mapped IPv6
   address is written as IPv4. Both forms hold only tag characters (`:` and `.`).
9. **`filetype`** is decided by `filetype.Of(storedType, key, size, head)` in the new
   domain package `internal/domain/filetype`, from the first 4 KiB of the body, the stored
   type and the key's extension. The head is read by `ObjectService.put` after
   authorization and the upload limits, before the tags are judged, and given back in
   front of the rest of the body (`io.MultiReader`), so the bytes stored and the ETag do
   not change. A signature in the bytes wins; the type and the extension only refine
   (they cannot turn bytes of one kind into another). The signatures are those of
   `preview` (exported as `preview.Signature`) and the ones below. One of 15 values:

   | `filetype` | The bytes say | Refined by the type or the extension |
   |---|---|---|
   | `empty` | size 0 | - |
   | `image` | PNG, JPEG, GIF, WebP, BMP (`BM`), TIFF (`II*\0`, `MM\0*`), ICO (`00 00 01 00`), an ISO-BMFF `ftyp` of brand `avif`, `avis`, `heic`, `heix`, `mif1`, JPEG XL | UTF-8 text typed `image/svg+xml` or named `.svg` (SVG is an image here, though no preview shows it) |
   | `pdf` | `%PDF-` within the first 1024 bytes | - |
   | `doc` | an ODF zip whose first entry `mimetype` is `application/vnd.oasis.opendocument.text`; `{\rtf` | an OLE2 file (`D0 CF 11 E0 A1 B1 1A E1`) or a zip typed `application/msword`, `...wordprocessingml...` or named `.doc`, `.docx`, `.docm`, `.odt` |
   | `excel` | ODF `...spreadsheet` | OLE2 or zip typed `application/vnd.ms-excel`, `...spreadsheetml...` or named `.xls`, `.xlsx`, `.xlsm`, `.ods` |
   | `powerpoint` | ODF `...presentation` | OLE2 or zip typed `application/vnd.ms-powerpoint`, `...presentationml...` or named `.ppt`, `.pptx`, `.odp` |
   | `archive` | zip not refined, gzip, bzip2, xz, zstd, 7z, RAR, tar (`ustar` at 257) | - |
   | `audio` | ID3, an MPEG audio frame, `fLaC`, RIFF `WAVE`, an `ftyp` of brand `M4A ` | Ogg typed `audio/*` or not typed `video/*` |
   | `video` | an `ftyp` of brand `isom`, `iso2`, `mp41`, `mp42`, `qt  `, `3gp*`; RIFF `AVI `; EBML (`1A 45 DF A3`); FLV | Ogg typed `video/*` or named `.ogv` |
   | `json` | - | UTF-8 text typed `application/json` or `*+json`, or named `.json` |
   | `xml` | UTF-8 text beginning (after a BOM and space) with `<?xml` | UTF-8 text typed `*/xml` or `*+xml` (not SVG), or named `.xml` |
   | `html` | UTF-8 text beginning with `<!doctype html` or `<html` (any case) | UTF-8 text typed `text/html` or named `.html`, `.htm` |
   | `csv` | - | UTF-8 text typed `text/csv` or named `.csv` |
   | `text` | UTF-8 text (a BOM allowed, no NUL, a rune cut by the 4 KiB end allowed) not refined | - |
   | `binary` | anything else, an OLE2 file not refined among them | - |

   The table is ordered: the first row whose bytes match wins, and refinement applies
   only to bytes of the kind it names (OLE2 and zip into the three office kinds; UTF-8
   text into json, xml, html, csv, text; Ogg into audio or video). `filetype.Types()`
   lists the 15 values, which are the contract's enum `FileType`. The value is the store's
   judgement of the first 4 KiB, not a proof of what the whole file is.
10. **Idempotency.** The content of an upload's `Idempotency-Key` includes the original
    path, so the same key with another path is 422 `IdempotencyKeyReused`.
11. **Replicas keep them** (found while writing this ADR, not in PLAN BL). Replication
    to another site (ADR-0026) sends a version's tags through S3 `X-Amz-Tagging` and a
    later change through `PutObjectTagging` (`s3client`). The receiving site, at this
    release, takes the reserved keys from a replica request only (`PutInput.Replica`, and
    the tag changes of the replication service's principal), as the source's lineage:
    they are not computed again there, and every other S3 request keeps refusing them. A
    site of an older release stores them as ordinary tags. Without this, every replica
    of an admin upload would be refused `InvalidTag` and its target stalled.
12. **The console** sends `X-CactusFS-Original-Path:
    encodeURIComponent(file.webkitRelativePath || file.name)` on both ways of sending
    (Background Fetch and the page), lets an upload carry at most 7 tags of its own, says
    in words when a reserved key is typed, and shows the automatic tags of an object
    read-only, "set by CactusFS". Nothing is decided in the console.

## As built (PLAN BL.1 to BL.6, 2026-12-24)

Built as decided above, with these choices made while building; accepted as built at BL.7.

1. **No `CheckAutomatic`.** The automatic tags are judged apart inside
   `bucket.TagRules.Keep` (they are not lower-cased) and `Check` (`lowercase` and
   `catalogue_only` pass them, `required` judges them), so that every path - put, copy,
   `SetTags`, completion of a multipart upload - holds them alike without a second
   call to remember. The use case reads the catalogue only for tags of a client's own.
2. **The order of the head read.** On an admin upload the upload limit and the quota
   are asked before the head is read (on every other path they are asked after the
   tags, as before): a declared size over either is refused before a byte is read, so
   a client that asked `100-continue` is answered without being told to send. The head
   is read in a loop of reads; a body that fails within it hands its error to the
   write path, after the head, as it would have without automatic tags.
3. **Refusals.** The admin API answers a reserved key, too many tags of a client's own
   and a malformed `X-CactusFS-Original-Path` with 400 `InvalidArgument` (its code for
   every `ErrInvalidTag`); S3 answers `InvalidTag`.
4. **Copies.** `CopyObject` with `COPY` (and a transformation) carries the source's
   automatic tags without `s3:PutObjectTagging` on the target; reading them from the
   source still asks `s3:GetObjectTagging`, as for any tag carried (the stricter
   reading: they hold an address and a path). `REPLACE` takes the client's tags only,
   and the source's automatic tags are not carried but for those the client repeats
   (item 6).
5. **Replicas** (decision item 11 above): a replica's put (`PutInput.Replica`) and a replica's
   multipart upload (`ReplicaFrom`), both of which ask `s3:ReplicateObject`, take the
   reserved keys as the source's lineage. A later change sent by its source
   (`x-cactusfs-replica-source`, `LockInput.ReplicaSource`) is asked as
   `s3:PutObjectTagging`, like any change of tags, so the header alone makes nobody the
   source: `SetTags` takes the tag set as sent only when the caller also holds
   `s3:ReplicateObject` on the object (asked with `Authorizer.Allowed`, not recorded);
   from anyone else the change is a client's, judged as item 6 says and keeping the
   version's automatic tags (reviewer finding, 2026-12-24).
6. **Read, change, send back.** A client that reads an object's tags (they include the
   automatic ones), changes its own and sends the whole set back is not refused: an
   automatic tag repeated with the key and the value the version has
   (`object.RefuseAutomaticChanges`) is no change, and is dropped before the version's
   automatic tags are kept (`object.DropUnchangedAutomatic`). Another value, or an
   automatic key the version does not have, is refused. This holds for
   `PutObjectTagging` and `PUT /object/tags` (against the version changed) and for
   `CopyObject` `REPLACE` (against the source, whose repeated tags the copy then holds).
   `CreateMultipartUpload` is item 11.
7. **Order of the refusals.** A put asks `s3:PutObject` (and is audited when denied)
   before it judges a reserved key: who may not write is told 403, not 400.
8. **`X-CactusFS-Original-Path` once.** Given more than once, the request is refused
   400 by the generated parameter binding (it expects one value), and nothing is
   stored.
9. **`filetype` in detail** (`internal/domain/filetype`, fuzzed and property-tested):
   - two letters alone begin too much text, so BMP needs a known information-header
     size at byte 14, bzip2 the magic of a block or of the end after `BZh1`-`BZh9`, an
     icon at least one image (and an ISO-BMFF file whose first box is 256 bytes is not
     an icon), and an MPEG audio frame fields that are not reserved; AAC in ADTS is
     `audio`, and so is the `ftyp` brand `M4B `;
   - office refinement asks the stored type first, then the extension (an `.docx`
     stored as an Excel type is `excel`);
   - UTF-8 text is refined in this order: `<!doctype html` or `<html` (`html`); text
     that begins with `<` and is typed `image/svg+xml` or named `.svg` (`image`);
     `<?xml` (`xml`); then the stored type (json, xml, html, csv), then the extension.
     SVG thus needs markup: words named `.svg` are `text`;
   - a head that is the whole upload must end where a character ends; only a head cut
     at 4 KiB may end within one;
   - `%PDF-` makes `pdf` at the start (after whitespace); further in, within 1 KiB, only
     when the stored type or the extension says PDF or what comes before it is not UTF-8
     text - a note that quotes `%PDF-` is `text`;
   - `ID3` is audio only as an ID3v2 header (major version 2 to 4, revision not 0xFF, a
     syncsafe size), and `OggS` only with stream version 0 after it: text that begins
     with either word is text.
10. **What a browser gives.** No browser tells a page where a chosen file is on the
   user's disk. The console sends `encodeURIComponent(file.webkitRelativePath ||
   file.name)` on both ways of sending (Background Fetch and the page); its upload form
   picks files, not folders, so `webkitRelativePath` is empty there and the tag holds
   the file's name (open question 125 asks for a folder picker). The full path is the
   tag's only when an API client sends it. The console says, as the API does, that an
   upload gives at most 7 tags of its own and that a reserved key is the store's
   (words only: the server refuses), and shows the automatic tags of an object
   read-only, "set by CactusFS", outside the editor of its tags.
11. **A multipart upload leaves them out** (coordinator's decision, 2026-12-24; a
   reversible default, open question 183). `CreateMultipartUpload` (and every other way
   to `CreateUpload`) that is not a replica's has no version to compare the tags with,
   so the automatic tags it is given are dropped silently, not refused: a client never
   stores one, so nothing can be forged, and `aws s3 cp` or `aws s3 sync` of a large
   object uploaded through the management API - which sends the source's tags, read
   back, on `CreateMultipartUpload` - works, the copy holding its own tags without the
   lineage. An S3 multipart upload is given no automatic tag of its own. `PutObject`,
   `PutObjectTagging` and `PUT /object/tags` still refuse a changed or added one (item
   6). A later option: keep them as pending lineage when every part turns out to be
   an `UploadPartCopy` of one source version that holds exactly those values
   (`TestMultipartUploadsDropAutomaticTags`, app and s3api).

## Rolling upgrades

No record or Raft entry changes; a release with this ADR can be rolled back. During a
rolling upgrade:

- An older node ignores `X-CactusFS-Original-Path` and sets no automatic tag: an upload
  through it has none.
- An older node does not reserve the keys: through it, a client may set `filetype` or
  `original_clientuploadip` of its own choosing on an upload, or replace or delete the
  automatic tags with `PutObjectTagging` or `PUT /object/tags`. The tags are not
  tamper-proof until every node runs this release.
- Residual: a successful upload and a successful change of tags are not audit records
  (ADR-0006, "Audit completeness"; only refusals are), so such a change through an older
  node is not recorded. The version's `CreatedBy` names who uploaded it. The PLAN's
  sentence "the audit trail is the record" holds for refusals only.
- After a rollback the three keys are ordinary tags: kept, returned, and changeable by
  any client with `s3:PutObjectTagging`.

## Consequences

- Every admin upload carries up to three more tags, returned by `GetObjectTagging` to S3
  clients and replicated with the version (ADR-0026). The address and the path are
  personal data (open question 126): they are stored as tags are - in the clear in the
  metadata store (`state.db` and the Raft log; threat model, "Bucket names, keys or object
  metadata read from the metadata store", open question 6), visible to whoever may read
  the object's tags (`s3:GetObjectTagging`), and sent with replicated versions to the
  other site.
- A client of the admin API has 7 tags of its own, not 10, when all three apply. An
  existing script that sends 8 to 10 tags through `putObject` is refused after the
  upgrade.
- A transformation's copy of an admin upload carries the three tags and
  `original_filename`: 4 of the 10. A source with 7 tags of its own leaves no room for
  the copy, which is `rejected` (ADR-0052 item 6, one tag sooner than before).
- An S3 client that sets its own `filetype` (or one of the other two keys) is refused
  `InvalidTag` after the upgrade (open question 130). An object that already carries such
  a tag from before keeps it; replacing its tag set then keeps that tag too.
- A bucket rule that requires `filetype` makes the bucket an admin-upload bucket: every
  S3 upload into it is refused.
- One more read of at most 4 KiB per admin upload, from the body already arriving;
  nothing more is buffered or stored.

## Alternatives considered

- **The tags on every path, S3 included.** Refused by default: S3 clients and
  `test/s3compat` expect their own tag set back, and an S3 client with 10 tags would be
  refused. Kept open as a bucket setting (open question 124).
- **User metadata (`x-amz-meta-*`) instead of tags.** Albie asked for tags; metadata
  cannot be searched by the catalogue or required by a tag rule, and is read only by
  HEAD.
- **The client's address from `X-Forwarded-For` as sent.** Refused: any client could
  write any address. Only `ClientAddresses` decides it, as for the audit trail.
- **`filetype` from the stored type or the extension alone.** Refused: both are the
  client's word; bytes are harder to lie with. They refine only.
- **The tags outside the 10 (not counted).** Refused: S3 clients would read 13 tags,
  which S3 never answers, and a copy to another S3 deployment would be refused there.
- **A Raft-level reservation (a new entry field marking the tags immutable).** Needs a
  metadata level and a one-way release for what the use case can enforce; the
  rolling-upgrade window is the only gap it would close.

## Tests

- Domain: table tests of `filetype.Of` for every row of the table, its order, and every
  refinement that must not apply (a `.pdf` of PNG bytes is `image`; a `.json` of binary
  bytes is `binary`); `FuzzFileTypeOf` (never panics, always one of `Types()`, never
  reads past 4 KiB); `FuzzOriginalPathTag` (the result always passes
  `object.ValidateTagValue`, at most 256 characters, ends with the input's sanitized
  end); `CheckAutomatic` tables.
- Use cases (`internal/app/autotags_test.go`): `TestAutomaticTags` (each key, absent
  header, unknown address, the count with words, reserved keys refused on every path,
  SetTags and DeleteTags keep them, copies carry them without `s3:PutObjectTagging`,
  `lowercase`, `catalogue_only`, `required`); `TestPutReadsTheHeadOnce` (bytes and ETag
  unchanged for 0 to 5 MiB; upload limits and quota still refuse).
- Adapters: `TestUploadsCarryAutomaticTags` (TCP peer; a trusted proxy's
  X-Forwarded-For; an untrusted X-Forwarded-For ignored; a malformed path header 400);
  `TestReservedTagKeysAreRefused` (S3 `x-amz-tagging`, `PutObjectTagging`,
  `CopyObject` `REPLACE`; an unchanged echo accepted), `TestMultipartUploadsDropAutomaticTags`
  (`CreateMultipartUpload` leaves them out, "As built" item 11), and a replica's tags,
  from who holds `s3:ReplicateObject`, kept (`TestReplicasKeepAutomaticTags`).
- Integration: `TestAutomaticTagsAcrossTheCluster` (an admin upload on node 2 read from
  node 4 carries the three; an S3 upload none; S3 `PutObjectTagging` keeps them; a
  transformation's copy carries them).
- Console: both send paths send the header; at most 7 tags; reserved keys refused in
  words; the automatic tags read-only.

## Open questions (threat model 123 to 130, 183)

123. The key `original_clientuploadip` (Albie wrote "original_clienuploadip").
124. Should S3 uploads get the tags too, by a bucket setting?
125. A folder picker (`webkitdirectory`) so that the path holds `folder/name`?
126. The address and the path as personal data, readable by whoever may read tags, kept
     in the clear in the metadata store and replicated - acceptable?
127. Keep the unsanitized path in user metadata as well?
128. Reserved keys unchangeable by `cluster-admin` too?
129. 7 tags of a client's own when all three apply - acceptable?
130. S3 clients that set their own `filetype` now refused - acceptable?
183. A multipart upload that is given automatic tags leaves them out (As built item 11) -
     or should it keep them as pending lineage when every part is an `UploadPartCopy` of
     one source version with exactly those values?
