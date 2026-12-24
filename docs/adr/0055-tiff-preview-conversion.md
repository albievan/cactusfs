# ADR-0055: TIFF previews converted on the server

- **Status:** accepted (as built 2026-12-24, PLAN BM.9; Goal BM). Built in PLAN BM.4 to
  BM.8; where it differs from the decision below, "As built" says so and is what holds.
  It reverses, for TIFF alone, an alternative ADR-0028 refused ("Rendering on the
  server"): open question 134 for Albie, whose default this is. The gate of BM.9
  (`make check`) is pending.
- **Deciders:** Albie (the goal), Claude (the design).
- **Builds on:** ADR-0028 (previews of objects; amended the same day, "Amended 2026-12-24
  (proposed)"), ADR-0006 (the single authorizer).
- **New dependency:** `golang.org/x/image` v0.49.0 (BSD-3-Clause, pure Go, no cgo), for
  its `tiff` decoder only. Recorded in PLAN BM.7; `make licences` and `govulncheck` pass.
- **No metadata level, no Raft entry change, no on-disk change.**

## Context

Albie, 2026-12-24: "i want this to be tabs that can drop down, i also want to be able to
sort asc/desec when i click on the column of the table, make sure that the preview can
view all types of images and pdf files." ("this": the Bucket details and Transformations
cards; "the table": the object browser's grid.)

1. The console previews PNG, JPEG, GIF, WebP and PDF images by drawing the bytes the
   server checked (`preview.Classify`, `preview.ImageBounds`) in the browser. Every
   other image is refused 415 `NotPreviewable`.
2. "All types of images" takes in formats a browser draws natively (BMP, ICO, AVIF, and
   HEIC in Safari alone) - which ADR-0028's model covers by adding kinds, signatures
   and header bounds (the amendment of ADR-0028) - and TIFF, which no current browser
   but Safari draws.
3. ADR-0028 refused rendering on the server: "Untrusted image, PDF, zip and XML parsing
   on the gateway, and dependencies outside §3." A TIFF preview everywhere needs exactly
   that, for one format, with a decoder whose licence is in §3.
4. HEIC has no pure-Go decoder, and cgo is not allowed (CLAUDE.md §2); JPEG XL is drawn
   by no browser by default. Neither can be converted.

## Decision

1. **Kind `tiff`.** A stored type `image/tiff` (or none, or `application/octet-stream`,
   with the bytes `II*\0` or `MM\0*`) and the TIFF signature make the kind `tiff`. Its
   bounds are read before any pixel: `DecodeConfig` of the decoder, which reads the
   first image file directory only.
2. **Converted to PNG on the server.** `GET /buckets/{bucket}/object/preview`
   (`previewObject`, ADR-0028) of a `tiff` object answers `image/png`, with `X-CactusFS-Preview-Converted: tiff`; the
   console draws it as an image. The conversion is behind a port,
   `ports.ImageConverter` (`ToPNG(ctx, kind, r io.Reader, limits) (io.Reader, error)`),
   implemented by the adapter `internal/adapters/imageconv` with `golang.org/x/image/tiff`
   and the standard library's `image/png`; it is wired in `cmd/cactusfs`. The use case
   (`app.ObjectService.Preview`) authorizes, classifies and bounds as for every kind, and only
   then hands the bytes to the port.
3. **Bounds, all of them before `Decode`:**
   - input at most `min(preview-max-size, 64 MiB)` (the setting's default is 32 MiB);
     more is 413 `PreviewTooLarge` before a shard is read, as for every binary kind;
   - `DecodeConfig` first: at most 25 MP and 16 384 pixels a side (stricter than the
     40 MP of a native kind, because the pixels are held in the gateway's memory, not the
     viewer's); more is 413 `PreviewTooLarge`, as an image over its bounds is in
     ADR-0028, and a header whose size cannot be read is 415;
   - JPEG-compressed TIFF (compression 6 and 7) and BigTIFF are refused 415: the decoder
     does not read them, and they are refused before a decode is tried;
   - one conversion at a time on a node; a second waits for none and is 429 with
     `Retry-After: 1`. `PreviewsPerPrincipal` (2) and `PreviewsPerNode` (16) still hold
     around it;
   - the PNG is written with the default compression, streamed to the answer, never
     stored.
4. **Observability.** An OpenTelemetry span around the conversion and
   `cactusfs_preview_conversions_total{kind,result}` (`result`: `ok`, `refused`,
   `busy`, `failed`). Neither names a bucket, a key or a size.
5. **Errors.** A decode that fails is 415 `NotPreviewable` "the TIFF could not be read";
   the decoder's words go to the log at debug, never to the answer.
6. **Nothing else is converted.** HEIC stays native-only (Safari; elsewhere the console
   says "this browser cannot show HEIC images"); JPEG XL is not added; SVG stays refused
   (it is script). Open question 132.

## As built (2026-12-24, PLAN BM.4-BM.8; review fixes the same day)

1. The port is two steps. `Reserve(ctx) (ImageConversion, error)` takes the node's one
   place for a conversion - a second at a time is 429 at once - and
   `ImageConversion.ToPNG(ctx, kind, image []byte, limits) (Converted, error)` converts,
   once; `Release` gives the place back. The use case reserves before any byte of a TIFF
   is read (before the version is opened when its stored type says TIFF; after its first
   bytes when they said it), so that 16 previews at once never read 16 TIFFs to have 15
   refused. It gives the place back on every way out but one: a PNG handed out keeps the
   place until its body is closed, so a node holds one converted PNG at a time however
   slowly its client reads (16 slow readers would otherwise hold 16 PNGs of up to some
   126 MiB each); another TIFF preview meanwhile is 429. `Converted` holds the PNG, made whole in
   memory, and its length: the answer's `Content-Length` is required and exact, so the
   PNG is not streamed as item 3 says. It is written twice - once to count it, once into
   a buffer of that length - so that no growing buffer holds it twice over.
2. The use case reads a TIFF whole (at most `min(preview-max-size, 64 MiB)`) into one
   buffer sized by the version's length, never grown by appending, judges it with `preview.TIFFBounds` - the first directory, wherever in the file
   it is - and hands that buffer to the port, which copies nothing. It is not judged from
   its first 256 KiB as a native image is: a TIFF often keeps its directory after its
   pixels. The adapter judges it again (`TIFFBounds`, then `DecodeConfig` against the
   limits) before `Decode`, checks the decoded bounds, and answers a panic of the decoder
   as a file that cannot be read.
3. **Memory.** `preview.TIFFBounds` reads BitsPerSample, SamplesPerPixel, RowsPerStrip and
   TileWidth/TileLength too, and refuses (413) a TIFF whose conversion would hold more
   than `preview.MaxConversionMemory`, **256 MiB**, besides its input, as
   `preview.TIFFMemory` reckons it: the decoded image (1, 2, 4 or 8 bytes a pixel, its
   samples the more of SamplesPerPixel and the number of BitsPerSample values - the
   decoder builds a colour image from the latter alone, so a file that leaves
   SamplesPerPixel at its default of 1 and gives three 16-bit values is 8 bytes a pixel,
   not 2) twice - it and the PNG, which adds a byte a row and a sixty-fourth - plus 32 bytes a pixel of the largest block, the decoder's buffer for
   one strip or tile (it bounds that buffer at 8 bytes a pixel of the block whatever the
   samples say, so a block of 1-bit pixels may inflate to it, and grows it by doubling),
   plus 4 MiB. The figures of the decision were wrong: a Deflate TIFF of 194 KB, one strip
   of 5000 × 5000 16-bit RGBA, held some 760 MiB (200 MB of image, as much again and its
   doubling for the strip, and the PNG). Now: 25 MP of 8-bit grey in strips fits (some
   57 MiB reckoned), and so does 25 MP of 8-bit colour (some 205 MiB); 16-bit colour in
   strips fits to about 16 MP; an image in one strip takes 32 bytes a pixel more (8-bit
   colour in one strip to about 6.5 MP, grey to about 7.5 MP). `TestAConversionTakesNoMoreThanItsBudget`
   samples the heap: a 1-bit bomb of 25 MP whose every strip inflates to the decoder's
   bound held 26 MiB (reckoned 57), random 16-bit colour of 1.5 MP in one strip 39 MiB
   (reckoned 76); the same bomb in one strip is refused before it is decoded, and so is
   25 MP of 16-bit colour given by BitsPerSample alone (reviewer's file: accepted before
   the fix, reckoned 109 MiB, it held 336 MiB). The budget bounds the **live heap**: the
   test samples it with the collector at 1 % growth, and takes a last sample after the
   conversion. Under the runtime's default `GOGC` of 100 the process may take up to about
   twice as much from the system before garbage is collected (1.5 MP of 16-bit colour
   peaked at 79 MiB against 72 reckoned).
4. Compressions converted are an allow-list: none, CCITT Group 3 and 4, LZW, Deflate
   (8 and 32946) and PackBits - those the decoder reads. Every other, JPEG (6, 7)
   included, is 415 before a decode is tried. So are: a width, height, compression,
   samples, rows per strip or tile side given as other than one SHORT or LONG; bits per
   sample past 16 or that cannot be read; more than 4 samples; tiles smaller than
   64 × 64 (each block has a decompressor of its own: tiles of 8 × 8 held the place for
   seconds); more than 16 384 blocks. There is no deadline: what a conversion can take
   is bounded by its pixels, blocks and memory.
5. The spans (`image_converter.Reserve`, `image_converter.ToPNG`) and
   `cactusfs_preview_conversions_total{kind,result}` come from a telemetry decorator of
   the port, as every port's do (`kind` is `tiff`, or `other`; `busy` is counted when a
   reservation is refused).
6. A converted preview's `ETag` is weak and its own, `W/"<the version's tag>-png"`: the
   bytes are not the version's.
7. A node built without a converter answers 415 for a TIFF. The binary always wires one.

## Rolling upgrades

No metadata changes; the release can be rolled back. A node of the release before
answers 415 for kind `tiff` (and for every new kind of the ADR-0028 amendment), as it
does today; the console says "not previewable" for that answer, so a preview through an
older node fails closed. A console of the release before never asks for a preview of a
kind it does not know.

## Consequences

- The gateway parses untrusted TIFF. A conversion holds at most 256 MiB of live heap as
  `preview.TIFFMemory` reckons it (As built, item 3), plus its input of at most 64 MiB,
  one at a time on a node, its PNG kept until the client has read it: some 320 MiB of
  live heap, and up to about twice that from the system under the default `GOGC` of 100
  until the collector runs. A node's memory limit should allow for it (or set
  `GOMEMLIMIT`). `preview-max-size` lowers only the
  input. The conversion is not interruptible once `Decode` runs, and is bounded by
  pixels, blocks and memory, not by time.
- A new dependency, and so a new source of vulnerabilities, watched by `govulncheck` in
  `make check`.
- A TIFF preview costs a node CPU and memory that a native preview costs the viewer.
- What a TIFF preview shows is the first image of the file only.

## Alternatives considered

- **No TIFF preview** (the reading of ADR-0028): "all types of images" would not be met
  in any browser but Safari.
- **Decoding TIFF in the browser** (a WebAssembly or JavaScript decoder): a new
  frontend dependency, and its parser runs in the console's origin, where a flaw is a
  flaw of the console; the server-side decoder runs with no session to steal and under
  bounds the server enforces.
- **A conversion service or a worker process**: an external service standalone mode
  would need, or a second binary; refused by CLAUDE.md §2.
- **HEIC by cgo (libheif)**: cgo is not allowed.

## Tests

- Adapter: `TestToPNG` (8-bit, 16-bit, grey, palette, LZW, Deflate, PackBits; a
  JPEG-compressed and a BigTIFF refused; a 30 MP image refused with no decode),
  `TestOneConversionAtATime` (the second place at a time busy),
  `TestAConversionTakesNoMoreThanItsBudget` (the live heap sampled: within `TIFFMemory`;
  colour given by BitsPerSample alone refused at 25 MP and within its reckoning at
  1.5 MP) and `FuzzToPNG` (never panics; whatever it returns is a
  PNG within its limits - it does not measure memory, which the budget test does).
- Domain: hostile TIFFs in `previewtest.Cases()` (a header claiming billions of pixels,
  a directory loop, offsets past the end).
- Use case and API: the 429 and its `Retry-After`; the converted header; authorization
  before any byte is read; the place held until the PNG's body is closed, and given back
  once (`TestAConvertedPreviewHoldsItsPlaceUntilClosed`).
- Integration: `test/integration/preview_test.go` previews a TIFF through node 3 of 4
  and refuses a 30 MP one.

## Open questions (threat model 131 to 134)

131. Persist the chosen sort of the object browser (default: dropped when the level
     changes)?
132. HEIC native-only (Safari) yes, JPEG XL no?
133. A typed PDF whose `%PDF-` stands within the first 1024 bytes previewed (default:
     yes; untyped still at byte 0)?
134. Accept TIFF parsing on the gateway, reversing an alternative ADR-0028 refused?
