import type { components } from '../api/schema';

/** What the API says an object is shown as (`X-CactusFS-Preview-Kind`). */
export type PreviewKind = components['schemas']['PreviewKind'];

/** The header of a preview that says what kind of thing its bytes are. */
export const KIND_HEADER = 'X-CactusFS-Preview-Kind';

/** The header of a preview that says whether the object has more bytes than were sent. */
export const TRUNCATED_HEADER = 'X-CactusFS-Preview-Truncated';

/**
 * The header of a preview whose bytes are a PNG the API converted the object
 * into, naming the kind it was converted from: a TIFF (ADR-0055).
 */
export const CONVERTED_HEADER = 'X-CactusFS-Preview-Converted';

/**
 * How the console draws each kind the contract names: DOCX and XLSX as
 * `office`, read in a worker (OfficePreview). The record names every kind,
 * so that a kind added to the contract and regenerated into the schema fails
 * the type check until it is placed.
 */
const RENDERERS = {
  png: 'image',
  jpeg: 'image',
  gif: 'image',
  webp: 'image',
  pdf: 'pdf',
  docx: 'office',
  xlsx: 'office',
  text: 'text',
  json: 'text',
  csv: 'csv',
  bmp: 'image',
  ico: 'image',
  avif: 'image',
  heic: 'image',
  // Sent as a PNG converted from it (CONVERTED_HEADER).
  tiff: 'image',
} as const satisfies Record<PreviewKind, 'image' | 'pdf' | 'office' | 'text' | 'csv'>;

/** How a kind is drawn. */
export type Renderer = (typeof RENDERERS)[PreviewKind];

/**
 * The type a Blob of an image kind is given before it becomes an address for
 * an `<img>`: a raster type and never SVG, whatever the object was stored as.
 * It is the kind the API named, not anything of the object. A TIFF has none:
 * the API sends it converted into a PNG, and says so.
 */
const IMAGE_TYPES: Partial<Record<PreviewKind, string>> = {
  png: 'image/png',
  jpeg: 'image/jpeg',
  gif: 'image/gif',
  webp: 'image/webp',
  bmp: 'image/bmp',
  ico: 'image/x-icon',
  avif: 'image/avif',
  heic: 'image/heic',
};

/**
 * The names of the image kinds the browser draws itself and some browsers do
 * not: when one cannot be read the console says that this browser cannot
 * show such images (HEIC is drawn by Safari alone).
 */
const NATIVE_NAMES: Partial<Record<PreviewKind, string>> = {
  webp: 'WebP',
  bmp: 'BMP',
  ico: 'ICO',
  avif: 'AVIF',
  heic: 'HEIC',
};

/**
 * The kind a preview's header names, or null when it names none the console
 * knows - a kind a later release of the API added, or no header at all.
 */
export function kindOf(header: string | null): PreviewKind | null {
  if (header === null) {
    return null;
  }
  return Object.hasOwn(RENDERERS, header) ? (header as PreviewKind) : null;
}

/** How the console draws a kind. */
export function rendererOf(kind: PreviewKind): Renderer {
  return RENDERERS[kind];
}

/**
 * The type of the Blob an image of this kind is shown from: a PNG when the API
 * converted it (`converted` names the kind it was), else the kind's own; null
 * for a kind that is no image, or a TIFF the API did not say it converted.
 */
export function imageTypeOf(kind: PreviewKind, converted: PreviewKind | null = null): string | null {
  if (converted !== null) {
    return converted === kind && rendererOf(kind) === 'image' ? 'image/png' : null;
  }
  return IMAGE_TYPES[kind] ?? null;
}

/**
 * The name of an image kind some browsers cannot draw, for "This browser
 * cannot show HEIC images."; null for the kinds every browser draws, and for
 * one the API converted.
 */
export function nativeNameOf(kind: PreviewKind, converted: PreviewKind | null = null): string | null {
  return converted === null ? (NATIVE_NAMES[kind] ?? null) : null;
}

/**
 * The stored types for which "Preview" is offered: those the contract of
 * `previewObject` names a kind for - its aliases included - and none,
 * `application/octet-stream` or `binary/octet-stream`, which it lets the bytes
 * decide for images and PDF. Offering the button is
 * all this decides: whether the object is shown, as what and to whom, is the
 * API's answer to the request.
 */
const OFFERED_TYPES: ReadonlySet<string> = new Set([
  'image/png',
  'image/jpeg',
  'image/jpg',
  'image/gif',
  'image/webp',
  'image/pjpeg',
  'image/bmp',
  'image/x-ms-bmp',
  'image/x-icon',
  'image/vnd.microsoft.icon',
  'image/avif',
  'image/heic',
  'image/heif',
  'image/tiff',
  'application/pdf',
  'application/x-pdf',
  'application/vnd.openxmlformats-officedocument.wordprocessingml.document',
  'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet',
  'text/plain',
  'text/csv',
  'application/json',
  'application/octet-stream',
  'binary/octet-stream',
  '',
]);

/** A stored content type as the API compares it: its media type, in lower case, without parameters. */
export function mediaTypeOf(contentType: string): string {
  const semicolon = contentType.indexOf(';');
  return (semicolon === -1 ? contentType : contentType.slice(0, semicolon)).trim().toLowerCase();
}

/** Whether "Preview" is offered for an object stored with this content type. */
export function offersPreview(contentType: string): boolean {
  return OFFERED_TYPES.has(mediaTypeOf(contentType));
}
