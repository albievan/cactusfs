// Sizes of uploads as the console takes and shows them (PLAN AM.7, ADR-0046):
// the API speaks whole bytes; a person types and reads binary units. This file
// holds no React and sends nothing.

/** A MiB, a GiB and a TiB in bytes: binary units, in which S3's maxima are exact. */
export const MIB = 1024 ** 2;
export const GIB = 1024 ** 3;
export const TIB = 1024 ** 4;

/** The largest object there is (S3's 5 TiB), and the largest upload limit: 5 497 558 138 880 bytes. */
export const MAX_UPLOAD_LIMIT = 5 * TIB;

/** The most one upload of the admin API, a single PUT, may be (S3's 5 GiB), whatever the limit. */
export const MAX_SINGLE_UPLOAD = 5 * GIB;

/** The units a size is typed in. */
export type SizeUnit = 'MiB' | 'GiB' | 'TiB';

/** The units a size is typed in, smallest first, with their bytes. */
export const SIZE_UNITS: readonly { unit: SizeUnit; bytes: number }[] = [
  { unit: 'MiB', bytes: MIB },
  { unit: 'GiB', bytes: GIB },
  { unit: 'TiB', bytes: TIB },
];

const UNIT_BYTES: Record<SizeUnit, bigint> = { MiB: BigInt(MIB), GiB: BigInt(GIB), TiB: BigInt(TIB) };

/** A number as typed: digits, and at most three of them after a point. */
const AMOUNT = /^(\d{1,13})(?:\.(\d{1,3}))?$/;

/** What is said of a size that is not one, or is out of range. */
export const SIZE_RULE =
  'A size is a number of MiB, GiB or TiB, with "." as the decimal point and at most three digits after it, from 1 byte to 5 TiB.';

/**
 * Reads a size typed as an amount of a unit and gives the bytes it is, as a
 * whole number: what is not a whole byte (0.001 MiB is 1048.576 bytes) is
 * rounded down. Throws an Error that says the rule when the amount is not a
 * number of the form, or the bytes are not within 1 byte to 5 TiB. "," is
 * refused, not read as a point. Which sizes may be set is for the API to
 * decide as well; this only spares a request that would be refused.
 */
export function parseSize(text: string, unit: SizeUnit): number {
  const match = AMOUNT.exec(text.trim());
  if (match === null) {
    throw new Error(SIZE_RULE);
  }
  const thousandths = BigInt(match[1] ?? '0') * 1000n + BigInt((match[2] ?? '').padEnd(3, '0'));
  const bytes = (thousandths * UNIT_BYTES[unit]) / 1000n;
  if (bytes < 1n || bytes > BigInt(MAX_UPLOAD_LIMIT)) {
    throw new Error(SIZE_RULE);
  }
  return Number(bytes);
}

/**
 * The amount and unit a size field begins with for a number of bytes: the
 * largest unit it is at least one of, and exactly - in at most three
 * decimals - when there is such a unit; otherwise the largest it is at least
 * one of, rounded to three decimals, and MiB below 1 MiB. `exact` says
 * whether parseSize reads the amount back as the same bytes.
 */
export function sizeFieldOf(bytes: number): { text: string; unit: SizeUnit; exact: boolean } {
  const larger = [...SIZE_UNITS].reverse();
  for (const { unit, bytes: per } of larger) {
    if (bytes >= per && (bytes * 1000) % per === 0) {
      return { text: amountOf(bytes / per), unit, exact: true };
    }
  }
  const { unit, bytes: per } = larger.find((candidate) => bytes >= candidate.bytes) ?? { unit: 'MiB', bytes: MIB };
  const text = amountOf(bytes / per);
  let exact: boolean;
  try {
    exact = parseSize(text, unit) === bytes;
  } catch {
    exact = false;
  }
  return { text, unit, exact };
}

/** An amount with at most three decimals, without the zeros at its end. */
function amountOf(value: number): string {
  return value.toFixed(3).replace(/\.?0+$/, '');
}

const SHOWN_UNITS = ['bytes', 'KiB', 'MiB', 'GiB', 'TiB'];

/**
 * Shows a size in binary units with at most three decimals, without zeros at
 * the end: 5 GiB, 1.5 MiB, 1 byte. formatExactBytes (ui/format.ts) is the hint
 * that goes with it.
 */
export function formatSize(bytes: number): string {
  if (bytes === 1) {
    return '1 byte';
  }
  let value = bytes;
  let unit = 0;
  while (value >= 1024 && unit < SHOWN_UNITS.length - 1) {
    value /= 1024;
    unit += 1;
  }
  return `${unit === 0 ? String(value) : amountOf(value)} ${SHOWN_UNITS[unit] ?? ''}`;
}

/**
 * The most a file uploaded through the console may be, as far as the
 * console knows: the caller's upload limit - which the API names on their
 * session - and never more than a single PUT (5 GiB). The API decides; this
 * only tells beforehand what it would refuse. Without a limit named (a node
 * of a release without upload limits) it is 5 GiB.
 */
export function uploadCeiling(limit: number | undefined): number {
  return limit === undefined || limit <= 0 ? MAX_SINGLE_UPLOAD : Math.min(limit, MAX_SINGLE_UPLOAD);
}

/** The single integer a text holds, or undefined when it holds none or more than one. */
function onlyInteger(text: string): number | undefined {
  const found = text.match(/\d+/g);
  if (found?.length !== 1) {
    return undefined;
  }
  const value = Number(found[0]);
  return Number.isSafeInteger(value) && value > 0 ? value : undefined;
}

/**
 * The limit a 413 `EntityTooLarge` names (its `detail` names the limit in
 * bytes, PLAN AM.2), when its detail holds one number and no other.
 */
export function limitOfDetail(detail: string | undefined): number | undefined {
  return detail === undefined ? undefined : onlyInteger(detail);
}

/** What is said of a file larger than the upload limit, with the limit when it is known. */
export function tooLargeReason(limit: number | undefined): string {
  return limit === undefined
    ? 'Not stored: the file is larger than your upload limit.'
    : `Not stored: the file is larger than your upload limit of ${formatSize(limit)}.`;
}

/**
 * What is said of a file larger than one upload through the console may be
 * (5 GiB, S3's single PUT), whatever the caller's limit: it is not theirs to
 * raise, and an S3 client sends a larger object in parts.
 */
export const SINGLE_UPLOAD_REASON =
  'Not stored: the file is larger than 5 GiB, the most one upload through the console can be. Upload it with an S3 client, which sends large objects in parts.';

/** What is said of a 413 that is not the API's own (a proxy in front of it, say): no figure is known. */
export const NOT_ACCEPTED_REASON = 'Not stored: the file is larger than the server accepts in one upload.';

/**
 * Whether the most the console sends in one upload is the 5 GiB of a single
 * PUT rather than the caller's own upload limit: they have none the console
 * knows, or one above 5 GiB.
 */
export function capIsSingleUpload(limit: number | undefined): boolean {
  return limit === undefined || limit <= 0 || limit > MAX_SINGLE_UPLOAD;
}

/** What a 413 to an upload was, as far as the console reads it. */
export interface TooLargeAnswer {
  /** The problem's code: `EntityTooLarge` when the API refused the size. */
  code: string | undefined;
  detail: string | undefined;
  /** The size of the file sent. */
  size: number;
  /** The upload limit the session names, or undefined. */
  limit: number | undefined;
}

/**
 * Why a file answered 413 was not stored (PLAN AM.7). The API's own refusal
 * (`EntityTooLarge`) names the limit in its detail: that figure is said - as
 * the 5 GiB of one console upload when it is that cap and not the caller's
 * own limit. Without a figure, a file over 5 GiB is said to be over that cap,
 * and otherwise the session's limit is named when it is below it. A 413 that
 * is not the API's own says no figure at all.
 */
export function tooLargeReasonOf({ code, detail, size, limit }: TooLargeAnswer): string {
  if (code !== 'EntityTooLarge') {
    return NOT_ACCEPTED_REASON;
  }
  const named = limitOfDetail(detail);
  if (named !== undefined) {
    return named >= MAX_SINGLE_UPLOAD && capIsSingleUpload(limit) ? SINGLE_UPLOAD_REASON : tooLargeReason(named);
  }
  if (size > MAX_SINGLE_UPLOAD) {
    return SINGLE_UPLOAD_REASON;
  }
  return tooLargeReason(capIsSingleUpload(limit) ? undefined : limit);
}

/** Bytes exactly, with thousands separated: "1,048,576 bytes", "1 byte". */
function exactBytesText(bytes: number): string {
  return `${bytes.toLocaleString('en')} ${bytes === 1 ? 'byte' : 'bytes'}`;
}

/** A size as typed: an amount, and its unit. */
export interface SizeText {
  text: string;
  unit: SizeUnit;
}

/**
 * The hint of a size field with the exact bytes (PLAN AM.7): "= 1,048,576
 * bytes" for what is typed. While the field is as it began from a stored
 * size that no amount of three decimals shows exactly, it is that stored
 * size, marked as shown rounded: the amount is not what is kept.
 */
export function exactBytesHint(value: SizeText, stored?: { initial: SizeText; bytes: number }): string {
  if (value.text.trim() === '') {
    return '';
  }
  if (
    stored !== undefined &&
    stored.bytes > 0 &&
    value.text === stored.initial.text &&
    value.unit === stored.initial.unit &&
    !sizeFieldOf(stored.bytes).exact
  ) {
    return `= ${exactBytesText(stored.bytes)} (the amount is shown rounded)`;
  }
  try {
    return `= ${exactBytesText(parseSize(value.text, value.unit))}`;
  } catch {
    return NOT_A_SIZE;
  }
}

/** What the hint says of an amount that is not a size. */
export const NOT_A_SIZE = 'Not a size: digits, "." as the point and at most three after it, from 1 byte to 5 TiB.';

/** Whether a size field holds something that is not a size; empty is none. */
export function notASize(value: SizeText): boolean {
  if (value.text.trim() === '') {
    return false;
  }
  try {
    parseSize(value.text, value.unit);
    return false;
  } catch {
    return true;
  }
}
